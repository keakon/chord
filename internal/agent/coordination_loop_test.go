package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// raisePendingTestRequest records an unanswered needs_repair request from sub
// to its owner, as an accepted escalate does.
func raisePendingTestRequest(t *testing.T, a *MainAgent, sub *SubAgent, reason string) *DurableAgentRequest {
	t.Helper()
	request, err := a.createAgentRequest(sub, tools.AgentRequestPayload{Kind: tools.EscalateKindNeedsRepair, Reason: reason})
	if err != nil {
		t.Fatalf("createAgentRequest: %v", err)
	}
	return request
}

// parkWaitingOwnerTaskForTest leaves sub's task the way an escalate leaves it:
// a parked waiting_owner record without a live runtime.
func parkWaitingOwnerTaskForTest(t *testing.T, a *MainAgent, sub *SubAgent) *DurableTaskRecord {
	t.Helper()
	record := cloneDurableTaskRecord(a.taskRecordByTaskID(sub.taskID))
	if record == nil {
		t.Fatalf("missing task record %s", sub.taskID)
	}
	record.State = string(SubAgentStateWaitingOwner)
	record.ResumePolicy = taskResumePolicyNotify
	record.RuntimeParked = true
	a.subs.mu.Lock()
	a.subs.taskRecords[sub.taskID] = record
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.mu.Unlock()
	if err := a.persistTaskRegistry(); err != nil {
		t.Fatalf("persistTaskRegistry: %v", err)
	}
	return cloneDurableTaskRecord(record)
}

func failOnRehydrate(t *testing.T, a *MainAgent) {
	t.Helper()
	a.llmFactory = func(string, []string, string) (*llm.Client, error) {
		t.Error("a wake=false message rehydrated the parked worker")
		return newTestLLMClient(), nil
	}
}

func cleanupLiveSubAgent(t *testing.T, live *SubAgent) {
	t.Helper()
	t.Cleanup(func() {
		live.cancel()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = live.waitDone(waitCtx)
	})
}

func checkpointSubAgentStateSection(t *testing.T, summary string) string {
	t.Helper()
	_, rest, ok := strings.Cut(summary, "## SubAgent State\n")
	if !ok {
		t.Fatalf("checkpoint has no SubAgent State section:\n%s", summary)
	}
	section, _, _ := strings.Cut(rest, "\n## ")
	return section
}

func TestParkedWaitingOwnerTaskStaysInCheckpointSubAgentState(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-parked-wait")
	request := raisePendingTestRequest(t, a, sub, "need the schema decision")
	parkWaitingOwnerTaskForTest(t, a, sub)

	infos := a.taskInfosForCompaction()
	var parked *SubAgentInfo
	for i := range infos {
		if infos[i].TaskID == sub.taskID {
			parked = &infos[i]
		}
	}
	if parked == nil || parked.State != string(SubAgentStateWaitingOwner) {
		t.Fatalf("compaction infos = %#v, want the parked waiting_owner task", infos)
	}
	wantSummary := "pending request " + request.CorrelationID + ": need the schema decision"
	if parked.LastSummary != wantSummary {
		t.Fatalf("parked summary = %q, want %q", parked.LastSummary, wantSummary)
	}

	checkpoints := map[string]string{
		"model-driven": ensureCompactionSubAgentSnapshot(validCompactionSummaryForTest("history-1.md"), infos),
		"fallback":     buildStructuredFallbackSummary("history-1.md", &compactionInput{}, fallbackAnchor{}, nil, nil, nil, infos),
	}
	for name, summary := range checkpoints {
		section := checkpointSubAgentStateSection(t, summary)
		for _, want := range []string{"task=" + sub.taskID, "state=waiting_owner", wantSummary} {
			if !strings.Contains(section, want) {
				t.Fatalf("%s SubAgent State missing %q:\n%s", name, want, section)
			}
		}
	}
}

