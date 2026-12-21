package workflow

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/privatefs"
)

// Run status values are deliberately distinct from SubAgent states: a run is
// a scheduling projection, not a second copy of a worker's lifecycle.
const (
	RunStatusRunning     = "running"
	RunStatusCancelling  = "cancelling"
	RunStatusSucceeded   = "succeeded"
	RunStatusPartialFail = "partial_failure"
	RunStatusFailed      = "failed"
	RunStatusCancelled   = "cancelled"
)

// Node status values describe scheduling decisions only. "running" means the
// node has a task_id, not that the worker is still alive.
const (
	NodeStatusPending     = "pending"
	NodeStatusDispatching = "dispatching"
	NodeStatusExpanded    = "expanded"
	NodeStatusRunning     = "running"
	NodeStatusNeedsResume = "needs_resume"
	NodeStatusSucceeded   = "succeeded"
	NodeStatusFailed      = "failed"
	NodeStatusSkipped     = "skipped"
	NodeStatusCancelled   = "cancelled"
)

// AgentCapture records the definition a node resolved to when the run
// started. Restore compares the fingerprint and blocks instead of silently
// swapping in a same-named agent with different behavior.
type AgentCapture struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Source      string `json:"source,omitempty"`
}

// NodeRun is one node's scheduling projection. Result is stored only after it
// has been validated against the node's schema; attempt is monotonic.
type NodeRun struct {
	ID          string          `json:"id"`
	Agent       string          `json:"agent"`
	ModelPool   string          `json:"model_pool,omitempty"`
	TemplateID  string          `json:"template_id,omitempty"`
	Item        json.RawMessage `json:"item,omitempty"`
	Count       int             `json:"count,omitempty"`
	Status      string          `json:"status"`
	Attempt     int             `json:"attempt,omitzero"`
	SemanticKey string          `json:"semantic_key,omitempty"`
	TaskID      string          `json:"task_id,omitempty"`
	Input       json.RawMessage `json:"input,omitzero"`
	Result      json.RawMessage `json:"result,omitzero"`
	Error       string          `json:"error,omitempty"`
	// ReusedFrom is set when the node adopted a source run's result instead
	// of starting a worker.
	ReusedFrom *NodeOrigin `json:"reused_from,omitzero"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// NodeOrigin names the worker that originally produced a reused result. A
// chain of reruns keeps pointing at the first producer.
type NodeOrigin struct {
	RunID  string `json:"run_id"`
	NodeID string `json:"node_id"`
	TaskID string `json:"task_id,omitempty"`
}

// ReusableResult is a successful worker result of the source run. A rerun
// adopts it only when the node's input, model pool and agent fingerprint are
// all unchanged, so a changed upstream result or role always runs again.
type ReusableResult struct {
	Input     json.RawMessage `json:"input,omitzero"`
	ModelPool string          `json:"model_pool,omitempty"`
	Agent     AgentCapture    `json:"agent"`
	Result    json.RawMessage `json:"result,omitzero"`
	Origin    NodeOrigin      `json:"origin"`
}

// RunRecord is the durable scheduling state for one workflow invocation. It
// lives in session-owned state and is never written to .chord/workflows/.
type RunRecord struct {
	RunID      string                     `json:"run_id"`
	Name       string                     `json:"name"`
	Definition *Definition                `json:"definition"`
	Inputs     map[string]json.RawMessage `json:"inputs,omitempty"`
	Agents     map[string]AgentCapture    `json:"agents,omitempty"`
	Status     string                     `json:"status"`
	Nodes      map[string]*NodeRun        `json:"nodes"`
	// SourceRunID and Reusable are set on a rerun. Reusable is copied from the
	// source when the rerun is created, so restore never reads the source.
	SourceRunID string                    `json:"source_run_id,omitempty"`
	Reusable    map[string]ReusableResult `json:"reusable,omitempty"`
	Reason      string                    `json:"reason,omitempty"`
	CreatedAt   time.Time                 `json:"created_at"`
	UpdatedAt   time.Time                 `json:"updated_at"`
}

const workflowRunsDir = "workflows/runs"

// LoadRuns reads the run records. A missing directory is an empty store; a
// corrupt record degrades only this slice of coordination state, matching the
// restore behavior of the task registry and settlement journal.
func LoadRuns(sessionDir string) (map[string]*RunRecord, error) {
	runs := make(map[string]*RunRecord)
	root, err := os.OpenRoot(strings.TrimSpace(sessionDir))
	if err != nil {
		if os.IsNotExist(err) {
			return runs, nil
		}
		return nil, fmt.Errorf("open workflow session directory: %w", err)
	}
	defer root.Close()
	dir, err := root.OpenRoot(filepath.FromSlash(workflowRunsDir))
	if err != nil {
		if os.IsNotExist(err) {
			return runs, nil
		}
		return nil, fmt.Errorf("open workflow runs directory: %w", err)
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("list workflow runs: %w", err)
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("workflow record %q is not a regular file", entry.Name())
		}
		data, err := dir.ReadFile(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read workflow run %q: %w", id, err)
		}
		var run *RunRecord
		if err := json.Unmarshal(data, &run); err != nil {
			return nil, fmt.Errorf("decode workflow run %q: %w", id, err)
		}
		if err := validateRestoredRun(id, run); err != nil {
			return nil, fmt.Errorf("restore workflow run %q: %w", id, err)
		}
		runs[id] = run
	}
	return runs, nil
}

func validateRestoredRun(id string, run *RunRecord) error {
	if run == nil {
		return fmt.Errorf("record is null")
	}
	if id == "" || run.RunID != id {
		return fmt.Errorf("run_id %q does not match its file name", run.RunID)
	}
	if run.Definition == nil {
		return fmt.Errorf("no definition")
	}
	if run.Nodes == nil {
		return fmt.Errorf("no nodes")
	}
	for nodeID, node := range run.Nodes {
		if node == nil || node.ID != nodeID || node.Count < 0 || node.Count > MaxNodesCap {
			return fmt.Errorf("invalid node %q", nodeID)
		}
		// Disk indentation must not change a reissued admission payload.
		if len(node.Input) > 0 {
			input, err := jsonx.Marshal(node.Input)
			if err != nil {
				return fmt.Errorf("restore input for node %q: %w", nodeID, err)
			}
			node.Input = input
		}
		if node.Status == NodeStatusExpanded {
			for i := range node.Count {
				if run.Nodes[elementID(nodeID, i)] == nil {
					return fmt.Errorf("missing expanded node %s[%d]", nodeID, i)
				}
			}
		}
	}
	for nodeID, reuse := range run.Reusable {
		// Reuse compares encoded inputs byte for byte.
		if len(reuse.Input) > 0 {
			input, err := jsonx.Marshal(reuse.Input)
			if err != nil {
				return fmt.Errorf("restore reusable input for node %q: %w", nodeID, err)
			}
			reuse.Input = input
			run.Reusable[nodeID] = reuse
		}
	}
	for i := range run.Definition.Nodes {
		node := &run.Definition.Nodes[i]
		if run.Nodes[node.ID] == nil {
			return fmt.Errorf("missing node %q", node.ID)
		}
		if len(node.ResultSchema) > 0 {
			schema, err := jsonx.Marshal(node.ResultSchema)
			if err != nil {
				return fmt.Errorf("restore result schema for node %q: %w", node.ID, err)
			}
			node.ResultSchema = schema
		}
	}
	return nil
}

// SaveRun atomically replaces only this run's record. The caller owns serialization.
func SaveRun(sessionDir string, run *RunRecord) error {
	name := run.RunID + ".json"
	if run.RunID == "" || !filepath.IsLocal(name) || strings.ContainsAny(run.RunID, `/\`) {
		return fmt.Errorf("invalid workflow run_id %q", run.RunID)
	}
	root := strings.TrimSpace(sessionDir)
	path := filepath.Join(root, workflowRunsDir, name)
	data, err := jsonx.MarshalIndent(run, "", "  ")
	if err != nil {
		return fmt.Errorf("encode workflow run %q: %w", run.RunID, err)
	}
	data = append(data, '\n')
	return privatefs.WriteFileAtomic(root, path, data)
}

func cloneRun(in *RunRecord) *RunRecord {
	if in == nil {
		return nil
	}
	out := editRun(in)
	out.Definition = cloneDefinition(in.Definition)
	out.Inputs = cloneRawValues(in.Inputs)
	out.Agents = maps.Clone(in.Agents)
	for id, reuse := range out.Reusable {
		reuse.Input = slices.Clone(reuse.Input)
		reuse.Result = slices.Clone(reuse.Result)
		out.Reusable[id] = reuse
	}
	for _, node := range out.Nodes {
		node.Item = slices.Clone(node.Item)
		node.Input = slices.Clone(node.Input)
		node.Result = slices.Clone(node.Result)
		if node.ReusedFrom != nil {
			origin := *node.ReusedFrom
			node.ReusedFrom = &origin
		}
	}
	return out
}

// Internal edits replace byte values rather than mutating their buffers.
// The frozen definition, inputs and agent captures never change. Reuse
// candidates are copy-on-write because scheduling consumes them.
func editRun(in *RunRecord) *RunRecord {
	out := *in
	out.Nodes = make(map[string]*NodeRun, len(in.Nodes))
	for k, v := range in.Nodes {
		node := *v
		out.Nodes[k] = &node
	}
	out.Reusable = maps.Clone(in.Reusable)
	return &out
}

func cloneRawValues(values map[string]json.RawMessage) map[string]json.RawMessage {
	out := maps.Clone(values)
	for key, raw := range out {
		out[key] = slices.Clone(raw)
	}
	return out
}

func cloneDefinition(in *Definition) *Definition {
	if in == nil {
		return nil
	}
	out := *in
	out.Inputs = cloneRawValues(in.Inputs)
	out.Nodes = slices.Clone(in.Nodes)
	for i := range out.Nodes {
		node := &out.Nodes[i]
		node.DependsOn = slices.Clone(node.DependsOn)
		node.Input = maps.Clone(node.Input)
		node.ResultSchema = slices.Clone(node.ResultSchema)
		if node.ForEach != nil {
			value := *node.ForEach
			node.ForEach = &value
		}
		if node.When != nil {
			value := *node.When
			node.When = &value
		}
	}
	return &out
}
