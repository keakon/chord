package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/recovery"
)

// stagedTestRecords renders the persisted JSONL records for messages.
func stagedTestRecords(t *testing.T, sessionDir string, messages []message.Message) [][]byte {
	t.Helper()
	rm := recovery.NewRecoveryManager(sessionDir)
	defer rm.Close()
	records := make([][]byte, len(messages))
	for i, msg := range messages {
		rec, err := rm.PersistedRecord(msg)
		if err != nil {
			t.Fatalf("PersistedRecord(%d): %v", i, err)
		}
		records[i] = rec
	}
	return records
}

func stagedTestJoin(records [][]byte) []byte {
	return bytes.Join(records, nil)
}

// writeStagedTestTransaction writes a structurally valid prepared
// staged-atomic manifest for dir.
func writeStagedTestTransaction(t *testing.T, dir string, manifest compactionTransactionManifest) compactionTransactionManifest {
	t.Helper()
	if manifest.TransactionID == "" {
		manifest.TransactionID = "1-1"
	}
	if manifest.TranscriptIndex == 0 {
		manifest.TranscriptIndex = 1
	}
	if manifest.Status == "" {
		manifest.Status = compactionTransactionPrepared
	}
	manifest.RewriteProtocol = compactionRewriteProtocolStagedAtomic
	if err := writeCompactionTransactionManifest(dir, manifest); err != nil {
		t.Fatalf("write staged transaction: %v", err)
	}
	return manifest
}

func readStagedTestManifest(t *testing.T, dir, transactionID string) compactionTransactionManifest {
	t.Helper()
	data, err := os.ReadFile(compactionTransactionManifestPath(dir, transactionID))
	if err != nil {
		t.Fatalf("read transaction manifest: %v", err)
	}
	var manifest compactionTransactionManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode transaction manifest: %v", err)
	}
	return manifest
}

// readStagedTestManifestOptional reads a transaction manifest, reporting
// ok=false when the apply already removed it after a durable settlement.
func readStagedTestManifestOptional(t *testing.T, dir, transactionID string) (compactionTransactionManifest, bool) {
	t.Helper()
	data, err := os.ReadFile(compactionTransactionManifestPath(dir, transactionID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return compactionTransactionManifest{}, false
		}
		t.Fatalf("read transaction manifest: %v", err)
	}
	var manifest compactionTransactionManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode transaction manifest: %v", err)
	}
	return manifest, true
}

func stagedTestWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", filepath.Base(path), err)
	}
}

func stagedTestRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	return data
}

func stagedTestStatMissing(t *testing.T, path, what string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s must not exist after the operation: %s (err=%v)", what, filepath.Base(path), err)
	}
}

func TestStagedCompactionPublisherPublishesNewTranscript(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	old := []byte("{\"old\":1}\n")
	stagedTestWrite(t, mainPath, old)
	records := [][]byte{[]byte("{\"new\":1}\n"), []byte("{\"new\":2}\n")}

	pub := newStagedCompactionPublisher(dir, 3)
	writes := 0
	pub.writeFile = func(root, path string, data []byte) error {
		writes++
		if want := compactionStagePath(dir, 3); path != want {
			t.Errorf("staged path = %s, want %s", filepath.Base(path), filepath.Base(want))
		}
		if got, want := data, stagedTestJoin(records); !bytes.Equal(got, want) {
			t.Errorf("staged bytes = %q, want %q", got, want)
		}
		return writeStagedCompactionTranscript(root, path, data)
	}
	syncs := 0
	pub.syncDir = func(string) error { syncs++; return nil }

	outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
	if err != nil || outcome != stagedCompactionPublished {
		t.Fatalf("publish = (%v, %v), want published", outcome, err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, stagedTestJoin(records)) {
		t.Fatalf("main transcript = %q, want the staged records", got)
	}
	if got := stagedTestRead(t, compactionBackupPath(dir, 3)); !bytes.Equal(got, old) {
		t.Fatalf("backup transcript = %q, want the original bytes", got)
	}
	stagedTestStatMissing(t, compactionStagePath(dir, 3), "staging file")
	if writes != 1 {
		t.Fatalf("staged transcript write+file sync calls = %d, want exactly 1", writes)
	}
	if syncs != 2 {
		t.Fatalf("directory syncs = %d, want 2 (backup rename + publication)", syncs)
	}
}

func TestStagedCompactionPublisherStageWriteFailureLeavesTranscript(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "short write", err: fmt.Errorf("stage: %w", io.ErrShortWrite)},
		{name: "file sync", err: errors.New("stage: input/output error")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
			old := []byte("{\"old\":1}\n")
			stagedTestWrite(t, mainPath, old)
			records := [][]byte{[]byte("{\"new\":1}\n")}

			pub := newStagedCompactionPublisher(dir, 1)
			pub.writeFile = func(string, string, []byte) error { return tc.err }
			syncs := 0
			pub.syncDir = func(string) error { syncs++; return nil }

			outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
			if err == nil || outcome != stagedCompactionAborted {
				t.Fatalf("publish = (%v, %v), want an ordinary abort", outcome, err)
			}
			if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
				t.Fatalf("main transcript changed to %q after a staging failure", got)
			}
			stagedTestStatMissing(t, compactionStagePath(dir, 1), "staging file")
			stagedTestStatMissing(t, compactionBackupPath(dir, 1), "backup transcript")
			if syncs != 0 {
				t.Fatalf("directory syncs = %d, want 0 before the transcript is touched", syncs)
			}
		})
	}
}

