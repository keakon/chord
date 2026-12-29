package agent

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
)

func noticeRequestAgent(t *testing.T) *MainAgent {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	a.globalConfig = &config.Config{Context: config.ContextConfig{Compaction: config.CompactionConfig{Threshold: 0.9, Reminder: 0.6}}}
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.9)
	enableTestCompactContext(a)
	return a
}

func TestPressureNoticeRequiresTargetModelUsage(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	const source, target = "provider/source", "provider/target"
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 70000})
	a.setUsageObservationModelRef(source)
	budget := 50000 + a.effectiveCompactionReservedInput()
	messages := []message.Message{{Role: message.RoleUser, Content: "continue"}}
	if got := a.reconcileFallbackPressureNotices(messages, target, budget); len(got) != 1 {
		t.Fatalf("target without usage got unexpected request: %+v", got)
	}
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 46000})
	a.setUsageObservationModelRef(target)
	got := a.reconcileFallbackPressureNotices(messages, target, budget)
	if len(got) != 2 || got[1].NoticeLevel != contextNoticeWarning {
		t.Fatalf("target's own crossing should stage the upper notice: %+v", got)
	}
}

// Pressure notices use same-model provider usage only. A frozen estimate
// remains available to the gauge, but does not stand in for an observed
// reading or cross a notice threshold.
func TestPressureNoticeNeverFallsBackToByteEstimate(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.ctxMgr.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: "small request"}})
	budget := 100000 + a.effectiveCompactionReservedInput()
	valid := func() (bool, bool) {
		return a.pressureNoticeValidity("provider/model", budget, a.contextTokensForModel("provider/model"))
	}
	// No usage sample at all: even a huge request surface (the shape of a
	// pasted first message) reads as context size 0 and justifies no notice.
	if pressure, upper := valid(); pressure || upper {
		t.Fatal("without a usage sample the byte estimate must not justify a notice")
	}
	// A response that missed usage without any calibration sample keeps the
	// size unknown (frozen estimate 0): still no notice.
	a.ctxMgr.NoteMissingUsage()
	if pressure, upper := valid(); pressure || upper {
		t.Fatal("an unknown usage state must not justify a notice")
	}
	// The reading, not the request surface, decides: a crossing usage sample
	// fires on a tiny surface, and a below-line reading stays quiet on a huge
	// one.
	a.ctxMgr.UpdateFromUsageForModel("provider/model", message.TokenUsage{InputTokens: 99000})
	a.setUsageObservationModelRef("provider/model")
	if pressure, upper := valid(); !pressure || !upper {
		t.Fatal("a crossing usage reading must justify notices on a tiny surface")
	}
	a.ctxMgr.UpdateFromUsageForModel("provider/model", message.TokenUsage{InputTokens: 1000})
	if pressure, upper := valid(); pressure || upper {
		t.Fatal("a below-line usage reading must not justify notices on a huge surface")
	}
	a.ctxMgr.Append(message.Message{Role: message.RoleTool, Content: strings.Repeat("expanded context ", 2000)})
	if !a.ctxMgr.NoteMissingUsageForModel("provider/model") {
		t.Fatal("precondition: expected a frozen estimate after missing usage")
	}
	if a.ctxMgr.ContextUsageState() != ctxmgr.ContextUsageEstimated || a.ctxMgr.EffectiveContextTokens() == 0 {
		t.Fatal("missing usage should preserve an estimated gauge reading")
	}
	if pressure, upper := valid(); pressure || upper {
		t.Fatal("a frozen estimate must not justify a pressure notice")
	}
}

