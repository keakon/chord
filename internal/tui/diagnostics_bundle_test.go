package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
)

func TestCollectDiagnosticLogTailSelectsCurrentProcessFromSharedLog(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "project")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	logPath := filepath.Join(dir, "chord.log")
	content := strings.Join([]string{
		"[I 2026-05-02 01:52:57 common:1 pwd=/tmp/other pid=1 sid=other] other process",
		"[W 2026-05-02 01:52:57 stderr_redirect:1 pwd=/tmp/other pid=1 sid=other] stderr_text=\"other stderr line\"",
		fmt.Sprintf("[I 2026-05-02 01:52:58 common:1 pwd=%s pid=2 sid=session1] start", baseDir),
		"panic: something happened in current process",
		"stack frame line 1",
		"[I 2026-05-02 01:52:59 common:1 pwd=/tmp/other2 pid=3 sid=other-2] next process",
		"[W 2026-05-02 01:52:59 stderr_redirect:1 pwd=/tmp/other2 pid=3 sid=other-2] stderr_text=\"other stderr line 2\"",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(log): %v", err)
	}

	result := collectDiagnosticLogTail(context.Background(), dir, baseDir, 2)
	tail := result.tail
	if len(result.sources) != 1 || result.sources[0] != "chord.log" {
		t.Fatalf("log sources = %v, want chord.log", result.sources)
	}
	if !strings.Contains(tail, "pid=2") {
		t.Fatalf("tail should include current process line, got %q", tail)
	}
	if !strings.Contains(tail, "panic: something happened in current process") {
		t.Fatalf("tail should include current process stderr continuation, got %q", tail)
	}
	if strings.Contains(tail, "other stderr line") || strings.Contains(tail, "pid=1") || strings.Contains(tail, "pid=3") {
		t.Fatalf("tail should exclude other processes, got %q", tail)
	}
	if strings.Contains(tail, baseDir) {
		t.Fatalf("tail should sanitize base dir, got %q", tail)
	}
}

func TestCollectDiagnosticLogTailIncludesStartupLinesBeforeSession(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "project")
	logPath := filepath.Join(dir, "chord.log")
	content := strings.Join([]string{
		"[I 2026-05-02 01:52:57 common:1 pwd=/tmp/other pid=1] other startup",
		fmt.Sprintf("[I 2026-05-02 01:52:57 common:1 pwd=%s pid=2] current startup", baseDir),
		fmt.Sprintf("[I 2026-05-02 01:52:58 common:1 pwd=%s pid=2 sid=session1] session start", baseDir),
		"[I 2026-05-02 01:52:59 common:1 pwd=/tmp/other pid=1 sid=other] other session",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(log): %v", err)
	}

	tail := collectDiagnosticLogTail(context.Background(), dir, baseDir, 2).tail
	if !strings.Contains(tail, "current startup") || !strings.Contains(tail, "session start") {
		t.Fatalf("tail should include same pid startup and sid lines, got %q", tail)
	}
	if strings.Contains(tail, "other startup") || strings.Contains(tail, "other session") {
		t.Fatalf("tail should exclude other pid lines, got %q", tail)
	}
}

func TestCollectDiagnosticLogTailFallsBackToRotatedSharedLog(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "project")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	rotatedPath := filepath.Join(dir, "chord.log.1")
	if err := os.WriteFile(rotatedPath, fmt.Appendf(nil, "[I 2026-05-02 01:52:58 common:1 pwd=%s pid=2 sid=rot-session] rotated\n", baseDir), 0o644); err != nil {
		t.Fatalf("WriteFile(rotated): %v", err)
	}
	currentPath := filepath.Join(dir, "chord.log")
	if err := os.WriteFile(currentPath, []byte("[I 2026-05-02 01:52:59 common:1 pwd=/tmp/other pid=3 sid=other] current\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(current): %v", err)
	}
	now := time.Now()
	if err := os.Chtimes(currentPath, now, now); err != nil {
		t.Fatalf("Chtimes(current): %v", err)
	}
	if err := os.Chtimes(rotatedPath, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatalf("Chtimes(rotated): %v", err)
	}

	result := collectDiagnosticLogTail(context.Background(), dir, baseDir, 2)
	tail := result.tail
	if len(result.sources) != 1 || result.sources[0] != "chord.log.1" {
		t.Fatalf("log sources = %v, want chord.log.1", result.sources)
	}
	if !strings.Contains(tail, "pid=2") {
		t.Fatalf("tail = %q, want process line", tail)
	}
}

