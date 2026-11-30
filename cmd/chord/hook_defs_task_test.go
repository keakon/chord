package main

import (
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/hook"
)

// TestHookDefsFromConfigMapsTaskLifecyclePoints pins the config-to-engine
// mapping for the delegation lifecycle trigger points.
func TestHookDefsFromConfigMapsTaskLifecyclePoints(t *testing.T) {
	hc := config.HookConfig{
		OnTaskStart: []config.HookEntry{
			{Name: "announce-start", Command: config.HookCommand{Shell: "echo started"}},
		},
		OnTaskComplete: []config.HookEntry{
			{Name: "announce-complete", Command: config.HookCommand{Args: []string{"echo", "completed"}}},
		},
	}

	defs := hookDefsFromConfig(hc)
	if len(defs) != 2 {
		t.Fatalf("len(hookDefsFromConfig) = %d, want 2", len(defs))
	}
	if defs[0].Name != "announce-start" || defs[0].Point != hook.OnTaskStart || defs[0].Command.Shell != "echo started" {
		t.Fatalf("task start hook def = %#v", defs[0])
	}
	if defs[1].Name != "announce-complete" || defs[1].Point != hook.OnTaskComplete || len(defs[1].Command.Args) != 2 {
		t.Fatalf("task complete hook def = %#v", defs[1])
	}
}

// TestProjectHookEventsIncludeTaskLifecyclePoints pins the trust disclosure
// list: a project config that hooks the task lifecycle points must be
// disclosed like any other project hook surface.
func TestProjectHookEventsIncludeTaskLifecyclePoints(t *testing.T) {
	events := projectHookEvents()
	entriesFor := map[string]func(config.HookConfig) []config.HookEntry{}
	for _, evt := range events {
		entriesFor[evt.label] = evt.entries
	}
	for _, label := range []string{"on_task_start", "on_task_complete"} {
		entries, ok := entriesFor[label]
		if !ok {
			t.Fatalf("projectHookEvents() missing %q: %v", label, labels(events))
		}
		fixture := config.HookConfig{}
		hookEntries := []config.HookEntry{{Name: "disclosed", Command: config.HookCommand{Shell: "echo hi"}}}
		switch label {
		case "on_task_start":
			fixture.OnTaskStart = hookEntries
		case "on_task_complete":
			fixture.OnTaskComplete = hookEntries
		}
		if got := entries(fixture); len(got) != 1 || got[0].Name != "disclosed" {
			t.Fatalf("%q disclosure entries = %#v, want the configured entry", label, got)
		}
	}
}

func labels(events []projectHookEvent) []string {
	out := make([]string, 0, len(events))
	for _, evt := range events {
		out = append(out, evt.label)
	}
	return out
}
