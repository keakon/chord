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

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func createPausedTakeoverTarget(t *testing.T, a *MainAgent, sid string) (string, recovery.TakeoverCheckpointIdentity) {
	t.Helper()
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionsDir, sid)
	id := recovery.TransferIdentity{SessionID: sid, TransferID: "transfer-sample", SourceRuntimeID: "source-runtime", SourceSessionEpoch: 1, Workspace: a.ContentRoot(), TargetKind: "tui", TargetInstanceID: "target-runtime"}
	manager := recovery.NewRecoveryManager(path)
	if err := manager.SaveSnapshot(&recovery.SessionSnapshot{Pause: &recovery.SessionPauseCheckpoint{Identity: id, Paused: true, CheckpointComplete: true, CheckpointID: "checkpoint-sample", PendingInputs: []recovery.PendingInput{{InputID: "input-sample", OwnerTaskID: identity.MainAgentID, Content: "pending instruction", FromUser: true, Stage: recovery.PendingInputStageQueued}}}}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	return path, recovery.TakeoverCheckpointIdentity{TransferIdentity: id, CheckpointID: "checkpoint-sample"}
}

func installTakeoverTestLock(t *testing.T, a *MainAgent) *recovery.SessionLock {
	t.Helper()
	lock, err := recovery.AcquireSessionLock(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	a.SetSessionLock(lock)
	return lock
}

func TestSessionTakeoverClosedOwnerRejectsInsteadOfReturningSuccess(t *testing.T) {
	a := newReadyTestMainAgent(t)
	a.signalStopping()
	if err := a.ResumePausedSession(context.Background(), "target", recovery.TakeoverCheckpointIdentity{}); !errors.Is(err, ErrAgentShutdown) {
		t.Fatalf("error=%v", err)
	}
}

func TestSessionTakeoverPublicActivationRestoresEmptyPausedCheckpoint(t *testing.T) {
	a, provider := scenarioAgent(t)
	installTakeoverTestLock(t, a)
	path, id := createPausedTakeoverTarget(t, a, "paused-target")
	defer expectDiagnosticsRetired(t, a, true)()
	oldGate := a.sessionExecutionGate()
	startMainAgentLoopForTest(t, a)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := a.ResumePausedSession(ctx, id.SessionID, id); err != nil {
		t.Fatal(err)
	}
	if a.SessionDir() != path || a.sessionExecutionPaused() || !oldGate.Snapshot().Paused {
		t.Fatal("target was not activated or old gate remained open")
	}
	if len(a.PendingSessionInputs()) != 1 {
		t.Fatal("zero-message checkpoint lost accepted input")
	}
	if calls, _ := provider.snapshot(); len(calls) != 0 {
		t.Fatal("restoring empty checkpoint started a model")
	}
}

func TestSessionTakeoverIdleMainPreservesMailboxDeliveryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold recovery.MailboxDeliveryHold
	}{
		{name: "active delivery"},
		{name: "ordinary restore", hold: recovery.MailboxHoldRestore},
		{name: "user cancelled", hold: recovery.MailboxHoldExplicitResume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, _ := scenarioAgent(t)
			installTakeoverTestLock(t, source)
			persistRestorableSession(t, source.SessionDir())
			var queuedInput string
			switch tc.hold {
			case recovery.MailboxHoldRestore:
				queuedInput = seedRestoredDeliveryQueue(t, source)
				if err := os.MkdirAll(filepath.Join(source.SessionDir(), "subagents"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeBackgroundResultMailboxRow(t, source.SessionDir(), "saved-mail", "Check the build")
				if err := source.RestoreSessionAtStartup(); err != nil {
					t.Fatal(err)
				}
			case recovery.MailboxHoldExplicitResume:
				source.newTurn("")
				source.dispatch(source.abortTurn(source.turn, true))
			}
			id := testPauseIdentity(source)
			startMainAgentLoopForTest(t, source)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			lease, err := source.sessionExecutionGate().TryBegin(executiongate.Tool, "sample")
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Finish()
			status, err := source.BeginSessionPause(ctx, SessionPauseRequest{Identity: id})
			if err != nil || status.State != recovery.SessionPauseDraining {
				t.Fatalf("begin pause: status=%+v, error=%v", status, err)
			}
			if tc.hold != recovery.MailboxHoldRestore {
				job := backgroundResultPayload(source.instanceID, "drained-job", "Check the build")
				job.SessionDir = source.SessionDir()
				if !source.sendEventUntil(Event{Type: EventJobFinished, SourceID: source.instanceID, Payload: job}, ctx.Done()) {
					t.Fatal("could not send the drained job result")
				}
				if _, err := source.QuestionSnapshots(ctx, QuestionSnapshotQuery{}); err != nil {
					t.Fatal(err)
				}
			}
			lease.Finish()
			source.sendEvent(Event{Type: eventSessionPauseWake})
			saved := waitPauseState(t, source, recovery.SessionPauseSaved)
			if err := source.ReleasePausedSession(id.TransferID); err != nil {
				t.Fatal(err)
			}
			manager := recovery.NewRecoveryManager(source.SessionDir())
			defer manager.Close()
			snapshot, err := manager.Recover()
			if err != nil || snapshot == nil || snapshot.Pause == nil {
				t.Fatalf("recover checkpoint: snapshot=%+v, error=%v", snapshot, err)
			}
			if p := snapshot.Pause; p.ResumeMain != nil || p.MailboxDeliveryHold != tc.hold {
				t.Fatalf("idle checkpoint continuation=%+v, mailbox hold=%q, want %q", p.ResumeMain, p.MailboxDeliveryHold, tc.hold)
			}
			rows, err := loadSubAgentMailboxMessages(source.SessionDir())
			if err != nil || len(rows) != 1 || rows[0].Kind != SubAgentMailboxKindBackgroundResult {
				t.Fatalf("saved mailbox rows=%+v, error=%v", rows, err)
			}

			target := newTestMainAgentForRestore(t, source.ContentRoot(), source.SessionDir())
			installTakeoverTestLock(t, target)
			provider := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{Content: "Result noted", StopReason: "stop"}}}}
			target.swapLLMClientWithRef(testLLMClientWithProvider(provider), "test-model", 8192, "sample/test-model")
			checkpoint := recovery.TakeoverCheckpointIdentity{TransferIdentity: id, CheckpointID: saved.CheckpointID}
			if err := target.RestoreTakeoverAtStartup(checkpoint); err != nil {
				t.Fatal(err)
			}
			target.markAgentsMDReady()
			target.MarkSkillsReady()
			target.markMCPReady()
			prepareMainRequestDirectoryFixture(t, target)
			startMainAgentLoopForTest(t, target)
			if err := target.ConfirmSessionTakeover(ctx, target.takeoverActivation(checkpoint)); err != nil {
				t.Fatal(err)
			}
			if tc.hold != "" {
				if state := target.WaitingSubAgentMailboxMessages(); !target.mailboxDeliveryPaused.Load() || target.currentTurn() != nil ||
					len(state) != 1 || state[0].MessageID != rows[0].MessageID {
					t.Fatalf("takeover did not preserve the source mailbox hold: %+v", state)
				}
			}
			switch tc.hold {
			case recovery.MailboxHoldRestore:
				live := backgroundResultPayload(target.instanceID, "live-job", "Check the results")
				live.SessionDir = target.SessionDir()
				if !target.sendEventUntil(Event{Type: EventJobFinished, SourceID: target.instanceID, Payload: live}, ctx.Done()) {
					t.Fatal("could not send the live job result")
				}
			case recovery.MailboxHoldExplicitResume:
				target.ContinueFromContext()
			}
			waitForBlockingStreamProviderCalls(t, provider, 1)
			calls, _ := provider.snapshot()
			var copies int
			for _, msg := range calls[0] {
				if msg.Kind == message.KindBackgroundResult && msg.Mailbox != nil && msg.Mailbox.MessageID == rows[0].MessageID {
					copies++
				}
			}
			if copies != 1 {
				t.Fatalf("first target request had %d copies of the saved result, want 1", copies)
			}
			if queuedInput != "" {
				if !containsBackgroundResultContent(calls[0], "Check the results") {
					t.Fatal("first target request did not include the result that released the restore hold")
				}
				if state := target.InputQueueSnapshot(); state == nil || !state.RestoredHeld {
					t.Fatal("mailbox wake released the separate restored input hold")
				}
				for _, msg := range calls[0] {
					if msg.InputID == queuedInput {
						t.Fatal("mailbox wake dispatched restored user input")
					}
				}
			}
		})
	}
}

