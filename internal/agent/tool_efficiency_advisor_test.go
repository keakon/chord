package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

func jobListNoopHook(context.Context, string, uint64, map[string]any) (*hook.Result, error) {
	return nil, nil
}

func readArgs(path string) string {
	return fmt.Sprintf(`{"path":%q,"offset":1,"limit":200}`, path)
}

func partialReadResult(start, end, total int) string {
	return fmt.Sprintf("READ_RESULT lines=%d-%d total=%d\nsample line\n", start, end, total)
}

func TestPartialReadCountingGates(t *testing.T) {
	cases := []struct {
		name      string
		toolName  string
		args      string
		rawResult string
		failed    bool
	}{
		{"full read", tools.NameRead, readArgs("a.go"), partialReadResult(1, 940, 940), false},
		{"near-full remainder", tools.NameRead, readArgs("a.go"), partialReadResult(2, 941, 941), false},
		{"file exceeds one read", tools.NameRead, readArgs("a.go"), partialReadResult(1, 200, tooloutput.MaxOutputLines+500), false},
		{"budget truncated", tools.NameRead, readArgs("a.go"), "READ_RESULT lines=1-200 total=940 truncated=budget requested_lines=1-900\nsample\n", false},
		{"no range header", tools.NameRead, readArgs("a.go"), "READ_RESULT lines=none total=940\n", false},
		{"failed read", tools.NameRead, readArgs("a.go"), partialReadResult(1, 200, 940), true},
		{"not a read", tools.NameGrep, readArgs("a.go"), partialReadResult(1, 200, 940), false},
		{"malformed args", tools.NameRead, `{`, partialReadResult(1, 200, 940), false},
		{"invalid header", tools.NameRead, readArgs("a.go"), "READ_RESULT lines=0-200 total=940\nsample\n", false},
		{"missing path", tools.NameRead, `{}`, partialReadResult(1, 200, 940), false},
	}
	for _, tc := range cases {
		turn := &Turn{}
		for i := range 6 {
			if note := turn.efficiencyNoteForToolResult(fmt.Sprintf("c%d", i), tc.toolName, tc.args, tc.rawResult, nil, tc.failed); note != "" {
				t.Fatalf("%s: unexpected note %q", tc.name, note)
			}
		}
	}
}

// Wrapped provider arguments still identify the same read path before the
// observation crosses the package boundary.
func TestEfficiencyReadObservationUnwrapsArguments(t *testing.T) {
	raw, err := json.Marshal(readArgs("pkg/sample.go"))
	if err != nil {
		t.Fatal(err)
	}
	turn := &Turn{}
	notes := 0
	for i := range 6 {
		note := turn.efficiencyNoteForToolResult(fmt.Sprintf("read-%d", i), " read ", string(raw), partialReadResult(1, 200, 940), nil, false)
		if note != "" {
			notes++
			if !strings.Contains(note, "pkg/sample.go") || !strings.Contains(note, "940 lines") {
				t.Fatalf("incomplete note: %q", note)
			}
		}
	}
	if notes != 1 {
		t.Fatalf("notes=%d, want one", notes)
	}
	var absent *Turn
	if note := absent.efficiencyNoteForToolResult("read", tools.NameRead, readArgs("pkg/sample.go"), partialReadResult(1, 200, 940), nil, false); note != "" {
		t.Fatalf("absent turn produced %q", note)
	}
}

