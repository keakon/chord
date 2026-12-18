package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent/compactionarchive"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/session"
	"github.com/keakon/chord/internal/tools"
)

// compactionArchiveMeta is the immutable metadata an archive export needs
// from the MainAgent. Compaction workers run on their own goroutines while
// the event loop may switch sessions, so the caller captures these values
// once at the barrier/event loop and exportCompactionHistory reads only this
// bundle — it never touches live MainAgent fields.
type compactionArchiveMeta struct {
	sessionDir          string
	modelName           string
	contentRoot         string
	persistentSessionID string
	instanceID          string
	// userGuidance is the focus guidance captured from the /compact argument at
	// schedule time ("" when the command had none). The worker records it in
	// the archive's persisted metadata; it never enters the archive text.
	userGuidance string
}

// captureCompactionArchiveMeta snapshots the archive metadata on the event
// loop. Call before handing a compaction draft off to a worker goroutine.
func (a *MainAgent) captureCompactionArchiveMeta() compactionArchiveMeta {
	return compactionArchiveMeta{
		sessionDir:          a.SessionDir(),
		modelName:           a.ModelName(),
		contentRoot:         a.contentRoot,
		persistentSessionID: a.exportPersistentSessionID(),
		instanceID:          a.instanceID,
	}
}

// exportCompactionHistory writes the archive for archivedHead and derives the
// provenance refs from sourcePrefix. The two views differ: the archive drops
// local question state, while the refs must fingerprint the raw transcript
// prefix the apply validates against (validateCheckpointSourceRefs over
// currentMessages[:headSplit]). Deriving refs from the filtered view would
// make the ref list shorter than that prefix and fail every apply.
func (a *MainAgent) exportCompactionHistory(archivedHead, sourcePrefix []message.Message, index int, topics []string, meta compactionArchiveMeta) (absPath string, sourceRefs []checkpointSourceRef, sourceFingerprint string, err error) {
	// The archive, its permission root, and its status file all belong to the
	// session captured at the barrier; a session switch cannot change where
	// this draft writes.
	sessionDir := meta.sessionDir
	absPath = filepath.Join(sessionDir, fmt.Sprintf("history-%d.md", index))
	metadata := map[string]string{
		session.MetadataKeyModel:       meta.modelName,
		session.MetadataKeyProjectPath: meta.contentRoot,
		session.MetadataKeySessionID:   meta.persistentSessionID,
		session.MetadataKeyInstanceID:  meta.instanceID,
	}
	exported := session.Export(archivedHead, nil, metadata)
	// history-N.md is the model's archive: prepend a message-segment index so
	// the checkpoint wrapper can tell the model to read the index first and
	// then only the line ranges it needs (whole-file reads truncate and
	// re-inflate the context).
	md := compactionarchive.WithIndex(session.ExportToMarkdown(exported))
	if err := privatefs.WriteFile(sessionDir, absPath, []byte(md)); err != nil {
		return "", nil, "", err
	}
	generation := fmt.Sprintf("compaction-%d", index)
	// Refs describe the replaced prefix, not the archive view: the apply
	// checks them against the unfiltered transcript prefix.
	sourceRefs, err = buildCheckpointSourceRefs(meta.persistentSessionID, generation, filepath.Base(absPath), sourcePrefix)
	if err != nil {
		return "", nil, "", err
	}
	sourceFingerprint = checkpointSourceFingerprint(sourceRefs)
	if err := writeCompactionHistoryMeta(sessionDir, compactionHistoryMetaPath(absPath), compactionHistoryMeta{
		Version:           1,
		HistoryFile:       filepath.Base(absPath),
		Status:            compactionHistoryPending,
		ExportedAt:        time.Now(),
		SourceGeneration:  generation,
		SourceRefs:        sourceRefs,
		SourceFingerprint: sourceFingerprint,
		Topics:            append([]string(nil), topics...),
		UserGuidance:      meta.userGuidance,
	}); err != nil {
		return "", nil, "", err
	}
	return absPath, sourceRefs, sourceFingerprint, nil
}

func compactionHistoryMetaPath(absHistoryPath string) string {
	base := strings.TrimSuffix(absHistoryPath, filepath.Ext(absHistoryPath))
	return base + ".status.json"
}