func TestNotifyResponseWithoutWakeKeepsParkedWorkerWaiting(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	failOnRehydrate(t, a)
	sub := newControllableTestSubAgent(t, a, "adhoc-keep-waiting")
	request := raisePendingTestRequest(t, a, sub, "need the schema decision")
	a.recordSubAgentEscalation(sub, request.RequestMessageID)
	record := parkWaitingOwnerTaskForTest(t, a, sub)

	response := tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID,
		Message: "the schema is still under review; keep waiting", Kind: "clarification", NoWake: true,
	}
	handle, err := a.NotifySubAgentMessage(context.Background(), response)
	if err != nil {
		t.Fatalf("NotifySubAgentMessage: %v", err)
	}
	if handle.Status != taskHandleStatusRecorded || handle.Rehydrated || handle.AgentID != record.LatestInstanceID {
		t.Fatalf("handle = %#v, want a recorded reply to the parked instance", handle)
	}
	if live := a.subAgentByTaskID(sub.taskID); live != nil {
		t.Fatalf("wake=false response started runtime %s", live.instanceID)
	}
	got := a.taskRecordByTaskID(sub.taskID)
	if got == nil || got.State != string(SubAgentStateWaitingOwner) || !got.RuntimeParked || got.LatestInstanceID != record.LatestInstanceID {
		t.Fatalf("task record = %#v, want the same parked waiting_owner instance", got)
	}
	if got.EscalationCount != 0 || got.EscalationMailboxID != "" {
		t.Fatalf("escalation budget = (%d, %q), want cleared by the recorded answer", got.EscalationCount, got.EscalationMailboxID)
	}
	requests, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatalf("loadAgentRequests: %v", err)
	}
	if stored := requests[request.CorrelationID]; stored == nil || stored.State != agentRequestStateResponded || stored.Response == nil || stored.Response.DeliveredAt.IsZero() {
		t.Fatalf("request = %#v, want responded and delivered", stored)
	}
	transcript, err := a.recoveryManager().LoadMessages(record.LatestInstanceID)
	if err != nil || len(transcript) == 0 {
		t.Fatalf("LoadMessages = (%d messages, %v)", len(transcript), err)
	}
	last := transcript[len(transcript)-1]
	if last.Kind != message.KindSubAgentMailbox || last.Mailbox == nil || last.Mailbox.MessageType != string(AgentMessageTypeResponse) ||
		last.Mailbox.MessageID != "response-"+request.CorrelationID || !strings.Contains(last.Content, "keep waiting") {
		t.Fatalf("last transcript message = %#v, want the recorded response", last)
	}
	acks, err := loadSubAgentMailboxAcks(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	if ack := acks[request.RequestMessageID]; ack.Outcome != mailboxAckOutcomeConsumed || ack.ReplyMessageID == "" {
		t.Fatalf("request mailbox ack = %#v, want consumed with the reply", ack)
	}

	// A retry of the same answer is recognised as delivered.
	if again, err := a.NotifySubAgentMessage(context.Background(), response); err != nil || again.Message != "response already recorded" {
		t.Fatalf("retry = (%#v, %v), want already recorded", again, err)
	}
	// With nothing left unanswered the wait no longer expires.
	a.waitingOwnerExpiry = waitingOwnerExpiryPolicy{turns: 1 << 30, minWait: time.Hour, maxWait: time.Nanosecond}
	a.sweepSubAgentLifecycle()
	if rec := a.taskRecordByTaskID(sub.taskID); rec == nil || rec.State != string(SubAgentStateWaitingOwner) {
		t.Fatalf("task after sweep = %#v, want still waiting_owner", rec)
	}
}

func TestRecordedReplyPrecedesTheNextWakeInput(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	failOnRehydrate(t, a)
	sub := newControllableTestSubAgent(t, a, "adhoc-wake-order")
	request := raisePendingTestRequest(t, a, sub, "need the schema decision")
	parkWaitingOwnerTaskForTest(t, a, sub)
	if _, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "keep waiting for the review", NoWake: true,
	}); err != nil {
		t.Fatalf("NotifySubAgentMessage: %v", err)
	}

	provider := &blockingStreamProvider{
		streamedCh: make(chan struct{}),
		calls:      []scriptedStreamCall{{resp: &message.Response{}, holdAfterStreams: true}},
	}
	a.llmFactory = func(string, []string, string) (*llm.Client, error) { return testLLMClientWithProvider(provider), nil }
	handle, err := a.NotifySubAgent(context.Background(), sub.taskID, "the schema is approved; continue", "follow_up")
	if err != nil {
		t.Fatalf("NotifySubAgent: %v", err)
	}
	if !handle.Rehydrated {
		t.Fatalf("handle = %#v, want the real wake to rehydrate", handle)
	}
	live := a.subAgentByTaskID(sub.taskID)
	if live == nil {
		t.Fatal("wake left no live runtime")
	}
	cleanupLiveSubAgent(t, live)
	select {
	case <-provider.streamedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("rehydrated worker did not send a request")
	}
	seen, _ := provider.snapshot()
	replyAt, wakeAt := -1, -1
	for i, msg := range seen[0] {
		switch {
		case strings.Contains(msg.Content, "keep waiting for the review"):
			replyAt = i
		case strings.Contains(msg.Content, "the schema is approved"):
			wakeAt = i
		}
	}
	if replyAt < 0 || wakeAt < 0 || replyAt > wakeAt {
		t.Fatalf("recorded reply at %d, wake input at %d; want the reply first", replyAt, wakeAt)
	}
}

