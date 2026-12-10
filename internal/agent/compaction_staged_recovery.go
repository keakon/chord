package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/recovery"
)

// Staged compaction recovery.
//
// A prepared staged-atomic transaction is settled from raw bytes before any
// transcript admission. Only the basenames derived from its TranscriptIndex are
// ever touched, so a manifest can never point recovery at an arbitrary path,
// and a transaction without the protocol marker keeps the legacy behavior.

// compactionTransactionFilesByIndex orders prepared staged transactions by
// their transcript index so recovery settles the oldest rewrite first.
func compactionTransactionFilesByIndex(files []compactionTransactionFile) {
	sort.SliceStable(files, func(i, j int) bool { return files[i].Manifest.TranscriptIndex < files[j].Manifest.TranscriptIndex })
}

// listPreparedStagedCompactionTransactions returns every prepared manifest that
// carries a rewrite protocol. A manifest that cannot be decoded is treated as
// staged evidence when its raw bytes name the protocol, and is skipped
// otherwise so a corrupt legacy manifest keeps its existing behavior.
func listPreparedStagedCompactionTransactions(sessionDir string) ([]compactionTransactionFile, error) {
	files, err := listCompactionTransactionManifests(sessionDir)
	if err != nil {
		return nil, err
	}
	out := make([]compactionTransactionFile, 0, len(files))
	for _, file := range files {
		if file.Err != nil {
			raw, readErr := os.ReadFile(file.Path)
			if readErr != nil || !strings.Contains(string(raw), compactionRewriteProtocolStagedAtomic) {
				if readErr != nil && !os.IsNotExist(readErr) {
					return nil, file.Err
				}
				continue
			}
			return nil, fmt.Errorf("decode staged compaction transaction %s: %w", file.TransactionID, file.Err)
		}
		if file.Manifest.RewriteProtocol == "" {
			// Legacy manifests keep their existing admission/recovery behavior.
			continue
		}
		switch file.Manifest.Status {
		case compactionTransactionPrepared:
			out = append(out, file)
		case compactionTransactionCommitted, compactionTransactionAborted:
			// Terminal staged transactions are settled evidence; only the
			// prepared ones still need the recovery decision table.
			continue
		default:
			return nil, fmt.Errorf("staged compaction transaction %s has unknown status %q", file.TransactionID, file.Manifest.Status)
		}
	}
	compactionTransactionFilesByIndex(out)
	return out, nil
}

// validateStagedCompactionTransaction checks that a prepared manifest carries
// the complete evidence the recovery decision table needs. Anything less cannot
// be classified, so it is refused instead of silently treated as legacy.
func validateStagedCompactionTransaction(manifest compactionTransactionManifest) error {
	if manifest.Status != compactionTransactionPrepared {
		return fmt.Errorf("status %q is not prepared", manifest.Status)
	}
	if manifest.RewriteProtocol != compactionRewriteProtocolStagedAtomic {
		return fmt.Errorf("unknown rewrite protocol %q", manifest.RewriteProtocol)
	}
	if manifest.TranscriptIndex < 1 {
		return fmt.Errorf("invalid transcript index %d", manifest.TranscriptIndex)
	}
	if manifest.TargetRecordCount < 1 {
		return fmt.Errorf("invalid target record count %d", manifest.TargetRecordCount)
	}
	if strings.TrimSpace(manifest.TargetFingerprint) == "" {
		return fmt.Errorf("missing target fingerprint")
	}
	if manifest.OriginalTranscriptPresent && strings.TrimSpace(manifest.OriginalTranscriptFingerprint) == "" {
		return fmt.Errorf("missing original transcript fingerprint")
	}
	if !manifest.OriginalTranscriptPresent && manifest.OriginalTranscriptFingerprint != "" {
		return fmt.Errorf("original transcript fingerprint recorded although the transcript was absent")
	}
	return nil
}

// StagedCompactionRecoveryPending reports whether sessionDir holds a
// structurally valid prepared staged-atomic transaction. It is a read-only
// admission probe: recognizing the marker does not prove the transaction is
// recoverable, and the caller must still settle it after acquiring the session
// lock.
//
// A session without staged evidence reports (false, nil). A marker that names
// the staged protocol but cannot be decoded or validated is an error: treating
// it as "no marker" would let admission report the session as missing and
// never surface the corrupt evidence the recovery must refuse.
func StagedCompactionRecoveryPending(sessionDir string) (bool, error) {
	files, err := listPreparedStagedCompactionTransactions(sessionDir)
	if err != nil {
		return false, err
	}
	for _, file := range files {
		if err := validateStagedCompactionTransaction(file.Manifest); err != nil {
			return false, fmt.Errorf("staged compaction transaction %s: %w", file.TransactionID, err)
		}
	}
	return len(files) > 0, nil
}

