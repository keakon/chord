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
