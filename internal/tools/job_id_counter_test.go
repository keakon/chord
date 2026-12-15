package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
)

func TestJobIDLockWaitRespectsStartCancellation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHORD_CONFIG_HOME", dir)
	path := filepath.Join(dir, jobIDCounterFileName)
	lock, err := config.LockConfigMutation(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		r := &JobRegistry{jobs: make(map[string]*job)}
		_, err := r.start(ctx, jobStartRequest{Command: "echo sample"})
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

func TestNextPersistentJobIDResumesSequence(t *testing.T) {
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

func TestNextPersistentJobIDSerializesProcesses(t *testing.T) {
	const count = 8
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	start := make(chan struct{})
	ids := make(chan string, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for range count {
		wg.Go(func() {
			<-start
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJobIDCounterHelperProcess$")
			cmd.Env = append(os.Environ(), "CHORD_TEST_JOB_ID_COUNTER_DIR="+dir)
			out, err := cmd.Output()
			if err != nil {
				errs <- err
				return
			}
			id, _, _ := bytes.Cut(out, []byte("\n"))
			ids <- string(bytes.TrimSpace(id))
		})
	}
	close(start)
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Errorf("job ID helper process: %v", err)
	}
	seen := make(map[string]bool, count)
	for id := range ids {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			t.Errorf("job id %q is not numeric: %v", id, err)
		}
		if seen[id] {
			t.Errorf("duplicate job id %q", id)
		}
		seen[id] = true
	}
	if len(seen) != count {
		t.Fatalf("got %d unique ids, want %d", len(seen), count)
	}
}

func TestJobIDCounterHelperProcess(t *testing.T) {
	dir := os.Getenv("CHORD_TEST_JOB_ID_COUNTER_DIR")
	if dir == "" {
		return
	}
	id, err := nextPersistentJobID(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintln(os.Stdout, id)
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

func TestAllocateJobIDUsesPersistentConfigHomeCounter(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	t.Setenv("CHORD_CONFIG_HOME", configDir)
	for i, want := range []string{"1", "2"} {
		got, err := allocateJobID(t.Context())
		if err != nil {
			t.Fatalf("allocateJobID call %d: %v", i+1, err)
		}
		if got != want {
			t.Fatalf("allocateJobID call %d = %q, want %q", i+1, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(configDir, jobIDCounterFileName)); err != nil {
		t.Fatalf("job ID counter not persisted in config home: %v", err)
	}
}
