package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	toolpkg "github.com/keakon/chord/internal/tools"
)

func TestAnthropicHTTPErrorPreservesStructuredRequestSignals(t *testing.T) {
	apiErr := parseHTTPErrorFromBytes(http.StatusBadRequest, nil, []byte(`{"error":{"type":"invalid_request_error","code":"invalid_parameter","message":"Unsupported search option"}}`))
	if apiErr.Type != "invalid_request_error" || apiErr.Code != "invalid_parameter" {
		t.Fatalf("parsed structured fields = type %q, code %q", apiErr.Type, apiErr.Code)
	}
	if !isRequestOrParamError(apiErr) || isRetriable(apiErr) {
		t.Fatalf("structured request error classification: request=%v retriable=%v", isRequestOrParamError(apiErr), isRetriable(apiErr))
	}
}

func TestAnthropicBetaHeaderDefaultAndThinking(t *testing.T) {
	got := anthropicBetaHeader(AnthropicTuning{ThinkingType: "enabled", ThinkingBudget: 1024}, 200000, false)
	want := "claude-code-20250219,interleaved-thinking-2025-05-14"
	if got != want {
		t.Fatalf("anthropicBetaHeader() = %q, want %q", got, want)
	}
}

func TestValidateAnthropicTuningAcceptsConfiguredServiceTiers(t *testing.T) {
	for _, tier := range []string{"fast", "ultrafast", "slow"} {
		t.Run(tier, func(t *testing.T) {
			got, err := validateAnthropicTuning(AnthropicTuning{ServiceTier: tier})
			if err != nil {
				t.Fatalf("validateAnthropicTuning(%q): %v", tier, err)
			}
			if got.ServiceTier != tier {
				t.Fatalf("ServiceTier = %q, want %q", got.ServiceTier, tier)
			}
		})
	}
}

func TestAnthropicBetaHeaderFastModeOnlyForFastTier(t *testing.T) {
	cases := []struct {
		name string
		tier string
		want bool
	}{
		{name: "standard", tier: "", want: false},
		{name: "fast", tier: "fast", want: true},
		{name: "ultrafast", tier: "ultrafast", want: false},
		{name: "slow", tier: "slow", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := anthropicBetaHeader(AnthropicTuning{ServiceTier: tc.tier}, 0, false)
			if present := strings.Contains(got, "fast-mode-2026-02-01"); present != tc.want {
				t.Fatalf("anthropicBetaHeader(%q) = %q, fast-mode present = %v, want %v", tc.tier, got, present, tc.want)
			}
		})
	}
}

func TestConvertMessagesMarksInterruptedAssistant(t *testing.T) {
	got, _ := convertMessagesWithMap([]message.Message{{Role: "assistant", Content: "partial", StopReason: "interrupted"}})
	if len(got) != 1 || got[0].Role != "assistant" {
		t.Fatalf("convertMessagesWithMap() = %#v", got)
	}
	blocks, ok := got[0].Content.([]anthropicContent)
	if !ok || len(blocks) != 1 {
		t.Fatalf("convertMessagesWithMap() = %#v", got)
	}
	text := blocks[0].Text
	if !strings.Contains(text, "partial") || !strings.Contains(text, "interrupted before completion") {
		t.Fatalf("interrupted assistant text = %q", text)
	}
}

func TestConvertMessagesSkipsEmptyAssistant(t *testing.T) {
	got, _ := convertMessagesWithMap([]message.Message{
		{Role: "user", Content: "before"},
		{Role: "assistant", StopReason: "max_tokens"},
		{Role: "assistant", ThinkingBlocks: []message.ThinkingBlock{{}}, StopReason: "max_tokens"},
		{Role: "user", Content: "after"},
	})
	if len(got) != 1 {
		t.Fatalf("convertMessagesWithMap() len = %d, want 1: %#v", len(got), got)
	}
	if got[0].Role != "user" {
		t.Fatalf("empty assistant message was not skipped: %#v", got)
	}
	blocks, ok := got[0].Content.([]anthropicContent)
	if !ok || len(blocks) != 2 || blocks[0].Text != "before" || blocks[1].Text != "after" {
		t.Fatalf("adjacent users were not merged after skip: %#v", got[0].Content)
	}
}

func TestStableAnthropicMetadataUserIDPayload_JSONShape(t *testing.T) {
	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{}, nil)
	payload := stableAnthropicMetadataUserIDPayload(provider)
	if payload == "" {
		t.Fatal("stableAnthropicMetadataUserIDPayload() = empty, want JSON payload")
	}
	var got struct {
		DeviceID    string `json:"device_id"`
		AccountUUID string `json:"account_uuid"`
		SessionID   string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	if got.DeviceID == "" {
		t.Fatal("device_id = empty, want stable routing value")
	}
	if got.SessionID == "" {
		t.Fatal("session_id = empty, want stable routing value")
	}
	if got.AccountUUID != "" {
		t.Fatalf("account_uuid = %q, want empty string", got.AccountUUID)
	}
}

func TestAnthropicProvider_DefaultMessagesAuthUsesXAPIKey(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			"event: message_start",
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}",
			"",
			"event: content_block_start",
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hello\"}}",
			"",
			"event: content_block_delta",
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}",
			"",
			"event: content_block_stop",
			"data: {\"type\":\"content_block_stop\",\"index\":0}",
			"",
			"event: message_delta",
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}",
			"",
			"event: message_stop",
			"data: {\"type\":\"message_stop\"}",
			"",
		}, "\n"))
	}))
	defer server.Close()

	providerCfg := NewProviderConfig("anthropic", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: server.URL + "/v1/messages",
	}, []string{"test-key"})
	provider := &AnthropicProvider{provider: providerCfg, client: server.Client()}

	_, err := provider.CompleteStream(
		context.Background(), "test-key", "claude-test", "",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil, 0, RequestTuning{},
		func(message.StreamDelta) {},
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if got := gotHeaders.Get("x-api-key"); got != "test-key" {
		t.Fatalf("x-api-key = %q, want test-key", got)
	}
	if got := gotHeaders.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q, want empty", got)
	}
	if got := gotHeaders.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %q, want 2023-06-01", got)
	}
}

func TestAnthropicProvider_AuthSchemeBearerUsesAuthorizationHeader(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			"event: message_start",
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}",
			"",
			"event: content_block_start",
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hello\"}}",
			"",
			"event: content_block_delta",
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}",
			"",
			"event: content_block_stop",
			"data: {\"type\":\"content_block_stop\",\"index\":0}",
			"",
			"event: message_delta",
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}",
			"",
			"event: message_stop",
			"data: {\"type\":\"message_stop\"}",
			"",
		}, "\n"))
	}))
	defer server.Close()

	providerCfg := NewProviderConfig("sensenova", config.ProviderConfig{
		Type:       config.ProviderTypeMessages,
		APIURL:     server.URL + "/v1/messages",
		AuthScheme: config.AuthSchemeBearer,
	}, []string{"test-key"})
	provider := &AnthropicProvider{provider: providerCfg, client: server.Client()}

	_, err := provider.CompleteStream(
		context.Background(), "test-key", "glm-5.2", "",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil, 0, RequestTuning{},
		func(message.StreamDelta) {},
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if got := gotHeaders.Get("Authorization"); got != "Bearer test-key" {
		t.Fatalf("Authorization = %q, want Bearer test-key", got)
	}
	if got := gotHeaders.Get("x-api-key"); got != "" {
		t.Fatalf("x-api-key = %q, want empty", got)
	}
	if got := gotHeaders.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %q, want 2023-06-01", got)
	}
}

func TestAnthropicBetaHeaderAdaptiveDoesNotInjectInterleaved(t *testing.T) {
	got := anthropicBetaHeader(AnthropicTuning{ThinkingType: "adaptive"}, 200000, false)
	want := "claude-code-20250219"
	if got != want {
		t.Fatalf("anthropicBetaHeader() = %q, want %q", got, want)
	}
}

