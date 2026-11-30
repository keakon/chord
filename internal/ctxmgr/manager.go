// Package ctxmgr provides the context manager — the single source of truth
// for the conversation message list. All access is thread-safe.
package ctxmgr

import (
	"fmt"
	"slices"
	"sync"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
)

// Manager holds the conversation state: system prompt, message history,
// token stats, and compression settings.
type Manager struct {
	mu                       sync.RWMutex
	historyGeneration        uint64
	systemPrompt             message.Message
	systemPromptBytes        int
	systemPromptContextBytes int
	messages                 []message.Message
	// declaredToolCallIDs indexes the tool call IDs assistant messages in the
	// history declare, so AnyAssistantDeclaresToolCallID answers O(1) instead
	// of scanning the full history per tool result. nil until first needed;
	// guarded by mu.
	declaredToolCallIDs map[string]struct{}
	payloadBytes        int
	contextBytes        int
	// imagePayloadBytes and imageEstimateTokens mirror the image parts inside
	// messages. Provider image billing is per image rather than per base64
	// byte, so the token estimator subtracts these payload bytes from its byte
	// denominator and charges the per-image allowance instead. payloadBytes and
	// contextBytes keep counting image bytes: they measure the request surface
	// for display and byte budgets, not token cost.
	imagePayloadBytes      int
	imageEstimateTokens    int
	lastInputTokens        int // full prompt size for compaction thresholds and context displays (observed only)
	lastTotalContextTokens int // post-response context baseline (full prompt + output, observed only)
	// observedValid marks that the latest main response carried provider usage.
	// frozenEstimateTokens/frozenValid carry the single frozen estimate allowed
	// when the latest response missed usage but calibration samples exist. The
	// frozen value is computed once at that response's end and never grows with
	// later appends. When neither holds the state is unknown: 0, which is also
	// what a session that has not called the model yet shows, and no
	// usage-driven trigger.
	frozenEstimateTokens int
	observedValid        bool
	frozenValid          bool
	projection           usageProjection
	// Restored readings and retired model observations are display-only and
	// must be marked approximate in the context gauge.
	restoredReading         bool
	observationStale        bool
	calibrationInputTokens  int
	calibrationContextBytes int
	// calibrationImageTokens tracks image allowance at the observed baseline,
	// not the provider's actual image charge.
	calibrationImageTokens int
	// usageCalibration keeps a bounded window of (text-share prompt tokens,
	// estimator prompt bytes) samples from completed LLM calls; the median
	// tokens/bytes ratio is the usage-calibrated estimator. Both sides exclude
	// image parts, whose provider cost is per image rather than per byte. The
	// window survives same-model history rewrites and model switches for planning.
	usageCalibration []calibrationSample
	// calibratedRatioCache caches the median clamped tokens/bytes ratio of the
	// calibration window. It is recomputed under the write lock whenever
	// UpdateFromUsage changes the window, so the estimate read paths only read
	// a float instead of re-sorting the window per message. 0 means no usable
	// sample has been recorded yet.
	calibratedRatioCache float64
	// observationCalibration tracks the current model's samples for freezing a
	// missing-usage reading; the planning window may span model switches.
	observationCalibration []calibrationSample
	observationRatioCache  float64
	modelUsageCalibration  map[string]modelUsageCalibration
	maxTokens              int
	inputBudget            int
	compactionBudget       int
	inputBudgetReserved    int
	// tokenBudgetsEpoch counts token-budget value changes (see SetTokenBudgets);
	// it identifies a usage-baseline window together with the session epoch.
	tokenBudgetsEpoch uint64

	threshold float64 // fraction of usable compaction budget; <= 0 disables automatic compaction

	stats message.TokenUsage
}

// NewManager creates a Manager with the given token budget and compression
// threshold. A threshold <= 0 disables automatic compaction.
//
//   - maxTokens: the model's context window size (in tokens).
//   - threshold: fraction (0–1) of the compaction budget at which to trigger compaction.
func NewManager(maxTokens int, threshold float64) *Manager {
	return NewManagerWithTokenBudgets(maxTokens, 0, 0, 0, threshold)
}

// NewManagerWithTokenBudgets creates a Manager with separate total-context,
// request-input and fixed compaction budgets, plus reserved input headroom.
// Unknown input and compaction budgets use the total window.
// A threshold <= 0 disables automatic compaction.
func NewManagerWithTokenBudgets(maxTokens, inputBudget, compactionBudget, reservedInput int, threshold float64) *Manager {
	if inputBudget <= 0 {
		inputBudget = maxTokens
	}
	if reservedInput < 0 {
		reservedInput = 0
	}
	if compactionBudget <= 0 {
		compactionBudget = maxTokens
	}
	return &Manager{
		maxTokens:           maxTokens,
		inputBudget:         inputBudget,
		compactionBudget:    compactionBudget,
		inputBudgetReserved: reservedInput,
		threshold:           threshold,
	}
}

// SetSystemPrompt replaces the system prompt.
func (m *Manager) SetSystemPrompt(msg message.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.systemPrompt = msg
	m.systemPromptBytes = MessagePayloadBytes([]message.Message{msg})
	m.systemPromptContextBytes = messageContextBytes([]message.Message{msg})
}

// SystemPrompt returns the current system prompt.
func (m *Manager) SystemPrompt() message.Message {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.systemPrompt.Clone()
}

// SetMaxTokens updates the context window size (token budget). Thread-safe.
// This is used when switching to a model with a different context limit.
func (m *Manager) SetMaxTokens(n int) {
	m.SetTokenBudgets(n, 0, 0, 0)
}

// SetTokenBudgets atomically updates the total window, request-input budget,
// fixed compaction budget and reserved headroom. Unknown budgets use the window.
// The token-budgets epoch increments only when a value actually changes, so it
// counts model/provider/budget switches (the budget_epoch component of the
// context-pressure reminder claim) rather than every per-response call.
func (m *Manager) SetTokenBudgets(maxTokens, inputBudget, compactionBudget, reservedInput int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if inputBudget <= 0 {
		inputBudget = maxTokens
	}
	if reservedInput < 0 {
		reservedInput = 0
	}
	if compactionBudget <= 0 {
		compactionBudget = maxTokens
	}
	if maxTokens != m.maxTokens || inputBudget != m.inputBudget || compactionBudget != m.compactionBudget || reservedInput != m.inputBudgetReserved {
		m.maxTokens = maxTokens
		m.inputBudget = inputBudget
		m.compactionBudget = compactionBudget
		m.inputBudgetReserved = reservedInput
		m.tokenBudgetsEpoch++
	}
}

