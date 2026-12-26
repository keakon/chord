package lsp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
)

func TestServerLaunchEnvDefaultsGoplsRuntimeDir(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	stateDir := t.TempDir()
	cfg := config.LSPServerConfig{
		Command: "gopls",
		Env:     map[string]string{"GOGC": "50"},
	}

	env := serverLaunchEnvForGOOS("gopls", cfg, stateDir, "linux")

	wantDir := filepath.Join(stateDir, goplsRuntimeDirName)
	if got := env[goplsRuntimeDirEnv]; got != wantDir {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want %q", got, wantDir)
	}
	if got := env["GOGC"]; got != "50" {
		t.Fatalf("GOGC = %q, want 50", got)
	}
	if _, ok := cfg.Env[goplsRuntimeDirEnv]; ok {
		t.Fatalf("serverLaunchEnv mutated cfg.Env: %v", cfg.Env)
	}
	info, err := os.Stat(wantDir)
	if err != nil {
		t.Fatalf("stat runtime dir: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("runtime dir is not a directory: %s", wantDir)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dir mode = %v, want 0700", info.Mode().Perm())
	}
}

func TestServerLaunchEnvMatchesGoplsByCommandBasename(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	stateDir := t.TempDir()
	cfg := config.LSPServerConfig{Command: "/opt/tools/gopls"}

	env := serverLaunchEnvForGOOS("custom-go", cfg, stateDir, "linux")

	if got, want := env[goplsRuntimeDirEnv], filepath.Join(stateDir, goplsRuntimeDirName); got != want {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want %q", got, want)
	}
}

func TestServerLaunchEnvKeepsConfiguredRuntimeDir(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	stateDir := t.TempDir()
	cfg := config.LSPServerConfig{
		Command: "gopls",
		Env:     map[string]string{goplsRuntimeDirEnv: "/custom/run"},
	}

	env := serverLaunchEnvForGOOS("gopls", cfg, stateDir, "linux")

	if got := env[goplsRuntimeDirEnv]; got != "/custom/run" {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want /custom/run", got)
	}
	if _, err := os.Stat(filepath.Join(stateDir, goplsRuntimeDirName)); !os.IsNotExist(err) {
		t.Fatalf("runtime dir should not be created when configured: err=%v", err)
	}
}

func TestServerLaunchEnvLeavesInheritedRuntimeDirToProcessEnv(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "/inherited/run")
	stateDir := t.TempDir()
	cfg := config.LSPServerConfig{Command: "gopls"}

	env := serverLaunchEnvForGOOS("gopls", cfg, stateDir, "linux")

	if _, ok := env[goplsRuntimeDirEnv]; ok {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want inherited value left in process environment", env[goplsRuntimeDirEnv])
	}
	if _, err := os.Stat(filepath.Join(stateDir, goplsRuntimeDirName)); !os.IsNotExist(err) {
		t.Fatalf("runtime dir should not be created when inherited: err=%v", err)
	}
}

func TestServerLaunchEnvSkipsNonGoplsServer(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	stateDir := t.TempDir()
	cfg := config.LSPServerConfig{Command: "pyright-langserver"}

	env := serverLaunchEnvForGOOS("pyright", cfg, stateDir, "linux")

	if _, ok := env[goplsRuntimeDirEnv]; ok {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want none for non-gopls server", env[goplsRuntimeDirEnv])
	}
	if _, err := os.Stat(filepath.Join(stateDir, goplsRuntimeDirName)); !os.IsNotExist(err) {
		t.Fatalf("runtime dir should not be created for non-gopls server: err=%v", err)
	}
}

func TestServerLaunchEnvDropsOSC7577Token(t *testing.T) {
	cfg := config.LSPServerConfig{
		Command: "pyright-langserver",
		Env: map[string]string{
			identity.OSC7577TokenEnv: "configured-sentinel",
			"osc7577_token":          "configured-sentinel",
			"KEEP":                   "value",
		},
	}

	for _, goos := range []string{"linux", "windows"} {
		env := serverLaunchEnvForGOOS("pyright", cfg, t.TempDir(), goos)
		for key := range env {
			if key == identity.OSC7577TokenEnv || key == "osc7577_token" {
				t.Fatalf("%s: launch env kept %s", goos, key)
			}
		}
		if env["KEEP"] != "value" {
			t.Fatalf("%s: KEEP = %q, want value", goos, env["KEEP"])
		}
	}
	if cfg.Env[identity.OSC7577TokenEnv] != "configured-sentinel" {
		t.Fatal("serverLaunchEnvForGOOS mutated the shared config env")
	}
}

func TestServerLaunchEnvSkipsWindows(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	stateDir := t.TempDir()
	cfg := config.LSPServerConfig{Command: "gopls.exe"}

	env := serverLaunchEnvForGOOS("gopls", cfg, stateDir, "windows")

	if _, ok := env[goplsRuntimeDirEnv]; ok {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want none on Windows", env[goplsRuntimeDirEnv])
	}
	if _, err := os.Stat(filepath.Join(stateDir, goplsRuntimeDirName)); !os.IsNotExist(err) {
		t.Fatalf("runtime dir should not be created on Windows: err=%v", err)
	}
}

func TestServerLaunchEnvSkipsEmptyStateDir(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	cfg := config.LSPServerConfig{Command: "gopls"}

	env := serverLaunchEnvForGOOS("gopls", cfg, " ", "linux")

	if _, ok := env[goplsRuntimeDirEnv]; ok {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want none without a state dir", env[goplsRuntimeDirEnv])
	}
}

func TestServerLaunchEnvSkipsUnusableRuntimeDir(t *testing.T) {
	t.Setenv(goplsRuntimeDirEnv, "")
	stateDir := t.TempDir()
	blocked := filepath.Join(stateDir, "state")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	cfg := config.LSPServerConfig{
		Command: "gopls",
		Env:     map[string]string{"GOGC": "50"},
	}

	env := serverLaunchEnvForGOOS("gopls", cfg, blocked, "linux")

	if _, ok := env[goplsRuntimeDirEnv]; ok {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want none when the runtime dir cannot be created", env[goplsRuntimeDirEnv])
	}
	if got := env["GOGC"]; got != "50" {
		t.Fatalf("GOGC = %q, want 50", got)
	}
}

func TestNewManagerKeepsStateDirFromLocator(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	m := NewManager(&config.Config{}, root, nil, &config.PathLocator{StateDir: stateDir})
	if m.stateDir != stateDir {
		t.Fatalf("manager stateDir = %q, want %q", m.stateDir, stateDir)
	}
	if got := NewManager(&config.Config{}, root, nil, nil).stateDir; got != "" {
		t.Fatalf("manager stateDir = %q, want empty for nil locator", got)
	}
}
