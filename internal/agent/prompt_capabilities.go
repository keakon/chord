package agent

import (
	"slices"
	"strings"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tools"
)

func toolPromptName(name string) string { return "`" + name + "`" }

type capabilityPromptAudience int

const (
	capabilityPromptAudienceMain capabilityPromptAudience = iota
	capabilityPromptAudienceSub
)

func buildDynamicCapabilityPromptBlock(visible map[string]struct{}, ruleset permission.Ruleset, audience capabilityPromptAudience) string {
	blocks := make([]string, 0, 5)
	if block := toolSelectionPromptBlock(visible); block != "" {
		blocks = append(blocks, block)
	}
	if hasVisibleTool(visible, tools.NameGenerateImage) {
		blocks = append(blocks, "## Image Generation\n"+tools.ImageGenerationUsageGuidance)
	}
	if block := shellExecutionBoundaryPromptBlock(visible, audience); block != "" {
		blocks = append(blocks, block)
	}
	if block := fileInspectionConstraintsPromptBlock(visible, ruleset, audience); block != "" {
		blocks = append(blocks, block)
	}
	if block := fileModificationConstraintsPromptBlock(visible, ruleset, audience); block != "" {
		blocks = append(blocks, block)
	}
	if block := authorizationAndDecisionsPromptBlock(visible, audience); block != "" {
		blocks = append(blocks, block)
	}
	return strings.Join(blocks, "\n\n")
}

// shellExecutionBoundaryPromptBlock renders the command-execution boundary a
// delegated task actually has. A role ruleset that denies Shell never gets the
// tool registered, so the worker's visible surface has no command tool at all;
// without the block, the shared Guidelines' cost-ordered verification advice
// (compile/typecheck first, then focused checks) would push the
// worker toward builds and tests it can never run, after which it could only
// fabricate results or get stuck. The block tells the worker that command
// execution and execution-based verification belong to the owner agent, and to
// report verification honestly as not run. Command-tool visibility follows the
// role's permission rules alone, so a role that denies every file-modifying
// tool still keeps Shell unless the role denies it too.
func shellExecutionBoundaryPromptBlock(visible map[string]struct{}, audience capabilityPromptAudience) string {
	if audience != capabilityPromptAudienceSub {
		return ""
	}
	if hasVisibleTool(visible, tools.NameShell) {
		return ""
	}
	return "## Command Execution Boundary\n" +
		"- The " + toolPromptName(tools.NameShell) + " tool is not available in this task: you cannot run commands, builds, or tests.\n" +
		"- Treat missing command execution as a real boundary. Do not claim a command ran that you could not execute.\n" +
		"- Execution-based verification is the owner agent's responsibility. Report verification honestly as not run (for example in `remaining_limitations`) instead of fabricating results."
}

