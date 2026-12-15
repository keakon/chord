package agent

import (
	"errors"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestTakeOutstandingMailboxClosingBatchWithPreferredReturnsAckTargetOnly(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "closing-preferred")
	activeMsg := &SubAgentMailboxMessage{MessageID: "active-1", AgentID: sub.instanceID, TaskID: sub.taskID}
	urgentMsg := SubAgentMailboxMessage{MessageID: "urgent-1", AgentID: sub.instanceID, TaskID: sub.taskID}
	a.subAgentMailboxIDsMu.Lock()
	a.closingMailboxBatch = true
	a.activeSubAgentMailboxes = []*SubAgentMailboxMessage{activeMsg}
	a.activeSubAgentMailbox = activeMsg
	a.activeSubAgentMailboxAck = true
	a.pendingSubAgentMailboxes = []*SubAgentMailboxMessage{activeMsg}
	a.subAgentInbox.urgent = []SubAgentMailboxMessage{urgentMsg}
	a.subAgentMailboxIDsMu.Unlock()

	msg, targetID := a.takeOutstandingMailboxForSub(sub, urgentMsg.MessageID)
	if msg != nil || targetID != urgentMsg.MessageID {
		t.Fatalf("claim = (%v, %q), want no message and queued preferred mailbox as ack target", msg, targetID)
	}
	a.subAgentMailboxIDsMu.Lock()
	defer a.subAgentMailboxIDsMu.Unlock()
	if len(a.activeSubAgentMailboxes) != 1 || a.activeSubAgentMailboxes[0] != activeMsg || a.activeSubAgentMailbox != activeMsg || !a.activeSubAgentMailboxAck {
		t.Fatalf("active batch changed while closing: queue=%#v head=%#v ack=%v", a.activeSubAgentMailboxes, a.activeSubAgentMailbox, a.activeSubAgentMailboxAck)
	}
	if len(a.pendingSubAgentMailboxes) != 1 || a.pendingSubAgentMailboxes[0] != activeMsg {
		t.Fatalf("pending batch changed while closing: %#v", a.pendingSubAgentMailboxes)
	}
	if len(a.subAgentInbox.urgent) != 1 || a.subAgentInbox.urgent[0].MessageID != "urgent-1" {
		t.Fatalf("urgent queue changed while closing: %#v", a.subAgentInbox.urgent)
	}
}

func TestTakeOutstandingMailboxClosingBatchWithoutPreferredClaimsQueuesOnly(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "closing-queues")
	activeMsg := &SubAgentMailboxMessage{MessageID: "active-1", AgentID: sub.instanceID, TaskID: sub.taskID}
	urgentMsg := SubAgentMailboxMessage{MessageID: "urgent-1", AgentID: sub.instanceID, TaskID: sub.taskID}
	normalMsg := SubAgentMailboxMessage{MessageID: "normal-1", AgentID: sub.instanceID, TaskID: sub.taskID}
	sub.setLastMailboxID(activeMsg.MessageID)
	a.subAgentMailboxIDsMu.Lock()
	a.closingMailboxBatch = true
	a.activeSubAgentMailboxes = []*SubAgentMailboxMessage{activeMsg}
	a.activeSubAgentMailbox = activeMsg
	a.activeSubAgentMailboxAck = true
	a.pendingSubAgentMailboxes = []*SubAgentMailboxMessage{activeMsg}
	a.subAgentInbox.urgent = []SubAgentMailboxMessage{urgentMsg}
	a.subAgentInbox.normal = []SubAgentMailboxMessage{normalMsg}
	a.subAgentMailboxIDsMu.Unlock()

	msg, targetID := a.takeOutstandingMailboxForSub(sub, "")
	if msg == nil || msg.MessageID != "urgent-1" || targetID != "urgent-1" {
		t.Fatalf("first claim = (%v, %q), want urgent queue message", msg, targetID)
	}
	msg, targetID = a.takeOutstandingMailboxForSub(sub, "")
	if msg == nil || msg.MessageID != "normal-1" || targetID != "normal-1" {
		t.Fatalf("second claim = (%v, %q), want normal queue message", msg, targetID)
	}
	a.subAgentMailboxIDsMu.Lock()
	if len(a.subAgentInbox.urgent) != 0 || len(a.subAgentInbox.normal) != 0 {
		a.subAgentMailboxIDsMu.Unlock()
		t.Fatalf("queues after claims = urgent:%#v normal:%#v, want empty", a.subAgentInbox.urgent, a.subAgentInbox.normal)
	}
	if len(a.activeSubAgentMailboxes) != 1 || a.activeSubAgentMailboxes[0] != activeMsg || a.activeSubAgentMailbox != activeMsg || !a.activeSubAgentMailboxAck {
		a.subAgentMailboxIDsMu.Unlock()
		t.Fatalf("active batch changed while closing: queue=%#v head=%#v ack=%v", a.activeSubAgentMailboxes, a.activeSubAgentMailbox, a.activeSubAgentMailboxAck)
	}
	if len(a.pendingSubAgentMailboxes) != 1 || a.pendingSubAgentMailboxes[0] != activeMsg {
		a.subAgentMailboxIDsMu.Unlock()
		t.Fatalf("pending batch changed while closing: %#v", a.pendingSubAgentMailboxes)
	}
	a.subAgentMailboxIDsMu.Unlock()

	msg, targetID = a.takeOutstandingMailboxForSub(sub, "")
	if msg != nil || targetID != "" {
		t.Fatalf("claim with staged LastMailboxID = (%v, %q), want no automatic ack", msg, targetID)
	}
	sub.setLastMailboxID("older-mailbox")
	msg, targetID = a.takeOutstandingMailboxForSub(sub, "")
	if msg != nil || targetID != "older-mailbox" {
		t.Fatalf("claim with unstaged LastMailboxID = (%v, %q), want stored target retained", msg, targetID)
	}
}

