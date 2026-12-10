package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// /resume lists sessions before emitting the picker event, so the TUI must treat
// the payload as complete: a nil list means "no sessions", not "still loading".
func TestResumeSlashCommandEmitsPrefetchedSessionSelect(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())

	if !a.tryHandleSlashCommand("/resume") {
		t.Fatal("/resume was not handled")
	}

	for {
		select {
		case evt := <-a.outputCh:
			selectEvent, ok := evt.(SessionSelectEvent)
			if !ok {
				continue
			}
			if !selectEvent.Prefetched {
				t.Fatal("SessionSelectEvent.Prefetched = false, want true")
			}
			return
		default:
			t.Fatal("no SessionSelectEvent emitted for /resume")
		}
	}
}

func TestResumeSlashCommandSurfacesStagedMarkerError(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		t.Fatalf("projectSessionsDir: %v", err)
	}
	sessionPath := filepath.Join(sessionsDir, "broken-staged-session")
	if err := os.MkdirAll(sessionPath, 0o700); err != nil {
		t.Fatalf("MkdirAll session: %v", err)
	}
	if err := os.WriteFile(compactionTransactionManifestPath(sessionPath, "1-1"), []byte(`{"rewrite_protocol":"staged-atomic-v1"`), 0o600); err != nil {
		t.Fatalf("write corrupt transaction manifest: %v", err)
	}

	if !a.tryHandleSlashCommand("/resume") {
		t.Fatal("/resume was not handled")
	}
	for {
		select {
		case evt := <-a.outputCh:
			switch event := evt.(type) {
			case ErrorEvent:
				if event.Err == nil {
					t.Fatal("resume listing error event has no error")
				}
				return
			case SessionSelectEvent:
				t.Fatal("resume emitted a session picker despite a corrupt staged marker")
			}
		default:
			t.Fatal("no error event emitted for corrupt staged marker")
		}
	}
}
