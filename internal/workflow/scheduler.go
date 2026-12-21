package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/schemaargs"
)

var (
	ErrCancellationPending = errors.New("workflow cancellation pending")
	ErrRunNotFound         = errors.New("workflow run not found")
)

// SemanticKeyPrefix marks the durable tasks a workflow admits. The full key is
// prefix + run ID + ":" + node ID + ":" + node attempt + ":" + agent.
const SemanticKeyPrefix = "chordwf:"

// SemanticKeyRunID returns the run that admitted a workflow task.
func SemanticKeyRunID(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, SemanticKeyPrefix)
	if !ok {
		return "", false
	}
	runID, _, ok := strings.Cut(rest, ":")
	return runID, ok && runID != ""
}

// Executor is the narrow runtime surface the scheduler needs. MainAgent
// implements it with the existing SubAgent admission, registry and settlement
// paths; no workflow code reaches into agent internals.
type Executor interface {
	// ResolveAgentSnapshot resolves a name against the same agent definitions
	// and delegation rules the Delegate tool uses, fingerprints the definition
	// so restore can detect a same-named replacement, and returns the effective
	// model pool used when pool is not explicitly named.
	ResolveAgentSnapshot(name, pool string) (AgentCapture, string, error)
	// FindTaskBySemanticKey looks up a durable task admitted for this exact
	// node attempt. It is the recovery half of the idempotency anchor.
	FindTaskBySemanticKey(key string) (taskID string, found bool)
	// StartTask admits one SubAgent. A repeated semantic key must return
	// Status "already_exists" with the original task_id.
	StartTask(ctx context.Context, req StartTaskRequest) (TaskHandle, error)
	// CancelTask requests cancellation. It returns a terminal state only after
	// shutdown is confirmed and the settlement is durable.
	CancelTask(taskID, reason string) (TaskState, error)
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
	TaskID      string
	SemanticKey string
	State       string
	NeedsResume bool
	Result      json.RawMessage
	Summary     string
}

type TaskRef struct {
	TaskID, SemanticKey string
}

// Engine owns run records and advances DAGs. It has no background goroutine:
// MainAgent calls Dispatch after a run starts and after every terminal event,
// so all scheduling decisions happen on the single agent event loop.
type Engine struct {
	mu          sync.Mutex
	sessionDir  string
	exec        Executor
	runs        map[string]*RunRecord
	active      map[string]*RunRecord
	runsLoadErr error
	progress    map[string]RunProgress
	serial      uint64
}

func NewEngine(sessionDir string, exec Executor) *Engine {
	return &Engine{sessionDir: sessionDir, exec: exec, runs: map[string]*RunRecord{}}
}

func (e *Engine) SetSessionDir(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessionDir, e.runs = dir, map[string]*RunRecord{}
	e.runsLoadErr = nil
	e.active = nil
	e.progress = nil
}

// RestoreRuns installs the session's run records or remembers their load error.
func (e *Engine) RestoreRuns(runs map[string]*RunRecord, err error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.runsLoadErr = err
	if err == nil {
		e.runs = make(map[string]*RunRecord, len(runs))
		e.active = nil
		e.progress = nil
		for id, run := range runs {
			e.runs[id] = run
			if !runTerminal(run.Status) {
				e.indexActiveRun(run)
				e.recordProgress(run)
			}
		}
	}
	return err
}

// CancellingTaskRefs returns the bound tasks and outstanding admission intents
// whose ownership must survive task-tree repair.
func CancellingTaskRefs(runs map[string]*RunRecord) []TaskRef {
	var refs []TaskRef
	for _, run := range runs {
		if run.Status != RunStatusCancelling {
			continue
		}
		for _, node := range run.Nodes {
			if !nodeTerminal(node.Status) && (node.TaskID != "" || node.SemanticKey != "") {
				refs = append(refs, nodeTaskRef(node))
			}
		}
	}
	return refs
}

func (e *Engine) CancellingTaskRefs() []TaskRef {
	e.mu.Lock()
	defer e.mu.Unlock()
	return CancellingTaskRefs(e.active)
}

