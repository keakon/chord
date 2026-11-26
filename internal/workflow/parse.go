package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/jsonx"
)

// ParseJSON parses a dynamic workflow plan. Unknown fields are rejected so a
// misspelled constraint can never silently turn into an unbounded run.
func ParseJSON(data []byte) (*Definition, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("workflow definition is empty")
	}
	if len(data) > MaxDefinitionsBytes {
		return nil, fmt.Errorf("workflow definition exceeds %d bytes", MaxDefinitionsBytes)
	}
	var def Definition
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&def); err != nil {
		return nil, fmt.Errorf("decode workflow definition: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("workflow definition must contain exactly one JSON value")
	}
	if err := canonicalize(&def); err != nil {
		return nil, err
	}
	return &def, nil
}

// yamlDefinition mirrors Definition with yaml.Node placeholders for embedded
// JSON schema fragments. Keeping a separate type lets the YAML decoder use
// KnownFields(true) while still accepting arbitrary JSON-schema-shaped values.
type yamlDefinition struct {
	Version int                  `yaml:"version"`
	Name    string               `yaml:"name"`
	Inputs  map[string]yaml.Node `yaml:"inputs"`
	Limits  yamlLimits           `yaml:"limits"`
	Nodes   []yamlNode           `yaml:"nodes"`
}

type yamlLimits struct {
	MaxNodes    int `yaml:"max_nodes"`
	MaxParallel int `yaml:"max_parallel"`
}

type yamlNode struct {
	ID           string                     `yaml:"id"`
	Agent        string                     `yaml:"agent"`
	DependsOn    []string                   `yaml:"depends_on"`
	Prompt       string                     `yaml:"prompt"`
	Input        map[string]yamlInputSource `yaml:"input"`
	ResultSchema yaml.Node                  `yaml:"result_schema"`
}

type yamlInputSource struct {
	From string `yaml:"from"`
	Path string `yaml:"path"`
}

// ParseYAML parses a saved workflow. It must produce the same canonical
// Definition as the equivalent JSON plan; both paths canonicalize every schema
// fragment before validation.
func ParseYAML(data []byte) (*Definition, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("workflow definition is empty")
	}
	if len(data) > MaxDefinitionsBytes {
		return nil, fmt.Errorf("workflow definition exceeds %d bytes", MaxDefinitionsBytes)
	}
	var raw yamlDefinition
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode workflow YAML: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("decode workflow YAML: %w", err)
		}
		return nil, fmt.Errorf("workflow YAML must contain exactly one document")
	}

	def := &Definition{
		Version: raw.Version,
		Name:    raw.Name,
		Limits:  Limits{MaxNodes: raw.Limits.MaxNodes, MaxParallel: raw.Limits.MaxParallel},
		Nodes:   make([]Node, len(raw.Nodes)),
	}
	if len(raw.Inputs) > 0 {
		def.Inputs = make(map[string]json.RawMessage, len(raw.Inputs))
		for name, node := range raw.Inputs {
			encoded, err := yamlNodeToJSON(&node)
			if err != nil {
				return nil, fmt.Errorf("workflow input %q: %w", name, err)
			}
			def.Inputs[name] = encoded
		}
	}
	for i, n := range raw.Nodes {
		converted := Node{
			ID:        n.ID,
			Agent:     n.Agent,
			DependsOn: n.DependsOn,
			Prompt:    n.Prompt,
		}
		if len(n.Input) > 0 {
			converted.Input = make(map[string]InputSource, len(n.Input))
			for key, src := range n.Input {
				converted.Input[key] = InputSource{From: src.From, Path: src.Path}
			}
		}
		schema, err := yamlNodeToJSON(&n.ResultSchema)
		if err != nil {
			return nil, fmt.Errorf("node %q result_schema: %w", n.ID, err)
		}
		converted.ResultSchema = schema
		def.Nodes[i] = converted
	}
	if err := canonicalize(def); err != nil {
		return nil, err
	}
	return def, nil
}

// yamlNodeToJSON converts one YAML value into canonical JSON bytes. A missing
// node yields nil, which is the same "no schema" representation ParseJSON uses.
func yamlNodeToJSON(node *yaml.Node) (json.RawMessage, error) {
	if node == nil || node.Kind == 0 {
		return nil, nil
	}
	var value any
	if err := node.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode YAML value: %w", err)
	}
	return canonicalJSON(value)
}

// canonicalize normalizes every embedded schema fragment so JSON and YAML
// inputs with the same meaning serialize to byte-identical run records.
func canonicalize(def *Definition) error {
	if len(def.Inputs) > 0 {
		for name, raw := range def.Inputs {
			canon, err := canonicalRaw(raw)
			if err != nil {
				return fmt.Errorf("workflow input %q: %w", name, err)
			}
			def.Inputs[name] = canon
		}
	}
	for i := range def.Nodes {
		canon, err := canonicalRaw(def.Nodes[i].ResultSchema)
		if err != nil {
			return fmt.Errorf("node %q result_schema: %w", def.Nodes[i].ID, err)
		}
		def.Nodes[i].ResultSchema = canon
		if def.Nodes[i].DependsOn == nil {
			def.Nodes[i].DependsOn = []string{}
		}
		if def.Nodes[i].Input == nil {
			def.Nodes[i].Input = map[string]InputSource{}
		}
	}
	if def.Inputs == nil {
		def.Inputs = map[string]json.RawMessage{}
	}
	return nil
}

func canonicalRaw(raw json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("schema must be valid JSON: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("schema must contain exactly one JSON value")
	}
	return canonicalJSON(value)
}

func canonicalJSON(value any) (json.RawMessage, error) {
	encoded, err := jsonx.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("canonicalize schema: %w", err)
	}
	return json.RawMessage(encoded), nil
}

// EncodeDefinition serializes a validated definition into its canonical durable
// form. Run records and saved workflows both use this encoding.
func EncodeDefinition(def *Definition) ([]byte, error) {
	data, err := jsonx.Marshal(def)
	if err != nil {
		return nil, fmt.Errorf("encode workflow definition: %w", err)
	}
	return data, nil
}
