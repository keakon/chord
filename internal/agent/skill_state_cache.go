package agent

import (
	"slices"
	"sync"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/skill"
)

type skillInvocationStatesCache struct {
	mu        sync.Mutex
	history   ctxmgr.SkillHistoryVersion
	view      skillActivationView
	liveBatch uint64
	gates     skillReductionGates
	// surfaceEpoch / surfacePresent identify the prepared surface the cached
	// states were computed from, so a new or cleared request surface never
	// reuses a prediction that described the previous one.
	surfaceEpoch   uint64
	surfacePresent bool
	states         []skill.InvocationState
	// preparedSurfaceEpoch is bumped by the MainAgent request-preparation path
	// whenever the stored prepared surface changes, and preparedSurfaceGeneration
	// records the durable history generation it was prepared from. Both are
	// guarded by that agent's loopReductionMu (the accessor reads them while
	// holding the same lock); SubAgent caches never update them.
	preparedSurfaceEpoch      uint64
	preparedSurfaceGeneration uint64
}

func (c *skillInvocationStatesCache) notePreparedSurfaceChangedLocked(generation uint64) {
	if c == nil {
		return
	}
	c.preparedSurfaceEpoch++
	c.preparedSurfaceGeneration = generation
}

func (c *skillInvocationStatesCache) snapshot(m *ctxmgr.Manager, view skillActivationView, liveBatch uint64, gates skillReductionGates, surfaceVersion uint64, surface skillPreparedSurface) []skill.InvocationState {
	c.mu.Lock()
	defer c.mu.Unlock()

	surfacePresent := surface.present()
	// Catalog entries are immutable: refreshes replace even a single changed
	// Meta. Rulesets can be rebuilt for each call; compare their ordered values.
	sameRequest := c.view.TaskID == view.TaskID && c.view.CheckoutRoot == view.CheckoutRoot &&
		c.liveBatch == liveBatch && c.gates == gates &&
		c.surfaceEpoch == surfaceVersion && c.surfacePresent == surfacePresent &&
		slices.Equal(c.view.Catalog, view.Catalog) && slices.Equal(c.view.Ruleset, view.Ruleset)
	previous := ctxmgr.SkillHistoryVersion{}
	if sameRequest {
		previous = c.history
	}
	history, maxBatch, version := m.SkillHistorySnapshotSince(previous)
	if !sameRequest || version != previous {
		batch := liveBatch
		if batch == 0 && gates.staleAgeTurns > 0 {
			batch = maxBatch
		}
		c.states = skillInvocationStatesFromVisibleBodies(history, view, batch, gates, surface)
		c.view, c.liveBatch, c.gates = view, liveBatch, gates
		c.surfaceEpoch, c.surfacePresent = surfaceVersion, surfacePresent
		c.history = version
	}
	states := slices.Clone(c.states)
	for i := range states {
		states[i].Meta = states[i].Meta.Clone()
	}
	return states
}
