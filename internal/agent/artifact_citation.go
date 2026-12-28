package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/tools"
)

func visibleArtifactReader(names map[string]struct{}) bool {
	_, ok := names[tools.NameReadArtifact]
	return ok
}

// formatArtifactRefCitation describes an artifact reference to the model. A
// reader that can call read_artifact gets the artifact id; anyone else gets the
// session-relative path.
func formatArtifactRefCitation(ref tools.ArtifactRef, readerVisible bool) string {
	ref = tools.NormalizeArtifactRef(ref)
	relPath := ref.RelPath
	if relPath == "" {
		return ""
	}
	if !tools.IsCanonicalArtifactPath(relPath) {
		return "artifact ref path withheld (not a clean session-relative path)"
	}
	if strings.HasPrefix(relPath, "images/") {
		return "session image artifact path=" + relPath + " (use the image-specific reference)"
	}
	if !strings.HasPrefix(relPath, "artifacts/") {
		return "artifact ref path withheld (not a session artifact locator)"
	}
	var b strings.Builder
	b.WriteString("session artifact ")
	if readerVisible && tools.ValidArtifactID(ref.ArtifactID) {
		b.WriteString("artifact_id=")
		b.WriteByte('"')
		b.WriteString(ref.ArtifactID)
		b.WriteByte('"')
	} else {
		b.WriteString("path=")
		b.WriteString(relPath)
	}
	if ref.Type != "" {
		b.WriteString(" (type=")
		b.WriteString(ref.Type)
		b.WriteByte(')')
	}
	if readerVisible && tools.ValidArtifactID(ref.ArtifactID) {
		b.WriteString(`; read_artifact {"artifact_id":"`)
		b.WriteString(ref.ArtifactID)
		b.WriteString(`"}`)
	}
	return b.String()
}

// formatResultRefCitation describes a worker's typed result to its reader: the
// result type and the artifact id. The content address and digest stay out,
// because the reader verifies nothing with them.
func formatResultRefCitation(ref *tools.ResultRef, envelopeResultType string, readerVisible bool) string {
	if ref == nil {
		return ""
	}
	resultType := strings.TrimSpace(ref.ResultType)
	if resultType == "" {
		resultType = strings.TrimSpace(envelopeResultType)
	}
	if resultType == "" || ref.ArtifactID == "" {
		return ""
	}
	citation := fmt.Sprintf("result_type=%s size_bytes=%d (typed ResultRef)", resultType, ref.SizeBytes)
	if readerVisible && tools.ValidArtifactID(ref.ArtifactID) {
		citation += `; read_artifact {"artifact_id":"` + ref.ArtifactID + `"}`
	}
	return citation
}

// formatResultRefForWorker renders the result-mode save_artifact payload: the
// ResultRef fields complete's result_ref requires (rel_path is derived from id
// when omitted), then the artifact id that reads it.
func formatResultRefForWorker(ref tools.ResultRef, readerVisible bool) string {
	citation := fmt.Sprintf("id=%s result_type=%s sha256=%s size_bytes=%d (typed ResultRef)", ref.ID, ref.ResultType, ref.SHA256, ref.SizeBytes)
	if readerVisible && tools.ValidArtifactID(ref.ArtifactID) {
		citation += `; read_artifact {"artifact_id":"` + ref.ArtifactID + `"}`
	}
	return citation
}

// projectSaveArtifactResult replaces a successful save_artifact payload with
// the reference its reader uses. A file artifact is cited by artifact id; a
// typed result keeps the fields a worker needs for complete's result_ref.
func projectSaveArtifactResult(raw string, readerVisible bool) string {
	if ref, ok := decodeSaveArtifactRefPayload(raw); ok {
		if !readerVisible {
			return raw
		}
		return formatArtifactRefCitation(ref, true)
	}
	if ref, ok := decodeSaveArtifactResultRefPayload(raw); ok {
		return formatResultRefForWorker(ref, readerVisible)
	}
	return raw
}

func (a *MainAgent) formatMainSubAgentMailbox(msg *SubAgentMailboxMessage) string {
	readerVisible := a != nil && a.MainToolVisible(tools.NameReadArtifact)
	return formatSubAgentMailboxText(msg, readerVisible)
}

func (a *MainAgent) formatSubAgentMailboxForOwner(msg *SubAgentMailboxMessage) string {
	if a == nil || msg == nil {
		return formatSubAgentMailboxText(msg, false)
	}
	if strings.TrimSpace(msg.OwnerAgentID) == "" {
		return a.formatMainSubAgentMailbox(msg)
	}
	owner := a.subAgentByID(strings.TrimSpace(msg.OwnerAgentID))
	readerVisible := owner != nil && visibleArtifactReader(owner.visibleToolNames())
	return formatSubAgentMailboxText(msg, readerVisible)
}

func formatSubAgentArtifactRefCitation(sub *SubAgent, ref tools.ArtifactRef) string {
	return formatArtifactRefCitation(ref, sub != nil && visibleArtifactReader(sub.visibleToolNames()))
}
