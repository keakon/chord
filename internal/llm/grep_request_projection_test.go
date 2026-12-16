package llm

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

func grepRequestProjectionMessages() []message.Message {
	content := strings.Join([]string{
		"internal/a_very_long_file_name.go:4:func run() error { first matching line with sufficient content",
		"internal/a_very_long_file_name.go:8:func run() error { second matching line with sufficient content",
		"internal/a_very_long_file_name.go:12:func run() error { third matching line with sufficient content",
	}, "\n")
	return []message.Message{
		{Role: message.RoleUser, Content: "Find run"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID: "grep-1", Name: tools.NameGrep, Args: []byte(`{"pattern":"func run"}`),
		}}},
		{Role: message.RoleTool, ToolCallID: "grep-1", ToolStatus: message.ToolStatusSuccess, Content: content},
	}
}

func TestProjectGrepResultsForProviderMatchesBatchedCallsByID(t *testing.T) {
	raw := grepRequestProjectionMessages()[2].Content
	messages := []message.Message{
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{
			{ID: "read-1", Name: tools.NameRead},
			{ID: "grep-1", Name: tools.NameGrep},
			{ID: "grep-2", Name: tools.NameGrep},
			{ID: "grep-error", Name: tools.NameGrep},
		}},
		{Role: message.RoleTool, ToolCallID: "read-1", ToolStatus: message.ToolStatusSuccess, Content: raw},
		{Role: message.RoleTool, ToolCallID: "grep-1", ToolStatus: message.ToolStatusSuccess, Content: raw},
		{Role: message.RoleTool, ToolCallID: "grep-2", ToolStatus: message.ToolStatusSuccess, Content: raw},
		{Role: message.RoleTool, ToolCallID: "grep-error", ToolStatus: message.ToolStatusError, Content: raw},
	}
	projected := projectGrepResultsForProvider(messages)
	want := tooloutput.GroupGrepOutputForRequest(raw)
	if want == raw {
		t.Fatal("fixture did not benefit from grouping")
	}
	if projected[1].Content != raw {
		t.Fatalf("non-grep result changed: %q", projected[1].Content)
	}
	for _, index := range []int{2, 3} {
		if projected[index].Content != want {
			t.Errorf("grep result %d = %q, want grouped output %q", index, projected[index].Content, want)
		}
	}
	if projected[4].Content != raw {
		t.Fatalf("failed grep result changed: %q", projected[4].Content)
	}
	if messages[2].Content != raw || messages[3].Content != raw {
		t.Fatal("projection modified the source slice")
	}
}

func TestProjectGrepResultsForProviderReturnsNonGrepHistoryUnchanged(t *testing.T) {
	messages := []message.Message{
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID: "read-1", Name: tools.NameRead,
		}}},
		{Role: message.RoleTool, ToolCallID: "read-1", ToolStatus: message.ToolStatusSuccess, Content: "file contents"},
	}
	original := append([]message.Message(nil), messages...)

	projected := projectGrepResultsForProvider(messages)
	if &projected[0] != &messages[0] {
		t.Fatal("non-grep history did not return the original slice")
	}
	if !reflect.DeepEqual(projected, original) {
		t.Fatalf("non-grep history changed:\n got: %#v\nwant: %#v", projected, original)
	}
}

func TestProjectGrepResultsForProviderRejectsDuplicateIDsAndRequiresSuccess(t *testing.T) {
	raw := grepRequestProjectionMessages()[2].Content
	tests := []struct {
		name     string
		messages []message.Message
	}{
		{
			name: "grep and read reuse",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{
					{ID: "same", Name: tools.NameGrep},
					{ID: "same", Name: tools.NameRead},
				}},
				{Role: message.RoleTool, ToolCallID: "same", ToolStatus: message.ToolStatusSuccess, Content: raw},
			},
		},
		{
			name: "duplicate result",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "same", Name: tools.NameGrep}}},
				{Role: message.RoleTool, ToolCallID: "same", ToolStatus: message.ToolStatusSuccess, Content: raw},
				{Role: message.RoleTool, ToolCallID: "same", ToolStatus: message.ToolStatusSuccess, Content: raw},
			},
		},
		{
			name: "later duplicate assistant call",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "same", Name: tools.NameGrep}}},
				{Role: message.RoleTool, ToolCallID: "same", ToolStatus: message.ToolStatusSuccess, Content: raw},
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "same", Name: tools.NameGrep}}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projected := projectGrepResultsForProvider(test.messages)
			for i := range test.messages {
				if projected[i].Content != test.messages[i].Content {
					t.Fatalf("message %d changed: %q", i, projected[i].Content)
				}
			}
		})
	}
}

