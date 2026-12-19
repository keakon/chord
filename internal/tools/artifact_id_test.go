package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestValidArtifactID(t *testing.T) {
	for _, valid := range []string{"1", "42", "18446744073709551615"} {
		if !ValidArtifactID(valid) {
			t.Fatalf("ValidArtifactID(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "0", "01", "+1", "-1", "1 ", " 1", "abc", "1.0", "18446744073709551616"} {
		if ValidArtifactID(invalid) {
			t.Fatalf("ValidArtifactID(%q) = true, want false", invalid)
		}
	}
}

func TestBuildArtifactIDMapKeepsUnambiguousReferences(t *testing.T) {
	base := ArtifactRef{
		ArtifactID: "1",
		ID:         "report",
		Type:       "research_report",
		RelPath:    "artifacts/report.md",
		SHA256:     strings.Repeat("a", 64),
	}
	duplicate := base
	pathAlias := ArtifactRef{ArtifactID: "2", Path: "artifacts/alias.md"}
	conflictA := ArtifactRef{ArtifactID: "3", ID: "a", Type: "report", RelPath: "artifacts/a.md", SHA256: strings.Repeat("a", 64)}
	conflictB := ArtifactRef{ArtifactID: "3", ID: "b", Type: "report", RelPath: "artifacts/b.md", SHA256: strings.Repeat("b", 64)}
	withdrawn := ArtifactRef{ArtifactID: "4", ID: "same", Type: "report", RelPath: "artifacts/same.md", SHA256: strings.Repeat("c", 64)}
	changed := withdrawn
	changed.SHA256 = strings.Repeat("d", 64)
	repeated := ArtifactRef{ArtifactID: "4", ID: "same", Type: "report", RelPath: "artifacts/same.md", SHA256: strings.Repeat("c", 64)}

	ids := BuildArtifactIDMap([]ArtifactRef{
		base,
		duplicate,
		{ArtifactID: "x", RelPath: "artifacts/nonnumeric.md"},
		{ArtifactID: "5"},
		pathAlias,
		conflictA,
		conflictB,
		withdrawn,
		changed,
		repeated,
	})
	if len(ids) != 2 {
		t.Fatalf("artifact ids = %#v, want ids 1 and 2 only", ids)
	}
	if got := ids["1"]; got.RelPath != base.RelPath || got.ID != base.ID || got.Type != base.Type || got.SHA256 != base.SHA256 {
		t.Fatalf("id 1 = %#v, want %#v", got, base)
	}
	if got := ids["2"]; got.RelPath != "artifacts/alias.md" || got.Path != "artifacts/alias.md" {
		t.Fatalf("id 2 = %#v, want normalized alias path", got)
	}
	for _, withdrawnID := range []string{"3", "4", "5", "x"} {
		if _, ok := ids[withdrawnID]; ok {
			t.Fatalf("withdrawn or invalid id %q remained readable: %#v", withdrawnID, ids)
		}
	}
	if _, err := ResolveArtifactID(ids, "3"); err == nil || !strings.Contains(err.Error(), "unknown artifact_id 3") {
		t.Fatalf("ResolveArtifactID conflicting id error = %v", err)
	}
	resolved, err := ResolveArtifactID(ids, "1")
	if err != nil || resolved.RelPath != base.RelPath {
		t.Fatalf("ResolveArtifactID existing id = %#v, %v", resolved, err)
	}

	clone := CloneArtifactIDMap(ids)
	delete(clone, "1")
	if _, ok := ids["1"]; !ok {
		t.Fatal("CloneArtifactIDMap shared map storage with its input")
	}
	if CloneArtifactIDMap(nil) != nil {
		t.Fatal("CloneArtifactIDMap(nil) != nil")
	}
}

func TestArtifactRefFromResultCarriesReaderIdentity(t *testing.T) {
	result := ResultRef{
		ArtifactID: "17",
		ID:         "sha256-result",
		ResultType: "application/vnd.test+json",
		RelPath:    "artifacts/results/sha256-result.json",
		SHA256:     strings.Repeat("a", 64),
		SizeBytes:  128,
	}
	ref := ArtifactRefFromResult(result)
	if ref.ArtifactID != result.ArtifactID || ref.ID != result.ID || ref.Type != result.ResultType ||
		ref.RelPath != result.RelPath || ref.Path != result.RelPath || ref.SHA256 != result.SHA256 || ref.SizeBytes != result.SizeBytes {
		t.Fatalf("ArtifactRefFromResult = %#v", ref)
	}
}

func TestAllocateArtifactIDPersistsSequenceAndRejectsBrokenCounter(t *testing.T) {
	if _, err := AllocateArtifactID(t.Context(), " "); err == nil || !strings.Contains(err.Error(), "session directory is unavailable") {
		t.Fatalf("empty session dir error = %v", err)
	}
	dir := t.TempDir()
	if _, err := os.Stat(filepath.Join(dir, artifactIDCounterFileName)); !os.IsNotExist(err) {
		t.Fatalf("counter exists before allocation: %v", err)
	}
	for want := 1; want <= 3; want++ {
		id, err := AllocateArtifactID(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if id != strconv.Itoa(want) {
			t.Fatalf("allocation %d = %q, want %q", want, id, strconv.Itoa(want))
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, artifactIDCounterFileName))
	if err != nil || strings.TrimSpace(string(data)) != "3" {
		t.Fatalf("counter file = %q, %v, want 3", data, err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if id, err := AllocateArtifactID(canceled, dir); err == nil || id != "" {
		t.Fatalf("canceled allocation = %q, %v, want error", id, err)
	}
	if id, err := AllocateArtifactID(t.Context(), dir); err != nil || id != "4" {
		t.Fatalf("allocation after canceled call = %q, %v, want 4", id, err)
	}

	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, artifactIDCounterFileName), []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, err := AllocateArtifactID(t.Context(), broken); err == nil || id != "" || !strings.Contains(err.Error(), "read session artifact id counter") {
		t.Fatalf("malformed counter allocation = %q, %v", id, err)
	}

	exhausted := t.TempDir()
	if err := os.WriteFile(filepath.Join(exhausted, artifactIDCounterFileName), []byte("18446744073709551615\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, err := AllocateArtifactID(t.Context(), exhausted); err == nil || id != "" || !strings.Contains(err.Error(), "exhausted") {
		t.Fatalf("exhausted counter allocation = %q, %v", id, err)
	}
}

func TestAllocateArtifactIDConcurrentAllocationsAreUnique(t *testing.T) {
	dir := t.TempDir()
	const count = 32
	ids := make(chan string, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for range count {
		wg.Go(func() {
			id, err := AllocateArtifactID(t.Context(), dir)
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent AllocateArtifactID: %v", err)
	}
	var got []int
	for id := range ids {
		value, err := strconv.Atoi(id)
		if err != nil || !ValidArtifactID(id) {
			t.Fatalf("invalid allocated id %q", id)
		}
		got = append(got, value)
	}
	sort.Ints(got)
	if len(got) != count {
		t.Fatalf("allocated %d ids, want %d", len(got), count)
	}
	for i, value := range got {
		if value != i+1 {
			t.Fatalf("allocated ids = %v, want 1..%d", got, count)
		}
	}
}

func TestRegisterArtifactRefsReusesKnownIDsAndOverwritesSuppliedIDs(t *testing.T) {
	dir := t.TempDir()
	relA := "artifacts/report.md"
	relB := "artifacts/other.md"
	for _, rel := range []string{relA, relB} {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content "+rel+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, artifactIDCounterFileName), []byte("42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	digestA, err := fileSHA256(filepath.Join(dir, filepath.FromSlash(relA)))
	if err != nil {
		t.Fatal(err)
	}
	known := BuildArtifactIDMap([]ArtifactRef{{
		ArtifactID: "42",
		ID:         "report",
		Type:       "report",
		RelPath:    relA,
		SHA256:     digestA,
	}})
	refs, err := RegisterArtifactRefs(t.Context(), dir, known, []ArtifactRef{
		{ArtifactID: "999", ID: "report", Type: "report", RelPath: relA},
		{ArtifactID: "999", ID: "other", Type: "note", RelPath: relB},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("registered refs = %#v, want 2", refs)
	}
	if refs[0].ArtifactID != "42" {
		t.Fatalf("known artifact id = %q, want 42", refs[0].ArtifactID)
	}
	if refs[1].ArtifactID != "43" {
		t.Fatalf("new artifact id = %q, want 43", refs[1].ArtifactID)
	}
	if refs[1].SHA256 == "" || refs[1].SizeBytes <= 0 {
		t.Fatalf("new ref omitted stored snapshot metadata: %#v", refs[1])
	}
	if _, err := RegisterArtifactRefs(t.Context(), dir, nil, []ArtifactRef{{ID: "missing", RelPath: "artifacts/missing.md"}}); err == nil {
		t.Fatal("missing artifact file was registered")
	}
}

func TestRegisterResultRefReusesKnownIDAndIssuesNewID(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, artifactIDCounterFileName), []byte("12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	knownRef := ResultRef{
		ArtifactID: "12",
		ID:         "sha256-result-a",
		ResultType: "type/a",
		RelPath:    "artifacts/results/sha256-result-a.json",
		SHA256:     strings.Repeat("a", 64),
		SizeBytes:  12,
	}
	known := BuildArtifactIDMap([]ArtifactRef{ArtifactRefFromResult(knownRef)})
	registered, err := RegisterResultRef(t.Context(), dir, known, ResultRef{
		ID:         knownRef.ID,
		ResultType: knownRef.ResultType,
		RelPath:    knownRef.RelPath,
		SHA256:     knownRef.SHA256,
		SizeBytes:  knownRef.SizeBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if registered.ArtifactID != "12" || registered.ID != knownRef.ID || registered.ResultType != knownRef.ResultType ||
		registered.RelPath != knownRef.RelPath || registered.SHA256 != knownRef.SHA256 || registered.SizeBytes != knownRef.SizeBytes {
		t.Fatalf("registered known result = %#v, want artifact_id 12 with original identity", registered)
	}

	freshRef := ResultRef{
		ID:         "sha256-result-b",
		ResultType: "type/b",
		RelPath:    "artifacts/results/sha256-result-b.json",
		SHA256:     strings.Repeat("b", 64),
		SizeBytes:  24,
	}
	fresh, err := RegisterResultRef(t.Context(), dir, known, freshRef)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ArtifactID != "13" || fresh.ID != freshRef.ID || fresh.ResultType != freshRef.ResultType || fresh.SHA256 != freshRef.SHA256 || fresh.SizeBytes != freshRef.SizeBytes {
		t.Fatalf("registered fresh result = %#v, want artifact_id 13 with original identity", fresh)
	}
}

func TestValidResultRefChecksIdentityAndAddress(t *testing.T) {
	dir := t.TempDir()
	ref, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if !ValidResultRef(ref) {
		t.Fatalf("ValidResultRef(%#v) = false, want true", ref)
	}
	for name, mutate := range map[string]func(*ResultRef){
		"id":       func(r *ResultRef) { r.ID = "sha256-other" },
		"type":     func(r *ResultRef) { r.ResultType = "type/other" },
		"path":     func(r *ResultRef) { r.RelPath = "artifacts/results/other.json" },
		"digest":   func(r *ResultRef) { r.SHA256 = strings.Repeat("0", 64) },
		"size":     func(r *ResultRef) { r.SizeBytes = 0 },
		"empty id": func(r *ResultRef) { r.ID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := ref
			mutate(&bad)
			if ValidResultRef(bad) {
				t.Fatalf("ValidResultRef(%#v) = true, want false", bad)
			}
		})
	}
}

func TestArtifactIDCounterHighWaterAndFloor(t *testing.T) {
	dir := t.TempDir()
	high, err := ArtifactIDCounterHighWater(t.Context(), dir)
	if err != nil || high != 0 {
		t.Fatalf("high water before allocation = %d, %v, want 0, nil", high, err)
	}
	if _, err := os.Stat(filepath.Join(dir, artifactIDCounterFileName)); !os.IsNotExist(err) {
		t.Fatalf("high water created a counter file: %v", err)
	}
	if err := EnsureArtifactIDCounterAtLeast(t.Context(), dir, 7); err != nil {
		t.Fatal(err)
	}
	if high, err = ArtifactIDCounterHighWater(t.Context(), dir); err != nil || high != 7 {
		t.Fatalf("high water after floor = %d, %v, want 7, nil", high, err)
	}
	if id, err := AllocateArtifactID(t.Context(), dir); err != nil || id != "8" {
		t.Fatalf("allocation after floor = %q, %v, want 8", id, err)
	}
	if err := EnsureArtifactIDCounterAtLeast(t.Context(), dir, 3); err != nil {
		t.Fatal(err)
	}
	if high, err = ArtifactIDCounterHighWater(t.Context(), dir); err != nil || high != 8 {
		t.Fatalf("lower floor changed counter to %d, %v, want 8", high, err)
	}
	if err := EnsureArtifactIDCounterAtLeast(t.Context(), dir, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ArtifactIDCounterHighWater(t.Context(), " "); err == nil {
		t.Fatal("empty session dir high water returned nil error")
	}
	var nilCtx context.Context
	if id, err := AllocateArtifactID(nilCtx, dir); err != nil || id != "9" {
		t.Fatalf("allocation with nil context = %q, %v, want 9", id, err)
	}
}

func TestBuildArtifactIDMapSkipsNonArtifactPaths(t *testing.T) {
	ids := BuildArtifactIDMap([]ArtifactRef{
		{ArtifactID: "1", ID: "chart", Type: "generated_image", RelPath: "images/chart.png", SHA256: strings.Repeat("a", 64)},
		{ArtifactID: "2", ID: "escape", Type: "report", RelPath: "artifacts/../secret.md", SHA256: strings.Repeat("b", 64)},
		{ArtifactID: "3", ID: "report", Type: "report", RelPath: "artifacts/report.md", SHA256: strings.Repeat("c", 64)},
	})
	if len(ids) != 1 || ids["3"].RelPath != "artifacts/report.md" {
		t.Fatalf("artifact id map = %#v, want only artifacts/ id 3", ids)
	}
}

func TestRegisterArtifactRefsSkipsImageArtifactIDs(t *testing.T) {
	dir := t.TempDir()
	rel := "images/chart.png"
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := RegisterArtifactRefs(t.Context(), dir, nil, []ArtifactRef{{ArtifactID: "9", ID: "chart", Type: "generated_image", RelPath: rel}})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].ArtifactID != "" || refs[0].SHA256 == "" || refs[0].SizeBytes != int64(len("png-bytes")) {
		t.Fatalf("registered image ref = %#v, want no artifact id with stored snapshot metadata", refs)
	}
	if _, err := os.Stat(filepath.Join(dir, artifactIDCounterFileName)); !os.IsNotExist(err) {
		t.Fatalf("image ref advanced the artifact id counter: %v", err)
	}
}

func TestArtifactIDSequenceFloorScansStructuredReferences(t *testing.T) {
	refsRaw := json.RawMessage(`[{"artifact_id":"7","id":"report","type":"report","rel_path":"artifacts/report.md","path":"artifacts/report.md","sha256":"` + strings.Repeat("a", 64) + `","size_bytes":4}]`)
	resultRaw := json.RawMessage(`[{"artifact_id":"11","id":"sha256-result","result_type":"type/result","rel_path":"artifacts/results/sha256-result.json","sha256":"` + strings.Repeat("b", 64) + `","size_bytes":2}]`)
	savedPayload, err := json.Marshal(ArtifactRef{
		ArtifactID: "13", ID: "saved", Type: "report", RelPath: "artifacts/saved.md", Path: "artifacts/saved.md",
		SHA256: strings.Repeat("c", 64), SizeBytes: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	failedPayload, err := json.Marshal(ArtifactRef{
		ArtifactID: "50", ID: "failed", Type: "report", RelPath: "artifacts/failed.md", Path: "artifacts/failed.md",
		SHA256: strings.Repeat("d", 64), SizeBytes: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	messages := []message.Message{
		{Role: message.RoleUser, Mailbox: &message.MailboxMetadata{ArtifactRefs: refsRaw}},
		{Role: message.RoleTool, ToolCallID: "result-1", ToolStatus: message.ToolStatusSuccess, ResultRefs: resultRaw},
		{Role: message.RoleTool, ToolCallID: "save-1", ToolStatus: message.ToolStatusSuccess, ToolPayload: string(savedPayload)},
		{Role: message.RoleTool, ToolCallID: "other-1", ToolStatus: message.ToolStatusSuccess, ToolPayload: `{"artifact_id":"99"}`},
		{Role: message.RoleTool, ToolCallID: "save-2", ToolStatus: message.ToolStatusError, ToolPayload: string(failedPayload)},
		{Role: message.RoleAssistant, Content: `{"artifact_id":"123"}`, ToolCalls: []message.ToolCall{{ID: "read-1", Name: NameReadArtifact, Args: []byte(`{"artifact_id":"456"}`)}}},
	}
	if got := ArtifactIDSequenceFloor(messages); got != 13 {
		t.Fatalf("ArtifactIDSequenceFloor = %d, want 13", got)
	}
}

func TestValidateResultRefDerivesRelPathWhenOmitted(t *testing.T) {
	dir := t.TempDir()
	saved, _, err := SaveImmutableResult(dir, "type/test", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	submitted := ResultRef{ID: saved.ID, ResultType: saved.ResultType, SHA256: saved.SHA256, SizeBytes: saved.SizeBytes}
	validated, err := ValidateResultRef(dir, submitted, "type/test")
	if err != nil {
		t.Fatalf("ValidateResultRef without rel_path: %v", err)
	}
	if validated.RelPath != saved.RelPath {
		t.Fatalf("derived rel_path = %q, want %q", validated.RelPath, saved.RelPath)
	}
	submitted.RelPath = "artifacts/results/other.json"
	if _, err := ValidateResultRef(dir, submitted, "type/test"); err == nil || !strings.Contains(err.Error(), "rel_path does not match id") {
		t.Fatalf("mismatched rel_path error = %v", err)
	}
	missingSize := ResultRef{ID: saved.ID, ResultType: saved.ResultType, SHA256: saved.SHA256}
	if _, err := ValidateResultRef(dir, missingSize, "type/test"); err == nil || !strings.Contains(err.Error(), "positive size_bytes") {
		t.Fatalf("missing size error = %v", err)
	}
}
