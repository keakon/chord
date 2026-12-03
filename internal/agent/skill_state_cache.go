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
	staleAge  int
	states    []skill.InvocationState
}

func (c *skillInvocationStatesCache) snapshot(m *ctxmgr.Manager, view skillActivationView, liveBatch uint64, staleAge int) []skill.InvocationState {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Catalog entries are immutable: refreshes replace even a single changed
	// Meta. Rulesets can be rebuilt for each call; compare their ordered values.
	var previous ctxmgr.SkillHistoryVersion
	if c.view.TaskID == view.TaskID && c.view.CheckoutRoot == view.CheckoutRoot &&
		c.liveBatch == liveBatch && c.staleAge == staleAge &&
		slices.Equal(c.view.Catalog, view.Catalog) && slices.Equal(c.view.Ruleset, view.Ruleset) {
		previous = c.history
	}
	history, maxBatch, version := m.SkillHistorySnapshotSince(previous)
	if version != previous {
		batch := liveBatch
		if batch == 0 && staleAge > 0 {
			batch = maxBatch
		}
		c.states = skillInvocationStatesFromVisibleBodies(history, view, batch, staleAge)
		c.view, c.liveBatch, c.staleAge, c.history = view, liveBatch, staleAge, version
	}
	states := slices.Clone(c.states)
	for i := range states {
		states[i].Meta = states[i].Meta.Clone()
	}
	return states
}
