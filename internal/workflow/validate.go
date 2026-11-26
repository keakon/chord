package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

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

	allowedAgents := make([]string, 0, len(opts.AvailableAgents))
	for _, agent := range opts.AvailableAgents {
		allowedAgents = append(allowedAgents, strings.TrimSpace(agent.Name))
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
	if err := validateResultSchemas(def.Nodes, byID); err != nil {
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
	for i, node := range nodes {
		seen := map[string]struct{}{}
		for _, dep := range node.DependsOn {
			dep = strings.TrimSpace(dep)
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
			out[j] = append(out[j], i)
			indegree[i]++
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
	if globalMaxParallel > 0 && maxParallel > globalMaxParallel {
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
		wrapper, err := json.Marshal(map[string]any{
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

func validateResultSchemas(nodes []Node, byID map[string]*Node) error {
	compiled := make(map[string]map[string]any, len(nodes))
	for _, node := range nodes {
		schema, _, err := compileSchema(node.ResultSchema)
		if err != nil {
			return fmt.Errorf("node %q: %w", node.ID, err)
		}
		compiled[node.ID] = schema
	}
	// Mappings from an upstream node require that node to declare a schema;
	// check here as well so a saved workflow fails before any worker starts.
	for _, node := range nodes {
		for key, src := range node.Input {
			if src.From == inputsSource {
				continue
			}
			if _, ok := compiled[src.From]; !ok {
				return fmt.Errorf("node %q input %q: unknown source node %q", node.ID, key, src.From)
			}
			if len(compiled[src.From]) == 0 {
				return fmt.Errorf("node %q input %q: source node %q has no result_schema", node.ID, key, src.From)
			}
		}
	}
	return nil
}

const inputsSource = "inputs"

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
		var schema map[string]any
		if len(node.ResultSchema) > 0 {
			if err := json.Unmarshal(node.ResultSchema, &schema); err != nil {
				return fmt.Errorf("node %q: %w", node.ID, err)
			}
		}
		schemas[node.ID] = schema
	}

	total := 0
	for _, node := range def.Nodes {
		if len(node.Input) > MaxInputMappings {
			return fmt.Errorf("node %q declares more than %d input mappings", node.ID, MaxInputMappings)
		}
		for key, src := range node.Input {
			total++
			if key == "" {
				return fmt.Errorf("node %q: input mapping key is empty", node.ID)
			}
			if src.From == "" {
				return fmt.Errorf("node %q input %q: from is required", node.ID, key)
			}
			if _, err := parsePointer(src.Path); err != nil {
				return fmt.Errorf("node %q input %q: %w", node.ID, key, err)
			}
			if src.From == inputsSource {
				if src.Path == "" {
					return fmt.Errorf("node %q input %q: workflow input path is required", node.ID, key)
				}
				segments, _ := parsePointer(src.Path)
				if len(segments) != 1 {
					return fmt.Errorf("node %q input %q: workflow input path must contain exactly one segment", node.ID, key)
				}
				schema, ok := inputSchemas[segments[0]]
				if !ok {
					return fmt.Errorf("node %q input %q: unknown workflow input %q", node.ID, key, segments[0])
				}
				if len(schema) == 0 {
					return fmt.Errorf("node %q input %q: workflow input %q has no schema", node.ID, key, segments[0])
				}
				continue
			}
			upstream, ok := byID[src.From]
			if !ok {
				return fmt.Errorf("node %q input %q: unknown source node %q", node.ID, key, src.From)
			}
			if !slices.Contains(node.DependsOn, upstream.ID) {
				return fmt.Errorf("node %q input %q: source %q must also be in depends_on", node.ID, key, src.From)
			}
			if len(schemas[src.From]) == 0 {
				return fmt.Errorf("node %q input %q: source node %q has no result_schema", node.ID, key, src.From)
			}
			if src.Path != "" {
				if err := pointerInSchema(schemas[src.From], src.Path); err != nil {
					return fmt.Errorf("node %q input %q: %w", node.ID, key, err)
				}
			}
		}
	}
	if total > MaxInputMappings*len(def.Nodes) {
		return fmt.Errorf("workflow declares too many input mappings")
	}
	return nil
}