// TokenBudgetsEpoch returns the number of token-budget value changes since the
// manager was created. Combined with the session epoch it identifies a usage
// baseline window for the context-pressure reminder claim.
func (m *Manager) TokenBudgetsEpoch() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.tokenBudgetsEpoch
}

// SetThreshold updates the automatic-compaction threshold fraction. A value
// <= 0 disables automatic compaction. The epoch bumps only when the value
// actually changes, so a per-model threshold switch (which also re-derives the
// reminder baseline) starts a fresh claim window like any other budget change.
func (m *Manager) SetThreshold(threshold float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if threshold != m.threshold {
		m.threshold = threshold
		m.tokenBudgetsEpoch++
	}
}

// CalibratedRatio returns the current usage-calibrated tokens-per-byte median
// (0 when no usable sample exists). Callers that must keep two estimates on
// the same calibration (e.g. a compaction preflight and its post-export
// re-check) should snapshot this once and use EstimateMessagesTokensWithRatio
// on both sides instead of reading the live ratio twice.
func (m *Manager) CalibratedRatio() float64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.calibratedRatioCache
}

// GetMaxTokens returns the context window size (token budget). Thread-safe.
func (m *Manager) GetMaxTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.maxTokens
}

// GetInputBudget returns the request-input planning budget before reserved
// headroom is applied.
func (m *Manager) GetInputBudget() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.inputBudget > 0 {
		return m.inputBudget
	}
	return m.maxTokens
}

// GetUsableInputBudget returns the input-side budget after subtracting reserved
// headroom for tokenizer drift, summary output, and provider overhead.
func (m *Manager) GetUsableInputBudget() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	budget := m.inputBudget
	if budget <= 0 {
		budget = m.maxTokens
	}
	budget -= m.inputBudgetReserved
	if budget < 0 {
		return 0
	}
	return budget
}

// GetUsableCompactionBudget returns the fixed ratio baseline after subtracting
// reserved headroom. It is shared by automatic compaction and context displays.
func (m *Manager) GetUsableCompactionBudget() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return max(m.compactionBudget-m.inputBudgetReserved, 0)
}

// IsAutoCompactEnabled reports whether automatic compaction is enabled.
func (m *Manager) IsAutoCompactEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.threshold > 0
}

// Threshold returns the configured compression threshold fraction (0–1).
func (m *Manager) Threshold() float64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.threshold
}

// Append adds a message to the conversation history. It is safe to call from
// multiple goroutines.
func (m *Manager) Append(msg message.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appendLocked(msg)
}

func (m *Manager) appendLocked(msg message.Message) {
	m.trackToolCallIDsLocked(msg)
	m.messages = append(m.messages, msg)
	m.payloadBytes += MessagePayloadBytes([]message.Message{msg})
	if msg.Kind == message.KindDirectoryInstructions {
		m.contextBytes = messageContextBytes(m.messages)
	} else {
		m.contextBytes += messageContextBytes([]message.Message{msg})
	}
	imagePayloadBytes, imageTokens := message.ImagePartAccounting([]message.Message{msg})
	m.imagePayloadBytes += imagePayloadBytes
	m.imageEstimateTokens += imageTokens
}

// trackToolCallIDsLocked records the tool call IDs an appended assistant
// message declares. Callers hold m.mu.
func (m *Manager) trackToolCallIDsLocked(msg message.Message) {
	if len(msg.ToolCalls) == 0 {
		return
	}
	if m.declaredToolCallIDs == nil {
		m.declaredToolCallIDs = make(map[string]struct{})
	}
	for _, tc := range msg.ToolCalls {
		if tc.ID != "" {
			m.declaredToolCallIDs[tc.ID] = struct{}{}
		}
	}
}

// rebuildToolCallIDIndexLocked recomputes the declared-ID index after a
// wholesale message-list rewrite. Callers hold m.mu.
func (m *Manager) rebuildToolCallIDIndexLocked() {
	m.declaredToolCallIDs = nil
	for _, msg := range m.messages {
		m.trackToolCallIDsLocked(msg)
	}
}

// DropLastMessages removes the last n messages from the conversation history.
// Used when a turn is cancelled after an assistant message with tool calls was
// appended and some (or all) tool results were already appended, so the next
// request does not send function_calls without corresponding function_call_output (API 400).
// No-op if n <= 0 or if there are fewer than n messages. Safe to call from multiple goroutines.
func (m *Manager) DropLastMessages(n int) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.messages) < n {
		n = len(m.messages)
	}
	if n > 0 {
		m.historyGeneration++
	}
	m.payloadBytes -= MessagePayloadBytes(m.messages[len(m.messages)-n:])
	removedDirectoryFacts := false
	for _, msg := range m.messages[len(m.messages)-n:] {
		removedDirectoryFacts = removedDirectoryFacts || msg.Kind == message.KindDirectoryInstructions
	}
	m.contextBytes -= messageContextBytes(m.messages[len(m.messages)-n:])
	imagePayloadBytes, imageTokens := message.ImagePartAccounting(m.messages[len(m.messages)-n:])
	m.imagePayloadBytes -= imagePayloadBytes
	m.imageEstimateTokens -= imageTokens
	m.messages = m.messages[:len(m.messages)-n]
	if removedDirectoryFacts {
		m.contextBytes = messageContextBytes(m.messages)
	}
	// The declared-ID index must track the removal: a dropped assistant message
	// no longer declares its tool calls, and a stale entry would keep
	// AnyAssistantDeclaresToolCallID true for a call the history no longer
	// contains (letting a synthetic result persist against a strict API).
	m.rebuildToolCallIDIndexLocked()
}

// Snapshot returns a copy of the current message history. The returned slice
// is safe to mutate without affecting the Manager's internal state.
func (m *Manager) Snapshot() []message.Message {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshotLocked()
}

// SnapshotFrom returns a deep copy of the messages starting at start. The
// returned slice is safe to mutate without affecting the Manager's state.
func (m *Manager) SnapshotFrom(start int) []message.Message {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshotFromLocked(start)
}

func (m *Manager) snapshotLocked() []message.Message {
	return m.snapshotFromLocked(0)
}

func (m *Manager) snapshotFromLocked(start int) []message.Message {
	if start < 0 {
		start = 0
	}
	if start > len(m.messages) {
		start = len(m.messages)
	}
	out := make([]message.Message, len(m.messages)-start)
	for i := start; i < len(m.messages); i++ {
		out[i-start] = m.messages[i].Clone()
	}
	return out
}

