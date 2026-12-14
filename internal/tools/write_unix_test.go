//go:build unix

package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/lsp"
)

func TestWriteToolRejectsNamedPipe(t *testing.T) {
	for _, name := range []string{"without reader", "with reader"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "output.pipe")
			if err := makeNamedPipeForTest(path); err != nil {
				t.Fatal(err)
			}
			openReader := func() int {
				t.Helper()
				fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { unix.Close(fd) })
				return fd
			}
			reader := -1
			if name == "with reader" {
				reader = openReader()
			}
			mgr := lsp.NewManager(&config.Config{}, dir, nil)
			args := mustMarshal(t, map[string]any{"path": path, "content": "payload"})
			done := make(chan struct{})
			var out string
			var err error
			go func() {
				defer close(done)
				out, err = (WriteTool{LSP: mgr}).Execute(context.Background(), args)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				openReader()
				select {
				case <-done:
					t.Fatal("write blocked waiting for a reader")
				case <-time.After(2 * time.Second):
					t.Fatal("write did not exit after opening a reader")
				}
			}
			if err == nil || !strings.Contains(err.Error(), "not a regular file") || out != "" {
				t.Errorf("write returned %q, %v", out, err)
			}
			if got := mgr.TouchedPaths(); len(got) != 0 {
				t.Errorf("touched paths = %v", got)
			}
			if reader >= 0 {
				var buf [1]byte
				if n, err := unix.Read(reader, buf[:]); n > 0 || err != nil && !errors.Is(err, unix.EAGAIN) {
					t.Errorf("pipe read = %d, %v, want no data", n, err)
				}
			}
		})
	}
}

func TestWriteToolRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "output.txt")
	for i, content := range []string{"longer content", "short", ""} {
		args := mustMarshal(t, map[string]any{"path": path, "content": content})
		if _, err := (WriteTool{}).Execute(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != content {
			t.Fatalf("read = %q, %v, want %q", got, err, content)
		}
		if i == 0 {
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected original permissions, got %v, %v", info, err)
		}
	}
}