func TestProjectGrepResultsForProviderLeavesUncertainResultsUnchanged(t *testing.T) {
	raw := grepRequestProjectionMessages()[2].Content
	grepCall := message.ToolCall{ID: "grep-1", Name: tools.NameGrep}
	tests := []struct {
		name     string
		messages []message.Message
	}{
		{
			name: "error status",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusError, Content: raw},
			},
		},
		{
			name: "cancelled status",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusCancelled, Content: raw},
			},
		},
		{
			name: "empty status",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, Content: raw},
			},
		},
		{
			name: "unknown status",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: "unknown", Content: raw},
			},
		},
		{
			name: "empty content",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusSuccess},
			},
		},
		{
			name: "call outside assistant message",
			messages: []message.Message{
				{Role: message.RoleUser, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusSuccess, Content: raw},
			},
		},
		{
			name: "orphan result",
			messages: []message.Message{
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusSuccess, Content: raw},
			},
		},
		{
			name: "orphan result before call followed by result",
			messages: []message.Message{
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusSuccess, Content: raw},
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{grepCall}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusSuccess, Content: raw},
			},
		},
		{
			name: "unknown tool name",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: grepCall.ID, Name: "unknown-tool"}}},
				{Role: message.RoleTool, ToolCallID: grepCall.ID, ToolStatus: message.ToolStatusSuccess, Content: raw},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projected := projectGrepResultsForProvider(test.messages)
			if !reflect.DeepEqual(projected, test.messages) {
				t.Fatalf("uncertain result changed:\n got: %#v\nwant: %#v", projected, test.messages)
			}
			for i := range test.messages {
				if &projected[i] != &test.messages[i] {
					t.Fatalf("message slice copied without a projectable result at index %d", i)
				}
			}
		})
	}
}

func TestProjectGrepResultsForProviderOnlyCopiesWhenGroupingChanges(t *testing.T) {
	messages := []message.Message{
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "grep", Name: " grep "}}},
		{Role: message.RoleTool, ToolCallID: "grep", ToolStatus: " SUCCESS ", Content: "a.go:1:short"},
	}
	projected := projectGrepResultsForProvider(messages)
	if &projected[0] != &messages[0] || &projected[1] != &messages[1] {
		t.Fatal("unchanged request allocated a provider copy")
	}
}

