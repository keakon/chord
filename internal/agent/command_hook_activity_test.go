package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/command"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type recordingActivityObserver struct {
	agentID  string
	activity ActivityType
	calls    int
}

type recordingBackgroundHookManager struct {
	envelopes []hook.Envelope
}

func (m *recordingBackgroundHookManager) Fire(context.Context, hook.Envelope) (*hook.Result, error) {
	return &hook.Result{Action: hook.ActionContinue}, nil
}

func (m *recordingBackgroundHookManager) FireBackground(_ context.Context, env hook.Envelope) {
	m.envelopes = append(m.envelopes, env)
}

func (m *recordingBackgroundHookManager) RunAutomation(context.Context, hook.Envelope) ([]hook.AutomationJobResult, error) {
	return nil, nil
}

func (*recordingBackgroundHookManager) HasSyncHooks(string) bool { return false }

func (r *recordingActivityObserver) OnAgentActivity(agentID string, activity ActivityType) {
	r.agentID = agentID
	r.activity = activity
	r.calls++
}

func TestSetActivityObserverAndEmitActivity(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	obs := &recordingActivityObserver{}
	a.SetActivityObserver(obs)

	a.emitActivity("main", ActivityStreaming, "planning")
	if obs.calls != 1 || obs.agentID != "main" || obs.activity != ActivityStreaming {
		t.Fatalf("observer = %+v, want one thinking notification for main", obs)
	}

	a.SetActivityObserver(nil)
	a.emitActivity("main", ActivityIdle, "done")
	if obs.calls != 1 {
		t.Fatalf("observer calls after unregister = %d, want 1", obs.calls)
	}
}

func TestEmitGlobalIdleWaitsForRunningSubAgent(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-1")
	sub.setState(SubAgentStateRunning, "working")

	if a.emitGlobalIdleIfReady() {
		t.Fatal("global idle emitted while SubAgent was running")
	}
	select {
	case evt := <-a.Events():
		t.Fatalf("unexpected event while SubAgent active: %T", evt)
	default:
	}

	sub.setState(SubAgentStateCompleted, "done")
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after the final running SubAgent completed")
	}
	select {
	case evt := <-a.Events():
		if _, ok := evt.(GlobalIdleEvent); !ok {
			t.Fatalf("event = %T, want GlobalIdleEvent", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for GlobalIdleEvent")
	}
	if a.emitGlobalIdleIfReady() {
		t.Fatal("duplicate global idle emitted without intervening work")
	}
}

func TestDispatchDoesNotRepeatGlobalIdleWithoutInterveningWork(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected initial global idle")
	}
	<-a.Events()

	a.dispatch(Event{Type: EventAgentLog, SourceID: "agent-1", Payload: "late informational event"})

	for len(a.outputCh) > 0 {
		if _, ok := (<-a.outputCh).(GlobalIdleEvent); ok {
			t.Fatal("unexpected repeated GlobalIdleEvent without intervening work")
		}
	}
}

func TestNonIdleActivityRearmsGlobalIdle(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected initial global idle")
	}
	<-a.Events()

	a.emitActivity("agent-1", ActivityStreaming, "working")
	a.emitActivity("agent-1", ActivityIdle, "")
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected a new GlobalIdleEvent after intervening SubAgent activity")
	}
	var idle *GlobalIdleEvent
	for _, evt := range drainAgentEvents(a.Events()) {
		if candidate, ok := evt.(GlobalIdleEvent); ok {
			idle = &candidate
		}
	}
	if idle == nil || idle.SuppressUserNotification {
		t.Fatalf("activity completion idle = %#v, want an unsuppressed GlobalIdleEvent", idle)
	}
}

func TestSilentBaselineSuppressesPendingCompletion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.setIdleAndDrainPending()
	a.markControlAction()

	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after silent control flow")
	}
	var idle *GlobalIdleEvent
	for _, event := range drainAgentEvents(a.Events()) {
		if candidate, ok := event.(GlobalIdleEvent); ok {
			idle = &candidate
		}
	}
	if idle == nil || !idle.SuppressUserNotification {
		t.Fatalf("silent control idle = %#v, want suppressed GlobalIdleEvent", idle)
	}
}

