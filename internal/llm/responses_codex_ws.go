package llm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/keakon/golog/log"
	"golang.org/x/net/proxy"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/httpheader"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/ratelimit"
)

const codexResponsesWebsocketsBeta = "responses_websockets=2026-02-06"

const (
	codexWSRouteIdentityChanged = "route_identity_changed"
	codexWSIdleTimeout          = 90 * time.Second
	codexWSHandshakeTimeout     = 45 * time.Second
)

var errCodexWSInvalidEventJSON = errors.New("codex ws invalid event json")

// errCodexWSNoConnection reports a read attempt without an active WebSocket.
// The connection field is cleared by codexWSCloseConnUnlocked (cancel, idle
// timeout, reset from another goroutine), so a reader must never assume it is
// still set when it starts.
var errCodexWSNoConnection = errors.New("codex ws: no active connection")

// codexWSSessionError marks a failure raised after the endpoint accepted the
// WebSocket handshake. Its message is the wrapped error's own; callers use the
// type to tell an answered session from a handshake that never completed.
type codexWSSessionError struct {
	err error
}

func (e *codexWSSessionError) Error() string { return e.err.Error() }

func (e *codexWSSessionError) Unwrap() error { return e.err }

// codexWSUnansweredError marks a request whose connection failed before the
// endpoint delivered any frame for it, so a retry cannot duplicate output.
type codexWSUnansweredError struct {
	err error
}

func (e *codexWSUnansweredError) Error() string { return e.err.Error() }

func (e *codexWSUnansweredError) Unwrap() error { return e.err }

// parseCodexWebSocketErrorJSON extracts an APIError (and optional Codex rate-limit headers) from a
// WebSocket text frame with type "error", matching ChatGPT/Codex Responses WebSocket payloads.
// Returns nil, nil when the body is not a structured API error.
func parseCodexWebSocketErrorJSON(msg []byte) (*APIError, http.Header) {
	var frame struct {
		Status int `json:"status"`
		Error  struct {
			Code            string `json:"code"`
			Type            string `json:"type"`
			Message         string `json:"message"`
			ResetsInSeconds *int64 `json:"resets_in_seconds"`
		} `json:"error"`
		Headers json.RawMessage `json:"headers"`
	}
	if err := json.Unmarshal(msg, &frame); err != nil {
		return nil, nil
	}
	msgText := strings.TrimSpace(frame.Error.Message)
	if msgText == "" {
		return nil, nil
	}
	apiErr := &APIError{
		StatusCode: frame.Status,
		Origin:     APIErrorOriginWebSocketEvent,
		Message:    msgText,
		Code:       cmp.Or(frame.Error.Code, frame.Error.Type),
		Type:       frame.Error.Type,
	}
	if frame.Status == http.StatusTooManyRequests && frame.Error.ResetsInSeconds != nil && *frame.Error.ResetsInSeconds > 0 {
		apiErr.RetryAfter = durationFromPositiveSecondsClamped(*frame.Error.ResetsInSeconds, 0)
	}
	h := responseErrorHeaders(frame.Headers)
	if delay, ok := httpheader.ParseRetryAfter(h.Get("Retry-After")); ok {
		apiErr.RetryAfter = delay
	}
	if len(h) == 0 {
		return apiErr, nil
	}
	return apiErr, h
}

