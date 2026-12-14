package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/keakon/chord/internal/tooloutput"
)

func TestReadArtifactBytePagesLargeSingleLine(t *testing.T) {
	dir := t.TempDir()
	payload := strings.Repeat("x", 120*1024)
	rel := filepath.ToSlash(filepath.Join("artifacts", "results", "large.json"))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	content := `{"value":"` + payload + `"}` + "\n"
	if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	ctx := WithSessionDir(context.Background(), dir)

	firstOut, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
		"path": rel, "byte_offset": 0, "byte_limit": artifactBytePageDefault, "expected_sha256": digest,
	}))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	header, body, ok := strings.Cut(firstOut, "\n")
	if !ok {
		t.Fatalf("first page missing body: %q", firstOut)
	}
	if !strings.Contains(header, "ARTIFACT_RESULT bytes=0-") || !strings.Contains(header, fmt.Sprintf("total_bytes=%d", len(content))) ||
		!strings.Contains(header, "sha256="+digest) || !strings.Contains(header, "more=true next_byte_offset=") {
		t.Fatalf("first header = %q", header)
	}
	if len(strings.TrimSuffix(body, "\n")) != artifactBytePageDefault || !strings.HasPrefix(content, strings.TrimSuffix(body, "\n")) {
		t.Fatalf("first page body len = %d, want the declared prefix", len(strings.TrimSuffix(body, "\n")))
	}

	lastOffset := len(content) - 1024
	lastOut, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
		"path": rel, "byte_offset": lastOffset, "byte_limit": 2048, "expected_sha256": digest,
	}))
	if err != nil {
		t.Fatalf("last page: %v", err)
	}
	lastHeader, lastBody, _ := strings.Cut(lastOut, "\n")
	if strings.Contains(lastHeader, "more=true") || !strings.HasSuffix(content, strings.TrimSuffix(lastBody, "\n")) {
		t.Fatalf("last page header=%q bodyTail=%q", lastHeader, strings.TrimSuffix(lastBody, "\n"))
	}

	if _, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"path": rel, "byte_offset": 0, "byte_limit": 1024, "expected_sha256": strings.Repeat("0", 64)})); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("error = %v, want digest mismatch checked against the whole file", err)
	}
	if _, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"path": rel, "byte_offset": 0, "offset": 1})); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("error = %v, want byte and line paging rejected together", err)
	}
}

func TestReadArtifactBytePagesImmutableResultTail(t *testing.T) {
	dir := t.TempDir()
	payload := strings.Repeat("y", 70*1024)
	ref, _, err := SaveImmutableResult(dir, "type/large", json.RawMessage(`{"value":"`+payload+`"}`))
	if err != nil {
		t.Fatalf("SaveImmutableResult: %v", err)
	}
	ctx := WithSessionDir(context.Background(), dir)
	var assembled []byte
	for offset := 0; ; {
		out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
			"path": ref.RelPath, "byte_offset": offset, "byte_limit": artifactBytePageDefault, "expected_sha256": ref.SHA256,
		}))
		if err != nil {
			t.Fatalf("byte page at %d: %v", offset, err)
		}
		header, body, _ := strings.Cut(out, "\n")
		chunk := strings.TrimSuffix(body, "\n")
		assembled = append(assembled, chunk...)
		if !strings.Contains(header, "more=true next_byte_offset=") {
			break
		}
		var next int
		if _, err := fmt.Sscanf(header[strings.Index(header, "next_byte_offset="):], "next_byte_offset=%d", &next); err != nil {
			t.Fatalf("parse next offset from %q: %v", header, err)
		}
		if next <= offset {
			t.Fatalf("next offset %d did not advance from %d", next, offset)
		}
		offset = next
	}
	sum := sha256.Sum256(assembled)
	if hex.EncodeToString(sum[:]) != ref.SHA256 || int64(len(assembled)) != ref.SizeBytes {
		t.Fatalf("assembled result = %d bytes sha256=%s, want %d bytes %s", len(assembled), hex.EncodeToString(sum[:]), ref.SizeBytes, ref.SHA256)
	}
	if !strings.Contains(string(assembled), payload) {
		t.Fatal("assembled byte pages did not recover the full single-line result")
	}
}

