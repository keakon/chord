package ctxmgr

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
)

// The observed baseline is a post-response snapshot: content appended after it
// must not raise the gauge or the trigger, because only provider usage may move
// the effective reading.
func TestObservedBaselineDoesNotGrowWithAppends(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000, 1000, 1000, 0, 0.8)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: strings.Repeat("a", 100)}})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 400})

	if got := m.ContextUsageState(); got != ContextUsageObserved {
		t.Fatalf("ContextUsageState() = %v, want observed", got)
	}
	if got := m.EffectiveContextTokens(); got != 400 {
		t.Fatalf("EffectiveContextTokens() = %d, want the observed 400", got)
	}
	if got := m.ObservedContextTokens(); got != 400 {
		t.Fatalf("ObservedContextTokens() = %d, want the observed 400", got)
	}
	if m.ShouldAutoCompact() {
		t.Fatal("400 tokens under an 800-token line must not trigger")
	}

	m.Append(message.Message{Role: message.RoleTool, Content: strings.Repeat("b", 2000)})

	if got := m.EffectiveContextTokens(); got != 400 {
		t.Fatalf("EffectiveContextTokens() after appends = %d, want the observed 400 unchanged", got)
	}
	if m.ShouldAutoCompact() {
		t.Fatal("local bytes appended after the sample must not trigger by themselves")
	}
}

func TestModelSwitchRetiresObservationAndCalibration(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000000, 1000000, 1000000, 0, 0.65)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: strings.Repeat("a", 100)}})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 900000})
	if !m.ShouldAutoCompact() {
		t.Fatal("precondition: 900000 tokens must cross the 0.65 line")
	}

	m.InvalidateSizeObservation()

	if got := m.ContextUsageState(); got != ContextUsageStale {
		t.Fatalf("ContextUsageState() = %v, want stale", got)
	}
	if got := m.EffectiveContextTokens(); got != 900000 {
		t.Fatalf("EffectiveContextTokens() = %d, want stale display 900000", got)
	}
	if got := m.ObservedContextTokens(); got != 0 {
		t.Fatalf("ObservedContextTokens() = %d, want 0 after model switch", got)
	}
	if decision := m.AutoCompactDecision(); decision.UsageState != ContextUsageUnknown || decision.EffectiveInputTokens != 0 || decision.ShouldCompact {
		t.Fatalf("stale switch reading influenced compaction: %+v", decision)
	}
	m.NoteMissingUsage()
	if m.EffectiveContextTokens() != 0 || m.LastTotalContextTokens() != 0 || m.LastInputTokens() != 0 || m.ContextUsageState() != ContextUsageUnknown {
		t.Fatal("missing usage on the new model reused the old model's sample")
	}
	decision := m.AutoCompactDecision()
	if got := decision.UsageState; got != ContextUsageUnknown {
		t.Fatalf("trigger UsageState = %v, want unknown for a stale reading", got)
	}
	if got := decision.EffectiveInputTokens; got != 0 {
		t.Fatalf("trigger EffectiveInputTokens = %d, want 0 for a stale reading", got)
	}
	if decision.ShouldCompact {
		t.Fatal("a stale reading must not arm compaction against the new window's line")
	}

	m.UpdateFromUsage(message.TokenUsage{InputTokens: 800000})
	if got := m.ContextUsageState(); got != ContextUsageObserved {
		t.Fatalf("ContextUsageState() after fresh usage = %v, want observed", got)
	}
	if got := m.EffectiveContextTokens(); got != 800000 {
		t.Fatalf("EffectiveContextTokens() after fresh usage = %d, want 800000", got)
	}
	if !m.ShouldAutoCompact() {
		t.Fatal("fresh usage of 800000 must cross the 0.65 line again")
	}
}

func TestModelSwitchRetiresFrozenEstimate(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000, 1000, 1000, 0, 0.8)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: strings.Repeat("a", 100)}})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 400})
	m.Append(message.Message{Role: message.RoleTool, Content: strings.Repeat("b", 150)})
	m.UpdateFromUsage(message.TokenUsage{})
	if got := m.EffectiveContextTokens(); got != 1000 {
		t.Fatalf("precondition: frozen estimate = %d, want 1000", got)
	}

	m.InvalidateSizeObservation()

	if got := m.ContextUsageState(); got != ContextUsageStale {
		t.Fatalf("ContextUsageState() = %v, want stale", got)
	}
	if got := m.EffectiveContextTokens(); got != 1000 {
		t.Fatalf("EffectiveContextTokens() = %d, want stale display 1000", got)
	}
	if decision := m.AutoCompactDecision(); decision.ShouldCompact || decision.EffectiveInputTokens != 0 {
		t.Fatalf("stale frozen estimate must not trigger, got %+v", decision)
	}
}

