//go:build unix

package buildcache

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func noSpaceProbe(string) (spaceStats, bool, error) {
	return spaceStats{}, false, nil
}

func TestSpaceStatsFromBlocks(t *testing.T) {
	for _, tc := range []struct {
		size, available, total int64
	}{
		{0, 10, 20},
		{-1, 10, 20},
		{4096, -1, 20},
		{4096, 10, -1},
	} {
		if stats, err := spaceStatsFromBlocks(tc.size, tc.available, tc.total); err == nil || stats != (spaceStats{}) {
			t.Errorf("blocks (%d, %d, %d): stats=%+v error=%v, want invalid block counts", tc.size, tc.available, tc.total, stats, err)
		}
	}
	stats, err := spaceStatsFromBlocks(uint32(4096), int64(0), uint64(20))
	if err != nil || stats != (spaceStats{total: 81920}) {
		t.Errorf("mixed block counts: stats=%+v error=%v", stats, err)
	}
	stats, err = spaceStatsFromBlocks(uint32(4096), uint64(10), ^uint64(0))
	if err != nil || stats != (spaceStats{available: 40960, total: ^uint64(0)}) {
		t.Errorf("large unsigned block count: stats=%+v error=%v", stats, err)
	}
}

func TestSpaceRecoveryMarginUsesQuarterOrOneGiB(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available uint64
		total     uint64
		low       bool
	}{
		{name: "quarter capacity", available: 512<<20 - 1, total: 2 << 30, low: true},
		{name: "quarter capacity reached", available: 512 << 20, total: 2 << 30},
		{name: "one gibibyte", available: 1<<30 - 1, total: 8 << 30, low: true},
		{name: "one gibibyte reached", available: 1 << 30, total: 8 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := spaceStats{available: tc.available, total: tc.total}
			if got := stats.belowRecoveryMargin(); got != tc.low {
				t.Fatalf("belowRecoveryMargin() = %v, want %v", got, tc.low)
			}
		})
	}
}

func TestTrimRemovesOldEntriesUntilFilesystemSpaceRecovers(t *testing.T) {
	c := newCache(t)
	now := time.Now()
	old := fixture(t, c, 1, 11, now.Add(-time.Hour))
	newest := fixture(t, c, 2, 17, now)
	reads := 0
	probe := func(string) (spaceStats, bool, error) {
		reads++
		available := uint64(500 << 20)
		if reads == 2 {
			available = 1 << 30
		}
		return spaceStats{available: available, total: 8 << 30}, true, nil
	}

	result, err := c.trimWithProbe(policy{high: 100, low: 50}, probe, nil)
	if err != nil || !result.Scanned || result.Before != 28 || result.After != 17 || result.Removed != 1 || result.LowSpace || result.OverBudget {
		t.Fatalf("space trim: %+v, %v", result, err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old entry retained: %v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest entry removed: %v", err)
	}
}

func TestTrimContinuesPastSparseEntriesWhenSpaceDoesNotRecover(t *testing.T) {
	c := newCache(t)
	now := time.Now()
	var paths []string
	for i := range 3 {
		paths = append(paths, fixture(t, c, i+1, 64<<20, now.Add(time.Duration(i)*time.Minute)))
	}
	reads := 0
	probe := func(string) (spaceStats, bool, error) {
		reads++
		return spaceStats{available: 512 << 20, total: 8 << 30}, true, nil
	}

	result, err := c.trimWithProbe(policy{high: 1 << 30, low: 512 << 20}, probe, nil)
	if err != nil || !result.Scanned || result.Before != 192<<20 || result.After != 0 || result.Removed != len(paths) || !result.LowSpace || result.OverBudget {
		t.Fatalf("sparse space trim: %+v, %v", result, err)
	}
	if reads != len(paths)+1 {
		t.Fatalf("filesystem space probes = %d, want %d", reads, len(paths)+1)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("entry retained: %s: %v", path, err)
		}
	}
}

