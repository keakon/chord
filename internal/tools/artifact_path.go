package tools

import (
	"io/fs"
	"strings"
)

func IsCanonicalArtifactPath(relPath string) bool {
	if relPath == "" || strings.TrimSpace(relPath) != relPath || strings.ContainsRune(relPath, '\\') ||
		strings.ContainsRune(relPath, '\x00') || hasWindowsVolumePrefix(relPath) {
		return false
	}
	if relPath == "." || !fs.ValidPath(relPath) {
		return false
	}
	return true
}

func hasWindowsVolumePrefix(relPath string) bool {
	return len(relPath) >= 2 &&
		((relPath[0] >= 'A' && relPath[0] <= 'Z') || (relPath[0] >= 'a' && relPath[0] <= 'z')) &&
		relPath[1] == ':'
}