func (e *Engine) indexActiveRun(run *RunRecord) {
	if runTerminal(run.Status) {
		delete(e.active, run.RunID)
		return
	}
	if e.active == nil {
		e.active = make(map[string]*RunRecord)
	}
	e.active[run.RunID] = run
}

func (e *Engine) activeRuns() []*RunRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Persist replaces records rather than changing the stored snapshots.
	return slices.SortedFunc(maps.Values(e.active), func(a, b *RunRecord) int {
		return strings.Compare(a.RunID, b.RunID)
	})
}

func nodeTaskRef(node *NodeRun) TaskRef {
	return TaskRef{TaskID: node.TaskID, SemanticKey: node.SemanticKey}
}

// Reconcile updates run records from durable task evidence without admitting
// or cancelling work. A failed observation blocks that run until the next
// reconciliation. An empty TaskID means an intent has no admitted task yet.
func (e *Engine) Reconcile(observe func(TaskRef) (TaskState, error)) map[string]error {
	var blocked map[string]error
	for _, stored := range e.activeRuns() {
		if stored.Status == RunStatusCancelling {
			continue
		}
		if err := e.reconcileRun(stored, observe); err != nil {
			if blocked == nil {
				blocked = make(map[string]error)
			}
			blocked[stored.RunID] = fmt.Errorf("reconcile workflow %s: %w", stored.RunID, err)
		}
	}
	return blocked
}

func (e *Engine) reconcileRun(stored *RunRecord, observe func(TaskRef) (TaskState, error)) error {
	run := stored
	for _, id := range slices.Sorted(maps.Keys(stored.Nodes)) {
		node := run.Nodes[id]
		if nodeTerminal(node.Status) || (node.TaskID == "" && (node.Status != NodeStatusDispatching || node.SemanticKey == "")) {
			continue
		}
		state, err := observe(nodeTaskRef(node))
		if err != nil {
			return fmt.Errorf("observe node %q: %w", id, err)
		}
		if state.TaskID == "" || !observedNodeChange(node, state) {
			continue
		}
		if run == stored {
			run = editRun(stored)
		}
		applyObservation(run, run.Nodes[id], state)
	}
	if run != stored {
		return e.persist(run)
	}
	return nil
}

// CreateRun takes a structurally validated definition, rechecks agent
// availability, and freezes the definition and inputs before dispatch.
func (e *Engine) CreateRun(def *Definition, inputs map[string]json.RawMessage) (string, error) {
	return e.createRun(def, inputs, "", nil)
}

// CreateRerun starts a new run of a finished, unsuccessful run. The rerun
// keeps the source's frozen definition and inputs; only the agents are
// resolved again, so a fixed role can take effect. Successful worker results
// of the source are reused node by node when nothing they depend on changed.
// The source record itself is never modified.
func (e *Engine) CreateRerun(sourceID string) (string, error) {
	e.mu.Lock()
	source := e.runs[sourceID]
	activeRerun := ""
	for _, run := range e.active {
		if run.SourceRunID == sourceID {
			activeRerun = run.RunID
			break
		}
	}
	e.mu.Unlock()
	if source == nil {
		return "", fmt.Errorf("%w: %q", ErrRunNotFound, sourceID)
	}
	switch {
	case rerunnable(source.Status):
	case source.Status == RunStatusSucceeded:
		return "", fmt.Errorf("workflow run %q succeeded; there is nothing to rerun", sourceID)
	default:
		return "", fmt.Errorf("workflow run %q is %s; wait for it to finish or cancel it before a rerun", sourceID, source.Status)
	}
	if activeRerun != "" {
		return "", fmt.Errorf("workflow run %q already has an unfinished rerun %q", sourceID, activeRerun)
	}
	// Definition keeps the user-requested model_pool. NodeRun.ModelPool is the
	// effective pool captured at admission and must not be fed back as an
	// explicit pool here: an omitted pool must resolve against the current
	// default for the new run.
	definition := cloneDefinition(source.Definition)
	return e.createRun(definition, source.Inputs, sourceID, reusableResults(source))
}

func rerunnable(status string) bool {
	switch status {
	case RunStatusFailed, RunStatusPartialFail, RunStatusCancelled:
		return true
	default:
		return false
	}
}

