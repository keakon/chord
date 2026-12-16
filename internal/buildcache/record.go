//go:build unix

package buildcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type userRecord struct {
	BootID string `json:"boot_id,omitempty"`
	RunDir string `json:"run_dir,omitempty"`
}

// ownerProbe reports whether a current-boot usage record has no live owner.
// It receives the run id, the recorded run directory, and the record age so
// callers with access to supervisor evidence can apply a conservative
// retention window without scanning guessed temporary roots.
type ownerProbe func(id, runDir string, age time.Duration) bool

func (c *Cache) reapUsersWithProbe(bootID string, probe ownerProbe) (live, reaped int, err error) {
	dir := filepath.Join(c.root, "users")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("read build cache users: %w", err)
	}
	now := time.Now()
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		record, ok := readUserRecord(path)
		if !ok || bootID == "" {
			live++
			continue
		}
		if record.BootID == bootID {
			info, statErr := entry.Info()
			age := time.Duration(0)
			if statErr == nil {
				age = now.Sub(info.ModTime())
			}
			if probe != nil && age > 0 && probe(entry.Name(), record.RunDir, age) {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return live, reaped, fmt.Errorf("remove reclaimed build cache user: %w", err)
				}
				reaped++
				continue
			}
			live++
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return live, reaped, fmt.Errorf("remove stale build cache user: %w", err)
		}
		reaped++
	}
	return live, reaped, nil
}

func readUserRecord(path string) (userRecord, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return userRecord{}, false
	}
	var record userRecord
	if json.Unmarshal(data, &record) != nil || record.BootID == "" || !filepath.IsAbs(record.RunDir) {
		return userRecord{}, false
	}
	return record, true
}