func TestModelSwitchKeepsPlanningCalibrationButNotFrozenCalibration(t *testing.T) {
	m := NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	msg := message.Message{Role: message.RoleUser, Content: strings.Repeat("a", 3000)}
	m.RestoreMessages([]message.Message{msg})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 600})
	if got := m.EstimateMessagesTokensCalibrated([]message.Message{msg}); got != 600 {
		t.Fatalf("planning estimate before switch = %d, want 600", got)
	}

	m.InvalidateSizeObservation()
	if got := m.EstimateMessagesTokensCalibrated([]message.Message{msg}); got != 600 {
		t.Fatalf("planning estimate after switch = %d, want retained cross-model estimate 600", got)
	}
	m.NoteMissingUsage()
	if got := m.EffectiveContextTokens(); got != 0 {
		t.Fatalf("missing usage after switch = %d, want unknown", got)
	}
	if got := m.ContextUsageState(); got != ContextUsageUnknown {
		t.Fatalf("usage state after missing usage = %v, want unknown", got)
	}
}

func TestRestoreMessagesClearsModelLocalCalibrationButKeepsPlanningCalibration(t *testing.T) {
	m := NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	msg := message.Message{Role: message.RoleUser, Content: strings.Repeat("a", 3000)}
	m.RestoreMessages([]message.Message{msg})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 600})

	m.RestoreMessages([]message.Message{msg})
	if got := m.EstimateMessagesTokensCalibrated([]message.Message{msg}); got != 600 {
		t.Fatalf("planning estimate after restore = %d, want 600", got)
	}
	m.NoteMissingUsage()
	if got := m.EffectiveContextTokens(); got != 0 {
		t.Fatalf("missing-usage estimate after restore = %d, want unknown", got)
	}
}

func TestMixedMissingUsageDoesNotUseCrossModelPlanningCalibration(t *testing.T) {
	m := NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	text := strings.Repeat("a", 3000)
	msg := message.Message{Role: message.RoleUser, Content: text}
	m.RestoreMessages([]message.Message{msg})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 600})
	m.InvalidateSizeObservation()

	mixed := message.Message{Role: message.RoleUser, Parts: []message.ContentPart{
		{Type: message.ContentPartText, Text: text},
		{Type: message.ContentPartImage, Data: make([]byte, 5000)},
	}}
	m.RestoreMessages([]message.Message{mixed})
	if got := m.CalibratedRatio(); got != 0.2 {
		t.Fatalf("planning ratio after model switch = %v, want retained cross-model ratio 0.2", got)
	}
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 1000})
	m.Append(message.Message{Role: message.RoleUser, Content: strings.Repeat("b", 3000)})
	m.NoteMissingUsage()

	if got := m.EffectiveContextTokens(); got != 2000 {
		t.Fatalf("mixed frozen estimate = %d, want 2000 using the uncalibrated growth fallback", got)
	}
}

func TestMixedMissingUsageKeepsSameModelCalibration(t *testing.T) {
	m := NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	text := strings.Repeat("a", 3000)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: text}})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 600})

	m.Append(message.Message{Role: message.RoleUser, Parts: []message.ContentPart{
		{Type: message.ContentPartImage, Data: make([]byte, 5000)},
	}})
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 1000})
	m.Append(message.Message{Role: message.RoleUser, Content: strings.Repeat("b", 3000)})
	m.NoteMissingUsage()

	want := 1000 + 600
	if got := m.EffectiveContextTokens(); got != want {
		t.Fatalf("mixed frozen estimate = %d, want %d using the same-model ratio", got, want)
	}
	if got := m.ContextUsageState(); got != ContextUsageEstimated {
		t.Fatalf("usage state after a calibrated response misses usage = %v, want estimated", got)
	}
	if got := m.ObservedContextTokens(); got != 0 {
		t.Fatalf("ObservedContextTokens() = %d, want 0 for an estimated reading", got)
	}
}

// A durable context rewrite drops the stale reading too: the messages it
// measured no longer exist, so the gauge falls back to unknown until the next
// response reports usage.
func TestClearLastTokenUsageDropsStaleReading(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000000, 1000000, 1000000, 0, 0.65)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: strings.Repeat("a", 100)}})
	m.RestoreContextReading(900000)

	m.ClearLastTokenUsage()

	if got := m.ContextUsageState(); got != ContextUsageUnknown {
		t.Fatalf("ContextUsageState() = %v, want unknown after the observation is dropped", got)
	}
	if got := m.EffectiveContextTokens(); got != 0 {
		t.Fatalf("EffectiveContextTokens() = %d, want 0 after the observation is dropped", got)
	}
}

