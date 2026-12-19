package agent

import (
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func TestLoadSessionStateSeedsMailboxSeqFromTranscript(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	rm := recovery.NewRecoveryManager(a.sessionDir)
	msgs := []message.Message{
		{
			Role:    message.RoleUser,
			Content: "subagent result",
			Kind:    message.KindSubAgentMailbox,
			Mailbox: &message.MailboxMetadata{MessageID: "explore-1-4", Kind: string(SubAgentMailboxKindCompleted)},
		},
		{
			Role:    message.RoleUser,
			Content: "subagent reply",
			Kind:    message.KindSubAgentMailbox,
			Mailbox: &message.MailboxMetadata{MessageID: "explore-1-reply-7"},
		},
	}
	for _, msg := range msgs {
		if err := rm.PersistMessage("main", msg); err != nil {
			t.Fatalf("PersistMessage: %v", err)
		}
	}
	rm.Close()

	loaded, err := a.loadSessionState(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState: %v", err)
	}
	if loaded.MailboxSeqMax < 7 {
		t.Fatalf("MailboxSeqMax = %d, want at least 7 from the transcript prefix", loaded.MailboxSeqMax)
	}
}
