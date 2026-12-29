package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/replayblob"
)

func TestExportWithErrorMaterializesReplayBlobReferences(t *testing.T) {
	const payload = "opaque-encrypted-content"
	dir := t.TempDir()
	store := replayblob.NewStore(dir)
	refs, err := store.Append([]string{payload}, true)
	if err != nil {
		t.Fatalf("append replay payload: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close replay blob: %v", err)
	}
	messages := []message.Message{{Role: message.RoleAssistant, ResponsesOutput: []message.ResponsesOutputItem{{
		Type:                "reasoning",
		ID:                  "rs-1",
		EncryptedContentRef: &refs[0],
	}}}}

	exported, err := ExportWithError(messages, nil, nil)
	if err != nil {
		t.Fatalf("ExportWithError: %v", err)
	}
	item := exported.Messages[0].ResponsesOutput[0]
	if item.EncryptedContent != payload || item.EncryptedContentRef != nil {
		t.Fatalf("exported item = %#v, want inline payload and no reference", item)
	}
	data, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal exported session: %v", err)
	}
	if !strings.Contains(string(data), `"encrypted_content":"`+payload+`"`) || strings.Contains(string(data), "encrypted_content_ref") {
		t.Fatalf("JSON export is not self-contained: %s", data)
	}
	if messages[0].ResponsesOutput[0].EncryptedContentRef == nil || messages[0].ResponsesOutput[0].EncryptedContent != "" {
		t.Fatal("export materialization changed source messages")
	}
}

func TestExportWithErrorFailsClosedForMissingAndCorruptReplayBlob(t *testing.T) {
	tests := []struct {
		name string
		ref  func(*testing.T) *message.ReplayBlobRef
	}{
		{
			name: "missing",
			ref: func(t *testing.T) *message.ReplayBlobRef {
				return &message.ReplayBlobRef{File: replayblob.Filename, Length: 3, Path: filepath.Join(t.TempDir(), replayblob.Filename)}
			},
		},
		{
			name: "corrupt",
			ref: func(t *testing.T) *message.ReplayBlobRef {
				dir := t.TempDir()
				store := replayblob.NewStore(dir)
				refs, err := store.Append([]string{"payload"}, true)
				if err != nil {
					t.Fatalf("append replay payload: %v", err)
				}
				if err := store.Close(); err != nil {
					t.Fatalf("close replay blob: %v", err)
				}
				if err := os.WriteFile(replayblob.Path(dir), []byte("corrupt"), 0o600); err != nil {
					t.Fatalf("corrupt replay blob: %v", err)
				}
				return &refs[0]
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ExportWithError([]message.Message{{Role: message.RoleAssistant, ResponsesOutput: []message.ResponsesOutputItem{{
				Type:                "reasoning",
				EncryptedContentRef: tt.ref(t),
			}}}}, nil, nil)
			if err == nil {
				t.Fatal("ExportWithError succeeded, want error")
			}
		})
	}
}

func TestExportDoesNotMaterializeReplayBlobReferences(t *testing.T) {
	ref := &message.ReplayBlobRef{
		File:   replayblob.Filename,
		Length: 10,
		Path:   filepath.Join(t.TempDir(), replayblob.Filename),
	}
	exported := Export([]message.Message{{Role: message.RoleAssistant, ResponsesOutput: []message.ResponsesOutputItem{{
		Type:                "reasoning",
		EncryptedContentRef: ref,
	}}}}, nil, nil)
	if len(exported.Messages) != 1 || exported.Messages[0].ResponsesOutput[0].EncryptedContentRef == nil {
		t.Fatalf("non-materialized export = %#v", exported)
	}
	if exported.Messages[0].ResponsesOutput[0].EncryptedContentRef == ref {
		t.Fatal("exported reference aliases source message")
	}
	if markdown := ExportToMarkdown(exported); strings.Contains(markdown, "encrypted_content") {
		t.Fatalf("Markdown exposed encrypted payload metadata: %s", markdown)
	}
}
