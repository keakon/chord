package agent

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
)

type RuntimeModelPoolPolicy struct {
	mu sync.RWMutex

	currentModelPool string
	overrides        map[string]string

	lastPicked map[string]map[string]string
}

type modelPoolSelectionSnapshot struct {
	currentPool string
	overrides   map[string]string
}

func NewRuntimeModelPoolPolicy() *RuntimeModelPoolPolicy {
	return &RuntimeModelPoolPolicy{
		overrides:  make(map[string]string),
		lastPicked: make(map[string]map[string]string),
	}
}

func (p *RuntimeModelPoolPolicy) ReplaceSelections(currentModelPool string, overrides map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.currentModelPool = currentModelPool
	p.overrides = make(map[string]string, len(overrides))
	for agentName, pool := range overrides {
		agentName = strings.TrimSpace(agentName)
		if agentName == "" {
			continue
		}
		p.overrides[agentName] = strings.TrimSpace(pool)
	}
}

func (p *RuntimeModelPoolPolicy) ReplaceSelectionsForSessionRestore(currentModelPool string, overrides map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.currentModelPool = currentModelPool
	p.overrides = make(map[string]string, len(overrides))
	for agentName, pool := range overrides {
		agentName = strings.TrimSpace(agentName)
		if agentName == "" {
			continue
		}
		p.overrides[agentName] = strings.TrimSpace(pool)
	}
	p.lastPicked = make(map[string]map[string]string)
}

func (p *RuntimeModelPoolPolicy) SetCurrentModelPool(pool string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.currentModelPool = pool
}

func (p *RuntimeModelPoolPolicy) CurrentModelPool() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.currentModelPool
}

func (p *RuntimeModelPoolPolicy) SetAgentOverride(agentName, pool string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.overrides == nil {
		p.overrides = make(map[string]string)
	}
	p.overrides[agentName] = pool
}

func (p *RuntimeModelPoolPolicy) ClearAgentOverride(agentName string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.overrides, agentName)
}

func (p *RuntimeModelPoolPolicy) AgentOverride(agentName string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.overrides[agentName]
	return pool, ok
}

func (p *RuntimeModelPoolPolicy) EffectivePool(agentName string, cfg *config.AgentConfig) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.effectivePoolLocked(agentName, cfg)
}

func (p *RuntimeModelPoolPolicy) effectivePoolLocked(agentName string, cfg *config.AgentConfig) string {
	if override, ok := p.overrides[agentName]; ok {
		if cfg != nil && cfg.HasPool(override) {
			return override
		}
	}

	// Current model pool is only applied to non-subagent roles.
	if cfg != nil && !cfg.IsSubAgent() && cfg.HasPool(p.currentModelPool) {
		return p.currentModelPool
	}

	if cfg != nil && len(cfg.Models) > 0 {
		firstPool := cfg.PoolNames()[0]
		if len(firstPool) > 0 {
			return firstPool
		}
	}

	return ""
}

func (p *RuntimeModelPoolPolicy) EffectiveModels(agentName string, cfg *config.AgentConfig) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.effectiveModelsLocked(agentName, cfg)
}

func (p *RuntimeModelPoolPolicy) effectiveModelsLocked(agentName string, cfg *config.AgentConfig) []string {
	if cfg == nil || len(cfg.Models) == 0 {
		return nil
	}

	pool := p.effectivePoolLocked(agentName, cfg)
	if pool != "" {
		return cfg.PoolModels(pool)
	}

	return nil
}

func (p *RuntimeModelPoolPolicy) SetLastPicked(roleName, poolName, modelRef string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastPicked == nil {
		p.lastPicked = make(map[string]map[string]string)
	}
	if p.lastPicked[roleName] == nil {
		p.lastPicked[roleName] = make(map[string]string)
	}
	p.lastPicked[roleName][poolName] = modelRef
}

func (p *RuntimeModelPoolPolicy) LastPicked(roleName, poolName string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.lastPicked == nil {
		return "", false
	}
	roleMap, ok := p.lastPicked[roleName]
	if !ok {
		return "", false
	}
	ref, ok := roleMap[poolName]
	return ref, ok
}

