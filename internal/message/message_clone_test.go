package message

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/jsonx"
)

func TestCloneOwnsMailboxArtifactRefs(t *testing.T) {
	msg := Message{
		Mailbox: &MailboxMetadata{
			ArtifactRefs: []byte(`[{"id":"report","rel_path":"artifacts/report.md"}]`),
		},
	}
	cloned := msg.Clone()
	cloned.Mailbox.ArtifactRefs[0] = '{'
	if msg.Mailbox.ArtifactRefs[0] != '[' {
		t.Fatal("cloned mailbox ArtifactRefs share mutable storage with the source message")
	}
}

func TestCloneOwnsRequestArtifactRefs(t *testing.T) {
	msg := Message{RequestArtifactRefs: []byte(`[{"id":"report","rel_path":"artifacts/report.md"}]`)}
	cloned := msg.Clone()
	cloned.RequestArtifactRefs[0] = '{'
	if msg.RequestArtifactRefs[0] != '[' {
		t.Fatal("cloned request ArtifactRefs share mutable storage with the source message")
	}
}

func TestCloneOwnsResultRefs(t *testing.T) {
	msg := Message{ResultRefs: []byte(`[{"artifact_id":"1","id":"sha256-result"}]`)}
	cloned := msg.Clone()
	cloned.ResultRefs[0] = '{'
	if msg.ResultRefs[0] != '[' {
		t.Fatal("cloned ResultRefs share mutable storage with the source message")
	}
}

func TestResultRefsJSONAndClone(t *testing.T) {
	empty, err := jsonx.Marshal(Message{Role: RoleTool})
	if err != nil {
		t.Fatalf("jsonx.Marshal without result refs: %v", err)
	}
	if strings.Contains(string(empty), `"result_refs"`) {
		t.Fatalf("empty ResultRefs was not omitted: %s", empty)
	}
	raw := json.RawMessage(`[{"artifact_id":"7","id":"sha256-result","result_type":"type/report","rel_path":"artifacts/results/sha256-result.json","sha256":"abc","size_bytes":12}]`)
	encoded, err := jsonx.Marshal(Message{Role: RoleTool, ResultRefs: raw})
	if err != nil {
		t.Fatalf("jsonx.Marshal with result refs: %v", err)
	}
	if !strings.Contains(string(encoded), `"result_refs"`) {
		t.Fatalf("ResultRefs was omitted from encoded message: %s", encoded)
	}
	var decoded Message
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("json.Unmarshal result refs: %v", err)
	}
	if string(decoded.ResultRefs) != string(raw) {
		t.Fatalf("decoded ResultRefs = %s, want %s", decoded.ResultRefs, raw)
	}
	cloned := decoded.Clone()
	cloned.ResultRefs[0] = '{'
	if decoded.ResultRefs[0] != '[' {
		t.Fatal("cloned decoded ResultRefs share mutable storage with the source message")
	}
}
