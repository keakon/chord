//go:build unix

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/keakon/chord/internal/buildcache"
	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/jsonx"
)

func TestCacheOwnerGoneRechecksUnprovenReceipt(t *testing.T) {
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

	base := t.TempDir()
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	dir := filepath.Join(base, runsDirectory, "run-"+id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, activeLock), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	receipt := externalsupervisor.Receipt{
		Version:        2,
		RunID:          id,
		ProcessStarted: true,
		PID:            pid,
		PGID:           pgid,
		StartToken:     token,
		Cleanup:        externalsupervisor.Cleanup{Note: "sample identity lookup failed"},
	}
	data, err := jsonx.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if cacheOwnerGone(id, dir, 1) {
		t.Fatal("fresh unproven receipt must stay protected")
	}
	if cacheOwnerGone(id, dir, reapObservationWindow+time.Minute) {
		t.Fatal("unproven receipt must stay protected past the explicit-reap observation window")
	}
	if cacheOwnerGone(id, dir, unprovenCleanupRetention) {
		t.Fatal("unproven receipt must stay protected through the cleanup retention window")
	}
	if !cacheOwnerGone(id, dir, unprovenCleanupRetention+time.Minute) {
		t.Fatal("unproven receipt with a gone group must release the cache owner after cleanup retention")
	}
}

func TestCacheOwnerGoneRequiresAgeForMissingReceipt(t *testing.T) {
	base := t.TempDir()
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	dir := filepath.Join(base, runsDirectory, "run-"+id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, activeLock), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if cacheOwnerGone(id, dir, reapObservationWindow) {
		t.Fatal("fresh record without a receipt must stay protected")
	}
	if cacheOwnerGone(id, dir, orphanProofRetention) {
		t.Fatal("record without a receipt must stay protected through the orphan window")
	}
	if !cacheOwnerGone(id, dir, orphanProofRetention+time.Second) {
		t.Fatal("aged record without a receipt must release the cache owner")
	}
}

func TestCacheOwnerReapableNeedsProvenGoneGroup(t *testing.T) {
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

	base := t.TempDir()
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	dir := filepath.Join(base, runsDirectory, "run-"+id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, activeLock), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	age := reapObservationWindow + time.Hour

	// No receipt: an explicit reap still refuses, unlike the automatic fallback.
	if cacheOwnerReapable(id, dir, age) {
		t.Fatal("a run without a start receipt must not be reaped")
	}

	receipt := externalsupervisor.Receipt{
		Version:        2,
		RunID:          id,
		ProcessStarted: true,
		PID:            pid,
		PGID:           pgid,
		StartToken:     token,
		Reason:         externalsupervisor.ReasonRunning,
	}
	data, err := jsonx.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !cacheOwnerReapable(id, dir, age) {
		t.Fatal("a gone process group with a start receipt must be reaped")
	}
	if cacheOwnerReapable(id, dir, reapObservationWindow/2) {
		t.Fatal("a fresh record must survive the observation window")
	}
}

func TestCacheOwnersRequireRecordedRunDirectory(t *testing.T) {
	base := t.TempDir()
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	other := strings.Repeat("b", 32)
	otherDir := filepath.Join(base, runsDirectory, "run-"+other)
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(base, runsDirectory, "run-"+id)
	age := orphanProofRetention + time.Hour
	for _, runDir := range []string{
		"", "relative/run-" + id, otherDir, missingDir, missingDir + "/",
	} {
		if cacheOwnerGone(id, runDir, age) || cacheOwnerReapable(id, runDir, age) {
			t.Fatalf("unverified run directory accepted: %q", runDir)
		}
	}
}

