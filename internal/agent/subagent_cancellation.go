package agent

import (
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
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
	var previous *TaskSettlement
	if record != nil && record.Attempt > 1 {
		previous = a.subs.settlements[taskAttemptKey{TaskID: taskID, Attempt: record.Attempt - 1}]
	}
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
		if messageIndex >= 0 && msg.SubAgentCancellation.DroppedInputs == 0 &&
			cancelledOnlyClarification(history[:messageIndex], previous, controlPlaneAgentID(record.OwnerAgentID)) {
			a.subs.mu.Lock()
			if current := a.subs.taskRecords[taskID]; current != nil && current.LatestInstanceID == agentID && current.Attempt == record.Attempt {
				current.completedBeforeClarificationCancel = true
			}
			a.subs.mu.Unlock()
		}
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

// Match the preceding settlement to its actual receipt: even a deferred
// complete call has a successful tool status. A later clarification must
// never hide an intervening correction or direct user request.
func cancelledOnlyClarification(history []message.Message, previous *TaskSettlement, ownerID string) bool {
	if previous == nil || previous.Outcome != string(SubAgentStateCompleted) || previous.Summary == "" {
		return false
	}
	var completeID string
	found, clarification := false, false
	for i := range history {
		msg := &history[i]
		switch msg.Role {
		case message.RoleAssistant:
			for _, call := range msg.ToolCalls {
				if call.Name == tools.NameComplete {
					completeID = call.ID
				}
			}
		case message.RoleTool:
			if completeID != "" && msg.ToolCallID == completeID && msg.ToolStatus == string(message.ToolStatusSuccess) && msg.Content == previous.Summary {
				found, clarification = true, false
			}
		case message.RoleUser:
			if !found {
				continue
			}
			if msg.Kind == message.KindSubAgentMailbox && msg.Mailbox != nil && msg.Mailbox.AgentID == ownerID && msg.Mailbox.Kind == "clarification" {
				clarification = true
			} else if msg.Kind == message.KindSubAgentMailbox || msg.IsCompactionSummary || message.IsUserAuthored(*msg) {
				found, clarification = false, false
			}
		}
	}
	return found && clarification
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
