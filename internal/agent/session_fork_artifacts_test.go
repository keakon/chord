package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/pathutil"
	"github.com/keakon/chord/internal/tools"
)

func TestSessionForkCopiesReferencedArtifacts(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	src := a.SessionDir()

	rel := "artifacts/subagents/agent-1/task-1/report.md"
	content := "hello\n"
	abs := filepath.Join(src, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	payload, err := json.Marshal(tools.ArtifactRef{
		ArtifactID: "1",
		ID:         "report",
		Type:       "handoff_note",
		RelPath:    rel,
		Path:       rel,
		SHA256:     hex.EncodeToString(sum[:]),
		SizeBytes:  int64(len(content)),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := tools.SaveImmutableResult(src, "type/x", json.RawMessage(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	result.ArtifactID = "2"
	resultRefs, err := json.Marshal([]tools.ResultRef{result})
	if err != nil {
		t.Fatal(err)
	}
	msgs := []message.Message{
		{Role: message.RoleUser, Content: "hi"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-1", Name: tools.NameSaveArtifact, Args: json.RawMessage(`{}`)}}},
		{
			Role:        message.RoleTool,
			Content:     "saved",
			ToolCallID:  "call-1",
			ToolStatus:  message.ToolStatusSuccess,
			ToolPayload: string(payload),
			ResultRefs:  resultRefs,
		},
		{Role: message.RoleUser, Content: "edit me"},
		{Role: message.RoleAssistant, Content: "tail"},
	}
	a.ctxMgr.RestoreMessages(msgs)
	a.handleForkSessionCommand(3)
	dst := a.SessionDir()
	if dst == src {
		t.Fatal("fork did not switch sessions")
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
	if err != nil || string(got) != content {
		t.Fatalf("forked artifact = %q, %v; want %q", got, err, content)
	}
	if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(result.RelPath))); err != nil {
		t.Fatalf("forked immutable result missing: %v", err)
	}
	ids := artifactIDsForRequest(a.GetMessages(), map[string]struct{}{tools.NameReadArtifact: {}}, nil)
	ref, ok := ids["1"]
	if !ok || ref.RelPath != rel || ref.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("forked artifact id 1 = %+v, %v; want %s", ref, ok, rel)
	}
	if _, ok := ids["2"]; !ok {
		t.Fatalf("forked result id 2 missing from request map: %+v", ids)
	}
}

func TestSessionForkCopiesCompactionArchivesAndRepointsCheckpointPaths(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	src := a.SessionDir()
	archive1 := "# Archive 1\n- earlier work\n"
	archive2 := "# Archive 2\n- later work\n"
	if err := os.WriteFile(filepath.Join(src, "history-1.md"), []byte(archive1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "history-2.md"), []byte(archive2), 0o600); err != nil {
		t.Fatal(err)
	}
	srcPrefix := pathutil.AbbreviateHome(src)
	summary := "[Context Summary]\n" +
		message.CompactionArchiveMapHeading + " (read the matching file with the read tool to recover exact details; paths accept ~ shorthand):\n" +
		"- " + srcPrefix + "/history-1.md: earlier work\n" +
		"- " + srcPrefix + "/history-2.md: later work\n" +
		message.CompactionArchiveMapEnd + " with a short message-segment index.\n"
	msgs := []message.Message{
		{Role: message.RoleUser, Content: summary, IsCompactionSummary: true},
		{Role: message.RoleAssistant, Content: "a1"},
		{Role: message.RoleUser, Content: "edit me"},
		{Role: message.RoleAssistant, Content: "tail"},
	}
	a.ctxMgr.RestoreMessages(msgs)
	a.handleForkSessionCommand(2)
	dst := a.SessionDir()
	if dst == src {
		t.Fatal("fork did not switch sessions")
	}
	for name, want := range map[string]string{"history-1.md": archive1, "history-2.md": archive2} {
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(got) != want {
			t.Fatalf("forked %s = %q, %v; want %q", name, got, err, want)
		}
	}
	dstPrefix := pathutil.AbbreviateHome(dst)
	for _, msg := range []message.Message{a.GetMessages()[0], readPersistedForkMessages(t, dst)[0]} {
		if !strings.Contains(msg.Content, dstPrefix+"/history-1.md") || !strings.Contains(msg.Content, dstPrefix+"/history-2.md") {
			t.Fatalf("checkpoint map was not repointed to fork:\n%s", msg.Content)
		}
		if strings.Contains(msg.Content, srcPrefix+"/history-") {
			t.Fatalf("checkpoint map still names source session:\n%s", msg.Content)
		}
	}
}

func readPersistedForkMessages(t *testing.T, sessionDir string) []message.Message {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sessionDir, "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var msgs []message.Message
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var msg message.Message
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, msg)
	}
	return msgs
}
