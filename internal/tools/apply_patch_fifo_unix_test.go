//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type heldApplyPatchFIFO struct {
	reader int
	writer int
}

func holdApplyPatchFIFO(t *testing.T, path string) *heldApplyPatchFIFO {
	t.Helper()
	if err := makeNamedPipeForTest(path); err != nil {
		t.Fatal(err)
	}
	reader, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(reader)
		t.Fatal(err)
	}
	fifo := &heldApplyPatchFIFO{reader: reader, writer: writer}
	t.Cleanup(fifo.close)
	return fifo
}

func (f *heldApplyPatchFIFO) closeWriter() {
	if f.writer >= 0 {
		_ = unix.Close(f.writer)
		f.writer = -1
	}
}

func (f *heldApplyPatchFIFO) close() {
	f.closeWriter()
	if f.reader >= 0 {
		_ = unix.Close(f.reader)
		f.reader = -1
	}
}

func applyPatchFIFOOperationWithTimeout(t *testing.T, label string, operation func() error, releaseFIFO func()) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- operation()
	}()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		releaseFIFO()
		select {
		case err := <-done:
			t.Fatalf("%s blocked on FIFO; returned only after release: %v", label, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s remained blocked after FIFO release", label)
		}
		return nil
	}
}

func TestCommitMutationPlanRejectsFIFOReplacementWithoutBlocking(t *testing.T) {
	t.Run("source", func(t *testing.T) {
		dir := t.TempDir()
		source := filepath.Join(dir, "source.txt")
		if err := os.WriteFile(source, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: source.txt\n@@\n-before\n+after\n*** End Patch"
		plan, err := BuildApplyPatchPlan(context.Background(), patch, dir)
		if err != nil {
			t.Fatal(err)
		}
		if removeErr := os.Remove(source); removeErr != nil {
			t.Fatal(removeErr)
		}
		fifo := holdApplyPatchFIFO(t, source)
		err = applyPatchFIFOOperationWithTimeout(t, "CommitMutationPlan", func() error {
			return CommitMutationPlan(plan)
		}, fifo.closeWriter)
		if err == nil || !strings.Contains(err.Error(), "source changed after planning") {
			t.Fatalf("err = %v, want source-change rejection", err)
		}
	})

	for _, targetBeforeExists := range []bool{true, false} {
		name := "missing target"
		if targetBeforeExists {
			name = "existing target"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "source.txt")
			target := filepath.Join(dir, "target.txt")
			if err := os.WriteFile(source, []byte("source\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if targetBeforeExists {
				if writeErr := os.WriteFile(target, []byte("target\n"), 0o644); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			patch := "*** Begin Patch\n*** Update File: source.txt\n*** Move to: target.txt\n@@\n-source\n+moved\n*** End Patch"
			plan, err := BuildApplyPatchPlan(context.Background(), patch, dir)
			if err != nil {
				t.Fatal(err)
			}
			if targetBeforeExists {
				if removeErr := os.Remove(target); removeErr != nil {
					t.Fatal(removeErr)
				}
			}
			fifo := holdApplyPatchFIFO(t, target)
			err = applyPatchFIFOOperationWithTimeout(t, "CommitMutationPlan", func() error {
				return CommitMutationPlan(plan)
			}, fifo.closeWriter)
			if err == nil || !strings.Contains(err.Error(), "move target changed after planning") {
				t.Fatalf("err = %v, want move-target-change rejection", err)
			}
			assertApplyPatchFile(t, source, "source\n")
		})
	}

	t.Run("rollback target", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target.txt")
		fifo := holdApplyPatchFIFO(t, target)
		mutation := PlannedMutation{
			Kind:               MutationMove,
			TargetPath:         target,
			TargetBeforeExists: true,
			TargetBeforeBytes:  []byte("before\n"),
			TargetBeforeMode:   0o644,
		}
		err := applyPatchFIFOOperationWithTimeout(t, "rollbackMoveTarget", func() error {
			return rollbackMoveTarget(mutation)
		}, fifo.closeWriter)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err = %v, want FIFO rejection", err)
		}
		info, statErr := os.Lstat(target)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("target mode = %v, want FIFO preserved", info.Mode())
		}
	})
}
