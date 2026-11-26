package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRunsRejectsStructurallyInvalidRecords(t *testing.T) {
	for _, test := range []struct {
		name string
		data string
		want string
	}{
		{name: "null run", data: `{"wf":null}`, want: "is null"},
		{name: "missing definition", data: `{"wf":{"run_id":"wf","status":"running","nodes":{}}}`, want: "no definition"},
		{name: "missing node", data: `{"wf":{"run_id":"wf","status":"running","definition":{"nodes":[{"id":"step"}]},"nodes":{}}}`, want: `missing node "step"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			path := workflowRunsPath(dir)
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
