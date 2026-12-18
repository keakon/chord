package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/convformat"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/session"
)

// The placeholder that replaces the earliest messages of an oversized summary
// input is written by the runtime, so the summarizer transcript must label it
// a runtime notice rather than a user message.
func TestSummaryInputTruncationPlaceholderIsRuntimeNotice(t *testing.T) {
	t.Parallel()
	messages := []message.Message{
		{Role: message.RoleUser, Content: "inspect the config loader " + strings.Repeat("a", 3000)},
		{Role: message.RoleAssistant, Content: "the loader reads three files " + strings.Repeat("b", 3000)},
		{Role: message.RoleUser, Content: "refactor the config loader"},
		{Role: message.RoleAssistant, Content: "starting the refactor"},
	}
	trimmed, omitted := trimMessagesToBudgetWithRatio(messages, 0, 100)
	if omitted == 0 || len(trimmed) == 0 {
		t.Fatalf("premise: the fixture must exceed the budget, omitted=%d trimmed=%d", omitted, len(trimmed))
	}
	placeholder := trimmed[0]
	if placeholder.Role != message.RoleUser || message.IsUserAuthored(placeholder) {
		t.Fatalf("placeholder = %+v, want a user-role row that is not user-authored", placeholder)
	}
	transcript := session.ExportToMarkdown(session.Export(trimmed, nil, nil))
	placeholderAt := strings.Index(transcript, convformat.RuntimeNoticeLabel(placeholder.Kind)+"\n\n"+placeholder.Content)
	if placeholderAt < 0 || placeholderAt > strings.Index(transcript, convformat.LabelUser) {
		t.Fatalf("transcript must open with the placeholder as a runtime notice:\n%s", transcript)
	}
	if got := strings.Count(transcript, convformat.LabelUser); got != 1 {
		t.Fatalf("transcript labels %d rows as user, want only the kept user request:\n%s", got, transcript)
	}
}

// The recent-tail anchor in the summarizer prompt labels a line user only when
// the user wrote it; runtime-injected user-role rows name their kind instead.
func TestFormatRecentTailAnchorLabelsRuntimeNotices(t *testing.T) {
	t.Parallel()
	anchor := formatRecentTailAnchor([]message.Message{
		{Role: message.RoleUser, Content: "refactor the config loader"},
		{Role: message.RoleUser, Kind: message.KindSubAgentMailbox, Content: "SubAgent mailbox update: switch to a read-only review"},
		{Role: message.RoleUser, Kind: message.KindBackgroundResult, Content: "Background job finished: go test passed"},
		{Role: message.RoleAssistant, Content: "the loader now uses the shared schema"},
	})
	lines := strings.Split(anchor, "\n")
	if len(lines) != 4 {
		t.Fatalf("anchor lines = %d, want 4:\n%s", len(lines), anchor)
	}
	userLines := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "- "+string(message.RoleUser)+":") {
			userLines++
			if !strings.Contains(line, "refactor the config loader") {
				t.Fatalf("a runtime notice is labelled user: %q", line)
			}
		}
	}
	if userLines != 1 {
		t.Fatalf("user-labelled lines = %d, want only the user's request:\n%s", userLines, anchor)
	}
	for _, kind := range []string{message.KindSubAgentMailbox, message.KindBackgroundResult} {
		if !strings.Contains(anchor, "("+kind+"):") {
			t.Fatalf("anchor does not name runtime notice kind %q:\n%s", kind, anchor)
		}
	}
	if !strings.HasPrefix(lines[3], "- "+string(message.RoleAssistant)+":") {
		t.Fatalf("assistant line lost its role: %q", lines[3])
	}
}
