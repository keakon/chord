package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/keakon/chord/internal/message"
)

// ForkArtifactCopier accumulates the artifact versions a forked transcript
// references, so the fork can copy each version the source still holds
// verbatim. References are collected only from runtime-written structured
// fields and delivered-file metadata; model-visible text and tool arguments
// are never parsed.
type ForkArtifactCopier struct {
	seen  map[string]struct{}
	files []message.DeliveredFile
}

// AddMessage adds every artifact version msg references.
func (c *ForkArtifactCopier) AddMessage(msg message.Message) {
	for _, ref := range messageStructuredArtifactRefs(msg) {
		ref = NormalizeArtifactRef(ref)
		c.add(ref.RelPath, ref.SHA256, ref.SizeBytes)
	}
	for _, list := range [][]message.DeliveredFile{msg.CompactionDeliveredFiles, msg.DeliveredFiles} {
		for _, file := range list {
			if file.Locator.Kind != message.FileLocatorArtifact || file.Locator.Artifact == nil {
				continue
			}
			c.add(file.Locator.Artifact.RelPath, file.SHA256, file.SizeBytes)
		}
	}
}

// Files returns the deduplicated copy declarations in insertion order.
func (c *ForkArtifactCopier) Files() []message.DeliveredFile {
	if len(c.files) == 0 {
		return nil
	}
	return append([]message.DeliveredFile(nil), c.files...)
}

func (c *ForkArtifactCopier) add(relPath, sha string, size int64) {
	relPath = strings.TrimSpace(relPath)
	sha = strings.ToLower(strings.TrimSpace(sha))
	if size < 0 || len(sha) != sha256.Size*2 || !IsCanonicalArtifactPath(relPath) {
		return
	}
	if !strings.HasPrefix(relPath, "artifacts/") && !strings.HasPrefix(relPath, "images/") {
		return
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return
	}
	key := relPath + "\x00" + sha + "\x00" + strconv.FormatInt(size, 10)
	if _, ok := c.seen[key]; ok {
		return
	}
	if c.seen == nil {
		c.seen = make(map[string]struct{})
	}
	c.seen[key] = struct{}{}
	c.files = append(c.files, message.DeliveredFile{
		Locator: message.FileLocator{
			Kind:     message.FileLocatorArtifact,
			Artifact: &message.ArtifactFileLocator{RelPath: relPath},
		},
		SHA256:    sha,
		SizeBytes: size,
	})
}

// messageStructuredArtifactRefs returns the artifact references msg carries in
// runtime-written structured fields: a request overlay, a mailbox message,
// stored immutable results, or a successful save_artifact result payload.
func messageStructuredArtifactRefs(msg message.Message) []ArtifactRef {
	var refs []ArtifactRef
	appendRaw := func(raw json.RawMessage) {
		if len(raw) == 0 {
			return
		}
		var decoded []ArtifactRef
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return
		}
		refs = append(refs, decoded...)
	}
	appendRaw(msg.RequestArtifactRefs)
	if msg.Mailbox != nil {
		appendRaw(msg.Mailbox.ArtifactRefs)
	}
	if len(msg.ResultRefs) > 0 {
		var results []ResultRef
		if err := json.Unmarshal(msg.ResultRefs, &results); err == nil {
			for _, result := range results {
				if ValidArtifactID(result.ArtifactID) && ValidResultRef(result) {
					refs = append(refs, ArtifactRefFromResult(result))
				}
			}
		}
	}
	if msg.Role == message.RoleTool && message.IsToolResultSuccessStatus(msg.ToolStatus) && strings.TrimSpace(msg.ToolPayload) != "" {
		if ref, ok := decodeStoredArtifactRefPayload(msg.ToolPayload); ok {
			refs = append(refs, ref)
		} else if ref, ok := decodeStoredResultRefPayload(msg.ToolPayload); ok {
			refs = append(refs, ArtifactRefFromResult(ref))
		}
	}
	return refs
}
