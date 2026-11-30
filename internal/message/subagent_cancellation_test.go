package message

import (
	"encoding/json"
	"testing"
)

func TestSubAgentCancellationMessageCloneAndRoundTrip(t *testing.T) {
	msg := Message{
		Role: RoleUser,
		Kind: KindSubAgentCancellation,
		SubAgentCancellation: &SubAgentCancellationMetadata{
			AgentID: "worker-1", TaskID: "task-1", Attempt: 2,
			Actor: "stopped by main agent", Reason: "stop requested", DroppedInputs: 3,
		},
	}
	if IsUserAuthored(msg) {
		t.Fatal("runtime cancellation notice must not be classified as user-authored")
	}

	cloned := msg.Clone()
	cloned.SubAgentCancellation.Reason = "changed"
	if msg.SubAgentCancellation.Reason != "stop requested" {
		t.Fatal("Clone shared cancellation metadata with the original message")
	}

	encoded, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var restored Message
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if restored.Kind != KindSubAgentCancellation || restored.SubAgentCancellation == nil ||
		*restored.SubAgentCancellation != *msg.SubAgentCancellation {
		t.Fatalf("round-tripped cancellation message = %#v", restored)
	}
}