func readCompactionHistoryMeta(path string) (compactionHistoryMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return compactionHistoryMeta{}, err
	}
	var meta compactionHistoryMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return compactionHistoryMeta{}, err
	}
	return meta, nil
}

func writeCompactionHistoryMeta(sessionDir, path string, meta compactionHistoryMeta) error {
	if meta.Version == 0 {
		meta.Version = 1
	}
	if meta.HistoryFile == "" {
		meta.HistoryFile = filepath.Base(strings.TrimSuffix(path, ".status.json") + ".md")
	}
	data, err := jsonx.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return privatefs.WriteFile(sessionDir, path, append(data, '\n'))
}

// getAbsHistoryPathFromDraft extracts absHistoryPath from a draft if available
func getAbsHistoryPathFromDraft(draft *compactionDraft) string {
	if draft == nil || draft.AbsHistoryPath == "" {
		return ""
	}
	return draft.AbsHistoryPath
}

// cleanupOrphanCompactionFiles removes history files and status.json for a
// compaction that was cancelled or failed before apply. This is called when
// the user cancels compaction (ESC) or when startup detects orphan pending files.
func cleanupOrphanCompactionFiles(absHistoryPath string) {
	if absHistoryPath == "" {
		return
	}
	// Remove the history .md file
	if err := os.Remove(absHistoryPath); err != nil && !os.IsNotExist(err) {
		log.Warnf("failed to remove orphan history file path=%v error=%v", absHistoryPath, err)
	}
	// Remove the .status.json file
	metaPath := compactionHistoryMetaPath(absHistoryPath)
	if err := os.Remove(metaPath); err != nil && !os.IsNotExist(err) {
		log.Warnf("failed to remove orphan history meta file path=%v error=%v", metaPath, err)
	}
	log.Debugf("cleaned up orphan compaction files history_path=%v", absHistoryPath)
}

// cleanupStalePendingCompactions scans sessionDir for history-N.status.json files
// with status "pending_apply" that are older than the threshold, and removes them.
// This handles the case where a compaction was cancelled but the cleanup didn't run
// (e.g., process exit before the cancel event was processed).
func cleanupStalePendingCompactions(sessionDir string, maxAge time.Duration) {
	if sessionDir == "" {
		return
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".status.json") {
			continue
		}
		metaPath := filepath.Join(sessionDir, name)
		meta, err := readCompactionHistoryMeta(metaPath)
		if err != nil {
			continue
		}
		if meta.Status != compactionHistoryPending {
			continue
		}
		age := now.Sub(meta.ExportedAt)
		if age < maxAge {
			continue
		}
		// Check if the corresponding main.pre-compress file exists
		// If it does, the compaction might still be in progress or the apply failed
		// We only clean up if there's no backup file (meaning apply never started)
		indexStr := strings.TrimSuffix(strings.TrimPrefix(name, "history-"), ".status.json")
		backupPath := filepath.Join(sessionDir, fmt.Sprintf("main.pre-compress-%s.jsonl", indexStr))
		if _, err := os.Stat(backupPath); err == nil {
			// Backup exists - this might be a failed apply, leave it for manual inspection
			log.Debugf("skipping orphan cleanup: backup file exists meta_path=%v backup_path=%v", metaPath, backupPath)
			continue
		}
		// Safe to clean up
		historyPath := filepath.Join(sessionDir, meta.HistoryFile)
		cleanupOrphanCompactionFiles(historyPath)
	}
	// Transaction manifests have no terminal-file lifecycle of their own: a
	// committed/aborted manifest is only read by the restore reconciliation
	// and the model-driven crash-window fix (both of which run before this
	// sweep on the restore path), and stale prepared ones are re-judged by
	// that same reconcile. Sweep them once they are old enough. A prepared
	// manifest whose archive still exists is left alone: its worker may
	// still be running (a draft can legitimately outlive the sweep window),
	// and only a manifest whose archive is gone is provably dead.
	txnFiles, err := listCompactionTransactionManifests(sessionDir)
	if err == nil {
		for _, file := range txnFiles {
			if file.Err != nil {
				continue
			}
			manifest := file.Manifest
			if now.Sub(manifest.UpdatedAt) < maxAge {
				continue
			}
			// An unrecognized status on a staged transaction is unresolved
			// evidence: recovery refuses it, and the age-based sweep must not
			// erase what a later recovery could still settle.
			if manifest.RewriteProtocol != "" &&
				manifest.Status != compactionTransactionPrepared &&
				manifest.Status != compactionTransactionCommitted &&
				manifest.Status != compactionTransactionAborted {
				continue
			}
			if manifest.Status == compactionTransactionPrepared {
				// A staged-atomic prepared manifest is the recovery evidence for a
				// rewrite whose publication may not be durable yet. It is settled by
				// the staged recovery (before LoadMessages) and must never be aged out
				// by a sweep, whether or not its archive still exists.
				if manifest.RewriteProtocol != "" {
					continue
				}
				// A prepared manifest whose archive is still present may belong to
				// an in-flight worker (the archive is only removed once its draft
				// is cancelled/failed or the transaction commits), so it is left
				// alone; only a manifest whose archive is gone is provably dead.
				// The manifest's own authoritative ArchivePath is used instead of
				// re-deriving the history index from the transaction ID: every
				// production writer records the absolute archive path here, and
				// the index spelling inside the ID is not guaranteed to match the
				// archive file name. An empty ArchivePath means the archive is
				// gone.
				if strings.TrimSpace(manifest.ArchivePath) != "" {
					if _, err := os.Stat(manifest.ArchivePath); err == nil {
						continue
					}
				}
			}
			// A committed manifest with a proposal id is the crash-window proof
			// of a model-driven apply whose settlement snapshot never saved
			// (the apply only removes its manifest once that snapshot is
			// durable). Age alone must not destroy that proof, so it is swept
			// only when the session's recovery snapshot durably records the
			// same proposal as applied. Committed manifests without a proposal
			// id belong to usage/manual applies, which carry no proposal to
			// prove, and keep their age-based sweep.
			if manifest.Status == compactionTransactionCommitted && strings.TrimSpace(manifest.ProposalID) != "" &&
				!compactionSnapshotProposalApplied(sessionDir, manifest.ProposalID) {
				continue
			}
			removeCompactionTransactionManifest(sessionDir, file.TransactionID)
		}
	}
}

