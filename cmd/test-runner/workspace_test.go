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

func TestSweepRemovesWorkRootWhenNoRunsRemain(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, runsDirectory)
	work := filepath.Join(root, workDirectory)
	if err := os.MkdirAll(filepath.Join(work, "go-build123"), 0o700); err != nil {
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
		receipt := externalsupervisor.Receipt{Version: 2, RunID: run.id, Cleanup: externalsupervisor.Cleanup{Proven: true}}
		data, marshalErr := jsonx.Marshal(receipt)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := os.WriteFile(filepath.Join(run.dir, run.id+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(run.dir, readyFile), []byte(run.id), 0o600); err != nil {
			t.Fatal(err)
		}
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
		!strings.Contains(output, "shared test work retained") {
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
	if next.work != filepath.Join(next.dir, workDirectory) {
		t.Fatalf("new work %s is not isolated under %s", next.work, next.dir)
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
	if _, err := os.Stat(next.work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private work survived cleanup: %v", err)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Fatalf("exit swept work while an unproven run remained: %v", err)
	}
}
