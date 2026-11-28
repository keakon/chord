package workflow

import (
	"testing"

	"github.com/keakon/chord/internal/tools"
)

const twoNodeJSON = `{
  "version": 1,
  "name": "review",
  "inputs": {"files": {"type": "array", "items": {"type": "string"}}},
  "limits": {"max_nodes": 16, "max_parallel": 2},
  "nodes": [
    {
      "id": "inspect",
      "agent": "reviewer",
      "prompt": "Inspect the files",
      "input": {"files": {"from": "inputs", "path": "/files"}},
      "result_schema": {"type": "object", "required": ["findings"], "properties": {"findings": {"type": "array", "items": {"type": "string"}}}}
    },
    {
      "id": "verify",
      "agent": "verifier",
      "depends_on": ["inspect"],
      "prompt": "Verify findings",
      "input": {"findings": {"from": "inspect", "path": "/findings"}},
      "result_schema": {"type": "object", "required": ["confirmed"], "properties": {"confirmed": {"type": "boolean"}}}
    }
  ]
}`

const twoNodeYAML = `
version: 1
name: review
inputs:
  files:
    type: array
    items:
      type: string
limits:
  max_nodes: 16
  max_parallel: 2
nodes:
  - id: inspect
    agent: reviewer
    prompt: Inspect the files
    input:
      files:
        from: inputs
        path: /files
    result_schema:
      type: object
      required: [findings]
      properties:
        findings:
          type: array
          items:
            type: string
  - id: verify
    agent: verifier
    depends_on: [inspect]
    prompt: Verify findings
    input:
      findings:
        from: inspect
        path: /findings
    result_schema:
      type: object
      required: [confirmed]
      properties:
        confirmed:
          type: boolean
`

func testOptions() ValidateOptions {
	return ValidateOptions{
		AvailableAgents: []tools.AgentInfo{
			{Name: "reviewer"}, {Name: "verifier"},
		},
		GlobalMaxParallel: 10,
	}
}

func TestJSONAndYAMLProduceSameCanonicalGraph(t *testing.T) {
	fromJSON, err := ParseJSON([]byte(twoNodeJSON))
	if err != nil {
		t.Fatalf("ParseJSON: %v", err)
	}
	fromYAML, err := ParseYAML([]byte(twoNodeYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	jsonBytes, err := EncodeDefinition(fromJSON)
	if err != nil {
		t.Fatal(err)
	}
	yamlBytes, err := EncodeDefinition(fromYAML)
	if err != nil {
		t.Fatal(err)
	}
	if string(jsonBytes) != string(yamlBytes) {
		t.Fatalf("canonical graphs differ:\nJSON: %s\nYAML: %s", jsonBytes, yamlBytes)
	}
	if err := Validate(fromYAML, testOptions()); err != nil {
		t.Fatalf("Validate YAML graph: %v", err)
	}
}

func TestJSONAndYAMLCanonicalizeEquivalentFloatingPointSchemas(t *testing.T) {
	jsonSource := []byte(`{"version":1,"name":"numeric","inputs":{"settings":{"ratio":1.0}},"nodes":[{"id":"n","agent":"reviewer","prompt":"Inspect","result_schema":{"type":"object","properties":{"ratio":{"type":"number","minimum":1.0}}}}]}`)
	yamlSource := []byte(`version: 1
name: numeric
inputs:
  settings:
    ratio: 1
nodes:
  - id: n
    agent: reviewer
    prompt: Inspect
    result_schema:
      type: object
      properties:
        ratio:
          type: number
          minimum: 1e0
`)
	fromJSON, err := ParseJSON(jsonSource)
	if err != nil {
		t.Fatalf("ParseJSON: %v", err)
	}
	fromYAML, err := ParseYAML(yamlSource)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	jsonBytes, err := EncodeDefinition(fromJSON)
	if err != nil {
		t.Fatal(err)
	}
	yamlBytes, err := EncodeDefinition(fromYAML)
	if err != nil {
		t.Fatal(err)
	}
	if string(jsonBytes) != string(yamlBytes) {
		t.Fatalf("canonical graphs differ:\nJSON: %s\nYAML: %s", jsonBytes, yamlBytes)
	}
}

func TestYAMLSchemaNumbers(t *testing.T) {
	for _, value := range []string{".inf", "-.inf", ".nan"} {
		if _, err := ParseYAML([]byte("inputs:\n  bound: " + value)); err == nil {
			t.Errorf("accepted non-finite bound %q", value)
		}
	}
	for _, tc := range []struct{ yaml, want string }{
		{"-9007199254740993.01000", "-9007199254740993.01"},
		{"+9007199254740993.01000", "9007199254740993.01"},
		{"1.2300e-250", "1.23e-250"},
		{"-0.0", "0"},
	} {
		def, err := ParseYAML([]byte("inputs:\n  bound: " + tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(def.Inputs["bound"]); got != tc.want {
			t.Errorf("canonical %s = %s, want %s", tc.yaml, got, tc.want)
		}
	}
}

func TestParseJSONRejectsUnknownFields(t *testing.T) {
	raw := []byte(`{"version":1,"name":"x","nodes":[],"unexpected":1}`)
	if _, err := ParseJSON(raw); err == nil {
		t.Fatal("ParseJSON accepted an unknown field")
	}
}

func TestParseYAMLRejectsUnknownFields(t *testing.T) {
	raw := []byte("version: 1\nname: x\nnodes: []\nunexpected: 1\n")
	if _, err := ParseYAML(raw); err == nil {
		t.Fatal("ParseYAML accepted an unknown field")
	}
}

func TestParseJSONRejectsTrailingData(t *testing.T) {
	raw := []byte(twoNodeJSON + "\n{}")
	if _, err := ParseJSON(raw); err == nil {
		t.Fatal("ParseJSON accepted trailing JSON value")
	}
}

func TestParseYAMLRejectsMultipleDocuments(t *testing.T) {
	raw := []byte(twoNodeYAML + "\n---\nversion: 1\n")
	if _, err := ParseYAML(raw); err == nil {
		t.Fatal("ParseYAML accepted multiple documents")
	}
}
