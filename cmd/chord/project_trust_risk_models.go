package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/config"
)

func compareModelPoolHazards(base, applied map[string][]string) []projectTrustHazard {
	names := maps.Clone(applied)
	if names == nil {
		names = make(map[string][]string, len(base))
	}
	maps.Copy(names, base)

	var out []projectTrustHazard
	for _, name := range sortedMapKeys(names) {
		before, wasDefined := base[name]
		after, isDefined := applied[name]
		// The saved model selection matches the original reference, not its
		// canonical spelling. Rewriting a ref can change the startup target.
		if wasDefined == isDefined && slices.Equal(before, after) {
			continue
		}
		out = append(out, projectTrustHazard{
			Text:   "changes agent model pool routing",
			Detail: fmt.Sprintf("model pool %q target order: %s -> %s", name, modelPoolTargets(before, wasDefined), modelPoolTargets(after, isDefined)),
		})
	}
	return out
}

func modelPoolTargets(refs []string, defined bool) string {
	if !defined {
		return "not defined"
	}
	return fmt.Sprintf("%q", refs)
}

func compareMemoryHazard(base, applied *config.Config) (projectTrustHazard, bool) {
	if applied.Memory.Enabled == nil || !*applied.Memory.Enabled {
		return projectTrustHazard{}, false
	}
	before := strings.TrimSpace(base.Memory.ModelPool)
	after := strings.TrimSpace(applied.Memory.ModelPool)
	route := memoryPoolRoute(applied, after)
	if base.Memory.Enabled == nil || !*base.Memory.Enabled {
		return projectTrustHazard{
			Text:   "enables automatic extraction from project session history",
			Detail: "automatic memory extraction may send eligible prior project sessions to " + route,
		}, true
	}
	if before != after || (after != "" && !slices.Equal(base.ModelPools[before], applied.ModelPools[after])) {
		return projectTrustHazard{
			Text:   "changes automatic extraction routing for project session history",
			Detail: fmt.Sprintf("automatic memory extraction may send eligible prior project sessions to %s (previously %s)", route, memoryPoolRoute(base, before)),
		}, true
	}
	return projectTrustHazard{}, false
}

func memoryPoolRoute(cfg *config.Config, name string) string {
	if name == "" {
		return "the current main agent model pool"
	}
	refs, ok := cfg.ModelPools[name]
	return fmt.Sprintf("model pool %q (%s)", name, modelPoolTargets(refs, ok))
}

func thinkingTranslationRoute(merged, project *config.Config) (string, []string) {
	tt := config.EffectiveThinkingTranslation(merged, project)
	if tt == nil || strings.TrimSpace(tt.TargetLanguage) == "" {
		return "", nil
	}
	name := strings.TrimSpace(tt.ModelPool)
	return name, config.AuxModelPoolRefs(merged, project, name)
}

func compareThinkingTranslationHazard(base, merged, project *config.Config) (projectTrustHazard, bool) {
	after, afterRefs := thinkingTranslationRoute(merged, project)
	if len(afterRefs) == 0 {
		return projectTrustHazard{}, false
	}
	before, beforeRefs := thinkingTranslationRoute(base, nil)
	route := describeAuxModelPool(after, afterRefs)
	if len(beforeRefs) == 0 {
		return projectTrustHazard{
			Text:   "enables thinking translation request routing",
			Detail: "thinking translation may send assistant thinking blocks to " + route,
		}, true
	}
	if before == after && slices.Equal(beforeRefs, afterRefs) {
		return projectTrustHazard{}, false
	}
	return projectTrustHazard{
		Text:   "changes thinking translation request routing",
		Detail: fmt.Sprintf("thinking translation may send assistant thinking blocks to %s (previously %s)", route, describeAuxModelPool(before, beforeRefs)),
	}, true
}

func compareCompactionHazard(base, merged, project *config.Config) (projectTrustHazard, bool) {
	poolName := func(cfg *config.Config) string { return cfg.Context.Compaction.ModelPool }
	before := config.SelectAuxModelPoolName(base, nil, poolName)
	after := config.SelectAuxModelPoolName(merged, project, poolName)
	beforeRefs := config.AuxModelPoolRefs(base, nil, before)
	afterRefs := config.AuxModelPoolRefs(merged, project, after)
	if after != "" && len(afterRefs) == 0 || before == after && slices.Equal(beforeRefs, afterRefs) {
		return projectTrustHazard{}, false
	}
	return projectTrustHazard{
		Text:   "changes context compaction request routing",
		Detail: fmt.Sprintf("context compaction may send conversation history to %s (previously %s)", describeAuxModelPool(after, afterRefs), describeAuxModelPool(before, beforeRefs)),
	}, true
}

func describeAuxModelPool(name string, refs []string) string {
	if name == "" {
		return "the current main agent model pool"
	}
	if len(refs) == 0 {
		return fmt.Sprintf("unavailable model pool %q", name)
	}
	return fmt.Sprintf("model pool %q (%s)", name, modelPoolTargets(refs, true))
}
