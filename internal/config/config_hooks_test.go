package config

import (
	"strings"
	"testing"
)

// TestLoadConfigAcceptsTaskLifecycleHookPoints pins strict-decode support for
// the delegation lifecycle trigger points: the keys decode into their ordered
// hook entry lists instead of being rejected as unknown fields.
func TestLoadConfigAcceptsTaskLifecycleHookPoints(t *testing.T) {
	cfg, logs := loadConfigFromPathAndCaptureLog(t, `hooks:
  on_task_start:
    - command: [echo, started]
      timeout: 5
  on_task_complete:
    - command: echo completed
`)
	if len(cfg.Hooks.OnTaskStart) != 1 {
		t.Fatalf("on_task_start entries = %#v, want 1", cfg.Hooks.OnTaskStart)
	}
	if len(cfg.Hooks.OnTaskComplete) != 1 {
		t.Fatalf("on_task_complete entries = %#v, want 1", cfg.Hooks.OnTaskComplete)
	}
	start := cfg.Hooks.OnTaskStart[0]
	if len(start.Command.Args) != 2 || start.Command.Args[0] != "echo" || start.Command.Args[1] != "started" || start.Timeout != 5 {
		t.Fatalf("on_task_start entry = %#v, want the argv command and timeout", start)
	}
	if cfg.Hooks.OnTaskComplete[0].Command.Shell != "echo completed" {
		t.Fatalf("on_task_complete entry = %#v, want the shell command", cfg.Hooks.OnTaskComplete[0])
	}
	if strings.Contains(logs, "on_task_start") || strings.Contains(logs, "on_task_complete") {
		t.Fatalf("logs = %q, want no hook-point warnings for the supported keys", logs)
	}
}

// TestLoadConfigRejectsUnknownHookPoint confirms the strict decoder still
// reports an unrecognized trigger point instead of silently accepting it.
func TestLoadConfigRejectsUnknownHookPoint(t *testing.T) {
	_, logs := loadConfigFromPathAndCaptureLog(t, "hooks:\n  on_task_started:\n    - command: echo typo\n")
	if !strings.Contains(logs, "on_task_started") || !strings.Contains(logs, "not found") {
		t.Fatalf("logs = %q, want an unknown-field report for on_task_started", logs)
	}
}
