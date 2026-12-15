package tui

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func TestJobListEfficiencyNoteIsStrippedFromRestoredToolCard(t *testing.T) {
	const (
		width          = 160
		efficiencyNote = "Runtime note appended by Chord: repeated job_list checks returned no active jobs; stop polling job_list and wait for a new notification."
	)
	cases := []struct {
		name         string
		requestArgs  string
		effective    string
		rawResult    string
		ignored      *message.IgnoredToolArg
		diagnostic   string
		headerOption string
	}{
		{
			name:         "null optional parameter with diagnostics",
			requestArgs:  `{"include_finished":null}`,
			effective:    `{}`,
			rawResult:    "no background jobs",
			ignored:      &message.IgnoredToolArg{Path: "args.include_finished", ValueJSON: "null", Reason: message.IgnoredToolArgReasonNull},
			diagnostic:   "Note: ignored null parameter(s): args.include_finished; treated as unset, so pass a value or omit the parameter",
			headerOption: "ignored include_finished=null",
		},
		{
			name:         "unrecognized parameter with hidden finished jobs",
			requestArgs:  `{"extra":true}`,
			effective:    `{}`,
			rawResult:    "no active background jobs (2 recently finished hidden; pass include_finished:true to list them)",
			ignored:      &message.IgnoredToolArg{Path: "args.extra", ValueJSON: "true", Reason: message.IgnoredToolArgReasonUnrecognized},
			diagnostic:   "Note: ignored unrecognized parameter(s): args.extra",
			headerOption: "ignored extra=true",
		},
		{
			name:        "without ignored parameters",
			requestArgs: `{}`,
			effective:   `{}`,
			rawResult:   "no background jobs",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var audit *message.ToolArgsAudit
			var notes []string
			displayResult := tc.rawResult
			if tc.ignored != nil {
				audit = &message.ToolArgsAudit{
					OriginalArgsJSON:  tc.requestArgs,
					EffectiveArgsJSON: tc.effective,
					IgnoredArgs:       []message.IgnoredToolArg{*tc.ignored},
				}
				displayResult += "\n" + tc.diagnostic
				notes = append(notes, tc.diagnostic)
			}
			notes = append(notes, efficiencyNote)
			contextResult := displayResult + "\n\n" + efficiencyNote

			const callID = "job-list-call"
			m := NewModelWithSize(&sessionControlAgent{}, width, 30)
			_ = m.handleAgentEvent(agentEventMsg{event: agent.ToolCallStartEvent{
				ID:       callID,
				Name:     tools.NameJobList,
				ArgsJSON: tc.requestArgs,
			}})
			_ = m.handleAgentEvent(agentEventMsg{event: agent.ToolResultEvent{
				CallID:   callID,
				Name:     tools.NameJobList,
				ArgsJSON: tc.effective,
				Audit:    audit,
				Result:   displayResult,
				Notes:    notes,
				Status:   message.ToolStatusSuccess,
			}})
			liveBlock, ok := m.viewport.FindBlockByToolID(callID)
			if !ok {
				t.Fatal("expected live job_list tool block")
			}
			if !slices.Equal(liveBlock.ResultNotes, notes) {
				t.Fatalf("live result notes = %#v, want %#v", liveBlock.ResultNotes, notes)
			}

			nextID := liveBlock.ID
			restored := messagesToBlocks([]message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameJobList, Args: json.RawMessage(tc.requestArgs)}}},
				{
					Role:       message.RoleTool,
					ToolCallID: callID,
					ToolStatus: string(message.ToolStatusSuccess),
					Content:    contextResult,
					ToolNotes:  notes,
					Audit:      audit,
				},
			}, &nextID)
			if len(restored) != 1 {
				t.Fatalf("restored block count = %d, want 1", len(restored))
			}
			restoredBlock := restored[0]
			if !slices.Equal(restoredBlock.ResultNotes, notes) {
				t.Fatalf("restored notes = %#v, want %#v", restoredBlock.ResultNotes, notes)
			}

			liveBlock.ToolCallDetailExpanded = true
			restoredBlock.ToolCallDetailExpanded = true
			liveView := terminaltext.StripANSI(strings.Join(liveBlock.Render(width, ""), "\n"))
			restoredView := terminaltext.StripANSI(strings.Join(restoredBlock.Render(width, ""), "\n"))
			if liveView != restoredView {
				t.Fatalf("restored job_list card differs from live card:\nlive:\n%s\nrestored:\n%s", liveView, restoredView)
			}
			if !strings.Contains(restoredView, tc.rawResult) {
				t.Fatalf("restored card lost raw job_list output:\n%s", restoredView)
			}
			if strings.Contains(restoredView, "Stop polling job_list") || strings.Contains(restoredView, "Runtime note appended by Chord") {
				t.Fatalf("restored card leaked the model-only job_list efficiency note:\n%s", restoredView)
			}
			if tc.diagnostic != "" {
				if strings.Contains(restoredView, tc.diagnostic) {
					t.Fatalf("diagnostic note leaked into the result body:\n%s", restoredView)
				}
				if !strings.Contains(restoredView, tc.headerOption) {
					t.Fatalf("parameter diagnostic missing from card header (want %q):\n%s", tc.headerOption, restoredView)
				}
			}
		})
	}
}
