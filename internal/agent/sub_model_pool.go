package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
)

func initialSubAgentAppliedPool(cfg SubAgentConfig) string {
	if pool := strings.TrimSpace(cfg.ModelPool); pool != "" {
		return pool
	}
	return strings.TrimSpace(cfg.SelectedModelPool)
}

func selectedTaskModelPool(record *DurableTaskRecord, cfg *config.AgentConfig) string {
	if cfg == nil {
		return ""
	}
	if record != nil {
		pool := strings.TrimSpace(record.SelectedModelPool)
		if cfg.HasPool(pool) {
			return pool
		}
	}
	return firstPoolName(cfg)
}

func (s *SubAgent) selectedModelPoolSnapshot() string {
	if s == nil {
		return ""
	}
	s.poolSelectionMu.Lock()
	defer s.poolSelectionMu.Unlock()
	return strings.TrimSpace(s.selectedModelPool)
}

func (s *SubAgent) modelPoolSnapshot() (selected, applied string) {
	if s == nil {
		return "", ""
	}
	s.poolSelectionMu.Lock()
	defer s.poolSelectionMu.Unlock()
	return strings.TrimSpace(s.selectedModelPool), strings.TrimSpace(s.appliedModelPool)
}

func (s *SubAgent) setSelectedModelPool(pool string) {
	if s == nil {
		return
	}
	s.poolSelectionMu.Lock()
	s.selectedModelPool = strings.TrimSpace(pool)
	s.poolSelectionMu.Unlock()
}

func (s *SubAgent) setAppliedModelPool(pool string) {
	if s == nil {
		return
	}
	s.poolSelectionMu.Lock()
	s.appliedModelPool = strings.TrimSpace(pool)
	s.poolSelectionMu.Unlock()
}

// selectedModelPoolForRequest reads the durable task record first. A runtime
// instance can outlive a registry update during restore or parking, so its
// cached selection is only a construction fallback and never the authority.
func (s *SubAgent) selectedModelPoolForRequest() string {
	if s == nil {
		return ""
	}
	if s.parent != nil {
		if record := s.parent.taskRecordByTaskID(s.taskID); record != nil {
			// A record written before task-local selection was introduced has
			// no durable choice. Its existing client already represents the
			// role's captured default, so do not treat the display fallback as
			// a request-boundary client swap.
			if strings.TrimSpace(record.SelectedModelPool) != "" {
				cfg := s.parent.snapshotAgentConfigs()[strings.TrimSpace(record.AgentDefName)]
				if pool := selectedTaskModelPool(record, cfg); pool != "" {
					return pool
				}
			}
		}
	}
	return s.selectedModelPoolSnapshot()
}

// modelClientForRequest establishes the task's request boundary. It
// serializes only this task's client preparation; it does not hold the
// selection or task-registry locks while constructing a client, replacing a
// client, or emitting routing events.
func (s *SubAgent) modelClientForRequest() (*llm.Client, string, error) {
	if s == nil {
		return nil, "", nil
	}
	s.poolRequestMu.Lock()
	defer s.poolRequestMu.Unlock()

	selectedPool := s.selectedModelPoolForRequest()
	if s.modelPool == "" && s.parent != nil {
		if err := s.parent.applySelectedSubAgentModelPool(s, selectedPool); err != nil {
			return nil, "", err
		}
	}
	client, modelName := s.llmSnapshot()
	s.llmRequestInFlight.Store(true)
	return client, modelName, nil
}

