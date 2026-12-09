package config

import (
	"slices"
	"testing"
)

func TestConfigEffectiveHelpers(t *testing.T) {
	truePtr := true
	falsePtr := false

	if !EffectiveResponsesWebsocket(" CODEX ", nil) {
		t.Fatal("codex preset should default websocket on")
	}
	if EffectiveResponsesWebsocket("codex", &falsePtr) {
		t.Fatal("provider override false should disable websocket")
	}
	if !EffectiveResponsesWebsocket("other", &truePtr) {
		t.Fatal("provider override true should enable websocket")
	}
	if got := EffectiveRequestCompression(" CODEX ", ""); got != RequestCompressionZstd {
		t.Fatalf("codex preset with unset compress = %q, want %q", got, RequestCompressionZstd)
	}
	if got := EffectiveRequestCompression("codex", RequestCompressionGzip); got != RequestCompressionGzip {
		t.Fatalf("explicit gzip should survive the preset default, got %q", got)
	}
	if got := EffectiveRequestCompression("codex", RequestCompressionOff); got != "" {
		t.Fatalf("explicit off should disable compression, got %q", got)
	}
	if got := EffectiveRequestCompression("openai", ""); got != "" {
		t.Fatalf("non-codex preset with unset compress = %q, want uncompressed", got)
	}
	if got := EffectiveRequestCompression("openai", RequestCompressionZstd); got != RequestCompressionZstd {
		t.Fatalf("explicit zstd on a non-codex preset = %q, want it honored", got)
	}
	if !EffectiveStore(&falsePtr, &truePtr) {
		t.Fatal("model Store should override provider Store")
	}
	if !EffectiveStore(&truePtr, nil) {
		t.Fatal("provider Store should be used when model Store nil")
	}
	if EffectiveStore(nil, nil) {
		t.Fatal("nil Store values should default false")
	}

	compat := &ThinkingToolcallCompatConfig{Enabled: &truePtr}
	if !compat.EnabledValue() {
		t.Fatal("EnabledValue should read true pointer")
	}
	if (&ThinkingToolcallCompatConfig{Enabled: &falsePtr}).EnabledValue() {
		t.Fatal("EnabledValue should read false pointer")
	}
	if (*ThinkingToolcallCompatConfig)(nil).EnabledValue() {
		t.Fatal("nil compat should default false")
	}

	cache := &PromptCacheConfig{CacheTools: &truePtr}
	if !cache.CacheToolsEnabled() {
		t.Fatal("CacheToolsEnabled should read true pointer")
	}
	if (*PromptCacheConfig)(nil).CacheToolsEnabled() {
		t.Fatal("nil prompt cache should default false")
	}
}

func TestModelConfigEffectiveAccessors(t *testing.T) {
	m := ModelConfig{
		Modalities:  &ModelModalities{Input: []string{"text", "pdf"}},
		Text:        &TextConfig{Verbosity: "high"},
		Thinking:    &ThinkingConfig{Type: "adaptive", Effort: "medium", Display: "summary"},
		PromptCache: &PromptCacheConfig{Mode: "auto"},
	}
	if !m.SupportsInput("pdf") || m.SupportsInput("image") {
		t.Fatalf("SupportsInput with explicit modalities unexpected")
	}
	defaultModalities := ModelConfig{}
	if !defaultModalities.SupportsInput("text") || defaultModalities.SupportsInput("image") || defaultModalities.SupportsInput("pdf") {
		t.Fatalf("SupportsInput defaults unexpected")
	}
	if m.EffectiveTextVerbosity() != "high" || m.EffectiveThinkingType() != "adaptive" || m.EffectiveThinkingEffort() != "medium" || m.EffectiveThinkingDisplay() != "summary" || m.EffectivePromptCacheMode() != "auto" {
		t.Fatalf("unexpected model effective accessors: %+v", m)
	}
	if (ModelConfig{}).EffectivePromptCacheMode() != "explicit" {
		t.Fatal("prompt cache mode should default explicit")
	}
	if tiers := (&ModelConfig{}).SupportedServiceTierSet(ProviderPresetCodex, nil); !tiers[ServiceTierFast] || !tiers[ServiceTierSlow] {
		t.Fatal("preset: codex should default to fast and slow service tiers")
	}
	if len((&ModelConfig{}).SupportedServiceTierSet("", nil)) != 0 {
		t.Fatal("non-codex preset should default service tiers to false")
	}
	tiers := (&ModelConfig{SupportedServiceTiers: []ServiceTier{ServiceTierSlow}}).SupportedServiceTierSet(ProviderPresetCodex, nil)
	if tiers[ServiceTierFast] || !tiers[ServiceTierSlow] {
		t.Fatalf("supported_service_tiers should override defaults, got %#v", tiers)
	}

	providerTiers := []ServiceTier{ServiceTierFast, ServiceTierSlow}
	if tiers := (&ModelConfig{}).SupportedServiceTierSet("", providerTiers); !tiers[ServiceTierSlow] {
		t.Fatal("provider supported_service_tiers should act as model default")
	}
	modelOverride := (&ModelConfig{SupportedServiceTiers: []ServiceTier{ServiceTierFast}}).SupportedServiceTierSet("", providerTiers)
	if !modelOverride[ServiceTierFast] || modelOverride[ServiceTierSlow] {
		t.Fatalf("model supported_service_tiers should override provider default, got %#v", modelOverride)
	}
	if NormalizeServiceTier(" FAST ") != ServiceTierFast {
		t.Fatal("NormalizeServiceTier should fold fast input")
	}
	if NormalizeServiceTier("") != ServiceTierStandard {
		t.Fatal("empty service tier should default to standard")
	}
	pricing := ModelCost{
		Input:                  1,
		Output:                 2,
		CacheRead:              0.1,
		ServiceTierMultipliers: &ServiceTierMultipliers{Fast: 2, Slow: 0.5},
		InputTiers:             []ModelCostInputTier{{AboveInputTokens: 100, Input: 3, Output: 4, CacheRead: 0.3, CacheWrite1h: 5}},
	}
	resolved := pricing.ResolvePricing(50, ServiceTierStandard)
	if resolved.Input != 1 || resolved.Output != 2 || resolved.CacheWrite != 1 || resolved.CacheWrite1h != 1 || resolved.InputTierAboveTokens != -1 || resolved.ServiceTierMultiplier != 1 {
		t.Fatalf("unexpected base pricing resolution: %+v", resolved)
	}
	resolved = pricing.ResolvePricing(101, ServiceTierFast)
	if resolved.Input != 6 || resolved.Output != 8 || resolved.CacheRead != 0.6 || resolved.CacheWrite != 6 || resolved.CacheWrite1h != 10 {
		t.Fatalf("unexpected tier pricing resolution: %+v", resolved)
	}
	if resolved.InputTierAboveTokens != 100 || resolved.ServiceTier != ServiceTierFast || resolved.ServiceTierMultiplier != 2 {
		t.Fatalf("unexpected resolved metadata: %+v", resolved)
	}
	v := ModelVariant{Text: &TextConfig{Verbosity: "low"}, Thinking: &ThinkingConfig{Type: "enabled"}}
	if v.EffectiveTextVerbosity() != "low" || v.EffectiveThinkingType() != "enabled" {
		t.Fatalf("unexpected variant effective accessors: %+v", v)
	}
}