func TestReadArtifactBytePagesKeepUTF8RunesWhole(t *testing.T) {
	dir := t.TempDir()
	payload := strings.Repeat("中", 40*1024)
	ref, _, err := SaveImmutableResult(dir, "type/large-utf8", json.RawMessage(`{"value":"`+payload+`"}`))
	if err != nil {
		t.Fatalf("SaveImmutableResult: %v", err)
	}
	ctx := WithSessionDir(context.Background(), dir)
	var assembled []byte
	for offset := 0; ; {
		out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
			"path": ref.RelPath, "byte_offset": offset, "byte_limit": artifactBytePageDefault, "expected_sha256": ref.SHA256,
		}))
		if err != nil {
			t.Fatalf("byte page at %d: %v", offset, err)
		}
		header, body, _ := strings.Cut(out, "\n")
		chunk := strings.TrimSuffix(body, "\n")
		if !utf8.ValidString(chunk) {
			t.Fatalf("page at %d split a UTF-8 rune: %q", offset, chunk)
		}
		assembled = append(assembled, chunk...)
		if !strings.Contains(header, "more=true next_byte_offset=") {
			break
		}
		var next int
		if _, err := fmt.Sscanf(header[strings.Index(header, "next_byte_offset="):], "next_byte_offset=%d", &next); err != nil {
			t.Fatalf("parse next offset from %q: %v", header, err)
		}
		if next <= offset {
			t.Fatalf("next offset %d did not advance from %d", next, offset)
		}
		offset = next
	}
	sum := sha256.Sum256(assembled)
	if hex.EncodeToString(sum[:]) != ref.SHA256 || int64(len(assembled)) != ref.SizeBytes {
		t.Fatalf("assembled result = %d bytes sha256=%s, want %d bytes %s", len(assembled), hex.EncodeToString(sum[:]), ref.SizeBytes, ref.SHA256)
	}
	if !strings.Contains(string(assembled), payload) {
		t.Fatal("assembled byte pages did not recover the full multi-byte result")
	}
}

func TestReadArtifactBytePageRequiresRuneBoundary(t *testing.T) {
	dir := t.TempDir()
	rel := filepath.ToSlash(filepath.Join("artifacts", "reports", "utf8.txt"))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("中b"), 0o600); err != nil {
		t.Fatal(err)
	}

	offset, limit := 0, 1
	page, err := readArtifactBytePage(abs, &offset, &limit)
	if err != nil {
		t.Fatalf("limit=1 page: %v", err)
	}
	if got := page.Lines[0]; got != "中" || !utf8.ValidString(got) {
		t.Fatalf("limit=1 page = %q, want the complete first rune", got)
	}
	if page.ByteEnd != 3 || !page.HasMore {
		t.Fatalf("page end=%d hasMore=%v, want 3 and a remaining page", page.ByteEnd, page.HasMore)
	}

	midRune := 1
	if _, err := readArtifactBytePage(abs, &midRune, &limit); err == nil || !strings.Contains(err.Error(), "rune-boundary") {
		t.Fatalf("mid-rune offset error = %v, want an explicit rune-boundary rejection", err)
	}

	var assembled []byte
	for offset := 0; ; {
		page, err := readArtifactBytePage(abs, &offset, &limit)
		if err != nil {
			t.Fatalf("sequential page at %d: %v", offset, err)
		}
		chunk := page.Lines[0]
		if !utf8.ValidString(chunk) {
			t.Fatalf("sequential page at %d is not valid UTF-8: %q", offset, chunk)
		}
		assembled = append(assembled, chunk...)
		if !page.HasMore {
			break
		}
		if page.ByteEnd <= int64(offset) {
			t.Fatalf("page at %d did not advance (end=%d)", offset, page.ByteEnd)
		}
		offset = int(page.ByteEnd)
	}
	if string(assembled) != "中b" {
		t.Fatalf("assembled = %q, want the original content", assembled)
	}

	truncated := filepath.Join(dir, "artifacts", "reports", "truncated.txt")
	if err := os.WriteFile(truncated, []byte{0xE4, 0xB8}, 0o600); err != nil {
		t.Fatal(err)
	}
	zero, ten := 0, 10
	if _, err := readArtifactBytePage(truncated, &zero, &ten); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
		t.Fatalf("truncated-rune error = %v, want an explicit invalid-UTF-8 rejection", err)
	}
}