// RerunSources lists the runs worth offering for a rerun, most recently
// updated first: finished without success and not already rerun. A run that
// has a rerun is represented by the latest run of that chain.
func (e *Engine) RerunSources() []RunProgress {
	e.mu.Lock()
	defer e.mu.Unlock()
	rerun := make(map[string]bool)
	for _, run := range e.runs {
		if run.SourceRunID != "" {
			rerun[run.SourceRunID] = true
		}
	}
	runs := make([]*RunRecord, 0, len(e.runs))
	for _, run := range e.runs {
		if rerunnable(run.Status) && !rerun[run.RunID] {
			runs = append(runs, run)
		}
	}
	slices.SortFunc(runs, func(a, b *RunRecord) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.RunID, a.RunID)
	})
	out := make([]RunProgress, 0, len(runs))
	for _, run := range runs {
		out = append(out, runProgress(run))
	}
	return out
}

// reusableResults collects the source's successful worker results. A fan-out
// group has no worker of its own; it is collected again from its elements.
func reusableResults(source *RunRecord) map[string]ReusableResult {
	out := make(map[string]ReusableResult)
	for id, node := range source.Nodes {
		if node.Status != NodeStatusSucceeded {
			continue
		}
		if def := templateFor(source, node); def == nil || (node.TemplateID == "" && def.ForEach != nil) {
			continue
		}
		origin := NodeOrigin{RunID: source.RunID, NodeID: id, TaskID: node.TaskID}
		if node.ReusedFrom != nil {
			origin = *node.ReusedFrom
		}
		out[id] = ReusableResult{
			Input:     slices.Clone(node.Input),
			ModelPool: node.ModelPool,
			Agent:     source.Agents[node.Agent],
			Result:    slices.Clone(node.Result),
			Origin:    origin,
		}
	}
	return out
}

func (e *Engine) createRun(def *Definition, inputs map[string]json.RawMessage, sourceID string, reusable map[string]ReusableResult) (string, error) {
	if def == nil {
		return "", fmt.Errorf("workflow definition is nil")
	}
	runID := e.nextRunID()
	run := &RunRecord{
		RunID:       runID,
		Name:        def.Name,
		Definition:  cloneDefinition(def),
		Inputs:      cloneRawValues(inputs),
		Agents:      map[string]AgentCapture{},
		Status:      RunStatusRunning,
		Nodes:       map[string]*NodeRun{},
		SourceRunID: sourceID,
		Reusable:    reusable,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	for i := range def.Nodes {
		node := def.Nodes[i]
		capture, effectivePool, err := e.exec.ResolveAgentSnapshot(node.Agent, node.ModelPool)
		if err != nil {
			return "", fmt.Errorf("node %q: %w", node.ID, err)
		}
		run.Agents[node.Agent] = capture
		run.Nodes[node.ID] = &NodeRun{
			ID:        node.ID,
			Agent:     node.Agent,
			ModelPool: effectivePool,
			Status:    NodeStatusPending,
		}
	}
	if err := e.validateInputValues(run); err != nil {
		return "", err
	}
	if err := e.persist(run); err != nil {
		return "", err
	}
	return runID, nil
}

func (e *Engine) nextRunID() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.serial++
	return fmt.Sprintf("wf-%d-%d", time.Now().UnixNano(), e.serial)
}

