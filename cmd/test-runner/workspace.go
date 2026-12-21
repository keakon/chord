//go:build unix

package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/keakon/chord/internal/externalsupervisor"
)

const (
	runsDirectory      = "chord-test-runs"
	workDirectory      = "work"
	isolatedWorkPrefix = "work-isolated-"
	registryLock       = ".lock"
	activeLock         = "active.lock"
	readyFile          = "reclaimable"
	removeReadyFile    = "remove-ready"
)

// retainedRunDiagnostic reports a previous run directory kept in place while
// this command's setup continues: the cause is per-directory evidence or
// removal failure, not a failure of the current command.
const retainedRunDiagnostic = "test-runner: previous run directory retained; continuing setup: %s: %v\n"

type testRun struct {
	dir  string
	id   string
	lock *os.File
	work string
}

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
	result, err := reclaimIdleWork(root, diagnostics)
	if err != nil {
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
	work := filepath.Join(root, workDirectory)
	if len(result.unreapedRunIDs) > 0 {
		// Keep scratch separate from unresolved runs, while reusing the same
		// path until another run also becomes unresolved.
		work = filepath.Join(root, isolatedWorkName(result.unreapedRunIDs))
	}
	run := &testRun{dir: dir, id: id, lock: lock, work: work}
	if err := os.Mkdir(run.work, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		_ = lock.Close()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("create test work directory: %w", err)
	}
	if err := privateDirectory(run.work); err != nil {
		_ = lock.Close()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("validate test work directory: %w", err)
	}
	return run, nil
}

// reclaimExistingWork is used before passing over a nearly full test volume.
// An absent workspace or registry lock is not evidence that we own anything.
func reclaimExistingWork(base string, stdout, diagnostics io.Writer) error {
	root := filepath.Join(base, runsDirectory)
	err := privateDirectory(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var registry *os.File
	if err == nil {
		registry, err = openLock(filepath.Join(root, registryLock), syscall.O_RDWR, syscall.LOCK_EX)
	}
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stdout, "test-runner: no registered workspace under %s\n", base)
		return nil
	}
	if err != nil {
		return err
	}
	defer registry.Close()
	result, err := reclaimIdleWork(root, diagnostics)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "test-runner: reclaimed %d completed run(s) under %s\n", result.reaped, root)
	if result.retained {
		fmt.Fprintln(stdout, "test-runner: test work retained because some runs are active or could not be reclaimed")
	} else {
		fmt.Fprintln(stdout, "test-runner: test work is clear")
	}
	return nil
}

type reclamation struct {
	reaped         int
	retained       bool
	unreapedRunIDs []string
}

// sweepWorkRoot reclaims all work roots when no other run directory survives:
// run directories cover both live commands (held active locks) and unproven
// cleanups, whose processes may still write into a root. A skipped sweep only
// delays space reclaim; correctness never depends on it.
func sweepWorkRoot(root, removingRunID string) (retained bool, err error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, fmt.Errorf("read test runs: %w", err)
	}
	for _, entry := range entries {
		id := strings.TrimPrefix(entry.Name(), "run-")
		if strings.HasPrefix(entry.Name(), "run-") && externalsupervisor.ValidRunID(id) && id != removingRunID {
			return true, nil
		}
	}
	if err := os.RemoveAll(filepath.Join(root, workDirectory)); err != nil {
		return false, fmt.Errorf("sweep test work root: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), isolatedWorkPrefix) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if err := privateDirectory(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		}
		if err := os.RemoveAll(path); err != nil {
			return false, fmt.Errorf("sweep isolated test work root: %w", err)
		}
	}
	return false, nil
}

func reclaimIdleWork(root string, diagnostics io.Writer) (reclamation, error) {
	var result reclamation
	entries, err := os.ReadDir(root)
	if err != nil {
		return result, fmt.Errorf("read test runs: %w", err)
	}
	for _, entry := range entries {
		id := strings.TrimPrefix(entry.Name(), "run-")
		if !strings.HasPrefix(entry.Name(), "run-") || !externalsupervisor.ValidRunID(id) {
			continue
		}
		run := testRun{dir: filepath.Join(root, entry.Name()), id: id}
		if removed, err := run.reap(); err != nil {
			result.unreapedRunIDs = append(result.unreapedRunIDs, run.id)
			result.retained = true
			fmt.Fprintf(diagnostics, retainedRunDiagnostic, run.dir, err)
		} else if removed {
			result.reaped++
		} else {
			result.retained = true
		}
	}
	if result.retained {
		return result, nil
	}
	result.retained, err = sweepWorkRoot(root, "")
	return result, err
}

func isolatedWorkName(runIDs []string) string {
	ids := append([]string(nil), runIDs...)
	slices.Sort(ids)
	digest := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return fmt.Sprintf("%s%x", isolatedWorkPrefix, digest)
}

// reap requires the workspace registry lock. An unlocked run alone does not
// prove command cleanup, and a missing lock must never be recreated here.
func (r *testRun) reap() (bool, error) {
	if err := privateDirectory(r.dir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	lock, err := openLock(filepath.Join(r.dir, activeLock), syscall.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := r.ready(); err != nil {
		if removalErr := r.removalReady(); removalErr != nil {
			return false, errors.Join(err, removalErr)
		}
	}
	if _, err := sweepWorkRoot(filepath.Dir(r.dir), r.id); err != nil {
		return false, err
	}
	if err := r.removeFiles(); err != nil {
		return false, err
	}
	return true, nil
}

// reclaimOrphan never waits for the runner: it may be holding active.lock
// while waiting for the supervisor to exit and still needs the receipt.
func (r *testRun) reclaimOrphan() error {
	root := filepath.Dir(r.dir)
	registry, err := openLock(filepath.Join(root, registryLock), syscall.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer registry.Close()
	if removed, err := r.reap(); err != nil || !removed {
		return err
	}
	return nil
}

func (r *testRun) ready() error {
	receipt, err := externalsupervisor.LoadReceipt(r.dir, r.id)
	if err != nil {
		return fmt.Errorf("read process cleanup receipt: %w", err)
	}
	if !receipt.Cleanup.Proven {
		proven, err := externalsupervisor.ProveGroupGone(receipt)
		if err != nil || !proven {
			return fmt.Errorf("process group cleanup is unproven: %s", receipt.Cleanup.Note)
		}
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
	if err := privateDirectory(r.dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := r.markRemovalReady(); err != nil {
		return err
	}
	if _, err := sweepWorkRoot(root, r.id); err != nil {
		return err
	}
	if err := r.removeFiles(); err != nil {
		return err
	}
	return nil
}

// markRemovalReady preserves the caller's cleanup proof if a work-root sweep
// fails before the run directory can be removed.
func (r *testRun) markRemovalReady() error {
	tmp := filepath.Join(r.dir, removeReadyFile+".tmp")
	if err := os.WriteFile(tmp, []byte(r.id), 0o600); err != nil {
		return fmt.Errorf("write test run removal proof: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(r.dir, removeReadyFile)); err != nil {
		return fmt.Errorf("publish test run removal proof: %w", err)
	}
	return nil
}

func (r *testRun) removalReady() error {
	data, err := os.ReadFile(filepath.Join(r.dir, removeReadyFile))
	if err != nil {
		return fmt.Errorf("read test run removal proof: %w", err)
	}
	if string(data) != r.id {
		return errors.New("test run removal proof belongs to another run")
	}
	return nil
}

func (r *testRun) removeFiles() error {
	info, err := os.Lstat(r.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect test run: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing non-directory test run %s", r.dir)
	}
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
