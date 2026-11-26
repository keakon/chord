// Package workflow implements validated, resumable DAG execution over Chord's
// existing SubAgent tasks. It is deliberately free of imports from agent and
// tools: the runtime wires those in through the Executor interface, so the
// definition and scheduling logic can be tested without starting workers.
package workflow

import "encoding/json"

// DefinitionVersion is the only accepted workflow definition version. A new
// version requires an explicit migration rather than lenient interpretation.
const DefinitionVersion = 1

// DefaultLimits and the hard ceilings bound both dynamic JSON plans and saved
// YAML workflows. Parallelism stays below the default global runtime pool so
// a workflow can never consume every slot in the process.
const (
	DefaultMaxNodes      = 16
	MaxNodesCap          = 64
	DefaultMaxParallel   = 4
	MaxParallelCap       = 8
	MaxPromptBytes       = 16 << 10
	MaxNodeIDLength      = 64
	MaxDefinitionsBytes  = 1 << 20
	MaxInputMappings     = 128
	MaxInputPathSegments = 64
)

// Definition is the canonical, immutable form shared by dynamic JSON plans and
// saved YAML workflows. JSON tags encode it into run records; YAML tags let a
// saved workflow round-trip through the same shape.
type Definition struct {
	Version int                        `json:"version" yaml:"version"`
	Name    string                     `json:"name" yaml:"name"`
	Inputs  map[string]json.RawMessage `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Limits  Limits                     `json:"limits,omitzero" yaml:"limits,omitempty"`
	Nodes   []Node                     `json:"nodes" yaml:"nodes"`
}

// Limits is the workflow-local resource envelope. Zero fields use defaults;
// the validator rejects values above the hard ceilings.
type Limits struct {
	MaxNodes    int `json:"max_nodes,omitzero" yaml:"max_nodes,omitempty"`
	MaxParallel int `json:"max_parallel,omitzero" yaml:"max_parallel,omitempty"`
}

// Node is one agent step. Agent is a name resolved against the runtime's
// already-loaded agent definitions; a workflow never carries a role definition.
type Node struct {
	ID           string                 `json:"id" yaml:"id"`
	Agent        string                 `json:"agent" yaml:"agent"`
	ModelPool    string                 `json:"model_pool,omitempty" yaml:"model_pool,omitempty"`
	ForEach      *InputSource           `json:"for_each,omitempty" yaml:"for_each,omitempty"`
	When         *InputSource           `json:"when,omitempty" yaml:"when,omitempty"`
	DependsOn    []string               `json:"depends_on,omitempty" yaml:"depends_on,omitempty"`
	Prompt       string                 `json:"prompt" yaml:"prompt"`
	Input        map[string]InputSource `json:"input,omitempty" yaml:"input,omitempty"`
	ResultSchema json.RawMessage        `json:"result_schema,omitzero" yaml:"result_schema,omitempty"`
}

// InputSource maps one downstream input value from a workflow input or from an
// upstream node's structured result. From is either "inputs" or a node ID;
// Path is a JSON Pointer with no expressions or template evaluation.
type InputSource struct {
	From string `json:"from" yaml:"from"`
	Path string `json:"path" yaml:"path"`
}

func (l Limits) effectiveMaxNodes() int {
	if l.MaxNodes <= 0 {
		return DefaultMaxNodes
	}
	return l.MaxNodes
}

func (l Limits) effectiveMaxParallel() int {
	if l.MaxParallel <= 0 {
		return DefaultMaxParallel
	}
	return l.MaxParallel
}