func TestSessionTakeoverStartupPreservesQuestionWait(t *testing.T) {
	for _, answerBeforeConfirmation := range []bool{false, true} {
		t.Run(map[bool]string{false: "wait_after_confirmation", true: "ready_at_confirmation"}[answerBeforeConfirmation], func(t *testing.T) {
			a, provider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "Decisions applied", StopReason: "stop"}})
			installTakeoverTestLock(t, a)
			questions := createTestQuestions(t, a, questionItems("First", "Second"), false).Result.QuestionIDs
			id := recovery.TakeoverCheckpointIdentity{
				SessionID:          filepath.Base(a.SessionDir()),
				TransferID:         "transfer-sample",
				SourceRuntimeID:    "source-runtime",
				SourceSessionEpoch: 1,
				Workspace:          a.ContentRoot(),
				TargetKind:         "gateway",
				TargetInstanceID:   "gateway-sample",
				CheckpointID:       "checkpoint-sample",
			}
			checkpoint := &recovery.SessionPauseCheckpoint{
				Identity: id.TransferIdentity, CheckpointID: id.CheckpointID, Paused: true, CheckpointComplete: true,
				MainWaitingForQuestions: true,
				ResumeMain:              &recovery.DeliveryWork{WorkID: "work-sample", Origin: recovery.DeliveryWorkContext, Outcome: recovery.DeliveryWorkActive},
			}
			if err := a.recoveryManager().SaveSnapshot(&recovery.SessionSnapshot{Pause: checkpoint}); err != nil {
				t.Fatal(err)
			}
			if err := a.RestoreTakeoverAtStartup(id); err != nil {
				t.Fatal(err)
			}
			startMainAgentLoopForTest(t, a)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			answer := func(questionID string) {
				t.Helper()
				r, err := a.ApplyQuestionOperation(ctx, QuestionOperation{Operation: QuestionOpAnswer, OperationID: "answer:" + questionID, QuestionID: questionID, Answers: []string{"yes"}})
				if err != nil || !r.Accepted {
					t.Fatalf("answer: %+v error=%v", r, err)
				}
				if _, err := a.QuestionSnapshots(ctx, QuestionSnapshotQuery{}); err != nil {
					t.Fatal(err)
				}
			}
			if answerBeforeConfirmation {
				for _, questionID := range questions {
					answer(questionID)
				}
				if !a.questionWaiting.Load() || !a.sessionExecutionPaused() {
					t.Fatal("answers opened the target before confirmation")
				}
			}
			if err := a.ConfirmSessionTakeover(ctx, a.takeoverActivation(id)); err != nil {
				t.Fatal(err)
			}
			if !answerBeforeConfirmation {
				answer(questions[0])
				if calls, _ := provider.snapshot(); !a.questionWaiting.Load() || len(calls) != 0 {
					t.Fatalf("one answer did not leave the original work waiting: %d requests", len(calls))
				}
				answer(questions[1])
			}
			collectAgentEventsUntil(t, a.Events(), func(events []AgentEvent) bool {
				for _, event := range events {
					if e, ok := event.(AssistantMessageEvent); ok && e.Text == "Decisions applied" {
						return true
					}
				}
				return false
			})
			calls, _ := provider.snapshot()
			if len(calls) != 1 || a.questionWaiting.Load() {
				t.Fatalf("ready wait resumed with %d requests, waiting=%v", len(calls), a.questionWaiting.Load())
			}
			var got int
			for _, msg := range calls[0] {
				var fact QuestionFact
				if err := json.Unmarshal(msg.Question, &fact); err == nil && fact.Result != nil {
					got++
				}
			}
			if got != len(questions) {
				t.Fatalf("request included %d durable answers, want %d", got, len(questions))
			}
		})
	}
}