func (p *RuntimeModelPoolPolicy) ResolveInitialModelRef(agentName string, cfg *config.AgentConfig) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.resolveInitialModelRefForPoolLocked(agentName, p.effectivePoolLocked(agentName, cfg), cfg)
}

func (p *RuntimeModelPoolPolicy) ResolveInitialModelRefForPool(agentName, pool string, cfg *config.AgentConfig) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resolveInitialModelRefForPoolLocked(agentName, pool, cfg)
}

func (p *RuntimeModelPoolPolicy) resolveInitialModelRefForPoolLocked(agentName, pool string, cfg *config.AgentConfig) string {
	if cfg == nil {
		return ""
	}
	models := cfg.PoolModels(pool)
	if len(models) == 0 {
		return ""
	}
	if picked, ok := p.lastPicked[agentName]; ok {
		if ref, ok := picked[pool]; ok && slices.Contains(models, ref) {
			return ref
		}
	}
	ref := models[0]
	_, variant := config.ParseModelRef(ref)
	if variant == "" && cfg.Variant != "" {
		ref = ref + "@" + cfg.Variant
	}
	return ref
}

func (p *RuntimeModelPoolPolicy) Overrides() map[string]string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]string, len(p.overrides))
	maps.Copy(out, p.overrides)
	return out
}

func (a *MainAgent) effectiveSubAgentModels(agentDef *config.AgentConfig) []string {
	pool := a.effectiveSubAgentPool(agentDef)
	if pool != "" {
		return agentDef.PoolModels(pool)
	}
	return nil
}

func (a *MainAgent) effectiveSubAgentPool(agentDef *config.AgentConfig) string {
	if agentDef == nil {
		return ""
	}
	if a.modelPoolPolicy != nil && len(agentDef.Models) > 0 {
		return a.modelPoolPolicy.EffectivePool(agentDef.Name, agentDef)
	}
	return firstPoolName(agentDef)
}

// modelPoolConfigErrorHint closes every model pool initialization error. The
// factories fail only on configuration they resolve locally (an unknown
// provider, model or variant, an invalid preset, credentials, provider setup),
// so the model is told that retrying before the configuration changes repeats
// the same failure instead of spending more delegations on it.
const modelPoolConfigErrorHint = "This is a configuration error: retrying fails the same way until the configuration is fixed (check it with chord doctor)."

// modelPoolInitError reports why an agent's model pool could not be built,
// keeping the factory's root cause (which model ref, which provider) visible
// to the model and the user instead of only in the log.
func modelPoolInitError(agentName, pool string, err error) error {
	if pool = strings.TrimSpace(pool); pool != "" {
		return fmt.Errorf("cannot initialize model pool %q for agent %q: %w. %s", pool, agentName, err, modelPoolConfigErrorHint)
	}
	return fmt.Errorf("cannot initialize model pool for agent %q: %w. %s", agentName, err, modelPoolConfigErrorHint)
}

func workflowPoolModels(cfg *config.AgentConfig, pool string) ([]string, error) {
	if cfg.IsExternalBackend() {
		return nil, fmt.Errorf("external agent %q cannot select a workflow model_pool", cfg.Name)
	}
	refs := cfg.PoolModels(pool)
	if len(refs) == 0 {
		return nil, fmt.Errorf("agent %q has no usable model_pool %q", cfg.Name, pool)
	}
	return refs, nil
}

func (a *MainAgent) taskModels(cfg *config.AgentConfig, pool string) ([]string, error) {
	if pool == "" {
		return a.effectiveSubAgentModels(cfg), nil
	}
	return workflowPoolModels(cfg, pool)
}

func (a *MainAgent) focusedAgentConfig() *config.AgentConfig {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return nil
	}
	agentDefName := ""
	if target.sub != nil {
		agentDefName = target.sub.agentDefName
	} else if (target.parked || target.settled) && target.task != nil {
		agentDefName = target.task.AgentDefName
	}
	if agentDefName != "" {
		a.stateMu.RLock()
		cfg := a.agentConfigs[agentDefName]
		a.stateMu.RUnlock()
		return cfg
	}
	return a.currentActiveConfig()
}

