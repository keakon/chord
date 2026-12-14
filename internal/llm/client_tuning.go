package llm

import (
	"maps"
	"slices"

	"github.com/keakon/chord/internal/config"
)

func geminiLevelFromThinking(t *config.ThinkingConfig) string {
	if t == nil {
		return ""
	}
	return t.Level
}

// tuningFromModel builds a RequestTuning from a ModelConfig. Provider-level
// defaults (parallel_tool_calls) act as the base; model fields override them
// and variants override the result via mergeVariantTuning.
func tuningFromModel(m config.ModelConfig, providerPreset string, providerTiers []config.ServiceTier, providerParallelToolCalls *bool) RequestTuning {
	var t RequestTuning
	t.SupportedServiceTiers = (&m).SupportedServiceTierSet(providerPreset, providerTiers)
	t.Anthropic = mergeAnthropicThinkingTuning(t.Anthropic, m.Thinking)
	t.Anthropic.PromptCacheMode = m.EffectivePromptCacheMode()
	if m.PromptCache != nil {
		t.Anthropic.PromptCacheTTL = m.PromptCache.TTL
		t.Anthropic.CacheTools = m.PromptCache.CacheToolsEnabled()
	}
	if m.Reasoning != nil {
		t.OpenAI.ReasoningEffort = m.Reasoning.Effort
		t.OpenAI.ReasoningSummary = m.Reasoning.Summary
		t.OpenAI.ReasoningEffortMap = cloneReasoningEffortMap(m.Reasoning.EffortMap)
	}
	t.OpenAI.TextVerbosity = m.EffectiveTextVerbosity()
	if providerParallelToolCalls != nil {
		t.OpenAI.ParallelToolCalls = new(*providerParallelToolCalls)
	}
	if m.ParallelToolCalls != nil {
		t.OpenAI.ParallelToolCalls = new(*m.ParallelToolCalls)
	}
	if m.Thinking != nil {
		if m.Thinking.Budget != 0 {
			t.Gemini.ThinkingBudget = new(m.Thinking.Budget)
		}
		t.Gemini.ThinkingLevel = geminiLevelFromThinking(m.Thinking)
		if m.Thinking.IncludeThoughts != nil {
			t.Gemini.IncludeThoughts = new(*m.Thinking.IncludeThoughts)
		}
	}
	return t
}

// geminiServiceTierWireValue maps the generic tier to the native Gemini
// serviceTier value. Google's endpoint uses priority/flex; a compatible gateway
// receives the generic value unchanged.
func geminiServiceTierWireValue(provider *ProviderConfig, tier config.ServiceTier) string {
	if provider != nil && provider.Type() == config.ProviderTypeGenerateContent && config.IsOfficialGeminiAPIURL(provider.APIURL()) {
		switch tier {
		case config.ServiceTierFast:
			return "priority"
		case config.ServiceTierSlow:
			return "flex"
		}
	}
	return string(tier)
}

func serviceTierTuning(t RequestTuning, tier config.ServiceTier, provider *ProviderConfig) RequestTuning {
	tier = config.NormalizeServiceTier(string(tier))
	if tier == config.ServiceTierStandard {
		return t
	}
	// An explicitly configured tier goes on the wire even when the model
	// config does not declare it; the provider decides whether to honor or
	// reject it. Silently dropping it would make the request pricing disagree
	// with the wire request.
	t.Anthropic.ServiceTier = string(tier)
	t.Gemini.ServiceTier = geminiServiceTierWireValue(provider, tier)
	switch tier {
	case config.ServiceTierFast:
		// Align with Codex: "fast" is a service tier / transport-level acceleration.
		// It should NOT change behavior knobs like reasoning effort / verbosity.
		//
		// - OpenAI: set service_tier="fast" on both wires.
		// - Anthropic: set speed="fast" on wire (mapped from the same service tier).
		// - Gemini: serviceTier is mapped for the target endpoint below.
		t.OpenAI.ServiceTier = "fast"
	case config.ServiceTierUltrafast:
		// Ultrafast is a user-selectable tier. OpenAI carries it verbatim on
		// both wires, like every other explicitly configured tier.
		t.OpenAI.ServiceTier = "ultrafast"
	case config.ServiceTierSlow:
		// OpenAI exposes the lower-cost/lower-priority tier as flex. Anthropic
		// receives the configured tier verbatim through the assignment above.
		t.OpenAI.ServiceTier = "flex"
	default:
		// Preserve a provider-specific explicit tier instead of downgrading
		// the wire request to the default tier. The provider decides whether
		// to honor or reject it.
		t.OpenAI.ServiceTier = string(tier)
	}
	return t
}

