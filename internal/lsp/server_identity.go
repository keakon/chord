package lsp

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/config"
)

func matchesServerIdentity(name, command string, identities ...string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	command = strings.ToLower(filepath.Base(command))
	for _, suffix := range []string{".exe", ".cmd", ".bat"} {
		command = strings.TrimSuffix(command, suffix)
	}
	return slices.Contains(identities, name) || slices.Contains(identities, command)
}

func isGoplsServer(name string, cfg config.LSPServerConfig) bool {
	return matchesServerIdentity(name, cfg.Command, "gopls")
}

func isPyrightServer(name string, cfg config.LSPServerConfig) bool {
	return matchesServerIdentity(name, cfg.Command, "pyright", "pyright-langserver", "basedpyright", "basedpyright-langserver")
}

func isTypeScriptServer(name string, cfg config.LSPServerConfig) bool {
	return matchesServerIdentity(name, cfg.Command, "typescript", "typescript-language-server")
}

func effectiveRootMarkers(name string, cfg config.LSPServerConfig) []string {
	if len(cfg.RootMarkers) > 0 {
		return cfg.RootMarkers
	}
	if matchesServerIdentity(name, cfg.Command, "gopls") {
		return []string{"go.work", "go.mod"}
	}
	if isPyrightServer(name, cfg) {
		return []string{"pyrightconfig.json", "pyproject.toml", "requirements.txt"}
	}
	if isTypeScriptServer(name, cfg) {
		return []string{"tsconfig.json", "jsconfig.json", "package.json"}
	}
	return nil
}

// usesPythonVenvRootSignal reports whether default Pyright workspace-root
// discovery should also treat a directory holding a valid virtual environment
// as a project root. An explicit root_markers list replaces every automatic
// root signal, including this one.
func usesPythonVenvRootSignal(name string, cfg config.LSPServerConfig) bool {
	return len(cfg.RootMarkers) == 0 && isPyrightServer(name, cfg)
}
