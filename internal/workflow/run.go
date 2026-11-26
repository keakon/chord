package workflow

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	RunStatusUnknown     = "unknown"
)

// Node status values describe scheduling decisions only. "running" means the
// node has a task_id, not that the worker is still alive.
const (
	NodeStatusPending     = "pending"
	NodeStatusDispatching = "dispatching"
	NodeStatusExpanded    = "expanded"
	NodeStatusRunning     = "running"
	NodeStatusSucceeded   = "succeeded"
	NodeStatusFailed      = "failed"
	NodeStatusSkipped     = "skipped"
	NodeStatusCancelled   = "cancelled"
	NodeStatusUnknown     = "unknown"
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
	UpdatedAt   time.Time       `json:"updated_at"`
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
	Reason     string                     `json:"reason,omitempty"`
	CreatedAt  time.Time                  `json:"created_at"`
	UpdatedAt  time.Time                  `json:"updated_at"`
}

func workflowRunsPath(sessionDir string) string {
	return filepath.Join(strings.TrimSpace(sessionDir), "workflows", "runs.json")
}

// LoadRuns reads the run index. A missing file is an empty store; a corrupt
// file degrades only this slice of coordination state, matching the restore
// behavior of the task registry and settlement journal.
func LoadRuns(sessionDir string) (map[string]*RunRecord, error) {
	path := workflowRunsPath(sessionDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]*RunRecord{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]*RunRecord{}, nil
	}
	var runs map[string]*RunRecord
	if err := json.Unmarshal(data, &runs); err != nil {
		return nil, fmt.Errorf("decode workflow runs: %w", err)
	}
	if runs == nil {
		runs = map[string]*RunRecord{}
	}
	for id, run := range runs {
		if run == nil {
			return nil, fmt.Errorf("validate workflow runs: run %q is null", id)
		}
		if id == "" || run.RunID != id {
			return nil, fmt.Errorf("validate workflow runs: run key %q does not match run_id %q", id, run.RunID)
		}
		if run.Definition == nil {
			return nil, fmt.Errorf("validate workflow runs: run %q has no definition", id)
		}
		if run.Nodes == nil {
			return nil, fmt.Errorf("validate workflow runs: run %q has no nodes", id)
		}
		for nodeID, node := range run.Nodes {
			if node == nil || node.ID != nodeID || node.Count < 0 || node.Count > MaxNodesCap {
				return nil, fmt.Errorf("validate workflow runs: run %q has invalid node %q", id, nodeID)
			}
			if node.Status == NodeStatusExpanded {
				for i := 0; i < node.Count; i++ {
					if run.Nodes[fmt.Sprintf("%s[%d]", nodeID, i)] == nil {
						return nil, fmt.Errorf("validate workflow runs: run %q is missing expanded node %s[%d]", id, nodeID, i)
					}
				}
			}
		}
		for _, node := range run.Definition.Nodes {
			if run.Nodes[node.ID] == nil {
				return nil, fmt.Errorf("validate workflow runs: run %q is missing node %q", id, node.ID)
			}
		}
	}
	return runs, nil
}

// SaveRuns atomically replaces the run index. Callers must pass a cloned map;
// the engine serializes writes so two runs cannot overwrite each other.
func SaveRuns(sessionDir string, runs map[string]*RunRecord) error {
	path := workflowRunsPath(sessionDir)
	data, err := jsonx.MarshalIndent(runs, "", "  ")
	if err != nil {
		return fmt.Errorf("encode workflow runs: %w", err)
	}
	data = append(data, '\n')
	return privatefs.WriteFileAtomic(sessionDir, path, data)
}

func cloneRun(in *RunRecord) *RunRecord {
	if in == nil {
		return nil
	}
	out := *in
	if in.Definition != nil {
		def := *in.Definition
		def.Nodes = append([]Node(nil), in.Definition.Nodes...)
		out.Definition = &def
	}
	if len(in.Inputs) > 0 {
		out.Inputs = make(map[string]json.RawMessage, len(in.Inputs))
		for k, v := range in.Inputs {
			out.Inputs[k] = append(json.RawMessage(nil), v...)
		}
	}
	if len(in.Agents) > 0 {
		out.Agents = make(map[string]AgentCapture, len(in.Agents))
		for k, v := range in.Agents {
			out.Agents[k] = v
		}
	}
	if len(in.Nodes) > 0 {
		out.Nodes = make(map[string]*NodeRun, len(in.Nodes))
		for k, v := range in.Nodes {
			if v == nil {
				continue
			}
			node := *v
			node.Item = append(json.RawMessage(nil), v.Item...)
			node.Input = append(json.RawMessage(nil), v.Input...)
			node.Result = append(json.RawMessage(nil), v.Result...)
			out.Nodes[k] = &node
		}
	}
	return &out
}

func cloneRuns(in map[string]*RunRecord) map[string]*RunRecord {
	out := make(map[string]*RunRecord, len(in))
	for id, run := range in {
		out[id] = cloneRun(run)
	}
	return out
}
