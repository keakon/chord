package recovery

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/replayblob"
)

func TestReplayBlobExternalizedOnPersistAndMaterializedOnLoad(t *testing.T) {
	t.Parallel()
	rm, dir := newTestManager(t)
	defer rm.Close()

	payload := strings.Repeat("opaque-replay-payload-", 64)
	original := message.Message{
		Role: message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{
			{Type: "reasoning", ID: "reasoning-1", EncryptedContent: payload},
			{Type: "reasoning", ID: "reasoning-2", EncryptedContent: "opaque-second"},
		},
	}
	if err := rm.PersistMessageDurable("main", original); err != nil {
		t.Fatalf("PersistMessageDurable: %v", err)
	}
	if original.ResponsesOutput[0].EncryptedContent != payload || original.ResponsesOutput[0].EncryptedContentRef != nil {
		t.Fatal("PersistMessageDurable mutated the caller's message")
	}

	raw, err := os.ReadFile(filepath.Join(dir, "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), payload) {
		t.Fatal("main.jsonl still contains the inline replay payload")
	}
	if !strings.Contains(string(raw), `"encrypted_content_ref"`) || !strings.Contains(string(raw), replayblob.Filename) {
		t.Fatalf("main.jsonl missing replay blob reference: %s", raw)
	}

	loaded, err := rm.LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(loaded) != 1 || len(loaded[0].ResponsesOutput) != 2 {
		t.Fatalf("loaded messages = %+v", loaded)
	}
	first := loaded[0].ResponsesOutput[0]
	if first.EncryptedContent != "" || first.EncryptedContentRef == nil {
		t.Fatalf("first item not represented as a reference: %+v", first)
	}
	if first.EncryptedContentRef.Path != filepath.Join(dir, replayblob.Filename) {
		t.Fatalf("resolved path = %q", first.EncryptedContentRef.Path)
	}
	got, err := materializeReplayItem(first)
	if err != nil {
		t.Fatalf("materialize replay item: %v", err)
	}
	if got != payload {
		t.Fatalf("materialized payload mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	second, err := materializeReplayItem(loaded[0].ResponsesOutput[1])
	if err != nil || second != "opaque-second" {
		t.Fatalf("second materialized = %q, %v", second, err)
	}

	rewritePayload := strings.Repeat("rewrite-payload-", 32)
	rewrite := []message.Message{{
		Role:            message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{{Type: "reasoning", EncryptedContent: rewritePayload}},
	}}
	if err := rm.RewriteLog("main", rewrite); err != nil {
		t.Fatalf("RewriteLog: %v", err)
	}
	if rewrite[0].ResponsesOutput[0].EncryptedContent != rewritePayload || rewrite[0].ResponsesOutput[0].EncryptedContentRef != nil {
		t.Fatal("RewriteLog mutated the caller's messages")
	}
	rewritten, err := rm.LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages after RewriteLog: %v", err)
	}
	got, err = materializeReplayItem(rewritten[0].ResponsesOutput[0])
	if err != nil || got != rewritePayload {
		t.Fatalf("rewritten materialized = %d bytes, %v", len(got), err)
	}
}

func TestLoadMessagesDropsUnresolvableReplayRefs(t *testing.T) {
	t.Parallel()
	rm, dir := newTestManager(t)
	defer rm.Close()

	const payload = "opaque"
	msg := message.Message{
		Role:    message.RoleAssistant,
		Content: "reply",
		ResponsesOutput: []message.ResponsesOutputItem{
			{Type: "reasoning", ID: "rs-1", EncryptedContent: payload},
			{Type: "message", ID: "msg-1", Content: []message.ResponsesOutputContent{{Type: "output_text", Text: "reply"}}},
		},
	}
	if err := rm.PersistMessageDurable("main", msg); err != nil {
		t.Fatalf("PersistMessageDurable: %v", err)
	}
	blobPath := filepath.Join(dir, replayblob.Filename)
	blob, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := os.ReadFile(filepath.Join(dir, "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(blobPath); err != nil {
		t.Fatal(err)
	}
	assertDropped := func(t *testing.T, msgs []message.Message) {
		t.Helper()
		if len(msgs) != 1 || msgs[0].Content != "reply" || len(msgs[0].ResponsesOutput) != 2 {
			t.Fatalf("loaded messages = %+v, want the record with both items", msgs)
		}
		if item := msgs[0].ResponsesOutput[0]; item.ID != "rs-1" || item.EncryptedContentRef != nil || item.EncryptedContent != "" {
			t.Fatalf("reasoning item = %+v, want its unresolvable reference dropped", item)
		}
	}
	for name, load := range map[string]func(string) ([]message.Message, error){
		"LoadMessages":       rm.LoadMessages,
		"LoadMessagesStrict": rm.LoadMessagesStrict,
	} {
		msgs, err := load("main")
		if err != nil {
			t.Fatalf("%s with missing replay blob: %v", name, err)
		}
		assertDropped(t, msgs)
	}

	// An extent past the end of the blob (its bytes were never flushed) and an
	// escaping file name are dropped the same way.
	if err := os.WriteFile(blobPath, []byte("abcd"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, ref := range []message.ReplayBlobRef{
		{File: replayblob.Filename, Offset: 0, Length: 5, SHA256: "deadbeef"},
		{File: "../escape.blob", Offset: 0, Length: 1, SHA256: "deadbeef"},
	} {
		bad := msg
		bad.ResponsesOutput = []message.ResponsesOutputItem{{Type: "reasoning", ID: "rs-1", EncryptedContentRef: &ref}, msg.ResponsesOutput[1]}
		data, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.jsonl"), append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		msgs, err := rm.LoadMessagesStrict("main")
		if err != nil {
			t.Fatalf("case %d: LoadMessagesStrict: %v", i, err)
		}
		assertDropped(t, msgs)
	}

	// Loading never rewrites the transcript, so a sidecar that was only
	// missing makes its payloads available again once restored.
	if err := os.WriteFile(filepath.Join(dir, "main.jsonl"), transcript, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, err := rm.LoadMessages("main")
	if err != nil {
		t.Fatal(err)
	}
	got, err := materializeReplayItem(msgs[0].ResponsesOutput[0])
	if err != nil || got != payload {
		t.Fatalf("restored sidecar payload = %q, %v; want %q", got, err, payload)
	}
}

func TestMigrateInlineReplayBlobs(t *testing.T) {
	t.Parallel()
	rm, dir := newTestManager(t)
	defer rm.Close()

	payload := strings.Repeat("legacy-inline-", 64)
	legacy := []message.Message{
		{Role: message.RoleUser, Content: "question"},
		{
			Role:            message.RoleAssistant,
			ResponsesOutput: []message.ResponsesOutputItem{{Type: "reasoning", ID: "r1", EncryptedContent: payload}},
		},
	}
	var raw []byte
	for _, msg := range legacy {
		line, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, line...)
		raw = append(raw, '\n')
	}
	mainPath := filepath.Join(dir, "main.jsonl")
	if err := os.WriteFile(mainPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, replayblob.Filename)); !os.IsNotExist(err) {
		t.Fatalf("blob exists before migration: %v", err)
	}

	changed, err := rm.MigrateInlineReplayBlobs("main")
	if err != nil {
		t.Fatalf("MigrateInlineReplayBlobs: %v", err)
	}
	if !changed {
		t.Fatal("MigrateInlineReplayBlobs reported no change")
	}
	migrated, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(migrated), payload) {
		t.Fatal("migrated main.jsonl still contains inline payload")
	}
	loaded, err := rm.LoadMessagesStrict("main")
	if err != nil {
		t.Fatalf("LoadMessagesStrict after migration: %v", err)
	}
	if len(loaded) != 2 || loaded[1].ResponsesOutput[0].EncryptedContentRef == nil {
		t.Fatalf("migrated messages = %+v", loaded)
	}
	got, err := materializeReplayItem(loaded[1].ResponsesOutput[0])
	if err != nil || got != payload {
		t.Fatalf("materialized after migration = %d bytes, %v", len(got), err)
	}

	changed, err = rm.MigrateInlineReplayBlobs("main")
	if err != nil {
		t.Fatalf("second MigrateInlineReplayBlobs: %v", err)
	}
	if changed {
		t.Fatal("second MigrateInlineReplayBlobs reported a change")
	}
	again, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(migrated) {
		t.Fatal("no-op migration rewrote main.jsonl")
	}
}

func TestTranscriptHasInlineReplayPayloadScansAcrossChunks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	needle := []byte(`"encrypted_content":`)
	inlinePath := filepath.Join(dir, "inline.jsonl")
	inline := append(bytes.Repeat([]byte("x"), 64*1024-len(needle)/2), needle...)
	if err := os.WriteFile(inlinePath, inline, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := transcriptHasInlineReplayPayload(inlinePath)
	if err != nil || !got {
		t.Fatalf("inline scan = %v, %v; want true, nil", got, err)
	}

	refPath := filepath.Join(dir, "ref.jsonl")
	if err := os.WriteFile(refPath, []byte(`{"responses_output":[{"encrypted_content_ref":{"file":"blob"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = transcriptHasInlineReplayPayload(refPath)
	if err != nil || got {
		t.Fatalf("ref-only scan = %v, %v; want false, nil", got, err)
	}

	got, err = transcriptHasInlineReplayPayload(filepath.Join(dir, "missing.jsonl"))
	if err != nil || got {
		t.Fatalf("missing scan = %v, %v; want false, nil", got, err)
	}
}

func TestRewriteLogReplayBlobFailurePreservesTranscript(t *testing.T) {
	t.Parallel()
	rm, dir := newTestManager(t)
	defer rm.Close()

	mainPath := filepath.Join(dir, "main.jsonl")
	original := []byte(`{"role":"user","content":"keep me"}` + "\n")
	if err := os.WriteFile(mainPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory at the sidecar path makes the blob append fail.
	if err := os.Mkdir(filepath.Join(dir, replayblob.Filename), 0o700); err != nil {
		t.Fatal(err)
	}
	msgs := []message.Message{{
		Role:            message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{{Type: "reasoning", EncryptedContent: "opaque"}},
	}}
	if err := rm.RewriteLog("main", msgs); err == nil {
		t.Fatal("RewriteLog succeeded despite blob append failure")
	}
	after, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatalf("failed RewriteLog modified transcript: %q", after)
	}
}

func TestReadOnlyTranscriptLoaderDoesNotRequireReplayBlob(t *testing.T) {
	t.Parallel()
	rm, dir := newTestManager(t)
	payload := strings.Repeat("readonly-payload-", 32)
	if err := rm.PersistMessageDurable("main", message.Message{
		Role:            message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{{Type: "reasoning", EncryptedContent: payload}},
	}); err != nil {
		t.Fatalf("PersistMessageDurable: %v", err)
	}
	if err := rm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mainPath := filepath.Join(dir, "main.jsonl")
	before, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, replayblob.Filename)); err != nil {
		t.Fatal(err)
	}
	loader := NewReadOnlyTranscriptLoader(filepath.Dir(dir))
	msgs, err := loader.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir with missing replay blob: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ResponsesOutput[0].EncryptedContentRef == nil {
		t.Fatalf("loaded = %+v", msgs)
	}
	if _, err := materializeReplayItem(msgs[0].ResponsesOutput[0]); err == nil {
		t.Fatal("unresolved replay reference materialized successfully")
	}
	after, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("read-only loader modified the transcript")
	}
}

func TestExternalizeReplayPayloadsKeepsReferencesForPersist(t *testing.T) {
	t.Parallel()
	rm, dir := newTestManager(t)
	defer rm.Close()

	const payload = "opaque-live"
	inline := message.Message{
		Role:            message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{{Type: "reasoning", ID: "rs-1", EncryptedContent: payload}},
	}
	live := rm.ExternalizeReplayPayloads(inline)
	if inline.ResponsesOutput[0].EncryptedContent != payload || inline.ResponsesOutput[0].EncryptedContentRef != nil {
		t.Fatal("externalization changed the caller's message")
	}
	item := live.ResponsesOutput[0]
	if item.EncryptedContent != "" || item.EncryptedContentRef == nil {
		t.Fatalf("live item = %+v, want only a sidecar reference", item)
	}
	if got, err := materializeReplayItem(item); err != nil || got != payload {
		t.Fatalf("live payload = %q, %v; want %q", got, err, payload)
	}
	if err := rm.PersistMessage("main", live); err != nil {
		t.Fatalf("PersistMessage: %v", err)
	}
	blob, err := os.ReadFile(filepath.Join(dir, replayblob.Filename))
	if err != nil {
		t.Fatal(err)
	}
	if string(blob) != payload {
		t.Fatalf("sidecar = %q, want the payload appended once", blob)
	}
	msgs, err := rm.LoadMessages("main")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := materializeReplayItem(msgs[0].ResponsesOutput[0]); err != nil || got != payload {
		t.Fatalf("persisted payload = %q, %v; want %q", got, err, payload)
	}
}

func materializeReplayItem(item message.ResponsesOutputItem) (string, error) {
	var reader replayblob.Reader
	defer reader.Close()
	return reader.Materialize(item)
}
