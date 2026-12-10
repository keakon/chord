package agent

import (
	"strings"
	"testing"
)

// Once the attempt has a durable settlement, the mailbox is evidence only: it
// must not flip the record's state or overwrite the settled result, or the
// record and the journal disagree again.
func TestMailboxSyncDefersToDurableSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-mailbox-authority")
	sub.setState(SubAgentStateRunning, "working")
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCancelled, "stopped by main agent", "stopped by main agent", nil); err != nil {
		t.Fatalf("commitTerminalTask(cancelled): %v", err)
	}

	a.syncTaskRecordFromMailbox(SubAgentMailboxMessage{
		AgentID:     sub.instanceID,
		TaskID:      sub.taskID,
		Kind:        SubAgentMailboxKindCompleted,
		MessageType: AgentMessageTypeNotice,
		Subtype:     agentMessageSubtypeTaskCompletion,
		MessageID:   "mb-completed",
		Summary:     "built and verified",
		Completion:  &CompletionEnvelope{Summary: "built and verified"},
	})

	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateCancelled) {
		t.Fatalf("task record state = %#v, want the settled cancellation", record)
	}
	if record.LastCompletion != nil || record.LastSummary == "built and verified" {
		t.Fatalf("mailbox overwrote the settled result: %#v", record)
	}
	if record.LastMailboxID != "mb-completed" {
		t.Fatalf("LastMailboxID = %q, want the mailbox identity recorded", record.LastMailboxID)
	}
}

// Before a settlement exists the mailbox state write is the pending-terminal
// signal a crash recovery reads, so it must still land.
func TestMailboxSyncWritesStateWithoutSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-mailbox-crash-window")
	sub.setState(SubAgentStateRunning, "working")
	a.syncTaskRecordFromSub(sub, "")

	a.syncTaskRecordFromMailbox(SubAgentMailboxMessage{
		AgentID:     sub.instanceID,
		TaskID:      sub.taskID,
		Kind:        SubAgentMailboxKindCompleted,
		MessageType: AgentMessageTypeNotice,
		Subtype:     agentMessageSubtypeTaskCompletion,
		MessageID:   "mb-crash-window",
		Summary:     "built and verified",
		Completion:  &CompletionEnvelope{Summary: "built and verified"},
	})

	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateCompleted) {
		t.Fatalf("task record = %#v, want the mailbox completion as the pending terminal signal", record)
	}
	if record.LastCompletion == nil || record.LastSummary != "built and verified" {
		t.Fatalf("task record = %#v, want the completion facts recorded", record)
	}
}

// A completion that supersedes a cancel must tell the owner, because the owner
// already holds a receipt for the other outcome. The report itself stays
// verbatim.
func TestCompletionNoticeAnnouncesSupersededCancel(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-supersede-notice")
	a.newTurn("")
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCancelled, "stopped by main agent", "stopped by main agent", nil); err != nil {
		t.Fatalf("commitTerminalTask(cancelled): %v", err)
	}

	a.handleAgentDone(Event{
		Type:     EventAgentDone,
		SourceID: sub.instanceID,
		Payload:  &AgentResult{Summary: "built and verified"},
	})

	messages, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	mailbox := completedMailboxMessage(messages, sub.taskID)
	if mailbox == nil {
		t.Fatalf("no completion mailbox: %#v", messages)
	}
	if !strings.Contains(mailbox.Summary, "supersedes the earlier cancelled settlement") {
		t.Fatalf("mailbox summary = %q, want the superseded-outcome notice", mailbox.Summary)
	}
	if mailbox.Payload != "built and verified" {
		t.Fatalf("mailbox payload = %q, want the verbatim report", mailbox.Payload)
	}
	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateCompleted) || record.LastCompletion == nil {
		t.Fatalf("task record = %#v, want completed with the report", record)
	}
	if record.LastSummary != "built and verified" {
		t.Fatalf("LastSummary = %q, want the verbatim report", record.LastSummary)
	}
}