// Dispatch starts all ready nodes up to the workflow's own parallel limit.
// A durable dispatch intent always reuses the same semantic key.
func (e *Engine) Dispatch(ctx context.Context, blocked map[string]error) error {
	var failures []error
	for _, stored := range e.activeRuns() {
		if blocked[stored.RunID] != nil {
			continue
		}
		var err error
		switch stored.Status {
		case RunStatusCancelling:
			err = e.Cancel(stored.RunID, stored.Reason)
		case RunStatusRunning:
			err = e.dispatchRun(ctx, stored)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("advance workflow %s: %w", stored.RunID, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) dispatchRun(ctx context.Context, stored *RunRecord) error {
	run := stored
	edit := func() {
		if run == stored {
			run = editRun(stored)
		}
	}
	active := 0
	for _, node := range run.Nodes {
		if node.Status == NodeStatusDispatching || node.Status == NodeStatusRunning || node.Status == NodeStatusNeedsResume {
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
				edit()
				group = run.Nodes[def.ID]
				if err := e.expand(run, def, group); err != nil {
					return err
				}
				if nodeTerminal(group.Status) {
					again = true
					continue
				}
				if err := e.persist(run); err != nil {
					return err
				}
			}
			count := 1
			if group.Status == NodeStatusExpanded {
				count = group.Count
			}
			for i := 0; i < count; i++ {
				n := group
				if group.Status == NodeStatusExpanded {
					n = run.Nodes[elementID(def.ID, i)]
				}
				resume := n.Status == NodeStatusDispatching
				if !resume && n.Status != NodeStatusPending {
					continue
				}
				_, reusable := run.Reusable[n.ID]
				// A false condition or a reused result needs no worker slot.
				if !resume && active >= limit && def.When == nil && !reusable {
					continue
				}
				edit()
				group = run.Nodes[def.ID]
				n = run.Nodes[n.ID]
				var err error
				if resume {
					err = e.admitNode(ctx, run, def, n, false)
				} else {
					var input json.RawMessage
					var settled bool
					input, settled, err = e.settleWithoutWorker(run, def, n)
					if err == nil && !settled {
						if active >= limit {
							continue
						}
						err = e.dispatchNode(ctx, run, def, n, input)
					}
				}
				if err != nil {
					return err
				}
				if nodeTerminal(n.Status) {
					again = true
					if resume {
						active--
					}
				} else if !resume {
					active++
				}
			}
			if group.Status == NodeStatusExpanded && groupReady(run, group) {
				edit()
				group = run.Nodes[def.ID]
				collect(run, group)
				if group.Status == NodeStatusFailed {
					propagateSkips(run)
				}
				if err := e.persist(run); err != nil {
					return err
				}
				again = true
			}
		}
	}
	return nil
}

// settleWithoutWorker finishes a ready node that needs no worker: a false
// condition, an input that cannot be built, or a rerun reusing the source
// result for the same input, model pool and agent. Otherwise it returns the
// encoded input for dispatch.
func (e *Engine) settleWithoutWorker(run *RunRecord, def Node, node *NodeRun) (json.RawMessage, bool, error) {
	if def.When != nil {
		v, err := sourceValue(run, node, *def.When)
		if err != nil {
			discardReusable(run, node.ID)
			return nil, true, e.failNode(run, node, fmt.Errorf("when: %w", err))
		}
		b, ok := v.(bool)
		if !ok {
			discardReusable(run, node.ID)
			return nil, true, e.failNode(run, node, fmt.Errorf("when requires a boolean"))
		}
		if !b {
			discardReusable(run, node.ID)
			node.Status = NodeStatusSkipped
			node.UpdatedAt = time.Now()
			propagateSkips(run)
			return nil, true, e.persist(run)
		}
	}
	input, err := buildNodeInput(run, def, node)
	if err != nil {
		discardReusable(run, node.ID)
		return nil, true, e.failNode(run, node, err)
	}
	encoded, err := jsonx.Marshal(input)
	if err != nil {
		discardReusable(run, node.ID)
		return nil, true, e.failNode(run, node, fmt.Errorf("encode node input: %w", err))
	}
	reuse, ok := run.Reusable[node.ID]
	if !ok {
		return encoded, false, nil
	}
	if reuse.ModelPool != node.ModelPool || reuse.Agent != run.Agents[node.Agent] || !bytes.Equal(reuse.Input, encoded) {
		discardReusable(run, node.ID)
		if err := e.persist(run); err != nil {
			return nil, false, err
		}
		return encoded, false, nil
	}
	origin := reuse.Origin
	discardReusable(run, node.ID)
	node.Status = NodeStatusSucceeded
	node.Input = encoded
	node.Result = slices.Clone(reuse.Result)
	node.ReusedFrom = &origin
	node.UpdatedAt = time.Now()
	return nil, true, e.persist(run)
}

func discardReusable(run *RunRecord, nodeID string) {
	if run == nil || len(run.Reusable) == 0 {
		return
	}
	delete(run.Reusable, nodeID)
	prefix := nodeID + "["
	for id := range run.Reusable {
		if strings.HasPrefix(id, prefix) {
			delete(run.Reusable, id)
		}
	}
}

// dispatchNode persists the intent before admission. If the process dies at
// any point afterwards, reconciliation either finds the task by semantic key
// or re-issues the same key, which the registry hard-dedupes.
func (e *Engine) dispatchNode(ctx context.Context, run *RunRecord, def Node, node *NodeRun, input json.RawMessage) error {
	node.Attempt++
	node.SemanticKey = fmt.Sprintf("%s%s:%s:%d:%s", SemanticKeyPrefix, run.RunID, node.ID, node.Attempt, node.Agent)
	node.Status = NodeStatusDispatching
	node.Input = input
	node.UpdatedAt = time.Now()
	return e.admitNode(ctx, run, def, node, true)
}

func (e *Engine) admitNode(ctx context.Context, run *RunRecord, def Node, node *NodeRun, newIntent bool) error {
	if !newIntent {
		if taskID, found := e.exec.FindTaskBySemanticKey(node.SemanticKey); found {
			node.TaskID, node.Status, node.UpdatedAt = taskID, NodeStatusRunning, time.Now()
			return e.persist(run)
		}
	}
	capture, _, err := e.exec.ResolveAgentSnapshot(def.Agent, node.ModelPool)
	if err != nil {
		return e.failNode(run, node, err)
	}
	if capture != run.Agents[def.Agent] {
		return e.failNode(run, node, fmt.Errorf("agent %q changed since workflow start", def.Agent))
	}
	if newIntent {
		if err := e.persist(run); err != nil {
			return err
		}
	}
	description := def.Prompt
	if len(node.Input) > 0 {
		description += "\n\nStructured input (JSON):\n" + string(jsonx.EscapeForPrompt(node.Input))
	}
	handle, err := e.exec.StartTask(ctx, StartTaskRequest{
		Description:  description,
		AgentType:    def.Agent,
		ModelPool:    node.ModelPool,
		SemanticKey:  node.SemanticKey,
		ResultSchema: slices.Clone(def.ResultSchema),
	})
	if err != nil {
		return e.failNode(run, node, fmt.Errorf("start task: %w", err))
	}
	switch handle.Status {
	case "started", "already_exists", "":
		if strings.TrimSpace(handle.TaskID) == "" {
			return e.failNode(run, node, fmt.Errorf("task admission returned no task_id"))
		}
		node.TaskID = handle.TaskID
		node.Status = NodeStatusRunning
	case "child_limit_reached", "awaiting_approval":
		// Admission has not committed. Keep the durable intent for the next wakeup.
		return nil
	default:
		return e.failNode(run, node, fmt.Errorf("task admission status %q: %s", handle.Status, handle.Message))
	}
	node.UpdatedAt = time.Now()
	return e.persist(run)
}

// findTask correlates either a committed binding or an outstanding admission
// intent. The latter covers a failed binding write even without a restart.
func (e *Engine) findTask(ref TaskRef) (*RunRecord, *NodeRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, run := range e.active {
		for _, node := range run.Nodes {
			if (ref.TaskID != "" && node.TaskID == ref.TaskID) ||
				(ref.SemanticKey != "" && node.Status == NodeStatusDispatching && node.TaskID == "" && node.SemanticKey == ref.SemanticKey) {
				return run, node
			}
		}
	}
	return nil, nil
}

func (e *Engine) AgentCaptureForTask(ref TaskRef) (AgentCapture, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runsLoadErr != nil {
		return AgentCapture{}, false, fmt.Errorf("load workflow role snapshot: %w", e.runsLoadErr)
	}
	for _, run := range e.runs {
		for _, node := range run.Nodes {
			if (ref.TaskID != "" && node.TaskID == ref.TaskID) ||
				(ref.SemanticKey != "" && node.TaskID == "" && node.Status == NodeStatusDispatching && node.SemanticKey == ref.SemanticKey) {
				return run.Agents[node.Agent], true, nil
			}
		}
	}
	return AgentCapture{}, false, nil
}

// WorkflowTaskRunID returns the run that owns a task admitted under a workflow
// semantic key. Only keys with SemanticKeyPrefix are looked up, so a failure
// to load workflow runs never affects other tasks. Identity comes from the
// run record: the key's run must hold a node bound to this task, or to this
// key while its admission has no task yet, so a user supplied key with the
// workflow prefix cannot impersonate a workflow task.
func (e *Engine) WorkflowTaskRunID(ref TaskRef) (string, bool, error) {
	runID, ok := SemanticKeyRunID(ref.SemanticKey)
	if !ok {
		return "", false, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runsLoadErr != nil {
		return "", false, fmt.Errorf("load workflow runs before resolving task identity: %w", e.runsLoadErr)
	}
	run := e.runs[runID]
	if run == nil {
		return "", false, nil
	}
	for _, node := range run.Nodes {
		if node == nil {
			continue
		}
		if ref.TaskID != "" && node.TaskID == ref.TaskID ||
			node.TaskID == "" && node.Status == NodeStatusDispatching && node.SemanticKey == ref.SemanticKey {
			return run.RunID, true, nil
		}
	}
	return "", false, nil
}

func (e *Engine) TracksTask(ref TaskRef) bool {
	_, node := e.findTask(ref)
	return node != nil && !nodeTerminal(node.Status)
}

func (e *Engine) ObserveTask(state TaskState) error {
	run, node := e.findTask(TaskRef{TaskID: state.TaskID, SemanticKey: state.SemanticKey})
	// Cancelling runs use the executor's cancellation observation, which
	// includes child tasks and can be pending after the node's own settlement.
	if node == nil || run.Status == RunStatusCancelling || nodeTerminal(node.Status) || !observedNodeChange(node, state) {
		return nil
	}
	edited := editRun(run)
	applyObservation(edited, edited.Nodes[node.ID], state)
	return e.persist(edited)
}

func observedNodeChange(node *NodeRun, state TaskState) bool {
	return node.TaskID == "" || terminalTaskState(state.State) ||
		state.NeedsResume && node.Status == NodeStatusRunning ||
		!state.NeedsResume && node.Status == NodeStatusNeedsResume
}

func applyObservation(run *RunRecord, node *NodeRun, state TaskState) {
	node.TaskID = state.TaskID
	node.UpdatedAt = time.Now()
	if terminalTaskState(state.State) {
		applyTerminal(run, node, state)
		return
	}
	if state.NeedsResume {
		node.Status = NodeStatusNeedsResume
	} else {
		node.Status = NodeStatusRunning
	}
}

func applyTerminal(run *RunRecord, node *NodeRun, state TaskState) {
	if state.State == "completed" {
		def := templateFor(run, node)
		if def != nil && len(def.ResultSchema) > 0 {
			schema, _, err := compileSchema(def.ResultSchema)
			if err != nil {
				node.Status = NodeStatusFailed
				node.Error = fmt.Sprintf("invalid result schema: %v", err)
				propagateSkips(run)
				return
			}
			violations, err := schemaargs.ValidateResult(state.Result, schema)
			if err != nil {
				node.Status = NodeStatusFailed
				node.Error = fmt.Sprintf("validate result: %v", err)
				propagateSkips(run)
				return
			}
			if len(violations) > 0 {
				node.Status = NodeStatusFailed
				node.Error = fmt.Sprintf("result violates schema: %s", violations[0].Message)
				propagateSkips(run)
				return
			}
		}
		node.Status = NodeStatusSucceeded
		node.Result = append(json.RawMessage(nil), state.Result...)
		node.Error = ""
	} else if state.State == "cancelled" {
		node.Status = NodeStatusCancelled
		node.Error = state.Summary
		propagateSkips(run)
	} else {
		node.Status = NodeStatusFailed
		node.Error = strings.TrimSpace(state.Summary)
		if node.Error == "" {
			node.Error = "worker ended with state " + state.State
		}
		propagateSkips(run)
	}
}

// propagateSkips marks every node whose dependency chain includes a failed
// node as skipped. Independent branches keep running.
func propagateSkips(run *RunRecord) {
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
					discardReusable(run, def.ID)
					node.Status = NodeStatusSkipped
					node.Error = "dependency " + dep + " did not succeed"
					node.UpdatedAt = time.Now()
					changed = true
					break
				}
			}
		}
	}
}