func (a *MainAgent) applySelectedSubAgentModelPool(sub *SubAgent, selectedPool string) error {
	if a == nil || sub == nil || strings.TrimSpace(selectedPool) == "" {
		return nil
	}
	configs := a.snapshotAgentConfigs()
	cfg := configs[strings.TrimSpace(sub.agentDefName)]
	if cfg == nil {
		return fmt.Errorf("unknown agent %q", sub.agentDefName)
	}
	pool := selectedTaskModelPool(&DurableTaskRecord{SelectedModelPool: selectedPool}, cfg)
	_, appliedPool := sub.modelPoolSnapshot()
	if pool == "" || pool == appliedPool {
		return nil
	}
	refs := cfg.PoolModels(pool)
	if len(refs) == 0 {
		return fmt.Errorf("agent %q has no usable model_pool %q", cfg.Name, pool)
	}
	if a.modelSwitchFactory == nil {
		return fmt.Errorf("model switch factory not configured")
	}
	current, _ := sub.llmSnapshot()
	ref := ""
	if current != nil {
		ref = current.PrimaryModelRef()
	}
	if !modelRefInPool(ref, refs, cfg) {
		if a.modelPoolPolicy != nil {
			ref = a.modelPoolPolicy.ResolveInitialModelRefForPool(cfg.Name, pool, cfg)
		} else {
			ref = refs[0]
			_, variant := config.ParseModelRef(ref)
			if variant == "" && cfg.Variant != "" {
				ref += "@" + cfg.Variant
			}
		}
	}
	if ref == "" {
		return fmt.Errorf("agent %q has no usable model_pool %q", cfg.Name, pool)
	}
	client, modelName, contextLimit, err := a.modelSwitchFactory(ref, refs, strings.TrimSpace(cfg.Variant))
	if err != nil {
		return modelPoolInitError(cfg.Name, pool, fmt.Errorf("create LLM client for %q: %w", ref, err))
	}
	if client == nil {
		return fmt.Errorf("cannot initialize model pool for agent %q", cfg.Name)
	}
	a.applyServiceTierToClient(client)
	sub.switchModel(client, modelName, contextLimit)
	sub.setAppliedModelPool(pool)
	a.emitSubAgentModelPoolSelectionChanged(sub)
	return nil
}

func (a *MainAgent) emitSubAgentModelPoolSelectionChanged(sub *SubAgent) {
	if a == nil || sub == nil {
		return
	}
	selected, applied := sub.modelPoolSnapshot()
	record := a.taskRecordByTaskID(sub.taskID)
	if record != nil {
		selected = selectedTaskModelPool(record, a.snapshotAgentConfigs()[strings.TrimSpace(record.AgentDefName)])
	}
	a.emitToTUI(ModelPoolSelectionChangedEvent{
		AgentID:      sub.instanceID,
		TaskID:       sub.taskID,
		SelectedPool: selected,
		RunningPool:  applied,
		Pending:      selected != "" && selected != applied,
	})
}

// reconcileRehydratedSubAgentModelPoolLocked carries a selection committed
// while a runtime was being constructed into the record that will be
// published for that runtime. The caller must hold a.subs.mu.
func (a *MainAgent) reconcileRehydratedSubAgentModelPoolLocked(sub *SubAgent, record *DurableTaskRecord) *DurableTaskRecord {
	if a == nil || sub == nil || record == nil {
		return record
	}
	latest := a.subs.taskRecords[sub.taskID]
	if latest == nil || strings.TrimSpace(latest.SelectedModelPool) == "" {
		return record
	}
	updated := cloneDurableTaskRecord(record)
	updated.SelectedModelPool = strings.TrimSpace(latest.SelectedModelPool)
	sub.setSelectedModelPool(updated.SelectedModelPool)
	return updated
}

