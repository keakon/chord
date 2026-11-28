package workflow

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/keakon/chord/internal/jsonx"
)

func templateFor(run *RunRecord, n *NodeRun) *Node {
	id := n.ID
	if n.TemplateID != "" {
		id = n.TemplateID
	}
	for i := range run.Definition.Nodes {
		if run.Definition.Nodes[i].ID == id {
			return &run.Definition.Nodes[i]
		}
	}
	return nil
}

func sourceValue(run *RunRecord, n *NodeRun, src InputSource) (any, error) {
	var data json.RawMessage
	switch src.From {
	case itemSource:
		data = n.Item
	case inputsSource:
		parts, err := parsePointer(src.Path)
		if err != nil || len(parts) == 0 {
			return nil, fmt.Errorf("invalid workflow input pointer %q", src.Path)
		}
		root, err := decodeJSONValue(run.Inputs[parts[0]], "input "+parts[0])
		if err != nil {
			return nil, err
		}
		return resolveSegments(root, parts[1:], src.Path)
	default:
		parent := run.Nodes[src.From]
		if parent == nil || parent.Status != NodeStatusSucceeded {
			return nil, fmt.Errorf("source node %q has no successful result", src.From)
		}
		data = parent.Result
	}
	root, err := decodeJSONValue(data, src.From)
	if err != nil {
		return nil, err
	}
	return resolvePointer(root, src.Path)
}

func elementID(template string, index int) string { return fmt.Sprintf("%s[%d]", template, index) }

func (e *Engine) expand(run *RunRecord, def Node, group *NodeRun) error {
	value, err := sourceValue(run, group, *def.ForEach)
	if err != nil {
		return e.failNode(run, group, fmt.Errorf("for_each: %w", err))
	}
	items, ok := value.([]any)
	if !ok {
		return e.failNode(run, group, fmt.Errorf("for_each must select an array"))
	}
	// A template reserves one slot even before its item count is known.
	used := len(run.Definition.Nodes)
	for _, n := range run.Nodes {
		used += max(0, n.Count-1)
	}
	if used+max(0, len(items)-1) > run.Definition.Limits.effectiveMaxNodes() {
		return e.failNode(run, group, fmt.Errorf("for_each with %d items exceeds limits.max_nodes", len(items)))
	}
	for i, item := range items {
		data, err := jsonx.Marshal(item)
		if err != nil {
			return err
		}
		id := elementID(group.ID, i)
		run.Nodes[id] = &NodeRun{ID: id, TemplateID: group.ID, Item: data, Agent: group.Agent, ModelPool: group.ModelPool, Status: NodeStatusPending}
	}
	group.Count, group.Status, group.UpdatedAt = len(items), NodeStatusExpanded, time.Now()
	return nil
}

func groupReady(run *RunRecord, group *NodeRun) bool {
	for i := 0; i < group.Count; i++ {
		if !nodeTerminal(run.Nodes[elementID(group.ID, i)].Status) {
			return false
		}
	}
	return true
}

func collect(run *RunRecord, group *NodeRun) {
	items := make([]json.RawMessage, 0, group.Count)
	var failure string
	for i := 0; i < group.Count; i++ {
		n := run.Nodes[elementID(group.ID, i)]
		switch n.Status {
		case NodeStatusSucceeded:
			items = append(items, n.Result)
		case NodeStatusSkipped:
		default:
			if failure == "" {
				failure = fmt.Sprintf("%s: %s", n.ID, n.Error)
			}
		}
	}
	group.Status, group.UpdatedAt = NodeStatusSucceeded, time.Now()
	var err error
	if failure == "" {
		group.Result, err = jsonx.Marshal(map[string]any{"items": items})
		if err != nil {
			failure = err.Error()
		}
	}
	if failure != "" {
		group.Status, group.Error = NodeStatusFailed, failure
	}
}