func listHistoryReferences(sessionDir string) ([]string, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return nil, err
	}
	type historyEntry struct {
		n   int
		abs string
	}
	var histories []historyEntry
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "history-") || !strings.HasSuffix(name, ".md") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "history-"), ".md"))
		if err != nil {
			continue
		}
		histories = append(histories, historyEntry{n: n, abs: filepath.Join(sessionDir, name)})
	}
	sort.Slice(histories, func(i, j int) bool { return histories[i].n < histories[j].n })
	refs := make([]string, 0, len(histories))
	for _, item := range histories {
		refs = append(refs, item.abs)
	}
	return refs, nil
}

// compactionIndexAllocator holds the monotonic history index for one session
// directory.
type compactionIndexAllocator struct {
	mu     sync.Mutex
	next   int
	seeded bool
}

// nextCompactionIndex scans the session dir for the highest history /
// pre-compress index on disk.
func nextCompactionIndex(sessionDir string) (int, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 1, nil
		}
		return 0, err
	}
	maxIndex := 0
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "history-") && strings.HasSuffix(name, ".md") {
			if n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "history-"), ".md")); err == nil && n > maxIndex {
				maxIndex = n
			}
		}
		if strings.HasPrefix(name, "main.pre-compress-") && strings.HasSuffix(name, ".jsonl") {
			if n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "main.pre-compress-"), ".jsonl")); err == nil && n > maxIndex {
				maxIndex = n
			}
		}
	}
	return maxIndex + 1, nil
}

// nextCompactionIndexForAgent allocates the next history index for sessionDir
// through an in-memory monotonic allocator seeded from that directory's
// on-disk maximum. Allocators are kept per directory because a worker may
// outlive a watchdog failure and a later session switch; the late worker must
// continue allocating against its captured target instead of the new live
// session. Once an index is handed out it is never reused, so deferred orphan
// cleanup can only remove files written for that index by this process.
func (a *MainAgent) nextCompactionIndexForAgent(sessionDir string) (int, error) {
	sessionDir = filepath.Clean(sessionDir)
	a.compactionIndexAllocsMu.Lock()
	if a.compactionIndexAllocs == nil {
		a.compactionIndexAllocs = make(map[string]*compactionIndexAllocator)
	}
	alloc := a.compactionIndexAllocs[sessionDir]
	if alloc == nil {
		alloc = &compactionIndexAllocator{}
		a.compactionIndexAllocs[sessionDir] = alloc
	}
	a.compactionIndexAllocsMu.Unlock()

	alloc.mu.Lock()
	defer alloc.mu.Unlock()
	if !alloc.seeded {
		next, err := nextCompactionIndex(sessionDir)
		if err != nil {
			return 0, err
		}
		alloc.next = next
		alloc.seeded = true
	}
	alloc.next++
	return alloc.next - 1, nil
}