func TestGlobalIdleSuppressionFollowsActivitySinceLastIdle(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())

	// An agent that never ran must not surface an idle as a completion
	// notification (startup, navigation, or configuration quiescence).
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected initial global idle")
	}
	var idle *GlobalIdleEvent
	for _, evt := range drainAgentEvents(a.Events()) {
		if e, ok := evt.(GlobalIdleEvent); ok {
			idle = &e
		}
	}
	if idle == nil || !idle.SuppressUserNotification {
		t.Fatal("idle without prior work must suppress user notification")
	}

	// A real task runs to completion: the following idle must notify.
	a.newTurn("")
	a.emitGlobalIdleIfReady() // busy probe arms the saw-busy state
	a.setIdleAndDrainPending()
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after a completed task")
	}
	idle = nil
	for _, evt := range drainAgentEvents(a.Events()) {
		if e, ok := evt.(GlobalIdleEvent); ok {
			idle = &e
		}
	}
	if idle == nil || idle.SuppressUserNotification {
		t.Fatal("idle after a real task must surface a completion notification")
	}

	// The armed state is one-shot: a later idle without intervening work
	// suppresses again.
	a.globalIdle.Store(false)
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected a second global idle")
	}
	idle = nil
	for _, evt := range drainAgentEvents(a.Events()) {
		if e, ok := evt.(GlobalIdleEvent); ok {
			idle = &e
		}
	}
	if idle == nil || !idle.SuppressUserNotification {
		t.Fatal("idle after no intervening work must suppress again")
	}
}

func TestModelPoolSwitchAfterCompletedIdleStaysSilent(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	installPoolPolicyForTest(t, a)
	if err := a.ApplyInitialModel("provider/model-a"); err != nil {
		t.Fatalf("ApplyInitialModel: %v", err)
	}
	drainAgentEvents(a.Events())
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected initial global idle")
	}
	drainAgentEvents(a.Events())

	// A completed task is announced before a later model-pool switch. The
	// switch itself must remain silent.
	a.newTurn("")
	a.emitGlobalIdleIfReady() // busy probe arms the saw-busy state
	a.setIdleAndDrainPending()
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected completed task idle")
	}
	var completedIdle bool
	for _, evt := range drainAgentEvents(a.Events()) {
		if idle, ok := evt.(GlobalIdleEvent); ok && !idle.SuppressUserNotification {
			completedIdle = true
		}
	}
	if !completedIdle {
		t.Fatal("completed task idle was not user-visible")
	}
	a.SetCurrentModelPool("fast")
	dispatchPendingEvents(t, a)

	var idle *GlobalIdleEvent
	for _, evt := range drainAgentEvents(a.Events()) {
		if e, ok := evt.(GlobalIdleEvent); ok {
			idle = &e
		}
	}
	if idle == nil {
		t.Fatal("model-pool switch did not emit global idle")
	}
	if !idle.SuppressUserNotification {
		t.Fatal("model-pool switch emitted a task-completion notification")
	}
}

func TestModelPoolSwitchIsSilent(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	installPoolPolicyForTest(t, a)
	if err := a.ApplyInitialModel("provider/model-a"); err != nil {
		t.Fatalf("ApplyInitialModel: %v", err)
	}
	drainAgentEvents(a.Events())

	a.SetCurrentModelPool("fast")
	dispatchPendingEvents(t, a)

	if got := a.ModelPoolPolicy().CurrentModelPool(); got != "fast" {
		t.Fatalf("CurrentModelPool after switch = %q, want fast", got)
	}
	sawSuppressedIdle := false
	for _, evt := range drainAgentEvents(a.Events()) {
		switch e := evt.(type) {
		case ToastEvent:
			t.Fatalf("model-pool switch must not show a toast: %#v", e)
		case GlobalIdleEvent:
			sawSuppressedIdle = true
			if !e.SuppressUserNotification {
				t.Fatalf("model-pool switch idle must suppress user notification: %#v", e)
			}
		}
	}
	if !sawSuppressedIdle {
		t.Fatal("model-pool switch did not emit a suppressed global idle")
	}
}