// recoverStagedCompactionTransactions settles every prepared staged-atomic
// transaction in sessionDir. The caller must own the session lock, and it must
// run before LoadMessages so the loaded transcript is always a complete old or
// complete new prefix.
func recoverStagedCompactionTransactions(sessionDir string) error {
	files, err := listPreparedStagedCompactionTransactions(sessionDir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := settleStagedCompactionTransaction(sessionDir, file.Manifest, false); err != nil {
			return err
		}
	}
	return nil
}

// RecoverStagedCompactionTransactions settles the staged-atomic compaction
// transactions of one session directory. The caller must own the session lock
// and must run this before reading main.jsonl. A non-nil error means the disk
// state cannot be proven; the transaction evidence is left untouched.
func RecoverStagedCompactionTransactions(sessionDir string) error {
	return recoverStagedCompactionTransactions(sessionDir)
}

// settlePreparedStagedCompactionTransactions settles every prepared staged
// transaction except the one at currentIndex. A new rewrite must not overwrite
// a still-prepared target-prefix proof: if the earlier transaction cannot be
// durably settled, the rewrite is refused.
func settlePreparedStagedCompactionTransactions(sessionDir string, currentIndex int) error {
	files, err := listPreparedStagedCompactionTransactions(sessionDir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.Manifest.TranscriptIndex == currentIndex {
			continue
		}
		if err := settleStagedCompactionTransaction(sessionDir, file.Manifest, true); err != nil {
			return err
		}
	}
	return nil
}

// verifyStagedCompactionPublishedState reports whether sessionDir holds the
// verified published target of manifest: main.jsonl starts with exactly
// TargetRecordCount complete records hashing to TargetFingerprint, the recorded
// original transcript is intact at the backup path (or absent when the
// transaction started without one), and no staging file survived. A false
// result with a nil error means main.jsonl does not hold the target prefix, so
// the caller must judge the transaction against the original-transcript
// branches. Any other disk state is an error: the transaction cannot be proven.
func verifyStagedCompactionPublishedState(sessionDir string, manifest compactionTransactionManifest) (bool, error) {
	mainBytes, mainPresent, err := readOptionalSessionFile(filepath.Join(sessionDir, identity.MainSessionLogFilename))
	if err != nil {
		return false, fmt.Errorf("read main transcript for compaction recovery: %w", err)
	}
	if !mainPresent {
		return false, nil
	}
	prefix, ok := compactionJSONLRecordPrefix(mainBytes, manifest.TargetRecordCount)
	if !ok || compactionBytesFingerprint(prefix) != manifest.TargetFingerprint {
		return false, nil
	}
	backupBytes, backupPresent, err := readOptionalSessionFile(compactionBackupPath(sessionDir, manifest.TranscriptIndex))
	if err != nil {
		return false, fmt.Errorf("read compaction backup transcript: %w", err)
	}
	if err := verifyStagedCompactionBackup(manifest, backupBytes, backupPresent); err != nil {
		return false, err
	}
	stagePath := compactionStagePath(sessionDir, manifest.TranscriptIndex)
	if _, statErr := os.Stat(stagePath); statErr == nil {
		return false, fmt.Errorf("staging file %s survived a published target", filepath.Base(stagePath))
	} else if !os.IsNotExist(statErr) {
		return false, fmt.Errorf("stat compaction staging file: %w", statErr)
	}
	return true, nil
}

