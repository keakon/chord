package llm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/message"
)

func responsesSteerMessagesAfterParent(messages []message.Message, parentResponseID string) ([]message.Message, error) {
	if parentResponseID == "" {
		return nil, fmt.Errorf("responses steer continuation has no parent response ID")
	}
	parentIndex := -1
	for i := range messages {
		if messages[i].ResponsesProviderResponseID != parentResponseID {
			continue
		}
		if parentIndex >= 0 {
			return nil, fmt.Errorf("responses steer parent response ID appears more than once")
		}
		parentIndex = i
	}
	if parentIndex < 0 {
		return nil, fmt.Errorf("responses steer parent response is missing from transcript")
	}
	return messages[parentIndex+1:], nil
}

func responsesSteerRequiredInputFromParent(
	messages []message.Message,
	parentResponseID string,
	input []responsesInputItem,
) ([]ResponsesSteerRequiredInput, error) {
	var parent *message.Message
	for i := range messages {
		if messages[i].ResponsesProviderResponseID != parentResponseID {
			continue
		}
		if parent != nil {
			return nil, fmt.Errorf("responses steer parent response ID appears more than once")
		}
		parent = &messages[i]
	}
	if parent == nil || parent.Role != message.RoleAssistant {
		return nil, fmt.Errorf("responses steer parent response is missing from transcript")
	}

	callIDs := make(map[string]struct{}, len(parent.ResponsesOutput)+len(parent.ToolCalls))
	for _, item := range parent.ResponsesOutput {
		if item.Type != "function_call" && item.Type != "custom_tool_call" {
			continue
		}
		callID := item.CallID
		if callID == "" {
			callID = item.ID
		}
		if callID != "" {
			callIDs[callID] = struct{}{}
		}
	}
	for _, call := range parent.ToolCalls {
		if call.ID != "" {
			callIDs[call.ID] = struct{}{}
		}
	}
	if len(callIDs) == 0 {
		return nil, fmt.Errorf("responses steer parent has no finalized client tool calls")
	}

	required := make([]ResponsesSteerRequiredInput, 0, len(callIDs))
	for callID := range callIDs {
		match := -1
		for i, item := range input {
			if item.CallID != callID || !isResponsesSteerToolOutput(item.Type) {
				continue
			}
			if match >= 0 {
				return nil, fmt.Errorf("responses steer tool call %q has multiple durable results", callID)
			}
			match = i
		}
		if match < 0 {
			return nil, fmt.Errorf("responses steer tool call %q has no durable result", callID)
		}
		item := input[match]
		required = append(required, ResponsesSteerRequiredInput{
			Type: item.Type, CallID: item.CallID, ApprovalRequestID: item.ApprovalRequestID, Execution: item.Execution,
		})
	}
	slices.SortFunc(required, func(a, b ResponsesSteerRequiredInput) int {
		if a.Type != b.Type {
			return strings.Compare(a.Type, b.Type)
		}
		if a.CallID != b.CallID {
			return strings.Compare(a.CallID, b.CallID)
		}
		if a.ApprovalRequestID != b.ApprovalRequestID {
			return strings.Compare(a.ApprovalRequestID, b.ApprovalRequestID)
		}
		return strings.Compare(a.Execution, b.Execution)
	})
	return required, nil
}

func isResponsesSteerToolOutput(itemType string) bool {
	switch itemType {
	case "function_call_output", "custom_tool_call_output", "computer_call_output",
		"shell_call_output", "apply_patch_call_output", "tool_search_output":
		return true
	default:
		return false
	}
}

func equalResponsesSteerRequiredInputSet(left, right []ResponsesSteerRequiredInput) bool {
	left, leftErr := validateResponsesSteerRequiredInput(left)
	right, rightErr := validateResponsesSteerRequiredInput(right)
	if leftErr != nil || rightErr != nil || len(left) != len(right) {
		return false
	}
	sortRequired := func(required []ResponsesSteerRequiredInput) {
		slices.SortFunc(required, func(a, b ResponsesSteerRequiredInput) int {
			if a.Type != b.Type {
				return strings.Compare(a.Type, b.Type)
			}
			if a.CallID != b.CallID {
				return strings.Compare(a.CallID, b.CallID)
			}
			if a.ApprovalRequestID != b.ApprovalRequestID {
				return strings.Compare(a.ApprovalRequestID, b.ApprovalRequestID)
			}
			return strings.Compare(a.Execution, b.Execution)
		})
	}
	sortRequired(left)
	sortRequired(right)
	return slices.Equal(left, right)
}

func filterResponsesSteerContinuationInput(input []responsesInputItem, required []ResponsesSteerRequiredInput) ([]responsesInputItem, error) {
	if len(required) == 0 {
		return input, nil
	}
	required, err := validateResponsesSteerRequiredInput(required)
	if err != nil {
		return nil, err
	}
	selected := make(map[int]struct{}, len(required))
	for _, expected := range required {
		match := -1
		for i, item := range input {
			if item.Type != expected.Type ||
				(expected.CallID != "" && item.CallID != expected.CallID) ||
				(expected.ApprovalRequestID != "" && item.ApprovalRequestID != expected.ApprovalRequestID) ||
				(expected.Execution != "" && item.Execution != expected.Execution) {
				continue
			}
			if match >= 0 {
				return nil, fmt.Errorf("responses steer required input %q has multiple matching results", expected.Type)
			}
			match = i
		}
		if match < 0 {
			return nil, fmt.Errorf("responses steer required input %q has no matching durable result", expected.Type)
		}
		selected[match] = struct{}{}
	}
	filtered := make([]responsesInputItem, 0, len(required)+len(input))
	for i, item := range input {
		_, isRequired := selected[i]
		isCurrentUserInput := item.Type == "message" && item.Role == "user"
		isCurrentInstruction := item.Type == "message" && item.Role == "developer"
		isToolDeclaration := item.Type == "additional_tools"
		if isRequired || isCurrentUserInput || isCurrentInstruction || isToolDeclaration {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}
