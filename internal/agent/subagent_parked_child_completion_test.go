package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestParkedOwnerWakeUnderCapacityPressure(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	g := newResourceGovernor(config.OrchestrationConfig{MaxLiveRuntimes: 1, MaxBorrowedRuntimes: 1, MaxBypassRuntimes: 1})
	a.governor, a.sem = g, g.runtimeSlots
	if !g.tryAcquireRuntime() || !g.tryBorrowRuntime() || !g.tryBypassRuntime() {
		t.Fatal("could not occupy runtime pools")
	}
	owner := &DurableTaskRecord{TaskID: "parent", AgentDefName: "worker", LatestInstanceID: "parent-1", State: string(SubAgentStateWaitingDescendant), RuntimeParked: true}
	child := &DurableTaskRecord{TaskID: "child", OwnerTaskID: owner.TaskID, OwnerAgentID: owner.LatestInstanceID, State: string(SubAgentStateCompleted)}
	a.setTaskRecords(map[string]*DurableTaskRecord{owner.TaskID: owner, child.TaskID: child})
	var clients []*llm.Client
	a.llmFactory = func(string, []string, string) (*llm.Client, error) {
		c := newTestLLMClient()
		clients = append(clients, c)
		return c, nil
	}
	msg := lateChildCompletion(owner.LatestInstanceID, owner.TaskID, "child-1", child.TaskID, "child-result")
	a.enqueueSubAgentMailbox(msg)
	if queued := a.ownedSubAgentMailboxes[owner.LatestInstanceID]; len(queued) != 1 || queued[0].MessageID != msg.MessageID {
		t.Fatalf("queued = %+v, want undelivered completion", queued)
	}
	g.releaseRuntime(true)
	if _, _, err := a.rehydrateTask(owner); err == nil {
		t.Fatal("ordinary activation used reserved wake capacity")
	}
	for _, client := range clients {
		if !client.IsClosed() {
			t.Fatal("refused reactivation left a client open")
		}
	}
	if !a.drainOwnedSubAgentMailboxes(owner.LatestInstanceID) || a.subAgentByTaskID(owner.TaskID) == nil {
		t.Fatal("available borrowed slot did not wake the parent")
	}
	if got := g.borrowed.Load(); got != 1 {
		t.Fatalf("borrowed slots = %d, want 1", got)
	}
}