// mergeAnthropicThinkingTuning overlays Anthropic thinking fields according to
// the effective thinking type. Only fields that belong to the resolved type are
// carried forward; switching types clears inherited fields from the old type so
// manual/adaptive/disabled settings do not mix.
func mergeAnthropicThinkingTuning(base AnthropicTuning, thinking *config.ThinkingConfig) AnthropicTuning {
	if thinking == nil {
		return base
	}
	nextType := thinking.EffectiveType()
	prevType := base.ThinkingType
	if nextType != "" {
		if nextType != prevType {
			switch nextType {
			case "enabled":
				base.ThinkingBudget = 0
				base.ThinkingEffort = ""
			case "adaptive":
				base.ThinkingBudget = 0
				base.ThinkingEffort = ""
			case "disabled":
				base.ThinkingBudget = 0
				base.ThinkingEffort = ""
				base.ThinkingDisplay = ""
			}
		}
		base.ThinkingType = nextType
	}
	switch base.ThinkingType {
	case "enabled":
		if thinking.Effort != "" {
			base.ThinkingEffort = thinking.Effort
		}
		if thinking.Budget > 0 {
			base.ThinkingBudget = thinking.Budget
		}
		if thinking.Display != "" {
			base.ThinkingDisplay = thinking.Display
		}
	case "adaptive":
		if thinking.Effort != "" {
			base.ThinkingEffort = thinking.Effort
		}
		if thinking.Display != "" {
			base.ThinkingDisplay = thinking.Display
		}
	case "disabled":
		// No additional thinking fields are parsed in disabled mode.
	case "":
		// No effective type: ignore type-specific knobs until a type is selected.
	}
	return base
}

// mergeVariantTuning overlays a named variant's fields onto a base tuning.
// Only non-zero/non-empty fields in the variant overwrite the base.
func mergeVariantTuning(base RequestTuning, v config.ModelVariant) RequestTuning {
	base.Anthropic = mergeAnthropicThinkingTuning(base.Anthropic, v.Thinking)
	if v.PromptCache != nil {
		if v.PromptCache.Mode != "" {
			base.Anthropic.PromptCacheMode = v.PromptCache.Mode
		}
		if v.PromptCache.TTL != "" {
			base.Anthropic.PromptCacheTTL = v.PromptCache.TTL
		}
		if v.PromptCache.CacheTools != nil {
			base.Anthropic.CacheTools = *v.PromptCache.CacheTools
		}
	}
	if v.Reasoning != nil {
		if v.Reasoning.Effort != "" {
			base.OpenAI.ReasoningEffort = v.Reasoning.Effort
		}
		if v.Reasoning.Summary != "" {
			base.OpenAI.ReasoningSummary = v.Reasoning.Summary
		}
		if v.Reasoning.EffortMap != nil {
			base.OpenAI.ReasoningEffortMap = cloneReasoningEffortMap(v.Reasoning.EffortMap)
		}
	}
	if tv := v.EffectiveTextVerbosity(); tv != "" {
		base.OpenAI.TextVerbosity = tv
	}
	if v.ParallelToolCalls != nil {
		base.OpenAI.ParallelToolCalls = new(*v.ParallelToolCalls)
	}
	if v.Thinking != nil {
		if v.Thinking.Budget != 0 {
			base.Gemini.ThinkingBudget = new(v.Thinking.Budget)
		}
		if lvl := geminiLevelFromThinking(v.Thinking); lvl != "" {
			base.Gemini.ThinkingLevel = lvl
		}
		if v.Thinking.IncludeThoughts != nil {
			base.Gemini.IncludeThoughts = new(*v.Thinking.IncludeThoughts)
		}
	}
	return base
}

func cloneServiceTiers(tiers map[config.ServiceTier]bool) map[config.ServiceTier]bool {
	if tiers == nil {
		return nil
	}
	out := make(map[config.ServiceTier]bool, len(tiers))
	maps.Copy(out, tiers)
	return out
}

// cloneReasoningEffortMap deep-copies a reasoning effort map so merged tunings
// never alias the model/variant config or a request-local tuning reused by a
// later merge.
func cloneReasoningEffortMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

func cloneRequestTuning(tuning RequestTuning) RequestTuning {
	copy := tuning
	if tuning.ReplayCompat != nil {
		copy.ReplayCompat = new(int)
		*copy.ReplayCompat = *tuning.ReplayCompat
	}
	if tuning.Anthropic.Temperature != nil {
		copy.Anthropic.Temperature = new(*tuning.Anthropic.Temperature)
	}
	if tuning.OpenAI.ParallelToolCalls != nil {
		copy.OpenAI.ParallelToolCalls = new(*tuning.OpenAI.ParallelToolCalls)
	}
	copy.OpenAI.ReasoningEffortMap = cloneReasoningEffortMap(tuning.OpenAI.ReasoningEffortMap)
	if tuning.Gemini.ThinkingBudget != nil {
		copy.Gemini.ThinkingBudget = new(*tuning.Gemini.ThinkingBudget)
	}
	if tuning.Gemini.IncludeThoughts != nil {
		copy.Gemini.IncludeThoughts = new(*tuning.Gemini.IncludeThoughts)
	}
	copy.SupportedServiceTiers = cloneServiceTiers(tuning.SupportedServiceTiers)
	if tuning.HostedTool != nil {
		hosted := *tuning.HostedTool
		hosted.Messages = slices.Clone(hosted.Messages)
		copy.HostedTool = &hosted
	}
	return copy
}

