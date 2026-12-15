package tui

import (
	"image"
	"strings"
	"testing"
	"time"

	uv "github.com/keakon/ultraviolet"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

// statusBarSamplingAgent counts reads of state the footer only needs once per
// frame. The status bar samples it through AgentForTUI, so a duplicate read
// inside one frame is observable here.
type statusBarSamplingAgent struct {
	sessionControlAgent
	memoryDegradedReads int
}

func (a *statusBarSamplingAgent) MemoryDegraded() bool {
	a.memoryDegradedReads++
	return a.memoryDegraded
}

func TestStatusBarSamplesAgentStateOncePerVisibleFrame(t *testing.T) {
	backend := &statusBarSamplingAgent{}
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })
	scr := uv.NewScreenBuffer(120, 24)
	layout := m.generateLayout(120, 24)

	backend.memoryDegradedReads = 0
	m.drawFooterLayers(scr, layout)
	if got := backend.memoryDegradedReads; got != 1 {
		t.Fatalf("a visible cache-miss frame sampled MemoryDegraded %d times, want 1", got)
	}

	m.drawFooterLayers(scr, layout)
	if got := backend.memoryDegradedReads; got != 2 {
		t.Fatalf("a visible cache-hit frame sampled MemoryDegraded %d times total, want 2 (one per frame)", got)
	}

	hidden := layout
	hidden.status = image.Rectangle{}
	hidden.statusSeparator = image.Rectangle{}
	m.drawFooterLayers(scr, hidden)
	if got := backend.memoryDegradedReads; got != 2 {
		t.Fatalf("a hidden footer sampled MemoryDegraded %d times total, want 2 (none while hidden)", got)
	}
}

// A cache hit still needs the sampled inputs to build its key, but it must not
// re-render the row: the clickable copy regions keep the columns the hit frame
// is still showing.
func TestStatusBarCacheHitKeepsClickableRegions(t *testing.T) {
	backend := &sessionControlAgent{sessionSummary: &agent.SessionSummary{ID: "1775115074902"}}
	m := NewModelWithSize(backend, 160, 24)
	t.Cleanup(func() { _ = m.Close() })
	m.workingDir = "/home/user/projects/checkout-name"
	m.updateRightPanelVisible()
	scr := uv.NewScreenBuffer(160, 24)
	layout := m.generateLayout(160, 24)

	m.drawFooterLayers(scr, layout)
	path, session := m.statusPath, m.statusSession
	if path.endX <= path.startX || session.endX <= session.startX {
		t.Fatalf("first frame produced no clickable regions: path=%+v session=%+v", path, session)
	}
	firstKey := m.cachedStatusKey
	if firstKey == "" || len(m.cachedStatusRender.lines) == 0 {
		t.Fatal("first frame did not cache the status row")
	}
	firstCells := &m.cachedStatusRender.lines[0]

	m.drawFooterLayers(scr, layout)
	if m.cachedStatusKey != firstKey {
		t.Fatalf("second frame was not a cache hit: key changed to %q", m.cachedStatusKey)
	}
	if &m.cachedStatusRender.lines[0] != firstCells {
		t.Fatal("cache hit rebuilt the status row")
	}
	if m.statusPath != path || m.statusSession != session {
		t.Fatalf("cache hit moved clickable regions: path %+v -> %+v, session %+v -> %+v", path, m.statusPath, session, m.statusSession)
	}
}

// The quit hint is part of the sampled frame: its pending window is measured
// against inputs.Now, and the exact window boundary drops it.
func TestRenderStatusBarQuitHintUsesSampledFrameTime(t *testing.T) {
	m := NewModelWithSize(nil, 140, 24)
	t.Cleanup(func() { _ = m.Close() })
	m.mode = ModeNormal
	m.workingDir = "/tmp"
	m.updateRightPanelVisible()
	base := time.Unix(1000, 0)

	m.quit = quitState{by: "q", at: base.Add(-pendingQuitWindow + time.Millisecond)}
	inputs := m.statusBarInputs(base)
	if inputs.PendingQuitFP == "" {
		t.Fatal("frame inside the quit window sampled no pending fingerprint")
	}
	if plain := terminaltext.StripANSI(m.renderStatusBarFromInputs(inputs)); !strings.Contains(plain, "Press q again to quit") {
		t.Fatalf("status bar = %q, want the quit hint sampled at the frame clock", plain)
	}

	m.quit = quitState{by: "ctrl+c", at: base.Add(-time.Second)}
	inputs = m.statusBarInputs(base)
	if plain := terminaltext.StripANSI(m.renderStatusBarFromInputs(inputs)); !strings.Contains(plain, "Press Ctrl+C again to quit") {
		t.Fatalf("status bar = %q, want the Ctrl+C hint chosen from the sampled fingerprint", plain)
	}

	m.quit.at = base.Add(-pendingQuitWindow)
	inputs = m.statusBarInputs(base)
	if inputs.PendingQuitFP != "" {
		t.Fatalf("frame at the exact window boundary kept pending fingerprint %q", inputs.PendingQuitFP)
	}
	if plain := terminaltext.StripANSI(m.renderStatusBarFromInputs(inputs)); strings.Contains(plain, "Press q again to quit") || strings.Contains(plain, "Press Ctrl+C again to quit") {
		t.Fatalf("status bar = %q, want no quit hint at the exact window boundary", plain)
	}
}

