package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func newMainPersistNotifyTestAgent(t *testing.T, epoch uint64, sessionDir string) (*MainAgent, *recovery.RecoveryManager) {
	t.Helper()
	manager := recovery.NewRecoveryManager(sessionDir)
	t.Cleanup(func() { _ = manager.Close() })
	a := &MainAgent{
		persist:    newPersistencePump(8),
		stoppingCh: make(chan struct{}),
		outputCh:   make(chan AgentEvent, 16),
	}
	a.sessionEpoch = epoch
	a.sessionDir = sessionDir
	a.installRecoveryManager(manager)
	a.startPersistLoop()
	t.Cleanup(func() {
		a.persist.closeUntil(nil)
		<-a.persist.done
	})
	return a, manager
}

func takeMainSessionPersisted(t *testing.T, a *MainAgent) (MainSessionPersistedEvent, bool) {
	t.Helper()
	select {
	case evt := <-a.outputCh:
		persisted, ok := evt.(MainSessionPersistedEvent)
		if !ok {
			t.Fatalf("event = %T, want MainSessionPersistedEvent", evt)
		}
		return persisted, true
	default:
		return MainSessionPersistedEvent{}, false
	}
}

func TestMainSessionPersistedEventOncePerEpoch(t *testing.T) {
	a, _ := newMainPersistNotifyTestAgent(t, 2, t.TempDir())
	a.persistAsync(identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "first"})
	a.persistAsync(identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "second"})
	if !a.persist.flush() {
		t.Fatal("persistence barrier unavailable")
	}
	evt, ok := takeMainSessionPersisted(t, a)
	if !ok {
		t.Fatal("missing MainSessionPersistedEvent after successful main write")
	}
	if evt.Epoch != 2 {
		t.Fatalf("event epoch = %d, want 2", evt.Epoch)
	}
	if _, ok := takeMainSessionPersisted(t, a); ok {
		t.Fatal("duplicate MainSessionPersistedEvent in one epoch")
	}

	a.persistAsync("worker-1", message.Message{Role: message.RoleAssistant, Content: "sub-agent"})
	if !a.persist.flush() {
		t.Fatal("persistence barrier unavailable")
	}
	if _, ok := takeMainSessionPersisted(t, a); ok {
		t.Fatal("sub-agent write emitted MainSessionPersistedEvent")
	}
}

func TestMainSessionPersistedEventIgnoresReplacedManager(t *testing.T) {
	oldDir := t.TempDir()
	newDir := t.TempDir()
	a, oldManager := newMainPersistNotifyTestAgent(t, 1, oldDir)
	newManager := recovery.NewRecoveryManager(newDir)
	t.Cleanup(func() { _ = newManager.Close() })
	a.sessionEpoch = 2
	a.sessionDir = newDir
	a.installRecoveryManager(newManager)

	a.persistAsyncThrough(oldManager, identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "stale"}, nil)
	if !a.persist.flush() {
		t.Fatal("persistence barrier unavailable")
	}
	if _, ok := takeMainSessionPersisted(t, a); ok {
		t.Fatal("write through a replaced manager emitted MainSessionPersistedEvent")
	}

	a.persistAsyncThrough(newManager, identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "live"}, nil)
	if !a.persist.flush() {
		t.Fatal("persistence barrier unavailable")
	}
	evt, ok := takeMainSessionPersisted(t, a)
	if !ok {
		t.Fatal("missing MainSessionPersistedEvent for the live manager")
	}
	if evt.Epoch != 2 {
		t.Fatalf("event epoch = %d, want 2", evt.Epoch)
	}
}

func TestMainSessionPersistedEventAfterRetry(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, identity.MainSessionLogFilename)
	if err := os.Mkdir(logPath, 0o700); err != nil {
		t.Fatal(err)
	}
	a, _ := newMainPersistNotifyTestAgent(t, 3, dir)
	a.persistAsyncAfter(identity.MainAgentID, message.Message{Role: message.RoleUser, Content: "retry"}, nil)
	if !a.persist.flush() {
		t.Fatal("persistence barrier unavailable")
	}
	if _, ok := takeMainSessionPersisted(t, a); ok {
		t.Fatal("failed main write emitted MainSessionPersistedEvent")
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := a.retrySessionPausePersistence(); err != nil {
		t.Fatalf("retrySessionPausePersistence() = %v", err)
	}
	evt, ok := takeMainSessionPersisted(t, a)
	if !ok {
		t.Fatal("missing MainSessionPersistedEvent after successful retry")
	}
	if evt.Epoch != 3 {
		t.Fatalf("event epoch = %d, want 3", evt.Epoch)
	}
	if err := a.retrySessionPausePersistence(); err != nil {
		t.Fatalf("second retrySessionPausePersistence() = %v", err)
	}
	if _, ok := takeMainSessionPersisted(t, a); ok {
		t.Fatal("duplicate MainSessionPersistedEvent after retry")
	}
}