func TestQueuedAutomaticWorkDoesNotArmCompletionNotification(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())

	// Queued automatic work (for example a pending user message the agent is
	// about to drain into a new turn) keeps the agent from going idle. The
	// probe that finds it must not arm the completion notification: the user
	// is not waiting on anything yet.
	a.pendingUserMessages = []pendingUserMessage{{Content: "queued task", FromUser: true}}
	if a.emitGlobalIdleIfReady() {
		t.Fatal("global idle emitted while work was queued")
	}
	a.pendingUserMessages = nil
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after work drained")
	}
	var idle *GlobalIdleEvent
	for _, evt := range drainAgentEvents(a.Events()) {
		if e, ok := evt.(GlobalIdleEvent); ok {
			idle = &e
		}
	}
	if idle == nil || !idle.SuppressUserNotification {
		t.Fatal("idle after only queued automatic work must stay silent")
	}

	// A queued task that actually runs arms the notification for its own
	// completion (the drain starts a real turn, which is real work).
	a.newTurn("")
	a.emitGlobalIdleIfReady() // busy probe arms the saw-busy state
	a.setIdleAndDrainPending()
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after the queued task ran")
	}
	idle = nil
	for _, evt := range drainAgentEvents(a.Events()) {
		if e, ok := evt.(GlobalIdleEvent); ok {
			idle = &e
		}
	}
	if idle == nil || idle.SuppressUserNotification {
		t.Fatal("completion of a real queued task must surface a notification")
	}
}

func TestGlobalIdleHookKeepsLastMainTurnID(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	a.newTurn("")
	turnID := a.currentTurnID()

	a.setIdleAndDrainPending()
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after main turn completed")
	}

	if len(hooks.envelopes) != 1 {
		t.Fatalf("background hook count = %d, want 1", len(hooks.envelopes))
	}
	env := hooks.envelopes[0]
	if env.Point != hook.OnIdle || env.TurnID != turnID {
		t.Fatalf("idle hook envelope = %#v, want point=%q turn_id=%d", env, hook.OnIdle, turnID)
	}
}

func TestEmitGlobalIdleWaitsForQueuedAutomaticWork(t *testing.T) {
	tests := []struct {
		name  string
		queue func(*MainAgent)
	}{
		{
			name: "pending user input",
			queue: func(a *MainAgent) {
				a.pendingUserMessages = []pendingUserMessage{{Content: "queued follow-up", FromUser: true}}
			},
		},
		{
			name: "automatic continuation prompt",
			queue: func(a *MainAgent) {
				a.pendingAutoContinuePrompt = "continue"
			},
		},
		{
			name: "internal event",
			queue: func(a *MainAgent) {
				a.sendEvent(Event{Type: EventSubAgentStateChanged})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			tt.queue(a)
			if a.emitGlobalIdleIfReady() {
				t.Fatal("global idle emitted while automatic work was queued")
			}
		})
	}
}

// TestGlobalIdleAfterFailedModelDrivenContinuation pins a settled turn that
// leaves the durable resume intent of an applied model-driven checkpoint
// behind: its continuation request failed before a response landed. Only an
// explicit continue or the next successful response retires the intent, so it
// must not hold back global idle, and the continue must still find it.
func TestGlobalIdleAfterFailedModelDrivenContinuation(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	turnID := a.turn.ID
	a.armModelDrivenAutoContinueResume()

	a.handleAgentError(Event{SourceID: "main", TurnID: turnID, Payload: errors.New("provider unavailable")})
	if a.turn != nil {
		t.Fatal("the failed continuation must settle its turn")
	}
	if a.pendingCompactionResume == nil {
		t.Fatal("the failed continuation must keep the durable resume intent for an explicit continue")
	}
	if a.hasQueuedAutomaticWork() {
		t.Fatal("a settled resume intent was reported as queued automatic work")
	}
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("global idle was held back by a settled resume intent")
	}
	deadline := time.After(time.Second)
	for {
		select {
		case evt := <-a.Events():
			if _, ok := evt.(GlobalIdleEvent); ok {
				a.applyPendingCompactionResumeOverlaysForContinue()
				if a.pendingAutoContinuePrompt == "" || a.pendingCompactionResume != nil {
					t.Fatalf("continue did not consume the resume intent: prompt=%q resume=%#v", a.pendingAutoContinuePrompt, a.pendingCompactionResume)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for GlobalIdleEvent")
		}
	}
}

// TestContinueDropsResumeIntentSupersededByNewerRequest pins the
// latest-request anchor for a resume intent left behind by a failed
// checkpoint continuation: once a newer user request has settled without a
// response, continuing must resume that request instead of quoting the one the
// intent recorded. Without a newer request the intent still replays.
func TestContinueDropsResumeIntentSupersededByNewerRequest(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(map[bool]string{false: "no newer request", true: "newer request"}[newer], func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
			a.newTurn("")
			a.armModelDrivenAutoContinueResume()
			if got := a.pendingCompactionResume; got == nil || got.UserIntent != "first request" || got.Mode != compactionResumeModeReplayUserIntent {
				t.Fatalf("armed resume intent = %#v, want a replay of the first request", got)
			}
			a.handleAgentError(Event{SourceID: "main", TurnID: a.turn.ID, Payload: errors.New("provider unavailable")})
			if newer {
				a.handleUserMessage(Event{Payload: "second request"})
				if a.turn == nil {
					t.Fatal("the newer request did not start a turn")
				}
				a.handleAgentError(Event{SourceID: "main", TurnID: a.turn.ID, Payload: errors.New("provider unavailable")})
				if a.turn != nil {
					t.Fatal("the newer request's turn did not settle")
				}
			}

			a.applyPendingCompactionResumeOverlaysForContinue()
			if a.pendingCompactionResume != nil {
				t.Fatalf("continue left the resume intent recorded: %#v", a.pendingCompactionResume)
			}
			replay := a.pendingAutoContinueReplayPrompt
			if newer {
				if replay != "" || a.pendingAutoContinuePrompt != "" {
					t.Fatalf("superseded intent still steered the continue: auto=%q replay=%q", a.pendingAutoContinuePrompt, replay)
				}
				return
			}
			if !strings.Contains(replay, `"first request"`) {
				t.Fatalf("replay prompt = %q, want the recorded request", replay)
			}
		})
	}
}

