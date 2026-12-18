package agent

import (
	"slices"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/tools"
)

// mailboxDurabilityToastCategory groups the notice shown once when SubAgent
// mailbox writes start failing.
const mailboxDurabilityToastCategory = "mailbox_durability"

// answeredMailboxAck is the consumed ack of a mailbox message the model
// already answered, kept because the ack write failed. The record is prepared
// once at turn closeout so a retry keeps the original turn, reply ID, summary
// and artifact instead of minting new ones on every attempt.
type answeredMailboxAck struct {
	agentID  string
	record   SubAgentMailboxAckRecord
	artifact tools.ArtifactRef
}

// ackAnsweredSubAgentMailbox writes the consumed ack for a mailbox message
// after the turn that carried it produced a reply. When the write fails the
// prepared ack is kept so later drains retry only the write: the model has
// already seen and answered the message, so presenting it again would start a
// request with no new input.
func (a *MainAgent) ackAnsweredSubAgentMailbox(msg *SubAgentMailboxMessage, turnID uint64, replySummary string) error {
	record, artifact := a.prepareSubAgentMailboxReply(msg.AgentID, msg.MessageID, turnID, replySummary, mailboxReplyKindMainTurn)
	if record.MessageID == "" {
		return nil
	}
	if err := a.appendSubAgentMailboxAck(record); err != nil {
		a.subAgentMailboxIDsMu.Lock()
		if a.answeredMailboxAcks == nil {
			a.answeredMailboxAcks = make(map[string]answeredMailboxAck)
		}
		if _, exists := a.answeredMailboxAcks[record.MessageID]; !exists {
			a.answeredMailboxAcks[record.MessageID] = answeredMailboxAck{agentID: msg.AgentID, record: record, artifact: artifact}
		}
		a.subAgentMailboxIDsMu.Unlock()
		a.noteMailboxDurabilityDegraded(err)
		return err
	}
	a.applySubAgentMailboxReply(msg.AgentID, record, artifact)
	return nil
}

// settleAnsweredMailbox reports whether a dequeued mailbox message must stay
// out of the next request because it was already handled: the model answered
// it and only its consumed ack is outstanding, or another path has acked it
// since it was queued. For an outstanding ack it retries the write; settled
// reports that no ack remains, otherwise the caller requeues the message so a
// later drain (the periodic lifecycle sweep included) retries again.
func (a *MainAgent) settleAnsweredMailbox(msg *SubAgentMailboxMessage) (answered, settled bool) {
	if msg == nil {
		return false, false
	}
	id := strings.TrimSpace(msg.MessageID)
	if id == "" {
		return false, false
	}
	a.subAgentMailboxIDsMu.Lock()
	pending, outstanding := a.answeredMailboxAcks[id]
	_, consumed := a.subAgentMailboxConsumed[id]
	if consumed {
		delete(a.answeredMailboxAcks, id)
	}
	a.subAgentMailboxIDsMu.Unlock()
	if consumed {
		return true, true
	}
	if !outstanding {
		return false, false
	}
	if err := a.appendSubAgentMailboxAck(pending.record); err != nil {
		log.Debugf("retrying answered SubAgent mailbox ack failed message_id=%v error=%v", id, err)
		return true, false
	}
	a.applySubAgentMailboxReply(pending.agentID, pending.record, pending.artifact)
	a.mailboxDurabilityNoticeShown.Store(false)
	return true, true
}

// filterAnsweredProgress drops progress snapshots that settleAnsweredMailbox
// holds back and appends the still-unacked ones to held for requeueing.
func (a *MainAgent) filterAnsweredProgress(progress []SubAgentMailboxMessage, held []SubAgentMailboxMessage) ([]SubAgentMailboxMessage, []SubAgentMailboxMessage) {
	kept := progress[:0]
	for i := range progress {
		answered, settled := a.settleAnsweredMailbox(&progress[i])
		if !answered {
			kept = append(kept, progress[i])
			continue
		}
		if !settled {
			held = append(held, progress[i])
		}
	}
	return kept, held
}

// requeueHeldAnsweredMailboxes puts messages whose ack retry failed back at the
// front of their queues. Requeueing prepends, so the walk runs backwards to
// keep their original order.
func (a *MainAgent) requeueHeldAnsweredMailboxes(held []SubAgentMailboxMessage) {
	for _, msg := range slices.Backward(held) {
		a.requeueSubAgentMailboxInMemory(msg)
	}
}

// noteMailboxDurabilityDegraded shows one toast per degradation episode: the
// retries that follow run on every drain and the periodic sweep, so a
// per-attempt notice would flood the view while storage stays unwritable. A
// successful retried write ends the episode.
func (a *MainAgent) noteMailboxDurabilityDegraded(err error) {
	if err == nil || !a.mailboxDurabilityNoticeShown.CompareAndSwap(false, true) {
		return
	}
	a.emitToTUI(ToastEvent{
		Message: "SubAgent mailbox persistence is degraded; SubAgent messages stay queued until it recovers. " +
			"Check disk space or restart the session. (" + err.Error() + ")",
		Level:    "error",
		Category: mailboxDurabilityToastCategory,
	})
}