func TestSessionTakeoverPreparesMainRequest(t *testing.T) {
	t.Parallel()
	const original = "Continue the sample analysis"
	const partial = "The first result is ready"
	for _, tc := range []struct {
		name       string
		tail       message.Message
		prefill    bool
		wantLast   message.Role
		wantPrompt string
	}{
		{"interrupted", message.Message{Content: partial, StopReason: "interrupted"}, false, message.RoleUser, streamContinueMessageText},
		{"supported prefill", message.Message{Content: partial, StopReason: "interrupted"}, true, message.RoleAssistant, ""},
		{"stripped tools", message.Message{Content: partial, StopReason: "tool_use"}, false, message.RoleUser, invalidToolCallRecoveryPrompt("")},
		{"thinking only", message.Message{ThinkingBlocks: []message.ThinkingBlock{{Thinking: "partial reasoning", Signature: "signature"}}, StopReason: "max_tokens"}, false, message.RoleUser, ""},
		{"empty", message.Message{StopReason: "length"}, false, message.RoleUser, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, provider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "Analysis completed", StopReason: "stop"}})
			if !tc.prefill {
				a.swapLLMClientWithRef(testLLMClientWithProvider(provider), "test-model", 8192, "sample/test-model")
			}
			installTakeoverTestLock(t, a)
			id := recovery.TakeoverCheckpointIdentity{TransferIdentity: testPauseIdentity(a), CheckpointID: "checkpoint-sample"}
			tail := tc.tail
			tail.Role = message.RoleAssistant
			manager := a.recoveryManager()
			if err := manager.RewriteLog(identity.MainAgentID, []message.Message{{Role: message.RoleUser, Content: original}, tail}); err != nil {
				t.Fatal(err)
			}
			checkpoint := &recovery.SessionPauseCheckpoint{
				Identity: id.TransferIdentity, CheckpointID: id.CheckpointID, Paused: true, CheckpointComplete: true,
				ResumeMain: &recovery.DeliveryWork{WorkID: "work-sample", Origin: recovery.DeliveryWorkContext, Outcome: recovery.DeliveryWorkActive},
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
			if err := a.ConfirmSessionTakeover(ctx, a.takeoverActivation(id)); err != nil {
				t.Fatal(err)
			}
			waitForBlockingStreamProviderCalls(t, provider, 1)
			calls, _ := provider.snapshot()
			msgs := calls[0]
			idx := message.LastConversationMessageIndex(msgs)
			if idx < 0 || msgs[idx].Role != tc.wantLast {
				t.Fatalf("first request did not end with %s: %#v", tc.wantLast, msgs)
			}
			var originals, assistants, prompts int
			for _, msg := range msgs {
				if msg.Content == original {
					originals++
				}
				if msg.Role == message.RoleAssistant {
					assistants++
					if msg.Content != partial || msg.StopReason != tail.StopReason {
						t.Errorf("first request changed the assistant tail: %#v", msg)
					}
				}
				if tc.wantPrompt != "" && strings.Contains(msg.Content, tc.wantPrompt) {
					prompts++
				}
			}
			if originals != 1 || (tail.Content != "" && assistants != 1) || (tail.Content == "" && assistants != 0) ||
				(tc.wantPrompt != "" && prompts != 1) {
				t.Fatalf("unexpected first request: %d original inputs, %d assistant messages, %d continuation prompts", originals, assistants, prompts)
			}
		})
	}
}

