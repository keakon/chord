package agent

import (
	"fmt"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func reconcileResponsesSteerJournal(
	manager *recovery.RecoveryManager,
	records []recovery.ResponsesSteerJournalRecord,
	messages []message.Message,
) ([]recovery.ResponsesSteerJournalRecord, []message.Message, int, error) {
	latest := make(map[string]recovery.ResponsesSteerJournalRecord, len(records))
	inputs := make(map[string]string, len(records))
	for _, record := range records {
		latest[record.OperationID] = record
		if record.State == recovery.ResponsesSteerJournalStateQueuedLocal {
			inputs[record.OperationID] = record.Input
		}
	}
	committed := make(map[string]message.Message, len(messages))
	for _, msg := range messages {
		if msg.ResponsesSteerOperationID != "" {
			committed[msg.ResponsesSteerOperationID] = msg
		}
	}

	ordered := make([]recovery.ResponsesSteerJournalRecord, 0, len(latest))
	for _, record := range records {
		if latest[record.OperationID].Sequence == record.Sequence {
			ordered = append(ordered, record)
		}
	}
	for i := range ordered {
		record := ordered[i]
		switch record.State {
		case recovery.ResponsesSteerJournalStateQueuedLocal:
			record.State = recovery.ResponsesSteerJournalStateNotSent
			record.Input = ""
			sequence, err := manager.AppendResponsesSteerRecord(record)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("mark operation %q not sent: %w", record.OperationID, err)
			}
			record.Sequence = sequence
			latest[record.OperationID] = record
		case recovery.ResponsesSteerJournalStateIntentSynced,
			recovery.ResponsesSteerJournalStateWritten,
			recovery.ResponsesSteerJournalStateAccepted,
			recovery.ResponsesSteerJournalStatePending:
			record.State = recovery.ResponsesSteerJournalStateOutcomeUnknown
			record.RequiredInput = nil
			record.Input = ""
			sequence, err := manager.AppendResponsesSteerRecord(record)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("mark operation %q outcome unknown: %w", record.OperationID, err)
			}
			record.Sequence = sequence
			latest[record.OperationID] = record
		case recovery.ResponsesSteerJournalStateApplied:
			if msg, exists := committed[record.OperationID]; exists {
				if msg.Role != message.RoleUser || msg.Content != inputs[record.OperationID] {
					return nil, nil, 0, fmt.Errorf("applied operation %q conflicts with its transcript message", record.OperationID)
				}
				if !responsesSteerTranscriptMessageIsOrdered(messages, record) {
					return nil, nil, 0, fmt.Errorf("applied operation %q is out of transcript order", record.OperationID)
				}
			} else {
				if inputs[record.OperationID] == "" || !responsesSteerTranscriptAppendIsOrdered(messages, record) {
					return nil, nil, 0, fmt.Errorf("applied operation %q is missing an ordered transcript message", record.OperationID)
				}
				msg := message.Message{
					Role:                      message.RoleUser,
					Content:                   inputs[record.OperationID],
					ResponsesSteerOperationID: record.OperationID,
				}
				if err := manager.PersistMessageDurable(record.AgentID, msg); err != nil {
					return nil, nil, 0, fmt.Errorf("restore applied operation %q transcript message: %w", record.OperationID, err)
				}
				messages = append(messages, msg)
				committed[record.OperationID] = msg
			}
			record.State = recovery.ResponsesSteerJournalStateHistoryCommitted
			sequence, err := manager.AppendResponsesSteerRecord(record)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("mark operation %q transcript committed: %w", record.OperationID, err)
			}
			record.Sequence = sequence
			latest[record.OperationID] = record
		case recovery.ResponsesSteerJournalStateHistoryCommitted:
			msg, exists := committed[record.OperationID]
			if !exists {
				return nil, nil, 0, fmt.Errorf("committed operation %q is missing its transcript message", record.OperationID)
			}
			if msg.Role != message.RoleUser || msg.Content != inputs[record.OperationID] ||
				!responsesSteerTranscriptMessageIsOrdered(messages, record) {
				return nil, nil, 0, fmt.Errorf("committed operation %q conflicts with transcript order or content", record.OperationID)
			}
		}
	}
	for i := range ordered {
		record := latest[ordered[i].OperationID]
		record.Input = inputs[record.OperationID]
		ordered[i] = record
	}
	var unknown int
	for _, record := range ordered {
		if record.State == recovery.ResponsesSteerJournalStateOutcomeUnknown {
			unknown++
		}
	}
	return ordered, messages, unknown, nil
}

func responsesSteerTranscriptAppendIsOrdered(messages []message.Message, record recovery.ResponsesSteerJournalRecord) bool {
	parentIndex := -1
	for i, msg := range messages {
		if msg.ResponsesProviderResponseID == record.SuccessorResponseID {
			return false
		}
		if msg.Role == message.RoleAssistant && msg.ResponsesProviderResponseID == record.ParentResponseID {
			if parentIndex >= 0 {
				return false
			}
			parentIndex = i
		}
	}
	if parentIndex < 0 {
		return false
	}
	parent := messages[parentIndex]
	expected := make(map[string]struct{}, len(parent.ToolCalls))
	for _, call := range parent.ToolCalls {
		if call.ID == "" {
			return false
		}
		expected[call.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(expected))
	for _, msg := range messages[parentIndex+1:] {
		if msg.Role != message.RoleTool || msg.ToolCallID == "" {
			return false
		}
		if _, ok := expected[msg.ToolCallID]; !ok {
			return false
		}
		if _, ok := seen[msg.ToolCallID]; ok {
			return false
		}
		seen[msg.ToolCallID] = struct{}{}
	}
	return len(seen) == len(expected)
}

func responsesSteerTranscriptMessageIsOrdered(messages []message.Message, record recovery.ResponsesSteerJournalRecord) bool {
	parentIndex, steerIndex, successorIndex := -1, -1, -1
	for i, msg := range messages {
		if msg.Role == message.RoleAssistant && msg.ResponsesProviderResponseID == record.ParentResponseID {
			if parentIndex >= 0 {
				return false
			}
			parentIndex = i
		}
		if msg.ResponsesSteerOperationID == record.OperationID {
			if steerIndex >= 0 {
				return false
			}
			steerIndex = i
		}
		if record.SuccessorResponseID != "" && msg.Role == message.RoleAssistant && msg.ResponsesProviderResponseID == record.SuccessorResponseID {
			if successorIndex >= 0 {
				return false
			}
			successorIndex = i
		}
	}
	if parentIndex < 0 || steerIndex <= parentIndex || (successorIndex >= 0 && steerIndex >= successorIndex) {
		return false
	}
	parent := messages[parentIndex]
	expected := make(map[string]struct{}, len(parent.ToolCalls))
	for _, call := range parent.ToolCalls {
		if call.ID == "" {
			return false
		}
		expected[call.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(expected))
	for _, msg := range messages[parentIndex+1 : steerIndex] {
		if msg.Role != message.RoleTool || msg.ToolCallID == "" {
			return false
		}
		if _, ok := expected[msg.ToolCallID]; !ok {
			return false
		}
		if _, ok := seen[msg.ToolCallID]; ok {
			return false
		}
		seen[msg.ToolCallID] = struct{}{}
	}
	return len(seen) == len(expected)
}
