package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestSubAgentPromotedViewImageKeepsImagePart(t *testing.T) {
	sessionDir, cwd, artifact := imageAuthorizationFixture(t)
	registry := tools.NewRegistry()
	viewImage := tools.NewViewImageTool(artifactViewCapability{})
	viewImage.BaseDir = cwd
	registry.Register(viewImage)
	pipeline := toolExecutionPipeline{
		agentID:       "worker-1",
		sessionDir:    sessionDir,
		toolBaseDir:   cwd,
		registry:      registry,
		executionGate: &executiongate.Gate{},
	}

	parent := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, parent, "spec-image")
	sub.setRuleset(nil)
	turn := sub.newTurn()
	args, err := json.Marshal(map[string]string{"path": artifact})
	if err != nil {
		t.Fatal(err)
	}
	call := message.ToolCall{ID: "spec-image", Name: tools.NameViewImage, Args: args}
	sub.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{call}})
	turn.recordPendingToolCall(PendingToolCall{CallID: call.ID, Name: call.Name, ArgsJSON: string(call.Args), AgentID: sub.instanceID})
	turn.streamingToolExec = NewStreamingToolExecutor(turn.ID, turn.Ctx, parent.emitToTUI, pipeline.executeSpeculative)
	if !turn.streamingToolExec.Start(call) {
		t.Fatal("speculative execution did not start")
	}
	waitForStreamingToolDone(t, turn.streamingToolExec, call.ID)

	turn.toolExecutionBatches = []toolExecutionBatch{{Calls: []message.ToolCall{call}}}
	sub.startNextToolBatch(turn)
	if len(sub.promotedToolQueue) != 1 {
		t.Fatalf("promoted results = %d, want 1", len(sub.promotedToolQueue))
	}
	promoted := sub.promotedToolQueue[0]
	if len(promoted.Images) != 1 || promoted.Images[0].Type != message.ContentPartImage || promoted.Images[0].MimeType != "image/png" {
		t.Fatalf("promoted Images = %#v, want the viewed PNG", promoted.Images)
	}
	// Keep the batch-completion continuation out of this handler test.
	turn.PendingToolCalls.Store(2)
	sub.handleToolResult(promoted)
	parent.flushPersist()

	results := toolMessagesForCall(t, sub.ctxMgr.Snapshot(), call.ID)
	if len(results) != 1 {
		t.Fatalf("tool messages = %d, want 1", len(results))
	}
	got := results[0]
	if got.ToolStatus != message.ToolStatusSuccess {
		t.Fatalf("tool status = %q, want success", got.ToolStatus)
	}
	if len(got.Parts) != 2 || got.Parts[1].Type != message.ContentPartImage || got.Parts[1].MimeType != "image/png" {
		t.Fatalf("tool parts = %#v, want text + viewed PNG", got.Parts)
	}
}

