package workflow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/jsonx"
)

func testRunPath(dir, id string) string {
	return filepath.Join(dir, workflowRunsDir, id+".json")
}

func TestLoadRunsRejectsStructurallyInvalidRecords(t *testing.T) {
	for _, test := range []struct {
		name string
		data string
		want string
	}{
		{name: "null run", data: `null`, want: "is null"},
		{name: "wrong run ID", data: `{"run_id":"other","status":"running","definition":{},"nodes":{}}`, want: "does not match its file name"},
		{name: "missing definition", data: `{"run_id":"wf","status":"running","nodes":{}}`, want: "no definition"},
		{name: "missing node", data: `{"run_id":"wf","status":"running","definition":{"nodes":[{"id":"step"}]},"nodes":{}}`, want: `missing node "step"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			path := testRunPath(dir, "wf")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(test.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadRuns(dir); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadRuns error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestSchedulerSnapshotsDoNotShareState(t *testing.T) {
	exec := newRecordingExecutor()
	e := newTestEngine(t, exec)
	def := reviewExample(t)
	def.Inputs = map[string]json.RawMessage{"scope": json.RawMessage(`{"type":"string"}`)}
	def.Nodes[1].Input = map[string]InputSource{"scope": {From: inputsSource, Path: "/scope"}}
	inputs := map[string]json.RawMessage{"scope": json.RawMessage(`"sample"`)}
	run, err := createAndDispatch(t.Context(), e, def, inputs)
	if err != nil {
		t.Fatal(err)
	}
	state := exec.succeed(run.Nodes["discover"].TaskID, `{"modules":["core"]}`)
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatal(err)
	}
	snapshot := e.Snapshot(run.RunID)
	before, err := jsonx.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	def.Inputs["scope"][2] = 'X'
	inputs["scope"][1] = 'X'
	state.Result[2] = 'X'
	snapshot.Definition.Nodes[0].ResultSchema[2] = 'X'
	snapshot.Definition.Nodes[1].ForEach.Path = "/changed"
	snapshot.Definition.Nodes[1].DependsOn[0] = "changed"
	snapshot.Definition.Nodes[1].Input["scope"] = InputSource{}
	snapshot.Definition.Nodes[2].When.Path = "/changed"
	delete(snapshot.Agents, "reviewer")
	snapshot.Inputs["scope"][1] = 'Y'
	snapshot.Nodes["discover"].Result[2] = 'Y'
	elem := snapshot.Nodes["inspect[0]"]
	elem.Item[1], elem.Input[2], elem.Status = 'X', 'X', NodeStatusCancelled

	after, err := jsonx.Marshal(e.Snapshot(run.RunID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("mutation changed the engine snapshot:\nbefore: %s\nafter:  %s", before, after)
	}
}
