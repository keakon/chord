package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/privatefs"
)

const (
	mailboxArtifactPayloadThreshold = 320
	replyArtifactPayloadThreshold   = 320
)

func artifactTypeForMailboxKind(kind SubAgentMailboxKind) string {
	switch kind {
	case SubAgentMailboxKindCompleted:
		return "verification_report"
	case SubAgentMailboxKindProgress:
		return "research_report"
	default:
		return "execution_spec"
	}
}

func sanitizeArtifactType(artifactType string) string {
	artifactType = strings.TrimSpace(strings.ToLower(artifactType))
	if artifactType == "" {
		return "handoff_note"
	}
	var b strings.Builder
	for _, r := range artifactType {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "handoff_note"
	}
	return out
}

func sessionRelativePath(sessionDir, absPath string) string {
	sessionDir = strings.TrimSpace(sessionDir)
	absPath = strings.TrimSpace(absPath)
	if sessionDir == "" || absPath == "" {
		return ""
	}
	rel, err := filepath.Rel(sessionDir, absPath)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// persistSubAgentArtifact writes one subagent artifact and returns its stable
// identity plus the size and SHA-256 of the bytes actually written. The digest
// is computed from the in-memory body before the write, so callers that need a
// content-addressed ArtifactRef never have to stat and re-read the file they
// just wrote.
func persistSubAgentArtifact(sessionDir, agentID, baseID, artifactType, title, body string) (artifactID, artifactRelPath string, sizeBytes int64, sha256Hex string, err error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", "", 0, "", nil
	}
	return writeSubAgentArtifact(sessionDir, agentID, baseID, artifactType, title, body+"\n")
}

// persistSubAgentArtifactExact writes the body byte-for-byte (after the title
// header) instead of trimming it. Rejection snapshots use it so trailing
// whitespace in the model's submitted arguments survives alongside the
// manifest that hashes those exact bytes.
func persistSubAgentArtifactExact(sessionDir, agentID, baseID, artifactType, title, body string) (artifactID, artifactRelPath string, sizeBytes int64, sha256Hex string, err error) {
	if body == "" {
		return "", "", 0, "", nil
	}
	return writeSubAgentArtifact(sessionDir, agentID, baseID, artifactType, title, body)
}

func writeSubAgentArtifact(sessionDir, agentID, baseID, artifactType, title, body string) (artifactID, artifactRelPath string, sizeBytes int64, sha256Hex string, err error) {
	sessionDir = strings.TrimSpace(sessionDir)
	agentID = strings.TrimSpace(agentID)
	baseID = strings.TrimSpace(baseID)
	artifactType = sanitizeArtifactType(artifactType)
	if sessionDir == "" || agentID == "" || baseID == "" || body == "" {
		return "", "", 0, "", nil
	}
	dir := filepath.Join(sessionDir, "artifacts", "subagents", agentID)
	artifactID = fmt.Sprintf("%s-%s", baseID, artifactType)
	path := filepath.Join(dir, artifactID+".md")
	var b strings.Builder
	if strings.TrimSpace(title) != "" {
		b.WriteString("# ")
		b.WriteString(strings.TrimSpace(title))
		b.WriteString("\n\n")
	}
	b.WriteString(body)
	data := []byte(b.String())
	sum := sha256.Sum256(data)
	if err := privatefs.WriteFile(sessionDir, path, data); err != nil {
		return "", "", 0, "", err
	}
	return artifactID, sessionRelativePath(sessionDir, path), int64(len(data)), hex.EncodeToString(sum[:]), nil
}