func toolSelectionPromptBlock(visible map[string]struct{}) string {
	if len(visible) == 0 {
		return ""
	}

	discoveryTools := visiblePathDiscoveryTools(visible)
	lines := make([]string, 0, 12)
	lines = append(lines, "- Prefer the smallest safe number of tool calls. If one tool call can complete the task clearly and safely, do not split it into multiple steps.")
	if len(discoveryTools) > 0 || hasVisibleTool(visible, tools.NameRead) {
		lines = append(lines, "- Before issuing a lookup, identify the independent read-only calls needed for the current step whose arguments are already known. Issue those calls together in the same response so they can execute in parallel: for example, read several known files or ranges, or search for independent symbols, without waiting for one result at a time. If a search must first reveal a path or line range, wait for that result before constructing the dependent read. Preserve ordering around state-changing calls and keep expensive commands deliberate. Do not add unrelated lookups or enlarge read ranges merely to fill a batch.")
	}
	if toolSurfaceSupportsConcurrentScheduling(visible) {
		lines = append(lines, "- Independent calls can share one response even when they change state (for example, edits to different files or calls to one MCP server): Chord runs non-conflicting calls from the same response concurrently. Put a call in a later response when it needs an earlier call's result or must observe another call's effect; known conflicting file or resource accesses are still serialized.")
		lines = append(lines, "- If a call in a concurrent batch fails, use its result to decide the next step: retry only when the failure and the action are safe to repeat, otherwise inspect the affected state before repeating a side effect. A failed sibling does not invalidate successful results from the same response.")
	}
	if hasVisibleTool(visible, tools.NameRead) {
		lines = append(lines, "- Use "+toolPromptName(tools.NameRead)+" for file contents when the target path is already known or has been verified.")
		lines = append(lines, "- When the user provides complete file contents in a "+"`<file path=...>`"+" reference, treat that content as the working context; do not re-read the same file merely to obtain duplicate contents. Re-read only when the supplied content is incomplete, the file may have changed on disk, or the edit workflow requires fresh file state, and then read only the needed range.")
	}
	// Check for either edit tool (patch or edit/replace)
	editToolName := visibleEditToolName(visible)
	patchOnlySurface := editToolName == tools.NameApplyPatch &&
		!hasVisibleTool(visible, tools.NameWrite) && !hasVisibleTool(visible, tools.NameDelete)
	if editToolName != "" {
		if patchOnlySurface {
			lines = append(lines, "- Use "+toolPromptName(editToolName)+" for all file modifications with verified paths: `*** Add File:` creates a new file, `*** Update File:` hunks change an existing file, `*** Delete File:` removes one, and `*** Update File:` with `*** Move to:` renames one.")
		} else {
			lines = append(lines, "- Use "+toolPromptName(editToolName)+" to modify the contents of one existing file with a verified path.")
		}
		// How to size a hunk or a replacement is each edit tool's own
		// contract (its description); only the cross-tool read-before-edit
		// rule and the patch-only file-lifecycle rules live here.
		switch editToolName {
		case tools.NameApplyPatch:
			lines = append(lines, "- If patching a file modified earlier in the turn and the target area is not freshly visible, re-read the small target range before patching.")
			if patchOnlySurface {
				lines = append(lines, "- To fully rewrite an existing file, use `*** Update File:` hunks that replace its content; do not `*** Delete File:` a path just to re-add it, and never combine delete and add operations for the same path in one patch.")
				lines = append(lines, "- Only `*** Delete File:` paths you have verified exist; do not guess paths for deletions.")
			}
		case tools.NameEdit:
			lines = append(lines, "- If editing a file modified earlier in the turn and the target area is not freshly visible, re-read the small target range before editing.")
		}
	}
	if hasVisibleTool(visible, tools.NameWrite) {
		lines = append(lines, "- Use "+toolPromptName(tools.NameWrite)+" for whole-file writes: a new file, or all of an existing file's contents.")
	}
	if editToolName != "" && hasVisibleTool(visible, tools.NameWrite) {
		lines = append(lines, "- Do not use "+toolPromptName(tools.NameWrite)+" for local edits to existing files; use "+toolPromptName(editToolName)+" instead.")
	}
	if hasVisibleTool(visible, tools.NameDelete) {
		lines = append(lines, "- Use "+toolPromptName(tools.NameDelete)+" to remove files whose paths you have verified exist.")
	}
	if hasVisibleTool(visible, tools.NameWrite) && hasVisibleTool(visible, tools.NameDelete) {
		lines = append(lines, "- Choose file tools by final state: use "+toolPromptName(tools.NameWrite)+" directly when a path should still exist afterward with new full contents, and use "+toolPromptName(tools.NameDelete)+" only when the path should no longer exist; never "+toolPromptName(tools.NameDelete)+" a path just to recreate it with "+toolPromptName(tools.NameWrite)+".")
	}

	if len(discoveryTools) > 0 {
		lines = append(lines, "- Use "+strings.Join(discoveryTools, " / ")+" for discovery and navigation.")
		// A shell search that matches nothing exits 1, which reads as a failed
		// command and invites retries, while an empty result from grep is a
		// normal answer; ordinary content search belongs to the built-in tool.
		if hasVisibleTool(visible, tools.NameGrep) && hasVisibleTool(visible, tools.NameShell) {
			lines = append(lines, "- For ordinary file-content searches prefer "+toolPromptName(tools.NameGrep)+" over running `rg` or `grep` through "+toolPromptName(tools.NameShell)+": an empty result from "+toolPromptName(tools.NameGrep)+" is normal, while a shell search with no matches can exit 1 and look like a failure. Use "+toolPromptName(tools.NameShell)+" for content search only when you need options "+toolPromptName(tools.NameGrep)+" does not offer or a shell pipeline.")
		}
		if hasVisibleTool(visible, tools.NameGrep) && hasVisibleTool(visible, tools.NameRead) {
			lines = append(lines, "- When "+toolPromptName(tools.NameGrep)+" returns path:line:snippet hits, use those line numbers to read narrow ranges around relevant matches instead of scanning broad file chunks; when several matches land in the same file or the file is central to the change, one fuller read of that file beats repeated narrow reads.")
			lines = append(lines, "- For single-line content too large for "+toolPromptName(tools.NameRead)+", use "+toolPromptName(tools.NameGrep)+" for targeted text matches instead of repeating line-based reads.")
		}
		if pathTools := visibleExistingPathTools(visible); len(pathTools) > 0 {
			lines = append(lines, "- If you are unsure of the exact target path for "+strings.Join(pathTools, " / ")+
				", use "+strings.Join(discoveryTools, " / ")+" to find or verify it before calling the path tool; do not guess plausible-looking paths.")
		}
	}
	// Skill routing guidance lives in the Available Skills block and the skill
	// tool description; no extra line is emitted here.
	if len(lines) == 0 {
		return ""
	}
	return "## Tool Selection\n" + strings.Join(lines, "\n")
}