func TestCollectDiagnosticLogTailDoesNotPrefixMatchPid(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "project")
	logPath := filepath.Join(dir, "chord.log")
	content := strings.Join([]string{
		"[I 2026-05-02 01:52:57 common:1 pwd=/tmp/other pid=20] other pid prefix",
		"[I 2026-05-02 01:52:58 common:1 pwd=/tmp/other pid=20 sid=abc2] other sid prefix",
		fmt.Sprintf("[I 2026-05-02 01:52:59 common:1 pwd=%s pid=2 sid=abc] current session", baseDir),
		"current stderr continuation",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(log): %v", err)
	}

	tail := collectDiagnosticLogTail(context.Background(), dir, baseDir, 2).tail
	if !strings.Contains(tail, "current session") || !strings.Contains(tail, "current stderr continuation") {
		t.Fatalf("tail should include exact current pid lines, got %q", tail)
	}
	if strings.Contains(tail, "other pid prefix") || strings.Contains(tail, "pid=20") {
		t.Fatalf("tail should not include prefix-matched pid lines, got %q", tail)
	}
}

func TestIsRuntimeLogFile(t *testing.T) {
	cases := []struct {
		name string
		ok   bool
	}{
		{name: "", ok: false},
		{name: "chord.log", ok: true},
		{name: "chord.log.1", ok: true},
		{name: "chord.log.9", ok: true},
		{name: "chord.log.x", ok: false},
		{name: "chord-42.log", ok: false},
	}
	for _, tc := range cases {
		if got := isRuntimeLogFile(tc.name); got != tc.ok {
			t.Fatalf("isRuntimeLogFile(%q) = %t, want %t", tc.name, got, tc.ok)
		}
	}
}

func TestBuildDiagnosticsMetadataIncludesProcessInstanceID(t *testing.T) {
	m := NewModel(nil)
	m.SetInstanceID("111-222")
	meta := m.buildDiagnosticsMetadata(time.Unix(0, 0), "shortcut:ctrl+g", "/tmp/proj", "/tmp/proj/out.zip")
	if !strings.Contains(meta, "process_instance_id: 111-222") {
		t.Fatalf("metadata = %q, want process_instance_id", meta)
	}
	for _, want := range []string{
		"chord_version:",
		"chord_commit:",
		"chord_build_time:",
		"chord_vcs_time:",
		"chord_dirty:",
		"llm_body_cache_retained_bytes:",
		"go_version:",
		"goos:",
		"goarch:",
		"executable_path:",
		"executable_mtime:",
	} {
		if !strings.Contains(meta, want) {
			t.Fatalf("metadata missing %q\n%s", want, meta)
		}
	}
}

func TestWriteRetryDiagnosticsIncludesTargetEventsWithoutCredentialValues(t *testing.T) {
	var sb strings.Builder
	retryAt := time.Date(2026, time.December, 18, 12, 1, 2, 0, time.UTC)
	writeRetryDiagnostics(&sb, llm.RetryDiagnosticsSnapshot{Requests: []llm.RetryRequestDiagnostic{{
		RequestID:         17,
		ContextRequestSeq: 4,
		State:             "active",
		Round:             3,
		StartedAt:         retryAt.Add(-time.Minute),
		UpdatedAt:         retryAt,
		Targets: []llm.RetryTargetDiagnostic{{
			Index:              1,
			Provider:           "sample\napi_key=secret-value",
			Model:              "sample-model",
			Attempts:           2,
			Dispatched:         2,
			Skipped:            1,
			LastAction:         "skipped",
			LastReason:         "target_retry_wait",
			RetryAt:            retryAt,
			KeyStateObservedAt: retryAt,
			KeyState:           llm.KeyRetrySummary{Slots: 2, Available: 1, Healthy: 1, Cooling: 1, NextAvailableAt: retryAt},
		}},
		Events: []llm.RetryTargetEvent{{
			Round: 3, Target: 1, Action: "skipped", Reason: "target_retry_wait",
			At: retryAt, RetryAt: retryAt,
			KeyState: llm.KeyRetrySummary{Slots: 2, Available: 1, Healthy: 1, Cooling: 1, NextAvailableAt: retryAt},
		}},
		DroppedEvents: 2,
	}}}, t.TempDir())
	got := sb.String()
	for _, want := range []string{
		"llm_retry_requests: count=1",
		"llm_retry_request: id=17 context_seq=4 state=active round=3",
		`llm_retry_target: request_id=17 index=1 provider="sample api_key=<redacted>"`,
		"reason=target_retry_wait",
		"key_cooling=1",
		"llm_retry_events: request_id=17 retained=1 dropped=2",
		"llm_retry_event: request_id=17 round=3 target=1 action=skipped reason=target_retry_wait",
		"retry_at=2026-12-18T12:01:02Z",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("diagnostics missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "secret-value") {
		t.Fatalf("diagnostics leaked a credential-like value:\n%s", got)
	}
}

func TestWriteOrchestrationDiagnostics(t *testing.T) {
	var sb strings.Builder
	writeOrchestrationDiagnostics(&sb, agent.OrchestrationStats{
		EventQueue:                agent.EventQueueStats{OverflowCurrent: 2, OverflowPeak: 4, Coalesced: 3, Backpressure: 1},
		SemaphoreCapacity:         10,
		SemaphoreInUse:            4,
		BorrowedCapacity:          1,
		BorrowedInUse:             1,
		LLMRequestCapacity:        8,
		LLMRequestsActive:         3,
		LLMRequestsQueued:         2,
		WorkspaceLeasesActive:     2,
		WorkspaceLeasesQueued:     1,
		TasksTotal:                6,
		SubAgentQueueRejected:     2,
		StateTransitionsRejected:  3,
		StateTransitionRejections: map[string]uint64{"terminal": 1, "unknown": 1, "other": 1},
		RuntimeBypassGrants:       1,
		RuntimeBypassPeak:         1,
		RuntimeBypassRejected:     1,
	}, nil)
	got := sb.String()
	for _, want := range []string{
		"orchestration_event_queue: overflow=2 overflow_peak=4",
		"orchestration_runtimes: normal=4/10 borrowed=1/1 bypass_active=0 bypass_peak=1 bypass_grants=1 bypass_rejected=1",
		"orchestration_llm_requests: active=3 capacity=8 queued=2",
		"orchestration_tasks: total=6 rehydrates=0 parks=0 queue_rejected=2",
		"orchestration_state_transitions: rejected=3 terminal=1 unknown=1 other=1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("diagnostics missing %q:\n%s", want, got)
		}
	}
}