// reseedCompactionIndexAllocator raises the in-memory floor to the maximum
// index currently visible on disk without lowering indexes already handed
// out. Session activation calls this because another process may have written
// an archive while this session was not active.
func (a *MainAgent) reseedCompactionIndexAllocator(sessionDir string) error {
	sessionDir = filepath.Clean(sessionDir)
	a.compactionIndexAllocsMu.Lock()
	if a.compactionIndexAllocs == nil {
		a.compactionIndexAllocs = make(map[string]*compactionIndexAllocator)
	}
	alloc := a.compactionIndexAllocs[sessionDir]
	if alloc == nil {
		alloc = &compactionIndexAllocator{}
		a.compactionIndexAllocs[sessionDir] = alloc
	}
	a.compactionIndexAllocsMu.Unlock()

	next, err := nextCompactionIndex(sessionDir)
	if err != nil {
		return err
	}
	alloc.mu.Lock()
	defer alloc.mu.Unlock()
	if !alloc.seeded || next > alloc.next {
		alloc.next = next
		alloc.seeded = true
	}
	return nil
}

// pruneCompactionIndexAllocators drops per-directory allocators that the
// process no longer needs, so a long-lived session that switches between many
// session directories cannot accumulate one map entry per directory forever.
// Call on session activation (switch / restore) with the directory that just
// became active.
//
// keepDir is always kept. Any other entry is dropped only once every index it
// handed out is already visible on disk (the on-disk floor has caught up with
// the in-memory one): re-creating that allocator later re-seeds from the same
// or a higher floor, so a late worker still holding the directory can never be
// handed an index a previous worker already used. An entry whose allocations
// have not landed yet simply stays until a later activation.
func (a *MainAgent) pruneCompactionIndexAllocators(keepDir string) {
	keepDir = filepath.Clean(keepDir)
	a.compactionIndexAllocsMu.Lock()
	candidates := make([]string, 0, len(a.compactionIndexAllocs))
	for dir := range a.compactionIndexAllocs {
		if dir != keepDir {
			candidates = append(candidates, dir)
		}
	}
	a.compactionIndexAllocsMu.Unlock()

	for _, dir := range candidates {
		diskNext, err := nextCompactionIndex(dir)
		if err != nil {
			continue
		}
		a.compactionIndexAllocsMu.Lock()
		alloc := a.compactionIndexAllocs[dir]
		if alloc != nil {
			alloc.mu.Lock()
			settled := !alloc.seeded || diskNext >= alloc.next
			alloc.mu.Unlock()
			if settled {
				delete(a.compactionIndexAllocs, dir)
			}
		}
		a.compactionIndexAllocsMu.Unlock()
	}
}

// captureOriginalFirstUserHint returns the best-known original first user
// message. It must be called BEFORE the on-disk main.jsonl has been replaced
// (otherwise FirstUserMessageFromFile would read the new compacted content).
// It is also safe to call without holding the ctxmgr write lock — Snapshot()
// is RLock-only.
//
// Order of preference:
//  1. a real user-authored transcript head (see below — the transcript wins
//     whenever it still carries one)
//  2. the newest checkpoint's own "Original request:" anchor (see below)
//  3. ledger's already-set OriginalFirstUserMessage
//  4. usage-summary.json's OriginalFirstUserMessage
//  5. read pre-rewrite main.jsonl directly (skips IsCompactionSummary; skipped
//     entirely when a checkpoint precedes the first real prompt)
//  6. scan in-memory ctxMgr snapshot (skip IsCompactionSummary; same condition
//     as 5)
//  7. usage-summary.json's FirstUserMessage as a last resort for older sessions
//     whose summary predates OriginalFirstUserMessage persistence, provided that
//     preview is not itself a checkpoint
//
// Every candidate names the original request only because something observed
// the pre-compaction head. The two transcript scans (5, 6) are the exception:
// they look for the first user-authored message, which on a compacted history
// is a mid-session prompt. They therefore only answer when no checkpoint
// precedes that message — a checkpoint that lost its anchors (older data, or a
// compaction whose original request was already unknown) would otherwise hand a
// mid-session prompt to the anchor block, where every later checkpoint copies it
// forward verbatim.
//
// Returns "" if no candidate is found; the caller may then fall back further.
func (a *MainAgent) captureOriginalFirstUserHint() string {
	if a == nil {
		return ""
	}
	var snapshot []message.Message
	if a.ctxMgr != nil {
		snapshot = a.ctxMgr.Snapshot()
	}
	return a.originalFirstUserHintFromSnapshot(snapshot)
}