// TestResumeOverlaysSkipReplayOfSupersededRequest pins the in-turn overlay
// path: a request merged after the intent was recorded leads the
// continuation, so the overlay keeps the continue instruction but does not
// quote the older request as the latest one.
func TestResumeOverlaysSkipReplayOfSupersededRequest(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.newTurn("")
	a.armModelDrivenAutoContinueResume()
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "second request"})

	a.applyPendingCompactionResumeOverlays(a.pendingCompactionResume)
	if a.pendingAutoContinuePrompt == "" {
		t.Fatal("overlay dropped the continue instruction")
	}
	if a.pendingAutoContinueReplayPrompt != "" {
		t.Fatalf("overlay replayed the superseded request: %q", a.pendingAutoContinueReplayPrompt)
	}
}

func TestCompactionResumeAfterAttachmentOnlyRequest(t *testing.T) {
	for _, kind := range []message.ContentPartType{message.ContentPartImage, message.ContentPartPDF} {
		t.Run(kind.String(), func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
			a.newTurn("")
			a.armModelDrivenAutoContinueResume()
			if state := a.pendingCompactionResume; state == nil || state.UserIntent != "first request" || state.Mode != compactionResumeModeReplayUserIntent {
				t.Fatalf("expected a replayable checkpoint, got %#v", state)
			}
			a.ctxMgr.Append(message.Message{Role: message.RoleUser, Parts: []message.ContentPart{{Type: kind, ImagePath: "sample"}}})
			a.ctxMgr.Append(message.Message{Role: message.RoleUser, Kind: message.KindLoopNotice, Content: "first request"})

			a.applyPendingCompactionResumeOverlays(a.pendingCompactionResume)
			if a.pendingAutoContinuePrompt == "" || a.pendingAutoContinueReplayPrompt != "" {
				t.Fatalf("in-turn continuation: auto=%q replay=%q", a.pendingAutoContinuePrompt, a.pendingAutoContinueReplayPrompt)
			}
			a.pendingAutoContinuePrompt = ""
			a.applyPendingCompactionResumeOverlaysForContinue()
			if a.pendingCompactionResume != nil || a.pendingAutoContinuePrompt != "" || a.pendingAutoContinueReplayPrompt != "" {
				t.Fatalf("explicit continuation reused the previous request: pending=%#v auto=%q replay=%q", a.pendingCompactionResume, a.pendingAutoContinuePrompt, a.pendingAutoContinueReplayPrompt)
			}

			a.armOversizeAutoContinueResume()
			if got := a.pendingCompactionResume; got == nil || got.UserIntent != "" || got.AwaitUserInput || got.Mode != compactionResumeModeSyntheticContinue {
				t.Fatalf("expected continuation without replay or waiting, got %#v", got)
			}
		})
	}
}

func TestGlobalIdleWaitsForQueuedSubAgentInput(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-queued-input")
	sub.setState(SubAgentStateIdle, "finishing previous request")
	if !sub.InjectUserMessage("mailbox follow-up") {
		t.Fatal("InjectUserMessage() = false")
	}

	if a.emitGlobalIdleIfReady() {
		t.Fatal("global idle emitted while SubAgent input was queued")
	}
	select {
	case evt := <-a.Events():
		if _, ok := evt.(GlobalIdleEvent); ok {
			t.Fatal("unexpected GlobalIdleEvent while SubAgent input was queued")
		}
	default:
	}
	<-sub.inputCh
	sub.setState(SubAgentStateCompleted, "done")
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle after queued SubAgent input was drained")
	}
}

