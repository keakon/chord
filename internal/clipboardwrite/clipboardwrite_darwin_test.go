//go:build darwin

package clipboardwrite

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stubWriterCommand(t *testing.T, body string) {
	t.Helper()
	// The stub exercises the stream and error paths, not the product budget;
	// TestWritePNGTimesOutHungWriter covers the timeout with an injected short
	// budget. Keep the stub budget generous so a loaded machine does not turn
	// a slow fork/exec into a spurious timeout.
	origTimeout, origWaitDelay := writeTimeout, waitDelay
	writeTimeout, waitDelay = 30*time.Second, time.Second
	t.Cleanup(func() { writeTimeout, waitDelay = origTimeout, origWaitDelay })
	path := filepath.Join(t.TempDir(), "writer.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write writer stub: %v", err)
	}
	orig := newWriterCommand
	newWriterCommand = func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, path)
	}
	t.Cleanup(func() { newWriterCommand = orig })
}

func makeSamplePNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestWritePNGStreamsExactBytesToWriterStdin(t *testing.T) {
	want := makeSamplePNG(t)
	captured := filepath.Join(t.TempDir(), "captured.png")
	stubWriterCommand(t, "cat > "+captured)

	if err := WritePNG(want); err != nil {
		t.Fatalf("WritePNG: %v", err)
	}
	got, err := os.ReadFile(captured)
	if err != nil {
		t.Fatalf("read captured stdin: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("writer received %d bytes, want %d identical bytes", len(got), len(want))
	}
}

func TestWritePNGReportsWriterFailureWithoutLeakingStderr(t *testing.T) {
	stubWriterCommand(t, "echo 'writer exploded' >&2; exit 2")

	err := WritePNG(makeSamplePNG(t))
	if err == nil {
		t.Fatal("WritePNG succeeded with a failing writer")
	}
	if !strings.Contains(err.Error(), "clipboard image write unavailable") {
		t.Fatalf("WritePNG error = %v, want product-level message", err)
	}
	if strings.Contains(err.Error(), "writer exploded") {
		t.Fatalf("WritePNG error leaked stderr: %v", err)
	}
}

func TestWritePNGTimesOutHungWriter(t *testing.T) {
	stubWriterCommand(t, "sleep 5")
	origTimeout, origWaitDelay := writeTimeout, waitDelay
	writeTimeout, waitDelay = 100*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { writeTimeout, waitDelay = origTimeout, origWaitDelay })

	start := time.Now()
	err := WritePNG(makeSamplePNG(t))
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("WritePNG error = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("WritePNG took %v to give up on a hung writer", elapsed)
	}
}