func (a *MainAgent) SetSubAgentTaskModelPool(taskID, pool string) error {
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return err
	}
	defer finish()

	taskID = strings.TrimSpace(taskID)
	pool = strings.TrimSpace(pool)
	if taskID == "" {
		return fmt.Errorf("/models: task id required")
	}
	if pool == "" {
		return fmt.Errorf("/models: pool name required")
	}
	if a.modelPoolPolicy == nil {
		return fmt.Errorf("/models: model pool policy not configured")
	}

	a.taskRegistryPersistMu.Lock()
	lockHeld := true
	defer func() {
		if lockHeld {
			a.taskRegistryPersistMu.Unlock()
		}
	}()

	// The registry lock is acquired first so a persistence write for another
	// task cannot block this task's request boundary while it waits for the
	// task-local lock. Re-resolve the runtime after taking the registry lock:
	// activation and parking can replace it between the initial validation and
	// this commit.
	for {
		a.subs.mu.RLock()
		candidate := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
		candidateSub := a.subs.subAgentByTaskIDLocked(taskID)
		a.subs.mu.RUnlock()
		if candidate == nil {
			return fmt.Errorf("/models: task %s not found", taskID)
		}
		if candidateSub != nil {
			candidateSub.poolRequestMu.Lock()
		}

		a.subs.mu.Lock()
		current := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
		currentSub := a.subs.subAgentByTaskIDLocked(taskID)
		if current == nil {
			currentRecords := cloneDurableTaskRecordMap(a.subs.taskRecords)
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			if err := persistDurableTaskRecords(a.sessionDir, currentRecords); err != nil {
				return fmt.Errorf("/models: task %s disappeared while changing model pool; reconcile registry: %w", taskID, err)
			}
			return fmt.Errorf("/models: task %s not found", taskID)
		}
		if currentSub != candidateSub {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			continue
		}
		if pinned := strings.TrimSpace(current.ModelPool); pinned != "" {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return fmt.Errorf("workflow task is pinned to model pool %q", pinned)
		}
		if backend := externalBackendForTarget(focusedAgentSnapshot{task: current}); backend != "" {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return externalModelPoolSwitchError(backend)
		}
		if (currentSub != nil && isTerminalSubAgentState(currentSub.State())) ||
			(currentSub == nil && isTerminalSubAgentState(SubAgentState(strings.TrimSpace(current.State)))) {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return fmt.Errorf("task %s has settled and its model pool is read-only", taskID)
		}
		configs := a.snapshotAgentConfigs()
		currentCfg := configs[strings.TrimSpace(current.AgentDefName)]
		if currentCfg == nil {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return fmt.Errorf("/models: unknown agent %q", current.AgentDefName)
		}
		if !currentCfg.HasPool(pool) {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return fmt.Errorf("/models: agent %q does not define pool %q", currentCfg.Name, pool)
		}
		if pool == selectedTaskModelPool(current, currentCfg) {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return nil
		}
		previousRecords := cloneDurableTaskRecordMap(a.subs.taskRecords)
		current.SelectedModelPool = pool
		current.UpdatedAt = time.Now()
		records := cloneDurableTaskRecordMap(previousRecords)
		if records == nil {
			records = make(map[string]*DurableTaskRecord)
		}
		records[taskID] = cloneDurableTaskRecord(current)
		sessionDir := a.sessionDir
		a.subs.mu.Unlock()

		// Persist before publishing the in-memory selection. A failed durable
		// write therefore cannot leave the TUI or a request boundary observing
		// a choice that will disappear on restore.
		if hook := a.taskRegistryPersistHook; hook != nil {
			hook()
		}
		if err := persistDurableTaskRecords(sessionDir, records); err != nil {
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			return fmt.Errorf("persist task %s model pool selection: %w", taskID, err)
		}

		a.subs.mu.Lock()
		latest := a.subs.taskRecords[taskID]
		latestSub := a.subs.subAgentByTaskIDLocked(taskID)
		if latest == nil {
			currentRecords := cloneDurableTaskRecordMap(a.subs.taskRecords)
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			if err := persistDurableTaskRecords(sessionDir, currentRecords); err != nil {
				return fmt.Errorf("/models: task %s disappeared while changing model pool; reconcile registry: %w", taskID, err)
			}
			return fmt.Errorf("/models: task %s disappeared while changing model pool", taskID)
		}
		if latestSub != candidateSub {
			a.subs.mu.Unlock()
			if candidateSub != nil {
				candidateSub.poolRequestMu.Unlock()
			}
			continue
		}
		updated := cloneDurableTaskRecord(latest)
		updated.SelectedModelPool = pool
		updated.UpdatedAt = current.UpdatedAt
		a.subs.taskRecords[taskID] = updated
		if latestSub != nil {
			latestSub.setSelectedModelPool(pool)
		}
		a.subs.notifyTaskChangeLocked()
		a.subs.mu.Unlock()

		if latestSub == nil {
			// The candidate was nil throughout this commit.
		} else {
			latestSub.poolRequestMu.Unlock()
		}
		a.taskRegistryPersistMu.Unlock()
		lockHeld = false
		if latestSub == nil {
			a.emitToTUI(ModelPoolSelectionChangedEvent{
				TaskID:       taskID,
				SelectedPool: pool,
				RunningPool:  pool,
				Pending:      false,
			})
		} else {
			a.emitSubAgentModelPoolSelectionChanged(latestSub)
		}
		return nil
	}
}

func (a *MainAgent) TaskModelPool(taskID string) (string, []string) {
	record := a.taskRecordByTaskID(taskID)
	if record == nil || record.ExternalSession != nil {
		return "", nil
	}
	if pinned := strings.TrimSpace(record.ModelPool); pinned != "" {
		return pinned, []string{pinned}
	}
	cfg := a.snapshotAgentConfigs()[strings.TrimSpace(record.AgentDefName)]
	if cfg == nil {
		return "", nil
	}
	return selectedTaskModelPool(record, cfg), cfg.PoolNames()
}