func TestGlobalIdleDrainsActionableOwnerMailboxBeforeNotifying(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	owner := newControllableTestSubAgent(t, a, "task-owner")
	owner.setState(SubAgentStateIdle, "finishing previous request")
	a.enqueueOwnedSubAgentMailbox(SubAgentMailboxMessage{
		MessageID:    "child-complete-1",
		AgentID:      "child-1",
		TaskID:       "task-child",
		OwnerAgentID: owner.instanceID,
		OwnerTaskID:  owner.taskID,
		Kind:         SubAgentMailboxKindCompleted,
		Priority:     SubAgentMailboxPriorityUrgent,
		Summary:      "child completed",
	})

	if a.emitGlobalIdleIfReady() {
		t.Fatal("global idle emitted instead of resuming mailbox owner")
	}
	if owner.State() != SubAgentStateRunning {
		t.Fatalf("owner.State() = %q, want running", owner.State())
	}
	select {
	case pending := <-owner.inputCh:
		if text := pendingUserMessageText(pending); !strings.Contains(text, "child completed") {
			t.Fatalf("queued owner message = %q, want child completion", text)
		}
	default:
		t.Fatal("expected actionable mailbox to queue owner follow-up")
	}
	if queued := a.ownedSubAgentMailboxes[owner.instanceID]; len(queued) != 0 {
		t.Fatalf("owned mailbox queue = %#v, want drained", queued)
	}
}

// TestProgressSnapshotWakesIdleMainTurnBeforeGlobalIdle pins the idle-wake
// semantics for progress/notice: a main-inbox progress snapshot pending while
// the main is idle is delivered (progress is runnable mailbox work), so global
// idle must stay suppressed until the drain has staged it into a main turn
// instead of reporting full idle past it.
func TestProgressSnapshotWakesIdleMainTurnBeforeGlobalIdle(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.replaceProgressMailboxWithinBudget(SubAgentMailboxMessage{
		MessageID: "worker-1-p1",
		AgentID:   "worker-1",
		TaskID:    "task-1",
		Kind:      SubAgentMailboxKindProgress,
		Summary:   "still working",
	})
	if a.currentTurn() != nil {
		t.Fatal("baseline main turn is not idle")
	}

	if a.emitGlobalIdleIfReady() {
		t.Fatal("global idle emitted while a progress snapshot was pending for the idle main")
	}
	if a.currentTurn() == nil {
		t.Fatal("pending progress did not wake the idle main into a delivery turn")
	}
	if len(a.pendingSubAgentMailboxes) != 1 || a.pendingSubAgentMailboxes[0] == nil || a.pendingSubAgentMailboxes[0].MessageID != "worker-1-p1" {
		t.Fatalf("pending batch = %#v, want the staged progress snapshot", a.pendingSubAgentMailboxes)
	}
}

func TestCompletedSubAgentMailboxStartsMainTurnBeforeGlobalIdle(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-1")
	sub.setState(SubAgentStateCompleted, "done")

	a.handleSubAgentMailboxEvent(Event{
		SourceID: sub.instanceID,
		Payload: &SubAgentMailboxMessage{
			MessageID: "worker-1-1",
			AgentID:   sub.instanceID,
			TaskID:    sub.taskID,
			Kind:      SubAgentMailboxKindCompleted,
			Summary:   "done",
		},
	})

	if a.currentTurn() == nil {
		t.Fatal("completed SubAgent mailbox did not start the main summary turn")
	}
	if got := len(a.pendingSubAgentMailboxes); got != 1 {
		t.Fatalf("pending completion mailbox count = %d, want 1", got)
	}
	if a.pendingSubAgentMailboxes[0] == nil || a.pendingSubAgentMailboxes[0].MessageID != "worker-1-1" {
		t.Fatalf("pending completion mailbox = %#v, want worker-1-1", a.pendingSubAgentMailboxes[0])
	}
	if a.emitGlobalIdleIfReady() {
		t.Fatal("global idle emitted while the main summary turn was active")
	}
}