func TestAnthropicBetaHeaderEffortOnlyWhenConfigured(t *testing.T) {
	if got := anthropicBetaHeader(AnthropicTuning{}, 200000, false); strings.Contains(got, "effort-2025-11-24") {
		t.Fatalf("anthropicBetaHeader() = %q, should not inject effort without a configured level", got)
	}
	got := anthropicBetaHeader(AnthropicTuning{ThinkingType: "adaptive", ThinkingEffort: "high"}, 200000, false)
	if !strings.Contains(got, "effort-2025-11-24") {
		t.Fatalf("anthropicBetaHeader() = %q, want effort beta when ThinkingEffort is set", got)
	}
}

func TestAnthropicBetaHeaderDoesNotDefaultStructuredOutputs(t *testing.T) {
	got := anthropicBetaHeader(AnthropicTuning{}, 200000, false)
	if strings.Contains(got, "structured-outputs-2025-12-15") {
		t.Fatalf("anthropicBetaHeader() = %q, should not inject structured outputs without output_format", got)
	}
}

func TestAnthropicBetaHeaderContext1MOnlyForMillionTokenModels(t *testing.T) {
	// Below the 1M window: no context-1m beta.
	if got := anthropicBetaHeader(AnthropicTuning{}, 200000, false); strings.Contains(got, "context-1m-2025-08-07") {
		t.Fatalf("anthropicBetaHeader(200K) = %q, should not inject context-1m", got)
	}
	// Exactly 1M: opt in.
	got := anthropicBetaHeader(AnthropicTuning{}, 1000000, false)
	if !strings.Contains(got, "context-1m-2025-08-07") {
		t.Fatalf("anthropicBetaHeader(1M) = %q, want context-1m", got)
	}
	// Unknown/zero limit: stay conservative and omit it.
	if got := anthropicBetaHeader(AnthropicTuning{}, 0, false); strings.Contains(got, "context-1m-2025-08-07") {
		t.Fatalf("anthropicBetaHeader(0) = %q, should not inject context-1m", got)
	}
}

func TestBuildAnthropicThinking(t *testing.T) {
	tests := []struct {
		name string
		in   AnthropicTuning
		want *anthropicThinking
	}{
		{
			name: "budget without explicit type is ignored",
			in:   AnthropicTuning{ThinkingBudget: 2048},
			want: nil,
		},
		{
			name: "adaptive includes display but no budget",
			in:   AnthropicTuning{ThinkingType: "adaptive", ThinkingDisplay: "omitted"},
			want: &anthropicThinking{Type: "adaptive", Display: "omitted"},
		},
		{
			name: "disabled only carries type",
			in:   AnthropicTuning{ThinkingType: "disabled"},
			want: &anthropicThinking{Type: "disabled"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildAnthropicThinking(tc.in)
			if !reflectDeepEqualAnthropicThinking(got, tc.want) {
				t.Fatalf("buildAnthropicThinking(%+v) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildAnthropicOutputConfig(t *testing.T) {
	got := buildAnthropicOutputConfig(AnthropicTuning{ThinkingEffort: "medium"})
	if got == nil || got.Effort != "medium" {
		t.Fatalf("buildAnthropicOutputConfig() = %#v, want effort medium", got)
	}
	if got := buildAnthropicOutputConfig(AnthropicTuning{}); got != nil {
		t.Fatalf("buildAnthropicOutputConfig() = %#v, want nil", got)
	}
}

func TestApplyPromptCachingAutoSetsTopLevelCacheControl(t *testing.T) {
	req := &anthropicRequest{}
	if err := applyPromptCaching(AnthropicTuning{PromptCacheMode: "auto", PromptCacheTTL: "1h"}, req); err != nil {
		t.Fatalf("applyPromptCaching: %v", err)
	}
	if req.CacheControl == nil || req.CacheControl.Type != "ephemeral" || req.CacheControl.TTL != "1h" {
		t.Fatalf("cache_control = %#v, want ephemeral ttl=1h", req.CacheControl)
	}
}

func countCacheControls(messages []anthropicMessage) int {
	total := 0
	for _, msg := range messages {
		blocks, ok := msg.Content.([]anthropicContent)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.CacheControl != nil {
				total++
			}
		}
	}
	return total
}

func cacheControlRoles(messages []anthropicMessage) []int {
	var idxs []int
	for i, msg := range messages {
		blocks, ok := msg.Content.([]anthropicContent)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.CacheControl != nil {
				idxs = append(idxs, i)
				break
			}
		}
	}
	return idxs
}

func cacheControlBlockTexts(messages []anthropicMessage) []string {
	var texts []string
	for _, msg := range messages {
		blocks, ok := msg.Content.([]anthropicContent)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.CacheControl != nil {
				texts = append(texts, b.Text)
			}
		}
	}
	return texts
}

func TestResolveAnthropicCacheBoundaryAfterUserMessageMerging(t *testing.T) {
	msgs := []message.Message{
		{Role: "user", Content: "session reminder"},
		{Role: "user", Content: "turn overlay"},
		{Role: "user", Content: "stable-prefix-end"},
		{Role: "assistant", Content: "old assistant"},
		{Role: "user", Content: "last user"},
	}
	apiMessages, messageMap := convertMessagesWithMap(msgs)
	boundary := resolveAnthropicCacheBoundary(AnthropicCacheBoundary{MessageIndex: 2, Valid: true}, messageMap)
	if !boundary.Valid || boundary.MessageIndex != 0 || boundary.BlockIndex != 2 {
		t.Fatalf("resolved boundary = %+v, want message 0 block 2", boundary)
	}

	system := []anthropicContent{{Type: "text", Text: "system"}}
	applyCacheBreakpoints(system, apiMessages, boundary, AnthropicCacheBoundary{}, "", 0)
	texts := cacheControlBlockTexts(apiMessages)
	if len(texts) == 0 || texts[0] != "stable-prefix-end" {
		t.Fatalf("cache_control texts = %#v, want boundary block first", texts)
	}
}

func TestResolveAnthropicCacheBoundaryAfterToolResultMerging(t *testing.T) {
	msgs := []message.Message{
		{Role: "assistant", Content: "call", ToolCalls: []message.ToolCall{{ID: "call-1", Name: "read", Args: json.RawMessage(`{}`)}}},
		{Role: "tool", ToolCallID: "call-1", Content: "first tool"},
		{Role: "tool", ToolCallID: "call-2", Content: "stable tool"},
		{Role: "assistant", Content: "done"},
	}
	_, messageMap := convertMessagesWithMap(msgs)
	boundary := resolveAnthropicCacheBoundary(AnthropicCacheBoundary{MessageIndex: 2, Valid: true}, messageMap)
	if !boundary.Valid || boundary.MessageIndex != 1 || boundary.BlockIndex != 1 {
		t.Fatalf("resolved tool boundary = %+v, want message 1 block 1", boundary)
	}
}

func TestApplyCacheBreakpointsPrioritizesStablePrefixBoundary(t *testing.T) {
	system := []anthropicContent{{Type: "text", Text: "system"}}
	messages := []anthropicMessage{
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "frozen-prefix-end"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "old-assistant"}}},
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "older-tail-user"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "last-assistant"}}},
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "last-user"}}},
	}

	applyCacheBreakpoints(system, messages, AnthropicCacheBoundary{MessageIndex: 0, Valid: true}, AnthropicCacheBoundary{}, "", 0)

	if system[len(system)-1].CacheControl == nil {
		t.Fatalf("expected system[-1] cache_control")
	}
	idxs := cacheControlRoles(messages)
	// Boundary (index 0), last user (index 4), and last assistant (index 3) are
	// the three message breakpoints, replacing the older tail user marker.
	want := map[int]bool{0: true, 3: true, 4: true}
	for _, i := range idxs {
		if !want[i] {
			t.Fatalf("unexpected cache_control at message %d (have %v)", i, idxs)
		}
	}
	if len(idxs) != len(want) {
		t.Fatalf("expected %d message breakpoints, got %d (%v)", len(want), len(idxs), idxs)
	}
	if total := 1 + countCacheControls(messages); total != 4 {
		t.Fatalf("expected 4 total breakpoints, got %d", total)
	}
}

