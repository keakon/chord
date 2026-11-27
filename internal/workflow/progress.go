package workflow

import (
	"cmp"
	"slices"
)

// RunProgress is the display projection of a committed run, without its
// definition, prompts, inputs or results.
type RunProgress struct {
	RunID, Name, Status               string
	Done, Total, Running, NeedsResume int
}

func (p RunProgress) Terminal() bool { return runTerminal(p.Status) }

func (e *Engine) recordProgress(run *RunRecord) {
	p := RunProgress{RunID: run.RunID, Name: run.Name, Status: run.Status, Total: len(run.Nodes)}
	for _, node := range run.Nodes {
		switch {
		case nodeTerminal(node.Status):
			p.Done++
		case node.Status == NodeStatusRunning:
			p.Running++
		case node.Status == NodeStatusNeedsResume:
			p.NeedsResume++
		}
	}
	if e.progress == nil {
		e.progress = make(map[string]RunProgress)
	}
	e.progress[p.RunID] = p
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
