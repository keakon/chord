package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestSessionPauseMainAndSubPendingInputsRestoreWithoutExecution(t *testing.T) {
	t.Parallel()
	t.Run("normal", func(t *testing.T) { testSessionPauseMainAndSubPendingInputs(t, false) })
	t.Run("retry_final_save", func(t *testing.T) { testSessionPauseMainAndSubPendingInputs(t, true) })
}

func testSessionPauseMainAndSubPendingInputs(t *testing.T, failFinalMailbox bool) {
	t.Helper()
	a, mainProvider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{ToolCalls: []message.ToolCall{{ID: "main-call", Name: "sample_tool", Args: json.RawMessage(`{}`)}}, StopReason: "tool_use"}})
	tool := &pauseBarrierTool{name: "sample_tool", entered: make(chan struct{}), release: make(chan struct{})}
	a.tools.Register(tool)
	a.ruleset = permission.Ruleset{{Permission: "sample_tool", Pattern: "*", Action: permission.ActionAllow}}
	lock, err := recovery.AcquireSessionLock(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	a.SetSessionLock(lock)
	subProvider := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{Content: "sub response retained", StopReason: "stop"}, holdAfterStreams: true}}, streamedCh: make(chan struct{}), releaseCh: make(chan struct{})}
	subCtx, subCancel := context.WithCancel(a.parentCtx)
	client := testLLMClientWithProvider(subProvider)
	sub := NewSubAgent(SubAgentConfig{InstanceID: "worker-pause", TaskID: "task-pause", AgentDefName: "worker", OwnerAgentID: identity.MainAgentID, OwnerTaskID: identity.MainAgentID, Depth: 1, TaskDesc: "sample delegated work", LLMClient: client, Recovery: a.recoveryManager(), SessionEpoch: a.recoverySessionEpoch(), Parent: a, ParentCtx: subCtx, Cancel: subCancel, BaseTools: tools.NewRegistry(), WorkDir: a.WorkDir(), SessionDir: a.SessionDir(), ModelName: "test-model"})
	sub.setState(SubAgentStateRunning, "working")
	record := buildTaskRecordFromSub(sub, nil, "", 0, time.Now())
	a.subs.mu.Lock()
	a.subs.subAgents[sub.instanceID] = sub
	a.subs.taskRecords[sub.taskID] = record
	a.subs.mu.Unlock()
	if err := a.persistSubAgentRegistration(a.SessionDir(), sub, record); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		subCancel()
		if sub.started.Load() {
			select {
			case <-sub.done:
			case <-time.After(5 * time.Second):
				t.Error("sub owner did not exit")
			}
		}
		client.Close()
	})
	if !sub.InjectUserMessage("start delegated request") {
		t.Fatal("sub initial input rejected")
	}
	sub.startRunLoop()
	select {
	case <-subProvider.streamedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("sub model request did not start")
	}
	startMainAgentLoopForTest(t, a)
	a.SendUserMessageWithReceipt("start main tool", "main-request")
	select {
	case <-tool.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("main tool did not start")
	}
	if !submitMainDraftForTest(a, "main-draft", []message.ContentPart{{Type: message.ContentPartText, Text: "main queued input"}}) {
		t.Fatal("main queue rejected")
	}
	if !sub.InjectUserMessage("sub queued input") {
		t.Fatal("sub queue rejected")
	}
	reservation := sub.reserveUserMessage(pendingUserMessage{Content: "sub reserved input", Parts: []message.ContentPart{{Type: message.ContentPartText, Text: "sub reserved input"}, {Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("sample attachment")}}})
	if reservation == nil {
		t.Fatal("sub reservation rejected")
	}
	pauseDone := make(chan error, 1)
	go func() {
		_, err := a.BeginSessionPause(context.Background(), SessionPauseRequest{Identity: testPauseIdentity(a)})
		pauseDone <- err
	}()
	select {
	case <-a.sessionExecutionGate().Frozen():
	case <-time.After(5 * time.Second):
		t.Fatal("session did not freeze")
	}
	if !reservation.Commit() {
		t.Fatal("accepted reservation did not finish enqueue")
	}
	select {
	case err := <-pauseDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("initial checkpoint waited for active execution")
	}
	initial := a.PendingSessionInputs()
	if len(initial) != 3 {
		t.Fatalf("initial pending input count=%d: %#v", len(initial), initial)
	}
	for _, input := range initial {
		if input.Content == "sub reserved input" {
			if len(input.Parts) != 2 || input.Parts[1].ImagePath == "" {
				t.Fatalf("pending attachment not persisted: %#v", input)
			}
		}
	}
	if subCtx.Err() != nil || tool.cancelled.Load() {
		t.Fatal("pause cancelled an existing execution")
	}
	mailboxPath := filepath.Join(a.SessionDir(), "subagents", "mailbox.jsonl")
	const mailboxID = "sample-progress"
	if failFinalMailbox {
		if err := os.MkdirAll(mailboxPath, 0700); err != nil {
			t.Fatal(err)
		}
		a.sendEvent(Event{Type: EventSubAgentMailbox, SourceID: sub.instanceID, Payload: &SubAgentMailboxMessage{
			MessageID: mailboxID, AgentID: sub.instanceID, TaskID: sub.taskID,
			Kind: SubAgentMailboxKindProgress, Summary: "Sample progress",
		}})
	}
	close(tool.release)
	close(subProvider.releaseCh)
	if failFinalMailbox {
		status := waitPauseState(t, a, recovery.SessionPauseSaveFailed)
		if status.RecoverableAction != recovery.SessionPauseActionRetrySave || !strings.Contains(status.Error, mailboxID) {
			t.Fatalf("unexpected final save failure: %+v", status)
		}
		select {
		case <-sub.done:
		default:
			t.Fatal("final save failed before the sub owner stopped")
		}
		assertFailedPauseKeepsOwnership(t, a)
		if err := os.Remove(mailboxPath); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := a.RetrySessionPauseSave(ctx, status.TransferID); err != nil {
			t.Fatal(err)
		}
	}
	waitPauseState(t, a, recovery.SessionPauseSaved)
	if err := a.ReleasePausedSession("transfer-1"); err != nil {
		t.Fatal(err)
	}
	if failFinalMailbox {
		data, err := os.ReadFile(mailboxPath)
		if err != nil || strings.Count(string(data), mailboxID) != 1 {
			t.Fatalf("mailbox append after retry: %q error=%v", data, err)
		}
	}
	if requests, _ := mainProvider.snapshot(); len(requests) != 1 {
		t.Fatalf("main model requests=%d", len(requests))
	}
	if requests, _ := subProvider.snapshot(); len(requests) != 1 {
		t.Fatalf("sub model requests=%d", len(requests))
	}
	manager := recovery.NewRecoveryManager(a.SessionDir())
	snapshot, err := manager.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Pause == nil || !snapshot.Pause.CheckpointComplete || len(snapshot.Pause.PendingInputs) != 2 || snapshot.Pause.InputDeliveryRevision == 0 {
		t.Fatalf("final checkpoint=%#v", snapshot.Pause)
	}
	subMessages, err := manager.LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, msg := range subMessages {
		if msg.Content == "sub response retained" {
			found = true
		}
	}
	if !found {
		t.Fatal("completed sub response was not saved")
	}
	for _, input := range snapshot.Pause.PendingInputs {
		if input.Content == "sub reserved input" {
			if _, err := os.Stat(input.Parts[1].ImagePath); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = manager.Close()
	b := newTestMainAgent(t, a.ContentRoot())
	b.markAgentsMDReady()
	b.MarkSkillsReady()
	b.markMCPReady()
	nextProvider := &blockingStreamProvider{}
	b.swapLLMClientWithRef(testLLMClientWithProvider(nextProvider), "test-model", 8192, "sample/test-model")
	configureNestedDelegationTestRuntime(b, 1)
	b.agentConfigs[b.activeConfig.Name] = b.activeConfig
	loaded, err := b.loadSessionState(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	nextLock, err := recovery.AcquireSessionLock(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	b.SetSessionLock(nextLock)
	b.activateLoadedSession(loaded)
	if !b.sessionExecutionPaused() {
		t.Fatal("ordinary resume did not install paused admission")
	}
	restoredRecord := b.taskRecordByTaskID(sub.taskID)
	if restoredRecord == nil || !restoredRecord.RuntimeParked || restoredRecord.State != string(SubAgentStateIdle) {
		t.Fatalf("durable sub restored with wrong state: %#v", restoredRecord)
	}
	if len(b.pause.parkedInputs[sub.taskID]) != 2 {
		t.Fatalf("parked task pending inputs=%#v", b.pause.parkedInputs)
	}
	startMainAgentLoopForTest(t, b)
	if requests, _ := nextProvider.snapshot(); len(requests) != 0 {
		t.Fatal("ordinary resume started model work")
	}
	b.subs.mu.RLock()
	live := b.subs.subAgents[sub.instanceID]
	b.subs.mu.RUnlock()
	if live != nil {
		t.Fatal("ordinary resume activated parked sub runtime")
	}
}

func TestSessionTakeoverResumesSubTasksUnderCapacityLimit(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"slot_released", "transferred_again"} {
		t.Run(scenario, func(t *testing.T) {
			a, _ := scenarioAgent(t)
			installTakeoverTestLock(t, a)
			configureNestedDelegationTestRuntime(a, 1)
			a.agentConfigs[a.activeConfig.Name] = a.activeConfig
			g := newResourceGovernor(config.OrchestrationConfig{MaxLiveRuntimes: 1})
			a.governor, a.sem = g, g.runtimeSlots
			response := &message.Response{StopReason: "tool_use", ToolCalls: []message.ToolCall{
				{ID: "complete-sample", Name: tools.NameComplete, Args: json.RawMessage(`{"summary":"Work completed"}`)},
			}}
			first := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: response, holdAfterStreams: true}}, streamedCh: make(chan struct{}), releaseCh: make(chan struct{})}
			second := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: response}}}
			providers := []llm.Provider{first, second}
			a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) {
				if len(providers) == 0 {
					t.Error("takeover launched an unexpected worker")
					return nil, errors.New("unexpected worker")
				}
				p := providers[0]
				providers = providers[1:]
				return testLLMClientWithProvider(p), nil
			})

			states := map[string]SubAgentState{"task-a": SubAgentStateRunning, "task-b": SubAgentStateRunning, "waiting": SubAgentStateWaitingOwner, "stopped": SubAgentStateCancelled}
			records := make(map[string]*DurableTaskRecord, len(states))
			sessionDir := a.SessionDir()
			for id, state := range states {
				instance := id + "-source"
				records[id] = &DurableTaskRecord{
					TaskID: id, LatestInstanceID: instance, InstanceHistory: []string{instance}, Attempt: 1,
					AgentDefName: "worker", TaskDesc: "Process sample data", State: string(state), RuntimeParked: true,
					OwnerAgentID: identity.MainAgentID, OwnerTaskID: identity.MainAgentID, Depth: 1,
				}
				writePausedTaskMeta(t, sessionDir, subAgentMeta{
					InstanceID: instance, TaskID: id, AgentDefName: "worker", State: string(state), WorkDir: a.ContentRoot(),
					OwnerAgentID: identity.MainAgentID, OwnerTaskID: identity.MainAgentID, Depth: 1,
				})
			}
			if err := persistDurableTaskRecords(sessionDir, records); err != nil {
				t.Fatal(err)
			}
			manager := a.recoveryManager()
			if err := manager.RewriteLog("task-a-source", []message.Message{
				{Role: message.RoleUser, InputID: "staged", Content: "First constraint"},
				{Role: message.RoleAssistant, StopReason: "max_tokens", ThinkingBlocks: []message.ThinkingBlock{{Thinking: "Incomplete reasoning", Signature: "signature"}}},
			}); err != nil {
				t.Fatal(err)
			}
			if err := manager.RewriteLog("task-b-source", []message.Message{
				{Role: message.RoleUser, Content: "Process sample data"},
				{Role: message.RoleAssistant, Content: "The sample is processed", StopReason: "end_turn"},
			}); err != nil {
				t.Fatal(err)
			}
			transfer := testPauseIdentity(a)
			transfer.TransferID = "incoming-transfer"
			id := recovery.TakeoverCheckpointIdentity{TransferIdentity: transfer, CheckpointID: "incoming-checkpoint"}
			checkpoint := &recovery.SessionPauseCheckpoint{
				Identity: transfer, CheckpointID: id.CheckpointID, Paused: true, CheckpointComplete: true,
				ResumeTasks: []string{"task-a", "task-b"},
				PendingInputs: []recovery.PendingInput{
					{InputID: "queued", OwnerTaskID: "task-a", Sequence: 3, Revision: 1, Content: "Third constraint", Stage: recovery.PendingInputStageQueued},
					{InputID: "staged", OwnerTaskID: "task-a", Sequence: 1, Revision: 1, Content: "First constraint", Stage: recovery.PendingInputStageTranscriptStaged},
					{InputID: "context", OwnerTaskID: "task-a", Sequence: 2, Revision: 1, Content: "Second constraint", Stage: recovery.PendingInputStageQueued, ContextOnly: true},
				},
			}
			if err := manager.SaveSnapshot(&recovery.SessionSnapshot{Pause: checkpoint}); err != nil {
				t.Fatal(err)
			}
			if err := a.RestoreTakeoverAtStartup(id); err != nil {
				t.Fatal(err)
			}
			startMainAgentLoopForTest(t, a)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if a.subAgentByTaskID("task-a") != nil || a.subAgentByTaskID("task-b") != nil {
				t.Fatal("target started workers before confirmation")
			}
			queuedBefore := a.taskRecordByTaskID("task-b")
			if queuedBefore == nil || !queuedBefore.RuntimeParked || !canContinueTakeoverTask(queuedBefore) {
				t.Fatalf("second worker was not restored as runnable: %+v", queuedBefore)
			}
			if err := a.ConfirmSessionTakeover(ctx, a.takeoverActivation(id)); err != nil {
				t.Fatal(err)
			}
			sub := a.subAgentByTaskID("task-a")
			if sub == nil {
				t.Fatalf("worker did not acquire the slot: record=%+v markers=%v slots=%d", a.taskRecordByTaskID("task-a"), a.takeoverTaskMarkers(), len(a.sem))
			}
			select {
			case <-first.streamedCh:
			case <-ctx.Done():
				t.Fatalf("worker did not reach the provider: state=%s summary=%q started=%t flight=%t hasTurn=%t markers=%v", sub.State(), sub.LastSummary(), sub.started.Load(), sub.llmRequestInFlight.Load(), sub.currentTurn() != nil, a.takeoverTaskMarkers())
			}
			if state := sub.State(); state != SubAgentStateRunning {
				t.Fatalf("resumed worker is %s while its model request is in flight", state)
			}
			want := []string{"First constraint", "Second constraint", "Third constraint"}
			var got []string
			calls, _ := first.snapshot()
			for _, msg := range calls[0] {
				if msg.Role == message.RoleAssistant {
					t.Fatalf("thinking-only tail was sent with queued inputs: %#v", msg)
				}
				if slices.Contains(want, msg.Content) {
					got = append(got, msg.Content)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("first request inputs = %q, want %q", got, want)
			}
			for task, state := range map[string]string{"task-b": queuedBefore.State, "waiting": string(SubAgentStateWaitingOwner), "stopped": string(SubAgentStateCancelled)} {
				record := a.taskRecordByTaskID(task)
				if a.subAgentByTaskID(task) != nil || record == nil || record.State != state {
					t.Fatalf("task %s changed while the slot was occupied: %+v", task, record)
				}
			}
			if scenario == "transferred_again" {
				next := testPauseIdentity(a)
				if _, err := a.BeginSessionPause(ctx, SessionPauseRequest{Identity: next}); err != nil {
					t.Fatal(err)
				}
				close(first.releaseCh)
				waitPauseState(t, a, recovery.SessionPauseSaved)
				if err := a.ReleasePausedSession(next.TransferID); err != nil {
					t.Fatal(err)
				}
				reopened := recovery.NewRecoveryManager(sessionDir)
				defer reopened.Close()
				final, err := reopened.Recover()
				if err != nil {
					t.Fatal(err)
				}
				if final.Pause == nil || !final.Pause.CheckpointComplete || !slices.Equal(final.Pause.ResumeTasks, []string{"task-b"}) {
					t.Fatalf("repeat transfer lost the queued worker or kept the completed one: %+v", final.Pause)
				}
				if calls, _ := second.snapshot(); len(calls) != 0 {
					t.Fatal("second worker started on the draining source")
				}
				return
			}
			close(first.releaseCh)
			collectAgentEventsUntil(t, a.Events(), func(events []AgentEvent) bool {
				for _, event := range events {
					if e, ok := event.(AgentDoneEvent); ok && e.TaskID == "task-b" {
						return true
					}
				}
				return false
			})
			if _, err := a.QuestionSnapshots(ctx, QuestionSnapshotQuery{}); err != nil {
				t.Fatal(err)
			}
			calls, _ = second.snapshot()
			if len(calls) != 1 {
				t.Fatalf("plain-text worker resumed with %d requests, want one", len(calls))
			}
			index := message.LastConversationMessageIndex(calls[0])
			if index < 1 || calls[0][index-1].Content != "The sample is processed" ||
				calls[0][index].Role != message.RoleUser || !strings.HasPrefix(calls[0][index].Content, subAgentRecoveryNotePrefix) ||
				!strings.Contains(calls[0][index].Content, "call `complete`") {
				t.Fatalf("plain-text response did not receive a coordination recovery instruction: %#v", calls[0])
			}
			settlements, err := loadTaskSettlements(sessionDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range []string{"task-a", "task-b"} {
				key := taskAttemptKey{TaskID: task, Attempt: 1}
				if outcome := settlements[key]; outcome == nil || outcome.Outcome != string(SubAgentStateCompleted) {
					t.Fatalf("worker %s has no durable completion: %+v", task, outcome)
				}
			}
			durable, err := a.recoveryManager().Recover()
			if err != nil {
				t.Fatal(err)
			}
			if durable.Pause == nil || len(durable.Pause.ResumeTasks) != 0 {
				t.Fatalf("completed workers retained continuation markers: %+v", durable.Pause)
			}
		})
	}
}