func TestSessionTakeoverKeepsTargetPausedWhenTailRewriteFails(t *testing.T) {
	t.Parallel()
	a, provider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "Analysis completed", StopReason: "stop"}})
	installTakeoverTestLock(t, a)
	id := recovery.TakeoverCheckpointIdentity{TransferIdentity: testPauseIdentity(a), CheckpointID: "checkpoint-sample"}
	manager := a.recoveryManager()
	if err := manager.RewriteLog(identity.MainAgentID, []message.Message{
		{Role: message.RoleUser, Content: "Analyze the sample"},
		{Role: message.RoleAssistant, StopReason: "max_tokens", ThinkingBlocks: []message.ThinkingBlock{{Thinking: "Incomplete reasoning", Signature: "signature"}}},
	}); err != nil {
		t.Fatal(err)
	}
	checkpoint := &recovery.SessionPauseCheckpoint{
		Identity: id.TransferIdentity, CheckpointID: id.CheckpointID, Paused: true, CheckpointComplete: true,
		ResumeMain: &recovery.DeliveryWork{WorkID: "work-sample", Origin: recovery.DeliveryWorkContext, Outcome: recovery.DeliveryWorkActive},
	}
	if err := manager.SaveSnapshot(&recovery.SessionSnapshot{Pause: checkpoint}); err != nil {
		t.Fatal(err)
	}
	if err := a.RestoreTakeoverAtStartup(id); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.SessionDir(), identity.MainSessionLogFilename)
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	startMainAgentLoopForTest(t, a)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := a.ConfirmSessionTakeover(ctx, a.takeoverActivation(id)); err == nil || !strings.Contains(err.Error(), "rewrite continuation transcript") {
		t.Fatalf("confirmation error = %v, want transcript rewrite failure", err)
	}
	durable, err := a.recoveryManager().Recover()
	if err != nil || durable == nil || durable.Pause == nil || !durable.Pause.Paused || durable.Pause.ActivationConfirmed || !a.sessionExecutionPaused() {
		t.Fatalf("failed rewrite activated the target: snapshot=%+v error=%v", durable, err)
	}
	if calls, _ := provider.snapshot(); len(calls) != 0 {
		t.Fatal("failed rewrite dispatched a request")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if err := a.ConfirmSessionTakeover(ctx, a.takeoverActivation(id)); err != nil {
		t.Fatal(err)
	}
	waitForBlockingStreamProviderCalls(t, provider, 1)
}