func TestTakeOutstandingMailboxClosingBatchFiltersLastMailboxIDInActiveSlice(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "closing-slice")
	activeMsg := &SubAgentMailboxMessage{MessageID: "active-1", AgentID: sub.instanceID, TaskID: sub.taskID}
	sub.setLastMailboxID(activeMsg.MessageID)
	a.subAgentMailboxIDsMu.Lock()
	a.closingMailboxBatch = true
	a.activeSubAgentMailboxes = []*SubAgentMailboxMessage{activeMsg}
	a.subAgentMailboxIDsMu.Unlock()

	msg, targetID := a.takeOutstandingMailboxForSub(sub, "")
	if msg != nil || targetID != "" {
		t.Fatalf("claim = (%v, %q), want staged slice LastMailboxID filtered", msg, targetID)
	}
}

func TestTakeOutstandingMailboxPreferredClaimsExactQueuedMessage(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "preferred-queues")
	older := &SubAgentMailboxMessage{MessageID: "older", AgentID: sub.instanceID, TaskID: sub.taskID}
	newer := &SubAgentMailboxMessage{MessageID: "newer", AgentID: sub.instanceID, TaskID: sub.taskID}
	a.pendingSubAgentMailboxes = []*SubAgentMailboxMessage{older, newer}
	a.subAgentInbox.urgent = []SubAgentMailboxMessage{
		{MessageID: "urgent-other", AgentID: sub.instanceID, TaskID: sub.taskID},
		{MessageID: "urgent-exact", AgentID: sub.instanceID, TaskID: sub.taskID},
	}
	a.subAgentInbox.normal = []SubAgentMailboxMessage{{MessageID: "normal-exact", AgentID: sub.instanceID, TaskID: sub.taskID}}

	msg, targetID := a.takeOutstandingMailboxForSub(sub, "newer")
	if msg != newer || targetID != "newer" {
		t.Fatalf("pending claim = (%v, %q), want exact pending mailbox", msg, targetID)
	}
	if len(a.pendingSubAgentMailboxes) != 1 || a.pendingSubAgentMailboxes[0] != older {
		t.Fatalf("pending queue = %#v, want older retained", a.pendingSubAgentMailboxes)
	}
	msg, targetID = a.takeOutstandingMailboxForSub(sub, "urgent-exact")
	if msg == nil || msg.MessageID != "urgent-exact" || targetID != "urgent-exact" {
		t.Fatalf("urgent claim = (%v, %q), want exact urgent mailbox", msg, targetID)
	}
	if len(a.subAgentInbox.urgent) != 1 || a.subAgentInbox.urgent[0].MessageID != "urgent-other" {
		t.Fatalf("urgent queue = %#v, want neighbour retained", a.subAgentInbox.urgent)
	}
	msg, targetID = a.takeOutstandingMailboxForSub(sub, "normal-exact")
	if msg == nil || msg.MessageID != "normal-exact" || targetID != "normal-exact" {
		t.Fatalf("normal claim = (%v, %q), want exact normal mailbox", msg, targetID)
	}
}

