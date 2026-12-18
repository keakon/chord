package agent

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/keakon/chord/internal/recovery"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// SwitchRole switches the MainAgent to the named role and emits RoleChangedEvent.
// It is the single entry point shared by the TUI and the headless control plane,
// the target must be an internal main-mode agent definition.
// RoleChangedEvent is emitted only after a successful switch.
// SwitchRole is goroutine-safe: the switch runs synchronously on the caller's
// goroutine, then RoleChangedEvent is posted to the TUI output channel and
// consumed asynchronously by the TUI/headless event loop.
func (a *MainAgent) SwitchRole(role string) error {
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return err
	}
	defer finish()
	if err := a.switchRole(role, false); err != nil {
		log.Warnf("SwitchRole failed role=%v error=%v", role, err)
		return err
	}
	a.emitToTUI(RoleChangedEvent{Role: role})
	return nil
}

// AvailableRoles returns the ordered list of roles the user can cycle through.
// Only main-mode agents are included; subagent-only configs
// are excluded. builder is always first; planner second (if present); custom
// roles after that are sorted alphabetically for deterministic Tab cycling.
func (a *MainAgent) AvailableRoles() []string {
	if a.agentConfigs == nil {
		return []string{"builder"}
	}
	names := make([]string, 0, len(a.agentConfigs))
	for _, name := range []string{"builder", "planner"} {
		if cfg, ok := a.agentConfigs[name]; ok && cfg != nil && !cfg.IsSubAgent() && !cfg.IsExternalBackend() {
			names = append(names, name)
		}
	}
	custom := make([]string, 0, len(a.agentConfigs))
	for name, cfg := range a.agentConfigs {
		if name == "builder" || name == "planner" || cfg == nil || cfg.IsSubAgent() || cfg.IsExternalBackend() {
			continue
		}
		custom = append(custom, name)
	}
	sort.Strings(custom)
	names = append(names, custom...)
	return names
}

// AvailableAgents returns the names of agent roles available for Handoff selection.
// Only main-mode agents are eligible, and the current
// active role is excluded so planner cannot hand off to itself. The result may
// be empty when the active role is the only configured main-mode agent: handing
// off to the current role is never offered. Non-builder roles are sorted
// alphabetically for deterministic selection order.
func (a *MainAgent) AvailableAgents() []string {
	if a.agentConfigs == nil {
		return []string{"builder"}
	}

	activeName := ""
	if cfg := a.currentActiveConfig(); cfg != nil {
		activeName = cfg.Name
	}

	names := make([]string, 0, len(a.agentConfigs))
	if cfg, ok := a.agentConfigs["builder"]; ok && cfg != nil && !cfg.IsSubAgent() && !cfg.IsExternalBackend() && cfg.Name != activeName {
		names = append(names, "builder")
	}
	others := make([]string, 0, len(a.agentConfigs))
	for name, cfg := range a.agentConfigs {
		if name == "builder" || cfg == nil {
			continue
		}
		if cfg.IsSubAgent() || cfg.IsExternalBackend() || name == activeName {
			continue
		}
		others = append(others, name)
	}
	sort.Strings(others)
	names = append(names, others...)
	return names
}

// validHandoffTarget reports whether name names an eligible plan-execution
// role: configured, main-mode, and different from the active role. It is the
// single gate shared by the TUI selector and external callers so an invalid or
// self-targeted handoff can never be marked as executed.
func (a *MainAgent) validHandoffTarget(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	return slices.Contains(a.AvailableAgents(), name)
}

type HandoffAgentOption struct {
	Name             string   `json:"name"`
	Default          bool     `json:"default"`
	ModelPools       []string `json:"model_pools,omitempty"`
	CurrentModelPool string   `json:"current_model_pool,omitempty"`
}

// HandoffAgentOptions returns the agents available for plan handoff with their
// selectable model pools and effective current pool. The list may be empty
// when the active role is the only main-mode agent; callers must not invent a
// fallback target.
func (a *MainAgent) HandoffAgentOptions() []HandoffAgentOption {
	names := a.AvailableAgents()
	options := make([]HandoffAgentOption, 0, len(names))
	for _, name := range names {
		cfg := a.agentConfigs[name]
		opt := HandoffAgentOption{Name: name, Default: name == "builder"}
		if cfg != nil {
			opt.ModelPools = cfg.PoolNames()
			if a.modelPoolPolicy != nil {
				opt.CurrentModelPool = a.modelPoolPolicy.EffectivePool(name, cfg)
			}
		}
		options = append(options, opt)
	}
	return options
}

