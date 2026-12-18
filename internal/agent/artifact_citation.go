package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/tools"
)

func formatArtifactRefCitation(ref tools.ArtifactRef, readerVisible bool) string {
	return formatArtifactRefCitationForSession(ref, readerVisible, "", "")
}

func formatArtifactRefCitationForSession(ref tools.ArtifactRef, readerVisible bool, projectSessionsDir, sessionDir string) string {
	ref = tools.NormalizeArtifactRef(ref)
	relPath := ref.RelPath
	if relPath == "" {
		relPath = ref.Path
	}
	if relPath != "" && !tools.IsCanonicalArtifactPath(relPath) {
		return "artifact ref path withheld (not a clean session-relative path)"
	}
	if ref.RelPath == "" {
		if ref.ID == "" {
			return ""
		}
		return "artifact id=" + ref.ID
	}
	if strings.HasPrefix(ref.RelPath, "images/") {
		return "session image artifact path=" + ref.RelPath + " (use the image-specific reference)"
	}
	if !strings.HasPrefix(ref.RelPath, "artifacts/") {
		return "artifact ref path=" + ref.RelPath + " (not a session artifact locator)"
	}
	var b strings.Builder
	alias := ""
	if readerVisible {
		if generated, _, err := tools.ArtifactRefAlias(projectSessionsDir, sessionDir, ref); err == nil {
			alias = generated
		}
	}
	if alias != "" {
		b.WriteString("session artifact artifact_id=")
		b.WriteString(alias)
	} else {
		b.WriteString("session artifact path=")
		b.WriteString(ref.RelPath)
	}
	if ref.Type != "" {
		b.WriteString(" (type=")
		b.WriteString(ref.Type)
		b.WriteByte(')')
	}
	if ref.SHA256 == "" {
		b.WriteString(" (content version is unbound)")
	}
	if readerVisible && alias != "" {
		b.WriteString("; read_artifact artifact_id=")
		b.WriteString(alias)
	} else if readerVisible {
		b.WriteString("; read_artifact path=")
		b.WriteString(ref.RelPath)
		if ref.SHA256 != "" {
			b.WriteString(" expected_sha256=")
			b.WriteString(ref.SHA256)
		}
	}
	return b.String()
}

func formatResultRefMetadata(ref *tools.ResultRef, envelopeResultType string, readerVisible bool) string {
	if ref == nil {
		return ""
	}
	resultType := strings.TrimSpace(ref.ResultType)
	if resultType == "" {
		resultType = strings.TrimSpace(envelopeResultType)
	}
	id := strings.TrimSpace(ref.ID)
	if id == "" || resultType == "" {
		return ""
	}
	metadata := fmt.Sprintf("id=%s result_type=%s sha256=%s size_bytes=%d (typed ResultRef)", id, resultType, strings.TrimSpace(ref.SHA256), ref.SizeBytes)
	if readerVisible {
		metadata += fmt.Sprintf("; read_artifact artifact_id=%s result_type=%s", id, resultType)
	}
	return metadata
}

func visibleArtifactReader(names map[string]struct{}) bool {
	_, ok := names[tools.NameReadArtifact]
	return ok
}

func projectSaveArtifactResult(raw, projectSessionsDir, sessionDir string, readerVisible bool, aliases tools.ArtifactRefAliasMap) string {
	if ref, ok := decodeSaveArtifactRefPayload(raw); ok {
		if !readerVisible {
			return raw
		}
		alias, binding, err := tools.ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
		if err != nil {
			return raw
		}
		if existing, ok := aliases[alias]; ok &&
			(existing.SessionIdentity != binding.SessionIdentity ||
				existing.Ref.RelPath != binding.Ref.RelPath ||
				existing.Ref.ID != binding.Ref.ID ||
				existing.Ref.Type != binding.Ref.Type ||
				existing.Ref.SHA256 != binding.Ref.SHA256) {
			return raw
		}
		citation := formatArtifactRefCitationForSession(ref, true, projectSessionsDir, sessionDir)
		if !strings.Contains(citation, "artifact_id="+alias) {
			return raw
		}
		return citation
	}
	if ref, ok := decodeSaveArtifactResultRefPayload(raw); ok {
		if validated, err := tools.ValidateResultRef(sessionDir, ref, ref.ResultType); err == nil {
			return formatResultRefMetadata(&validated, validated.ResultType, readerVisible)
		}
	}
	return raw
}

func (a *MainAgent) formatMainSubAgentMailbox(msg *SubAgentMailboxMessage) string {
	readerVisible := a != nil && a.MainToolVisible(tools.NameReadArtifact)
	return formatSubAgentMailboxInjectionTextWithCitation(msg, readerVisible, func(ref tools.ArtifactRef) string {
		if a == nil {
			return formatArtifactRefCitation(ref, false)
		}
		return formatArtifactRefCitationForSession(ref, readerVisible, a.artifactProjectSessionsDir(), a.SessionDir())
	})
}

func (a *MainAgent) formatSubAgentMailboxForOwner(msg *SubAgentMailboxMessage) string {
	if a == nil || msg == nil {
		return formatSubAgentMailboxInjectionTextForReader(msg, false)
	}
	if strings.TrimSpace(msg.OwnerAgentID) == "" {
		return a.formatMainSubAgentMailbox(msg)
	}
	owner := a.subAgentByID(strings.TrimSpace(msg.OwnerAgentID))
	readerVisible := owner != nil && visibleArtifactReader(owner.visibleToolNames())
	return formatSubAgentMailboxInjectionTextWithCitation(msg, readerVisible, func(ref tools.ArtifactRef) string {
		if owner == nil {
			return formatArtifactRefCitation(ref, false)
		}
		return formatArtifactRefCitationForSession(ref, readerVisible, owner.artifactProjectSessionsDir(), owner.sessionDir)
	})
}

func formatSubAgentArtifactRefCitation(sub *SubAgent, ref tools.ArtifactRef) string {
	if sub == nil {
		return formatArtifactRefCitation(ref, false)
	}
	return formatArtifactRefCitationForSession(ref, visibleArtifactReader(sub.visibleToolNames()), sub.artifactProjectSessionsDir(), sub.sessionDir)
}