func TestApplyCacheBreakpointsFallsBackToTailWhenNoBoundary(t *testing.T) {
	system := []anthropicContent{{Type: "text", Text: "system"}}
	messages := []anthropicMessage{
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "u1"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "a1"}}},
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "last-user"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "last-assistant"}}},
	}

	applyCacheBreakpoints(system, messages, AnthropicCacheBoundary{}, AnthropicCacheBoundary{}, "", 0)

	if system[len(system)-1].CacheControl == nil {
		t.Fatalf("expected system[-1] cache_control")
	}
	idxs := cacheControlRoles(messages)
	want := map[int]bool{2: true, 3: true}
	for _, i := range idxs {
		if !want[i] {
			t.Fatalf("unexpected cache_control at message %d (have %v)", i, idxs)
		}
	}
	if len(idxs) != len(want) {
		t.Fatalf("expected last user + last assistant breakpoints, got %v", idxs)
	}
}

func TestApplyCacheBreakpointsRespectsFourBreakpointLimitWithCachedTools(t *testing.T) {
	system := []anthropicContent{{Type: "text", Text: "system"}}
	messages := []anthropicMessage{
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "boundary"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "assistant"}}},
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "last-user"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "last-assistant"}}},
	}

	// One tool breakpoint already placed; only three message/system slots remain.
	applyCacheBreakpoints(system, messages, AnthropicCacheBoundary{MessageIndex: 0, Valid: true}, AnthropicCacheBoundary{}, "", 1)

	total := 0
	if system[len(system)-1].CacheControl != nil {
		total++
	}
	total += countCacheControls(messages)
	if total != 3 {
		t.Fatalf("expected 3 remaining breakpoints after one tool breakpoint, got %d", total)
	}
}

func TestApplyCacheBreakpointsSkipsAlreadyMarkedBlocks(t *testing.T) {
	system := []anthropicContent{{Type: "text", Text: "system", CacheControl: &anthropicCacheCtrl{Type: "ephemeral"}}}
	messages := []anthropicMessage{
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "boundary", CacheControl: &anthropicCacheCtrl{Type: "ephemeral"}}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "last-assistant"}}},
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "last-user"}}},
	}

	applyCacheBreakpoints(system, messages, AnthropicCacheBoundary{MessageIndex: 0, Valid: true}, AnthropicCacheBoundary{}, "", 0)

	if got := countCacheControls(messages); got != 3 {
		t.Fatalf("expected 3 marked message blocks (boundary reused + assistant + user), got %d", got)
	}
}

// TestApplyCacheBreakpointsAppliesConfiguredTTL pins that a configured
// prompt_cache.ttl reaches every explicit breakpoint. Previously only the tools
// breakpoint carried the TTL, so system/message breakpoints silently fell back
// to the 5-minute default in the default explicit mode.
func TestApplyCacheBreakpointsAppliesConfiguredTTL(t *testing.T) {
	system := []anthropicContent{{Type: "text", Text: "system"}}
	messages := []anthropicMessage{
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "frozen-prefix-end"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "last-assistant"}}},
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "last-user"}}},
	}

	applyCacheBreakpoints(system, messages, AnthropicCacheBoundary{MessageIndex: 0, Valid: true}, AnthropicCacheBoundary{}, "1h", 0)

	if got := system[len(system)-1].CacheControl; got == nil || got.TTL != "1h" {
		t.Fatalf("system cache_control = %+v, want ttl 1h", got)
	}
	marked := 0
	for _, msg := range messages {
		blocks, ok := msg.Content.([]anthropicContent)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.CacheControl == nil {
				continue
			}
			marked++
			if b.CacheControl.TTL != "1h" {
				t.Fatalf("block %q cache_control = %+v, want ttl 1h", b.Text, b.CacheControl)
			}
		}
	}
	if marked != 3 {
		t.Fatalf("marked message blocks = %d, want 3", marked)
	}
}

// TestApplyCacheBreakpointsPutsNewestBreakpointOnDurableTail pins that the
// newest breakpoint lands on the last durable message rather than on a trailing
// request-scoped overlay, whose bytes are gone next request and would make the
// cache entry unreadable.
func TestApplyCacheBreakpointsPutsNewestBreakpointOnDurableTail(t *testing.T) {
	system := []anthropicContent{{Type: "text", Text: "system"}}
	messages := []anthropicMessage{
		{Role: "user", Content: []anthropicContent{{Type: "text", Text: "u1"}}},
		{Role: "assistant", Content: []anthropicContent{{Type: "text", Text: "last-assistant"}}},
		{Role: "user", Content: []anthropicContent{
			{Type: "text", Text: "durable-tail"},
			{Type: "text", Text: "transient-overlay"},
		}},
	}

	latest := AnthropicCacheBoundary{MessageIndex: 2, BlockIndex: 0, Valid: true}
	applyCacheBreakpoints(system, messages, AnthropicCacheBoundary{}, latest, "", 0)

	texts := cacheControlBlockTexts(messages)
	for _, text := range texts {
		if text == "transient-overlay" {
			t.Fatalf("newest breakpoint landed on the transient overlay (marked: %v)", texts)
		}
	}
	if !slices.Contains(texts, "durable-tail") {
		t.Fatalf("expected a breakpoint on the durable tail block, marked: %v", texts)
	}
}

func TestNormalizeAnthropicPromptCacheTTL(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: ""},
		{in: "5m", want: ""},
		{in: " 1h ", want: "1h"},
		{in: "1h", want: "1h"},
		{in: "10m", wantErr: true},
		{in: "3600", wantErr: true},
	} {
		got, err := normalizeAnthropicPromptCacheTTL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("normalizeAnthropicPromptCacheTTL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("normalizeAnthropicPromptCacheTTL(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("normalizeAnthropicPromptCacheTTL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestConvertToolsWithCacheMarksLastToolInExplicitMode(t *testing.T) {
	tools := []message.ToolDefinition{
		{Name: "a", Description: "A", InputSchema: map[string]any{"type": "object"}},
		{Name: "b", Description: "B", InputSchema: map[string]any{"type": "object"}},
	}
	got := convertToolsWithCache(tools, AnthropicTuning{PromptCacheMode: "explicit", CacheTools: true, PromptCacheTTL: "1h"})
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].CacheControl != nil {
		t.Fatalf("first tool cache_control = %#v, want nil", got[0].CacheControl)
	}
	if got[1].CacheControl == nil || got[1].CacheControl.Type != "ephemeral" || got[1].CacheControl.TTL != "1h" {
		t.Fatalf("last tool cache_control = %#v, want ephemeral ttl=1h", got[1].CacheControl)
	}
}

func TestConvertToolsWithCacheStableAcrossRegistryConstructionOrder(t *testing.T) {
	regA := toolpkg.NewRegistry()
	regA.Register(toolpkg.GlobTool{})
	regA.Register(toolpkg.ReadTool{})

	regB := toolpkg.NewRegistry()
	regB.Register(toolpkg.ReadTool{})
	regB.Register(toolpkg.GlobTool{})

	defsA := regA.ListDefinitions()
	defsB := regB.ListDefinitions()
	// Registry.ListTools() sorts by name, so registration order doesn't affect output
	if !reflect.DeepEqual(defsA, defsB) {
		t.Fatalf("registry definitions should be stable across construction order:\nA=%#v\nB=%#v", defsA, defsB)
	}

	gotA := convertToolsWithCache(defsA, AnthropicTuning{PromptCacheMode: "explicit", CacheTools: true, PromptCacheTTL: "1h"})
	gotB := convertToolsWithCache(defsB, AnthropicTuning{PromptCacheMode: "explicit", CacheTools: true, PromptCacheTTL: "1h"})
	if !reflect.DeepEqual(gotA, gotB) {
		t.Fatalf("convertToolsWithCache should be stable across registry construction order:\nA=%#v\nB=%#v", gotA, gotB)
	}
	if len(gotA) != len(defsA) || gotA[len(gotA)-1].CacheControl == nil {
		t.Fatalf("expected last tool cache marker to be preserved, got %#v", gotA)
	}
}

func TestConvertToolsWithCache_PreservesInputOrderAndCachesLast(t *testing.T) {
	// convertToolsWithCache no longer sorts; it preserves input order from Registry
	tools := []message.ToolDefinition{
		{Name: "read", Description: "read files", InputSchema: map[string]any{"type": "object"}},
		{Name: "write", Description: "write files", InputSchema: map[string]any{"type": "object"}},
	}
	got := convertToolsWithCache(tools, AnthropicTuning{PromptCacheMode: "explicit", CacheTools: true, PromptCacheTTL: "1h"})
	if len(got) != 2 || got[0].Name != "read" || got[1].Name != "write" {
		t.Fatalf("expected tools in input order: %#v", got)
	}
	if got[0].CacheControl != nil || got[1].CacheControl == nil {
		t.Fatalf("cache_control should be on the last tool: %#v", got)
	}
}

func TestAnthropicCompleteStreamAppliesDefaultTransportHeaders(t *testing.T) {
	t.Setenv("CHORD_CONFIG_HOME", "/tmp/chord-config")
	t.Setenv("USER", "tester")

	type capturedRequest struct {
		Header http.Header
		Body   anthropicRequest
	}

	var captured capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.Header = r.Header.Clone()
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured.Body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{
		Type:      config.ProviderTypeMessages,
		APIURL:    srv.URL,
		UserAgent: "ProviderUA/1.0",
	}, []string{"test-key"})

	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ThinkingType: "enabled", ThinkingBudget: 1024}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}

	if got := captured.Header.Get("anthropic-beta"); got != "claude-code-20250219,interleaved-thinking-2025-05-14" {
		t.Fatalf("anthropic-beta = %q", got)
	}
	if got := captured.Header.Get("User-Agent"); got != "ProviderUA/1.0" {
		t.Fatalf("User-Agent = %q, want ProviderUA/1.0", got)
	}
	if captured.Body.Metadata == nil || captured.Body.Metadata.UserID == "" {
		t.Fatalf("expected metadata.user_id to be present, got %#v", captured.Body.Metadata)
	}
	if len(captured.Body.System) != 1 {
		t.Fatalf("expected 1 system block, got %d", len(captured.Body.System))
	}
	if got := captured.Body.System[0].Text; got != "base system prompt" {
		t.Fatalf("system block text = %q", got)
	}
}

