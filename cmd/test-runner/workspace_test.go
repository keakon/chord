//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/jsonx"
)

func TestReadyRechecksUnprovenCleanupAgainstBoundIdentity(t *testing.T) {
	cmd := exec.Command("sh", "-c", ":")
	externalsupervisor.ConfigureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid, pgid, token, err := externalsupervisor.ProcessIdentity(cmd)
	if err != nil {
		cmd.Wait()
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	run := testRun{dir: t.TempDir(), id: strings.Repeat("a", 32)}
	receipt := externalsupervisor.Receipt{
		Version:        2,
		RunID:          run.id,
		Command:        "sh",
		ProcessStarted: true,
		PID:            pid,
		PGID:           pgid,
		StartToken:     token,
		Cleanup:        externalsupervisor.Cleanup{Note: "sample identity lookup failed"},
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.dir, run.id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.dir, readyFile), []byte(run.id), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.ready(); err != nil {
		t.Fatalf("ready() after group exit = %v, want the stale receipt re-proved", err)
	}
}

func TestReadyReportsUnprovenCleanupBeforeMissingMarker(t *testing.T) {
	run := testRun{dir: t.TempDir(), id: strings.Repeat("a", 32)}
	receipt := externalsupervisor.Receipt{
		Version: 2,
		RunID:   run.id,
		Cleanup: externalsupervisor.Cleanup{Note: "sample identity lookup failed"},
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.dir, run.id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.ready(); err == nil || !strings.Contains(err.Error(), receipt.Cleanup.Note) {
		t.Fatalf("ready() = %v, want the cleanup failure cause", err)
	}
	receipt.Cleanup.Proven = true
	data, err = json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.dir, run.id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.ready(); err == nil || !strings.Contains(err.Error(), "cleanup evidence unavailable") {
		t.Fatalf("ready() = %v, process cleanup alone must not prove output EOF", err)
	}
}

func TestWorkRootStableAcrossRunsAndShared(t *testing.T) {
	base := t.TempDir()
	var diagnostics bytes.Buffer
	first, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer first.lock.Close()
	second, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer second.lock.Close()
	if first.work != second.work {
		t.Fatalf("work root changed between concurrent runs: %s vs %s", first.work, second.work)
	}
	payload := filepath.Join(first.work, "payload")
	if err := os.WriteFile(payload, []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := first.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(payload); err != nil {
		t.Fatalf("shared work root removed by run cleanup: %v", err)
	}
	if _, err := os.Stat(first.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run directory not removed: %v", err)
	}
	if err := second.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second.work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work root not reclaimed after last run: %v", err)
	}
}

func TestNewRunRejectsUnsafeExistingIsolatedWork(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{
			name: "symlink",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Symlink(t.TempDir(), path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "non-directory",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("sample"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "permissive-directory",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			stale, err := newRun(base, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if err := stale.lock.Close(); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(base, runsDirectory)
			work := filepath.Join(root, isolatedWorkName([]string{stale.id}))
			test.setup(t, work)
			if _, err := newRun(base, io.Discard); err == nil || !strings.Contains(err.Error(), "non-private directory") {
				t.Fatalf("newRun with unsafe existing work root = %v, want private-directory refusal", err)
			}
			if _, err := os.Lstat(work); err != nil {
				t.Fatalf("unsafe work root was removed: %v", err)
			}
		})
	}
}

func TestSweepRemovesWorkRootWhenNoRunsRemain(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, runsDirectory)
	work := filepath.Join(root, workDirectory)
	isolatedWork := filepath.Join(root, isolatedWorkName([]string{strings.Repeat("a", 32)}))
	if err := os.MkdirAll(filepath.Join(work, "go-build123"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(isolatedWork, "go-build456"), 0o700); err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	run, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer run.lock.Close()
	if _, err := os.Stat(filepath.Join(work, "go-build123")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale work contents survived the sweep: %v", err)
	}
	if _, err := os.Stat(work); err != nil {
		t.Fatalf("work root missing after sweep: %v", err)
	}
	if _, err := os.Stat(isolatedWork); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated work root survived the sweep: %v", err)
	}
}

func TestPressureReclaimRequiresOwnedWorkspace(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, runsDirectory)
	work := filepath.Join(root, workDirectory)
	reclaim := func() {
		t.Helper()
		if code := runMain([]string{reclaimWorkCommand, base}, ""); code != 0 {
			t.Fatalf("workspace reclaim exit = %d", code)
		}
	}
	reclaim()
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reclaim created a registry: %v", err)
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	reclaim()
	if _, err := os.Stat(work); err != nil {
		t.Fatalf("reclaim swept a directory without a registry lock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, registryLock), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reclaim()
	if _, err := os.Stat(work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idle work root was not reclaimed: %v", err)
	}
}

// completeCleanupProof writes the receipt and reclaimable marker a run needs
// before cleanup may delete it, then checks the same evidence via ready.
func completeCleanupProof(t *testing.T, run *testRun) {
	t.Helper()
	receipt := externalsupervisor.Receipt{Version: 2, RunID: run.id, Cleanup: externalsupervisor.Cleanup{Proven: true}}
	data, err := jsonx.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.dir, run.id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.dir, readyFile), []byte(run.id), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.ready(); err != nil {
		t.Fatal(err)
	}
}

func TestReclaimWorkPreservesActiveAndUnprovenRuns(t *testing.T) {
	base := t.TempDir()
	newTestRun := func() *testRun {
		t.Helper()
		run, err := newRun(base, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	active, unknown, complete := newTestRun(), newTestRun(), newTestRun()
	defer active.lock.Close()
	for _, run := range []*testRun{active, unknown, complete} {
		if err := os.Mkdir(filepath.Join(run.dir, "scratch"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []*testRun{active, complete} {
		completeCleanupProof(t, run)
	}
	for _, run := range []*testRun{unknown, complete} {
		if err := run.lock.Close(); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := filepath.Join(base, "unrelated")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, diagnostics bytes.Buffer
	if err := reclaimExistingWork(base, &stdout, &diagnostics); err != nil {
		t.Fatal(err)
	}
	if output := stdout.String(); !strings.Contains(output, "reclaimed 1 completed run") ||
		!strings.Contains(output, "test work retained") {
		t.Fatalf("unexpected reclamation summary: %s", output)
	}
	assertRetainedPreviousRun(t, diagnostics.String(), unknown.dir, "read process cleanup receipt")
	if _, err := os.Stat(complete.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed run was not reclaimed: %v", err)
	}
	for _, path := range []string{filepath.Join(active.dir, "scratch"), filepath.Join(unknown.dir, "scratch"), active.work, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("reclamation touched %s: %v", path, err)
		}
	}
}

func TestSweepSkippedWhileUnprovenRunRemains(t *testing.T) {
	base := t.TempDir()
	var diagnostics bytes.Buffer
	stale, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := stale.lock.Close(); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(stale.work, "leftover")
	if err := os.MkdirAll(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	next, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer next.lock.Close()
	root := filepath.Join(base, runsDirectory)
	want := filepath.Join(root, isolatedWorkName([]string{stale.id}))
	if next.work != want {
		t.Fatalf("new work %s does not use the stable isolated root %s", next.work, want)
	}
	if err := os.WriteFile(filepath.Join(next.work, "payload"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Fatalf("sweep ran while an unproven run remained: %v", err)
	}
	if err := next.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(next.work); err != nil {
		t.Fatalf("isolated work was removed while an unproven run remained: %v", err)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Fatalf("exit swept work while an unproven run remained: %v", err)
	}

	retry, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.lock.Close()
	if retry.work != next.work {
		t.Fatalf("work root changed with the same unproven runs: %s vs %s", retry.work, next.work)
	}
	if err := retry.remove(); err != nil {
		t.Fatal(err)
	}

	failed, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	failedWork := failed.work
	if failedWork != next.work {
		t.Fatalf("new run work root = %s, want %s", failedWork, next.work)
	}
	if err := failed.lock.Close(); err != nil {
		t.Fatal(err)
	}
	rotated, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer rotated.lock.Close()
	if rotated.work == failedWork {
		t.Fatalf("work root reused after its owner became unproven: %s", rotated.work)
	}
	if err := rotated.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(failedWork); err != nil {
		t.Fatalf("previous isolated work root was swept while its run remained: %v", err)
	}
}

func TestReapRetriesAfterIsolatedWorkSweepFailure(t *testing.T) {
	base := t.TempDir()
	run, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	completeCleanupProof(t, run)
	if err := run.lock.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, runsDirectory)
	isolated := filepath.Join(root, isolatedWorkName([]string{strings.Repeat("a", 32)}))
	if err := os.Symlink(t.TempDir(), isolated); err != nil {
		t.Fatal(err)
	}

	var stdout, diagnostics bytes.Buffer
	if err := reclaimExistingWork(base, &stdout, &diagnostics); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(run.dir); err != nil {
		t.Fatalf("run record was removed after a failed sweep: %v", err)
	}
	assertRetainedPreviousRun(t, diagnostics.String(), run.dir, "refusing non-private directory")

	if err := os.Remove(isolated); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(isolated, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := reclaimExistingWork(base, &stdout, &diagnostics); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(run.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run record survived the successful retry: %v", err)
	}
	if _, err := os.Lstat(isolated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated work root survived the successful retry: %v", err)
	}
}

func TestRemovePreservesRetryProofWhenSweepFails(t *testing.T) {
	base := t.TempDir()
	run, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, runsDirectory)
	isolated := filepath.Join(root, isolatedWorkName([]string{strings.Repeat("b", 32)}))
	if err := os.Symlink(t.TempDir(), isolated); err != nil {
		t.Fatal(err)
	}
	if err := run.remove(); err == nil || !strings.Contains(err.Error(), "refusing non-private directory") {
		t.Fatalf("remove with an unsafe isolated root = %v, want sweep failure", err)
	}
	if _, err := os.Stat(run.dir); err != nil {
		t.Fatalf("run record was removed after a failed sweep: %v", err)
	}
	if err := run.lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(isolated); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(isolated, 0o700); err != nil {
		t.Fatal(err)
	}

	var stdout, diagnostics bytes.Buffer
	if err := reclaimExistingWork(base, &stdout, &diagnostics); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(run.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run record survived the successful retry: %v", err)
	}
	if _, err := os.Lstat(isolated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated work root survived the successful retry: %v", err)
	}
}

func TestRemoveRetriesAfterReadOnlyIsolatedWorkFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove entries from a read-only directory")
	}
	base := t.TempDir()
	run, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, runsDirectory)
	isolated := filepath.Join(root, isolatedWorkName([]string{strings.Repeat("c", 32)}))
	if err := os.Mkdir(isolated, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(isolated, "payload"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(isolated, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := run.remove(); err == nil {
		t.Fatal("remove succeeded with a read-only isolated work root")
	}
	if _, err := os.Stat(run.dir); err != nil {
		t.Fatalf("run record was removed after a failed sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(run.dir, removeReadyFile)); err != nil {
		t.Fatalf("removal proof was lost after a failed sweep: %v", err)
	}
	if err := run.lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(isolated, 0o700); err != nil {
		t.Fatal(err)
	}

	var stdout, diagnostics bytes.Buffer
	if err := reclaimExistingWork(base, &stdout, &diagnostics); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(run.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run record survived the successful retry: %v", err)
	}
	if _, err := os.Lstat(isolated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated work root survived the successful retry: %v", err)
	}
}

func TestRemoveFilesMissingRunIsNoop(t *testing.T) {
	run := testRun{dir: filepath.Join(t.TempDir(), "missing")}
	if err := run.removeFiles(); err != nil {
		t.Fatalf("removeFiles on a missing run = %v", err)
	}
}

func TestRemoveFilesRejectsRunDirectorySymlink(t *testing.T) {
	base := t.TempDir()
	external := t.TempDir()
	sentinel := filepath.Join(external, "sentinel")
	if err := os.WriteFile(sentinel, []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "run-linked")
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}
	run := testRun{dir: link}
	if err := run.removeFiles(); err == nil {
		t.Fatal("removeFiles followed a run directory symlink")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("external file removed through run directory symlink: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("run directory symlink removed: %v", err)
	}
}
