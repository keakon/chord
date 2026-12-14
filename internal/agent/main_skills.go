package agent

import (
	"sort"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/skill"
)

func (a *MainAgent) SetSkills(skills []*skill.Meta) {
	a.skillsMu.Lock()
	a.loadedSkills = skill.SnapshotCatalog(skills)
	a.skillsMu.Unlock()
	a.MarkSkillsReady()
	// The catalog is part of the LLM surface: the Available Skills block lives
	// in the system prompt, and the skill tool lists the same entries. Marking
	// the surface dirty lets the next request compare and rebuild it, so a
	// refreshed catalog (a worktree switch, a session switch) is visible
	// instead of waiting for the next session-head reset.
	a.markRuntimeSurfaceDirty()

	if len(skills) > 0 {
		names := make([]string, len(skills))
		for i, s := range skills {
			names[i] = s.Name
		}
		log.Debugf("skills discovered count=%v names=%v", len(skills), names)
	}
	a.skillsMu.Lock()
	for name, meta := range a.invokedSkills {
		if meta == nil {
			delete(a.invokedSkills, name)
			continue
		}
		meta.Discovered = false
		for _, discovered := range a.loadedSkills {
			if discovered != nil && discovered.Name == name {
				meta.Location = discovered.Location
				meta.RootDir = discovered.RootDir
				meta.Description = discovered.Description
				meta.Discovered = true
				break
			}
		}
	}
	a.skillsMu.Unlock()
}

// callableSkillsSnapshot returns the complete model loading set for this agent,
// independently of startup listing and path activation state. The catalog is
// directory membership, so it always evaluates the configured ruleset: the YOLO
// transformation only lifts execution friction and never rewrites which skills
// exist.
func (a *MainAgent) callableSkillsSnapshot() []*skill.Meta {
	return modelCallableSkillsForRuleset(a.loadedSkillsSnapshot(), a.effectiveRuleset())
}

// userSkillsSnapshot returns what the user-facing surfaces may show: every
// discovered skill the role's ruleset allows, including manual-only skills the
// model never sees.
func (a *MainAgent) userSkillsSnapshot() []*skill.Meta {
	return userVisibleSkillsForRuleset(a.loadedSkillsSnapshot(), a.effectiveRuleset())
}

// skillInvocationStates returns per-skill visibility and load state for this
// agent. The catalog is the complete discovered set so the TUI selector can
// explain a skill the role's ruleset denies instead of silently omitting it.
func (a *MainAgent) skillInvocationStates() []skill.InvocationState {
	surface, surfaceVersion := a.preparedSkillSurfaceSnapshot()
	return a.skillInvocationCache.snapshot(a.ctxMgr, a.skillActivationView(), a.currentSessionEpoch(), surfaceVersion, surface)
}

func (a *MainAgent) currentSessionEpoch() uint64 {
	if a == nil {
		return 0
	}
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.sessionEpoch
}

// beginSkillBodyHistoryTransition records the history window that belongs to
// the session being replaced. A resume restores the target transcript before
// advancing the session identity, so the boundary must be opened while the old
// history is still current; advanceSessionIdentity preserves that baseline.
func (a *MainAgent) beginSkillBodyHistoryTransition() {
	if a == nil || a.ctxMgr == nil {
		return
	}
	// Read the current generation before taking cache.mu. snapshot no longer
	// holds cache.mu across ctxmgr, so this remains the only lock direction.
	a.skillInvocationCache.beginBodyHistoryTransition(a.historyGeneration())
}

// preparedSkillSurfaceSnapshot returns the latest actual prepared request
// surface together with the version that identifies it. Both are read under
// loopReductionMu so a concurrent request preparation cannot mix a surface
// with the epoch of the previous one. A history rewrite since preparation
// retires the surface: the messages it described are no longer the durable
// context the sidebar renders.
func (a *MainAgent) preparedSkillSurfaceSnapshot() (skillPreparedSurface, uint64) {
	if a == nil {
		return skillPreparedSurface{}, 0
	}
	a.loopReductionMu.Lock()
	defer a.loopReductionMu.Unlock()
	epoch := a.skillInvocationCache.preparedSurfaceEpoch
	generation := a.skillInvocationCache.preparedSurfaceGeneration
	surfaceSessionEpoch := a.skillInvocationCache.preparedSurfaceSessionEpoch
	surface := skillPreparedSurface{messages: a.lastPreparedLLMRequestPrefix}
	if !surface.present() || surfaceSessionEpoch != a.currentSessionEpoch() || a.historyGeneration() != generation {
		return skillPreparedSurface{}, epoch
	}
	return surface, epoch
}

