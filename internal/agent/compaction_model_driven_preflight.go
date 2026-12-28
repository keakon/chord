package agent

import (
	"github.com/keakon/chord/internal/agent/requestshape"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
)

// modelDrivenPreflightStats carries projected reset cost and savings from the
// worker to the event loop so applied lifecycle events can record them.
type modelDrivenPreflightStats struct {
	CurrentTokens   int
	ProjectedTokens int
	SavedTokens     int
	SavedRatioPct   int
	// CurrentBytes / ProjectedBytes are the raw byte sizes of the reduced
	// request surface on each side, using the same accounting as the calibrated
	// token estimator's denominator. They let telemetry report the request
	// surface size independently of the token estimate.
	CurrentBytes       int
	ProjectedBytes     int
	CheckpointBytes    int
	AnchorBytes        int
	HistoryMapBytes    int
	ContinuationTokens int
	// CurrentSource records which current-side baseline produced the preflight
	// estimate: "last_prepared" (the most recent request surface this turn
	// actually sent to the provider, reused when the head is unchanged) or
	// "scratch" (a full reduction re-scan). Telemetry compares the estimate
	// against the provider's own input usage to gauge both baselines.
	CurrentSource string
	// RetainedRecords / RetainedTokens describe the live tool records re-attached
	// to the checkpoint (failed batches plus the active-work observation
	// window). They are counted on the projected side, so telemetry can tell a
	// reset that kept working state from one that archived everything.
	RetainedRecords int
	RetainedTokens  int
	// CacheRebuildCost is the one-time prompt-cache rewrite cost of the
	// projected prefix for prompt-cache-capable sessions (rewritten-prefix
	// tokens × write−read multiplier).
	CacheRebuildCost int
}

// ------------------------------------------------------------- preflight ---

// modelDrivenCurrentSurfaceBaseline returns the prepared current-side message
// surface for preflight plus a provenance label for telemetry.
// When the snapshot is still an append-only extension of the source messages
// of this turn's most recent sent request, that request's reduced prefix is
// reused (the provider already saw it, so the estimate is exact for the head)
// and the appended tail is added unreduced; otherwise the scratch reduction
// re-scans the whole snapshot as an approximation of the next real request.
func (a *MainAgent) modelDrivenCurrentSurfaceBaseline(bundle modelDrivenBarrierSnapshot, snapshot []message.Message) ([]message.Message, string) {
	if bundle.lastPreparedTurnID != 0 && len(bundle.lastPreparedSource) > 0 && len(bundle.lastPreparedPrefix) > 0 {
		if requestshape.ReusablePrefixLen(bundle.lastPreparedSource, snapshot) == len(bundle.lastPreparedSource) {
			out := cloneMessageSliceForRequestShape(bundle.lastPreparedPrefix)
			out = append(out, snapshot[len(bundle.lastPreparedSource):]...)
			return out, "last_prepared"
		}
	}
	return bundle.prepareReducedRequest(snapshot), "scratch"
}

// modelDrivenPreflight estimates the prepared request surface with and without
// the reset. The current side is the next real request's reduced
// message surface; the projected side is the complete checkpoint (wrapper,
// history map, anchors, evidence artifact, display marker and model-driven
// copy) plus the preserved live tail, plus a conservative fixed allowance for
// the request-local overlays a durable rewrite re-injects. Both sides carry
// the fixed system-prompt + tool-definition surface. Uncertain post-reset
// costs are overestimated so lifecycle telemetry reflects the full projected
// request.
func (a *MainAgent) modelDrivenPreflight(bundle modelDrivenBarrierSnapshot, headSplit int, snapshot []message.Message, builder *modelDrivenCheckpointBuilder) modelDrivenPreflightStats {
	currentSurface, currentSource := a.modelDrivenCurrentSurfaceBaseline(bundle, snapshot)
	// Queued user messages are merged after reduction on the real request
	// path, so they append to the prepared surface on both sides.
	currentSurface = append(currentSurface, bundle.queuedUserMessages...)
	checkpointContent, preflight := builder.render("")
	preflight.CurrentSource = currentSource
	retainedRecords := bundle.retainedCheckpointRecords(snapshot[:headSplit])
	preflight.RetainedRecords = len(retainedRecords)
	preflight.RetainedTokens = bundle.estimateTokens(retainedRecords)
	projected := []message.Message{{Role: message.RoleUser, Content: checkpointContent, IsCompactionSummary: true}}
	projected = append(projected, retainedRecords...)
	projected = append(projected, snapshot[headSplit:]...)
	projected = append(projected, bundle.queuedUserMessages...)

	currentTokens := bundle.estimateTokens(currentSurface) + bundle.fixedRequestTokens
	// The projected side pays the post-reset fixed surface: after apply, the
	// cache-friendly MCP mount is dropped for full top-level injection, so the
	// frozen/mounted subset used for the current side would understate it.
	projectedTokens := bundle.estimateTokens(projected) + bundle.postResetFixedRequestTokens + modelDrivenPostResetOverlayTokens
	saved := currentTokens - projectedTokens
	preflight.CurrentTokens = currentTokens
	preflight.ProjectedTokens = projectedTokens
	preflight.SavedTokens = saved
	preflight.CurrentBytes = ctxmgr.EstimateMessagesBytes(currentSurface) + bundle.fixedRequestTokens*3
	preflight.ProjectedBytes = ctxmgr.EstimateMessagesBytes(projected) + (bundle.postResetFixedRequestTokens+modelDrivenPostResetOverlayTokens)*3
	if currentTokens > 0 {
		preflight.SavedRatioPct = saved * 100 / currentTokens
	}
	// Prompt-cache rebuild cost: after apply the checkpoint prefix must be
	// cache-written once (write ≈ 1.25×) where a kept prefix would only have
	// been cache-read (≈ 0.1×). The rewritten prefix is the projected surface,
	// not the archived head.
	var cacheRebuildCost int
	if bundle.promptCacheCapable && headSplit > 0 {
		cacheRebuildCost = modelDrivenCacheRebuildCost(projectedTokens)
	}
	preflight.CacheRebuildCost = cacheRebuildCost
	return preflight
}

// modelDrivenCacheRebuildCost returns the one-time prompt-cache write−read
// delta for a reset whose post-apply prefix is projectedTokens long.
func modelDrivenCacheRebuildCost(projectedTokens int) int {
	if projectedTokens <= 0 {
		return 0
	}
	return projectedTokens * modelDrivenCacheRebuildDeltaNumer / modelDrivenCacheRebuildDeltaDenom
}