func TestUltrafastServiceTierIsSelectableOnlyWhenDeclared(t *testing.T) {
	if NormalizeServiceTier(" ULTRAFAST ") != ServiceTierUltrafast {
		t.Fatal("NormalizeServiceTier should fold ultrafast input")
	}
	preset := (&ModelConfig{}).SupportedServiceTierSet(ProviderPresetCodex, nil)
	if preset[ServiceTierUltrafast] {
		t.Fatal("preset: codex must not default to the ultrafast tier")
	}
	declared := (&ModelConfig{SupportedServiceTiers: []ServiceTier{ServiceTierUltrafast}}).SupportedServiceTierSet(ProviderPresetCodex, nil)
	if !declared[ServiceTierUltrafast] || declared[ServiceTierFast] || declared[ServiceTierSlow] {
		t.Fatalf("explicit ultrafast declaration = %#v, want only ultrafast", declared)
	}
	providerDeclared := (&ModelConfig{}).SupportedServiceTierSet("", []ServiceTier{ServiceTierUltrafast})
	if !providerDeclared[ServiceTierUltrafast] {
		t.Fatal("provider-level supported_service_tiers should expose ultrafast")
	}
}

func TestUltrafastServiceTierMultiplierRequiresExplicitValue(t *testing.T) {
	pricing := ModelCost{Input: 1, Output: 2}
	resolved := pricing.ResolvePricing(0, ServiceTierUltrafast)
	if resolved.ServiceTier != ServiceTierUltrafast || resolved.ServiceTierMultiplier != 1 || resolved.Input != 1 || resolved.Output != 2 {
		t.Fatalf("default ultrafast pricing = %+v, want multiplier 1 without guessing", resolved)
	}
	pricing.ServiceTierMultipliers = &ServiceTierMultipliers{Ultrafast: 3}
	resolved = pricing.ResolvePricing(0, ServiceTierUltrafast)
	if resolved.ServiceTierMultiplier != 3 || resolved.Input != 3 || resolved.Output != 6 {
		t.Fatalf("explicit ultrafast pricing = %+v, want multiplier 3", resolved)
	}
	if got := pricing.ResolvePricing(0, ServiceTierStandard).ServiceTierMultiplier; got != 1 {
		t.Fatalf("standard multiplier = %v, want 1", got)
	}
}

func TestArbitraryServiceTierIsPreserved(t *testing.T) {
	const priority = ServiceTier("Priority")
	if got := NormalizeServiceTier(" Priority "); got != priority {
		t.Fatalf("NormalizeServiceTier = %q, want %q", got, priority)
	}

	pricing := ModelCost{Input: 1, Output: 2}
	resolved := pricing.ResolvePricing(0, priority)
	if resolved.ServiceTier != priority || resolved.ServiceTierMultiplier != 1 || resolved.Input != 1 || resolved.Output != 2 {
		t.Fatalf("arbitrary tier pricing = %+v, want preserved tier with multiplier 1", resolved)
	}

	tiers := (&ModelConfig{SupportedServiceTiers: []ServiceTier{priority}}).SupportedServiceTierSet("", nil)
	if !tiers[priority] {
		t.Fatalf("supported tier set = %#v, want %q", tiers, priority)
	}
	if got := ServiceTiersFromSet(tiers); !slices.Equal(got, []ServiceTier{ServiceTierStandard, priority}) {
		t.Fatalf("ServiceTiersFromSet = %#v, want [standard %s]", got, priority)
	}
}
