package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/tools"
)

// compileSchema is the one place the scheduler and validator share for the
// supported result-contract subset; both compile against the same rules.
func compileSchema(raw json.RawMessage) (map[string]any, json.RawMessage, error) {
	return tools.CompileResultSchema(raw)
}

// ValidateOptions carries runtime facts the pure definition cannot know:
// which agents can be delegated and the global concurrency ceiling.
type ValidateOptions struct {
	// AvailableAgents lists SubAgent types that exist and may be delegated in
	// the current ruleset. When nil, agent-name checking is skipped (used by
	// parser-only tests and by saved workflow validation before a session is
	// ready).
	AvailableAgents []tools.AgentInfo
	// GlobalMaxParallel is the process-wide runtime ceiling. A workflow may
	// request less but never more.
	GlobalMaxParallel int
}

// Validate turns a parsed definition into a safe, frozen plan. It rejects
// structural errors, cycles, dangling mappings, invalid schemas and requests
// that exceed either the workflow envelope or global capacity. It starts no
// agents and touches no workflow state.
func Validate(def *Definition, opts ValidateOptions) error {
	if def == nil {
		return fmt.Errorf("workflow definition is nil")
	}
	if def.Version != DefinitionVersion {
		return fmt.Errorf("workflow version %d is not supported; use %d", def.Version, DefinitionVersion)
	}
	if name := strings.TrimSpace(def.Name); name == "" {
		return fmt.Errorf("workflow name is required")
	} else if len(name) > 128 {
		return fmt.Errorf("workflow name exceeds 128 bytes")
	}
	if len(def.Nodes) == 0 {
		return fmt.Errorf("workflow must declare at least one node")
	}

	var allowedAgents []string
	if opts.AvailableAgents != nil {
		allowedAgents = make([]string, 0, len(opts.AvailableAgents))
		for _, agent := range opts.AvailableAgents {
			allowedAgents = append(allowedAgents, strings.TrimSpace(agent.Name))
		}
	}

	ids := make(map[string]int, len(def.Nodes))
	byID := make(map[string]*Node, len(def.Nodes))
	for i := range def.Nodes {
		node := &def.Nodes[i]
		id := strings.TrimSpace(node.ID)
		if id == "" {
			return fmt.Errorf("node %d: id is required", i)
		}
		if len(id) > MaxNodeIDLength {
			return fmt.Errorf("node %q: id exceeds %d bytes", id, MaxNodeIDLength)
		}
		if !validNodeID(id) {
			return fmt.Errorf("node %q: id may only contain letters, digits, '_' and '-'", id)
		}
		if _, exists := ids[id]; exists {
			return fmt.Errorf("node %q: duplicate id", id)
		}
		ids[id] = i
		byID[id] = node

		node.ID = id
		node.Agent = strings.TrimSpace(node.Agent)
		if node.Agent == "" {
			return fmt.Errorf("node %q: agent is required", id)
		}
		if strings.ContainsAny(node.Agent, ":/\\ \t\r\n") {
			return fmt.Errorf("node %q: agent %q is not a plain agent name", id, node.Agent)
		}
		if allowedAgents != nil && !slices.Contains(allowedAgents, node.Agent) {
			return fmt.Errorf("node %q: agent %q is not an available SubAgent type", id, node.Agent)
		}
		node.Prompt = strings.TrimSpace(node.Prompt)
		if node.Prompt == "" {
			return fmt.Errorf("node %q: prompt is required", id)
		}
		if len(node.Prompt) > MaxPromptBytes {
			return fmt.Errorf("node %q: prompt exceeds %d bytes", id, MaxPromptBytes)
		}
	}

	if err := validateDependencies(def.Nodes, ids); err != nil {
		return err
	}
	if err := validateLimits(def.Limits, len(def.Nodes), opts.GlobalMaxParallel); err != nil {
		return err
	}
	if err := validateInputSchemas(def.Inputs); err != nil {
		return err
	}
	return validateMappings(def, byID)
}

