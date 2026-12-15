package agent

import (
	"crypto/sha256"
	"time"

	"github.com/keakon/chord/internal/agent/promptcache"
	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/message"
)

// noteCacheExpectation compares the outgoing request against the previous
// request sent to the same running model ref and returns usage diagnostics
// that attribute cache misses: if actual cache_read is far below
// cache_expected_tokens, cache routing or retention may explain the shortfall;
// if cache_prefix_divergence is small, chord itself mutated an early message
// (e.g. context reduction) and the miss is self-inflicted. The provider-
// reported usage for the current response, when available, resolves the
// attribution into cache_outcome. It then records the current request as the
// new expectation for that ref.
//
// Transient tails are excluded only when the selected renderer has an explicit
// cache boundary before them. Other protocols compare the full sent request.
func (a *MainAgent) noteCacheExpectation(modelRef string, messages []message.Message, tailOverlayCount int, toolDefHash [sha256.Size]byte, sentAt time.Time, usage *message.TokenUsage) map[string]string {
	if a == nil || modelRef == "" || len(messages) == 0 {
		return nil
	}
	messages = a.llmClient.PromptCacheMessagesForModelRef(modelRef, messages, tailOverlayCount)
	return a.cacheExpectations.Note(promptcache.Request{
		ModelRef: modelRef, Messages: messages, ToolDefHash: toolDefHash,
		SentAt: sentAt, Usage: usage, PromptHash: a.systemPromptHash,
	})
}

func (a *MainAgent) systemPromptHash() [sha256.Size]byte {
	if a == nil {
		return [sha256.Size]byte{}
	}
	a.llmMu.RLock()
	prompt := a.installedSysPrompt
	a.llmMu.RUnlock()
	return sha256.Sum256([]byte(prompt))
}

func (a *MainAgent) resetCacheEvidence() {
	if a == nil {
		return
	}
	a.cacheExpectations.Reset()
	if a.cacheHitTracker == nil {
		a.cacheHitTracker = promptcache.NewHitTracker()
	} else {
		a.cacheHitTracker.Reset()
	}
}

func (a *MainAgent) restoreCacheHitStats(stats analytics.SessionStats) {
	if a == nil || a.cacheHitTracker == nil {
		return
	}
	for modelRef, modelStats := range stats.ByModel {
		if modelStats == nil {
			continue
		}
		fullInputTokens := analytics.FullInputTokens(modelStats.InputTokens, modelStats.CacheReadTokens, modelStats.CacheWriteTokens)
		if fullInputTokens <= 0 {
			continue
		}
		a.cacheHitTracker.Observe(modelRef, int(fullInputTokens), int(modelStats.CacheReadTokens))
	}
}

// observedCacheHit feeds every valid provider-reported usage record into the
// session-scoped, token-weighted cache hit-rate tracker.
func (a *MainAgent) observedCacheHit(modelRef string, usage *message.TokenUsage) {
	if a == nil || modelRef == "" || usage == nil {
		return
	}
	billing := analytics.NormalizeBillingUsage(analytics.UsageSnapshotFromTokenUsage(*usage))
	fullInputTokens := analytics.FullInputTokens(billing.InputTokens, billing.CacheReadTokens, billing.CacheWriteTokens)
	if fullInputTokens <= 0 {
		return
	}
	if a.cacheHitTracker != nil {
		a.cacheHitTracker.Observe(modelRef, int(fullInputTokens), int(billing.CacheReadTokens))
	}
}