// RestoreMessages replaces the entire message history with msgs.
// When msgs is nil or empty (e.g. plan execution or role switch with clear history),
// or orphan-tool repair removes every message, the size observation (observed
// and frozen) is reset to unknown so context indicators stay empty until the
// next LLM call refreshes the tracked usage. The calibration ratio window
// survives: only the single-sample size fields are cleared.
//
// Orphan tool results (tool_call_id not declared by any preceding assistant message)
// are dropped so resumed sessions and compaction commits stay valid for strict APIs.
func (m *Manager) RestoreMessages(msgs []message.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	repaired, dropped := message.RepairOrphanToolResults(msgs)
	if dropped > 0 {
		log.Warnf("ctxmgr: removed orphan tool messages when restoring history dropped=%v", dropped)
	}
	replaced := make([]message.Message, len(repaired))
	copy(replaced, repaired)
	m.historyGeneration++
	m.messages = replaced
	m.payloadBytes = MessagePayloadBytes(replaced)
	m.contextBytes = messageContextBytes(replaced)
	m.imagePayloadBytes, m.imageEstimateTokens = message.ImagePartAccounting(replaced)
	m.rebuildToolCallIDIndexLocked()
	m.modelUsageCalibration = nil
	m.calibrationInputTokens = 0
	m.calibrationContextBytes = 0
	m.calibrationImageTokens = 0
	m.observationCalibration = nil
	m.observationRatioCache = 0
	if len(repaired) == 0 {
		m.lastInputTokens = 0
		m.lastTotalContextTokens = 0
		m.observedValid = false
		m.frozenEstimateTokens = 0
		m.frozenValid = false
		m.modelUsageCalibration = nil
	}
}

// RepairOrphanToolMessagesInPlace removes tool messages that have no matching
// assistant tool_call in the current history. Returns how many were removed.
func (m *Manager) RepairOrphanToolMessagesInPlace() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	repaired, n := message.RepairOrphanToolResults(m.messages)
	if n == 0 {
		return 0
	}
	m.historyGeneration++
	m.messages = repaired
	m.payloadBytes = MessagePayloadBytes(repaired)
	m.contextBytes = messageContextBytes(repaired)
	m.imagePayloadBytes, m.imageEstimateTokens = message.ImagePartAccounting(repaired)
	m.calibrationInputTokens = 0
	m.calibrationContextBytes = 0
	m.calibrationImageTokens = 0
	// Every other path that replaces m.messages wholesale rebuilds the index.
	// Today the repair only drops tool-role messages, so the declared-call set
	// is unchanged — but that is a property of RepairOrphanToolResults, not of
	// this function, and the index is the one piece of state that goes silently
	// wrong rather than loudly.
	m.rebuildToolCallIDIndexLocked()
	if len(repaired) == 0 {
		m.lastInputTokens = 0
		m.lastTotalContextTokens = 0
		m.observedValid = false
		m.frozenEstimateTokens = 0
		m.frozenValid = false
	}
	return n
}

// ComputeSafeKeepBoundary returns SafeKeepBoundary applied to a snapshot of the
// current messages. This is used by the agent layer to compute a safe split
// point for async compaction without needing to hold the lock across the call.
func (m *Manager) ComputeSafeKeepBoundary(rawBoundary int) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return SafeKeepBoundary(m.messages, rawBoundary)
}

// ScanBackward visits messages newest-first under the read lock until visit
// returns true. Targeted backward lookups (tool provenance, LSP review
// attribution, skill attribution) use this instead of Snapshot, which copies
// the whole history on every tool result. The visitor must not retain or
// mutate the message pointer; clone whatever escapes the callback.
func (m *Manager) ScanBackward(visit func(msg *message.Message) bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := len(m.messages) - 1; i >= 0; i-- {
		if visit(&m.messages[i]) {
			return
		}
	}
}

// AnyAssistantDeclaresToolCallID reports whether any assistant message in the
// current history lists the given tool call id in ToolCalls.
func (m *Manager) AnyAssistantDeclaresToolCallID(callID string) bool {
	if callID == "" {
		return false
	}
	m.mu.RLock()
	if m.declaredToolCallIDs != nil {
		_, ok := m.declaredToolCallIDs[callID]
		m.mu.RUnlock()
		return ok
	}
	for i := range m.messages {
		if m.messages[i].Role != message.RoleAssistant {
			continue
		}
		for _, tc := range m.messages[i].ToolCalls {
			if tc.ID == callID {
				// First call after a rewrite: build the index, then answer
				// from it. The RLock→Lock upgrade drops the read lock first
				// — the index is content-derived, so racing appends only
				// add entries.
				m.mu.RUnlock()
				m.mu.Lock()
				m.rebuildToolCallIDIndexLocked()
				m.mu.Unlock()
				return true
			}
		}
	}
	m.mu.RUnlock()
	return false
}

// RestoreStats resets cumulative token statistics to the given values.
// Used when resuming a session so GetStats reflects that session's history.
func (m *Manager) RestoreStats(usage message.TokenUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stats = usage
}

const (
	calibrationWindowSize = 12
	// Sanity bounds for a tokens/bytes ratio: 0.05 (low-density repetitive or
	// base64-heavy text) to 1.0 (dense CJK). A single pathological sample
	// cannot drag the estimate outside this band.
	calibrationRatioMin = 0.05
	calibrationRatioMax = 1.0
)

// calibrationSample pairs the text-share prompt tokens with the estimator byte
// surface (image payloads excluded) of one completed LLM call.
type calibrationSample struct {
	tokens int
	bytes  int
}

type modelUsageCalibration struct {
	inputTokens  int
	contextBytes int
	imageTokens  int
}

// ContextUsageState is the observation state behind the context gauge. observed
// = latest main response carried usage; estimated = latest missed usage but a
// frozen calibration estimate exists; stale = a reading retired by a model
// switch; restored = a persisted display-only reading; unknown = no usable
// sample: 0. AutoCompactDecision permits only observed usage to trigger.
type ContextUsageState string

const (
	ContextUsageObserved  ContextUsageState = "observed"
	ContextUsageEstimated ContextUsageState = "estimated"
	ContextUsageStale     ContextUsageState = "stale"
	ContextUsageRestored  ContextUsageState = "restored"
	ContextUsageUnknown   ContextUsageState = "unknown"
)

