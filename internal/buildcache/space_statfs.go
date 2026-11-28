//go:build aix || darwin || dragonfly || freebsd || linux

package buildcache

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func readFilesystemSpace(path string) (spaceStats, bool, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return spaceStats{}, true, fmt.Errorf("inspect build cache filesystem: %w", err)
	}
	stats, err := spaceStatsFromBlocks(stat.Bsize, stat.Bavail, stat.Blocks)
	return stats, true, err
}
