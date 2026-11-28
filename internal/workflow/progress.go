package workflow

import (
	"cmp"
	"maps"
	"slices"
)

// RunProgress is the display projection of a committed run, without its
// definition, prompts, inputs or results.
type RunProgress struct {
	RunID       string         `json:"run_id"`
	Name        string         `json:"name"`
	Status      string         `json:"status"`
	Done        int            `json:"done"`
	Total       int            `json:"total"`
	Running     int            `json:"running"`
	NeedsResume int            `json:"needs_resume"`
	Nodes       []NodeProgress `json:"nodes"`
}

type NodeProgress struct {
	ID         string   `json:"id"`
	Status     string   `json:"status"`
	DependsOn  []string `json:"depends_on,omitempty"`
	WaitingFor []string `json:"waiting_for,omitempty"`
}

func (p RunProgress) Terminal() bool { return runTerminal(p.Status) }

func (e *Engine) recordProgress(run *RunRecord) {
	if e.progress == nil {
		e.progress = make(map[string]RunProgress)
	}
	e.progress[run.RunID] = runProgress(run)
}

func runProgress(run *RunRecord) RunProgress {
	p := RunProgress{RunID: run.RunID, Name: run.Name, Status: run.Status, Total: len(run.Nodes)}
	p.Nodes = make([]NodeProgress, 0, p.Total)
	upstream := make(map[string][]string, len(run.Definition.Nodes))
	for _, def := range run.Definition.Nodes {
		upstream[def.ID] = slices.Clone(def.DependsOn)
	}
	for _, id := range slices.Sorted(maps.Keys(run.Nodes)) {
		node := run.Nodes[id]
		detail := NodeProgress{ID: id, Status: node.Status, DependsOn: upstream[id]}
		if node.TemplateID != "" {
			detail.DependsOn = upstream[node.TemplateID]
		} else if node.Count > 0 {
			// A fan-out group collects its elements, including skipped ones.
			detail.DependsOn = make([]string, 0, node.Count)
			for i := range node.Count {
				detail.DependsOn = append(detail.DependsOn, elementID(id, i))
			}
		}
		if node.Status == NodeStatusPending || node.Status == NodeStatusExpanded {
			for _, dep := range detail.DependsOn {
				if parent := run.Nodes[dep]; parent != nil && !nodeTerminal(parent.Status) {
					detail.WaitingFor = append(detail.WaitingFor, dep)
				}
			}
		}
		p.Nodes = append(p.Nodes, detail)
		switch {
		case nodeTerminal(node.Status):
			p.Done++
		case node.Status == NodeStatusRunning:
			p.Running++
		case node.Status == NodeStatusNeedsResume:
			p.NeedsResume++
		}
	}
	return p
}

// ActiveProgressSnapshot returns the latest progress for every nonterminal
// run, ordered by run ID.
func (e *Engine) ActiveProgressSnapshot() []RunProgress {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := slices.Sorted(maps.Keys(e.runs))
	out := make([]RunProgress, 0, len(ids))
	for _, id := range ids {
		run := e.runs[id]
		if run == nil || runTerminal(run.Status) {
			continue
		}
		out = append(out, runProgress(run))
	}
	return out
}

// TakeProgressChanges coalesces committed changes since the previous read.
func (e *Engine) TakeProgressChanges() []RunProgress {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.progress) == 0 {
		return nil
	}
	out := make([]RunProgress, 0, len(e.progress))
	for _, p := range e.progress {
		out = append(out, p)
	}
	clear(e.progress)
	slices.SortFunc(out, func(a, b RunProgress) int { return cmp.Compare(a.RunID, b.RunID) })
	return out
}