// computeFrozenEstimateLocked computes the single frozen estimate allowed when a
// response misses usage: one absolute size for the just-finished request, using
// the request-equivalent byte snapshot at this moment and current-model samples.
// It never grows with later appends; callers store the result once. Must hold
// the write lock. Returns 0 when no applicable sample exists (unknown).
//
// The byte denominator is the full durable context, the same accounting the
// calibrated ratio and the planning estimators use — deliberately not the
// request-level reduced surface the samples were reported against (see
// EstimateMessagesTokensCalibrated). The two conventions differ by tool
// definitions, overlays, and request reduction; scaling a sample by a surface
// it never measured would make the frozen reading and the planning estimates
// disagree about the same context.
func (m *Manager) computeFrozenEstimateLocked() int {
	contextBytes := m.estimatorContextBytesLocked()
	if m.calibrationInputTokens > 0 && m.calibrationImageTokens > 0 {
		return m.estimateMixedSampleGrowthLocked(contextBytes)
	}
	if m.calibrationInputTokens > 0 && m.calibrationContextBytes > 0 {
		sampleTokens := m.calibrationInputTokens
		if contextBytes <= 0 {
			return m.calibrationInputTokens
		}
		if contextBytes <= m.calibrationContextBytes {
			return sampleTokens + m.imageEstimateTokens
		}
		return int((int64(sampleTokens)*int64(contextBytes))/int64(m.calibrationContextBytes)) + m.imageEstimateTokens
	}
	if m.observationRatioCache > 0 && contextBytes > 0 {
		return max(int(float64(contextBytes)*m.observationRatioCache), 1) + m.imageEstimateTokens
	}
	return 0
}

// UpdateFromUsage accumulates token usage statistics from an API response.
// With provider usage it records the observed baseline (full normalized prompt
// plus generated output) and refreshes calibration; without usage it freezes a
// single estimate for the just-finished request when samples exist, otherwise
// it records unknown. Either branch supersedes a restored display reading.
// The frozen value never grows with later appends: only the next response or
// an explicit invalidation changes it.
func (m *Manager) UpdateFromUsage(usage message.TokenUsage) {
	m.mu.Lock()
	m.updateFromUsageLocked(usage)
	m.mu.Unlock()
}

// UpdateFromUsageForModel updates the current display reading from a response
// associated with modelRef. A response with missing prompt usage may only
// estimate from that model's most recent observed baseline; otherwise the last
// display value is retained unchanged.
func (m *Manager) UpdateFromUsageForModel(modelRef string, usage message.TokenUsage) bool {
	if modelRef == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accumulateUsageStatsLocked(usage)
	if _, known := message.ContextPromptTokens(usage); !known {
		sample, ok := m.modelUsageCalibration[modelRef]
		if !ok || sample.inputTokens <= 0 {
			return false
		}
		contextBytes := m.estimatorContextBytesLocked()
		if contextBytes == 0 && m.imageEstimateTokens == 0 {
			return false
		}
		textTokens := max(sample.inputTokens-sample.imageTokens, 0)
		estimate := m.imageEstimateTokens
		if sample.contextBytes > 0 && contextBytes > 0 {
			estimate += int((int64(textTokens) * int64(contextBytes)) / int64(sample.contextBytes))
		}
		if estimate <= 0 {
			return false
		}
		m.projection = usageProjection{
			bytes:      contextBytes,
			images:     m.imageEstimateTokens,
			generation: m.historyGeneration,
		}
		m.lastInputTokens = 0
		m.lastTotalContextTokens = 0
		m.observedValid = false
		m.frozenEstimateTokens = estimate
		m.frozenValid = true
		m.observationStale = false
		m.restoredReading = false
		return true
	}

	m.updateFromUsageLockedWithoutStats(usage)
	if m.observedValid {
		if m.modelUsageCalibration == nil {
			m.modelUsageCalibration = make(map[string]modelUsageCalibration)
		}
		inputTokens, _ := message.ContextPromptTokens(usage)
		m.modelUsageCalibration[modelRef] = modelUsageCalibration{
			inputTokens:  inputTokens,
			contextBytes: m.estimatorContextBytesLocked(),
			imageTokens:  m.imageEstimateTokens,
		}
	}
	return m.observedValid
}

func (m *Manager) updateFromUsageLocked(usage message.TokenUsage) {
	m.accumulateUsageStatsLocked(usage)
	m.updateFromUsageLockedWithoutStats(usage)
}

func (m *Manager) accumulateUsageStatsLocked(usage message.TokenUsage) {
	m.stats.InputTokens += usage.InputTokens
	m.stats.OutputTokens += usage.OutputTokens
	m.stats.CacheReadTokens += usage.CacheReadTokens
	m.stats.CacheWriteTokens += usage.CacheWriteTokens
	m.stats.ReasoningTokens += usage.ReasoningTokens
}

func (m *Manager) updateFromUsageLockedWithoutStats(usage message.TokenUsage) {
	m.restoredReading = false
	m.projection = usageProjection{
		bytes:      m.estimatorContextBytesLocked(),
		images:     m.imageEstimateTokens,
		generation: m.historyGeneration,
	}
	if _, known := message.ContextPromptTokens(usage); !known {
		frozen := m.computeFrozenEstimateLocked()
		m.lastInputTokens = 0
		m.lastTotalContextTokens = 0
		m.observedValid = false
		m.observationStale = false
		if frozen > 0 {
			m.frozenEstimateTokens = frozen
			m.frozenValid = true
		} else {
			m.frozenEstimateTokens = 0
			m.frozenValid = false
		}
		return
	}
	fullPrompt, _ := message.ContextPromptTokens(usage)
	output := usage.OutputTokens
	if usage.Context != nil {
		output = usage.Context.OutputTokens
	}
	m.lastInputTokens = fullPrompt
	m.lastTotalContextTokens = fullPrompt + output
	m.observedValid = true
	m.observationStale = false
	m.frozenEstimateTokens = 0
	m.frozenValid = false
	if fullPrompt > 0 {
		contextBytes := m.estimatorContextBytesLocked()
		if contextBytes > 0 || m.imageEstimateTokens > 0 {
			m.calibrationInputTokens = fullPrompt
			m.calibrationContextBytes = contextBytes
			m.calibrationImageTokens = m.imageEstimateTokens
			if m.imageEstimateTokens == 0 && contextBytes > 0 {
				m.usageCalibration = append(m.usageCalibration, calibrationSample{tokens: fullPrompt, bytes: contextBytes})
				if len(m.usageCalibration) > calibrationWindowSize {
					m.usageCalibration = m.usageCalibration[len(m.usageCalibration)-calibrationWindowSize:]
				}
				m.calibratedRatioCache = m.computeCalibratedRatioLocked()
				m.observationCalibration = append(m.observationCalibration, calibrationSample{tokens: fullPrompt, bytes: contextBytes})
				if len(m.observationCalibration) > calibrationWindowSize {
					m.observationCalibration = m.observationCalibration[len(m.observationCalibration)-calibrationWindowSize:]
				}
				m.observationRatioCache = computeCalibrationRatio(m.observationCalibration)
			}
		}
	}
}

// NoteMissingUsage records that the latest main response carried no provider
// usage. It freezes one estimate when calibration samples exist, otherwise it
// records unknown (display 0, never trigger).
func (m *Manager) NoteMissingUsage() {
	m.UpdateFromUsage(message.TokenUsage{})
}

