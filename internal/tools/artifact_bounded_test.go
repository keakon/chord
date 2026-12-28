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
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tooloutput"
)

func artifactTestContext(ctx context.Context, sessionDir string) context.Context {
	return WithProjectSessionsDir(WithSessionDir(ctx, sessionDir), filepath.Dir(sessionDir))
}

func testResolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func allocateTestArtifactID(t *testing.T, sessionDir string) string {
	t.Helper()
	id, err := AllocateArtifactID(t.Context(), sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func saveIssuedResult(t *testing.T, sessionDir, resultType string, raw json.RawMessage) ResultRef {
	t.Helper()
	ref, _, err := SaveImmutableResult(sessionDir, resultType, raw)
	if err != nil {
		t.Fatal(err)
	}
	ref.ArtifactID = allocateTestArtifactID(t, sessionDir)
	return ref
}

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
	ctx := artifactTestContext(context.Background(), dir)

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
	ctx := artifactTestContext(context.Background(), dir)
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
	ctx := artifactTestContext(context.Background(), dir)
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
	out, err := (ReadArtifactTool{}).Execute(artifactTestContext(context.Background(), dir), mustMarshal(t, map[string]any{
		"path": rel, "offset": 2, "limit": 2, "expected_sha256": digest,
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.HasPrefix(out, "ARTIFACT_RESULT lines=2-3 total=4 sha256="+digest) || !strings.HasSuffix(out, "two\nthree\n") {
		t.Fatalf("output = %q", out)
	}
}

func TestReadArtifactResultRefByID(t *testing.T) {
	dir := t.TempDir()
	content := `{"value":"` + strings.Repeat("x", 512) + `"}`
	ref := saveIssuedResult(t, dir, "type/report", json.RawMessage(content))
	ctx := WithArtifactIDs(
		artifactTestContext(context.Background(), dir),
		BuildArtifactIDMap([]ArtifactRef{ArtifactRefFromResult(ref)}),
	)
	args := mustMarshal(t, map[string]any{
		"artifact_id": ref.ArtifactID, "byte_offset": 0, "byte_limit": 128,
	})
	first, err := (ReadArtifactTool{}).Execute(ctx, args)
	if err != nil {
		t.Fatalf("read first page by artifact_id: %v", err)
	}
	header, _, ok := strings.Cut(first, "\n")
	if !ok || !strings.HasPrefix(header, "ARTIFACT_RESULT artifact_id="+ref.ArtifactID+" result_type="+ref.ResultType+" ") ||
		!strings.Contains(header, "bytes=0-") || !strings.Contains(header, "more=true next_byte_offset=") ||
		strings.Contains(header, ref.RelPath) || strings.Contains(header, ref.ID) {
		t.Fatalf("first page header = %q", header)
	}
	_, offsetText, ok := strings.Cut(header, "next_byte_offset=")
	if !ok {
		t.Fatalf("first page omitted next offset: %q", header)
	}
	offset, err := strconv.Atoi(offsetText)
	if err != nil {
		t.Fatalf("parse next offset from %q: %v", header, err)
	}
	second, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
		"artifact_id": ref.ArtifactID, "byte_offset": offset, "byte_limit": 128,
	}))
	if err != nil {
		t.Fatalf("read second page by artifact_id: %v", err)
	}
	if !strings.HasPrefix(second, "ARTIFACT_RESULT artifact_id="+ref.ArtifactID+" result_type="+ref.ResultType+" ") {
		t.Fatalf("second page omitted ResultRef identity: %q", strings.SplitN(second, "\n", 2)[0])
	}
}

func TestReadArtifactResultRefByIDValidatesArgumentsAndContent(t *testing.T) {
	dir := t.TempDir()
	ref := saveIssuedResult(t, dir, "type/report", json.RawMessage(`{"value":"first"}`))
	ctx := WithArtifactIDs(
		artifactTestContext(context.Background(), dir),
		BuildArtifactIDMap([]ArtifactRef{ArtifactRefFromResult(ref)}),
	)
	params := (ReadArtifactTool{}).Parameters()
	properties, _ := params["properties"].(map[string]any)
	if _, exists := properties["result_type"]; exists {
		t.Fatal("read_artifact schema still advertises result_type")
	}
	if params["additionalProperties"] != false {
		t.Fatalf("read_artifact schema additionalProperties = %#v, want false", params["additionalProperties"])
	}
	for _, raw := range []string{
		`{"artifact_id":"` + ref.ArtifactID + `"}`,
		`{"artifact_id":` + ref.ArtifactID + `}`,
	} {
		if err := ValidateToolArgs(ReadArtifactTool{}, json.RawMessage(raw)); err != nil {
			t.Fatalf("ValidateToolArgs(%s) = %v, want valid artifact ID", raw, err)
		}
		out, callErr := (ReadArtifactTool{}).Execute(ctx, json.RawMessage(raw))
		if callErr != nil || !strings.Contains(out, `"value":"first"`) {
			t.Fatalf("Execute(%s) = %q, %v; want stored artifact content", raw, out, callErr)
		}
	}
	numericPolicy := (ReadArtifactTool{}).ConcurrencyPolicy(json.RawMessage(`{"artifact_id":` + ref.ArtifactID + `}`))
	if numericPolicy.Mode != ConcurrencyModeRead || len(numericPolicy.Resources) != 1 || numericPolicy.Resources[0] != "artifact-id:"+ref.ArtifactID {
		t.Fatalf("numeric artifact id concurrency policy = %#v, want a read on artifact-id:%s", numericPolicy, ref.ArtifactID)
	}
	for _, tt := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "unknown numeric id", raw: `{"artifact_id":"999"}`, want: "unknown artifact_id 999"},
		{name: "unknown JSON integer id", raw: `{"artifact_id":999}`, want: "unknown artifact_id 999"},
		{name: "non-numeric id", raw: `{"artifact_id":"art-1"}`, want: "artifact_id must be the number"},
		{name: "zero id", raw: `{"artifact_id":"0"}`, want: "artifact_id must be the number"},
		{name: "padded id", raw: `{"artifact_id":"01"}`, want: "artifact_id must be the number"},
		{name: "sha256 id", raw: `{"artifact_id":"` + ref.ID + `"}`, want: "artifact_id must be the number"},
		{name: "id and path", raw: `{"artifact_id":"` + ref.ArtifactID + `","path":"artifacts/report.md"}`, want: "cannot be combined"},
		{name: "id and rel path", raw: `{"artifact_id":"` + ref.ArtifactID + `","rel_path":"artifacts/report.md"}`, want: "cannot be combined"},
		{name: "wrong expected digest", raw: `{"artifact_id":"` + ref.ArtifactID + `","expected_sha256":"` + strings.Repeat("0", 64) + `"}`, want: "does not match the bound artifact ref"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, callErr := (ReadArtifactTool{}).Execute(ctx, json.RawMessage(tt.raw))
			if callErr == nil || !strings.Contains(callErr.Error(), tt.want) {
				t.Fatalf("Execute(%s) = %q, %v; want error containing %q", tt.raw, out, callErr, tt.want)
			}
			if out != "" {
				t.Fatalf("Execute(%s) output = %q, want empty", tt.raw, out)
			}
		})
	}
	for _, raw := range []string{
		`{"artifact_id":0}`,
		`{"artifact_id":-1}`,
		`{"artifact_id":24.0}`,
		`{"artifact_id":24e0}`,
		`{"artifact_id":18446744073709551616}`,
	} {
		if err := ValidateToolArgs(ReadArtifactTool{}, json.RawMessage(raw)); err == nil {
			t.Errorf("ValidateToolArgs(%s) succeeded; want non-canonical numeric ID rejected", raw)
		}
		if _, err := (ReadArtifactTool{}).Execute(ctx, json.RawMessage(raw)); err == nil {
			t.Errorf("Execute(%s) succeeded; want non-canonical numeric ID rejected", raw)
		}
	}

	path := filepath.Join(dir, filepath.FromSlash(ref.RelPath))
	tampered := `{"value":"other"}`
	if len(tampered) != len(`{"value":"first"}`) {
		t.Fatal("test tampering must keep the stored file size")
	}
	if writeErr := os.WriteFile(path, []byte(tampered+"\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	out, readErr := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
		"artifact_id": ref.ArtifactID,
	}))
	if readErr == nil || !strings.Contains(readErr.Error(), "artifact digest mismatch") {
		t.Fatalf("tampered result = %q, %v; want bound digest rejection", out, readErr)
	}
}

