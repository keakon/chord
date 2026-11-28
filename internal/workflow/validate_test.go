package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func validDefinition(t *testing.T) *Definition {
	t.Helper()
	def, err := ParseJSON([]byte(twoNodeJSON))
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func TestValidateAcceptsValidGraph(t *testing.T) {
	if err := Validate(validDefinition(t), testOptions()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejectsUnsupportedVersion(t *testing.T) {
	def := validDefinition(t)
	def.Version = 2
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("Validate error = %v, want version rejection", err)
	}
}

func TestValidateRejectsDuplicateIDs(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[1].ID = def.Nodes[0].ID
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "duplicate id") {
		t.Fatalf("Validate error = %v, want duplicate id", err)
	}
}

func TestValidateRejectsCycles(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[0].DependsOn = []string{"verify"}
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("Validate error = %v, want cycle", err)
	}
}

func TestValidateRejectsUnknownDependency(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[1].DependsOn = []string{"missing"}
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "unknown node") {
		t.Fatalf("Validate error = %v, want unknown node", err)
	}
}

func TestValidateNormalizesDependencyIDs(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[1].DependsOn = []string{" inspect "}
	if err := Validate(def, testOptions()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := def.Nodes[1].DependsOn[0]; got != "inspect" {
		t.Fatalf("dependency = %q, want normalized node ID", got)
	}
}

func TestValidateRejectsUnavailableAgent(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[0].Agent = "no-such-agent"
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "not an available SubAgent") {
		t.Fatalf("Validate error = %v, want unavailable agent", err)
	}
}

func TestValidateRejectsInvalidSchema(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[0].ResultSchema = json.RawMessage(`{"type":"object","pattern":"x"}`)
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Validate error = %v, want unsupported keyword", err)
	}
}

func TestValidateRejectsMappingWithoutDependency(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[1].DependsOn = nil
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "must also be in depends_on") {
		t.Fatalf("Validate error = %v, want dependency rejection", err)
	}
}

func TestValidateRejectsMappingIntoUnknownSchemaField(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[1].Input["findings"] = InputSource{From: "inspect", Path: "/missing"}
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "no property") {
		t.Fatalf("Validate error = %v, want schema path rejection", err)
	}
}

func TestValidateAcceptsMappingThroughArrayItems(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[0].ResultSchema = json.RawMessage(`{"type":"object","properties":{"children":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"}}}}}}`)
	def.Nodes[1].Input["findings"] = InputSource{From: "inspect", Path: "/children/0/name"}
	if err := Validate(def, testOptions()); err != nil {
		t.Fatalf("Validate rejected array item mapping: %v", err)
	}
}

func TestValidateRejectsInvalidArrayPointerIndex(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[0].ResultSchema = json.RawMessage(`{"type":"object","properties":{"children":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"}}}}}}`)
	def.Nodes[1].Input["findings"] = InputSource{From: "inspect", Path: "/children/01/name"}
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "invalid array index") {
		t.Fatalf("Validate error = %v, want invalid array index rejection", err)
	}
}

func TestNestedWorkflowInputPointer(t *testing.T) {
	def := validDefinition(t)
	src := InputSource{From: inputsSource, Path: "/files/0"}
	def.Nodes[0].Input["file"] = src
	if err := Validate(def, testOptions()); err != nil {
		t.Fatal(err)
	}
	run := &RunRecord{Inputs: map[string]json.RawMessage{"files": json.RawMessage(`["sample"]`)}}
	got, err := sourceValue(run, nil, src)
	if err != nil || got != "sample" {
		t.Fatalf("nested input = %v, %v", got, err)
	}
}

func TestValidateRejectsPointerInjection(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[1].Input["findings"] = InputSource{From: "inspect", Path: "findings"}
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "start with '/'") {
		t.Fatalf("Validate error = %v, want pointer rejection", err)
	}
}

func TestValidateRejectsExcessiveLimits(t *testing.T) {
	def := validDefinition(t)
	def.Limits.MaxParallel = MaxParallelCap + 1
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "hard cap") {
		t.Fatalf("Validate error = %v, want hard cap", err)
	}

	def = validDefinition(t)
	def.Limits.MaxParallel = 8
	opts := testOptions()
	opts.GlobalMaxParallel = 4
	if err := Validate(def, opts); err == nil || !strings.Contains(err.Error(), "global runtime capacity") {
		t.Fatalf("Validate error = %v, want global capacity", err)
	}
}

func TestValidateRejectsNodeCountAboveLimit(t *testing.T) {
	def := validDefinition(t)
	def.Limits.MaxNodes = 1
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "over limits.max_nodes") {
		t.Fatalf("Validate error = %v, want node limit", err)
	}
}

func TestValidateRejectsSelfDependency(t *testing.T) {
	def := validDefinition(t)
	def.Nodes[0].DependsOn = []string{"inspect"}
	if err := Validate(def, testOptions()); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("Validate error = %v, want self-dependency", err)
	}
}
