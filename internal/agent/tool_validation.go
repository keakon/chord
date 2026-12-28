package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

type toolArgsAbnormality struct {
	Malformed      bool
	EmptyRequired  bool
	RequiredFields []string
}

func classifyToolArgsAbnormality(registry *tools.Registry, toolName string, args json.RawMessage) toolArgsAbnormality {
	// Registered names are authoritative, including long MCP names. The bounded
	// syntax guard only classifies names the runtime did not advertise.
	known := false
	if registry != nil {
		_, known = registry.Get(toolName)
	}
	if !known && !toolname.IsValid(toolName) {
		return toolArgsAbnormality{Malformed: true}
	}
	if llm.IsMalformedArgs(args) {
		return toolArgsAbnormality{Malformed: true}
	}
	if !llm.IsEmptyArgs(args) || registry == nil {
		return toolArgsAbnormality{}
	}
	tool, ok := registry.Get(toolName)
	if !ok {
		return toolArgsAbnormality{}
	}
	required := llm.RequiredFields(tool.Parameters())
	if len(required) == 0 {
		return toolArgsAbnormality{}
	}
	return toolArgsAbnormality{EmptyRequired: true, RequiredFields: required}
}

func isAbnormalToolArgs(registry *tools.Registry, toolName string, args json.RawMessage) bool {
	abnormality := classifyToolArgsAbnormality(registry, toolName, args)
	return abnormality.Malformed || abnormality.EmptyRequired
}

// validateEditedToolArgs checks user-edited arguments against the tool schema.
// Unknown fields follow the execution-time contract: they are tolerated here
// and stripped by validateToolCallArgs, which runs after this edit is applied,
// so only invalid JSON, missing required fields, and wrongly typed values
// reject an edit.
func validateEditedToolArgs(registry *tools.Registry, toolName string, args json.RawMessage) error {
	if registry == nil {
		return nil
	}
	tool, ok := registry.Get(toolName)
	if !ok {
		return nil
	}
	return tools.ValidateToolArgs(tool, llm.UnwrapToolArgs(args))
}

func applyConfirmedArgsEdits(registry *tools.Registry, ruleset permission.Ruleset, toolName string, original json.RawMessage, modifiedArgs string, scope permission.PathScope, pctx toolPermissionContext) (json.RawMessage, error) {
	if strings.TrimSpace(modifiedArgs) == "" {
		return original, nil
	}

	edited := json.RawMessage(modifiedArgs)
	if err := validateEditedToolArgs(registry, toolName, edited); err != nil {
		return nil, fmt.Errorf("edited arguments for tool %q are invalid: %w", toolName, err)
	}

	decision := evaluateToolPermissionInDirWithContext(ruleset, toolName, edited, scope, pctx)
	if decision.Action == permission.ActionDeny {
		return nil, wrapEditedArgsPermissionDenied(toolName)
	}
	if tools.NormalizeName(toolName) == tools.NameWorkflow && decision.Action == permission.ActionAsk {
		before, _ := workflow.ToolAction(llm.UnwrapToolArgs(original))
		after, _ := workflow.ToolAction(llm.UnwrapToolArgs(edited))
		if before != workflow.ActionCancel && after == workflow.ActionCancel && cancelPermissionRule(ruleset).Action == permission.ActionAsk {
			return nil, fmt.Errorf("edited arguments for tool %q introduce a workflow cancellation that requires separate confirmation: %w", toolName, errToolRequiresConfirmation)
		}
	}
	return edited, nil
}

func buildToolArgsAudit(original json.RawMessage, effective json.RawMessage, editSummary string) *message.ToolArgsAudit {
	originalJSON := strings.TrimSpace(string(original))
	effectiveJSON := strings.TrimSpace(string(effective))
	if originalJSON == "" && effectiveJSON == "" && strings.TrimSpace(editSummary) == "" {
		return nil
	}
	userModified := effectiveJSON != "" && effectiveJSON != originalJSON
	if effectiveJSON == "" {
		effectiveJSON = originalJSON
	}
	return &message.ToolArgsAudit{
		OriginalArgsJSON:  originalJSON,
		EffectiveArgsJSON: effectiveJSON,
		UserModified:      userModified,
		EditSummary:       strings.TrimSpace(editSummary),
	}
}

func syncAuditEffectiveArgs(audit *message.ToolArgsAudit, original json.RawMessage, effective json.RawMessage) *message.ToolArgsAudit {
	if audit == nil {
		return buildToolArgsAudit(original, effective, "")
	}
	cloned := audit.Clone()
	cloned.EffectiveArgsJSON = strings.TrimSpace(string(effective))
	if cloned.EffectiveArgsJSON == "" {
		cloned.EffectiveArgsJSON = cloned.OriginalArgsJSON
	}
	cloned.UserModified = strings.TrimSpace(cloned.EffectiveArgsJSON) != strings.TrimSpace(cloned.OriginalArgsJSON)
	return cloned
}

// mergeConfirmedToolArgsAudit folds a confirmation edit into the audit already
// recorded for the call. The first model declaration and any earlier edit
// summary survive a later confirmation; only the effective arguments advance.
func mergeConfirmedToolArgsAudit(audit *message.ToolArgsAudit, original json.RawMessage, effective json.RawMessage, editSummary string) *message.ToolArgsAudit {
	summary := strings.TrimSpace(editSummary)
	if audit == nil {
		return buildToolArgsAudit(original, effective, summary)
	}
	merged := audit.Clone()
	if strings.TrimSpace(merged.OriginalArgsJSON) == "" {
		merged.OriginalArgsJSON = strings.TrimSpace(string(original))
	}
	if summary != "" {
		existing := strings.TrimSpace(merged.EditSummary)
		switch {
		case existing == "":
			merged.EditSummary = summary
		case existing != summary:
			merged.EditSummary = existing + "; " + summary
		}
	}
	merged.EffectiveArgsJSON = strings.TrimSpace(string(effective))
	if merged.EffectiveArgsJSON == "" {
		merged.EffectiveArgsJSON = merged.OriginalArgsJSON
	}
	merged.UserModified = strings.TrimSpace(merged.EffectiveArgsJSON) != strings.TrimSpace(merged.OriginalArgsJSON)
	return merged
}
