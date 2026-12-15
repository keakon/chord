package agent

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// GetSidebarWalltimeStats returns wall-clock time stats for the TUI-focused
// agent only (main, live SubAgent, or a parked/settled task viewed through its
// durable record), mirroring GetSidebarUsageStats routing. All buckets are zero
// when no walltime has been recorded for the focused agent, and always zero for
// an external backend, whose work Chord does not schedule or time.
func (a *MainAgent) GetSidebarWalltimeStats() analytics.WalltimeStats {
	if a.walltime == nil {
		return analytics.WalltimeStats{}
	}
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return analytics.WalltimeStats{}
	}
	if target.sub != nil {
		return a.walltime.statsForAgent(target.sub.instanceID)
	}
	if target.parked || target.settled {
		return a.walltime.statsForTask(target.task)
	}
	return a.walltime.statsForAgent(identity.MainAgentID)
}

// GetUsageStats returns session-wide usage statistics (all agents in the session).
func (a *MainAgent) GetUsageStats() analytics.SessionStats {
	if a.usageTracker == nil {
		return analytics.SessionStats{}
	}
	return a.usageTracker.SessionStats()
}

// GetSidebarUsageStats returns usage for the TUI-focused agent only (main or
// SubAgent), matching GetContextStats / GetTokenUsage routing. A focused
// external backend reports zero because its model calls do not pass through
// Chord's usage ledger.
//
// A focused worker is billed per task, not per runtime instance: a task resumed
// for a second attempt runs under a new instance ID, and reporting only that
// instance would erase the earlier attempts from the panel while the worker is
// live and bring them back the moment it parked.
func (a *MainAgent) GetSidebarUsageStats() analytics.SessionStats {
	if a.usageTracker == nil {
		return analytics.SessionStats{}
	}
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		// The external CLI call is not billed or counted by Chord.
		return analytics.SessionStats{}
	}
	if target.sub == nil && target.task == nil {
		return a.usageTracker.SessionStatsForAgent(identity.MainAgentID)
	}
	live := ""
	if target.sub != nil {
		live = target.sub.instanceID
	}
	return a.usageStatsForTask(target.task, live)
}

// usageStatsForTask sums the usage of every runtime instance a task has run
// under. liveInstanceID is folded in so a worker that has not yet been written
// back to its record still reports its own usage.
func (a *MainAgent) usageStatsForTask(rec *DurableTaskRecord, liveInstanceID string) analytics.SessionStats {
	out := analytics.SessionStats{ByModel: make(map[string]*analytics.ModelStats), ByAgent: make(map[string]*analytics.AgentStats)}
	if a.usageTracker == nil {
		return out
	}
	instances := []string(nil)
	if rec != nil {
		instances = rec.InstanceHistory
	}
	if strings.TrimSpace(liveInstanceID) != "" {
		instances = append(append([]string(nil), instances...), liveInstanceID)
	}
	for _, instanceID := range dedupeTaskInstanceHistory(instances) {
		stats := a.usageTracker.SessionStatsForAgent(instanceID)
		out.InputTokens += stats.InputTokens
		out.OutputTokens += stats.OutputTokens
		out.CacheReadTokens += stats.CacheReadTokens
		out.CacheWriteTokens += stats.CacheWriteTokens
		out.ReasoningTokens += stats.ReasoningTokens
		out.LLMCalls += stats.LLMCalls
		out.EstimatedCost += stats.EstimatedCost
		for model, modelStats := range stats.ByModel {
			if modelStats == nil {
				continue
			}
			agg := out.ByModel[model]
			if agg == nil {
				agg = &analytics.ModelStats{}
				out.ByModel[model] = agg
			}
			agg.Calls += modelStats.Calls
			agg.InputTokens += modelStats.InputTokens
			agg.OutputTokens += modelStats.OutputTokens
			agg.CacheReadTokens += modelStats.CacheReadTokens
			agg.CacheWriteTokens += modelStats.CacheWriteTokens
			agg.ReasoningTokens += modelStats.ReasoningTokens
			agg.EstimatedCost += modelStats.EstimatedCost
			agg.ThroughputTokens += modelStats.ThroughputTokens
			agg.GenerationNs += modelStats.GenerationNs
			agg.ThroughputSamples += modelStats.ThroughputSamples
			agg.FirstOutputTotalNs += modelStats.FirstOutputTotalNs
			agg.FirstOutputSamples += modelStats.FirstOutputSamples
		}
	}
	return out
}

