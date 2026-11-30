package agent

import (
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
)

func (a *MainAgent) appendSubAgentCancellationNotice(agentID, taskID string, droppedInputs int) {
	if a == nil {
		return
	}
	agentID = strings.TrimSpace(agentID)
	taskID = strings.TrimSpace(taskID)
	if agentID == "" || taskID == "" {
		return
	}
	a.flushPersist()
	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()

	a.subs.mu.RLock()
	record := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if record == nil || record.LatestInstanceID != agentID || record.State != string(SubAgentStateCancelled) ||
		!record.SettlementDurable || record.LatestSettlement == nil ||
		record.LatestSettlement.TaskID != taskID || record.LatestSettlement.Attempt == 0 ||
		record.LatestSettlement.Attempt != record.Attempt ||
		record.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
		return
	}

	manager := a.recoveryManagerForEpoch(a.recoverySessionEpoch())
	if manager == nil {
		log.Warnf("cannot persist SubAgent cancellation notice without recovery manager task_id=%v agent_id=%v", taskID, agentID)
		return
	}
	messages, err := manager.LoadMessages(agentID)
	if err != nil {
		log.Warnf("cannot load SubAgent transcript for cancellation notice task_id=%v agent_id=%v error=%v", taskID, agentID, err)
		return
	}

	msg, _, exists := findSubAgentCancellationMessage(messages, taskID, record.Attempt)
	if !exists {
		actor := strings.TrimSpace(record.ClosedReason)
		if actor == "" {
			actor = "runtime"
		}
		reason := strings.TrimSpace(record.LatestSettlement.Summary)
		if reason == "" {
			reason = actor
		}
		droppedInputs = max(droppedInputs, record.CancellationDroppedInputs)
		msg = message.Message{
			Role: message.RoleUser,
			Kind: message.KindSubAgentCancellation,
			SubAgentCancellation: &message.SubAgentCancellationMetadata{
				AgentID:       agentID,
				TaskID:        taskID,
				Attempt:       record.Attempt,
				Actor:         actor,
				Reason:        reason,
				DroppedInputs: max(droppedInputs, 0),
			},
		}
		if err := manager.PersistMessageDurable(agentID, msg); err != nil {
			a.noteSubAgentCancellationPersistenceFailure(agentID, taskID, err)
			return
		}
		messages = append(messages, msg)
	}

	messageIndex := -1
	history, err := loadTaskHistoryMessages(manager, record, loadToolActivityStarted(manager))
	if err != nil {
		log.Warnf("cannot rebuild SubAgent transcript index for cancellation notice task_id=%v agent_id=%v error=%v", taskID, agentID, err)
	} else {
		_, messageIndex, _ = findSubAgentCancellationMessage(history, taskID, record.Attempt)
	}
	if messageIndex < 0 {
		_, messageIndex, _ = findSubAgentCancellationMessage(messages, taskID, record.Attempt)
	}
	a.emitToTUI(SubAgentCancellationAppendedEvent{
		Message:      msg.Clone(),
		MessageIndex: messageIndex,
		AgentID:      agentID,
	})
}

func (a *MainAgent) restoreMissingSubAgentCancellationNotices() {
	if a == nil {
		return
	}
	a.subs.mu.RLock()
	records := make([]*DurableTaskRecord, 0, len(a.subs.taskRecords))
	for _, record := range a.subs.taskRecords {
		if record != nil && record.State == string(SubAgentStateCancelled) && record.SettlementDurable {
			records = append(records, cloneDurableTaskRecord(record))
		}
	}
	a.subs.mu.RUnlock()
	for _, record := range records {
		if record.LatestSettlement == nil || record.LatestSettlement.TaskID != record.TaskID ||
			record.LatestSettlement.Attempt != record.Attempt ||
			record.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
			continue
		}
		a.appendSubAgentCancellationNotice(record.LatestInstanceID, record.TaskID, record.CancellationDroppedInputs)
	}
}

func findSubAgentCancellationMessage(messages []message.Message, taskID string, attempt uint64) (message.Message, int, bool) {
	for i, msg := range messages {
		metadata := msg.SubAgentCancellation
		if msg.Kind != message.KindSubAgentCancellation || metadata == nil ||
			metadata.TaskID != taskID || metadata.Attempt != attempt {
			continue
		}
		return msg, i, true
	}
	return message.Message{}, -1, false
}

func (a *MainAgent) noteSubAgentCancellationPersistenceFailure(agentID, taskID string, err error) {
	if runtime := a.subs.runtime(agentID); runtime != nil {
		switch typed := runtime.(type) {
		case *SubAgent:
			typed.notePersistenceFailure(err)
		case *externalWorker:
			typed.persistence.markDegraded(err)
		}
	}
	log.Warnf("SubAgent cancellation notice durability degraded task_id=%v agent_id=%v error=%v", taskID, agentID, err)
}