func validNodeID(id string) bool {
	for _, r := range id {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// validateDependencies rejects self-dependencies, unknown dependencies and
// cycles with Kahn's algorithm. Duplicate names in depends_on are folded into
// one edge rather than treated as two; they cannot change schedulability.
func validateDependencies(nodes []Node, ids map[string]int) error {
	indegree := make([]int, len(nodes))
	out := make(map[int][]int, len(nodes))
	for nodeIndex, node := range nodes {
		seen := map[string]struct{}{}
		for i, dep := range node.DependsOn {
			dep = strings.TrimSpace(dep)
			node.DependsOn[i] = dep
			if dep == node.ID {
				return fmt.Errorf("node %q: cannot depend on itself", node.ID)
			}
			j, ok := ids[dep]
			if !ok {
				return fmt.Errorf("node %q: depends on unknown node %q", node.ID, dep)
			}
			if _, dup := seen[dep]; dup {
				continue
			}
			seen[dep] = struct{}{}
			out[j] = append(out[j], nodeIndex)
			indegree[nodeIndex]++
		}
	}
	queue := make([]int, 0, len(nodes))
	for i, degree := range indegree {
		if degree == 0 {
			queue = append(queue, i)
		}
	}
	visited := 0
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range out[current] {
			indegree[next]--
			if indegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(nodes) {
		return fmt.Errorf("workflow contains a dependency cycle")
	}
	return nil
}

func validateLimits(limits Limits, nodeCount, globalMaxParallel int) error {
	maxNodes := limits.effectiveMaxNodes()
	if maxNodes > MaxNodesCap {
		return fmt.Errorf("limits.max_nodes %d exceeds hard cap %d", maxNodes, MaxNodesCap)
	}
	if nodeCount > maxNodes {
		return fmt.Errorf("workflow has %d nodes, over limits.max_nodes %d", nodeCount, maxNodes)
	}
	maxParallel := limits.effectiveMaxParallel()
	if maxParallel > MaxParallelCap {
		return fmt.Errorf("limits.max_parallel %d exceeds hard cap %d", maxParallel, MaxParallelCap)
	}
	return limits.CheckRuntimeCapacity(globalMaxParallel)
}

func (l Limits) CheckRuntimeCapacity(globalMaxParallel int) error {
	if maxParallel := l.effectiveMaxParallel(); globalMaxParallel > 0 && maxParallel > globalMaxParallel {
		return fmt.Errorf("limits.max_parallel %d exceeds global runtime capacity %d", maxParallel, globalMaxParallel)
	}
	return nil
}

func validateInputSchemas(inputs map[string]json.RawMessage) error {
	for name, raw := range inputs {
		if name == "" {
			return fmt.Errorf("workflow input name is empty")
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return fmt.Errorf("workflow input %q has no schema", name)
		}
		var fragment map[string]any
		if err := json.Unmarshal(raw, &fragment); err != nil || fragment == nil {
			return fmt.Errorf("workflow input %q schema must be a JSON object", name)
		}
		wrapper, err := jsonx.Marshal(map[string]any{
			"type":       "object",
			"properties": map[string]any{name: fragment},
			"required":   []string{name},
		})
		if err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
		if _, _, err := compileSchema(wrapper); err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
	}
	return nil
}

const inputsSource = "inputs"
const itemSource = "$item"

func validateMappings(def *Definition, byID map[string]*Node) error {
	if len(def.Inputs) > MaxInputMappings {
		return fmt.Errorf("workflow declares more than %d inputs", MaxInputMappings)
	}
	inputSchemas := make(map[string]map[string]any, len(def.Inputs))
	for name, raw := range def.Inputs {
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			return fmt.Errorf("workflow input %q: %w", name, err)
		}
		inputSchemas[name] = schema
	}
	schemas := make(map[string]map[string]any, len(def.Nodes))
	for _, node := range def.Nodes {
		schema, _, err := compileSchema(node.ResultSchema)
		if err != nil {
			return fmt.Errorf("node %q: %w", node.ID, err)
		}
		if node.ForEach != nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{"items": map[string]any{"type": "array", "items": schema}}}
		}
		schemas[node.ID] = schema
	}

	for _, node := range def.Nodes {
		if len(node.Input) > MaxInputMappings {
			return fmt.Errorf("node %q declares more than %d input mappings", node.ID, MaxInputMappings)
		}
		var itemSchema map[string]any
		resolve := func(src InputSource) (map[string]any, error) {
			segments, err := parsePointer(src.Path)
			if err != nil {
				return nil, err
			}
			if src.From == itemSource {
				if itemSchema == nil {
					return nil, fmt.Errorf("$item requires for_each with a declared item schema")
				}
				return schemaAt(itemSchema, segments, src.Path)
			}
			if src.From == inputsSource {
				if len(segments) == 0 {
					return nil, fmt.Errorf("workflow input path must name an input")
				}
				schema, ok := inputSchemas[segments[0]]
				if !ok {
					return nil, fmt.Errorf("unknown workflow input %q", segments[0])
				}
				return schemaAt(schema, segments[1:], src.Path)
			}
			upstream, ok := byID[src.From]
			if !ok {
				return nil, fmt.Errorf("unknown source node %q", src.From)
			}
			if !slices.Contains(node.DependsOn, upstream.ID) {
				return nil, fmt.Errorf("source %q must also be in depends_on", src.From)
			}
			if len(schemas[src.From]) == 0 {
				return nil, fmt.Errorf("source node %q has no result_schema", src.From)
			}
			return schemaAt(schemas[src.From], segments, src.Path)
		}
		if node.ForEach != nil {
			s, err := resolve(*node.ForEach)
			if err != nil {
				return fmt.Errorf("node %q for_each: %w", node.ID, err)
			}
			if s["type"] != "array" {
				return fmt.Errorf("node %q for_each must select an array", node.ID)
			}
			itemSchema, _ = s["items"].(map[string]any)
			if _, ok := node.Input["item"]; ok {
				return fmt.Errorf("node %q: input item is reserved for for_each", node.ID)
			}
		}
		if node.When != nil {
			s, err := resolve(*node.When)
			if err != nil {
				return fmt.Errorf("node %q when: %w", node.ID, err)
			}
			if s["type"] != "boolean" {
				return fmt.Errorf("node %q when must select a boolean", node.ID)
			}
		}
		for key, src := range node.Input {
			if key == "" {
				return fmt.Errorf("node %q: input mapping key is empty", node.ID)
			}
			if _, err := resolve(src); err != nil {
				return fmt.Errorf("node %q input %q: %w", node.ID, key, err)
			}
		}
	}
	return nil
}
