package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/textdiff"
	"github.com/keakon/chord/internal/tools"
)

type ToolExecutionResult struct {
	DeliveredFiles     []message.DeliveredFile
	SkillActivation    *skillActivationCandidate
	DirectoryDiscovery *directoryInstructionDiscovery
	// ExecutionStarted records whether the tool body actually entered Execute.
	// Gate admission, hooks and journal writes do not establish this fact.
	ExecutionStarted    bool
	JobOutputReceipt    *tools.JobResultOutboxKey
	ReceiptSessionEpoch uint64
	Result              string
	// Payload is the tool's raw output before any diagnostic note is appended.
	// Only set when toolPayloadIsStructured(toolName): for ordinary free-text
	// output Content already holds everything, so a second copy would just
	// double large results. Keeping it clean is what lets the UI parse the
	// user's actual answer instead of the answer-with-notes the model is shown.
	Payload string
	// Notes are the diagnostic lines appended after the payload for the model,
	// in order. They describe the call, never its output, so they are recorded
	// beside the payload rather than inside it.
	Notes  []string
	Images []message.ContentPart // image/binary parts produced by the tool (ViewImage, MCP image results)
	// ResultRefs are the immutable results the tool stored as session
	// artifacts. They are persisted with the result message so later requests
	// can resolve their artifact ids.
	ResultRefs                []tools.ResultRef
	EffectiveArgsJSON         string
	originalArgsForValidation json.RawMessage
	Audit                     *message.ToolArgsAudit
	LSPReviews                []message.LSPReview
	FileState                 *message.ToolFileState
	Diff                      textdiff.Summary
	PreFilePath               string
	PreContent                string
	PreExisted                bool
	// ExecStartedAt is set by the execution pipeline immediately before the
	// tool's real action runs, after permission confirmation, hooks, and
	// argument validation have all passed. Duration consumers (tool result
	// events, tool card footer, persisted tool_duration_ms) compute elapsed
	// time from this anchor so ask / question / done confirmation waits are
	// never counted as tool execution time.
	ExecStartedAt time.Time
	// walltimeTarget pins tool time to the agent, turn, and session active at
	// ExecStartedAt so delayed results cannot leak into another agent/session.
	walltimeTarget   *walltimeTarget
	speculativeHooks *speculativeToolHooks
}

func (r ToolExecutionResult) recoveryState(err error) string {
	if !r.ExecutionStarted && executiongate.IsPaused(err) {
		return message.ToolRecoveryStateNotStarted
	}
	if _, ok := errors.AsType[*llm.HostedOutcomeUnknownError](err); ok {
		return message.ToolRecoveryStateOutcomeUnknown
	}
	if outcome, ok := tools.ExternalCallOutcomeOf(err); ok && outcome == tools.ExternalCallOutcomeUnknown {
		return message.ToolRecoveryStateOutcomeUnknown
	}
	return ""
}

// ---------------------------------------------------------------------------
// Tool execution
// ---------------------------------------------------------------------------

// executeToolCall runs a single tool invocation with permission checks,
// output truncation.
var errRequiredQuestionDecisions = fmt.Errorf("question decisions must be received and consumed before completion")

func (a *MainAgent) executeToolCall(ctx context.Context, tc message.ToolCall) (ToolExecutionResult, error) {
	if tools.NormalizeName(tc.Name) == tools.NameDone && a.questionCompletionPending.Load() > 0 {
		return ToolExecutionResult{ExecStartedAt: time.Now(), walltimeTarget: a.captureMainWalltimeTarget()}, errRequiredQuestionDecisions
	}
	if intercept, ok := a.maybeInterceptRepeatedToolCall(ctx, tc); ok {
		execResult := ToolExecutionResult{
			EffectiveArgsJSON: string(tc.Args),
			Result:            intercept.toolResult,
			// No tool actually ran: anchor the (near-zero) execution duration at
			// the intercept decision point so the repeated-call confirmation wait
			// is never counted as tool execution time.
			ExecStartedAt:  time.Now(),
			walltimeTarget: a.captureMainWalltimeTarget(),
		}
		return execResult, intercept.confirmErr
	}
	return a.toolExecutionPipeline().execute(ctx, tc)
}

