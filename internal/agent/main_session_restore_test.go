package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

// The detail pass exists to fill in the preview a session list needs. It must
// not let that preview stand in for the original request: on a compacted history
// the scan skips the checkpoint and names the first prompt *after* it, and an
// original request is sticky — session lists prefer it and every later
// checkpoint copies it forward as its "Original request:" anchor.
func TestFillSessionSummaryDetailsKeepsScannedPreviewOutOfOriginal(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("projectSessionsDir: %v", err)
	}
	if !strings.HasPrefix(sessionsDir, projectRoot) {
		t.Fatalf("projectSessionsDir = %q, want a directory under the test project root", sessionsDir)
	}

	const sessionID = "compacted-legacy"
	rm := recovery.NewRecoveryManager(filepath.Join(sessionsDir, sessionID))
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "[Context Summary]\n## Goal\n- carry on", IsCompactionSummary: true},
		{Role: message.RoleAssistant, Content: "ack"},
		{Role: message.RoleUser, Content: "mid-session prompt"},
	} {
		if err := rm.PersistMessage("main", msg); err != nil {
			t.Fatalf("PersistMessage: %v", err)
		}
	}
	rm.Close()

	list := a.FillSessionSummaryDetails([]SessionSummary{{
		ID:           sessionID,
		MessageCount: UnknownSessionMessageCount,
	}})
	if len(list) != 1 {
		t.Fatalf("len(list) = %d, want 1", len(list))
	}
	if list[0].FirstUserMessage != "mid-session prompt" {
		t.Fatalf("FirstUserMessage = %q, want the scanned preview", list[0].FirstUserMessage)
	}
	if list[0].OriginalFirstUserMessage != "" {
		t.Fatalf("OriginalFirstUserMessage = %q, want empty: a scanned preview is not the original request", list[0].OriginalFirstUserMessage)
	}
}

