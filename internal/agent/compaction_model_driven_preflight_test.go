package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestModelDrivenDraftAppliesLowGainRequestAndOmitsControlCall(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "short request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "cc-1", Name: tools.NameCompactContext}}},
		{Role: message.RoleTool, ToolCallID: "cc-1", ToolStatus: string(message.ToolStatusSuccess), Content: requestAcceptedToolResult},
	} {
		a.ctxMgr.Append(msg)
	}
	req := &modelDrivenCheckpointRequest{
		ToolCallID: "cc-1",
		Args:       tools.CompactContextArgs{ActiveObjective: "x", NextStep: "y"},
	}
	snapshot := a.ctxMgr.Snapshot()
	bundle := modelDrivenBarrierSnapshot{
		snapshot:                    snapshot,
		maxTokens:                   a.ctxMgr.GetMaxTokens(),
		sessionDir:                  a.sessionDir,
		prepareReducedRequest:       a.compactionReductionScratch().prepareMessagesForLLM,
		fixedRequestTokens:          1000,
		postResetFixedRequestTokens: 100_000,
		archiveMeta:                 a.captureCompactionArchiveMeta(),
	}
	preflight := a.modelDrivenPreflight(bundle, len(snapshot), snapshot, a.newModelDrivenCheckpointBuilder(t.Context(), bundle, snapshot, len(snapshot), req))
	if preflight.CurrentTokens <= 0 || preflight.ProjectedTokens <= 0 {
		t.Fatalf("tiny-context estimates must be recorded even when savings are low, got %+v", preflight)
	}
	draft, err := a.produceModelDrivenDraftAsync(t.Context(), bundle, 1, compactionTarget{}, len(snapshot), req)
	if err != nil {
		t.Fatalf("produceModelDrivenDraftAsync: %v", err)
	}
	if draft == nil || draft.Skip || draft.ModelDrivenPreflight == nil {
		t.Fatalf("low-gain checkpoint draft = %+v, want an applied draft with preflight stats", draft)
	}
	if draft.ModelDrivenPreflight.SavedTokens >= 0 {
		t.Fatalf("fixture must have negative projected savings, got %+v", draft.ModelDrivenPreflight)
	}
	for _, msg := range draft.NewMessages {
		if msg.Role == message.RoleTool && msg.ToolCallID == req.ToolCallID {
			t.Fatal("accepted compact_context result must not be reattached to the rewritten transcript")
		}
		for _, call := range msg.ToolCalls {
			if call.ID == req.ToolCallID {
				t.Fatal("accepted compact_context call must not be reattached to the rewritten transcript")
			}
		}
	}
}
func TestModelDrivenAppliedDraftCarriesPreflightStats(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "original user request"},
		{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 4000)},
		{Role: message.RoleUser, Content: "follow up"},
		{Role: message.RoleAssistant, Content: strings.Repeat("more analysis ", 4000)},
		{Role: message.RoleUser, Content: "another follow up"},
		{Role: message.RoleAssistant, Content: strings.Repeat("final analysis ", 4000)},
	}
	bundle := modelDrivenBarrierSnapshot{
		snapshot:                    snapshot,
		maxTokens:                   a.ctxMgr.GetMaxTokens(),
		sessionDir:                  a.sessionDir,
		prepareReducedRequest:       a.compactionReductionScratch().prepareMessagesForLLM,
		fixedRequestTokens:          1000,
		postResetFixedRequestTokens: 4000,
		archiveMeta:                 a.captureCompactionArchiveMeta(),
	}
	req := &modelDrivenCheckpointRequest{
		ToolCallID: "cc-1",
		Args:       tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"},
	}

	draft, err := a.produceModelDrivenDraftAsync(t.Context(), bundle, 1, compactionTarget{}, 4, req)
	if err != nil {
		t.Fatalf("produceModelDrivenDraftAsync: %v", err)
	}
	if draft.ModelDrivenPreflight == nil {
		t.Fatal("applied draft must carry model-driven preflight stats")
	}
	p := draft.ModelDrivenPreflight
	if p.SavedTokens == 0 || p.CurrentTokens == 0 || p.ProjectedTokens == 0 {
		t.Fatalf("applied draft preflight savings must be populated, got %+v", p)
	}
	if p.SavedRatioPct == 0 {
		// The projected side must stay smaller than the current side for the
		// draft to be produced at all; a zero ratio with non-zero savings on
		// a big context would mean the numbers were never computed.
		t.Fatalf("applied draft preflight saved ratio must be populated, got %+v", p)
	}
	if p.CurrentBytes == 0 || p.ProjectedBytes == 0 {
		t.Fatalf("applied draft preflight bytes must be populated, got %+v", p)
	}
	if p.CheckpointBytes == 0 || p.HistoryMapBytes == 0 || p.ContinuationTokens == 0 {
		t.Fatalf("applied draft content stats must be populated, applied=%+v", p)
	}
	if p.AnchorBytes < 0 {
		t.Fatalf("anchor bytes must not be negative, got %d", p.AnchorBytes)
	}
	if p.ProjectedTokens <= bundle.fixedRequestTokens {
		t.Fatalf("projected tokens %d must exceed the current fixed surface %d", p.ProjectedTokens, bundle.fixedRequestTokens)
	}
	projected := append([]message.Message{
		{Role: message.RoleUser, Content: draft.NewMessages[0].Content, IsCompactionSummary: true},
	}, snapshot[4:]...)
	recomputedProjected := estimateMessagesTokens(a.ctxMgr, projected) + bundle.postResetFixedRequestTokens + modelDrivenPostResetOverlayTokens
	// The preflight builds the checkpoint before history export and the
	// post-export draft re-builds it with the just-written archive in the
	// history map, so the projected surfaces differ by that map delta (~tens
	// of tokens). If the projected side silently used the current-side fixed
	// surface (fixedRequestTokens=1000) instead of the post-reset full
	// injection (postResetFixedRequestTokens=4000), the difference would be
	// ~3000 tokens and this assertion fails.
	if diff := p.ProjectedTokens - recomputedProjected; diff < -500 || diff > 500 {
		t.Fatalf("projected tokens %d diverge from the post-reset fixed surface accounting %d (diff=%d)", p.ProjectedTokens, recomputedProjected, diff)
	}
}

