package lsp

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
)

const (
	goplsRuntimeDirEnv  = "XDG_RUNTIME_DIR"
	goplsRuntimeDirName = "run"
)

// serverLaunchEnv returns the environment for a language server process without
// mutating cfg.Env. The OSC 7577 resume token is never forwarded, even when
// configured explicitly. For gopls on non-Windows platforms, XDG_RUNTIME_DIR
// defaults to <stateDir>/run when neither cfg.Env nor the inherited process
// environment provides it, so -remote=auto reuses one daemon across sessions
// that inherit different TMPDIR values.
func serverLaunchEnv(name string, cfg config.LSPServerConfig, stateDir string) map[string]string {
	return serverLaunchEnvForGOOS(name, cfg, stateDir, runtime.GOOS)
}

func serverLaunchEnvForGOOS(name string, cfg config.LSPServerConfig, stateDir, goos string) map[string]string {
	env := maps.Clone(cfg.Env)
	if env == nil {
		env = make(map[string]string)
	}
	maps.DeleteFunc(env, func(key, _ string) bool {
		return strings.EqualFold(key, identity.OSC7577TokenEnv)
	})
	if goos == "windows" || !isGoplsServer(name, cfg) {
		return env
	}
	if _, ok := env[goplsRuntimeDirEnv]; ok {
		return env
	}
	if strings.TrimSpace(os.Getenv(goplsRuntimeDirEnv)) != "" {
		return env
	}
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return env
	}
	runtimeDir := filepath.Join(stateDir, goplsRuntimeDirName)
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		log.Warnf("lsp: create gopls runtime directory dir=%v error=%v", runtimeDir, err)
		return env
	}
	env[goplsRuntimeDirEnv] = runtimeDir
	return env
}
