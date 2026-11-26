package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/schemaargs"
)

// Executor is the narrow runtime surface the scheduler needs. MainAgent
// implements it with the existing SubAgent admission, registry and settlement
// paths; no workflow code reaches into agent internals.
type Executor interface {
	// ResolveAgentSnapshot resolves a name against the same agent definitions
	// and delegation rules the Delegate tool uses, and fingerprints the
	// definition so restore can detect a same-named replacement.
	ResolveAgentSnapshot(name, pool string) (AgentCapture, error)
	// FindTaskBySemanticKey looks up a durable task admitted for this exact
	// node attempt. It is the recovery half of the idempotency anchor.
	FindTaskBySemanticKey(key string) (taskID string, found bool)
	// StartTask admits one SubAgent. A repeated semantic key must return
	// Status "already_exists" with the original task_id.
	StartTask(ctx context.Context, req StartTaskRequest) (TaskHandle, error)
	// CancelTask stops a started worker through the existing cancel path.
	CancelTask(taskID, reason string) error
}

type StartTaskRequest struct {
	Description  string
	AgentType    string
	ModelPool    string
	SemanticKey  string
	ResultSchema json.RawMessage
}

type TaskHandle struct {
	TaskID  string
	Status  string
	Message string
}

// TaskState is the durable observation MainAgent supplies during restore.
// Result is already resolved from either the inline result or result_ref.
type TaskState struct {
	TaskID  string
	State   string // running, completed, failed, cancelled
	Result  json.RawMessage
	Summary string
}

// Engine owns run records and advances DAGs. It has no background goroutine:
// MainAgent calls Dispatch after a run starts and after every terminal event,
// so all scheduling decisions happen on the single agent event loop.
type Engine struct {
	mu         sync.Mutex
	sessionDir string
	exec       Executor
	runs       map[string]*RunRecord
	serial     uint64
}

func NewEngine(sessionDir string, exec Executor) *Engine {
	return &Engine{sessionDir: sessionDir, exec: exec, runs: map[string]*RunRecord{}}
}

func (e *Engine) SetSessionDir(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessionDir, e.runs = dir, map[string]*RunRecord{}
}

// LoadRuns restores run records from session-owned state. A load failure
// leaves the engine empty and is reported so the caller can degrade loudly.
func (e *Engine) LoadRuns() error {
	runs, err := LoadRuns(e.sessionDir)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.runs = runs
	return nil
}

// Restore reconciles every nonterminal run with durable task observations.
// It adopts tasks admitted before a crash, applies terminal outcomes that
// landed after the run write, and then dispatches newly ready nodes.
func (e *Engine) Restore(ctx context.Context, states map[string]TaskState) error {
	e.mu.Lock()
	runs := cloneRuns(e.runs)
	e.mu.Unlock()

	for _, run := range runs {
		if run.Status == RunStatusCancelling {
			if err := e.Cancel(run.RunID, run.Reason); err != nil {
				return err
			}
			continue
		}
		if runTerminal(run.Status) {
			continue
		}
		changed := false
		var resume []struct {
			def  Node
			node *NodeRun
		}
		for _, node := range run.Nodes {
			if node == nil || nodeTerminal(node.Status) {
				continue
			}
			if node.Status == NodeStatusDispatching && node.SemanticKey != "" && node.TaskID == "" {
				if taskID, ok := e.exec.FindTaskBySemanticKey(node.SemanticKey); ok {
					// Intent was persisted and admission succeeded before the
					// crash: adopt the existing task instead of starting again.
					node.TaskID = taskID
					node.Status = NodeStatusRunning
					changed = true
				} else {
					// Intent was persisted but admission never landed. Reissue
					// the exact same key so the registry dedupes any task that
					// a late writer may have admitted in the meantime.
					def := templateFor(run, node)
					if def == nil {
						return fmt.Errorf("restore run %q: node %q has no template", run.RunID, node.ID)
					}
					resume = append(resume, struct {
						def  Node
						node *NodeRun
					}{def: *def, node: node})
				}
			}
			if node.TaskID == "" {
				continue
			}
			if state, ok := states[node.TaskID]; ok && terminalTaskState(state.State) {
				if err := e.applyTerminal(run, node, state); err != nil {
					return err
				}
				changed = true
			}
		}
		if changed {
			recomputeRunStatus(run)
			if err := e.persist(run); err != nil {
				return err
			}
		}
		for _, item := range resume {
			if err := e.resumeDispatch(ctx, run, item.def, item.node); err != nil {
				return err
			}
		}
	}
	return e.Dispatch(ctx)
}

