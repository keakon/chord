package agent

import (
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestResponsesSteerCompactionPreservesOperationMessageInTail(t *testing.T) {
	messages := []message.Message{
		{Role: message.RoleUser, Content: "first"},
		{Role: message.RoleAssistant, Content: "first answer"},
		{Role: message.RoleUser, Content: "steer", ResponsesSteerOperationID: "operation-1"},
		{Role: message.RoleAssistant, Content: "steered response"},
	}
	for _, proposed := range []int{3, len(messages)} {
		if got := responsesSteerCompactionHeadSplit(messages, proposed); got != 2 {
			t.Fatalf("responsesSteerCompactionHeadSplit(%d) = %d, want 2", proposed, got)
		}
	}
}

func TestResponsesSteerCompactionLeavesEarlierCutoffUnchanged(t *testing.T) {
	messages := []message.Message{
		{Role: message.RoleUser, Content: "first"},
		{Role: message.RoleAssistant, Content: "first answer"},
		{Role: message.RoleUser, Content: "steer", ResponsesSteerOperationID: "operation-1"},
		{Role: message.RoleAssistant, Content: "steered response"},
	}
	if got := responsesSteerCompactionHeadSplit(messages, 1); got != 1 {
		t.Fatalf("responsesSteerCompactionHeadSplit(1) = %d, want 1", got)
	}
}
