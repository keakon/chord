package message

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// ReplayBlobRef locates one Responses encrypted reasoning payload stored in a
// session-local append-only blob. File is relative to the session directory
// so the session directory stays movable; Path is resolved at runtime and
// never serialized.
type ReplayBlobRef struct {
	File   string `json:"file,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Length int    `json:"length,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Path   string `json:"-"`
}

// Clone returns an ownership-isolated copy of the reference.
func (r *ReplayBlobRef) Clone() *ReplayBlobRef {
	if r == nil {
		return nil
	}
	cloned := *r
	return &cloned
}

// HasEncryptedContent reports whether the item carries encrypted replay data,
// either inline or through a session blob reference.
func (item ResponsesOutputItem) HasEncryptedContent() bool {
	return item.EncryptedContentRef != nil || strings.TrimSpace(item.EncryptedContent) != ""
}

// EncryptedContentLength returns the logical byte length of the encrypted
// replay payload regardless of where it is stored.
func (item ResponsesOutputItem) EncryptedContentLength() int {
	if item.EncryptedContent != "" {
		return len(item.EncryptedContent)
	}
	if item.EncryptedContentRef != nil {
		return item.EncryptedContentRef.Length
	}
	return 0
}

// EncryptedContentDigest returns the SHA-256 digest of the logical payload.
// Stored references carry the digest; inline payloads are hashed on demand.
func (item ResponsesOutputItem) EncryptedContentDigest() [sha256.Size]byte {
	if digest, ok := item.encryptedContentDigest(); ok {
		return digest
	}
	return sha256.Sum256(nil)
}

func (item ResponsesOutputItem) encryptedContentDigest() ([sha256.Size]byte, bool) {
	if item.EncryptedContent != "" {
		return sha256.Sum256([]byte(item.EncryptedContent)), true
	}
	if item.EncryptedContentRef != nil && item.EncryptedContentRef.SHA256 != "" {
		if raw, err := hex.DecodeString(item.EncryptedContentRef.SHA256); err == nil && len(raw) == sha256.Size {
			var digest [sha256.Size]byte
			copy(digest[:], raw)
			return digest, true
		}
	}
	return [sha256.Size]byte{}, false
}

// ResponsesOutputItemEncryptedContentEqual compares encrypted replay payloads
// logically, so an inline payload and its externalized reference remain equal.
func ResponsesOutputItemEncryptedContentEqual(a, b ResponsesOutputItem) bool {
	if a.EncryptedContentRef == nil && b.EncryptedContentRef == nil {
		return a.EncryptedContent == b.EncryptedContent
	}
	if a.EncryptedContentLength() != b.EncryptedContentLength() {
		return false
	}
	if a.EncryptedContent != "" && b.EncryptedContent != "" {
		return a.EncryptedContent == b.EncryptedContent
	}
	aDigest, aOK := a.encryptedContentDigest()
	bDigest, bOK := b.encryptedContentDigest()
	if aOK && bOK {
		return aDigest == bDigest
	}
	if a.EncryptedContentRef == nil || b.EncryptedContentRef == nil {
		return false
	}
	return a.EncryptedContentRef.File == b.EncryptedContentRef.File &&
		a.EncryptedContentRef.Offset == b.EncryptedContentRef.Offset &&
		a.EncryptedContentRef.Length == b.EncryptedContentRef.Length &&
		a.EncryptedContentRef.SHA256 == b.EncryptedContentRef.SHA256
}
