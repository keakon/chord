package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func newBlockedMailboxTaskAgent(t *testing.T) (*MainAgent, *DurableTaskRecord) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	mailboxPath := filepath.Join(a.sessionDir, "subagents", "mailbox.jsonl")
	if err := os.MkdirAll(filepath.Dir(mailboxPath), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	corrupt := `{"message_id":"mailbox-prefix-1","agent_id":"restorer","task_id":"other-task"}` + "\nnot-json\n" +
		`{"message_id":"mailbox-suffix-1","agent_id":"restorer","task_id":"other-task"}` + "\n"
	if err := os.WriteFile(mailboxPath, []byte(corrupt), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rm := recovery.NewRecoveryManager(a.sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "resume this session"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	rm.Close()
	loaded, err := a.loadSessionState(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState: %v", err)
	}
	if len(loaded.MailboxMessages) != 1 || loaded.MailboxMessages[0].MessageID != "mailbox-prefix-1" {
		t.Fatalf("restored mailbox prefix = %#v, want valid mailbox-prefix-1 row", loaded.MailboxMessages)
	}
	restoreErr := loaded.MailboxWritesBlockedErr
	if restoreErr == nil {
		t.Fatal("corrupt mailbox restore did not block writes")
	}
	corruption, ok := errors.AsType[*MailboxLogCorruptionError](restoreErr)
	if !ok || corruption.Path != mailboxPath {
		t.Fatalf("restore cause = %#v, want *MailboxLogCorruptionError for %s", restoreErr, mailboxPath)
	}
	a.activateLoadedSession(loaded)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"restorer": {
			Name:   "restorer",
			Mode:   config.AgentModeSubAgent,
			Models: map[string][]string{"default": {"test/test-model"}},
		},
	})
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) { return newTestLLMClient(), nil })
	record := &DurableTaskRecord{
		TaskID:           "blocked-parked-task",
		AgentDefName:     "restorer",
		TaskDesc:         "reply after parking",
		State:            string(SubAgentStateCompleted),
		Attempt:          3,
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: "restorer-old",
		InstanceHistory:  []string{"restorer-old"},
		RuntimeParked:    true,
		LastMailboxID:    "mailbox-consumed-1",
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})
	a.subAgentMailboxIDsMu.Lock()
	a.subAgentMailboxConsumed["mailbox-consumed-1"] = struct{}{}
	a.subAgentMailboxIDsMu.Unlock()
	later := errors.New("later mailbox failure")
	a.blockMailboxWrites("later", a.sessionDir, "", mailboxPath, later)
	blocked := a.mailboxWritesBlockedError()
	if blocked == nil || !errors.Is(blocked, errMailboxWritesBlocked) || !errors.Is(blocked, restoreErr) || errors.Is(blocked, later) {
		t.Fatalf("blocked error = %v, want sentinel + restored corruption cause only", blocked)
	}
	return a, record
}

func TestCorruptMailboxRestoreBlocksJobIDAllocation(t *testing.T) {
	a, _ := newBlockedMailboxTaskAgent(t)
	sessionDir := a.SessionDir()
	ctx := tools.WithSessionDir(context.Background(), sessionDir)
	if _, err := tools.ExecuteJobForTest(ctx, "printf should-not-run", "blocked mailbox job ID", nil); err == nil {
		t.Fatal("ExecuteJobForTest = nil, want unsafe job ID allocation blocked")
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "job-id-sequence")); !os.IsNotExist(err) {
		t.Fatalf("job ID counter exists after blocked start: %v", err)
	}
}

