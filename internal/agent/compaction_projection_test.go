package agent

import (
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestCompactionMessagesDropsTransientNoticesButKeepsTaskMessages(t *testing.T) {
	taskMessages := []message.Message{
		{Role: message.RoleUser, Kind: message.KindBackgroundResult, Content: "job finished"},
		{Role: message.RoleUser, Kind: message.KindSubAgentMailbox, Content: "worker result"},
		{Role: message.RoleUser, Kind: message.KindHookFeedback, Content: "verification failed"},
		{Role: message.RoleUser, Kind: message.KindLSPFollowup, Content: "diagnostic"},
		{Role: message.RoleUser, Kind: message.KindStreamContinue, Content: "continue"},
		{Role: message.RoleUser, Kind: message.KindLoopNotice, Content: "loop continuation"},
		{Role: message.RoleUser, Kind: message.KindQuestionResult, Content: "decision"},
	}
	messages := append([]message.Message{
		{Role: message.RoleUser, Content: "request"},
		{Role: message.RoleUser, Kind: message.KindProgressNotice, Content: "old progress reminder"},
		{Role: message.RoleUser, Kind: message.KindContextNotice, Content: "old pressure notice"},
	}, taskMessages...)

	got := compactionMessages(messages)
	if len(got) != 1+len(taskMessages) || got[0].Content != "request" {
		t.Fatalf("compaction projection = %+v, want request and %d task messages", got, len(taskMessages))
	}
	for i, want := range taskMessages {
		if got[i+1].Kind != want.Kind || got[i+1].Content != want.Content {
			t.Fatalf("projected task message %d = %+v, want %+v", i, got[i+1], want)
		}
	}
}

func TestDropCompactionTransientNotices(t *testing.T) {
	kept := message.Message{Role: message.RoleUser, Content: "checkpoint"}
	messages := []message.Message{
		{Role: message.RoleUser, Kind: message.KindProgressNotice, Content: "old progress reminder"},
		kept,
		{Role: message.RoleUser, Kind: message.KindContextNotice, Content: "old pressure notice"},
	}

	got := dropCompactionTransientNotices(messages)
	if len(got) != 1 || got[0].Content != kept.Content {
		t.Fatalf("compacted messages = %+v, want only %+v", got, kept)
	}
	if unchanged := dropCompactionTransientNotices([]message.Message{kept}); len(unchanged) != 1 || unchanged[0].Content != kept.Content {
		t.Fatalf("messages without transient notices changed: %+v", unchanged)
	}
}
