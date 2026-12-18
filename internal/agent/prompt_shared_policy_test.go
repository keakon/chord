package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func TestSharedCodingGuidelinesPrompt_ExcludesMainAgentOnlyCommunicationGuidance(t *testing.T) {
	got := sharedCodingGuidelinesPrompt
	for _, unwanted := range []string{
		"before substantial work",
		"discover a root cause",
		"change direction",
		"complete a key implementation or verification step",
	} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("sharedCodingGuidelinesPrompt should not contain MainAgent-only communication guidance %q in %q", unwanted, got)
		}
	}
	for _, want := range []string{
		"Before claiming completion, compare the requested behavior with the implementation and verification already gathered",
		"For analysis, review, or planning tasks",
		"begin with repository evidence: relevant code, existing tests, CI configuration, documentation, and history",
		"Install dependencies or run dynamic checks only when requested or necessary to support a material conclusion",
		"state remaining runtime uncertainty",
		"For implementation and bug-fix tasks, verify the requested behavior",
		"Passing tests do not dismiss an unchecked counterexample",
		"When a check you wrote for the requested behavior fails, fix the code or show from the requirements that the check is wrong",
		"changing its inputs so the failing path no longer runs is not a fix",
		"When a candidate fix is cheap to try, run it instead of deliberating about whether it would work",
		"check it with the smallest reproduction before adding coverage or running broader tests",
		"state verification status explicitly (passed, failed, not run, or only inspected statically)",
		"following project-local test/build conventions when known",
		"Do not narrate every routine action, restate obvious next steps, or over-explain — lead with the action or answer",
		"If multiple interpretations exist but one is clearly the best fit",
		"Before implementing new logic, look for existing helpers and patterns.",
		"Reuse them when they satisfy the requested behavior, including libraries the repo already depends on",
		"\"no new dependencies\" forbids adding packages, not using existing ones",
		"Do not introduce parallel helpers or duplicate logic when an existing local abstraction can be reused or slightly extended",
		"Do not add error handling, fallbacks, validation, or defensive checks for scenarios that cannot happen",
		"only validate at real trust boundaries",
		"three similar lines is better than a premature abstraction",
		"only comment a non-obvious WHY",
		"Do not leave backwards-compatibility shims",
		"Remove imports, variables, and functions that your own changes made unused",
		"Do not remove pre-existing dead code unless asked",
		"Keep necessary callers, fixtures, tests, accessibility, security, compatibility, and migration work when reachable evidence requires it",
		"fewer files or lines is not the goal — the smallest correct result is",
		"Do not introduce new abstractions, helper layers, configuration knobs, feature flags, checksums, new third-party dependencies, migrations, compatibility layers, or parameters reserved for hypothetical future needs",
		"Do not add a final audit loop, re-review, or re-test pass only to demonstrate compliance with these rules",
		"divide it into steps with verifiable success criteria",
		"For analysis-only tasks, define success in terms of evidence gathered and conclusions supported, not implementation or acceptance-test completion",
		"Run the narrowest check that can falsify the change first",
		"By default verify the affected packages or modules",
		"run the full suite only when project rules require it or the change's impact or risk is broad, at most once at the end and again only when a later change invalidates its result",
		"For exploration, prototype, or feasibility work, get an end-to-end result first and report it",
		"add production-grade safeguards only after the requester confirms the direction",
		"harden only what blocks the run or would change the conclusion",
		"Repeat a command, search, or failed approach only when something relevant changed since the last attempt (code, inputs, environment, or the hypothesis being tested)",
		"waiting on external state that sends no completion notice (for example a CI run) and flaky-failure triage are exceptions",
		"background jobs and delegated tasks report their completion, so do not poll them",
		"Re-check repository state (status, HEAD, refs, worktrees) only when establishing the baseline at the start of a plan or after a resume, right before an operation that depends on it (commit, rebase, merge, reset, cleanup), when confirming the result of an operation you just ran, or when the next step depends on state another session may have changed",
		"otherwise reuse the latest result already in context, or the checkpoint's repository state section when one exists",
		"When a search or approach is exhausted, use the available evidence to implement, run a focused experiment, or report a specific blocker",
		"establish that the code builds before running broad tests",
		"A guarantee stated without conditions holds on success, errors, and early returns",
		"Existing code is a reference, not permission to weaken a requirement",
		"Verify the promised state on relevant exit paths",
		"report its other failures of the same kind through that error, keeping the underlying error as the cause",
		"When a broad test fails, narrow the reproduction before retrying",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedCodingGuidelinesPrompt missing %q in %q", want, got)
		}
	}
}

