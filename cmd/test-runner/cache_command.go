//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

	runStateReclaimable  = "reclaimable"
	runStateNotFound     = "run directory not found"
	orphanProofRetention = 72 * time.Hour
	// reapObservationWindow keeps an explicit reap conservative: even with a
	// start receipt proving the group is gone, a short grace covers a process
	// that is winding down and any late-arriving output witness.
	reapObservationWindow = 10 * time.Minute
)

func runCacheCommand(command string, args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintf(stderr, "usage: test-runner %s [test-temp-root]\n", command)
		return 2
	}
	cacheBase, err := os.UserCacheDir()
	if err != nil {
		fmt.Fprintln(stderr, "test-runner: resolve cache directory:", err)
		return 1
	}
	runBase := os.TempDir()
	if len(args) == 1 {
		runBase = args[0]
	}
	return runCacheCommandAt(command, filepath.Join(cacheBase, "chord", "build-cache"), runBase, stdout, stderr)
}

func runCacheCommandAt(command, cacheRoot, runBase string, stdout, stderr io.Writer) int {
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
		return reportCacheStatus(cache, runBase, stdout, stderr)
	case cacheTrimCommand:
		return reportCacheTrim(cache, runBase, stdout, stderr)
	case cacheReapCommand:
		return reportCacheReap(cache, runBase, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "usage: test-runner %s|%s|%s [test-temp-root]\n",
			cacheStatusCommand, cacheTrimCommand, cacheReapCommand)
		return 2
	}
}

func reportCacheStatus(cache *buildcache.Cache, runBase string, stdout, stderr io.Writer) int {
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
		if externalsupervisor.ValidRunID(user.ID) {
			runState = inspectRunState(runBase, user.ID)
		}
		fmt.Fprintf(stdout, "  %q: boot=%s age=%s record=%s run=%s\n",
			user.ID, user.Boot, user.Age.Round(time.Second), recordState, runState)
	}
	return 0
}

func reportCacheTrim(cache *buildcache.Cache, runBase string, stdout, stderr io.Writer) int {
	result, err := cache.TrimWithOwnerProbe(reclaimableOwner(runBase))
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
// stricter than automatic trim: a run directory must exist, its active lock
// must be free, and a start receipt with a bound process group must prove that
// group has ended. A normal cleanup receipt with ready evidence still wins.
// Automatic trim keeps its 72h fallback and is deliberately unchanged.
func reportCacheReap(cache *buildcache.Cache, runBase string, stdout, stderr io.Writer) int {
	result, err := cache.TrimWithOwnerProbe(reapableOwner(runBase))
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

// reapableOwner is the explicit-reap probe. Unlike the automatic path it does
// not rely on age alone: the bound process identity in a start receipt must
// prove the process group ended, and a short observation window must have
// elapsed. This keeps the output-EOF guarantee of ready() authoritative while
// allowing a supervisor killed mid-run to be reclaimed with real evidence.
func reapableOwner(base string) func(string, time.Duration) bool {
	return func(id string, age time.Duration) bool {
		return cacheOwnerReapable(base, id, age)
	}
}

func cacheOwnerReapable(base, id string, age time.Duration) bool {
	if !externalsupervisor.ValidRunID(id) {
		return false
	}
	if age <= reapObservationWindow {
		return false
	}
	for _, candidate := range candidateRunBases(base) {
		root, err := filepath.Abs(filepath.Join(candidate, runsDirectory))
		if err != nil {
			return false
		}
		if err := privateDirectory(root); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			continue
		}
		dir := filepath.Join(root, "run-"+id)
		if err := privateDirectory(dir); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			continue
		}
		lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDONLY, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false
		}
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
	return false
}

// reclaimableOwner requires a known run directory before reclaiming a current-boot
// usage record. A missing directory can belong to a run in another temporary root.
func reclaimableOwner(base string) func(string, time.Duration) bool {
	return func(id string, age time.Duration) bool {
		return cacheOwnerGone(base, id, age)
	}
}

func cacheOwnerGone(base, id string, age time.Duration) bool {
	if !externalsupervisor.ValidRunID(id) {
		return false
	}
	for _, candidate := range candidateRunBases(base) {
		root, err := filepath.Abs(filepath.Join(candidate, runsDirectory))
		if err != nil {
			return false
		}
		if err := privateDirectory(root); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			continue
		}
		dir := filepath.Join(root, "run-"+id)
		if err := privateDirectory(dir); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			continue
		}
		lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDONLY, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false
		}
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
		if age <= orphanProofRetention {
			return false
		}
		proven, err := externalsupervisor.ProveGroupGone(receipt)
		return err == nil && proven
	}
	return false
}

func candidateRunBases(base string) []string {
	// The read-only resolver reports the RAM candidate even when this run
	// used a disk fallback. Inspect those locations without probing for writes.
	bases := []string{base}
	if tmp := os.TempDir(); tmp != base {
		bases = append(bases, tmp)
	}
	if base != "/tmp" && os.TempDir() != "/tmp" {
		bases = append(bases, "/tmp")
	}
	if runtime.GOOS == "darwin" {
		volumes, err := os.ReadDir("/Volumes")
		if err == nil {
			for _, volume := range volumes {
				if volume.IsDir() && strings.HasPrefix(volume.Name(), "ChordTestRam-") {
					bases = append(bases, filepath.Join("/Volumes", volume.Name()))
				}
			}
		}
	}
	return bases
}

func inspectRunState(base, id string) string {
	for _, candidate := range candidateRunBases(base) {
		state, found := inspectRunAtBase(candidate, id)
		if found {
			return state
		}
	}
	return runStateNotFound
}

func inspectRunAtBase(base, id string) (string, bool) {
	root, err := filepath.Abs(filepath.Join(base, runsDirectory))
	if err != nil {
		return "run root unavailable", true
	}
	if err := privateDirectory(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		return "run root unavailable", true
	}
	dir := filepath.Join(root, "run-"+id)
	if err := privateDirectory(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		return "run directory unavailable", true
	}
	registry, err := openLock(filepath.Join(root, registryLock), syscall.O_RDONLY, syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return "run registry busy", true
	}
	if errors.Is(err, os.ErrNotExist) {
		return "run registry missing", true
	}
	if err != nil {
		return "run registry unavailable", true
	}
	defer registry.Close()

	lock, err := openLock(filepath.Join(dir, activeLock), syscall.O_RDONLY, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return "active", true
	}
	if errors.Is(err, os.ErrNotExist) {
		return "active lock missing", true
	}
	if err != nil {
		return "active lock unavailable", true
	}
	defer lock.Close()
	if err := (&testRun{dir: dir, id: id}).ready(); err != nil {
		return "cleanup unproven: " + err.Error(), true
	}
	return runStateReclaimable, true
}