// settleStagedCompactionTransaction proves the disk state of one prepared
// transaction and records its terminal status. The decision table only accepts
// states that name a complete old or complete new transcript:
//
//   - the published target prefix, with the verified original backup (or no
//     backup when there was no original);
//   - the untouched original transcript with no backup;
//   - a missing main transcript whose verified backup is the original;
//   - no main and no backup when the transaction started without one.
func settleStagedCompactionTransaction(sessionDir string, manifest compactionTransactionManifest, requireDurableCommit bool) error {
	if err := validateStagedCompactionTransaction(manifest); err != nil {
		return fmt.Errorf("compaction transaction %s: %w", manifest.TransactionID, err)
	}
	published, err := verifyStagedCompactionPublishedState(sessionDir, manifest)
	if err != nil {
		return fmt.Errorf("compaction transaction %s: %w", manifest.TransactionID, err)
	}
	if published {
		if err := updateCompactionTransactionStatus(sessionDir, manifest.TransactionID, compactionTransactionCommitted); err != nil {
			if requireDurableCommit {
				// A new rewrite is about to replace the very prefix this
				// transaction proves. Admission may trust the verified disk state
				// without the status write, but an overwrite must not destroy the
				// only proof before the committed marker is durable.
				return fmt.Errorf("compaction transaction %s: committed status must be durable before its target prefix is overwritten: %w", manifest.TransactionID, err)
			}
			// The proof is durable in main.jsonl; a leftover prepared marker
			// only means the status write has not landed. Admission may
			// continue and a later restore retries the status update.
			log.Warnf("failed to record recovered compaction transaction status transaction_id=%v error=%v", manifest.TransactionID, err)
		}
		log.Infof("recovered published staged compaction transaction transaction_id=%v index=%v target_records=%v", manifest.TransactionID, manifest.TranscriptIndex, manifest.TargetRecordCount)
		return nil
	}

	mainPath := filepath.Join(sessionDir, identity.MainSessionLogFilename)
	mainBytes, mainPresent, err := readOptionalSessionFile(mainPath)
	if err != nil {
		return fmt.Errorf("read main transcript for compaction recovery: %w", err)
	}
	backupPath := compactionBackupPath(sessionDir, manifest.TranscriptIndex)
	backupBytes, backupPresent, err := readOptionalSessionFile(backupPath)
	if err != nil {
		return fmt.Errorf("read compaction backup transcript: %w", err)
	}
	stagePath := compactionStagePath(sessionDir, manifest.TranscriptIndex)

	if manifest.OriginalTranscriptPresent {
		switch {
		case mainPresent && !backupPresent:
			if compactionBytesFingerprint(mainBytes) != manifest.OriginalTranscriptFingerprint {
				return fmt.Errorf("compaction transaction %s: main transcript matches neither the published target nor the recorded original", manifest.TransactionID)
			}
			return abortStagedCompactionTransaction(sessionDir, manifest, stagePath)
		case !mainPresent && backupPresent:
			if compactionBytesFingerprint(backupBytes) != manifest.OriginalTranscriptFingerprint {
				return fmt.Errorf("compaction transaction %s: backup transcript does not match the recorded original", manifest.TransactionID)
			}
			if err := os.Rename(backupPath, mainPath); err != nil {
				return fmt.Errorf("compaction transaction %s: restore original transcript: %w", manifest.TransactionID, err)
			}
			if err := privatefs.SyncDir(sessionDir); err != nil {
				return fmt.Errorf("compaction transaction %s: sync session directory after restoring the original transcript: %w", manifest.TransactionID, err)
			}
			log.Infof("restored original transcript from compaction backup transaction_id=%v index=%v", manifest.TransactionID, manifest.TranscriptIndex)
			return abortStagedCompactionTransaction(sessionDir, manifest, stagePath)
		case mainPresent && backupPresent:
			return fmt.Errorf("compaction transaction %s: main transcript and compaction backup are both present without a published target", manifest.TransactionID)
		default:
			return fmt.Errorf("compaction transaction %s: original transcript and its compaction backup are both missing", manifest.TransactionID)
		}
	}

	if mainPresent || backupPresent {
		return fmt.Errorf("compaction transaction %s: unexpected transcript or backup for a transaction that started without one", manifest.TransactionID)
	}
	return abortStagedCompactionTransaction(sessionDir, manifest, stagePath)
}

// verifyStagedCompactionBackup checks that the backup is exactly the original
// transcript the transaction recorded, and that no backup exists when the
// transaction started without one.
func verifyStagedCompactionBackup(manifest compactionTransactionManifest, backupBytes []byte, backupPresent bool) error {
	if manifest.OriginalTranscriptPresent {
		if !backupPresent {
			return fmt.Errorf("published target has no original-transcript backup")
		}
		if got := compactionBytesFingerprint(backupBytes); got != manifest.OriginalTranscriptFingerprint {
			return fmt.Errorf("backup transcript fingerprint %s does not match the recorded original %s", got, manifest.OriginalTranscriptFingerprint)
		}
		return nil
	}
	if backupPresent {
		return fmt.Errorf("published target left a backup although the transaction started without a transcript")
	}
	return nil
}

// abortStagedCompactionTransaction removes the unpublished staging file and
// records the transaction aborted. The manifest write syncs the session
// directory, so both changes become durable together.
func abortStagedCompactionTransaction(sessionDir string, manifest compactionTransactionManifest, stagePath string) error {
	if err := os.Remove(stagePath); err != nil && !os.IsNotExist(err) {
		log.Warnf("failed to remove abandoned compaction staging file path=%v error=%v", stagePath, err)
	}
	if err := updateCompactionTransactionStatus(sessionDir, manifest.TransactionID, compactionTransactionAborted); err != nil {
		return fmt.Errorf("compaction transaction %s: record aborted status: %w", manifest.TransactionID, err)
	}
	log.Infof("recovered aborted staged compaction transaction transaction_id=%v index=%v", manifest.TransactionID, manifest.TranscriptIndex)
	return nil
}

// readOptionalSessionFile reads a session file and distinguishes a missing file
// from an empty one.
func readOptionalSessionFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return data, true, nil
	}
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return nil, false, err
}