func TestSessionTakeoverResumesOriginalWorkWithDurableInputs(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{recovery.PendingInputStageClaimed, recovery.PendingInputStageStarted} {
		t.Run(stage, func(t *testing.T) {
			a, provider := scenarioAgent(t,
				scriptedStreamCall{resp: &message.Response{Content: "Original work completed", StopReason: "stop"}, holdAfterStreams: true},
				scriptedStreamCall{resp: &message.Response{Content: "Follow-up completed", StopReason: "stop"}},
			)
			provider.streamedCh, provider.releaseCh = make(chan struct{}), make(chan struct{})
			installTakeoverTestLock(t, a)
			dir := a.WorkDirSnapshot()
			work := recovery.DeliveryWork{WorkID: "original-work", Origin: recovery.DeliveryWorkUser, Outcome: recovery.DeliveryWorkActive}
			id := recovery.TakeoverCheckpointIdentity{TransferIdentity: testPauseIdentity(a), CheckpointID: "checkpoint-sample"}
			inputs := make([]recovery.PendingInput, 4)
			for i, text := range []string{"Original input", "First constraint", "Second constraint", "After completion"} {
				inputs[i] = recovery.PendingInput{
					InputID: text, OwnerTaskID: identity.MainAgentID, Sequence: int64(i + 1), Revision: 1, Content: text,
					WorkDir: dir.Path, WorktreeID: dir.WorktreeID, Stage: recovery.PendingInputStageQueued, DeliveryPolicy: recovery.InputDeliveryNextRequest,
				}
			}
			inputs[0].Stage, inputs[0].WorkID = stage, work.WorkID
			inputs[3].DeliveryPolicy, inputs[3].WaitWorkID = recovery.InputDeliveryAfterCompletion, work.WorkID
			manager := a.recoveryManager()
			queue, err := manager.SaveInputDelivery(0, &recovery.InputDeliveryState{
				SessionID: id.SessionID, Revision: 1, NextSequence: 4, Works: []recovery.DeliveryWork{work}, Inputs: inputs,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.RewriteLog(identity.MainAgentID, []message.Message{{Role: message.RoleUser, InputID: inputs[0].InputID, Content: inputs[0].Content}}); err != nil {
				t.Fatal(err)
			}
			checkpoint := &recovery.SessionPauseCheckpoint{
				Identity: id.TransferIdentity, CheckpointID: id.CheckpointID, Paused: true, CheckpointComplete: true,
				InputDeliveryRevision: queue.Revision, ResumeMain: &work,
			}
			if err := manager.SaveSnapshot(&recovery.SessionSnapshot{Pause: checkpoint}); err != nil {
				t.Fatal(err)
			}
			if err := a.RestoreTakeoverAtStartup(id); err != nil {
				t.Fatal(err)
			}
			startMainAgentLoopForTest(t, a)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			if err := a.ConfirmSessionTakeover(ctx, a.takeoverActivation(id)); err != nil {
				t.Fatal(err)
			}
			select {
			case <-provider.streamedCh:
			case <-ctx.Done():
				t.Fatalf("original work did not resume: %+v", a.InputQueueSnapshot())
			}
			manager = a.recoveryManager()
			inFlight, err := manager.LoadInputDelivery()
			if err != nil {
				t.Fatal(err)
			}
			if len(inFlight.Inputs) != 4 || len(inFlight.Works) != 1 || inFlight.Works[0] != work {
				t.Fatalf("original work lost its durable queue: %+v", inFlight)
			}
			for _, input := range inFlight.Inputs[:3] {
				if input.WorkID != work.WorkID || input.Stage != recovery.PendingInputStageStarted {
					t.Fatalf("request crossed without its original work permit: %+v", input)
				}
			}
			followup := inFlight.Inputs[3]
			if followup.Stage != recovery.PendingInputStageQueued || followup.WaitWorkID != work.WorkID {
				t.Fatalf("follow-up did not wait for the original work: %+v", followup)
			}
			close(provider.releaseCh)
			collectAgentEventsUntil(t, a.Events(), func(events []AgentEvent) bool {
				for _, evt := range events {
					if e, ok := evt.(InputQueueChangedEvent); ok && e.Snapshot.State != nil && len(e.Snapshot.State.Inputs) == 0 {
						return true
					}
				}
				return false
			})
			if _, err := a.QuestionSnapshots(ctx, QuestionSnapshotQuery{}); err != nil {
				t.Fatal(err)
			}
			inputIDs := func(msgs []message.Message) []string {
				var ids []string
				for _, m := range msgs {
					if m.Role == message.RoleUser && m.InputID != "" {
						ids = append(ids, m.InputID)
					}
				}
				return ids
			}
			calls, _ := provider.snapshot()
			want := []string{"Original input", "First constraint", "Second constraint", "After completion"}
			if len(calls) != 2 || !slices.Equal(inputIDs(calls[0]), want[:3]) || !slices.Equal(inputIDs(calls[1]), want) {
				t.Fatalf("requests did not consume the durable queue in order: %+v", calls)
			}
			durable, err := manager.Recover()
			if err != nil || durable.Pause.ResumeMain != nil {
				t.Fatalf("completed original work retained its continuation: %+v, %v", durable, err)
			}
			if err := a.Shutdown(5 * time.Second); err != nil {
				t.Fatal(err)
			}

			restarted := newTestMainAgent(t, a.ContentRoot())
			installTakeoverTestLock(t, restarted)
			restartedProvider := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{Content: "Unexpected replay", StopReason: "stop"}}}}
			restarted.swapLLMClientWithRef(testLLMClientWithProvider(restartedProvider), "test-model", 8192, "sample/test-model")
			restarted.markAgentsMDReady()
			restarted.MarkSkillsReady()
			restarted.markMCPReady()
			prepareMainRequestDirectoryFixture(t, restarted)
			if err := restarted.RestoreTakeoverAtStartup(id); err != nil {
				t.Fatal(err)
			}
			startMainAgentLoopForTest(t, restarted)
			if err := restarted.ConfirmSessionTakeover(ctx, restarted.takeoverActivation(id)); err != nil {
				t.Fatal(err)
			}
			if requests, _ := restartedProvider.snapshot(); restarted.currentTurn() != nil || len(requests) != 0 || !slices.Equal(inputIDs(restarted.GetMessages()), want) {
				t.Fatalf("restart repeated settled work or inputs: %d requests, input IDs %q", len(requests), inputIDs(restarted.GetMessages()))
			}
		})
	}
}