// originalFirstUserHintFromSnapshot derives the hint from a caller-provided
// snapshot, so the apply path can share one history snapshot across its
// pre-replace reads instead of cloning the transcript again here.
func (a *MainAgent) originalFirstUserHintFromSnapshot(snapshot []message.Message) string {
	// A transcript head that is a real user prompt is authoritative: a history
	// that still starts with one has never been compacted, so that message *is*
	// the original request. A cached preview can disagree with it only when the
	// prompt it names was removed from the transcript — the ee tail edit
	// rewrites the head in place and leaves the cached copy behind. Trusting the
	// cache there writes the deleted prompt into the checkpoint's
	// "Original request:" anchor, which every later compaction then copies
	// forward verbatim.
	if len(snapshot) > 0 && message.IsUserAuthored(snapshot[0]) {
		if v := strings.TrimSpace(message.UserPromptPlainText(snapshot[0])); v != "" {
			return v
		}
	}
	// Past that head the history starts with a checkpoint, and the checkpoint's
	// own anchors block is then the only candidate that still names the
	// original request: FirstUserMessageFromFile and the snapshot scan below
	// both skip a leading checkpoint, so on a compacted history they return the
	// first prompt *after* it. The anchor has no such weakness — it is written
	// once by the first compaction, while the real head was still observable,
	// and every later compaction copies it forward verbatim — so it outranks
	// the cached previews, which live outside the transcript and can be lost or
	// overwritten by a summary rebuild.
	if anchors := latestCompactionAnchors(snapshot); strings.TrimSpace(anchors.OriginalRequest) != "" {
		return strings.TrimSpace(anchors.OriginalRequest)
	}
	var (
		usageSummaryFirstUser                    string
		usageSummaryFirstUserIsCompactionSummary bool
	)
	if a.usageLedger != nil {
		if v := strings.TrimSpace(a.usageLedger.OriginalFirstUserMessage()); v != "" {
			return v
		}
		if usageSummary, err := a.usageLedger.Summary(); err == nil && usageSummary != nil {
			if v := strings.TrimSpace(usageSummary.OriginalFirstUserMessage); v != "" {
				return v
			}
			usageSummaryFirstUser = strings.TrimSpace(usageSummary.FirstUserMessage)
			usageSummaryFirstUserIsCompactionSummary = usageSummary.FirstUserMessageIsCompactionSummary
		}
	}
	if !headIsCompactionCheckpoint(snapshot) {
		mainPath := filepath.Join(a.sessionDir, identity.MainSessionLogFilename)
		if info, err := os.Stat(mainPath); err == nil && info.Size() > 0 {
			if first, err := recovery.FirstUserMessageFromFile(mainPath); err == nil {
				if v := strings.TrimSpace(first); v != "" {
					return v
				}
			}
		}
		for _, msg := range snapshot {
			if !message.IsUserAuthored(msg) {
				continue
			}
			candidate := strings.TrimSpace(message.UserPromptPlainText(msg))
			if candidate != "" {
				return candidate
			}
		}
	}
	if usageSummaryFirstUserIsCompactionSummary {
		return ""
	}
	return usageSummaryFirstUser
}

// headIsCompactionCheckpoint reports whether a compaction checkpoint precedes
// the first user-authored message in the history — that is, whether that
// message is a mid-session prompt instead of the session's original request.
// Synthetic user-role messages of other kinds (mailbox, loop notice, background
// result) do not count: the first real prompt after them is still the original.
func headIsCompactionCheckpoint(messages []message.Message) bool {
	for _, msg := range messages {
		if msg.Role == message.RoleUser && msg.IsCompactionSummary {
			return true
		}
		if message.IsUserAuthored(msg) {
			return false
		}
	}
	return false
}

