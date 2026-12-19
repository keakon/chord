package recovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestSeedForkTranscriptPublishesCompleteHistoryAndAttachments(t *testing.T) {
	dir := t.TempDir()
	input := []message.Message{{Role: message.RoleUser, Content: "A sample request"}, {Role: message.RoleUser, Parts: []message.ContentPart{{Type: message.ContentPartPDF, MimeType: "application/pdf", Data: []byte("sample binary payload")}}}}
	seeded, err := SeedForkTranscript(dir, len(input), func(i int) (message.Message, error) {
		if _, err := os.Stat(filepath.Join(dir, "main.jsonl")); !os.IsNotExist(err) {
			t.Fatal("transcript was visible during preparation")
		}
		return input[i], nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	part := seeded[1].Parts[0]
	if len(part.Data) != 0 || part.ImagePath == "" || part.DataBytes != int64(len(input[1].Parts[0].Data)) {
		t.Fatalf("memory history is not the persisted history: %+v", part)
	}
	data, err := os.ReadFile(part.ImagePath)
	if err != nil || !bytes.Equal(data, input[1].Parts[0].Data) {
		t.Fatalf("attachment changed: %v", err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != len(input) {
		t.Fatalf("incomplete transcript: %d", len(lines))
	}
	var persisted message.Message
	if err := json.Unmarshal(lines[1], &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Parts[0].ImagePath != part.ImagePath || len(input[1].Parts[0].Data) == 0 {
		t.Fatal("seed mutated source or diverged from disk")
	}
	if _, err := SeedForkTranscript(dir, 0, nil, nil); err == nil {
		t.Fatal("existing transcript overwritten")
	}
}

func TestSeedForkTranscriptFailureIsNotDiscoverable(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sample-session")
	_, err := SeedForkTranscript(dir, 2, func(i int) (message.Message, error) {
		if i == 1 {
			return message.Message{}, fmt.Errorf("attachment unavailable")
		}
		return message.Message{Role: message.RoleUser, Content: "A sample request"}, nil
	}, nil)
	if err == nil {
		t.Fatal("failed preparation reported success")
	}
	for _, name := range []string{"main.jsonl", "main.jsonl.tmp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("failed fork retained %s: %v", name, err)
		}
	}
	listed, err := ListSessions(root, "")
	if err != nil || len(listed) != 0 {
		t.Fatalf("partial fork discoverable: %v, %v", listed, err)
	}
}

func TestSeedForkTranscriptBeforePublishFailureDoesNotExposeTranscript(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sample-session")
	seedErr := fmt.Errorf("counter seed failed")
	beforePublishCalled := false

	_, err := SeedForkTranscript(dir, 1, func(int) (message.Message, error) {
		return message.Message{Role: message.RoleUser, Content: "A sample request"}, nil
	}, func(messages []message.Message) error {
		beforePublishCalled = true
		if len(messages) != 1 {
			t.Fatalf("beforePublish messages = %d, want 1", len(messages))
		}
		if _, err := os.Stat(filepath.Join(dir, "main.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("transcript visible before publication hook returned: %v", err)
		}
		return seedErr
	})
	if !beforePublishCalled {
		t.Fatal("beforePublish was not called")
	}
	if !errors.Is(err, seedErr) {
		t.Fatalf("SeedForkTranscript error = %v, want wrapped %v", err, seedErr)
	}
	for _, name := range []string{"main.jsonl", "main.jsonl.tmp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("failed pre-publication callback retained %s: %v", name, err)
		}
	}
	listed, err := ListSessions(root, "")
	if err != nil || len(listed) != 0 {
		t.Fatalf("fork discoverable after pre-publication failure: %v, %v", listed, err)
	}
}
