package agent

import (
	"testing"
	"time"
)

func TestOwnedMailboxAliasBarrierCheckAcrossMigration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		migrate    bool
		concurrent bool
	}{
		{name: "check and append before migration"},
		{name: "migration before check", migrate: true},
		{name: "delivery waits for migration", migrate: true, concurrent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			const taskID, oldOwnerID, newOwnerID = "task-mailbox-alias-barrier", "worker-mailbox-alias-old", "worker-mailbox-alias-new"
			owner := newControllableTestSubAgent(t, a, taskID)
			if !owner.setState(SubAgentStateRunning, "resumed") {
				t.Fatal("setState(running) failed for replacement owner")
			}
			a.subs.mu.Lock()
			delete(a.subs.subAgents, owner.instanceID)
			owner.instanceID = newOwnerID
			a.subs.subAgents[newOwnerID] = owner
			a.subs.mu.Unlock()
			a.syncTaskRecordFromSub(owner, "")
			a.subs.mu.Lock()
			record := a.subs.taskRecords[taskID]
			record.LatestInstanceID = oldOwnerID
			record.InstanceHistory = []string{oldOwnerID}
			a.subs.mu.Unlock()

			a.subAgentMailboxIDsMu.Lock()
			marker := a.nextOwnedMailboxDrainMarker()
			a.ownedMailboxSpool[oldOwnerID] = []string{marker}
			a.subAgentMailboxIDsMu.Unlock()

			migrateLocked := func() {
				record := a.subs.taskRecords[taskID]
				record.LatestInstanceID = newOwnerID
				record.InstanceHistory = append(record.InstanceHistory, newOwnerID)
				a.publishSubAgentLocked(owner, taskID, record)
				a.migrateSubAgentOwnerIdentityLocked(oldOwnerID, newOwnerID)
			}
			migrate := func() {
				a.subAgentMailboxIDsMu.Lock()
				a.subs.mu.Lock()
				migrateLocked()
				a.subs.mu.Unlock()
				a.subAgentMailboxIDsMu.Unlock()
			}
			late := SubAgentMailboxMessage{
				MessageID:    "mailbox-alias-barrier-late",
				TaskID:       taskID,
				Attempt:      owner.Attempt(),
				OwnerAgentID: oldOwnerID,
				OwnerTaskID:  taskID,
				Kind:         SubAgentMailboxKindProgress,
				Summary:      "late notification",
			}
			if tc.concurrent {
				a.subAgentMailboxIDsMu.Lock()
				attempted := make(chan struct{})
				delivered := make(chan struct{})
				go func() {
					close(attempted)
					a.deliverSubAgentMailbox(late)
					close(delivered)
				}()
				select {
				case <-attempted:
				case <-time.After(time.Second):
					a.subAgentMailboxIDsMu.Unlock()
					t.Fatal("delivery did not reach the migration barrier")
				}
				a.subs.mu.Lock()
				migrateLocked()
				a.subs.mu.Unlock()
				a.subAgentMailboxIDsMu.Unlock()
				select {
				case <-delivered:
				case <-time.After(time.Second):
					t.Fatal("delivery did not finish after migration")
				}
			} else {
				if tc.migrate {
					migrate()
				}
				a.deliverSubAgentMailbox(late)
				if !tc.migrate {
					migrate()
				}
			}
			_, spooled := ownedMailboxQueueSnapshot(a, newOwnerID)
			if len(spooled) != 2 || spooled[0] != marker || spooled[1] != late.MessageID {
				t.Fatalf("canonical queue after delivery/migration = %v, want marker followed by %s", spooled, late.MessageID)
			}
			if delivered := takeContextAppendMessages(owner); len(delivered) != 0 {
				t.Fatalf("owner context = %#v, want no message routed around the drain marker", delivered)
			}
			a.subAgentMailboxIDsMu.Lock()
			if len(a.ownedMailboxSpool[oldOwnerID]) != 0 {
				t.Fatalf("old owner spool = %v, want empty after migration", a.ownedMailboxSpool[oldOwnerID])
			}
			a.subAgentMailboxIDsMu.Unlock()
		})
	}
}