// GetContextStats returns the context-usage level shown for the focused agent
// and its usable fixed compaction budget. Retired readings stay visible as
// stale; notice and compaction consumers must validate their model owner.
func (a *MainAgent) GetContextStats() (current, limit int) {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return 0, 0
	}
	if target.sub != nil {
		return target.sub.GetContextStats()
	}
	if target.parked || target.settled {
		// The task retains its last reading, but not the budget that produced it.
		return target.task.ContextReading, 0
	}
	return a.ctxMgr.EffectiveContextTokens(), a.ctxMgr.GetUsableCompactionBudget()
}

// GetContextUsageState reports the observation state behind GetContextStats for
// the focused agent. Usage reported by the current response is exact; an
// observed reading becomes stale when a different current model is known.
func (a *MainAgent) GetContextUsageState() ctxmgr.ContextUsageState {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return ctxmgr.ContextUsageUnknown
	}
	if target.sub != nil {
		return target.sub.GetContextUsageState()
	}
	if target.parked || target.settled {
		if target.task.ContextReading > 0 {
			return ctxmgr.ContextUsageRestored
		}
		return ctxmgr.ContextUsageUnknown
	}
	state := a.ctxMgr.ContextUsageState()
	if state == ctxmgr.ContextUsageUnknown || state == ctxmgr.ContextUsageRestored || state == ctxmgr.ContextUsageStale {
		return state
	}
	a.llmMu.RLock()
	observationModelRef := a.usageObservationModelRef
	runningModelRef := a.runningModelRef
	if runningModelRef == "" {
		runningModelRef = a.providerModelRef
	}
	a.llmMu.RUnlock()
	if observationModelRef == "" || runningModelRef == "" || observationModelRef != runningModelRef {
		return ctxmgr.ContextUsageStale
	}
	return state
}

// ContextPressureLinesForModelRef returns the reminder and auto-compaction
// usage lines a model at modelRef would manage its context with, in the same
// frame as GetContextStats: usage at the reminder line starts context-pressure
// reminders, usage at the threshold line arms usage-driven compaction. The
// lines resolve exactly as the compaction policy sees them — the model-level
// config of the ref, then the global lines, then the derived reminder — and
// are independent of what the agent is currently running, so the TUI can
// preview the lines of the model shown as next up after a switch. Both lines
// are 0 when the ref is empty (no model selected) or automatic compaction is
// disabled (threshold 0); a model with no compaction config inherits the
// global threshold, and the reminder is derived when no explicit value is set.
// The lookup is model-reference based so the TUI can display the configured
// pressure lines for whichever agent is focused.
func (a *MainAgent) ContextPressureLinesForModelRef(modelRef string) (reminder, threshold float64) {
	modelRef = strings.TrimSpace(modelRef)
	if modelRef == "" {
		return 0, 0
	}
	threshold = a.effectiveCompactionThreshold(modelRef)
	reminder = a.effectiveReminderPctForModelRef(modelRef, threshold)
	return reminder, threshold
}

