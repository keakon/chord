//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/keakon/chord/internal/externalsupervisor"
)

const (
	runsDirectory = "chord-test-runs"
	workDirectory = "work"
	registryLock  = ".lock"
	activeLock    = "active.lock"
	readyFile     = "reclaimable"
)

// retainedRunDiagnostic reports a previous run directory kept in place while
// this command's setup continues: the cause is per-directory evidence or
// removal failure, not a failure of the current command.
const retainedRunDiagnostic = "test-runner: previous run directory retained; continuing setup: %s: %v\n"

type testRun struct {
	dir  string
	id   string
	lock *os.File
}

// work is the temporary root shared by every run: Go test result caching keys
// on environment variables the test process reads, including the TMPDIR value
// that t.TempDir and os.TempDir resolve, so a per-run directory value would
// force uncached reruns of unchanged packages. Its path stays stable even
// when its contents are reclaimed between runs.
func (r *testRun) work() string { return filepath.Join(filepath.Dir(r.dir), workDirectory) }

func newRun(base string, diagnostics io.Writer) (*testRun, error) {
	root, err := filepath.Abs(filepath.Join(base, runsDirectory))
	if err != nil {
		return nil, fmt.Errorf("resolve run root: %w", err)
	}
	if err = os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create run root: %w", err)
	}
	if err = privateDirectory(root); err != nil {
		return nil, err
	}
	registry, err := lockFile(filepath.Join(root, registryLock), false)
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	if err = reclaimIdleWork(root, diagnostics); err != nil {
		return nil, err
	}
	id, err := externalsupervisor.NewRunID()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "run-"+id)
	if err = os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create test run: %w", err)
	}
	lock, err := lockFile(filepath.Join(dir, activeLock), false)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	run := &testRun{dir: dir, id: id, lock: lock}
	if err := os.Mkdir(run.work(), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		_ = lock.Close()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("create test work directory: %w", err)
	}
	return run, nil
}

// reclaimExistingWork is used before passing over a nearly full test volume.
// An absent workspace or registry lock is not evidence that we own anything.
func reclaimExistingWork(base string, diagnostics io.Writer) error {
	root := filepath.Join(base, runsDirectory)
	if err := privateDirectory(root); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	registry, err := openLock(filepath.Join(root, registryLock), syscall.O_RDWR, syscall.LOCK_EX)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer registry.Close()
	return reclaimIdleWork(root, diagnostics)
}

func reclaimIdleWork(root string, diagnostics io.Writer) error {
	if err := reapRuns(root, diagnostics); err != nil {
		return err
	}
	return sweepWorkRoot(root)
}

// sweepWorkRoot reclaims the shared work root when no run directory survives:
// run directories cover both live commands (held active locks) and unproven
// cleanups, whose processes may still write into the root. A skipped sweep
// only delays space reclaim; correctness never depends on it.
func sweepWorkRoot(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read test runs: %w", err)
	}
	for _, entry := range entries {
		id := strings.TrimPrefix(entry.Name(), "run-")
		if strings.HasPrefix(entry.Name(), "run-") && externalsupervisor.ValidRunID(id) {
			return nil
		}
	}
	if err := os.RemoveAll(filepath.Join(root, workDirectory)); err != nil {
		return fmt.Errorf("sweep test work root: %w", err)
	}
	return nil
}

func reapRuns(root string, diagnostics io.Writer) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read test runs: %w", err)
	}
	for _, entry := range entries {
		id := strings.TrimPrefix(entry.Name(), "run-")
		if !strings.HasPrefix(entry.Name(), "run-") || !externalsupervisor.ValidRunID(id) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if err := privateDirectory(dir); err != nil {
			fmt.Fprintf(diagnostics, retainedRunDiagnostic, dir, err)
			continue
		}
		// Do not create missing lock files: incomplete registration is not
		// evidence that another process has stopped using the directory.
		lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			continue
		}
		if err != nil {
			fmt.Fprintf(diagnostics, retainedRunDiagnostic, dir, err)
			continue
		}
		run := testRun{dir: dir, id: id, lock: lock}
		if err := run.ready(); err != nil {
			fmt.Fprintf(diagnostics, retainedRunDiagnostic, dir, err)
		} else if err := run.removeFiles(); err != nil {
			// Recovery must not fail the new command: the stale directory is
			// proven complete, so keeping it with a diagnostic lets the next
			// run retry while this one proceeds.
			fmt.Fprintf(diagnostics, retainedRunDiagnostic, dir, err)
		}
		_ = lock.Close()
	}
	return nil
}

func (r *testRun) ready() error {
	receipt, err := externalsupervisor.LoadReceipt(r.dir, r.id)
	if err != nil {
		return fmt.Errorf("read process cleanup receipt: %w", err)
	}
	if !receipt.Cleanup.Proven {
		return fmt.Errorf("process group cleanup is unproven: %s", receipt.Cleanup.Note)
	}
	data, err := os.ReadFile(filepath.Join(r.dir, readyFile))
	if err != nil {
		return fmt.Errorf("cleanup evidence unavailable: %w", err)
	}
	if string(data) != r.id {
		return errors.New("cleanup evidence belongs to another run")
	}
	return nil
}

func (r *testRun) remove() error {
	root := filepath.Dir(r.dir)
	registry, err := lockFile(filepath.Join(root, registryLock), false)
	if err != nil {
		return err
	}
	defer registry.Close()
	if err := r.removeFiles(); err != nil {
		return err
	}
	return sweepWorkRoot(root)
}

func (r *testRun) removeFiles() error {
	// Keep ownership and cleanup evidence if removal fails, so a later run
	// can retry without guessing whether processes exited. The shared work
	// root is intentionally left in place: concurrent runs write into it,
	// and sweepWorkRoot reclaims its contents once no run directory remains.
	if err := os.RemoveAll(r.dir); err != nil {
		return fmt.Errorf("remove test run: %w", err)
	}
	return nil
}

func privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect directory %s: %w", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ok || stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("refusing non-private directory %s", path)
	}
	return nil
}

func lockFile(path string, nonblocking bool) (*os.File, error) {
	operation := syscall.LOCK_EX
	if nonblocking {
		operation |= syscall.LOCK_NB
	}
	return openLock(path, syscall.O_CREAT|syscall.O_RDWR, operation)
}

func openLock(path string, flags, operation int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	if err := syscall.Flock(fd, operation); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return file, nil
}