func TestAnthropicCompleteStreamEncodesAdaptiveThinkingAndAutoCache(t *testing.T) {
	type capturedRequest struct {
		Header http.Header
		Body   anthropicRequest
	}

	var captured capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.Header = r.Header.Clone()
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured.Body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	tools := []message.ToolDefinition{{Name: "search", Description: "Search", InputSchema: map[string]any{"type": "object"}}}
	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		tools,
		2048,
		RequestTuning{Anthropic: AnthropicTuning{
			ThinkingType:    "adaptive",
			ThinkingEffort:  "medium",
			ThinkingDisplay: "omitted",
			PromptCacheMode: "auto",
			PromptCacheTTL:  "1h",
			CacheTools:      true,
		}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}

	if got := captured.Header.Get("anthropic-beta"); got != "claude-code-20250219,effort-2025-11-24" {
		t.Fatalf("anthropic-beta = %q, want default Claude Code betas in adaptive mode", got)
	}
	if captured.Body.Thinking == nil || captured.Body.Thinking.Type != "adaptive" || captured.Body.Thinking.Display != "omitted" || captured.Body.Thinking.BudgetTokens != 0 {
		t.Fatalf("thinking = %#v, want adaptive omitted without budget", captured.Body.Thinking)
	}
	if captured.Body.OutputConfig == nil || captured.Body.OutputConfig.Effort != "medium" {
		t.Fatalf("output_config = %#v, want effort=medium", captured.Body.OutputConfig)
	}
	if captured.Body.CacheControl == nil || captured.Body.CacheControl.Type != "ephemeral" || captured.Body.CacheControl.TTL != "1h" {
		t.Fatalf("cache_control = %#v, want ephemeral ttl=1h", captured.Body.CacheControl)
	}
	if len(captured.Body.Tools) != 1 {
		t.Fatalf("tools len = %d, want 1", len(captured.Body.Tools))
	}
	if captured.Body.Tools[0].CacheControl != nil {
		t.Fatalf("tool cache_control = %#v, want nil in auto mode", captured.Body.Tools[0].CacheControl)
	}
}

func TestAnthropicCompleteStreamAppliesRequestOverrides(t *testing.T) {
	var gotHeaders http.Header
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	custom := "custom"
	provider := NewProviderConfig("compatible", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
		Compat: &config.ProviderCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
			Body:    map[string]any{"output_config": map[string]any{"effort": "max"}},
			Headers: map[string]*string{"anthropic-beta": nil, "x-custom": &custom},
		}},
	}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	_, err = anthropicProvider.CompleteStream(context.Background(), "test-key", "compatible-model", "", []message.Message{{Role: "user", Content: "hello"}}, nil, 128, RequestTuning{Anthropic: AnthropicTuning{ThinkingType: "adaptive"}}, func(message.StreamDelta) {})
	if err == nil {
		t.Fatal("expected forced server error")
	}

	if got := gotHeaders.Get("anthropic-beta"); got != "" {
		t.Fatalf("anthropic-beta = %q, want removed", got)
	}
	if got := gotHeaders.Get("x-custom"); got != "custom" {
		t.Fatalf("x-custom = %q, want custom", got)
	}
	outputConfig, ok := gotBody["output_config"].(map[string]any)
	if !ok || outputConfig["effort"] != "max" {
		t.Fatalf("output_config = %#v, want effort=max", gotBody["output_config"])
	}
}

func TestAnthropicCompleteStreamEncodesToolChoiceAndTemperature(t *testing.T) {
	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	temperature := 0.2
	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		[]message.ToolDefinition{{Name: "done", Description: "Finish", InputSchema: map[string]any{"type": "object"}}},
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ToolChoice: "required", Temperature: &temperature}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}

	if captured.ToolChoice == nil || captured.ToolChoice.Type != "any" {
		t.Fatalf("tool_choice = %#v, want type=any", captured.ToolChoice)
	}
	if captured.Temperature == nil || *captured.Temperature != temperature {
		t.Fatalf("temperature = %#v, want %v", captured.Temperature, temperature)
	}
}

func TestAnthropicCompleteStreamOmitsTemperatureWhenThinkingEnabled(t *testing.T) {
	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	temperature := 0.2
	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ThinkingType: "enabled", ThinkingBudget: 1024, Temperature: &temperature}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if captured.Temperature != nil {
		t.Fatalf("temperature = %#v, want omitted when thinking is enabled", captured.Temperature)
	}
}

func TestAnthropicCompleteStreamOmitsForcedToolChoiceWhenThinkingEnabled(t *testing.T) {
	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		[]message.ToolDefinition{{Name: "done", Description: "Finish", InputSchema: map[string]any{"type": "object"}}},
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ThinkingType: "enabled", ThinkingBudget: 1024, ToolChoice: "required"}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if captured.ToolChoice != nil {
		t.Fatalf("tool_choice = %#v, want omitted when thinking is enabled (forced any is rejected by Anthropic)", captured.ToolChoice)
	}
}

func TestAnthropicCompleteStreamKeepsAutoToolChoiceWhenThinkingEnabled(t *testing.T) {
	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		[]message.ToolDefinition{{Name: "done", Description: "Finish", InputSchema: map[string]any{"type": "object"}}},
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ThinkingType: "enabled", ThinkingBudget: 1024, ToolChoice: "auto"}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if captured.ToolChoice == nil || captured.ToolChoice.Type != "auto" {
		t.Fatalf("tool_choice = %#v, want type=auto preserved when thinking is enabled", captured.ToolChoice)
	}
}

func TestAnthropicCompleteStreamOmitsForcedToolChoiceWhenAutoOnly(t *testing.T) {
	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
		Models: map[string]config.ModelConfig{
			"claude-sonnet": {
				Compat: &config.ModelCompatConfig{
					ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{AutoOnly: new(true)},
				},
			},
		},
	}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		[]message.ToolDefinition{{Name: "done", Description: "Finish", InputSchema: map[string]any{"type": "object"}}},
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ToolChoice: "required"}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if captured.ToolChoice != nil {
		t.Fatalf("tool_choice = %#v, want omitted when forced choice is disabled", captured.ToolChoice)
	}
}