// The reasoning-discipline block governs the reasoning trace only. Verification
// depth, completion claims, and narration are owned by the values and coding
// guidelines blocks; asserting both halves keeps every rule single-sourced
// instead of letting a second copy drift away from the original.
func TestSharedReasoningDisciplinePrompt_ContentAndBoundary(t *testing.T) {
	got := sharedReasoningDisciplinePrompt
	for _, want := range []string{
		"## Reasoning Discipline",
		"keep only the next one or two decisions active",
		"use existing task state or notes when they materially help",
		"do not create external artifacts solely for ephemeral thoughts",
		"Reasoning is for decisions, invariants and the checks you will run",
		"not for transcribing the code you are about to write",
		"write the real change in the edit/write call",
		"Evidence before conclusion",
		"state concise evidence or rationale supporting a conclusion",
		"Evidence sufficiency",
		"do not keep expanding the search surface to feel thorough",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedReasoningDisciplinePrompt missing %q in %q", want, got)
		}
	}
	for _, owned := range []struct {
		rule  string
		owner string
	}{
		{"verify claims proportionally to the task and risk", sharedAgentValuesPrompt},
		{"Before claiming completion, compare the requested behavior with the implementation and verification already gathered", sharedCodingGuidelinesPrompt},
		{"state verification status explicitly", sharedCodingGuidelinesPrompt},
		{"Do not narrate every routine action", sharedCodingGuidelinesPrompt},
		{"Do not add a final audit loop", sharedCodingGuidelinesPrompt},
	} {
		if !strings.Contains(owned.owner, owned.rule) {
			t.Fatalf("owning block lost %q, which reasoning discipline deliberately omits", owned.rule)
		}
		if strings.Contains(got, owned.rule) {
			t.Fatalf("sharedReasoningDisciplinePrompt restates %q, which another block owns", owned.rule)
		}
	}
}

// Main agents ask users directly; SubAgents defer blocking choices to the
// capability-specific authorization route.
func TestCodingGuidelinesPrompt_RoutesDecisionsByAudience(t *testing.T) {
	main := sharedCodingGuidelinesPrompt
	sub := subAgentCodingGuidelinesPrompt

	if !strings.Contains(main, "surface the open product decisions to the user before implementing") {
		t.Fatalf("main guidelines should surface product decisions to the user: %q", main)
	}
	if strings.Contains(main, "owner agent") {
		t.Fatalf("main guidelines should not mention the owner agent: %q", main)
	}

	for _, want := range []string{
		"surface unresolved product choices before implementing",
		"Do not implement a blocking product choice until it is resolved through the route in the Authorization & Decisions section",
	} {
		if !strings.Contains(sub, want) {
			t.Fatalf("sub guidelines missing owner-agent routing %q in %q", want, sub)
		}
	}
	if strings.Contains(sub, "surface the open product decisions to the user before implementing") {
		t.Fatalf("sub guidelines should not route product decisions directly to the user: %q", sub)
	}
}

