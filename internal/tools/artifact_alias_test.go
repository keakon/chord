package tools

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadArtifactRequestBoundArtifactRefAlias(t *testing.T) {
	projectSessionsDir := filepath.Join(t.TempDir(), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	artifactPath := filepath.Join(sessionDir, "artifacts", "subagents", "worker", "task", "report.md")
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "sample report\n"
	if err := os.WriteFile(artifactPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := ArtifactRef{
		ID:      "report",
		Type:    "research_report",
		RelPath: "artifacts/subagents/worker/task/report.md",
		SHA256:  fmt.Sprintf("%x", sha256.Sum256([]byte(content))),
	}
	aliases, err := BuildArtifactRefAliasMap(projectSessionsDir, sessionDir, []ArtifactRef{ref})
	if err != nil {
		t.Fatal(err)
	}
	alias, _, err := ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
	if err != nil {
		t.Fatal(err)
	}
	if aliases[alias].Ref.RelPath != ref.RelPath {
		t.Fatalf("alias binding = %+v, want %q", aliases[alias], ref.RelPath)
	}
	ctx := WithArtifactRefAliases(artifactTestContext(context.Background(), sessionDir), aliases)
	output, err := (ReadArtifactTool{}).Execute(ctx, []byte(`{"artifact_id":"`+alias+`"}`))
	if err != nil {
		t.Fatalf("read request-bound alias: %v", err)
	}
	if !strings.HasSuffix(output, content) || strings.Contains(output, artifactPath) {
		t.Fatalf("output = %q, want artifact content without absolute path", output)
	}

	unknownOutput, unknownErr := (ReadArtifactTool{}).Execute(artifactTestContext(context.Background(), sessionDir), []byte(`{"artifact_id":"`+alias+`"}`))
	if unknownErr == nil || !strings.Contains(unknownErr.Error(), "unknown artifact_id alias") || unknownOutput != "" {
		t.Fatalf("unbound alias read = %q, %v; want fail-closed unknown alias", unknownOutput, unknownErr)
	}

	otherSessionsDir := filepath.Join(t.TempDir(), "sessions")
	otherSessionDir := filepath.Join(otherSessionsDir, "session-1")
	if err := os.MkdirAll(otherSessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveArtifactRefAlias(otherSessionsDir, otherSessionDir, alias, aliases); err == nil {
		t.Fatal("alias resolved under a different project/session identity")
	}
}

func TestArtifactRefAliasChangesWithStructuredIdentity(t *testing.T) {
	projectSessionsDir := filepath.Join(t.TempDir(), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ref := ArtifactRef{ID: "report", Type: "research_report", RelPath: "artifacts/report.md", SHA256: strings.Repeat("a", 64)}
	first, _, err := ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
	if err != nil {
		t.Fatal(err)
	}
	ref.SHA256 = strings.Repeat("b", 64)
	second, _, err := ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("different structured ArtifactRef versions have same alias %q", first)
	}
}
