package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	testTempVolume        = "/Volumes/ChordTestRam"
	testTempPrivatePrefix = testTempVolume + "-"
	testTempShm           = "/dev/shm"
)

// doctorTempDirWarning reports an inherited temporary directory that points at
// the memory-backed test scratch. The managed runner sets these variables only
// for the test command, so an inherited value means long-lived Chord processes
// and their children will leave scratch on that filesystem too.
func doctorTempDirWarning() string {
	if os.Getenv("CHORD_TEST_RUNNER_ACTIVE") == "1" {
		return ""
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR"} {
		value := os.Getenv(key)
		if value == "" {
			continue
		}
		if pointsAtTestTempDir(value) {
			return fmt.Sprintf("%s=%s is inherited by Chord; Chord and its child processes will keep temporary files on the test RAM disk. Scope the variable to test commands instead.", key, value)
		}
	}
	return ""
}

func pointsAtTestTempDir(value string) bool {
	path := filepath.Clean(value)
	if path == testTempVolume || strings.HasPrefix(path, testTempPrivatePrefix) {
		return true
	}
	return path == testTempShm || strings.HasPrefix(path, testTempShm+string(filepath.Separator))
}