// Shared guidelines set general planning policy; capability-specific dispatch
// details remain owned by the coordination workflow.
func TestCodingGuidelinesPrompt_UsesDependencyAwarePlanningAcrossRoles(t *testing.T) {
	prompts := []struct {
		name string
		text string
	}{
		{"main", sharedCodingGuidelinesPrompt},
		{"subagent", subAgentCodingGuidelinesPrompt},
	}
	for _, prompt := range prompts {
		for _, want := range []string{
			"For substantial or multi-step work, choose a plan based on the current request and verified repository state",
			"divide it into steps with verifiable success criteria",
			"check the current baseline rather than blindly following old notes",
			"Identify independent work early",
			"verify this role has an available and permitted delegate tool before planning or promising delegation",
			"Delegate only when independent work materially benefits",
			"will not overlap or conflict",
			"otherwise work serially or use another parallel mechanism actually available to this role",
			"Serialize dependent or shared-state work",
			"leave cross-task synthesis and final verification to the task owner",
		} {
			if !strings.Contains(prompt.text, want) {
				t.Fatalf("%s guidelines missing %q in %q", prompt.name, want, prompt.text)
			}
		}
	}

	coordination := delegationStrategyPromptLines(nil)
	for _, owned := range []string{
		"Delegate bounded investigation and local fixes when they can be evaluated independently",
		"Dispatch tasks in parallel only when their work is independent",
	} {
		if !strings.Contains(coordination, owned) {
			t.Fatalf("coordination workflow should own %q in %q", owned, coordination)
		}
		for _, prompt := range prompts {
			if strings.Contains(prompt.text, owned) {
				t.Fatalf("%s guidelines duplicate coordination-only rule %q", prompt.name, owned)
			}
		}
	}
}

func TestUserConfirmationPromptBlock_UsesQuestionAvailabilitySpecificBranch(t *testing.T) {
	a := &MainAgent{tools: tools.NewRegistry()}

	if got := a.userConfirmationPromptBlock(); !strings.Contains(got, "## Plain-Text User Confirmation") {
		t.Fatalf("userConfirmationPromptBlock without Question should use plain-text branch, got %q", got)
	}

	a.tools.Register(testQuestionTool())
	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": allow
question: deny
`)}
	a.rebuildRuleset()
	if got := a.userConfirmationPromptBlock(); !strings.Contains(got, "## Plain-Text User Confirmation") {
		t.Fatalf("userConfirmationPromptBlock with denied Question should use plain-text branch, got %q", got)
	}

	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": deny
question: ask
`)}
	a.rebuildRuleset()
	got := a.userConfirmationPromptBlock()
	if !strings.Contains(got, "## Structured User Confirmation") {
		t.Fatalf("userConfirmationPromptBlock with Question: ask should use structured branch, got %q", got)
	}

	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": deny
question: allow
`)}
	a.rebuildRuleset()
	got = a.userConfirmationPromptBlock()
	for _, want := range []string{
		"Structured User Confirmation",
		"Default to making ordinary implementation decisions yourself",
		"the Guidelines section defines when asking the user is justified",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("userConfirmationPromptBlock missing %q in %q", want, got)
		}
	}
}

func TestBuildSystemPrompt_IncludesPermissionSpecificUserConfirmationGuidance(t *testing.T) {
	a := &MainAgent{tools: tools.NewRegistry()}

	got := a.buildSystemPrompt()
	if strings.Contains(got, "## Structured User Confirmation") {
		t.Fatalf("buildSystemPrompt unexpectedly included structured question guidance without Question tool: %q", got)
	}
	if !strings.Contains(got, "## Plain-Text User Confirmation") {
		t.Fatalf("buildSystemPrompt missing plain-text confirmation guidance without Question tool: %q", got)
	}
	for _, want := range []string{
		"Because structured confirmation is unavailable in this tool/permission state",
		"make it easy for a non-implementer to answer",
		"their tradeoffs/risks, and your recommended default",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("buildSystemPrompt missing permission-specific clarification guidance %q without Question tool: %q", want, got)
		}
	}

	a.tools.Register(testQuestionTool())
	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": allow
question: deny
`)}
	a.rebuildRuleset()
	got = a.buildSystemPrompt()
	if strings.Contains(got, "## Structured User Confirmation") {
		t.Fatalf("buildSystemPrompt unexpectedly included structured guidance when Question is denied: %q", got)
	}
	if strings.Contains(got, "## Completion Follow-Up") {
		t.Fatalf("buildSystemPrompt should not inject completion follow-up when Question is denied: %q", got)
	}
	if !strings.Contains(got, "## Plain-Text User Confirmation") {
		t.Fatalf("buildSystemPrompt missing plain-text branch when Question is denied: %q", got)
	}

	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": deny