func TestPlainNotifyWithoutWakeRecordsMessageForParkedWaitingWorker(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	failOnRehydrate(t, a)
	sub := newControllableTestSubAgent(t, a, "adhoc-plain-wait")
	request := raisePendingTestRequest(t, a, sub, "need the schema decision")
	record := parkWaitingOwnerTaskForTest(t, a, sub)

	handle, err := a.NotifySubAgentWithoutWake(context.Background(), sub.taskID, "still checking the schema", "clarification")
	if err != nil {
		t.Fatalf("NotifySubAgentWithoutWake: %v", err)
	}
	if handle.Status != taskHandleStatusRecorded {
		t.Fatalf("handle = %#v, want recorded", handle)
	}
	if live := a.subAgentByTaskID(sub.taskID); live != nil {
		t.Fatalf("wake=false note started runtime %s", live.instanceID)
	}
	transcript, err := a.recoveryManager().LoadMessages(record.LatestInstanceID)
	if err != nil || len(transcript) == 0 {
		t.Fatalf("LoadMessages = (%d messages, %v)", len(transcript), err)
	}
	if last := transcript[len(transcript)-1]; last.Kind != message.KindSubAgentMailbox || last.Content != "[clarification] still checking the schema" {
		t.Fatalf("last transcript message = %#v, want the recorded note", last)
	}
	// A plain note answers nothing: the request is still open.
	if pending := a.pendingAgentRequestsForTask(sub.taskID, 0); len(pending) != 1 || pending[0].CorrelationID != request.CorrelationID {
		t.Fatalf("pending requests = %#v, want the original request", pending)
	}

	// wake=false only defers delivery to a worker waiting for its owner.
	idle := cloneDurableTaskRecord(record)
	idle.TaskID = "adhoc-parked-idle"
	idle.LatestInstanceID = "worker-idle"
	idle.InstanceHistory = []string{"worker-idle"}
	idle.State = string(SubAgentStateIdle)
	a.subs.mu.Lock()
	a.subs.taskRecords[idle.TaskID] = idle
	a.subs.mu.Unlock()
	if _, err := a.NotifySubAgentWithoutWake(context.Background(), idle.TaskID, "a note", ""); err == nil || !strings.Contains(err.Error(), tools.NotifyParamWake+"=false") {
		t.Fatalf("idle task error = %v, want the wake=false scope refusal", err)
	}
}

// nextEventOfType reads a.eventCh until an event of the wanted type arrives,
// discarding the worker's other traffic.
func nextEventOfType(t *testing.T, a *MainAgent, want string, match func(Event) bool) Event {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case evt := <-a.eventCh:
			if evt.Type == want && (match == nil || match(evt)) {
				return evt
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for event %s", want)
			return Event{}
		}
	}
}

func escalateOnlyProvider(reason string) *blockingStreamProvider {
	args, _ := json.Marshal(tools.AgentRequestPayload{Kind: tools.EscalateKindNeedsRepair, Reason: reason})
	return &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{
		ToolCalls:  []message.ToolCall{{ID: "call-escalate", Name: tools.NameEscalate, Args: args}},
		StopReason: "tool_use",
	}}}}
}

