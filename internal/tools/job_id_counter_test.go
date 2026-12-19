package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestJobIDLockWaitRespectsStartCancellation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, jobIDCounterFileName)
	unlock, err := acquireSessionCounter(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := allocateJobID(ctx, dir)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("start = %v, want deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("start kept waiting for the job id lock after cancellation")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled start touched the counter: %v", err)
	}
}

func TestNextPersistentJobIDInitializesSessionSequence(t *testing.T) {
	dir := t.TempDir()
	for i, want := range []string{"1", "2"} {
		got, err := allocateJobID(t.Context(), dir)
		if err != nil {
			t.Fatalf("allocateJobID call %d: %v", i+1, err)
		}
		if got != want {
			t.Fatalf("allocateJobID call %d = %q, want %q", i+1, got, want)
		}
	}
}

func TestEnsureJobIDCounterAtLeastAdvancesWithoutAllocating(t *testing.T) {
	for _, tc := range []struct {
		name       string
		current    uint64
		floor      uint64
		wantNextID string
	}{
		{name: "initialize from floor", floor: 7, wantNextID: "8"},
		{name: "raise existing counter", current: 5, floor: 7, wantNextID: "8"},
		{name: "preserve higher counter", current: 8, floor: 7, wantNextID: "9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.current > 0 {
				counter := filepath.Join(dir, jobIDCounterFileName)
				if err := os.WriteFile(counter, []byte(strconv.FormatUint(tc.current, 10)+"\n"), 0o600); err != nil {
					t.Fatalf("write initial counter: %v", err)
				}
			}
			if err := EnsureJobIDCounterAtLeast(t.Context(), dir, tc.floor); err != nil {
				t.Fatalf("EnsureJobIDCounterAtLeast: %v", err)
			}
			got, err := allocateJobID(t.Context(), dir)
			if err != nil {
				t.Fatalf("allocateJobID: %v", err)
			}
			if got != tc.wantNextID {
				t.Fatalf("next job id = %q, want %q", got, tc.wantNextID)
			}
		})
	}
}

