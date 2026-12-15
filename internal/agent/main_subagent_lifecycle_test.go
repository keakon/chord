package agent

import (
	"os"
	"slices"
	"strings"
)

func (a *MainAgent) closeSubAgent(agentID string) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return
	}
	sub := asSubAgent(a.subs.removeRuntime(agentID))
	if sub == nil {
		return
	}
	if focused := a.focusedAgent.Load(); focused != nil && focused.instanceID == agentID {
		a.focusedAgent.Store(nil)
		a.setFocusedTaskID("")
	}
	if rec := a.focusedDurableTask(); rec != nil && rec.LatestInstanceID == agentID {
		a.setFocusedTaskID("")
	}
	a.releaseSubAgentSlot(sub)
	a.fileTrack.ReleaseAll(agentID)
	// Generic close leaves detached jobs running; parent cancel is the only
	// SubAgent lifecycle path that stops them.
	sub.cancel()
	sub.closeLLMClient()
	a.removeSubAgentMailboxState(agentID)
	_ = os.Remove(subAgentMetaPath(a.sessionDir, agentID))
}

func (a *MainAgent) removeSubAgentMailboxState(agentID string) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return
	}
	filter := func(in []SubAgentMailboxMessage) []SubAgentMailboxMessage {
		if len(in) == 0 {
			return nil
		}
		out := in[:0]
		for _, msg := range in {
			if strings.TrimSpace(msg.AgentID) == agentID {
				a.releaseMailboxMemory(msg)
				continue
			}
			out = append(out, msg)
		}
		return out
	}
	filterStaged := func(in []*SubAgentMailboxMessage) []*SubAgentMailboxMessage {
		if len(in) == 0 {
			return nil
		}
		out := in[:0]
		for _, msg := range in {
			if msg == nil || strings.TrimSpace(msg.AgentID) == agentID {
				continue
			}
			out = append(out, msg)
		}
		return out
	}
	// The mailbox queues and the staged batch are shared with the delivery
	// paths on other goroutines (the event-loop drains and the TUI-facing
	// manual-delivery claims), so the whole state removal — including the
	// active-batch head repair — runs under subAgentMailboxIDsMu.
	a.subAgentMailboxIDsMu.Lock()
	progress, hasProgress := a.subAgentInbox.progress[agentID]
	if hasProgress {
		delete(a.subAgentInbox.progress, agentID)
	}
	progressInQueue := false
	for _, msg := range a.subAgentInbox.progressQueue {
		if msg.MessageID == progress.MessageID {
			progressInQueue = true
			break
		}
	}
	progressPending := slices.Contains(a.subAgentInbox.progressPending, progress.MessageID)
	if hasProgress && !progressInQueue && !progressPending {
		a.releaseMailboxMemory(progress)
	}
	filterPending := a.subAgentInbox.progressPending[:0]
	for _, messageID := range a.subAgentInbox.progressPending {
		if a.subAgentInbox.progressPendingAgent[messageID] == agentID {
			delete(a.subAgentInbox.progressPendingAgent, messageID)
			delete(a.subAgentInbox.progressPendingTask, messageID)
			delete(a.subAgentInbox.progressPendingAttempts, messageID)
			continue
		}
		filterPending = append(filterPending, messageID)
	}
	a.subAgentInbox.progressPending = filterPending
	// A deferred retry belongs to the agent that produced the snapshot: once
	// that worker's mailbox state is removed the retry can no longer be
	// delivered anywhere, and keeping it would re-inject a closing worker's
	// progress into the main context on a later sweep (and report a
	// misleading drop).
	filterDeferred := a.subAgentInbox.deferredProgress[:0]
	for _, entry := range a.subAgentInbox.deferredProgress {
		if strings.TrimSpace(entry.AgentID) == agentID {
			continue
		}
		filterDeferred = append(filterDeferred, entry)
	}
	a.subAgentInbox.deferredProgress = filterDeferred
	filterProgress := func(in []SubAgentMailboxMessage) []SubAgentMailboxMessage {
		if len(in) == 0 {
			return nil
		}
		out := in[:0]
		for _, msg := range in {
			if strings.TrimSpace(msg.AgentID) == agentID {
				a.releaseMailboxMemory(msg)
				continue
			}
			out = append(out, msg)
		}
		return out
	}
	a.subAgentInbox.progressQueue = filterProgress(a.subAgentInbox.progressQueue)
	a.subAgentInbox.urgent = filter(a.subAgentInbox.urgent)
	a.subAgentInbox.normal = filter(a.subAgentInbox.normal)
	a.pendingSubAgentMailboxes = filterStaged(a.pendingSubAgentMailboxes)
	a.activeSubAgentMailboxes = filterStaged(a.activeSubAgentMailboxes)
	if a.activeSubAgentMailbox != nil && strings.TrimSpace(a.activeSubAgentMailbox.AgentID) == agentID {
		a.activeSubAgentMailbox = nil
	}
	if len(a.activeSubAgentMailboxes) > 0 {
		a.activeSubAgentMailbox = a.activeSubAgentMailboxes[0]
	} else if a.activeSubAgentMailbox == nil {
		a.activeSubAgentMailboxAck = false
	}
	if len(a.ownedSubAgentMailboxes) > 0 {
		for _, msg := range a.ownedSubAgentMailboxes[agentID] {
			a.releaseMailboxMemory(msg)
		}
		delete(a.ownedSubAgentMailboxes, agentID)
		for ownerID, queued := range a.ownedSubAgentMailboxes {
			filtered := queued[:0]
			for _, msg := range queued {
				if strings.TrimSpace(msg.AgentID) == agentID || strings.TrimSpace(msg.OwnerAgentID) == agentID {
					a.releaseMailboxMemory(msg)
					continue
				}
				filtered = append(filtered, msg)
			}
			if len(filtered) == 0 {
				delete(a.ownedSubAgentMailboxes, ownerID)
				continue
			}
			a.ownedSubAgentMailboxes[ownerID] = filtered
		}
	}
	delete(a.ownedMailboxSpool, agentID)
	a.subAgentMailboxIDsMu.Unlock()
	a.refreshSubAgentInboxSummary()
}
