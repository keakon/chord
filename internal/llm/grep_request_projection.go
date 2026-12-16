package llm

import (
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tooloutput"
)

// projectGrepResultsForProvider builds a shallow copy only when a successful
// grep result can be shortened for this target. The source history and every
// retry/fallback boundary keep their canonical tool output.
func projectGrepResultsForProvider(messages []message.Message) []message.Message {
	if len(messages) == 0 {
		return messages
	}
	hasGrepCall := false
	for i := range messages {
		if messages[i].Role != message.RoleAssistant {
			continue
		}
		for _, call := range messages[i].ToolCalls {
			if toolname.Normalize(call.Name) == toolname.Grep {
				hasGrepCall = true
				break
			}
		}
		if hasGrepCall {
			break
		}
	}
	if !hasGrepCall {
		return messages
	}

	type callState struct {
		assistantIndex int
		calls          int
		results        int
		grep           bool
	}
	states := make(map[string]callState)
	for i := range messages {
		if messages[i].Role != message.RoleAssistant {
			continue
		}
		for _, call := range messages[i].ToolCalls {
			if call.ID == "" {
				continue
			}
			state := states[call.ID]
			state.assistantIndex = i
			state.calls++
			state.grep = state.grep || toolname.Normalize(call.Name) == toolname.Grep
			states[call.ID] = state
		}
	}
	for i := range messages {
		if messages[i].Role != message.RoleTool || messages[i].ToolCallID == "" {
			continue
		}
		state, ok := states[messages[i].ToolCallID]
		if !ok {
			continue
		}
		state.results++
		states[messages[i].ToolCallID] = state
	}

	var projected []message.Message
	for i := range messages {
		msg := messages[i]
		if msg.Role != message.RoleTool || msg.ToolCallID == "" ||
			!message.IsToolResultSuccessStatus(msg.ToolStatus) {
			continue
		}
		state, ok := states[msg.ToolCallID]
		if !ok || !state.grep || state.calls != 1 || state.results != 1 ||
			state.assistantIndex >= i || msg.Content == "" {
			continue
		}
		grouped := tooloutput.GroupGrepOutputForRequest(msg.Content)
		if grouped == msg.Content {
			continue
		}
		if projected == nil {
			projected = append([]message.Message(nil), messages...)
		}
		projected[i].Content = grouped
	}
	if projected == nil {
		return messages
	}
	return projected
}