// CurrentPoolName returns the effective pool name for the agent currently shown
// in the TUI (focused SubAgent if any, else current main role), or "" if no pool
// policy is configured.
func (a *MainAgent) CurrentPoolName() string {
	target := a.focusedAgentSnapshot()
	if pool := target.pinnedPool(); pool != "" {
		return pool
	}
	if a.modelPoolPolicy == nil {
		return ""
	}
	pool, _ := a.focusedModelPools(target)
	return pool
}

func (a *MainAgent) MainModelPoolName() string {
	if a.modelPoolPolicy == nil {
		return ""
	}
	cfg := a.currentActiveConfig()
	if cfg == nil {
		return ""
	}
	return a.modelPoolPolicy.EffectivePool(cfg.Name, cfg)
}

func (a *MainAgent) MainModelPoolNames() []string {
	cfg := a.currentActiveConfig()
	if cfg == nil {
		return nil
	}
	return cfg.PoolNames()
}

func (a *MainAgent) PoolNames() []string {
	if pool := a.focusedAgentSnapshot().pinnedPool(); pool != "" {
		return []string{pool}
	}
	if a.modelPoolPolicy == nil {
		return nil
	}
	cfg := a.focusedAgentConfig()
	if cfg == nil {
		return nil
	}
	return cfg.PoolNames()
}

func externalModelPoolSwitchError(backend string) error {
	return fmt.Errorf("/models: model pools do not apply to external agents (%s); set the model in the backend launch args", backend)
}

func (a *MainAgent) SetCurrentModelPool(pool string) error {
	target := a.focusedAgentSnapshot()
	if pinned := target.pinnedPool(); pinned != "" {
		return fmt.Errorf("workflow task is pinned to model pool %q", pinned)
	}
	if backend := externalBackendForTarget(target); backend != "" {
		return externalModelPoolSwitchError(backend)
	}
	if target.sub != nil {
		a.sendEvent(Event{Type: EventModelPoolSwitch, Payload: modelPoolSwitchRequest{
			TaskID: target.sub.taskID,
			Pool:   pool,
		}})
		return nil
	}
	if target.parked && target.task != nil {
		a.sendEvent(Event{Type: EventModelPoolSwitch, Payload: modelPoolSwitchRequest{
			TaskID: target.task.TaskID,
			Pool:   pool,
		}})
		return nil
	}
	if target.settled && target.task != nil {
		// A settled task cannot be rehydrated or resumed, so a pool switch has
		// nowhere to apply. Refusing keeps the main role's pool untouched
		// instead of silently retargeting the write to the main session.
		return fmt.Errorf("task %s has settled and its model pool is read-only", target.task.TaskID)
	}
	a.sendEvent(Event{Type: EventModelPoolSwitch, Payload: modelPoolSwitchRequest{Pool: pool}})
	return nil
}

func (t focusedAgentSnapshot) pinnedPool() string {
	if t.sub != nil {
		return t.sub.modelPool
	}
	if t.task != nil {
		return t.task.ModelPool
	}
	return ""
}

func (a *MainAgent) SetAgentModelPool(agentName, pool string) error {
	a.sendEvent(Event{Type: EventModelPoolSwitch, Payload: modelPoolSwitchRequest{AgentName: agentName, Pool: pool}})
	return nil
}

type modelPoolSwitchRequest struct {
	AgentName string
	TaskID    string
	Pool      string
}