func TestStagedCompactionPublisherBackupRenameFailureLeavesTranscript(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	old := []byte("{\"old\":1}\n")
	stagedTestWrite(t, mainPath, old)
	records := [][]byte{[]byte("{\"new\":1}\n")}

	pub := newStagedCompactionPublisher(dir, 2)
	pub.rename = func(string, string) error { return errors.New("rename blocked") }

	outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
	if err == nil || outcome != stagedCompactionAborted {
		t.Fatalf("publish = (%v, %v), want an ordinary abort", outcome, err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("main transcript changed to %q after a failed backup rename", got)
	}
	stagedTestStatMissing(t, compactionStagePath(dir, 2), "staging file")
	stagedTestStatMissing(t, compactionBackupPath(dir, 2), "backup transcript")
}

func TestStagedCompactionPublisherBackupDirSyncFailureRestoresTranscript(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	old := []byte("{\"old\":1}\n")
	stagedTestWrite(t, mainPath, old)
	records := [][]byte{[]byte("{\"new\":1}\n")}

	pub := newStagedCompactionPublisher(dir, 4)
	syncCalls := 0
	pub.syncDir = func(string) error {
		syncCalls++
		if syncCalls == 1 {
			return errors.New("directory sync failed")
		}
		return nil
	}

	outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
	if err == nil || outcome != stagedCompactionAborted {
		t.Fatalf("publish = (%v, %v), want an ordinary abort after the verified rollback", outcome, err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("main transcript = %q, want the restored original", got)
	}
	stagedTestStatMissing(t, compactionBackupPath(dir, 4), "backup transcript")
	stagedTestStatMissing(t, compactionStagePath(dir, 4), "staging file")
	if syncCalls != 2 {
		t.Fatalf("directory sync calls = %d, want the failed backup sync plus the rollback sync", syncCalls)
	}
}

func TestStagedCompactionPublisherPublishRenameFailureRestoresTranscript(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	old := []byte("{\"old\":1}\n")
	stagedTestWrite(t, mainPath, old)
	records := [][]byte{[]byte("{\"new\":1}\n")}

	pub := newStagedCompactionPublisher(dir, 5)
	renames := 0
	pub.rename = func(oldPath, newPath string) error {
		renames++
		if renames == 2 {
			return errors.New("publish rename failed")
		}
		return os.Rename(oldPath, newPath)
	}

	outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
	if err == nil || outcome != stagedCompactionAborted {
		t.Fatalf("publish = (%v, %v), want an ordinary abort after the verified rollback", outcome, err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("main transcript = %q, want the restored original", got)
	}
	stagedTestStatMissing(t, compactionBackupPath(dir, 5), "backup transcript")
	stagedTestStatMissing(t, compactionStagePath(dir, 5), "staging file")
}

func TestStagedCompactionPublisherRollbackWithUnverifiedBackupIsUncertain(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	old := []byte("{\"old\":1}\n")
	stagedTestWrite(t, mainPath, old)
	records := [][]byte{[]byte("{\"new\":1}\n")}

	pub := newStagedCompactionPublisher(dir, 6)
	renames := 0
	pub.rename = func(oldPath, newPath string) error {
		renames++
		if renames == 1 {
			if err := os.Rename(oldPath, newPath); err != nil {
				return err
			}
			// The backup no longer proves the original transcript.
			return os.WriteFile(newPath, []byte("tampered"), 0o600)
		}
		return errors.New("publish rename failed")
	}

	outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
	if err == nil || outcome != stagedCompactionUncertain {
		t.Fatalf("publish = (%v, %v), want an unknown outcome", outcome, err)
	}
	stagedTestStatMissing(t, mainPath, "main transcript")
	if got := stagedTestRead(t, compactionBackupPath(dir, 6)); string(got) != "tampered" {
		t.Fatalf("unverified backup was renamed or rewritten: %q", got)
	}
}

func TestStagedCompactionPublisherFinalDirSyncFailureIsUncertain(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	old := []byte("{\"old\":1}\n")
	stagedTestWrite(t, mainPath, old)
	records := [][]byte{[]byte("{\"new\":1}\n")}

	pub := newStagedCompactionPublisher(dir, 7)
	syncCalls := 0
	pub.syncDir = func(string) error {
		syncCalls++
		if syncCalls == 2 {
			return errors.New("publication directory sync failed")
		}
		return nil
	}

	outcome, err := pub.publish(records, compactionBytesFingerprint(old), true)
	if err == nil || outcome != stagedCompactionUncertain {
		t.Fatalf("publish = (%v, %v), want an unknown outcome", outcome, err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, stagedTestJoin(records)) {
		t.Fatalf("main transcript = %q, want the published records left untouched", got)
	}
	if got := stagedTestRead(t, compactionBackupPath(dir, 7)); !bytes.Equal(got, old) {
		t.Fatalf("backup transcript = %q, want the original left as evidence", got)
	}
}

func TestStagedCompactionPublisherWithoutOriginalTranscript(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	records := [][]byte{[]byte("{\"new\":1}\n")}

	outcome, err := newStagedCompactionPublisher(dir, 8).publish(records, "", false)
	if err != nil || outcome != stagedCompactionPublished {
		t.Fatalf("publish = (%v, %v), want published", outcome, err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, stagedTestJoin(records)) {
		t.Fatalf("main transcript = %q, want the staged records", got)
	}
	stagedTestStatMissing(t, compactionBackupPath(dir, 8), "backup transcript")

	// A failed publication rename has no backup to restore, and the pre-state
	// (no transcript at all) is restored by discarding the staging file.
	failDir := t.TempDir()
	failMain := filepath.Join(failDir, identity.MainSessionLogFilename)
	pub := newStagedCompactionPublisher(failDir, 9)
	pub.rename = func(string, string) error { return errors.New("publish rename failed") }
	outcome, err = pub.publish(records, "", false)
	if err == nil || outcome != stagedCompactionAborted {
		t.Fatalf("publish = (%v, %v), want an ordinary abort", outcome, err)
	}
	stagedTestStatMissing(t, failMain, "main transcript")
	stagedTestStatMissing(t, compactionStagePath(failDir, 9), "staging file")
}

func TestStagedCompactionRecoveryPublishesCommittedProofWithLaterAppends(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	head := message.Message{Role: message.RoleUser, Content: "checkpoint", IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven, RequestBatch: 7}
	records := stagedTestRecords(t, dir, []message.Message{head})
	appended := []byte("{\"later\":1}\n")

	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, append(append([]byte(nil), records[0]...), appended...))
	stagedTestWrite(t, compactionBackupPath(dir, 2), old)
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "1-2",
		TranscriptIndex:               2,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})

	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("recover published transaction: %v", err)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionCommitted {
		t.Fatalf("transaction status = %q, want committed", got)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, append(append([]byte(nil), records[0]...), appended...)) {
		t.Fatalf("later appends were rewritten by recovery: %q", got)
	}
	// The committed prefix proof also satisfies the model-driven crash-window
	// check despite the later append.
	messages := []message.Message{head, {Role: message.RoleUser, Content: "tail"}}
	if batch, ok := modelDrivenCommittedApplyBatch(dir, messages, ""); ok {
		t.Fatalf("model-driven reconciliation without a proposal id = batch %d, want ok=false", batch)
	}
	committed := readStagedTestManifest(t, dir, manifest.TransactionID)
	committed.ProposalID = "call-1"
	if err := writeCompactionTransactionManifest(dir, committed); err != nil {
		t.Fatalf("rewrite manifest with proposal: %v", err)
	}
	if batch, ok := modelDrivenCommittedApplyBatch(dir, messages, "call-1"); !ok || batch != 7 {
		t.Fatalf("model-driven reconciliation = batch %d ok %v, want 7 true", batch, ok)
	}
}

func TestStagedCompactionRecoveryRestoresMissingMainFromBackup(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	records := stagedTestRecords(t, dir, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	backupPath := compactionBackupPath(dir, 3)
	stagePath := compactionStagePath(dir, 3)
	stagedTestWrite(t, backupPath, old)
	stagedTestWrite(t, stagePath, stagedTestJoin(records))
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "2-3",
		TranscriptIndex:               3,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})

	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("recover transaction with a missing main transcript: %v", err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("restored main transcript = %q, want the complete original", got)
	}
	stagedTestStatMissing(t, backupPath, "backup transcript")
	stagedTestStatMissing(t, stagePath, "staging file")
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionAborted {
		t.Fatalf("transaction status = %q, want aborted", got)
	}
}

func TestStagedCompactionRecoveryAbortsUnpublishedRewrite(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	records := stagedTestRecords(t, dir, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagePath := compactionStagePath(dir, 4)
	stagedTestWrite(t, mainPath, old)
	stagedTestWrite(t, stagePath, stagedTestJoin(records))
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "3-4",
		TranscriptIndex:               4,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})

	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("recover unpublished transaction: %v", err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("main transcript = %q, want the untouched original", got)
	}
	stagedTestStatMissing(t, stagePath, "staging file")
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionAborted {
		t.Fatalf("transaction status = %q, want aborted", got)
	}
}

func TestStagedCompactionRecoveryAbortsWithoutOriginalTranscript(t *testing.T) {
	dir := t.TempDir()
	records := stagedTestRecords(t, dir, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	stagePath := compactionStagePath(dir, 5)
	stagedTestWrite(t, stagePath, stagedTestJoin(records))
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:     "4-5",
		TranscriptIndex:   5,
		TargetFingerprint: compactionBytesFingerprint(records[0]),
		TargetRecordCount: 1,
	})

	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("recover transaction that started without a transcript: %v", err)
	}
	stagedTestStatMissing(t, stagePath, "staging file")
	stagedTestStatMissing(t, filepath.Join(dir, identity.MainSessionLogFilename), "main transcript")
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionAborted {
		t.Fatalf("transaction status = %q, want aborted", got)
	}
}

func TestStagedCompactionRecoveryFailsClosedOnUnprovableState(t *testing.T) {
	old := []byte("{\"old\":1}\n")
	other := []byte("{\"other\":1}\n")
	newRecord := []byte("{\"new\":1}\n")
	if err := recoverStagedCompactionTransactions(t.TempDir()); err != nil {
		t.Fatalf("an empty session must recover cleanly: %v", err)
	}

	cases := []struct {
		name     string
		main     []byte
		mainSet  bool
		original bool
		backup   []byte
		backupOn bool
		stage    []byte
		stageOn  bool
		mutate   func(*compactionTransactionManifest)
	}{
		{name: "unknown main", main: other, mainSet: true, original: true, mutate: nil},
		{name: "published without backup", main: newRecord, mainSet: true, original: true},
		{name: "published with tampered backup", main: newRecord, mainSet: true, original: true, backup: other, backupOn: true},
		{name: "unexpected transcript without original", main: old, mainSet: true, original: false},
		{name: "main and backup without published target", main: old, mainSet: true, original: true, backup: old, backupOn: true},
		{name: "missing fingerprint", main: old, mainSet: true, original: true, mutate: func(m *compactionTransactionManifest) { m.TargetFingerprint = "" }},
		{name: "missing record count", main: old, mainSet: true, original: true, mutate: func(m *compactionTransactionManifest) { m.TargetRecordCount = 0 }},
		{name: "missing original fingerprint", main: old, mainSet: true, original: true, mutate: func(m *compactionTransactionManifest) { m.OriginalTranscriptFingerprint = "" }},
		{name: "published with leftover staging", main: newRecord, mainSet: true, original: false, stage: newRecord, stageOn: true},
		{name: "truncated target prefix", main: bytes.TrimSuffix(newRecord, []byte{'\n'}), mainSet: true, original: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
			backupPath := compactionBackupPath(dir, 6)
			stagePath := compactionStagePath(dir, 6)
			if tc.mainSet {
				stagedTestWrite(t, mainPath, tc.main)
			}
			if tc.backupOn {
				stagedTestWrite(t, backupPath, tc.backup)
			}
			if tc.stageOn {
				stagedTestWrite(t, stagePath, tc.stage)
			}
			manifest := compactionTransactionManifest{
				TransactionID:                 "5-6",
				TranscriptIndex:               6,
				TargetFingerprint:             compactionBytesFingerprint(newRecord),
				TargetRecordCount:             1,
				OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
				OriginalTranscriptPresent:     tc.original,
			}
			if tc.mutate != nil {
				tc.mutate(&manifest)
			}
			writeStagedTestTransaction(t, dir, manifest)

			if err := recoverStagedCompactionTransactions(dir); err == nil {
				t.Fatal("recovery must fail closed on an unprovable state")
			}
			// Failed recovery must not overwrite or delete any evidence.
			if tc.mainSet {
				if got := stagedTestRead(t, mainPath); !bytes.Equal(got, tc.main) {
					t.Fatalf("main transcript changed to %q on a failed recovery", got)
				}
			} else {
				stagedTestStatMissing(t, mainPath, "main transcript")
			}
			if tc.backupOn {
				if got := stagedTestRead(t, backupPath); !bytes.Equal(got, tc.backup) {
					t.Fatalf("backup transcript changed to %q on a failed recovery", got)
				}
			}
			if tc.stageOn {
				if got := stagedTestRead(t, stagePath); !bytes.Equal(got, tc.stage) {
					t.Fatalf("staging file changed to %q on a failed recovery", got)
				}
			}
			if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionPrepared {
				t.Fatalf("transaction status = %q, want the prepared evidence retained", got)
			}
		})
	}
}