// toolSurfaceSupportsConcurrentScheduling reports whether the visible surface
// contains tools whose same-response calls can be scheduled concurrently:
// resource-scoped file mutations and MCP calls. Read-only lookups already have
// their own discovery bullet.
func toolSurfaceSupportsConcurrentScheduling(visible map[string]struct{}) bool {
	for _, name := range []string{tools.NameEdit, tools.NameApplyPatch, tools.NameWrite, tools.NameDelete} {
		if hasVisibleTool(visible, name) {
			return true
		}
	}
	for name := range visible {
		if strings.HasPrefix(name, toolname.MCPToolPrefix) {
			return true
		}
	}
	return false
}

func visiblePathDiscoveryTools(visible map[string]struct{}) []string {
	discoveryTools := make([]string, 0, 2)
	if hasVisibleTool(visible, tools.NameGlob) {
		discoveryTools = append(discoveryTools, toolPromptName(tools.NameGlob))
	}
	if hasVisibleTool(visible, tools.NameGrep) {
		discoveryTools = append(discoveryTools, toolPromptName(tools.NameGrep))
	}
	return discoveryTools
}

func visibleExistingPathTools(visible map[string]struct{}) []string {
	pathTools := make([]string, 0, 3)
	if hasVisibleTool(visible, tools.NameRead) {
		pathTools = append(pathTools, toolPromptName(tools.NameRead))
	}
	// Include whichever edit tool is visible
	if editTool := visibleEditToolName(visible); editTool != "" {
		pathTools = append(pathTools, toolPromptName(editTool))
	}
	if hasVisibleTool(visible, tools.NameDelete) {
		pathTools = append(pathTools, toolPromptName(tools.NameDelete))
	}
	return pathTools
}

func fileInspectionConstraintsPromptBlock(visible map[string]struct{}, ruleset permission.Ruleset, audience capabilityPromptAudience) string {
	if len(visible) == 0 {
		return ""
	}

	hasRead := hasVisibleTool(visible, tools.NameRead)
	hasGrep := hasVisibleTool(visible, tools.NameGrep)
	hasGlob := hasVisibleTool(visible, tools.NameGlob)
	if hasRead && hasGrep && hasGlob && !hasScopedInspectionPermissions(ruleset) {
		return ""
	}

	var lines []string
	if !hasRead && !hasGrep && !hasGlob {
		lines = []string{
			"- This role has no direct file inspection or code-navigation tools available in the prompt.",
			"- Do not use " + toolPromptName(tools.NameShell) + ", shell commands, or inline scripts to simulate hidden or denied file reading, search, or code navigation capabilities.",
			inspectionLimitationEscalation(visible, audience, false),
		}
	} else {
		lines = []string{
			"- File inspection and code-navigation capabilities may be limited in this role. Only use the visible read/search/navigation tools and stay within the allowed permission scope.",
			"- If a needed inspection or navigation action is unavailable, treat that as a real boundary instead of retrying with equivalent shell commands.",
			"- Do not use " + toolPromptName(tools.NameShell) + ", shell commands, or inline scripts to simulate hidden or denied file reading, search, or code navigation capabilities.",
			inspectionLimitationEscalation(visible, audience, true),
		}
	}
	return "## File Inspection Constraints\n" + strings.Join(lines, "\n")
}