func TestBlockedMailboxNotifyLeavesParkedTaskUnchanged(t *testing.T) {
	a, record := newBlockedMailboxTaskAgent(t)

	_, err := a.sendMessageToSubAgentWithTrigger("", "", record.TaskID, "follow up", "follow_up", taskResumeByTargetedNotify)
	if err == nil || !errors.Is(err, errMailboxWritesBlocked) {
		t.Fatalf("notify error = %v, want mailbox writes blocked", err)
	}
	if !strings.Contains(err.Error(), "persist mailbox reply acknowledgement") {
		t.Fatalf("notify error = %v, want reply acknowledgement error", err)
	}
	rec := a.taskRecordByTaskID(record.TaskID)
	if rec == nil {
		t.Fatal("parked task record disappeared")
	}
	if rec.Attempt != record.Attempt || rec.State != record.State || !rec.RuntimeParked || rec.LatestInstanceID != record.LatestInstanceID {
		t.Fatalf("task record after rejected notify = %+v, want attempt=%d state=%s parked instance=%s", rec, record.Attempt, record.State, record.LatestInstanceID)
	}
	if sub := a.subAgentByTaskID(record.TaskID); sub != nil {
		t.Fatalf("rejected notify left live task runtime %p", sub)
	}
	if _, err := a.CancelSubAgent(context.Background(), record.TaskID, "cleanup"); err != nil {
		t.Fatalf("CancelSubAgent after rejected notify: %v", err)
	}
	if rec := a.taskRecordByTaskID(record.TaskID); rec == nil || rec.State != string(SubAgentStateCompleted) {
		t.Fatalf("record after cancel = %+v, want the original completed outcome", rec)
	}
}

func TestBlockedMailboxNotifyReleasesQuiescentRehydratedSlotWhenParkFails(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	record := &DurableTaskRecord{
		TaskID:           "blocked-rehydrate-task",
		AgentDefName:     "worker",
		TaskDesc:         "reply after rehydrate",
		State:            string(SubAgentStateWaitingOwner),
		Attempt:          2,
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: "worker-old",
		InstanceHistory:  []string{"worker-old"},
		RuntimeParked:    true,
		LastMailboxID:    "mailbox-1",
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})
	validSessionDir := a.sessionDir
	blockedRoot := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blockedRoot, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(blockedRoot): %v", err)
	}
	a.rehydrateCommitHook = func() {
		a.rehydrateCommitHook = nil
		a.blockMailboxWrites("test mailbox restore", validSessionDir, "", filepath.Join(validSessionDir, "subagents", "mailbox.jsonl"), errors.New("corrupt mailbox log"))
		a.sessionDir = blockedRoot
	}
	defer func() { a.sessionDir = validSessionDir }()

	_, err := a.sendMessageToSubAgentWithTrigger("", "", record.TaskID, "follow up", "follow_up", taskResumeByTargetedNotify)
	if err == nil || !errors.Is(err, errMailboxWritesBlocked) {
		t.Fatalf("notify error = %v, want mailbox writes blocked", err)
	}
	sub := a.subAgentByTaskID(record.TaskID)
	if sub == nil {
		t.Fatal("rehydrated runtime should remain registered and controllable")
	}
	if sub.semHeld {
		t.Fatal("quiescent rehydrated runtime still holds its runtime slot after park refusal")
	}
	snap := a.runtimeGovernorSnapshot()
	if snap.RuntimeInUse != 0 || snap.RuntimeHolders != 0 || snap.RuntimeSlotDrift != 0 {
		t.Fatalf("governor after refused park = in_use:%d holders:%d drift:%d, want 0/0/0", snap.RuntimeInUse, snap.RuntimeHolders, snap.RuntimeSlotDrift)
	}
}

