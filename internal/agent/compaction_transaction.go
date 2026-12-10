package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
)

type compactionTransactionStatus string

const (
	compactionTransactionPrepared  compactionTransactionStatus = "prepared"
	compactionTransactionCommitted compactionTransactionStatus = "committed"
	compactionTransactionAborted   compactionTransactionStatus = "aborted"
)

// compactionRewriteProtocolStagedAtomic marks a transaction whose transcript
// rewrite used the staged-atomic publish protocol: the complete new transcript
// is written to a staging file, synced, and then published with two renames
// instead of one durable append per record. A manifest without this marker is a
// legacy transaction. It never takes the staged recovery path, no matter which
// files happen to share its TranscriptIndex.
const compactionRewriteProtocolStagedAtomic = "staged-atomic-v1"

// compactionRewriteProtocolLegacy is the zero protocol: one durable append per
// persisted record, with the pre-existing rename and rollback behavior.
const compactionRewriteProtocolLegacy = ""

type compactionTransactionManifest struct {
	Version           int    `json:"version"`
	TransactionID     string `json:"transaction_id"`
	ProposalID        string `json:"proposal_id,omitempty"`
	SourceFingerprint string `json:"source_fingerprint,omitempty"`
	ArchivePath       string `json:"archive_path"`
	ArchiveMetaPath   string `json:"archive_meta_path"`
	TranscriptIndex   int    `json:"transcript_index"`
	TargetFingerprint string `json:"target_fingerprint,omitempty"`
	// RewriteProtocol is recorded atomically together with the fingerprints
	// below, before the rewrite touches main.jsonl / backup / staging. An empty
	// value means the legacy per-record durable rewrite.
	RewriteProtocol string `json:"rewrite_protocol,omitempty"`
	// TargetRecordCount is the number of complete JSONL records the rewrite
	// publishes. The target fingerprint covers exactly those records, so later
	// ordinary appends to main.jsonl stay outside the proof.
	TargetRecordCount int `json:"target_record_count,omitzero"`
	// OriginalTranscriptFingerprint is the SHA-256 of the whole pre-rename
	// main.jsonl byte stream (newlines included). It is not the archive source
	// fingerprint (SourceFingerprint), which covers only the archived prefix.
	OriginalTranscriptFingerprint string `json:"original_transcript_fingerprint,omitempty"`
	// OriginalTranscriptPresent distinguishes a missing main.jsonl from an empty
	// one: the latter still has a fingerprint (of zero bytes).
	OriginalTranscriptPresent bool                        `json:"original_transcript_present,omitzero"`
	Status                    compactionTransactionStatus `json:"status"`
	UpdatedAt                 time.Time                   `json:"updated_at"`
}

// compactionBackupBasename is the session-root backup name for a compaction
// index. Recovery derives it from the transaction's TranscriptIndex instead of
// trusting any path recorded in the manifest.
func compactionBackupBasename(index int) string {
	return fmt.Sprintf("main.pre-compress-%d.jsonl", index)
}

// compactionStageBasename is the session-root staging name for a compaction
// index. The allocator never reuses an index, so a stage name identifies
// exactly one transaction.
func compactionStageBasename(index int) string {
	return fmt.Sprintf("main.compaction-stage-%d.jsonl", index)
}

func compactionBackupPath(sessionDir string, index int) string {
	return filepath.Join(sessionDir, compactionBackupBasename(index))
}

func compactionStagePath(sessionDir string, index int) string {
	return filepath.Join(sessionDir, compactionStageBasename(index))
}

