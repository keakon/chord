package agent

import (
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestClarificationCancelTaskDisplay(t *testing.T) {
	t.Parallel()
	const taskID, first, last = "sample-task", "reviewer-9", "reviewer-12"
	const summary = "Review delivered."
	settlement := &TaskSettlement{TaskID: taskID, Attempt: 1, Outcome: string(SubAgentStateCompleted), Summary: summary}
	clarify := message.Message{Role: message.RoleUser, Kind: message.KindSubAgentMailbox, Mailbox: &message.MailboxMetadata{AgentID: "main", Kind: "clarification"}}
	correct := message.Message{Role: message.RoleUser, Kind: message.KindSubAgentMailbox, Mailbox: &message.MailboxMetadata{AgentID: "main", Kind: "correction"}}
	for _, tc := range []struct {
		name     string
		receipt  string
		previous *TaskSettlement
		requests []message.Message
		want     bool
	}{
		{"clarification", summary, settlement, []message.Message{clarify}, true},
		{"required rework", summary, settlement, []message.Message{correct, clarify}, false},
		{"additional input", summary, settlement, []message.Message{clarify, {Role: message.RoleUser, Content: "Revise the report."}}, false},
		{"missing settlement", summary, nil, []message.Message{clarify}, false},
		{"deferred completion", "Completion deferred.", settlement, []message.Message{clarify}, false},
		{"no follow-up", summary, settlement, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			record := &DurableTaskRecord{
				TaskID: taskID, Attempt: 2, State: string(SubAgentStateCancelled),
				LatestInstanceID: last, InstanceHistory: []string{last, first}, RuntimeParked: true,
				SettlementDurable: true, LatestSettlement: &TaskSettlement{TaskID: taskID, Attempt: 2, Outcome: string(SubAgentStateCancelled)},
			}
			a.subs.taskRecords[taskID] = record
			a.subs.settlements[taskAttemptKey{TaskID: taskID, Attempt: 1}] = tc.previous
			mgr := a.recoveryManager()
			for _, msg := range []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "report", Name: tools.NameComplete}}},
				{Role: message.RoleTool, ToolCallID: "report", ToolStatus: string(message.ToolStatusSuccess), Content: tc.receipt},
			} {
				if err := mgr.PersistMessageDurable(first, msg); err != nil {
					t.Fatal(err)
				}
			}
			for _, msg := range tc.requests {
				if err := mgr.PersistMessageDurable(last, msg); err != nil {
					t.Fatal(err)
				}
			}
			a.appendSubAgentCancellationNotice(last, taskID, 0)
			assertDisplay := func() {
				t.Helper()
				infos := a.GetSubAgents()
				if len(infos) != 1 || infos[0].State != string(SubAgentStateCancelled) || infos[0].CompletedBeforeClarificationCancel != tc.want {
					t.Fatalf("subagents = %+v, want cancelled with completion display %t", infos, tc.want)
				}
			}
			assertDisplay()
			record.completedBeforeClarificationCancel = false
			a.restoreMissingSubAgentCancellationNotices()
			assertDisplay()
		})
	}
}

func TestClarificationCancelDisplayDoesNotCarryIntoRework(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		park bool
	}{
		{name: "live"},
		{name: "parked", park: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			configureNestedDelegationTestRuntime(a, 2)
			sub := newControllableTestSubAgent(t, a, "task-clarification")
			mgr := a.recoveryManager()
			persist := func(msg message.Message) {
				t.Helper()
				if err := mgr.PersistMessageDurable(sub.instanceID, msg); err != nil {
					t.Fatal(err)
				}
			}
			settle := func(attempt uint64, state SubAgentState, summary string) {
				t.Helper()
				settlement, durable, err := a.commitTerminalTask(sub, state, summary, "test settlement", nil)
				if err != nil || !durable || settlement.Attempt != attempt {
					t.Fatalf("settle attempt %d: settlement=%+v durable=%t error=%v", attempt, settlement, durable, err)
				}
			}
			assertCancelledDisplay := func(wantCompleted bool) {
				t.Helper()
				infos := a.GetSubAgents()
				if len(infos) != 1 || infos[0].State != string(SubAgentStateCancelled) ||
					infos[0].CompletedBeforeClarificationCancel != wantCompleted {
					t.Fatalf("subagents = %+v, want cancelled with completion display %t", infos, wantCompleted)
				}
			}

			const summary = "Review delivered."
			sub.setState(SubAgentStateRunning, "working")
			persist(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "report", Name: tools.NameComplete}}})
			persist(message.Message{Role: message.RoleTool, ToolCallID: "report", ToolStatus: string(message.ToolStatusSuccess), Content: summary})
			settle(1, SubAgentStateCompleted, summary)
			if err := a.beginNextTaskAttemptForLiveSub(sub); err != nil {
				t.Fatal(err)
			}
			persist(message.Message{Role: message.RoleUser, Kind: message.KindSubAgentMailbox, Mailbox: &message.MailboxMetadata{AgentID: "main", Kind: "clarification"}})
			sub.setState(SubAgentStateRunning, "clarifying")
			settle(2, SubAgentStateCancelled, "cancel clarification")
			assertCancelledDisplay(true)

			if tc.park {
				if !a.parkSubAgent(sub.instanceID) {
					t.Fatal("could not park cancelled worker")
				}
				var err error
				sub, _, err = a.rehydrateTask(a.taskRecordByTaskID(sub.taskID))
				if err != nil {
					t.Fatal(err)
				}
			} else if err := a.beginNextTaskAttemptForLiveSub(sub); err != nil {
				t.Fatal(err)
			}
			persist(message.Message{Role: message.RoleUser, Content: "Revise the report."})
			sub.setState(SubAgentStateRunning, "revising")
			settle(3, SubAgentStateCancelled, "cancel revision")
			assertCancelledDisplay(false)
		})
	}
}
