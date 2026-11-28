package agent

import (
	"testing"

	"github.com/keakon/chord/internal/recovery"
)

func TestInitialWorkflowTitleNamesTheFirstWorkflow(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.setInitialWorkflowSessionTitle("code-review")

	meta, err := recovery.LoadSessionMeta(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	if meta == nil || meta.Title != "Workflow: code-review" {
		t.Fatalf("session title = %+v, want Workflow: code-review", meta)
	}
	if summary := a.GetSessionSummary(); summary == nil || summary.Title != "Workflow: code-review" {
		t.Fatalf("session summary title = %+v", summary)
	}

	a.setInitialWorkflowSessionTitle("another-workflow")
	meta, err = recovery.LoadSessionMeta(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "Workflow: code-review" {
		t.Fatalf("later workflow changed session title to %q", meta.Title)
	}
}

func TestInitialWorkflowTitlePreservesExistingTitleAndUserPrompt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary SessionSummary
		meta    recovery.SessionMeta
		want    string
	}{
		{
			name:    "custom title",
			summary: SessionSummary{Title: "Release planning"},
			meta:    recovery.SessionMeta{Title: "Release planning"},
			want:    "Release planning",
		},
		{
			name:    "first user message",
			summary: SessionSummary{OriginalFirstUserMessage: "Inspect the changes"},
			want:    "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.setSessionSummary(&tc.summary)
			if tc.meta.Title != "" {
				if err := recovery.UpdateSessionMeta(a.SessionDir(), func(meta *recovery.SessionMeta) {
					meta.Title = tc.meta.Title
				}); err != nil {
					t.Fatal(err)
				}
			}

			a.setInitialWorkflowSessionTitle("code-review")
			meta, err := recovery.LoadSessionMeta(a.SessionDir())
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if meta != nil {
				got = meta.Title
			}
			if got != tc.want {
				t.Fatalf("session title = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInitialWorkflowTitleSanitizesWorkflowName(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.setInitialWorkflowSessionTitle(" code-review\n\x1b ")

	meta, err := recovery.LoadSessionMeta(a.SessionDir())
	if err != nil {
		t.Fatal(err)
	}
	if meta == nil || meta.Title != "Workflow: code-review" {
		t.Fatalf("session title = %+v, want sanitized workflow title", meta)
	}
}