func TestOwnedMailboxOldOwnerAliasQueuesBehindMigratedDrain(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const (
		taskID     = "task-mailbox-old-owner-alias"
		oldOwnerID = "worker-mailbox-old-owner"
		newOwnerID = "worker-mailbox-new-owner"
	)
	owner := newControllableTestSubAgent(t, a, taskID)
	if !owner.setState(SubAgentStateRunning, "resumed") {
		t.Fatal("setState(running) failed for replacement owner")
	}
	a.subs.mu.Lock()
	delete(a.subs.subAgents, owner.instanceID)
	owner.instanceID = newOwnerID
	a.subs.subAgents[newOwnerID] = owner
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(owner, "")
	a.subs.mu.Lock()
	record := a.subs.taskRecords[taskID]
	record.LatestInstanceID = oldOwnerID
	record.InstanceHistory = []string{oldOwnerID}
	a.subs.mu.Unlock()

	older := SubAgentMailboxMessage{
		MessageID:    "mailbox-old-owner-older",
		TaskID:       taskID,
		Attempt:      owner.Attempt(),
		OwnerAgentID: oldOwnerID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindProgress,
		Summary:      "older notification",
	}
	a.subAgentMailboxIDsMu.Lock()
	a.ownedSubAgentMailboxes[oldOwnerID] = []SubAgentMailboxMessage{older}
	a.subAgentInbox.memoryBytes += mailboxMessageBytes(older)
	a.subAgentMailboxIDsMu.Unlock()

	owner.lifecycleMu.Lock()
	unlocked := false
	unlockOwner := func() {
		if !unlocked {
			owner.lifecycleMu.Unlock()
			unlocked = true
		}
	}
	defer unlockOwner()

	drainDone := make(chan bool, 1)
	go func() {
		drainDone <- a.drainOwnedSubAgentMailboxes(oldOwnerID)
	}()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		_, spooled := ownedMailboxQueueSnapshot(a, oldOwnerID)
		markerFound := false
		for _, messageID := range spooled {
			if ownedMailboxDrainMarker(messageID) {
				markerFound = true
				break
			}
		}
		if markerFound {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			unlockOwner()
			select {
			case <-drainDone:
			case <-time.After(time.Second):
			}
			t.Fatal("drain did not claim the old owner's queue before timeout")
		}
	}

	a.subAgentMailboxIDsMu.Lock()
	a.subs.mu.Lock()
	record = a.subs.taskRecords[taskID]
	record.LatestInstanceID = newOwnerID
	record.InstanceHistory = append(record.InstanceHistory, newOwnerID)
	a.publishSubAgentLocked(owner, taskID, record)
	a.migrateSubAgentOwnerIdentityLocked(oldOwnerID, newOwnerID)
	a.subs.mu.Unlock()
	a.subAgentMailboxIDsMu.Unlock()
	a.mailboxDeliveryPaused.Store(true)
	late := SubAgentMailboxMessage{
		MessageID:    "mailbox-old-owner-late",
		TaskID:       taskID,
		Attempt:      owner.Attempt(),
		OwnerAgentID: oldOwnerID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindProgress,
		Summary:      "late notification from the old owner alias",
	}
	a.enqueueSubAgentMailbox(late)

	queuedOld, spooledOld := ownedMailboxQueueSnapshot(a, oldOwnerID)
	_, spooledNew := ownedMailboxQueueSnapshot(a, newOwnerID)
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	var durableLate *SubAgentMailboxMessage
	for i := range rows {
		if rows[i].MessageID == late.MessageID {
			durableLate = &rows[i]
			break
		}
	}

	a.mailboxDeliveryPaused.Store(false)
	unlockOwner()
	select {
	case progressed := <-drainDone:
		if !progressed {
			t.Fatal("old owner drain = false, want its older message delivered")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for old owner drain")
	}

	if len(queuedOld) != 0 || len(spooledOld) != 0 {
		t.Fatalf("old owner queue after alias arrival = %#v (spooled %v), want empty", queuedOld, spooledOld)
	}
	if len(spooledNew) != 2 || !ownedMailboxDrainMarker(spooledNew[0]) || spooledNew[1] != late.MessageID {
		t.Fatalf("new owner spool during alias arrival = %v, want marker followed by %s", spooledNew, late.MessageID)
	}
	if durableLate == nil || durableLate.OwnerAgentID != oldOwnerID || durableLate.OwnerTaskID != taskID {
		t.Fatalf("durable late mailbox = %#v, want raw owner identity %s/%s", durableLate, oldOwnerID, taskID)
	}

	oldDelivered := takeContextAppendMessages(owner)
	if len(oldDelivered) != 1 || oldDelivered[0].MailboxAckID != older.MessageID {
		t.Fatalf("owner context after old drain = %#v, want the older notification", oldDelivered)
	}
	if !a.drainOwnedSubAgentMailboxes(newOwnerID) {
		t.Fatal("new owner drain = false, want the old-alias notification delivered")
	}
	lateDelivered := takeContextAppendMessages(owner)
	if len(lateDelivered) != 1 || lateDelivered[0].MailboxAckID != late.MessageID {
		t.Fatalf("owner context after new drain = %#v, want the late notification", lateDelivered)
	}
}

