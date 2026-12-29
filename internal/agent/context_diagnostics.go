package agent

import (
	"sync"
	"sync/atomic"

	"github.com/keakon/chord/internal/contextdiag"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

type llmRequestInput struct {
	Messages          []message.Message
	HistoryGeneration uint64
	// hasHistoryGeneration separates a snapshot taken before the first durable
	// rewrite (a real generation 0) from an input that carries no history
	// identity at all, such as an inline request assembled by a caller.
	hasHistoryGeneration bool
	sessionEpoch         uint64
	hasSessionEpoch      bool
	stageBoundary        stageBoundaryRequest
}

func snapshotLLMRequest(m *ctxmgr.Manager) llmRequestInput {
	messages, generation := m.SnapshotForRequestWithGeneration()
	return llmRequestInput{Messages: messages, HistoryGeneration: generation, hasHistoryGeneration: true}
}

var diagnosticsEpoch atomic.Uint64

type contextDiagnosticsRuntime struct {
	mu        sync.Mutex
	store     *contextdiag.Store
	collector *llm.DiagnosticsCollector
	retired   bool
	reduction contextdiag.Reduction
}

func (d *contextDiagnosticsRuntime) begin(session, task string, generation uint64, reservedInput int64) *llm.RequestDiagnostics {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.retired {
		return nil
	}
	if d.collector == nil {
		d.store = &contextdiag.Store{}
		d.collector = llm.NewDiagnosticsCollector(contextdiag.Binding{SessionID: session, TaskID: task, Epoch: diagnosticsEpoch.Add(1)}, d.store)
	}
	return d.collector.BeginRequest(generation, reservedInput)
}
func (d *contextDiagnosticsRuntime) invalidate() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retired = true
	if d.collector != nil {
		d.collector.Invalidate()
	}
}
func (d *contextDiagnosticsRuntime) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.collector != nil {
		d.collector.Invalidate()
	}
	d.collector = nil
	d.store = nil
	d.retired = false
	d.reduction = contextdiag.Reduction{}
}
func (d *contextDiagnosticsRuntime) snapshot(name, model string, m *ctxmgr.Manager) ContextDiagnosticsView {
	d.mu.Lock()
	defer d.mu.Unlock()
	v := ContextDiagnosticsView{AgentName: contextdiag.DisplayLabel(name), UnavailableReason: "not_observed"}
	if d.store != nil {
		v.Snapshot, v.Available = d.store.Latest()
	}
	if v.Available {
		v.UnavailableReason = ""
		v.Historical = m == nil || v.Snapshot.HistoryGeneration != m.HistoryGeneration() || model != "" && v.Snapshot.ModelRef != model
	}
	if m != nil {
		v.WindowLimit = m.GetUsableCompactionBudget()
	}
	return v
}

// attachSessionTotals fills the cumulative reference points from the usage
// ledger. They are separate from the snapshot on purpose: the snapshot describes
// one request, the sidebar rows accumulate every call this task has made.
// Routing matches GetSidebarUsageStats so both surfaces describe the same agent.
func (a *MainAgent) attachSessionTotals(v ContextDiagnosticsView) ContextDiagnosticsView {
	stats := a.GetSidebarUsageStats()
	v.SessionCacheRead = stats.CacheReadTokens
	v.SessionCacheWrite = stats.CacheWriteTokens
	v.SessionCalls = stats.LLMCalls
	return v
}
func (a *MainAgent) contextDiagnosticsSnapshot() ContextDiagnosticsView {
	client, _, _, _ := a.llmSnapshot()
	model := ""
	if client != nil {
		model = client.NextRequestModelRef()
	}
	return a.attachSessionTotals(a.contextDiagnostics.snapshot(a.currentAgentName(), model, a.ctxMgr))
}
func (s *SubAgent) contextDiagnosticsSnapshot() ContextDiagnosticsView {
	client, _ := s.llmSnapshot()
	model := ""
	if client != nil {
		model = client.NextRequestModelRef()
	}
	return s.contextDiagnostics.snapshot(s.agentDefName, model, s.ctxMgr)
}
func (a *MainAgent) FocusedContextDiagnostics() ContextDiagnosticsView {
	if s := a.focusedAgent.Load(); s != nil {
		return a.attachSessionTotals(s.contextDiagnosticsSnapshot())
	}
	a.focusedTaskMu.RLock()
	task := a.focusedTaskID
	a.focusedTaskMu.RUnlock()
	if task != "" && task != identity.MainAgentID {
		// A parked or settled task has no live context manager, so it has no
		// window to anchor percentages against and no live request to describe.
		// The durable record still knows the task's cumulative totals.
		return a.attachSessionTotals(ContextDiagnosticsView{AgentName: "worker", UnavailableReason: "not_observed"})
	}
	return a.contextDiagnosticsSnapshot()
}

func (a *MainAgent) FocusedLLMRetryDiagnostics() llm.RetryDiagnosticsSnapshot {
	if a == nil {
		return llm.RetryDiagnosticsSnapshot{}
	}
	if s := a.focusedAgent.Load(); s != nil {
		client, _ := s.llmSnapshot()
		if client != nil {
			return client.RetryDiagnosticsSnapshot()
		}
		return llm.RetryDiagnosticsSnapshot{}
	}
	a.focusedTaskMu.RLock()
	task := a.focusedTaskID
	a.focusedTaskMu.RUnlock()
	if task != "" && task != identity.MainAgentID {
		return llm.RetryDiagnosticsSnapshot{}
	}
	client, _, _, _ := a.llmSnapshot()
	if client == nil {
		return llm.RetryDiagnosticsSnapshot{}
	}
	return client.RetryDiagnosticsSnapshot()
}