func compactionTranscriptFingerprint(messages []message.Message) string {
	h := sha256.New()
	for _, msg := range messages {
		data, _ := jsonx.Marshal(msg)
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{'\n'})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// compactionRecordsFingerprint hashes the exact JSONL records the compaction
// rewrite appends. It is the apply-side twin of compactionTranscriptFingerprint:
// restore re-marshals the reloaded transcript, which reproduces the persisted
// records byte for byte, so the two agree even for messages whose binary parts
// were persisted as file references (an in-memory hash would diverge there).
func compactionRecordsFingerprint(records [][]byte) string {
	h := sha256.New()
	for _, rec := range records {
		_, _ = h.Write(rec)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// compactionRewriteEvidence is the pre-publication state a staged rewrite
// records in its transaction manifest. It is written before main.jsonl, the
// backup or the staging file are touched, so a crash at any later point can be
// classified from durable evidence alone.
type compactionRewriteEvidence struct {
	TargetFingerprint   string
	TargetRecordCount   int
	OriginalFingerprint string
	OriginalPresent     bool
}

// recordCompactionRewriteEvidence marks the transaction as a staged-atomic
// rewrite and records the evidence the restore path needs. The write is durable
// before the caller may touch the transcript, the backup or the staging file.
func recordCompactionRewriteEvidence(sessionDir, transactionID string, evidence compactionRewriteEvidence) error {
	path := compactionTransactionManifestPath(sessionDir, transactionID)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read compaction transaction: %w", err)
	}
	var manifest compactionTransactionManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("decode compaction transaction: %w", err)
	}
	manifest.RewriteProtocol = compactionRewriteProtocolStagedAtomic
	manifest.TargetFingerprint = evidence.TargetFingerprint
	manifest.TargetRecordCount = evidence.TargetRecordCount
	manifest.OriginalTranscriptFingerprint = evidence.OriginalFingerprint
	manifest.OriginalTranscriptPresent = evidence.OriginalPresent
	if err := writeCompactionTransactionManifest(sessionDir, manifest); err != nil {
		return fmt.Errorf("record compaction rewrite evidence: %w", err)
	}
	return nil
}

func compactionTransactionManifestPath(sessionDir, transactionID string) string {
	return filepath.Join(sessionDir, "compaction-txn-"+transactionID+".json")
}

// compactionTransactionFile is one decoded compaction-txn-*.json manifest in a
// session directory. Err carries a per-file read/decode failure so callers
// with different error policies (abort the whole scan vs skip the entry) can
// keep their own handling.
type compactionTransactionFile struct {
	TransactionID string
	Path          string
	Manifest      compactionTransactionManifest
	Err           error
}

// isCompactionTransactionManifestFile reports whether a directory entry name
// is a compaction transaction manifest.
func isCompactionTransactionManifestFile(name string) bool {
	return strings.HasPrefix(name, "compaction-txn-") && strings.HasSuffix(name, ".json")
}

// listCompactionTransactionManifests scans sessionDir for every
// compaction-txn-*.json manifest. ReadDir failures abort the scan; a per-file
// read or decode failure is recorded on the entry's Err field instead of
// aborting, so the three consumers (reconcile, crash-window proof, stale
// sweep) keep their distinct error handling.
func listCompactionTransactionManifests(sessionDir string) ([]compactionTransactionFile, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return nil, err
	}
	var out []compactionTransactionFile
	for _, entry := range entries {
		if entry.IsDir() || !isCompactionTransactionManifestFile(entry.Name()) {
			continue
		}
		path := filepath.Join(sessionDir, entry.Name())
		file := compactionTransactionFile{
			TransactionID: strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "compaction-txn-"), ".json"),
			Path:          path,
		}
		data, err := os.ReadFile(path)
		if err != nil {
			file.Err = err
			out = append(out, file)
			continue
		}
		if err := json.Unmarshal(data, &file.Manifest); err != nil {
			file.Err = fmt.Errorf("decode %s: %w", entry.Name(), err)
			out = append(out, file)
			continue
		}
		out = append(out, file)
	}
	return out, nil
}