func TestReadArtifactPagesAndReportsDigest(t *testing.T) {
	dir := t.TempDir()
	rel := filepath.ToSlash(filepath.Join("artifacts", "reports", "report.txt"))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "one\ntwo\nthree\nfour\n"
	if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	out, err := (ReadArtifactTool{}).Execute(WithSessionDir(context.Background(), dir), mustMarshal(t, map[string]any{
		"path": rel, "offset": 2, "limit": 2, "expected_sha256": digest,
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.HasPrefix(out, "ARTIFACT_RESULT lines=2-3 total=4 sha256="+digest) || !strings.HasSuffix(out, "two\nthree\n") {
		t.Fatalf("output = %q", out)
	}
}

// A pathless read_artifact call must point the model at the mailbox or
// handoff that referenced the artifact instead of leaving it to guess a
// session path. The check runs after the session-dir requirement and the
// path/rel_path fallback, so it only fires when both spellings are blank.
func TestReadArtifactMissingPathGuidance(t *testing.T) {
	// The session-dir requirement is checked first: without a session even an
	// empty call reports the missing session, not the missing path.
	if out, err := (ReadArtifactTool{}).Execute(context.Background(), json.RawMessage(`{}`)); err == nil || err.Error() != "session directory is unavailable" {
		t.Fatalf("no-session Execute = %q, %v; want the session-dir rejection first", out, err)
	} else if out != "" {
		t.Fatalf("no-session output = %q, want empty", out)
	}
	const want = "artifact path is required. Copy the exact, complete session-relative path from the mailbox or handoff into path or rel_path. Do not guess the path"
	dir := t.TempDir()
	ctx := WithSessionDir(context.Background(), dir)
	for name, raw := range map[string]string{
		"empty_object":   `{}`,
		"empty_path":     `{"path":""}`,
		"blank_rel_path": `{"rel_path":"   "}`,
		"blank_both":     `{"path":" ","rel_path":"  "}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := (ReadArtifactTool{}).Execute(ctx, json.RawMessage(raw))
			if err == nil || err.Error() != want {
				t.Fatalf("Execute(%s) error = %v, want the exact missing-path guidance", raw, err)
			}
			if out != "" {
				t.Fatalf("Execute(%s) output = %q, want empty", raw, out)
			}
		})
	}

	// An existing artifact stays readable through rel_path alone and through a
	// blank path with a valid rel_path.
	rel := filepath.ToSlash(filepath.Join("artifacts", "reports", "report.md"))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"rel_path_only": `{"rel_path":"` + rel + `"}`,
		"blank_path":    `{"path":"   ","rel_path":"` + rel + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := (ReadArtifactTool{}).Execute(ctx, json.RawMessage(raw))
			if err != nil || !strings.Contains(out, "body") {
				t.Fatalf("Execute(%s) = %q, %v; want the artifact body", raw, out, err)
			}
		})
	}

	// A non-empty path keeps priority: an escaping path fails as an escape
	// even when rel_path would resolve, instead of being reported as missing.
	out, err := (ReadArtifactTool{}).Execute(ctx, json.RawMessage(`{"path":"../outside.md","rel_path":"`+rel+`"}`))
	if err == nil || !strings.Contains(err.Error(), "escapes session directory") {
		t.Fatalf("Execute = %q, %v; want the escaping path rejected", out, err)
	}
}

// TestSaveImmutableResultEnforcesStoreCeiling pins the size ceiling that
// canonicalResultObject applies on behalf of the immutable result store, and
// that a rejected result leaves nothing behind.
func TestSaveImmutableResultEnforcesStoreCeiling(t *testing.T) {
	dir := t.TempDir()
	oversized := json.RawMessage(`{"value":"` + strings.Repeat("x", maxImmutableResultBytes) + `"}`)
	if _, _, err := SaveImmutableResult(dir, "sample/report", oversized); err == nil ||
		!strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("err = %v, want the oversized result rejected", err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "artifacts", "results")); err == nil && len(entries) > 0 {
		t.Fatalf("rejected result wrote %d file(s)", len(entries))
	}
	if _, _, err := SaveImmutableResult(dir, "sample/report", json.RawMessage(`{"value":"small"}`)); err != nil {
		t.Fatalf("SaveImmutableResult: %v", err)
	}
}

func TestReadArtifactRejectsChangedSnapshotDigest(t *testing.T) {
	dir := t.TempDir()
	ctx := WithSessionDir(context.Background(), dir)
	out, err := (SaveArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"filename": "report.md", "content": "old", "mode": "create"}))
	if err != nil {
		t.Fatal(err)
	}
	var old ArtifactRef
	if err := json.Unmarshal([]byte(out), &old); err != nil {
		t.Fatal(err)
	}
	if old.SHA256 == "" {
		t.Fatal("artifact ref missing SHA-256")
	}
	if _, err := (SaveArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"filename": "report.md", "content": "new", "mode": "overwrite"})); err != nil {
		t.Fatal(err)
	}
	if _, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"path": old.RelPath, "expected_sha256": old.SHA256})); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("error = %v", err)
	}
}

