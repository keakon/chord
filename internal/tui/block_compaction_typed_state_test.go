package tui

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func TestWrapCompactionTypedStateForDisplayWrapsPayload(t *testing.T) {
	payload := `{"decisions":["keep the machine payload verbatim"]}`
	body := "## Current User Request\n- continue\n\n" + message.CompactionTypedStateHeading + "\n- " + payload + "\n\n## Next Step\n- ship"
	want := "## Current User Request\n- continue\n\n" + message.CompactionTypedStateHeading +
		"\n### Completed\n- None recorded\n\n### Decisions\n- keep the machine payload verbatim\n\n" +
		"### Carried Decisions\n- None carried\n\n" +
		"### Open Issues\n- None recorded\n\n### Carried Open Issues\n- None carried\n\n## Next Step\n- ship"

	if got := wrapCompactionTypedStateForDisplay(body); got != want {
		t.Fatalf("wrapped body = %q, want %q", got, want)
	}
}

func TestWrapCompactionTypedStateForDisplayKeepsProse(t *testing.T) {
	cases := map[string]string{
		"payload is not JSON":    message.CompactionTypedStateHeading + "\n- see the archived history",
		"no payload":             message.CompactionTypedStateHeading + "\n",
		"heading mid-line":       "- the card shows " + message.CompactionTypedStateHeading + " for machine state",
		"heading inside a fence": "```\n" + message.CompactionTypedStateHeading + "\n- {\"decisions\":[\"x\"]}\n```",
	}
	for name, body := range cases {
		if got := wrapCompactionTypedStateForDisplay(body); got != body {
			t.Fatalf("%s: body was rewritten to %q", name, got)
		}
	}
}

func TestWrapCompactionTypedStateForDisplayKeepsUnprojectableJSONRaw(t *testing.T) {
	// A payload that parses as JSON but cannot be projected has no structured
	// form, so it keeps rendering as a fenced JSON block.
	for _, payload := range []string{
		`{"decisions":"not a list"}`,
		`[1,2]`,
		`null`,
	} {
		body := message.CompactionTypedStateHeading + "\n- " + payload
		got := wrapCompactionTypedStateForDisplay(body)
		if !strings.Contains(got, "```json\n"+payload+"\n```") {
			t.Fatalf("unprojectable typed state %s should remain readable as raw JSON:\n%s", payload, got)
		}
		if strings.Contains(got, "### Decisions") {
			t.Fatalf("unprojectable typed state %s should not render a misleading structured section:\n%s", payload, got)
		}
	}
}

func TestWrapCompactionTypedStateForDisplayEscapesListItems(t *testing.T) {
	payload := `{"open_issues":["check | parser"],"carried_decisions":["keep [raw] state"]}`
	body := message.CompactionTypedStateHeading + "\n- " + payload

	got := wrapCompactionTypedStateForDisplay(body)
	for _, want := range []string{
		"### Open Issues",
		"- check \\| parser",
		"### Carried Decisions",
		"- keep \\[raw\\] state",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("display missing %q:\n%s", want, got)
		}
	}
}

func TestTypedCheckpointDisplayPreservesMultilineValues(t *testing.T) {
	payload := `{"completed":["first line\nsecond line"]}`
	body := message.CompactionTypedStateHeading + "\n- " + payload

	got := wrapCompactionTypedStateForDisplay(body)
	if !strings.Contains(got, "- first line ⏎ second line") {
		t.Fatalf("display missing the flattened multiline value:\n%s", got)
	}
	if strings.Contains(got, "### Raw JSON") || strings.Contains(got, payload) {
		t.Fatalf("structured display must not repeat the raw payload:\n%s", got)
	}
}

func TestCompactionTypedStateDisplayDoesNotChangeCopiedCheckpoint(t *testing.T) {
	content := message.CompactionSummaryHeader +
		message.CompactionTypedStateHeading + "\n- " +
		`{"decisions":["keep raw state"]}` +
		message.CompactionCompressedTag + "\nArchived history files:\n- history-1.md"
	block := &Block{
		ID:                   0,
		Type:                 BlockCompactionSummary,
		Content:              content,
		CompactionSummaryRaw: content,
	}
	block.Render(100, "")
	if got := blockPlainContent(block); got != content {
		t.Fatalf("copied checkpoint = %q, want original content %q", got, content)
	}
}

// The card renders the structured projection of the machine payload instead of
// displaying the JSON document itself.
func TestCompactionCardRendersStructuredTypedState(t *testing.T) {
	payload := `{"decisions":["keep the payload verbatim"],"open_issues":["verify the card"]}`
	content := message.CompactionSummaryHeader +
		"## Current User Request\n- continue the display work\n\n" +
		message.CompactionTypedStateHeading + "\n- " + payload + "\n" +
		message.CompactionCompressedTag +
		"\nEarlier conversation was compacted.\nArchived history files:\n- history-1.md"
	block := &Block{ID: 0, Type: BlockCompactionSummary, Content: content, CompactionSummaryMode: message.CompactionSummaryModeModelDriven}
	plain := terminaltext.StripANSI(strings.Join(block.Render(120, ""), "\n"))

	if strings.Contains(plain, payload) {
		t.Fatalf("typed state payload is still rendered as raw text:\n%s", plain)
	}
	for _, want := range []string{"Decisions", "keep the payload verbatim", "Open Issues", "verify the card"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("structured typed state label %q missing:\n%s", want, plain)
		}
	}
}
