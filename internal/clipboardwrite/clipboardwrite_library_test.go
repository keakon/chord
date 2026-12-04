//go:build !darwin

package clipboardwrite

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"testing"

	clipboard "golang.design/x/clipboard"
)

func stubClipboardWrite(t *testing.T, initErr error, fn func(context.Context, clipboard.Format, []byte) error) {
	t.Helper()
	origInit := clipboardInit
	origWrite := clipboardWrite
	clipboardInit = func() error { return initErr }
	clipboardWrite = fn
	t.Cleanup(func() {
		clipboardInit = origInit
		clipboardWrite = origWrite
	})
}

func makeSamplePNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestWritePNGWritesFmtImage(t *testing.T) {
	want := makeSamplePNG(t)
	var gotFormat clipboard.Format
	var gotData []byte
	stubClipboardWrite(t, nil, func(ctx context.Context, format clipboard.Format, data []byte) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("clipboard write missing deadline")
		}
		gotFormat = format
		gotData = append([]byte(nil), data...)
		return nil
	})

	if err := WritePNG(want); err != nil {
		t.Fatalf("WritePNG: %v", err)
	}
	if gotFormat != clipboard.FmtImage {
		t.Fatalf("format = %v, want FmtImage", gotFormat)
	}
	if !bytes.Equal(gotData, want) {
		t.Fatalf("written bytes mismatch: got %d, want %d", len(gotData), len(want))
	}
}

func TestWritePNGPropagatesInitAndWriteErrors(t *testing.T) {
	stubClipboardWrite(t, errors.New("no display"), nil)
	if err := WritePNG(makeSamplePNG(t)); err == nil {
		t.Fatal("WritePNG succeeded when init failed")
	}

	stubClipboardWrite(t, nil, func(context.Context, clipboard.Format, []byte) error {
		return clipboard.ErrUnavailable
	})
	if err := WritePNG(makeSamplePNG(t)); !errors.Is(err, clipboard.ErrUnavailable) {
		t.Fatalf("WritePNG error = %v, want wrapped %v", err, clipboard.ErrUnavailable)
	}
}