func TestReadArtifactBoundsHugeSingleLine(t *testing.T) {
	dir := t.TempDir()
	rel := filepath.ToSlash(filepath.Join("artifacts", "huge.txt"))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(strings.Repeat("x", tooloutput.MaxOutputBytes*4)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := (ReadArtifactTool{}).Execute(WithSessionDir(context.Background(), dir), mustMarshal(t, map[string]any{"path": rel}))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > tooloutput.MaxOutputBytes+256 || !strings.Contains(out, "truncated=budget") {
		t.Fatalf("bounded output len=%d header=%q", len(out), strings.SplitN(out, "\n", 2)[0])
	}
}

func TestReadArtifactKeepsOversizedRequestedLineBeforeLaterLines(t *testing.T) {
	dir := t.TempDir()
	rel := filepath.ToSlash(filepath.Join("artifacts", "oversized-first-line.txt"))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	firstLine := strings.Repeat("x", tooloutput.MaxOutputBytes*2)
	if err := os.WriteFile(abs, []byte(firstLine+"\nsecond\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := (ReadArtifactTool{}).Execute(WithSessionDir(context.Background(), dir), mustMarshal(t, map[string]any{"path": rel}))
	if err != nil {
		t.Fatal(err)
	}
	header, body, _ := strings.Cut(out, "\n")
	if !strings.Contains(header, "lines=1-1 total=2") || !strings.Contains(header, "truncated=budget") {
		t.Fatalf("header = %q", header)
	}
	if body == "" || strings.Contains(body, "second") || !strings.HasPrefix(firstLine, strings.TrimSuffix(body, "\n")) {
		t.Fatalf("returned body does not contain only the first-line prefix: %q", body)
	}

	// Offset is 1-based: page 2 starts at line 2, the second line.
	offset, limit := 2, 1
	page, err := readArtifactPage(abs, &offset, &limit)
	if err != nil {
		t.Fatal(err)
	}
	if page.StartLine != 2 || page.EndLine != 2 || page.TotalLines != 2 || page.Truncated || len(page.Lines) != 1 || page.Lines[0] != "second" {
		t.Fatalf("second page = %#v", page)
	}
}

func TestReadArtifactRejectsSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior is platform-specific")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifactDir := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(artifactDir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	_, err := (ReadArtifactTool{}).Execute(WithSessionDir(context.Background(), dir), mustMarshal(t, map[string]any{"path": "artifacts/link.txt"}))
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("error = %v", err)
	}
}

func TestReadArtifactRejectsSymlinkArtifactsRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior is platform-specific")
	}
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "artifacts")); err != nil {
		t.Fatal(err)
	}
	_, err := (ReadArtifactTool{}).Execute(WithSessionDir(context.Background(), dir), mustMarshal(t, map[string]any{"path": "artifacts/secret.txt"}))
	if err == nil || !strings.Contains(err.Error(), "must not be a symbolic link") {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateArtifactRefsChecksSnapshotMetadata(t *testing.T) {
	dir := t.TempDir()
	ctx := WithSessionDir(context.Background(), dir)
	out, err := (SaveArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"filename": "report.md", "content": "body"}))
	if err != nil {
		t.Fatal(err)
	}
	var ref ArtifactRef
	if err := json.Unmarshal([]byte(out), &ref); err != nil {
		t.Fatal(err)
	}
	validated, err := ValidateArtifactRefs(dir, []ArtifactRef{ref})
	if err != nil || len(validated) != 1 || validated[0].SHA256 != ref.SHA256 {
		t.Fatalf("validated = %#v error=%v", validated, err)
	}
	ref.SizeBytes++
	if _, err := ValidateArtifactRefs(dir, []ArtifactRef{ref}); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("error = %v", err)
	}
}

