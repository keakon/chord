package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/shellanalysis"
)

func TestShellReadOnlyViaToolArgs(t *testing.T) {
	tool := NewShellTool("bash")
	mustArgs := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		return raw
	}
	if !tool.ConcurrencySafeReadOnly(mustArgs(map[string]any{"command": "git log | head -20"})) {
		t.Fatal("pipeline of reads must be batch-safe")
	}
	if policy := tool.ConcurrencyPolicy(mustArgs(map[string]any{"command": "git log | head -20"})); policy.Mode != ConcurrencyModeRead || singleResource(policy) != "process:shell" || policy.AbortSiblingsOnError {
		t.Fatalf("read-only policy = %#v, want process:shell read without sibling aborts", policy)
	}
	if tool.ConcurrencySafeReadOnly(mustArgs(map[string]any{"command": "git log && rm -rf x"})) {
		t.Fatal("pipeline with a write must not be batch-safe")
	}
	if policy := tool.ConcurrencyPolicy(mustArgs(map[string]any{"command": "git log && rm -rf x"})); policy.Mode != ConcurrencyModeExclusive || !policy.AbortSiblingsOnError {
		t.Fatalf("mutating policy = %#v, want exclusive with sibling aborts", policy)
	}
	// Malformed args fail closed.
	if tool.ConcurrencySafeReadOnly(json.RawMessage(`{`)) {
		t.Fatal("malformed args must not be batch-safe")
	}
	if got := shellReadOnlyArgsVerdict(json.RawMessage(`{`), "bash"); got.ReadOnly {
		t.Fatal("malformed args verdict must be false")
	}
}

func TestShellReadOnlyLeaseMatrix(t *testing.T) {
	registry := NewRegistry()
	registry.Register(NewShellTool("bash"))
	registry.Register(ReadTool{BaseDir: "/tmp"})
	policy := func(name, args string) ConcurrencyPolicy {
		tool, ok := registry.Get(name)
		if !ok {
			t.Fatalf("missing policy fixture: %s", name)
		}
		return PolicyForInstance(tool, name, json.RawMessage(args))
	}
	readShell := policy(NameShell, `{"command":"git log --oneline -20"}`)
	mutatingShell := policy(NameShell, `{"command":"go test ./..."}`)
	fileRead := policy(NameRead, `{"path":"README.md"}`)
	fileWrite := ConcurrencyPolicy{Resources: []string{"file:README.md"}, Mode: ConcurrencyModeWrite}

	if readShell.Mode != ConcurrencyModeRead || singleResource(readShell) != "process:shell" {
		t.Fatalf("read-only shell policy = %#v, want process:shell read", readShell)
	}
	// Read-only shells batch with file reads and stay clear of file writes
	// on the batch path; across agents the lease still serializes a read
	// against a mutating shell on the same process resource.
	if readShell.Conflicts(fileRead) {
		t.Fatal("process-read vs file-read must not conflict")
	}
	if readShell.Conflicts(fileWrite) {
		t.Fatal("process-read vs file-write must not conflict on the batch path")
	}
	if !readShell.Conflicts(mutatingShell) {
		t.Fatal("read-only shell must still conflict with a mutating shell")
	}
	if !readShell.LeaseConflicts(mutatingShell) {
		t.Fatal("read-only shell lease must conflict with a mutating shell")
	}
	if readShell.LeaseConflicts(fileRead) {
		t.Fatal("shell lease must not conflict with an unrelated file read")
	}
}