func TestSessionTakeoverRestoredEventPublishesCompletedState(t *testing.T) {
	a, _ := scenarioAgent(t)
	installTakeoverTestLock(t, a)
	_, id := createPausedTakeoverTarget(t, a, "paused-target")
	// An unbuffered reply keeps the handler inside its success path until the
	// restored state has been checked, before any deferred cleanup can run.
	reply := make(chan error)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	}()
	t.Cleanup(func() {
		select {
		case <-reply:
		case <-done:
		}
		<-done
	})
	collectAgentEventsUntil(t, a.Events(), func(events []AgentEvent) bool {
		for _, event := range events {
			if _, ok := event.(SessionRestoredEvent); ok {
				return true
			}
		}
		return false
	})
	if a.admissionPaused.Load() {
		t.Error("restored session retained switching admission state")
	}
}

func TestSessionTakeoverAllowsIdleAndCompletedWorkers(t *testing.T) {
	for _, state := range []SubAgentState{SubAgentStateIdle, SubAgentStateCompleted} {
		t.Run(string(state), func(t *testing.T) {
			a := newReadyTestMainAgent(t)
			installTakeoverTestLock(t, a)
			path, id := createPausedTakeoverTarget(t, a, "paused-target")
			sub := newControllableTestSubAgent(t, a, "worker-sample")
			sub.setState(state, "settled sample")
			reply := make(chan error, 1)
			a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
			waitTakeoverActivation(t, a, reply)
			if a.SessionDir() != path || a.sessionExecutionPaused() {
				t.Fatal("quiescent worker blocked takeover")
			}
		})
	}
}

func TestSessionTakeoverCurrentWriteFailureKeepsOldOwnership(t *testing.T) {
	a := newReadyTestMainAgent(t)
	oldLock := installTakeoverTestLock(t, a)
	oldPath, oldManager, oldGate := a.SessionDir(), a.recoveryManager(), a.sessionExecutionGate()
	path, id := createPausedTakeoverTarget(t, a, "paused-target")
	cause := errors.New("transcript append unavailable")
	a.persist.rememberFailure(persistEntry{recovery: oldManager, agentID: identity.MainAgentID}, cause)
	defer expectDiagnosticsRetired(t, a, true)()
	reply := make(chan error, 1)
	a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	if err := <-reply; !errors.Is(err, cause) {
		t.Fatalf("error=%v", err)
	}
	if a.SessionDir() != oldPath || a.sessionLock != oldLock || a.recoveryManager() != oldManager || oldGate.Snapshot().Paused {
		t.Fatal("failed save replaced or disabled current session")
	}
	if _, err := recovery.AcquireSessionLock(oldPath); err == nil {
		t.Fatal("failed save released current ownership")
	}
	newLock, err := recovery.AcquireSessionLock(path)
	if err != nil {
		t.Fatal("failed save retained target ownership")
	}
	_ = newLock.Release()
}