func TestSaveArtifactResultModeStoresImmutableResultRef(t *testing.T) {
	dir := t.TempDir()
	ctx := WithSessionDir(context.Background(), dir)
	args := mustMarshal(t, map[string]any{"result_type": "application/vnd.test+json", "result": map[string]any{"b": 2, "a": 1}})
	firstOut, err := (SaveArtifactTool{}).Execute(ctx, args)
	if err != nil {
		t.Fatalf("Execute first: %v", err)
	}
	var ref ResultRef
	if err := json.Unmarshal([]byte(firstOut), &ref); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ref.ID, "sha256-") || ref.SHA256 == "" || ref.ResultType != "application/vnd.test+json" || !strings.HasPrefix(ref.RelPath, "artifacts/results/") || ref.SizeBytes == 0 {
		t.Fatalf("ref = %#v", ref)
	}
	if ref.ID != resultRefID(ref.ResultType, ref.SHA256) {
		t.Fatalf("ref id %q does not match result_type and sha256", ref.ID)
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(ref.RelPath)))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"a\":1,\"b\":2}\n" {
		t.Fatalf("canonical result = %q", data)
	}
	// Same result_type and content reuse the same immutable object.
	secondOut, err := (SaveArtifactTool{}).Execute(ctx, args)
	if err != nil {
		t.Fatalf("Execute second: %v", err)
	}
	if secondOut != firstOut {
		t.Fatalf("idempotent refs differ: %s != %s", firstOut, secondOut)
	}
}

func TestSaveArtifactResultModeRejectsNonObjectResult(t *testing.T) {
	ctx := WithSessionDir(context.Background(), t.TempDir())
	for _, raw := range []string{
		`{"result_type":"test","result":[1,2]}`,
		`{"result_type":"test","result":"text"}`,
		`{"result_type":"test","result":null}`,
	} {
		if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "must be a JSON object") {
			t.Fatalf("input %s error = %v", raw, err)
		}
	}
}

func TestSaveArtifactResultModeIdentityIncludesResultType(t *testing.T) {
	dir := t.TempDir()
	ctx := WithSessionDir(context.Background(), dir)
	first, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{"result_type":"type/a","result":{"value":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{"result_type":"type/b","result":{"value":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("different result types produced same ref: %s", first)
	}
}

func TestSaveArtifactRequiresOneArgumentGroup(t *testing.T) {
	ctx := WithSessionDir(context.Background(), t.TempDir())
	if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "filename and content are required") {
		t.Fatalf("empty args error = %v", err)
	}
	if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{"filename":"report.md"}`)); err == nil || !strings.Contains(err.Error(), "content is required") {
		t.Fatalf("missing content error = %v", err)
	}
	if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{"content":"body"}`)); err == nil || !strings.Contains(err.Error(), "filename is required") {
		t.Fatalf("missing filename error = %v", err)
	}
}

