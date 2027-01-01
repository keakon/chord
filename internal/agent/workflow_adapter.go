package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

var errWorkflowRuntimeCapacity = errors.New("max concurrent agents reached")

// workflowExecutor adapts MainAgent to the workflow package's narrow Executor
// interface. It deliberately reuses the same resolution and admission paths as
// the Delegate tool so a workflow node cannot gain capabilities a plain
// delegation would not have.
type workflowExecutor struct {
	agent                  *MainAgent
	approvals              map[string]*workflowApproval
	taskRetries            map[string]time.Duration
	dispatchRetryDelay     time.Duration
	dispatchRetryQueued    bool
	reconcilePending       bool
	restoringProgress      bool
	cancelTaskSnapshotHook func() // test-only barrier after reading the workflow task record
}

type workflowApproval struct {
	cancel context.CancelFunc
	ready  bool
	err    error
}

type workflowApprovalResult struct {
	key   string
	entry *workflowApproval
	err   error
}

func (e *workflowExecutor) forgetApprovals(runID string) {
	for key, entry := range e.approvals {
		if runID == "" || strings.HasPrefix(key, workflow.SemanticKeyPrefix+runID+":") {
			entry.cancel()
			delete(e.approvals, key)
		}
	}
}

func (e *workflowExecutor) ResolveAgentSnapshot(name, pool string) (workflow.AgentCapture, string, error) {
	name = strings.TrimSpace(name)
	cfg, err := e.agent.resolveAgentDef(name)
	if err != nil {
		return workflow.AgentCapture{}, "", err
	}
	if !delegateAgentAvailable(e.agent.effectiveRuleset(), name) {
		return workflow.AgentCapture{}, "", fmt.Errorf("agent %q is denied by the delegate permission policy", name)
	}
	effectivePool := strings.TrimSpace(pool)
	if effectivePool == "" {
		effectivePool = e.agent.effectiveSubAgentPool(cfg)
	}
	if effectivePool != "" {
		if _, poolErr := workflowPoolModels(cfg, effectivePool); poolErr != nil {
			return workflow.AgentCapture{}, "", poolErr
		}
	}
	available := e.agent.availableSubAgentsForRuleset(e.agent.effectiveRuleset(), "")
	if !slices.ContainsFunc(available, func(ac *config.AgentConfig) bool { return ac.Name == name }) {
		return workflow.AgentCapture{}, "", fmt.Errorf("agent %q is not currently delegable", name)
	}
	source := "configured"
	if _, builtin := config.BuiltinAgentConfigs()[name]; builtin {
		source = "builtin"
	}
	// Fingerprint the definition fields a restoration must keep stable. A
	// same-named agent with different prompt, mode or permissions is a
	// different role and must not be swapped in silently.
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return workflow.AgentCapture{}, "", err
	}
	sum := sha256.Sum256(append(append(data, 0), cfg.SystemPrompt...))
	return workflow.AgentCapture{
		Name:        name,
		Fingerprint: hex.EncodeToString(sum[:]),
		Source:      source,
	}, effectivePool, nil
}

func (e *workflowExecutor) FindTaskBySemanticKey(key string) (string, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false
	}
	e.agent.subs.mu.RLock()
	defer e.agent.subs.mu.RUnlock()
	for _, rec := range e.agent.subs.taskRecords {
		if rec != nil && rec.OwnerAgentID == "" && rec.OwnerTaskID == "" && rec.SemanticTaskKey == key {
			return rec.TaskID, true
		}
	}
	return "", false
}

