package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/tools"
)

func TestMainAgentRolePromptBlock_DefaultsEmptyForOtherRoles(t *testing.T) {
	a := &MainAgent{}
	got := a.mainAgentRolePromptBlock()
	if got != "" {
		t.Fatalf("mainAgentRolePromptBlock() = %q, want empty", got)
	}
}

func TestMainAgentRolePromptBlock_UsesExplicitPlanningPreset(t *testing.T) {
	a := &MainAgent{}
	a.activeConfig = &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetPlanning}
	got := a.mainAgentRolePromptBlock()
	normalized := strings.Join(strings.Fields(got), " ")
	for _, want := range []string{
		"Save the plan document under .chord/plans/ as YYYYMMDD-<slug>.md",
		"Explore the codebase using the tools and permissions available in this role.",
		"When implementation is requested, continue with the plan in this role after saving it.",
		"A read-only review or analysis",
	} {
		if !strings.Contains(normalized, strings.Join(strings.Fields(want), " ")) {
			t.Fatalf("planning prompt missing %q in %q", want, got)
		}
	}
	for _, unwanted := range []string{"do not start implementation from planning mode", "Call `handoff`", "Handoff is unavailable"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("planning prompt must not contain removed workflow text %q in %q", unwanted, got)
		}
	}

	a.activeConfig = &config.AgentConfig{Name: "reviewer"}
	if got := a.mainAgentRolePromptBlock(); got != "" {
		t.Fatalf("role without an explicit prompt preset should not add extra role body, got %q", got)
	}
}

func TestPlanningPromptBlockUsesPermissionSpecificInstructions(t *testing.T) {
	a := &MainAgent{}
	a.activeConfig = &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetPlanning}
	got := a.mainAgentRolePromptBlock()
	if !strings.Contains(got, "If this role cannot write the plan file, explain the limitation and ask the user in plain assistant text to adjust permissions, scope, or approach.") {
		t.Fatalf("planning prompt without file-write/question tools should explain plain-text limitation handling, got %q", got)
	}

	a.tools = tools.NewRegistry()
	a.tools.Register(tools.WriteTool{})
	a.tools.Register(testQuestionTool())
	a.activeConfig = &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetPlanning, Permission: parsePermissionNode(t, `
"*": deny
write: allow
question: allow
`)}
	a.rebuildRuleset()
	got = a.mainAgentRolePromptBlock()
	if !strings.Contains(got, "Write the plan document with the visible file tools available in this role.") {
		t.Fatalf("planner prompt with Write should allow creating the plan document, got %q", got)
	}
	if strings.Contains(got, "If this role cannot write the plan file") {
		t.Fatalf("planning prompt with Write should not emit write-limitation fallback, got %q", got)
	}
	if !strings.Contains(got, "Use the plan to guide implementation in this role.") {
		t.Fatalf("planning prompt with Write should continue implementation in this role, got %q", got)
	}
}

func TestPlanningPromptBlock_ImplementationGuidanceUsesVisibleCapabilities(t *testing.T) {
	a := &MainAgent{
		tools:        tools.NewRegistry(),
		activeConfig: &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetPlanning},
	}
	got := a.planningPromptBlock()
	for _, want := range []string{
		"When implementation is requested, then execute the plan using the visible tools and coordination mechanisms available in this role",
		"beginning with tasks that have no unmet dependencies",
		"For independent tasks, use a pragmatic execution order",
		"If this role exposes safe coordination or parallelism mechanisms, you may use them",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("planning prompt missing implementation guidance %q, got %q", want, got)
		}
	}
	if strings.Contains(got, tools.NameTodoWrite) {
		t.Fatalf("planning prompt should not mention %q when the tool is unavailable, got %q", tools.NameTodoWrite, got)
	}

	a.tools.Register(tools.NewTodoWriteTool(nil))
	a.activeConfig.Permission = parsePermissionNode(t, `
"*": deny
todo_write: allow
`)
	a.rebuildRuleset()
	got = a.planningPromptBlock()
	for _, want := range []string{
		"Initialise todos with `todo_write`",
		"begin with tasks that have no unmet dependencies",
		"keep the todo list aligned with real progress",
		"do not assume hidden workers or unavailable capabilities",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("planning prompt with visible TodoWrite missing %q, got %q", want, got)
		}
	}
}

