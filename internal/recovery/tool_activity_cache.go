package recovery

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const toolActivityCacheAnchorBytes = 64

// toolActivityRevisionUnavailable marks a journal state that carries no
// classification evidence (missing, unreadable, or malformed). Valid per-agent
// revisions start above this value so a transition to or from unavailable is
// always observable.
const toolActivityRevisionUnavailable uint64 = 1

// toolActivityCacheEntry is the parsed snapshot of the append-only journal.
// The started map and versions map are published as immutable snapshots:
// incremental updates clone them before adding records so a concurrent reader
// holding an earlier map never races with a writer.
type toolActivityCacheEntry struct {
	valid           bool
	info            os.FileInfo
	started         map[ToolActivityKey]struct{}
	err             error
	versions        map[string]uint64
	anchor          []byte
	endsWithNewline bool
}

// LoadToolActivity reads the tool-activity journal and returns the set of
// started tool calls keyed by (agent_id, call_id). A missing journal returns a
// nil set (no classification information available); an existing but empty
// journal returns an empty non-nil set (every tool was read-only or never
// started). Any malformed record makes the journal unusable for classification:
// skipping it could incorrectly label a tool that started as not_started.
//
// The returned map is a shared read-only snapshot and must not be modified.
func (r *RecoveryManager) LoadToolActivity() (map[ToolActivityKey]struct{}, error) {
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	return r.refreshToolActivityCacheLocked()
}

// ToolActivityRevisions returns an opaque revision per agentID that changes
// whenever the started-call evidence for that agent can change. Derived
// transcript caches use it as a cheap invalidation marker that ignores appends
// for unrelated agents. Revisions are meaningful only when compared by the same
// manager with the same agent order.
func (r *RecoveryManager) ToolActivityRevisions(agentIDs []string) []uint64 {
	revisions := make([]uint64, len(agentIDs))
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	started, err := r.refreshToolActivityCacheLocked()
	if err != nil || started == nil {
		for i := range revisions {
			revisions[i] = toolActivityRevisionUnavailable
		}
		return revisions
	}
	versions := r.toolActivityCache.versions
	for i, agentID := range agentIDs {
		if revision, ok := versions[agentID]; ok {
			revisions[i] = revision
		}
	}
	return revisions
}

func (r *RecoveryManager) refreshToolActivityCacheLocked() (map[ToolActivityKey]struct{}, error) {
	path := r.toolActivityPath()
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			r.toolActivityCache = toolActivityCacheEntry{}
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	cached := &r.toolActivityCache
	if cached.valid && toolActivitySameSnapshot(cached.info, info) {
		return cached.started, cached.err
	}
	if cached.valid && cached.err == nil && toolActivityCanAppend(cached, info, f) {
		return r.appendToolActivityCacheLocked(f, cached, info)
	}
	return r.reloadToolActivityCacheLocked(f, info)
}

func toolActivitySameSnapshot(prev, cur os.FileInfo) bool {
	if prev == nil || cur == nil {
		return false
	}
	return prev.Size() == cur.Size() &&
		prev.ModTime().Equal(cur.ModTime()) &&
		os.SameFile(prev, cur)
}

func toolActivityCanAppend(cached *toolActivityCacheEntry, info os.FileInfo, f *os.File) bool {
	if cached.info == nil || info == nil || !os.SameFile(cached.info, info) {
		return false
	}
	prevSize := cached.info.Size()
	if info.Size() <= prevSize || !cached.endsWithNewline {
		return false
	}
	if prevSize == 0 {
		return true
	}
	if len(cached.anchor) == 0 {
		return false
	}
	buf := make([]byte, len(cached.anchor))
	if _, err := f.ReadAt(buf, prevSize-int64(len(cached.anchor))); err != nil {
		return false
	}
	return bytes.Equal(buf, cached.anchor)
}

func (r *RecoveryManager) reloadToolActivityCacheLocked(f *os.File, info os.FileInfo) (map[ToolActivityKey]struct{}, error) {
	started := make(map[ToolActivityKey]struct{})
	versions := make(map[string]uint64)
	seq := r.toolActivityVersionSeq
	if err := parseToolActivityRecords(f, 0, info.Size(), started, versions, &seq); err != nil {
		r.toolActivityCache = toolActivityCacheEntry{valid: true, info: info, err: err}
		return nil, err
	}
	r.toolActivityVersionSeq = seq
	anchor, endsWithNewline := toolActivityAnchor(f, info.Size())
	r.toolActivityCache = toolActivityCacheEntry{
		valid:           true,
		info:            info,
		started:         started,
		versions:        versions,
		anchor:          anchor,
		endsWithNewline: endsWithNewline,
	}
	return started, nil
}

func (r *RecoveryManager) appendToolActivityCacheLocked(f *os.File, cached *toolActivityCacheEntry, info os.FileInfo) (map[ToolActivityKey]struct{}, error) {
	newStarted := cloneToolActivityStarted(cached.started)
	newVersions := cloneToolActivityVersions(cached.versions)
	seq := r.toolActivityVersionSeq
	if err := parseToolActivityRecords(f, cached.info.Size(), info.Size(), newStarted, newVersions, &seq); err != nil {
		r.toolActivityCache = toolActivityCacheEntry{valid: true, info: info, err: err}
		return nil, err
	}
	r.toolActivityVersionSeq = seq
	anchor, endsWithNewline := toolActivityAnchor(f, info.Size())
	r.toolActivityCache = toolActivityCacheEntry{
		valid:           true,
		info:            info,
		started:         newStarted,
		versions:        newVersions,
		anchor:          anchor,
		endsWithNewline: endsWithNewline,
	}
	return newStarted, nil
}

func parseToolActivityRecords(f *os.File, start, end int64, started map[ToolActivityKey]struct{}, versions map[string]uint64, seq *uint64) error {
	if end <= start {
		return nil
	}
	scanner := bufio.NewScanner(io.NewSectionReader(f, start, end-start))
	scanner.Buffer(make([]byte, 0, recoveryMaxReadBufferSize), recoveryMaxJournalLineSize)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec ToolActivityRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("decode tool-activity journal record: %w", err)
		}
		if rec.State != ToolActivityStateStarted || rec.CallID == "" || rec.AgentID == "" {
			return fmt.Errorf("invalid tool-activity journal record")
		}
		key := ToolActivityKey{AgentID: rec.AgentID, CallID: rec.CallID}
		if _, exists := started[key]; exists {
			continue
		}
		started[key] = struct{}{}
		*seq = nextToolActivityVersion(*seq)
		versions[rec.AgentID] = *seq
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan tool-activity journal: %w", err)
	}
	return nil
}

func nextToolActivityVersion(seq uint64) uint64 {
	if seq < toolActivityRevisionUnavailable {
		seq = toolActivityRevisionUnavailable
	}
	return seq + 1
}

func toolActivityAnchor(f *os.File, size int64) ([]byte, bool) {
	if size <= 0 {
		return nil, true
	}
	n := min(int64(toolActivityCacheAnchorBytes), size)
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, size-n); err != nil {
		return nil, false
	}
	return buf, buf[len(buf)-1] == '\n'
}

func cloneToolActivityStarted(src map[ToolActivityKey]struct{}) map[ToolActivityKey]struct{} {
	dst := make(map[ToolActivityKey]struct{}, len(src))
	for key := range src {
		dst[key] = struct{}{}
	}
	return dst
}

func cloneToolActivityVersions(src map[string]uint64) map[string]uint64 {
	dst := make(map[string]uint64, len(src))
	for agentID, revision := range src {
		dst[agentID] = revision
	}
	return dst
}