func TestModelDrivenPreflightReusesLastPreparedSurface(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "original user request"},
		{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 4000)},
	}
	// This turn actually sent the above request, so the remembered reduced
	// surface is the provider-truth baseline.
	a.rememberPreparedLLMRequest(a.currentTurnID(), snapshot, snapshot, nil, nil, countToolResults(snapshot), a.contextReductionPolicy(), requestSource{})
	snapshot = append(snapshot,
		message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)}},
		message.Message{Role: message.RoleTool, ToolCallID: "cc-1", Content: requestAcceptedToolResult},
	)
	req := &modelDrivenCheckpointRequest{
		ToolCallID: "cc-1",
		Args:       tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"},
	}
	bundle := a.captureModelDrivenBarrierSnapshot(snapshot)
	preflight := a.modelDrivenPreflight(bundle, len(snapshot), snapshot, a.newModelDrivenCheckpointBuilder(t.Context(), bundle, snapshot, len(snapshot), req))
	if preflight.CurrentSource != "last_prepared" {
		t.Fatalf("current source = %q, want last_prepared", preflight.CurrentSource)
	}
}

func TestModelDrivenPreflightFallsBackToScratchWhenHeadChanged(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "original user request"},
		{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 4000)},
	}
	a.rememberPreparedLLMRequest(a.currentTurnID(), snapshot, snapshot, nil, nil, countToolResults(snapshot), a.contextReductionPolicy(), requestSource{})
	// A mid-head change (the user edited the original request) invalidates the
	// remembered prefix: the preflight must fall back to the scratch
	// reduction instead of reusing a stale baseline.
	snapshot[0] = message.Message{Role: message.RoleUser, Content: "edited user request"}
	snapshot = append(snapshot,
		message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)}},
		message.Message{Role: message.RoleTool, ToolCallID: "cc-1", Content: requestAcceptedToolResult},
	)
	req := &modelDrivenCheckpointRequest{
		ToolCallID: "cc-1",
		Args:       tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"},
	}
	bundle := a.captureModelDrivenBarrierSnapshot(snapshot)
	preflight := a.modelDrivenPreflight(bundle, len(snapshot), snapshot, a.newModelDrivenCheckpointBuilder(t.Context(), bundle, snapshot, len(snapshot), req))
	if preflight.CurrentSource != "scratch" {
		t.Fatalf("current source = %q, want scratch for a changed head", preflight.CurrentSource)
	}
	// With no remembered request at all the same fallback applies.
	bundleNoPrep := modelDrivenBarrierSnapshot{
		snapshot:                    snapshot,
		maxTokens:                   a.ctxMgr.GetMaxTokens(),
		sessionDir:                  a.sessionDir,
		prepareReducedRequest:       a.compactionReductionScratch().prepareMessagesForLLM,
		fixedRequestTokens:          1000,
		postResetFixedRequestTokens: 4000,
		archiveMeta:                 a.captureCompactionArchiveMeta(),
	}
	preflight2 := a.modelDrivenPreflight(bundleNoPrep, len(snapshot), snapshot, a.newModelDrivenCheckpointBuilder(t.Context(), bundleNoPrep, snapshot, len(snapshot), req))
	if preflight2.CurrentSource != "scratch" {
		t.Fatalf("current source = %q, want scratch without a prepared surface", preflight2.CurrentSource)
	}
}