// Start validates inputs, freezes the definition, persists the run, and
// dispatches any ready nodes. No worker is admitted before the run record is
// durable.
func (e *Engine) Start(ctx context.Context, def *Definition, inputs map[string]json.RawMessage) (*RunRecord, error) {
	if def == nil {
		return nil, fmt.Errorf("workflow definition is nil")
	}
	runID := e.nextRunID(def.Name)
	run := &RunRecord{
		RunID:      runID,
		Name:       def.Name,
		Definition: def,
		Inputs:     inputs,
		Agents:     map[string]AgentCapture{},
		Status:     RunStatusRunning,
		Nodes:      map[string]*NodeRun{},
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}
	for i := range def.Nodes {
		node := def.Nodes[i]
		capture, err := e.exec.ResolveAgentSnapshot(node.Agent, node.ModelPool)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", node.ID, err)
		}
		run.Agents[node.Agent] = capture
		run.Nodes[node.ID] = &NodeRun{
			ID:        node.ID,
			Agent:     node.Agent,
			ModelPool: node.ModelPool,
			Status:    NodeStatusPending,
		}
	}
	if err := e.validateInputValues(run); err != nil {
		return nil, err
	}
	if err := e.persist(run); err != nil {
		return nil, err
	}
	if err := e.Dispatch(ctx); err != nil {
		return nil, err
	}
	return e.Snapshot(runID), nil
}

func (e *Engine) nextRunID(name string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.serial++
	return fmt.Sprintf("wf-%d-%d", time.Now().UnixNano(), e.serial)
}

// Dispatch starts all ready nodes up to the workflow's own parallel limit.
// It is idempotent: a node already dispatching/running is never re-admitted.
func (e *Engine) Dispatch(ctx context.Context) error {
	e.mu.Lock()
	ids := make([]string, 0, len(e.runs))
	for id := range e.runs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	runs := make([]*RunRecord, 0, len(ids))
	for _, id := range ids {
		runs = append(runs, cloneRun(e.runs[id]))
	}
	e.mu.Unlock()

	for _, run := range runs {
		if run.Status != RunStatusRunning {
			continue
		}
		active := 0
		for _, node := range run.Nodes {
			if node.Status == NodeStatusDispatching || node.Status == NodeStatusRunning {
				active++
			}
		}
		limit := run.Definition.Limits.effectiveMaxParallel()
		// A zero-worker transition (empty group or false condition) can
		// unblock an earlier template in a non-topologically ordered plan.
		for again := true; again; {
			again = false
			for _, def := range run.Definition.Nodes {
				group := run.Nodes[def.ID]
				if group == nil || nodeTerminal(group.Status) || !depsSucceeded(run, def.DependsOn) {
					continue
				}
				if def.ForEach != nil && group.Status == NodeStatusPending {
					if err := e.expand(run, def, group); err != nil {
						return err
					}
					if nodeTerminal(group.Status) {
						continue
					}
				}
				count := 1
				if group.Status == NodeStatusExpanded {
					count = group.Count
				}
				for i := 0; i < count && active < limit; i++ {
					n := group
					if group.Status == NodeStatusExpanded {
						n = run.Nodes[elementID(def.ID, i)]
					}
					if n.Status != NodeStatusPending {
						continue
					}
					if err := e.dispatchNode(ctx, run, def, n); err != nil {
						return err
					}
					if n.Status == NodeStatusRunning {
						active++
					}
				}
				if group.Status == NodeStatusExpanded && collect(run, group) {
					if group.Status == NodeStatusFailed {
						if err := e.propagateSkips(run, group); err != nil {
							return err
						}
					}
					again = true
				}
			}
		}
		recomputeRunStatus(run)
		if err := e.persist(run); err != nil {
			return err
		}
	}
	return nil
}

// resumeDispatch retries a dispatch whose intent was persisted but whose task
// was never found. It reuses the recorded semantic key and attempt so a task
// admitted by a late writer is adopted rather than duplicated.
func (e *Engine) resumeDispatch(ctx context.Context, run *RunRecord, def Node, node *NodeRun) error {
	if node.SemanticKey == "" {
		node.Status = NodeStatusPending
		return e.persist(run)
	}
	return e.admitNode(ctx, run, def, node)
}