// NoteMissingUsageForModel records a response from modelRef that carried no
// context usage, using only that model's latest observed byte calibration.
func (m *Manager) NoteMissingUsageForModel(modelRef string) bool {
	return m.UpdateFromUsageForModel(modelRef, message.TokenUsage{})
}

// GetStats returns the cumulative token usage.
func (m *Manager) GetStats() message.TokenUsage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stats
}

// GetStatsAndContextReading returns cumulative usage and the display reading
// from one snapshot, avoiding a second manager lock when callers persist both.
func (m *Manager) GetStatsAndContextReading() (message.TokenUsage, int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stats, m.lastReadingLocked()
}

// LastInputTokens returns the observed input token count from the most recent
// API call (0 when the latest response missed usage or no observation exists).
func (m *Manager) LastInputTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.observedValid {
		return 0
	}
	return m.lastInputTokens
}

// LastTotalContextTokens returns the observed post-response context baseline
// from the most recent API call: the full normalized prompt plus generated
// output (0 when the latest response missed usage or no observation exists).
// Diagnostics read this raw baseline; snapshot and sidebar consumers use
// EffectiveContextTokens, including frozen and stale readings. Trigger
// consumers use AutoCompactDecision, which excludes stale readings.
func (m *Manager) LastTotalContextTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.observedValid {
		return 0
	}
	return m.lastTotalContextTokens
}

// ContextUsageState reports the display state behind the gauge: observed,
// estimated (frozen), stale (retired by a model switch), restored (loaded from
// a session snapshot), or unknown. AutoCompactDecision's UsageState is the
// trigger-side view, where stale and restored both read as unknown.
func (m *Manager) ContextUsageState() ContextUsageState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	switch {
	case !m.observedValid && !m.frozenValid:
		return ContextUsageUnknown
	case m.restoredReading:
		return ContextUsageRestored
	case m.observationStale:
		return ContextUsageStale
	case m.observedValid:
		return ContextUsageObserved
	default:
		return ContextUsageEstimated
	}
}

// FrozenEstimateTokens returns the frozen estimate for the just-finished
// request when the latest response missed usage but samples exist (0 otherwise).
// The value is fixed at freeze time and never grows with later appends.
func (m *Manager) FrozenEstimateTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.frozenValid {
		return 0
	}
	return m.frozenEstimateTokens
}

// MessageCount returns the number of messages currently in the context (for sidebar display).
func (m *Manager) MessageCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.messages)
}

// RestoreContextReading restores a display-only reading from a session snapshot.
// A snapshot has no current request/model observation, so it must never restore
// trigger authority. The next response replaces this display-only reading with
// usage or a frozen estimate. Restoring zero also clears a previous session's sample.
func (m *Manager) RestoreContextReading(tokens int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clearLastTokenUsageLocked()
	m.modelUsageCalibration = nil
	m.observationCalibration = nil
	m.observationRatioCache = 0
	m.lastTotalContextTokens = max(tokens, 0)
	m.observedValid = tokens > 0
	m.restoredReading = tokens > 0
	m.observationStale = tokens > 0
}

// ClearLastTokenUsage clears the latest request-size usage sample without
// changing cumulative token stats. Call this after durable context rewrites so
// stale pre-rewrite usage cannot drive another automatic compaction before the
// next LLM call reports fresh usage. The calibration ratio window survives;
// only the single-sample size fields and the observed/frozen state are cleared.
func (m *Manager) ClearLastTokenUsage() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clearLastTokenUsageLocked()
}

func (m *Manager) clearLastTokenUsageLocked() {
	m.projection = usageProjection{}
	m.lastInputTokens = 0
	m.lastTotalContextTokens = 0
	m.observedValid = false
	m.restoredReading = false
	m.observationStale = false
	m.frozenEstimateTokens = 0
	m.frozenValid = false
	m.calibrationInputTokens = 0
	m.calibrationContextBytes = 0
	m.calibrationImageTokens = 0
	m.modelUsageCalibration = nil
}

// InvalidateSizeObservation retires the reading on a model switch. It stays
// available for display as stale, but cannot trigger compaction. Cross-model
// calibration remains available to planning estimators only.
func (m *Manager) InvalidateSizeObservation() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.restoredReading = false
	m.observationStale = m.observedValid || m.frozenValid
	m.observationCalibration = nil
	m.observationRatioCache = 0
	m.calibrationInputTokens = 0
	m.calibrationContextBytes = 0
	m.calibrationImageTokens = 0
}

// EstimateTotalTokens returns a rough token count for the current message list.
// Uses the same heuristic as CompressForTarget (~3 chars per token). Available as
// a restore-time fallback when callers need an approximate prompt burden before the
// next LLM call refreshes tracked usage.
func (m *Manager) EstimateTotalTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return message.EstimateMessagesTokens(m.messages)
}

// PayloadBytes returns message content bytes for the current message list. It
// intentionally excludes request-encoding overhead, assistant tool-call
// arguments, thinking metadata, and other API parameters.
func (m *Manager) PayloadBytes() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.payloadBytes
}

// ContextPayloadBytes returns the current prompt-side content bytes for the
// installed system prompt plus conversation messages. It excludes tool
// definitions and provider/JSON envelope overhead.
func (m *Manager) ContextPayloadBytes() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.systemPromptBytes + m.payloadBytes
}

func (m *Manager) SystemPromptPayloadBytes() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.systemPromptBytes
}

// MessagePayloadBytes returns message content bytes for a slice of messages.
func MessagePayloadBytes(messages []message.Message) int {
	total := 0
	for _, msg := range messages {
		if len(msg.Parts) > 0 {
			for _, part := range msg.Parts {
				total += len(part.Text) + int(part.PayloadBytes())
			}
		} else {
			total += len(msg.Content)
		}
	}
	return total
}

func messageContextBytes(messages []message.Message) int {
	return MessageBytesBreakdown(messages).Total()
}

// EstimateMessagesBytes returns the total byte size of a message slice using the
// same field accounting as the calibrated token estimator's denominator (payload
// bytes plus tool-call, thinking, responses and gemini fields), but unlike the
// estimator it keeps image payload bytes in the total. It measures the request
// surface for byte budgets and telemetry; the estimator strips images out of the
// byte ratio and charges them per image instead.
func EstimateMessagesBytes(messages []message.Message) int {
	return messageContextBytes(messages)
}