func TestReadArtifactEditablePathVisibilityAndScope(t *testing.T) {
	projectSessionsDir := filepath.Join(testResolvedTempDir(t), "sessions")
	dir := filepath.Join(projectSessionsDir, "session-1")
	rel := filepath.ToSlash(filepath.Join("artifacts", "reports", `report "one".md`))
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := ArtifactRef{ID: "report", Type: "research_report", RelPath: rel, Path: rel}
	ref.ArtifactID = allocateTestArtifactID(t, dir)
	artifactIDs := BuildArtifactIDMap([]ArtifactRef{ref})
	for _, tt := range []struct {
		name            string
		visible         []string
		editAction      permission.Action
		patchAction     permission.Action
		wantPath        bool
		wantConfirmPath bool
		wantEditState   string
		wantPatchState  string
	}{
		{name: "reader only", visible: []string{NameReadArtifact}},
		{name: "edit allow", visible: []string{NameReadArtifact, NameEdit}, editAction: permission.ActionAllow, wantPath: true, wantEditState: "edit_access=allow"},
		{name: "edit ask", visible: []string{NameReadArtifact, NameEdit}, editAction: permission.ActionAsk, wantConfirmPath: true, wantEditState: "edit_access=confirmation_required"},
		{name: "edit deny", visible: []string{NameReadArtifact, NameEdit}, editAction: permission.ActionDeny, wantEditState: "edit_access=unavailable"},
		{name: "patch allow", visible: []string{NameReadArtifact, NameApplyPatch}, patchAction: permission.ActionAllow, wantPath: true, wantPatchState: "apply_patch_access=allow"},
		{name: "patch ask", visible: []string{NameReadArtifact, NameApplyPatch}, patchAction: permission.ActionAsk, wantConfirmPath: true, wantPatchState: "apply_patch_access=confirmation_required"},
		{name: "patch deny", visible: []string{NameReadArtifact, NameApplyPatch}, patchAction: permission.ActionDeny, wantPatchState: "apply_patch_access=unavailable"},
		{name: "distinct tool actions", visible: []string{NameReadArtifact, NameEdit, NameApplyPatch}, editAction: permission.ActionAsk, patchAction: permission.ActionAllow, wantPath: true, wantEditState: "edit_access=confirmation_required", wantPatchState: "apply_patch_access=allow"},
		{name: "ask and deny", visible: []string{NameReadArtifact, NameEdit, NameApplyPatch}, editAction: permission.ActionAsk, patchAction: permission.ActionDeny, wantConfirmPath: true, wantEditState: "edit_access=confirmation_required", wantPatchState: "apply_patch_access=unavailable"},
		{name: "edit allowed patch denied", visible: []string{NameReadArtifact, NameEdit, NameApplyPatch}, editAction: permission.ActionAllow, patchAction: permission.ActionDeny, wantPath: true, wantEditState: "edit_access=allow", wantPatchState: "apply_patch_access=unavailable"},
		{name: "both denied", visible: []string{NameReadArtifact, NameEdit, NameApplyPatch}, editAction: permission.ActionDeny, patchAction: permission.ActionDeny, wantEditState: "edit_access=unavailable", wantPatchState: "apply_patch_access=unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			names := make(map[string]struct{}, len(tt.visible))
			for _, name := range tt.visible {
				names[name] = struct{}{}
			}
			ctx := WithArtifactIDs(artifactTestContext(context.Background(), dir), artifactIDs)
			ctx = WithVisibleToolNames(ctx, names)
			ctx = WithArtifactEditAccessEvaluator(ctx, func(string) ArtifactEditAccess {
				return ArtifactEditAccess{
					EditVisible:       containsToolName(names, NameEdit),
					Edit:              tt.editAction,
					ApplyPatchVisible: containsToolName(names, NameApplyPatch),
					ApplyPatch:        tt.patchAction,
				}
			})
			ctx = WithToolBaseDir(ctx, dir)
			out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"artifact_id": ref.ArtifactID}))
			if err != nil {
				t.Fatal(err)
			}
			header, _, _ := strings.Cut(out, "\n")
			for _, want := range []struct {
				key  string
				want bool
			}{
				{key: "editable_path", want: tt.wantPath},
				{key: "confirmation_required_path", want: tt.wantConfirmPath},
			} {
				got, found, err := artifactHeaderPath(header, want.key)
				if err != nil {
					t.Fatalf("parse %s: %v", want.key, err)
				}
				if found != want.want {
					t.Fatalf("%s presence = %t, want %t: %q", want.key, found, want.want, header)
				}
				if found && got != rel {
					t.Fatalf("%s = %q, want %q", want.key, got, rel)
				}
			}
			for _, want := range []string{tt.wantEditState, tt.wantPatchState} {
				if want != "" && !strings.Contains(header, want) {
					t.Fatalf("header %q does not include %q", header, want)
				}
			}
		})
	}
}