func TestMainMailboxOverlayPersistsExactModelMessage(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	mailbox := &SubAgentMailboxMessage{
		MessageID: "worker-1-1",
		AgentID:   "worker-1",
		TaskID:    "task-1",
		Kind:      SubAgentMailboxKindCompleted,
		Summary:   "finished review",
	}
	a.pendingSubAgentMailboxes = []*SubAgentMailboxMessage{mailbox}

	overlays := a.buildTurnOverlayMessages()
	if len(overlays) != 1 {
		t.Fatalf("overlay count = %d, want 1", len(overlays))
	}
	wantContent := "<system-reminder>\n" + formatSubAgentMailboxInjectionText(mailbox) + "\n</system-reminder>"
	got := overlays[0]
	if got.Content != wantContent || got.Kind != message.KindSubAgentMailbox || got.Mailbox == nil {
		t.Fatalf("overlay = %#v, want durable mailbox message", got)
	}
	if got.Mailbox.MessageID != "worker-1-1" || got.Mailbox.Kind != "completed" {
		t.Fatalf("mailbox metadata = %#v", got.Mailbox)
	}
	ctx := a.ctxMgr.Snapshot()
	if len(ctx) != 1 || ctx[0].Content != got.Content || ctx[0].Mailbox == nil {
		t.Fatalf("context messages = %#v, want exact overlay persisted in context", ctx)
	}
	a.flushPersist()
	persisted, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	if len(persisted) != 1 || persisted[0].Content != got.Content || persisted[0].Mailbox == nil || persisted[0].Mailbox.MessageID != "worker-1-1" {
		t.Fatalf("persisted messages = %#v, want exact durable mailbox message", persisted)
	}
}

func TestMainMailboxRetryDoesNotDuplicateDurableMessage(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	mailbox := &SubAgentMailboxMessage{
		MessageID: "worker-1-1",
		AgentID:   "worker-1",
		TaskID:    "task-1",
		Kind:      SubAgentMailboxKindCompleted,
		Summary:   "finished review",
	}
	a.pendingSubAgentMailboxes = []*SubAgentMailboxMessage{mailbox}
	a.activeSubAgentMailboxes = []*SubAgentMailboxMessage{mailbox}
	a.activeSubAgentMailbox = mailbox
	a.activeSubAgentMailboxAck = true
	first := a.buildTurnOverlayMessages()

	a.markActiveSubAgentMailboxAck(false)
	a.requeueActiveSubAgentMailbox()
	a.activeSubAgentMailboxes = nil
	a.activeSubAgentMailbox = nil
	a.pendingSubAgentMailboxes = nil
	if !a.stageNextSubAgentMailboxBatch() {
		t.Fatal("retry mailbox was not restaged")
	}
	second := a.buildTurnOverlayMessages()
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("overlay counts = (%d, %d), want one delivery per request", len(first), len(second))
	}
	prepared, _ := applyTurnOverlayMessages(a.ctxMgr.Snapshot(), second)
	if got := countSubAgentMailboxMessages(prepared, mailbox.MessageID); got != 1 {
		t.Fatalf("request mailbox copies = %d, want 1", got)
	}
	a.flushPersist()
	if got := countSubAgentMailboxMessages(a.ctxMgr.Snapshot(), mailbox.MessageID); got != 1 {
		t.Fatalf("context mailbox copies = %d, want 1", got)
	}
	persisted, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	if got := countSubAgentMailboxMessages(persisted, mailbox.MessageID); got != 1 {
		t.Fatalf("persisted mailbox copies = %d, want 1", got)
	}
}

func countSubAgentMailboxMessages(messages []message.Message, messageID string) int {
	count := 0
	for _, msg := range messages {
		if msg.Kind == message.KindSubAgentMailbox && msg.Mailbox != nil && msg.Mailbox.MessageID == messageID {
			count++
		}
	}
	return count
}

// TestApplyTurnOverlayMessagesAppendsTransientOverlaysAfterDurableTail pins the
// cache-safe overlay position: durable mailbox messages keep their persisted
// conversation position and request-scoped hints go after them, so the prompt
// prefix up to the last durable message stays byte-stable across requests.
func TestApplyTurnOverlayMessagesAppendsTransientOverlaysAfterDurableTail(t *testing.T) {
	base := []message.Message{{Role: "user", Content: "request"}, {Role: "assistant", Content: "working"}}
	mailbox := message.Message{Role: "user", Content: "mailbox", Kind: message.KindSubAgentMailbox}
	transient := message.Message{Role: "user", Content: "runtime hint"}

	got, tailCount := applyTurnOverlayMessages(base, []message.Message{mailbox, transient})
	if tailCount != 1 {
		t.Fatalf("tailCount = %d, want 1", tailCount)
	}
	if len(got) != 4 {
		t.Fatalf("message count = %d, want 4", len(got))
	}
	if got[0].Content != "request" || got[1].Content != "working" || got[2].Content != "mailbox" || got[3].Content != "runtime hint" {
		t.Fatalf("message order = %#v", got)
	}
}