// messageEstimateBytesAndImages splits a message slice into the estimator's two
// inputs: the byte surface the calibrated ratio applies to (image payloads
// removed) and the per-image allowance for the image parts in it.
func messageEstimateBytesAndImages(messages []message.Message) (bytes, imageTokens int) {
	imagePayloadBytes, imageTokens := message.ImagePartAccounting(messages)
	return messageContextBytes(messages) - imagePayloadBytes, imageTokens
}

type AutoCompactDecision struct {
	LastInputTokens        int
	EstimatedInputTokens   int // planning-only live growth estimate, never a trigger input
	ProjectedContextTokens int // latest reading plus unobserved growth; advisory only
	EffectiveInputTokens   int // observed baseline or frozen estimate: the only trigger/display input
	UsageState             ContextUsageState
	InputBudget            int
	ReservedInput          int
	UsableInputBudget      int
	CompactionBudget       int
	UsableCompactionBudget int
	Threshold              float64
	ThresholdTokens        int
	ShouldCompact          bool
}

// lastReadingLocked returns the last known reading in either frame: the
// observed baseline when the latest response carried usage, else the frozen
// estimate, else 0 (unknown). It never includes the live growth estimate:
// post-response appends must not move the gauge until another response settles.
// Must hold at least an RLock.
func (m *Manager) lastReadingLocked() int {
	if m.observedValid {
		return max(m.lastTotalContextTokens, m.lastInputTokens)
	}
	if m.frozenValid {
		return m.frozenEstimateTokens
	}
	return 0
}

// observedEffectiveLocked returns the trigger-frame reading: the last known
// reading, except that a stale one (restored for the gauge)
// reads 0 (unknown) so the previous window's crossing cannot drive the
// new window's trigger. Must hold at least an RLock.
func (m *Manager) observedEffectiveLocked() int {
	if m.observationStale {
		return 0
	}
	return m.lastReadingLocked()
}

// usageStateLocked returns the observation state; stale reads as unknown.
// Must hold at least an RLock.
func (m *Manager) usageStateLocked() ContextUsageState {
	if m.observationStale {
		return ContextUsageUnknown
	}
	switch {
	case m.observedValid:
		return ContextUsageObserved
	case m.frozenValid:
		return ContextUsageEstimated
	default:
		return ContextUsageUnknown
	}
}

// EffectiveContextTokens returns the context-usage level for the gauge: the
// observed post-response baseline, or the single frozen estimate when the
// latest response missed usage, or 0 when unknown. A restored session reading
// is display-only; a model switch clears both display and trigger readings.
func (m *Manager) EffectiveContextTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastReadingLocked()
}

// ObservedContextTokens returns the latest provider-reported context size, or
// 0 when only an estimate or restored reading is available.
func (m *Manager) ObservedContextTokens() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.observedValid || m.observationStale {
		return 0
	}
	return m.lastTotalContextTokens
}

// AutoCompactDecision returns the current automatic compaction threshold inputs.
// ShouldCompact uses only provider observations. A frozen estimate may remain
// available to the gauge and advisory consumers, but never supplies trigger
// authority; a stale reading kept for the gauge counts as unknown here.
// EstimatedInputTokens stays as the live planning estimate for capacity
// consumers.
func (m *Manager) AutoCompactDecision() AutoCompactDecision {
	m.mu.RLock()
	defer m.mu.RUnlock()
	budget := m.inputBudget
	if budget <= 0 {
		budget = m.maxTokens
	}
	usable := max(budget-m.inputBudgetReserved, 0)
	usableCompaction := max(m.compactionBudget-m.inputBudgetReserved, 0)
	thresholdTokens := 0
	if m.threshold > 0 && usableCompaction > 0 {
		thresholdTokens = int(m.threshold * float64(usableCompaction))
	}
	estimatedInputTokens := m.estimatedInputTokensFromPayloadBytesLocked()
	effectiveInputTokens := m.observedEffectiveLocked()
	state := m.usageStateLocked()
	shouldCompact := state == ContextUsageObserved && m.threshold > 0 && usableCompaction > 0 &&
		effectiveInputTokens > 0 && float64(effectiveInputTokens)/float64(usableCompaction) >= m.threshold
	return AutoCompactDecision{
		LastInputTokens:        m.lastInputTokens,
		EstimatedInputTokens:   estimatedInputTokens,
		ProjectedContextTokens: m.projectedContextTokensLocked(),
		EffectiveInputTokens:   effectiveInputTokens,
		UsageState:             state,
		InputBudget:            budget,
		ReservedInput:          m.inputBudgetReserved,
		UsableInputBudget:      usable,
		CompactionBudget:       m.compactionBudget,
		UsableCompactionBudget: usableCompaction,
		Threshold:              m.threshold,
		ThresholdTokens:        thresholdTokens,
		ShouldCompact:          shouldCompact,
	}
}

// estimatorContextBytesLocked returns the byte denominator the calibrated
// ratio applies to: full context bytes with image payloads removed, because
// provider image billing does not scale with the base64 payload a part carries.
func (m *Manager) estimatorContextBytesLocked() int {
	return m.systemPromptContextBytes + m.contextBytes - m.imagePayloadBytes
}

func (m *Manager) estimatedInputTokensFromPayloadBytesLocked() int {
	if m.calibrationInputTokens > 0 && m.calibrationImageTokens > 0 {
		return m.estimateMixedSampleGrowthLocked(m.estimatorContextBytesLocked())
	}
	if m.calibrationInputTokens <= 0 || m.calibrationContextBytes <= 0 {
		return 0
	}
	contextBytes := m.estimatorContextBytesLocked()
	if contextBytes <= m.calibrationContextBytes {
		return 0
	}
	sampleTokens := m.calibrationInputTokens
	return int((int64(sampleTokens)*int64(contextBytes))/int64(m.calibrationContextBytes)) + m.imageEstimateTokens
}

func (m *Manager) estimateMixedSampleGrowthLocked(contextBytes int) int {
	growthBytes := max(contextBytes-m.calibrationContextBytes, 0)
	growthTokens := growthBytes / 3
	if m.observationRatioCache > 0 {
		growthTokens = int(float64(growthBytes) * m.observationRatioCache)
	}
	return m.calibrationInputTokens + growthTokens + max(m.imageEstimateTokens-m.calibrationImageTokens, 0)
}

// computeCalibratedRatioLocked recomputes the median clamped tokens-per-byte
// ratio over the bounded usage-calibration window and stores it in
// calibratedRatioCache. It must be called under the write lock whenever the
// window changes (UpdateFromUsage), so the estimate read paths only read a
// float instead of re-sorting the window per message. Returns 0 when the
// window has no usable sample. The median is robust against a single
// pathological request (e.g. a base64 image payload), and each sample is
// clamped into the sanity band before the median so the estimate stays inside
// the physical band even when the window is full of outliers. Clamping rather
// than discarding matters: an image-heavy window whose every sample sits below
// the lower bound would otherwise leave an empty window and fall back to
// bytes/3, which is ~6.7x the lower bound and would over-contract every budget
// derived from it.
func (m *Manager) computeCalibratedRatioLocked() float64 {
	return computeCalibrationRatio(m.usageCalibration)
}