// executeToolCallSpeculative runs a tool without firing hooks,
// or irreversible finalize-only side effects. Results are UI-only until the
// finalized call promotes them through the normal handleToolResult path.
func (a *MainAgent) executeToolCallSpeculative(ctx context.Context, tc message.ToolCall) (ToolExecutionResult, error) {
	return a.toolExecutionPipeline().executeSpeculative(ctx, tc)
}

// bindSpeculativeEntry captures the request binding for one speculative call
// when the call is created, so a queued entry starts in the checkout its
// arguments were written for.
func (a *MainAgent) bindSpeculativeEntry() streamingToolRunFunc {
	pipeline := a.toolExecutionPipeline().directoryAttemptSnapshot()
	return func(ctx context.Context, tc message.ToolCall) (ToolExecutionResult, error) {
		return pipeline.executeSpeculative(ctx, tc)
	}
}

func (a *MainAgent) captureMainWalltimeTarget() *walltimeTarget {
	if a == nil || a.walltime == nil {
		return nil
	}
	return a.walltime.captureAt(identity.MainAgentID, a.currentAgentName(), a.currentTurnID())
}

func (a *MainAgent) toolExecutionPipeline() toolExecutionPipeline {
	sessionDir := a.sessionDir
	projectSessionsDir := a.artifactProjectSessionsDir()
	sessionEpoch := a.currentSessionEpoch()
	visibleToolNames := a.mainVisibleLLMToolNames()
	notifyIssuer, notifyRuntimeID := a.scriptNotifyBinding()
	confirmFn := a.confirmCallback()
	var artifactIDs tools.ArtifactIDMap
	var requestRuleset permission.Ruleset
	var requestPathScope permission.PathScope
	hasRequestBinding := false
	if binding, ok := a.currentTurn().toolRequestBindingSnapshot(); ok {
		sessionDir = binding.sessionDir
		projectSessionsDir = binding.projectSessionsDir
		sessionEpoch = binding.sessionEpoch
		visibleToolNames = binding.visibleToolNames
		artifactIDs = binding.artifactIDs
		requestRuleset = binding.ruleset
		requestPathScope = binding.pathScope
		hasRequestBinding = true
	}
	return toolExecutionPipeline{
		directoryRuntime:        a.directoryInstructions.Load(),
		skillView:               a.skillActivationView(),
		skillSessionEpoch:       a.sessionEpoch,
		executionGate:           a.sessionExecutionGate(),
		agentID:                 a.instanceID,
		journalAgentID:          identity.MainAgentID,
		eventAgentID:            "",
		sessionDir:              sessionDir,
		projectSessionsDir:      projectSessionsDir,
		sessionEpoch:            sessionEpoch,
		requestVisibleToolNames: visibleToolNames,
		requestArtifactIDs:      artifactIDs,
		requestRuleset:          requestRuleset,
		requestPathScope:        requestPathScope,
		hasRequestBinding:       hasRequestBinding,
		registry:                a.tools,
		governor:                a.governor,
		fileTrack:               a.fileTrack,
		fileBackups:             a.fileBackups,
		runtimeStartedAt:        a.runtimeStartedAt,
		eventSender:             a,
		notifyIssuer:            notifyIssuer,
		notifyRuntimeID:         notifyRuntimeID,
		notifySessionEpoch:      sessionEpoch,
		emit:                    a.emitToTUI,
		// MainAgent owns every job; its own instance id both stamps its jobs and
		// lets it reach jobs started by any SubAgent.
		jobAccess:       tools.JobAccess{MainAgentID: a.instanceID},
		guidance:        mainToolOutputGuidance,
		applyPatchRetry: &a.applyPatchRetry,
		currentRuleset: func() permission.Ruleset {
			return a.executionRuleset()
		},
		toolBaseDir:           a.effectiveToolBaseDir(),
		machineStateRoot:      a.ContentRoot(),
		toolBaseDirGeneration: a.workDirState.load().Generation,
		pathScope:             a.effectivePathScope(),
		refreshRulesetAfterRuleIntent: func(toolName string, intent *ConfirmRuleIntent) (permission.Ruleset, []ConfirmRuleIntentResult) {
			results := a.processRuleIntentWithResult(toolName, intent, a.currentAgentName())
			return a.executionRuleset(), results
		},
		isInternalTool:        isInternalControlTool,
		confirm:               confirmFn,
		denyToolAsks:          a.denyToolAsks(),
		currentTurnID:         a.currentTurnID,
		captureWalltimeTarget: a.captureMainWalltimeTarget,
		syncHookGate:          a.syncToolHooksConfigured,
		fireHook:              a.fireHookInDir,
		updatePending: func(call PendingToolCall) {
			if turn := a.currentTurn(); turn != nil {
				turn.updatePendingToolCall(call)
			}
		},
		reservedToolError: func(name string) error {
			if isMainAgentReservedTool(name) {
				return fmt.Errorf("tool %q is reserved for SubAgents and unavailable to MainAgent", name)
			}
			return nil
		},
		// YOLO is not a bypass here: the gate evaluates every call against
		// executionRuleset, which applies the mode's per-decision
		// transformation (see main_yolo.go). The role's capability boundary
		// keeps holding; only in-scope confirmation and call-level friction
		// lifts. SubAgents inherit only yoloDowngradeAsk, preserving their
		// delegated scope (see subAgentBaseRuleset).
		loopExitAuthorized: a.loopExitAuthorized,
		preapprovedPermission: func(callID, name string, args json.RawMessage, cwd string, pctx toolPermissionContext) bool {
			return a.permissionApprovalMatches(callID, name, string(args), cwd, pctx)
		},
		visibleToolNames: a.mainVisibleLLMToolNames,
		liveCapabilityGate: func(tc message.ToolCall) error {
			return a.validateMainSessionCapability(tc, sessionDir, sessionEpoch, visibleToolNames)
		},
		appendToolActivity: func(rec recovery.ToolActivityRecord) error {
			// Tool goroutines outlive a session switch, so the manager is
			// resolved per record rather than captured with the pipeline.
			manager := a.recoveryManager()
			if manager == nil {
				return nil
			}
			return manager.AppendToolActivity(rec)
		},
	}
}