func TestTrimFallsBackToBudgetWhenSpaceMeasurementFails(t *testing.T) {
	for _, tc := range []struct {
		name             string
		failAfterRemoval bool
		wantReads        int
	}{
		{name: "initial measurement", wantReads: 1},
		{name: "measurement after removal", failAfterRemoval: true, wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			now := time.Now()
			oldest := fixture(t, c, 1, 10, now.Add(-2*time.Hour))
			second := fixture(t, c, 2, 5, now.Add(-time.Hour))
			newest := fixture(t, c, 3, 10, now)
			reads := 0
			probe := func(string) (spaceStats, bool, error) {
				reads++
				if !tc.failAfterRemoval || reads > 1 {
					return spaceStats{}, true, fmt.Errorf("space query failed")
				}
				return spaceStats{available: 512 << 20, total: 8 << 30}, true, nil
			}

			result, err := c.trimWithProbe(policy{high: 20, low: 10}, probe, nil)
			if err == nil || err.Error() != "space query failed" {
				t.Fatalf("trim error = %v, want space query failure", err)
			}
			if !result.Scanned || result.Before != 25 || result.After != 10 || result.Removed != 2 || result.OverBudget {
				t.Fatalf("budget fallback: %+v", result)
			}
			if result.LowSpace {
				t.Fatalf("LowSpace = true after space became unknown")
			}
			if reads != tc.wantReads {
				t.Fatalf("filesystem space probes = %d, want %d", reads, tc.wantReads)
			}
			for _, path := range []string{oldest, second} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("budget entry retained: %s: %v", path, err)
				}
			}
			if _, err := os.Stat(newest); err != nil {
				t.Fatalf("newest entry removed after measurement failed: %v", err)
			}
		})
	}
}

func TestTrimAtStartupScansOnlyForLowSpaceWithoutOldRecords(t *testing.T) {
	for _, tc := range []struct {
		name       string
		available  uint64
		wantScans  bool
		wantRemove int
	}{
		{name: "healthy filesystem", available: 1 << 30},
		{name: "low filesystem", available: 512 << 20, wantScans: true, wantRemove: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			path := fixture(t, c, 1, 11, time.Now())
			reads := 0
			probe := func(string) (spaceStats, bool, error) {
				reads++
				available := tc.available
				if reads > 1 {
					available = 1 << 30
				}
				return spaceStats{available: available, total: 8 << 30}, true, nil
			}

			result, err := c.trimAtStartupWithOwnerProbe("current-boot", probe, nil)
			if err != nil || result.Scanned != tc.wantScans || result.Removed != tc.wantRemove || result.Users != 0 || result.Reaped != 0 {
				t.Fatalf("startup trim: %+v, %v", result, err)
			}
			if _, err := os.Stat(path); tc.wantRemove == 1 && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("low-space entry retained: %v", err)
			} else if tc.wantRemove == 0 && err != nil {
				t.Fatalf("healthy startup changed cache: %v", err)
			}
		})
	}
}

func TestTrimAtStartupDoesNotScanWhenSpaceMeasurementFails(t *testing.T) {
	c := newCache(t)
	path := fixture(t, c, 1, 11, time.Now())
	probe := func(string) (spaceStats, bool, error) {
		return spaceStats{}, true, fmt.Errorf("space query failed")
	}

	result, err := c.trimAtStartupWithOwnerProbe("current-boot", probe, nil)
	if err == nil || err.Error() != "space query failed" || result.Scanned || result.Removed != 0 {
		t.Fatalf("startup measurement failure: %+v, %v", result, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("startup measurement failure changed cache: %v", err)
	}
}

func TestTrimAtStartupScansWhenReapingPreviousBootEvenIfSpaceIsHealthy(t *testing.T) {
	c := newCache(t)
	path := fixture(t, c, 1, 9<<30, time.Now())
	writeRecord(t, c, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", userRecord{BootID: "previous-boot", RunDir: testRecordRunDir})
	probe := func(string) (spaceStats, bool, error) {
		return spaceStats{available: 2 << 30, total: 8 << 30}, true, nil
	}

	result, err := c.trimAtStartupWithOwnerProbe("current-boot", probe, nil)
	if err != nil || !result.Scanned || result.Reaped != 1 || result.Removed != 1 {
		t.Fatalf("stale startup trim: %+v, %v", result, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("over-budget entry retained after stale record reaped: %v", err)
	}
}

func TestTrimAtStartupUsesCacheFilesystemPathForSpaceProbe(t *testing.T) {
	c := newCache(t)
	want := c.Dir()
	seen := ""
	probe := func(path string) (spaceStats, bool, error) {
		seen = path
		return spaceStats{available: 2 << 30, total: 8 << 30}, true, nil
	}
	if _, err := c.trimAtStartupWithOwnerProbe("current-boot", probe, nil); err != nil {
		t.Fatal(err)
	}
	if seen != want {
		t.Fatalf("space probe path = %q, want %q", seen, want)
	}
}
