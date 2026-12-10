package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
)

// stagedCompactionSession is the on-disk evidence of a staged compaction
// rewrite that crashed after the original transcript was renamed to its backup
// and before the staging file was published.
type stagedCompactionSession struct {
	sessionDir string
	original   []byte
}

// writeStagedCompactionSession writes that crash state: main.jsonl is absent,
// main.pre-compress-7.jsonl holds the complete original transcript, and the
// prepared transaction manifest names the target the staging file would
// publish. Admission must settle the manifest by restoring the backup and then
// accept the session.
func writeStagedCompactionSession(t *testing.T, sessionDir string) stagedCompactionSession {
	t.Helper()
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"role":"user","content":"original request"}` + "\n")
	published := []byte(`{"role":"user","content":"checkpoint"}` + "\n")
	writeFile := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sessionDir, name), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	const index = 7
	writeFile("main.pre-compress-7.jsonl", original)
	writeFile("main.compaction-stage-7.jsonl", published)
	manifest := map[string]any{
		"version":                         1,
		"transaction_id":                  "3-7",
		"transcript_index":                index,
		"status":                          "prepared",
		"rewrite_protocol":                "staged-atomic-v1",
		"target_fingerprint":              fmt.Sprintf("%x", sha256.Sum256(published)),
		"target_record_count":             1,
		"original_transcript_fingerprint": fmt.Sprintf("%x", sha256.Sum256(original)),
		"original_transcript_present":     true,
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeFile("compaction-txn-3-7.json", encoded)
	return stagedCompactionSession{sessionDir: sessionDir, original: original}
}

func TestPlanSessionStartupResumeRecoversStagedCompaction(t *testing.T) {
	sessionsDir := t.TempDir()
	fixture := writeStagedCompactionSession(t, filepath.Join(sessionsDir, "20260427153042123"))

	plan, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ResumeID: "20260427153042123"})
	if err != nil {
		t.Fatalf("resume recovery-only session: %v", err)
	}
	if plan.SessionDir != fixture.sessionDir || !plan.RestoreOnStartup {
		_ = plan.SessionLock.Release()
		t.Fatalf("plan = %#v, want the recovered session restored", plan)
	}
	// The recovery must have settled the transaction before returning.
	got, err := os.ReadFile(filepath.Join(fixture.sessionDir, identity.MainSessionLogFilename))
	if err != nil || !bytes.Equal(got, fixture.original) {
		_ = plan.SessionLock.Release()
		t.Fatalf("recovered transcript = %q err=%v, want the original", got, err)
	}
	if err := plan.SessionLock.Release(); err != nil {
		t.Fatalf("release session lock: %v", err)
	}
}

func TestPlanSessionStartupContinueAdmitsRecoveryOnlySession(t *testing.T) {
	sessionsDir := t.TempDir()
	live := writeStartupSessionDir(t, sessionsDir, "20260427153042123")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(live, "main.jsonl"), past, past); err != nil {
		t.Fatal(err)
	}
	fixture := writeStagedCompactionSession(t, filepath.Join(sessionsDir, "20260427153042124"))

	plan, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ContinueLatest: true})
	if err != nil {
		t.Fatalf("continue onto recovery-only session: %v", err)
	}
	if plan.SessionDir != fixture.sessionDir {
		_ = plan.SessionLock.Release()
		t.Fatalf("continued session = %s, want the newer recovery-only session", plan.SessionDir)
	}
	got, err := os.ReadFile(filepath.Join(fixture.sessionDir, identity.MainSessionLogFilename))
	if err != nil || !bytes.Equal(got, fixture.original) {
		_ = plan.SessionLock.Release()
		t.Fatalf("recovered transcript = %q err=%v, want the original", got, err)
	}
	if err := plan.SessionLock.Release(); err != nil {
		t.Fatalf("release session lock: %v", err)
	}
}

func TestPlanSessionStartupContinueFailsClosedOnUnprovableStagedCompaction(t *testing.T) {
	sessionsDir := t.TempDir()
	fixture := writeStagedCompactionSession(t, filepath.Join(sessionsDir, "20260427153042124"))
	// With the backup gone and no published target, neither the old nor the new
	// transcript can be proven: the startup must fail instead of silently
	// opening an older session.
	if err := os.Remove(filepath.Join(fixture.sessionDir, "main.pre-compress-7.jsonl")); err != nil {
		t.Fatal(err)
	}

	plan, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ContinueLatest: true})
	if plan.SessionLock != nil {
		_ = plan.SessionLock.Release()
	}
	if err == nil || !strings.Contains(err.Error(), "recover staged compaction transaction") {
		t.Fatalf("continue over an unprovable transaction = %v, want a recovery error", err)
	}
}

// writeCorruptStagedManifest writes a manifest whose raw bytes name the staged
// protocol but that cannot be decoded. Admission must surface the corruption
// instead of reporting the session as missing or silently continuing with an
// older one.
func writeCorruptStagedManifest(t *testing.T, sessionDir string) {
	t.Helper()
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "compaction-txn-9-9.json"), []byte(`{"rewrite_protocol":"staged-atomic-v1",`), 0o600); err != nil {
		t.Fatalf("write corrupt manifest: %v", err)
	}
}

func TestPlanSessionStartupResumeFailsClosedOnCorruptStagedManifest(t *testing.T) {
	sessionsDir := t.TempDir()
	writeCorruptStagedManifest(t, filepath.Join(sessionsDir, "20260427153042125"))

	plan, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ResumeID: "20260427153042125"})
	if plan.SessionLock != nil {
		_ = plan.SessionLock.Release()
	}
	if err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
		t.Fatalf("resume over a corrupt staged manifest = %v, want a corrupt-evidence error", err)
	}
	if strings.Contains(err.Error(), "not found") {
		t.Fatalf("resume over a corrupt staged manifest reported the session as missing: %v", err)
	}
}

func TestPlanSessionStartupContinueFailsClosedOnCorruptStagedManifest(t *testing.T) {
	sessionsDir := t.TempDir()
	writeCorruptStagedManifest(t, filepath.Join(sessionsDir, "20260427153042126"))

	plan, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ContinueLatest: true})
	if plan.SessionLock != nil {
		_ = plan.SessionLock.Release()
	}
	if err == nil || !strings.Contains(err.Error(), "staged compaction transaction") {
		t.Fatalf("continue over a corrupt staged manifest = %v, want a corrupt-evidence error", err)
	}
}

func TestPlanSessionStartupResumeFailsClosedOnUnknownStagedStatus(t *testing.T) {
	sessionsDir := t.TempDir()
	sessionDir := filepath.Join(sessionsDir, "20260427153042127")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"version":1,"transaction_id":"9-9","transcript_index":9,"status":"half-committed","rewrite_protocol":"staged-atomic-v1","target_fingerprint":"target","target_record_count":1}`
	if err := os.WriteFile(filepath.Join(sessionDir, "compaction-txn-9-9.json"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write unknown-status manifest: %v", err)
	}

	plan, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ResumeID: "20260427153042127"})
	if plan.SessionLock != nil {
		_ = plan.SessionLock.Release()
	}
	if err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Fatalf("resume over an unknown staged status = %v, want an unknown-status refusal", err)
	}
}
