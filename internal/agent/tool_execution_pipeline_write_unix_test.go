//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/keakon/chord/internal/filelock"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestSpeculativeSnapshotDanglingSymlink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	if _, err := captureSpeculativeFileSnapshot(path, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot error = %v, want missing target", err)
	}
	snap, err := captureSpeculativeFileSnapshot(path, true)
	if err != nil || !snap.Unreadable || snap.SymlinkTarget != "missing" {
		t.Fatalf("snapshot = %+v, error = %v", snap, err)
	}
}

func TestToolExecutionPipelineRejectsNamedPipe(t *testing.T) {
	// The pipeline may block on either end of the FIFO, even during lock
	// release. Keep all of its opens in a child we can reap on timeout.
	const rootEnv = "CHORD_TEST_WRITE_PIPE_ROOT"
	root := os.Getenv(rootEnv)
	if root == "" {
		root = t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestToolExecutionPipelineRejectsNamedPipe$")
		cmd.Env = append(os.Environ(), rootEnv+"="+root)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pipeline child: %v (context: %v)\n%s", err, ctx.Err(), out)
		}
		return
	}
	sessionDir := filepath.Join(root, "session")
	registry := tools.NewRegistry()
	registry.Register(tools.WriteTool{BaseDir: root})
	pipeline := toolExecutionPipeline{
		agentID:     "agent-1",
		registry:    registry,
		fileTrack:   filelock.NewFileTracker(),
		fileBackups: newFileBackupManager(sessionDir),
		toolBaseDir: root,
	}
	call := message.ToolCall{
		ID:   "write-1",
		Name: tools.NameWrite,
		Args: json.RawMessage(`{"path":"output.pipe","content":"payload"}`),
	}
	// A prior successful write makes the tracker recheck the disk hash
	// while acquiring the next write lock.
	path := filepath.Join(root, "output.pipe")
	if _, err := pipeline.execute(t.Context(), call); err != nil {
		t.Fatal(err)
	}
	if !pipeline.fileTrack.Observation(path, pipeline.agentID, hashBytesHex([]byte("payload"))).Current {
		t.Fatal("missing snapshot of the regular file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	call.ID = "write-2"
	for _, tracker := range []*filelock.FileTracker{pipeline.fileTrack, filelock.NewFileTracker(), nil} {
		pipeline.fileTrack = tracker
		result, err := pipeline.execute(t.Context(), call)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || result.FileState != nil {
			t.Fatalf("write returned %q, state %v, error %v", result.Result, result.FileState, err)
		}
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("expected no backups, stat error = %v", err)
	}
}
