package llm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
	"github.com/keakon/chord/internal/replayblob"
)

func TestMaterializeResponsesReplayBlobsForWire(t *testing.T) {
	const payload = "opaque-encrypted-content"
	store := replayblob.NewStore(t.TempDir())
	refs, err := store.Append([]string{payload}, true)
	if err != nil {
		t.Fatalf("append replay payload: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close replay blob: %v", err)
	}
	original := []message.Message{{
		Role: message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{{
			Type:                "reasoning",
			ID:                  "rs-1",
			EncryptedContentRef: &refs[0],
		}},
	}}

	materialized := materializeResponsesReplayBlobs(original)
	wire := convertMessagesToResponsesWithItemIDs("", materialized, true, false, false)
	if len(wire) != 1 || wire[0].EncryptedContent != payload {
		t.Fatalf("wire input = %#v, want encrypted_content %q", wire, payload)
	}
	if materialized[0].ResponsesOutput[0].EncryptedContentRef != nil {
		t.Fatal("materialized item retained its local replay blob reference")
	}
	if original[0].ResponsesOutput[0].EncryptedContent != "" || original[0].ResponsesOutput[0].EncryptedContentRef == nil {
		t.Fatal("materialization changed the input message")
	}
}

func TestMaterializeResponsesReplayBlobsDropsUnreadablePayload(t *testing.T) {
	tests := []struct {
		name string
		ref  func(t *testing.T) *message.ReplayBlobRef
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
			input := []message.Message{{Role: message.RoleAssistant, ResponsesOutput: []message.ResponsesOutputItem{{
				Type:                "reasoning",
				ID:                  "rs-1",
				EncryptedContentRef: tt.ref(t),
			}}}}
			got := materializeResponsesReplayBlobs(input)
			item := got[0].ResponsesOutput[0]
			if item.EncryptedContent != "" || item.EncryptedContentRef != nil {
				t.Fatalf("unreadable payload item = %#v, want it without encrypted content", item)
			}
			if wire := convertMessagesToResponsesWithItemIDs("", got, false, false, false); len(wire) != 0 {
				t.Fatalf("wire input = %#v, want the payload-less reasoning item skipped", wire)
			}
			if input[0].ResponsesOutput[0].EncryptedContent != "" || input[0].ResponsesOutput[0].EncryptedContentRef == nil {
				t.Fatal("materialization changed the input message")
			}
		})
	}
}

func TestMaterializeResponsesReplayBlobsOnlyReadsNormalizedItems(t *testing.T) {
	historical := &message.ReplayBlobRef{
		File:   replayblob.Filename,
		Offset: 0,
		Length: 7,
		SHA256: "invalid",
		Path:   filepath.Join(t.TempDir(), replayblob.Filename),
	}
	currentDir := t.TempDir()
	store := replayblob.NewStore(currentDir)
	refs, err := store.Append([]string{"current"}, true)
	if err != nil {
		t.Fatalf("append current replay payload: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close replay blob: %v", err)
	}
	provenance := &message.MessageProvenance{
		ProviderID: "sample",
		ModelID:    "test-model",
		WireFamily: modelcompat.WireFamilyOpenAIResponses,
	}
	messages := []message.Message{
		{Role: message.RoleUser, Content: "first"},
		{Role: message.RoleAssistant, Content: "historical reply", ResponsesOutput: []message.ResponsesOutputItem{{
			Type: "reasoning", EncryptedContentRef: historical,
		}}, Provenance: provenance},
		{Role: message.RoleUser, Content: "current"},
		{Role: message.RoleAssistant, Content: "current reply", ResponsesOutput: []message.ResponsesOutputItem{{
			Type: "reasoning", EncryptedContentRef: &refs[0],
		}}, Provenance: provenance},
	}
	normalized, _ := modelcompat.NormalizeForTarget(messages, modelcompat.TargetModel{
		ProviderID:      "sample",
		ModelID:         "test-model",
		WireFamily:      modelcompat.WireFamilyOpenAIResponses,
		ReasoningReplay: modelcompat.ReasoningReplayCurrentTurn,
	}, modelcompat.NormalizeOptions{})
	materialized := materializeResponsesReplayBlobs(normalized)
	foundCurrent := false
	for _, msg := range materialized {
		for _, item := range msg.ResponsesOutput {
			if item.EncryptedContentRef != nil && item.EncryptedContentRef.Path == historical.Path {
				t.Fatalf("historical reasoning survived normalization: %#v", item)
			}
			if item.EncryptedContent == "current" {
				foundCurrent = true
			}
		}
	}
	if !foundCurrent {
		t.Fatalf("current reasoning item not materialized in normalized messages: %#v", materialized)
	}
}

func TestMaterializeResponsesReplayBlobsReusesMessagesWithoutReferences(t *testing.T) {
	messages := []message.Message{{Role: message.RoleAssistant, Content: "plain"}}
	got := materializeResponsesReplayBlobs(messages)
	if &got[0] != &messages[0] {
		t.Fatal("messages without replay references were copied")
	}
}