// Notice retention follows the usage reading, not the request surface: a
// changed prefix before a notice row no longer re-derives validity from a
// byte estimate, so a crossing reading keeps both rows wherever the edit
// lands. The durable history is never rewritten by in-flight filtering.
func TestPressureNoticeRetentionFollowsUsageReadingNotPrefixEdits(t *testing.T) {
	t.Parallel()
	for _, editIndex := range []int{0, 2, 4} {
		t.Run(string(rune('0'+editIndex)), func(t *testing.T) {
			a := noticeRequestAgent(t)
			messages := []message.Message{
				{Role: message.RoleUser, Content: "prefix"},
				{Role: message.RoleUser, Kind: message.KindContextNotice, NoticeLevel: contextNoticePressure, PressureCycleID: 1, Content: "lower"},
				{Role: message.RoleUser, Content: "middle"},
				{Role: message.RoleUser, Kind: message.KindContextNotice, NoticeLevel: contextNoticeWarning, PressureCycleID: 1, Content: "upper"},
				{Role: message.RoleUser, Content: "tail"},
			}
			a.ctxMgr.RestoreMessages(messages)
			a.installContextNoticePresence(messages)
			a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 99000})
			a.setUsageObservationModelRef("provider/model")
			budget := 100000 + a.effectiveCompactionReservedInput()
			a.reconcilePressureNoticesForModel(messages, messages, "provider/model", budget)
			a.rememberPressureNoticeRequest(messages, "provider/model")
			changed := append([]message.Message(nil), messages...)
			changed[editIndex].Content = "reduced"
			got := a.reconcilePressureNoticesForModel(changed, changed, "provider/model", budget)
			var lower, upper bool
			for _, msg := range got {
				if msg.Kind != message.KindContextNotice {
					continue
				}
				lower = lower || msg.NoticeLevel == contextNoticePressure
				upper = upper || msg.NoticeLevel == contextNoticeWarning
			}
			if !lower || !upper {
				t.Fatalf("edit at %d retained (%v,%v), want both from the crossing reading", editIndex, lower, upper)
			}
			if !containsContextNotice(a.ctxMgr.Snapshot()) {
				t.Fatal("in-flight filtering must not rewrite durable history")
			}
		})
	}
}

func TestFallbackFiltersPreviousModelNotices(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 70000})
	a.setUsageObservationModelRef("provider/source")
	a.overlayClaims.noticeModel = "provider/source"
	lower := message.Message{Role: message.RoleUser, Kind: message.KindContextNotice, NoticeLevel: contextNoticePressure, Content: "lower"}
	upper := message.Message{Role: message.RoleUser, Kind: message.KindContextNotice, NoticeLevel: contextNoticeWarning, Content: "upper"}
	a.ctxMgr.RestoreMessages([]message.Message{lower, upper})
	a.contextNoticesPersisted.Store(true)
	messages := []message.Message{lower, upper,
		{Role: message.RoleUser, Kind: message.KindTurnOverlay, NoticeLevel: contextNoticeWarning, Content: compactionThresholdNoticeText},
		{Role: message.RoleUser, Kind: message.KindTurnOverlay, NoticeLevel: contextNoticeStageBoundary, Content: stageBoundaryPressureReminder()},
		{Role: message.RoleUser, Kind: message.KindTurnOverlay, Content: "continue"},
	}
	got := a.reconcileFallbackPressureNotices(messages, "provider/target", 100000+a.effectiveCompactionReservedInput())
	if len(got) != 1 || got[0].Content != "continue" {
		t.Fatalf("filtered request=%+v", got)
	}
	if trailingTurnOverlayCount(messages)-trailingTurnOverlayCount(got) != 2 {
		t.Fatal("tail accounting must exclude only the removed pressure overlays")
	}
	if len(a.ctxMgr.Snapshot()) != 2 {
		t.Fatal("fallback must not rewrite compaction's durable source")
	}
}

func TestCancelledNoticePreparationKeepsDispatchBaseline(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.newTurn("")
	original := []message.Message{{Role: message.RoleUser, Content: "original"}, {Role: message.RoleUser, Kind: message.KindContextNotice, NoticeLevel: contextNoticePressure, Content: "notice"}}
	a.rememberPressureNoticeRequest(original, "provider/model")
	prepared := append([]message.Message(nil), original...)
	prepared[0].Content = "reduced"
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), prepared, requestSource{})
	a.reconcilePressureNoticesForModel(prepared, prepared, "provider/model", 100000)

	a.overlayClaims.mu.Lock()
	baseline := a.overlayClaims.noticePrefixSource
	a.overlayClaims.mu.Unlock()
	if len(baseline) != len(original) || baseline[0].Content != "original" {
		t.Fatalf("preparation changed the dispatch baseline: %+v", baseline)
	}
}

