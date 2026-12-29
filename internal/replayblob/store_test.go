package replayblob

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestStoreAppendAndMaterialize(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewStore(dir)
	defer store.Close()

	refs, err := store.Append([]string{"opaque-one", "opaque-two"}, true)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %d, want 2", len(refs))
	}
	if refs[0].File != Filename || refs[0].Offset != 0 || refs[0].Length != len("opaque-one") {
		t.Fatalf("first ref = %+v", refs[0])
	}
	if refs[1].Offset != int64(len("opaque-one")) || refs[1].Length != len("opaque-two") {
		t.Fatalf("second ref = %+v", refs[1])
	}
	if refs[0].Path != filepath.Join(dir, Filename) {
		t.Fatalf("ref path = %q, want %q", refs[0].Path, filepath.Join(dir, Filename))
	}
	for i, want := range []string{"opaque-one", "opaque-two"} {
		got, err := materializeItem(message.ResponsesOutputItem{EncryptedContentRef: &refs[i]})
		if err != nil {
			t.Fatalf("materializeItem(%d): %v", i, err)
		}
		if got != want {
			t.Fatalf("materializeItem(%d) = %q, want %q", i, got, want)
		}
	}

	inline, err := materializeItem(message.ResponsesOutputItem{EncryptedContent: "inline"})
	if err != nil || inline != "inline" {
		t.Fatalf("inline materialize = %q, %v", inline, err)
	}
	if empty, err := materializeItem(message.ResponsesOutputItem{}); err != nil || empty != "" {
		t.Fatalf("empty materialize = %q, %v", empty, err)
	}

	// The reference must survive a fresh store/manager view.
	resolved := refs[1]
	resolved.Path = ""
	if err := ResolvePath(dir, &resolved); err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	if resolved.Path != filepath.Join(dir, Filename) {
		t.Fatalf("resolved path = %q", resolved.Path)
	}

	// Corrupting one byte must fail digest validation.
	raw, err := os.ReadFile(filepath.Join(dir, Filename))
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 0xff
	if err := os.WriteFile(filepath.Join(dir, Filename), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := materializeItem(message.ResponsesOutputItem{EncryptedContentRef: &refs[0]}); err == nil {
		t.Fatal("Materialize accepted a digest mismatch")
	}
}

func TestResolvePathRejectsInvalidOrOutOfRangeExtents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewStore(dir)
	refs, err := store.Append([]string{"payload"}, true)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cases := []message.ReplayBlobRef{
		{File: "../outside.blob", Offset: 0, Length: 1},
		{File: "sub/blob", Offset: 0, Length: 1},
		{File: Filename, Offset: -1, Length: 1},
		{File: Filename, Offset: 0, Length: -1},
		{File: Filename, Offset: 0, Length: len("payload") + 1},
		{File: "missing.blob", Offset: 0, Length: 1},
	}
	for i, ref := range cases {
		if err := ResolvePath(dir, &ref); err == nil {
			t.Fatalf("case %d: ResolvePath accepted %+v", i, ref)
		}
	}
	valid := refs[0]
	valid.Path = ""
	if err := ResolvePath(dir, &valid); err != nil {
		t.Fatalf("ResolvePath valid: %v", err)
	}
	if _, err := materializeItem(message.ResponsesOutputItem{EncryptedContentRef: &message.ReplayBlobRef{File: Filename, Offset: 0, Length: 1}}); err == nil {
		t.Fatal("Materialize accepted a ref without a resolved path")
	}
}

func TestStoreConcurrentAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewStore(dir)
	defer store.Close()

	const workers = 8
	refs := make([][]message.ReplayBlobRef, workers)
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			payload := fmt.Sprintf("worker-%d-payload", i)
			got, err := store.Append([]string{payload}, i%2 == 0)
			if err != nil {
				errs <- err
				return
			}
			refs[i] = got
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Append: %v", err)
	}
	seen := make(map[int64]struct{}, workers)
	for i, got := range refs {
		if len(got) != 1 {
			t.Fatalf("worker %d refs = %d", i, len(got))
		}
		if _, duplicate := seen[got[0].Offset]; duplicate {
			t.Fatalf("worker %d reused offset %d", i, got[0].Offset)
		}
		seen[got[0].Offset] = struct{}{}
		materialized, err := materializeItem(message.ResponsesOutputItem{EncryptedContentRef: &got[0]})
		if err != nil {
			t.Fatalf("worker %d materialize: %v", i, err)
		}
		if want := fmt.Sprintf("worker-%d-payload", i); materialized != want {
			t.Fatalf("worker %d materialized %q, want %q", i, materialized, want)
		}
	}
}

func TestStoreCloseRejectsAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewStore(dir)
	if _, err := store.Append([]string{"x"}, false); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := store.Append([]string{"y"}, false); err == nil {
		t.Fatal("Append succeeded after Close")
	}
}

func TestReaderMaterializesItemsThroughOneHandle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewStore(dir)
	refs, err := store.Append([]string{"first", "second"}, false)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var reader Reader
	for i, want := range []string{"first", "second"} {
		got, err := reader.Materialize(message.ResponsesOutputItem{Type: "reasoning", EncryptedContentRef: &refs[i]})
		if err != nil || got != want {
			t.Fatalf("item %d = %q, %v; want %q", i, got, err, want)
		}
	}
	if len(reader.files) != 1 {
		t.Fatalf("reader opened %d files, want 1", len(reader.files))
	}
	reader.Close()
	if len(reader.files) != 0 {
		t.Fatal("Close kept opened files")
	}
}

func materializeItem(item message.ResponsesOutputItem) (string, error) {
	var reader Reader
	defer reader.Close()
	return reader.Materialize(item)
}