func TestEscalateOnlyAfterOwnerReplyReparksWithNotice(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "adhoc-repark")
	request := raisePendingTestRequest(t, a, sub, "need the schema decision")
	parkWaitingOwnerTaskForTest(t, a, sub)
	provider := escalateOnlyProvider("holding until the schema decision lands")
	a.llmFactory = func(string, []string, string) (*llm.Client, error) { return testLLMClientWithProvider(provider), nil }

	handle, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "keep holding", Kind: "clarification",
	})
	if err != nil || !handle.Rehydrated {
		t.Fatalf("NotifySubAgentMessage = (%#v, %v), want a rehydrated worker", handle, err)
	}
	live := a.subAgentByTaskID(sub.taskID)
	if live == nil {
		t.Fatal("reply left no live runtime")
	}
	cleanupLiveSubAgent(t, live)

	a.handleEscalate(nextEventOfType(t, a, EventEscalate, nil))

	a.subs.mu.RLock()
	requestCount := len(a.subs.agentRequests)
	a.subs.mu.RUnlock()
	if pending := a.pendingAgentRequestsForTask(sub.taskID, 0); len(pending) != 0 || requestCount != 1 {
		t.Fatalf("requests = %d (pending %#v), want no new request after the re-park", requestCount, pending)
	}
	evt := nextEventOfType(t, a, EventSubAgentMailbox, func(evt Event) bool {
		msg, ok := evt.Payload.(*SubAgentMailboxMessage)
		return ok && msg.TaskID == sub.taskID
	})
	notice := evt.Payload.(*SubAgentMailboxMessage)
	if notice.Kind != SubAgentMailboxKindNotice || notice.MessageType != AgentMessageTypeNotice || notice.Subtype != agentMessageSubtypeWaiting ||
		notice.RequiresAck || notice.Priority != SubAgentMailboxPriorityNotify || notice.CorrelationID != "" {
		t.Fatalf("owner mailbox = %#v, want a no-ack waiting notice", notice)
	}
	if !strings.Contains(notice.Summary, subAgentReparkedAfterReplyNotice) || !strings.Contains(notice.Payload, "holding until the schema decision lands") {
		t.Fatalf("notice text = (%q, %q), want the re-park notice with the worker message", notice.Summary, notice.Payload)
	}
	rec := a.taskRecordByTaskID(sub.taskID)
	if rec == nil || rec.State != string(SubAgentStateWaitingOwner) || rec.EscalationCount != 0 {
		t.Fatalf("task record = %#v, want waiting_owner without an escalation charge", rec)
	}
}

func TestEscalateAfterPlainWakeStillRaisesRequest(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "adhoc-plain-escalate")
	raisePendingTestRequest(t, a, sub, "need the schema decision")
	parkWaitingOwnerTaskForTest(t, a, sub)
	provider := escalateOnlyProvider("the new schema conflicts with the migration")
	a.llmFactory = func(string, []string, string) (*llm.Client, error) { return testLLMClientWithProvider(provider), nil }

	handle, err := a.NotifySubAgent(context.Background(), sub.taskID, "the schema changed; re-check the migration", "correction")
	if err != nil || !handle.Rehydrated {
		t.Fatalf("NotifySubAgent = (%#v, %v), want a rehydrated worker", handle, err)
	}
	live := a.subAgentByTaskID(sub.taskID)
	if live == nil {
		t.Fatal("wake left no live runtime")
	}
	cleanupLiveSubAgent(t, live)

	a.handleEscalate(nextEventOfType(t, a, EventEscalate, nil))
	if pending := a.pendingAgentRequestsForTask(sub.taskID, 0); len(pending) != 2 {
		t.Fatalf("pending requests = %#v, want the new escalation recorded", pending)
	}
}

func coordinationReminders(a *MainAgent) []message.Message {
	var out []message.Message
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.Kind == message.KindLoopNotice && strings.HasPrefix(msg.Content, coordinationStallReminderTitle+"\n") {
			out = append(out, msg)
		}
	}
	return out
}

func endMainTurnForTest(t *testing.T, a *MainAgent) {
	t.Helper()
	pumpMainAgentEvents(t, a, "reminder turn to settle", func() bool { return a.currentTurn() == nil && len(a.eventCh) == 0 })
}

