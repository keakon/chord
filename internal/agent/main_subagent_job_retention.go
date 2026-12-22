package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/tools"
)

type retainedJobResultRetry struct {
	mailbox SubAgentMailboxMessage
}

// retainParentCancelledJobResult keeps a killed job's terminal result under the
// task that started it. A terminal owner must not be woken by its own cancel
// result and the full output must not be copied into main's transcript; the
// durable owned-mailbox row stays until a legal later activation drains it
// before the owner's first request.
func (a *MainAgent) retainParentCancelledJobResult(payload *tools.JobFinishedPayload, backgroundID string) (retained, durable bool) {
	if a == nil || payload == nil {
		return false, false
	}
	rec := a.taskRecordByTaskID(payload.TaskID)
	if rec == nil && strings.TrimSpace(payload.AgentID) != "" {
		rec = a.taskRecordByInstanceID(payload.AgentID)
	}
	if rec == nil {
		return false, false
	}
	if !isTerminalSubAgentState(SubAgentState(strings.TrimSpace(rec.State))) {
		return false, false
	}
	ownerAgentID := strings.TrimSpace(rec.LatestInstanceID)
	if ownerAgentID == "" {
		ownerAgentID = strings.TrimSpace(payload.AgentID)
	}
	attempt := payload.TaskAttempt
	if attempt == 0 {
		attempt = rec.Attempt
	}
	summary := retainedJobResultSummary(payload, attempt)
	mailbox := SubAgentMailboxMessage{
		MessageID:      tools.JobResultMessageID(backgroundID),
		AgentID:        strings.TrimSpace(payload.AgentID),
		TaskID:         rec.TaskID,
		Attempt:        attempt,
		BackgroundID:   backgroundID,
		RetainForOwner: true,
		OwnerAgentID:   ownerAgentID,
		OwnerTaskID:    rec.TaskID,
		Kind:           SubAgentMailboxKindBackgroundResult,
		Priority:       SubAgentMailboxPriorityNotify,
		MessageType:    AgentMessageTypeNotice,
		Summary:        summary,
		SourceTaskID:   strings.TrimSpace(payload.TaskID),
		SourceAttempt:  payload.TaskAttempt,
	}
	if err := a.prepareRetainedJobResultMailbox(&mailbox); err != nil {
		log.Warnf("failed to persist retained parent-cancel job result task_id=%v job_id=%v error=%v", rec.TaskID, backgroundID, err)
		a.deferRetainedJobResult(backgroundID, mailbox, err)
		return true, false
	}
	a.enqueueOwnedSubAgentMailbox(mailbox)
	a.refreshSubAgentInboxSummary()
	return true, true
}

// retainedJobResultSummary renders the durable summary of a job result that the
// parent-cancel retention path keeps for its owner. The attempt header marks
// the result as belonging to an attempt that was already cancelled, so the
// owner reads it as history instead of as output of its current attempt; a
// normal completion keeps the raw text. Live retention and restore replay both
// render through this function so a restored row is byte-identical.
func retainedJobResultSummary(payload *tools.JobFinishedPayload, attempt uint64) string {
	summary := backgroundResultContent(payload)
	if !payload.RetainForOwner || !payload.ParentCancelled || attempt == 0 {
		return summary
	}
	return fmt.Sprintf("Retained result from cancelled attempt %d:\n%s", attempt, summary)
}

func (a *MainAgent) prepareRetainedJobResultMailbox(msg *SubAgentMailboxMessage) error {
	if a.retainedJobResultPersistHook != nil {
		if err := a.retainedJobResultPersistHook(msg); err != nil {
			return err
		}
	}
	return a.prepareSubAgentMailboxMessage(msg)
}

func (a *MainAgent) deferRetainedJobResult(backgroundID string, mailbox SubAgentMailboxMessage, err error) {
	mailbox.persistPending = true
	mailbox.noteUncertainAppend(err)
	a.retainedJobResultsMu.Lock()
	if a.retainedJobResults == nil {
		a.retainedJobResults = make(map[string]*retainedJobResultRetry)
	}
	entry := a.retainedJobResults[backgroundID]
	if entry == nil {
		entry = &retainedJobResultRetry{}
		a.retainedJobResults[backgroundID] = entry
	}
	entry.mailbox = mailbox
	a.retainedJobResultsMu.Unlock()
}

// retryPendingRetainedJobResults re-runs the durable owned-mailbox append for
// parent-cancelled results whose first append failed. The outbox row and the
// completion notification stay unacked until this retry lands, so the result
// remains available to the owner's next activation.
func (a *MainAgent) retryPendingRetainedJobResults() {
	if a == nil {
		return
	}
	a.retainedJobResultsMu.Lock()
	if len(a.retainedJobResults) == 0 {
		a.retainedJobResultsMu.Unlock()
		return
	}
	pending := a.retainedJobResults
	a.retainedJobResults = nil
	a.retainedJobResultsMu.Unlock()
	for backgroundID, entry := range pending {
		if entry == nil {
			continue
		}
		mailbox := entry.mailbox
		mailbox.persistPending = true
		if err := a.prepareRetainedJobResultMailbox(&mailbox); err != nil {
			log.Warnf("retrying retained parent-cancel job result failed job_id=%v error=%v", backgroundID, err)
			a.emitToTUI(ErrorEvent{Err: fmt.Errorf("SubAgent retained job result durability degraded: %w", err)})
			a.deferRetainedJobResult(backgroundID, mailbox, err)
			continue
		}
		mailbox.persistPending = false
		a.enqueueOwnedSubAgentMailbox(mailbox)
		a.refreshSubAgentInboxSummary()
		tools.AckJobFinishedNotification(a.SessionDir(), backgroundID)
	}
}