question: ask
`)}
	a.rebuildRuleset()
	got = a.buildSystemPrompt()
	if !strings.Contains(got, "## Structured User Confirmation") {
		t.Fatalf("buildSystemPrompt missing structured guidance when Question: ask is configured: %q", got)
	}

	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": deny
question: allow
`)}
	a.rebuildRuleset()
	got = a.buildSystemPrompt()
	if !strings.Contains(got, "## Structured User Confirmation") {
		t.Fatalf("buildSystemPrompt missing structured guidance when Question tool is permitted: %q", got)
	}
	if strings.Contains(got, "## Plain-Text User Confirmation") {
		t.Fatalf("buildSystemPrompt should not keep plain-text branch when Question tool is permitted: %q", got)
	}
}

func TestLoopCompletionRequirementLines_KeepDoneToolContractEvenWhenQuestionAvailable(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.tools.Register(tools.NewDoneTool())
	a.activeConfig = &config.AgentConfig{
		Permission: parsePermissionNode(t, `
"*": deny
done: allow
`),
	}
	a.rebuildRuleset()
	joined := strings.Join(a.loopCompletionRequirementLines(), "\n")
	for _, want := range []string{
		"In this loop workflow, the `done` tool is the explicitly required completion signal",
		"Pass the complete final Markdown completion report in the `done` tool's required `report` argument, following the report structure in its tool description",
		"Required verification is completed, or explicitly reported as not run",
		"If verification cannot be run, state why in the final report.",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("loop completion requirements should include %q, got %q", want, joined)
		}
	}
	if strings.Contains(joined, "Do not call the `done` tool while required work or a user decision remains") {
		t.Fatalf("loop completion requirements should leave Done's completion judgment to its tool description, got %q", joined)
	}
	if strings.Contains(joined, "no unresolved user decision, error, or verification remains") {
		t.Fatalf("loop completion must allow explicitly unrun verification: %q", joined)
	}
	// The report structure itself lives in the Done tool description (single
	// source referenced by the loop requirement line above).
	desc := tools.DoneTool{}.Description()
	for _, want := range []string{
		"**Completion status**: one line summary",
		"**What changed**: files modified, created, deleted or key actions taken",
		"**Verification**: tests run and their results",
		"**Remaining issues**: any limitations, unverified areas, or known issues",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("Done description should include %q, got %q", want, desc)
		}
	}
}

func TestEvaluateToolPermission_TreatsQuestionAskAsAllow(t *testing.T) {
	ruleset := permission.Ruleset{{Permission: tools.NameQuestion, Pattern: "*", Action: permission.ActionAsk}}
	decision := evaluateToolPermissionInDir(ruleset, tools.NameQuestion, []byte(`{"questions":[{"header":"Next","question":"What next?","options":[]}]}`), permission.PathScope{})
	if decision.Action != permission.ActionAllow {
		t.Fatalf("Question permission action = %q, want allow", decision.Action)
	}
	if len(decision.NeedsApprovalPaths) != 0 {
		t.Fatalf("Question ask should not require approval paths, got %v", decision.NeedsApprovalPaths)
	}
}

func TestNormalizeToolPermissionActionLeavesDoneAskAsAsk(t *testing.T) {
	if got := normalizeToolPermissionAction(tools.NameDone, permission.ActionAsk); got != permission.ActionAsk {
		t.Fatalf("normalizeToolPermissionAction(Done, ask) = %q, want ask", got)
	}
}

func TestSharedCodingGuidelinesPrompt_RequiresHighQualityClarificationsWithoutQuestionTool(t *testing.T) {
	got := sharedCodingGuidelinesPrompt
	for _, want := range []string{
		"When a clarification or decision is necessary",
		"make it easy for a non-implementer to answer",
		"their tradeoffs/risks, and your recommended default",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedCodingGuidelinesPrompt missing %q in %q", want, got)
		}
	}
}