func TestAnthropicCompleteStreamSetsDefaultUserAgent(t *testing.T) {
	var gotUserAgent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUserAgent = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	_, err = anthropicProvider.CompleteStream(context.Background(), "test-key", "claude-sonnet", "", []message.Message{{Role: "user", Content: "hello"}}, nil, 2048, RequestTuning{}, func(message.StreamDelta) {})
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if gotUserAgent != defaultLLMUserAgent() {
		t.Fatalf("User-Agent = %q, want %q", gotUserAgent, defaultLLMUserAgent())
	}
}

func TestAnthropicCompleteStreamSetsProviderUserAgentAndDefaultMetadata(t *testing.T) {
	t.Setenv("CHORD_CONFIG_HOME", "/tmp/chord-config")
	t.Setenv("USER", "tester")

	type capturedRequest struct {
		Header http.Header
		Body   anthropicRequest
	}

	var captured capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.Header = r.Header.Clone()
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured.Body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{
		Type:      config.ProviderTypeMessages,
		APIURL:    srv.URL,
		UserAgent: "ProviderUA/1.0",
	}, []string{"test-key"})

	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		2048,
		RequestTuning{},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}

	if got := captured.Header.Get("anthropic-beta"); got != "claude-code-20250219" {
		t.Fatalf("anthropic-beta = %q, want default Claude Code betas", got)
	}
	if got := captured.Header.Get("User-Agent"); got != "ProviderUA/1.0" {
		t.Fatalf("User-Agent = %q, want ProviderUA/1.0", got)
	}
	if captured.Body.Metadata == nil || captured.Body.Metadata.UserID == "" {
		t.Fatalf("expected metadata.user_id to be present by default, got %#v", captured.Body.Metadata)
	}
	// Now always returns JSON format
	if !strings.HasPrefix(captured.Body.Metadata.UserID, `{"device_id":"chord_`) {
		t.Fatalf("metadata.user_id = %q, want JSON format with chord_ device_id", captured.Body.Metadata.UserID)
	}
	if len(captured.Body.System) != 1 || captured.Body.System[0].Text != "base system prompt" {
		t.Fatalf("unexpected system block: %#v", captured.Body.System)
	}
}

func TestAnthropicCompleteStreamInjectsContext1MForMillionTokenModel(t *testing.T) {
	t.Setenv("CHORD_CONFIG_HOME", "/tmp/chord-config")
	t.Setenv("USER", "tester")

	var captured http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		defer r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
		Models: map[string]config.ModelConfig{
			"claude-sonnet-1m": {Limit: config.ModelLimit{Context: 1000000}},
			"claude-sonnet-2h": {Limit: config.ModelLimit{Context: 200000}},
		},
	}, []string{"test-key"})

	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	send := func(model string) string {
		_, _ = anthropicProvider.CompleteStream(
			context.Background(),
			"test-key",
			model,
			"sys",
			[]message.Message{{Role: "user", Content: "hello"}},
			nil,
			2048,
			RequestTuning{},
			func(message.StreamDelta) {},
		)
		return captured.Get("anthropic-beta")
	}

	if got := send("claude-sonnet-1m"); !strings.Contains(got, "context-1m-2025-08-07") {
		t.Fatalf("1M model anthropic-beta = %q, want context-1m present", got)
	}
	if got := send("claude-sonnet-2h"); strings.Contains(got, "context-1m-2025-08-07") {
		t.Fatalf("200K model anthropic-beta = %q, want context-1m absent", got)
	}
}

func TestAnthropicCompleteStreamDefaultsMetadata(t *testing.T) {
	t.Setenv("CHORD_CONFIG_HOME", "/tmp/chord-config")
	t.Setenv("USER", "tester")

	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
	}, []string{"test-key"})

	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"claude-sonnet",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		2048,
		RequestTuning{},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if captured.Metadata == nil || captured.Metadata.UserID == "" {
		t.Fatalf("expected metadata.user_id to be present by default, got %#v", captured.Metadata)
	}
}

func TestAnthropicCompleteStreamReplaysThinkingBlocksInAssistantHistory(t *testing.T) {
	type capturedMessage struct {
		Role    string             `json:"role"`
		Content []anthropicContent `json:"content"`
	}

	var captured struct {
		Messages []capturedMessage `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("deepseek", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"deepseek-v4-pro",
		"base system prompt",
		[]message.Message{
			{Role: "user", Content: "hi"},
			{
				Role:           "assistant",
				ThinkingBlocks: []message.ThinkingBlock{{Thinking: "analyzing", Signature: "sig-1"}},
				ToolCalls:      []message.ToolCall{{ID: "toolu_1", Name: "Shell", Args: json.RawMessage(`{"command":"pwd"}`)}},
			},
			{Role: "tool", ToolCallID: "toolu_1", Content: "/tmp\n"},
		},
		nil,
		2048,
		RequestTuning{},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if len(captured.Messages) < 2 {
		t.Fatalf("captured messages = %#v, want assistant history present", captured.Messages)
	}
	assistant := captured.Messages[1]
	blocks := assistant.Content
	if len(blocks) < 2 {
		t.Fatalf("assistant content blocks = %#v, want thinking + tool_use", blocks)
	}
	if blocks[0].Type != "thinking" || blocks[0].Thinking != "analyzing" || blocks[0].Signature != "sig-1" {
		t.Fatalf("first assistant block = %#v, want replayed thinking block", blocks[0])
	}
	if blocks[1].Type != "tool_use" || blocks[1].ID != "toolu_1" {
		t.Fatalf("second assistant block = %#v, want tool_use", blocks[1])
	}
}

func TestConvertMessagesReplaysUnsignedThinkingWithoutSignature(t *testing.T) {
	converted, _ := convertMessagesWithMap([]message.Message{{
		Role:           message.RoleAssistant,
		ThinkingBlocks: []message.ThinkingBlock{{Thinking: "provider-visible reasoning"}},
		ToolCalls:      []message.ToolCall{{ID: "call-1", Name: "read", Args: json.RawMessage(`{}`)}},
	}})
	if len(converted) != 1 {
		t.Fatalf("converted = %#v", converted)
	}
	blocks, ok := converted[0].Content.([]anthropicContent)
	if !ok || len(blocks) != 2 {
		t.Fatalf("blocks = %#v", converted[0].Content)
	}
	if blocks[0].Type != "thinking" || blocks[0].Thinking != "provider-visible reasoning" || blocks[0].Signature != "" {
		t.Fatalf("unsigned thinking block = %#v", blocks[0])
	}
	if blocks[1].Type != "tool_use" || blocks[1].ID != "call-1" {
		t.Fatalf("tool block = %#v", blocks[1])
	}

	convertedNoReplay, _ := convertMessagesWithMap([]message.Message{{
		Role:           message.RoleAssistant,
		ThinkingBlocks: []message.ThinkingBlock{{}},
		ToolCalls:      []message.ToolCall{{ID: "call-1", Name: "read", Args: json.RawMessage(`{}`)}},
	}})
	if len(convertedNoReplay) != 1 {
		t.Fatalf("empty thinking should be skipped: %#v", convertedNoReplay)
	}
	noReplayBlocks, ok := convertedNoReplay[0].Content.([]anthropicContent)
	if !ok || len(noReplayBlocks) != 1 || noReplayBlocks[0].Type != "tool_use" {
		t.Fatalf("empty thinking assistant blocks = %#v", convertedNoReplay[0].Content)
	}
}

func TestParseSSEStreamAggregatesAnthropicCacheUsage(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":100,\"output_tokens\":0,\"cache_read_input_tokens\":7,\"cache_creation\":{\"ephemeral_5m_input_tokens\":11,\"ephemeral_1h_input_tokens\":13}}}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hello\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":0}",
		"",
		"event: message_delta",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":23}}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if resp == nil || resp.Usage == nil {
		t.Fatalf("resp/usage = %#v, want non-nil", resp)
	}
	if got := resp.Usage.InputTokens; got != 100 {
		t.Fatalf("InputTokens = %d, want raw provider input 100", got)
	}
	if got := resp.Usage.OutputTokens; got != 23 {
		t.Fatalf("OutputTokens = %d, want 23", got)
	}
	if got := resp.Usage.CacheReadTokens; got != 7 {
		t.Fatalf("CacheReadTokens = %d, want 7", got)
	}
	if got := resp.Usage.CacheWriteTokens; got != 24 {
		t.Fatalf("CacheWriteTokens = %d, want 24", got)
	}
	if got := resp.Usage.CacheWrite1hTokens; got != 13 {
		t.Fatalf("CacheWrite1hTokens = %d, want 13", got)
	}
}

func TestParseSSEStreamErrorEventAfterTextReturnsAPIError(t *testing.T) {
	stream := strings.Join([]string{
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial "}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"text"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"upstream_error","code":"upstream_connection_error","message":"Upstream response stream was interrupted"}}`,
		"",
	}, "\n")
	_, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Code != "upstream_connection_error" {
		t.Fatalf("err = %T %v, want provider API error (partial stays on screen, no rollback)", err, err)
	}
}