func TestBlockedMailboxNotifyLeavesLiveTerminalSubUnchanged(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "blocked-live-terminal")
	sub.setState(SubAgentStateCompleted, "done")
	sub.setLastMailboxID("mailbox-live-1")
	a.syncTaskRecordFromSub(sub, "")
	beforeRecord := a.taskRecordByTaskID(sub.taskID)
	beforeAttempt := sub.Attempt()
	beforeInstanceID := sub.instanceID
	a.blockMailboxWrites("test", a.sessionDir, "", filepath.Join(a.sessionDir, "subagents", "mailbox.jsonl"), errors.New("corrupt mailbox"))

	_, err := a.sendMessageToSubAgentWithTrigger("", "", sub.taskID, "follow up", "follow_up", taskResumeByTargetedNotify)
	if err == nil || !errors.Is(err, errMailboxWritesBlocked) {
		t.Fatalf("notify error = %v, want mailbox writes blocked", err)
	}
	if !strings.Contains(err.Error(), "persist mailbox reply acknowledgement") {
		t.Fatalf("notify error = %v, want reply acknowledgement preflight error", err)
	}
	if got := a.subAgentByTaskID(sub.taskID); got != sub {
		t.Fatalf("live terminal runtime = %p, want unchanged %p", got, sub)
	}
	if sub.State() != SubAgentStateCompleted || sub.Attempt() != beforeAttempt || sub.instanceID != beforeInstanceID || sub.LastMailboxID() != "mailbox-live-1" {
		t.Fatalf("terminal runtime changed: state=%s attempt=%d instance=%s last_mailbox=%s", sub.State(), sub.Attempt(), sub.instanceID, sub.LastMailboxID())
	}
	if sub.hasPendingUserInput() {
		t.Fatal("rejected notify left pending user input on the terminal runtime")
	}
	sub.inputQueueMu.Lock()
	reserved := sub.inputQueueReservedMessages
	reservedBytes := sub.inputQueueReservedBytes
	sub.inputQueueMu.Unlock()
	if reserved != 0 || reservedBytes != 0 {
		t.Fatalf("reservation accounting = messages:%d bytes:%d, want zeros", reserved, reservedBytes)
	}
	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != beforeRecord.State || record.Attempt != beforeRecord.Attempt || record.LatestInstanceID != beforeRecord.LatestInstanceID || record.RuntimeParked != beforeRecord.RuntimeParked {
		t.Fatalf("task record after rejected notify = %#v, want unchanged %#v", record, beforeRecord)
	}
}

func TestBlockMailboxWritesKeepsFirstCauseAndAppendWrapsCause(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	first := errors.New("first mailbox corruption")
	second := errors.New("second mailbox corruption")
	a.blockMailboxWrites("first", a.sessionDir, "msg-1", "/sample/first.jsonl", first)
	a.blockMailboxWrites("second", a.sessionDir, "msg-2", "/sample/second.jsonl", second)
	blocked := a.mailboxWritesBlockedError()
	if blocked == nil || !errors.Is(blocked, errMailboxWritesBlocked) || !errors.Is(blocked, first) || errors.Is(blocked, second) {
		t.Fatalf("blocked error = %v, want sentinel + first cause only", blocked)
	}
	err := a.appendSubAgentMailboxAck(SubAgentMailboxAckRecord{MessageID: "msg-1", Outcome: mailboxAckOutcomeConsumed})
	if err == nil || !errors.Is(err, errMailboxWritesBlocked) || !errors.Is(err, first) || errors.Is(err, second) {
		t.Fatalf("append ack error = %v, want wrapped sentinel + first cause", err)
	}
	if !strings.Contains(err.Error(), "append mailbox ack") {
		t.Fatalf("append ack error = %v, want append mailbox ack context", err)
	}
}

