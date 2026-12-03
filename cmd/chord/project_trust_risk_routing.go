package main

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
)

// projectProviderRoute is the part of a provider declaration that decides
// where requests and credentials go and what is sent with them.
type projectProviderRoute struct {
	Settings config.ProviderConfig `json:"settings"`
	// Emulation is attached by the loader and excluded from the provider's
	// own JSON form, but it is part of what the provider sends.
	Emulation *config.EmulationConfig `json:"emulation,omitzero"`
	Proxy     string                  `json:"proxy,omitempty"`
}

// providerDestination drops the provider and model fields that only tune how
// requests reach an unchanged destination: timeouts, retries, rate limits,
// key rotation, compression, the User-Agent, and model limits, sampling, or
// cost metadata. Every other field stays compared, so a field that is not
// classified here is gated until it is. A model left with only tuning fields
// is dropped, so adding one to an existing provider needs no approval. The
// proxy is compared separately as the effective route.
func providerDestination(cfg config.ProviderConfig) config.ProviderConfig {
	cfg = applyRuntimeAPIBaseOverride(cfg)
	cfg.Proxy = nil
	cfg.ResponsesWebsocket = nil
	cfg.Stream = nil
	cfg.ResponseHeaderTimeout = 0
	cfg.NonStreamTimeout = nil
	cfg.StreamIdleTimeout = 0
	cfg.StreamTotalTimeout = 0
	cfg.WebSocketHandshakeTimeout = 0
	cfg.RateLimit = 0
	cfg.UserAgent = ""
	cfg.TrustHTTP400 = nil
	cfg.RetryAfterMaxS = nil
	cfg.SupportedServiceTiers = nil
	cfg.ParallelToolCalls = nil
	cfg.KeyRotation = ""
	cfg.KeyOrder = ""
	cfg.RetryBackoff = ""
	cfg.RetryDelayMS = nil
	cfg.Compress = ""
	var models map[string]config.ModelConfig
	for id, model := range cfg.Models {
		model.Name = ""
		model.Limit = config.ModelLimit{}
		model.Catalog = nil
		model.Modalities = nil
		model.SupportedServiceTiers = nil
		model.Stream = nil
		model.NonStreamTimeout = nil
		model.Compaction = nil
		model.Thinking = nil
		model.Reasoning = nil
		model.Text = nil
		model.ParallelToolCalls = nil
		model.PromptCache = nil
		model.Cost = nil
		model.Variants = nil
		if reflect.ValueOf(model).IsZero() {
			continue
		}
		if models == nil {
			models = make(map[string]config.ModelConfig)
		}
		models[id] = model
	}
	cfg.Models = models
	return cfg
}

// compareRequestRoutingHazard reports provider declarations whose destination
// or request content changed, and model or web-fetch proxy changes.
func compareRequestRoutingHazard(base, applied *config.Config) (projectTrustHazard, bool) {
	changed := make(map[string]projectProviderRoute)
	var details []string
	for _, name := range slices.Sorted(maps.Keys(applied.Providers)) {
		cfg := applied.Providers[name]
		old, existed := base.Providers[name]
		before, after := providerDestination(old), providerDestination(cfg)
		oldProxy := llm.ResolveEffectiveProxy(old.Proxy, base.Proxy)
		newProxy := llm.ResolveEffectiveProxy(cfg.Proxy, applied.Proxy)
		if existed && reflect.DeepEqual(before, after) && oldProxy == newProxy {
			continue
		}
		changed[name] = projectProviderRoute{Settings: after, Emulation: after.Emulation, Proxy: newProxy}
		shown := false
		if !existed || before.APIURL != after.APIURL {
			if url := disclosureEndpoint(after.APIURL); url != "" {
				details = append(details, fmt.Sprintf("provider %q model endpoint %s", name, url))
				shown = true
			}
		}
		if oldProxy != newProxy {
			details = append(details, fmt.Sprintf("provider %q model proxy %s", name, disclosedProxy(newProxy)))
			shown = true
		}
		if !shown {
			details = append(details, fmt.Sprintf("provider %q settings changed", name))
		}
	}
	material := struct {
		Providers     map[string]projectProviderRoute `json:"providers,omitempty"`
		GlobalProxy   *string                         `json:"global_proxy,omitzero"`
		WebFetchProxy *string                         `json:"web_fetch_proxy,omitzero"`
	}{Providers: changed}
	if applied.Proxy != base.Proxy {
		details = append(details, "global model proxy "+disclosedProxy(applied.Proxy))
		material.GlobalProxy = new(applied.Proxy)
	}
	oldWebFetchProxy := llm.ResolveEffectiveProxy(base.WebFetch.Proxy, base.Proxy)
	newWebFetchProxy := llm.ResolveEffectiveProxy(applied.WebFetch.Proxy, applied.Proxy)
	if oldWebFetchProxy != newWebFetchProxy {
		details = append(details, "web-fetch proxy "+disclosedProxy(newWebFetchProxy))
		material.WebFetchProxy = new(newWebFetchProxy)
	}
	if len(details) == 0 {
		return projectTrustHazard{}, false
	}
	return projectTrustHazard{
		Text:   "changes model or web-fetch request routing settings",
		Detail: strings.Join(details, "; "),
		Key:    projectTrustHazardKey("request-routing", material),
	}, true
}

func disclosedProxy(proxy string) string {
	if strings.TrimSpace(proxy) == "" {
		return "the default network route"
	}
	if proxy == "direct" {
		return "direct"
	}
	return disclosureEndpoint(proxy)
}