func TestParseSSEStreamPreservesStatuslessMessagesError(t *testing.T) {
	stream := strings.Join([]string{
		"event: error",
		`data: {"type":"error","error":{"type":"future_messages_error","code":"future_unknown_v7","message":"HTTP 400 - upstream failed","param":"messages"}}`,
		"",
	}, "\n")

	_, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		t.Fatalf("err = %T %v, want *APIError", err, err)
	}
	if apiErr.Origin != APIErrorOriginSSEEvent || apiErr.StatusCode != 0 || apiErr.Type != "future_messages_error" || apiErr.Code != "future_unknown_v7" || apiErr.Param != "messages" {
		t.Fatalf("apiErr = %+v, want status-less Messages SSE fields", apiErr)
	}
	if !isRetriable(err) {
		t.Fatalf("unknown Messages SSE error should remain retryable: %v", err)
	}
}

func TestParseSSEStreamSkipsToolUseWithEmptyName(t *testing.T) {
	stream := strings.Join([]string{
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_empty\",\"name\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":0}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_read\",\"name\":\"read\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":1}",
		"",
		"event: message_delta",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want one valid call", resp.ToolCalls)
	}
	if resp.ToolCalls[0].ID != "toolu_read" || resp.ToolCalls[0].Name != "read" {
		t.Fatalf("tool call = %#v, want read", resp.ToolCalls[0])
	}
}

func TestParseSSEStreamDoesNotEmitStartOrDeltaForEmptyNameToolUse(t *testing.T) {
	stream := strings.Join([]string{
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_empty\",\"name\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":0}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_read\",\"name\":\"read\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":1}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	var starts, deltas, ends []message.ToolCallDelta
	_, err := parseSSEStream(strings.NewReader(stream), func(delta message.StreamDelta) {
		if delta.ToolCall == nil {
			return
		}
		switch delta.Type {
		case message.StreamDeltaToolUseStart:
			starts = append(starts, *delta.ToolCall)
		case message.StreamDeltaToolUseDelta:
			deltas = append(deltas, *delta.ToolCall)
		case message.StreamDeltaToolUseEnd:
			ends = append(ends, *delta.ToolCall)
		}
	}, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	// The empty-name block must emit no start/delta/end; only the valid read tool does.
	if len(starts) != 1 || starts[0].Name != "read" {
		t.Fatalf("tool_use_start callbacks = %+v, want one read start", starts)
	}
	if len(ends) != 1 || ends[0].Name != "read" {
		t.Fatalf("tool_use_end callbacks = %+v, want one read end", ends)
	}
	for _, d := range deltas {
		if d.Name != "read" {
			t.Fatalf("tool_use_delta callback for non-read tool: %+v", d)
		}
	}
}

func TestParseSSEStreamDoesNotEmitToolEndForMalformedEOFToolUse(t *testing.T) {
	stream := strings.Join([]string{
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_empty\",\"name\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}",
		"",
	}, "\n")

	var toolEnds int
	_, _ = parseSSEStream(strings.NewReader(stream), func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaToolUseEnd {
			toolEnds++
		}
	}, nil, false, false)
	if toolEnds != 0 {
		t.Fatalf("tool_use_end callbacks = %d, want 0", toolEnds)
	}
}

// TestParseSSEStreamAdoptsMessageDeltaInputUsage covers Anthropic-compatible
// gateways (e.g. ModelGate) that report input/cache usage only in message_delta
// and send input_tokens=0 in message_start.
func TestParseSSEStreamAdoptsMessageDeltaInputUsage(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hello\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":0}",
		"",
		"event: message_delta",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":90,\"output_tokens\":27,\"cache_read_input_tokens\":768,\"cache_creation_input_tokens\":0}}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if resp == nil || resp.Usage == nil {
		t.Fatalf("resp/usage = %#v, want non-nil", resp)
	}
	if got := resp.Usage.InputTokens; got != 90 {
		t.Fatalf("InputTokens = %d, want raw provider input 90", got)
	}
	if got := resp.Usage.OutputTokens; got != 27 {
		t.Fatalf("OutputTokens = %d, want 27", got)
	}
	if got := resp.Usage.CacheReadTokens; got != 768 {
		t.Fatalf("CacheReadTokens = %d, want 768", got)
	}
}

func TestParseSSEStreamMessageDeltaZeroUsageDoesNotClobberStartUsage(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":100,\"output_tokens\":0,\"cache_read_input_tokens\":7,\"cache_creation\":{\"ephemeral_5m_input_tokens\":11,\"ephemeral_1h_input_tokens\":13}}}}",
		"",
		"event: message_delta",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"cache_read_input_tokens\":0,\"cache_creation_input_tokens\":0}}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if resp == nil || resp.Usage == nil {
		t.Fatalf("resp/usage = %#v, want non-nil", resp)
	}
	if got := resp.Usage.InputTokens; got != 100 {
		t.Fatalf("InputTokens = %d, want raw provider input 100", got)
	}
	if got := resp.Usage.CacheReadTokens; got != 7 {
		t.Fatalf("CacheReadTokens = %d, want 7", got)
	}
	if got := resp.Usage.CacheWriteTokens; got != 24 {
		t.Fatalf("CacheWriteTokens = %d, want 24", got)
	}
	if got := resp.Usage.CacheWrite1hTokens; got != 13 {
		t.Fatalf("CacheWrite1hTokens = %d, want 13", got)
	}
}

func TestParseSSEStreamPreservesInitialBlockContent(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","role":"assistant","model":"claude","usage":{"input_tokens":1,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Initial text"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" plus delta"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"Initial thinking"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":" plus delta"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":1}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if resp == nil || resp.Content != "Initial text plus delta" {
		t.Fatalf("Content = %q, want text seeded from the initial block", resp.Content)
	}
	if len(resp.ThinkingBlocks) != 1 || resp.ThinkingBlocks[0].Thinking != "Initial thinking plus delta" {
		t.Fatalf("ThinkingBlocks = %+v, want thinking seeded from the initial block", resp.ThinkingBlocks)
	}
}

func TestParseSSEStreamKeepsInterruptedTextWithoutMessageStop(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err == nil {
		if resp == nil || resp.Content != "hello" || resp.StopReason != "interrupted" {
			t.Fatalf("resp = %#v, want interrupted partial text", resp)
		}
		return
	}
	t.Fatalf("parseSSEStream returned error: %v", err)
}

func TestParseSSEStreamInterruptedTextDropsPartialToolAndThinking(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"visible text\"}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"partial thought\"}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"Read\",\"input\":{}}}",
		"",
	}, "\n")

	var sawToolEnd, sawThinkingEnd bool
	resp, err := parseSSEStream(strings.NewReader(stream), func(delta message.StreamDelta) {
		switch delta.Type {
		case message.StreamDeltaToolUseEnd:
			sawToolEnd = true
		case message.StreamDeltaThinkingEnd:
			sawThinkingEnd = true
		}
	}, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "visible text" || resp.StopReason != "interrupted" {
		t.Fatalf("resp = %#v, want interrupted partial text", resp)
	}
	if len(resp.ToolCalls) != 0 || len(resp.ThinkingBlocks) != 0 || resp.ReasoningContent != "" {
		t.Fatalf("unsafe partial context retained: tool_calls=%#v thinking=%#v reasoning=%q", resp.ToolCalls, resp.ThinkingBlocks, resp.ReasoningContent)
	}
	if sawToolEnd || sawThinkingEnd {
		t.Fatalf("unexpected completion callback for dropped partial blocks: tool_end=%v thinking_end=%v", sawToolEnd, sawThinkingEnd)
	}
}