// TestDescendantCompletionStaysQueuedForParkedWaitingOwnerOwner pins the pause
// boundary at the mailbox-routing level: an owner subagent parks in
// waiting_owner (production escalate path, exactly as the waiting_owner
// lifecycle sweep tests do) while one of its children is still live, and that
// child then completes. Escalate is a deliberate pause, so the descendant
// completion must stay queued and must not wake the owner; the parent reply is
// the only wake path, and it drains the queued completion into the rehydrated
// owner.
func TestDescendantCompletionStaysQueuedForParkedWaitingOwnerOwner(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	// Waking a parked owner rehydrates its durable task record, which needs the
	// agent definition and an LLM client factory, mirroring the harness used by
	// the descendant-mailbox rehydration tests.
	configureNestedDelegationTestRuntime(a, 2)

	owner := newControllableTestSubAgent(t, a, "adhoc-woken-owner")
	owner.instanceID = "worker-woken-owner"
	a.subs.mu.Lock()
	delete(a.subs.subAgents, "worker-1")
	a.subs.subAgents[owner.instanceID] = owner
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(owner, "")

	child := newControllableTestSubAgent(t, a, "adhoc-woken-child")
	child.instanceID = "worker-woken-child"
	child.ownerAgentID = owner.instanceID
	child.ownerTaskID = owner.taskID
	child.depth = 2
	child.joinToOwner = true
	child.setState(SubAgentStateRunning, "working on the child task")
	a.subs.mu.Lock()
	delete(a.subs.subAgents, "worker-1")
	a.subs.subAgents[child.instanceID] = child
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(child, "")

	childRecord := a.taskRecordByTaskID(child.taskID)
	if childRecord == nil || childRecord.OwnerAgentID != owner.instanceID || childRecord.OwnerTaskID != owner.taskID {
		t.Fatalf("child task record = %#v, want it owned by the running parent", childRecord)
	}

	// Reachability leg 1: the owner escalates through the production path and is
	// parked in waiting_owner while its child is still live and running.
	a.handleEscalate(Event{
		Type:     EventEscalate,
		SourceID: owner.instanceID,
		Payload:  tools.AgentRequestPayload{Reason: "awaiting a main decision before the child result can be integrated"},
	})

	rec := a.taskRecordByTaskID(owner.taskID)
	if rec == nil || SubAgentState(rec.State) != SubAgentStateWaitingOwner || !rec.RuntimeParked {
		t.Fatalf("owner task record after escalate = %#v, want parked waiting_owner", rec)
	}
	if live := a.subAgentByTaskID(owner.taskID); live != nil {
		t.Fatal("owner must be parked (no live runtime) while waiting for the main decision")
	}
	if live := a.subAgentByID(child.instanceID); live == nil || live.State() != SubAgentStateRunning {
		t.Fatalf("child = %#v, want it to stay live and running while its owner is parked", live)
	}

	// Reachability leg 2: the child completes while the owner is still parked.
	// The completion travels through the production mailbox-event path and must
	// stay in the owned queue: waiting_owner is paused until the parent replies.
	completedID := "mailbox-woken-owner-1"
	a.handleSubAgentMailboxEvent(Event{
		Type:     EventSubAgentMailbox,
		SourceID: child.instanceID,
		Payload: &SubAgentMailboxMessage{
			MessageID:    completedID,
			AgentID:      child.instanceID,
			TaskID:       child.taskID,
			OwnerAgentID: owner.instanceID,
			OwnerTaskID:  owner.taskID,
			Kind:         SubAgentMailboxKindCompleted,
			Priority:     SubAgentMailboxPriorityUrgent,
			Summary:      "child task finished",
			Payload:      "child task finished",
		},
	})

	// Paused: the completion stays queued under the parked owner and no runtime
	// is rehydrated. The owner is waiting for its parent's reply, not for the
	// child.
	if queued := a.ownedSubAgentMailboxes[owner.instanceID]; len(queued) != 1 || queued[0].MessageID != completedID {
		t.Fatalf("owned completion queue = %#v, want the completion parked under the waiting_owner owner", queued)
	}
	if queued := a.ownedMailboxSpool[owner.instanceID]; len(queued) != 0 {
		t.Fatalf("owned completion spool = %#v, want the completion in the in-memory queue", queued)
	}
	if live := a.subAgentByTaskID(owner.taskID); live != nil {
		t.Fatal("the descendant completion woke a waiting_owner owner; only a parent reply may wake it")
	}
	rec = a.taskRecordByTaskID(owner.taskID)
	if rec == nil || !rec.RuntimeParked || SubAgentState(rec.State) != SubAgentStateWaitingOwner {
		t.Fatalf("owner task record after child completion = %#v, want parked waiting_owner", rec)
	}

	// Not forwarded to main: the completion belongs to the paused owner, so the
	// main inbox and its staging must stay empty and no main turn may start.
	for _, msg := range append(append([]SubAgentMailboxMessage{}, a.subAgentInbox.urgent...), a.subAgentInbox.normal...) {
		if msg.MessageID == completedID {
			t.Fatalf("child completion was forwarded to the main inbox: %#v", msg)
		}
	}
	if len(a.subAgentInbox.spoolUrgent)+len(a.subAgentInbox.spoolNormal) != 0 {
		t.Fatalf("main inbox spool = urgent:%v normal:%v, want empty", a.subAgentInbox.spoolUrgent, a.subAgentInbox.spoolNormal)
	}
	if len(a.pendingSubAgentMailboxes) != 0 || len(a.activeSubAgentMailboxes) != 0 || a.activeSubAgentMailbox != nil {
		t.Fatalf("main mailbox staging not empty: pending=%v active=%v current=%#v", a.pendingSubAgentMailboxes, a.activeSubAgentMailboxes, a.activeSubAgentMailbox)
	}
	if a.currentTurn() != nil {
		t.Fatal("a paused owner's completion must not start a main turn")
	}

	// A later drain must leave the completion queued while the owner stays
	// paused.
	if a.drainOwnedSubAgentMailboxes(owner.instanceID) {
		t.Fatal("drain reported progress for a completion while the owner stays paused")
	}

	// Parent reply is the only wake path. It rehydrates the owner, and the
	// queued completion is delivered to that new runtime.
	if _, err := a.sendMessageToSubAgentNow("", "", owner.taskID, "go ahead", string(SubAgentMailboxKindDirectionChange)); err != nil {
		t.Fatalf("sendMessageToSubAgentNow: %v", err)
	}
	// The reply migrated the owned queue to the fresh runtime; the next main
	// loop drain delivers it.
	a.drainRunnableMailboxWork()
	live := a.subAgentByTaskID(owner.taskID)
	if live == nil {
		t.Fatal("the parent reply did not wake the parked waiting_owner owner")
	}
	if live.instanceID == owner.instanceID {
		t.Fatal("woken owner must be a fresh runtime instance, not the parked one")
	}
	if live.State() != SubAgentStateRunning {
		t.Fatalf("woken owner.State() = %q, want running on the parent reply", live.State())
	}
	deadline := time.Now().Add(time.Second)
	consumed := false
	for time.Now().Before(deadline) {
		for _, msg := range live.ctxMgr.Snapshot() {
			if msg.Role == message.RoleUser && strings.Contains(msg.Content, "child task finished") {
				consumed = true
				break
			}
		}
		if consumed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// The woken runtime may still be finishing the parent-reply turn when the
	// completion is routed; either already in context or queued on its input
	// channel counts as delivered, because the owned queue was the stranded
	// state this path must eliminate.
	if !consumed && !live.hasPendingUserInput() {
		t.Fatal("expected the parent reply wake to deliver the queued child completion")
	}
	if queued := a.ownedSubAgentMailboxes[owner.instanceID]; len(queued) != 0 {
		t.Fatalf("owned completion queue after parent reply = %#v, want empty", queued)
	}
	rec = a.taskRecordByTaskID(owner.taskID)
	if rec == nil || rec.RuntimeParked || SubAgentState(rec.State) != SubAgentStateRunning {
		t.Fatalf("owner task record after parent reply = %#v, want live running", rec)
	}

	// The durable gate behind the pause: waiting_owner is not rehydratable by a
	// descendant mailbox, while idle and waiting_descendant are.
	descendantRecord := cloneDurableTaskRecord(rec)
	descendantRecord.LatestInstanceID = owner.instanceID
	descendantRecord.InstanceHistory = []string{owner.instanceID}
	for _, state := range []SubAgentState{SubAgentStateIdle, SubAgentStateWaitingDescendant} {
		probe := cloneDurableTaskRecord(descendantRecord)
		probe.State = string(state)
		if !probe.allowsRehydrate(taskResumeByDescendantMailbox) {
			t.Fatalf("parked owner in %s must be rehydratable by a descendant mailbox", state)
		}
	}
	probe := cloneDurableTaskRecord(descendantRecord)
	probe.State = string(SubAgentStateWaitingOwner)
	if probe.allowsRehydrate(taskResumeByDescendantMailbox) {
		t.Fatal("waiting_owner must stay paused until the parent replies")
	}
	for _, state := range []SubAgentState{SubAgentStateCompleted, SubAgentStateFailed, SubAgentStateCancelled} {
		probe := cloneDurableTaskRecord(descendantRecord)
		probe.State = string(state)
		if probe.allowsRehydrate(taskResumeByDescendantMailbox) {
			t.Fatalf("terminal owner in %s must not be rehydrated by a descendant mailbox (its mailboxes forward to main)", state)
		}
	}
}

// TestUnroutableOwnedMailboxDoesNotSuppressGlobalIdle pins the global-idle
// half of the parked-owner wake fix: an owned mailbox that routing refuses is
// "temporarily unroutable", not runnable mailbox work, so it must not keep
// hasRunnableMailboxWork (and therefore global idle) suppressed forever. A
// parked waiting_owner owner holds a completion whose sender is no descendant of
// it, so routing refuses on every drain; global idle must still fire.
func TestUnroutableOwnedMailboxDoesNotSuppressGlobalIdle(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())

	ownerTaskID := "adhoc-unroutable-owner"
	ownerInstanceID := "worker-unroutable-owner"
	childTaskID := "adhoc-unroutable-child"
	parked := &DurableTaskRecord{
		TaskID:           ownerTaskID,
		AgentDefName:     "worker",
		TaskDesc:         "nested owner parked while awaiting a main decision",
		State:            string(SubAgentStateWaitingOwner),
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: ownerInstanceID,
		InstanceHistory:  []string{ownerInstanceID},
		RuntimeParked:    true,
	}
	a.subs.mu.Lock()
	a.subs.taskRecords[ownerTaskID] = parked
	a.subs.mu.Unlock()

	if a.currentTurn() != nil || len(a.pendingUserMessages) > 0 || a.mailboxDeliveryPaused.Load() {
		t.Fatalf("idle baseline polluted: turn=%v pending=%v paused=%v", a.currentTurn(), a.pendingUserMessages, a.mailboxDeliveryPaused.Load())
	}
	if a.hasActiveSubAgentWork() {
		t.Fatal("parked task records must not count as active subagent work")
	}

	// The stranded completion spools in the parked owner's owned queue. Its
	// sender has no durable task record, so it is not a descendant mailbox of
	// the owner and routing refuses it on every drain.
	msg := SubAgentMailboxMessage{
		MessageID:    "mailbox-unroutable-1",
		AgentID:      "worker-unrelated-agent",
		TaskID:       childTaskID,
		OwnerAgentID: ownerInstanceID,
		OwnerTaskID:  ownerTaskID,
		Kind:         SubAgentMailboxKindCompleted,
		Priority:     SubAgentMailboxPriorityUrgent,
		Summary:      "child task finished",
		Payload:      "child task finished",
	}
	a.enqueueOwnedSubAgentMailbox(msg)

	// Unroutable now, and by design not wakeable: a non-descendant mailbox must
	// not rehydrate the parked owner, and each routing attempt refuses it.
	if a.routeOwnedSubAgentMailbox(msg) {
		t.Fatal("non-descendant completion unexpectedly routed to the parked owner")
	}
	if a.drainOwnedSubAgentMailboxes(ownerInstanceID) {
		t.Fatal("drain reported progress for a completion that was not routable")
	}
	if queued := a.ownedSubAgentMailboxes[ownerInstanceID]; len(queued) != 1 || queued[0].MessageID != msg.MessageID {
		t.Fatalf("owned completion queue = %#v, want the non-descendant message still queued", queued)
	}
	if live := a.subAgentByTaskID(ownerTaskID); live != nil {
		t.Fatal("a non-descendant mailbox must not wake the parked owner")
	}

	// Explicit boundary: temporarily unroutable is not routable. The stranded
	// message is not counted as runnable mailbox work, so neither
	// hasRunnableMailboxWork nor hasQueuedAutomaticWork stays true for it.
	if a.ownedMailboxMessageRoutable(msg) {
		t.Fatal("ownedMailboxMessageRoutable() = true for a non-descendant completion of a parked owner")
	}
	if a.hasRunnableMailboxWork() {
		t.Fatal("hasRunnableMailboxWork() = true while only a temporarily unroutable owned completion is queued")
	}
	if a.hasQueuedAutomaticWork() {
		t.Fatal("hasQueuedAutomaticWork() = true while only a temporarily unroutable owned completion is queued")
	}

	// Global idle fires despite the stranded message, and repeated probes keep
	// the owned queue intact without flipping idle back off.
	for range 2 {
		a.emitGlobalIdleIfReady()
		if !a.globalIdle.Load() {
			t.Fatal("global idle stayed suppressed while the temporarily unroutable completion was queued")
		}
		if queued := a.ownedSubAgentMailboxes[ownerInstanceID]; len(queued) != 1 {
			t.Fatalf("owned queue = %#v, want the stranded completion to survive idle probes", queued)
		}
	}

	// Control: even a genuine descendant completion stays unroutable while the
	// owner is parked in waiting_owner. Only the parent reply may wake it.
	child := &DurableTaskRecord{
		TaskID:           childTaskID,
		AgentDefName:     "worker",
		TaskDesc:         "direct child task of the parked owner",
		State:            string(SubAgentStateRunning),
		ResumePolicy:     taskResumePolicyNotify,
		OwnerAgentID:     ownerInstanceID,
		OwnerTaskID:      ownerTaskID,
		LatestInstanceID: "worker-unroutable-child",
		InstanceHistory:  []string{"worker-unroutable-child"},
	}
	a.subs.mu.Lock()
	a.subs.taskRecords[childTaskID] = child
	a.subs.mu.Unlock()
	if a.ownedMailboxMessageRoutable(msg) {
		t.Fatal("a descendant completion must not wake a waiting_owner owner before the parent replies")
	}
	if a.hasRunnableMailboxWork() {
		t.Fatal("a paused owner's queued completion must not count as runnable mailbox work")
	}
}

