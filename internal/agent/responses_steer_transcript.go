package agent

import (
	"github.com/keakon/chord/internal/message"
)

func responsesSteerCompactionHeadSplit(messages []message.Message, proposed int) int {
	headSplit := min(max(proposed, 0), len(messages))
	for index := range headSplit {
		if messages[index].Role == message.RoleUser && messages[index].ResponsesSteerOperationID != "" {
			return index
		}
	}
	return headSplit
}
