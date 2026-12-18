package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

// newMailboxAckRetryTestAgent returns a ready main agent whose provider
// answers every request with a final reply, so a test can count how many
// model requests the runtime starts on its own.
func newMailboxAckRetryTestAgent(t *testing.T, replies int) (*MainAgent, *blockingStreamProvider) {
	t.Helper()
	a := newReadyTestMainAgent(t)
	calls := make([]scriptedStreamCall, replies)
	for i := range calls {
		calls[i] = scriptedStreamCall{resp: &message.Response{Content: "Noted.", StopReason: "stop"}}
	}
	provider := &blockingStreamProvider{calls: calls}
	cfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions}, []string{"test-key"})
	a.llmClient = llm.NewClient(cfg, provider, "test-model", 1024, "sys")
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "Coordinate the workers."})
	return a, provider
}

func ackRetryTestMailbox(messageID string) SubAgentMailboxMessage {
	return SubAgentMailboxMessage{
		MessageID:   messageID,
		AgentID:     "worker-1",
		TaskID:      "task-1",
		Kind:        SubAgentMailboxKindCompleted,
		Priority:    SubAgentMailboxPriorityUrgent,
		MessageType: AgentMessageTypeNotice,
		Summary:     "worker finished " + messageID,
	}
}

// runMailboxTurnToIdle dispatches loop events until the current turn settles
// or another turn replaces it, and returns whatever turn is current then.
func runMailboxTurnToIdle(t *testing.T, a *MainAgent) *Turn {
	t.Helper()
	turn := a.currentTurn()
	if turn == nil {
		t.Fatal("mailbox drain did not open a turn")
	}
	dispatchEventsUntil(t, a, func() bool {
		cur := a.currentTurn()
		return cur == nil || cur.ID != turn.ID
	})
	return a.currentTurn()
}

func providerCallCount(p *blockingStreamProvider) int {
	requests, _ := p.snapshot()
	return len(requests)
}

func mailboxDurabilityToasts(events []AgentEvent) int {
	n := 0
	for _, evt := range events {
		if toast, ok := evt.(ToastEvent); ok && toast.Category == mailboxDurabilityToastCategory {
			n++
		}
	}
	return n
}

// TestMailboxAckFailureDoesNotRestartMainTurn pins that a mailbox message the
// model already answered is not delivered again just because its consumed ack
// could not be written. Requeueing it used to let the idle drain open a new
// turn for the same message after every reply, so a session whose ack log hit
// ENOSPC kept calling the model with no new input until the user stopped it.
func TestMailboxAckFailureDoesNotRestartMainTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		breakWrites func(t *testing.T, a *MainAgent) (recover func())
	}{
		{
			name: "ack log unwritable",
			breakWrites: func(t *testing.T, a *MainAgent) func() {
				ackPath := filepath.Join(a.SessionDir(), "subagents", "mailbox-acks.jsonl")
				if err := os.MkdirAll(ackPath, 0o700); err != nil {
					t.Fatal(err)
				}
				return func() {
					if err := os.Remove(ackPath); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "mailbox writes blocked with transcript failing",
			breakWrites: func(t *testing.T, a *MainAgent) func() {
				a.installRecoveryManager(newBrokenPathRecoveryManager(t))
				a.blockMailboxWrites("append mailbox ack", a.SessionDir(), "", "", errors.New("no space left on device"))
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, provider := newMailboxAckRetryTestAgent(t, 3)
			a.enqueueSubAgentMailbox(ackRetryTestMailbox("mail-1"))
			recoverWrites := tc.breakWrites(t, a)

			a.drainSubAgentInbox()
			if next := runMailboxTurnToIdle(t, a); next != nil {
				t.Fatalf("ack failure opened turn %d for a message the model already answered", next.ID)
			}
			// Later loop events and the periodic sweep keep draining while the
			// ack is unwritable; none of them may restart the model.
			for range 3 {
				a.dispatch(Event{Type: EventSubAgentLifecycleSweep})
			}
			if a.currentTurn() != nil {
				t.Fatal("idle drain reopened a turn while the ack was still unwritable")
			}
			if got := providerCallCount(provider); got != 1 {
				t.Fatalf("model requests = %d, want 1", got)
			}
			if a.isSubAgentMailboxConsumed("mail-1") || !a.hasQueuedMailboxMessage("mail-1") {
				t.Fatal("unacked mailbox message must stay queued and unconsumed")
			}
			if got := mailboxDurabilityToasts(drainAgentEvents(a.outputCh)); got != 1 {
				t.Fatalf("mailbox durability toasts = %d, want 1", got)
			}

			if recoverWrites == nil {
				return
			}
			recoverWrites()
			a.dispatch(Event{Type: EventSubAgentLifecycleSweep})
			if a.currentTurn() != nil || providerCallCount(provider) != 1 {
				t.Fatal("ack retry after recovery restarted the model")
			}
			if !a.isSubAgentMailboxConsumed("mail-1") || a.hasQueuedMailboxMessage("mail-1") {
				t.Fatal("recovered ack log did not settle the answered mailbox message")
			}
			acks, err := loadSubAgentMailboxAcks(a.SessionDir())
			if err != nil {
				t.Fatal(err)
			}
			if ack := acks["mail-1"]; ack.Outcome != mailboxAckOutcomeConsumed || ack.ReplySummary != "Noted." || ack.ReplyKind != mailboxReplyKindMainTurn {
				t.Fatalf("retried ack = %+v, want consumed with the original main-turn reply", ack)
			}
		})
	}
}

// TestMailboxAckFailureStillWakesForNewMessages pins the mailbox delivery
// invariant next to the ack-retry hold: a message the model has not seen yet
// opens its own turn even while an earlier answered message waits for its ack.
func TestMailboxAckFailureStillWakesForNewMessages(t *testing.T) {
	t.Parallel()
	a, provider := newMailboxAckRetryTestAgent(t, 3)
	ackPath := filepath.Join(a.SessionDir(), "subagents", "mailbox-acks.jsonl")
	if err := os.MkdirAll(ackPath, 0o700); err != nil {
		t.Fatal(err)
	}
	a.enqueueSubAgentMailbox(ackRetryTestMailbox("mail-1"))
	a.drainSubAgentInbox()
	if next := runMailboxTurnToIdle(t, a); next != nil {
		t.Fatalf("ack failure opened turn %d", next.ID)
	}

	a.dispatch(Event{Type: EventSubAgentMailbox, Payload: new(ackRetryTestMailbox("mail-2"))})
	if a.currentTurn() == nil {
		t.Fatal("a new mailbox message did not wake the idle main")
	}
	if next := runMailboxTurnToIdle(t, a); next != nil {
		t.Fatalf("second ack failure opened turn %d", next.ID)
	}
	requests, _ := provider.snapshot()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want one per new message", len(requests))
	}
	if got := countSubAgentMailboxMessages(requests[1], "mail-2"); got != 1 {
		t.Fatalf("second request carries %d copies of mail-2, want 1", got)
	}

	if err := os.Remove(ackPath); err != nil {
		t.Fatal(err)
	}
	a.dispatch(Event{Type: EventSubAgentLifecycleSweep})
	if a.currentTurn() != nil || providerCallCount(provider) != 2 {
		t.Fatal("ack retry after recovery restarted the model")
	}
	for _, id := range []string{"mail-1", "mail-2"} {
		if !a.isSubAgentMailboxConsumed(id) {
			t.Fatalf("%s was not acked after the ack log recovered", id)
		}
	}
}