// codexWSResponseCreate is the flat JSON envelope sent as the first WebSocket
// text frame. It reuses the same Responses request fields as HTTP; the Codex
// preset difference here is the WebSocket transport and incremental state, not
// a different base request shape.
type codexWSResponseCreate struct {
	Type              string               `json:"type"`
	Model             string               `json:"model"`
	Input             []responsesInputItem `json:"input"`
	Tools             []responsesTool      `json:"tools"`
	ToolChoice        string               `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool                `json:"parallel_tool_calls,omitzero"`
	Store             bool                 `json:"store"`
	Generate          *bool                `json:"generate,omitzero"`
	Stream            bool                 `json:"stream"`
	// Responses clients always send include as an array; encrypted reasoning is
	// requested only when the request carries a reasoning block.
	Include            []string               `json:"include"`
	PromptCacheOptions *responsesCacheControl `json:"prompt_cache_options,omitzero"`
	PromptCacheKey     string                 `json:"prompt_cache_key,omitempty"`
	PreviousResponseID string                 `json:"previous_response_id,omitempty"`
	Reasoning          *reasoningConfig       `json:"reasoning,omitzero"`
	Text               *textConfig            `json:"text,omitzero"`
	ClientMetadata     map[string]string      `json:"client_metadata,omitempty"`
}

func (e codexWSResponseCreate) MarshalJSON() ([]byte, error) {
	type alias codexWSResponseCreate
	e.Input = normalizeResponsesInput(e.Input)
	e.Tools = normalizeResponsesTools(e.Tools)
	e.Include = normalizeResponsesInclude(e.Include)
	return jsonx.Marshal(alias(e))
}

func responsesHTTPSBaseToWSS(httpsBase string) (string, error) {
	parsed, err := url.Parse(httpsBase)
	if err != nil {
		return "", fmt.Errorf("parse responses URL: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", fmt.Errorf("expected http(s) responses URL, got scheme %q", parsed.Scheme)
	}
	return parsed.String(), nil
}

func newResponsesWebsocketDialer(proxyURL string, handshakeTimeout time.Duration) (*websocket.Dialer, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	if handshakeTimeout <= 0 {
		handshakeTimeout = codexWSHandshakeTimeout
	}
	d := &websocket.Dialer{
		HandshakeTimeout: handshakeTimeout,
	}
	switch {
	case proxyURL == "":
		d.Proxy = http.ProxyFromEnvironment
		return d, nil
	case proxyURL == "direct":
		d.Proxy = nil
		return d, nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("parse proxy URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		d.Proxy = http.ProxyURL(u)
		return d, nil
	case "socks5":
		host := u.Hostname()
		if host == "" {
			return nil, fmt.Errorf("socks5 proxy: missing host")
		}
		port := u.Port()
		if port == "" {
			port = "1080"
		}
		addr := net.JoinHostPort(host, port)
		base := &net.Dialer{}
		socksDialer, err := proxy.SOCKS5("tcp", addr, nil, base)
		if err != nil {
			return nil, fmt.Errorf("socks5 dialer: %w", err)
		}
		if cd, ok := socksDialer.(proxy.ContextDialer); ok {
			d.NetDialContext = cd.DialContext
		} else {
			d.NetDial = socksDialer.Dial
		}
		return d, nil
	default:
		return nil, fmt.Errorf("unsupported proxy scheme for websocket: %q", u.Scheme)
	}
}

func applyCodexWebSocketHeaders(h http.Header, provider *ProviderConfig, model, apiKey, sessionID string) {
	h.Set("Authorization", "Bearer "+apiKey)
	h.Set(headerOpenAIBeta, codexResponsesWebsocketsBeta)
	setProviderLLMUserAgent(h, provider, model)
	h.Set(headerOriginator, codexOriginator(provider, model))
	applyCodexSessionIdentity(h, sessionID)
	if provider != nil {
		if info := provider.oauthInfoForKey(apiKey); info != nil && info.AccountID != "" {
			h.Set("ChatGPT-Account-ID", info.AccountID)
		}
	}
}

func (r *ResponsesProvider) codexWSCloseConnUnlocked(reason string) bool {
	hadConn := r.codexWSConn != nil
	if hadConn {
		_ = r.codexWSConn.Close()
		r.codexWSConn = nil
		log.Debugf("responses codex ws: connection closed reason=%v", reason)
	}
	return hadConn
}

// resetCodexWebSocketChain closes the WebSocket and clears in-connection incremental state.
func (r *ResponsesProvider) resetCodexWebSocketChain(reason string) {
	r.codexWSMu.Lock()
	defer r.codexWSMu.Unlock()
	hadConn := r.codexWSCloseConnUnlocked(reason)
	hadPrevRespID := r.codexWSLastRespID != ""
	hadReqSig := r.codexWSLastReqSig != ""
	r.codexWSClearChainStateLocked()
	if hadConn || hadPrevRespID || hadReqSig {
		log.Debugf("responses codex ws: chain reset reason=%v had_conn=%v had_previous_response_id=%v had_request_signature=%v", reason, hadConn, hadPrevRespID, hadReqSig)
	}
}

// codexWSParseFailureReason normalizes transport and parse errors for the close frame reason.
func codexWSParseFailureReason(err error) string {
	if err == nil {
		return "parse_failed"
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr != nil {
		if apiErr.StatusCode > 0 {
			return fmt.Sprintf("api_error_%d", apiErr.StatusCode)
		}
		return "api_error"
	}
	if isTimeoutLikeError(err) {
		return "stream_timeout"
	}
	if errors.Is(err, errCodexWSInvalidEventJSON) {
		return "invalid_event_json"
	}
	return "parse_failed"
}

// codexWSProgressTracker keeps request-scoped transport progress in the same
// cumulative shape used by SSE paths:
// - Bytes starts with waiting_headers baseline (non-zero approximation).
// - Each subsequent WS event message contributes one event and its frame bytes.
type codexWSProgressTracker struct {
	bytes  int64
	events int64
}

func newCodexWSProgressTracker(headerBytes int64) codexWSProgressTracker {
	if headerBytes < 0 {
		headerBytes = 0
	}
	return codexWSProgressTracker{bytes: headerBytes}
}

func (p *codexWSProgressTracker) addMessageFrame(msg []byte) message.StreamProgressDelta {
	if p == nil {
		return message.StreamProgressDelta{}
	}
	// Keep parity with SSE accounting that includes per-line separator bytes.
	p.bytes += int64(len(msg) + 1)
	p.events++
	return message.StreamProgressDelta{Bytes: p.bytes, Events: p.events}
}

func codexWSBuildBaseline(fullInput []responsesInputItem, outputItems []responsesInputItem, includeItemIDs bool) ([]responsesInputItem, int, string) {
	if !includeItemIDs {
		outputItems = responsesInputItemsWithoutIDs(outputItems)
	}
	baseline := make([]responsesInputItem, 0, len(fullInput)+len(outputItems))
	baseline = append(baseline, fullInput...)
	baseline = append(baseline, outputItems...)
	return baseline, len(baseline), responsesInputSignature(baseline)
}

func responsesInputItemsWithoutIDs(items []responsesInputItem) []responsesInputItem {
	if len(items) == 0 {
		return nil
	}
	normalized := make([]responsesInputItem, 0, len(items))
	for _, item := range items {
		item.ID = ""
		if item.Type == "reasoning" && strings.TrimSpace(item.EncryptedContent) == "" {
			continue
		}
		normalized = append(normalized, item)
	}
	return normalized
}

func (r *ResponsesProvider) codexWSClearChainStateLocked() {
	r.codexWSLastKey = ""
	r.codexWSLastAPIURL = ""
	r.codexWSLastModel = ""
	r.codexWSLastSessionKey = ""
	r.codexWSLastRespID = ""
	r.codexWSLastInpLen = 0
	r.codexWSLastInpSig = ""
	r.codexWSLastReqSig = ""
}

func (r *ResponsesProvider) codexWSStoreChainStateLocked(apiKey, apiURL, model, sessionKey, reqSig string, baselineLen int, baselineSig, respID string) {
	r.codexWSLastKey = apiKey
	r.codexWSLastAPIURL = apiURL
	r.codexWSLastModel = model
	r.codexWSLastSessionKey = sessionKey
	r.codexWSLastRespID = respID
	r.codexWSLastInpLen = baselineLen
	r.codexWSLastInpSig = baselineSig
	r.codexWSLastReqSig = reqSig
}

func (r *ResponsesProvider) codexWSRouteIdentityMatchesLocked(apiKey, apiURL, model, sessionKey string) bool {
	return r.codexWSLastKey == apiKey && r.codexWSLastAPIURL == apiURL && r.codexWSLastModel == model && r.codexWSLastSessionKey == sessionKey
}

func (r *ResponsesProvider) codexWSCanUseIncrementalLocked(
	apiKey string,
	apiURL string,
	model string,
	sessionKey string,
	reqSig string,
	fullInput []responsesInputItem,
	allowEmptyDelta bool,
) (bool, int, string) {
	if r.codexWSConn == nil {
		return false, 0, "no_connection"
	}
	if r.codexWSLastRespID == "" {
		return false, 0, "no_previous_response_id"
	}
	if r.codexWSLastReqSig == "" {
		return false, 0, "no_previous_request_signature"
	}
	if !r.codexWSRouteIdentityMatchesLocked(apiKey, apiURL, model, sessionKey) {
		return false, 0, codexWSRouteIdentityChanged
	}
	if reqSig == "" || reqSig != r.codexWSLastReqSig {
		return false, 0, "request_signature_changed"
	}
	n := r.codexWSLastInpLen
	if n < 0 || len(fullInput) < n {
		return false, 0, "input_shortened"
	}
	if !allowEmptyDelta && len(fullInput) == n {
		return false, 0, "empty_delta_not_allowed"
	}
	if n == 0 {
		return true, 0, "ok"
	}
	pref := responsesInputPrefixSignature(fullInput, n)
	if pref == "" || pref != r.codexWSLastInpSig {
		return false, 0, "input_prefix_mismatch"
	}
	return true, n, "ok"
}

type codexWSOutput struct {
	items         []responsesInputItem
	chainConflict bool
}

func (r *ResponsesProvider) codexWSExecuteRequestLocked(
	ctx context.Context,
	apiKey string,
	model string,
	env codexWSResponseCreate,
	cb StreamCallback,
	collectDump bool,
	start time.Time,
	reusingConn bool,
	turnState *ResponsesTurnState,
	turnStateIdentity string,
	freeform bool,
) (*message.Response, codexWSOutput, error) {
	payload, err := jsonx.Marshal(env)
	if err != nil {
		return nil, codexWSOutput{}, fmt.Errorf("codex ws marshal: %w", err)
	}
	dumpWriter := r.dumpWriter.Load()

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	if r.provider != nil {
		if d := r.provider.StreamTotalTimeout(); d > 0 {
			var totalCancel context.CancelFunc
			streamCtx, totalCancel = context.WithTimeoutCause(streamCtx, d, &StreamTotalTimeoutError{d})
			defer totalCancel()
		}
	}

	// Only emit "connecting" when establishing a new WebSocket; on a reused
	// connection the write is immediate — skip the misleading state.
	// Note: for the completeStreamCodexWebSocket path, "connecting" is emitted
	// before dial, so reusingConn should always be true for the real-request
	// call to avoid a duplicate.
	if cb != nil && !reusingConn {
		cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaConnecting}})
	}

	if err := r.codexWSConn.SetWriteDeadline(time.Now().Add(60 * time.Second)); err != nil {
		r.codexWSCloseConnUnlocked("write_deadline")
		return nil, codexWSOutput{}, fmt.Errorf("codex ws write deadline: %w", err)
	}
	if env.PreviousResponseID != "" {
		diagnosticServerContextReuse(ctx)
	}
	prepareDiagnosticSubmission(ctx, "websocket")
	markRequestPrepared(ctx)
	lease, err := executiongate.Begin(ctx, executiongate.LLM)
	if err != nil {
		return nil, codexWSOutput{}, err
	}
	defer lease.Finish()
	markRequestSent(ctx)
	if err := r.codexWSConn.WriteMessage(websocket.TextMessage, payload); err != nil {
		r.codexWSCloseConnUnlocked("write_failed")
		return nil, codexWSOutput{}, &codexWSUnansweredError{err: fmt.Errorf("codex ws write: %w", err)}
	}

	waitingHeaderBytes := responseHeaderBytes(&http.Response{Header: http.Header{"Upgrade": []string{"websocket"}}})
	if cb != nil {
		cb(message.StreamDelta{
			Type:   message.StreamDeltaStatus,
			Status: &message.StatusDelta{Type: message.StatusDeltaWaitingHeaders},
			Progress: &message.StreamProgressDelta{
				Bytes: waitingHeaderBytes,
			},
		})
	}

	resp, output, parseErr := r.codexWSReadResponseLocked(streamCtx, apiKey, cb, newCodexWSProgressTracker(waitingHeaderBytes), turnState, turnStateIdentity, freeform)
	streamCancel()

	if collectDump && dumpWriter != nil {
		go func() {
			dump := &LLMDump{
				Timestamp:   start.Format(time.RFC3339Nano),
				Provider:    "responses_ws",
				Model:       model,
				RequestBody: payload,
				Response:    DumpResponseFromResponse(resp),
				DurationMS:  time.Since(start).Milliseconds(),
			}
			if parseErr != nil {
				dump.Error = parseErr.Error()
			}
			if wErr := dumpWriter.Write(dump); wErr != nil {
				log.Warnf("failed to write LLM dump error=%v", wErr)
			}
		}()
	}

	if parseErr != nil {
		r.codexWSCloseConnUnlocked(codexWSParseFailureReason(parseErr))
		return nil, codexWSOutput{}, parseErr
	}
	return resp, output, nil
}

func (r *ResponsesProvider) codexWSReadResponseLocked(
	streamCtx context.Context,
	apiKey string,
	cb StreamCallback,
	progress codexWSProgressTracker,
	turnState *ResponsesTurnState,
	turnStateIdentity string,
	freeform bool,
) (*message.Response, codexWSOutput, error) {
	var (
		resp            message.Response
		textItems       responsesItemTexts
		toolCalls       = make(map[int]*responsesToolAccumulator)
		customItemToIdx = make(map[string]int) // custom tool item_id → index
		finalizedCalls  = make(map[string]bool)
		incompleteCalls = make(map[string]bool)
		truncated       bool
		output          codexWSOutput
		gotData         bool
	)

	// Codex WS streams do not reliably emit codex.rate_limits frames for long periods.
	// When we see continued activity but no usage events for a while, trigger a
	// best-effort /wham/usage poll so the UI can refresh.
	lastUsageEventAt := time.Now()
	var lastUsageProbeAt time.Time
	maybeWakeUsagePoll := func(now time.Time) {
		if r.provider == nil {
			return
		}
		const staleAfter = time.Minute
		if now.Sub(lastUsageEventAt) < staleAfter {
			return
		}
		if !lastUsageProbeAt.IsZero() && now.Sub(lastUsageProbeAt) < staleAfter {
			return
		}
		lastUsageProbeAt = now
		r.provider.WakeCodexRateLimitPolling()
	}

	flushContent := func() {
		joined, hasText := textItems.join()
		if !hasText {
			// Same no-wipe rule as the SSE parser: keep content backfilled
			// from terminal payloads that never passed through the delta
			// accumulator.
			return
		}
		resp.Content = joined
	}
	streamDiag := &responsesStreamDiagnostics{}
	for {
		select {
		case <-streamCtx.Done():
			return nil, codexWSOutput{}, websocketStreamContextError(streamCtx)
		default:
		}
		msg, err := r.codexWSReadMessageWithIdleTimeoutLocked(streamCtx)
		if err != nil {
			if timeout, ok := errors.AsType[*StreamTotalTimeoutError](err); ok {
				err = timeout
			} else {
				err = fmt.Errorf("reading websocket stream: %w", err)
			}
			if !gotData {
				return nil, codexWSOutput{}, &codexWSUnansweredError{err: err}
			}
			return nil, codexWSOutput{}, err
		}
		if cb != nil {
			snap := progress.addMessageFrame(msg)
			cb(message.StreamDelta{Progress: &snap})
		}
		if !gotData {
			if cb != nil {
				cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaWaitingToken}})
			}
			gotData = true
		}
		// Reuse the envelope's event type instead of decoding it separately.
		eventType, eventData, err := parseResponsesEvent(msg, "", streamDiag)
		if err != nil {
			return nil, codexWSOutput{}, fmt.Errorf("%w: %v", errCodexWSInvalidEventJSON, err)
		}
		// Non-JSON frames never carried a type and were rejected before any
		// processing; keep rejecting them instead of treating them as events.
		if len(msg) == 0 || msg[0] != '{' {
			return nil, codexWSOutput{}, fmt.Errorf("%w: event is not a JSON object", errCodexWSInvalidEventJSON)
		}
		now := time.Now()
		if eventType == "error" {
			if apiErr, errHdr := parseCodexWebSocketErrorJSON(msg); apiErr != nil {
				if len(errHdr) > 0 {
					if snap := ratelimit.ParseCodexHeaders(errHdr); snap != nil && r.provider != nil {
						snap.Provider = r.provider.Name()
						r.provider.UpdateKeySnapshot(apiKey, snap)
						lastUsageEventAt = now
						if cb != nil {
							cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
						}
					}
				}
				return nil, codexWSOutput{}, apiErr
			}
			return nil, codexWSOutput{}, fmt.Errorf("codex ws api error: %s", string(msg))
		}
		if eventType == "codex.rate_limits" {
			snap := ratelimit.ParseCodexRateLimitWebSocketEvent(msg)
			providerName := ""
			if r.provider != nil {
				providerName = r.provider.Name()
			}
			if snap == nil {
				// Debug-only breadcrumbs: helps distinguish "server didn't send" vs
				// "client failed to parse" when rate-limit UI looks stale.
				log.Debugf("responses codex ws: rate_limits event ignored provider=%v key_id=%v payload_len=%v", providerName, keyLogID(apiKey), len(msg))
				continue
			}
			snap.Provider = providerName
			lastUsageEventAt = now
			if r.provider != nil {
				r.provider.UpdateKeySnapshot(apiKey, snap)
			}

			formatWindow := func(w *ratelimit.RateLimitWindow) string {
				if w == nil {
					return "-"
				}
				reset := "-"
				if !w.ResetsAt.IsZero() {
					reset = w.ResetsAt.UTC().Format(time.RFC3339)
				}
				return fmt.Sprintf("pct=%.2f window=%dm resets_at=%s", w.UsedPct, w.WindowMinutes, reset)
			}
			credits := "-"
			if snap.Credits != nil {
				credits = fmt.Sprintf("has=%v unlimited=%v balance=%q", snap.Credits.HasCredits, snap.Credits.Unlimited, snap.Credits.Balance)
			}
			log.Debugf("responses codex ws: rate_limits event provider=%v key_id=%v limit_id=%v plan=%v primary={%s} secondary={%s} credits={%s}", providerName, keyLogID(apiKey), snap.LimitID, snap.PlanType, formatWindow(snap.Primary), formatWindow(snap.Secondary), credits)

			if cb != nil {
				cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
			}
			continue
		}
		state := responsesEventState{
			resp:              &resp,
			textItems:         &textItems,
			toolCalls:         toolCalls,
			customItemToIndex: customItemToIdx,
			finalizedCalls:    finalizedCalls,
			incompleteCalls:   incompleteCalls,
			truncated:         &truncated,
			outputItems:       &output.items,
			chainConflict:     &output.chainConflict,
			cb:                cb,
			turnState:         turnState,
			turnStateID:       turnStateIdentity,
			freeform:          freeform,
		}
		outResp, _, done, err := processResponsesEventPayload(state, eventType, eventData, flushContent)
		if err != nil {
			return nil, codexWSOutput{}, err
		}
		if done {
			return outResp, output, nil
		}
		maybeWakeUsagePoll(now)
	}
}

func (r *ResponsesProvider) codexWSReadMessageWithIdleTimeoutLocked(streamCtx context.Context) ([]byte, error) {
	// Capture the connection before spawning the reader: the field is cleared by
	// codexWSCloseConnUnlocked as soon as this call returns (cancel, idle
	// timeout) or by a reset from another goroutine, and the goroutine may not be
	// scheduled until after that. Reading r.codexWSConn inside the goroutine
	// would then dereference a nil *websocket.Conn (SIGSEGV in NextReader).
	conn := r.codexWSConn
	if conn == nil {
		return nil, errCodexWSNoConnection
	}
	type readResult struct {
		msg []byte
		err error
	}
	resultCh := make(chan readResult, 1)
	go func() {
		_, msg, err := conn.ReadMessage()
		resultCh <- readResult{msg: msg, err: err}
	}()

	idleTimeout := codexWSIdleTimeout
	if r.provider != nil {
		if d := r.provider.StreamIdleTimeout(); d > 0 {
			idleTimeout = d
		}
	}
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()

	select {
	case <-streamCtx.Done():
		_ = conn.SetReadDeadline(time.Now())
		return nil, websocketStreamContextError(streamCtx)
	case <-timer.C:
		_ = conn.SetReadDeadline(time.Now())
		return nil, fmt.Errorf("idle timeout waiting for websocket message: no data from model for %s", idleTimeout)
	case result := <-resultCh:
		return result.msg, result.err
	}
}

// websocketStreamContextError reports a cancelled WebSocket stream as the
// timeout that caused it when one is recorded, so retry classification sees
// StreamTotalTimeoutError instead of an opaque context.Canceled.
func websocketStreamContextError(streamCtx context.Context) error {
	if timeout, ok := errors.AsType[*StreamTotalTimeoutError](context.Cause(streamCtx)); ok {
		return timeout
	}
	if err := streamCtx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

type codexWSCompleteOptions struct {
	SkipPrewarm bool
	// FullInput sends every request with the complete input: no prewarm and no
	// previous_response_id chaining. Both follow Codex behavior that other
	// endpoints are not known to support, so the request stays shaped like HTTP.
	FullInput         bool
	SessionKey        string // per-request prompt-cache identity (RequestTuning.SessionKey)
	TurnState         *ResponsesTurnState
	TurnStateIdentity string
}

// completeStreamCodexWebSocket streams a turn over an existing or new Codex WebSocket.
// The caller must not hold codexWSMu.
func (r *ResponsesProvider) completeStreamCodexWebSocket(
	ctx context.Context,
	httpsURL string,
	apiKey string,
	model string,
	req *responsesRequest,
	fullInput []responsesInputItem,
	cb StreamCallback,
	start time.Time,
	opts codexWSCompleteOptions,
) (*message.Response, bool, error) {
	r.codexWSMu.Lock()
	defer r.codexWSMu.Unlock()
	if err := executiongate.Check(ctx); err != nil {
		return nil, false, err
	}

	wsURL, err := responsesHTTPSBaseToWSS(httpsURL)
	if err != nil {
		return nil, false, err
	}
	var handshakeTimeout time.Duration
	if r.provider != nil {
		handshakeTimeout = r.provider.WebSocketHandshakeTimeout()
	}
	dialer, err := newResponsesWebsocketDialer(r.dialProxyURL, handshakeTimeout)
	if err != nil {
		return nil, false, err
	}

	// The handshake identity belongs to the connection, even when the next
	// request sends a full input instead of extending the incremental chain.
	sessionKey := strings.TrimSpace(opts.SessionKey)
	if r.codexWSConn != nil && !r.codexWSRouteIdentityMatchesLocked(apiKey, httpsURL, model, sessionKey) {
		r.codexWSCloseConnUnlocked(codexWSRouteIdentityChanged)
		r.codexWSClearChainStateLocked()
	}

	reqSig := responsesRequestSignature(req)
	freeform := shouldEmitFreeformApplyPatch(r.provider, model)

	// dial opens the connection for this request. "connecting" is emitted before
	// the potentially slow dial (DNS + TCP + TLS + WS upgrade) so the TUI
	// transitions from "Switching key" immediately, rather than staying on that
	// status for the entire dial + prewarm duration. After this point the
	// connection is considered established, so the real-request call below
	// passes reusingConn=true to avoid a duplicate.
	dial := func() error {
		if cb != nil {
			cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaConnecting}})
		}
		hdr := http.Header{}
		applyCodexWebSocketHeaders(hdr, r.provider, model, apiKey, sessionKey)
		applyResponsesTurnStateHeader(hdr, opts.TurnState, opts.TurnStateIdentity)
		dialLease, admissionErr := executiongate.Begin(ctx, executiongate.LLM)
		if admissionErr != nil {
			return admissionErr
		}
		conn, httpResp, dialErr := dialer.DialContext(ctx, wsURL, hdr)
		dialLease.Finish()
		if httpResp != nil && httpResp.Body != nil {
			defer httpResp.Body.Close()
		}
		if httpResp != nil {
			captureResponsesTurnState(opts.TurnState, httpResp.Header, opts.TurnStateIdentity)
		}
		if dialErr != nil {
			if httpResp != nil && httpResp.StatusCode >= 400 {
				errBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxHTTPErrorBodyBytes))
				return &APIError{
					StatusCode: httpResp.StatusCode,
					Message:    strings.TrimSpace(string(errBody)),
				}
			}
			return fmt.Errorf("codex ws dial: %w", dialErr)
		}
		if r.provider != nil && httpResp != nil {
			if snap := ratelimit.ParseCodexHeaders(httpResp.Header); snap != nil {
				snap.Provider = r.provider.Name()
				r.provider.UpdateKeySnapshot(apiKey, snap)
				if cb != nil {
					cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
				}
			}
		}
		r.codexWSConn = conn
		return nil
	}

	newConnection := false
	if r.codexWSConn == nil {
		if err := dial(); err != nil {
			return nil, false, err
		}
		newConnection = true
	}

	// keepRouteIdentity remembers who owns the connection without an incremental
	// baseline, so the next request reuses the connection with full input.
	keepRouteIdentity := func() {
		r.codexWSStoreChainStateLocked(apiKey, httpsURL, model, sessionKey, "", 0, "", "")
	}
	advanceChain := func(resp *message.Response, output codexWSOutput) {
		if opts.FullInput {
			keepRouteIdentity()
			return
		}
		if output.chainConflict {
			// Keep the handshake identity so full replay can reuse the connection.
			keepRouteIdentity()
			log.Debug("responses codex ws baseline discarded: conflicting truncated output")
			return
		}
		_, baselineLen, baselineSig := codexWSBuildBaseline(fullInput, output.items, req.Store)
		respID := ""
		if resp != nil {
			respID = resp.ProviderResponseID
		}
		r.codexWSStoreChainStateLocked(apiKey, httpsURL, model, sessionKey, reqSig, baselineLen, baselineSig, respID)
		if respID == "" {
			log.Debugf("responses: codex ws completed without response id; incremental chain not advanced model=%v", model)
		}
		log.Debugf("responses codex ws baseline updated model=%v baseline_len=%v output_items=%v request_signature_set=%v", model, baselineLen, len(output.items), reqSig != "")
	}

	// Match Codex behavior: prewarm the first request on a fresh websocket so the
	// following real request can reuse previous_response_id with an empty delta.
	if newConnection && !opts.SkipPrewarm && !opts.FullInput {
		generate := false
		prewarmEnv := codexWSResponseCreate{
			Type:               "response.create",
			Model:              req.Model,
			Input:              fullInput,
			Tools:              req.Tools,
			ToolChoice:         req.ToolChoice,
			ParallelToolCalls:  req.ParallelToolCalls,
			Store:              req.Store,
			Generate:           &generate,
			Stream:             true,
			Include:            req.Include,
			PromptCacheKey:     req.PromptCacheKey,
			Reasoning:          req.Reasoning,
			Text:               req.Text,
			ClientMetadata:     req.ClientMetadata,
			PromptCacheOptions: req.PromptCacheOptions,
		}
		prewarmResp, prewarmOutput, prewarmErr := r.codexWSExecuteRequestLocked(
			withoutRequestDiagnostics(ctx), apiKey, model, prewarmEnv, nil, false, start, false, opts.TurnState, opts.TurnStateIdentity, freeform,
		)
		if prewarmErr != nil {
			return nil, false, &codexWSSessionError{err: prewarmErr}
		}
		advanceChain(prewarmResp, prewarmOutput)
	}

	useIncremental := false
	var wireInput []responsesInputItem
	var prevID string
	ok, baselineLen, reason := false, 0, "full_input_only"
	if !opts.FullInput {
		ok, baselineLen, reason = r.codexWSCanUseIncrementalLocked(apiKey, httpsURL, model, sessionKey, reqSig, fullInput, true)
	}
	if ok {
		useIncremental = true
		wireInput = fullInput[baselineLen:]
		prevID = r.codexWSLastRespID
		log.Debugf("responses codex ws incremental decision result=%v reason=%v baseline_len=%v delta_len=%v model=%v", "hit", reason, baselineLen, len(wireInput), model)
	} else {
		wireInput = fullInput
		log.Debugf("responses codex ws incremental decision result=%v reason=%v input_len=%v model=%v", "miss", reason, len(fullInput), model)
	}

	env := codexWSResponseCreate{
		Type:               "response.create",
		Model:              req.Model,
		Input:              wireInput,
		Tools:              req.Tools,
		ToolChoice:         req.ToolChoice,
		ParallelToolCalls:  req.ParallelToolCalls,
		Store:              req.Store,
		Stream:             true,
		Include:            req.Include,
		PromptCacheKey:     req.PromptCacheKey,
		PreviousResponseID: prevID,
		Reasoning:          req.Reasoning,
		Text:               req.Text,
		ClientMetadata:     req.ClientMetadata,
		PromptCacheOptions: req.PromptCacheOptions,
	}
	// reusingConn is always true here: if we just dialed+prewarmed, the WS
	// connection is already established; if we reused an existing connection,
	// it was already live. Either way, "connecting" has already been emitted
	// (either above for new connections, or was emitted on the original dial).
	resp, output, reqErr := r.codexWSExecuteRequestLocked(
		ctx, apiKey, model, env, cb, true, start, true, opts.TurnState, opts.TurnStateIdentity, freeform,
	)
	if _, unanswered := errors.AsType[*codexWSUnansweredError](reqErr); unanswered && opts.FullInput && !newConnection {
		// A connection kept across turns can be closed while idle, and then this
		// request never reaches the endpoint. A fresh connection carries it
		// unchanged; without this retry the failure would end the request,
		// because full-input requests have no HTTP fallback after the handshake.
		log.Debugf("responses codex ws: reused connection unanswered, reconnecting error=%v model=%v", reqErr, model)
		finishDiagnosticAttempt(ctx, nil, reqErr, "")
		r.codexWSCloseConnUnlocked("reused_connection_unanswered")
		restartResponseTiming(ctx)
		if dialErr := dial(); dialErr != nil {
			return nil, useIncremental, dialErr
		}
		resp, output, reqErr = r.codexWSExecuteRequestLocked(
			ctx, apiKey, model, env, cb, true, start, true, opts.TurnState, opts.TurnStateIdentity, freeform,
		)
	}
	if reqErr != nil {
		finishDiagnosticAttempt(ctx, resp, reqErr, "")
		return nil, useIncremental, &codexWSSessionError{err: reqErr}
	}

	advanceChain(resp, output)

	return resp, useIncremental, nil
}