func TestStagedCompactionRecoveryKeepsPreparedMarkerWhenStatusWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	records := stagedTestRecords(t, dir, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, records[0])
	stagedTestWrite(t, compactionBackupPath(dir, 7), old)
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "6-7",
		TranscriptIndex:               7,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("make session dir read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// The published prefix is durable, so admission may continue even though the
	// status update cannot be written; the prepared marker is retried later.
	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("a durable published prefix must still admit the session: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restore session dir permissions: %v", err)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionPrepared {
		t.Fatalf("transaction status = %q, want the prepared marker kept for a retry", got)
	}
}

func TestStagedCompactionRecoveryIgnoresLegacyPreparedManifest(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	backupPath := compactionBackupPath(dir, 8)
	stagedTestWrite(t, mainPath, old)
	stagedTestWrite(t, backupPath, old)
	if err := writeCompactionTransactionManifest(dir, compactionTransactionManifest{
		TransactionID:     "7-8",
		TranscriptIndex:   8,
		TargetFingerprint: compactionBytesFingerprint([]byte("{\"new\":1}\n")),
		Status:            compactionTransactionPrepared,
	}); err != nil {
		t.Fatalf("write legacy manifest: %v", err)
	}

	// A legacy manifest never takes the staged path, so no backup is restored
	// or cleaned up from the index and name alone.
	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("legacy manifest must not be treated as staged evidence: %v", err)
	}
	if got := stagedTestRead(t, backupPath); !bytes.Equal(got, old) {
		t.Fatalf("legacy backup was touched by staged recovery: %q", got)
	}
	if got := readStagedTestManifest(t, dir, "7-8").Status; got != compactionTransactionPrepared {
		t.Fatalf("legacy manifest status = %q, want prepared before legacy reconciliation", got)
	}
	if err := reconcileCompactionTransactions(dir, []message.Message{{Role: message.RoleUser, Content: "live"}}); err != nil {
		t.Fatalf("legacy reconcile: %v", err)
	}
	if got := readStagedTestManifest(t, dir, "7-8").Status; got != compactionTransactionAborted {
		t.Fatalf("legacy manifest status = %q, want the existing aborted reconciliation", got)
	}
	if got := stagedTestRead(t, backupPath); !bytes.Equal(got, old) {
		t.Fatalf("legacy recovery must not roll back from the backup: %q", got)
	}
}

func TestStagedCompactionRecoveryPendingRequiresCompleteEvidence(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	manifest := compactionTransactionManifest{
		TransactionID:                 "8-9",
		TranscriptIndex:               9,
		TargetFingerprint:             compactionBytesFingerprint([]byte("{\"new\":1}\n")),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	}
	if pending, err := StagedCompactionRecoveryPending(dir); pending || err != nil {
		t.Fatalf("a session without a transaction manifest = (%v, %v), want (false, nil)", pending, err)
	}
	writeStagedTestTransaction(t, dir, manifest)
	if pending, err := StagedCompactionRecoveryPending(dir); !pending || err != nil {
		t.Fatalf("a structurally complete staged marker = (%v, %v), want (true, nil)", pending, err)
	}
	incomplete := manifest
	incomplete.TransactionID = "8-10"
	incomplete.TargetFingerprint = ""
	writeStagedTestTransaction(t, dir, incomplete)
	if pending, err := StagedCompactionRecoveryPending(dir); pending || err == nil {
		t.Fatalf("a structurally incomplete marker = (%v, %v), want a corrupt-evidence error", pending, err)
	}
	if err := os.Remove(compactionTransactionManifestPath(dir, incomplete.TransactionID)); err != nil {
		t.Fatal(err)
	}
	if pending, err := StagedCompactionRecoveryPending(dir); !pending || err != nil {
		t.Fatalf("the remaining complete marker = (%v, %v), want (true, nil)", pending, err)
	}
}