func TestApplyTurnOverlayMessagesDoesNotDuplicateExistingMailbox(t *testing.T) {
	mailbox := message.Message{
		Role:    message.RoleUser,
		Content: "mailbox",
		Kind:    message.KindSubAgentMailbox,
		Mailbox: &message.MailboxMetadata{MessageID: "worker-1-1"},
	}
	got, tailCount := applyTurnOverlayMessages([]message.Message{{Role: message.RoleUser, Content: "request"}, mailbox}, []message.Message{mailbox})
	if tailCount != 0 {
		t.Fatalf("tailCount = %d, want 0", tailCount)
	}
	if count := countSubAgentMailboxMessages(got, "worker-1-1"); count != 1 {
		t.Fatalf("mailbox copies = %d, want 1", count)
	}
}

func TestCustomSlashExpansionAndModelExpansion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.SetCustomCommands([]*command.Definition{
		{Name: "Review", Template: "Review this change:\n$ARGUMENTS"},
		{Name: "Explain", Template: "Explain the code"},
	})

	expanded, ok := a.customSlashExpansion("/review file.go")
	if !ok || expanded != "Review this change:\nfile.go" {
		t.Fatalf("customSlashExpansion review = (%q, %v)", expanded, ok)
	}
	expanded, ok = a.customSlashExpansion("/EXPLAIN topic")
	if !ok || expanded != "Explain the code\n\ntopic" {
		t.Fatalf("customSlashExpansion explain = (%q, %v)", expanded, ok)
	}
	if _, ok := a.customSlashExpansion("review file.go"); ok {
		t.Fatal("customSlashExpansion without slash should not match")
	}
	if _, ok := a.customSlashExpansion("/missing args"); ok {
		t.Fatal("customSlashExpansion unknown command should not match")
	}

	content, parts := a.expandSlashCommandForModel("  /review main.go  ", nil)
	if content != "Review this change:\nmain.go" || parts != nil {
		t.Fatalf("expandSlashCommandForModel content = %q parts=%#v", content, parts)
	}
	content, parts = a.expandSlashCommandForModel("ignored", []message.ContentPart{{Type: "text", Text: " /review part.go "}})
	if content != "Review this change:\npart.go" || parts != nil {
		t.Fatalf("expandSlashCommandForModel text part = %q parts=%#v", content, parts)
	}
	origParts := []message.ContentPart{{Type: "image"}, {Type: "text", Text: "/review image"}}
	content, parts = a.expandSlashCommandForModel("original", origParts)
	if content != "original" || len(parts) != len(origParts) {
		t.Fatalf("image parts should bypass expansion, got content=%q parts=%#v", content, parts)
	}
}

func TestExpandCommandTemplate(t *testing.T) {
	if got := expandCommandTemplate("Run: $ARGUMENTS", "go test"); got != "Run: go test" {
		t.Fatalf("placeholder expansion = %q", got)
	}
	if got := expandCommandTemplate("Run", "go test"); got != "Run\n\ngo test" {
		t.Fatalf("argument append expansion = %q", got)
	}
	if got := expandCommandTemplate("Run", ""); got != "Run" {
		t.Fatalf("empty argument expansion = %q", got)
	}
}