func computeCalibrationRatio(samples []calibrationSample) float64 {
	if len(samples) == 0 {
		return 0
	}
	ratios := make([]float64, 0, len(samples))
	for _, sample := range samples {
		if sample.bytes <= 0 || sample.tokens <= 0 {
			continue
		}
		ratio := float64(sample.tokens) / float64(sample.bytes)
		ratios = append(ratios, min(max(ratio, calibrationRatioMin), calibrationRatioMax))
	}
	if len(ratios) == 0 {
		return 0
	}
	slices.Sort(ratios)
	return ratios[len(ratios)/2]
}

// EstimateMessagesTokensCalibrated returns an input-token estimate for a
// message slice using the usage-calibrated median ratio when the manager has
// samples, falling back to the plain bytes/3 estimate otherwise. The estimate
// is only used for conservative budgets (context-pressure decisions, recovery
// thresholds); provider-reported usage remains the authority for the
// compaction trigger. The receiver may be nil, in which case the plain
// estimate is returned.
func (m *Manager) EstimateMessagesTokensCalibrated(messages []message.Message) int {
	if m == nil {
		return message.EstimateMessagesTokens(messages)
	}
	m.mu.RLock()
	ratio := m.calibratedRatioCache
	m.mu.RUnlock()
	// The calibration denominator (system prompt + context bytes) includes
	// tool-call arguments and thinking payloads, so the ratio applies to the
	// same byte accounting — a conservative overestimate, which is the safe
	// direction for budget decisions. Image payloads are the exception: they
	// are excluded from the ratio and charged the per-image allowance, because
	// provider image billing does not scale with base64 bytes.
	//
	// The two sides are not the same surface: the denominator is the full
	// durable history, while the numerator (provider-reported prompt tokens)
	// comes from the request-level reduced surface plus tool definitions and
	// overlays. Tool definitions push the ratio up, request reduction pushes it
	// down, and under heavy reduction the net effect underestimates the ratio.
	// Callers must therefore keep this estimator to capacity planning; request
	// admission gates stay on the plain bytes/3 bound, which cannot be dragged
	// below the physical token density by a low calibration sample.
	return EstimateMessagesTokensWithRatio(messages, ratio)
}

// EstimateMessagesTokensWithRatio estimates input tokens from a caller-provided
// calibration ratio, keeping two estimates on the same calibration baseline
// even when the live manager ratio may change between them (a compaction
// preflight and its post-export re-check, for example). The ratio applies to
// the non-image bytes, and every image part adds its per-image allowance. A
// non-positive ratio falls back to the plain bytes/3 estimate, matching
// EstimateMessagesTokensCalibrated's no-sample behavior.
func EstimateMessagesTokensWithRatio(messages []message.Message, ratio float64) int {
	if ratio <= 0 {
		return message.EstimateMessagesTokens(messages)
	}
	bytes, imageTokens := messageEstimateBytesAndImages(messages)
	return max(int(float64(bytes)*ratio), 1) + imageTokens
}

// EstimateMessageTokensWithRatio is the per-message primitive behind
// EstimateMessagesTokensWithRatio, so per-message budget walks can share one
// snapshot ratio instead of re-reading the live calibration per message.
func EstimateMessageTokensWithRatio(msg message.Message, ratio float64) int {
	if ratio <= 0 {
		return message.EstimateMessageTokens(msg)
	}
	bytes, imageTokens := messageEstimateBytesAndImages([]message.Message{msg})
	return max(int(float64(bytes)*ratio), 1) + imageTokens
}

// EstimateBytesForTokensCalibrated converts a token budget back into a byte
// allowance using the same usage-calibrated ratio as
// EstimateMessagesTokensCalibrated, falling back to tokens*3. Used where a
// byte budget must be derived from a remaining-token budget so both sides of
// a decision use the same accounting convention.
func (m *Manager) EstimateBytesForTokensCalibrated(tokens int) int {
	if tokens <= 0 {
		return 0
	}
	if m == nil {
		return tokens * 3
	}
	m.mu.RLock()
	ratio := m.calibratedRatioCache
	m.mu.RUnlock()
	if ratio <= 0 {
		return tokens * 3
	}
	bytes := int(float64(tokens) / ratio)
	bytes = max(bytes, 1)
	return bytes
}

// ShouldAutoCompact reports whether the latest prompt size crossed the
// configured automatic compaction threshold.
func (m *Manager) ShouldAutoCompact() bool {
	return m.AutoCompactDecision().ShouldCompact
}

// CompressForTarget compresses a message list to fit within targetTokens
// using sliding-window truncation. It keeps the first message (assumed to be
// a system/context header) and as many of the most recent messages as fit.
// Token count is estimated as len(content)/3.
//
// Returns nil if the messages cannot be meaningfully compressed (e.g. there
// are fewer than 2 messages, or even the most recent message alone exceeds
// the budget). The returned slice is a new allocation; the input is not
// modified.
//
// This method is safe to call from any goroutine; it does not access Manager
// state (it operates only on the supplied messages).
func (m *Manager) CompressForTarget(messages []message.Message, targetTokens int) []message.Message {
	if len(messages) <= 2 || targetTokens <= 0 {
		return nil
	}

	// Always keep the first message (context/system header or first user turn).
	firstTokens := message.EstimateMessageTokens(messages[0])
	remaining := targetTokens - firstTokens
	if remaining <= 0 {
		// Even the first message exceeds the budget — can't compress.
		return nil
	}

	// Walk backwards from the end, accumulating messages that fit.
	var kept []message.Message
	for i := len(messages) - 1; i >= 1; i-- {
		cost := message.EstimateMessageTokens(messages[i])
		if remaining-cost < 0 {
			break
		}
		remaining -= cost
		kept = append(kept, messages[i])
	}

	if len(kept) == 0 {
		return nil
	}

	// Reverse kept so messages are in chronological order.
	for l, r := 0, len(kept)-1; l < r; l, r = l+1, r-1 {
		kept[l], kept[r] = kept[r], kept[l]
	}

	// Adjust boundary to avoid starting with an orphaned tool result.
	startIdx := 0
	for startIdx < len(kept) && kept[startIdx].Role == message.RoleTool {
		startIdx++
	}
	if startIdx >= len(kept) {
		return nil
	}
	kept = kept[startIdx:]

	// Build the compressed message list.
	discarded := len(messages) - 1 - len(kept) // -1 for first message
	header := message.Message{
		Role: message.RoleUser,
		Content: fmt.Sprintf(
			"[system] Context was compressed to fit a smaller model. %d earlier messages were removed. Recent conversation continues below.",
			discarded,
		),
	}

	result := make([]message.Message, 0, 2+len(kept))
	result = append(result, messages[0]) // original first message
	result = append(result, header)
	result = append(result, kept...)
	return result
}