// TestStagedCompactionRecoveryAdmissionDistinguishesCorruptMarker pins the
// probe contract: a session without staged evidence reports (false, nil), an
// undecodable file that names the staged protocol is an error instead of a
// silent "no marker", and an undecodable legacy manifest keeps its existing
// tolerance.
func TestStagedCompactionRecoveryAdmissionDistinguishesCorruptMarker(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(compactionTransactionManifestPath(dir, "20-20"), []byte(`{"rewrite_protocol": "staged-atomic-v1",`), 0o600); err != nil {
		t.Fatal(err)
	}
	if pending, err := StagedCompactionRecoveryPending(dir); pending || err == nil {
		t.Fatalf("undecodable staged manifest = (%v, %v), want a corrupt-evidence error", pending, err)
	}

	legacyDir := t.TempDir()
	if err := os.WriteFile(compactionTransactionManifestPath(legacyDir, "21-21"), []byte(`{"transaction_id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if pending, err := StagedCompactionRecoveryPending(legacyDir); pending || err != nil {
		t.Fatalf("undecodable legacy manifest = (%v, %v), want (false, nil)", pending, err)
	}
}

func TestSettlePreparedStagedCompactionTransactionsBeforeRewrite(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	records := stagedTestRecords(t, dir, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, records[0])
	stagedTestWrite(t, compactionBackupPath(dir, 10), old)
	earlier := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "8-10",
		TranscriptIndex:               10,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	current := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:     "9-11",
		TranscriptIndex:   11,
		TargetFingerprint: compactionBytesFingerprint([]byte("{\"next\":1}\n")),
		TargetRecordCount: 1,
	})

	if err := settlePreparedStagedCompactionTransactions(dir, 11); err != nil {
		t.Fatalf("settle earlier staged transaction: %v", err)
	}
	if got := readStagedTestManifest(t, dir, earlier.TransactionID).Status; got != compactionTransactionCommitted {
		t.Fatalf("earlier transaction status = %q, want committed before the prefix is overwritten", got)
	}
	if got := readStagedTestManifest(t, dir, current.TransactionID).Status; got != compactionTransactionPrepared {
		t.Fatalf("current transaction status = %q, want untouched", got)
	}

	// An earlier transaction that cannot be proven must refuse the rewrite.
	unprovable := t.TempDir()
	stagedTestWrite(t, filepath.Join(unprovable, identity.MainSessionLogFilename), []byte("{\"other\":1}\n"))
	stagedTestWrite(t, compactionBackupPath(unprovable, 12), old)
	writeStagedTestTransaction(t, unprovable, compactionTransactionManifest{
		TransactionID:                 "10-12",
		TranscriptIndex:               12,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	if err := settlePreparedStagedCompactionTransactions(unprovable, 13); err == nil {
		t.Fatal("an unprovable earlier transaction must refuse the overwrite")
	}
}

func TestApplyCompactionDraftStagedPublicationUsesOneTranscriptWrite(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	const txnID = "11-1"
	if err := writeCompactionTransactionManifest(a.sessionDir, compactionTransactionManifest{
		TransactionID: txnID, TranscriptIndex: 1, Status: compactionTransactionPrepared,
	}); err != nil {
		t.Fatalf("write prepared manifest: %v", err)
	}

	origWrite := stagedCompactionWriteFile
	writes := 0
	stagedCompactionWriteFile = func(root, path string, data []byte) error {
		writes++
		if path != compactionStagePath(a.sessionDir, 1) {
			t.Errorf("staged transcript path = %s, want the index-derived stage name", filepath.Base(path))
		}
		return origWrite(root, path, data)
	}
	defer func() { stagedCompactionWriteFile = origWrite }()
	origSync := stagedCompactionSyncDir
	dirSyncs := 0
	stagedCompactionSyncDir = func(dir string) error {
		dirSyncs++
		return origSync(dir)
	}
	defer func() { stagedCompactionSyncDir = origSync }()

	draft := &compactionDraft{
		NewMessages:           []message.Message{{Role: message.RoleUser, Content: "checkpoint content", IsCompactionSummary: true}},
		HeadSplit:             1,
		Index:                 1,
		AbsHistoryPath:        filepath.Join(a.sessionDir, "history-1.md"),
		AbsHistoryMetaPath:    filepath.Join(a.sessionDir, "history-1.md.status.json"),
		SummaryMode:           compactionSummaryModeModelDriven,
		PlanID:                11,
		Target:                compactionTarget{sessionEpoch: a.sessionEpoch},
		TransactionID:         txnID,
		TransactionSessionDir: a.sessionDir,
	}
	if err := a.applyCompactionDraft(draft); err != nil {
		t.Fatalf("apply staged draft: %v", err)
	}
	if writes != 1 {
		t.Fatalf("staged transcript write+file sync calls = %d, want one for the whole rewrite", writes)
	}
	if dirSyncs < 2 {
		t.Fatalf("session directory syncs = %d, want at least the two publication barriers", dirSyncs)
	}
	// A durable settlement removes the committed manifest (it only survives a
	// failed snapshot save as the crash-window proof).
	if manifest, ok := readStagedTestManifestOptional(t, a.sessionDir, txnID); ok {
		if manifest.Status != compactionTransactionCommitted && manifest.Status != compactionTransactionPrepared {
			t.Fatalf("transaction status = %q, want a committed record", manifest.Status)
		}
	}
	// The live transcript is exactly the published prefix (the tail is preserved
	// by the replace), and the original transcript is the backup.
	records, err := recovery.NewRecoveryManager(a.sessionDir).LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("load published transcript: %v", err)
	}
	if len(records) == 0 || records[0].Content != "checkpoint content" {
		t.Fatalf("published transcript head = %#v, want the applied checkpoint", records)
	}
	if got := a.ctxMgr.Snapshot()[0].Content; got != "checkpoint content" {
		t.Fatalf("context head = %q, want the applied checkpoint", got)
	}
	backup := stagedTestRead(t, compactionBackupPath(a.sessionDir, 1))
	if !bytes.Contains(backup, []byte("first request")) {
		t.Fatalf("backup transcript does not hold the original history: %q", backup)
	}
}

func TestApplyCompactionDraftUncertainPublicationKeepsEvidenceAndBlocksSession(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	const txnID = "12-1"
	if err := writeCompactionTransactionManifest(a.sessionDir, compactionTransactionManifest{
		TransactionID: txnID, ProposalID: "call-12", SourceFingerprint: "source-fingerprint",
		ArchivePath:     filepath.Join(a.sessionDir, "history-1.md"),
		ArchiveMetaPath: filepath.Join(a.sessionDir, "history-1.md.status.json"),
		TranscriptIndex: 1, Status: compactionTransactionPrepared,
	}); err != nil {
		t.Fatalf("write prepared manifest: %v", err)
	}

	origSync := stagedCompactionSyncDir
	syncCalls := 0
	stagedCompactionSyncDir = func(dir string) error {
		syncCalls++
		if syncCalls == 2 {
			return errors.New("publication directory sync failed")
		}
		return origSync(dir)
	}
	defer func() { stagedCompactionSyncDir = origSync }()

	draft := &compactionDraft{
		NewMessages:           []message.Message{{Role: message.RoleUser, Content: "checkpoint content", IsCompactionSummary: true}},
		HeadSplit:             1,
		Index:                 1,
		AbsHistoryPath:        filepath.Join(a.sessionDir, "history-1.md"),
		AbsHistoryMetaPath:    filepath.Join(a.sessionDir, "history-1.md.status.json"),
		SummaryMode:           compactionSummaryModeModelDriven,
		PlanID:                12,
		Target:                compactionTarget{sessionEpoch: a.sessionEpoch},
		TransactionID:         txnID,
		TransactionSessionDir: a.sessionDir,
	}
	err := a.applyCompactionDraft(draft)
	if !errors.Is(err, errCompactionTranscriptUncertain) {
		t.Fatalf("apply error = %v, want errCompactionTranscriptUncertain", err)
	}
	// The in-memory history is still the old one; the gate and the missing
	// manager are what stop later work from writing against it.
	if got := a.ctxMgr.Snapshot()[0].Content; got != "first request" {
		t.Fatalf("context head = %q, want the old history after an unknown publication", got)
	}
	if a.recoveryManager() != nil {
		t.Fatal("an unresolved publication must not leave a recovery manager writable")
	}
	if err := a.transcriptPublicationUncertain(); err == nil {
		t.Fatal("an unresolved publication must set the session gate")
	}
	if a.persistAsyncThrough(nil, identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "late"}, nil) {
		t.Fatal("message persistence must fail closed while the transcript state is unknown")
	}
	if ok, _ := a.scheduleCompactionPlan(false, ""); ok {
		t.Fatal("a new compaction must be refused while an earlier staged proof is unresolved")
	}

	manifest := readStagedTestManifest(t, a.sessionDir, txnID)
	if manifest.Status != compactionTransactionPrepared {
		t.Fatalf("transaction status = %q, want the prepared evidence retained", manifest.Status)
	}
	if manifest.RewriteProtocol != compactionRewriteProtocolStagedAtomic {
		t.Fatalf("rewrite protocol = %q, want the staged marker retained", manifest.RewriteProtocol)
	}
	if manifest.TargetRecordCount != 2 || manifest.TargetFingerprint == "" ||
		manifest.OriginalTranscriptFingerprint == "" || !manifest.OriginalTranscriptPresent {
		t.Fatalf("prepared evidence is incomplete: %+v", manifest)
	}
	backup := stagedTestRead(t, compactionBackupPath(a.sessionDir, 1))
	if !bytes.Contains(backup, []byte("first request")) {
		t.Fatalf("backup transcript does not hold the original history: %q", backup)
	}
	mainBytes := stagedTestRead(t, filepath.Join(a.sessionDir, identity.MainSessionLogFilename))
	prefix, ok := compactionJSONLRecordPrefix(mainBytes, manifest.TargetRecordCount)
	if !ok || compactionBytesFingerprint(prefix) != manifest.TargetFingerprint {
		t.Fatal("main transcript does not hold the published target prefix")
	}

	// A restart settles the prepared transaction from the same evidence and
	// loads the complete new prefix.
	resumed := newTestMainAgentForRestore(t, t.TempDir(), a.sessionDir)
	loaded, err := resumed.loadSessionState(a.sessionDir)
	if err != nil {
		t.Fatalf("load session after the unknown publication: %v", err)
	}
	if len(loaded.Messages) == 0 || loaded.Messages[0].Content != "checkpoint content" {
		t.Fatalf("restored transcript head = %#v, want the published checkpoint", loaded.Messages)
	}
	if got := readStagedTestManifest(t, a.sessionDir, txnID).Status; got != compactionTransactionCommitted {
		t.Fatalf("recovered transaction status = %q, want committed", got)
	}
}

// TestMainLLMGateFailsClosedAfterUncertainDraftApply pins the gate contract: a
// ready draft whose staged publication cannot be proven must not let the gate
// construct or dispatch a request on the stale in-memory transcript, and it
// must settle the request-in-flight state so the next user action can settle
// the parked turn instead of building on the unresolved history.
func TestMainLLMGateFailsClosedAfterUncertainDraftApply(t *testing.T) {
	a := newReadyTestMainAgent(t)
	a.newTurn("")
	turnID := a.turn.ID
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	const txnID = "22-1"
	if err := writeCompactionTransactionManifest(a.sessionDir, compactionTransactionManifest{
		TransactionID: txnID, ProposalID: "call-22", TranscriptIndex: 1, Status: compactionTransactionPrepared,
	}); err != nil {
		t.Fatalf("write prepared manifest: %v", err)
	}
	origSync := stagedCompactionSyncDir
	syncCalls := 0
	stagedCompactionSyncDir = func(dir string) error {
		syncCalls++
		if syncCalls == 2 {
			return errors.New("publication directory sync failed")
		}
		return origSync(dir)
	}
	defer func() { stagedCompactionSyncDir = origSync }()
	a.compactionState.readyDraft = &compactionDraft{
		NewMessages:           []message.Message{{Role: message.RoleUser, Content: "checkpoint content", IsCompactionSummary: true}},
		HeadSplit:             1,
		Index:                 1,
		AbsHistoryPath:        filepath.Join(a.sessionDir, "history-1.md"),
		AbsHistoryMetaPath:    filepath.Join(a.sessionDir, "history-1.md.status.json"),
		SummaryMode:           compactionSummaryModeModelDriven,
		PlanID:                22,
		Target:                compactionTarget{sessionEpoch: a.sessionEpoch, turnID: turnID},
		TransactionID:         txnID,
		TransactionSessionDir: a.sessionDir,
	}

	a.beginMainLLMAfterPreparation(a.turn.Ctx, turnID, "")

	if err := a.transcriptPublicationUncertain(); err == nil {
		t.Fatal("the uncertain apply must set the transcript gate")
	}
	if a.mainLLMRequestInFlight.Load() {
		t.Fatal("the gate left the request-in-flight state set after an unresolved publication")
	}
	if a.mainRequestSeq != 0 {
		t.Fatalf("main request seq = %d, want no request constructed on the stale transcript", a.mainRequestSeq)
	}
	if !a.compactionContinuationStalled {
		t.Fatal("the gate must park the turn for the next user action")
	}
	if a.compactionState.readyDraft != nil {
		t.Fatal("the failed draft is still parked at the barrier")
	}

	// The next user action settles the parked turn instead of dispatching work
	// on the unresolved transcript.
	a.handleUserMessage(Event{Type: EventUserMessage, Payload: "continue"})
	finishDeliveryWrites(t, a)
	if a.mainLLMRequestInFlight.Load() {
		t.Fatal("follow-up input dispatched a request on the unresolved transcript")
	}
	if a.compactionContinuationStalled {
		t.Fatal("follow-up input did not settle the parked turn")
	}
	if a.turn != nil {
		t.Fatalf("parked turn was not settled: %+v", a.turn)
	}
}

// TestCompactionReadyUncertainApplyStallsActiveTurn pins the direct
// handleCompactionReady path: an uncertain publication that leaves an active
// turn with a saved continuation must still mark the turn stalled. Otherwise
// the transcript gate rejects every user action while settleStalledTurn refuses
// to end the turn, so the session stays parked. The action must settle the turn
// without constructing a request, and later input stays rejected until the
// session is restored or switched.
func TestCompactionReadyUncertainApplyStallsActiveTurn(t *testing.T) {
	a := newReadyTestMainAgent(t)
	a.newTurn("")
	turnID := a.turn.ID
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	const txnID = "24-1"
	if err := writeCompactionTransactionManifest(a.sessionDir, compactionTransactionManifest{
		TransactionID: txnID, ProposalID: "call-24", TranscriptIndex: 1, Status: compactionTransactionPrepared,
	}); err != nil {
		t.Fatalf("write prepared manifest: %v", err)
	}
	origSync := stagedCompactionSyncDir
	syncCalls := 0
	stagedCompactionSyncDir = func(dir string) error {
		syncCalls++
		if syncCalls == 2 {
			return errors.New("publication directory sync failed")
		}
		return origSync(dir)
	}
	defer func() { stagedCompactionSyncDir = origSync }()

	a.startCompactionState(24, compactionTarget{sessionEpoch: a.sessionEpoch, turnID: turnID},
		compactionTriggerManual, continuationPlan{kind: compactionResumeMainLLM, turnID: turnID, turnEpoch: a.turn.Epoch})
	a.handleCompactionReady(Event{Type: EventCompactionReady, Payload: &compactionDraft{
		NewMessages:           []message.Message{{Role: message.RoleUser, Content: "checkpoint content", IsCompactionSummary: true}},
		HeadSplit:             1,
		Index:                 1,
		AbsHistoryPath:        filepath.Join(a.sessionDir, "history-1.md"),
		AbsHistoryMetaPath:    filepath.Join(a.sessionDir, "history-1.md.status.json"),
		SummaryMode:           compactionSummaryModeModelDriven,
		PlanID:                24,
		Target:                compactionTarget{sessionEpoch: a.sessionEpoch, turnID: turnID},
		TransactionID:         txnID,
		TransactionSessionDir: a.sessionDir,
	}})

	if err := a.transcriptPublicationUncertain(); err == nil {
		t.Fatal("the uncertain apply must set the transcript gate")
	}
	if a.turn == nil {
		t.Fatal("the active turn must stay parked for the next user action")
	}
	if !a.compactionContinuationStalled {
		t.Fatal("an uncertain apply with a saved continuation must stall the active turn")
	}
	if a.mainLLMRequestInFlight.Load() || a.mainRequestSeq != 0 {
		t.Fatalf("an uncertain apply constructed a request: in_flight=%v seq=%d", a.mainLLMRequestInFlight.Load(), a.mainRequestSeq)
	}

	// The next user action settles the parked turn and is rejected without
	// constructing a request on the unresolved transcript.
	a.handleUserMessage(Event{Type: EventUserMessage, Payload: acceptedUserMessage{RequestID: "continue-request", Content: "continue"}})
	if result := drainInputResultEvent(t, a, "continue-request"); result.Status != InputRejected {
		t.Fatalf("input status = %q, want rejected: %+v", result.Status, result)
	}
	finishDeliveryWrites(t, a)
	if a.turn != nil {
		t.Fatalf("parked turn was not settled: %+v", a.turn)
	}
	if a.compactionContinuationStalled {
		t.Fatal("settling the turn left the stall marker set")
	}
	if a.mainLLMRequestInFlight.Load() || a.mainRequestSeq != 0 {
		t.Fatalf("follow-up input constructed a request on the unresolved transcript: seq=%d", a.mainRequestSeq)
	}

	// The gate stays set until the session is restored or switched.
	a.handleUserMessage(Event{Type: EventUserMessage, Payload: acceptedUserMessage{RequestID: "again-request", Content: "again"}})
	if result := drainInputResultEvent(t, a, "again-request"); result.Status != InputRejected {
		t.Fatalf("later input status = %q, want rejected: %+v", result.Status, result)
	}
	finishDeliveryWrites(t, a)
	if err := a.transcriptPublicationUncertain(); err == nil {
		t.Fatal("the transcript gate was cleared without a restore or session switch")
	}
	if a.turn != nil {
		t.Fatal("a later rejected input started a turn")
	}
}

// TestCompactionReadyUncertainApplyAfterOversizeSuspendSettlesTurn pins the
// oversize-suspend-before-ready ordering: the response goroutine sets the
// request-in-flight flag, suspends on the pending-compaction error, and the
// draft becomes ready afterwards. The direct uncertain branch must clear that
// flag; otherwise settleStalledTurn refuses the very turn the stall marker
// parked, so the next user action can never end it.
func TestCompactionReadyUncertainApplyAfterOversizeSuspendSettlesTurn(t *testing.T) {
	const planID = uint64(25)
	a := newSuspendBarrierTestAgent(t, planID, continuationPlan{})
	turnID := a.turn.ID
	turnEpoch := a.turn.Epoch
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	const txnID = "25-1"
	if err := writeCompactionTransactionManifest(a.sessionDir, compactionTransactionManifest{
		TransactionID: txnID, ProposalID: "call-25", TranscriptIndex: 1, Status: compactionTransactionPrepared,
	}); err != nil {
		t.Fatalf("write prepared manifest: %v", err)
	}
	origSync := stagedCompactionSyncDir
	syncCalls := 0
	stagedCompactionSyncDir = func(dir string) error {
		syncCalls++
		if syncCalls == 2 {
			return errors.New("publication directory sync failed")
		}
		return origSync(dir)
	}
	defer func() { stagedCompactionSyncDir = origSync }()

	// spawnMainLLMResponseGoroutine set this before the request suspended.
	a.mainLLMRequestInFlight.Store(true)
	a.handleCompactionOversizeSuspend(Event{
		Type:   EventCompactionOversizeSuspend,
		TurnID: turnID,
		Payload: &pendingMainLLMCall{
			continuation: compactionResumeMainLLM,
			turnID:       turnID,
			turnEpoch:    turnEpoch,
			sessionEpoch: a.sessionEpoch,
			planID:       planID,
		},
	})
	// The draft reaches ready only after the suspension stored the continuation.
	a.handleCompactionReady(Event{Type: EventCompactionReady, Payload: &compactionDraft{
		NewMessages:           []message.Message{{Role: message.RoleUser, Content: "checkpoint content", IsCompactionSummary: true}},
		HeadSplit:             1,
		Index:                 1,
		AbsHistoryPath:        filepath.Join(a.sessionDir, "history-1.md"),
		AbsHistoryMetaPath:    filepath.Join(a.sessionDir, "history-1.md.status.json"),
		SummaryMode:           compactionSummaryModeModelDriven,
		PlanID:                planID,
		Target:                compactionTarget{sessionEpoch: a.sessionEpoch, turnID: turnID},
		TransactionID:         txnID,
		TransactionSessionDir: a.sessionDir,
	}})

	if err := a.transcriptPublicationUncertain(); err == nil {
		t.Fatal("the uncertain apply must set the transcript gate")
	}
	if a.turn == nil || !a.compactionContinuationStalled {
		t.Fatalf("the active turn must stay parked for the next user action: turn_active=%v stalled=%v", a.turn != nil, a.compactionContinuationStalled)
	}
	if a.mainLLMRequestInFlight.Load() {
		t.Fatal("the suspended request left the in-flight flag set, so the parked turn can never settle")
	}

	// The next user action settles the parked turn and is rejected without
	// constructing a request on the unresolved transcript.
	a.handleUserMessage(Event{Type: EventUserMessage, Payload: acceptedUserMessage{RequestID: "oversize-continue", Content: "continue"}})
	if result := drainInputResultEvent(t, a, "oversize-continue"); result.Status != InputRejected {
		t.Fatalf("input status = %q, want rejected: %+v", result.Status, result)
	}
	finishDeliveryWrites(t, a)
	if a.turn != nil {
		t.Fatalf("parked turn was not settled: %+v", a.turn)
	}
	if a.compactionContinuationStalled {
		t.Fatal("settling the turn left the stall marker set")
	}
	if a.mainLLMRequestInFlight.Load() || a.mainRequestSeq != 0 {
		t.Fatalf("follow-up input dispatched a request on the unresolved transcript: seq=%d", a.mainRequestSeq)
	}

	// The gate stays set until the session is restored or switched.
	a.handleUserMessage(Event{Type: EventUserMessage, Payload: acceptedUserMessage{RequestID: "oversize-again", Content: "again"}})
	if result := drainInputResultEvent(t, a, "oversize-again"); result.Status != InputRejected {
		t.Fatalf("later input status = %q, want rejected: %+v", result.Status, result)
	}
	finishDeliveryWrites(t, a)
	if err := a.transcriptPublicationUncertain(); err == nil {
		t.Fatal("the transcript gate was cleared without a restore or session switch")
	}
	if a.turn != nil {
		t.Fatal("a later rejected input started a turn")
	}
}

// drainInputResultEvent returns the input receipt for requestID, skipping the
// unrelated reliable events the same action emitted. Delivery of
// InputResultEvent is blocking, so an absent receipt is a failure rather than a
// dropped event.
func drainInputResultEvent(t *testing.T, a *MainAgent, requestID string) InputResultEvent {
	t.Helper()
	for {
		select {
		case evt := <-a.Events():
			if result, ok := evt.(InputResultEvent); ok && result.RequestID == requestID {
				return result
			}
		default:
			t.Fatalf("no input result event for %s", requestID)
		}
	}
}

func TestStagedCompactionRecoveryAdmissionRequiresMarker(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("project sessions dir: %v", err)
	}
	old := []byte("{\"old\":1}\n")

	recoveryOnly := filepath.Join(sessionsDir, "20261210120000000")
	if err := os.MkdirAll(recoveryOnly, 0o700); err != nil {
		t.Fatal(err)
	}
	records := stagedTestRecords(t, recoveryOnly, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	stagedTestWrite(t, compactionBackupPath(recoveryOnly, 13), old)
	stagedTestWrite(t, compactionStagePath(recoveryOnly, 13), stagedTestJoin(records))
	writeStagedTestTransaction(t, recoveryOnly, compactionTransactionManifest{
		TransactionID:                 "13-13",
		TranscriptIndex:               13,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})

	path, err := a.resolveResumeSessionPath(filepath.Base(recoveryOnly))
	if err != nil {
		t.Fatalf("explicit resume must admit a recoverable staged session without main.jsonl: %v", err)
	}
	if path != recoveryOnly {
		t.Fatalf("resolved path = %s, want %s", path, recoveryOnly)
	}

	legacy := filepath.Join(sessionsDir, "20261210120000001")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.resolveResumeSessionPath(filepath.Base(legacy)); err == nil {
		t.Fatal("a legacy session without a transcript or paused checkpoint must still be rejected")
	}
}

func TestAcquireLatestResumeCandidateIncludesRecoveryOnlySession(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("project sessions dir: %v", err)
	}
	old := []byte("{\"old\":1}\n")

	live := filepath.Join(sessionsDir, "20261210110000000")
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	liveMain := filepath.Join(live, identity.MainSessionLogFilename)
	stagedTestWrite(t, liveMain, []byte("{\"live\":1}\n"))
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(liveMain, past, past); err != nil {
		t.Fatal(err)
	}

	recoveryOnly := filepath.Join(sessionsDir, "20261210120000000")
	if err := os.MkdirAll(recoveryOnly, 0o700); err != nil {
		t.Fatal(err)
	}
	records := stagedTestRecords(t, recoveryOnly, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	backupPath := compactionBackupPath(recoveryOnly, 14)
	stagePath := compactionStagePath(recoveryOnly, 14)
	stagedTestWrite(t, backupPath, old)
	stagedTestWrite(t, stagePath, stagedTestJoin(records))
	writeStagedTestTransaction(t, recoveryOnly, compactionTransactionManifest{
		TransactionID:                 "14-14",
		TranscriptIndex:               14,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})

	got, lock, err := a.acquireLatestResumeCandidate()
	if err != nil {
		t.Fatalf("acquire latest resume candidate: %v", err)
	}
	defer func() { _ = lock.Release() }()
	if got != recoveryOnly {
		t.Fatalf("latest candidate = %s, want the recovery-only session %s", got, recoveryOnly)
	}
	if restored := stagedTestRead(t, filepath.Join(recoveryOnly, identity.MainSessionLogFilename)); !bytes.Equal(restored, old) {
		t.Fatalf("recovered main transcript = %q, want the complete original", restored)
	}
}

// TestResumeAdmissionFailsClosedOnCorruptStagedMarker pins the propagation of
// corrupt staged evidence through every resume caller: the candidate listing,
// the explicit-id pre-lock probe, and latest-candidate acquisition must
// surface the error instead of reporting the session as missing or silently
// skipping it for an older one.
func TestResumeAdmissionFailsClosedOnCorruptStagedMarker(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("project sessions dir: %v", err)
	}
	const sessionID = "20261210130000000"
	sessionDir := filepath.Join(sessionsDir, sessionID)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compactionTransactionManifestPath(sessionDir, "19-19"), []byte(`{"rewrite_protocol": "staged-atomic-v1",`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := RecentResumeSessionCandidates(sessionsDir, ""); err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
		t.Fatalf("candidate listing over a corrupt staged manifest = %v, want a corrupt-evidence error", err)
	}
	if _, err := a.resolveResumeSessionPath(sessionID); err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
		t.Fatalf("resume path over a corrupt staged manifest = %v, want a corrupt-evidence error", err)
	}
	if _, _, err := a.acquireLatestResumeCandidate(); err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
		t.Fatalf("latest candidate over a corrupt staged manifest = %v, want a corrupt-evidence error", err)
	}
}

// TestResumeAdmissionProbesStagedEvidenceForOrdinaryCandidates pins the
// admission scope: a session with a non-empty transcript is still an ordinary
// recovery candidate, so corrupt staged evidence must fail the listing instead
// of hiding behind the transcript. The held lock makes the fallback observable:
// without the probe the acquisition skips the newer locked session and resumes
// the older one.
func TestResumeAdmissionProbesStagedEvidenceForOrdinaryCandidates(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("project sessions dir: %v", err)
	}

	older := filepath.Join(sessionsDir, "20261210100000000")
	if err := os.MkdirAll(older, 0o700); err != nil {
		t.Fatal(err)
	}
	stagedTestWrite(t, filepath.Join(older, identity.MainSessionLogFilename), []byte("{\"older\":1}\n"))

	newer := filepath.Join(sessionsDir, "20261210110000000")
	if err := os.MkdirAll(newer, 0o700); err != nil {
		t.Fatal(err)
	}
	stagedTestWrite(t, filepath.Join(newer, identity.MainSessionLogFilename), []byte("{\"newer\":1}\n"))
	// A held lock is what the unprobed listing would silently skip.
	lock := mustAcquireSessionLock(t, newer)
	defer func() { _ = lock.Release() }()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "corrupt", raw: `{"rewrite_protocol": "staged-atomic-v1",`},
		{name: "unknown-status", raw: `{"transaction_id":"20-20","rewrite_protocol":"staged-atomic-v1","status":"unknown"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(compactionTransactionManifestPath(newer, "20-20"), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := RecentResumeSessionCandidates(sessionsDir, ""); err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
				t.Fatalf("candidate listing over an ordinary session = %v, want the corrupt-evidence error", err)
			}
			if _, _, err := a.acquireLatestResumeCandidate(); err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
				t.Fatalf("latest candidate over an ordinary session = %v, want the corrupt-evidence error", err)
			}
		})
	}
}

func TestApplyCompactionDraftLegacyWithoutTransactionStillRewrites(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	draft := &compactionDraft{
		NewMessages:    []message.Message{{Role: message.RoleUser, Content: "legacy checkpoint", IsCompactionSummary: true}},
		HeadSplit:      1,
		Index:          1,
		AbsHistoryPath: filepath.Join(a.sessionDir, "history-1.md"),
		SummaryMode:    "truncate_only",
		ModelRef:       "fallback",
		ArchivedCount:  2,
	}
	if err := a.applyCompactionDraft(draft); err != nil {
		t.Fatalf("legacy apply: %v", err)
	}
	if got := a.ctxMgr.Snapshot()[0].Content; got != "legacy checkpoint" {
		t.Fatalf("context head = %q, want the legacy checkpoint", got)
	}
	msgs, err := recovery.NewRecoveryManager(a.sessionDir).LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("load legacy transcript: %v", err)
	}
	if len(msgs) == 0 || msgs[0].Content != "legacy checkpoint" {
		t.Fatalf("legacy transcript head = %#v, want the checkpoint", msgs)
	}
	if bytes.Contains(stagedTestRead(t, filepath.Join(a.sessionDir, identity.MainSessionLogFilename)), []byte("first request")) {
		t.Fatal("legacy rewrite left the replaced history in main.jsonl")
	}
}