func (a *MainAgent) rewriteSessionAfterCompaction(index int, messages []message.Message, originalFirstUserHint string, beforeWrite func(evidence compactionRewriteEvidence) (protocol string, err error)) (string, error) {
	a.recoverySnapshotMu.Lock()
	protectedInputs := a.pause.checkpoint != nil && len(a.pause.checkpoint.PendingInputs) > 0
	a.recoverySnapshotMu.Unlock()
	if manager := a.recoveryManager(); manager != nil && protectedInputs {
		if err := manager.ValidatePendingInputRewrite(identity.MainAgentID, messages); err != nil {
			return "", err
		}
	}
	// The caller drains the persistence pump before entering
	// ReplacePrefixAtomic: the wait can take unbounded time while the pump is
	// backed up, and it does not touch the ctxmgr lock, so waiting inside the
	// replace critical section would only stall Snapshot/Append readers.

	mainPath := filepath.Join(a.sessionDir, identity.MainSessionLogFilename)
	backupPath := compactionBackupPath(a.sessionDir, index)

	// The hint was captured by the caller from the pre-rewrite state (see
	// applyCompactionDraftAsync) and is the only source here that can still
	// name the original request. Do not re-derive it: the two sources a retry
	// could add are both unsafe at this point —
	//   - the pre-rename main.jsonl starts with a checkpoint once the session
	//     has been compacted, so recovery.FirstUserMessageFromFile skips it and
	//     returns the first prompt *after* it;
	//   - messages[0] is always this compaction's own checkpoint, so scanning
	//     the messages being written can only ever reach a tail prompt.
	// Either would freeze a mid-session prompt as the session's original
	// request, which session lists prefer and every later checkpoint copies
	// forward as its "Original request:" anchor. The ledger retries the
	// previous code had here are no better: they read state
	// captureOriginalFirstUserHint already consulted, so they can only
	// reproduce its answer. We are also inside ReplacePrefixAtomic's callback
	// (write-locked against ctxmgr), so ctxMgr.Snapshot() must not be called
	// here either.
	originalFirstUser := strings.TrimSpace(originalFirstUserHint)

	// The rewrite replaces the manager within the same session, so sub-agents
	// and tool goroutines must follow it: they resolve the manager per write
	// through the ownership rather than caching one, and see nil for the span
	// where the transcript file is being swapped underneath them.
	if manager := a.recoveryManager(); manager != nil {
		if err := manager.Close(); err != nil {
			return "", fmt.Errorf("close transcript before compaction: %w", err)
		}
		a.clearRecoveryManagerIf(manager)
	}

	rm := recovery.NewRecoveryManager(a.sessionDir)
	restoreManager := func() {
		_ = rm.Close()
		a.installRecoveryManager(recovery.NewRecoveryManager(a.sessionDir))
	}

	// A prepared staged transaction of an earlier compaction may still be the
	// only proof that its target prefix was published. Settle it before this
	// rewrite can overwrite that prefix; a transaction that cannot be durably
	// settled refuses the rewrite (see settlePreparedStagedCompactionTransactions).
	if err := settlePreparedStagedCompactionTransactions(a.sessionDir, index); err != nil {
		restoreManager()
		return "", fmt.Errorf("settle prepared staged compaction transaction before rewrite: %w", err)
	}

	// The old transcript bytes are read after the writer is closed, so they
	// include every append the persistence pump already accepted. A present but
	// empty file is still a present original: the staged protocol records that
	// distinction so recovery can restore either state exactly.
	originalBytes, err := os.ReadFile(mainPath)
	originalPresent := err == nil
	switch {
	case err == nil:
	case os.IsNotExist(err):
		originalBytes = nil
	default:
		restoreManager()
		return "", fmt.Errorf("read transcript before compaction: %w", err)
	}
	persistedMessages, err := rm.LoadMessages(identity.MainAgentID)
	if err != nil {
		restoreManager()
		return "", fmt.Errorf("load transcript before compaction: %w", err)
	}
	if err := settleDroppedJobOutputReceipts(a.sessionDir, "", false, persistedMessages, messages); err != nil {
		restoreManager()
		return "", err
	}
	originalFingerprint := ""
	if originalPresent {
		originalFingerprint = compactionBytesFingerprint(originalBytes)
	}

	// Render every record first: one marshal serves both the transaction
	// fingerprint and the write, and the fingerprint then covers the exact
	// bytes that reach the transcript (binary parts already replaced by their
	// persisted references), which is what the restore-side recovery hashes.
	records := make([][]byte, len(messages))
	for i, msg := range messages {
		rec, err := rm.PersistedRecord(msg)
		if err != nil {
			restoreManager()
			return "", err
		}
		records[i] = rec
	}
	targetFingerprint := compactionRecordsFingerprint(records)
	protocol := compactionRewriteProtocolLegacy
	if beforeWrite != nil {
		protocol, err = beforeWrite(compactionRewriteEvidence{
			TargetFingerprint:   targetFingerprint,
			TargetRecordCount:   len(records),
			OriginalFingerprint: originalFingerprint,
			OriginalPresent:     originalPresent,
		})
		if err != nil {
			restoreManager()
			return "", err
		}
	}

	if protocol == compactionRewriteProtocolStagedAtomic {
		outcome, publishErr := newStagedCompactionPublisher(a.sessionDir, index).publish(records, originalFingerprint, originalPresent)
		switch outcome {
		case stagedCompactionPublished:
			a.installRecoveryManager(rm)
		case stagedCompactionAborted:
			restoreManager()
			return "", publishErr
		default:
			// The published state is unknown: main.jsonl may already hold the new
			// transcript while ctxmgr still holds the old one. Keep the prepared
			// evidence, publish no manager, and stop the session from writing
			// against the uncertain disk state.
			uncertainErr := fmt.Errorf("%w: %v", errCompactionTranscriptUncertain, publishErr)
			a.markTranscriptionUncertain(uncertainErr)
			return "", uncertainErr
		}
	} else {
		hadMain := originalPresent && len(originalBytes) > 0
		if hadMain {
			if err := os.Rename(mainPath, backupPath); err != nil {
				restoreManager()
				return "", err
			}
		}
		rollback := func(err error) (string, error) {
			_ = rm.Close()
			_ = os.Remove(mainPath)
			if hadMain {
				_ = os.Rename(backupPath, mainPath)
			}
			a.installRecoveryManager(recovery.NewRecoveryManager(a.sessionDir))
			return "", err
		}
		for _, rec := range records {
			if err := rm.WritePersistedRecord(identity.MainAgentID, rec); err != nil {
				return rollback(err)
			}
		}
		a.installRecoveryManager(rm)
		if !hadMain {
			backupPath = "(none)"
		}
	}
	if !originalPresent {
		backupPath = "(none)"
	}
	if a.usageLedger != nil {
		firstUser := ""
		// Deliberately the raw user role, not IsUserAuthored: this records the
		// head of the *rewritten* history, which after a compaction is the
		// summary card — the ledger marks that separately with
		// FirstUserMessageIsCompactionSummary.
		for _, msg := range messages {
			if msg.Role == message.RoleUser {
				firstUser = message.UserPromptPlainText(msg)
				if strings.TrimSpace(firstUser) != "" {
					break
				}
			}
		}
		if err := a.usageLedger.RewriteFirstUserMessageWithOriginalForCompaction(firstUser, originalFirstUser); err != nil {
			log.Warnf("failed to rewrite usage summary first user message after compaction error=%v", err)
		} else {
			summaryOriginal := originalFirstUser
			if usageSummary, sumErr := a.usageLedger.Summary(); sumErr == nil && usageSummary != nil {
				if v := strings.TrimSpace(usageSummary.OriginalFirstUserMessage); v != "" {
					summaryOriginal = v
				}
			}
			a.updateSessionSummary(func(summary *SessionSummary) {
				if summary == nil {
					return
				}
				summary.FirstUserMessage = strings.TrimSpace(firstUser)
				summary.FirstUserMessageIsCompactionSummary = true
				if summaryOriginal != "" {
					summary.OriginalFirstUserMessage = summaryOriginal
				}
			})
		}
	}
	return backupPath, nil
}