func writeCompactionTransactionManifest(sessionDir string, manifest compactionTransactionManifest) error {
	if strings.TrimSpace(manifest.TransactionID) == "" {
		return fmt.Errorf("empty compaction transaction ID")
	}
	manifest.Version = 1
	manifest.UpdatedAt = time.Now()
	path := compactionTransactionManifestPath(sessionDir, manifest.TransactionID)
	// persistJSONAtomically syncs the file contents and the parent directory,
	// so a rename is durable before a crash can land between the transcript
	// replace and the manifest's status update.
	if err := persistJSONAtomically(sessionDir, path, ".compaction-txn", manifest); err != nil {
		return fmt.Errorf("write compaction transaction manifest: %w", err)
	}
	return nil
}

func updateCompactionTransactionStatus(sessionDir, transactionID string, status compactionTransactionStatus) error {
	path := compactionTransactionManifestPath(sessionDir, transactionID)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read compaction transaction: %w", err)
	}
	var manifest compactionTransactionManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("decode compaction transaction: %w", err)
	}
	manifest.Status = status
	return writeCompactionTransactionManifest(sessionDir, manifest)
}

func reconcileCompactionTransactions(sessionDir string, messages []message.Message) error {
	files, err := listCompactionTransactionManifests(sessionDir)
	if err != nil {
		return err
	}
	// The transcript fingerprint is a full serialization of the message list;
	// only a prepared manifest that records a target fingerprint can consume
	// it, so it is computed lazily on the first such manifest and reused for
	// the rest of the scan.
	var (
		fingerprint string
		computed    bool
	)
	matches := func(target string) bool {
		if target == "" {
			return false
		}
		if !computed {
			fingerprint = compactionTranscriptFingerprint(messages)
			computed = true
		}
		return target == fingerprint
	}
	for _, file := range files {
		if file.Err != nil {
			return file.Err
		}
		if file.Manifest.Status != compactionTransactionPrepared {
			continue
		}
		// A staged-atomic transaction records a prefix fingerprint in raw record
		// bytes, not a whole-serialized-transcript fingerprint, and its recovery
		// runs against the raw main.jsonl before LoadMessages. Re-judging it here
		// with the legacy whole-list comparison would abort a publish that the
		// prefixed proof accepted, so it is left to the staged recovery (which
		// keeps the prepared marker when only the status write failed).
		if file.Manifest.RewriteProtocol != "" {
			continue
		}
		status := compactionTransactionAborted
		if matches(file.Manifest.TargetFingerprint) {
			status = compactionTransactionCommitted
		}
		if err := updateCompactionTransactionStatus(sessionDir, file.Manifest.TransactionID, status); err != nil {
			return err
		}
	}
	return nil
}

