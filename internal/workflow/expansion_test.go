package workflow

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func reviewExample(t *testing.T) *Definition {
	t.Helper()
	data, err := os.ReadFile("../../docs/examples/workflows/module-review.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d, err := ParseYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(d, testOptions()); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWorkflowDynamicReview(t *testing.T) {
	ctx := context.Background()
	x := newRecordingExecutor()
	e := newTestEngine(t, x)
	run, err := createAndDispatch(ctx, e, reviewExample(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	node := func(id string) *NodeRun { return e.Snapshot(run.RunID).Nodes[id] }
	finish := func(id, result string) {
		t.Helper()
		task := node(id).TaskID
		if err := observeAndDispatch(ctx, e, x.succeed(task, result)); err != nil {
			t.Fatal(err)
		}
	}
	finish("discover", `{"modules":["core","ui"]}`)
	if len(x.started) != 3 || x.started[1].ModelPool != "fast" || x.started[1].SemanticKey == x.started[2].SemanticKey {
		t.Fatalf("fanout: %+v", x.started)
	}
	finish("inspect[1]", `{"module":"ui","needs_review":false}`)
	e = NewEngine(e.sessionDir, x)
	if err := e.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatal(err)
	}
	if err := reconcileAndDispatch(ctx, e, x); err != nil {
		t.Fatal(err)
	}
	if len(x.started) != 3 {
		t.Fatalf("restore repeated work: %v", x.started)
	}
	finish("inspect[0]", `{"module":"core","needs_review":true}`)
	if len(x.started) != 4 || x.started[3].ModelPool != "deep" || !strings.Contains(x.started[3].Description, `"module":"core"`) || node("verify[1]").Status != NodeStatusSkipped {
		t.Fatalf("filtered dispatch: %+v", x.started)
	}
	finish("verify[0]", `{"summary":"confirmed"}`)
	if got := string(node("verify").Result); got != `{"items":[{"summary":"confirmed"}]}` {
		t.Fatal(got)
	}
	if e.Snapshot(run.RunID).Status != RunStatusSucceeded {
		t.Fatal("run did not finish")
	}
}

func TestWorkflowExpansionBoundaries(t *testing.T) {
	for _, test := range []struct {
		name, modules string
		limit         int
		want          string
	}{
		{"empty", `[]`, 3, RunStatusSucceeded}, {"overflow", `["a","b"]`, 3, RunStatusPartialFail},
	} {
		t.Run(test.name, func(t *testing.T) {
			d := reviewExample(t)
			d.Limits.MaxNodes = test.limit
			// A consumer may precede its producer in the definition.
			d.Nodes[1], d.Nodes[2] = d.Nodes[2], d.Nodes[1]
			x := newRecordingExecutor()
			e := newTestEngine(t, x)
			r, err := createAndDispatch(t.Context(), e, d, nil)
			if err != nil {
				t.Fatal(err)
			}
			task := r.Nodes["discover"].TaskID
			if err := observeAndDispatch(t.Context(), e, x.succeed(task, `{"modules":`+test.modules+`}`)); err != nil {
				t.Fatal(err)
			}
			s := e.Snapshot(r.RunID)
			if len(x.started) != 1 || s.Status != test.want {
				t.Fatalf("status %s, starts %d", s.Status, len(x.started))
			}
			if test.name == "empty" && string(s.Nodes["verify"].Result) != `{"items":[]}` {
				t.Fatal(s.Nodes["verify"])
			}
		})
	}
}

func TestWorkflowExpansionContractAndCancel(t *testing.T) {
	ctx := context.Background()
	x := newRecordingExecutor()
	e := newTestEngine(t, x)
	d := reviewExample(t)
	d.Limits.MaxParallel = 1
	r, err := createAndDispatch(ctx, e, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	task := r.Nodes["discover"].TaskID
	if err := observeAndDispatch(ctx, e, x.succeed(task, `{"modules":["a","b"]}`)); err != nil {
		t.Fatal(err)
	}
	if len(x.started) != 2 {
		t.Fatal("exceeded parallel limit")
	}
	task = e.Snapshot(r.RunID).Nodes["inspect[0]"].TaskID
	if err := observeAndDispatch(ctx, e, x.succeed(task, `{"module":"a","needs_review":"maybe"}`)); err != nil {
		t.Fatal(err)
	}
	if e.Snapshot(r.RunID).Nodes["inspect[0]"].Status != NodeStatusFailed {
		t.Fatal("accepted invalid item result")
	}
	if err := e.Cancel(r.RunID, "stop"); err != nil {
		t.Fatal(err)
	}
	if len(x.cancelled) != 1 || len(x.started) != 3 {
		t.Fatalf("starts %d, cancelled %v", len(x.started), x.cancelled)
	}
}

func TestWorkflowRestoreElementIntent(t *testing.T) {
	ctx := context.Background()
	x := newRecordingExecutor()
	e := newTestEngine(t, x)
	r, err := createAndDispatch(ctx, e, reviewExample(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	task := r.Nodes["discover"].TaskID
	if err := observeAndDispatch(ctx, e, x.succeed(task, `{"modules":["core","ui"]}`)); err != nil {
		t.Fatal(err)
	}
	r = e.Snapshot(r.RunID)
	n := r.Nodes["inspect[1]"]
	want := x.started[2]
	n.TaskID, n.Status = "", NodeStatusDispatching
	delete(x.byKey, n.SemanticKey)
	if err := SaveRuns(e.sessionDir, map[string]*RunRecord{r.RunID: r}); err != nil {
		t.Fatal(err)
	}
	e = NewEngine(e.sessionDir, x)
	if err := e.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatal(err)
	}
	if err := reconcileAndDispatch(ctx, e, x); err != nil {
		t.Fatal(err)
	}
	if len(x.started) != 4 {
		t.Fatalf("starts=%d", len(x.started))
	}
	got := x.started[3]
	if got.SemanticKey != want.SemanticKey || got.Description != want.Description || got.ModelPool != want.ModelPool {
		t.Fatalf("reissued element changed: %+v vs %+v", got, want)
	}
}

func TestWorkflowRejectsInvalidExpansion(t *testing.T) {
	for _, change := range []func(*Definition){
		func(d *Definition) { d.Nodes[2].When.Path = "/module" },
		func(d *Definition) { d.Nodes[2].ForEach.Path = "/nonexistent" },
		func(d *Definition) { d.Nodes[2].DependsOn = nil },
		func(d *Definition) { d.Nodes[0].When = &InputSource{From: itemSource} },
		func(d *Definition) {
			d.Nodes[1].Input = map[string]InputSource{"item": {From: "discover", Path: "/modules"}}
		},
		func(d *Definition) {
			d.Nodes[0].ResultSchema = json.RawMessage(`{"type":"object","properties":{"modules":{"type":"string"}}}`)
		},
	} {
		d := reviewExample(t)
		change(d)
		if err := Validate(d, testOptions()); err == nil {
			t.Fatalf("accepted invalid definition %+v", d)
		}
	}
}