func nextHistoryIndexMinusOne(sessionDir string) int {
	next, err := nextCompactionIndex(sessionDir)
	if err != nil {
		// A missing directory just means no compaction ran yet. Anything else
		// silently degrades the window id to 0, so leave a trace for it.
		if !errors.Is(err, fs.ErrNotExist) {
			log.Debugf("codex identity: cannot scan the session directory for the compaction generation, reporting window 0 dir=%v error=%v", sessionDir, err)
		}
		return 0
	}
	if next <= 1 {
		return 0
	}
	return next - 1
}

// jobStatesForSnapshotWithTime pairs the live job states with the instant they
// were captured. A durable checkpoint renders its job block from frozen states,
// so the pair is captured once: the label then matches the elapsed and
// deadline numbers derived from it instead of drifting behind a later read.
func jobStatesForSnapshotWithTime(sessionDir string) ([]recovery.BackgroundObjectState, time.Time) {
	now := time.Now()
	return jobStatesForSnapshot(sessionDir), now
}

func jobStatesForSnapshot(sessionDir string) []recovery.BackgroundObjectState {
	jobs := tools.SnapshotJobsForSession(sessionDir)
	if len(jobs) == 0 {
		return nil
	}
	states := make([]recovery.BackgroundObjectState, 0, len(jobs))
	for _, job := range jobs {
		states = append(states, recovery.BackgroundObjectState{
			ID:            job.ID,
			AgentID:       job.AgentID,
			Description:   job.Description,
			Command:       job.Command,
			StartedAt:     job.StartedAt,
			MaxRuntimeSec: job.MaxRuntimeSec,
			Status:        job.Status,
			FinishedAt:    job.FinishedAt,
		})
	}
	return states
}

