//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/keakon/chord/internal/buildcache"
	"github.com/keakon/chord/internal/externalsupervisor"
)

const (
	cacheStatusCommand = "--cache-status"
	cacheTrimCommand   = "--cache-trim"
	cacheReapCommand   = "--cache-reap"
	cacheVolumeLow     = "Cache volume is still low on space after cleanup."

	runStateReclaimable = "reclaimable"
	runStateNotFound    = "run directory not found"
	// orphanProofRetention bounds how long a current-boot record without a
	// supervisor receipt keeps automatic eviction disabled once its active lock
	// is free. A disk-full run can fail to persist its receipt, and holding
	// such a record for days lets the cache refill the volume it blocked.
	orphanProofRetention = time.Hour
	// unprovenCleanupRetention keeps a record whose receipt exists but whose
	// cleanup is unproven protected. ProveGroupGone only rules out the recorded
	// process group; a descendant that escaped it may still hold an output pipe
	// or use the cache, so only the long fallback may release the record.
	unprovenCleanupRetention = 72 * time.Hour
	// reapObservationWindow keeps explicit reclamation conservative: even with
	// a start receipt proving the group is gone, a short grace covers a process
	// that is winding down and any late-arriving output witness.
	reapObservationWindow = 10 * time.Minute
)

func runCacheCommand(command string, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "usage: test-runner %s\n", command)
		return 2
	}
	cacheBase, err := os.UserCacheDir()
	if err != nil {
		fmt.Fprintln(stderr, "test-runner: resolve cache directory:", err)
		return 1
	}
	return runCacheCommandAt(command, filepath.Join(cacheBase, "chord", "build-cache"), stdout, stderr)
}

func runCacheCommandAt(command, cacheRoot string, stdout, stderr io.Writer) int {
	cache, err := buildcache.OpenExisting(cacheRoot)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stdout, "Build cache is not initialized.")
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "test-runner:", err)
		return 1
	}
	switch command {
	case cacheStatusCommand:
		return reportCacheStatus(cache, stdout, stderr)
	case cacheTrimCommand:
		return reportCacheTrim(cache, stdout, stderr)
	case cacheReapCommand:
		return reportCacheReap(cache, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "usage: test-runner %s|%s|%s\n",
			cacheStatusCommand, cacheTrimCommand, cacheReapCommand)
		return 2
	}
}

func reportCacheStatus(cache *buildcache.Cache, stdout, stderr io.Writer) int {
	inspection, err := cache.Inspect()
	if err != nil {
		fmt.Fprintln(stderr, "test-runner: inspect build cache:", err)
		return 1
	}
	if inspection.RegistryBusy {
		fmt.Fprintln(stdout, "Build cache status unavailable: its usage registry is busy.")
		return 0
	}
	fmt.Fprintf(stdout, "Build cache logical size: %.2f GiB\n", float64(inspection.LogicalBytes)/(1<<30))
	if inspection.Approximate {
		fmt.Fprintln(stdout, "Size may change while registered or unverified users are present.")
	}
	if !inspection.RegistryAvailable {
		fmt.Fprintln(stdout, "Usage registry lock is missing; user state was read without serialization.")
	}
	if len(inspection.Users) == 0 {
		fmt.Fprintln(stdout, "Usage records: none")
		return 0
	}
	fmt.Fprintf(stdout, "Usage records: %d\n", len(inspection.Users))
	for _, user := range inspection.Users {
		recordState := "valid"
		if !user.RecordOK {
			recordState = "invalid or unreadable"
		}
		runState := "not checked"
		if user.RecordOK && externalsupervisor.ValidRunID(user.ID) {
			runState = inspectRunState(user.RunDir, user.ID)
		}
		fmt.Fprintf(stdout, "  %q: boot=%s age=%s record=%s run=%s\n",
			user.ID, user.Boot, user.Age.Round(time.Second), recordState, runState)
	}
	return 0
}

func reportCacheTrim(cache *buildcache.Cache, stdout, stderr io.Writer) int {
	result, err := cache.TrimWithOwnerProbe(cacheOwnerGone)
	if result.RegistryBusy {
		fmt.Fprintln(stdout, "Cache trim deferred: its usage registry is busy.")
		return 0
	}
	if result.Users > 0 {
		fmt.Fprintf(stdout, "Cache trim skipped: %d usage record(s) may still have live owners.\n", result.Users)
	} else if result.Removed > 0 {
		fmt.Fprintf(stdout, "Removed %.2f GiB of cache entries (%d entries); %.2f GiB retained.\n",
			float64(result.Before-result.After)/(1<<30), result.Removed, float64(result.After)/(1<<30))
	} else if result.Scanned && !result.LowSpace && err == nil {
		fmt.Fprintf(stdout, "Cache is within budget: %.2f GiB; no entries removed.\n", float64(result.After)/(1<<30))
	}
	if result.Reaped > 0 {
		fmt.Fprintf(stdout, "Removed %d stale build cache usage record(s).\n", result.Reaped)
	}
	if result.OverBudget {
		fmt.Fprintln(stdout, "Cache remains over budget after cleanup.")
	}
	if result.LowSpace {
		fmt.Fprintln(stdout, cacheVolumeLow)
	}
	if err != nil {
		fmt.Fprintln(stderr, "test-runner: trim build cache:", err)
		return 1
	}
	return 0
}