// modelDrivenCommittedApplyBatch reconciles the model-driven apply crash
// window at restore time. A crash that lands after ReplacePrefixAtomic
// rewrote the transcript — before or after the manifest's committed status
// was recorded — but before the applied transition and its recovery snapshot
// leaves the persisted proposal reading accepted/preparing although the
// checkpoint is the live transcript head: a restore would then misreport the
// applied reset as "requested but not applied" and lose the
// lastModelDrivenApplyBatch anchor. The reconciliation proves the apply from
// durable state alone: a transaction manifest whose target fingerprint
// matches the current transcript, whose proposal ID matches the persisted
// request, and whose transcript head is the model-driven checkpoint this
// transaction wrote. Checkpoints stamp the apply's request batch on the
// message itself, so the anchor is readable without any in-memory state. It
// returns that batch when the evidence is conclusive, and ok=false otherwise:
// a non-model-driven apply, an unmatched fingerprint, or an unknown proposal
// never overrides the persisted record.
func modelDrivenCommittedApplyBatch(sessionDir string, messages []message.Message, proposalID string) (uint64, bool) {
	proposalID = strings.TrimSpace(proposalID)
	if proposalID == "" || len(messages) == 0 {
		return 0, false
	}
	head := messages[0]
	if !head.IsCompactionSummary || head.CompactionSummaryMode != compactionSummaryModeModelDriven || head.RequestBatch == 0 {
		return 0, false
	}
	files, err := listCompactionTransactionManifests(sessionDir)
	if err != nil {
		return 0, false
	}
	// The transcript fingerprint serializes the whole message list; it is
	// computed once and only when a legacy manifest for this proposal with a
	// recorded target fingerprint is actually found.
	var (
		fingerprint string
		computed    bool
	)
	for _, file := range files {
		if file.Err != nil {
			continue
		}
		manifest := file.Manifest
		switch manifest.Status {
		case compactionTransactionCommitted:
		case compactionTransactionPrepared:
			// A staged-atomic transaction whose committed status write never
			// landed is still the durable proof of a model-driven apply when its
			// published disk state verifies below. A prepared legacy manifest
			// keeps its old semantics: only a committed one proves an apply.
			if manifest.RewriteProtocol != compactionRewriteProtocolStagedAtomic {
				continue
			}
		default:
			continue
		}
		if strings.TrimSpace(manifest.ProposalID) != proposalID {
			continue
		}
		if manifest.TargetFingerprint == "" {
			continue
		}
		if manifest.RewriteProtocol == compactionRewriteProtocolStagedAtomic {
			// A staged-atomic target fingerprint covers exactly the published
			// prefix, so later ordinary appends must not invalidate the proof.
			if !compactionStagedPrefixMatches(manifest, messages) {
				continue
			}
			if manifest.Status == compactionTransactionPrepared {
				// Only a structurally complete manifest whose published disk state
				// verifies (target prefix, intact original backup, no staging
				// leftover) may stand in for the committed status update; an
				// unproven transaction must not be reported as applied.
				if err := validateStagedCompactionTransaction(manifest); err != nil {
					log.Warnf("cannot verify prepared staged apply proof transaction_id=%v error=%v", manifest.TransactionID, err)
					continue
				}
				published, verifyErr := verifyStagedCompactionPublishedState(sessionDir, manifest)
				if verifyErr != nil {
					log.Warnf("cannot verify prepared staged apply proof transaction_id=%v error=%v", manifest.TransactionID, verifyErr)
					continue
				}
				if !published {
					continue
				}
			}
			return head.RequestBatch, true
		}
		if manifest.RewriteProtocol != compactionRewriteProtocolLegacy {
			// ADR: only a manifest without a protocol marker is legacy. An
			// unknown non-empty protocol is not a settlement proof, so it must
			// never fall through to the whole-transcript fingerprint.
			continue
		}
		if !computed {
			fingerprint = compactionTranscriptFingerprint(messages)
			computed = true
		}
		if manifest.TargetFingerprint == fingerprint {
			return head.RequestBatch, true
		}
	}
	return 0, false
}

// compactionStagedPrefixMatches reports whether the first TargetRecordCount
// records of the loaded transcript still hash to the manifest's target
// fingerprint. The loaded messages re-serialize to the persisted record bytes,
// so the whole-list fingerprint machinery and the raw-prefix proof stay
// consistent. Counts that cannot describe a prefix are treated as a mismatch.
func compactionStagedPrefixMatches(manifest compactionTransactionManifest, messages []message.Message) bool {
	count := manifest.TargetRecordCount
	if count <= 0 || count > len(messages) {
		return false
	}
	return compactionTranscriptFingerprint(messages[:count]) == manifest.TargetFingerprint
}

// removeCompactionTransactionManifest deletes a transaction manifest file,
// logging (never failing) when the removal itself fails. Terminal manifests
// have no further role once the apply settlement is durable: committed
// applies are proven by the target-fingerprint reconciliation at restore, the
// model-driven crash-window fix reads the manifest only while the apply
// settlement is not durable (the case where this removal never ran), and
// reconcileCompactionTransactions only ever flips prepared manifests. Leaving
// the files in place would grow the session directory with every compaction.
func removeCompactionTransactionManifest(sessionDir, transactionID string) {
	if strings.TrimSpace(transactionID) == "" {
		return
	}
	if err := os.Remove(compactionTransactionManifestPath(sessionDir, transactionID)); err != nil && !os.IsNotExist(err) {
		log.Warnf("failed to remove compaction transaction manifest transaction_id=%v error=%v", transactionID, err)
	}
}
