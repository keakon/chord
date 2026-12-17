package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestJobIDLockWaitRespectsStartCancellation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, jobIDCounterFileName)
	unlock, err := acquireJobIDCounter(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := nextPersistentJobID(ctx, dir)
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
		got, err := nextPersistentJobID(t.Context(), dir)
		if err != nil {
			t.Fatalf("nextPersistentJobID call %d: %v", i+1, err)
		}
		if got != want {
			t.Fatalf("nextPersistentJobID call %d = %q, want %q", i+1, got, want)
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
			got, err := nextPersistentJobID(t.Context(), dir)
			if err != nil {
				t.Fatalf("nextPersistentJobID: %v", err)
			}
			if got != tc.wantNextID {
				t.Fatalf("next job id = %q, want %q", got, tc.wantNextID)
			}
		})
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
			id, err := nextPersistentJobID(ctx, dir)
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
		t.Errorf("nextPersistentJobID: %v", err)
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
		got, err := nextPersistentJobID(t.Context(), firstSession)
		if err != nil {
			t.Fatalf("first session allocation %d: %v", i+1, err)
		}
		if got != want {
			t.Fatalf("first session allocation %d = %q, want %q", i+1, got, want)
		}
	}
	if got, err := nextPersistentJobID(t.Context(), secondSession); err != nil || got != "1" {
		t.Fatalf("second session first allocation = %q, %v; want 1, nil", got, err)
	}
}

func TestNextPersistentJobIDRejectsCorruptCounter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, jobIDCounterFileName)
	if err := os.WriteFile(path, []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatalf("write corrupt counter: %v", err)
	}
	if id, err := nextPersistentJobID(t.Context(), dir); err == nil {
		t.Fatalf("nextPersistentJobID = %q, want an error for corrupt counter", id)
	}
}

func TestNextPersistentJobIDHasNoPrefix(t *testing.T) {
	id, err := nextPersistentJobID(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("nextPersistentJobID: %v", err)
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