// reportCacheReap reclaims usage records whose owner is provably gone. It is
// stricter than automatic trim: the recorded run directory must exist, its
// active lock must be free, and a start receipt with a bound process group
// must prove that group has ended. A normal cleanup receipt with ready evidence
// still wins.
func reportCacheReap(cache *buildcache.Cache, stdout, stderr io.Writer) int {
	result, err := cache.TrimWithOwnerProbe(cacheOwnerReapable)
	if result.RegistryBusy {
		fmt.Fprintln(stdout, "Cache reap deferred: its usage registry is busy.")
		return 0
	}
	if result.Users > 0 {
		fmt.Fprintf(stdout, "Cache reap retained %d usage record(s) without proof of a gone owner.\n", result.Users)
	}
	if result.Reaped > 0 {
		fmt.Fprintf(stdout, "Removed %d proven-orphan usage record(s).\n", result.Reaped)
	}
	if result.Scanned && result.Removed > 0 {
		fmt.Fprintf(stdout, "Removed %.2f GiB of cache entries (%d entries).\n",
			float64(result.Before-result.After)/(1<<30), result.Removed)
	}
	if err != nil {
		fmt.Fprintln(stderr, "test-runner: reap build cache:", err)
		return 1
	}
	return 0
}

// recordedRunDir accepts only the private run directory recorded in the usage
// record. Its base must identify the recorded run, so a stale or corrupted
// record can never point reclamation at an unrelated path.
func recordedRunDir(id, runDir string) (string, bool) {
	if !externalsupervisor.ValidRunID(id) || !filepath.IsAbs(runDir) || filepath.Clean(runDir) != runDir || filepath.Base(runDir) != "run-"+id {
		return "", false
	}
	if err := privateDirectory(runDir); err != nil {
		return "", false
	}
	return runDir, true
}

// cacheOwnerReapable is the explicit-reap probe. Unlike the automatic path it
// does not rely on age alone: the bound process identity in a start receipt
// must prove the process group ended, and a short observation window must have
// elapsed. This keeps the output-EOF guarantee of ready() authoritative while
// allowing a supervisor killed mid-run to be reclaimed with real evidence.
func cacheOwnerReapable(id, runDir string, age time.Duration) bool {
	if age <= reapObservationWindow {
		return false
	}
	dir, ok := recordedRunDir(id, runDir)
	if !ok {
		return false
	}
	lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDONLY, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return false
	}
	lock.Close()
	// Complete cleanup evidence is still authoritative and needs no probe.
	if err := (&testRun{dir: dir, id: id}).ready(); err == nil {
		return true
	}
	receipt, err := externalsupervisor.LoadReceipt(dir, id)
	// A final receipt without ready evidence can mean a descendant
	// outside the group still holds an output pipe.
	if err != nil || receipt.Reason != externalsupervisor.ReasonRunning || !receipt.FinishedAt.IsZero() {
		return false
	}
	proven, err := externalsupervisor.ProveGroupGone(receipt)
	return err == nil && proven
}

// cacheOwnerGone is the automatic-trim probe. It verifies only the recorded
// run directory: ready evidence releases a receipt-bearing run immediately, a
// missing receipt relies on the short orphan retention once the active lock is
// free, and an unproven receipt waits for the long fallback plus a gone group.
func cacheOwnerGone(id, runDir string, age time.Duration) bool {
	dir, ok := recordedRunDir(id, runDir)
	if !ok {
		return false
	}
	lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDONLY, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return false
	}
	lock.Close()
	receipt, err := externalsupervisor.LoadReceipt(dir, id)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		// No receipt means the supervisor never recorded this run, so no
		// process identity can be probed at all. Only an aged record whose
		// active lock is free is released, and never a fresh one.
		return age > orphanProofRetention
	}
	if err := (&testRun{dir: dir, id: id}).ready(); err == nil {
		return true
	}
	if age <= unprovenCleanupRetention {
		return false
	}
	proven, err := externalsupervisor.ProveGroupGone(receipt)
	return err == nil && proven
}

func inspectRunState(dir, id string) string {
	if !externalsupervisor.ValidRunID(id) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Base(dir) != "run-"+id {
		return "recorded run directory invalid"
	}
	if _, ok := recordedRunDir(id, dir); !ok {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return runStateNotFound
		}
		return "run directory unavailable"
	}
	root := filepath.Dir(dir)
	registry, err := openLock(filepath.Join(root, registryLock), syscall.O_RDONLY, syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return "run registry busy"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "run registry missing"
	}
	if err != nil {
		return "run registry unavailable"
	}
	defer registry.Close()

	lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDONLY, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return "active"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "active lock missing"
	}
	if err != nil {
		return "active lock unavailable"
	}
	defer lock.Close()
	if err := (&testRun{dir: dir, id: id}).ready(); err != nil {
		return "cleanup unproven: " + err.Error()
	}
	return runStateReclaimable
}