// dispatchNode persists the intent before admission. If the process dies at
// any point afterwards, Restore either finds the admitted task by semantic key
// or re-issues the same key, which the registry hard-dedupes.
func (e *Engine) dispatchNode(ctx context.Context, run *RunRecord, def Node, node *NodeRun) error {
	if def.When != nil {
		v, err := sourceValue(run, node, *def.When)
		if err != nil {
			return e.failNode(run, node, fmt.Errorf("when: %w", err))
		}
		b, ok := v.(bool)
		if !ok {
			return e.failNode(run, node, fmt.Errorf("when requires a boolean"))
		}
		if !b {
			node.Status = NodeStatusSkipped
			node.UpdatedAt = time.Now()
			return e.propagateSkips(run, node)
		}
	}
	node.Attempt++
	node.SemanticKey = fmt.Sprintf("chordwf:%s:%s:%d:%s", run.RunID, node.ID, node.Attempt, node.Agent)
	node.Status = NodeStatusDispatching
	node.UpdatedAt = time.Now()
	if err := e.persist(run); err != nil {
		node.Status = NodeStatusPending
		node.Attempt--
		node.SemanticKey = ""
		return err
	}

	return e.admitNode(ctx, run, def, node)
}

func (e *Engine) admitNode(ctx context.Context, run *RunRecord, def Node, node *NodeRun) error {
	capture, err := e.exec.ResolveAgentSnapshot(def.Agent, node.ModelPool)
	if err != nil {
		return e.failNode(run, node, err)
	}
	if capture != run.Agents[def.Agent] {
		return e.failNode(run, node, fmt.Errorf("agent %q changed since workflow start", def.Agent))
	}
	input, err := buildNodeInput(run, def, node)
	if err != nil {
		return e.failNode(run, node, err)
	}
	encoded, err := jsonx.Marshal(input)
	if err != nil {
		return e.failNode(run, node, fmt.Errorf("encode node input: %w", err))
	}
	node.Input = encoded
	description := def.Prompt
	if len(node.Input) > 0 {
		description += "\n\nStructured input (JSON):\n" + string(jsonx.EscapeForPrompt(node.Input))
	}
	if err := e.persist(run); err != nil {
		return err
	}

	handle, err := e.exec.StartTask(ctx, StartTaskRequest{
		Description:  description,
		AgentType:    def.Agent,
		ModelPool:    node.ModelPool,
		SemanticKey:  node.SemanticKey,
		ResultSchema: def.ResultSchema,
	})
	if err != nil {
		return e.failNode(run, node, fmt.Errorf("start task: %w", err))
	}
	switch handle.Status {
	case "already_exists":
		node.TaskID = handle.TaskID
		node.Status = NodeStatusRunning
	case "started", "":
		if strings.TrimSpace(handle.TaskID) == "" {
			return e.failNode(run, node, fmt.Errorf("task admission returned no task_id"))
		}
		node.TaskID = handle.TaskID
		node.Status = NodeStatusRunning
	case "child_limit_reached", "awaiting_approval":
		// Capacity is a scheduling decision, not a node failure: keep the node
		// pending and try again on the next Dispatch.
		node.Status = NodeStatusPending
		node.Attempt--
		node.SemanticKey = ""
		node.Input = nil
		return e.persist(run)
	default:
		return e.failNode(run, node, fmt.Errorf("task admission status %q: %s", handle.Status, handle.Message))
	}
	node.UpdatedAt = time.Now()
	return e.persist(run)
}

// OnTaskTerminal applies a settlement observation. Duplicate notifications for
// an already terminal node are ignored; a worker's self-report never replaces
// the durable settlement.
func (e *Engine) OnTaskTerminal(ctx context.Context, taskID string, state TaskState) error {
	e.mu.Lock()
	runID, nodeID := "", ""
	for id, run := range e.runs {
		for nodeKey, node := range run.Nodes {
			if node.TaskID == taskID {
				runID, nodeID = id, nodeKey
				break
			}
		}
		if runID != "" {
			break
		}
	}
	run := e.runs[runID]
	e.mu.Unlock()
	if !terminalTaskState(state.State) {
		return nil
	}
	if run == nil || nodeID == "" {
		return e.Dispatch(ctx)
	}
	cloned := cloneRun(run)
	node := cloned.Nodes[nodeID]
	if node == nil || nodeTerminal(node.Status) {
		return e.Dispatch(ctx)
	}
	if err := e.applyTerminal(cloned, node, state); err != nil {
		return err
	}
	if cloned.Status != RunStatusCancelling {
		recomputeRunStatus(cloned)
	}
	if err := e.persist(cloned); err != nil {
		return err
	}
	return e.Dispatch(ctx)
}