func (a *MainAgent) CallableSkills() []*skill.Meta { return a.callableSkillsSnapshot() }

// FocusedSkills returns skills visible to the agent currently shown by the TUI.
// CallableSkills remains scoped to MainAgent so the runtime SkillProvider semantics
// do not change when the user switches sidebar focus.
func (a *MainAgent) FocusedSkills() []*skill.Meta {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		// Chord's skills do not apply to an external backend's own process.
		return nil
	}
	if target.sub != nil {
		return target.sub.userSkillsSnapshot()
	}
	if (target.parked || target.settled) && target.task != nil {
		return a.parkedTaskUserSkills(target.task)
	}
	return a.userSkillsSnapshot()
}

// FocusedSkillInvocationStates is the TUI's per-skill view of the focused
// agent: the sidebar reads visibility and load state from it, and the /skill
// selector lists the same entries.
func (a *MainAgent) FocusedSkillInvocationStates() []skill.InvocationState {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return nil
	}
	if target.sub != nil {
		return target.sub.skillInvocationStates()
	}
	if (target.parked || target.settled) && target.task != nil {
		return a.parkedTaskSkillInvocationStates(target.task)
	}
	return a.skillInvocationStates()
}

func (a *MainAgent) parkedTaskUserSkills(task *DurableTaskRecord) []*skill.Meta {
	catalog, ruleset := a.parkedTaskCatalogAndRuleset(task)
	if catalog == nil {
		return nil
	}
	return userVisibleSkillsForRuleset(catalog, ruleset)
}

func (a *MainAgent) parkedTaskCatalogAndRuleset(task *DurableTaskRecord) ([]*skill.Meta, permission.Ruleset) {
	if task == nil {
		return nil, nil
	}
	a.stateMu.RLock()
	cfg := a.agentConfigs[task.AgentDefName]
	a.stateMu.RUnlock()
	if cfg == nil {
		return nil, nil
	}
	return a.loadedSkillsSnapshot(), a.buildSubAgentRuleset(cfg)
}

// skillNameSet turns a name list into the set InvocationStates consumes.
func skillNameSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out[name] = struct{}{}
		}
	}
	return out
}

func modelCallableSkillsForRuleset(loaded []*skill.Meta, ruleset permission.Ruleset) []*skill.Meta {
	return skill.ModelCallableForRuleset(loaded, ruleset)
}

func userVisibleSkillsForRuleset(loaded []*skill.Meta, ruleset permission.Ruleset) []*skill.Meta {
	return skill.VisibleForRuleset(loaded, ruleset)
}

func (a *MainAgent) MarkSkillInvoked(meta *skill.Meta) {
	if meta == nil || strings.TrimSpace(meta.Name) == "" {
		return
	}
	a.skillsMu.Lock()
	if a.invokedSkills == nil {
		a.invokedSkills = make(map[string]*skill.Meta)
	}
	copyMeta := *meta
	copyMeta.Invoked = true
	copyMeta.Discovered = true
	a.invokedSkills[copyMeta.Name] = &copyMeta
	a.skillsMu.Unlock()
}

