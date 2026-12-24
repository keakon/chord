package message

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/keakon/chord/internal/jsonx"
)

func TestTaskEvidenceRoundTripAndClone(t *testing.T) {
	t.Parallel()
	for _, evidence := range []*TaskEvidence{
		nil,
		{TaskID: "task-1", ChangedPaths: []string{"sample.go"}, FileAttributionIncomplete: true},
		{TaskID: "task-1", FileAttributionIncomplete: true},
	} {
		msg := Message{Role: RoleUser, IsCompactionSummary: true, CompactionTaskEvidence: evidence}
		data, err := jsonx.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		var restored Message
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(restored.CompactionTaskEvidence, evidence) {
			t.Fatalf("round trip = %#v, want %#v", restored.CompactionTaskEvidence, evidence)
		}
		cloned := msg.Clone()
		if !reflect.DeepEqual(cloned.CompactionTaskEvidence, evidence) {
			t.Fatalf("clone = %#v, want %#v", cloned.CompactionTaskEvidence, evidence)
		}
		if evidence != nil {
			cloned.CompactionTaskEvidence.TaskID = "task-2"
			if evidence.TaskID != "task-1" {
				t.Fatal("clone shares the evidence pointer")
			}
			if len(evidence.ChangedPaths) > 0 {
				cloned.CompactionTaskEvidence.ChangedPaths[0] = "other.go"
				if evidence.ChangedPaths[0] != "sample.go" {
					t.Fatal("clone shares the paths slice")
				}
			}
		}
	}
}

func TestCompactionResponseReceiptIDsRoundTripAndClone(t *testing.T) {
	t.Parallel()
	msg := Message{Role: RoleUser, IsCompactionSummary: true, CompactionResponseReceiptIDs: []string{"response-1", "response-2"}}
	data, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored.CompactionResponseReceiptIDs, msg.CompactionResponseReceiptIDs) {
		t.Fatalf("round trip receipts = %v, want %v", restored.CompactionResponseReceiptIDs, msg.CompactionResponseReceiptIDs)
	}
	cloned := msg.Clone()
	cloned.CompactionResponseReceiptIDs[0] = "changed"
	if msg.CompactionResponseReceiptIDs[0] != "response-1" {
		t.Fatal("clone shares the response receipt slice")
	}
}