// Cancel requests that all outstanding workers stop. The run remains
// cancelling until every task has a durable terminal observation.
func (e *Engine) Cancel(runID, reason string) error {
	e.mu.Lock()
	source := e.runs[runID]
	if source == nil {
		e.mu.Unlock()
		return fmt.Errorf("unknown workflow run %q", runID)
	}
	run := editRun(source)
	e.mu.Unlock()

	if runTerminal(run.Status) {
		return nil
	}
	if run.Status != RunStatusCancelling {
		run.Status = RunStatusCancelling
		run.Reason = strings.TrimSpace(reason)
		if err := e.persist(run); err != nil {
			return err
		}
	}
	changed := false
	pending := false
	var failures []error
	for _, node := range run.Nodes {
		if nodeTerminal(node.Status) {
			continue
		}
		if node.TaskID == "" && node.SemanticKey != "" {
			taskID, _ := e.exec.FindTaskBySemanticKey(node.SemanticKey)
			if taskID != "" {
				node.TaskID = taskID
				changed = true
			}
		}
		if node.TaskID != "" {
			state, err := e.exec.CancelTask(node.TaskID, "workflow cancelled: "+run.Reason)
			if err != nil {
				failures = append(failures, fmt.Errorf("cancel node %q task: %w", node.ID, err))
				pending = true
				continue
			}
			if terminalTaskState(state.State) {
				state.TaskID = node.TaskID
				applyTerminal(run, node, state)
				node.UpdatedAt = time.Now()
				changed = true
			} else {
				pending = true
			}
			continue
		}
		node.Status = NodeStatusCancelled
		discardReusable(run, node.ID)
		node.Error = run.Reason
		node.UpdatedAt = time.Now()
		changed = true
	}
	if !pending && allNodesTerminal(run) {
		run.Status = RunStatusCancelled
		changed = true
	}
	if changed {
		if err := e.persist(run); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	if run.Status != RunStatusCancelled {
		return ErrCancellationPending
	}
	return nil
}

func allNodesTerminal(run *RunRecord) bool {
	for _, node := range run.Nodes {
		if !nodeTerminal(node.Status) {
			return false
		}
	}
	return true
}

// Snapshot returns a copy safe for TUI/headless readers.
func (e *Engine) Snapshot(runID string) *RunRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneRun(e.runs[runID])
}

