package session

import (
	"encoding/json"
	"testing"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
)

func TestExportPreservesInstructionAndSkillFactsWithoutUserTurns(t *testing.T) {
	fact := message.DirectoryInstructionFact{CheckoutRoot: "/repo", Scope: ".", Operation: message.DirectoryInstructionUpsert, SourcePath: "/repo/AGENTS.md", Body: "rules", BodyHash: message.DirectoryInstructionBodyHash("rules")}
	history := []message.Message{{Role: message.RoleUser, Content: "task"}, {Role: message.RoleUser, Kind: message.KindDirectoryInstructions, DirectoryInstructions: &message.DirectoryInstructions{Facts: []message.DirectoryInstructionFact{fact}}}, {Role: message.RoleUser, Kind: message.KindSkillDiscovery, Content: "discovered skill", SkillDiscovery: &message.SkillDiscoveryRecord{ID: "notice", Skills: []message.SkillActivationRef{{Identity: "skill", Revision: "v1"}}}}, {Role: message.RoleTool, ToolCallID: "call", ToolStatus: message.ToolStatusCancelled}}
	exported := Export(history, nil, nil)
	data, err := jsonx.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ExportedSession
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Messages[1].DirectoryInstructions; got == nil || len(got.Facts) != 1 || got.Facts[0] != fact {
		t.Fatalf("directory instruction facts lost in JSON roundtrip: %+v", got)
	}
	restored := exported.ToMessages()
	if len(restored) != len(history) || restored[1].DirectoryInstructions.Facts[0] != fact || restored[2].SkillDiscovery.ID != "notice" || restored[3].ToolStatus != history[3].ToolStatus {
		t.Fatalf("facts lost: %+v", restored)
	}
	restored[1].DirectoryInstructions.Facts[0].Body = "mutated-restored"
	if history[1].DirectoryInstructions.Facts[0].Body != "rules" {
		t.Fatal("restore aliases canonical fact storage")
	}
	if exported.Messages[1].DirectoryInstructions.Facts[0].Body != "rules" {
		t.Fatal("restore aliases exported fact storage")
	}
	exported.Messages[1].DirectoryInstructions.Facts[0].Body = "mutated-exported"
	if history[1].DirectoryInstructions.Facts[0].Body != "rules" {
		t.Fatal("export aliases canonical fact storage")
	}
	if restored[1].DirectoryInstructions.Facts[0].Body != "mutated-restored" {
		t.Fatal("export aliases restored fact storage")
	}
	turns := buildProjectedTurns(exported, DefaultProjectionLimits())
	if len(turns) != 1 || turns[0].UserText.Text != "task" {
		t.Fatalf("synthetic turns: %+v", turns)
	}
}
