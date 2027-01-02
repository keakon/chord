package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
)

func (a *MainAgent) ServiceTier() config.ServiceTier {
	client, _, _, _ := a.llmSnapshot()
	if client == nil {
		return config.ServiceTierStandard
	}
	return client.ServiceTier()
}

func (a *MainAgent) EffectiveServiceTier() config.ServiceTier {
	client, runningRef := a.tuiFocusedLLMAndRef()
	if client == nil {
		return config.ServiceTierStandard
	}
	return a.effectiveDisplayServiceTier(client, runningRef)
}

func (a *MainAgent) SupportedServiceTiers() []config.ServiceTier {
	client, runningRef := a.tuiFocusedLLMAndRef()
	if client == nil {
		return []config.ServiceTier{config.ServiceTierStandard}
	}
	return a.supportedDisplayServiceTiers(client, runningRef)
}

// A pending pool target may not exist in the installed client. Its tier
// capabilities are still known from configuration, without installing it early.
func (a *MainAgent) supportedDisplayServiceTiers(client *llm.Client, ref string) []config.ServiceTier {
	if client != nil && client.ProviderForModelRef(ref) != nil {
		return client.SupportedServiceTiersForModelRef(ref)
	}
	base, _ := config.ParseModelRef(ref)
	provider, modelID, _ := strings.Cut(base, "/")
	cfg, ok := a.providerConfigByName(provider)
	if !ok {
		return []config.ServiceTier{config.ServiceTierStandard}
	}
	model := cfg.Models[modelID]
	return config.ServiceTiersFromSet(model.SupportedServiceTierSet(cfg.Preset, cfg.SupportedServiceTiers))
}

func (a *MainAgent) effectiveDisplayServiceTier(client *llm.Client, ref string) config.ServiceTier {
	if client == nil {
		return config.ServiceTierStandard
	}
	return client.EffectiveServiceTierForModelRef(ref)
}

func (a *MainAgent) applyServiceTierToClient(client *llm.Client) {
	if a == nil || client == nil {
		return
	}
	client.SetServiceTier(a.ServiceTier())
}

func (a *MainAgent) syncSubAgentServiceTier(tier config.ServiceTier) {
	if a == nil {
		return
	}
	for _, sub := range a.subs.snapshotSubAgents() {
		sub.setServiceTier(tier)
	}
}

func serviceTierUsage(tiers []config.ServiceTier) string {
	commands := make([]string, len(tiers))
	for i, tier := range tiers {
		commands[i] = "/tier " + string(tier)
	}
	return "Usage: " + strings.Join(commands, " | ")
}

func (a *MainAgent) handleTierCommand(content string, busy bool) {
	arg := strings.TrimSpace(strings.TrimPrefix(content, "/tier"))
	a.modelUpdateMu.Lock()
	client, _, _, _ := a.llmSnapshot()
	if client == nil {
		a.modelUpdateMu.Unlock()
		a.emitToTUI(ToastEvent{Message: "Service tier unavailable: no LLM client", Level: "error"})
		if !busy {
			a.setIdleAndDrainPending()
		}
		return
	}
	if arg == "" {
		usage := serviceTierUsage(a.SupportedServiceTiers())
		a.modelUpdateMu.Unlock()
		a.emitToTUI(ToastEvent{Message: usage, Level: "info"})
		if !busy {
			a.setIdleAndDrainPending()
		}
		return
	}

	tier := config.NormalizeServiceTier(arg)
	client.SetServiceTier(tier)
	a.modelUpdateMu.Unlock()
	a.syncSubAgentServiceTier(tier)

	a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Tier %s", tier), Level: "info"})
	if !busy {
		a.setIdleAndDrainPending()
	}
}