func (e *Engine) persist(run *RunRecord) error {
	if run.Status == RunStatusRunning {
		recomputeRunStatus(run)
	}
	if runTerminal(run.Status) {
		// A terminal rerun can no longer make a reuse decision. Clear any
		// candidates that became unreachable (for example after a changed
		// for_each expansion) in the same atomic write as the terminal state.
		run.Reusable = nil
	}
	run.UpdatedAt = time.Now()
	if e.runsLoadErr != nil {
		return fmt.Errorf("load workflow runs before persisting: %w", e.runsLoadErr)
	}
	if err := SaveRun(e.sessionDir, run); err != nil {
		return fmt.Errorf("persist workflow run %q: %w", run.RunID, err)
	}
	committed := editRun(run)
	e.mu.Lock()
	e.runs[run.RunID] = committed
	e.indexActiveRun(committed)
	e.recordProgress(committed)
	e.mu.Unlock()
	return nil
}

func (e *Engine) failNode(run *RunRecord, node *NodeRun, err error) error {
	node.Status = NodeStatusFailed
	node.Error = err.Error()
	node.UpdatedAt = time.Now()
	propagateSkips(run)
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
	case NodeStatusSucceeded, NodeStatusFailed, NodeStatusSkipped, NodeStatusCancelled:
		return true
	default:
		return false
	}
}

func runTerminal(status string) bool {
	switch status {
	case RunStatusSucceeded, RunStatusPartialFail, RunStatusFailed, RunStatusCancelled:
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
		case NodeStatusFailed, NodeStatusCancelled:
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