func TestSessionTakeoverCurrentSyncFailureKeepsOldSessionRecoverable(t *testing.T) {
	a := newReadyTestMainAgent(t)
	oldLock := installTakeoverTestLock(t, a)
	oldPath, oldManager := a.SessionDir(), a.recoveryManager()
	_, id := createPausedTakeoverTarget(t, a, "paused-target")
	if err := os.Symlink(t.TempDir(), filepath.Join(oldPath, "unavailable-entry")); err != nil {
		t.Fatal(err)
	}
	reply := make(chan error, 1)
	a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	if err := <-reply; err == nil {
		t.Fatal("sync failure was ignored")
	}
	if a.SessionDir() != oldPath || a.sessionLock != oldLock || a.recoveryManager() != oldManager {
		t.Fatal("sync failure activated target")
	}
	if err := os.Remove(filepath.Join(oldPath, "unavailable-entry")); err != nil {
		t.Fatal(err)
	}
	if err := oldManager.PersistMessage(identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "saved after retry"}); err != nil {
		t.Fatal("old writer was closed despite failed sync")
	}
}

func TestSessionTakeoverClosedCurrentWriterRetainsFrozenOwnership(t *testing.T) {
	a := newReadyTestMainAgent(t)
	oldLock := installTakeoverTestLock(t, a)
	oldPath, oldManager, gate := a.SessionDir(), a.recoveryManager(), a.sessionExecutionGate()
	path, id := createPausedTakeoverTarget(t, a, "paused-target")
	if err := oldManager.Close(); err != nil {
		t.Fatal(err)
	}
	reply := make(chan error, 1)
	a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	if err := <-reply; !errors.Is(err, recovery.ErrClosed) {
		t.Fatalf("error=%v", err)
	}
	a.pause.inputMu.Lock()
	inputClosed := a.pause.inputClosed
	a.pause.inputMu.Unlock()
	if a.SessionDir() != oldPath || a.sessionLock != oldLock || !gate.Snapshot().Paused || !inputClosed {
		t.Fatal("closed writer failure replaced or reopened unsafe current session")
	}
	if _, err := recovery.AcquireSessionLock(oldPath); err == nil {
		t.Fatal("closed writer failure released current ownership")
	}
	lock, err := recovery.AcquireSessionLock(path)
	if err != nil {
		t.Fatal("closed writer failure retained target lock")
	}
	_ = lock.Release()
}

func TestSessionTakeoverRejectsBackgroundWorkWithoutStoppingIt(t *testing.T) {
	restore := tools.ResetJobRegistryForTest()
	defer restore()
	a := newReadyTestMainAgent(t)
	oldLock := installTakeoverTestLock(t, a)
	oldPath := a.SessionDir()
	_, id := createPausedTakeoverTarget(t, a, "paused-target")
	jobCtx := tools.WithSessionDir(context.Background(), a.SessionDir())
	jobID, err := tools.ExecuteJobForTest(jobCtx, "sleep 60", "sample background task", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tools.StopJobByUser(a.SessionDir(), jobID, "test cleanup") })
	reply := make(chan error, 1)
	a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	var switchErr error
	select {
	case switchErr = <-reply:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for takeover rejection")
	}
	if switchErr == nil {
		t.Fatal("background work did not block takeover")
	}
	peek, ok := tools.PeekJobForDisplay(a.SessionDir(), jobID, 16)
	if !ok || peek.Status != "running" || a.SessionDir() != oldPath || a.sessionLock != oldLock {
		t.Fatal("takeover stopped active background work")
	}
}

func TestSessionTakeoverFreezesQueuedAuxiliaryAdmissionBeforeWaiting(t *testing.T) {
	a := newReadyTestMainAgent(t)
	installTakeoverTestLock(t, a)
	_, id := createPausedTakeoverTarget(t, a, "paused-target")
	gate := a.sessionExecutionGate()
	result := make(chan error, 1)
	a.outputWg.Go(func() {
		<-gate.Frozen()
		lease, err := gate.TryBegin(executiongate.LLM, "translation")
		if lease != nil {
			lease.Finish()
		}
		result <- err
	})
	reply := make(chan error, 1)
	a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	waitTakeoverActivation(t, a, reply)
	if err := <-result; !executiongate.IsPaused(err) {
		t.Fatalf("queued auxiliary error=%v", err)
	}
}

func waitTakeoverActivation(t *testing.T, a *MainAgent, reply <-chan error) {
	t.Helper()
	dispatchEventsUntil(t, a, func() bool {
		select {
		case err := <-reply:
			if err != nil {
				t.Fatal(err)
			}
			return true
		default:
			return false
		}
	})
}