func TestCacheTrimPreservesActiveOwnerWithRecordedRunDir(t *testing.T) {
	for _, mode := range []string{"startup", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			cacheRoot := filepath.Join(base, "cache")
			cache, err := buildcache.Open(cacheRoot)
			if err != nil {
				t.Fatal(err)
			}
			run, err := newRun(base, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer run.lock.Close()
			if err := cache.Begin(run.id, run.dir); err != nil {
				t.Fatal(err)
			}
			defer cache.End(run.id)
			record := filepath.Join(cacheRoot, "users", run.id)
			age := orphanProofRetention + time.Hour
			old := time.Now().Add(-age)
			if err := os.Chtimes(record, old, old); err != nil {
				t.Fatal(err)
			}
			entry := largeCacheEntry(t, base)
			if cacheOwnerGone(run.id, run.dir, age) {
				t.Fatal("active owner must stay protected when its run directory is recorded")
			}

			if mode == "startup" {
				result, err := cache.TrimAtStartupWithOwnerProbe(cacheOwnerGone)
				if err != nil {
					t.Fatal(err)
				}
				if result.Users != 1 || result.Reaped != 0 || result.Scanned || result.Removed != 0 {
					t.Errorf("startup trim did not preserve the active owner: %+v", result)
				}
			} else {
				var output bytes.Buffer
				if code := runCacheCommandAt(cacheTrimCommand, cacheRoot, &output, &output); code != 0 {
					t.Fatalf("cache trim exit = %d: %s", code, output.String())
				}
				if !strings.Contains(output.String(), "may still have live owners") {
					t.Errorf("missing safe-skip diagnostic: %s", output.String())
				}
			}
			for _, path := range []string{record, entry} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("trim removed active cache state %s: %v", path, err)
				}
			}
		})
	}
}

func TestCacheTrimReclaimsStaleRecordFromRecordedRunDir(t *testing.T) {
	base := t.TempDir()
	runBase := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	cache, err := buildcache.Open(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	run, err := newRun(runBase, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Begin(run.id, run.dir); err != nil {
		t.Fatal(err)
	}
	// Simulate a host that died without removing its run directory or record:
	// the active lock is free, no supervisor receipt exists, and the run root
	// is unrelated to the cache location.
	run.lock.Close()
	record := filepath.Join(cacheRoot, "users", run.id)
	entry := largeCacheEntry(t, base)

	var output bytes.Buffer
	if code := runCacheCommandAt(cacheTrimCommand, cacheRoot, &output, &output); code != 0 {
		t.Fatalf("fresh cache trim exit = %d: %s", code, output.String())
	}
	if !strings.Contains(output.String(), "may still have live owners") {
		t.Fatalf("fresh orphan record lost protection: %s", output.String())
	}

	old := time.Now().Add(-orphanProofRetention - time.Second)
	if err := os.Chtimes(record, old, old); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if code := runCacheCommandAt(cacheTrimCommand, cacheRoot, &output, &output); code != 0 {
		t.Fatalf("aged cache trim exit = %d: %s", code, output.String())
	}
	if !strings.Contains(output.String(), "Removed 1 stale build cache usage record(s).") || !strings.Contains(output.String(), "of cache entries") {
		t.Fatalf("stale record or eviction missing: %s", output.String())
	}
	for _, path := range []string{record, entry} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("idle cache state retained %s: %v", path, err)
		}
	}
}

func TestCacheTrimPreservesRecordWithMissingRunDirectory(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	cache, err := buildcache.Open(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	runDir := filepath.Join(t.TempDir(), runsDirectory, "run-"+id)
	if err := cache.Begin(id, runDir); err != nil {
		t.Fatal(err)
	}
	defer cache.End(id)
	record := filepath.Join(cacheRoot, "users", id)
	old := time.Now().Add(-orphanProofRetention - time.Second)
	if err := os.Chtimes(record, old, old); err != nil {
		t.Fatal(err)
	}
	entry := largeCacheEntry(t, base)

	result, err := cache.TrimWithOwnerProbe(cacheOwnerGone)
	if err != nil || result.Users != 1 || result.Reaped != 0 || result.Scanned || result.Removed != 0 {
		t.Fatalf("missing run directory lost protection: %+v, %v", result, err)
	}
	for _, path := range []string{record, entry} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("missing run directory allowed cache state removal %s: %v", path, err)
		}
	}
}

func assertCacheUsers(t *testing.T, base string, want int) {
	t.Helper()
	users, err := os.ReadDir(filepath.Join(base, "cache", "users"))
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != want {
		t.Fatalf("cache users = %d, want %d", len(users), want)
	}
}

