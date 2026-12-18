package agent

import (
	"maps"
	"slices"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

type toolRequestBinding struct {
	sessionDir         string
	projectSessionsDir string
	contentRoot        string
	sessionEpoch       uint64
	visibleToolNames   map[string]struct{}
	artifactRefAliases tools.ArtifactRefAliasMap
	ruleset            permission.Ruleset
	pathScope          permission.PathScope
}

func (t *Turn) setToolRequestBinding(binding toolRequestBinding) {
	if t == nil {
		return
	}
	binding = cloneToolRequestBinding(binding)
	t.toolRequestBindingMu.Lock()
	t.toolRequestBinding = binding
	t.hasToolRequestBinding = true
	t.toolRequestBindingMu.Unlock()
}

func (t *Turn) toolRequestBindingSnapshot() (toolRequestBinding, bool) {
	if t == nil {
		return toolRequestBinding{}, false
	}
	t.toolRequestBindingMu.RLock()
	binding, ok := t.toolRequestBinding, t.hasToolRequestBinding
	t.toolRequestBindingMu.RUnlock()
	if !ok {
		return toolRequestBinding{}, false
	}
	binding = cloneToolRequestBinding(binding)
	return binding, true
}

func cloneToolRequestBinding(binding toolRequestBinding) toolRequestBinding {
	binding.visibleToolNames = maps.Clone(binding.visibleToolNames)
	binding.artifactRefAliases = tools.CloneArtifactRefAliasMap(binding.artifactRefAliases)
	binding.ruleset = slices.Clone(binding.ruleset)
	binding.pathScope.Roots = slices.Clone(binding.pathScope.Roots)
	binding.pathScope.Containers = slices.Clone(binding.pathScope.Containers)
	return binding
}