// normalizeDenyReason trims surrounding whitespace in a deny reason while preserving
// the user's full text, including internal newlines, for display and model context.
func normalizeDenyReason(reason string) string {
	reason = strings.TrimSpace(reason)
	return reason
}

// workDir returns the checkout the agent's tools and shell commands run in.
// It is the single runtime source for tool path resolution: worktree switches
// publish the active checkout into workDirState, and cachedWorkDir only holds
// the directory the session started in. Production only writes cachedWorkDir
// in the constructor, but the async git status fetch reads it while tests pin
// it, so the read goes through promptMetaMu like every other prompt-meta field.
func (a *MainAgent) workDir() string {
	if a == nil {
		return ""
	}
	a.promptMetaMu.RLock()
	defer a.promptMetaMu.RUnlock()
	return a.workDirLocked()
}

// workDirLocked is workDir for callers that already hold promptMetaMu. It must
// not take the lock again: a nested RLock deadlocks once a writer queues.
func (a *MainAgent) workDirLocked() string {
	if dir := strings.TrimSpace(a.workDirState.load().Path); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(a.cachedWorkDir); dir != "" {
		return dir
	}
	return a.contentRoot
}

// effectiveToolBaseDir resolves the base directory tools execute against,
// matching toolExecutionPipeline.effectiveToolBaseDir without constructing the
// pipeline (some per-result paths only need the directory).
func (a *MainAgent) effectiveToolBaseDir() string {
	return a.workDir()
}
