package message

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestQuestionDecisionIdentityUsesTheDurableFact(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fact     string
		kind     string
		decision bool
	}{
		{name: "answer", fact: `{"operation":"answer","result":{"outcome":"answered"}}`, decision: true},
		{name: "revision", fact: `{"operation":"revise","result":{"outcome":"answered"}}`, decision: true},
		{name: "default", fact: `{"operation":"expire","result":{"outcome":"defaulted"}}`, decision: true},
		{name: "typed decision", kind: KindQuestionResult, fact: `{"result":{"outcome":"answered"}}`, decision: true},
		{name: "withdrawal", fact: `{"operation":"withdraw_requirement","source_id":"input-1","result":{"outcome":"cancelled"}}`},
		{name: "replacement", fact: `{"operation":"replace_requirement","source_id":"input-2","result":{"outcome":"superseded"}}`},
		{name: "local state", kind: KindQuestionState, fact: `{"result":{"outcome":"answered"}}`},
		{name: "creation", fact: `{"operation":"create"}`},
		{name: "null result", fact: `{"result":null}`},
		{name: "malformed result", fact: `{"result":"answered"}`},
		{name: "invalid JSON", fact: `{`},
		{name: "ordinary input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := Message{Role: RoleUser, Kind: tc.kind, Content: "Input text", Question: json.RawMessage(tc.fact)}
			if got := IsQuestionDecision(msg); got != tc.decision {
				t.Fatalf("decision = %v, want %v", got, tc.decision)
			}
			wantUser := !tc.decision && tc.kind != KindQuestionState
			if got := IsUserAuthored(msg); got != wantUser {
				t.Fatalf("user-authored = %v, want %v", got, wantUser)
			}
		})
	}
}

func TestAnsweredQuestionDecisionTextKeepsOnlyAnsweredOutcomes(t *testing.T) {
	const updates = `"updates":[{"request_id":"q1","item":{"header":"Benchmark run","question":"Run the isolated load benchmark now?"}}]`
	for _, tc := range []struct {
		name string
		kind string
		fact string
		want string
	}{
		{
			name: "answer",
			kind: KindQuestionResult,
			fact: `{"operation":"answer",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","selected":["Run it now"],"outcome":"answered"}}`,
			want: "Benchmark run: Run the isolated load benchmark now? → Run it now",
		},
		{
			name: "revision",
			kind: KindQuestionResult,
			fact: `{"operation":"revise",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","selected":["Defer"],"outcome":"answered"}}`,
			want: "Benchmark run: Run the isolated load benchmark now? → Defer",
		},
		{
			name: "free text",
			kind: KindQuestionResult,
			fact: `{"operation":"answer",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","selected":["run it   twice\nthen stop"],"outcome":"answered"}}`,
			want: "Benchmark run: Run the isolated load benchmark now? → run it twice then stop",
		},
		{
			name: "header from result when the update is missing",
			kind: KindQuestionResult,
			fact: `{"operation":"answer","result":{"question_id":"q1","header":"Benchmark run","selected":["Run it now"],"outcome":"answered"}}`,
			want: "Benchmark run: Run it now",
		},
		{name: "defaulted", kind: KindQuestionResult, fact: `{"operation":"expire",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","selected":["Defer"],"outcome":"defaulted"}}`},
		{name: "no response", kind: KindQuestionResult, fact: `{"operation":"expire",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","outcome":"no_response"}}`},
		{name: "cancelled", kind: KindQuestionResult, fact: `{"operation":"answer",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","outcome":"cancelled"}}`},
		{name: "superseded", kind: KindQuestionResult, fact: `{"operation":"answer",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","outcome":"superseded"}}`},
		{name: "local state", kind: KindQuestionState, fact: `{"operation":"answer",` + updates + `,"result":{"question_id":"q1","header":"Benchmark run","selected":["Run it now"],"outcome":"answered"}}`},
		{name: "withdrawal", fact: `{"operation":"withdraw_requirement","source_id":"input-1",` + updates + `,"result":{"question_id":"q1","outcome":"cancelled"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := Message{Role: RoleUser, Kind: tc.kind, Content: "Question text", Question: json.RawMessage(tc.fact)}
			got, ok := AnsweredQuestionDecisionText(msg)
			if ok != (tc.want != "") || got != tc.want {
				t.Fatalf("decision = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

func TestFormatQuestionDecisionPreservesAnswersAndHeader(t *testing.T) {
	question := strings.Repeat("q", 200)
	answer := strings.Repeat("a", 400)
	line := FormatQuestionDecision("Scope", question, []string{answer})
	if n := utf8.RuneCountInString(line); n <= 240 {
		t.Fatalf("decision has %d runes, want the full long answer preserved: %q", n, line)
	}
	if strings.Contains(line, "\n") {
		t.Fatalf("decision must stay on one line: %q", line)
	}
	if !strings.Contains(line, answer) {
		t.Fatalf("decision truncated the answer: %q", line)
	}
	if !strings.HasPrefix(line, "Scope: "+strings.Repeat("q", 120)+"...") {
		t.Fatalf("question excerpt not bounded at 120 runes: %q", line)
	}
	if got := QuestionDecisionHeader(line); got != "Scope" {
		t.Fatalf("header = %q, want Scope", got)
	}
	if got := FormatQuestionDecision("Scope", "Pick one", []string{"Option A", " ", "Option B"}); got != "Scope: Pick one → Option A; Option B" {
		t.Fatalf("multi-select decision = %q", got)
	}
	if got := FormatQuestionDecision("Scope", "Pick one", nil); got != "" {
		t.Fatalf("a decision without an answer must be empty, got %q", got)
	}
	if got := FormatQuestionDecision(" ", "Pick one", []string{"A"}); got != "" {
		t.Fatalf("a decision without a header must be empty, got %q", got)
	}
}