func TestAutomationFeedbackFormattingAndPolicies(t *testing.T) {
	result := hook.AutomationResult{
		Status:  hook.AutomationStatusFailed,
		Summary: "lint failed",
		Body:    "line1\nline2\nline3",
	}
	formatted := formatAutomationFeedback(hook.HookDef{Name: "lint", ResultFormat: hook.ResultFormatTail, MaxResultLines: 2}, result)
	for _, want := range []string{"[hook:lint]", "status: failed", "summary: lint failed", "line2\nline3"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatted feedback = %q, want substring %q", formatted, want)
		}
	}
	if strings.Contains(formatted, "line1") {
		t.Fatalf("formatted feedback = %q, tail format should omit first line", formatted)
	}

	if got := selectAutomationBody(hook.HookDef{ResultFormat: hook.ResultFormatFull}, result); got != result.Body {
		t.Fatalf("full body = %q", got)
	}
	if got := selectAutomationBody(hook.HookDef{}, result); got != result.Summary {
		t.Fatalf("default summary body = %q", got)
	}
	if got := trimAutomationBody("a\nb\nc", 2, 100); got != "a\nb" {
		t.Fatalf("trim lines = %q", got)
	}
	if got := trimAutomationBody("abcdef", 50, 3); got != "abc\n... (truncated)" {
		t.Fatalf("trim bytes = %q", got)
	}

	defaultTailLines := make([]string, hook.DefaultMaxResultLines+2)
	for i := range defaultTailLines {
		defaultTailLines[i] = fmt.Sprintf("line-%d", i)
	}
	defaultTail := selectAutomationBody(hook.HookDef{ResultFormat: hook.ResultFormatTail}, hook.AutomationResult{
		Body: strings.Join(defaultTailLines, "\n"),
	})
	gotLines := strings.Split(defaultTail, "\n")
	if len(gotLines) != hook.DefaultMaxResultLines {
		t.Fatalf("default tail lines = %d, want %d", len(gotLines), hook.DefaultMaxResultLines)
	}
	if gotLines[0] != defaultTailLines[2] || gotLines[len(gotLines)-1] != defaultTailLines[len(defaultTailLines)-1] {
		t.Fatalf("default tail = %q, want last %d lines", defaultTail, hook.DefaultMaxResultLines)
	}
	defaultTrim := trimAutomationBody(strings.Repeat("x", hook.DefaultMaxResultBytes+1), 0, 0)
	if !strings.HasSuffix(defaultTrim, "... (truncated)") {
		t.Fatalf("default trim = %q, want truncation suffix", defaultTrim)
	}
	if firstLine, _, _ := strings.Cut(defaultTrim, "\n"); len(firstLine) != hook.DefaultMaxResultBytes {
		t.Fatalf("default trim first line bytes = %d, want %d", len(firstLine), hook.DefaultMaxResultBytes)
	}

	if !shouldAppendAutomationResult(hook.HookDef{}, hook.AutomationResult{AppendContext: true}) {
		t.Fatal("AppendContext should force append")
	}
	if !shouldAppendAutomationResult(hook.HookDef{Result: hook.ResultAlwaysAppend}, hook.AutomationResult{}) {
		t.Fatal("always_append should append")
	}
	if !shouldAppendAutomationResult(hook.HookDef{Result: hook.ResultAppendOnFailure}, hook.AutomationResult{Status: hook.AutomationStatusFailed}) {
		t.Fatal("append_on_failure should append failed result")
	}
	if shouldAppendAutomationResult(hook.HookDef{Result: hook.ResultAppendOnFailure}, hook.AutomationResult{Status: hook.AutomationStatusSuccess}) {
		t.Fatal("append_on_failure should not append successful result")
	}

	for _, tc := range []struct {
		severity string
		want     string
	}{
		{severity: "warning", want: "warn"},
		{severity: "warn", want: "warn"},
		{severity: "error", want: "error"},
		{severity: "", want: "info"},
	} {
		if got := hookToastLevel(hook.AutomationResult{Severity: tc.severity}); got != tc.want {
			t.Fatalf("hookToastLevel(%q) = %q, want %q", tc.severity, got, tc.want)
		}
	}
}

// GlobalIdleEvent carries the session's running-job count captured on the
// main loop, so the headless idle cannot miss a job whose completion the loop
// consumes after emitting idle.
func TestGlobalIdleCarriesSessionRunningJobs(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	t.Cleanup(tools.ResetJobRegistryForTest())
	t.Cleanup(func() { tools.StopAllJobsForShutdown() })
	ctx := tools.WithSessionDir(t.Context(), a.SessionDir())
	ctx = tools.WithAgentID(ctx, "main")
	ctx = tools.WithEventSender(ctx, a)
	if _, err := tools.ExecuteJobForTest(ctx, "sleep 60", "watcher", nil); err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	otherCtx := tools.WithSessionDir(t.Context(), t.TempDir())
	otherCtx = tools.WithEventSender(tools.WithAgentID(otherCtx, "main"), a)
	if _, err := tools.ExecuteJobForTest(otherCtx, "sleep 60", "other session", nil); err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	if !a.emitGlobalIdleIfReady() {
		t.Fatal("expected global idle")
	}
	var idle *GlobalIdleEvent
	for _, evt := range drainAgentEvents(a.Events()) {
		if candidate, ok := evt.(GlobalIdleEvent); ok {
			idle = &candidate
		}
	}
	if idle == nil || idle.RunningJobs != 1 {
		t.Fatalf("idle = %#v, want RunningJobs 1 for this session's job only", idle)
	}
}