// SafeKeepBoundary adjusts the raw boundary index so that we don't start
// the kept slice with a "tool" message (which would be an orphaned tool
// result without its preceding assistant tool_calls message). If the message
// at rawBoundary is a tool result, we scan backwards to include the matching
// assistant message as well.
const incompleteToolCallProtectedTailMessages = 10

func SafeKeepBoundary(msgs []message.Message, rawBoundary int) int {
	if rawBoundary <= 0 {
		return 0
	}
	if rawBoundary > len(msgs) {
		rawBoundary = len(msgs)
	}

	boundary := rawBoundary

	// Walk backwards while the boundary message is a tool result. We need to
	// include the assistant message that initiated the tool call.
	for boundary > 0 && boundary < len(msgs) && msgs[boundary].Role == message.RoleTool {
		boundary--
	}

	if boundary == 0 {
		return 0
	}

	// Do not archive assistant tool calls whose tool results have not been recorded
	// yet. Keeping the assistant and any partial results in the tail preserves a
	// valid request surface for the next LLM call. Walk forward and stop at the
	// earliest pending assistant inside the protected tail window; the resulting
	// split point safely covers any later pending assistants too because they sit
	// in the kept tail.
	for i := 0; i < boundary; i++ {
		if msgs[i].Role != message.RoleAssistant || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		if boundary-i > incompleteToolCallProtectedTailMessages {
			continue
		}
		pending := false
		for _, tc := range msgs[i].ToolCalls {
			if tc.ID == "" {
				continue
			}
			found := false
			for j := i + 1; j < boundary; j++ {
				if msgs[j].Role == message.RoleTool && msgs[j].ToolCallID == tc.ID {
					found = true
					break
				}
			}
			if !found {
				pending = true
				break
			}
		}
		if pending {
			// Pull the boundary just before this assistant. Walk back over any
			// preceding tool results so the kept tail does not start mid-chain.
			split := i
			for split > 0 && msgs[split-1].Role == message.RoleTool {
				split--
			}
			return split
		}
	}

	return boundary
}

// ReplacePrefixAtomic replaces [0, upTo) with prefix, preserving [upTo:] as tail.
// The under callback is invoked while holding the lock, allowing atomic operations
// (e.g., rewriting main.jsonl) to be performed with a consistent view of the tail.
// The callback receives the tail slice and returns the complete new message list.
// If under returns an error, the operation is aborted without modifying the message list.
// Orphan tool results in the tail are automatically repaired.
func (m *Manager) ReplacePrefixAtomic(
	upTo int,
	prefix []message.Message,
	under func(tail []message.Message) ([]message.Message, error),
) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Validate upTo bounds
	if upTo < 0 {
		upTo = 0
	}
	if upTo > len(m.messages) {
		upTo = len(m.messages)
	}

	// Extract tail
	tail := m.messages[upTo:]

	// Repair orphan tool results in tail (tool results without matching tool_calls in prefix)
	repairedTail, dropped := repairOrphanToolResultsInTail(prefix, tail)
	if dropped > 0 {
		log.Warnf("ctxmgr: removed orphan tool messages during ReplacePrefixAtomic dropped=%v", dropped)
	}

	// Invoke callback with tail to get final message list
	if under == nil {
		// No callback: just apply prefix + tail directly
		newMessages := make([]message.Message, 0, len(prefix)+len(repairedTail))
		newMessages = append(newMessages, prefix...)
		newMessages = append(newMessages, repairedTail...)
		m.messages = newMessages
		m.historyGeneration++
		m.refreshMessageByteStateLocked()
		return nil
	}

	newMessages, err := under(repairedTail)
	if err != nil {
		return err
	}

	// Apply the new messages
	if newMessages == nil {
		m.messages = nil
	} else {
		m.messages = make([]message.Message, len(newMessages))
		copy(m.messages, newMessages)
	}
	m.historyGeneration++
	m.refreshMessageByteStateLocked()

	return nil
}

func (m *Manager) refreshMessageByteStateLocked() {
	m.payloadBytes = MessagePayloadBytes(m.messages)
	m.contextBytes = messageContextBytes(m.messages)
	m.imagePayloadBytes, m.imageEstimateTokens = message.ImagePartAccounting(m.messages)
	m.calibrationInputTokens = 0
	m.calibrationContextBytes = 0
	m.calibrationImageTokens = 0
	// Byte-state refresh runs exactly after wholesale rewrites (compaction
	// replace, orphan repair, restore), where the declared-ID index must be
	// rebuilt; incremental appends never reach here.
	m.rebuildToolCallIDIndexLocked()
}

// repairOrphanToolResultsInTail removes tool messages from tail that don't have
// a matching tool_call in the prefix or in an EARLIER tail assistant message.
// A strict API requires every tool result's call to be declared before the
// result appears, so a call declared only later in the tail cannot rescue it.
// This ensures the resulting message list is valid for strict APIs that require
// tool_results to have matching tool_calls.
func repairOrphanToolResultsInTail(prefix []message.Message, tail []message.Message) ([]message.Message, int) {
	if len(tail) == 0 {
		return tail, 0
	}

	// Collect all tool call IDs from prefix
	prefixCallIDs := make(map[string]struct{})
	for _, msg := range prefix {
		for _, tc := range msg.ToolCalls {
			if tc.ID != "" {
				prefixCallIDs[tc.ID] = struct{}{}
			}
		}
	}

	// Single forward pass: declare each assistant's calls as it is reached, so
	// a tool result can only match a declaration at or before its own position.
	var repaired []message.Message
	dropped := 0
	declared := make(map[string]struct{})
	for _, msg := range tail {
		if msg.Role == message.RoleAssistant {
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" {
					declared[tc.ID] = struct{}{}
				}
			}
			repaired = append(repaired, msg)
			continue
		}
		if msg.Role == message.RoleTool && msg.ToolCallID != "" {
			// Check if the tool_call_id exists in prefix or earlier in tail
			_, inPrefix := prefixCallIDs[msg.ToolCallID]
			_, inTail := declared[msg.ToolCallID]
			if !inPrefix && !inTail {
				dropped++
				continue
			}
		}
		repaired = append(repaired, msg)
	}

	if dropped == 0 {
		return tail, 0
	}
	return repaired, dropped
}