func mergeRequestTuning(base, tuning RequestTuning) RequestTuning {
	if tuning.DisableReasoning {
		base.DisableReasoning = true
	}
	if tuning.ReplayCompat != nil && (base.ReplayCompat == nil || *tuning.ReplayCompat > *base.ReplayCompat) {
		base.ReplayCompat = new(int)
		*base.ReplayCompat = *tuning.ReplayCompat
	}
	if tuning.Anthropic.ThinkingType != "" {
		base.Anthropic.ThinkingType = tuning.Anthropic.ThinkingType
	}
	if tuning.Anthropic.ThinkingBudget != 0 {
		base.Anthropic.ThinkingBudget = tuning.Anthropic.ThinkingBudget
	}
	if tuning.Anthropic.ThinkingEffort != "" {
		base.Anthropic.ThinkingEffort = tuning.Anthropic.ThinkingEffort
	}
	if tuning.Anthropic.ThinkingDisplay != "" {
		base.Anthropic.ThinkingDisplay = tuning.Anthropic.ThinkingDisplay
	}
	if tuning.Anthropic.PromptCacheMode != "" {
		base.Anthropic.PromptCacheMode = tuning.Anthropic.PromptCacheMode
	}
	if tuning.Anthropic.PromptCacheTTL != "" {
		base.Anthropic.PromptCacheTTL = tuning.Anthropic.PromptCacheTTL
	}
	if tuning.Anthropic.CacheTools {
		base.Anthropic.CacheTools = true
	}
	if tuning.Anthropic.CacheBoundary.Valid {
		base.Anthropic.CacheBoundary = tuning.Anthropic.CacheBoundary
	}
	if tuning.Anthropic.CacheLatestBoundary.Valid {
		base.Anthropic.CacheLatestBoundary = tuning.Anthropic.CacheLatestBoundary
	}
	if tuning.Anthropic.ServiceTier != "" {
		base.Anthropic.ServiceTier = tuning.Anthropic.ServiceTier
	}
	if tuning.Anthropic.ToolChoice != "" {
		base.Anthropic.ToolChoice = tuning.Anthropic.ToolChoice
	}
	if tuning.Anthropic.Temperature != nil {
		base.Anthropic.Temperature = new(*tuning.Anthropic.Temperature)
	}
	if tuning.OpenAI.ReasoningEffort != "" {
		base.OpenAI.ReasoningEffort = tuning.OpenAI.ReasoningEffort
	}
	if tuning.OpenAI.ReasoningSummary != "" {
		base.OpenAI.ReasoningSummary = tuning.OpenAI.ReasoningSummary
	}
	if tuning.OpenAI.ReasoningEffortMap != nil {
		base.OpenAI.ReasoningEffortMap = cloneReasoningEffortMap(tuning.OpenAI.ReasoningEffortMap)
	}
	if tuning.OpenAI.TextVerbosity != "" {
		base.OpenAI.TextVerbosity = tuning.OpenAI.TextVerbosity
	}
	if tuning.OpenAI.ParallelToolCalls != nil {
		base.OpenAI.ParallelToolCalls = new(*tuning.OpenAI.ParallelToolCalls)
	}
	if tuning.OpenAI.ToolChoice != "" {
		base.OpenAI.ToolChoice = tuning.OpenAI.ToolChoice
	}
	if tuning.Gemini.ToolChoice != "" {
		base.Gemini.ToolChoice = tuning.Gemini.ToolChoice
	}
	if tuning.Gemini.ServiceTier != "" {
		base.Gemini.ServiceTier = tuning.Gemini.ServiceTier
	}
	if tuning.Gemini.ThinkingBudget != nil {
		base.Gemini.ThinkingBudget = new(*tuning.Gemini.ThinkingBudget)
	}
	if tuning.Gemini.ThinkingLevel != "" {
		base.Gemini.ThinkingLevel = tuning.Gemini.ThinkingLevel
	}
	if tuning.Gemini.IncludeThoughts != nil {
		base.Gemini.IncludeThoughts = new(*tuning.Gemini.IncludeThoughts)
	}
	if len(tuning.SupportedServiceTiers) > 0 {
		base.SupportedServiceTiers = cloneServiceTiers(tuning.SupportedServiceTiers)
	}
	if tuning.HostedTool != nil {
		hosted := *tuning.HostedTool
		hosted.Messages = slices.Clone(hosted.Messages)
		base.HostedTool = &hosted
	}
	if tuning.ResponsesSteer != nil {
		base.ResponsesSteer = tuning.ResponsesSteer
	}
	base.ResponsesSteerContinuation = base.ResponsesSteerContinuation || tuning.ResponsesSteerContinuation
	return base
}
