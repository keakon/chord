package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

// Notify uses the same connector, bold label and plain value as other tools.
func TestNotifyCardUsesFieldRowGrammar(t *testing.T) {
	b := &Block{
		ID:            0,
		Type:          BlockToolCall,
		ToolName:      tools.NameNotify,
		Content:       `{"message":"cross-check the checkpoint tree","kind":"progress"}`,
		ResultContent: "Your owner agent has been notified. Continue working.",
		ResultDone:    true,
	}
	plain := terminaltext.StripANSI(strings.Join(b.Render(100, ""), "\n"))

	// "kind" used to be a lowercase 4-space row with no connector, and the
	// status word "Sent" used to be a bare colon-less row.
	for _, want := range []string{
		"↳ Kind: progress",
		"↳ Message:",
		"↳ Status: Sent",
		"↳ Result:",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("notify card missing %q; got:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "kind: progress") {
		t.Fatalf("notify card still renders the lowercase un-connected kind row:\n%s", plain)
	}
	if strings.Contains(plain, "↳ Sent\n") {
		t.Fatalf("notify card still renders a bare colon-less status row:\n%s", plain)
	}
}

func TestAgentMessageCardUsesCanonicalBodyWithoutExtraMetadataRows(t *testing.T) {
	body := "SubAgent mailbox update:\n" +
		"- agent_id: worker-1\n" +
		"- task_id: task-1\n" +
		"- kind: completed\n" +
		"- message_type: notice\n" +
		"- subtype: task_completion\n" +
		"- source: task-1#1\n" +
		"- summary: implementation complete"
	b := newSubAgentMailboxBlock(1, "completed", "task_completion", "worker-1", "task-1", body, "")
	plain := terminaltext.StripANSI(strings.Join(b.Render(100, ""), "\n"))

	for _, want := range []string{
		"AGENT COMPLETE",
		"agent_id: worker-1",
		"task_id: task-1",
		"source: task-1#1",
		"kind: completed",
		"message_type: notice",
		"subtype: task_completion",
		"summary: implementation complete",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("agent message card missing canonical body text %q; got:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "↳ From:") || strings.Contains(plain, "↳ Kind:") {
		t.Fatalf("agent message card adds metadata rows outside its canonical body:\n%s", plain)
	}
}

// The Delegate (task) result is a JSON handle that the runtime commonly
// appends a prose note to (e.g. "Note: ignored unrecognized parameter(s): …").
// The previous parser used json.Unmarshal, which rejects trailing text and
// silently fell through to dumping the whole payload — a raw-JSON blob the
// user had to read past. The tolerant parser now decodes the first JSON
// value, returns the rest for the caller to render as a note, and the
// Worker section renders the handle's fields as structured rows. This pins
// all three: structured fields (including the ones the old local struct
// silently dropped — plan_task_ref, semantic_task_key, suggested_action),
// the trailing note rendered separately, and the absence of the raw JSON.
func TestDelegateWorkerRendersHandleFieldsAndTrailingNote(t *testing.T) {
	b := &Block{
		ID:            0,
		Type:          BlockToolCall,
		ToolName:      tools.NameDelegate,
		Content:       `{"description":"review the card styles","agent_type":"reviewer"}`,
		ResultContent: `{"status":"started","task_id":"adhoc-7","agent_id":"expert-12","message":"running in background","plan_task_ref":"view-switch","semantic_task_key":"tui-view-switch-streaming-card-order","suggested_action":"split the task before delegating both halves"}` + "\n" + `Note: ignored unrecognized parameter(s): args.unknown_extra.flag`,
		ResultDone:    true,
	}
	plain := terminaltext.StripANSI(strings.Join(b.Render(120, ""), "\n"))

	// Every non-empty handle field renders as a "↳ Label: value" row in the
	// expanded field layer, so the task_id carries the full machine-readable
	// handle, adhoc- prefix included. Each value stays a plain string, not
	// re-expanded as JSON.
	for _, want := range []string{
		"↳ Status: started",
		"↳ Agent id: expert-12",
		"↳ Task id: adhoc-7",
		"↳ Plan task ref: view-switch",
		"↳ Semantic task key: tui-view-switch-streaming-card-order",
		"↳ Suggested action: split the task before delegating both halves",
		"↳ Message: running in background",
		"Note: ignored unrecognized parameter(s): args.unknown_extra.flag",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("delegate Worker section missing %q; got:\n%s", want, plain)
		}
	}
	// The raw JSON must not leak back into the body: neither the top-level
	// payload nor any machine field key may fall through to the raw-text path.
	for _, banned := range []string{
		`"status":"started"`,
		`"message":`,
	} {
		if strings.Contains(plain, banned) {
			t.Fatalf("delegate Worker section leaks raw JSON %q; got:\n%s", banned, plain)
		}
	}
	// The full machine-readable task id appears on exactly one field row:
	// compact/title surfaces shorten an ad-hoc handle to "#N", and a second
	// field row would mean the handle section rendered twice. Counting the
	// bare id would misfire when the args body or the runtime note legally
	// mentions the same id, so the row itself is the assertion target.
	if got := strings.Count(plain, "↳ Task id: adhoc-7"); got != 1 {
		t.Fatalf("delegate Worker section should render exactly one task id field row; got %d:\n%s", got, plain)
	}
}

// Long task-handle values must stay fully visible: a single overflowing row
// is cut at the card edge by the width-limited wrapper, silently dropping the
// tail of a long runtime message or a verbose duplicate suggestion. The shared
// field-row helper wraps such values on continuation lines aligned under the
// value column, so the end of the value shows on both a normal card and a
// narrow one.
func TestDelegateWorkerWrapsLongHandleValues(t *testing.T) {
	handle := tools.TaskHandle{
		Status:          "started",
		TaskID:          "adhoc-9",
		AgentID:         "expert-3",
		Message:         "checking the existing task for the same deliverable before starting this delegate run and verifying the card wrapper keeps every field fully visible",
		SuggestedAction: "continue the existing task with notify instead of starting a duplicate, and keep this new delegation focused on the remaining work for the second runner",
	}
	payload, err := json.Marshal(handle)
	if err != nil {
		t.Fatal(err)
	}
	b := &Block{
		ID:            0,
		Type:          BlockToolCall,
		ToolName:      tools.NameDelegate,
		Content:       `{"description":"review the card styles","agent_type":"reviewer"}`,
		ResultContent: string(payload),
		ResultDone:    true,
	}
	// The end of the message and the end of the suggested action are the tails
	// a width truncation would cut (the pre-fix card cut each row at the card
	// edge, dropping everything past roughly the first line). Tail tokens are
	// probed per width: on a wide card the closing words stay on one line,
	// while a narrow card can hard-break them, so there the tail is asserted
	// by the fragments that survive the wrap intact.
	tailProbes := map[int][]string{
		120: {
			"fully visible",
			"second runner",
		},
		70: {
			"visible",
			"runner",
		},
	}
	for _, width := range []int{120, 70} {
		plain := terminaltext.StripANSI(strings.Join(b.Render(width, ""), "\n"))
		for _, want := range tailProbes[width] {
			if !strings.Contains(plain, want) {
				t.Fatalf("delegate Worker section lost the tail of a long handle value at width %d: missing %q; got:\n%s", width, want, plain)
			}
		}
		// The value must actually wrap: each tail has to sit on a later line
		// than its label, not share one overflowing row.
		rows := strings.Split(plain, "\n")
		for _, probe := range []struct{ label, tail string }{
			{label: "Message:", tail: "fully visible"},
			{label: "Suggested action:", tail: "second runner"},
		} {
			labelRow, tailRow := -1, -1
			for i, row := range rows {
				if labelRow < 0 && strings.Contains(row, probe.label) {
					labelRow = i
				}
				if tailRow < 0 && strings.Contains(row, probe.tail) {
					tailRow = i
				}
			}
			if labelRow < 0 || tailRow <= labelRow {
				t.Fatalf("delegate Worker section should wrap the %s value below its label at width %d; got:\n%s", probe.label, width, plain)
			}
		}
	}
}
