package agent

import (
	"context"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type toolExecContextEventSender struct{}

func (toolExecContextEventSender) SendAgentEvent(eventType, sourceID string, payload any) {}

func TestBuildToolExecContextInjectsProgressReporter(t *testing.T) {
	var emitted []AgentEvent
	ctx := buildToolExecContext(
		context.Background(),
		message.ToolCall{ID: "call-1", Name: "delete"},
		"agent-1",
		"adhoc-1",
		1,
		"/tmp/session",
		"/tmp/sessions",
		"/tmp/project-worktree",
		map[string]struct{}{"read_artifact": {}},
		nil,
		toolExecContextEventSender{},
		tools.JobAccess{MainAgentID: "main-1"},
		func(evt AgentEvent) { emitted = append(emitted, evt) },
	)

	reporter := tools.ToolProgressReporterFromContext(ctx)
	if reporter == nil {
		t.Fatal("expected tool progress reporter in context")
	}
	reporter.ReportToolProgress(tools.ToolProgressSnapshot{Label: "paths", Current: 2, Total: 5})

	if len(emitted) != 1 {
		t.Fatalf("emitted events = %d, want 1", len(emitted))
	}
	progress, ok := emitted[0].(ToolProgressEvent)
	if !ok {
		t.Fatalf("event type = %T, want ToolProgressEvent", emitted[0])
	}
	if progress.CallID != "call-1" || progress.Name != "delete" || progress.AgentID != "agent-1" {
		t.Fatalf("unexpected progress identity: %+v", progress)
	}
	if got := tools.TaskIDFromContext(ctx); got != "adhoc-1" {
		t.Fatalf("TaskIDFromContext() = %q, want adhoc-1", got)
	}
	if got := tools.ToolBaseDirFromContext(ctx); got != "/tmp/project-worktree" {
		t.Fatalf("ToolBaseDirFromContext() = %q, want /tmp/project-worktree", got)
	}
	visibleTools := tools.VisibleToolNamesFromContext(ctx)
	if _, ok := visibleTools["read_artifact"]; !ok {
		t.Fatalf("VisibleToolNamesFromContext() = %v, want read_artifact", visibleTools)
	}
	visibleTools["not_visible"] = struct{}{}
	if _, ok := tools.VisibleToolNamesFromContext(ctx)["not_visible"]; ok {
		t.Fatal("VisibleToolNamesFromContext() result must be independent")
	}
	if progress.Progress.Label != "paths" || progress.Progress.Current != 2 || progress.Progress.Total != 5 {
		t.Fatalf("unexpected progress payload: %+v", progress.Progress)
	}
}

func TestToolProgressReporterFromContextReturnsNilWhenUnset(t *testing.T) {
	if reporter := tools.ToolProgressReporterFromContext(context.Background()); reporter != nil {
		t.Fatal("expected nil reporter when context is not instrumented")
	}
}

func TestToolRequestBindingClonesArtifactAliasMap(t *testing.T) {
	aliases := tools.ArtifactRefAliasMap{
		"art-1": {
			SessionIdentity: "project\x00session",
			Ref:             tools.ArtifactRef{ID: "report", RelPath: "artifacts/report.md"},
		},
	}
	turn := &Turn{}
	turn.setToolRequestBinding(toolRequestBinding{artifactRefAliases: aliases})
	delete(aliases, "art-1")
	snapshot, ok := turn.toolRequestBindingSnapshot()
	if !ok {
		t.Fatal("request binding snapshot missing")
	}
	if _, exists := snapshot.artifactRefAliases["art-1"]; !exists {
		t.Fatal("request binding did not clone the alias map on set")
	}
	delete(snapshot.artifactRefAliases, "art-1")
	second, ok := turn.toolRequestBindingSnapshot()
	if !ok {
		t.Fatal("second request binding snapshot missing")
	}
	if _, exists := second.artifactRefAliases["art-1"]; !exists {
		t.Fatal("request binding snapshot exposed its alias map")
	}
}
