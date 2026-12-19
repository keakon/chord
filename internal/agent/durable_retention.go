package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/privatefs"
)

const (
	mailboxCompactionThreshold = 1024
	mailboxConsumedHistoryKeep = 128
)

type archivedTaskRecord struct {
	ArchivedAt time.Time          `json:"archived_at"`
	Task       *DurableTaskRecord `json:"task"`
}

func (a *MainAgent) archiveEligibleTerminalTasks(records map[string]*DurableTaskRecord, sessionDir string) (map[string]*DurableTaskRecord, error) {
	if len(records) <= maxRetainedTerminalTasks {
		return records, nil
	}
	a.focusedTaskMu.RLock()
	focusedTaskID := strings.TrimSpace(a.focusedTaskID)
	a.focusedTaskMu.RUnlock()
	a.subAgentMailboxIDsMu.Lock()
	consumed := make(map[string]struct{}, len(a.subAgentMailboxConsumed))
	for id := range a.subAgentMailboxConsumed {
		consumed[id] = struct{}{}
	}
	a.subAgentMailboxIDsMu.Unlock()

	hasUnsettledDescendant := make(map[string]bool)
	for _, rec := range records {
		if rec == nil || !taskShutdownUnconfirmed(rec) {
			continue
		}
		for owner := strings.TrimSpace(rec.OwnerTaskID); owner != "" && !hasUnsettledDescendant[owner]; {
			hasUnsettledDescendant[owner] = true
			if parent := records[owner]; parent != nil {
				owner = strings.TrimSpace(parent.OwnerTaskID)
			} else {
				break
			}
		}
	}
	candidates := make([]*DurableTaskRecord, 0)
	for _, rec := range records {
		if rec == nil || rec.TaskID == focusedTaskID || hasUnsettledDescendant[rec.TaskID] || taskShutdownUnconfirmed(rec) {
			continue
		}
		if mailboxID := strings.TrimSpace(rec.LastMailboxID); mailboxID != "" {
			if _, ok := consumed[mailboxID]; !ok {
				continue
			}
		}
		candidates = append(candidates, cloneDurableTaskRecord(rec))
	}
	if len(candidates) <= maxRetainedTerminalTasks {
		return records, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].UpdatedAt.Equal(candidates[j].UpdatedAt) {
			return candidates[i].TaskID < candidates[j].TaskID
		}
		return candidates[i].UpdatedAt.Before(candidates[j].UpdatedAt)
	})
	toArchive := candidates[:len(candidates)-maxRetainedTerminalTasks]
	if err := appendTaskArchive(sessionDir, toArchive); err != nil {
		return records, err
	}
	out := cloneDurableTaskRecordMap(records)
	for _, rec := range toArchive {
		delete(out, rec.TaskID)
	}
	return out, nil
}

func taskShutdownUnconfirmed(record *DurableTaskRecord) bool {
	return isNonTerminalTaskState(record.State) || !record.SettlementDurable ||
		record.ExternalSession != nil && !record.ExternalSession.ProcessEnded
}

func loadArchivedTaskRecordByTaskID(sessionDir, taskID string) (*DurableTaskRecord, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, nil
	}
	return loadArchivedTaskRecord(sessionDir, func(rec *DurableTaskRecord) bool {
		return rec.TaskID == taskID
	})
}

func loadArchivedTaskRecordByInstanceID(sessionDir, instanceID string) (*DurableTaskRecord, error) {
	instanceID = strings.TrimSpace(instanceID)
	if instanceID == "" {
		return nil, nil
	}
	return lookupArchivedTaskRecordByInstanceID(sessionDir, instanceID)
}

// archivedTaskRecordMemo caches archive lookups by instance ID. The archive
// file is append-only, so an unchanged size means the previous lookup result —
// positive or negative — still holds; a permanently unroutable spooled message
// then stops re-reading and re-decoding the whole archive on every idle check.
// Entries reset wholesale when the budget is exceeded, and session switches
// never collide because the key carries the session directory.
const archivedTaskRecordMemoCap = 64