func (e *Engine) applyTerminal(run *RunRecord, node *NodeRun, state TaskState) error {
	if state.State == "completed" {
		def := templateFor(run, node)
		if def != nil && len(def.ResultSchema) > 0 {
			schema, _, err := compileSchema(def.ResultSchema)
			if err != nil {
				node.Status = NodeStatusFailed
				node.Error = fmt.Sprintf("invalid result schema: %v", err)
				return e.propagateSkips(run, node)
			}
			violations, err := schemaargs.ValidateResult(state.Result, schema)
			if err != nil {
				node.Status = NodeStatusFailed
				node.Error = fmt.Sprintf("validate result: %v", err)
				return e.propagateSkips(run, node)
			}
			if len(violations) > 0 {
				node.Status = NodeStatusFailed
				node.Error = fmt.Sprintf("result violates schema: %s", violations[0].Message)
				return e.propagateSkips(run, node)
			}
		}
		node.Status = NodeStatusSucceeded
		node.Result = append(json.RawMessage(nil), state.Result...)
		node.Error = ""
	} else {
		node.Status = NodeStatusFailed
		if state.State == "cancelled" {
			node.Status = NodeStatusCancelled
		}
		node.Error = strings.TrimSpace(state.Summary)
		if node.Error == "" {
			node.Error = "worker ended with state " + state.State
		}
		return e.propagateSkips(run, node)
	}
	node.UpdatedAt = time.Now()
	return nil
}

// propagateSkips marks every node whose dependency chain includes a failed
// node as skipped. Independent branches keep running.
func (e *Engine) propagateSkips(run *RunRecord, failed *NodeRun) error {
	changed := true
	for changed {
		changed = false
		for _, def := range run.Definition.Nodes {
			node := run.Nodes[def.ID]
			if node == nil || node.Status != NodeStatusPending {
				continue
			}
			for _, dep := range def.DependsOn {
				parent := run.Nodes[dep]
				if parent != nil && (parent.Status == NodeStatusFailed || parent.Status == NodeStatusCancelled || parent.Status == NodeStatusSkipped) {
					node.Status = NodeStatusSkipped
					node.Error = "dependency " + dep + " did not succeed"
					node.UpdatedAt = time.Now()
					changed = true
					break
				}
			}
		}
	}
	return nil
}

// Cancel stops all outstanding workers and marks the run cancelled. Nodes
// already terminal keep their observed status; no worker self-report is
// allowed to flip a cancelled run back to success.
func (e *Engine) Cancel(runID, reason string) error {
	e.mu.Lock()
	source := e.runs[runID]
	if source == nil {
		e.mu.Unlock()
		return fmt.Errorf("unknown workflow run %q", runID)
	}
	run := cloneRun(source)
	e.mu.Unlock()

	if runTerminal(run.Status) {
		return nil
	}
	run.Status = RunStatusCancelling
	run.Reason = strings.TrimSpace(reason)
	run.UpdatedAt = time.Now()
	if err := e.persist(run); err != nil {
		return err
	}
	for _, node := range run.Nodes {
		if nodeTerminal(node.Status) {
			continue
		}
		if node.TaskID == "" && node.SemanticKey != "" {
			node.TaskID, _ = e.exec.FindTaskBySemanticKey(node.SemanticKey)
		}
		if node.TaskID != "" {
			if err := e.exec.CancelTask(node.TaskID, "workflow cancelled: "+run.Reason); err != nil {
				return fmt.Errorf("cancel node %q task: %w", node.ID, err)
			}
		}
		node.Status = NodeStatusCancelled
		node.Error = run.Reason
		node.UpdatedAt = time.Now()
	}
	run.Status = RunStatusCancelled
	return e.persist(run)
}