func TestRememberPressureNoticeRequestClonesDirectInput(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	messages := []message.Message{{
		Role:    message.RoleUser,
		Content: "original",
		Parts:   []message.ContentPart{{Type: message.ContentPartImage, Data: []byte{1, 2, 3}}},
		ToolCalls: []message.ToolCall{{
			ID:   "call-1",
			Args: json.RawMessage(`{"value":"original"}`),
		}},
	}}

	a.rememberPressureNoticeRequest(messages, "provider/model")
	messages[0].Content = "changed"
	messages[0].Parts[0].Data[0] = 9
	messages[0].ToolCalls[0].Args[10] = 'x'

	a.overlayClaims.mu.Lock()
	baseline := a.overlayClaims.noticePrefixSource
	a.overlayClaims.mu.Unlock()
	if len(baseline) != 1 || baseline[0].Content != "original" {
		t.Fatalf("baseline after input mutation = %+v, want one original message", baseline)
	}
	if got := baseline[0].Parts[0].Data; len(got) != 3 || got[0] != 1 {
		t.Fatalf("baseline part data after input mutation = %v, want [1 2 3]", got)
	}
	if got := string(baseline[0].ToolCalls[0].Args); got != `{"value":"original"}` {
		t.Fatalf("baseline tool arguments after input mutation = %s", got)
	}
}

func TestRememberPressureNoticeRequestReusesMatchingPreparedSurface(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.newTurn("")
	messages := []message.Message{
		{Role: message.RoleUser, Content: "prepared prefix"},
		{Role: message.RoleAssistant, Content: "prepared tail"},
	}

	a.updatePreparedLLMRequestSurface(a.currentTurnID(), messages, requestSource{})
	a.rememberPressureNoticeRequest(messages, "provider/model")

	a.loopReductionMu.Lock()
	preparedSurface := a.lastPreparedLLMRequestPrefix
	a.loopReductionMu.Unlock()
	a.overlayClaims.mu.Lock()
	baseline := a.overlayClaims.noticePrefixSource
	a.overlayClaims.mu.Unlock()
	if len(baseline) != len(messages) {
		t.Fatalf("baseline length = %d, want %d", len(baseline), len(messages))
	}
	if &baseline[0] != &preparedSurface[0] {
		t.Fatal("confirmed baseline did not reuse the matching prepared surface")
	}
	if baseline[0].Content != "prepared prefix" || baseline[1].Content != "prepared tail" {
		t.Fatalf("reused baseline = %+v, want the complete prepared request", baseline)
	}

	messages[0].Content = "caller mutation"
	messages[1].Content = "caller mutation"
	if baseline[0].Content != "prepared prefix" || baseline[1].Content != "prepared tail" {
		t.Fatalf("caller mutation reached reused baseline: %+v", baseline)
	}
}

func TestRememberPressureNoticeRequestSnapshotsWhenPreparedSurfaceWasReplaced(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.newTurn("")
	confirmed := []message.Message{{Role: message.RoleUser, Content: "confirmed request"}}
	replacement := []message.Message{{Role: message.RoleUser, Content: "replacement request"}}

	a.updatePreparedLLMRequestSurface(a.currentTurnID(), confirmed, requestSource{})
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), replacement, requestSource{})
	a.rememberPressureNoticeRequest(confirmed, "provider/model")

	a.loopReductionMu.Lock()
	preparedSurface := a.lastPreparedLLMRequestPrefix
	a.loopReductionMu.Unlock()
	a.overlayClaims.mu.Lock()
	baseline := a.overlayClaims.noticePrefixSource
	a.overlayClaims.mu.Unlock()
	if len(baseline) != 1 || baseline[0].Content != "confirmed request" {
		t.Fatalf("confirmed baseline = %+v, want the confirmed request", baseline)
	}
	if &baseline[0] == &preparedSurface[0] {
		t.Fatal("confirmed baseline aliased a different request's prepared surface")
	}
	confirmed[0].Content = "caller mutation"
	replacement[0].Content = "replacement mutation"
	if baseline[0].Content != "confirmed request" {
		t.Fatalf("input mutation reached confirmed baseline: %+v", baseline)
	}
}