// resetInvokedSkillsFromMessages recomputes the invoked-skill state from the
// messages that are actually in context. A skill's instructions live only in
// its tool result, so a durable compaction that archives the head takes them
// out of the context entirely — the state must stop reporting those skills as
// invoked, exactly as it already does after a restart, where session restore
// rebuilds this map from the same messages. Without it the sidebar keeps
// asserting the model is following a workflow it can no longer see, and the
// same session reports different skills before and after a reload.
func (a *MainAgent) resetInvokedSkillsFromMessages(msgs []message.Message) {
	invoked := rebuildInvokedSkillsFromMessages(msgs, a.userSkillsSnapshot())
	a.skillsMu.Lock()
	a.invokedSkills = make(map[string]*skill.Meta, len(invoked))
	for _, meta := range invoked {
		if meta == nil {
			continue
		}
		a.invokedSkills[meta.Name] = meta
	}
	a.skillsMu.Unlock()
}

func (a *MainAgent) InvokedSkills() []*skill.Meta {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return nil
	}
	if target.sub != nil {
		return target.sub.InvokedSkills()
	}
	if (target.parked || target.settled) && target.task != nil {
		visible := make(map[string]*skill.Meta)
		for _, meta := range a.parkedTaskUserSkills(target.task) {
			if meta != nil {
				visible[meta.Name] = meta
			}
		}
		out := make([]*skill.Meta, 0, len(target.task.InvokedSkillNames))
		for _, name := range target.task.InvokedSkillNames {
			if meta, ok := visible[name]; ok {
				copyMeta := *meta
				copyMeta.Invoked = true
				out = append(out, &copyMeta)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out
	}
	return a.invokedSkillsSnapshot()
}

func (a *MainAgent) invokedSkillsSnapshot() []*skill.Meta {
	a.skillsMu.RLock()
	defer a.skillsMu.RUnlock()
	if len(a.invokedSkills) == 0 {
		return nil
	}
	out := make([]*skill.Meta, 0, len(a.invokedSkills))
	for _, meta := range a.invokedSkills {
		if meta == nil {
			continue
		}
		copyMeta := *meta
		copyMeta.Invoked = true
		out = append(out, &copyMeta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *MainAgent) LoadSkill(name string) (*skill.Skill, error) {
	return a.loadModelSkill(name, a.userSkillsSnapshot())
}

func (a *MainAgent) MarkSkillInvokedByName(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	for _, meta := range a.userSkillsSnapshot() {
		if meta.Name == name {
			a.MarkSkillInvoked(meta)
			return
		}
	}
	a.skillsMu.Lock()
	if a.invokedSkills == nil {
		a.invokedSkills = make(map[string]*skill.Meta)
	}
	if existing, ok := a.invokedSkills[name]; ok && existing != nil {
		existing.Invoked = true
		a.skillsMu.Unlock()
		return
	}
	a.invokedSkills[name] = &skill.Meta{Name: name, Invoked: true}
	a.skillsMu.Unlock()
}

func (a *MainAgent) loadedSkillsSnapshot() []*skill.Meta {
	a.skillsMu.RLock()
	defer a.skillsMu.RUnlock()
	if len(a.loadedSkills) == 0 {
		return nil
	}
	out := make([]*skill.Meta, len(a.loadedSkills))
	copy(out, a.loadedSkills)
	return out
}

func (a *MainAgent) HasCallableSkills() bool { return len(a.callableSkillsSnapshot()) > 0 }

// HasSkillBodyInContext reports whether the skill tool may answer a reload
// with the short "already loaded" envelope. Requesttrim keeps the latest
// successful body of each skill complete for the whole current turn; a
// prepared surface that actually carries a summarized copy still wins because
// it is the request the model saw. Without a surface carrying the call, the
// current-turn body is complete and will be sent in full.
func (a *MainAgent) HasSkillBodyInContext(digest string) bool {
	if a == nil || a.ctxMgr == nil {
		return false
	}
	surface, _ := a.preparedSkillSurfaceSnapshot()
	bodyHistoryAvailable := a.skillInvocationCache.bodyHistoryAllowed(a.historyGeneration())
	return skillBodyVisibleInMessages(a.ctxMgr.SkillHistorySnapshot(), digest, surface, bodyHistoryAvailable)
}

func (a *MainAgent) startupSkillsSnapshot() []*skill.Meta {
	return skill.StartupForRuleset(a.callableSkillsSnapshot(), nil)
}

func (a *MainAgent) UserSkills() []*skill.Meta { return a.userSkillsSnapshot() }
