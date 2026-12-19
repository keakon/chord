package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/filedelivery"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
)

func TestForkArtifactCopierCollectsStructuredReferencesAndDeliveredFiles(t *testing.T) {
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	savePayload := `{"artifact_id":"3","id":"report","type":"handoff_note","rel_path":"artifacts/subagents/agent-1/task-1/report.md","path":"artifacts/subagents/agent-1/task-1/report.md","sha256":"` + shaA + `","size_bytes":5}`
	mailboxRefs, err := json.Marshal([]ArtifactRef{{
		ArtifactID: "4",
		ID:         "note",
		Type:       "handoff_note",
		RelPath:    "artifacts/subagents/agent-1/note.md",
		Path:       "artifacts/subagents/agent-1/note.md",
		SHA256:     shaB,
		SizeBytes:  7,
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := SaveImmutableResult(t.TempDir(), "type/x", json.RawMessage(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	result.ArtifactID = "5"
	resultRefs, err := json.Marshal([]ResultRef{result})
	if err != nil {
		t.Fatal(err)
	}

	var copier ForkArtifactCopier
	copier.AddMessage(message.Message{
		Role:        message.RoleTool,
		ToolStatus:  message.ToolStatusSuccess,
		ToolPayload: savePayload,
		ResultRefs:  resultRefs,
		DeliveredFiles: []message.DeliveredFile{{
			Locator: message.FileLocator{
				Kind:     message.FileLocatorArtifact,
				Artifact: &message.ArtifactFileLocator{RelPath: "images/chart.png"},
			},
			SHA256:    shaA,
			SizeBytes: 11,
		}},
	})
	copier.AddMessage(message.Message{
		Role: message.RoleUser,
		Mailbox: &message.MailboxMetadata{
			ArtifactRefs: mailboxRefs,
		},
	})
	// Duplicate references collapse; failed results, workspace locators, and
	// malformed paths or digests are not copy candidates.
	copier.AddMessage(message.Message{
		Role:        message.RoleTool,
		ToolStatus:  message.ToolStatusError,
		ToolPayload: savePayload,
		Mailbox: &message.MailboxMetadata{
			ArtifactRefs: mailboxRefs,
		},
		DeliveredFiles: []message.DeliveredFile{
			{
				Locator: message.FileLocator{
					Kind:     message.FileLocatorArtifact,
					Artifact: &message.ArtifactFileLocator{RelPath: "artifacts/../secret.txt"},
				},
				SHA256:    shaA,
				SizeBytes: 3,
			},
			{
				Locator: message.FileLocator{
					Kind:      message.FileLocatorWorkspace,
					Workspace: &message.WorkspaceFileLocator{Root: "/tmp", Path: "/tmp/a"},
				},
				SHA256:    shaA,
				SizeBytes: 3,
			},
		},
	})

	files := copier.Files()
	if len(files) != 4 {
		t.Fatalf("len(Files()) = %d, want 4: %+v", len(files), files)
	}
	want := map[string]int64{
		"artifacts/subagents/agent-1/task-1/report.md": 5,
		result.RelPath:                        result.SizeBytes,
		"images/chart.png":                    11,
		"artifacts/subagents/agent-1/note.md": 7,
	}
	for _, file := range files {
		if file.Locator.Kind != message.FileLocatorArtifact || file.Locator.Artifact == nil {
			t.Fatalf("copy candidate has non-artifact locator: %+v", file)
		}
		rel := file.Locator.Artifact.RelPath
		size, ok := want[rel]
		if !ok {
			t.Fatalf("unexpected copy candidate %q", rel)
		}
		if file.SizeBytes != size {
			t.Fatalf("candidate %q size = %d, want %d", rel, file.SizeBytes, size)
		}
		delete(want, rel)
	}
	if len(want) != 0 {
		t.Fatalf("missing copy candidates: %+v", want)
	}
}

func TestForkArtifactCopierCopiesEmptyArtifactReferences(t *testing.T) {
	ctx := context.Background()
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "artifacts"), 0700); err != nil {
		t.Fatal(err)
	}
	relPath := "artifacts/empty.txt"
	if err := os.WriteFile(filepath.Join(src, filepath.FromSlash(relPath)), nil, 0600); err != nil {
		t.Fatal(err)
	}
	locator, err := filedelivery.ArtifactLocator(relPath)
	if err != nil {
		t.Fatal(err)
	}
	version, err := filedelivery.Inspect(ctx, locator, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := jsonx.Marshal([]ArtifactRef{{
		ArtifactID: "1",
		ID:         "empty",
		Type:       "note",
		RelPath:    relPath,
		Path:       relPath,
		SHA256:     version.SHA256,
		SizeBytes:  version.SizeBytes,
	}})
	if err != nil {
		t.Fatal(err)
	}
	var copier ForkArtifactCopier
	copier.AddMessage(message.Message{
		Role: message.RoleUser,
		Mailbox: &message.MailboxMetadata{
			ArtifactRefs: refs,
		},
	})
	files := copier.Files()
	if len(files) != 1 || files[0].SizeBytes != 0 {
		t.Fatalf("empty artifact copy candidates = %+v, want one zero-size version", files)
	}
	if err := filedelivery.CopyArtifacts(ctx, files, src, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := filedelivery.Verify(ctx, files[0], dst); err != nil {
		t.Fatalf("forked empty artifact did not verify: %v", err)
	}
}