func TestParseSSEStreamAllowsMaxTokensTruncatedContentWithoutMessageStop(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hello\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" world\"}}",
		"",
		"event: message_delta",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":10}}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if resp == nil || resp.Content != "hello world" || resp.StopReason != "max_tokens" {
		t.Fatalf("resp = %#v, want truncated content seeded from the initial block", resp)
	}
}

func TestParseSSEStreamEmitsProgressDeltas(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	var progress []message.StreamProgressDelta
	_, err := parseSSEStream(strings.NewReader(stream), func(delta message.StreamDelta) {
		if delta.Progress != nil {
			progress = append(progress, *delta.Progress)
		}
	}, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if len(progress) == 0 {
		t.Fatal("expected progress deltas")
	}
	if progress[0].Bytes <= 0 || progress[0].Events != 1 {
		t.Fatalf("first progress = %+v, want positive bytes and 1 event", progress[0])
	}
}

func TestStableAnthropicMetadataUserID(t *testing.T) {
	t.Setenv("CHORD_CONFIG_HOME", "/tmp/chord-config")
	t.Setenv("USER", "tester")

	provider := NewProviderConfig("anthropic-main", config.ProviderConfig{Type: config.ProviderTypeMessages}, nil)
	got1 := stableAnthropicMetadataUserIDPayload(provider)
	got2 := stableAnthropicMetadataUserIDPayload(provider)

	if got1 == "" {
		t.Fatal("expected stable metadata user id")
	}
	if got1 != got2 {
		t.Fatalf("expected stable metadata user id, got %q and %q", got1, got2)
	}
	// Always returns JSON format (implicitly enabled like preset: codex)
	if !strings.HasPrefix(got1, `{"device_id":"chord_`) {
		t.Fatalf("expected JSON format with chord_ device_id, got %q", got1)
	}
	if !strings.Contains(got1, `"session_id":"`) {
		t.Fatalf("expected session_id field, got %q", got1)
	}
}

func TestValidateAnthropicTuningRejectsEnabledWithoutBudget(t *testing.T) {
	_, err := validateAnthropicTuning(AnthropicTuning{ThinkingType: "enabled"})
	if err == nil {
		t.Fatal("expected error for enabled thinking without budget")
	}
	if !strings.Contains(err.Error(), "requires thinking.budget > 0") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateAnthropicTuningRejectsAdaptiveBudgetMix(t *testing.T) {
	_, err := validateAnthropicTuning(AnthropicTuning{ThinkingType: "adaptive", ThinkingBudget: 1024})
	if err == nil {
		t.Fatal("expected error for adaptive thinking with budget")
	}
	if !strings.Contains(err.Error(), `does not support thinking.budget`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateAnthropicTuningRejectsEnabledEffortMix(t *testing.T) {
	_, err := validateAnthropicTuning(AnthropicTuning{ThinkingType: "enabled", ThinkingBudget: 1024, ThinkingEffort: "high"})
	if err == nil {
		t.Fatal("expected error for enabled thinking with effort")
	}
	if !strings.Contains(err.Error(), `does not support thinking.effort`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateAnthropicTuningRejectsDisabledDisplayMix(t *testing.T) {
	_, err := validateAnthropicTuning(AnthropicTuning{ThinkingType: "disabled", ThinkingDisplay: "omitted"})
	if err == nil {
		t.Fatal("expected error for disabled thinking with display")
	}
	if !strings.Contains(err.Error(), `does not support thinking.display`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateAnthropicTuningRejectsUnknownPromptCacheMode(t *testing.T) {
	_, err := validateAnthropicTuning(AnthropicTuning{PromptCacheMode: "hybrid"})
	if err == nil {
		t.Fatal("expected error for unsupported prompt_cache.mode")
	}
	if !strings.Contains(err.Error(), "unsupported anthropic prompt_cache.mode") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func reflectDeepEqualAnthropicThinking(a, b *anthropicThinking) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Type == b.Type && a.BudgetTokens == b.BudgetTokens && a.Display == b.Display
}

func TestParseSSEStreamParsesThinkingTokens(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude\",\"usage\":{\"input_tokens\":100,\"output_tokens\":0}}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"Let me think...\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":0}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Answer\"}}",
		"",
		"event: content_block_stop",
		"data: {\"type\":\"content_block_stop\",\"index\":1}",
		"",
		"event: message_delta",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":50,\"thinking_tokens\":377}}",
		"",
		"event: message_stop",
		"data: {\"type\":\"message_stop\"}",
		"",
	}, "\n")

	resp, err := parseSSEStream(strings.NewReader(stream), nil, nil, false, false)
	if err != nil {
		t.Fatalf("parseSSEStream: %v", err)
	}
	if resp == nil || resp.Usage == nil {
		t.Fatalf("resp/usage = %#v, want non-nil", resp)
	}
	if got := resp.Usage.InputTokens; got != 100 {
		t.Fatalf("InputTokens = %d, want 100", got)
	}
	if got := resp.Usage.OutputTokens; got != 50 {
		t.Fatalf("OutputTokens = %d, want 50", got)
	}
	if got := resp.Usage.ReasoningTokens; got != 377 {
		t.Fatalf("ReasoningTokens = %d, want 377", got)
	}
	if len(resp.ThinkingBlocks) != 1 {
		t.Fatalf("len(ThinkingBlocks) = %d, want 1", len(resp.ThinkingBlocks))
	}
	if resp.ThinkingBlocks[0].Thinking != "Let me think..." {
		t.Fatalf("ThinkingBlocks[0].Thinking = %q, want %q", resp.ThinkingBlocks[0].Thinking, "Let me think...")
	}
}

func TestAnthropicCompleteStreamOmitsToolChoiceWithoutTools(t *testing.T) {
	var captured anthropicRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"forced test error"}}`))
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeMessages, APIURL: srv.URL}, []string{"test-key"})
	anthropicProvider, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	_, err = anthropicProvider.CompleteStream(
		context.Background(),
		"test-key",
		"test-model",
		"base system prompt",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		2048,
		RequestTuning{Anthropic: AnthropicTuning{ToolChoice: "required"}},
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("expected forced server error")
	}
	if captured.ToolChoice != nil {
		t.Fatalf("tool_choice = %#v, want omitted without tools", captured.ToolChoice)
	}
}

func TestParseAnthropicNonStreamResponsePreservesContentAndUsage(t *testing.T) {
	var wireResp anthropicNonStreamResponse
	if err := json.Unmarshal([]byte(`{
		"id":"msg_sample",
		"model":"sample/reported-model",
		"content":[
			{"type":"text","text":"first"},
			{"type":"thinking","thinking":"reasoning","signature":"sig-1"},
			{"type":"redacted_thinking","data":"encrypted"},
			{"type":"text","text":"second"},
			{"type":"tool_use","id":"call-1","name":"read","input":{"path":"README.md"}},
			{"type":"thinking","thinking":"more reasoning","signature":"sig-2"}
		],
		"stop_reason":"tool_use",
		"usage":{
			"input_tokens":90,
			"output_tokens":33,
			"thinking_tokens":8,
			"cache_read_input_tokens":4,
			"cache_creation_input_tokens":5,
			"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":3}
		}
	}`), &wireResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	got := parseAnthropicNonStreamResponse(wireResp)
	if got.ProviderResponseID != "msg_sample" || got.ReportedModel != "sample/reported-model" {
		t.Fatalf("response identity = id %q model %q", got.ProviderResponseID, got.ReportedModel)
	}
	if got.StopReason != "tool_use" {
		t.Fatalf("StopReason = %q, want tool_use", got.StopReason)
	}
	if got.Content != "first\nsecond" {
		t.Fatalf("Content = %q, want text blocks in order", got.Content)
	}
	if len(got.ThinkingBlocks) != 3 {
		t.Fatalf("ThinkingBlocks = %#v, want thinking, redacted thinking, thinking", got.ThinkingBlocks)
	}
	if got.ThinkingBlocks[0] != (message.ThinkingBlock{Thinking: "reasoning", Signature: "sig-1"}) ||
		got.ThinkingBlocks[1] != (message.ThinkingBlock{Data: "encrypted"}) ||
		got.ThinkingBlocks[2] != (message.ThinkingBlock{Thinking: "more reasoning", Signature: "sig-2"}) {
		t.Fatalf("ThinkingBlocks = %#v, want signatures and redacted payload preserved in order", got.ThinkingBlocks)
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].ID != "call-1" || got.ToolCalls[0].Name != "read" || string(got.ToolCalls[0].Args) != `{"path":"README.md"}` {
		t.Fatalf("ToolCalls = %#v, want one read call with its JSON input", got.ToolCalls)
	}
	if got.Usage == nil || got.Usage.InputTokens != 90 || got.Usage.OutputTokens != 33 ||
		got.Usage.ReasoningTokens != 8 || got.Usage.CacheReadTokens != 4 ||
		got.Usage.CacheWriteTokens != 8 || got.Usage.CacheWrite1hTokens != 3 ||
		!got.Usage.InputSemanticsKnown || got.Usage.InputIncludesCacheRead || got.Usage.InputIncludesCacheWrite {
		t.Fatalf("Usage = %#v, want Anthropic input, output, thinking, and cache usage", got.Usage)
	}
}

func TestParseAnthropicNonStreamResponseToolOnly(t *testing.T) {
	got := parseAnthropicNonStreamResponse(anthropicNonStreamResponse{
		Content: []anthropicContent{{Type: "tool_use", ID: "call-1", Name: "read"}},
	})
	if got.Content != "" || len(got.ToolCalls) != 1 {
		t.Fatalf("response = %#v, want empty text and one tool call", got)
	}
	if string(got.ToolCalls[0].Args) != "{}" {
		t.Fatalf("tool args = %s, want empty object for omitted input", got.ToolCalls[0].Args)
	}
}

func TestAnthropicCompleteStreamUsesNonStreamingJSONWhenConfigured(t *testing.T) {
	type received struct {
		stream bool
		err    error
	}
	requestReceived := make(chan received, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			requestReceived <- received{err: err}
			return
		}
		var stream bool
		err := json.Unmarshal(body["stream"], &stream)
		requestReceived <- received{stream: stream, err: err}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_sample","model":"sample/reported-model","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
		Stream: new(false),
		Compat: &config.ProviderCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
			Body: map[string]any{"stream": true},
		}},
	}, []string{"test-key"})
	impl, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	var deltas []message.StreamDelta
	resp, err := impl.CompleteStream(
		context.Background(), "test-key", "sample/test-model", "",
		[]message.Message{{Role: "user", Content: "hello"}}, nil, 128, RequestTuning{},
		func(delta message.StreamDelta) { deltas = append(deltas, delta) },
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	request := <-requestReceived
	if request.err != nil {
		t.Fatalf("capture request body: %v", request.err)
	}
	if request.stream {
		t.Fatal("request body stream = true, want configured non-streaming mode despite override")
	}
	if resp == nil || resp.ProviderResponseID != "msg_sample" || resp.Content != "hello" || resp.StopReason != "end_turn" {
		t.Fatalf("response = %#v, want parsed non-stream JSON message", resp)
	}
	for _, delta := range deltas {
		if delta.Text != "" || delta.ToolCall != nil || delta.Event != nil {
			t.Fatalf("non-stream JSON response emitted a synthetic output delta: %+v", delta)
		}
	}
}

func TestAnthropicNonStreamingSettingDoesNotAffectSpecialRequests(t *testing.T) {
	tests := []struct {
		name   string
		tuning RequestTuning
	}{
		{
			name: "hosted tool",
			tuning: RequestTuning{HostedTool: &HostedToolRequest{
				Name:        "sample_tool",
				Declaration: json.RawMessage(sampleAnthropicDeclaration),
			}},
		},
		{
			name: "native tool",
			tuning: RequestTuning{nativeTool: &nativeToolRequest{
				applyDeclaration: func(body []byte) ([]byte, error) { return body, nil },
			}},
		},
	}
	streamResponse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_sample","role":"assistant","model":"sample/test-model","usage":{"input_tokens":1,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			type received struct {
				stream bool
				err    error
			}
			requestReceived := make(chan received, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer r.Body.Close()
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					requestReceived <- received{err: err}
					return
				}
				var stream bool
				err := json.Unmarshal(body["stream"], &stream)
				requestReceived <- received{stream: stream, err: err}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, streamResponse)
			}))
			defer srv.Close()

			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeMessages,
				APIURL: srv.URL,
				Stream: new(false),
				Compat: &config.ProviderCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
					Body: map[string]any{"stream": false},
				}},
			}, []string{"test-key"})
			impl, err := NewAnthropicProvider(provider, "")
			if err != nil {
				t.Fatalf("NewAnthropicProvider: %v", err)
			}

			resp, err := impl.CompleteStream(
				context.Background(), "test-key", "sample/test-model", "",
				[]message.Message{{Role: "user", Content: "hello"}}, nil, 128, tc.tuning,
				func(message.StreamDelta) {},
			)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			request := <-requestReceived
			if request.err != nil {
				t.Fatalf("capture request body: %v", request.err)
			}
			if !request.stream {
				t.Fatal("special request body stream = false, want existing streaming mode")
			}
			if resp == nil || resp.Content != "hello" {
				t.Fatalf("response = %#v, want parsed SSE response", resp)
			}
		})
	}
}

func TestAnthropicCompleteStreamRejectsMalformedNonStreamingJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_sample","content":[]} trailing`)
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
		Stream: new(false),
	}, []string{"test-key"})
	impl, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	resp, err := impl.CompleteStream(
		context.Background(), "test-key", "sample/test-model", "",
		[]message.Message{{Role: "user", Content: "hello"}}, nil, 128, RequestTuning{},
		func(message.StreamDelta) {},
	)
	if err == nil || !strings.Contains(err.Error(), "decode non-stream response") {
		t.Fatalf("CompleteStream error = %v, want malformed JSON error", err)
	}
	if resp != nil {
		t.Fatalf("response = %#v, want nil on malformed JSON", resp)
	}
}

