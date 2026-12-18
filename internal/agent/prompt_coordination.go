package agent

import (
	"strings"

	"github.com/keakon/chord/internal/tools"
)

func (a *MainAgent) primaryAgentCoordinationPromptBlock() string {
	// Todo usage rules live entirely in the TodoWrite
	// tool description, so no separate todo workflow block is rendered here.
	return a.subAgentWorkflowPromptBlock()
}

// delegationStrategyPromptLines is the delegation strategy shared by every
// agent that can delegate: the MainAgent renders it inside "## SubAgent
// Workflow" and a SubAgent with nested delegation inside "## Nested
// Delegation", so the Delegate tool description can defer to the surrounding
// prompt in both roles without naming a role-specific section.
func delegationStrategyPromptLines(visible map[string]struct{}) string {
	delegate := toolPromptName(tools.NameDelegate)
	var sb strings.Builder
	sb.WriteString("- Prefer direct calls to available tools when one or a few calls suffice; use ")
	sb.WriteString(delegate)
	sb.WriteString(" for substantial, independent sub-work that benefits from a dedicated agent.\n")
	if hasVisibleTool(visible, tools.NameNotify) {
		sb.WriteString("- For the same deliverable's follow-up, clarification, rework, added tests, added verification, or acceptance work, prefer ")
		sb.WriteString(toolPromptName(tools.NameNotify))
		sb.WriteString(" on the existing task instead of creating a new delegate.\n")
		sb.WriteString("- If continuity is stronger than independence, continue the existing task; if independence is stronger than continuity, create a new delegate.\n")
	} else {
		sb.WriteString("- This role cannot send follow-up messages to existing workers; do not create a duplicate delegate while the same deliverable is still active. Report any coordination limitation clearly.\n")
	}
	if hasVisibleTool(visible, tools.NameCancel) {
		sb.WriteString("- Use ")
		sb.WriteString(toolPromptName(tools.NameCancel))
		sb.WriteString(" with the existing task_id when a delegated task should stop.\n")
	}
	sb.WriteString("- For a genuinely new objective with low overlap and a separately trackable result, prefer a new ")
	sb.WriteString(delegate)
	sb.WriteString(" instead of overloading an existing worker.\n")
	sb.WriteString("- Write a self-contained description for a fresh-context worker: the goal and why it matters, relevant context and constraints, known paths and prior attempts, and the expected deliverable and report format; add a length limit only when useful.\n")
	sb.WriteString("- In each delegation brief, give the facts you have already observed (exact paths, line numbers, stable symbols, attempted actions and their observed results) and label unverified leads and assumptions as such. Do not verify facts only to write the brief: the worker reads and verifies the context itself and may broaden the search. Use as starting context only worker results actually received before this dispatch, and name their source and where its evidence is; never present predicted or not-yet-received results as facts.\n")
	sb.WriteString("- For verification work, include known commands and acceptance criteria; for investigation, give the question and boundaries, label assumptions, and do not prescribe an unverified fix.\n")
	sb.WriteString("- Delegate bounded investigation and local fixes when they can be evaluated independently; keep overall synthesis, cross-task decisions, and final acceptance with the owner. Provide files, lines, and proposed changes only when known, not as prerequisites to delegation.\n")
	sb.WriteString("- Dispatch tasks in parallel only when their work is independent; do not run parallel SubAgents that are likely to edit the same file or tightly coupled targets.\n")
	sb.WriteString("- Only relay results or messages actually received from a worker, attribute them to that worker, and label progress as progress. Never fabricate or predict unreported outcomes, even after a progress message.\n")
	sb.WriteString("- When asked about a worker, report its observed task state; do not present waiting, blocked, failed, or cancelled work as running or infer an outcome from silence.\n")
	return sb.String()
}