// TestNonDescendantMailboxStaysQueuedForParkedWaitingOwnerOwner pins the wake
// boundary with the strongest form of the mismatch: the sender's durable task
// record exists but names a different owner task, so the mailbox is not a
// descendant message of the parked owner. Routing must refuse it, the owner
// must stay parked, and the message must remain queued (and unroutable).
func TestNonDescendantMailboxStaysQueuedForParkedWaitingOwnerOwner(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())

	ownerTaskID := "adhoc-foreign-owner"
	ownerInstanceID := "worker-foreign-owner"
	foreignChildTaskID := "adhoc-other-owner-child"
	foreignOwnerTaskID := "adhoc-somewhere-else"
	parked := &DurableTaskRecord{
		TaskID:           ownerTaskID,
		AgentDefName:     "worker",
		State:            string(SubAgentStateWaitingOwner),
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: ownerInstanceID,
		InstanceHistory:  []string{ownerInstanceID},
		RuntimeParked:    true,
	}
	foreignChild := &DurableTaskRecord{
		TaskID:           foreignChildTaskID,
		AgentDefName:     "worker",
		State:            string(SubAgentStateCompleted),
		ResumePolicy:     taskResumePolicyNotify,
		OwnerAgentID:     "worker-other-instance",
		OwnerTaskID:      foreignOwnerTaskID,
		LatestInstanceID: "worker-other-instance",
		InstanceHistory:  []string{"worker-other-instance"},
	}
	a.subs.mu.Lock()
	a.subs.taskRecords[ownerTaskID] = parked
	a.subs.taskRecords[foreignChildTaskID] = foreignChild
	a.subs.mu.Unlock()

	msg := SubAgentMailboxMessage{
		MessageID:    "mailbox-foreign-1",
		AgentID:      "worker-other-instance",
		TaskID:       foreignChildTaskID,
		OwnerAgentID: ownerInstanceID,
		OwnerTaskID:  ownerTaskID,
		Kind:         SubAgentMailboxKindCompleted,
		Priority:     SubAgentMailboxPriorityUrgent,
		Summary:      "a child of a different owner completed",
		Payload:      "a child of a different owner completed",
	}
	a.enqueueOwnedSubAgentMailbox(msg)

	if a.routeOwnedSubAgentMailbox(msg) {
		t.Fatal("completion of a foreign task unexpectedly routed to the parked owner")
	}
	if a.drainOwnedSubAgentMailboxes(ownerInstanceID) {
		t.Fatal("drain reported progress for a foreign completion")
	}
	if queued := a.ownedSubAgentMailboxes[ownerInstanceID]; len(queued) != 1 || queued[0].MessageID != msg.MessageID {
		t.Fatalf("owned completion queue = %#v, want the foreign message still queued", queued)
	}
	if live := a.subAgentByTaskID(ownerTaskID); live != nil {
		t.Fatal("a foreign completion must not wake the parked owner")
	}
	if a.ownedMailboxMessageRoutable(msg) {
		t.Fatal("ownedMailboxMessageRoutable() = true for a completion whose sender is not the owner's descendant")
	}
	if a.hasRunnableMailboxWork() {
		t.Fatal("hasRunnableMailboxWork() = true while only the foreign completion is queued")
	}
	rec := a.taskRecordByTaskID(ownerTaskID)
	if rec == nil || SubAgentState(rec.State) != SubAgentStateWaitingOwner || !rec.RuntimeParked {
		t.Fatalf("owner task record = %#v, want still parked waiting_owner", rec)
	}
}
