package tui

import (
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestMailboxTranscriptBlockBadgesShellJobNotifications(t *testing.T) {
	for _, tt := range []struct {
		subtype string
		want    string
	}{
		{subtype: "notice", want: shellJobNoticeCardTitle},
		{subtype: "needs_attention", want: shellJobNeedsAttentionCardTitle},
		{subtype: "blocked", want: shellJobBlockedCardTitle},
	} {
		meta := &message.MailboxMetadata{MessageID: "script-notify:7:" + tt.subtype, Kind: "notice", Subtype: tt.subtype, SourceJob: "7", EventID: tt.subtype}
		block := newMailboxTranscriptBlock(1, meta, "body", "")
		if block.StatusTitle != tt.want || block.MailboxMessageID != meta.MessageID {
			t.Fatalf("block for %s = title %q id %q, want %q %q", tt.subtype, block.StatusTitle, block.MailboxMessageID, tt.want, meta.MessageID)
		}
	}
}

func TestMailboxTranscriptBlockKeepsAgentBadges(t *testing.T) {
	meta := &message.MailboxMetadata{MessageID: "m1", Kind: "notice", Subtype: "blocked", AgentID: "worker-1", TaskID: "task-1"}
	if got := newMailboxTranscriptBlock(1, meta, "body", "").StatusTitle; got != "AGENT MESSAGE" {
		t.Fatalf("title = %q, want an agent notice to keep its agent badge", got)
	}
}
