package executiongate

// TryFreeze closes admission only when the active count fits the caller's
// already admitted operation. A rejected check leaves admission unchanged.
func (g *Gate) TryFreeze(maxActive int) (FreezeState, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	state := FreezeState{FrozenAt: g.frozenAt, Active: len(g.active)}
	if g.paused || state.Active > maxActive {
		return state, false
	}
	return g.freezeLocked(false), true
}