func (a *MainAgent) subAgentWorkflowPromptBlock() string {
	if !a.hasDelegateWorkflowAccess() {
		return ""
	}
	delegate := toolPromptName(tools.NameDelegate)
	var sb strings.Builder
	// The delegate-able role catalogue (name and description) is rendered once
	// by the Delegate tool's agent_type parameter description, which ships with
	// the tool schema on every request where delegation is visible; it is not
	// duplicated as a prompt list here.
	// That results arrive asynchronously without polling is stated once in the
	// Delegate tool description, which nested delegators also see.
	sb.WriteString("## SubAgent Workflow\n")
	sb.WriteString(delegationStrategyPromptLines(a.mainLLMVisibleToolNames()))
	if a.compactContextVisible() {
		// The compact_context tool exists only when it is visible and
		// executable; without it this guidance has no referent (a denied or
		// invisible tool must never be pushed onto the model as an option).
		sb.WriteString("- For sub-tasks that can be described and executed independently with results the main thread can consume, prefer ")
		sb.WriteString(delegate)
		sb.WriteString(" (SubAgent): the SubAgent runs in a fresh window and its tool output stays in that window; explicit progress, questions, and results return through coordination messages. Use ")
		sb.WriteString(toolPromptName(tools.NameCompactContext))
		sb.WriteString(" when the main thread itself must keep reasoning and carrying its history costs more than restoring externalized state; the current task need not be complete.\n")
	}
	sb.WriteString("- After choosing substantial independent work to delegate, dispatch tasks whose likely edits do not overlap before starting your own independent work.\n")
	sb.WriteString("- Do not duplicate work assigned to an active worker. Continue independent work that cannot conflict with it; otherwise wait for runtime coordination.\n")
	sb.WriteString("- Take the runtime-observed facts in a worker result (actual changed files, background job completion notices) as given, and reuse checks the worker reports with their command and exit status or log instead of rerunning them. Inspect the diff or worktree, or rerun a check, only when acceptance, a commit, or a cross-task decision depends on a conclusion without inspectable evidence; when file attribution is incomplete or the reported and actual changed files differ; when the inputs changed after the worker checked them; or when the user or a newer result contradicts it. Forward only what changes the recipient's next action. For verification, name the claim and cite a source the recipient can inspect (file and line, named test, or artifact); if they lack access, include only the excerpt needed to check it.\n")
	sb.WriteString("- Bound review rounds: once a reviewer confirms a fix, integrate it. Re-review the same finding at most once by default, looking at the fix diff and the callers or contracts whose behavior it changes; open another round only for a new must-fix with a concrete trigger or reproduction. Report remaining doubts as residual risk instead of dispatching more reviews.\n")
	sb.WriteString("- Until you receive an escalation, a completion, or a clear error/blocked signal from a worker, do not take over implementation just because a SubAgent is briefly quiet, has not written files yet, or has not produced immediate visible output.\n")
	return sb.String()
}

func (a *MainAgent) hasTodoWriteAccess() bool {
	if a.tools == nil {
		return false
	}
	if _, ok := a.tools.Get(tools.NameTodoWrite); !ok {
		return false
	}
	ruleset := a.effectiveRuleset()
	if len(ruleset) == 0 {
		return true
	}
	return !ruleset.IsDisabled(tools.NameTodoWrite)
}

func (a *MainAgent) hasDelegateAccess() bool {
	if a.tools == nil {
		return false
	}
	if _, ok := a.tools.Get(tools.NameDelegate); !ok {
		return false
	}
	ruleset := a.effectiveRuleset()
	if len(ruleset) == 0 {
		return true
	}
	return !ruleset.IsDisabled(tools.NameDelegate)
}

func (a *MainAgent) hasDelegateWorkflowAccess() bool {
	if !a.hasDelegateAccess() {
		return false
	}
	visible := a.mainLLMVisibleToolNames()
	if len(visible) == 0 {
		return false
	}
	if _, ok := visible[tools.NameDelegate]; !ok {
		return false
	}
	return len(a.availableSubAgentsForPrompt()) > 0
}

func (a *MainAgent) executionStartInstruction() string {
	// The todo-bootstrap sentence has a second source: the "Execution Mode —
	// Plan Execution" rules in buildExecuteSystemPrompt state it too whenever a
	// role executes a plan with todo_write visible. Keep the two wordings
	// consistent if either changes; the hasTodoWriteAccess gate below decides
	// which variant each source renders.
	if a.hasTodoWriteAccess() {
		return "then execute the plan using the visible tools and coordination mechanisms available in this role. Initialise todos with " + toolPromptName(tools.NameTodoWrite) + ", begin with tasks that have no unmet dependencies, and keep the todo list aligned with real progress."
	}
	return "then execute the plan using the visible tools and coordination mechanisms available in this role, beginning with tasks that have no unmet dependencies."
}

func (a *MainAgent) executionPacingInstruction() string {
	return "For independent tasks, use a pragmatic execution order. If this role exposes safe coordination or parallelism mechanisms, you may use them, but do not assume hidden workers or unavailable capabilities."
}
