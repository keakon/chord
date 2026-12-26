package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
)

func TestStdioTransportFiltersProgramResumeToken(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "env.txt")
	script := filepath.Join(dir, "dump-env.sh")
	content := "#!/bin/sh\nenv > \"$CHORD_TEST_MARKER\"\nexit 0\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	t.Setenv(identity.OSC7577TokenEnv, "parent-token")
	tr, err := NewStdioTransport(context.Background(), script, nil, []string{
		"CHORD_TEST_MARKER=" + marker,
		identity.OSC7577TokenEnv + "=configured-token",
		"osc7577_token=lowercase-token",
	})
	if err != nil {
		t.Fatalf("NewStdioTransport: %v", err)
	}
	defer tr.Close()

	select {
	case <-tr.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stdio child did not exit")
	}

	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read child environment: %v", err)
	}
	envText := string(data)
	for _, want := range []string{"CHORD_TEST_MARKER=" + marker, "PATH="} {
		if !strings.Contains(envText, want) {
			t.Fatalf("child environment missing %q: %s", want, envText)
		}
	}
	for _, leaked := range []string{"parent-token", "configured-token", "lowercase-token", identity.OSC7577TokenEnv + "=", "osc7577_token="} {
		if strings.Contains(envText, leaked) {
			t.Fatalf("child environment leaked %q: %s", leaked, envText)
		}
	}
}
