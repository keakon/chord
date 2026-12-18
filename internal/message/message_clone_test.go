package message

import (
	"testing"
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