func TestModelDrivenCacheRebuildCostUsesOneTimeProjectedPrefix(t *testing.T) {
	// The rebuild charge is the one-time write-read delta of the NEW checkpoint
	// prefix — never the archived head, which is dropped rather than rewritten.
	if got := modelDrivenCacheRebuildCost(0); got != 0 {
		t.Fatalf("zero projected prefix cost = %d, want 0", got)
	}
	projected := 30000
	want := projected * modelDrivenCacheRebuildDeltaNumer / modelDrivenCacheRebuildDeltaDenom
	if got := modelDrivenCacheRebuildCost(projected); got != want {
		t.Fatalf("rebuild cost = %d, want %d", got, want)
	}
	if got := modelDrivenCacheRebuildCost(projected); got <= projected {
		t.Fatalf("one-time rebuild cost %d must include the write premium over the projected prefix %d", got, projected)
	}
}

func TestModelDrivenPreflightRecordsCacheRebuildCostWithoutSubtracting(t *testing.T) {
	t.Parallel()
	// The prompt-cache rebuild charge is telemetry recorded on preflight stats;
	// it does not decide whether an accepted reset applies.
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "original user request"},
		{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 4000)},
		{Role: message.RoleUser, Content: "follow up"},
		{Role: message.RoleAssistant, Content: strings.Repeat("more analysis ", 4000)},
		{Role: message.RoleUser, Content: "tail request"},
	}
	bundle := modelDrivenBarrierSnapshot{
		snapshot:              snapshot,
		maxTokens:             a.ctxMgr.GetMaxTokens(),
		sessionDir:            a.sessionDir,
		prepareReducedRequest: a.compactionReductionScratch().prepareMessagesForLLM,
		promptCacheCapable:    true,
	}
	req := &modelDrivenCheckpointRequest{
		ToolCallID: "cc-1",
		Args:       tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"},
	}
	preflight := a.modelDrivenPreflight(bundle, 4, snapshot, a.newModelDrivenCheckpointBuilder(t.Context(), bundle, snapshot, 4, req))
	if preflight.CacheRebuildCost <= 0 {
		t.Fatalf("cache-capable preflight must record the rebuild cost, got %d", preflight.CacheRebuildCost)
	}
	if preflight.CurrentTokens <= 0 || preflight.ProjectedTokens <= 0 {
		t.Fatalf("cache-capable preflight must record projected request sizes, got %+v", preflight)
	}
}

