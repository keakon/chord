package llm

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"strings"

	jsonv2 "encoding/json/v2"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/sse"
)

// lenientDecode unmarshals an SSE event payload whose struct captures raw
// provider payloads (tool arguments, hosted result blocks) as json.RawMessage.
// The v1 decoder accepted duplicate members and invalid UTF-8 inside those
// captures and kept the bytes verbatim; the two options reproduce exactly that
// tolerance on the v2 engine so relay variants cannot kill a stream the v1
// parser accepted.
func lenientDecode(data []byte, target any) error {
	return jsonv2.Unmarshal(data, target, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
}

// StreamCallback is the function signature for receiving streaming deltas.
type StreamCallback func(delta message.StreamDelta)

// --- SSE JSON structures for Anthropic streaming ---

type sseUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// ThinkingTokens captures a thinking_tokens usage field reported by some
	// Anthropic-compatible providers. The official Anthropic Messages API does
	// not return it (thinking is billed within output_tokens), so for official
	// requests this stays 0 and is ignored under adoptOnlyNonZero.
	ThinkingTokens           int `json:"thinking_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheDeletedInputTokens  int `json:"cache_deleted_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation,omitempty"`
	ServerToolUse struct {
		WebSearchRequests int `json:"web_search_requests"`
		WebFetchRequests  int `json:"web_fetch_requests"`
	} `json:"server_tool_use"`
	ServiceTier  string `json:"service_tier"`
	InferenceGeo string `json:"inference_geo"`
	Speed        string `json:"speed"`
}

// sseMessageStart represents the "message_start" SSE event payload.
type sseMessageStart struct {
	Type    string `json:"type"`
	Message struct {
		ID    string   `json:"id"`
		Role  string   `json:"role"`
		Model string   `json:"model"`
		Usage sseUsage `json:"usage"`
	} `json:"message"`
}

// sseContentBlockStart represents the "content_block_start" SSE event payload.
type sseContentBlockStart struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock struct {
		Type      string          `json:"type"`                // "text", "tool_use", "thinking", or "redacted_thinking"
		Text      string          `json:"text,omitempty"`      // for text blocks
		Thinking  string          `json:"thinking,omitempty"`  // for thinking blocks
		Signature string          `json:"signature,omitempty"` // for thinking blocks
		ID        string          `json:"id,omitempty"`        // for tool_use and server_tool_use blocks
		Name      string          `json:"name,omitempty"`      // for tool_use and server_tool_use blocks
		Input     json.RawMessage `json:"input,omitzero"`
		Data      string          `json:"data,omitempty"`        // for redacted_thinking blocks (encrypted payload)
		ToolUseID string          `json:"tool_use_id,omitempty"` // for web_search_tool_result blocks
		Content   json.RawMessage `json:"content,omitzero"`
		To        struct {
			Model string `json:"model"`
		} `json:"to"`
	} `json:"content_block"`
}

// sseContentBlockDelta represents the "content_block_delta" SSE event payload.
type sseContentBlockDelta struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta struct {
		Type        string `json:"type"`                   // "text_delta", "input_json_delta", "thinking_delta", "signature_delta"
		Text        string `json:"text,omitempty"`         // for text_delta
		PartialJSON string `json:"partial_json,omitempty"` // for input_json_delta
		Thinking    string `json:"thinking,omitempty"`     // for thinking_delta
		Signature   string `json:"signature,omitempty"`    // for signature_delta
	} `json:"delta"`
}

// sseContentBlockStop represents the "content_block_stop" SSE event payload.
type sseContentBlockStop struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

// sseMessageDelta represents the "message_delta" SSE event payload.
type sseMessageDelta struct {
	Type  string `json:"type"`
	Delta struct {
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage sseUsage `json:"usage"`
}

// sseError represents an SSE error event payload.
type sseError struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Param   string `json:"param"`
	} `json:"error"`
}

// contentBlock tracks an in-progress content block during streaming.
type contentBlock struct {
	blockType string // "text", "tool_use", or "thinking"
	text      strings.Builder
	toolID    string
	toolName  string
	toolInput strings.Builder
	thinking  strings.Builder // accumulated thinking text (thinking blocks only)
	signature string          // thinking block signature (returned by signature_delta)
	redacted  string          // redacted_thinking encrypted payload (replayed verbatim)
	// hostedCall is the index of the block's hosted call in the response
	// observation, or -1 for non-hosted blocks.
	hostedCall int
}

// appendAnthropicStreamBlock folds a finished content block into the response
// and emits its end delta. It is shared by the content_block_stop event and
// the EOF cleanup: the only behavioral difference is that an EOF tool_use
// block is discarded when the response was truncated mid-arguments.
// Redacted_thinking blocks carry their payload whole, so folding one at EOF
// is the same operation as folding it at content_block_stop.
func appendAnthropicStreamBlock(resp *message.Response, block *contentBlock, truncated bool, cb StreamCallback) {
	switch block.blockType {
	case message.StreamDeltaText:
		text := block.text.String()
		if text != "" {
			if resp.Content != "" {
				resp.Content += "\n"
			}
			resp.Content += text
		}
	case "tool_use":
		emitToolEnd := false
		if truncated {
			// Output was truncated; tool call arguments are incomplete.
			log.Warnf("discarding truncated Anthropic tool call tool=%v id=%v partial_input=%v", block.toolName, block.toolID, block.toolInput.String())
		} else if block.toolID == "" || block.toolName == "" {
			log.Warnf("discarding Anthropic tool call with empty id or name tool=%v id=%v", block.toolName, block.toolID)
		} else {
			args := json.RawMessage(block.toolInput.String())
			// Complete keeps the provider argument text before the empty
			// fallback; an empty raw string means no argument bytes arrived.
			rawArgs := completeRawArgs(block.toolName, block.toolInput.String())
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			// Validate the accumulated arguments — the stream may carry
			// malformed JSON (rare but possible), or may have been
			// interrupted mid-argument.
			if !json.Valid(args) {
				log.Warnf("Anthropic tool call has invalid JSON args, replacing with error object tool=%v id=%v raw_args=%v", block.toolName, block.toolID, string(args))
				if rawArgs == "" {
					rawArgs = string(args)
				}
				args = json.RawMessage(MalformedArgsSentinel)
			}
			resp.ToolCalls = append(resp.ToolCalls, message.ToolCall{
				ID:      block.toolID,
				Name:    block.toolName,
				Args:    args,
				RawArgs: rawArgs,
			})
			emitToolEnd = true
		}
		if emitToolEnd && cb != nil {
			cb(message.StreamDelta{
				Type: message.StreamDeltaToolUseEnd,
				ToolCall: &message.ToolCallDelta{
					ID:   block.toolID,
					Name: block.toolName,
				},
			})
		}
	case message.StreamDeltaThinking:
		resp.ThinkingBlocks = append(resp.ThinkingBlocks, message.ThinkingBlock{
			Thinking:  block.thinking.String(),
			Signature: block.signature,
		})
		if cb != nil {
			cb(message.StreamDelta{Type: message.StreamDeltaThinkingEnd})
		}
	case "redacted_thinking":
		if block.redacted != "" {
			resp.ThinkingBlocks = append(resp.ThinkingBlocks, message.ThinkingBlock{Data: block.redacted})
		}
	case anthropicServerToolUseBlock:
		applyAnthropicHostedInput(resp, block.hostedCall, block.toolInput.String())
	}
}

func applyAnthropicSSEUsage(dst *message.TokenUsage, usage sseUsage, adoptOnlyNonZero bool) {
	dst.InputSemanticsKnown = true
	dst.InputIncludesCacheRead = false
	dst.InputIncludesCacheWrite = false
	if !adoptOnlyNonZero || usage.OutputTokens > 0 {
		dst.OutputTokens = usage.OutputTokens
	}
	if !adoptOnlyNonZero || usage.ThinkingTokens > 0 {
		dst.ReasoningTokens = usage.ThinkingTokens
	}
	if !adoptOnlyNonZero || usage.CacheReadInputTokens > 0 {
		dst.CacheReadTokens = usage.CacheReadInputTokens
	}
	if !adoptOnlyNonZero || usage.InputTokens > 0 {
		dst.InputTokens = usage.InputTokens
	}

	cacheWrite, cacheWrite1h := anthropicSSECacheWriteUsage(usage)
	if !adoptOnlyNonZero || cacheWrite > 0 {
		dst.CacheWriteTokens = cacheWrite
		dst.CacheWrite1hTokens = cacheWrite1h
	}
}

func anthropicSSECacheWriteUsage(usage sseUsage) (cacheWrite, cacheWrite1h int) {
	// Prefer the nested cache_creation breakdown when present (it carries the
	// 5m/1h TTL split), and fall back to the flat cache_creation_input_tokens
	// counter that Anthropic-compatible gateways may report on its own.
	cacheWrite = usage.CacheCreationInputTokens
	if usage.CacheCreation != nil {
		cacheWrite1h = usage.CacheCreation.Ephemeral1hInputTokens
		if nested := usage.CacheCreation.Ephemeral5mInputTokens + cacheWrite1h; nested > 0 {
			cacheWrite = nested
		}
	}
	return cacheWrite, cacheWrite1h
}

// parseSSEStream reads an Anthropic SSE stream from reader and calls cb for
// each incremental delta. If collector is non-nil, raw SSE data lines are
// recorded for debug dumps. emitEvents gates the per-chunk Event delta: Event
// is trace-only diagnostics whose sole consumer is the trace collector, so it
// is not constructed when no trace writer is installed. It returns the fully
// assembled Response when the stream completes, or an error if the stream
// fails.
func parseSSEStream(reader io.Reader, cb StreamCallback, collector *SSECollector, captureHosted bool, emitEvents bool) (response *message.Response, parseErr error) {
	decoder := newLLMSSEReader(reader, cb, sseMaxTokenSize, func(event sse.Event) bool {
		return event.Type == "message_stop" && json.Valid(event.Data)
	})

	var (
		resp           message.Response
		blocks         = make(map[int]*contentBlock)
		nativeCapture  anthropicHostedCapture
		hostedByToolID = make(map[string]int) // hosted tool_use id → call index
		progressBytes  int64
		progressEvents int64
		readErr        error
	)

	if captureHosted {
		defer func() {
			if parseErr != nil {
				finalizeHostedObservation(&resp)
				response = &resp
			}
		}()
	}

	for {
		event, err := decoder.Next()
		if event.Data == nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
		eventType := event.Type

		data := event.Data
		if cb != nil {
			progressBytes += event.DataBytes
			progressEvents += event.DataLines
			cb(message.StreamDelta{Progress: &message.StreamProgressDelta{Bytes: progressBytes, Events: progressEvents}})
			if emitEvents && eventType != "" {
				cb(message.StreamDelta{Event: &message.StreamEventDelta{Type: "anthropic." + eventType}})
			}
		}

		// Record raw SSE data for dump if collector is present.
		if collector != nil {
			collector.Add(fmt.Sprintf("%s: %s", eventType, data))
		}

		if captureHosted {
			if err := nativeCapture.capture(&resp, eventType, data); err != nil {
				return &resp, err
			}
		}
		switch eventType {
		case "message_start":
			var ev sseMessageStart
			if err := jsonv2.Unmarshal(data, &ev); err != nil {
				return nil, fmt.Errorf("parse message_start: %w", err)
			}
			if resp.Usage == nil {
				resp.Usage = &message.TokenUsage{}
			}
			if ev.Message.Model != "" {
				resp.ReportedModel = ev.Message.Model
			}
			applyAnthropicSSEUsage(resp.Usage, ev.Message.Usage, false)

		case "content_block_start":
			var ev sseContentBlockStart
			// The block captures tool arguments and hosted results as raw JSON;
			// keep the v1 tolerance for duplicate members and invalid UTF-8
			// inside those captures (see lenientDecode).
			if err := lenientDecode(data, &ev); err != nil {
				return nil, fmt.Errorf("parse content_block_start: %w", err)
			}
			block := &contentBlock{
				blockType:  ev.ContentBlock.Type,
				hostedCall: -1,
			}
			switch ev.ContentBlock.Type {
			case "text":
				block.text.WriteString(ev.ContentBlock.Text)
				if cb != nil && ev.ContentBlock.Text != "" {
					cb(message.StreamDelta{
						Type: message.StreamDeltaText,
						Text: ev.ContentBlock.Text,
					})
				}
			case "tool_use":
				block.toolID = ev.ContentBlock.ID
				block.toolName = ev.ContentBlock.Name
				// Only emit start when id/name are present. content_block_stop and
				// the EOF fallback discard tool calls with empty id/name without
				// emitting ToolUseEnd, so emitting start here would leave an orphan
				// start the reducer/TUI never closes.
				if cb != nil && block.toolID != "" && block.toolName != "" {
					cb(message.StreamDelta{
						Type: message.StreamDeltaToolUseStart,
						ToolCall: &message.ToolCallDelta{
							ID:   ev.ContentBlock.ID,
							Name: ev.ContentBlock.Name,
						},
					})
				}
				if p, ok := reader.(chunkPhaser); ok {
					p.SetChunkTimeout(SlowPhaseChunkTimeout)
				}
			case anthropicServerToolUseBlock:
				if p, ok := reader.(chunkPhaser); ok {
					p.SetChunkTimeout(SlowPhaseChunkTimeout)
				}
				// Server-side calls belong to hosted sub-requests or explicit
				// preauthorized main requests. Capture them as receipts; they
				// must never enter the client-tool dispatcher.
				block.toolID = ev.ContentBlock.ID
				block.toolName = ev.ContentBlock.Name
				block.hostedCall = appendAnthropicHostedCall(&resp, ev.ContentBlock.ID, ev.ContentBlock.Name, anthropicServerToolUseBlock, ev.ContentBlock.Input)
				if block.toolID != "" && block.hostedCall >= 0 {
					hostedByToolID[block.toolID] = block.hostedCall
				}
			case message.StreamDeltaThinking:
				block.thinking.WriteString(ev.ContentBlock.Thinking)
				if ev.ContentBlock.Signature != "" {
					block.signature = ev.ContentBlock.Signature
				}
				if cb != nil && ev.ContentBlock.Thinking != "" {
					cb(message.StreamDelta{
						Type: message.StreamDeltaThinking,
						Text: ev.ContentBlock.Thinking,
					})
				}
				if p, ok := reader.(chunkPhaser); ok {
					p.SetChunkTimeout(SlowPhaseChunkTimeout)
				}
			case "redacted_thinking":
				// Encrypted reasoning arrives whole in the start event; it must be
				// preserved and replayed verbatim for the conversation to remain valid.
				block.redacted = ev.ContentBlock.Data
			case "fallback":
				if ev.ContentBlock.To.Model != "" {
					resp.ReportedModel = ev.ContentBlock.To.Model
				}
			default:
				if strings.HasSuffix(ev.ContentBlock.Type, anthropicHostedResultSuffix) {
					// Hosted results arrive whole in the start event. They are
					// paired into the sub-request observation; the main conversation
					// history never carries them.
					recordAnthropicHostedResult(&resp, hostedByToolID, ev.ContentBlock.Type, ev.ContentBlock.ToolUseID, ev.ContentBlock.Content)
				}
			}
			blocks[ev.Index] = block

		case "content_block_delta":
			var ev sseContentBlockDelta
			if err := jsonv2.Unmarshal(data, &ev); err != nil {
				return nil, fmt.Errorf("parse content_block_delta: %w", err)
			}
			block, ok := blocks[ev.Index]
			if !ok {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				block.text.WriteString(ev.Delta.Text)
				if cb != nil {
					cb(message.StreamDelta{
						Type: message.StreamDeltaText,
						Text: ev.Delta.Text,
					})
				}
			case "input_json_delta":
				block.toolInput.WriteString(ev.Delta.PartialJSON)
				// Suppress delta for blocks with empty id/name; their start was
				// never emitted and the call will be discarded at stop/EOF.
				// Input carries this delta's fragment only: consumers
				// accumulate, so re-sending the accumulated args on every
				// delta would be quadratic in the arguments' size.
				if cb != nil && block.blockType == "tool_use" && block.toolID != "" && block.toolName != "" && ev.Delta.PartialJSON != "" {
					cb(message.StreamDelta{
						Type: message.StreamDeltaToolUseDelta,
						ToolCall: &message.ToolCallDelta{
							ID:    block.toolID,
							Name:  block.toolName,
							Input: ev.Delta.PartialJSON,
						},
					})
				}
			case "thinking_delta":
				block.thinking.WriteString(ev.Delta.Thinking)
				if cb != nil {
					cb(message.StreamDelta{
						Type: message.StreamDeltaThinking,
						Text: ev.Delta.Thinking,
					})
				}
			case "signature_delta":
				// Signature is stored for replay; not shown to the user.
				block.signature = ev.Delta.Signature
			}

		case "content_block_stop":
			var ev sseContentBlockStop
			if err := jsonv2.Unmarshal(data, &ev); err != nil {
				return nil, fmt.Errorf("parse content_block_stop: %w", err)
			}
			if p, ok := reader.(chunkPhaser); ok {
				p.SetChunkTimeout(DefaultChunkTimeout)
			}
			block, ok := blocks[ev.Index]
			if !ok {
				continue
			}
			appendAnthropicStreamBlock(&resp, block, false, cb)
			delete(blocks, ev.Index)

		case "message_delta":
			var ev sseMessageDelta
			if err := jsonv2.Unmarshal(data, &ev); err != nil {
				return nil, fmt.Errorf("parse message_delta: %w", err)
			}
			resp.StopReason = ev.Delta.StopReason
			if resp.Usage == nil {
				resp.Usage = &message.TokenUsage{}
			}
			// Per the Anthropic streaming spec, message_delta.usage carries
			// cumulative output/input/cache counts. Official endpoints emit
			// input/cache in message_start and send 0 here, while some
			// compatible gateways (e.g. ModelGate) report them only in
			// message_delta. Adopt any non-zero value so usage is not lost,
			// without letting an explicit 0 clobber the message_start values.
			applyAnthropicSSEUsage(resp.Usage, ev.Usage, true)

		case "message_stop":
			// Stream complete. Return the assembled response.
			finalizeHostedObservation(&resp)
			return &resp, nil

		case message.StreamDeltaError:
			var ev sseError
			if err := jsonv2.Unmarshal(data, &ev); err != nil {
				return nil, fmt.Errorf("parse error event: %w", err)
			}
			// A mid-stream provider error event keeps whatever text already
			// streamed on screen (no rollback) and flows back as the provider
			// error so the retry layer keeps retrying until success or cancel.
			return nil, &APIError{
				Origin:  APIErrorOriginSSEEvent,
				Code:    ev.Error.Code,
				Type:    ev.Error.Type,
				Param:   ev.Error.Param,
				Message: ev.Error.Message,
			}

		case "ping":
			// Keep-alive; ignore.
		}
	}

	// If we reach EOF without a message_stop event, first collect any in-progress
	// text blocks. This can happen if the connection drops or the model hits
	// max_tokens. Incomplete tool/thinking blocks are not replay-safe as normal
	// assistant history, so interrupted text responses below keep only text and
	// must not emit completion callbacks for dropped blocks.
	truncated := resp.StopReason == "max_tokens"
	for idx, block := range blocks {
		if block.blockType == message.StreamDeltaText {
			appendAnthropicStreamBlock(&resp, block, truncated, cb)
			delete(blocks, idx)
		}
	}

	if readErr != nil {
		if canRecoverPartialResponsesAfterError(readErr) {
			if partial := markInterruptedTextResponse(&resp); partial != nil {
				finalizeHostedObservation(partial)
				return partial, nil
			}
		}
		return nil, fmt.Errorf("reading SSE stream: %w", readErr)
	}
	if !truncated {
		if partial := markInterruptedTextResponse(&resp); partial != nil {
			finalizeHostedObservation(partial)
			return partial, nil
		}
	}

	for idx, block := range blocks {
		appendAnthropicStreamBlock(&resp, block, truncated, cb)
		delete(blocks, idx)
	}

	if truncated && (resp.Content != "" || len(resp.ToolCalls) > 0) {
		finalizeHostedObservation(&resp)
		return &resp, nil
	}
	return nil, fmt.Errorf("SSE stream ended without message_stop event")
}
