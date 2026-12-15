package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/textdiff"
	"github.com/keakon/chord/internal/tools"
)

func TestStreamingToolExecutor_DrainCompletedResults(t *testing.T) {
	ctx := context.Background()
	turnID := uint64(1)
	emitCh := make(chan AgentEvent, 10)
	emit := func(evt AgentEvent) { emitCh <- evt }

	// Mock execute function that succeeds
	execute := func(ctx context.Context, tc message.ToolCall) (ToolExecutionResult, error) {
		return ToolExecutionResult{
			Result:            "test result for " + tc.Name,
			EffectiveArgsJSON: string(tc.Args),
		}, nil
	}

	exec := NewStreamingToolExecutor(turnID, ctx, emit, execute)

	// Start speculative execution for two tools
	call1 := message.ToolCall{
		ID:   "call_1",
		Name: "read",
		Args: json.RawMessage(`{"path":"file1.txt"}`),
	}
	call2 := message.ToolCall{
		ID:   "call_2",
		Name: "shell",
		Args: json.RawMessage(`{"command":"echo test"}`),
	}

	started1 := exec.Start(call1)
	started2 := exec.Start(call2)

	if !started1 || !started2 {
		t.Fatal("Failed to start speculative execution")
	}

	// Wait for both speculative executions to finish instead of guessing a
	// fixed window that flakes under load.
	waitForStreamingToolDone(t, exec, call1.ID)
	waitForStreamingToolDone(t, exec, call2.ID)

	// Drain completed results
	results := exec.DrainCompletedResults()

	if len(results) != 2 {
		t.Errorf("Expected 2 completed results, got %d", len(results))
	}

	if payload, ok := results["call_1"]; !ok {
		t.Error("Missing result for call_1")
	} else {
		if payload.Name != "read" {
			t.Errorf("Expected Name=read, got %s", payload.Name)
		}
		if payload.Result != "test result for read" {
			t.Errorf("Expected result 'test result for read', got %s", payload.Result)
		}
		if payload.Error != nil {
			t.Errorf("Expected no error, got %v", payload.Error)
		}
	}

	if payload, ok := results["call_2"]; !ok {
		t.Error("Missing result for call_2")
	} else {
		if payload.Name != "shell" {
			t.Errorf("Expected Name=shell, got %s", payload.Name)
		}
	}
}

// DrainCompletedResults and Promote describe the same finished execution, so
// their payloads must carry identical receipt metadata.
func TestStreamingToolExecutorPayloadParityBetweenDrainAndPromote(t *testing.T) {
	ctx := context.Background()
	call := message.ToolCall{ID: "call-parity", Name: tools.NameApplyPatch, Args: json.RawMessage(`{"patch":"sample"}`)}
	exec := NewStreamingToolExecutor(11, ctx, nil, func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
		return ToolExecutionResult{
			Result:            "completed output",
			Payload:           "structured payload",
			Notes:             []string{"diagnostic note"},
			EffectiveArgsJSON: string(call.Args),
			Audit: &message.ToolArgsAudit{
				OriginalArgsJSON:  string(call.Args),
				EffectiveArgsJSON: string(call.Args),
				IgnoredArgs:       []message.IgnoredToolArg{{Path: "args.extra", ValueJSON: `"x"`, Reason: message.IgnoredToolArgReasonUnrecognized}},
			},
			Images:           []message.ContentPart{{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("png")}},
			LSPReviews:       []message.LSPReview{{Path: "sample.go", ServerID: "gopls", Errors: 1}},
			FileState:        &message.ToolFileState{Writes: []message.TrackedFileState{{Path: "sample.txt", Exists: true}}},
			Diff:             textdiff.Summary{Text: "--- a/sample.txt\n+++ b/sample.txt\n", Added: 1, Removed: 1},
			ExecutionStarted: true,
			ExecStartedAt:    time.Now().Add(-time.Second),
		}, nil
	})
	if !exec.Start(call) {
		t.Fatal("failed to start speculative execution")
	}
	waitForStreamingToolDone(t, exec, call.ID)

	drained := exec.DrainCompletedResults()[call.ID]
	if drained == nil {
		t.Fatal("DrainCompletedResults() omitted the completed call")
	}
	promoted, ok, drift := exec.Promote(call)
	if drift || !ok || promoted == nil {
		t.Fatalf("Promote() = payload:%#v ok:%t drift:%t", promoted, ok, drift)
	}
	if !toolResultPayloadsEqual(drained, promoted) {
		t.Fatalf("Promote payload differs from drained payload\ndrained:  %#v\npromoted: %#v", drained, promoted)
	}

	drained.Notes[0] = "mutated note"
	drained.LSPReviews[0].Path = "mutated.go"
	drained.FileState.Writes[0].Path = "mutated.txt"
	if promoted.Notes[0] != "diagnostic note" {
		t.Fatalf("promoted Notes share the drained slice: %#v", promoted.Notes)
	}
	if promoted.LSPReviews[0].Path != "sample.go" {
		t.Fatalf("promoted LSPReviews share the drained slice: %#v", promoted.LSPReviews)
	}
	if promoted.FileState.Writes[0].Path != "sample.txt" {
		t.Fatalf("promoted FileState shares the drained state: %#v", promoted.FileState)
	}
}

func toolResultPayloadsEqual(a, b *ToolResultPayload) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.CallID != b.CallID || a.Name != b.Name || a.ArgsJSON != b.ArgsJSON ||
		a.Result != b.Result || a.Payload != b.Payload || a.TurnID != b.TurnID ||
		a.Duration != b.Duration || a.Diff != b.Diff || a.DiffAdded != b.DiffAdded ||
		a.DiffRemoved != b.DiffRemoved || a.FileCreated != b.FileCreated ||
		a.RecoveryState != b.RecoveryState {
		return false
	}
	if (a.Error == nil) != (b.Error == nil) {
		return false
	}
	if a.Error != nil && a.Error.Error() != b.Error.Error() {
		return false
	}
	return reflect.DeepEqual(a.DeliveredFiles, b.DeliveredFiles) &&
		reflect.DeepEqual(a.SkillActivation, b.SkillActivation) &&
		reflect.DeepEqual(a.DirectoryDiscovery, b.DirectoryDiscovery) &&
		reflect.DeepEqual(a.Audit, b.Audit) &&
		reflect.DeepEqual(a.Notes, b.Notes) &&
		reflect.DeepEqual(a.Images, b.Images) &&
		reflect.DeepEqual(a.LSPReviews, b.LSPReviews) &&
		reflect.DeepEqual(a.FileState, b.FileState)
}

func TestStreamingToolExecutor_DrainCompletedResults_IgnoresIncomplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		defer func() {
			close(release)
			// Join execution and result publication even when an assertion fails.
			synctest.Wait()
		}()
		execute := func(ctx context.Context, tc message.ToolCall) (ToolExecutionResult, error) {
			close(started)
			<-release
			return ToolExecutionResult{
				Result:            "test result",
				EffectiveArgsJSON: string(tc.Args),
			}, nil
		}
		exec := NewStreamingToolExecutor(1, t.Context(), nil, execute)
		call := message.ToolCall{
			ID:   "call_slow",
			Name: "read",
			Args: json.RawMessage(`{"path":"file.txt"}`),
		}
		if !exec.Start(call) {
			t.Fatal("failed to start speculative execution")
		}
		<-started
		synctest.Wait()
		if results := exec.DrainCompletedResults(); len(results) != 0 {
			t.Errorf("expected no completed results while execution is blocked, got %d", len(results))
		}
	})
}
