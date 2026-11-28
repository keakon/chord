//go:build unix && !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package buildcache

func readFilesystemSpace(string) (spaceStats, bool, error) {
	return spaceStats{}, false, nil
}
