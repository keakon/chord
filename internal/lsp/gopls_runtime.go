package lsp

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
)

const (
	goplsRuntimeDirEnv  = "XDG_RUNTIME_DIR"
	goplsRuntimeDirName = "run"
	goplsTempDirName    = "tmp"
)

var goplsTempEnvKeys = [...]string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR"}

type goplsTempDirProbeKey struct {
	dir  string
	goos string
}

var (
	goplsTempDirProbeMu      sync.Mutex
	goplsTempDirProbeSuccess = make(map[goplsTempDirProbeKey]struct{})
)

// serverLaunchEnv returns the environment for a language server process without
// mutating cfg.Env. The OSC 7577 resume token is never forwarded, even when
// configured explicitly. For gopls, XDG_RUNTIME_DIR defaults to <stateDir>/run
// on non-Windows platforms, and unusable temporary directories are replaced
// with a verified fallback so the server can start after a TMPDIR disappears.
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
	if !isGoplsServer(name, cfg) {
		return env
	}
	if goos != "windows" {
		_, configured := env[goplsRuntimeDirEnv]
		if !configured && strings.TrimSpace(os.Getenv(goplsRuntimeDirEnv)) == "" {
			if dir := configuredGoplsRuntimeDir(stateDir); dir != "" {
				env[goplsRuntimeDirEnv] = dir
			}
		}
	}
	ensureGoplsTempEnv(env, stateDir, goos)
	return env
}

func configuredGoplsRuntimeDir(stateDir string) string {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return ""
	}
	runtimeDir := filepath.Join(stateDir, goplsRuntimeDirName)
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		log.Warnf("lsp: create gopls runtime directory dir=%v error=%v", runtimeDir, err)
		return ""
	}
	return runtimeDir
}

func ensureGoplsTempEnv(env map[string]string, stateDir, goos string) {
	stateDir = strings.TrimSpace(stateDir)
	var fallback string
	var resolved bool
	resolveFallback := func() string {
		if resolved {
			return fallback
		}
		resolved = true
		if stateDir != "" {
			dir := filepath.Join(stateDir, goplsTempDirName)
			if os.MkdirAll(dir, 0o700) == nil && usableGoplsTempDir(dir, goos) {
				fallback = dir
				return fallback
			}
		}
		candidates := []string{os.TempDir()}
		if goos == "windows" {
			if root := os.Getenv("SystemRoot"); root != "" {
				candidates = append(candidates, filepath.Join(root, "Temp"))
			}
		} else {
			candidates = append(candidates, "/tmp")
		}
		for _, candidate := range candidates {
			if candidate != "" && usableGoplsTempDir(candidate, goos) {
				fallback = candidate
				break
			}
		}
		return fallback
	}
	for _, key := range goplsTempEnvKeys {
		value, configured := env[key]
		invalidConfigured := false
		configuredKey := ""
		if goos == "windows" {
			configured = false
			if canonicalValue, ok := env[key]; ok {
				configured = true
				configuredKey = key
				value = canonicalValue
			}
			hasAlias := false
			aliasValue := ""
			for envKey, candidate := range env {
				if !strings.EqualFold(envKey, key) {
					continue
				}
				configured = true
				if configuredKey == "" {
					if !hasAlias {
						configuredKey = envKey
						aliasValue = candidate
						value = candidate
						hasAlias = true
					} else if candidate != aliasValue {
						invalidConfigured = true
					}
				}
				if candidate != "" && !usableGoplsTempDir(candidate, goos) {
					value = candidate
					invalidConfigured = true
				}
			}
		}
		if !configured {
			value = os.Getenv(key)
		}
		if !invalidConfigured && (value == "" || usableGoplsTempDir(value, goos)) {
			if goos == "windows" && configuredKey != "" {
				for envKey := range env {
					if strings.EqualFold(envKey, key) && envKey != configuredKey {
						delete(env, envKey)
					}
				}
			}
			continue
		}
		replacement := resolveFallback()
		if replacement == "" {
			if goos == "windows" {
				for envKey := range env {
					if strings.EqualFold(envKey, key) {
						delete(env, envKey)
					}
				}
			}
			env[key] = ""
			log.Warnf("lsp: gopls temp directory unusable key=%s path=%v; no usable replacement found, clearing it", key, value)
			continue
		}
		if goos == "windows" {
			for envKey := range env {
				if strings.EqualFold(envKey, key) {
					delete(env, envKey)
				}
			}
		}
		env[key] = replacement
		log.Warnf("lsp: gopls temp directory unusable key=%s path=%v; using %v", key, value, replacement)
	}
}

func usableGoplsTempDir(dir, goos string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	probe, err := os.CreateTemp(dir, ".chord-gopls-tmp-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	cleanup := func() {
		_ = probe.Close()
		_ = os.Remove(name)
	}
	if _, err := probe.WriteString("#!/bin/sh\nexit 0\n"); err != nil {
		cleanup()
		return false
	}
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return false
	}
	if goos != "windows" {
		if err := os.Chmod(name, 0o700); err != nil {
			_ = os.Remove(name)
			return false
		}
		key := goplsTempDirProbeKey{dir: filepath.Clean(dir), goos: goos}
		goplsTempDirProbeMu.Lock()
		if _, ok := goplsTempDirProbeSuccess[key]; !ok {
			if err := exec.Command(name).Run(); err != nil {
				goplsTempDirProbeMu.Unlock()
				_ = os.Remove(name)
				return false
			}
			goplsTempDirProbeSuccess[key] = struct{}{}
		}
		goplsTempDirProbeMu.Unlock()
	}
	_ = os.Remove(name)
	return true
}