func TestSharedCodingGuidelinesPrompt_PrefersReasonableAutonomyBeforeAsking(t *testing.T) {
	got := sharedCodingGuidelinesPrompt
	for _, want := range []string{
		"pick the one with the smallest blast radius on existing code and proceed without asking",
		"If multiple interpretations exist but one is clearly the best fit",
		"Ask before implementing only when missing information is genuinely blocking",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedCodingGuidelinesPrompt missing %q in %q", want, got)
		}
	}
}

// Each Guidelines rule has one source: the repeat rule owns when a command,
// search or approach may run again, and the merged ambiguity bullet owns the
// sibling-implementation preference.
func TestSharedCodingGuidelinesPrompt_RulesStaySingleSourced(t *testing.T) {
	got := sharedCodingGuidelinesPrompt
	if got := strings.Count(got, "only when something relevant changed since the last attempt"); got != 1 {
		t.Fatalf("repeat rule rendered %d times, want 1", got)
	}
	// The exhausted-search guidance lives only in the merged repeat-rule bullet,
	// not also at the end of the exploration bullet.
	if got := strings.Count(got, "When a search or approach is exhausted"); got != 1 {
		t.Fatalf("exhausted-search guidance rendered %d times, want 1", got)
	}
}

func TestSharedCodingGuidelinesPrompt_SeparatesProductLevelAndImplementationLevelAmbiguity(t *testing.T) {
	got := sharedCodingGuidelinesPrompt
	for _, want := range []string{
		"desired product behavior genuinely ambiguous in ways the user would directly perceive",
		"surface the open product decisions to the user before implementing rather than silently picking the simplest interpretation",
		"If the user has explicitly indicated a minimal or specific scope",
		"treat that as the resolved product decision and proceed without re-asking",
		"When the request admits several implementation paths with no externally visible behavior difference",
		"pick the one with the smallest blast radius on existing code",
		"proceed with it and state the assumption briefly; to find it, prefer the closest existing sibling implementation and the documented contract",
		"do not add special cases for requirements you are only guessing at",
		"If a blocker of this kind appears mid-execution, raise it then rather than continuing on a guess or pretending the task is complete",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedCodingGuidelinesPrompt missing %q in %q", want, got)
		}
	}
}

func TestSharedCodingGuidelinesPrompt_RequiresEvidenceDiscriminationAndAmbiguityConvergence(t *testing.T) {
	got := sharedCodingGuidelinesPrompt
	for _, want := range []string{
		// Evidence discrimination.
		"When you identify a concrete path that may violate a requirement",
		"check it with the smallest reproduction",
		"failure, interruption, ordering, and resource constraints",
		"Confirm a reachable path and the surrounding guards before calling something a defect",
		"state the goal and constraints before recommending",
		"separate what was observed from what was inferred before naming a cause",
		"distinguish requirements from assumptions",
		"Before claiming completion, compare the requested behavior",
		"For analysis, review, or planning tasks",
		"run dynamic checks only when requested or necessary",
		"When a self-contained fact (library semantics, dtype/null behavior, version differences, API availability) can be settled by a one-off script in seconds, run it instead of deriving it",
		"this does not cover multi-file interactions, concurrency behavior, or state that requires a running service",
		// Ambiguity convergence.
		"distinguish requirements from assumptions",
		"clarify when blocked",
		"limit claims to what you verified",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedCodingGuidelinesPrompt missing %q in %q", want, got)
		}
	}
	// The rules are shared with SubAgents, not main-only guidance.
	if !strings.Contains(subAgentCodingGuidelinesPrompt, "clarify when blocked") {
		t.Fatalf("subAgentCodingGuidelinesPrompt missing shared ambiguity-convergence rule: %q", subAgentCodingGuidelinesPrompt)
	}
}