func TestCacheReclaimedOnlyAfterLastCommand(t *testing.T) {
	base := t.TempDir()
	markers := t.TempDir()
	first := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", filepath.Join(markers, "first"))
	startCommand(t, first)
	awaitFile(t, filepath.Join(markers, "first"))
	second := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", filepath.Join(markers, "second"))
	startCommand(t, second)
	awaitFile(t, filepath.Join(markers, "second"))
	assertCacheUsers(t, base, 2)
	third := runnerCommand(t, base, os.Args[0], "child-fixture", "success")
	output, err := third.CombinedOutput()
	if err != nil {
		t.Fatalf("concurrent command failed: %v: %s", err, output)
	}
	if !bytes.Contains(output, []byte("2 registered cache user(s)")) {
		t.Fatalf("missing active users diagnostic: %s", output)
	}
	if bytes.Contains(output, []byte("retained cache usage record")) {
		t.Fatalf("active peers reported as failed cleanup: %s", output)
	}
	assertCacheUsers(t, base, 2)

	entry := largeCacheEntry(t, base)
	_ = first.Process.Signal(syscall.SIGTERM)
	_ = waitCommand(t, first)
	assertCacheUsers(t, base, 1)
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("cache removed while another command was active: %v", err)
	}
	_ = second.Process.Signal(syscall.SIGTERM)
	_ = waitCommand(t, second)
	assertCacheUsers(t, base, 0)
	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Fatalf("idle cache not reclaimed: %v", err)
	}
}