func TestEnsureJobIDCounterAtLeastMigratesLegacyIDsAtZeroFloor(t *testing.T) {
	sessionDir := t.TempDir()
	logDir := sessionJobLogsDir(sessionDir)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "36.log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err != nil {
		t.Fatalf("EnsureJobIDCounterAtLeast: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(sessionDir, jobIDCounterFileName))
	if err != nil {
		t.Fatalf("read migrated counter: %v", err)
	}
	if string(data) != "36\n" {
		t.Fatalf("migrated counter = %q, want 36", data)
	}
}

func TestEnsureJobIDCounterAtZeroFloorLeavesEmptySessionAllocatable(t *testing.T) {
	sessionDir := t.TempDir()
	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err != nil {
		t.Fatalf("EnsureJobIDCounterAtLeast: %v", err)
	}

	id, err := allocateJobID(t.Context(), sessionDir)
	if err != nil {
		t.Fatalf("allocateJobID: %v", err)
	}
	if id != "1" {
		t.Fatalf("first job id = %q, want 1", id)
	}
}

func TestEnsureJobIDCounterAtLeastPropagatesLegacyScanErrorAtZeroFloor(t *testing.T) {
	sessionDir := t.TempDir()
	subagentsDir := filepath.Join(sessionDir, "subagents")
	if err := os.MkdirAll(subagentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(subagentsDir, "mailbox.jsonl")
	if err := os.WriteFile(path, []byte("{invalid json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err == nil {
		t.Fatal("EnsureJobIDCounterAtLeast = nil, want legacy scan error")
	}
	if _, err := os.Stat(filepath.Join(sessionDir, jobIDCounterFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("counter file exists after failed legacy scan: %v", err)
	}
	if id, err := allocateJobID(t.Context(), sessionDir); err == nil {
		t.Fatalf("allocateJobID = %q, want legacy scan error", id)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, jobIDCounterFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("counter file exists after failed allocation: %v", err)
	}

	if err := os.WriteFile(path, []byte("{\"message_id\":\"job-result-41\"}\n"), 0o600); err != nil {
		t.Fatalf("repair legacy mailbox: %v", err)
	}
	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err != nil {
		t.Fatalf("EnsureJobIDCounterAtLeast after repair: %v", err)
	}
	id, err := allocateJobID(t.Context(), sessionDir)
	if err != nil {
		t.Fatalf("allocateJobID after clean migration: %v", err)
	}
	if id != "42" {
		t.Fatalf("first job id after clean migration = %q, want 42", id)
	}
}

func TestEnsureJobIDCounterAtLeastRetriesLegacyScanBeforeClearingFailure(t *testing.T) {
	sessionDir := t.TempDir()
	subagentsDir := filepath.Join(sessionDir, "subagents")
	if err := os.MkdirAll(subagentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(subagentsDir, "mailbox.jsonl")
	if err := os.WriteFile(path, []byte("{\"message_id\":\"job-result-41\"}\nnot-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err == nil {
		t.Fatal("EnsureJobIDCounterAtLeast = nil, want corrupt legacy mailbox error")
	}
	if err := os.WriteFile(filepath.Join(sessionDir, jobIDCounterFileName), []byte("5\n"), 0o600); err != nil {
		t.Fatalf("write stale counter: %v", err)
	}
	if err := os.WriteFile(path, []byte("{\"message_id\":\"job-result-41\"}\n"), 0o600); err != nil {
		t.Fatalf("repair legacy mailbox: %v", err)
	}

	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err != nil {
		t.Fatalf("EnsureJobIDCounterAtLeast after repair: %v", err)
	}
	id, err := allocateJobID(t.Context(), sessionDir)
	if err != nil {
		t.Fatalf("allocateJobID after clean migration: %v", err)
	}
	if id != "42" {
		t.Fatalf("first job id after clean migration = %q, want 42", id)
	}
}

func TestEnsureJobIDCounterAtLeastRetriesDirectorySyncBeforeClearingFailure(t *testing.T) {
	sessionDir := t.TempDir()
	syncErr := errors.New("directory sync failed")
	syncCalls := 0
	syncDir := func(string) error {
		syncCalls++
		if syncCalls == 1 {
			return syncErr
		}
		return nil
	}

	if _, err := ensureJobIDCounterAtLeast(t.Context(), sessionDir, 41, syncDir); !errors.Is(err, syncErr) {
		t.Fatalf("initial migration error = %v, want %v", err, syncErr)
	}
	if syncCalls != 1 {
		t.Fatalf("directory sync calls after initial migration = %d, want 1", syncCalls)
	}
	counter, err := os.ReadFile(filepath.Join(sessionDir, jobIDCounterFileName))
	if err != nil {
		t.Fatalf("read counter after sync failure: %v", err)
	}
	if string(counter) != "41\n" {
		t.Fatalf("counter after sync failure = %q, want 41", counter)
	}

	got, err := ensureJobIDCounterAtLeast(t.Context(), sessionDir, 0, syncDir)
	if err != nil || got != 41 {
		t.Fatalf("retry migration = %d, %v; want 41, nil", got, err)
	}
	if syncCalls != 2 {
		t.Fatalf("directory sync calls after retry = %d, want 2", syncCalls)
	}
	id, err := allocateJobID(t.Context(), sessionDir)
	if err != nil {
		t.Fatalf("allocateJobID after successful sync retry: %v", err)
	}
	if id != "42" {
		t.Fatalf("job ID after successful sync retry = %q, want 42", id)
	}
}

func TestNextPersistentJobIDSerializesConcurrentAllocations(t *testing.T) {
	const count = 32
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	ids := make(chan string, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for range count {
		wg.Go(func() {
			<-start
			id, err := allocateJobID(ctx, dir)
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		})
	}
	close(start)
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Errorf("allocateJobID: %v", err)
	}

	seen := make(map[uint64]bool, count)
	for id := range ids {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			t.Errorf("job id %q is not numeric: %v", id, err)
			continue
		}
		if seen[n] {
			t.Errorf("duplicate job id %q", id)
		}
		seen[n] = true
	}
	if len(seen) != count {
		t.Fatalf("got %d unique ids, want %d", len(seen), count)
	}
	for i := 1; i <= count; i++ {
		if !seen[uint64(i)] {
			t.Errorf("job id %d was not allocated", i)
		}
	}
}

func TestNextPersistentJobIDIsIndependentPerSession(t *testing.T) {
	firstSession := t.TempDir()
	secondSession := t.TempDir()
	for i, want := range []string{"1", "2"} {
		got, err := allocateJobID(t.Context(), firstSession)
		if err != nil {
			t.Fatalf("first session allocation %d: %v", i+1, err)
		}
		if got != want {
			t.Fatalf("first session allocation %d = %q, want %q", i+1, got, want)
		}
	}
	if got, err := allocateJobID(t.Context(), secondSession); err != nil || got != "1" {
		t.Fatalf("second session first allocation = %q, %v; want 1, nil", got, err)
	}
}

func TestNextPersistentJobIDRejectsCorruptCounter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, jobIDCounterFileName)
	if err := os.WriteFile(path, []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatalf("write corrupt counter: %v", err)
	}
	if id, err := allocateJobID(t.Context(), dir); err == nil {
		t.Fatalf("allocateJobID = %q, want an error for corrupt counter", id)
	}
}

func TestNextPersistentJobIDHasNoPrefix(t *testing.T) {
	id, err := allocateJobID(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("allocateJobID: %v", err)
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		t.Fatalf("job id %q is not numeric: %v", id, err)
	}
	if id != "1" {
		t.Fatalf("first job id = %q, want 1", id)
	}
}

func TestLegacyJobIDRecordsSeedSessionCounter(t *testing.T) {
	sessionDir := t.TempDir()
	logDir := sessionJobLogsDir(sessionDir)
	outboxDir := jobResultOutboxRoot(sessionDir)
	subagentsDir := filepath.Join(sessionDir, "subagents")
	for _, dir := range []string{logDir, outboxDir, subagentsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"7.log", "12-2.log", "9.log.1"} {
		if err := os.WriteFile(filepath.Join(logDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "20.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentsDir, "tasks.json"), []byte(`[{"pending_job_ids":["43"]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentsDir, "mailbox.jsonl"), []byte("{\"message_id\":\"job-result-41\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentsDir, "tasks.archive.jsonl"), []byte("{\"task\":{\"pending_job_ids\":[\"42\"]}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := allocateJobID(t.Context(), sessionDir)
	if err != nil {
		t.Fatalf("allocateJobID: %v", err)
	}
	if id != "44" {
		t.Fatalf("first migrated job id = %q, want 44", id)
	}
}

func TestAllocateJobIDRejectsTrailingTasksJSONValue(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{name: "second JSON value", data: `[{"pending_job_ids":["41"]}][{"pending_job_ids":["43"]}]`},
		{name: "trailing garbage", data: `[{"pending_job_ids":["41"]}] trailing`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionDir := t.TempDir()
			t.Cleanup(func() { clearJobIDCounterMigrationFailure(sessionDir) })
			subagentsDir := filepath.Join(sessionDir, "subagents")
			if err := os.MkdirAll(subagentsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			tasksPath := filepath.Join(subagentsDir, "tasks.json")
			if err := os.WriteFile(tasksPath, []byte(tc.data), 0o600); err != nil {
				t.Fatalf("write tasks.json fixture: %v", err)
			}

			if id, err := allocateJobID(t.Context(), sessionDir); err == nil {
				t.Fatalf("allocateJobID = %q, want malformed tasks.json to fail closed", id)
			}
			if _, err := os.Stat(filepath.Join(sessionDir, jobIDCounterFileName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("counter exists after rejecting malformed tasks.json: %v", err)
			}
		})
	}
}

func TestAllocateJobIDRejectsEmptyTasksJSON(t *testing.T) {
	sessionDir := t.TempDir()
	t.Cleanup(func() { clearJobIDCounterMigrationFailure(sessionDir) })
	subagentsDir := filepath.Join(sessionDir, "subagents")
	if err := os.MkdirAll(subagentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tasksPath := filepath.Join(subagentsDir, "tasks.json")
	if err := os.WriteFile(tasksPath, nil, 0o600); err != nil {
		t.Fatalf("write empty tasks.json fixture: %v", err)
	}

	if id, err := allocateJobID(t.Context(), sessionDir); err == nil {
		t.Fatalf("allocateJobID = %q, want empty tasks.json to fail closed", id)
	} else if !strings.Contains(err.Error(), "empty tasks.json") {
		t.Fatalf("allocateJobID error = %v, want explicit empty tasks.json error", err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, jobIDCounterFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("counter exists after rejecting empty tasks.json: %v", err)
	}
}

func TestAllocateJobIDUsesSessionCounter(t *testing.T) {
	sessionDir := t.TempDir()
	for i, want := range []string{"1", "2"} {
		got, err := allocateJobID(t.Context(), sessionDir)
		if err != nil {
			t.Fatalf("allocateJobID call %d: %v", i+1, err)
		}
		if got != want {
			t.Fatalf("allocateJobID call %d = %q, want %q", i+1, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(sessionDir, jobIDCounterFileName)); err != nil {
		t.Fatalf("job ID counter not persisted in session: %v", err)
	}
}