// TestListSessionSummariesCarriesWorktreeName pins the picker's worktree column
// to its data source. The session scan already reads session-meta.json for the
// title and fork provenance, so it carries the recorded checkout along instead
// of making the detail loader open the same file again. Sessions are shared by
// every checkout of one repository, so without this the picker cannot tell a
// session created in a worktree from one in the main checkout.
func TestListSessionSummariesCarriesWorktreeName(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("projectSessionsDir: %v", err)
	}

	const sessionID = "worktree-picker"
	sessionPath := filepath.Join(sessionsDir, sessionID)
	rm := recovery.NewRecoveryManager(sessionPath)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "hello"}); err != nil {
		t.Fatalf("PersistMessage: %v", err)
	}
	rm.Close()
	if err := recovery.SaveSessionMeta(sessionPath, recovery.SessionMeta{WorktreeName: "feat-picker"}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	list, err := a.ListSessionSummaries()
	if err != nil {
		t.Fatalf("ListSessionSummaries: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("len(list) = %d, want 1", len(list))
	}
	if list[0].WorktreeName != "feat-picker" {
		t.Fatalf("WorktreeName = %q, want the recorded worktree", list[0].WorktreeName)
	}
	if filled := a.FillSessionSummaryDetails(list); filled[0].WorktreeName != "feat-picker" {
		t.Fatalf("WorktreeName after detail fill = %q, want the scanned value", filled[0].WorktreeName)
	}
}

func TestListSessionSummariesIncludesRecoveryOnlyStagedSession(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("projectSessionsDir: %v", err)
	}

	ordinaryPath := filepath.Join(sessionsDir, "ordinary-session")
	ordinary := recovery.NewRecoveryManager(ordinaryPath)
	if err := ordinary.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "ordinary"}); err != nil {
		t.Fatalf("PersistMessage: %v", err)
	}
	if err := ordinary.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(ordinaryPath, "main.jsonl"), old, old); err != nil {
		t.Fatalf("Chtimes ordinary transcript: %v", err)
	}

	const recoveryOnlyID = "recovery-only-session"
	recoveryOnlyPath := filepath.Join(sessionsDir, recoveryOnlyID)
	if err := os.MkdirAll(recoveryOnlyPath, 0o700); err != nil {
		t.Fatalf("MkdirAll recovery-only session: %v", err)
	}
	oldTranscript := []byte("{\"role\":\"user\",\"content\":\"original\"}\n")
	records := stagedTestRecords(t, recoveryOnlyPath, []message.Message{
		{Role: message.RoleUser, Content: "checkpoint", IsCompactionSummary: true},
	})
	stagedTestWrite(t, compactionBackupPath(recoveryOnlyPath, 7), oldTranscript)
	stagedTestWrite(t, compactionStagePath(recoveryOnlyPath, 7), stagedTestJoin(records))
	writeStagedTestTransaction(t, recoveryOnlyPath, compactionTransactionManifest{
		TransactionID:                 "7-7",
		TranscriptIndex:               7,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(oldTranscript),
		OriginalTranscriptPresent:     true,
	})
	if err := recovery.SaveSessionMeta(recoveryOnlyPath, recovery.SessionMeta{Title: "Recover this session"}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	summaries, err := a.ListSessionSummaries()
	if err != nil {
		t.Fatalf("ListSessionSummaries: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("len(summaries) = %d, want ordinary and recovery-only sessions: %+v", len(summaries), summaries)
	}
	if summaries[0].ID != recoveryOnlyID {
		t.Fatalf("first summary ID = %q, want most-recent recovery-only session %q", summaries[0].ID, recoveryOnlyID)
	}
	if summaries[0].Title != "Recover this session" {
		t.Fatalf("recovery-only title = %q, want session metadata title", summaries[0].Title)
	}
	if summaries[0].MessageCount != UnknownSessionMessageCount {
		t.Fatalf("recovery-only message count = %d, want unknown until details are loaded", summaries[0].MessageCount)
	}
}

func TestListSessionSummariesOmitsLockedRecoveryOnlyStagedSession(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("projectSessionsDir: %v", err)
	}
	sessionPath := filepath.Join(sessionsDir, "locked-recovery-only")
	if err := os.MkdirAll(sessionPath, 0o700); err != nil {
		t.Fatalf("MkdirAll session: %v", err)
	}
	oldTranscript := []byte("{\"role\":\"user\",\"content\":\"original\"}\n")
	records := stagedTestRecords(t, sessionPath, []message.Message{{Role: message.RoleUser, Content: "checkpoint"}})
	stagedTestWrite(t, compactionBackupPath(sessionPath, 8), oldTranscript)
	stagedTestWrite(t, compactionStagePath(sessionPath, 8), stagedTestJoin(records))
	writeStagedTestTransaction(t, sessionPath, compactionTransactionManifest{
		TransactionID:                 "8-8",
		TranscriptIndex:               8,
		TargetFingerprint:             compactionBytesFingerprint(records[0]),
		TargetRecordCount:             1,
		OriginalTranscriptFingerprint: compactionBytesFingerprint(oldTranscript),
		OriginalTranscriptPresent:     true,
	})
	lock, err := recovery.AcquireExistingSessionLock(sessionPath)
	if err != nil {
		t.Fatalf("AcquireExistingSessionLock: %v", err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Errorf("Release session lock: %v", err)
		}
	}()

	summaries, err := a.ListSessionSummaries()
	if err != nil {
		t.Fatalf("ListSessionSummaries: %v", err)
	}
	if len(summaries) != 0 {
		t.Fatalf("locked recovery-only session must stay out of picker: %+v", summaries)
	}
}

func TestRestoredSubAgentBuilderTaskDescPrefersUserAuthoredMessage(t *testing.T) {
	b := newRestoredSubAgentBuilder("sub-1")
	b.attachTranscript([]message.Message{
		{Role: message.RoleUser, Content: "compaction checkpoint body", IsCompactionSummary: true},
		{Role: message.RoleUser, Content: "  Refactor the parser  "},
		{Role: message.RoleUser, Content: "job finished", Kind: message.KindBackgroundResult},
	})
	if b.state.TaskDesc != "Refactor the parser" {
		t.Fatalf("TaskDesc = %q, want the trimmed user-authored task", b.state.TaskDesc)
	}
}

func TestRestoredSubAgentBuilderTaskDescEmptyWithoutUserAuthoredMessage(t *testing.T) {
	b := newRestoredSubAgentBuilder("sub-1")
	b.attachTranscript([]message.Message{
		{Role: message.RoleUser, Content: "compaction checkpoint body", IsCompactionSummary: true},
		{Role: message.RoleUser, Content: "job finished", Kind: message.KindBackgroundResult},
	})
	if b.state.TaskDesc != "" {
		t.Fatalf("TaskDesc = %q, want empty when only synthetic messages exist", b.state.TaskDesc)
	}
}
