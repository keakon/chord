package recovery

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/pathutil"
	"github.com/keakon/chord/internal/privatefs"
)

// CopyCompactionArchives copies the source session's history-*.md compaction
// archives into newDir. A positive boundary keeps the fork-history rule of
// copying only archives with index < boundary (the boundary's own archive is
// still inline in the forked transcript); a non-positive boundary copies every
// history-*.md present so a transcript fork owns every archive its checkpoint
// cards can reference. Only the .md archives are copied; their .status.json
// provenance stays with the source session, whose generation ids it references.
func CopyCompactionArchives(srcDir, newDir string, boundary int) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "history-") || !strings.HasSuffix(name, ".md") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "history-"), ".md"))
		if err != nil || n < 1 || (boundary > 0 && n >= boundary) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			return fmt.Errorf("read archive %s: %w", name, err)
		}
		if err := privatefs.WriteFile(newDir, filepath.Join(newDir, name), data); err != nil {
			return fmt.Errorf("copy archive %s: %w", name, err)
		}
	}
	return nil
}

// CheckpointHistoryMapHasSourcePath reports whether a compaction checkpoint's
// archived-history map lists an archive under srcPrefix.
func CheckpointHistoryMapHasSourcePath(content, srcPrefix string) bool {
	if srcPrefix == "" {
		return false
	}
	lines := strings.Split(content, "\n")
	inHistoryMap := false
	for _, line := range lines {
		if strings.HasPrefix(line, message.CompactionArchiveMapHeading) {
			inHistoryMap = true
			continue
		}
		if !inHistoryMap {
			continue
		}
		if after, ok := strings.CutPrefix(line, "- "); ok {
			ref := strings.TrimSpace(after)
			if checkpointHistoryMapSourcePath(ref, srcPrefix) {
				return true
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), message.CompactionArchiveMapEnd) {
			break
		}
	}
	return false
}

func checkpointHistoryMapSourcePath(ref, srcPrefix string) bool {
	if separator := strings.Index(ref, ": "); separator >= 0 {
		ref = ref[:separator]
	}
	if !strings.HasPrefix(ref, srcPrefix+"/history-") {
		return false
	}
	rest := strings.TrimPrefix(ref, srcPrefix+"/history-")
	if len(rest) < len(".md") || !strings.HasSuffix(rest, ".md") {
		return false
	}
	index := strings.TrimSuffix(rest, ".md")
	if index == "" {
		return false
	}
	for _, r := range index {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// RelocateCheckpointPaths repoints a compaction checkpoint's archived-history
// references from the source session's directory to the fork's own copy. The
// compaction pipeline writes the map as AbbreviateHome(srcDir/history-N.md), so
// the session directory itself surfaces as AbbreviateHome(srcDir); rewriting
// those exact history-map path lines to the fork prefix makes the fork
// self-contained — reading the map's paths lands in the fork's session
// directory whether or not the source survives. Text outside the history map
// is left unchanged.
func RelocateCheckpointPaths(msg message.Message, srcDir, newDir string) message.Message {
	if !msg.IsCompactionSummary {
		return msg
	}
	srcPrefix := pathutil.AbbreviateHome(srcDir)
	dstPrefix := pathutil.AbbreviateHome(newDir)
	if srcPrefix == "" || srcPrefix == dstPrefix {
		return msg
	}
	lines := strings.Split(msg.Content, "\n")
	inHistoryMap := false
	for i, line := range lines {
		if strings.HasPrefix(line, message.CompactionArchiveMapHeading) {
			inHistoryMap = true
			continue
		}
		if !inHistoryMap {
			continue
		}
		if strings.HasPrefix(line, "- ") {
			prefix := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			ref := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			if checkpointHistoryMapSourcePath(ref, srcPrefix) {
				lines[i] = prefix + "- " + dstPrefix + strings.TrimPrefix(ref, srcPrefix)
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), message.CompactionArchiveMapEnd) {
			break
		}
	}
	msg.Content = strings.Join(lines, "\n")
	return msg
}