func TestParkedSenderMailboxAndDescendantWakeAcceptOwnerAlias(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const (
		ownerTaskID = "task-parked-owner-alias"
		oldOwnerID  = "worker-parked-owner-old"
		newOwnerID  = "worker-parked-owner-new"
		senderTask  = "task-parked-sender"
	)
	a.subs.mu.Lock()
	a.subs.taskRecords[ownerTaskID] = &DurableTaskRecord{
		TaskID:           ownerTaskID,
		LatestInstanceID: newOwnerID,
		InstanceHistory:  []string{oldOwnerID, newOwnerID},
		State:            string(SubAgentStateWaitingDescendant),
		ResumePolicy:     taskResumePolicyNotify,
		RuntimeParked:    true,
	}
	a.subs.mu.Unlock()

	sender := newControllableTestSubAgent(t, a, senderTask)
	sender.ownerMu.Lock()
	sender.ownerAgentID = oldOwnerID
	sender.ownerTaskID = ownerTaskID
	sender.depth = 2
	sender.joinToOwner = true
	sender.ownerMu.Unlock()
	a.syncTaskRecordFromSub(sender, "")
	if !sender.setState(SubAgentStateRunning, "running") || !sender.setState(SubAgentStateIdle, "idle") {
		t.Fatal("sender did not enter the parked idle state")
	}
	msg := SubAgentMailboxMessage{
		MessageID:    "mailbox-parked-sender-owner-alias",
		AgentID:      sender.instanceID,
		TaskID:       senderTask,
		OwnerAgentID: oldOwnerID,
		OwnerTaskID:  ownerTaskID,
		Kind:         SubAgentMailboxKindRiskAlert,
		Summary:      "sender reported an issue before parking",
	}
	if err := a.prepareSubAgentMailboxMessage(&msg); err != nil {
		t.Fatalf("prepareSubAgentMailboxMessage: %v", err)
	}
	a.markSubAgentMailboxSeen(msg.MessageID)
	a.queueLoopEvent(Event{Type: EventSubAgentMailbox, SourceID: sender.instanceID, Payload: &msg})
	if !a.parkSubAgent(sender.instanceID) {
		t.Fatal("sender did not park after its mailbox event was queued")
	}

	a.subAgentMailboxIDsMu.Lock()
	a.subs.mu.Lock()
	a.migrateSubAgentOwnerIdentityLocked(oldOwnerID, newOwnerID)
	a.subs.mu.Unlock()
	a.subAgentMailboxIDsMu.Unlock()
	events := drainLoopEvents(a)
	var mailboxEvent Event
	for _, event := range events {
		if event.Type == EventSubAgentMailbox {
			mailboxEvent = event
			break
		}
	}
	if mailboxEvent.Type != EventSubAgentMailbox {
		t.Fatalf("queued loop events = %#v, want the in-flight mailbox event", events)
	}
	queued, ok := mailboxEvent.Payload.(*SubAgentMailboxMessage)
	if !ok || queued == nil || queued.MessageID != msg.MessageID {
		t.Fatalf("queued mailbox payload = %#v, want message %s", mailboxEvent.Payload, msg.MessageID)
	}
	if a.subAgentByID(sender.instanceID) != nil {
		t.Fatal("sender runtime remained registered after parking")
	}
	senderRecord := a.taskRecordByTaskID(senderTask)
	if senderRecord == nil || !senderRecord.RuntimeParked || senderRecord.OwnerAgentID != newOwnerID {
		t.Fatalf("parked sender task record = %#v, want migrated owner %s and RuntimeParked", senderRecord, newOwnerID)
	}
	if !a.shouldAcceptSubAgentMailbox(mailboxEvent.SourceID, queued) {
		t.Fatal("in-flight message from a parked sender was rejected after owner migration")
	}
	unrelatedAlias := *queued
	unrelatedAlias.OwnerAgentID = "worker-unrelated-owner-alias"
	if a.shouldAcceptSubAgentMailbox(mailboxEvent.SourceID, &unrelatedAlias) {
		t.Fatal("message using an unrelated owner alias was accepted")
	}
	route, _, ownerRecord := a.resolveOwnedMailboxRoute(*queued)
	if route != ownedMailboxRouteWakeParkedOwner || ownerRecord == nil || ownerRecord.TaskID != ownerTaskID {
		t.Fatalf("parked owner route = (%v, %#v), want descendant wake for task %s", route, ownerRecord, ownerTaskID)
	}
	if queued.MessageID != msg.MessageID || queued.OwnerAgentID != oldOwnerID {
		t.Fatalf("queued message identity = (%s, %s), want raw identity (%s, %s)", queued.MessageID, queued.OwnerAgentID, msg.MessageID, oldOwnerID)
	}
}
