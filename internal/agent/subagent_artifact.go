package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/tools"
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

// persistSubAgentArtifact writes one runtime-authored text artifact and
// returns its reference, including the artifact id readers use. The digest and
// size come from the bytes written, so callers never stat the file again.
func persistSubAgentArtifact(ctx context.Context, sessionDir, agentID, baseID, artifactType, title, body string) (tools.ArtifactRef, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return tools.ArtifactRef{}, nil
	}
	return writeSubAgentArtifact(ctx, sessionDir, agentID, baseID, artifactType, title, body+"\n")
}

// persistSubAgentArtifactExact writes the body byte-for-byte (after the title
// header) instead of trimming it. Rejection snapshots use it so trailing
// whitespace in the model's submitted arguments survives alongside the
// manifest that hashes those exact bytes.
func persistSubAgentArtifactExact(ctx context.Context, sessionDir, agentID, baseID, artifactType, title, body string) (tools.ArtifactRef, error) {
	if body == "" {
		return tools.ArtifactRef{}, nil
	}
	return writeSubAgentArtifact(ctx, sessionDir, agentID, baseID, artifactType, title, body)
}

func writeSubAgentArtifact(ctx context.Context, sessionDir, agentID, baseID, artifactType, title, body string) (tools.ArtifactRef, error) {
	sessionDir = strings.TrimSpace(sessionDir)
	agentID = strings.TrimSpace(agentID)
	baseID = strings.TrimSpace(baseID)
	artifactType = sanitizeArtifactType(artifactType)
	if sessionDir == "" || agentID == "" || baseID == "" || body == "" {
		return tools.ArtifactRef{}, nil
	}
	name := fmt.Sprintf("%s-%s", baseID, artifactType)
	path := filepath.Join(sessionDir, "artifacts", "subagents", agentID, name+".md")
	var b strings.Builder
	if strings.TrimSpace(title) != "" {
		b.WriteString("# ")
		b.WriteString(strings.TrimSpace(title))
		b.WriteString("\n\n")
	}
	b.WriteString(body)
	data := []byte(b.String())
	sum := sha256.Sum256(data)
	artifactID, err := tools.AllocateArtifactID(ctx, sessionDir)
	if err != nil {
		return tools.ArtifactRef{}, err
	}
	if err := privatefs.WriteFile(sessionDir, path, data); err != nil {
		return tools.ArtifactRef{}, err
	}
	relPath := sessionRelativePath(sessionDir, path)
	return tools.ArtifactRef{
		ArtifactID: artifactID,
		ID:         name,
		Type:       artifactType,
		RelPath:    relPath,
		Path:       relPath,
		SizeBytes:  int64(len(data)),
		SHA256:     hex.EncodeToString(sum[:]),
	}, nil
}