func artifactHeaderPath(header, key string) (string, bool, error) {
	_, encoded, found := strings.Cut(header, " "+key+"=")
	if !found {
		return "", false, nil
	}
	if len(encoded) == 0 || encoded[0] != '"' {
		return "", true, fmt.Errorf("value is not quoted")
	}
	for i := 1; i < len(encoded); i++ {
		switch encoded[i] {
		case '\\':
			i++
		case '"':
			path, err := strconv.Unquote(encoded[:i+1])
			return path, true, err
		}
	}
	return "", true, fmt.Errorf("unterminated quoted value")
}

func containsToolName(names map[string]struct{}, name string) bool {
	_, ok := names[name]
	return ok
}

func TestReadArtifactResultRefNeverExposesEditablePath(t *testing.T) {
	projectSessionsDir := filepath.Join(t.TempDir(), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"value":"immutable"}`)
	ref := saveIssuedResult(t, sessionDir, "sample/result", raw)
	ctx := WithArtifactIDs(
		artifactTestContext(context.Background(), sessionDir),
		BuildArtifactIDMap([]ArtifactRef{ArtifactRefFromResult(ref)}),
	)
	ctx = WithToolBaseDir(ctx, sessionDir)
	ctx = WithVisibleToolNames(ctx, map[string]struct{}{NameReadArtifact: {}, NameEdit: {}, NameApplyPatch: {}})
	ctx = WithArtifactEditAccessEvaluator(ctx, func(string) ArtifactEditAccess {
		return ArtifactEditAccess{
			EditVisible: true, Edit: permission.ActionAllow,
			ApplyPatchVisible: true, ApplyPatch: permission.ActionAllow,
		}
	})
	out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{
		"artifact_id": ref.ArtifactID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(out, "\n")
	if strings.Contains(header, "editable_path=") || strings.Contains(header, "edit_access=") ||
		strings.Contains(header, "apply_patch_access=") {
		t.Fatalf("immutable ResultRef exposed edit metadata: %q", header)
	}
}

func TestReadArtifactAliasSymlinkToImmutableResultNeverExposesEditLocator(t *testing.T) {
	projectSessionsDir := filepath.Join(testResolvedTempDir(t), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	resultRef := saveIssuedResult(t, sessionDir, "sample/result", json.RawMessage(`{"value":"immutable"}`))
	aliasRel := filepath.ToSlash(filepath.Join("artifacts", "reports", "result-link.json"))
	aliasPath := filepath.Join(sessionDir, filepath.FromSlash(aliasRel))
	if err := os.MkdirAll(filepath.Dir(aliasPath), 0o700); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(sessionDir, filepath.FromSlash(resultRef.RelPath))
	if err := os.Symlink(targetPath, aliasPath); err != nil {
		if artifactSymlinkCreationSkippable(err) {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatalf("symlink immutable result: %v", err)
	}
	ref := ArtifactRef{
		ArtifactID: allocateTestArtifactID(t, sessionDir),
		ID:         "result-link",
		Type:       "sample/result",
		RelPath:    aliasRel,
		Path:       aliasRel,
		SHA256:     resultRef.SHA256,
		SizeBytes:  resultRef.SizeBytes,
	}
	_ = projectSessionsDir
	for _, tc := range []struct {
		name   string
		tool   string
		action permission.Action
	}{
		{name: "edit allow", tool: NameEdit, action: permission.ActionAllow},
		{name: "edit ask", tool: NameEdit, action: permission.ActionAsk},
		{name: "apply_patch allow", tool: NameApplyPatch, action: permission.ActionAllow},
		{name: "apply_patch ask", tool: NameApplyPatch, action: permission.ActionAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visible := map[string]struct{}{NameReadArtifact: {}, tc.tool: {}}
			ctx := artifactTestContext(context.Background(), sessionDir)
			ctx = WithArtifactIDs(ctx, BuildArtifactIDMap([]ArtifactRef{ref}))
			ctx = WithVisibleToolNames(ctx, visible)
			ctx = WithArtifactEditAccessEvaluator(ctx, func(string) ArtifactEditAccess {
				access := ArtifactEditAccess{}
				switch tc.tool {
				case NameEdit:
					access.EditVisible = true
					access.Edit = tc.action
				case NameApplyPatch:
					access.ApplyPatchVisible = true
					access.ApplyPatch = tc.action
				}
				return access
			})
			out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"artifact_id": ref.ArtifactID}))
			if err != nil {
				t.Fatal(err)
			}
			header, _, _ := strings.Cut(out, "\n")
			if strings.Contains(header, "editable_path=") || strings.Contains(header, "confirmation_required_path=") {
				t.Fatalf("immutable result symlink exposed edit locator: %q", header)
			}
			if !strings.Contains(out, `"value":"immutable"`) {
				t.Fatalf("read result content = %q, want immutable result", out)
			}
		})
	}
}

// A session directory reached through a symbolic link in one of its parent
// components (a symlinked home or temp directory) must not change either edit
// locator decision: an ordinary alias still gets a base-relative path, and an
// alias that links to an immutable result file stays uneditable.
func TestReadArtifactSymlinkedDirectoriesKeepEditLocatorDecisions(t *testing.T) {
	linkedParent := filepath.Join(testResolvedTempDir(t), "linked")
	if err := os.Symlink(t.TempDir(), linkedParent); err != nil {
		if artifactSymlinkCreationSkippable(err) {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	projectSessionsDir := filepath.Join(linkedParent, "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	resultRef := saveIssuedResult(t, sessionDir, "sample/result", json.RawMessage(`{"value":"immutable"}`))
	reportsDir := filepath.Join(sessionDir, "artifacts", "reports")
	if err := os.MkdirAll(reportsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reportRel := filepath.ToSlash(filepath.Join("artifacts", "reports", "report.md"))
	if err := os.WriteFile(filepath.Join(sessionDir, filepath.FromSlash(reportRel)), []byte("body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resultLinkRel := filepath.ToSlash(filepath.Join("artifacts", "reports", "result-link.json"))
	resultLinkPath := filepath.Join(sessionDir, filepath.FromSlash(resultLinkRel))
	resultPath := filepath.Join(sessionDir, filepath.FromSlash(resultRef.RelPath))
	if err := os.Symlink(resultPath, resultLinkPath); err != nil {
		if artifactSymlinkCreationSkippable(err) {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		ref        ArtifactRef
		wantPath   string
		wantLocked bool
	}{
		{
			name:     "ordinary artifact",
			ref:      ArtifactRef{ID: "report", Type: "research_report", RelPath: reportRel, Path: reportRel},
			wantPath: reportRel,
		},
		{
			name: "immutable result alias",
			ref: ArtifactRef{
				ID:        "result-link",
				Type:      "sample/result",
				RelPath:   resultLinkRel,
				Path:      resultLinkRel,
				SHA256:    resultRef.SHA256,
				SizeBytes: resultRef.SizeBytes,
			},
			wantLocked: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.ref.ArtifactID = allocateTestArtifactID(t, sessionDir)
			ctx := WithProjectSessionsDir(WithSessionDir(context.Background(), sessionDir), projectSessionsDir)
			ctx = WithArtifactIDs(ctx, BuildArtifactIDMap([]ArtifactRef{tc.ref}))
			ctx = WithVisibleToolNames(ctx, map[string]struct{}{NameReadArtifact: {}, NameEdit: {}})
			ctx = WithArtifactEditAccessEvaluator(ctx, func(string) ArtifactEditAccess {
				return ArtifactEditAccess{EditVisible: true, Edit: permission.ActionAllow}
			})
			ctx = WithToolBaseDir(ctx, sessionDir)
			out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"artifact_id": tc.ref.ArtifactID}))
			if err != nil {
				t.Fatal(err)
			}
			header, _, _ := strings.Cut(out, "\n")
			got, found, err := artifactHeaderPath(header, "editable_path")
			if err != nil {
				t.Fatalf("parse editable_path: %v", err)
			}
			if tc.wantLocked {
				if found || strings.Contains(header, "confirmation_required_path=") {
					t.Fatalf("immutable result symlink exposed edit locator: %q", header)
				}
				if !strings.Contains(out, `"value":"immutable"`) {
					t.Fatalf("read result content = %q, want immutable result", out)
				}
				return
			}
			if !found || got != tc.wantPath {
				t.Fatalf("editable_path = %q (found %t), want %q", got, found, tc.wantPath)
			}
		})
	}
}

// The immutable check fails closed: a session directory or artifact that
// cannot be resolved locks the artifact, while resolved paths still tell an
// ordinary artifact from a result file.
func TestIsImmutableResultArtifactPathFailsClosed(t *testing.T) {
	sessionDir := t.TempDir()
	report := filepath.Join(sessionDir, "artifacts", "reports", "report.md")
	result := filepath.Join(sessionDir, "artifacts", "results", "sha256-sample.json")
	for _, path := range []string{report, result} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("sample\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if isImmutableResultArtifactPath(sessionDir, report) {
		t.Fatal("ordinary artifact under the session directory reported as immutable")
	}
	if !isImmutableResultArtifactPath(sessionDir, result) {
		t.Fatal("result file under the session directory reported as editable")
	}
	for _, locked := range []struct {
		name       string
		sessionDir string
		artifact   string
	}{
		{name: "unresolved session directory", sessionDir: filepath.Join(t.TempDir(), "missing"), artifact: report},
		{name: "unresolved artifact", sessionDir: sessionDir, artifact: filepath.Join(sessionDir, "artifacts", "reports", "missing.md")},
	} {
		if !isImmutableResultArtifactPath(locked.sessionDir, locked.artifact) {
			t.Fatalf("%s reported the artifact as editable", locked.name)
		}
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
	const want = "artifact path is required. Pass the artifact_id of a referenced artifact, or copy the exact, complete session-relative path into path or rel_path. Do not guess the path"
	dir := t.TempDir()
	ctx := artifactTestContext(context.Background(), dir)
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
	ctx := artifactTestContext(context.Background(), dir)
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
	out, err := (ReadArtifactTool{}).Execute(artifactTestContext(context.Background(), dir), mustMarshal(t, map[string]any{"path": rel}))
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
	out, err := (ReadArtifactTool{}).Execute(artifactTestContext(context.Background(), dir), mustMarshal(t, map[string]any{"path": rel}))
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

func TestReadArtifactFollowsInRootSymlinks(t *testing.T) {
	skipArtifactSymlinkReaderTest(t)
	dir := t.TempDir()
	artifactDir := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relativeTarget := filepath.Join(artifactDir, "relative-target.txt")
	absoluteTarget := filepath.Join(artifactDir, "absolute-target.txt")
	if err := os.WriteFile(relativeTarget, []byte("relative target\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absoluteTarget, []byte("absolute target\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	createArtifactSymlink(t, "relative-target.txt", filepath.Join(artifactDir, "relative-link.txt"))
	if runtime.GOOS != "wasip1" {
		createArtifactSymlink(t, absoluteTarget, filepath.Join(artifactDir, "absolute-link.txt"))
	}

	ctx := artifactTestContext(context.Background(), dir)
	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "relative", path: "artifacts/relative-link.txt", want: "relative target\n"},
	}
	if runtime.GOOS != "wasip1" {
		tests = append(tests, struct {
			name string
			path string
			want string
		}{name: "absolute", path: "artifacts/absolute-link.txt", want: "absolute target\n"})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := (ReadArtifactTool{}).Execute(ctx, mustMarshal(t, map[string]any{"path": tt.path}))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if !strings.Contains(out, tt.want) {
				t.Fatalf("output = %q, want target content %q", out, tt.want)
			}
		})
	}
}

func TestReadArtifactRejectsSymlinkEscape(t *testing.T) {
	skipArtifactSymlinkReaderTest(t)
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifactDir := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relativeTarget, err := filepath.Rel(artifactDir, outside)
	if err != nil {
		t.Fatal(err)
	}
	createArtifactSymlink(t, relativeTarget, filepath.Join(artifactDir, "relative-link.txt"))
	paths := []string{"artifacts/relative-link.txt"}
	if runtime.GOOS != "wasip1" {
		createArtifactSymlink(t, outside, filepath.Join(artifactDir, "absolute-link.txt"))
		paths = append(paths, "artifacts/absolute-link.txt")
	}
	for _, path := range paths {
		_, err = (ReadArtifactTool{}).Execute(artifactTestContext(context.Background(), dir), mustMarshal(t, map[string]any{"path": path}))
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("path %q error = %v, want symbolic-link escape rejection", path, err)
		}
	}
}

func TestReadArtifactRejectsSymlinkArtifactsRoot(t *testing.T) {
	skipArtifactSymlinkReaderTest(t)
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	relativeTarget, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	createArtifactSymlink(t, relativeTarget, filepath.Join(dir, "artifacts"))
	_, err = (ReadArtifactTool{}).Execute(artifactTestContext(context.Background(), dir), mustMarshal(t, map[string]any{"path": "artifacts/secret.txt"}))
	if err == nil || !strings.Contains(err.Error(), "must be a real directory") {
		t.Fatalf("error = %v", err)
	}
}

func skipArtifactSymlinkReaderTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "js" || runtime.GOOS == "plan9" {
		t.Skipf("artifact root reader is unavailable on %s", runtime.GOOS)
	}
}

func createArtifactSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if artifactSymlinkCreationSkippable(err) {
			t.Skipf("Windows does not permit creating this symlink: %v", err)
		}
		t.Fatalf("Symlink(%q, %q): %v", target, link, err)
	}
}

func TestValidateArtifactRefsChecksSnapshotMetadata(t *testing.T) {
	dir := t.TempDir()
	ctx := artifactTestContext(context.Background(), dir)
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
	ctx := artifactTestContext(context.Background(), dir)
	args := mustMarshal(t, map[string]any{"result_type": "application/vnd.test+json", "result": map[string]any{"b": 2, "a": 1}})
	firstOut, err := (SaveArtifactTool{}).Execute(ctx, args)
	if err != nil {
		t.Fatalf("Execute first: %v", err)
	}
	var ref ResultRef
	if err := json.Unmarshal([]byte(firstOut), &ref); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ref.ID, "sha256-") || !ValidArtifactID(ref.ArtifactID) || ref.SHA256 == "" || ref.ResultType != "application/vnd.test+json" || !strings.HasPrefix(ref.RelPath, "artifacts/results/") || ref.SizeBytes == 0 {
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
	// Same result_type and content reuse the same immutable object, but each call allocates a fresh artifact_id.
	secondOut, err := (SaveArtifactTool{}).Execute(ctx, args)
	if err != nil {
		t.Fatalf("Execute second: %v", err)
	}
	var second ResultRef
	if err := json.Unmarshal([]byte(secondOut), &second); err != nil {
		t.Fatal(err)
	}
	if second.ID != ref.ID || second.RelPath != ref.RelPath || second.SHA256 != ref.SHA256 || second.ResultType != ref.ResultType || second.SizeBytes != ref.SizeBytes {
		t.Fatalf("immutable result identity changed: %#v vs %#v", ref, second)
	}
	if !ValidArtifactID(second.ArtifactID) || second.ArtifactID == ref.ArtifactID {
		t.Fatalf("artifact_id = %q then %q, want distinct sequential IDs", ref.ArtifactID, second.ArtifactID)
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

func readArtifactBytePage(path string, offsetArg, limitArg *int) (artifactReadResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return artifactReadResult{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return artifactReadResult{}, err
	}
	return readArtifactBytePageFile(f, info, offsetArg, limitArg)
}

func readArtifactPage(path string, offsetArg, limitArg *int) (artifactReadResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return artifactReadResult{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return artifactReadResult{}, err
	}
	return readArtifactPageFile(f, info, offsetArg, limitArg)
}
