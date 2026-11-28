//go:build solaris

package buildcache

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func readFilesystemSpace(path string) (spaceStats, bool, error) {
	var stat unix.Statvfs_t
	if err := unix.Statvfs(path, &stat); err != nil {
		return spaceStats{}, true, fmt.Errorf("inspect build cache filesystem: %w", err)
	}
	blockSize := stat.Frsize
	if blockSize == 0 {
		blockSize = stat.Bsize
	}
	if blockSize == 0 {
		return spaceStats{}, true, fmt.Errorf("inspect build cache filesystem: invalid block size")
	}
	stats, err := spaceStatsFromBlocks(blockSize, stat.Bavail, stat.Blocks)
	return stats, true, err
}