// RecentResumeSessionCandidates returns the same newest-first ordering as
// recovery.RecentSessionCandidates, plus session directories that are only
// discoverable through a prepared staged compaction transaction. It lives in
// the agent package because the transaction format is agent-owned state;
// internal/recovery must stay unaware of it.
//
// A corrupt or unknown staged marker anywhere in the listing is an error: the
// caller must surface it instead of silently continuing with an older session
// whose transcript the failed publication never named.
func RecentResumeSessionCandidates(sessionsDir, excludeDir string) ([]string, error) {
	candidates := recovery.RecentSessionCandidates(sessionsDir, excludeDir)
	type resumeCandidate struct {
		path     string
		id       string
		lastSeen time.Time
	}
	merged := make([]resumeCandidate, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, sessionPath := range candidates {
		// A non-empty transcript makes a session an ordinary candidate, not a
		// session without staged evidence: corrupt or unknown markers must fail
		// admission here too, or a held lock would hide them behind an older
		// session instead of surfacing the evidence the recovery must refuse.
		if _, err := StagedCompactionRecoveryPending(sessionPath); err != nil {
			return nil, fmt.Errorf("inspect staged compaction transaction in session %s: %w", filepath.Base(sessionPath), err)
		}
		seen[sessionPath] = struct{}{}
		lastSeen, _ := resumeCandidateActivity(sessionPath)
		merged = append(merged, resumeCandidate{path: sessionPath, id: filepath.Base(sessionPath), lastSeen: lastSeen})
	}
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return candidates, nil
	}
	for _, entry := range entries {
		if !entry.IsDir() || recovery.IsDeletingSessionDirName(entry.Name()) {
			continue
		}
		sessionPath := filepath.Join(sessionsDir, entry.Name())
		if excludeDir != "" && sessionPath == excludeDir {
			continue
		}
		if _, ok := seen[sessionPath]; ok {
			continue
		}
		pending, pendingErr := StagedCompactionRecoveryPending(sessionPath)
		if pendingErr != nil {
			return nil, fmt.Errorf("inspect staged compaction transaction in session %s: %w", entry.Name(), pendingErr)
		}
		if !pending {
			continue
		}
		lastSeen, _ := resumeCandidateActivity(sessionPath)
		merged = append(merged, resumeCandidate{path: sessionPath, id: entry.Name(), lastSeen: lastSeen})
	}
	sort.SliceStable(merged, func(i, j int) bool {
		if !merged[i].lastSeen.Equal(merged[j].lastSeen) {
			return merged[i].lastSeen.After(merged[j].lastSeen)
		}
		return merged[i].id > merged[j].id
	})
	paths := make([]string, 0, len(merged))
	for _, candidate := range merged {
		paths = append(paths, candidate.path)
	}
	return paths, nil
}

// resumeCandidateActivity mirrors recovery's session activity rule (a non-empty
// main transcript, else a non-empty input queue, extended by the usage-summary
// write) and additionally considers the staged compaction evidence for a
// session whose main transcript is temporarily absent.
func resumeCandidateActivity(sessionPath string) (time.Time, bool) {
	mainInfo, _ := os.Stat(filepath.Join(sessionPath, identity.MainSessionLogFilename))
	queueInfo, _ := os.Stat(filepath.Join(sessionPath, recovery.InputDeliveryFile))
	summaryInfo, _ := os.Stat(filepath.Join(sessionPath, analytics.SessionUsageSummaryFileName))
	var lastActive time.Time
	found := false
	if mainInfo != nil && mainInfo.Size() > 0 {
		lastActive = mainInfo.ModTime()
		found = true
	} else if queueInfo != nil && queueInfo.Size() > 0 {
		lastActive = queueInfo.ModTime()
		found = true
	}
	if summaryInfo != nil && summaryInfo.ModTime().After(lastActive) {
		lastActive = summaryInfo.ModTime()
		found = true
	}
	for _, info := range stagedCompactionRecoveryFiles(sessionPath) {
		if info.ModTime().After(lastActive) {
			lastActive = info.ModTime()
			found = true
		}
	}
	return lastActive, found
}

// stagedCompactionRecoveryFiles lists the transaction evidence of one session
// directory: the prepared manifests plus the staging and backup files their
// indexes derive.
func stagedCompactionRecoveryFiles(sessionPath string) []os.FileInfo {
	entries, err := os.ReadDir(sessionPath)
	if err != nil {
		return nil
	}
	var out []os.FileInfo
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		isTransactionManifest := isCompactionTransactionManifestFile(name)
		isStage := strings.HasPrefix(name, "main.compaction-stage-") && strings.HasSuffix(name, ".jsonl")
		isBackup := strings.HasPrefix(name, "main.pre-compress-") && strings.HasSuffix(name, ".jsonl")
		if !isTransactionManifest && !isStage && !isBackup {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, info)
	}
	return out
}
