package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
)

type ArtifactRefAliasBinding struct {
	SessionIdentity string
	Ref             ArtifactRef
}

type ArtifactRefAliasMap map[string]ArtifactRefAliasBinding

type artifactRefAliasIdentity struct {
	ProjectSessionsDir string `json:"project_sessions_dir"`
	SessionID          string `json:"session_id"`
	RelPath            string `json:"rel_path"`
	ID                 string `json:"id"`
	Type               string `json:"type"`
	SHA256             string `json:"sha256"`
}

func ArtifactRefAlias(projectSessionsDir, sessionDir string, ref ArtifactRef) (string, ArtifactRefAliasBinding, error) {
	ref = NormalizeArtifactRef(ref)
	if !strings.HasPrefix(ref.RelPath, "artifacts/") || !IsCanonicalArtifactPath(ref.RelPath) {
		return "", ArtifactRefAliasBinding{}, fmt.Errorf("artifact ref path is not an aliasable session artifact")
	}
	identity, identityFields, err := artifactRefSessionIdentity(projectSessionsDir, sessionDir)
	if err != nil {
		return "", ArtifactRefAliasBinding{}, err
	}
	encoded, err := jsonx.Marshal(artifactRefAliasIdentity{
		ProjectSessionsDir: identityFields.ProjectSessionsDir,
		SessionID:          identityFields.SessionID,
		RelPath:            ref.RelPath,
		ID:                 ref.ID,
		Type:               ref.Type,
		SHA256:             ref.SHA256,
	})
	if err != nil {
		return "", ArtifactRefAliasBinding{}, fmt.Errorf("marshal artifact ref alias identity: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return "art-" + hex.EncodeToString(sum[:16]), ArtifactRefAliasBinding{
		SessionIdentity: identity,
		Ref:             ref,
	}, nil
}

func BuildArtifactRefAliasMap(projectSessionsDir, sessionDir string, refs []ArtifactRef) (ArtifactRefAliasMap, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	aliases := make(ArtifactRefAliasMap, len(refs))
	for _, ref := range refs {
		alias, binding, err := ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
		if err != nil {
			continue
		}
		if existing, ok := aliases[alias]; ok {
			if !sameArtifactRefAliasBinding(existing, binding) {
				return nil, fmt.Errorf("artifact alias collision")
			}
			continue
		}
		aliases[alias] = binding
	}
	return aliases, nil
}

func CloneArtifactRefAliasMap(aliases ArtifactRefAliasMap) ArtifactRefAliasMap {
	if len(aliases) == 0 {
		return nil
	}
	clone := make(ArtifactRefAliasMap, len(aliases))
	for alias, binding := range aliases {
		clone[alias] = binding
	}
	return clone
}

func ResolveArtifactRefAlias(projectSessionsDir, sessionDir, alias string, aliases ArtifactRefAliasMap) (ArtifactRef, error) {
	binding, ok := aliases[strings.TrimSpace(alias)]
	if !ok {
		return ArtifactRef{}, fmt.Errorf("unknown artifact_id alias")
	}
	expectedIdentity, _, err := artifactRefSessionIdentity(projectSessionsDir, sessionDir)
	if err != nil {
		return ArtifactRef{}, err
	}
	if binding.SessionIdentity != expectedIdentity {
		return ArtifactRef{}, fmt.Errorf("artifact_id alias belongs to a different session")
	}
	expectedAlias, expectedBinding, err := ArtifactRefAlias(projectSessionsDir, sessionDir, binding.Ref)
	if err != nil {
		return ArtifactRef{}, err
	}
	if expectedAlias != strings.TrimSpace(alias) || !sameArtifactRefAliasBinding(binding, expectedBinding) {
		return ArtifactRef{}, fmt.Errorf("artifact_id alias binding does not match the active session")
	}
	return binding.Ref, nil
}

func artifactRefSessionIdentity(projectSessionsDir, sessionDir string) (string, artifactRefAliasIdentity, error) {
	parent, err := canonicalArtifactDirectory(projectSessionsDir)
	if err != nil {
		return "", artifactRefAliasIdentity{}, fmt.Errorf("configured project sessions directory is unavailable: %w", err)
	}
	session, err := canonicalArtifactDirectory(sessionDir)
	if err != nil {
		return "", artifactRefAliasIdentity{}, fmt.Errorf("session directory is unavailable: %w", err)
	}
	sessionID := filepath.Base(session)
	if !validArtifactSessionID(sessionID) || session != filepath.Join(parent, sessionID) {
		return "", artifactRefAliasIdentity{}, fmt.Errorf("session directory is not a direct child of the configured project sessions directory")
	}
	return parent + "\x00" + sessionID, artifactRefAliasIdentity{
		ProjectSessionsDir: parent,
		SessionID:          sessionID,
	}, nil
}

func canonicalArtifactDirectory(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("path is empty")
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(canonical), nil
}

func sameArtifactRefAliasBinding(left, right ArtifactRefAliasBinding) bool {
	leftRef := NormalizeArtifactRef(left.Ref)
	rightRef := NormalizeArtifactRef(right.Ref)
	return left.SessionIdentity == right.SessionIdentity &&
		leftRef.RelPath == rightRef.RelPath &&
		leftRef.ID == rightRef.ID &&
		leftRef.Type == rightRef.Type &&
		leftRef.SHA256 == rightRef.SHA256
}
