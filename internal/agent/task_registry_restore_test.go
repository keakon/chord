package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func writeTestSubAgentMeta(t *testing.T, sessionDir, instanceID, taskID string, updatedAt time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents"), 0o700); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	meta := subAgentMeta{
		InstanceID:   instanceID,
		TaskID:       taskID,
		AgentDefName: "worker",
		State:        string(SubAgentStateIdle),
		UpdatedAt:    updatedAt,
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatalf("marshal subagent meta: %v", err)
	}
	if err := os.WriteFile(subAgentMetaPath(sessionDir, instanceID), data, 0o600); err != nil {
		t.Fatalf("write subagent meta %s: %v", instanceID, err)
	}
}

// setupTaskRegistryRestoreFixture persists two instances of task-1 with their
// metadata and a snapshot listing activeAgents, without a task registry.
func setupTaskRegistryRestoreFixture(t *testing.T, slug string, activeAgents ...recovery.AgentSnapshot) (string, string, *MainAgent) {
	t.Helper()
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, slug)
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "resume"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	if err := rm.PersistMessage("worker-1", message.Message{Role: "user", Content: "first instance request"}); err != nil {
		t.Fatalf("PersistMessage(worker-1): %v", err)
	}
	if err := rm.PersistMessage("worker-2", message.Message{Role: "user", Content: "second instance request"}); err != nil {
		t.Fatalf("PersistMessage(worker-2): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{CreatedAt: time.Now(), ActiveAgents: activeAgents}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
	writeTestSubAgentMeta(t, sessionDir, "worker-1", "task-1", time.Now().Add(-time.Minute))
	writeTestSubAgentMeta(t, sessionDir, "worker-2", "task-1", time.Now())
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) {
		return newTestLLMClient(), nil
	})
	return projectRoot, sessionDir, a
}

func TestLoadSessionRebuildsMissingTaskRegistryHistoryFromMeta(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		activeAgents []recovery.AgentSnapshot
	}{
		{name: "no live agents"},
		// A crash snapshot lists only the live latest instance; the earlier
		// instance is reachable through its metadata alone.
		{name: "latest instance live", activeAgents: []recovery.AgentSnapshot{{
			InstanceID:   "worker-2",
			TaskID:       "task-1",
			AgentDefName: "worker",
			State:        string(SubAgentStateIdle),
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sessionDir, a := setupTaskRegistryRestoreFixture(t, "missing-task-registry", tc.activeAgents...)
			if _, err := os.Stat(durableTaskRegistryPath(sessionDir)); !os.IsNotExist(err) {
				t.Fatalf("tasks.json present before restore: err=%v", err)
			}

			loaded, err := a.loadSessionState(sessionDir)
			if err != nil {
				t.Fatalf("loadSessionState: %v", err)
			}
			rec := loaded.TaskRecords["task-1"]
			if rec == nil {
				t.Fatalf("loaded task records = %#v, want task-1", loaded.TaskRecords)
			}
			wantHistory := []string{"worker-1", "worker-2"}
			if rec.LatestInstanceID != "worker-2" || !slices.Equal(rec.InstanceHistory, wantHistory) {
				t.Fatalf("task record = latest %q history %v, want worker-2 with %v", rec.LatestInstanceID, rec.InstanceHistory, wantHistory)
			}
			if len(loaded.SubAgentStates) != 1 {
				t.Fatalf("subagent states = %d, want 1", len(loaded.SubAgentStates))
			}
			state := loaded.SubAgentStates[0]
			if state.InstanceID != "worker-2" || !slices.Equal(state.InstanceHistory, wantHistory) {
				t.Fatalf("restored state = instance %q history %v, want worker-2 with %v", state.InstanceID, state.InstanceHistory, wantHistory)
			}
			contents := make([]string, 0, len(state.Messages))
			for _, msg := range state.Messages {
				contents = append(contents, msg.Content)
			}
			if !slices.Equal(contents, []string{"first instance request", "second instance request"}) {
				t.Fatalf("restored messages = %v, want both instance transcripts in allocation order", contents)
			}
		})
	}
}

func TestLoadSessionQuarantinesCorruptTaskRegistryAndRebuildsHistory(t *testing.T) {
	t.Parallel()
	_, sessionDir, a := setupTaskRegistryRestoreFixture(t, "corrupt-task-registry")
	registryPath := durableTaskRegistryPath(sessionDir)
	if err := os.WriteFile(registryPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("write corrupt task registry: %v", err)
	}

	loaded, err := a.loadSessionState(sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState: %v", err)
	}
	if _, err := os.Stat(registryPath); !os.IsNotExist(err) {
		t.Fatalf("corrupt tasks.json still present after restore: err=%v", err)
	}
	matches, err := filepath.Glob(registryPath + ".corrupt-*")
	if err != nil {
		t.Fatalf("glob quarantine files: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("quarantine files = %v, want one", matches)
	}
	if data, err := os.ReadFile(matches[0]); err != nil || string(data) != "{" {
		t.Fatalf("quarantined registry = %q, err=%v, want original bytes", data, err)
	}
	rec := loaded.TaskRecords["task-1"]
	if rec == nil {
		t.Fatalf("loaded task records = %#v, want task-1", loaded.TaskRecords)
	}
	wantHistory := []string{"worker-1", "worker-2"}
	if rec.LatestInstanceID != "worker-2" || !slices.Equal(rec.InstanceHistory, wantHistory) {
		t.Fatalf("task record = latest %q history %v, want worker-2 with %v", rec.LatestInstanceID, rec.InstanceHistory, wantHistory)
	}
	if len(loaded.SubAgentStates) != 1 || !slices.Equal(loaded.SubAgentStates[0].InstanceHistory, wantHistory) {
		t.Fatalf("restored states = %#v, want one state with history %v", loaded.SubAgentStates, wantHistory)
	}
}
