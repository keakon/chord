//go:build unix

package buildcache

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type policy struct {
	high, low int64
}

type spaceStats struct {
	available uint64
	total     uint64
}

type spaceProbe func(string) (spaceStats, bool, error)

// Frequent builds must not grow the shared cache without bound. Eviction is
// least-recently-modified first, so the newest entries survive; recent work
// only pays for rebuilding what fell outside the budget.
var defaultPolicy = policy{high: 8 << 30, low: 6 << 30}

// Result reports logical bytes of Go cache entries, including executable
// directories but excluding tools, fuzz corpora and metadata.
type Result struct {
	Scanned    bool
	Before     int64
	After      int64
	Removed    int
	Users      int
	Reaped     int // stale ownership records removed before scanning
	OverBudget bool
	// LowSpace reports whether the final successful filesystem-space check remained below the recovery margin.
	LowSpace     bool
	RegistryBusy bool
}

type entry struct {
	path string
	size int64
	time time.Time
	dir  bool
}

func (c *Cache) trimWithProbe(p policy, probe spaceProbe, initial *spaceStats) (Result, error) {
	result := Result{Scanned: true}
	var space spaceStats
	var supported bool
	var spaceErr error
	if initial != nil {
		space = *initial
		supported = true
	} else {
		space, supported, spaceErr = probe(c.Dir())
	}
	entries, total, err := c.scan()
	if err != nil {
		if spaceErr != nil {
			err = errors.Join(spaceErr, err)
		}
		return result, err
	}
	result.Before = total
	result.After = total
	budgetTriggered := result.Before > p.high
	lowSpace := supported && space.belowRecoveryMargin()
	spaceTriggered := lowSpace
	if !budgetTriggered && !spaceTriggered {
		result.LowSpace = lowSpace
		return result, spaceErr
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if order := a.time.Compare(b.time); order != 0 {
			return order
		}
		return cmp.Compare(a.path, b.path)
	})
	for _, file := range entries {
		if (!budgetTriggered || result.After <= p.low) && !spaceTriggered {
			break
		}
		var err error
		if file.dir {
			err = os.RemoveAll(file.path)
		} else {
			err = os.Remove(file.path)
		}
		if err != nil {
			err = fmt.Errorf("remove cache entry: %w", err)
			if spaceErr != nil {
				err = errors.Join(spaceErr, err)
			}
			return result, err
		}
		result.After -= file.size
		result.Removed++
		if spaceTriggered {
			space, supported, err = probe(c.Dir())
			if err != nil {
				spaceErr = errors.Join(spaceErr, err)
				spaceTriggered = false
				lowSpace = false
				continue
			}
			if !supported {
				spaceTriggered = false
				lowSpace = false
				continue
			}
			lowSpace = space.belowRecoveryMargin()
			spaceTriggered = lowSpace
		}
	}
	result.OverBudget = result.After > p.high
	result.LowSpace = lowSpace
	return result, spaceErr
}

func (s spaceStats) belowRecoveryMargin() bool {
	return s.available < min(uint64(1<<30), s.total/4)
}

type statBlockValue interface {
	int32 | int64 | uint32 | uint64
}

func spaceStatsFromBlocks[B, A, T statBlockValue](blockSize B, availableBlocks A, totalBlocks T) (spaceStats, error) {
	// Statfs field types vary by platform. Check signed values before converting.
	if blockSize <= 0 || availableBlocks < 0 || totalBlocks < 0 {
		return spaceStats{}, errors.New("inspect build cache filesystem: invalid block counts")
	}
	return spaceStats{
		available: blocksToBytes(uint64(blockSize), uint64(availableBlocks)),
		total:     blocksToBytes(uint64(blockSize), uint64(totalBlocks)),
	}, nil
}

func blocksToBytes(blockSize, blocks uint64) uint64 {
	if blockSize != 0 && blocks > ^uint64(0)/blockSize {
		return ^uint64(0)
	}
	return blockSize * blocks
}

func (c *Cache) scan() ([]entry, int64, error) {
	var entries []entry
	for i := range 256 {
		dir := filepath.Join(c.Dir(), fmt.Sprintf("%02x", i))
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("inspect cache bucket: %w", err)
		}
		if !info.IsDir() {
			continue
		}
		files, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("read cache bucket: %w", err)
		}
		for _, file := range files {
			if !cacheName(file.Name()) || !strings.HasPrefix(file.Name(), info.Name()) {
				continue
			}
			stat, err := file.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, 0, fmt.Errorf("inspect cache entry: %w", err)
			}
			path := filepath.Join(dir, file.Name())
			size, ok, err := cacheEntrySize(path, stat)
			if err != nil {
				return nil, 0, err
			}
			if !ok {
				continue
			}
			entries = append(entries, entry{path, size, stat.ModTime(), stat.IsDir()})
		}
	}
	var total int64
	for _, file := range entries {
		total += file.size
	}
	return entries, total, nil
}

func cacheEntrySize(path string, info os.FileInfo) (int64, bool, error) {
	if info.Mode().IsRegular() {
		return info.Size(), true, nil
	}
	if !info.IsDir() || !strings.HasSuffix(info.Name(), "-d") {
		return 0, false, nil
	}
	// Go stores an executable as a single regular file inside its output-ID
	// directory. Other shapes are not ours to remove.
	files, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read cached executable: %w", err)
	}
	if len(files) != 1 {
		return 0, false, nil
	}
	executable, err := files[0].Info()
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("inspect cached executable: %w", err)
	}
	return executable.Size(), executable.Mode().IsRegular(), nil
}

func cacheName(name string) bool {
	if len(name) != 66 || (name[64:] != "-a" && name[64:] != "-d") {
		return false
	}
	for _, ch := range name[:64] {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}
