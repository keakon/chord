package llm

import (
	"time"

	"github.com/keakon/chord/internal/config"
)

// Only reviewed service acceptance records belong here. Provider configuration
// cannot populate the evidence list, which is empty until verification.
type responsesSteerEvidence struct {
	endpoint, model, project, credentialRef, credentialID string
	singleAgent                                           bool
	source                                                string
	verified, expires                                     time.Time
}

func (c *Client) ResponsesSteerEnabled() bool {
	pool, cursor := c.ModelPoolSnapshot()
	if len(pool) == 0 {
		return false
	}
	target := pool[cursor]
	r, ok := target.ProviderImpl.(*ResponsesProvider)
	p := target.ProviderConfig
	return ok && p != nil && r.provider == p && p.steerAllowed(p.APIURL(), target.ModelID, "")
}

func (p *ProviderConfig) steerAllowed(endpoint, model, credentialID string) bool {
	b := p.steerBinding
	if b == nil || b.Project == "" || b.CredentialRef == "" || len(p.steerEvidence) == 0 ||
		p.Type() != config.ProviderTypeResponses || p.IsCodexOAuthTransport() || !p.IsStreaming(model) ||
		!p.EffectiveResponsesWebsocket(false) || !requestOverridesEmpty(p.RequestOverrides(model)) ||
		p.APIURL() != endpoint || model == "" || p.codexShapeEmulated(model) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// A rotating pool cannot prove which credential will own the whole turn.
	if len(p.keyStates) != 1 {
		return false
	}
	key := p.keyStates[0]
	if key.Key == "" || key.Invalid || key.OAuthInfo != nil {
		return false
	}
	id := responsesSteerCredentialID(key.Key)
	if credentialID != "" && credentialID != id {
		return false
	}
	now := time.Now()
	for _, e := range p.steerEvidence {
		if e.endpoint == endpoint && e.model == model && e.project == b.Project &&
			e.credentialRef == b.CredentialRef && e.credentialID == id && e.singleAgent &&
			e.source != "" && !e.verified.IsZero() && !now.Before(e.verified) && now.Before(e.expires) {
			return true
		}
	}
	return false
}