// The takeover lane carries elapsed seconds, so the key and the row must read
// the same sampled text rather than sampling the runtime separately.
func TestRenderStatusBarTakeoverUsesSampledText(t *testing.T) {
	m := NewModelWithSize(nil, 140, 24)
	t.Cleanup(func() { _ = m.Close() })
	m.mode = ModeNormal
	m.workingDir = "/tmp"
	m.updateRightPanelVisible()
	base := time.Unix(1000, 0)
	m.takeover.waiting = true
	m.takeover.startedAt = base.Add(-12 * time.Second)

	inputs := m.statusBarInputs(base)
	if !strings.Contains(inputs.TakeoverText, "12s") {
		t.Fatalf("sampled takeover text = %q, want 12s", inputs.TakeoverText)
	}
	if key := m.statusBarFingerprintFromInputs(inputs); !strings.Contains(key, "Waiting for session transfer · 12s") {
		t.Fatalf("fingerprint = %q, want the sampled takeover text", key)
	}

	// State moving after the sample must not leak into this frame's row or key.
	m.takeover.startedAt = base.Add(-30 * time.Second)
	if plain := terminaltext.StripANSI(m.renderStatusBarFromInputs(inputs)); !strings.Contains(plain, "Waiting for session transfer · 12s") {
		t.Fatalf("status bar = %q, want the already sampled takeover text", plain)
	}
	if key := m.statusBarFingerprintFromInputs(inputs); !strings.Contains(key, "Waiting for session transfer · 12s") {
		t.Fatalf("fingerprint changed after sampling: %q", key)
	}

	next := m.statusBarInputs(base.Add(time.Second))
	if !strings.Contains(next.TakeoverText, "31s") {
		t.Fatalf("next frame takeover text = %q, want 31s", next.TakeoverText)
	}
	if plain := terminaltext.StripANSI(m.renderStatusBarFromInputs(next)); !strings.Contains(plain, "Waiting for session transfer · 31s") {
		t.Fatalf("next status bar = %q, want the new sampled takeover text", plain)
	}
}

// The local shell lane truncates the sampled frame time to whole seconds
// instead of reading the wall clock during render. The full status row is
// rendered from fixed-time inputs so the clock reaches the lane end to end.
func TestRenderStatusBarLocalShellUsesSampledFrameTime(t *testing.T) {
	m := NewModelWithSize(nil, 200, 24)
	t.Cleanup(func() { _ = m.Close() })
	m.mode = ModeNormal
	m.workingDir = "/tmp"
	m.updateRightPanelVisible()
	startedAt := time.Unix(1000, 0)
	m.viewport.AppendBlock(&Block{ID: 1, Type: BlockUser, UserLocalShellCmd: "echo hi", UserLocalShellPending: true, StartedAt: startedAt})
	if !m.viewport.HasUserLocalShellPending() {
		t.Fatal("pending local shell was not visible")
	}

	for _, tc := range []struct {
		name string
		now  time.Time
		want string
	}{
		{name: "whole seconds", now: startedAt.Add(5 * time.Second), want: "Terminal 5s"},
		{name: "truncated inside the second", now: startedAt.Add(5999 * time.Millisecond), want: "Terminal 5s"},
		{name: "next second", now: startedAt.Add(6 * time.Second), want: "Terminal 6s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain := terminaltext.StripANSI(m.renderStatusBarFromInputs(m.statusBarInputs(tc.now)))
			if !strings.Contains(plain, tc.want) {
				t.Fatalf("status bar = %q, want %q", plain, tc.want)
			}
		})
	}
}