func TestCorruptMailboxAckRestorePreservesCauseAndCleanRestoreClearsBlock(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "corrupt-mailbox-ack")
	ackPath := filepath.Join(sessionDir, "subagents", "mailbox-acks.jsonl")
	if err := os.MkdirAll(filepath.Dir(ackPath), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mailboxPath := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	if err := os.WriteFile(mailboxPath, []byte(`{"message_id":"mailbox-1","agent_id":"worker"}`+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile mailbox: %v", err)
	}
	if err := os.WriteFile(ackPath, []byte("not-json\n"), 0o600); err != nil {
		t.Fatalf("WriteFile corrupt ack: %v", err)
	}
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "resume this session"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	loaded, err := a.loadSessionState(sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState: %v", err)
	}
	cause := loaded.MailboxWritesBlockedErr
	if cause == nil {
		t.Fatal("corrupt ack restore did not record a write-block cause")
	}
	ackErr, ok := errors.AsType[*mailboxAckLogError](cause)
	if !ok || ackErr.Path != ackPath {
		t.Fatalf("restore cause = %#v, want *mailboxAckLogError for %s", cause, ackPath)
	}
	if got := mailboxWriteBlockLogPath(sessionDir, cause); got != ackPath {
		t.Fatalf("mailboxWriteBlockLogPath = %q, want %q", got, ackPath)
	}
	a.activateLoadedSession(loaded)
	blocked := a.mailboxWritesBlockedError()
	if blocked == nil || !errors.Is(blocked, errMailboxWritesBlocked) || !errors.Is(blocked, cause) {
		t.Fatalf("activated write-block error = %v, want sentinel and restored cause", blocked)
	}
	if _, ok := errors.AsType[*mailboxAckLogError](blocked); !ok {
		t.Fatalf("activated write-block error = %v, want *mailboxAckLogError in chain", blocked)
	}
	if err := a.appendSubAgentMailboxAck(SubAgentMailboxAckRecord{MessageID: "mailbox-1", Outcome: mailboxAckOutcomeConsumed}); err == nil || !errors.Is(err, errMailboxWritesBlocked) {
		t.Fatalf("append ack while corrupt = %v, want mailbox writes blocked", err)
	}

	if err := os.WriteFile(ackPath, []byte(`{"message_id":"mailbox-1","outcome":"consumed"}`+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile repaired ack: %v", err)
	}
	loaded, err = a.loadSessionState(sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState repaired: %v", err)
	}
	if loaded.MailboxWritesBlockedErr != nil {
		t.Fatalf("clean ack restore left blocked cause: %v", loaded.MailboxWritesBlockedErr)
	}
	a.activateLoadedSession(loaded)
	if blocked := a.mailboxWritesBlockedError(); blocked != nil {
		t.Fatalf("clean activation left mailbox writes blocked: %v", blocked)
	}
	if err := a.appendSubAgentMailboxAck(SubAgentMailboxAckRecord{MessageID: "mailbox-2", Outcome: mailboxAckOutcomeConsumed}); err != nil {
		t.Fatalf("append ack after clean restore: %v", err)
	}
	acks, err := loadSubAgentMailboxAcks(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	if acks["mailbox-1"].Outcome != mailboxAckOutcomeConsumed || acks["mailbox-2"].Outcome != mailboxAckOutcomeConsumed {
		t.Fatalf("acks after clean restore = %#v, want mailbox-1 and mailbox-2 consumed", acks)
	}
}

func TestAgentRequestResponseAckOpenFailureParksRehydratedTaskAndRetries(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "ack-open-source")
	sub.setState(SubAgentStateWaitingOwner, "choose an API")
	request, err := a.createAgentRequest(sub, tools.AgentRequestPayload{Reason: "choose an API"})
	if err != nil {
		t.Fatalf("createAgentRequest: %v", err)
	}
	record := cloneDurableTaskRecord(a.taskRecordByTaskID(sub.taskID))
	oldInstanceID := record.LatestInstanceID
	oldAttempt := record.Attempt
	record.State = string(SubAgentStateWaitingOwner)
	record.ResumePolicy = taskResumePolicyNotify
	record.RuntimeParked = true
	record.LastMailboxID = "older-mailbox-1"
	a.subs.mu.Lock()
	a.subs.taskRecords[sub.taskID] = record
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.mu.Unlock()

	ackPath := filepath.Join(a.sessionDir, "subagents", "mailbox-acks.jsonl")
	if err := os.MkdirAll(filepath.Dir(ackPath), 0o700); err != nil {
		t.Fatalf("MkdirAll subagents: %v", err)
	}
	if err := os.Mkdir(ackPath, 0o700); err != nil {
		t.Fatalf("Mkdir ack fault: %v", err)
	}
	response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A"}
	if _, err := a.NotifySubAgentMessage(context.Background(), response); err == nil || !strings.Contains(err.Error(), "persist mailbox reply acknowledgement") {
		t.Fatalf("notify error = %v, want persist mailbox reply acknowledgement", err)
	}
	if live := a.subAgentByTaskID(sub.taskID); live != nil {
		t.Fatalf("failed ACK left live runtime %#v, want parked task", live)
	}
	a.subs.mu.RLock()
	runtimeCount := len(a.subs.subAgents)
	a.subs.mu.RUnlock()
	if runtimeCount != 0 {
		t.Fatalf("live runtime count = %d, want 0 after failed ACK", runtimeCount)
	}
	snap := a.runtimeGovernorSnapshot()
	if snap.RuntimeInUse != 0 || snap.RuntimeHolders != 0 || snap.RuntimeSlotDrift != 0 {
		t.Fatalf("governor after failed ACK = in_use:%d holders:%d drift:%d, want 0/0/0", snap.RuntimeInUse, snap.RuntimeHolders, snap.RuntimeSlotDrift)
	}
	records, err := loadDurableTaskRecords(a.sessionDir)
	if err != nil {
		t.Fatalf("loadDurableTaskRecords: %v", err)
	}
	parked := records[sub.taskID]
	if parked == nil || !parked.RuntimeParked || parked.State != string(SubAgentStateWaitingOwner) || parked.Attempt != oldAttempt || parked.LatestInstanceID == oldInstanceID {
		t.Fatalf("parked disk record = %#v, want parked waiting_owner attempt=%d with a new published instance", parked, oldAttempt)
	}
	requests, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatalf("loadAgentRequests: %v", err)
	}
	pending := requests[request.CorrelationID]
	if pending == nil || pending.State != agentRequestStatePending || pending.Response == nil || !pending.Response.DeliveredAt.IsZero() {
		t.Fatalf("request after failed ACK = %#v, want pending with undelivered response", pending)
	}

	if err := os.Remove(ackPath); err != nil {
		t.Fatalf("remove ACK fault: %v", err)
	}
	provider := &blockingStreamProvider{
		streamedCh: make(chan struct{}),
		calls:      []scriptedStreamCall{{resp: &message.Response{}, holdAfterStreams: true}},
	}
	a.llmFactory = func(string, []string, string) (*llm.Client, error) { return testLLMClientWithProvider(provider), nil }
	handle, err := a.NotifySubAgentMessage(context.Background(), response)
	if err != nil {
		t.Fatalf("retry notify: %v", err)
	}
	if !handle.Rehydrated || handle.TaskID != sub.taskID || handle.Status != "rehydrated" {
		t.Fatalf("retry handle = %#v, want rehydrated response delivery", handle)
	}
	live := a.subAgentByTaskID(sub.taskID)
	if live == nil {
		t.Fatal("retry did not leave a live rehydrated runtime")
	}
	t.Cleanup(func() {
		live.cancel()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = live.waitDone(waitCtx)
	})
	select {
	case <-provider.streamedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("rehydrated runtime did not consume the response input")
	}
	responseID := "response-" + request.CorrelationID
	if !live.hasAcceptedMailbox(responseID) {
		t.Fatalf("live runtime accepted mailbox ids = %#v, want %s", live.acceptedMailboxIDs, responseID)
	}
	var delivered *message.MailboxMetadata
	for _, msg := range live.ctxMgr.Snapshot() {
		if msg.Mailbox != nil && msg.Mailbox.MessageID == responseID {
			meta := *msg.Mailbox
			delivered = &meta
			break
		}
	}
	if delivered == nil || delivered.MessageType != string(AgentMessageTypeResponse) || delivered.InReplyTo != request.RequestMessageID || delivered.CorrelationID != request.CorrelationID || delivered.TargetTaskID != sub.taskID {
		t.Fatalf("delivered mailbox metadata = %#v, want response %s replying to %s", delivered, responseID, request.RequestMessageID)
	}
	acks, err := loadSubAgentMailboxAcks(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	ack, ok := acks[request.RequestMessageID]
	if !ok || ack.Outcome != mailboxAckOutcomeConsumed || ack.MessageID != request.RequestMessageID || ack.InReplyTo != request.RequestMessageID || ack.ReplyToMailboxID != request.RequestMessageID || ack.ReplySummary != response.Message || ack.ReplyMessageID == "" {
		t.Fatalf("persisted ack = %#v, want consumed reply to %s with summary %q", ack, request.RequestMessageID, response.Message)
	}
	requests, err = loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatalf("loadAgentRequests after retry: %v", err)
	}
	final := requests[request.CorrelationID]
	if final == nil || final.State != agentRequestStateResponded || final.Response == nil || final.Response.DeliveredAt.IsZero() {
		t.Fatalf("request after retry = %#v, want responded with delivered response", final)
	}
}

func TestParkRehydratedSubAfterDeliveryFailureKeepsReservedRuntimeSlot(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "park-refused-reserved")
	sub.setState(SubAgentStateIdle, "idle")
	if err := a.acquireSubAgentSlot(sub); err != nil {
		t.Fatalf("acquireSubAgentSlot: %v", err)
	}
	reservation := sub.reserveUserMessage(pendingUserMessage{Content: "queued follow-up"})
	if reservation == nil {
		t.Fatal("reserveUserMessage rejected input")
	}
	defer func() {
		reservation.Cancel()
		a.releaseSubAgentSlot(sub)
		sub.cancel()
	}()

	a.parkRehydratedSubAfterDeliveryFailure(sub)

	if got := a.subAgentByTaskID(sub.taskID); got != sub {
		t.Fatalf("live runtime = %p, want reserved runtime %p retained", got, sub)
	}
	if !sub.semHeld {
		t.Fatal("reserved runtime lost its slot when park was refused")
	}
	snap := a.runtimeGovernorSnapshot()
	if snap.RuntimeInUse != 1 || snap.RuntimeHolders != 1 || snap.RuntimeSlotDrift != 0 {
		t.Fatalf("governor while reserved = in_use:%d holders:%d drift:%d, want 1/1/0", snap.RuntimeInUse, snap.RuntimeHolders, snap.RuntimeSlotDrift)
	}
}

func TestParkRehydratedSubAfterDeliveryFailureKeepsRunningRuntimeSlot(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "park-refused-running")
	sub.setState(SubAgentStateRunning, "working")
	if err := a.acquireSubAgentSlot(sub); err != nil {
		t.Fatalf("acquireSubAgentSlot: %v", err)
	}
	defer func() {
		a.releaseSubAgentSlot(sub)
		sub.cancel()
	}()

	a.parkRehydratedSubAfterDeliveryFailure(sub)

	if got := a.subAgentByTaskID(sub.taskID); got != sub {
		t.Fatalf("live runtime = %p, want running runtime %p retained", got, sub)
	}
	if sub.State() != SubAgentStateRunning {
		t.Fatalf("runtime state = %s, want running", sub.State())
	}
	if !sub.semHeld {
		t.Fatal("running runtime lost its slot when park was refused")
	}
	snap := a.runtimeGovernorSnapshot()
	if snap.RuntimeInUse != 1 || snap.RuntimeHolders != 1 || snap.RuntimeSlotDrift != 0 {
		t.Fatalf("governor while running = in_use:%d holders:%d drift:%d, want 1/1/0", snap.RuntimeInUse, snap.RuntimeHolders, snap.RuntimeSlotDrift)
	}
}