func (a *MainAgent) handleModelPoolSwitchEvent(evt Event) {
	req, ok := evt.Payload.(modelPoolSwitchRequest)
	if !ok {
		log.Errorf("handleModelPoolSwitchEvent: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}
	if a.controlActionCanSetBaseline() {
		a.markControlAction()
	}
	if strings.TrimSpace(req.TaskID) != "" {
		if err := a.SetSubAgentTaskModelPool(req.TaskID, req.Pool); err != nil {
			a.emitToTUI(ErrorEvent{Err: err})
		}
		return
	}
	if strings.TrimSpace(req.AgentName) != "" {
		if err := a.setAgentModelPool(req.AgentName, req.Pool); err != nil {
			a.emitToTUI(ErrorEvent{Err: err})
		}
		return
	}
	if err := a.setCurrentModelPool(req.Pool); err != nil {
		a.emitToTUI(ErrorEvent{Err: err})
	}
}

func (a *MainAgent) markMainModelPoolSwitchPending() {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	a.pendingMainModelPoolSwitch = true
}

// mainToolPhaseActive reports whether the main turn is still running the tool
// calls produced by its latest LLM response, including batches not yet
// started. Those calls were emitted against the running model's tool surface,
// so a deferred model-pool switch waits out this window.
func (a *MainAgent) mainToolPhaseActive() bool {
	if a == nil {
		return false
	}
	turn := a.turn
	if turn == nil {
		return false
	}
	if turn.PendingToolCalls.Load() > 0 {
		return true
	}
	return turn.nextToolBatch < len(turn.toolExecutionBatches)
}

// mainRequestWindowActive reports whether the main agent is still inside the
// window owned by its latest LLM request: the request itself is in flight, or
// the tool calls produced by its response are still executing. The running
// model and its per-model tools may only change once this window closes and
// the next request is prepared.
func (a *MainAgent) mainRequestWindowActive() bool {
	return a.mainLLMRequestInFlight.Load() || a.mainToolPhaseActive()
}

func (a *MainAgent) handleSubAgentRequestBoundary(_ Event) {
	a.applyPendingModelPoolSwitchesAtRequestBoundary()
}

func (a *MainAgent) capturePendingModelPoolRollback() {
	if a == nil || a.modelPoolPolicy == nil || a.pendingModelPoolRollback != nil {
		return
	}
	current, overrides := a.snapshotModelPoolState()
	a.pendingModelPoolRollback = &modelPoolSelectionSnapshot{
		currentPool: current,
		overrides:   cloneStringMap(overrides),
	}
}

func (a *MainAgent) restorePendingModelPoolRollback() {
	if a == nil || a.modelPoolPolicy == nil || a.pendingModelPoolRollback == nil {
		return
	}
	snap := a.pendingModelPoolRollback
	overrides := a.modelPoolPolicy.Overrides()
	if cfg := a.currentActiveConfig(); cfg != nil {
		if pool, ok := snap.overrides[cfg.Name]; ok {
			overrides[cfg.Name] = pool
		} else {
			delete(overrides, cfg.Name)
		}
	}
	a.modelPoolPolicy.ReplaceSelections(snap.currentPool, overrides)
	a.pendingModelPoolRollback = nil
	a.saveModelPoolState()
}

func (a *MainAgent) applyPendingModelPoolSwitchesAtRequestBoundary() {
	if a == nil || a.modelPoolPolicy == nil || a.mainLLMRequestInFlight.Load() {
		return
	}
	pendingMain := a.pendingMainModelPoolSwitch
	if !pendingMain {
		return
	}
	// A main-role switch also waits out the current response's tool execution:
	// those calls were emitted against the running model's tool surface, so the
	// switch only lands once the next request is prepared.
	if pendingMain && a.mainToolPhaseActive() {
		return
	}

	var applyErr error
	if pendingMain {
		cfg := a.currentActiveConfig()
		if cfg != nil {
			effectivePool := a.modelPoolPolicy.EffectivePool(cfg.Name, cfg)
			if err := a.switchMainModelForPoolIfNeeded(cfg, effectivePool, ""); err != nil {
				applyErr = err
			}
		}
	}
	if applyErr == nil {
		a.notifyMainRoutingChanged("model_pool_changed")
	}
	a.stateMu.Lock()
	if pendingMain {
		a.pendingMainModelPoolSwitch = false
	}
	a.stateMu.Unlock()
	if applyErr != nil {
		a.restorePendingModelPoolRollback()
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("/models: switch model: %w", applyErr)})
		return
	}
	a.pendingModelPoolRollback = nil
}

func (a *MainAgent) AgentOverridePoolName(agentName string) (string, bool) {
	if a.modelPoolPolicy == nil {
		return "", false
	}
	return a.modelPoolPolicy.AgentOverride(agentName)
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	maps.Copy(out, src)
	return out
}

func (a *MainAgent) snapshotModelPoolState() (string, map[string]string) {
	if a.modelPoolPolicy == nil {
		return "", nil
	}
	return strings.TrimSpace(a.modelPoolPolicy.CurrentModelPool()), a.modelPoolPolicy.Overrides()
}