func TestPreflightMailboxReplyAckTargetsAndSessionDir(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.blockMailboxWrites("test", a.sessionDir, "", "mailbox.jsonl", errors.New("corrupt mailbox"))
	target := mailboxTarget{taskID: "task-1", lastMailboxID: "mailbox-1"}

	if err := a.preflightMailboxReplyAck(target, ""); err == nil || !errors.Is(err, errMailboxWritesBlocked) {
		t.Fatalf("preflight with target and sessionDir = %v, want blocked", err)
	}
	if err := a.preflightMailboxReplyAck(mailboxTarget{taskID: "task-1"}, ""); err != nil {
		t.Fatalf("preflight without ack target = %v, want nil", err)
	}
	if err := a.preflightMailboxReplyAck(target, "explicit-mailbox"); err == nil || !strings.Contains(err.Error(), "persist mailbox reply acknowledgement") {
		t.Fatalf("preflight with explicit target = %v, want blocked reply acknowledgement", err)
	}
	originalSessionDir := a.sessionDir
	a.sessionDir = ""
	if err := a.preflightMailboxReplyAck(target, ""); err != nil {
		t.Fatalf("preflight without sessionDir = %v, want nil", err)
	}
	a.sessionDir = originalSessionDir
	a.clearMailboxWritesBlocked()
	if err := a.preflightMailboxReplyAck(target, ""); err != nil {
		t.Fatalf("preflight after clearing write block = %v, want nil", err)
	}
}

func TestBlockedMailboxWritesDoNotRejectAlreadyDeliveredMessage(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "already-delivered")
	sub.setState(SubAgentStateRunning, "working")
	const messageID = "response-already-1"
	sub.inputQueueMu.Lock()
	if sub.acceptedMailboxIDs == nil {
		sub.acceptedMailboxIDs = make(map[string]struct{})
	}
	sub.acceptedMailboxIDs[messageID] = struct{}{}
	sub.inputQueueMu.Unlock()
	a.blockMailboxWrites("test", a.sessionDir, "", "mailbox.jsonl", errors.New("corrupt mailbox"))

	metadata := &message.MailboxMetadata{
		MessageID:   messageID,
		TaskID:      sub.taskID,
		MessageType: string(AgentMessageTypeResponse),
		InReplyTo:   "mailbox-1",
	}
	status, statusMessage, err := a.deliverMessageToSubAgentWithMetadata(sub, "answer", "reply", false, metadata)
	if err != nil {
		t.Fatalf("already delivered message rejected while writes blocked: %v", err)
	}
	if status != "delivered" || statusMessage != "message already delivered" {
		t.Fatalf("delivery = (%q, %q), want already delivered", status, statusMessage)
	}
	select {
	case input := <-sub.inputCh:
		t.Fatalf("already delivered message was queued again: %#v", input)
	default:
	}
}

func TestBlockedMailboxWritesAllowDeliveryWithoutAckTarget(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "no-ack-target")
	sub.setState(SubAgentStateRunning, "working")
	a.blockMailboxWrites("test", a.sessionDir, "", "mailbox.jsonl", errors.New("corrupt mailbox"))

	status, statusMessage, err := a.deliverMessageToSubAgentWithMetadata(sub, "continue", "follow_up", false, &message.MailboxMetadata{
		MessageID:   "follow-up-1",
		TaskID:      sub.taskID,
		MessageType: string(AgentMessageTypeRequest),
	})
	if err != nil {
		t.Fatalf("delivery without ack target failed while writes blocked: %v", err)
	}
	if status != "queued" || statusMessage != "message delivered to running worker" {
		t.Fatalf("delivery = (%q, %q), want queued delivery", status, statusMessage)
	}
	select {
	case input := <-sub.inputCh:
		if !strings.Contains(input.Content, "continue") {
			t.Fatalf("queued input = %q, want continue", input.Content)
		}
	default:
		t.Fatal("message without ack target was not queued")
	}
}