// Snapshot returns a copy safe for TUI/headless readers.
func (e *Engine) Snapshot(runID string) *RunRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneRun(e.runs[runID])
}

func (e *Engine) Snapshots() []*RunRecord {
	e.mu.Lock()
	ids := make([]string, 0, len(e.runs))
	for id := range e.runs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]*RunRecord, 0, len(ids))
	for _, id := range ids {
		out = append(out, cloneRun(e.runs[id]))
	}
	e.mu.Unlock()
	return out
}

func (e *Engine) persist(run *RunRecord) error {
	run.UpdatedAt = time.Now()
	e.mu.Lock()
	next := cloneRuns(e.runs)
	next[run.RunID] = cloneRun(run)
	err := SaveRuns(e.sessionDir, next)
	if err == nil {
		e.runs[run.RunID] = cloneRun(run)
	}
	e.mu.Unlock()
	return err
}

func (e *Engine) failNode(run *RunRecord, node *NodeRun, err error) error {
	node.Status = NodeStatusFailed
	node.Error = err.Error()
	node.UpdatedAt = time.Now()
	if propErr := e.propagateSkips(run, node); propErr != nil {
		return propErr
	}
	return e.persist(run)
}

func (e *Engine) validateInputValues(run *RunRecord) error {
	for name, raw := range run.Inputs {
		if _, ok := run.Definition.Inputs[name]; !ok {
			return fmt.Errorf("unknown workflow input %q", name)
		}
		// Workflow inputs may be arrays or scalars, while the shared result
		// contract only accepts top-level objects. Wrap both sides in a
		// single-property object so the same validator applies.
		wrapper, err := jsonx.Marshal(map[string]any{
			"type":       "object",
			"properties": map[string]any{name: json.RawMessage(run.Definition.Inputs[name])},
			"required":   []string{name},
		})
		if err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
		schema, _, err := compileSchema(wrapper)
		if err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
		value, err := jsonx.Marshal(map[string]any{name: json.RawMessage(raw)})
		if err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
		violations, err := schemaargs.ValidateResult(value, schema)
		if err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
		if len(violations) > 0 {
			return fmt.Errorf("workflow input %q: %s", name, violations[0].Message)
		}
	}
	for name := range run.Definition.Inputs {
		if _, ok := run.Inputs[name]; !ok {
			return fmt.Errorf("workflow input %q is required", name)
		}
	}
	return nil
}

func buildNodeInput(run *RunRecord, def Node, node *NodeRun) (map[string]any, error) {
	out := make(map[string]any, len(def.Input))
	if node.TemplateID != "" {
		out["item"] = node.Item
	}
	for key, src := range def.Input {
		value, err := sourceValue(run, node, src)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", key, err)
		}
		out[key] = value
	}
	return out, nil
}

func depsSucceeded(run *RunRecord, deps []string) bool {
	for _, dep := range deps {
		node := run.Nodes[dep]
		if node == nil || node.Status != NodeStatusSucceeded {
			return false
		}
	}
	return true
}

func nodeTerminal(status string) bool {
	switch status {
	case NodeStatusSucceeded, NodeStatusFailed, NodeStatusSkipped, NodeStatusCancelled, NodeStatusUnknown:
		return true
	default:
		return false
	}
}

func runTerminal(status string) bool {
	switch status {
	case RunStatusSucceeded, RunStatusPartialFail, RunStatusFailed, RunStatusCancelled, RunStatusUnknown:
		return true
	default:
		return false
	}
}

func terminalTaskState(state string) bool {
	switch strings.TrimSpace(state) {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func recomputeRunStatus(run *RunRecord) {
	allDone, anySucceeded, anyFailed := true, false, false
	for _, node := range run.Nodes {
		if !nodeTerminal(node.Status) {
			allDone = false
			continue
		}
		switch node.Status {
		case NodeStatusSucceeded:
			anySucceeded = true
		case NodeStatusFailed, NodeStatusCancelled, NodeStatusUnknown:
			anyFailed = true
		}
	}
	if !allDone {
		run.Status = RunStatusRunning
		return
	}
	if anyFailed && anySucceeded {
		run.Status = RunStatusPartialFail
		return
	}
	if anyFailed {
		run.Status = RunStatusFailed
		return
	}
	run.Status = RunStatusSucceeded
}