func TestSessionTakeoverInFlightAuxiliaryKeepsAdmissionAndOwnership(t *testing.T) {
	a := newReadyTestMainAgent(t)
	oldLock := installTakeoverTestLock(t, a)
	oldPath, oldManager, gate := a.SessionDir(), a.recoveryManager(), a.sessionExecutionGate()
	path, id := createPausedTakeoverTarget(t, a, "paused-target")
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	leaseErr := make(chan error, 1)
	go func() {
		lease, err := gate.TryBegin(executiongate.LLM, "auxiliary")
		leaseErr <- err
		close(started)
		<-release
		lease.Finish()
		close(finished)
	}()
	<-started
	t.Cleanup(func() { close(release); <-finished })
	if err := <-leaseErr; err != nil {
		t.Fatal(err)
	}
	reply := make(chan error, 1)
	a.handleTakeoverTarget(sessionTakeoverTarget{ctx: t.Context(), sessionID: id.SessionID, identity: id, reply: reply})
	if err := <-reply; err == nil {
		t.Fatal("active auxiliary request did not reject takeover")
	}
	a.pause.inputMu.Lock()
	inputClosed := a.pause.inputClosed
	a.pause.inputMu.Unlock()
	if a.SessionDir() != oldPath || a.sessionLock != oldLock || a.recoveryManager() != oldManager || gate.Snapshot().Paused || inputClosed {
		t.Fatal("target preflight failure left old admission or ownership changed")
	}
	lease, err := gate.TryBegin(executiongate.Tool, "sample")
	if err != nil {
		t.Fatal("rejected takeover froze old admission")
	}
	lease.Finish()
	if err := oldManager.PersistMessage(identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "continue current session"}); err != nil {
		t.Fatal("rejected takeover closed old writer")
	}
	lock, err := recovery.AcquireSessionLock(path)
	if err != nil {
		t.Fatal("rejected takeover retained target lock")
	}
	_ = lock.Release()
}

func TestOrdinaryResumeAcceptsOnlyCompletePausedEmptyTranscript(t *testing.T) {
	for _, paused := range []bool{true, false} {
		t.Run(map[bool]string{true: "paused", false: "pending_before_dispatch"}[paused], func(t *testing.T) {
			for _, complete := range []bool{true, false} {
				t.Run(map[bool]string{true: "complete", false: "incomplete"}[complete], func(t *testing.T) {
					a, provider := scenarioAgent(t)
					path, id := createPausedTakeoverTarget(t, a, "paused-target")
					manager := recovery.NewRecoveryManager(path)
					snapshot, err := manager.Recover()
					if err != nil {
						t.Fatal(err)
					}
					snapshot.Pause.CheckpointComplete = complete
					snapshot.Pause.Paused = paused
					if err := manager.SaveSnapshot(snapshot); err != nil {
						t.Fatal(err)
					}
					_ = manager.Close()
					resolved, err := a.resolveResumeSessionPath(id.SessionID)
					if !complete {
						if err == nil {
							t.Fatal("incomplete empty checkpoint accepted")
						}
						if _, err := a.loadSessionState(path); err == nil {
							t.Fatal("incomplete empty checkpoint loaded")
						}
						return
					}
					if err != nil || resolved != path {
						t.Fatalf("resolved=%s, error=%v", resolved, err)
					}
					startMainAgentLoopForTest(t, a)
					a.ResumeSessionID(id.SessionID)
					deadline := time.NewTimer(5 * time.Second)
					defer deadline.Stop()
					for {
						select {
						case event := <-a.Events():
							if _, ok := event.(SessionRestoredEvent); ok {
								if !a.sessionExecutionPaused() || len(a.PendingSessionInputs()) != 1 {
									t.Fatal("ordinary resume did not preserve paused inputs")
								}
								if calls, _ := provider.snapshot(); len(calls) != 0 {
									t.Fatal("ordinary paused resume started model")
								}
								return
							}
						case <-deadline.C:
							t.Fatal("ordinary empty paused resume did not complete")
						}
					}
				})
			}
		})
	}
}

func TestOrdinaryResumeRejectsEmptyUnpausedCheckpointWithoutPendingInput(t *testing.T) {
	a := newReadyTestMainAgent(t)
	path, id := createPausedTakeoverTarget(t, a, "paused-target")
	manager := recovery.NewRecoveryManager(path)
	snapshot, err := manager.Recover()
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Pause.Paused = false
	snapshot.Pause.PendingInputs = nil
	if err := manager.SaveSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.resolveResumeSessionPath(id.SessionID); err == nil {
		t.Fatal("empty running checkpoint accepted without pending input")
	}
	if _, err := a.loadSessionState(path); err == nil {
		t.Fatal("empty running checkpoint loaded without pending input")
	}
}