func TestAnthropicNonStreamingModeDoesNotReuseStreamingBody(t *testing.T) {
	requestStreams := make(chan bool, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			requestStreams <- false
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		requestStreams <- body.Stream
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Join([]string{
				"event: message_start",
				`data: {"type":"message_start","message":{"id":"msg_stream","role":"assistant","model":"sample/stream","usage":{"input_tokens":1,"output_tokens":0}}}`,
				"",
				"event: message_stop",
				`data: {"type":"message_stop"}`,
				"",
			}, "\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_json","model":"sample/json","content":[{"type":"text","text":"json response"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`)
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: srv.URL,
		Models: map[string]config.ModelConfig{
			"sample/stream": {Stream: new(true)},
			"sample/json":   {Stream: new(false)},
		},
	}, []string{"test-key"})
	impl, err := NewAnthropicProvider(provider, "")
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}

	messages := []message.Message{{Role: "user", Content: "hello"}}
	streamResp, err := impl.CompleteStream(context.Background(), "test-key", "sample/stream", "", messages, nil, 128, RequestTuning{}, func(message.StreamDelta) {})
	if err != nil {
		t.Fatalf("streaming CompleteStream: %v", err)
	}
	streamingRequest := <-requestStreams
	if !streamingRequest || streamResp == nil {
		t.Fatalf("streaming request body or response incorrect: stream=%v response=%#v", streamingRequest, streamResp)
	}

	jsonResp, err := impl.CompleteStream(context.Background(), "test-key", "sample/json", "", messages, nil, 128, RequestTuning{}, func(message.StreamDelta) {})
	if err != nil {
		t.Fatalf("non-streaming CompleteStream: %v", err)
	}
	if <-requestStreams {
		t.Fatal("non-streaming request reused a streaming body")
	}
	if jsonResp == nil || jsonResp.Content != "json response" || jsonResp.ProviderResponseID != "msg_json" {
		t.Fatalf("non-streaming response = %#v, want JSON response", jsonResp)
	}
}