func TestGlobalIdleRemindsMainOncePerPendingRequestSet(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{
		{resp: &message.Response{Content: "Still waiting on the worker.", StopReason: "end_turn"}},
		{resp: &message.Response{Content: "Still waiting on both workers.", StopReason: "end_turn"}},
	}}
	a.llmClient = testLLMClientWithProvider(provider)
	sub := newControllableTestSubAgent(t, a, "adhoc-stalled")
	first := raisePendingTestRequest(t, a, sub, "need the schema decision")
	parkWaitingOwnerTaskForTest(t, a, sub)

	a.emitGlobalIdleIfReady()
	if a.currentTurn() == nil {
		t.Fatal("idle session with an unanswered request did not wake main")
	}
	reminders := coordinationReminders(a)
	if len(reminders) != 1 {
		t.Fatalf("reminders = %d, want 1", len(reminders))
	}
	for _, want := range []string{"task_id=" + sub.taskID, "correlation_id=" + first.CorrelationID, "waiting=", "need the schema decision", coordinationStallKeyLinePrefix + first.CorrelationID} {
		if !strings.Contains(reminders[0].Content, want) {
			t.Fatalf("reminder missing %q:\n%s", want, reminders[0].Content)
		}
	}
	endMainTurnForTest(t, a)

	// The same pending set is not reminded again.
	a.emitGlobalIdleIfReady()
	if a.currentTurn() != nil || len(coordinationReminders(a)) != 1 {
		t.Fatalf("unchanged pending set reminded again (turn=%v reminders=%d)", a.currentTurn() != nil, len(coordinationReminders(a)))
	}

	// The decision is rebuilt from the persisted reminder after a restore.
	a.flushPersist()
	persisted, err := a.recoveryManager().LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	a.ctxMgr.RestoreMessages(persisted)
	a.emitGlobalIdleIfReady()
	if a.currentTurn() != nil || len(coordinationReminders(a)) != 1 {
		t.Fatal("restored session reminded an unchanged pending set again")
	}

	// A changed set is reminded.
	second := raisePendingTestRequest(t, a, sub, "need the migration order")
	a.emitGlobalIdleIfReady()
	if a.currentTurn() == nil {
		t.Fatal("changed pending set did not wake main")
	}
	reminders = coordinationReminders(a)
	if len(reminders) != 2 || !strings.Contains(reminders[1].Content, coordinationStallKeyLinePrefix+first.CorrelationID+", "+second.CorrelationID) {
		t.Fatalf("reminders = %#v, want a second reminder for both requests", reminders)
	}
	endMainTurnForTest(t, a)
}

func TestCoordinationReminderWaitsOutDeliberateHolds(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(*MainAgent){
		"delivery paused": func(a *MainAgent) { a.mailboxDeliveryPaused.Store(true) },
		"handoff wait":    func(a *MainAgent) { a.handoffWaitActive.Store(true) },
		"user question":   func(a *MainAgent) { a.questionWaiting.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newTestMainAgent(t, t.TempDir())
			sub := newControllableTestSubAgent(t, a, "adhoc-held")
			raisePendingTestRequest(t, a, sub, "need the schema decision")
			parkWaitingOwnerTaskForTest(t, a, sub)
			hold(a)
			if a.remindMainOfStalledRequests() || a.currentTurn() != nil || len(coordinationReminders(a)) != 0 {
				t.Fatal("reminder fired through a deliberate hold")
			}
		})
	}
}

func TestWaitingOwnerExpiryRequiresUnansweredRequestAndFreeOwner(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-expiry-precondition")
	if a.waitingOwnerExpiryApplies(sub.taskID, sub.Attempt(), "") {
		t.Fatal("expiry applied without an unanswered request")
	}
	raisePendingTestRequest(t, a, sub, "need the schema decision")
	if !a.waitingOwnerExpiryApplies(sub.taskID, sub.Attempt(), "") {
		t.Fatal("expiry did not apply to an unanswered request")
	}
	a.initQuestions()
	a.questions.records["question-1"] = QuestionSnapshot{
		ID: "question-1", TaskID: identity.MainAgentID, ScopeID: a.questions.scope,
		Item: tools.QuestionItem{Question: "Which schema?", ResponsePolicy: tools.QuestionPolicyUserRequired},
	}
	if a.waitingOwnerExpiryApplies(sub.taskID, sub.Attempt(), "") {
		t.Fatal("expiry applied while the owner waits for the user")
	}
	if !a.waitingOwnerExpiryApplies(sub.taskID, sub.Attempt(), "other-owner-task") {
		t.Fatal("another owner's user question blocked the expiry")
	}
}

func TestWorkerCoordinationPromptAsksForOneEscalationPerBlocker(t *testing.T) {
	t.Parallel()
	text := subAgentCoordinationPromptText(map[string]struct{}{tools.NameEscalate: {}, tools.NameNotify: {}})
	if !strings.Contains(text, tools.EscalateOncePerBlockerRule) {
		t.Fatalf("coordination prompt = %q, want the once-per-blocker rule", text)
	}
}
