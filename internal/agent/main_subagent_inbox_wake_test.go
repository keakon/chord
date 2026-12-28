package agent

import (
	"errors"
	"fmt"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

// deliverMainOwnedMailboxEvent drives the production mailbox-event path for a
// main-owned (owner-less) message, which is delivered into the main inbox and
// would otherwise auto-start a mailbox turn when the main is idle.
func deliverMainOwnedMailboxEvent(a *MainAgent, messageID string) {
	a.handleSubAgentMailboxEvent(Event{
		Type: EventSubAgentMailbox,
		Payload: &SubAgentMailboxMessage{
			MessageID: messageID,
			AgentID:   "worker-mailbox-hold",
			TaskID:    "task-mailbox-hold",
			Kind:      SubAgentMailboxKindCompleted,
			Priority:  SubAgentMailboxPriorityNotify,
			Summary:   "worker finished",
			Payload:   "worker finished",
		},
	})
}

func TestLiveMailboxWakeAfterRestore(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     SubAgentMailboxKind
		report   bool
		owner    string
		cancel   bool
		fail     bool
		wantWake bool
	}{
		{name: "decision", kind: SubAgentMailboxKindDecisionRequired, wantWake: true},
		{name: "blocked", kind: SubAgentMailboxKindBlocked, wantWake: true},
		{name: "risk", kind: SubAgentMailboxKindRiskAlert, wantWake: true},
		{name: "progress", kind: SubAgentMailboxKindProgress},
		{name: "report only", kind: SubAgentMailboxKindCompleted, report: true},
		{name: "owned", kind: SubAgentMailboxKindCompleted, owner: "owner-1"},
		{name: "user cancelled", kind: SubAgentMailboxKindCompleted, cancel: true},
		{name: "write failed", kind: SubAgentMailboxKindCompleted, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.activateLoadedSession(&loadedSessionState{SessionPath: a.SessionDir()})
			if tc.cancel {
				a.newTurn("")
				a.dispatch(a.abortTurn(a.turn, true))
			}
			msg := &SubAgentMailboxMessage{
				MessageID: "live-mail", AgentID: "worker-1", TaskID: "task-1",
				Kind: tc.kind, Summary: "Sample result", ReportOnly: tc.report, OwnerAgentID: tc.owner,
			}
			if tc.fail {
				msg.persistFailure = errors.New("mailbox write failed")
			}
			a.dispatch(Event{Type: EventSubAgentMailbox, Payload: msg})
			if paused, awake := a.mailboxDeliveryPaused.Load(), a.currentTurn() != nil; awake != tc.wantWake || paused == tc.wantWake {
				t.Fatalf("after delivery: awake=%v, paused=%v, want wake=%v", awake, paused, tc.wantWake)
			}
			if tc.wantWake && (len(a.pendingSubAgentMailboxes) != 1 || a.pendingSubAgentMailboxes[0].MessageID != msg.MessageID) {
				t.Fatalf("wake did not stage its live result: %+v", a.pendingSubAgentMailboxes)
			}
		})
	}
}

// TestIdleMailboxDrainWakesWithoutUserInput pins that every mailbox message
// reaching an idle main opens its own turn: a background job result just as
// much as a worker's completion notice, no matter how many idle wakes preceded
// it. A message that waits for the user to write again strands the work it
// reports, because nothing else in the process can deliver it.
func TestIdleMailboxDrainWakesWithoutUserInput(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	kinds := []SubAgentMailboxKind{SubAgentMailboxKindBackgroundResult, SubAgentMailboxKindCompleted}
	const wakes = 6
	for i := range wakes {
		messageID := fmt.Sprintf("idle-wake-%d", i)
		a.enqueueSubAgentMailbox(SubAgentMailboxMessage{
			MessageID:   messageID,
			AgentID:     "worker-1",
			TaskID:      "task-1",
			Kind:        kinds[i%len(kinds)],
			Priority:    SubAgentMailboxPriorityNotify,
			MessageType: AgentMessageTypeNotice,
			Summary:     "background work update " + messageID,
		})

		a.drainSubAgentInbox()

		if a.currentTurn() == nil {
			t.Fatalf("idle drain left the main asleep on wake %d", i+1)
		}
		staged := a.pendingSubAgentMailboxes
		if len(staged) != i+1 {
			t.Fatalf("staged mailbox batch after wake %d has %d messages, want %d", i+1, len(staged), i+1)
		}
		if last := staged[len(staged)-1]; last.MessageID != messageID {
			t.Fatalf("last staged message after wake %d = %q, want %q", i+1, last.MessageID, messageID)
		}

		// End the turn without any user input, so the next arrival has to wake
		// the main on its own.
		a.turnMu.Lock()
		a.turn = nil
		a.turnMu.Unlock()
		drainAgentEvents(a.outputCh)
	}
}

func TestNextMainRequestCarriesDeliverableMailboxes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		send func(*testing.T, *MainAgent)
		want []string
	}{
		{
			name: "arrival during request preparation",
			send: func(t *testing.T, a *MainAgent) {
				t.Helper()
				a.newTurn("")
				deliverMainOwnedMailboxEvent(a, "mail-before-preparation")
				a.mergePendingInputsForTurnContinuation()
				if a.directoryPreparation != nil || len(a.pendingSubAgentMailboxes) != 1 {
					t.Fatal("want one staged message before request preparation")
				}
				a.directoryInstructions.Swap(nil).cancel()
				a.beginMainLLMAfterPreparation(a.turn.Ctx, a.turn.ID, "")
				if a.directoryPreparation == nil {
					t.Fatal("request did not wait for directory instructions")
				}
				deliverMainOwnedMailboxEvent(a, "mail-during-preparation")
				a.dispatch(waitForAgentEventType(t, a.eventCh, eventDirectoryInstructionsPrepared))
			},
			want: []string{"mail-before-preparation", "mail-during-preparation"},
		},
		{
			name: "continue with mail to a settled owner",
			send: func(t *testing.T, a *MainAgent) {
				t.Helper()
				const owner, ownerTask, child, childTask = "worker-1", "task-1", "worker-2", "task-2"
				seedTerminalOwnerAndLateChild(a, owner, ownerTask, child, childTask)
				a.mailboxDeliveryPaused.Store(true)
				a.enqueueSubAgentMailbox(lateChildCompletion(owner, ownerTask, child, childTask, "mail-to-settled-owner"))
				if a.emitGlobalIdleIfReady(); a.currentTurn() != nil || len(a.ownedSubAgentMailboxes[owner]) != 1 {
					t.Fatal("mail must remain queued under the owner while delivery is held")
				}
				a.dispatch(Event{Type: EventContinue})
			},
			want: []string{"mail-to-settled-owner"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newReadyTestMainAgent(t)
			provider := &blockingStreamProvider{calls: []scriptedStreamCall{{
				resp: &message.Response{Content: "Acknowledged.", StopReason: "stop"},
			}}}
			cfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions}, []string{"test-key"})
			a.llmClient = llm.NewClient(cfg, provider, "test-model", 1024, "sys")
			a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "Review the result."})
			tc.send(t, a)

			waitForBlockingStreamProviderCalls(t, provider, 1)
			requests, _ := provider.snapshot()
			for _, id := range tc.want {
				if got := countSubAgentMailboxMessages(requests[0], id); got != 1 {
					t.Errorf("first request has %d copies of %q, want 1", got, id)
				}
			}
		})
	}
}