func TestModelDrivenApplyTagsCheckpointWithRequestBatch(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.ctxMgr.Append(message.Message{Role: "user", Content: "one"})
	a.ctxMgr.Append(message.Message{Role: "assistant", Content: "two"})
	a.ctxMgr.Append(message.Message{Role: "user", Content: "three"})
	// Reserve one request batch so currentRequestBatch returns a known value.
	a.requestBatches.reserve(a.sessionEpoch, 0)

	draft := &compactionDraft{
		NewMessages:    []message.Message{{Role: "user", Content: "[Context Summary]", IsCompactionSummary: true}},
		HeadSplit:      2,
		Index:          1,
		AbsHistoryPath: filepath.Join(a.sessionDir, "history-1.md"),
		SummaryMode:    compactionSummaryModeModelDriven,
		PlanID:         1,
		Target:         compactionTarget{sessionEpoch: a.sessionEpoch},
	}
	if err := a.applyCompactionDraft(draft); err != nil {
		t.Fatalf("applyCompactionDraft: %v", err)
	}
	// The checkpoint message itself carries the apply batch so a restart whose
	// transcript is a lone checkpoint restores the sequence continuously
	// instead of restarting at 0.
	checkpoint := a.ctxMgr.Snapshot()
	if len(checkpoint) == 0 || checkpoint[0].RequestBatch != 1 {
		var got uint64
		if len(checkpoint) > 0 {
			got = checkpoint[0].RequestBatch
		}
		t.Fatalf("checkpoint message RequestBatch = %d, want the apply batch 1", got)
	}
	// A durable apply advances the in-memory overlay window key: the reminder
	// claim keys on it, so the next window re-arms delivered and ccCalled.
	if a.compactionWindowGeneration != 1 {
		t.Fatalf("compactionWindowGeneration = %d, want 1 after the apply", a.compactionWindowGeneration)
	}
}

func TestUsageDrivenApplyClearsGrace(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.ctxMgr.Append(message.Message{Role: "user", Content: "one"})
	a.ctxMgr.Append(message.Message{Role: "assistant", Content: "two"})
	a.ctxMgr.Append(message.Message{Role: "user", Content: "three"})
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.compactionGraceStartBatch = 1
	a.compactionGraceExhausted = true
	a.pendingCompactionImminent = "stale"

	draft := &compactionDraft{
		NewMessages:    []message.Message{{Role: "user", Content: "[Context Summary]", IsCompactionSummary: true}},
		HeadSplit:      2,
		Index:          1,
		AbsHistoryPath: filepath.Join(a.sessionDir, "history-1.md"),
		PlanID:         1,
		Target:         compactionTarget{sessionEpoch: a.sessionEpoch},
	}
	if err := a.applyCompactionDraft(draft); err != nil {
		t.Fatalf("applyCompactionDraft: %v", err)
	}
	if a.compactionGraceStartBatch != 0 || a.compactionGraceExhausted || a.pendingCompactionImminent != "" {
		t.Fatalf("durable apply must clear the grace state, got start=%d exhausted=%v pending=%q", a.compactionGraceStartBatch, a.compactionGraceExhausted, a.pendingCompactionImminent)
	}
}

func TestEstimatePostResetFixedRequestTokensAtLeastCurrentFixed(t *testing.T) {
	t.Parallel()
	// The projected side of the low-gain gate must account for the post-reset
	// re-baselined tool surface: the mount reset re-baselines every currently
	// enabled manual MCP tool at top level, so the projected fixed surface can
	// never be smaller than the current one.
	a := newTestMainAgent(t, t.TempDir())
	current := a.estimateFixedRequestTokens()
	postReset := a.estimatePostResetFixedRequestTokens()
	if postReset < current {
		t.Fatalf("post-reset fixed tokens %d < current fixed tokens %d; full-injection surface cannot shrink", postReset, current)
	}
	if postReset <= 0 {
		t.Fatal("post-reset fixed surface must be positive")
	}
}
