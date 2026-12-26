package tui

import (
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
)

func agentEventMayChangeKeyPool(msg agentEventMsg) bool {
	if msg.closed {
		return false
	}
	switch evt := msg.event.(type) {
	case agent.IdleEvent, agent.ErrorEvent, agent.RateLimitUpdatedEvent, agent.KeyPoolChangedEvent, agent.RunningModelChangedEvent, agent.SessionRestoredEvent, agent.UsageUpdatedEvent:
		return true
	case agent.AgentActivityEvent:
		switch evt.Type {
		case agent.ActivityCooling, agent.ActivityRetryingKey:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// agentEventBatchMax caps how many events one Cmd may deliver at once.
const agentEventBatchMax = 32

// agentEventStreamBatchWindow is how long a stream-text delta waits for its
// siblings before the batch is delivered. It is a variable, not a constant, so
// a test can widen it instead of racing it: the guarantee under test is that
// paced deltas merge, and no assertion should depend on them landing inside
// 16ms on a loaded machine.
var agentEventStreamBatchWindow = 16 * time.Millisecond

func isStreamTextDeltaEvent(evt agent.AgentEvent) bool {
	switch evt.(type) {
	case agent.StreamTextEvent:
		return true
	default:
		return false
	}
}

func waitForAgentEvent(ch <-chan agent.AgentEvent) tea.Cmd {
	return func() tea.Msg {
		// Block until the first event arrives.
		evt, ok := <-ch
		batch := []agentEventMsg{{event: evt, closed: !ok}}
		if !ok {
			return agentEventBatchMsg(batch)
		}
		if isStreamTextDeltaEvent(evt) {
			deadline := time.NewTimer(agentEventStreamBatchWindow)
			defer deadline.Stop()
			for len(batch) < agentEventBatchMax {
				select {
				case ev, ok := <-ch:
					batch = append(batch, agentEventMsg{event: ev, closed: !ok})
					if !ok {
						return agentEventBatchMsg(batch)
					}
				case <-deadline.C:
					return agentEventBatchMsg(batch)
				}
			}
			return agentEventBatchMsg(batch)
		}
		// Drain any additional events that are already buffered.
		for len(batch) < agentEventBatchMax {
			select {
			case ev, ok := <-ch:
				batch = append(batch, agentEventMsg{event: ev, closed: !ok})
				if !ok {
					return agentEventBatchMsg(batch)
				}
			default:
				return agentEventBatchMsg(batch)
			}
		}
		return agentEventBatchMsg(batch)
	}
}

type agentEventEffects = uiEffects

func (m *Model) handleAgentEvent(msg agentEventMsg) tea.Cmd {
	if msg.closed {
		// Event channel closed (e.g. remote connection dropped). Reset streaming
		// state so the UI does not stay stuck on "streaming (Xs)".
		m.resetStreamingToIdle()
		if m.expectedAgentClose {
			m.expectedAgentClose = false
			m.completedExpectedAgentClose = true
			m.markAgentIdle(m.focusedAgentIDOrMain())
			m.inflightDraft = nil
			m.pauseQueuedDraftDrainOnce = true
			m.stopActiveAnimationIfIdle()
			m.clearPendingQuit()
			return nil
		}
		if m.reconnectFunc != nil {
			// Attempt auto-reconnect in the background.
			fn := m.reconnectFunc
			return func() tea.Msg {
				newAgent, err := fn()
				if err != nil {
					return reconnectFailedMsg{}
				}
				return reconnectedMsg{agent: newAgent}
			}
		}
		// Only show disconnect toast if we had received at least one event (avoid startup flash).
		if m.agentHadEvent {
			return m.enqueueToast("Connection lost, please reconnect", "warn")
		}
		return nil
	}

	m.agentHadEvent = true
	if _, ok := msg.event.(agent.IdleEvent); ok {
		m.clearPendingPoolSwitch(agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}, false)
		m.clearRunningModelDisplay("main")
	}
	if evt, ok := msg.event.(agent.AgentActivityEvent); ok && evt.Type == agent.ActivityIdle {
		if evt.AgentID == "" || evt.AgentID == mainPoolSwitchKey {
			m.clearPendingPoolSwitch(agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}, false)
		}
		if evt.AgentID == m.focusedAgentIDOrMain() {
			m.clearRunningModelDisplay(evt.AgentID)
		}
	}
	effects := agentEventEffects{}
	switch evt := msg.event.(type) {
	case agent.NotificationEvent:
		if evt.Reason == agent.NotificationReasonUserInputRequired {
			m.noteProgramStatusUserInputRequired(evt)
			effects.addFollowup(m.maybeTerminalNotifyCmd(evt.Message))
		}
		return m.applyUIEffects(effects)
	case agent.WorkDirChangedEvent:
		// Invalidation only, and consumed here rather than acted on: the
		// batch entry reconciles the published snapshot — never this event's
		// payload, which may describe a release the agent has already
		// superseded and would mix two releases if rendered — and requests the
		// git refresh when that reconcile changed the checkout. Re-applying
		// the snapshot here would read the same state the reconcile just
		// applied, so its change check could only be false.
		return m.applyUIEffects(effects)
	}

	if handled, sub := m.handleTakeoverAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleStreamingAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleTurnAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleSubAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleSessionAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleToolAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleMiscAgentEvent(msg.event); handled {
		effects.merge(sub)
	} else if handled, sub := m.handleHygieneAgentEvent(msg.event); handled {
		effects.merge(sub)
	}

	return m.applyUIEffects(effects)
}