// persistSnapshotLocked builds and writes one recovery snapshot atomically:
// the whole build + SaveSnapshot runs under recoverySnapshotMu so concurrent
// writers (the event loop's apply/TodoWrite/freeze paths and SubAgent
// persistence callbacks) can never interleave a stale build after a fresher
// write. The recovery manager is resolved inside the same guard that
// installRecoveryManager and clearRecoveryManagerIf take, so a session switch
// really cannot swap it between the guard and the write: the snapshot is built
// from, and written through, one session's state.
func (a *MainAgent) persistSnapshotLocked(build func() *recovery.SessionSnapshot) error {
	if a == nil {
		return nil
	}
	a.recoverySnapshotMu.Lock()
	defer a.recoverySnapshotMu.Unlock()
	manager := a.recoveryManager()
	if manager == nil {
		return nil
	}
	snapshot := build()
	if a.pause.checkpoint != nil {
		snapshot.Pause = a.pause.checkpoint.Clone()
	}
	return manager.SaveSnapshot(snapshot)
}

func (a *MainAgent) saveRecoverySnapshot() {
	if a.shuttingDown.Load() {
		return
	}
	if err := a.persistSnapshotLocked(a.buildRecoverySnapshot); err != nil {
		log.Warnf("failed to save recovery snapshot error=%v", err)
	}
}

// saveRecoverySnapshotChecked persists the recovery snapshot and returns the
// persistence error instead of logging it away. A caller that gates a cleanup
// decision on durability — the model-driven apply's transaction-manifest
// removal — must require positive evidence that the applied state actually
// landed on disk: treating a skipped or failed save as durable would delete
// the manifest that a later restore needs to reconcile the apply.
func (a *MainAgent) saveRecoverySnapshotChecked() error {
	if a == nil {
		return fmt.Errorf("recovery snapshot save skipped: no agent")
	}
	if a.shuttingDown.Load() {
		return fmt.Errorf("recovery snapshot save skipped: agent is shutting down")
	}
	if err := a.persistSnapshotLocked(a.buildRecoverySnapshot); err != nil {
		return fmt.Errorf("persist recovery snapshot: %w", err)
	}
	return nil
}

// compactionSnapshotProposalApplied reports whether the session's recovery
// snapshot durably records the given model-driven proposal as applied. A
// committed transaction manifest is kept by the apply when the applied
// settlement could not be saved, so it becomes the only durable proof of the
// apply; the stale sweep must not age that proof out until the snapshot itself
// carries the applied record.
func compactionSnapshotProposalApplied(sessionDir, requestID string) bool {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return false
	}
	snap, err := recovery.NewRecoveryManager(sessionDir).Recover()
	if err != nil {
		return false
	}
	proposal := snap.ModelDrivenProposal
	return proposal != nil && strings.TrimSpace(proposal.RequestID) == requestID && strings.TrimSpace(proposal.Status) == modelDrivenProposalApplied
}