func TestRememberPressureNoticeRequestConcurrentSurfaceReplacement(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.newTurn("")
	turnID := a.currentTurnID()
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := range 32 {
			messages := []message.Message{{Role: message.RoleUser, Content: "prepared"}}
			if i%2 == 0 {
				messages[0].Content = "alternate prepared"
			}
			a.updatePreparedLLMRequestSurface(turnID, messages, requestSource{})
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := range 32 {
			messages := []message.Message{{Role: message.RoleUser, Content: "dispatched"}}
			if i%2 == 0 {
				messages[0].Content = "alternate dispatched"
			}
			a.rememberPressureNoticeRequest(messages, "provider/model")
		}
	}()
	close(start)
	wg.Wait()

	expected := []message.Message{
		{Role: message.RoleUser, Content: "confirmed prefix"},
		{Role: message.RoleAssistant, Content: "confirmed tail"},
	}
	a.updatePreparedLLMRequestSurface(turnID, expected, requestSource{})
	a.rememberPressureNoticeRequest(expected, "provider/model")
	a.overlayClaims.mu.Lock()
	baseline := a.overlayClaims.noticePrefixSource
	a.overlayClaims.mu.Unlock()
	if len(baseline) != len(expected) || baseline[0].Content != expected[0].Content || baseline[1].Content != expected[1].Content {
		t.Fatalf("confirmed baseline after concurrent replacement = %+v, want %+v", baseline, expected)
	}
}

// Regression (2026-10-16, session 20261016170358037): a fresh session whose
// first request timed out reached the fallback boundary with zero observed
// usage. The boundary must not stage a pressure notice from the byte estimate
// of the pasted first message — with no usable reading the context size is 0
// and no line is crossed.
func TestFallbackWithoutUsageSampleStagesNoNotice(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.overlayClaims.noticeModel = "provider/source"
	messages := []message.Message{{Role: message.RoleUser, Content: strings.Repeat("pasted transcript line\n", 20000)}}
	got := a.reconcileFallbackPressureNotices(messages, "provider/target", 100000)
	if len(got) != len(messages) {
		t.Fatalf("fallback appended %d messages, want none", len(got)-len(messages))
	}
	if pending := a.takePendingContextNoticeText(contextNoticePressure); pending != "" {
		t.Fatal("no usage sample must not stage a pressure reminder")
	}
	if containsContextNotice(a.ctxMgr.Snapshot()) {
		t.Fatal("no usage sample must not write a durable notice row")
	}
	if a.overlayClaims.reminder.deliveryPending {
		t.Fatal("no usage sample must not mark a reminder delivery")
	}
}

func TestFallbackAddsOnlyMissingThresholdAndReusesDurableRows(t *testing.T) {
	t.Parallel()
	a := noticeRequestAgent(t)
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 99000})
	a.setUsageObservationModelRef("provider/target")
	messages := []message.Message{{Role: message.RoleUser, Content: "continue"}}
	// Both lines are crossed at once: the ladder appends only the higher
	// notice, whose row the dispatch persists.
	got := a.reconcileFallbackPressureNotices(messages, "provider/target", 100000)
	if len(got) != 2 || a.ctxMgr.MessageCount() != 1 {
		t.Fatalf("request=%d durable=%d, want only the upper threshold", len(got), a.ctxMgr.MessageCount())
	}
	// Returning to the model that produced the reading reuses its durable
	// warning without appending another card.
	got = a.reconcileFallbackPressureNotices(messages, "provider/target", 100000)
	if len(got) != 2 || a.ctxMgr.MessageCount() != 1 {
		t.Fatalf("reused request=%d durable=%d", len(got), a.ctxMgr.MessageCount())
	}
}