func TestSaveArtifactResultModeRequiresResultTypeAndResultPair(t *testing.T) {
	ctx := WithSessionDir(context.Background(), t.TempDir())
	if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{"result_type":"type/test"}`)); err == nil || !strings.Contains(err.Error(), "result is required when result_type is provided") {
		t.Fatalf("missing result error = %v", err)
	}
	if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(`{"result":{"value":1}}`)); err == nil || !strings.Contains(err.Error(), "result_type is required when result is provided") {
		t.Fatalf("missing result_type error = %v", err)
	}
}

func TestSaveArtifactResultModeRejectsFileGroupMix(t *testing.T) {
	ctx := WithSessionDir(context.Background(), t.TempDir())
	for _, raw := range []string{
		`{"result_type":"type/test","result":{"value":1},"filename":"report.md","content":"body"}`,
		`{"result_type":"type/test","result":{"value":1},"filename":"report.md","content":"body","mode":"create"}`,
		`{"result_type":"type/test","result":{"value":1},"mode":"overwrite"}`,
	} {
		if _, err := (SaveArtifactTool{}).Execute(ctx, json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "cannot be combined with filename, content, or mode") {
			t.Fatalf("input %s error = %v", raw, err)
		}
	}
}

func TestValidateResultRefRejectsTamperedIdentity(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	ref.ID = "sha256-" + strings.Repeat("0", 64)
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil || !strings.Contains(err.Error(), "id does not match") {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateResultRefRejectsNonCanonicalArtifactPath(t *testing.T) {
	dir := t.TempDir()
	ref, canonical, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	mutablePath := filepath.Join(dir, "artifacts", "mutable.json")
	if err := os.WriteFile(mutablePath, append(canonical, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	ref.RelPath = "artifacts/results/../mutable.json"
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil || !strings.Contains(err.Error(), "rel_path does not match id") {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateArtifactRefsMissingFileIsRepairable(t *testing.T) {
	_, err := ValidateArtifactRefs(t.TempDir(), []ArtifactRef{{RelPath: "artifacts/reports/missing.md"}})
	if err == nil {
		t.Fatal("missing artifact validated successfully")
	}
	if errors.Is(err, ErrResultStoreIO) {
		t.Fatalf("missing caller artifact = %v, want a repairable error, not store I/O", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing-file cause preserved", err)
	}
}

func TestValidateResultRefMissingFileIsRepairable(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(ref.RelPath))); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil {
		t.Fatal("missing result ref validated successfully")
	} else if errors.Is(err, ErrResultStoreIO) {
		t.Fatalf("missing result ref = %v, want a repairable error", err)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing-file cause preserved", err)
	}
}

func TestValidateResultRefCallerSizeMismatchIsRepairable(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	ref.SizeBytes++
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil {
		t.Fatal("size-mismatched result ref validated successfully")
	} else if errors.Is(err, ErrResultStoreIO) {
		t.Fatalf("caller-supplied size mismatch = %v, want a repairable error", err)
	} else if !strings.Contains(err.Error(), "size_bytes mismatch") {
		t.Fatalf("error = %v, want the size mismatch detail", err)
	}
}

func TestValidateResultRefEscapingSymlinkIsStoreIntegrity(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.FromSlash(ref.RelPath))
	outside := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(outside, []byte(`{"value":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil {
		t.Fatal("escaping symlink result ref validated successfully")
	} else if !errors.Is(err, ErrResultStoreIO) {
		t.Fatalf("escaping symlink result ref = %v, want ErrResultStoreIO", err)
	}
}

func TestValidateResultRefDirectoryIsStoreIntegrity(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.FromSlash(ref.RelPath))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil {
		t.Fatal("directory result ref validated successfully")
	} else if !errors.Is(err, ErrResultStoreIO) {
		t.Fatalf("directory result ref = %v, want ErrResultStoreIO", err)
	}
}

func TestValidateResultRefCorruptContentIsStoreIntegrity(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":"original"}`))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.FromSlash(ref.RelPath))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), "original", "modified", 1)
	if len(tampered) != len(data) {
		t.Fatalf("tampered content length = %d, want %d", len(tampered), len(data))
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateResultRef(dir, ref, "type/test"); err == nil {
		t.Fatal("corrupt result content validated successfully")
	} else if !errors.Is(err, ErrResultStoreIO) {
		t.Fatalf("corrupt result content = %v, want ErrResultStoreIO", err)
	}
}
