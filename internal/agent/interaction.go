package agent

import (
	"context"
	"strings"
	"time"

	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

// agentIDForInteraction returns the walltime/ownership agent for a confirm or
// question flow. Tool execution contexts carry the instance ID ("main-N", and
// subinstance "worker-1"); the sidebar reads walltime under
// identity.MainAgentID ("main"), so the MainAgent instance id is normalized.
// SubAgent contexts keep their instance id so their waits aggregate under the
// task's instance history. A bare turn context (loop-exit Done approval,
// repeated tool-call interception) also falls back to the main agent.
func (a *MainAgent) agentIDForInteraction(ctx context.Context) string {
	id := strings.TrimSpace(tools.AgentIDFromContext(ctx))
	if id == "" || id == a.instanceID {
		return identity.MainAgentID
	}
	return id
}

func (a *MainAgent) agentNameForInteraction(agentID string) string {
	if agentID == identity.MainAgentID || agentID == a.instanceID {
		return a.currentAgentName()
	}
	if worker := a.subs.runtime(agentID); worker != nil {
		return worker.AgentDefName()
	}
	return ""
}

func (a *MainAgent) turnIDForInteraction(ctx context.Context) uint64 {
	if turnID := tools.TurnIDFromContext(ctx); turnID != 0 {
		return turnID
	}
	return a.currentTurnID()
}

// AwaitConfirm emits a confirmation request event, waits for the user's reply,
// and returns the resolved response. Only one confirm flow may be active at a
// time because the TUI supports a single modal dialog.
func (a *MainAgent) AwaitConfirm(ctx context.Context, toolName, argsJSON string, timeout time.Duration, needsApproval []string, alreadyAllowed []string, summary ...string) (ConfirmResponse, error) {
	return a.AwaitConfirmWithRuleContext(ctx, toolName, argsJSON, timeout, needsApproval, alreadyAllowed, nil, nil, summary...)
}

func (a *MainAgent) AwaitForceDenyConfirm(ctx context.Context, toolName, argsJSON string, timeout time.Duration, needsApproval []string, alreadyAllowed []string, summary ...string) (ConfirmResponse, error) {
	return a.awaitConfirm(ctx, toolName, argsJSON, timeout, needsApproval, alreadyAllowed, nil, nil, true, summary...)
}

func (a *MainAgent) AwaitConfirmWithRuleContext(ctx context.Context, toolName, argsJSON string, timeout time.Duration, needsApproval []string, alreadyAllowed []string, needsApprovalRules []permission.Rule, alreadyAllowedRules []permission.Rule, summary ...string) (ConfirmResponse, error) {
	return a.awaitConfirm(ctx, toolName, argsJSON, timeout, needsApproval, alreadyAllowed, needsApprovalRules, alreadyAllowedRules, false, summary...)
}

func (a *MainAgent) awaitConfirm(ctx context.Context, toolName, argsJSON string, timeout time.Duration, needsApproval []string, alreadyAllowed []string, needsApprovalRules []permission.Rule, alreadyAllowedRules []permission.Rule, forceDenyReason bool, summary ...string) (ConfirmResponse, error) {
	resumeProgress := pauseProgressNarration(ctx)
	defer resumeProgress()
	if err := a.interaction.beginConfirmFlow(ctx); err != nil {
		return ConfirmResponse{}, err
	}
	defer a.interaction.endConfirmFlow()

	a.toolWg.Add(1)
	defer a.toolWg.Done()

	ownerID := a.agentIDForInteraction(ctx)
	agentName := a.agentNameForInteraction(ownerID)
	turnID := a.turnIDForInteraction(ctx)
	requestID := makeRequestID()
	ch := a.interaction.registerConfirm(requestID, a.walltime.captureAt(ownerID, agentName, turnID), confirmIdentity{ToolName: toolName, AgentID: ownerID}, ctx)
	defer a.interaction.unregisterConfirm(requestID)

	a.fireHookBackground(ctx, hook.OnWaitConfirm, turnID, map[string]any{
		hook.DataKeyToolName:         toolName,
		"args_json":                  argsJSON,
		"timeout_ms":                 timeout.Milliseconds(),
		"needs_approval":             append([]string(nil), needsApproval...),
		"already_allowed":            append([]string(nil), alreadyAllowed...),
		"needs_approval_rules":       permission.RulePatterns(needsApprovalRules),
		"already_allowed_rules":      permission.RulePatterns(alreadyAllowedRules),
		"needs_approval_rule_items":  append([]permission.Rule(nil), needsApprovalRules...),
		"already_allowed_rule_items": append([]permission.Rule(nil), alreadyAllowedRules...),
	})

	summaryVal := ""
	if len(summary) > 0 {
		summaryVal = summary[0]
	}

	// Rule suggestions in the confirmation UI are derived from this scope, so
	// it must be the scope the call was evaluated against, not whatever scope
	// the receiving agent would resolve now.
	scope, ok := rulePathScopeFromContext(ctx)
	if !ok {
		scope = a.effectivePathScope()
	}

	// Delivery and its delivered mark share the broker's settlement lock, so a
	// turn cancellation either observes this request and reports its resolution
	// before the idle close-out, or the delivery aborts on the cancelled context
	// without a dialog to resolve.
	if err := a.interaction.deliverConfirm(ctx, requestID, func() error {
		return a.emitInteractiveToTUI(ctx, ConfirmRequestEvent{
			ToolName:            toolName,
			ArgsJSON:            argsJSON,
			RequestID:           requestID,
			Timeout:             timeout,
			NeedsApproval:       append([]string(nil), needsApproval...),
			AlreadyAllowed:      append([]string(nil), alreadyAllowed...),
			NeedsApprovalRules:  append([]permission.Rule(nil), needsApprovalRules...),
			AlreadyAllowedRules: append([]permission.Rule(nil), alreadyAllowedRules...),
			DoneReport:          summaryVal,
			ForceDenyReason:     forceDenyReason,
			AgentID:             ownerID,
			PathScope:           scope,
		})
	}); err != nil {
		return ConfirmResponse{}, err
	}
	a.emitToTUI(NotificationEvent{
		Reason:   NotificationReasonUserInputRequired,
		Message:  "Chord: Permission confirmation required",
		WaitKind: NotificationWaitKindPermission,
	})
	resp, outcome, err := a.interaction.awaitConfirm(ctx, requestID, ch, timeout, toolName)
	// The request was delivered, so every consumer must learn it is no longer
	// actionable — an unanswered timeout or cancellation leaves a client with
	// no local countdown holding a stale request whose answer would be a no-op.
	// The exactly-once claim keeps this emission and a turn cancellation's
	// settlement from reporting the same resolution twice; the broker also
	// holds the claim/emission lock until the event is queued, so a cancellation
	// cannot close the turn out ahead of an emission this waiter already claimed.
	a.interaction.emitConfirmResolvedOnce(requestID, func() {
		a.emitToTUI(ConfirmResolvedEvent{RequestID: requestID, ToolName: toolName, AgentID: ownerID, Outcome: outcome})
	})
	return resp, err
}