func (e *workflowExecutor) StartTask(ctx context.Context, req workflow.StartTaskRequest) (workflow.TaskHandle, error) {
	a := e.agent
	if !a.CanRunWorkflow() {
		return workflow.TaskHandle{}, fmt.Errorf("workflow is disabled for this role")
	}
	if a.admissionPaused.Load() || a.sessionExecutionPaused() {
		return workflow.TaskHandle{Status: "child_limit_reached"}, nil
	}
	action := a.effectiveRuleset().Evaluate(tools.NameDelegate, req.AgentType)
	if action == permission.ActionDeny {
		return workflow.TaskHandle{}, fmt.Errorf("delegation to %q is denied", req.AgentType)
	}
	if action == permission.ActionAsk && !a.YoloEnabled() {
		entry := e.approvals[req.SemanticKey]
		if entry == nil {
			data, err := jsonx.Marshal(map[string]any{"agent_type": req.AgentType, "model_pool": req.ModelPool, "description": req.Description, "semantic_task_key": req.SemanticKey, "result_schema": req.ResultSchema})
			if err != nil {
				return workflow.TaskHandle{}, err
			}
			if a.confirmCallback() == nil {
				return workflow.TaskHandle{}, fmt.Errorf("delegate confirmation unavailable")
			}
			approvalCtx, cancel := context.WithCancel(a.parentCtx)
			entry = &workflowApproval{cancel: cancel}
			if e.approvals == nil {
				e.approvals = map[string]*workflowApproval{}
			}
			e.approvals[req.SemanticKey] = entry
			a.toolWg.Go(func() {
				err := a.confirmWorkflowAction(approvalCtx, tools.NameDelegate, data, req.AgentType)
				a.sendEventUntil(Event{Type: eventWorkflowApproval, Payload: workflowApprovalResult{req.SemanticKey, entry, err}}, approvalCtx.Done())
			})
		}
		if !entry.ready {
			return workflow.TaskHandle{Status: "awaiting_approval"}, nil
		}
		if entry.err != nil {
			entry.cancel()
			delete(e.approvals, req.SemanticKey)
			return workflow.TaskHandle{}, entry.err
		}
	}
	handle, err := e.agent.CreateSubAgent(ctx, tools.SubAgentRequest{
		Description:     req.Description,
		AgentType:       req.AgentType,
		ModelPool:       req.ModelPool,
		SemanticTaskKey: req.SemanticKey,
		ResultSchema:    req.ResultSchema,
	})
	if errors.Is(err, errWorkflowRuntimeCapacity) {
		return workflow.TaskHandle{Status: "child_limit_reached"}, nil
	}
	if entry := e.approvals[req.SemanticKey]; entry != nil && handle.Status != "child_limit_reached" {
		entry.cancel()
		delete(e.approvals, req.SemanticKey)
	}
	if err != nil {
		return workflow.TaskHandle{}, err
	}
	return workflow.TaskHandle{
		TaskID:  handle.TaskID,
		Status:  handle.Status,
		Message: handle.Message,
	}, nil
}

func (e *workflowExecutor) CancelTask(taskID, reason string) (workflow.TaskState, error) {
	a := e.agent
	_, err := a.canCallerControlTask("", "", taskID)
	if err != nil {
		return workflow.TaskState{}, err
	}
	ref := workflow.TaskRef{TaskID: taskID}
	if e.cancelTaskSnapshotHook != nil {
		e.cancelTaskSnapshotHook()
	}
	// Keep the ownership chain intact until all of its workers have settled.
	for _, id := range slices.Backward(a.workflowTaskTree(taskID)) {
		a.cancelTaskTreeNode(id, reason)
	}
	// A child can finish admission while its parent is being stopped.
	// Re-read the tree after stopping the parent before confirming shutdown.
	pending := workflow.TaskState{TaskID: taskID}
	for _, id := range a.workflowTaskTree(taskID)[1:] {
		record := a.taskRecordByTaskID(id)
		if record == nil || !isTerminalSubAgentState(SubAgentState(record.State)) || a.workflowExternalTerminationPending(record) {
			return pending, nil
		}
		if !record.SettlementDurable {
			if _, err := a.retryTaskSettlementDurability(taskAttemptKey{TaskID: id, Attempt: record.Attempt}); err != nil {
				return pending, fmt.Errorf("settle workflow descendant %q: %w", id, err)
			}
		}
	}
	current := a.taskRecordByTaskID(taskID)
	if current == nil {
		return pending, nil
	}
	cancelAttempt := current.Attempt
	if cancelAttempt == 0 {
		cancelAttempt = workflowTaskAttempt
	}
	state, err := a.workflowTaskStateForAttempt(ref, cancelAttempt, true)
	if err != nil {
		return workflow.TaskState{}, err
	}
	current = a.taskRecordByTaskID(taskID)
	if current == nil || current.Attempt != cancelAttempt {
		return pending, nil
	}
	return state, nil
}

func (a *MainAgent) workflowTaskTree(root string) []string {
	a.admissionMu.Lock()
	defer a.admissionMu.Unlock()
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	children := make(map[string][]string)
	for _, record := range a.subs.taskRecords {
		if record != nil && record.OwnerTaskID != "" {
			children[record.OwnerTaskID] = append(children[record.OwnerTaskID], record.TaskID)
		}
	}
	tree := []string{root}
	seen := map[string]bool{root: true}
	for i := 0; i < len(tree); i++ {
		for _, child := range children[tree[i]] {
			if !seen[child] {
				seen[child] = true
				tree = append(tree, child)
			}
		}
	}
	return tree
}

func workflowCancellationRoots(records map[string]*DurableTaskRecord, refs []workflow.TaskRef) map[string]bool {
	if len(refs) == 0 {
		return nil
	}
	roots := make(map[string]bool, len(refs))
	keys := make(map[string]bool)
	for _, ref := range refs {
		if ref.TaskID != "" {
			if record := records[ref.TaskID]; record != nil && record.Attempt == workflowTaskAttempt {
				roots[ref.TaskID] = true
			}
		} else if ref.SemanticKey != "" {
			keys[ref.SemanticKey] = true
		}
	}
	if len(keys) > 0 {
		for _, record := range records {
			if record != nil && record.Attempt == workflowTaskAttempt && record.OwnerAgentID == "" &&
				record.OwnerTaskID == "" && keys[record.SemanticTaskKey] {
				roots[record.TaskID] = true
			}
		}
	}
	return roots
}