func (a *MainAgent) applySessionModelPoolState(loaded *loadedSessionState) {
	if a.modelPoolPolicy == nil || loaded == nil {
		return
	}
	currentPool := strings.TrimSpace(loaded.ModelPoolCurrentModelPool)
	overrides := loaded.ModelPoolAgentOverrides
	if currentPool == "" && len(overrides) == 0 {
		return
	}

	// A restored session may reference a model pool that has since been removed
	// from the owning agent's model_pools (e.g. the pool was split/renamed after
	// the session was created). The runtime policy already falls back to the
	// agent's first pool when an effective pool is missing, but the restored
	// selection itself would otherwise keep carrying the stale name — surfacing
	// as a "(missing)" status and dirty persisted state. Rewrite stale selections
	// to the owning agent's first pool so the displayed/persisted selection stays
	// consistent with what actually runs.
	agentConfigs := a.snapshotAgentConfigs()

	rewrittenCurrent := currentPool
	if rewrittenCurrent != "" {
		roleName := strings.TrimSpace(loaded.ActiveRole)
		if roleName == "" {
			if activeCfg := a.currentActiveConfig(); activeCfg != nil && !activeCfg.IsSubAgent() {
				roleName = strings.TrimSpace(activeCfg.Name)
			}
		}
		if cfg, ok := agentConfigs[roleName]; ok && cfg != nil && !cfg.IsSubAgent() && !cfg.HasPool(rewrittenCurrent) {
			rewrittenCurrent = firstPoolName(cfg)
		}
	}

	rewrittenOverrides := make(map[string]string, len(overrides))
	for agentName, pool := range overrides {
		agentName = strings.TrimSpace(agentName)
		pool = strings.TrimSpace(pool)
		if agentName == "" || pool == "" {
			continue
		}
		if cfg, ok := agentConfigs[agentName]; ok && cfg != nil && !cfg.HasPool(pool) {
			pool = firstPoolName(cfg)
		}
		if pool != "" {
			rewrittenOverrides[agentName] = pool
		}
	}

	rewritten := rewrittenCurrent != currentPool ||
		len(rewrittenOverrides) != len(overrides)
	if !rewritten {
		for agentName, pool := range overrides {
			if got, ok := rewrittenOverrides[agentName]; !ok || got != pool {
				rewritten = true
				break
			}
		}
	}

	a.modelPoolPolicy.ReplaceSelectionsForSessionRestore(rewrittenCurrent, rewrittenOverrides)

	// Keep the project-level pool state aligned with the effective selection.
	// The session snapshot is updated by the normal recovery snapshot flow.
	if rewritten {
		a.saveModelPoolState()
	}
}

func (a *MainAgent) snapshotAgentConfigs() map[string]*config.AgentConfig {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.agentConfigs == nil {
		return nil
	}
	out := make(map[string]*config.AgentConfig, len(a.agentConfigs))
	maps.Copy(out, a.agentConfigs)
	return out
}

// firstPoolName returns the agent's first model pool name, or "" if it defines none.
func firstPoolName(cfg *config.AgentConfig) string {
	if cfg == nil {
		return ""
	}
	names := cfg.PoolNames()
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func (a *MainAgent) saveModelPoolState() {
	if a.modelPoolPolicy == nil || a.modelPoolStatePath == "" {
		return
	}
	state := &config.ModelPoolState{
		CurrentModelPool: a.modelPoolPolicy.CurrentModelPool(),
		AgentOverrides:   a.modelPoolPolicy.Overrides(),
	}
	knownAgents := make(map[string]struct{})
	a.stateMu.RLock()
	if a.agentConfigs != nil {
		for name := range a.agentConfigs {
			knownAgents[name] = struct{}{}
		}
	}
	a.stateMu.RUnlock()
	for agentName := range state.AgentOverrides {
		if _, ok := knownAgents[agentName]; !ok {
			delete(state.AgentOverrides, agentName)
		}
	}
	if err := config.SaveModelPoolState(a.modelPoolStatePath, state); err != nil {
		log.Warnf("failed to save model pool state: %v", err)
		a.emitToTUI(ToastEvent{
			Message: "Failed to save model pool state",
			Level:   "warn",
		})
	}
}