// TestMailboxAckRetryPersistsPendingMailAfterRecovery pins the automatic
// resume: mail that could not be written while storage failed stays queued
// without waking the main, and the first drain after storage recovers both
// settles the answered message's ack and delivers the queued mail.
func TestMailboxAckRetryPersistsPendingMailAfterRecovery(t *testing.T) {
	t.Parallel()
	a, provider := newMailboxAckRetryTestAgent(t, 3)
	a.enqueueSubAgentMailbox(ackRetryTestMailbox("mail-1"))
	subagentsDir := filepath.Join(a.SessionDir(), "subagents")
	ackPath := filepath.Join(subagentsDir, "mailbox-acks.jsonl")
	if err := os.MkdirAll(ackPath, 0o700); err != nil {
		t.Fatal(err)
	}
	a.drainSubAgentInbox()
	if next := runMailboxTurnToIdle(t, a); next != nil {
		t.Fatalf("ack failure opened turn %d", next.ID)
	}

	logPath := filepath.Join(subagentsDir, "mailbox.jsonl")
	if err := os.Rename(logPath, logPath+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(logPath, 0o700); err != nil {
		t.Fatal(err)
	}
	a.dispatch(Event{Type: EventSubAgentMailbox, Payload: new(ackRetryTestMailbox("mail-2"))})
	a.dispatch(Event{Type: EventSubAgentLifecycleSweep})
	if a.currentTurn() != nil || providerCallCount(provider) != 1 {
		t.Fatal("mail that could not be written must not wake the main")
	}

	if err := errors.Join(os.Remove(logPath), os.Rename(logPath+".saved", logPath), os.Remove(ackPath)); err != nil {
		t.Fatal(err)
	}
	a.dispatch(Event{Type: EventSubAgentLifecycleSweep})
	if a.currentTurn() == nil {
		t.Fatal("recovered storage did not resume delivery of the queued mail")
	}
	if !a.isSubAgentMailboxConsumed("mail-1") {
		t.Fatal("recovered storage did not settle the answered message")
	}
	if next := runMailboxTurnToIdle(t, a); next != nil {
		t.Fatalf("delivered mail opened an extra turn %d", next.ID)
	}
	requests, _ := provider.snapshot()
	if len(requests) != 2 || countSubAgentMailboxMessages(requests[1], "mail-2") != 1 {
		t.Fatalf("requests = %d, want the resumed request to carry mail-2 once", len(requests))
	}
	if !a.isSubAgentMailboxConsumed("mail-2") {
		t.Fatal("resumed delivery was not acked")
	}
}