// Promoted and interrupted speculative results share the same receipt
// conversion, so both must preserve structured payload and diagnostic notes.
func TestSubAgentToolResultConversionKeepsNotesAndPayload(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		name := "promoted"
		if interrupted {
			name = "interrupted"
		}
		t.Run(name, func(t *testing.T) {
			parent := newTestMainAgent(t, t.TempDir())
			sub := newControllableTestSubAgent(t, parent, "spec-notes")
			sub.setRuleset(nil)
			turn := sub.newTurn()
			call := message.ToolCall{ID: "spec-notes", Name: tools.NameRead, Args: []byte(`{"path":"README.md"}`)}
			sub.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{call}})
			turn.recordPendingToolCall(PendingToolCall{CallID: call.ID, Name: call.Name, ArgsJSON: string(call.Args), AgentID: sub.instanceID})
			turn.streamingToolExec = NewStreamingToolExecutor(turn.ID, turn.Ctx, parent.emitToTUI,
				func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
					return ToolExecutionResult{
						Result:            "completed output",
						Payload:           "structured payload",
						Notes:             []string{"diagnostic note"},
						EffectiveArgsJSON: string(call.Args),
						ExecutionStarted:  true,
					}, nil
				})
			if !turn.streamingToolExec.Start(call) {
				t.Fatal("speculative execution did not start")
			}
			waitForStreamingToolDone(t, turn.streamingToolExec, call.ID)

			if interrupted {
				if !sub.interruptCurrentTurnWithStatus(message.ToolStatusError, context.Canceled, false) {
					t.Fatal("interruptCurrentTurnWithStatus() = false")
				}
			} else {
				turn.toolExecutionBatches = []toolExecutionBatch{{Calls: []message.ToolCall{call}}}
				sub.startNextToolBatch(turn)
				if len(sub.promotedToolQueue) != 1 {
					t.Fatalf("promoted results = %d, want 1", len(sub.promotedToolQueue))
				}
				result := sub.promotedToolQueue[0]
				if result.Payload != "structured payload" || len(result.Notes) != 1 || result.Notes[0] != "diagnostic note" {
					t.Fatalf("promoted payload/notes = %q/%#v", result.Payload, result.Notes)
				}
				// Keep the batch-completion continuation out of this handler test.
				turn.PendingToolCalls.Store(2)
				sub.handleToolResult(result)
				parent.flushPersist()
			}

			results := toolMessagesForCall(t, sub.ctxMgr.Snapshot(), call.ID)
			if len(results) != 1 {
				t.Fatalf("tool messages = %d, want 1", len(results))
			}
			got := results[0]
			if got.ToolStatus != message.ToolStatusSuccess {
				t.Fatalf("tool status = %q, want success", got.ToolStatus)
			}
			if got.ToolPayload != "structured payload" || len(got.ToolNotes) != 1 || got.ToolNotes[0] != "diagnostic note" {
				t.Fatalf("tool payload/notes = %q/%#v", got.ToolPayload, got.ToolNotes)
			}
		})
	}
}

// TestSubAgentPartialPatchChangedFilesComeFromFileState verifies the SubAgent
// tool-result path attributes turn.ChangedFiles from the committed FileState
// instead of re-parsing every patch target, so files whose group failed in a
// partial apply_patch are not reported as changed to hooks.
func TestSubAgentPartialPatchChangedFilesComeFromFileState(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	// Keep a second call pending so the batch-completion path stays out of the
	// way; everything under test happens before the pending counter check.
	sub.turn.PendingToolCalls.Store(2)

	patch := "*** Begin Patch\n" +
		"*** Update File: committed.txt\n@@\n-a\n+b\n" +
		"*** Update File: failed.txt\n@@\n-x\n+y\n" +
		"*** End Patch"
	args, err := json.Marshal(map[string]string{"patch": patch})
	if err != nil {
		t.Fatal(err)
	}
	sub.handleToolResult(&toolResult{
		CallID:   "call-1",
		Name:     tools.NameApplyPatch,
		ArgsJSON: string(args),
		Result:   "apply_patch partially applied: 1 change committed; 1 file group not applied.",
		Error:    errors.New("apply_patch partially applied: 1 change committed, 1 file group not applied: failed.txt: expected content not found"),
		Diff:     "--- a/committed.txt\n+++ b/committed.txt\n@@\n-a\n+b\n",
		TurnID:   sub.turn.ID,
		FileState: &message.ToolFileState{
			Writes: []message.TrackedFileState{{Path: "committed.txt", Exists: true}},
		},
	})

	if len(sub.turn.ChangedFiles) != 1 {
		t.Fatalf("ChangedFiles = %#v, want exactly one entry", sub.turn.ChangedFiles)
	}
	changed, _ := sub.turn.ChangedFiles[0].(map[string]any)
	paths, _ := changed["paths"].([]string)
	if len(paths) != 1 || paths[0] != "committed.txt" {
		t.Fatalf("changed paths = %#v, want only the committed file", paths)
	}
	var resultEvent *ToolResultEvent
	for _, evt := range drainAgentEvents(parent.Events()) {
		if got, ok := evt.(ToolResultEvent); ok && got.CallID == "call-1" {
			resultEvent = &got
			break
		}
	}
	if resultEvent == nil || resultEvent.FileState == nil || len(resultEvent.FileState.Writes) != 1 || resultEvent.FileState.Writes[0].Path != "committed.txt" {
		t.Fatalf("ToolResultEvent FileState = %#v, want only committed.txt", resultEvent)
	}
}
