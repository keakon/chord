package workflow

import (
	"slices"
	"testing"
)

func TestProgressShowsRemainingDependencies(t *testing.T) {
	run := &RunRecord{
		RunID: "review", Status: RunStatusRunning,
		Definition: &Definition{Nodes: []Node{
			{ID: "inspect"}, {ID: "check", DependsOn: []string{"inspect"}},
			{ID: "combine", DependsOn: []string{"inspect", "check"}},
		}},
		Nodes: map[string]*NodeRun{
			"inspect":  {ID: "inspect", Status: NodeStatusSucceeded},
			"check":    {ID: "check", Status: NodeStatusExpanded, Count: 2},
			"check[0]": {ID: "check[0]", TemplateID: "check", Status: NodeStatusSkipped},
			"check[1]": {ID: "check[1]", TemplateID: "check", Status: NodeStatusNeedsResume},
			"combine":  {ID: "combine", Status: NodeStatusPending},
		},
	}
	var e Engine
	e.recordProgress(run)
	p := e.TakeProgressChanges()[0]
	if p.Total != 5 || p.Done != 2 || p.NeedsResume != 1 || len(p.Nodes) != 5 {
		t.Fatalf("progress = %+v", p)
	}
	wantWaiting := map[string][]string{"check": {"check[1]"}, "combine": {"check"}}
	wantDeps := map[string][]string{
		"check": {"check[0]", "check[1]"}, "check[0]": {"inspect"}, "check[1]": {"inspect"}, "combine": {"inspect", "check"},
	}
	for _, node := range p.Nodes {
		if !slices.Equal(node.WaitingFor, wantWaiting[node.ID]) || !slices.Equal(node.DependsOn, wantDeps[node.ID]) {
			t.Errorf("unexpected dependency details: %+v", node)
		}
	}
}

func TestActiveProgressSnapshotIsCurrentOrderedAndDetached(t *testing.T) {
	e := NewEngine("", nil)
	runs := map[string]*RunRecord{
		"run-z": {
			RunID: "run-z", Name: "later", Status: RunStatusRunning,
			Definition: &Definition{Nodes: []Node{{ID: "inspect"}, {ID: "combine", DependsOn: []string{"inspect"}}}},
			Nodes: map[string]*NodeRun{
				"inspect": {ID: "inspect", Status: NodeStatusRunning},
				"combine": {ID: "combine", Status: NodeStatusPending},
			},
		},
		"run-a": {
			RunID: "run-a", Name: "first", Status: RunStatusCancelling,
			Definition: &Definition{Nodes: []Node{{ID: "check"}}},
			Nodes:      map[string]*NodeRun{"check": {ID: "check", Status: NodeStatusNeedsResume}},
		},
		"run-done": {
			RunID: "run-done", Name: "finished", Status: RunStatusSucceeded,
			Definition: &Definition{Nodes: []Node{{ID: "done"}}},
			Nodes:      map[string]*NodeRun{"done": {ID: "done", Status: NodeStatusSucceeded}},
		},
	}
	if err := e.RestoreRuns(runs, nil); err != nil {
		t.Fatal(err)
	}

	progress := e.ActiveProgressSnapshot()
	if len(progress) != 2 || progress[0].RunID != "run-a" || progress[1].RunID != "run-z" {
		t.Fatalf("active progress = %+v", progress)
	}
	if progress[0].Status != RunStatusCancelling || progress[0].NeedsResume != 1 {
		t.Fatalf("first active run progress = %+v", progress[0])
	}
	if progress[1].Done != 0 || progress[1].Running != 1 || len(progress[1].Nodes) != 2 ||
		progress[1].Nodes[0].ID != "combine" || len(progress[1].Nodes[0].WaitingFor) != 1 ||
		progress[1].Nodes[0].WaitingFor[0] != "inspect" {
		t.Fatalf("second active run progress = %+v", progress[1])
	}

	progress[1].Nodes[0].WaitingFor[0] = "mutated"
	again := e.ActiveProgressSnapshot()
	if again[1].Nodes[0].WaitingFor[0] != "inspect" {
		t.Fatalf("snapshot shares mutable node data with engine: %+v", again[1])
	}
}