func fileModificationConstraintsPromptBlock(visible map[string]struct{}, ruleset permission.Ruleset, audience capabilityPromptAudience) string {
	if len(visible) == 0 {
		return ""
	}

	hasPatch := hasVisibleTool(visible, tools.NameApplyPatch)
	hasEdit := hasVisibleTool(visible, tools.NameEdit) || hasPatch
	// apply_patch subsumes whole-file creation (`*** Add File:`) and deletion
	// (`*** Delete File:`), so a patch-native surface with write/delete hidden
	// is not a limited role and must not trigger the constraints framing.
	hasWrite := hasVisibleTool(visible, tools.NameWrite) || hasPatch
	hasDelete := hasVisibleTool(visible, tools.NameDelete) || hasPatch
	if hasEdit && hasWrite && hasDelete && !hasScopedFilePermissions(visible, ruleset) {
		return ""
	}

	var lines []string
	if !hasEdit && !hasWrite && !hasDelete {
		lines = []string{
			"- This role is currently read-only for files: do not edit, write, or delete files.",
			"- Do not use " + toolPromptName(tools.NameShell) + ", shell redirection, or inline scripts to simulate file edits, writes, or deletes.",
			modificationLimitationEscalation(visible, audience, false),
		}
	} else {
		lines = []string{
			"- Available file operations are limited in this role. Only use the visible file tools and stay within the allowed permission scope.",
			"- If a needed file action or target path is unavailable, treat that as a real boundary instead of retrying with equivalent tools.",
			"- Do not use " + toolPromptName(tools.NameShell) + ", shell redirection, or inline scripts to simulate hidden or denied file edits, writes, or deletes.",
			modificationLimitationEscalation(visible, audience, true),
		}
	}
	return "## File Modification Constraints\n" + strings.Join(lines, "\n")
}

// executionAuthorizationLine tells the model that tool approval is the
// runtime's job. The main agent carries it in its user-confirmation section
// (userConfirmationPromptBlock); a SubAgent carries it here.
const executionAuthorizationLine = "- Execution authorization is decided by the permission system at runtime: attempt the call instead of asking for permission in text."

// authorizationAndDecisionsPromptBlock explains how a SubAgent handles
// execution authorization and when to ask the user directly. The main agent's
// equivalent lives in its user-confirmation section, which already owns the
// question-versus-text choice, so no separate block is rendered for it.
// Routing blockers and owner-agent decisions are owned by the SubAgent
// Coordination section; this block defines when question may be used.
// Conservative handling of destructive actions and verification reporting
// live in the shared Guidelines section, not here.
func authorizationAndDecisionsPromptBlock(visible map[string]struct{}, audience capabilityPromptAudience) string {
	if audience != capabilityPromptAudienceSub {
		return ""
	}
	lines := []string{executionAuthorizationLine}
	if hasVisibleTool(visible, tools.NameQuestion) {
		lines = append(lines, "- Use "+toolPromptName(tools.NameQuestion)+" only when the user must choose between materially different product outcomes. For owner-agent decisions, use the route in your SubAgent Coordination section.")
	} else {
		lines = append(lines, "- Do not ask the user directly in this role. For owner-agent decisions, use the route in your SubAgent Coordination section.")
	}
	return "## Authorization & Decisions\n" + strings.Join(lines, "\n")
}

func hasScopedInspectionPermissions(ruleset permission.Ruleset) bool {
	if len(ruleset) == 0 {
		return false
	}

	for _, permName := range []string{tools.NameRead, tools.NameGrep, tools.NameGlob} {
		if toolHasScopedRestriction(ruleset, permName) {
			return true
		}
	}
	return false
}

func hasScopedFilePermissions(visible map[string]struct{}, ruleset permission.Ruleset) bool {
	if len(ruleset) == 0 {
		return false
	}

	// Only check scoped permissions for tools that are actually visible
	visibleFileTools := []string{}
	if hasVisibleTool(visible, tools.NameWrite) {
		visibleFileTools = append(visibleFileTools, tools.NameWrite)
	}
	if hasVisibleTool(visible, tools.NameEdit) {
		visibleFileTools = append(visibleFileTools, tools.NameEdit)
	}
	if hasVisibleTool(visible, tools.NameApplyPatch) {
		visibleFileTools = append(visibleFileTools, tools.NameApplyPatch)
		// Tool-specific write and delete rules also constrain apply_patch
		// operations (`*** Add File:` / move targets for write,
		// `*** Delete File:` / move sources for delete), so scoped
		// restrictions matter even when those standalone tools are hidden.
		if !hasVisibleTool(visible, tools.NameWrite) {
			visibleFileTools = append(visibleFileTools, tools.NameWrite)
		}
		if !hasVisibleTool(visible, tools.NameDelete) {
			visibleFileTools = append(visibleFileTools, tools.NameDelete)
		}
	}
	if hasVisibleTool(visible, tools.NameDelete) {
		visibleFileTools = append(visibleFileTools, tools.NameDelete)
	}

	for _, permName := range visibleFileTools {
		if toolHasScopedRestriction(ruleset, permName) {
			return true
		}
	}
	return false
}

