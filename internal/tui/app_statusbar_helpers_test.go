package tui

import (
	"time"

	"github.com/keakon/chord/internal/agent"
)

// renderStatusBar samples the wall clock and renders the footer from that
// frame's inputs, matching the draw path the rendering tests exercise.
func (m *Model) renderStatusBar() string {
	return m.renderStatusBarFromInputs(m.statusBarInputs(time.Now()))
}

// statusBarFingerprint returns the draw cache key for one sampled frame.
func (m *Model) statusBarFingerprint(now time.Time) string {
	return m.statusBarFingerprintFromInputs(m.statusBarInputs(now))
}

// takeoverStatusText and renderStatusBarLocalShell sample the wall clock for
// tests that exercise those renderers directly instead of through a frame.
func (m *Model) takeoverStatusText() string {
	return m.takeoverStatusTextAt(time.Now())
}

func (m *Model) renderStatusBarLocalShell(maxWidth int) string {
	return m.renderStatusBarLocalShellAt(time.Now(), maxWidth)
}

// statusBarDynamicCacheKeyAt composes the focused-agent state the status bar
// renderer feeds into the dynamic cache key, so tests can assert key transitions
// without rebuilding that state.
func (m *Model) statusBarDynamicCacheKeyAt(now time.Time) string {
	focused := m.focusedAgentIDOrMain()
	latestStatusStart := m.focusedAgentCanShowIdleSince()
	return m.statusBarDynamicCacheKeyFromState(
		now,
		m.viewport != nil && m.viewport.HasUserLocalShellPending(),
		m.renderRequestProgressSummary(focused),
		m.activityForAgent(focused).Type == agent.ActivityCompacting,
		m.isFocusedAgentBusy(),
		latestStatusStart,
	)
}