func TestPlanningPromptBlockDistinguishesPlanCreationFromRevision(t *testing.T) {
	// apply_patch is a creation tool too (`*** Add File:`).
	a := &MainAgent{
		tools: tools.NewRegistry(),
		activeConfig: &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetPlanning, Permission: parsePermissionNode(t, `
"*": deny
apply_patch: allow
`)},
	}
	a.tools.Register(tools.ApplyPatchTool{})
	a.rebuildRuleset()
	got := a.mainAgentRolePromptBlock()
	if !strings.Contains(got, "Write the plan document with the visible file tools available in this role.") {
		t.Fatalf("planner prompt with apply_patch should allow creating the plan document, got %q", got)
	}
	if strings.Contains(got, "This role cannot create a new plan document") ||
		strings.Contains(got, "If this role cannot write the plan file") {
		t.Fatalf("planner prompt with apply_patch must not claim plan creation is unavailable, got %q", got)
	}

	// edit can revise an existing plan but cannot create a new one.
	a = &MainAgent{
		tools: tools.NewRegistry(),
		activeConfig: &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetPlanning, Permission: parsePermissionNode(t, `
"*": deny
edit: allow
question: allow
`)},
	}
	a.tools.Register(tools.EditTool{})
	a.tools.Register(testQuestionTool())
	a.rebuildRuleset()
	got = a.mainAgentRolePromptBlock()
	for _, want := range []string{
		"This role cannot create a new plan document, but it can revise an existing plan file with `edit`",
		"when a new plan document is required, explain the limitation and use `question` to ask the user to adjust permissions, scope, or approach.",
		"When the user asks to revise an existing plan, revise that file instead of creating a duplicate plan document.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("planner prompt with edit should include %q, got %q", want, got)
		}
	}
	if strings.Contains(got, "Write the plan document with the visible file tools available in this role.") ||
		strings.Contains(got, "If this role cannot write the plan file") {
		t.Fatalf("planner prompt with edit should distinguish revision from creation, got %q", got)
	}
}

func TestMainAgentRolePromptBlock_PlanningPresetDecidesInsteadOfRoleName(t *testing.T) {
	const planningMarker = "Save the plan document under .chord/plans/ as YYYYMMDD-<slug>.md"

	// A custom role name reuses the block by declaring the preset,
	// which is the whole point of keying on capability rather than on name.
	a := &MainAgent{}
	a.activeConfig = &config.AgentConfig{Name: "architect", PromptPreset: config.PromptPresetPlanning}
	if got := a.mainAgentRolePromptBlock(); !strings.Contains(got, planningMarker) {
		t.Fatalf("architect role with planning preset missing planning block, got %q", got)
	}

	// A role named planner can decline the block.
	a.activeConfig = &config.AgentConfig{Name: "planner", PromptPreset: config.PromptPresetNone}
	if got := a.mainAgentRolePromptBlock(); got != "" {
		t.Fatalf("planner role with prompt_preset none should emit no block, got %q", got)
	}

	// The name alone selects nothing: a role named planner with no preset gets
	// no block.
	a.activeConfig = &config.AgentConfig{Name: "planner"}
	if got := a.mainAgentRolePromptBlock(); got != "" {
		t.Fatalf("planner role without an explicit preset must not get the planning block by name, got %q", got)
	}
}

func TestMainAgentRolePromptBlock_PromptAppendLayersOnTopOfBase(t *testing.T) {
	const planningMarker = "Save the plan document under .chord/plans/ as YYYYMMDD-<slug>.md"
	const extra = "Always cite the ADR number."

	// prompt_append keeps the preset block and adds to it, so the role does not
	// have to own the whole block to add one convention.
	a := &MainAgent{}
	a.activeConfig = &config.AgentConfig{
		Name:         "architect",
		PromptPreset: config.PromptPresetPlanning,
		PromptAppend: extra,
	}
	got := a.mainAgentRolePromptBlock()
	if !strings.Contains(got, planningMarker) {
		t.Fatalf("append must not drop the preset block, got %q", got)
	}
	if !strings.Contains(got, extra) {
		t.Fatalf("append missing %q in %q", extra, got)
	}
	if !strings.HasSuffix(strings.TrimSpace(got), extra) {
		t.Fatalf("append must come last, got %q", got)
	}

	// system_prompt keeps replacing the base; append then applies to it.
	a.activeConfig = &config.AgentConfig{
		Name:         "architect",
		PromptPreset: config.PromptPresetPlanning,
		SystemPrompt: "Custom body.",
		PromptAppend: extra,
	}
	got = a.mainAgentRolePromptBlock()
	if strings.Contains(got, planningMarker) {
		t.Fatalf("system_prompt must still replace the preset block, got %q", got)
	}
	if !strings.Contains(got, "Custom body.") || !strings.Contains(got, extra) {
		t.Fatalf("replaced base plus append expected, got %q", got)
	}

	// Append alone, with no preset and no system_prompt, is the whole block.
	a.activeConfig = &config.AgentConfig{Name: "reviewer", PromptAppend: extra}
	if got := a.mainAgentRolePromptBlock(); got != extra {
		t.Fatalf("append-only role block = %q, want %q", got, extra)
	}
}