func toolHasScopedRestriction(ruleset permission.Ruleset, toolName string) bool {
	globalAction, hasGlobal := lastToolWideRule(ruleset, toolName)
	if !hasGlobal {
		return false
	}
	if globalAction != permission.ActionDeny {
		return false
	}
	toolNames := []string{toolName}
	switch toolName {
	case tools.NameEdit:
		toolNames = append(toolNames, tools.NameApplyPatch)
	case tools.NameApplyPatch:
		toolNames = append(toolNames, tools.NameEdit)
	}
	for _, rule := range ruleset {
		if rule.Pattern == "*" {
			continue
		}
		for _, candidate := range toolNames {
			if rule.Permission == candidate && (rule.Action == permission.ActionAllow || rule.Action == permission.ActionAsk) {
				return true
			}
		}
	}
	return false
}

func lastToolWideRule(ruleset permission.Ruleset, toolName string) (permission.Action, bool) {
	for _, rule := range slices.Backward(ruleset) {

		if rule.Pattern != "*" {
			continue
		}
		if rule.Permission == toolName || rule.Permission == "*" {
			return rule.Action, true
		}
	}
	return permission.ActionDeny, false
}

func hasVisibleTool(visible map[string]struct{}, name string) bool {
	_, ok := visible[name]
	return ok
}

// visibleEditToolName returns the visible edit-family tool name (patch preferred
// over edit), or "" when neither is visible.
func visibleEditToolName(visible map[string]struct{}) string {
	if hasVisibleTool(visible, tools.NameApplyPatch) {
		return tools.NameApplyPatch
	}
	if hasVisibleTool(visible, tools.NameEdit) {
		return tools.NameEdit
	}
	return ""
}

// limitationEscalationLine renders the escalation guidance shared by the file
// inspection and file modification constraint blocks. The three phrases carry
// the only wording difference between the two: needClause ("the task needs
// repository inspection"), outOfScope ("out-of-scope inspection or
// navigation"), and surfaceObject ("out-of-scope inspection or navigation
// blockers").
func limitationEscalationLine(visible map[string]struct{}, audience capabilityPromptAudience, limited bool, needClause, outOfScope, surfaceObject string) string {
	if audience == capabilityPromptAudienceSub {
		hasEscalate := hasVisibleTool(visible, tools.NameEscalate)
		hasNotify := hasVisibleTool(visible, tools.NameNotify)
		switch {
		case hasEscalate && limited:
			return "- Explain the limitation and use " + toolPromptName(tools.NameEscalate) + " when the owner agent needs to adjust permissions, scope, or approach for " + outOfScope + "."
		case hasEscalate:
			return "- If " + needClause + " beyond your scope, explain the limitation and use " + toolPromptName(tools.NameEscalate) + " so the owner agent can adjust permissions, scope, or approach."
		case hasNotify && limited:
			return "- Explain the limitation and use " + toolPromptName(tools.NameNotify) + " to surface " + surfaceObject + " because " + toolPromptName(tools.NameEscalate) + " is unavailable in this role."
		case hasNotify:
			return "- If " + needClause + " beyond your scope, explain the limitation and use " + toolPromptName(tools.NameNotify) + " so the owner agent knows a scope or permission adjustment is needed."
		default:
			return "- If " + needClause + " beyond your scope, close the task with " + toolPromptName(tools.NameComplete) + " and set `blocked_reason` (and the key result in `summary`) because " + toolPromptName(tools.NameEscalate) + " and " + toolPromptName(tools.NameNotify) + " are unavailable in this role."
		}
	}
	if limited {
		return "- Explain the limitation and ask to adjust permissions, scope, or approach when the task needs " + outOfScope + "."
	}
	return "- If " + needClause + ", explain the limitation and ask to adjust permissions, scope, or approach."
}

func inspectionLimitationEscalation(visible map[string]struct{}, audience capabilityPromptAudience, limited bool) string {
	return limitationEscalationLine(visible, audience, limited,
		"the task needs repository inspection", "out-of-scope inspection or navigation", "out-of-scope inspection or navigation blockers")
}

func modificationLimitationEscalation(visible map[string]struct{}, audience capabilityPromptAudience, limited bool) string {
	return limitationEscalationLine(visible, audience, limited,
		"the task requires code changes", "out-of-scope changes", "out-of-scope change requests")
}