func TestSharedAgentValuesPrompt_AllowsNecessaryLowRiskAdjacentWork(t *testing.T) {
	got := sharedAgentValuesPrompt
	for _, want := range []string{
		"Verify > Assume — verify claims proportionally to the task and risk",
		"Complete the requested outcome with the smallest safe change set",
		"targeted regression tests",
		"required doc updates",
		"Match the user's current language for all user-facing text",
		"completion reports, confirmation content, tool arguments intended for display",
		"Small cross-file extractions made to reuse an existing abstraction count as minimal",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sharedAgentValuesPrompt missing %q in %q", want, got)
		}
	}
}

func TestUserConfirmationPromptBlock_RequiresContextTradeoffsAndRecommendation(t *testing.T) {
	a := &MainAgent{tools: tools.NewRegistry()}
	a.tools.Register(testQuestionTool())
	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": deny
question: allow
`)}
	a.rebuildRuleset()
	got := a.userConfirmationPromptBlock()
	for _, want := range []string{
		"Default to making ordinary implementation decisions yourself",
		"the Guidelines section defines when asking the user is justified and what information a question must carry",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("userConfirmationPromptBlock missing %q in %q", want, got)
		}
	}
	// The referenced information standard must actually exist in Guidelines
	// (single source for both Main and Sub agents).
	for _, want := range []string{
		"make it easy for a non-implementer to answer",
		"the main options, their tradeoffs/risks, and your recommended default",
	} {
		if !strings.Contains(sharedCodingGuidelinesPrompt, want) {
			t.Fatalf("sharedCodingGuidelinesPrompt missing question information standard %q", want)
		}
	}
}

// How a response ends lives in Response Closure alone; User Communication keeps
// the in-flight orientation guidance.
func TestMainAgentCommunicationPrompt_PrefersAutonomyForLowRiskAdjacentWork(t *testing.T) {
	closure := mainAgentResponseClosurePromptText(false)
	for _, want := range []string{
		"Do not end responses with open-ended optional offers for routine in-scope next steps",
		"This applies to equivalent wording in any language",
		"if the next step is clearly necessary, low-risk, and within scope, do it yourself instead of offering it or asking the user to decide",
	} {
		if !strings.Contains(closure, want) {
			t.Fatalf("response closure missing %q in %q", want, closure)
		}
		if strings.Contains(mainAgentCommunicationPrompt, want) {
			t.Fatalf("mainAgentCommunicationPrompt restates closure rule %q", want)
		}
	}
	if !strings.Contains(mainAgentCommunicationPrompt, "keep the user oriented about the current direction") {
		t.Fatalf("mainAgentCommunicationPrompt lost orientation guidance: %q", mainAgentCommunicationPrompt)
	}
}

func TestMainAgentResponseClosurePrompt_RequiresContinueUnlessBlocked(t *testing.T) {
	got := mainAgentResponseClosurePromptText(true)
	for _, want := range []string{
		"Within a normal turn, continue until the current in-scope work package is finished",
		"A regular assistant response is not the end of the task when in-scope, low-risk work still remains; continue instead of stopping with a partial summary or optional offer",
		"ask exactly the necessary high-context question instead of pretending the task is complete",
		// done is mounted only while a loop runs, so the visible branch is the
		// in-loop wording: route the report through the tool rather than
		// arguing about whether the tool applies at all.
		"Return that completion report through the `done` tool's `report` argument",
		"following the active loop workflow's completion contract",
		"After reporting completion, stop there; do not append routine in-scope follow-up work as an optional invitation",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("mainAgentResponseClosurePromptText(true) missing %q in %q", want, got)
		}
	}

	withoutDone := mainAgentResponseClosurePromptText(false)
	if strings.Contains(withoutDone, "Done") {
		t.Fatalf("mainAgentResponseClosurePromptText(false) must not reference the hidden Done tool: %q", withoutDone)
	}
	if !strings.Contains(withoutDone, "Return that completion report directly in the final assistant response") {
		t.Fatalf("mainAgentResponseClosurePromptText(false) missing completion report guidance: %q", withoutDone)
	}
}

// A completion report is only useful if it gets read: the closure block owns
// the default length, the done tool's report structure owns the per-section
// shape, and a structure the user or an active instruction demands outranks
// both — so the length budget must never turn into withholding requested
// content or dropping verification and limitations.
func TestMainAgentResponseClosurePrompt_DefaultsToChangeSizedReport(t *testing.T) {
	t.Parallel()
	for _, doneVisible := range []bool{false, true} {
		got := mainAgentResponseClosurePromptText(doneVisible)
		for _, want := range []string{
			"Lead with the outcome: the first sentence states what happened or the answer",
			"Match the report length to the size of the change",
			"a small single-area change takes 2-5 sentences or up to 3 bullets",
			"a medium change up to 6 bullets",
			"a large multi-file change one or two bullets per file",
			"drop headings and tables unless they carry real structure",
			"Compress by leaving content out instead of packing sentences",
			"do not restate the plan or the steps already visible in tool cards",
			"Never compress failing test output, error messages, security warnings",
			"verification status, or unresolved limitations",
			"wins over this default length",
			"keep that structure and make each required section as short as it can be",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("response closure (doneVisible=%v) missing %q in %q", doneVisible, want, got)
			}
		}
	}
	// How a response ends lives in Response Closure alone: restating the budget
	// in User Communication would give it a second source that can drift.
	if strings.Contains(mainAgentCommunicationPrompt, "Match the report length to the size of the change") {
		t.Fatalf("mainAgentCommunicationPrompt restates the closure length budget: %q", mainAgentCommunicationPrompt)
	}
}

func TestLoopCompletionRequirementLinesIncludeDoneToolContract(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	joined := strings.Join(a.loopCompletionRequirementLines(), "\n")
	// The report structure lives in the Done tool description; the loop line
	// must reference it and require the report argument.
	if !strings.Contains(joined, "Pass the complete final Markdown completion report in the `done` tool's required `report` argument, following the report structure in its tool description") {
		t.Fatalf("loop completion requirements should reference the Done report structure, got %q", joined)
	}
	if !strings.Contains(joined, "In this loop workflow, the `done` tool is the explicitly required completion signal") {
		t.Fatalf("loop completion requirements should designate Done as the required completion signal, got %q", joined)
	}
	// The general completion-report wording lives in Response Closure; the loop
	// contract does not restate it as a separate final-response section.
	if strings.Contains(joined, "Clearly state that the requested task is complete") {
		t.Fatalf("loop completion requirements should not restate Response Closure, got %q", joined)
	}
}

// ---------------------------------------------------------------------------
// gitStatus injection
// ---------------------------------------------------------------------------

func TestLoopCompletionRequirementLinesUsePermissionSpecificConfirmationGuidance(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	lines := a.loopCompletionRequirementLines()
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "Do not call the `done` tool while required work or a user decision remains") {
		t.Fatalf("loop completion requirements should leave Done gating to the tool description, got %q", joined)
	}
	if strings.Contains(joined, "Question tool") {
		t.Fatalf("loop completion requirements without Question should not require Question tool, got %q", joined)
	}
	if strings.Contains(joined, "completion follow-up `question` call") {
		t.Fatalf("loop completion requirements without Question should not mention completion follow-up Question, got %q", joined)
	}

	a.tools.Register(testQuestionTool())
	a.activeConfig = &config.AgentConfig{Permission: parsePermissionNode(t, `
"*": deny
question: allow
`)}
	a.rebuildRuleset()
	joined = strings.Join(a.loopCompletionRequirementLines(), "\n")
	if strings.Contains(joined, "call the `question` tool") {
		t.Fatalf("loop completion requirements should not generally require Question during loop completion, got %q", joined)
	}
	if strings.Contains(joined, "Do not call the `done` tool while required work or a user decision remains") {
		t.Fatalf("loop completion requirements should leave Done gating to the tool description, got %q", joined)
	}
	if strings.Contains(joined, "unless the current task is already complete and you are making the final completion follow-up `question` call") {
		t.Fatalf("loop completion requirements should not mention completion follow-up exception, got %q", joined)
	}
}

func TestSharedCodingGuidelinesPrompt_CarriesJudgmentAndContractRules(t *testing.T) {
	for _, prompt := range []string{sharedCodingGuidelinesPrompt, subAgentCodingGuidelinesPrompt} {
		for _, want := range []string{
			"Preserve named entities, values, and requirements exactly as given or found",
			"a local failure, a negative finding, or an intermediate artifact must not silently shrink the assignment",
			"In designs, comparisons, and reviews, give a preferred option and the decisive reasons for it",
			"\"each approach has tradeoffs\" is not a decision",
			"When preserving existing usage, preserve its entry points, data meaning, and conditions of use together",
			"existing callers must remain usable under their original contract",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("shared guidelines missing %q in %q", want, prompt)
			}
		}
	}
}

func TestSharedContentTrustPrompt_RequiresApprovedCredentialHandling(t *testing.T) {
	for _, want := range []string{
		"Use credentials only through approved mechanisms",
		"never hardcode, disclose, or retrieve them through a shell workaround",
		"do not concatenate untrusted material into commands or SQL",
	} {
		if !strings.Contains(sharedContentTrustPrompt, want) {
			t.Fatalf("sharedContentTrustPrompt missing %q in %q", want, sharedContentTrustPrompt)
		}
	}
}

func TestMainAgentCommunicationPrompt_ReportsResultsNotBookkeeping(t *testing.T) {
	for _, want := range []string{
		"report the result and decisive evidence rather than bookkeeping",
		"\"Updated BUTTON_GUIDE.md with the shared helper\" is a result",
		"delete self-justification, generic disclaimers, defensive negative disclaimers, and empty closing lines as whole sentences",
	} {
		if !strings.Contains(mainAgentCommunicationPrompt, want) {
			t.Fatalf("mainAgentCommunicationPrompt missing %q in %q", want, mainAgentCommunicationPrompt)
		}
	}
}

func TestFileDeliveryPromptRejectsEditedRepositoryFiles(t *testing.T) {
	for _, audience := range []capabilityPromptAudience{capabilityPromptAudienceMain, capabilityPromptAudienceSub} {
		got := fileDeliveryPrompt(audience, nil)
		for _, want := range []string{
			"Describe repository edits in the response",
			"Use present when the user needs the file itself",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("fileDeliveryPrompt(audience=%d) missing %q in %q", audience, want, got)
			}
		}
	}
}

// Text reports follow the audience: the main agent routes through its plan
// summary or handoff, while a SubAgent reports through complete and, only when
// the permission-gated notify tool is visible, notify.
func TestFileDeliveryPromptShareRouteFollowsAudience(t *testing.T) {
	main := fileDeliveryPrompt(capabilityPromptAudienceMain, nil)
	if !strings.Contains(main, "For task notes and plan documents shared as text, use the plan summary or handoff") {
		t.Fatalf("main file delivery missing plan-summary/handoff route: %q", main)
	}
	subWithNotify := fileDeliveryPrompt(capabilityPromptAudienceSub, map[string]struct{}{tools.NameNotify: {}})
	if !strings.Contains(subWithNotify, "For task notes and plan information shared as text, use the notify and complete reports available in this role") {
		t.Fatalf("sub file delivery missing notify/complete route when notify is visible: %q", subWithNotify)
	}
	subWithoutNotify := fileDeliveryPrompt(capabilityPromptAudienceSub, nil)
	if !strings.Contains(subWithoutNotify, "For task notes and plan information shared as text, use the complete report available in this role") {
		t.Fatalf("sub file delivery missing complete-only route when notify is hidden: %q", subWithoutNotify)
	}
	if strings.Contains(subWithoutNotify, "notify") {
		t.Fatalf("sub file delivery must not name notify when it is hidden: %q", subWithoutNotify)
	}
	for _, sub := range []string{subWithNotify, subWithoutNotify} {
		if strings.Contains(sub, "handoff") {
			t.Fatalf("sub file delivery must not name handoff, which a SubAgent never registers: %q", sub)
		}
	}
}