func TestJobListEfficiencyNoteOnlyInModelContext(t *testing.T) {
	turn := &Turn{ID: 1, Ctx: context.Background()}
	wrappedDefault, err := json.Marshal(`{"include_finished":false}`)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args   string
		result string
	}{
		{"", "no background jobs"},
		{string(wrappedDefault), "no active background jobs (2 recently finished hidden; pass include_finished:true to list them)"},
		{`{"include_finished":false}`, "no background jobs"},
	}
	for i, tc := range cases {
		callID := fmt.Sprintf("job-list-%d", i)
		turn.Efficiency.Dispatch([]message.ToolCall{{ID: callID, Name: tools.NameJobList, Args: json.RawMessage(tc.args)}}, false)
		composed := finalizeToolResultTexts(context.Background(), turn, jobListNoopHook, callID, tools.NameJobList, tc.args, tc.result, nil, nil, nil)
		if composed.Display != tc.result {
			t.Fatalf("round %d display = %q, want the raw result %q", i, composed.Display, tc.result)
		}
		hasNote := strings.Contains(composed.Context, "Runtime note appended by Chord")
		switch i {
		case 0, 1:
			if hasNote || composed.Context != tc.result {
				t.Fatalf("round %d context = %q, want the raw result without a note", i, composed.Context)
			}
		case 2:
			if !hasNote || !strings.Contains(composed.Context, "Stop polling job_list") {
				t.Fatalf("third context = %q, want the job_list efficiency note", composed.Context)
			}
			if strings.Count(composed.Context, "Runtime note appended by Chord") != 1 {
				t.Fatalf("third context must carry the note once: %q", composed.Context)
			}
			again := finalizeToolResultTexts(context.Background(), turn, jobListNoopHook, callID, tools.NameJobList, tc.args, tc.result, nil, nil, nil)
			if again.Display != tc.result || strings.Contains(again.Context, "Stop polling job_list") {
				t.Fatalf("duplicate finalize changed the result: display=%q context=%q", again.Display, again.Context)
			}
			if again.ToolNote != "" {
				t.Fatalf("duplicate finalize recorded stale tool note %q", again.ToolNote)
			}
		}
	}
}

func TestJobListEfficiencyNoteResetsOnNonEmptyResult(t *testing.T) {
	const empty = "no background jobs"
	interruptions := []struct {
		name      string
		args      string
		result    string
		resultErr error
	}{
		{"include_finished", `{"include_finished":true}`, empty, nil},
		{"failure", "", empty, errors.New("job registry unavailable")},
		{"unrecognized output", "", "unrecognized output", nil},
	}
	for _, tc := range interruptions {
		t.Run(tc.name, func(t *testing.T) {
			turn := &Turn{}
			run := func(id, args, result string, resultErr error) string {
				turn.Efficiency.Dispatch([]message.ToolCall{{ID: id, Name: tools.NameJobList, Args: json.RawMessage(args)}}, false)
				return finalizeToolResultTexts(context.Background(), turn, jobListNoopHook, id, tools.NameJobList, args, result, resultErr, nil, nil).Context
			}
			run("a", "", empty, nil)
			run("b", "", empty, nil)
			if ctx := run("c", tc.args, tc.result, tc.resultErr); strings.Contains(ctx, "Stop polling") {
				t.Fatalf("%s continued the run: %q", tc.name, ctx)
			}
			run("d", "", empty, nil)
			run("e", "", empty, nil)
			if ctx := run("f", "", empty, nil); !strings.Contains(ctx, "Stop polling job_list") {
				t.Fatalf("run after %s did not fire: %q", tc.name, ctx)
			}
		})
	}
}

