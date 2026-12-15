package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/message"
)

type mailboxTarget struct {
	agentID       string
	taskID        string
	lastMailboxID string
}

func mailboxTargetFromSub(sub *SubAgent) mailboxTarget {
	if sub == nil {
		return mailboxTarget{}
	}
	return mailboxTarget{
		agentID:       sub.instanceID,
		taskID:        sub.taskID,
		lastMailboxID: sub.LastMailboxID(),
	}
}

func (t mailboxTarget) matches(msg *SubAgentMailboxMessage) bool {
	if msg == nil {
		return false
	}
	return (t.agentID != "" && msg.AgentID == t.agentID) ||
		(strings.TrimSpace(msg.TaskID) != "" && msg.TaskID == t.taskID)
}

// selectOutstandingMailboxForSubLocked finds the mailbox a delivery would
// claim and the mailbox its reply acknowledgement targets. With claim=false it
// is a read-only precheck; with claim=true it also removes the selected
// message from its queue under the caller's subAgentMailboxIDsMu lock.
func (a *MainAgent) selectOutstandingMailboxForSubLocked(target mailboxTarget, preferredID string, claim bool) (*SubAgentMailboxMessage, string) {
	preferredID = strings.TrimSpace(preferredID)
	match := func(msg *SubAgentMailboxMessage) bool {
		if !target.matches(msg) {
			return false
		}
		return preferredID == "" || strings.TrimSpace(msg.MessageID) == preferredID
	}
	findFirst := func(batch []*SubAgentMailboxMessage) int {
		for i, msg := range batch {
			if match(msg) {
				return i
			}
		}
		return -1
	}
	takeQueued := func(queue *[]SubAgentMailboxMessage) *SubAgentMailboxMessage {
		for i := len(*queue) - 1; i >= 0; i-- {
			if !match(&(*queue)[i]) {
				continue
			}
			taken := (*queue)[i]
			if claim {
				*queue = append((*queue)[:i], (*queue)[i+1:]...)
				a.releaseMailboxMemory(taken)
			}
			return &taken
		}
		return nil
	}
	settleClaimedActive := func(msg *SubAgentMailboxMessage) {
		activeID := strings.TrimSpace(msg.MessageID)
		for i, pending := range a.pendingSubAgentMailboxes {
			if pending != nil && strings.TrimSpace(pending.MessageID) == activeID {
				a.pendingSubAgentMailboxes = append(a.pendingSubAgentMailboxes[:i], a.pendingSubAgentMailboxes[i+1:]...)
				break
			}
		}
		if len(a.activeSubAgentMailboxes) > 0 {
			a.activeSubAgentMailbox = a.activeSubAgentMailboxes[0]
		} else {
			a.activeSubAgentMailbox = nil
			a.activeSubAgentMailboxAck = false
		}
	}
	var msg *SubAgentMailboxMessage
	// A response names the exact escalation it answers. Claim that mailbox
	// only; never substitute a FIFO neighbour or LastMailboxID, which may
	// belong to a different request and would misattribute the reply. While a
	// batch is closing, an explicit reply still targets its named mailbox but
	// does not take work out of the queues.
	if preferredID == "" || !a.closingMailboxBatch {
		if !a.closingMailboxBatch {
			switch i := findFirst(a.activeSubAgentMailboxes); {
			case i >= 0:
				msg = a.activeSubAgentMailboxes[i]
				if claim {
					a.activeSubAgentMailboxes = append(a.activeSubAgentMailboxes[:i], a.activeSubAgentMailboxes[i+1:]...)
					settleClaimedActive(msg)
				}
			case match(a.activeSubAgentMailbox):
				msg = a.activeSubAgentMailbox
				if claim {
					settleClaimedActive(msg)
				}
			}
			if msg == nil {
				if i := findFirst(a.pendingSubAgentMailboxes); i >= 0 {
					msg = a.pendingSubAgentMailboxes[i]
					if claim {
						a.pendingSubAgentMailboxes = append(a.pendingSubAgentMailboxes[:i], a.pendingSubAgentMailboxes[i+1:]...)
					}
				}
			}
		}
		if msg == nil {
			msg = takeQueued(&a.subAgentInbox.urgent)
		}
		if msg == nil {
			msg = takeQueued(&a.subAgentInbox.normal)
		}
	}
	var targetID string
	if preferredID != "" {
		targetID = preferredID
	} else if msg != nil {
		targetID = strings.TrimSpace(msg.MessageID)
	} else {
		targetID = strings.TrimSpace(target.lastMailboxID)
		// A follow-up may reference an older mailbox, but not one whose
		// automatic acknowledgement already owns this delivery.
		if a.closingMailboxBatch && (a.activeSubAgentMailbox != nil && a.activeSubAgentMailbox.MessageID == targetID ||
			slicesContainsMailboxID(a.activeSubAgentMailboxes, targetID)) {
			targetID = ""
		}
	}
	return msg, targetID
}

func slicesContainsMailboxID(msgs []*SubAgentMailboxMessage, messageID string) bool {
	for _, msg := range msgs {
		if msg != nil && msg.MessageID == messageID {
			return true
		}
	}
	return false
}

func (a *MainAgent) takeOutstandingMailboxForSub(sub *SubAgent, preferredID string) (*SubAgentMailboxMessage, string) {
	if a == nil || sub == nil {
		return nil, ""
	}
	target := mailboxTargetFromSub(sub)
	a.subAgentMailboxIDsMu.Lock()
	msg, targetID := a.selectOutstandingMailboxForSubLocked(target, preferredID, true)
	a.subAgentMailboxIDsMu.Unlock()
	if msg != nil {
		a.refreshSubAgentInboxSummary()
	}
	return msg, targetID
}

func replyPreferredMailboxID(metadata *message.MailboxMetadata) string {
	if metadata != nil && metadata.MessageType == string(AgentMessageTypeResponse) {
		return strings.TrimSpace(metadata.InReplyTo)
	}
	return ""
}

func mailboxReplyAckBlockedError(blocked error) error {
	return fmt.Errorf("persist mailbox reply acknowledgement: %w", fmt.Errorf("append mailbox ack: %w", blocked))
}

func (a *MainAgent) preflightMailboxReplyAck(target mailboxTarget, preferredID string) error {
	blocked := a.mailboxWritesBlockedError()
	if blocked == nil || strings.TrimSpace(a.sessionDir) == "" {
		return nil
	}
	a.subAgentMailboxIDsMu.Lock()
	_, targetID := a.selectOutstandingMailboxForSubLocked(target, preferredID, false)
	a.subAgentMailboxIDsMu.Unlock()
	if targetID == "" {
		return nil
	}
	return mailboxReplyAckBlockedError(blocked)
}