func TestShellReadOnlyFailureIsRealErrorWithoutSiblingAbort(t *testing.T) {
	// Read-only is not successful: grep with no match exits 1 and surfaces a
	// real terminal error. The batch still must not arm sibling cancellation
	// for it, which is exactly what AbortSiblingsOnError=false promises the
	// batch executor below (see TestBuildToolExecutionBatchesMergesRg...).
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	path := filepath.Join(t.TempDir(), "haystack.txt")
	if err := os.WriteFile(path, []byte("hay\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	command := "grep -r chord-will-not-match-anything " + path
	tool := NewShellTool("bash")
	args := json.RawMessage(`{"command":` + strconv.Quote(command) + `}`)
	if !tool.ConcurrencySafeReadOnly(args) {
		t.Fatalf("%q must classify read-only", command)
	}
	if policy := tool.ConcurrencyPolicy(args); policy.Mode != ConcurrencyModeRead || policy.AbortSiblingsOnError {
		t.Fatalf("read-only failure policy = %#v, want read without sibling aborts", policy)
	}
	if _, err := tool.Execute(context.Background(), args); err == nil {
		t.Fatalf("%q must exit nonzero (no match), got nil error", command)
	}
}

// A standalone grep with no match is a normal empty result: the failure keeps
// exit code 1 but explains that no lines were selected.
func TestShellStandaloneSearchNoMatchExplainsEmptyResult(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	command := "grep -r chord-will-not-match-anything " + writeSearchHaystack(t)
	if kind := shellanalysis.ClassifyStandaloneSearch(command, "bash"); kind != shellanalysis.SearchGrep {
		t.Fatalf("ClassifyStandaloneSearch(%q) = %v, want SearchGrep", command, kind)
	}
	_, err := NewShellTool("bash").Execute(context.Background(), mustMarshal(t, map[string]any{"command": command}))
	if err == nil {
		t.Fatalf("%q must exit nonzero (no match), got nil error", command)
	}
	for _, want := range []string{"exit code 1", "may mean no lines were selected"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
}

// The hint is about a strictly empty merged output: grep -c still exits 1 when
// nothing matched but prints "0", so that failure must stay plain.
func TestShellSearchNoMatchHintRequiresEmptyMergedOutput(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	command := "grep -c chord-will-not-match-anything " + writeSearchHaystack(t)
	if kind := shellanalysis.ClassifyStandaloneSearch(command, "bash"); kind != shellanalysis.SearchGrep {
		t.Fatalf("ClassifyStandaloneSearch(%q) = %v, want SearchGrep", command, kind)
	}
	_, err := NewShellTool("bash").Execute(context.Background(), mustMarshal(t, map[string]any{"command": command}))
	if err == nil {
		t.Fatalf("%q must exit nonzero (no match), got nil error", command)
	}
	if strings.Contains(err.Error(), "may mean no lines were selected") {
		t.Fatalf("count output must suppress the hint: %v", err)
	}
}

// An explicitly detached search is not a foreground failure to explain: the
// kind comes from the original run_in_background argument, not from the job's
// later state.
func TestShellSearchHintSkipsExplicitBackground(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	command := "grep -r chord-will-not-match-anything " + writeSearchHaystack(t)
	out, err := NewShellTool("bash").Execute(context.Background(), mustMarshal(t, map[string]any{
		"command":           command,
		"run_in_background": true,
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	id := parseBackgroundJobID(t, out)
	j, ok := globalJobRegistry.get("", id)
	if !ok {
		t.Fatalf("job %s not registered", id)
	}
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the background search")
	}
	if j.searchKind != shellanalysis.SearchNone {
		t.Fatalf("background job searchKind = %v, want SearchNone", j.searchKind)
	}
	j.mu.Lock()
	jobErr := j.exitErr
	j.mu.Unlock()
	if jobErr == nil {
		t.Fatal("background search must fail with exit code 1")
	}
	if strings.Contains(jobErr.Error(), "may mean no lines were selected") {
		t.Fatalf("background search error = %q, must stay plain", jobErr)
	}
}

// A non-search command that exits 1 with no output says nothing about line
// selection.
func TestShellExitOneOutsideStandaloneSearchKeepsPlainError(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	_, err := (ShellTool{}).Execute(context.Background(), mustMarshal(t, map[string]any{"command": "sh -c 'exit 1'"}))
	if err == nil {
		t.Fatal("expected exit code 1 error")
	}
	if strings.Contains(err.Error(), "may mean no lines were selected") {
		t.Fatalf("non-search exit 1 error = %q, must stay plain", err)
	}
}

// The job records the raw cmd.Wait error before formatting, so a promoted
// search failure can be explained from job state alone.
func TestJobRecordsRawExitForStandaloneSearch(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	command := "grep -r chord-will-not-match-anything " + writeSearchHaystack(t)
	j, err := globalJobRegistry.start(context.Background(), jobStartRequest{
		Command:    command,
		SearchKind: shellanalysis.SearchGrep,
	})
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the search job")
	}
	if notice := j.searchExitNotice(); !strings.Contains(notice, "may mean no lines were selected") {
		t.Fatalf("job searchExitNotice() = %q, want the no-match explanation", notice)
	}
}

func writeSearchHaystack(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "haystack.txt")
	if err := os.WriteFile(path, []byte("hay\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}