func primeJobListEfficiency(t *testing.T, turn *Turn, targetCallID string) {
	t.Helper()
	for i := range 2 {
		id := fmt.Sprintf("job-list-warm-%d", i)
		turn.Efficiency.Dispatch([]message.ToolCall{{ID: id, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
		if note := turn.efficiencyNoteForToolResult(id, tools.NameJobList, `{}`, "no background jobs", nil, false); note != "" {
			t.Fatalf("warm round %d produced unexpected note %q", i, note)
		}
	}
	turn.Efficiency.Dispatch([]message.ToolCall{{ID: targetCallID, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
}

func nextToolResultEvent(t *testing.T, a *MainAgent, callID string) ToolResultEvent {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case evt := <-a.outputCh:
			if tre, ok := evt.(ToolResultEvent); ok && tre.CallID == callID {
				return tre
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for ToolResultEvent %s", callID)
		}
	}
}

func TestJobListEfficiencyNoteCountsWithIgnoredArgsDiagnostics(t *testing.T) {
	cases := []struct {
		name    string
		result  string
		ignored message.IgnoredToolArg
	}{
		{
			name:   "null optional parameter on empty list",
			result: "no background jobs",
			ignored: message.IgnoredToolArg{
				Path: "args.include_finished", ValueJSON: "null", Reason: message.IgnoredToolArgReasonNull,
			},
		},
		{
			name:   "unrecognized parameter on hidden finished list",
			result: "no active background jobs (2 recently finished hidden; pass include_finished:true to list them)",
			ignored: message.IgnoredToolArg{
				Path: "args.extra", ValueJSON: "true", Reason: message.IgnoredToolArgReasonUnrecognized,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := &Turn{ID: 1, Ctx: context.Background()}
			audit := &message.ToolArgsAudit{IgnoredArgs: []message.IgnoredToolArg{tc.ignored}}
			notes := ignoredArgsNotes(audit.IgnoredArgs)
			if len(notes) != 1 {
				t.Fatalf("ignored args notes = %#v, want one diagnostic line", notes)
			}
			rawResult := appendNotes(tc.result, notes)
			for i := range 3 {
				callID := fmt.Sprintf("job-list-diag-%d", i)
				turn.Efficiency.Dispatch([]message.ToolCall{{ID: callID, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
				composed := finalizeToolResultTexts(context.Background(), turn, jobListNoopHook, callID, tools.NameJobList, `{}`, rawResult, nil, audit, nil)
				if composed.Display != rawResult {
					t.Fatalf("round %d display = %q, want raw result with diagnostics %q", i, composed.Display, rawResult)
				}
				if strings.Count(composed.Context, notes[0]) != 1 {
					t.Fatalf("round %d context lost or duplicated ignored-args diagnostics: %q", i, composed.Context)
				}
				switch i {
				case 0, 1:
					if composed.ToolNote != "" || strings.Contains(composed.Context, "Stop polling") {
						t.Fatalf("round %d emitted job_list note early: tool_note=%q context=%q", i, composed.ToolNote, composed.Context)
					}
				case 2:
					if !strings.Contains(composed.Context, "Stop polling job_list") {
						t.Fatalf("third context = %q, want job_list efficiency note after diagnostics", composed.Context)
					}
					if !strings.Contains(composed.ToolNote, "Stop polling job_list") {
						t.Fatalf("third tool note = %q, want the efficiency note", composed.ToolNote)
					}
					if strings.Contains(composed.Display, composed.ToolNote) {
						t.Fatalf("display leaked model-only job_list note: %q", composed.Display)
					}
					if strings.Index(composed.Context, notes[0]) > strings.Index(composed.Context, composed.ToolNote) {
						t.Fatalf("diagnostics must precede efficiency note: %q", composed.Context)
					}
				}
			}
		})
	}
}

func TestJobListEfficiencyNoteIgnoredArgsDiagnosticsDoNotMaskInterruptions(t *testing.T) {
	audit := &message.ToolArgsAudit{IgnoredArgs: []message.IgnoredToolArg{{
		Path: "args.extra", ValueJSON: "true", Reason: message.IgnoredToolArgReasonUnrecognized,
	}}}
	notes := ignoredArgsNotes(audit.IgnoredArgs)
	rawResult := appendNotes("no background jobs", notes)
	turn := &Turn{}
	run := func(id, args string) *composedToolResultTexts {
		turn.Efficiency.Dispatch([]message.ToolCall{{ID: id, Name: tools.NameJobList, Args: json.RawMessage(args)}}, false)
		return finalizeToolResultTexts(context.Background(), turn, jobListNoopHook, id, tools.NameJobList, args, rawResult, nil, audit, nil)
	}
	run("d0", `{}`)
	run("d1", `{}`)
	composed := run("d2", `{"include_finished":true}`)
	if composed.ToolNote != "" || strings.Contains(composed.Context, "Stop polling") {
		t.Fatalf("include_finished:true with diagnostics counted as empty: %q", composed.Context)
	}
	if strings.Count(composed.Context, notes[0]) != 1 {
		t.Fatalf("interruption context lost diagnostics: %q", composed.Context)
	}
	run("d3", `{}`)
	run("d4", `{}`)
	composed = run("d5", `{}`)
	if composed.ToolNote == "" || !strings.Contains(composed.Context, "Stop polling job_list") {
		t.Fatalf("fresh run after include_finished:true did not fire: context=%q note=%q", composed.Context, composed.ToolNote)
	}
}

func TestJobListResultWithoutIgnoredArgsNotesRequiresExactSuffix(t *testing.T) {
	audit := &message.ToolArgsAudit{IgnoredArgs: []message.IgnoredToolArg{{
		Path: "args.extra", ValueJSON: "1", Reason: message.IgnoredToolArgReasonUnrecognized,
	}}}
	note := ignoredArgsNotes(audit.IgnoredArgs)[0]
	const empty = "no background jobs"
	other := "Note: ignored null parameter(s): args.other; treated as unset, so pass a value or omit the parameter"
	cases := []struct {
		name      string
		rawResult string
		audit     *message.ToolArgsAudit
		want      string
	}{
		{"exact diagnostic suffix", appendNotes(empty, []string{note}), audit, empty},
		{"no audit", empty + "\n" + note, nil, empty + "\n" + note},
		{"extra trailing text", empty + "\n" + note + "\nextra", audit, empty + "\n" + note + "\nextra"},
		{"missing separator newline", empty + note, audit, empty + note},
		{"different diagnostic line", empty + "\n" + other, audit, empty + "\n" + other},
	}
	for _, tc := range cases {
		if got := jobListResultWithoutIgnoredArgsNotes(tc.rawResult, tc.audit); got != tc.want {
			t.Fatalf("%s: stripped result = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFinalizeJobListToolNoteTracksHookModification(t *testing.T) {
	cases := []struct {
		name         string
		modify       func(string) string
		wantRecorded bool
	}{
		{
			name: "keeps note line and appends tail",
			modify: func(contextResult string) string {
				return contextResult + "\ncustom hook tail"
			},
			wantRecorded: true,
		},
		{
			name: "removes note line",
			modify: func(contextResult string) string {
				var kept []string
				for line := range strings.SplitSeq(contextResult, "\n") {
					if !strings.Contains(line, "Stop polling job_list") {
						kept = append(kept, line)
					}
				}
				return strings.TrimRight(strings.Join(kept, "\n"), "\n")
			},
			wantRecorded: false,
		},
		{
			name: "rewrites note line",
			modify: func(contextResult string) string {
				return strings.ReplaceAll(contextResult, "Runtime note appended by Chord", "Runtime note rewritten somewhere else")
			},
			wantRecorded: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := &Turn{ID: 1, Ctx: context.Background()}
			const empty = "no background jobs"
			for i := range 2 {
				id := fmt.Sprintf("warm-%d", i)
				turn.Efficiency.Dispatch([]message.ToolCall{{ID: id, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
				_ = finalizeToolResultTexts(context.Background(), turn, jobListNoopHook, id, tools.NameJobList, `{}`, empty, nil, nil, nil)
			}
			hookSawNote := false
			sawHookData := false
			hook := func(ctx context.Context, event string, turnID uint64, data map[string]any) (*hook.Result, error) {
				contextResult, _ := data["context_result"].(string)
				sawHookData = true
				if strings.Contains(contextResult, "Stop polling job_list") {
					hookSawNote = true
				}
				return &hook.Result{
					Action: hook.ActionModify,
					Data:   map[string]any{"context_result": tc.modify(contextResult)},
				}, nil
			}
			turn.Efficiency.Dispatch([]message.ToolCall{{ID: "third", Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
			composed := finalizeToolResultTexts(context.Background(), turn, hook, "third", tools.NameJobList, `{}`, empty, nil, nil, nil)
			if !sawHookData || !hookSawNote {
				t.Fatalf("hook did not see the efficiency note in context_result (sawData=%v sawNote=%v)", sawHookData, hookSawNote)
			}
			recorded := composed.ToolNote != ""
			if recorded != tc.wantRecorded {
				t.Fatalf("ToolNote = %q, want recorded=%v (context=%q)", composed.ToolNote, tc.wantRecorded, composed.Context)
			}
			if tc.wantRecorded && !strings.Contains(composed.Context, composed.ToolNote) {
				t.Fatalf("recorded ToolNote %q is not in the finalized context: %q", composed.ToolNote, composed.Context)
			}
		})
	}
}

func TestMainHandleToolResultPersistsJobListEfficiencyToolNote(t *testing.T) {
	for _, tc := range []struct {
		name     string
		composed bool
	}{
		{"composed", true},
		{"promoted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.newTurn("")
			turn := a.turn
			turn.PendingToolCalls.Store(2)
			const callID = "job-list-main"
			const base = "no background jobs"
			audit := &message.ToolArgsAudit{
				OriginalArgsJSON:  `{"include_finished":null}`,
				EffectiveArgsJSON: `{}`,
				IgnoredArgs:       []message.IgnoredToolArg{{Path: "args.include_finished", ValueJSON: "null", Reason: message.IgnoredToolArgReasonNull}},
			}
			diagnostics := ignoredArgsNotes(audit.IgnoredArgs)
			if len(diagnostics) != 1 {
				t.Fatalf("diagnostics = %#v, want one", diagnostics)
			}
			rawResult := appendNotes(base, diagnostics)
			payloadNotes := make([]string, 1, 4)
			payloadNotes[0] = diagnostics[0]
			backing := payloadNotes[:cap(payloadNotes)]
			primeJobListEfficiency(t, turn, callID)
			turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameJobList, ArgsJSON: `{}`})
			payload := &ToolResultPayload{
				CallID:   callID,
				Name:     tools.NameJobList,
				ArgsJSON: `{}`,
				Audit:    audit,
				Result:   rawResult,
				Notes:    payloadNotes,
				TurnID:   turn.ID,
			}
			if tc.composed {
				payload.composedTexts = finalizeToolResultTexts(turn.Ctx, turn, jobListNoopHook, payload.CallID, payload.Name, payload.ArgsJSON, payload.Result, payload.Error, payload.Audit, payload.FileState)
			}
			a.handleToolResult(Event{Type: EventToolResult, TurnID: turn.ID, Payload: payload})
			event := nextToolResultEvent(t, a, callID)
			msgs := toolMessagesForCall(t, a.GetMessages(), callID)
			if len(msgs) != 1 {
				t.Fatalf("tool messages = %d, want 1", len(msgs))
			}
			msg := msgs[0]
			if len(event.Notes) != 2 || event.Notes[0] != diagnostics[0] {
				t.Fatalf("event notes = %#v, want diagnostics plus efficiency note", event.Notes)
			}
			efficiencyNote := event.Notes[1]
			if !strings.Contains(efficiencyNote, "Stop polling job_list") {
				t.Fatalf("event efficiency note = %q", efficiencyNote)
			}
			if len(msg.ToolNotes) != 2 || msg.ToolNotes[0] != diagnostics[0] || msg.ToolNotes[1] != efficiencyNote {
				t.Fatalf("persisted tool notes = %#v, want %#v", msg.ToolNotes, event.Notes)
			}
			if !strings.Contains(msg.Content, base) || !strings.Contains(msg.Content, diagnostics[0]) || strings.Count(msg.Content, efficiencyNote) != 1 {
				t.Fatalf("persisted content = %q, want raw output, diagnostics and one efficiency note", msg.Content)
			}
			if event.Result != rawResult || strings.Contains(event.Result, "Stop polling") {
				t.Fatalf("display result = %q, want raw result %q without efficiency note", event.Result, rawResult)
			}
			if len(payload.Notes) != 1 || payload.Notes[0] != diagnostics[0] || backing[1] != "" {
				t.Fatalf("published payload notes mutated: len=%d backing=%q", len(payload.Notes), backing)
			}
			if tc.composed && (payload.composedTexts.ToolNote != efficiencyNote || msg.Content != payload.composedTexts.Context) {
				t.Fatalf("composed ToolNote/Context mismatch: toolNote=%q context=%q", payload.composedTexts.ToolNote, payload.composedTexts.Context)
			}
		})
	}
}

func TestSubAgentHandleToolResultPersistsJobListEfficiencyToolNote(t *testing.T) {
	for _, tc := range []struct {
		name     string
		composed bool
	}{
		{"composed", true},
		{"promoted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			sub := newControllableTestSubAgent(t, a, "job-list-tool-notes")
			sub.newTurn()
			turn := sub.turn
			turn.PendingToolCalls.Store(2)
			const callID = "job-list-sub"
			const base = "no background jobs"
			audit := &message.ToolArgsAudit{
				OriginalArgsJSON:  `{"include_finished":null}`,
				EffectiveArgsJSON: `{}`,
				IgnoredArgs:       []message.IgnoredToolArg{{Path: "args.include_finished", ValueJSON: "null", Reason: message.IgnoredToolArgReasonNull}},
			}
			diagnostics := ignoredArgsNotes(audit.IgnoredArgs)
			if len(diagnostics) != 1 {
				t.Fatalf("diagnostics = %#v, want one", diagnostics)
			}
			rawResult := appendNotes(base, diagnostics)
			resultNotes := make([]string, 1, 4)
			resultNotes[0] = diagnostics[0]
			backing := resultNotes[:cap(resultNotes)]
			primeJobListEfficiency(t, turn, callID)
			turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameJobList, ArgsJSON: `{}`})
			result := &toolResult{
				CallID:   callID,
				Name:     tools.NameJobList,
				ArgsJSON: `{}`,
				Audit:    audit,
				Result:   rawResult,
				Notes:    resultNotes,
				TurnID:   turn.ID,
			}
			if tc.composed {
				result.composed = finalizeToolResultTexts(turn.Ctx, turn, jobListNoopHook, result.CallID, result.Name, result.ArgsJSON, result.Result, result.Error, result.Audit, result.FileState)
			}
			sub.handleToolResult(result)
			event := nextToolResultEvent(t, a, callID)
			msgs := toolMessagesForCall(t, sub.GetMessages(), callID)
			if len(msgs) != 1 {
				t.Fatalf("tool messages = %d, want 1", len(msgs))
			}
			msg := msgs[0]
			if len(event.Notes) != 2 || event.Notes[0] != diagnostics[0] {
				t.Fatalf("event notes = %#v, want diagnostics plus efficiency note", event.Notes)
			}
			efficiencyNote := event.Notes[1]
			if !strings.Contains(efficiencyNote, "Stop polling job_list") {
				t.Fatalf("event efficiency note = %q", efficiencyNote)
			}
			if len(msg.ToolNotes) != 2 || msg.ToolNotes[0] != diagnostics[0] || msg.ToolNotes[1] != efficiencyNote {
				t.Fatalf("persisted tool notes = %#v, want %#v", msg.ToolNotes, event.Notes)
			}
			if !strings.Contains(msg.Content, base) || !strings.Contains(msg.Content, diagnostics[0]) || strings.Count(msg.Content, efficiencyNote) != 1 {
				t.Fatalf("persisted content = %q, want raw output, diagnostics and one efficiency note", msg.Content)
			}
			if event.Result != rawResult || strings.Contains(event.Result, "Stop polling") {
				t.Fatalf("display result = %q, want raw result %q without efficiency note", event.Result, rawResult)
			}
			if len(result.Notes) != 1 || result.Notes[0] != diagnostics[0] || backing[1] != "" {
				t.Fatalf("published result notes mutated: len=%d backing=%q", len(result.Notes), backing)
			}
			if tc.composed && (result.composed.ToolNote != efficiencyNote || msg.Content != result.composed.Context) {
				t.Fatalf("composed ToolNote/Context mismatch: toolNote=%q context=%q", result.composed.ToolNote, result.composed.Context)
			}
		})
	}
}

func TestJobListEfficiencyToolNotePersistsThroughDeliveryCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  bool
	}{
		{"main", false},
		{"sub", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newReadyTestMainAgent(t)
			a.persist.closeUntil(nil)
			<-a.persist.done
			a.persist = newPersistencePump(2)
			received := make(chan persistEntry, 1)
			release := make(chan struct{})
			a.persist.start(func(entry persistEntry) {
				received <- entry
				<-release
				entry.after(nil)
			})
			defer func() {
				close(release)
				a.persist.closeUntil(nil)
				<-a.persist.done
			}()
			a.installRecoveryManager(recovery.NewRecoveryManager(t.TempDir()))
			a.newTurn("")

			const (
				callID     = "job-list-delivery"
				base       = "no background jobs"
				diagnostic = "Note: ignored null parameter(s): args.include_finished; treated as unset, so pass a value or omit the parameter"
				note       = "Runtime note appended by Chord: stop polling job_list and wait for a new notification."
			)
			notes := make([]string, 1, 4)
			notes[0] = diagnostic
			backing := notes[:cap(notes)]
			contextResult := base + "\n" + diagnostic + "\n\n" + note
			delivered := []message.DeliveredFile{{ID: "delivery"}}

			if tc.sub {
				sub := newControllableTestSubAgent(t, a, "job-list-delivery-tool-notes")
				sub.newTurn()
				result := &toolResult{
					CallID:         callID,
					Name:           tools.NameJobList,
					TurnID:         sub.turn.ID,
					DeliveredFiles: delivered,
					Notes:          notes,
					composed:       &composedToolResultTexts{Display: base + "\n" + diagnostic, Context: contextResult, ToolNote: note},
				}
				if !sub.beginDeliveryCommit(result) {
					t.Fatal("sub delivered result did not enqueue a durable commit")
				}
			} else {
				payload := &ToolResultPayload{
					CallID:         callID,
					Name:           tools.NameJobList,
					TurnID:         a.turn.ID,
					DeliveredFiles: delivered,
					Notes:          notes,
					composedTexts:  &composedToolResultTexts{Display: base + "\n" + diagnostic, Context: contextResult, ToolNote: note},
				}
				if !a.beginDeliveryCommit(payload) {
					t.Fatal("main delivered result did not enqueue a durable commit")
				}
			}

			var entry persistEntry
			select {
			case entry = <-received:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for durable delivery commit")
			}
			wantNotes := []string{diagnostic, note}
			if len(entry.msg.ToolNotes) != len(wantNotes) || entry.msg.ToolNotes[0] != wantNotes[0] || entry.msg.ToolNotes[1] != wantNotes[1] {
				t.Fatalf("durable delivery ToolNotes = %#v, want %#v", entry.msg.ToolNotes, wantNotes)
			}
			if len(notes) != 1 || notes[0] != diagnostic || backing[1] != "" {
				t.Fatalf("delivery commit mutated published notes: len=%d backing=%q", len(notes), backing)
			}
		})
	}
}

func TestHandleToolResultWithoutEfficiencyNoteKeepsToolNotes(t *testing.T) {
	const base = "no background jobs"
	audit := &message.ToolArgsAudit{IgnoredArgs: []message.IgnoredToolArg{{
		Path: "args.extra", ValueJSON: "true", Reason: message.IgnoredToolArgReasonUnrecognized,
	}}}
	diagnostics := ignoredArgsNotes(audit.IgnoredArgs)
	rawResult := appendNotes(base, diagnostics)

	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	turn := a.turn
	turn.PendingToolCalls.Store(2)
	const mainCallID = "job-list-main-no-note"
	turn.Efficiency.Dispatch([]message.ToolCall{{ID: mainCallID, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
	turn.recordPendingToolCall(PendingToolCall{CallID: mainCallID, Name: tools.NameJobList, ArgsJSON: `{}`})
	a.handleToolResult(Event{Type: EventToolResult, TurnID: turn.ID, Payload: &ToolResultPayload{
		CallID: mainCallID, Name: tools.NameJobList, ArgsJSON: `{}`, Audit: audit, Result: rawResult, Notes: append([]string(nil), diagnostics...), TurnID: turn.ID,
	}})
	mainEvent := nextToolResultEvent(t, a, mainCallID)
	if len(mainEvent.Notes) != 1 || mainEvent.Notes[0] != diagnostics[0] {
		t.Fatalf("main event notes = %#v, want only diagnostics", mainEvent.Notes)
	}
	mainMsgs := toolMessagesForCall(t, a.GetMessages(), mainCallID)
	if len(mainMsgs) != 1 || mainMsgs[0].Content != rawResult || len(mainMsgs[0].ToolNotes) != 1 || mainMsgs[0].ToolNotes[0] != diagnostics[0] {
		t.Fatalf("main message = %+v, want unchanged content and notes", mainMsgs)
	}

	parent := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, parent, "job-list-no-note")
	sub.newTurn()
	subTurn := sub.turn
	subTurn.PendingToolCalls.Store(2)
	const subCallID = "job-list-sub-no-note"
	subTurn.Efficiency.Dispatch([]message.ToolCall{{ID: subCallID, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}, false)
	subTurn.recordPendingToolCall(PendingToolCall{CallID: subCallID, Name: tools.NameJobList, ArgsJSON: `{}`})
	sub.handleToolResult(&toolResult{
		CallID: subCallID, Name: tools.NameJobList, ArgsJSON: `{}`, Audit: audit, Result: rawResult, Notes: append([]string(nil), diagnostics...), TurnID: subTurn.ID,
	})
	subEvent := nextToolResultEvent(t, parent, subCallID)
	if len(subEvent.Notes) != 1 || subEvent.Notes[0] != diagnostics[0] {
		t.Fatalf("sub event notes = %#v, want only diagnostics", subEvent.Notes)
	}
	subMsgs := toolMessagesForCall(t, sub.GetMessages(), subCallID)
	if len(subMsgs) != 1 || subMsgs[0].Content != rawResult || len(subMsgs[0].ToolNotes) != 1 || subMsgs[0].ToolNotes[0] != diagnostics[0] {
		t.Fatalf("sub message = %+v, want unchanged content and notes", subMsgs)
	}
}