func TestCollectDiagnosticLLMTraceCurrentSession(t *testing.T) {
	root := t.TempDir()
	projectRoot := filepath.Join(root, "project")
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll(project): %v", err)
	}
	cfg := config.DefaultConfig()
	locator, err := config.ResolvePathLocator(cfg, config.PathOptions{
		StateDir:    filepath.Join(root, "state"),
		CacheDir:    filepath.Join(root, "cache"),
		SessionsDir: filepath.Join(root, "sessions"),
		LogsDir:     filepath.Join(root, "logs"),
	})
	if err != nil {
		t.Fatalf("ResolvePathLocator() error = %v", err)
	}
	projectLocator, err := locator.EnsureProject(projectRoot)
	if err != nil {
		t.Fatalf("EnsureProject() error = %v", err)
	}
	sessionID := "sess-1"
	tracePath := filepath.Join(projectLocator.ProjectSessionsDir, sessionID, "traces", llm.LLMTraceFileName())
	if err := os.MkdirAll(filepath.Dir(tracePath), 0o755); err != nil {
		t.Fatalf("MkdirAll(trace dir): %v", err)
	}
	content := strings.Join([]string{`{"seq":1}`, `{"seq":2}`}, "\n") + "\n"
	if err := os.WriteFile(tracePath, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(trace): %v", err)
	}
	name, tail := collectDiagnosticLLMTrace(projectLocator, sessionID)
	if name != llm.LLMTraceFileName() {
		t.Fatalf("name = %q, want %q", name, llm.LLMTraceFileName())
	}
	if !strings.Contains(tail, `{"seq":1}`) || !strings.Contains(tail, `{"seq":2}`) {
		t.Fatalf("tail = %q, want trace lines", tail)
	}
}

func TestReadTextTail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  string
		maxBytes int
		maxLines int
		want     string
	}{
		{name: "empty"},
		{name: "whole", content: "one\ntwo\n", want: "one\ntwo\n"},
		{name: "line limit", content: "one\ntwo\nthree\n", maxLines: 2, want: "two\nthree\n"},
		{name: "unterminated line", content: "one\ntwo\nthree", maxLines: 2, want: "two\nthree"},
		{name: "partial first line", content: "one\ntwo\nthree\n", maxBytes: 8, want: "three\n"},
		{name: "exact line boundary", content: "one\ntwo\nthree\n", maxBytes: 10, want: "two\nthree\n"},
		{name: "both limits", content: "one\ntwo\nthree\n", maxBytes: 10, maxLines: 1, want: "three\n"},
		{name: "long line", content: "abcdefgh", maxBytes: 4, want: "efgh"},
		{name: "trailing blank lines", content: "one\n\n\n", maxLines: 2, want: "\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "trace.jsonl")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, ok := readTextTail(path, tc.maxBytes, tc.maxLines)
			if got != tc.want || ok != (tc.content != "") {
				t.Fatalf("readTextTail = %q, %t; want %q, %t", got, ok, tc.want, tc.content != "")
			}
		})
	}
	if _, ok := readTextTail(filepath.Join(t.TempDir(), "missing"), 1024, 10); ok {
		t.Fatal("missing trace reported as readable")
	}
}