func TestTranscriptUncertainStateKeepsFirstError(t *testing.T) {
	var state transcriptUncertainState
	first := errors.New("first")
	second := errors.New("second")
	if !state.mark(first) {
		t.Fatal("first mark must report the transition")
	}
	if state.mark(second) {
		t.Fatal("a second mark must not report a transition")
	}
	if got := state.get(); !errors.Is(got, first) {
		t.Fatalf("state = %v, want the first error", got)
	}
	state.clear()
	if got := state.get(); got != nil {
		t.Fatalf("state after clear = %v, want nil", got)
	}
}

// TestStagedCompactionRecoveryFailsClosedOnCorruptStagedManifest pins the
// undecodable-manifest rule: a file whose raw bytes name the staged protocol is
// recovery evidence and must not be skipped, while an undecodable legacy
// manifest keeps the existing tolerance.
func TestStagedCompactionRecoveryFailsClosedOnCorruptStagedManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(compactionTransactionManifestPath(dir, "15-15"), []byte(`{"rewrite_protocol": "staged-atomic-v1",`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverStagedCompactionTransactions(dir); err == nil {
		t.Fatal("a corrupt staged manifest must fail closed")
	}
	legacyDir := t.TempDir()
	if err := os.WriteFile(compactionTransactionManifestPath(legacyDir, "16-16"), []byte(`{"transaction_id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverStagedCompactionTransactions(legacyDir); err != nil {
		t.Fatalf("a corrupt legacy manifest must keep the existing tolerance: %v", err)
	}
}

// TestStagedCompactionRecoveryPartialPrefixNeverAccepted pins the core
// publication invariant: a main transcript that holds only part of the target
// prefix is never accepted as the new state.
func TestStagedCompactionRecoveryPartialPrefixNeverAccepted(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	records := stagedTestRecords(t, dir, []message.Message{
		{Role: message.RoleUser, Content: "checkpoint"},
		{Role: message.RoleAssistant, Content: "retained tail"},
	})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, records[0])
	stagedTestWrite(t, compactionBackupPath(dir, 17), old)
	writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "17-17",
		TranscriptIndex:               17,
		TargetFingerprint:             compactionBytesFingerprint(stagedTestJoin(records)),
		TargetRecordCount:             2,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	if err := recoverStagedCompactionTransactions(dir); err == nil {
		t.Fatal("a partial target prefix must fail closed")
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, records[0]) {
		t.Fatalf("partial transcript was overwritten: %q", got)
	}
	if got := stagedTestRead(t, compactionBackupPath(dir, 17)); !bytes.Equal(got, old) {
		t.Fatalf("backup was lost on a failed recovery: %q", got)
	}
}

func TestStagedCompactionPublisherPublishesFullCheckpointAndTail(t *testing.T) {
	dir := t.TempDir()
	source := make([]message.Message, 300)
	for i := range source {
		source[i] = message.Message{Role: message.RoleUser, Content: fmt.Sprintf("source-%03d", i)}
	}
	originalBytes := stagedTestJoin(stagedTestRecords(t, dir, source))
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, originalBytes)

	replacement := []message.Message{{Role: message.RoleUser, Content: "checkpoint", IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven}}
	for i := range 24 {
		replacement = append(replacement, message.Message{Role: message.RoleAssistant, Content: fmt.Sprintf("tail-%02d", i)})
	}
	records := stagedTestRecords(t, dir, replacement)
	if len(records) != 25 {
		t.Fatalf("replacement records = %d, want the 25-record checkpoint+tail", len(records))
	}
	published := stagedTestJoin(records)

	pub := newStagedCompactionPublisher(dir, 12)
	var writes, renames, dirSyncs int
	pub.writeFile = func(root, path string, data []byte) error {
		writes++
		if !bytes.Equal(data, published) {
			t.Errorf("staged transcript bytes = %d bytes, want the complete %d-byte checkpoint+tail", len(data), len(published))
		}
		return writeStagedCompactionTranscript(root, path, data)
	}
	pub.rename = func(oldPath, newPath string) error {
		renames++
		return os.Rename(oldPath, newPath)
	}
	pub.syncDir = func(dir string) error {
		dirSyncs++
		return privatefs.SyncDir(dir)
	}

	outcome, err := pub.publish(records, compactionBytesFingerprint(originalBytes), true)
	if err != nil || outcome != stagedCompactionPublished {
		t.Fatalf("publish = (%v, %v), want a published transcript", outcome, err)
	}
	// One staged write carries exactly one file Sync; publication adds the
	// backup rename and the publish rename, each fenced by one directory Sync.
	if writes != 1 || renames != 2 || dirSyncs != 2 {
		t.Fatalf("writes=%d renames=%d dirSyncs=%d, want 1 staged write with one file sync, 2 renames and 2 directory syncs", writes, renames, dirSyncs)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, published) {
		t.Fatalf("published main transcript is not the exact checkpoint+tail bytes")
	}
	if got := stagedTestRead(t, compactionBackupPath(dir, 12)); !bytes.Equal(got, originalBytes) {
		t.Fatalf("backup transcript is not the exact 300-record original")
	}
	if got, want := compactionRecordsFingerprint(records), compactionBytesFingerprint(published); got != want {
		t.Fatalf("target fingerprint = %s, want the published prefix %s", got, want)
	}
	prefix, ok := compactionJSONLRecordPrefix(published, len(records))
	if !ok || compactionBytesFingerprint(prefix) != compactionBytesFingerprint(published) {
		t.Fatal("the published transcript must hold exactly TargetRecordCount complete records")
	}

	loaded, err := recovery.NewRecoveryManager(dir).LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("load published transcript: %v", err)
	}
	if len(loaded) != len(replacement) {
		t.Fatalf("loaded records = %d, want %d", len(loaded), len(replacement))
	}
	if loaded[0].Content != "checkpoint" || !loaded[0].IsCompactionSummary || loaded[len(loaded)-1].Content != "tail-23" {
		t.Fatalf("loaded transcript head/tail = %q/%q, want the checkpoint and the last tail message", loaded[0].Content, loaded[len(loaded)-1].Content)
	}

	// A prepared manifest for the published transcript settles as committed
	// without rewriting the exact bytes on disk.
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "11-12",
		TranscriptIndex:               12,
		TargetFingerprint:             compactionRecordsFingerprint(records),
		TargetRecordCount:             len(records),
		OriginalTranscriptFingerprint: compactionBytesFingerprint(originalBytes),
		OriginalTranscriptPresent:     true,
	})
	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("recover published full transcript: %v", err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, published) {
		t.Fatal("recovery rewrote the published checkpoint+tail")
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionCommitted {
		t.Fatalf("transaction status = %q, want committed", got)
	}
}

func TestStagedCompactionRecoveryAbortsPreparedMarkerBeforeFiles(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	newRecord := []byte("{\"new\":1}\n")
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, old)
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "7-13",
		TranscriptIndex:               13,
		TargetFingerprint:             compactionBytesFingerprint(newRecord),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})

	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("recover a transaction that never touched the files: %v", err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("main transcript = %q, want the untouched original", got)
	}
	stagedTestStatMissing(t, compactionStagePath(dir, 13), "staging file")
	stagedTestStatMissing(t, compactionBackupPath(dir, 13), "backup transcript")
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionAborted {
		t.Fatalf("transaction status = %q, want aborted", got)
	}
}

func TestApplyCompactionDraftManifestUpdateFailureLeavesTranscript(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.requestBatches.reserve(a.sessionEpoch, 0)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: "first reply"})
	if err := a.recoveryManager().PersistMessage(identity.MainAgentID, a.ctxMgr.Snapshot()[0]); err != nil {
		t.Fatalf("PersistMessage before compaction: %v", err)
	}
	mainPath := filepath.Join(a.sessionDir, identity.MainSessionLogFilename)
	before := stagedTestRead(t, mainPath)

	// No manifest exists for the draft: recording the rewrite evidence fails
	// before the staged publish can touch main.jsonl.
	draft := &compactionDraft{
		NewMessages:           []message.Message{{Role: message.RoleUser, Content: "checkpoint content", IsCompactionSummary: true}},
		HeadSplit:             1,
		Index:                 1,
		AbsHistoryPath:        filepath.Join(a.sessionDir, "history-1.md"),
		AbsHistoryMetaPath:    filepath.Join(a.sessionDir, "history-1.md.status.json"),
		SummaryMode:           compactionSummaryModeModelDriven,
		Target:                compactionTarget{sessionEpoch: a.sessionEpoch},
		TransactionID:         "14-1",
		TransactionSessionDir: a.sessionDir,
	}
	err := a.applyCompactionDraft(draft)
	if err == nil || !strings.Contains(err.Error(), "record compaction transcript evidence") {
		t.Fatalf("apply error = %v, want the manifest update failure", err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, before) {
		t.Fatalf("main transcript changed to %q after a manifest update failure", got)
	}
	stagedTestStatMissing(t, compactionStagePath(a.sessionDir, 1), "staging file")
	stagedTestStatMissing(t, compactionBackupPath(a.sessionDir, 1), "backup transcript")
	if gateErr := a.transcriptPublicationUncertain(); gateErr != nil {
		t.Fatalf("an ordinary manifest failure must not set the transcript-uncertain gate: %v", gateErr)
	}
}

func TestSettlePreparedStagedCompactionTransactionsRequiresDurableCommit(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	records := stagedTestRecords(t, dir, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, records[0])
	stagedTestWrite(t, compactionBackupPath(dir, 7), old)
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "6-7",
		TranscriptIndex:               7,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("make session dir read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// Admission may trust the verified published target, but a rewrite that
	// would overwrite it must not run before the committed marker is durable.
	if err := settlePreparedStagedCompactionTransactions(dir, 8); err == nil {
		t.Fatal("a committed status that cannot be persisted must refuse the overwrite")
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, records[0]) {
		t.Fatalf("published transcript changed to %q after the refused overwrite", got)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionPrepared {
		t.Fatalf("transaction status = %q, want the prepared evidence retained", got)
	}

	// The same failed status write still admits the session at startup.
	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("admission must tolerate a failed committed status write: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restore session dir permissions: %v", err)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionPrepared {
		t.Fatalf("transaction status = %q, want the prepared marker kept for a retry", got)
	}
	// Once the status write can land, the settled proof no longer blocks a rewrite.
	if err := settlePreparedStagedCompactionTransactions(dir, 8); err != nil {
		t.Fatalf("settle the published transaction after the status write recovered: %v", err)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionCommitted {
		t.Fatalf("transaction status = %q, want committed", got)
	}
}

func TestStagedCompactionRecoveryRejectsUnknownStagedStatus(t *testing.T) {
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, old)
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "7-8",
		TranscriptIndex:               8,
		TargetFingerprint:             compactionBytesFingerprint([]byte("{\"new\":1}\n")),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	manifest.Status = compactionTransactionStatus("half-committed")
	if err := writeCompactionTransactionManifest(dir, manifest); err != nil {
		t.Fatalf("write unknown status: %v", err)
	}

	// The read-only admission probe must not present an unknown status as a
	// recoverable marker, and recovery must fail closed without touching the
	// evidence.
	if pending, err := StagedCompactionRecoveryPending(dir); pending || err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Fatalf("admission probe = (%v, %v), want an unknown-status refusal", pending, err)
	}
	if err := recoverStagedCompactionTransactions(dir); err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Fatalf("recovery error = %v, want an unknown-status refusal", err)
	}
	if got := stagedTestRead(t, mainPath); !bytes.Equal(got, old) {
		t.Fatalf("main transcript changed to %q on an unknown status", got)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionStatus("half-committed") {
		t.Fatalf("transaction status = %q, want the unknown evidence retained", got)
	}
	// The stale sweep must not age out unresolved evidence either.
	cleanupStalePendingCompactions(dir, 0)
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionStatus("half-committed") {
		t.Fatalf("transaction status = %q after the stale sweep, want the unknown evidence retained", got)
	}

	// The real admission path refuses the session instead of loading it.
	a := newTestMainAgentForRestore(t, t.TempDir(), dir)
	if _, err := a.loadSessionState(dir); err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Fatalf("load session error = %v, want the unknown-status refusal", err)
	}
}

func TestModelDrivenReconcileAcceptsVerifiedPreparedStagedProof(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	dir := t.TempDir()
	old := []byte("{\"old\":1}\n")
	head := message.Message{Role: message.RoleUser, Content: "checkpoint", IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven, RequestBatch: 7}
	records := stagedTestRecords(t, dir, []message.Message{head})
	mainPath := filepath.Join(dir, identity.MainSessionLogFilename)
	stagedTestWrite(t, mainPath, append(append([]byte(nil), records[0]...), []byte("{\"later\":1}\n")...))
	stagedTestWrite(t, compactionBackupPath(dir, 2), old)
	manifest := writeStagedTestTransaction(t, dir, compactionTransactionManifest{
		TransactionID:                 "15-2",
		ProposalID:                    "call-9",
		TranscriptIndex:               2,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	messages := []message.Message{head, {Role: message.RoleUser, Content: "tail"}}

	// The crash shape: the published target is durable but the committed status
	// write failed, so admission leaves the prepared marker in place.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("make session dir read-only: %v", err)
	}
	if err := recoverStagedCompactionTransactions(dir); err != nil {
		t.Fatalf("admission after a failed committed status write: %v", err)
	}
	if got := readStagedTestManifest(t, dir, manifest.TransactionID).Status; got != compactionTransactionPrepared {
		t.Fatalf("transaction status = %q, want the prepared marker retained", got)
	}

	// The verified prepared proof must still reconcile the proposal and the
	// RequestBatch anchor; the later append stays outside the proof.
	batch, ok := modelDrivenCommittedApplyBatch(dir, messages, "call-9")
	if !ok || batch != 7 {
		t.Fatalf("prepared staged proof = batch %d ok %v, want 7 true", batch, ok)
	}
	loaded := &loadedSessionState{
		Messages:            messages,
		ModelDrivenProposal: &recovery.ModelDrivenProposalSnapshot{RequestID: "call-9", Status: modelDrivenProposalPreparing, ArgsJSON: "{}"},
	}
	reconcileLoadedModelDrivenCrashWindow(loaded, dir)
	if loaded.ModelDrivenProposal.Status != modelDrivenProposalApplied {
		t.Fatalf("proposal status = %q, want applied", loaded.ModelDrivenProposal.Status)
	}
	if loaded.ModelDrivenProposal.ArgsJSON != "" {
		t.Fatalf("proposal audit args = %q, want cleared on the applied transition", loaded.ModelDrivenProposal.ArgsJSON)
	}
	if loaded.LastModelDrivenApplyBatch != 7 {
		t.Fatalf("apply batch anchor = %d, want 7", loaded.LastModelDrivenApplyBatch)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restore session dir permissions: %v", err)
	}

	// A prepared proof whose backup does not verify must not be accepted.
	tampered := t.TempDir()
	tamperedRecords := stagedTestRecords(t, tampered, []message.Message{head})
	stagedTestWrite(t, filepath.Join(tampered, identity.MainSessionLogFilename), tamperedRecords[0])
	stagedTestWrite(t, compactionBackupPath(tampered, 3), []byte("tampered"))
	writeStagedTestTransaction(t, tampered, compactionTransactionManifest{
		TransactionID:                 "15-3",
		ProposalID:                    "call-9",
		TranscriptIndex:               3,
		TargetFingerprint:             compactionBytesFingerprint(tamperedRecords[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	if batch, ok := modelDrivenCommittedApplyBatch(tampered, messages, "call-9"); ok {
		t.Fatalf("tampered backup proof = batch %d, want ok=false", batch)
	}
	unproven := &loadedSessionState{
		Messages:            messages,
		ModelDrivenProposal: &recovery.ModelDrivenProposalSnapshot{RequestID: "call-9", Status: modelDrivenProposalPreparing},
	}
	reconcileLoadedModelDrivenCrashWindow(unproven, tampered)
	if unproven.ModelDrivenProposal.Status != modelDrivenProposalPreparing || unproven.LastModelDrivenApplyBatch != 0 {
		t.Fatalf("unverified prepared proof was reported as applied: status=%q batch=%d", unproven.ModelDrivenProposal.Status, unproven.LastModelDrivenApplyBatch)
	}

	// A staging file that survived the "publication" also invalidates the proof.
	leftover := t.TempDir()
	leftoverRecords := stagedTestRecords(t, leftover, []message.Message{head})
	stagedTestWrite(t, filepath.Join(leftover, identity.MainSessionLogFilename), leftoverRecords[0])
	stagedTestWrite(t, compactionBackupPath(leftover, 4), old)
	stagedTestWrite(t, compactionStagePath(leftover, 4), leftoverRecords[0])
	writeStagedTestTransaction(t, leftover, compactionTransactionManifest{
		TransactionID:                 "15-4",
		ProposalID:                    "call-9",
		TranscriptIndex:               4,
		TargetFingerprint:             compactionBytesFingerprint(leftoverRecords[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(old),
		OriginalTranscriptPresent:     true,
	})
	if batch, ok := modelDrivenCommittedApplyBatch(leftover, messages, "call-9"); ok {
		t.Fatalf("leftover staging proof = batch %d, want ok=false", batch)
	}

	// A prepared legacy manifest keeps its old semantics: it never proves an apply.
	legacy := t.TempDir()
	stagedTestWrite(t, filepath.Join(legacy, identity.MainSessionLogFilename), []byte("{\"old\":1}\n"))
	if err := writeCompactionTransactionManifest(legacy, compactionTransactionManifest{
		TransactionID:     "16-1",
		ProposalID:        "call-9",
		TranscriptIndex:   1,
		Status:            compactionTransactionPrepared,
		TargetFingerprint: compactionTranscriptFingerprint(messages),
	}); err != nil {
		t.Fatalf("write legacy prepared manifest: %v", err)
	}
	if batch, ok := modelDrivenCommittedApplyBatch(legacy, messages, "call-9"); ok {
		t.Fatalf("prepared legacy manifest = batch %d, want ok=false", batch)
	}
}

func TestModelDrivenReconcileRejectsUnknownRewriteProtocol(t *testing.T) {
	head := message.Message{Role: message.RoleUser, Content: "checkpoint", IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven, RequestBatch: 7}
	messages := []message.Message{head, {Role: message.RoleUser, Content: "tail"}}

	dir := t.TempDir()
	if err := writeCompactionTransactionManifest(dir, compactionTransactionManifest{
		TransactionID:     "17-1",
		ProposalID:        "call-9",
		RewriteProtocol:   "future-protocol-v2",
		TranscriptIndex:   1,
		Status:            compactionTransactionCommitted,
		TargetFingerprint: compactionTranscriptFingerprint(messages),
	}); err != nil {
		t.Fatalf("write unknown protocol manifest: %v", err)
	}
	// A committed manifest with an unknown non-empty protocol matches the
	// whole-transcript fingerprint, but only the empty legacy marker may take
	// that branch.
	if batch, ok := modelDrivenCommittedApplyBatch(dir, messages, "call-9"); ok {
		t.Fatalf("unknown protocol proof = batch %d, want ok=false", batch)
	}
	loaded := &loadedSessionState{
		Messages:            messages,
		ModelDrivenProposal: &recovery.ModelDrivenProposalSnapshot{RequestID: "call-9", Status: modelDrivenProposalPreparing},
	}
	reconcileLoadedModelDrivenCrashWindow(loaded, dir)
	if loaded.ModelDrivenProposal.Status != modelDrivenProposalPreparing || loaded.LastModelDrivenApplyBatch != 0 {
		t.Fatalf("unknown protocol was reported as applied: status=%q batch=%d", loaded.ModelDrivenProposal.Status, loaded.LastModelDrivenApplyBatch)
	}
	if got := readStagedTestManifest(t, dir, "17-1"); got.RewriteProtocol != "future-protocol-v2" {
		t.Fatalf("rewrite protocol = %q, want the unknown evidence retained", got.RewriteProtocol)
	}

	// Legacy keeps its semantics: no protocol marker still proves the apply
	// through the whole-transcript fingerprint.
	legacyDir := t.TempDir()
	if err := writeCompactionTransactionManifest(legacyDir, compactionTransactionManifest{
		TransactionID:     "18-1",
		ProposalID:        "call-9",
		TranscriptIndex:   1,
		Status:            compactionTransactionCommitted,
		TargetFingerprint: compactionTranscriptFingerprint(messages),
	}); err != nil {
		t.Fatalf("write legacy manifest: %v", err)
	}
	if batch, ok := modelDrivenCommittedApplyBatch(legacyDir, messages, "call-9"); !ok || batch != 7 {
		t.Fatalf("legacy proof = batch %d ok %v, want 7 true", batch, ok)
	}
}