// CurrentRole returns the active role name. Goroutine-safe.
func (a *MainAgent) CurrentRole() string {
	if cfg := a.currentActiveConfig(); cfg != nil {
		return cfg.Name
	}
	return "builder"
}

// handleRoleCommand processes the /role slash command. It is the keyboard
// counterpart of the headless role list/set commands and runs on the main
// agent's event loop (see IsTUILocalOnlySlashCommand).
//   - "/role": emits RoleSelectEvent so the TUI opens the role selector overlay.
//   - "/role status": prints the current role and the ordered available roles.
//   - "/role <name>": switches to the named main-mode role.
//
// busy reports whether an active turn is in flight; when true the handler skips
// setIdleAndDrainPending, matching the other local-only handlers.
func (a *MainAgent) handleRoleCommand(content string, busy bool) {
	arg := strings.TrimSpace(strings.TrimPrefix(content, "/role"))
	switch {
	case arg == "":
		a.emitToTUI(RoleSelectEvent{})
	case arg == "status":
		a.emitToTUI(InfoEvent{Message: a.RoleStatusText()})
	default:
		a.switchRoleByName(arg)
	}
	if !busy {
		a.setIdleAndDrainPending()
	}
}

// RoleStatusText formats the current role and the ordered available roles for
// the TUI's NOTICE card. The card renders Markdown, so each role is a list item:
// indented plain text would reflow into a single paragraph. Headless consumers
// receive the same Markdown text verbatim in the JSON `status` field.
func (a *MainAgent) RoleStatusText() string {
	current := a.CurrentRole()
	var b strings.Builder
	fmt.Fprintf(&b, "Current role: %s\n", current)
	b.WriteString("\nAvailable roles:\n")
	for _, name := range a.AvailableRoles() {
		if name == current {
			fmt.Fprintf(&b, "- %s (current)\n", name)
		} else {
			fmt.Fprintf(&b, "- %s\n", name)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// switchRoleByName switches to the named role with user-facing feedback.
// Switching to the already-active role is a no-op with an info toast; failures
// (unknown name, SubAgent-only config) surface as an error toast. This mirrors
// the TUI role-switch handler while remaining callable from headless send.
func (a *MainAgent) switchRoleByName(name string) {
	from := a.CurrentRole()
	if name == from {
		a.emitToTUI(ToastEvent{Message: "already the active role: " + name, Level: "info"})
		return
	}
	if err := a.SwitchRole(name); err != nil {
		a.emitToTUI(ToastEvent{Message: err.Error(), Level: "error"})
		return
	}
	a.emitToTUI(ToastEvent{Message: fmt.Sprintf("role: %s → %s", from, name), Level: "info"})
}

// ContentRoot returns the root the project content and machine state are
// anchored to (the main worktree root for a linked worktree).
func (a *MainAgent) ContentRoot() string {
	return strings.TrimSpace(a.contentRoot)
}

// WorkDir returns the checkout the agent's tools and shell commands run in.
func (a *MainAgent) WorkDir() string {
	return a.effectiveToolBaseDir()
}

func (a *MainAgent) LoopKeepsMainBusy() bool {
	return a.loopKeepsMainBusy()
}

func (a *MainAgent) CurrentLoopState() LoopState {
	if !a.loopState.Enabled {
		return ""
	}
	return a.loopState.State
}

func (a *MainAgent) CurrentLoopTarget() string {
	if !a.loopState.Enabled {
		return ""
	}
	return a.loopState.Target
}

func (a *MainAgent) CurrentLoopIteration() int {
	if !a.loopState.Enabled {
		return 0
	}
	return a.loopState.Iteration
}

func (a *MainAgent) CurrentLoopMaxIterations() int {
	if !a.loopState.Enabled {
		return 0
	}
	return a.loopState.MaxIterations
}

// CanUseLoopMode reports whether the TUI should offer loop mode for this role.
// Like canUseLoopMode it asks whether done could be mounted, not whether it is
// mounted right now — done only joins the tool surface once a loop is running.
func (a *MainAgent) CanUseLoopMode() bool {
	return a.doneToolPermitted()
}

func (a *MainAgent) emitLoopStateChanged() {
	a.emitToTUI(LoopStateChangedEvent{})
}

func (a *MainAgent) appendLoopNoticeMessage(title, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	// loop_notice persists a synthetic user message and is therefore reserved
	// for runtime continuations after terminal assistant stops that had no tool
	// calls (including the coordination reminder for an idle session whose
	// workers wait on main), or for explicit user-triggered loop entry (/loop
	// on). Tool-call turns must continue via tool results plus
	// pendingLoopContinuation overlays instead of injecting another user
	// message.
	msg := message.Message{Role: "user", Content: title + "\n\n" + text, Kind: message.KindLoopNotice}
	a.ctxMgr.Append(msg)
	a.persistAsync(identity.MainAgentID, msg)
}

func (a *MainAgent) emitLoopContinuationNote(note *LoopContinuationNote) {
	if note == nil {
		return
	}
	a.appendLoopNoticeMessage(note.Title, note.Text)
	a.emitToTUI(LoopNoticeEvent{Title: note.Title, Text: note.Text, DedupKey: note.DedupKey})
}

// loopCompletionRequirementLines is the loop's exit contract. The open TODO
// items and active subagents it refers to are listed once, above it, by the
// note that embeds it; the report format lives in the done tool description
// and the general closure rules in the system prompt's Response Closure.
func (a *MainAgent) loopCompletionRequirementLines() []string {
	lines := []string{
		"- All requested work is finished",
		"- Required verification is completed, or explicitly reported as not run. If verification cannot be run, state why in the final report.",
		"- Producing a summary or reaching a natural stopping point does not by itself mean the work is complete",
		"- If the task is truly blocked, end your reply with <blocked>category: reason</blocked> (category is one of " + strings.Join(loopBlockerCategories, ", ") + "); the loop then stops as blocked",
		a.loopCompletionDecisionRequirementLine(),
	}
	if a.hasActiveSubAgents() {
		lines = append(lines, "- No active subagents remain: every active subagent has finished")
	}
	if a.hasOpenTodos() {
		todoWrite := toolPromptName(tools.NameTodoWrite)
		if a.hasTodoWriteAccess() {
			lines = append(lines, "- No open TODO items remain: mark every open item completed or cancelled with "+todoWrite+" before finishing")
		} else {
			lines = append(lines, "- Open TODO items remain, but "+todoWrite+" is not available in this role; finish the remaining work they describe")
		}
	}
	return lines
}

// loopBudgetMeaning states what one interception counts. Both notices that
// show the budget share the sentence so the wording cannot drift apart.
const loopBudgetMeaning = "each automatic rejection of `done` or of a repeated tool call uses one; once none remain, the next one waits for the user's decision."

// loopBudgetLines states the automatic Done interception budget and what it
// means, so the counter is not an unexplained number. used is the count
// already spent. The near-exhaustion warning lives in the continuation note's
// instruction section (buildLoopContinuationNote), which is the only place that
// can word it as advice next to the rest of the loop instructions; stating it
// here too printed two near-identical warnings in one note.
func (a *MainAgent) loopBudgetLines(used int) []string {
	maxIter := a.loopState.MaxIterations
	if maxIter <= 0 {
		return []string{fmt.Sprintf("Automatic Done interceptions %d (unlimited).", used)}
	}
	remaining := max(maxIter-used, 0)
	return []string{fmt.Sprintf("Automatic Done interceptions %d of %d (%d remaining): %s", used, maxIter, remaining, loopBudgetMeaning)}
}

// loopStateListSections lists the open TODO items and active subagents once,
// for the completion requirements below them to refer to.
func (a *MainAgent) loopStateListSections() []string {
	var sections []string
	if todoLines := a.openTodoContinuationLines(); len(todoLines) > 0 {
		sections = append(sections, "", "Open TODO items:", strings.Join(todoLines, "\n"))
	}
	if subLines := a.activeSubAgentContinuationLines(); len(subLines) > 0 {
		sections = append(sections, "", "Active subagents:", strings.Join(subLines, "\n"))
	}
	return sections
}

func (a *MainAgent) sendLoopAnchorFromCommand(target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	sections := []string{
		"Target:",
		"- " + target,
	}
	if a.loopState.MaxIterations > 0 {
		// loopBudgetLines(0) renders the same "N of M (R remaining)" shape the
		// continuation note uses, with nothing spent yet, so the anchor and the
		// note cannot disagree about what the counter means.
		sections = append(sections, a.loopBudgetLines(0)...)
	} else {
		sections = append(sections, "Automatic Done interceptions: unlimited")
	}
	sections = append(sections, a.loopStateListSections()...)
	sections = append(sections,
		"",
		"Completion requirements:",
		strings.Join(a.loopCompletionRequirementLines(), "\n"),
	)
	noticeText := strings.Join(sections, "\n")
	a.appendLoopNoticeMessage("LOOP", noticeText)
	a.emitToTUI(LoopNoticeEvent{
		Title:    "LOOP",
		Text:     noticeText,
		DedupKey: "loop-start:" + target,
	})
	if a.turn != nil {
		a.pendingUserMessages = enqueuePendingUserMessage(a.pendingUserMessages, pendingUserMessage{Content: target, FromUser: true})
		return
	}
	a.newTurn(a.newDeliveryWork(recovery.DeliveryWorkUser))
	turnID := a.turn.ID
	turnCtx := a.turn.Ctx
	userMsg := message.Message{Role: "user", Content: target}
	a.recordCommittedUserMessage(userMsg)
	a.beginMainLLMAfterPreparation(turnCtx, turnID, "")
}

func (a *MainAgent) EnableLoopMode(target string) {
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}
	defer finish()
	a.loopReductionMu.Lock()
	a.loopState.enableWithTarget(target)
	if !a.loopState.MaxIterationsSet && a.loopState.MaxIterations == 0 {
		a.loopState.MaxIterations = 10
	}
	if a.loopState.State == "" || a.loopState.State == LoopStateIdle || a.loopState.State == LoopStateCompleted || a.loopState.State == LoopStateBlocked || a.loopState.State == LoopStateBudgetExhausted {
		a.loopState.State = LoopStateExecuting
	}
	maxIterations := a.loopState.MaxIterations
	maxIterationsSet := a.loopState.MaxIterationsSet
	a.loopReductionMu.Unlock()

	// done lives on the tool surface only while a loop is active, so entering
	// one has to mount it before the next request goes out.
	a.mountDoneForLoopEntry()

	a.emitLoopStateChanged()
	msg := fmt.Sprintf("Loop enabled. Automatic Done interceptions: %d.", maxIterations)
	if maxIterationsSet && maxIterations == 0 {
		msg = "Loop enabled. Automatic Done interceptions: unlimited."
	}
	a.emitToTUI(InfoEvent{Message: msg})
}

func (a *MainAgent) DisableLoopMode() {
	a.clearLoopDoneLateMount()
	a.loopReductionMu.Lock()
	a.loopState.disable()
	a.pendingLoopContinuation = nil
	a.loopReductionMu.Unlock()
	// Leaving the loop takes done back off the surface, so a non-loop session
	// stops paying for a tool it must not call. The rebuild is skipped when
	// done was never mounted (late mount already cleared above, or a role that
	// cannot use it at all), so an ordinary /loop off on a cache-friendly
	// provider costs nothing.
	if a.doneOnFrozenToolSurface() {
		a.markRuntimeSurfaceDirty()
	}
	a.emitLoopStateChanged()
	a.emitToTUI(InfoEvent{Message: "Loop disabled."})
}

// CurrentRoleConfig returns the active role configuration. The returned
// config must be treated as read-only by callers.
func (a *MainAgent) CurrentRoleConfig() *config.AgentConfig {
	return a.currentActiveConfig()
}

// CurrentRoleModelRefs returns the effective model chain for the active role,
// resolved through the model pool policy. Entries preserve the original
// AgentConfig.Models strings, including any inline @variant suffixes. A
// nil/empty slice means "use global default model only" (auto mode).
func (a *MainAgent) CurrentRoleModelRefs() []string {
	return a.modelRefsForRole(a.currentActiveConfig())
}

// modelRefsForRole returns the effective model chain cfg defines, resolved
// through the model pool policy exactly like CurrentRoleModelRefs but for an
// arbitrary (not necessarily active) role config.
func (a *MainAgent) modelRefsForRole(cfg *config.AgentConfig) []string {
	if cfg == nil || len(cfg.Models) == 0 {
		return nil
	}
	if a.modelPoolPolicy != nil {
		return a.modelPoolPolicy.EffectiveModels(cfg.Name, cfg)
	}
	firstPool := cfg.PoolNames()[0]
	if refs := cfg.PoolModels(firstPool); len(refs) > 0 {
		return refs
	}
	return nil
}

// roleModelPoolSource returns the model chain and default variant a client
// being prepared for cfg should carry as its fallback pool. It is resolved
// from cfg itself so a role switch prepares the target role's pool before that
// role becomes active. nil cfg yields an empty snapshot (no pool to attach).
func (a *MainAgent) roleModelPoolSource(cfg *config.AgentConfig) (refs []string, variant string) {
	if cfg == nil {
		return nil, ""
	}
	return a.modelRefsForRole(cfg), strings.TrimSpace(cfg.Variant)
}
