package agent

import (
	"slices"
	"sync"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/skill"
)

type skillInvocationStatesCache struct {
	// snapshotMu serializes whole snapshots without guarding any state shared
	// with advanceSessionIdentity. ctxmgr is never called while mu is held.
	snapshotMu sync.Mutex
	mu         sync.Mutex
	history    ctxmgr.SkillHistoryVersion
	view       skillActivationView
	// sessionEpoch is published only by noteSessionAdvanced under stateMu.
	// snapshot compares against it to detect a session change outside mu, but
	// never writes it.
	sessionEpoch uint64
	// bodyHistory marks the durable history window whose skill bodies belong
	// to this session. A session identity change retires the window that the
	// previous session rendered without rewriting ctxmgr: the old history stays
	// in place until the switch installs the target transcript, and recomputing
	// from it must not resurrect the previous session's BodyPresent state.
	bodyHistory          skillBodyHistoryBoundary
	bodyHistoryAvailable bool
	// surfaceEpoch / surfacePresent identify the prepared surface the cached
	// states were computed from, so a new or cleared request surface never
	// reuses a prediction that described the previous one.
	surfaceEpoch   uint64
	surfacePresent bool
	states         []skill.InvocationState
	// preparedSurfaceEpoch is bumped by the MainAgent request-preparation path
	// whenever the stored prepared surface changes, and
	// preparedSurfaceGeneration records the durable history generation it was
	// prepared from in preparedSurfaceSessionEpoch's session. All three are
	// guarded by loopReductionMu; SubAgent caches never update them. Keeping
	// them out of mu lets the accessor inspect ctxmgr without taking mu.
	preparedSurfaceEpoch        uint64
	preparedSurfaceGeneration   uint64
	preparedSurfaceSessionEpoch uint64
}

// skillBodyHistoryBoundary keeps the generations whose bodies still belong to
// the visible session. A begin opens the window at the current generation + 1,
// so the history being replaced stays hidden until the target restore bumps
// the generation into that window. An advance without a begin records the
// current generation + 1 instead, retiring a window whose replacement restore
// already happened; a begin pending across the advance keeps its lower bound so
// the restored target is not retired again.
type skillBodyHistoryBoundary struct {
	lowerGeneration uint64
	// beginPending distinguishes a restore boundary that opened before the
	// session advance (resume) from an ordinary advance. The first advance
	// consumes it instead of replacing the recorded lower bound.
	beginPending bool
}

func (b *skillBodyHistoryBoundary) begin(generation uint64) {
	if b == nil {
		return
	}
	b.lowerGeneration = generation + 1
	b.beginPending = true
}

func (b *skillBodyHistoryBoundary) sessionAdvanced(generation uint64) {
	if b == nil {
		return
	}
	if !b.beginPending {
		b.lowerGeneration = generation + 1
	}
	b.beginPending = false
}

func (b *skillBodyHistoryBoundary) allow(generation uint64) bool {
	return b == nil || generation >= b.lowerGeneration
}

func (c *skillInvocationStatesCache) noteSessionAdvanced(epoch, generation uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionEpoch = epoch
	c.bodyHistory.sessionAdvanced(generation)
}

func (c *skillInvocationStatesCache) beginBodyHistoryTransition(generation uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodyHistory.begin(generation)
}

func (c *skillInvocationStatesCache) bodyHistoryAllowed(generation uint64) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodyHistory.allow(generation)
}

func (c *skillInvocationStatesCache) notePreparedSurfaceChangedLocked(generation, sessionEpoch uint64) {
	if c == nil {
		return
	}
	c.preparedSurfaceEpoch++
	c.preparedSurfaceGeneration = generation
	c.preparedSurfaceSessionEpoch = sessionEpoch
}

func (c *skillInvocationStatesCache) snapshot(m *ctxmgr.Manager, view skillActivationView, sessionEpoch, surfaceVersion uint64, surface skillPreparedSurface) []skill.InvocationState {
	c.snapshotMu.Lock()
	defer c.snapshotMu.Unlock()

	// Read the cache identity and release mu before touching ctxmgr. Boundary
	// writers take mu without holding ctxmgr; prepared-surface fields live
	// under loopReductionMu instead, so mu never wraps a history snapshot.
	c.mu.Lock()
	sessionChanged := c.sessionEpoch != sessionEpoch
	surfacePresent := surface.present()
	// Catalog entries are immutable: refreshes replace even a single changed
	// Meta. Rulesets can be rebuilt for each call; compare their ordered values.
	sameRequest := !sessionChanged && c.view.TaskID == view.TaskID && c.view.CheckoutRoot == view.CheckoutRoot &&
		c.surfaceEpoch == surfaceVersion && c.surfacePresent == surfacePresent &&
		slices.Equal(c.view.Catalog, view.Catalog) && slices.Equal(c.view.Ruleset, view.Ruleset)
	previous := ctxmgr.SkillHistoryVersion{}
	if sameRequest {
		previous = c.history
	}
	c.mu.Unlock()

	history, version := m.SkillHistorySnapshotSince(previous)

	c.mu.Lock()
	if c.sessionEpoch != sessionEpoch {
		// A session advanced while the history snapshot was outside mu. Recompute
		// from the full history so this snapshot cannot publish old-session data.
		sameRequest = false
	}
	bodyHistoryAvailable := c.bodyHistory.allow(version.Generation())
	if history == nil && (!sameRequest || version != previous || c.bodyHistoryAvailable != bodyHistoryAvailable) {
		// The boundary change does not rewrite ctxmgr, so the version above
		// still equals the previous one. Re-request the full projection; the
		// skipped snapshot is not evidence that the history is empty.
		c.mu.Unlock()
		history, version = m.SkillHistorySnapshotSince(ctxmgr.SkillHistoryVersion{})
		c.mu.Lock()
		bodyHistoryAvailable = c.bodyHistory.allow(version.Generation())
	}
	if !sameRequest || version != previous || c.bodyHistoryAvailable != bodyHistoryAvailable {
		c.states = skillInvocationStatesFromVisibleBodies(history, view, surface, bodyHistoryAvailable)
		c.view = view
		c.surfaceEpoch, c.surfacePresent = surfaceVersion, surfacePresent
		c.history = version
		c.bodyHistoryAvailable = bodyHistoryAvailable
	}
	states := slices.Clone(c.states)
	for i := range states {
		states[i].Meta = states[i].Meta.Clone()
	}
	c.mu.Unlock()
	return states
}
