package message

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestResponsesOutputItemEncryptedContentHelpers(t *testing.T) {
	t.Parallel()
	payload := "opaque-replay-payload"
	digest := sha256.Sum256([]byte(payload))
	ref := &ReplayBlobRef{
		File:   "responses-content.blob",
		Offset: 4,
		Length: len(payload),
		SHA256: hex.EncodeToString(digest[:]),
	}
	inline := ResponsesOutputItem{Type: "reasoning", EncryptedContent: payload}
	referenced := ResponsesOutputItem{Type: "reasoning", EncryptedContentRef: ref}

	if !inline.HasEncryptedContent() || !referenced.HasEncryptedContent() {
		t.Fatal("HasEncryptedContent missed inline or referenced payload")
	}
	if inline.EncryptedContentLength() != len(payload) || referenced.EncryptedContentLength() != len(payload) {
		t.Fatalf("lengths inline=%d ref=%d", inline.EncryptedContentLength(), referenced.EncryptedContentLength())
	}
	if inline.EncryptedContentDigest() != referenced.EncryptedContentDigest() {
		t.Fatal("inline and reference digests differ")
	}
	if !ResponsesOutputItemEncryptedContentEqual(inline, referenced) || !ResponsesOutputItemEncryptedContentEqual(referenced, inline) {
		t.Fatal("inline and reference should compare equal")
	}

	other := ResponsesOutputItem{Type: "reasoning", EncryptedContent: "different-payload"}
	if ResponsesOutputItemEncryptedContentEqual(inline, other) {
		t.Fatal("different inline payloads compared equal")
	}
	badRef := referenced
	badRef.EncryptedContentRef = &ReplayBlobRef{File: ref.File, Offset: ref.Offset, Length: ref.Length, SHA256: "not-a-digest"}
	if ResponsesOutputItemEncryptedContentEqual(inline, badRef) {
		t.Fatal("invalid reference digest compared equal to inline payload")
	}
	emptyA := ResponsesOutputItem{Type: "reasoning", EncryptedContentRef: &ReplayBlobRef{File: "a", Offset: 0, Length: 1}}
	emptyB := ResponsesOutputItem{Type: "reasoning", EncryptedContentRef: &ReplayBlobRef{File: "b", Offset: 0, Length: 1}}
	if ResponsesOutputItemEncryptedContentEqual(emptyA, emptyB) {
		t.Fatal("references without digests compared equal")
	}
	if !ResponsesOutputItemEncryptedContentEqual(ResponsesOutputItem{}, ResponsesOutputItem{}) {
		t.Fatal("empty items should compare equal")
	}
}

func TestCloneCopiesReplayBlobRef(t *testing.T) {
	t.Parallel()
	ref := &ReplayBlobRef{File: "responses-content.blob", Offset: 8, Length: 16, SHA256: "abc", Path: "/tmp/blob"}
	msg := Message{
		Role: "assistant",
		ResponsesOutput: []ResponsesOutputItem{
			{Type: "reasoning", EncryptedContentRef: ref},
		},
	}
	cloned := msg.Clone()
	if cloned.ResponsesOutput[0].EncryptedContentRef == nil {
		t.Fatal("Clone dropped replay blob reference")
	}
	if cloned.ResponsesOutput[0].EncryptedContentRef == ref {
		t.Fatal("Clone shared replay blob reference pointer")
	}
	if *cloned.ResponsesOutput[0].EncryptedContentRef != *ref {
		t.Fatalf("cloned ref = %+v, want %+v", cloned.ResponsesOutput[0].EncryptedContentRef, ref)
	}
}