func largeCacheEntry(t *testing.T, base string) string {
	t.Helper()
	bucket := filepath.Join(base, "cache", "go-build", "00")
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(bucket, fmt.Sprintf("%064x-d", 1))
	f, err := os.Create(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(9 << 30); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	return entry
}

func TestKilledRunnerReclaimsCacheWithoutNextCommand(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(t.TempDir(), "started")
	cmd := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", marker)
	startCommand(t, cmd)
	work := string(awaitFile(t, marker))
	entry := largeCacheEntry(t, base)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = waitCommand(t, cmd)
	awaitPathRemoval(t, entry)
	awaitPathRemoval(t, work)
	assertNoRuns(t, base)
}

func TestManagedEnvironmentOverridesOnlyOwnedVariables(t *testing.T) {
	t.Setenv("GOCACHE", "/sample/unmanaged")
	t.Setenv("GOCACHEPROG", "sample-helper")
	t.Setenv("GOFLAGS", "-tags=sample -trimpath")
	t.Setenv("GOTMPDIR", "/sample/unmanaged")
	env := testEnvironment("/sample/work", "/sample/cache")
	for key, want := range map[string]string{
		"GOCACHE": "/sample/cache", "GOCACHEPROG": "",
		"TMPDIR": "/sample/work", "TMP": "/sample/work", "TEMP": "/sample/work", "GOTMPDIR": "/sample/work",
		"GOFLAGS": "-tags=sample -trimpath", "CHORD_TEST_RUNNER_ACTIVE": "1",
	} {
		var matches []string
		for _, entry := range env {
			if strings.HasPrefix(entry, key+"=") {
				matches = append(matches, entry)
			}
		}
		if !slices.Equal(matches, []string{key + "=" + want}) {
			t.Fatalf("%s = %v", key, matches)
		}
	}
}

func TestTrimSkippedDiagnosticReportsRegisteredUsers(t *testing.T) {
	base := t.TempDir()
	cache, err := buildcache.Open(filepath.Join(base, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	if err := cache.Begin(id, filepath.Join(base, runsDirectory, "run-"+id)); err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	trimBuildCache(cache, &diagnostics)
	if output := diagnostics.String(); !strings.Contains(output, "1 registered cache user") {
		t.Fatalf("missing skipped trim diagnostic: %s", output)
	}
	if err := cache.End(id); err != nil {
		t.Fatal(err)
	}
	diagnostics.Reset()
	trimBuildCache(cache, &diagnostics)
	if output := diagnostics.String(); strings.Contains(output, "skipped") {
		t.Fatalf("unexpected skip diagnostic without registered users: %s", output)
	}
}

func TestCacheStatusIsReadOnlyAndReportsRunState(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	cache, err := buildcache.Open(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	run, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer run.lock.Close()
	if err := cache.Begin(run.id, run.dir); err != nil {
		t.Fatal(err)
	}
	defer cache.End(run.id)

	var output bytes.Buffer
	if code := runCacheCommandAt(cacheStatusCommand, cacheRoot, &output, &output); code != 0 {
		t.Fatalf("cache status exit = %d: %s", code, output.String())
	}
	if !strings.Contains(output.String(), "Usage records: 1") || !strings.Contains(output.String(), "run=active") {
		t.Fatalf("status omitted live run state: %s", output.String())
	}
	if got := inspectRunState(run.dir, run.id); got != "active" {
		t.Fatalf("status missed active run in its recorded directory: %s", got)
	}
}

func TestCacheStatusReportsInvalidRecordAndMissingRunDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cache")
	cache, err := buildcache.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	legacyID := strings.Repeat("a", 32)
	legacy := []byte(`{"boot_id":"sample-boot","receipt_dir":"/sample/receipt"}`)
	if err := os.WriteFile(filepath.Join(root, "users", legacyID), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	validID := strings.Repeat("b", 32)
	runDir := filepath.Join(t.TempDir(), runsDirectory, "run-"+validID)
	if err := cache.Begin(validID, runDir); err != nil {
		t.Fatal(err)
	}
	defer cache.End(validID)

	var output bytes.Buffer
	if code := runCacheCommandAt(cacheStatusCommand, root, &output, &output); code != 0 {
		t.Fatalf("cache status exit = %d: %s", code, output.String())
	}
	status := output.String()
	if !strings.Contains(status, legacyID+`"`) || !strings.Contains(status, "record=invalid or unreadable run=not checked") {
		t.Fatalf("legacy record not reported as invalid: %s", status)
	}
	if !strings.Contains(status, validID+`"`) || !strings.Contains(status, "record=valid run="+runStateNotFound) {
		t.Fatalf("missing run directory not reported: %s", status)
	}
	data, err := os.ReadFile(filepath.Join(root, "users", legacyID))
	if err != nil || !bytes.Equal(data, legacy) {
		t.Fatalf("status rewrote legacy record: %q, %v", data, err)
	}
}

func TestCacheStatusDoesNotCreateMissingCache(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing-cache")
	var output bytes.Buffer
	if code := runCacheCommandAt(cacheStatusCommand, root, &output, &output); code != 0 {
		t.Fatalf("cache status exit = %d: %s", code, output.String())
	}
	if !strings.Contains(output.String(), "not initialized") {
		t.Fatalf("missing cache status = %s", output.String())
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created cache directory: %v", err)
	}
}

func TestExplicitCacheTrimPreservesCacheWithRegisteredUser(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	cache, err := buildcache.Open(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	if err := cache.Begin(id, filepath.Join(base, runsDirectory, "run-"+id)); err != nil {
		t.Fatal(err)
	}
	defer cache.End(id)
	entry := largeCacheEntry(t, base)

	var output bytes.Buffer
	if code := runCacheCommandAt(cacheTrimCommand, cacheRoot, &output, &output); code != 0 {
		t.Fatalf("cache trim exit = %d: %s", code, output.String())
	}
	if !strings.Contains(output.String(), "may still have live owners") {
		t.Fatalf("missing safe-skip diagnostic: %s", output.String())
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("explicit trim deleted active cache entry: %v", err)
	}
}

func TestExplicitCacheReapPreservesCacheWithUnprovenUser(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	cache, err := buildcache.Open(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	if err := cache.Begin(id, filepath.Join(base, runsDirectory, "run-"+id)); err != nil {
		t.Fatal(err)
	}
	defer cache.End(id)
	entry := largeCacheEntry(t, base)

	var output bytes.Buffer
	if code := runCacheCommandAt(cacheReapCommand, cacheRoot, &output, &output); code != 0 {
		t.Fatalf("cache reap exit = %d: %s", code, output.String())
	}
	if !strings.Contains(output.String(), "without proof of a gone owner") {
		t.Fatalf("missing safe-skip diagnostic: %s", output.String())
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("cache reap deleted active cache entry: %v", err)
	}
}