func TestRestoreContextReadingIsDisplayOnly(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000, 1000, 1000, 0, 0.8)
	m.UpdateFromUsage(message.TokenUsage{InputTokens: 900})
	m.RestoreContextReading(950)
	if got := m.ContextUsageState(); got != ContextUsageRestored {
		t.Fatalf("state=%v", got)
	}
	if got := m.EffectiveContextTokens(); got != 950 {
		t.Fatalf("reading=%d", got)
	}
	if got := m.ObservedContextTokens(); got != 0 {
		t.Fatalf("ObservedContextTokens() = %d, want 0 for a restored reading", got)
	}
	if d := m.AutoCompactDecision(); d.ShouldCompact || d.EffectiveInputTokens != 0 {
		t.Fatalf("decision=%+v", d)
	}
	m.InvalidateSizeObservation()
	if got := m.ContextUsageState(); got != ContextUsageStale {
		t.Fatalf("state after model switch = %v, want stale", got)
	}
	m.RestoreContextReading(0)
	if m.ContextUsageState() != ContextUsageUnknown || m.EffectiveContextTokens() != 0 {
		t.Fatal("zero restore retained a sample")
	}
}

// Without a calibration sample a missing-usage response records unknown: there
// is nothing to estimate from, so the gauge displays 0 and the trigger stays
// off even though the durable context is far larger than the line.
func TestMissingUsageWithoutSamplesStaysUnknown(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000, 1000, 1000, 0, 0.8)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: strings.Repeat("a", 40000)}})
	m.UpdateFromUsage(message.TokenUsage{})

	decision := m.AutoCompactDecision()
	if got := decision.UsageState; got != ContextUsageUnknown {
		t.Fatalf("UsageState = %v, want unknown", got)
	}
	if got := decision.EffectiveInputTokens; got != 0 {
		t.Fatalf("EffectiveInputTokens = %d, want 0 for unknown usage", got)
	}
	if got := m.EffectiveContextTokens(); got != 0 {
		t.Fatalf("EffectiveContextTokens() = %d, want 0 for unknown usage", got)
	}
	if got := decision.EstimatedInputTokens; got != 0 {
		t.Fatalf("EstimatedInputTokens = %d, want 0 without a calibration sample", got)
	}
	if decision.ShouldCompact {
		t.Fatal("unknown usage must never trigger automatic compaction")
	}
}

func TestModelUsageCalibrationIsIsolatedAndEstimateDisplayOnly(t *testing.T) {
	m := NewManagerWithTokenBudgets(1000, 1000, 1000, 0, 0.8)
	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: strings.Repeat("a", 100)}})
	if !m.UpdateFromUsageForModel("provider/model-a", message.TokenUsage{InputTokens: 400}) {
		t.Fatal("model A usage was not recorded")
	}

	m.InvalidateSizeObservation()
	if m.NoteMissingUsageForModel("provider/model-b") {
		t.Fatal("model B must not estimate from model A usage")
	}
	if got := m.ContextUsageState(); got != ContextUsageStale {
		t.Fatalf("usage state after model B misses usage = %v, want stale", got)
	}
	if got := m.EffectiveContextTokens(); got != 400 {
		t.Fatalf("model A reading after model B misses usage = %d, want retained 400", got)
	}

	m.Append(message.Message{Role: message.RoleTool, Content: strings.Repeat("b", 100)})
	if !m.NoteMissingUsageForModel("provider/model-a") {
		t.Fatal("model A should estimate from its own previous usage")
	}
	if got := m.EffectiveContextTokens(); got != 800 {
		t.Fatalf("model A frozen estimate = %d, want 800", got)
	}
	if decision := m.AutoCompactDecision(); decision.ShouldCompact {
		t.Fatalf("frozen estimate must not trigger compaction: %+v", decision)
	}

	m.InvalidateSizeObservation()
	if !m.UpdateFromUsageForModel("provider/model-b", message.TokenUsage{InputTokens: 600}) {
		t.Fatal("model B usage was not recorded")
	}
	m.Append(message.Message{Role: message.RoleUser, Content: strings.Repeat("c", 200)})
	if !m.NoteMissingUsageForModel("provider/model-b") {
		t.Fatal("model B should estimate from its own previous usage")
	}
	if got := m.EffectiveContextTokens(); got != 1200 {
		t.Fatalf("model B frozen estimate = %d, want 1200", got)
	}
	if decision := m.AutoCompactDecision(); decision.ShouldCompact {
		t.Fatalf("model B estimate must not trigger compaction: %+v", decision)
	}
}
