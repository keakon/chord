package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

func agentGrepProjectionHistory(callID string) ([]message.Message, string) {
	raw := strings.Join([]string{
		"internal/agent/request_projection.go:31:func buildRequestProjection() string { return \"first matching line with enough readable English text\" }",
		"internal/agent/request_projection.go:46:func buildRequestProjection() string { return \"second matching line with enough readable English text\" }",
		"internal/agent/request_projection.go:62:func buildRequestProjection() string { return \"third matching line with enough readable English text\" }",
		"internal/agent/request_projection.go:79:func buildRequestProjection() string { return \"fourth matching line with enough readable English text\" }",
	}, "\n")
	return []message.Message{
		{Role: message.RoleUser, Content: "Find buildRequestProjection"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID: callID, Name: tools.NameGrep, Args: []byte(`{"pattern":"buildRequestProjection"}`),
		}}},
		{Role: message.RoleTool, ToolCallID: callID, ToolStatus: message.ToolStatusSuccess, Content: raw},
	}, raw
}

func seedAgentGrepProjectionHistory(t *testing.T, a *MainAgent, agentID string, manager *ctxmgr.Manager, history []message.Message) {
	t.Helper()
	for _, msg := range history {
		manager.Append(msg)
		if err := a.recoveryManager().PersistMessage(agentID, msg); err != nil {
			t.Fatalf("PersistMessage(%s): %v", agentID, err)
		}
	}
}

func assertAgentGrepProjectionResult(t *testing.T, messages []message.Message, callID, want string) {
	t.Helper()
	count := 0
	for _, msg := range messages {
		if msg.Role != message.RoleTool || msg.ToolCallID != callID {
			continue
		}
		count++
		if msg.ToolStatus != message.ToolStatusSuccess {
			t.Errorf("tool result status = %q, want success", msg.ToolStatus)
		}
		if msg.Content != want {
			t.Errorf("tool result = %q, want %q", msg.Content, want)
		}
	}
	if count != 1 {
		t.Fatalf("tool results for call %q = %d, want exactly one", callID, count)
	}
}

func TestMainAgentGrepRequestProjectionPreservesCanonicalHistory(t *testing.T) {
	t.Parallel()

	a := newReadyTestMainAgent(t)
	const callID = "main-grep-projection-unique-call"
	history, raw := agentGrepProjectionHistory(callID)
	seedAgentGrepProjectionHistory(t, a, identity.MainAgentID, a.ctxMgr, history)
	a.newTurn("")

	provider := &blockingStreamProvider{calls: []scriptedStreamCall{{
		resp: &message.Response{Content: "Done", StopReason: "stop"},
	}}}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	client := llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")
	a.swapLLMClientWithRef(client, "test-model", 128000, "sample/test-model")

	if _, err := a.callLLMForRequest(context.Background(), snapshotLLMRequest(a.ctxMgr), 0); err != nil {
		t.Fatalf("MainAgent.callLLMForRequest: %v", err)
	}
	requests, _ := provider.snapshot()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want one first request", len(requests))
	}
	grouped := tooloutput.GroupGrepOutputForRequest(raw)
	if grouped == raw {
		t.Fatal("fixture did not benefit from grep result grouping")
	}
	assertAgentGrepProjectionResult(t, requests[0], callID, grouped)
	assertAgentGrepProjectionResult(t, a.ctxMgr.Snapshot(), callID, raw)

	persisted, err := a.recoveryManager().LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	assertAgentGrepProjectionResult(t, persisted, callID, raw)

	a.loopReductionMu.Lock()
	preparedPrefix := append([]message.Message(nil), a.lastPreparedLLMRequestPrefix...)
	a.loopReductionMu.Unlock()
	if len(preparedPrefix) == 0 {
		t.Fatal("MainAgent lastPreparedLLMRequestPrefix is empty")
	}
	assertAgentGrepProjectionResult(t, preparedPrefix, callID, raw)
}

func TestSubAgentGrepRequestProjectionPreservesCanonicalHistory(t *testing.T) {
	t.Parallel()

	parent, sub := newMixedBatchTestSubAgent(t)
	const callID = "sub-grep-projection-unique-call"
	history, raw := agentGrepProjectionHistory(callID)
	seedAgentGrepProjectionHistory(t, parent, sub.instanceID, sub.ctxMgr, history)
	provider := installRecordingSubProvider(t, sub, scriptedStreamCall{
		resp: &message.Response{Content: "Done", StopReason: "stop"},
	})

	sub.asyncCallLLMWithFlightMarked(sub.turn)
	result := waitForSubAgentLLMResult(t, sub, 2*time.Second)
	if result.err != nil {
		t.Fatalf("SubAgent.asyncCallLLMWithFlightMarked: %v", result.err)
	}
	requests, _ := provider.snapshot()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want one first request", len(requests))
	}
	grouped := tooloutput.GroupGrepOutputForRequest(raw)
	if grouped == raw {
		t.Fatal("fixture did not benefit from grep result grouping")
	}
	assertAgentGrepProjectionResult(t, requests[0], callID, grouped)
	assertAgentGrepProjectionResult(t, sub.ctxMgr.Snapshot(), callID, raw)

	persisted, err := parent.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages(%s): %v", sub.instanceID, err)
	}
	assertAgentGrepProjectionResult(t, persisted, callID, raw)
}