type archivedTaskRecordEntry struct {
	sessionDir  string
	archiveSize int64 // -1 while the archive file does not exist
	record      *DurableTaskRecord
}

type archivedTaskRecordsEntry struct {
	sessionDir  string
	archiveSize int64
	records     []*DurableTaskRecord
}

var archivedTaskRecordLookups struct {
	sync.Mutex
	entries map[string]archivedTaskRecordEntry
	records map[string]archivedTaskRecordsEntry
}

// archivedTaskArchiveSize returns the size of the session's task archive, or
// -1 while the archive file does not exist. The archive only grows by append,
// so an unchanged size means the same records.
func archivedTaskArchiveSize(sessionDir string) (int64, error) {
	archivePath := durableTaskArchivePath(sessionDir)
	if archivePath == "" {
		return -1, nil
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		if os.IsNotExist(err) {
			return -1, nil
		}
		return 0, fmt.Errorf("stat task archive: %w", err)
	}
	return info.Size(), nil
}

func loadArchivedTaskRecords(sessionDir string) ([]*DurableTaskRecord, error) {
	archivePath := durableTaskArchivePath(sessionDir)
	if archivePath == "" {
		return nil, nil
	}
	archiveSize, err := archivedTaskArchiveSize(sessionDir)
	if err != nil {
		return nil, err
	}

	archivedTaskRecordLookups.Lock()
	entry, ok := archivedTaskRecordLookups.records[sessionDir]
	if ok && entry.sessionDir == sessionDir && entry.archiveSize == archiveSize {
		archivedTaskRecordLookups.Unlock()
		return cloneArchivedTaskRecords(entry.records), nil
	}
	archivedTaskRecordLookups.Unlock()

	f, err := os.Open(archivePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("open task archive: %w", err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	var records []*DurableTaskRecord
	for {
		var archiveEntry archivedTaskRecord
		if err := dec.Decode(&archiveEntry); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("decode task archive: %w", err)
		}
		if record := cloneDurableTaskRecord(archiveEntry.Task); record != nil {
			records = append(records, record)
		}
	}

	archivedTaskRecordLookups.Lock()
	if archivedTaskRecordLookups.records == nil || len(archivedTaskRecordLookups.records) >= archivedTaskRecordMemoCap {
		archivedTaskRecordLookups.records = make(map[string]archivedTaskRecordsEntry)
	}
	archivedTaskRecordLookups.records[sessionDir] = archivedTaskRecordsEntry{
		sessionDir:  sessionDir,
		archiveSize: archiveSize,
		records:     cloneArchivedTaskRecords(records),
	}
	archivedTaskRecordLookups.Unlock()
	return records, nil
}

func cloneArchivedTaskRecords(records []*DurableTaskRecord) []*DurableTaskRecord {
	if len(records) == 0 {
		return nil
	}
	cloned := make([]*DurableTaskRecord, 0, len(records))
	for _, record := range records {
		if record != nil {
			cloned = append(cloned, cloneDurableTaskRecord(record))
		}
	}
	return cloned
}

func lookupArchivedTaskRecordByInstanceID(sessionDir, instanceID string) (*DurableTaskRecord, error) {
	key := sessionDir + "\x00" + instanceID
	archivePath := durableTaskArchivePath(sessionDir)
	var archiveSize int64 = -1
	if archivePath != "" {
		if info, err := os.Stat(archivePath); err == nil {
			archiveSize = info.Size()
		} else if !os.IsNotExist(err) {
			return loadArchivedTaskRecordByInstanceIDUncached(sessionDir, instanceID)
		}
	}

	archivedTaskRecordLookups.Lock()
	entry, ok := archivedTaskRecordLookups.entries[key]
	if ok && entry.sessionDir == sessionDir && entry.archiveSize == archiveSize {
		archivedTaskRecordLookups.Unlock()
		return cloneDurableTaskRecord(entry.record), nil
	}
	archivedTaskRecordLookups.Unlock()

	rec, err := loadArchivedTaskRecordByInstanceIDUncached(sessionDir, instanceID)
	if err != nil {
		return nil, err
	}
	archivedTaskRecordLookups.Lock()
	if archivedTaskRecordLookups.entries == nil {
		archivedTaskRecordLookups.entries = make(map[string]archivedTaskRecordEntry)
	} else if len(archivedTaskRecordLookups.entries) >= archivedTaskRecordMemoCap {
		archivedTaskRecordLookups.entries = make(map[string]archivedTaskRecordEntry)
	}
	archivedTaskRecordLookups.entries[key] = archivedTaskRecordEntry{sessionDir: sessionDir, archiveSize: archiveSize, record: cloneDurableTaskRecord(rec)}
	archivedTaskRecordLookups.Unlock()
	return rec, nil
}

func loadArchivedTaskRecordByInstanceIDUncached(sessionDir, instanceID string) (*DurableTaskRecord, error) {
	return loadArchivedTaskRecord(sessionDir, func(rec *DurableTaskRecord) bool {
		return durableTaskRecordIncludesInstance(rec, instanceID)
	})
}

func loadArchivedTaskRecord(sessionDir string, matches func(*DurableTaskRecord) bool) (*DurableTaskRecord, error) {
	path := durableTaskArchivePath(sessionDir)
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("open task archive: %w", err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	var found *DurableTaskRecord
	for {
		var entry archivedTaskRecord
		if err := dec.Decode(&entry); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("decode task archive: %w", err)
		}
		rec := cloneDurableTaskRecord(entry.Task)
		if rec != nil && matches(rec) {
			found = rec
		}
	}
	return found, nil
}

func appendTaskArchive(sessionDir string, records []*DurableTaskRecord) error {
	path := durableTaskArchivePath(sessionDir)
	if path == "" || len(records) == 0 {
		return nil
	}
	f, err := privatefs.OpenFile(sessionDir, path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return fmt.Errorf("open task archive: %w", err)
	}
	now := time.Now()
	for _, rec := range records {
		if err := jsonx.Encode(f, archivedTaskRecord{ArchivedAt: now, Task: rec}); err != nil {
			_ = f.Close()
			return fmt.Errorf("append task archive: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close task archive: %w", err)
	}
	return nil
}

// compactSubAgentMailboxLogs rewrites the session's mailbox.jsonl with a
// retention-trimmed record set once the log outgrows
// mailboxCompactionThreshold. Together with rewriteMailboxLog it is the
// fourth mutation path of mailbox.jsonl, next to the persist-append and
// rollback-truncate pair whose spool-index invalidation lives in sub_mailbox.go
// (each of those bumps spoolWriteGen and/or clears spoolIndexReady under
// subAgentMailboxIDsMu right after the file write).
//
// This path deliberately does not bump the write generation or invalidate the
// spool index: the rewrite replaces the file via rename, so every byte offset
// changes and any spool index built over the old file would be stale, but the
// function has no MainAgent receiver and is only ever invoked from
// loadSessionState, inside the restore loading window. At that point the
// restored session's mailbox runtime has not been built yet — no spool index
// over this session's log exists in memory — so there is nothing to
// invalidate. The constraint is therefore: this compaction may only run while
// the inbox for the target session is in that empty window (a fresh restore
// before its first index build/publish). Any future caller that rewrites the
// mailbox log while a spool index may be live must first invalidate it under
// subAgentMailboxIDsMu (bump spoolWriteGen and clear spoolIndexReady), the
// same way persistSubAgentMailboxMessageWithOffset and
// rollbackSubAgentMailboxMessage do.
func compactSubAgentMailboxLogs(sessionDir string, msgs []SubAgentMailboxMessage) error {
	if len(msgs) < mailboxCompactionThreshold {
		return nil
	}
	records, err := loadDurableTaskRecords(sessionDir)
	if err != nil {
		return fmt.Errorf("load task records for mailbox retention: %w", err)
	}
	keepConsumedFrom := max(len(msgs)-mailboxConsumedHistoryKeep, 0)
	kept := make([]SubAgentMailboxMessage, 0, len(msgs))
	for i, msg := range msgs {
		if !msg.Consumed {
			// Every unconsumed row is part of the delivery queue. Progress
			// may have a latest-status view in memory, but that view must not
			// replace durable rows or make an earlier update disappear.
			kept = append(kept, msg)
			continue
		}
		if i >= keepConsumedFrom {
			kept = append(kept, msg)
		} else if rec := records[msg.TaskID]; rec != nil && rec.Attempt == msg.Attempt && terminalMailboxOutcome(msg) != "" {
			// Keep the current attempt's consumed notification and its ack as
			// proof of delivery, even if the registry's settlement mirror lags
			// the journal. Older attempts and archived tasks can age out.
			kept = append(kept, msg)
		}
	}
	if len(kept) == len(msgs) {
		return nil
	}
	if err := rewriteMailboxLog(sessionDir, kept); err != nil {
		return err
	}
	return compactMailboxAckLog(sessionDir, kept)
}

// rewriteMailboxLog replaces mailbox.jsonl with the given records via a
// temp-file rename. The rename gives every record new byte offsets, so a spool
// index built over the previous file is stale afterwards; callers must run
// only while the target inbox is in the restore empty window (no index built
// or published yet — see the constraint on compactSubAgentMailboxLogs) or
// invalidate the spool index under subAgentMailboxIDsMu first. The rewrite
// also clears the Consumed flag on the retained records: consumed state is
// reconstructed on load from the mailbox-acks.jsonl records kept by
// compactMailboxAckLog, so the flags are dropped rather than silently kept in
// the trimmed log.
func rewriteMailboxLog(sessionDir string, msgs []SubAgentMailboxMessage) error {
	path := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	tmpPath := filepath.Join(sessionDir, "subagents", fmt.Sprintf("mailbox.%d.jsonl.tmp", time.Now().UnixNano()))
	f, err := privatefs.OpenFile(sessionDir, tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("open compacted mailbox log: %w", err)
	}
	w := bufio.NewWriter(f)
	for _, msg := range msgs {
		msg.Consumed = false
		if err := jsonx.Encode(w, msg); err != nil {
			_ = f.Close()
			return fmt.Errorf("write compacted mailbox log: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return fmt.Errorf("flush compacted mailbox log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close compacted mailbox log: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace mailbox log: %w", err)
	}
	return nil
}

func compactMailboxAckLog(sessionDir string, kept []SubAgentMailboxMessage) error {
	acks, err := loadSubAgentMailboxAcks(sessionDir)
	if err != nil {
		return err
	}
	keepIDs := make(map[string]struct{}, len(kept))
	for _, msg := range kept {
		if id := strings.TrimSpace(msg.MessageID); id != "" {
			keepIDs[id] = struct{}{}
		}
	}
	path := filepath.Join(sessionDir, "subagents", "mailbox-acks.jsonl")
	tmpPath := filepath.Join(sessionDir, "subagents", fmt.Sprintf("mailbox-acks.%d.jsonl.tmp", time.Now().UnixNano()))
	f, err := privatefs.OpenFile(sessionDir, tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("open compacted mailbox ack log: %w", err)
	}
	w := bufio.NewWriter(f)
	ids := make([]string, 0, len(keepIDs))
	for id := range keepIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if ack, ok := acks[id]; ok {
			if err := jsonx.Encode(w, ack); err != nil {
				_ = f.Close()
				return fmt.Errorf("write compacted mailbox ack log: %w", err)
			}
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return fmt.Errorf("flush compacted mailbox ack log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close compacted mailbox ack log: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace mailbox ack log: %w", err)
	}
	return nil
}
