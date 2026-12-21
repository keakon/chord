package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// fingerprintExecutor lets a test change an agent definition between runs.
type fingerprintExecutor struct {
	*recordingExecutor
	fingerprints map[string]string
	pools        map[string]string
}

func (x fingerprintExecutor) ResolveAgentSnapshot(name, pool string) (AgentCapture, string, error) {
	fp := "fp:" + name
	if changed, ok := x.fingerprints[name]; ok {
		fp = changed
	}
	if pool == "" {
		pool = x.pools[name]
		if pool == "" {
			pool = "default"
		}
	}
	return AgentCapture{Name: name, Fingerprint: fp}, pool, nil
}

func finishNode(t *testing.T, e *Engine, x *recordingExecutor, runID, nodeID, state, result string) {
	t.Helper()
	node := e.Snapshot(runID).Nodes[nodeID]
	if node == nil || node.TaskID == "" {
		t.Fatalf("node %s has no task: %+v", nodeID, node)
	}
	observed := TaskState{TaskID: node.TaskID, State: state, Summary: "worker " + state}
	if result != "" {
		observed.Result = json.RawMessage(result)
	}
	x.mu.Lock()
	x.states[node.TaskID] = observed
	x.mu.Unlock()
	if err := observeAndDispatch(t.Context(), e, observed); err != nil {
		t.Fatalf("observe %s: %v", nodeID, err)
	}
}

func rerunAndDispatch(t *testing.T, e *Engine, sourceID string) *RunRecord {
	t.Helper()
	id, err := e.CreateRerun(sourceID)
	if err != nil {
		t.Fatalf("CreateRerun: %v", err)
	}
	if err := e.Dispatch(t.Context(), nil); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return e.Snapshot(id)
}

// partiallyFailedTwoNodeRun leaves inspect succeeded and verify failed.
func partiallyFailedTwoNodeRun(t *testing.T, e *Engine) (*RunRecord, *recordingExecutor) {
	t.Helper()
	run, x := startTwoNodeRun(t, e)
	finishNode(t, e, x, run.RunID, "inspect", "completed", `{"findings":["bug"]}`)
	finishNode(t, e, x, run.RunID, "verify", "failed", "")
	source := e.Snapshot(run.RunID)
	if source.Status != RunStatusPartialFail {
		t.Fatalf("source status = %s, want partial_failure", source.Status)
	}
	return source, x
}

func TestRerunReusesUnchangedResultsAndKeepsSource(t *testing.T) {
	e := newTestEngine(t, nil)
	source, x := partiallyFailedTwoNodeRun(t, e)
	before, err := os.ReadFile(testRunPath(e.sessionDir, source.RunID))
	if err != nil {
		t.Fatal(err)
	}

	rerun := rerunAndDispatch(t, e, source.RunID)
	if rerun.SourceRunID != source.RunID {
		t.Fatalf("source_run_id = %q, want %q", rerun.SourceRunID, source.RunID)
	}
	inspect := rerun.Nodes["inspect"]
	want := NodeOrigin{RunID: source.RunID, NodeID: "inspect", TaskID: source.Nodes["inspect"].TaskID}
	if inspect.Status != NodeStatusSucceeded || inspect.TaskID != "" || inspect.ReusedFrom == nil || *inspect.ReusedFrom != want {
		t.Fatalf("inspect = %+v, want reused from %+v", inspect, want)
	}
	if _, ok := rerun.Reusable["inspect"]; ok {
		t.Fatalf("consumed reuse candidate remains in rerun record: %+v", rerun.Reusable["inspect"])
	}
	if got := x.startCount(); got != 3 {
		t.Fatalf("started %d tasks, want only verify again (3)", got)
	}
	last := x.started[2]
	if last.AgentType != "verifier" || !strings.HasPrefix(last.SemanticKey, SemanticKeyPrefix+rerun.RunID+":verify:") {
		t.Fatalf("rerun dispatched %+v", last)
	}
	if !strings.Contains(last.Description, "bug") {
		t.Fatalf("verify input lost the reused finding: %s", last.Description)
	}

	after, err := os.ReadFile(testRunPath(e.sessionDir, source.RunID))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("rerun modified the source run record")
	}

	finishNode(t, e, x, rerun.RunID, "verify", "completed", `{"confirmed":true}`)
	if got := e.Snapshot(rerun.RunID).Status; got != RunStatusSucceeded {
		t.Fatalf("rerun status = %s, want succeeded", got)
	}
}