// GetContextPayloadStats returns the focused agent's context message count and
// request payload bytes from one routing pass. It exists so a single render
// reads a parked or settled transcript once instead of once per getter; a load
// error reports both numbers as zero, matching the individual getters, and an
// external backend owns its context outside Chord, so it reports zero as well.
func (a *MainAgent) GetContextPayloadStats() ContextPayloadStats {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return ContextPayloadStats{}
	}
	if target.sub != nil {
		return ContextPayloadStats{
			Messages: target.sub.GetContextMessageCount(),
			Bytes:    target.sub.GetContextBytes(),
		}
	}
	if target.parked || target.settled {
		manager := a.recoveryManager()
		msgs, err := loadTaskHistoryMessages(manager, target.task, loadToolActivityStarted(manager))
		if err != nil {
			return ContextPayloadStats{}
		}
		return ContextPayloadStats{Messages: len(msgs), Bytes: ctxmgr.MessagePayloadBytes(msgs)}
	}
	return ContextPayloadStats{
		Messages: a.ctxMgr.MessageCount(),
		Bytes:    a.ctxMgr.ContextPayloadBytes() + a.mainLLMToolDefinitionTextBytes(),
	}
}

// GetContextMessageCount returns the number of messages in the focused agent's context (for sidebar).
func (a *MainAgent) GetContextMessageCount() int {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return 0
	}
	if target.sub != nil {
		return target.sub.GetContextMessageCount()
	}
	if target.parked || target.settled {
		manager := a.recoveryManager()
		msgs, err := loadTaskHistoryMessages(manager, target.task, loadToolActivityStarted(manager))
		if err != nil {
			return 0
		}
		return len(msgs)
	}
	return a.ctxMgr.MessageCount()
}

func (a *MainAgent) GetContextBytes() int {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return 0
	}
	if target.sub != nil {
		return target.sub.GetContextBytes()
	}
	if target.parked || target.settled {
		manager := a.recoveryManager()
		msgs, err := loadTaskHistoryMessages(manager, target.task, loadToolActivityStarted(manager))
		if err != nil {
			return 0
		}
		return ctxmgr.MessagePayloadBytes(msgs)
	}
	return a.ctxMgr.ContextPayloadBytes() + a.mainLLMToolDefinitionTextBytes()
}

func toolDefinitionBytes(defs []message.ToolDefinition) int {
	total := 0
	for _, def := range defs {
		total += len(def.Name) + len(def.Description)
	}
	return total
}

func (a *MainAgent) mainLLMToolDefinitionTextBytes() int {
	if frozen := a.frozenToolDefs.Load(); frozen != nil {
		return toolDefinitionBytes(*frozen)
	}
	return llmToolDefinitionTextBytesFromVisibleTools(a.peekStableVisibleLLMTools())
}

// GetResidentMemoryBreakdown attributes the focused agent's resident heap bytes
// to categories. It follows GetContextBytes' focus rules so the numbers describe
// the same history the sidebar counts.
//
// This is deliberately the RESIDENT accounting, not the context accounting: an
// attachment moved to the session directory still occupies context (the model
// receives it) but no longer occupies the heap, and the [memory] dump exists to
// answer the heap question.
func (a *MainAgent) GetResidentMemoryBreakdown() ctxmgr.MessageBytes {
	target := a.focusedAgentSnapshot()
	if externalBackendForTarget(target) != "" {
		return ctxmgr.MessageBytes{}
	}
	if target.sub != nil {
		return target.sub.GetResidentMemoryBreakdown()
	}
	if target.parked || target.settled {
		// The runtime is gone, so this task owns no heap history here. The
		// transcript stays readable through GetContextBytes, which loads it on
		// demand; billing that transient copy as resident would report memory
		// the process does not keep.
		return ctxmgr.MessageBytes{}
	}
	return a.ctxMgr.ResidentBytesBreakdown()
}

// AttachmentCacheBytes reports the resident bytes of the resolved-attachment
// read cache. Diagnostics only; the cache stays bounded by its own budget.
func (a *MainAgent) AttachmentCacheBytes() int64 {
	if a == nil {
		return 0
	}
	return a.binaryPartCache.residentBytes()
}