func TestGrepRequestProjectionKeepsMainRetryFallbackBoundariesCanonical(t *testing.T) {
	original := grepRequestProjectionMessages()
	providerMessages := append([]message.Message(nil), original...)
	providerMessages[2].Content = tooloutput.GroupGrepOutputForRequest(original[2].Content)
	primaryCfg := testProviderConfigWithKeys("sample", "test-model", []string{"key-a"})
	fallbackCfg := testProviderConfig("sample-fallback", "fallback-model")
	primary := &recordingProvider{}
	primary.calls = []scriptedCall{{err: &APIError{StatusCode: 400, Code: "invalid_parameter"}}}
	fallback := &recordingProvider{}
	fallback.calls = []scriptedCall{{resp: &message.Response{Content: "ok"}}}
	client := NewClient(primaryCfg, primary, "test-model", 512, "")
	defer client.Close()
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: primaryCfg, ProviderImpl: primary, ModelID: "test-model", MaxTokens: 512, ContextLimit: 128000},
		{ProviderConfig: fallbackCfg, ProviderImpl: fallback, ModelID: "fallback-model", MaxTokens: 512, ContextLimit: 128000},
	}, 0)

	admissionCalls := 0
	fallbackBoundaryCalls := 0
	_, err := client.CompleteStreamWithOptions(t.Context(), original, nil, nil, CompleteStreamOptions{
		PrepareAttempt: func(ctx context.Context, attempt RequestAttempt) (context.Context, error) {
			admissionCalls++
			if !reflect.DeepEqual(attempt.Messages, providerMessages) {
				t.Errorf("admission saw %#v, want projected %#v", attempt.Messages, providerMessages)
			}
			return ctx, nil
		},
		BeforeFallback: func(_ context.Context, messages []message.Message, _ FallbackModel) (*RequestSnapshot, error) {
			fallbackBoundaryCalls++
			if !reflect.DeepEqual(messages, original) {
				t.Errorf("fallback boundary saw projected messages: %#v", messages)
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("CompleteStreamWithOptions: %v", err)
	}
	if admissionCalls != 2 || fallbackBoundaryCalls != 1 {
		t.Fatalf("admission calls=%d fallback boundary calls=%d, want 2 and 1", admissionCalls, fallbackBoundaryCalls)
	}
	for name, provider := range map[string]*recordingProvider{"primary": primary, "fallback": fallback} {
		if len(provider.messages) != 1 || !reflect.DeepEqual(provider.messages[0], providerMessages) {
			t.Errorf("%s provider messages = %#v, want %#v", name, provider.messages, providerMessages)
		}
	}
	if !reflect.DeepEqual(original, grepRequestProjectionMessages()) {
		t.Fatal("provider projection modified canonical messages")
	}
}

func TestGrepRequestProjectionKeepsRetryBoundaryCanonical(t *testing.T) {
	original := grepRequestProjectionMessages()
	cfg := testProviderConfigWithKeys("sample", "test-model", []string{"key-a"})
	disableRetryDelayForTest(cfg)
	provider := &recordingProvider{}
	provider.calls = []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "temporary failure"}},
		{resp: &message.Response{Content: "ok"}},
	}
	client := NewClient(cfg, provider, "test-model", 512, "")
	defer client.Close()
	client.SetStreamRetryRounds(2)
	retryBoundaryCalls := 0
	_, err := client.CompleteStreamWithOptions(t.Context(), original, nil, nil, CompleteStreamOptions{
		BeforeRetryRound: func(_ context.Context, messages []message.Message) (*RequestSnapshot, error) {
			retryBoundaryCalls++
			if !reflect.DeepEqual(messages, original) {
				t.Errorf("retry boundary saw projected messages: %#v", messages)
			}
			return &RequestSnapshot{Messages: messages}, nil
		},
	})
	if err != nil {
		t.Fatalf("CompleteStreamWithOptions: %v", err)
	}
	if retryBoundaryCalls != 1 {
		t.Fatalf("retry boundary calls = %d, want 1", retryBoundaryCalls)
	}
	if len(provider.messages) != 2 || provider.messages[0][2].Content != provider.messages[1][2].Content {
		t.Fatalf("retry attempts used different projections: %#v", provider.messages)
	}
}

func TestGrepRequestProjectionIsUsedByDirectSubAgentClientCall(t *testing.T) {
	original := grepRequestProjectionMessages()
	cfg := testProviderConfig("sample", "test-model")
	provider := &recordingProvider{}
	provider.calls = []scriptedCall{{resp: &message.Response{Content: "ok"}}}
	client := NewClient(cfg, provider, "test-model", 512, "")
	defer client.Close()
	if _, err := client.CompleteStream(t.Context(), original, nil, nil); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	want := tooloutput.GroupGrepOutputForRequest(original[2].Content)
	if len(provider.messages) != 1 || provider.messages[0][2].Content != want {
		t.Fatalf("provider messages = %#v, want grouped result", provider.messages)
	}
	if !reflect.DeepEqual(original, grepRequestProjectionMessages()) {
		t.Fatal("provider projection modified canonical messages")
	}
}