func TestRerunRejectsIneligibleSources(t *testing.T) {
	e := newTestEngine(t, nil)
	source, x := partiallyFailedTwoNodeRun(t, e)
	running, err := createAndDispatch(t.Context(), e, validDefinition(t), map[string]json.RawMessage{"files": json.RawMessage(`["a.go"]`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateRerun(running.RunID); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("rerun of a running run: %v", err)
	}
	if _, err := e.CreateRerun("wf-missing"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("rerun of a missing run: %v, want ErrRunNotFound", err)
	}

	first := rerunAndDispatch(t, e, source.RunID)
	if _, err := e.CreateRerun(source.RunID); err == nil || !strings.Contains(err.Error(), first.RunID) {
		t.Fatalf("second concurrent rerun: %v, want rejection naming %s", err, first.RunID)
	}
	finishNode(t, e, x, first.RunID, "verify", "completed", `{"confirmed":true}`)
	if _, err := e.CreateRerun(first.RunID); err == nil || !strings.Contains(err.Error(), "nothing to rerun") {
		t.Fatalf("rerun of a succeeded run: %v", err)
	}
	if _, err := e.CreateRerun(source.RunID); err != nil {
		t.Fatalf("rerun after the previous rerun finished: %v", err)
	}
}

func TestRerunOfCancelledRunRunsCancelledNodes(t *testing.T) {
	e := newTestEngine(t, nil)
	run, x := startTwoNodeRun(t, e)
	finishNode(t, e, x, run.RunID, "inspect", "completed", `{"findings":["bug"]}`)
	if err := e.Cancel(run.RunID, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if got := e.Snapshot(run.RunID).Status; got != RunStatusCancelled {
		t.Fatalf("source status = %s, want cancelled", got)
	}
	starts := x.startCount()
	rerun := rerunAndDispatch(t, e, run.RunID)
	if rerun.Nodes["inspect"].ReusedFrom == nil || x.startCount() != starts+1 || rerun.Nodes["verify"].Status != NodeStatusRunning {
		t.Fatalf("rerun of cancelled run = %+v, starts %d -> %d", rerun.Nodes, starts, x.startCount())
	}
}

func TestRerunRunsNodesOfChangedAgentAgain(t *testing.T) {
	x := newRecordingExecutor()
	fx := fingerprintExecutor{recordingExecutor: x, fingerprints: map[string]string{}}
	e := newTestEngine(t, fx)
	def := validDefinition(t)
	source, err := createAndDispatch(t.Context(), e, def, map[string]json.RawMessage{"files": json.RawMessage(`["a.go"]`)})
	if err != nil {
		t.Fatal(err)
	}
	finishNode(t, e, x, source.RunID, "inspect", "completed", `{"findings":["bug"]}`)
	finishNode(t, e, x, source.RunID, "verify", "failed", "")

	fx.fingerprints["reviewer"] = "fp:reviewer-edited"
	rerun := rerunAndDispatch(t, e, source.RunID)
	inspect := rerun.Nodes["inspect"]
	if inspect.ReusedFrom != nil || inspect.Status != NodeStatusRunning {
		t.Fatalf("inspect with an edited agent = %+v, want a new worker", inspect)
	}
	if got := rerun.Nodes["verify"].Status; got != NodeStatusPending {
		t.Fatalf("verify status = %s, want pending behind inspect", got)
	}
}

func TestRerunRunsNodesWhenDefaultModelPoolChanges(t *testing.T) {
	x := newRecordingExecutor()
	fx := fingerprintExecutor{
		recordingExecutor: x,
		fingerprints:      map[string]string{},
		pools:             map[string]string{"reviewer": "default", "verifier": "default"},
	}
	e := newTestEngine(t, fx)
	source, _ := startTwoNodeRunWithExecutor(t, e, fx, x)
	finishNode(t, e, x, source.RunID, "inspect", "completed", `{"findings":["bug"]}`)
	finishNode(t, e, x, source.RunID, "verify", "failed", "")
	source = e.Snapshot(source.RunID)

	fx.pools["reviewer"] = "fast"
	rerun := rerunAndDispatch(t, e, source.RunID)
	inspect := rerun.Nodes["inspect"]
	if inspect.ReusedFrom != nil || inspect.Status != NodeStatusRunning {
		t.Fatalf("inspect with a changed default model pool = %+v, want a new worker", inspect)
	}
	if len(rerun.Reusable) != 0 {
		t.Fatalf("mismatched reuse candidate remained in rerun: %+v", rerun.Reusable)
	}
	saved, err := LoadRuns(e.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved[rerun.RunID].Reusable) != 0 {
		t.Fatalf("mismatched reuse candidate remained durably: %+v", saved[rerun.RunID].Reusable)
	}
}

// chainDefinition: lint fails independently; check depends on scan.
func chainDefinition() *Definition {
	return &Definition{Version: 1, Name: "chain", Nodes: []Node{
		{ID: "scan", Agent: "reviewer", Prompt: "Scan", ResultSchema: json.RawMessage(`{"type":"object","required":["files"],"properties":{"files":{"type":"integer"}}}`)},
		{ID: "check", Agent: "verifier", Prompt: "Check", DependsOn: []string{"scan"}, Input: map[string]InputSource{"files": {From: "scan", Path: "/files"}}},
		{ID: "lint", Agent: "verifier", Prompt: "Lint"},
	}}
}

func TestRerunDownstreamFollowsUpstreamResult(t *testing.T) {
	for _, test := range []struct {
		name      string
		newScan   string
		wantReuse bool
	}{
		{name: "same upstream result", newScan: `{"files":1}`, wantReuse: true},
		{name: "changed upstream result", newScan: `{"files":2}`, wantReuse: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			x := newRecordingExecutor()
			fx := fingerprintExecutor{recordingExecutor: x, fingerprints: map[string]string{}}
			e := newTestEngine(t, fx)
			source, err := createAndDispatch(t.Context(), e, chainDefinition(), nil)
			if err != nil {
				t.Fatal(err)
			}
			finishNode(t, e, x, source.RunID, "scan", "completed", `{"files":1}`)
			finishNode(t, e, x, source.RunID, "check", "completed", `{"ok":true}`)
			finishNode(t, e, x, source.RunID, "lint", "failed", "")

			fx.fingerprints["reviewer"] = "fp:reviewer-edited"
			rerun := rerunAndDispatch(t, e, source.RunID)
			finishNode(t, e, x, rerun.RunID, "scan", "completed", test.newScan)
			check := e.Snapshot(rerun.RunID).Nodes["check"]
			if reused := check.ReusedFrom != nil; reused != test.wantReuse {
				t.Fatalf("check reused = %v, want %v: %+v", reused, test.wantReuse, check)
			}
		})
	}
}

func TestRerunReusesForEachElements(t *testing.T) {
	ctx := context.Background()
	x := newRecordingExecutor()
	e := newTestEngine(t, x)
	source, err := createAndDispatch(ctx, e, reviewExample(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	finishNode(t, e, x, source.RunID, "discover", "completed", `{"modules":["core","ui"]}`)
	finishNode(t, e, x, source.RunID, "inspect[0]", "completed", `{"module":"core","needs_review":true}`)
	finishNode(t, e, x, source.RunID, "inspect[1]", "failed", "")
	if got := e.Snapshot(source.RunID); got.Status != RunStatusPartialFail || got.Nodes["verify"].Status != NodeStatusSkipped {
		t.Fatalf("source = %s, verify %s", got.Status, got.Nodes["verify"].Status)
	}

	starts := x.startCount()
	rerun := rerunAndDispatch(t, e, source.RunID)
	if x.startCount() != starts+1 || x.started[starts].SemanticKey != SemanticKeyPrefix+rerun.RunID+":inspect[1]:1:reviewer" {
		t.Fatalf("rerun started %+v, want only inspect[1]", x.started[starts:])
	}
	for _, id := range []string{"discover", "inspect[0]"} {
		if rerun.Nodes[id].ReusedFrom == nil {
			t.Fatalf("%s was not reused: %+v", id, rerun.Nodes[id])
		}
	}

	finishNode(t, e, x, rerun.RunID, "inspect[1]", "completed", `{"module":"ui","needs_review":false}`)
	got := e.Snapshot(rerun.RunID)
	if string(got.Nodes["inspect"].Result) != `{"items":[{"module":"core","needs_review":true},{"module":"ui","needs_review":false}]}` {
		t.Fatalf("group result = %s", got.Nodes["inspect"].Result)
	}
	if got.Nodes["verify[0]"].Status != NodeStatusRunning || got.Nodes["verify[1]"].Status != NodeStatusSkipped {
		t.Fatalf("verify elements = %s, %s", got.Nodes["verify[0]"].Status, got.Nodes["verify[1]"].Status)
	}
}

func TestRerunReuseSurvivesRestartWithoutSource(t *testing.T) {
	e := newTestEngine(t, nil)
	source, x := partiallyFailedTwoNodeRun(t, e)
	id, err := e.CreateRerun(source.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(testRunPath(e.sessionDir, source.RunID)); err != nil {
		t.Fatal(err)
	}
	restarted := NewEngine(e.sessionDir, x)
	if err := restarted.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatal(err)
	}
	starts := x.startCount()
	if err := reconcileAndDispatch(t.Context(), restarted, x); err != nil {
		t.Fatal(err)
	}
	rerun := restarted.Snapshot(id)
	if rerun.Nodes["inspect"].ReusedFrom == nil || x.startCount() != starts+1 {
		t.Fatalf("restored rerun = %+v, starts %d -> %d", rerun.Nodes, starts, x.startCount())
	}

	again := NewEngine(e.sessionDir, x)
	if err := again.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatal(err)
	}
	if err := reconcileAndDispatch(t.Context(), again, x); err != nil {
		t.Fatal(err)
	}
	if x.startCount() != starts+1 {
		t.Fatalf("second restart dispatched again: %d starts", x.startCount())
	}
}

func TestRerunChainKeepsFirstOrigin(t *testing.T) {
	e := newTestEngine(t, nil)
	source, x := partiallyFailedTwoNodeRun(t, e)
	first := rerunAndDispatch(t, e, source.RunID)
	finishNode(t, e, x, first.RunID, "verify", "failed", "")
	second := rerunAndDispatch(t, e, first.RunID)
	origin := second.Nodes["inspect"].ReusedFrom
	if origin == nil || origin.RunID != source.RunID || origin.TaskID != source.Nodes["inspect"].TaskID {
		t.Fatalf("second rerun origin = %+v, want the first producer in %s", origin, source.RunID)
	}
}

func TestRerunSourcesListsEligibleRunsNewestFirst(t *testing.T) {
	e := newTestEngine(t, nil)
	older, x := partiallyFailedTwoNodeRun(t, e)
	running, err := createAndDispatch(t.Context(), e, validDefinition(t), map[string]json.RawMessage{"files": json.RawMessage(`["a.go"]`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Cancel(running.RunID, "stop"); err != nil {
		t.Fatal(err)
	}
	sources := e.RerunSources()
	if len(sources) != 2 || sources[0].RunID != running.RunID || sources[1].RunID != older.RunID {
		t.Fatalf("sources = %+v", sources)
	}
	rerun := rerunAndDispatch(t, e, older.RunID)
	if sources := e.RerunSources(); len(sources) != 1 || sources[0].RunID != running.RunID {
		t.Fatalf("sources while a rerun runs = %+v", sources)
	}
	finishNode(t, e, x, rerun.RunID, "verify", "failed", "")
	if sources := e.RerunSources(); len(sources) != 2 || sources[0].RunID != rerun.RunID || sources[1].RunID != running.RunID {
		t.Fatalf("sources after the rerun failed = %+v, want the rerun instead of its source", sources)
	}
}