// KeyStats returns (healthy, total) API keys for the provider of the model the
// sidebar shows (SubAgent when focused, else MainAgent): the in-flight request's
// attempt target while one is running, else the next-request/confirmed ref, so
// the key list can never describe a different provider than the MODEL row.
// healthy = selectable AND not recovering (re-proven healthy since last failure/reset).
func (a *MainAgent) KeyStats() (confirmed, total int) {
	client, ref := a.tuiFocusedLLMAndRef()
	if client == nil {
		return 0, 0
	}
	return client.KeyStatsForRef(ref)
}

// KeyPoolNextTransition returns how soon the key pool sidebar line may need a
// refresh (cooldown expiry or Codex rate-limit window reset). Zero means no
// scheduled transition or single-key pool. Uses the same agent as KeyStats.
func (a *MainAgent) KeyPoolNextTransition() time.Duration {
	client, ref := a.tuiFocusedLLMAndRef()
	if client == nil {
		return 0
	}
	return client.KeyPoolNextTransitionForRef(ref)
}

// SetSessionArtifactsDirFunc installs a callback that returns the active
// session artifacts directory. When unset, exports fall back to the historical
// project-level path.
func (a *MainAgent) SetSessionArtifactsDirFunc(fn func() string) {
	a.sessionArtifactsDirFn = fn
}

// SetSessionTargetChangedFunc installs a callback invoked after the active
// session directory changes.
func (a *MainAgent) SetSessionTargetChangedFunc(fn func(string)) {
	a.sessionTargetChangedFn = fn
}

func (a *MainAgent) sessionArtifactsDir() string {
	if a.sessionArtifactsDirFn != nil {
		if dir := strings.TrimSpace(a.sessionArtifactsDirFn()); dir != "" {
			return dir
		}
	}
	if strings.TrimSpace(a.sessionDir) == "" {
		locator, err := config.DefaultPathLocator()
		if err == nil {
			if pl, err := locator.LocateProject(a.contentRoot); err == nil {
				return pl.ProjectExportsDir
			}
		}
		return ""
	}
	return filepath.Join(a.sessionDir, "artifacts")
}

// AllowMultipleInProgressTodos reports whether the current role can use
// TodoWrite to track multiple distinct workstreams as simultaneously active.
func (a *MainAgent) AllowMultipleInProgressTodos() bool {
	return a.hasTodoWriteAccess()
}

// UpdateTodos replaces the todo list and saves a snapshot via the recovery
// manager. It implements the tools.TodoStore interface.
func (a *MainAgent) UpdateTodos(todos []tools.TodoItem) error {
	a.todoMu.Lock()
	a.todoItems = make([]tools.TodoItem, len(todos))
	copy(a.todoItems, todos)
	a.todoMu.Unlock()

	a.saveRecoverySnapshot()

	todoCopy := make([]tools.TodoItem, len(todos))
	copy(todoCopy, todos)
	a.emitToTUI(TodosUpdatedEvent{Todos: todoCopy})

	return nil
}

// GetTodos returns a copy of the current todo list. It implements the
// tools.TodoStore interface.
func (a *MainAgent) GetTodos() []tools.TodoItem {
	a.todoMu.RLock()
	defer a.todoMu.RUnlock()
	out := make([]tools.TodoItem, len(a.todoItems))
	copy(out, a.todoItems)
	return out
}

// SendAgentEvent forwards a tool-sent event through the event bus. It
// implements the tools.EventSender interface. The event type is one of the
// wire names declared by the tools package (tools.EventEscalate,
// tools.EventAgentNotify, tools.EventBackgroundObjectFinished); the agent's
// Event* constants alias those names, so the value is forwarded unchanged.
func (a *MainAgent) SendAgentEvent(eventType, sourceID string, payload any) {
	a.sendEvent(Event{
		Type:     eventType,
		SourceID: sourceID,
		Payload:  payload,
	})
}
