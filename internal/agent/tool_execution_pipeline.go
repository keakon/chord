package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent/agentdiff"
	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/filelock"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

const (
	mainToolOutputGuidance = tooloutput.ArtifactReadGuidance
	subToolOutputGuidance  = tooloutput.ArtifactReadGuidance
)

type toolExecutionPipeline struct {
	syncHookGate            func() bool
	directoryRuntime        *directoryInstructionRuntime
	directoryRequest        *directoryInstructionRequest
	skillView               skillActivationView
	skillSessionEpoch       uint64
	executionGate           *executiongate.Gate
	agentID                 string
	journalAgentID          string
	eventAgentID            string
	taskID                  string
	taskAttempt             uint64
	sessionDir              string
	projectSessionsDir      string
	sessionEpoch            uint64
	requestVisibleToolNames map[string]struct{}
	requestArtifactIDs      tools.ArtifactIDMap
	requestRuleset          permission.Ruleset
	requestPathScope        permission.PathScope
	hasRequestBinding       bool
	registry                *tools.Registry
	governor                *resourceGovernor
	fileTrack               *filelock.FileTracker
	fileBackups             *fileBackupManager
	runtimeStartedAt        time.Time // runtime start; drift warnings omit mtimes predating it
	eventSender             tools.EventSender
	notifyIssuer            notify.Issuer
	notifyRuntimeID         string
	notifySessionEpoch      uint64
	emit                    func(AgentEvent)
	jobAccess               tools.JobAccess
	guidance                string
	logPrefix               string
	toolBaseDir             string
	// machineStateRoot is the repository content root (the main worktree).
	// Empty leaves every call on toolBaseDir.
	machineStateRoot string
	// callBaseDir overrides toolBaseDir for one call that targets only chord
	// machine state; see withMachineStateBaseDir.
	callBaseDir string
	// toolBaseDirGeneration is the binding generation toolBaseDir was captured
	// from. The started journal records it with the directory so a crash replay
	// can tell which checkout a call's relative paths belong to.
	toolBaseDirGeneration uint64
	applyPatchRetry       *applyPatchRetryGuard

	currentRuleset                func() permission.Ruleset
	refreshRulesetAfterRuleIntent func(toolName string, intent *ConfirmRuleIntent) (permission.Ruleset, []ConfirmRuleIntentResult)
	isInternalTool                func(string) bool
	confirm                       ConfirmFunc
	denyToolAsks                  bool
	currentTurnID                 func() uint64
	fireHook                      func(context.Context, string, uint64, string, map[string]any) (*hook.Result, error)
	updatePending                 func(PendingToolCall)
	reservedToolError             func(string) error
	// yoloDowngradeAsk reports whether an ask decision relaxes to an implicit
	// allow because the parent agent's YOLO mode is on. Only SubAgents install
	// it: they evaluate the configured ruleset and inherit just the ask→allow
	// downgrade. The main agent instead evaluates executionRuleset, whose YOLO
	// transformation already lifts ask decisions before they reach this
	// branch, so its pipeline leaves this nil. Deny never reaches the ask
	// branch; done returns before it and compact_context reports false so its
	// explicit ask rules still confirm. nil keeps every ask confirming.
	yoloDowngradeAsk func(string) bool
	// loopExitAuthorized reports whether loop mode is active, which authorizes
	// done against wildcard-only rules. nil means "not a loop-capable agent"
	// (SubAgents), so done keeps plain wildcard semantics there.
	loopExitAuthorized func() bool
	// preapprovedPermission consults a per-turn cache of non-interactive allow
	// decisions recorded by the speculative-reuse prefilter. It re-checks every
	// evaluation input (args, ruleset identity, cwd, pctx) before reusing the
	// recorded allow; true skips the re-evaluation in applyPermission.
	preapprovedPermission func(callID, name string, args json.RawMessage, cwd string, pctx toolPermissionContext) bool
	// pathScope is the policy-root half of the path scope, captured when the
	// pipeline was built. effectivePathScope fills in the base dir from this
	// pipeline's own binding, so the permission rules a call is evaluated
	// against never mix the checkout it was dispatched in with a later switch.
	imageAccessGuard      tools.ImageAccessGuard
	pathScope             permission.PathScope
	visibleToolNames      func() map[string]struct{}
	liveCapabilityGate    func(message.ToolCall) error
	appendToolActivity    func(recovery.ToolActivityRecord) error
	captureWalltimeTarget func() *walltimeTarget
}

func (p toolExecutionPipeline) validateLiveCapability(tc message.ToolCall) error {
	if p.liveCapabilityGate == nil {
		return nil
	}
	return p.liveCapabilityGate(tc)
}

// shellCallArguments describes a Shell call the way every caller in this
// package needs to reason about it: what it runs and where. Decoding happens
// here alone so the permission/tool-card argument summary and the rest of the
// agent agree about what a given Shell call is.
type shellCallArguments struct {
	Command string `json:"command"`
	Workdir string `json:"workdir,omitempty"`
}

func decodeShellCallArguments(args json.RawMessage) (shellCallArguments, error) {
	var parsed shellCallArguments
	if err := json.Unmarshal(llm.UnwrapToolArgs(args), &parsed); err != nil {
		return shellCallArguments{}, err
	}
	parsed.Command = strings.TrimSpace(parsed.Command)
	parsed.Workdir = strings.TrimSpace(parsed.Workdir)
	return parsed, nil
}

func (p toolExecutionPipeline) effectiveToolBaseDir() string {
	if dir := strings.TrimSpace(p.callBaseDir); dir != "" {
		return dir
	}
	return strings.TrimSpace(p.toolBaseDir)
}

// withMachineStateBaseDir rebinds one call to the content root when it targets
// only chord machine state (plans, notes, memory, docs, worktrees, MEMORY.md).
// Those directories are machine state, not checkout content: a worktree
// checkout never contains them, so resolving them against the session working
// directory writes a plan into a checkout that `worktree remove` deletes.
//
// Rebinding the whole call — rather than each path inside the tools — keeps the
// permission scope, the tracked file lock, the pre-write capture and the tool
// itself on one path. It is idempotent (always recomputed from toolBaseDir) and
// a no-op for calls that mix machine state with checkout content, which keeps
// unclassifiable calls on the ordinary base directory.
func (p toolExecutionPipeline) withMachineStateBaseDir(tc message.ToolCall) toolExecutionPipeline {
	bindingDir := strings.TrimSpace(p.toolBaseDir)
	root := strings.TrimSpace(p.machineStateRoot)
	p.callBaseDir = ""
	if root == "" || root == bindingDir {
		return p
	}
	if tools.MachineStateTargetsInDir(tc.Name, tc.Args, bindingDir) {
		p.callBaseDir = root
	}
	return p
}

// executeToolForCall runs one tool call anchored to the pipeline's snapshot of
// the working directory. The registry holds one shared instance per session,
// registered with the directory the session started in, so the base dir is
// applied per request instead of by mutating that shared instance: a worktree
// switch takes effect for the calls that bind the new snapshot and never
// half-updates a call already in flight.
func (p toolExecutionPipeline) executeToolForCall(ctx context.Context, tc message.ToolCall, execResult *ToolExecutionResult) (string, error) {
	tool, err := p.boundToolForCall(tc)
	if err != nil {
		return "", err
	}
	args := llm.UnwrapToolArgs(tc.Args)
	if question, ok := tool.(*tools.QuestionTool); ok && p.agentID != identity.MainAgentID && !strings.HasPrefix(p.agentID, "main-") {
		tool = question.Synchronous()
	}
	execResult.ExecutionStarted = true
	ctx = tools.WithToolCallID(ctx, tc.ID)
	if tools.NormalizeName(tc.Name) == tools.NameJobOutput && execResult != nil {
		var receipt *tools.JobResultOutboxKey
		ctx = tools.WithJobOutputReceiptSink(ctx, func(key tools.JobResultOutboxKey) {
			candidate := key
			receipt = &candidate
		})
		result, err := tool.Execute(ctx, args)
		execResult.JobOutputReceipt = receipt
		execResult.ReceiptSessionEpoch = p.skillSessionEpoch
		return result, err
	}
	return tool.Execute(ctx, args)
}

// boundToolForCall is shared by batching, leases and execution. Rebinding
// returns a per-call instance and never mutates the registry's shared tools.
func (p toolExecutionPipeline) boundToolForCall(tc message.ToolCall) (tools.Tool, error) {
	if p.registry == nil {
		return nil, fmt.Errorf("tool not found: %s", tc.Name)
	}
	tool, ok := p.registry.Get(tc.Name)
	if !ok {
		return nil, fmt.Errorf("tool not found: %s", tc.Name)
	}
	p = p.withMachineStateBaseDir(tc)
	if baseDir := p.effectiveToolBaseDir(); baseDir != "" {
		if anchored, ok := tool.(tools.BaseDirTool); ok {
			tool = anchored.WithBaseDir(baseDir)
		}
	}
	return tool, nil
}

func (p toolExecutionPipeline) concurrencyPolicyForCall(tc message.ToolCall) tools.ConcurrencyPolicy {
	tool, _ := p.boundToolForCall(tc)
	return tools.PolicyForInstance(tool, tc.Name, llm.UnwrapToolArgs(tc.Args))
}

// effectivePathScope resolves the policy-root scope for a path-taking tool.
// The roots are the snapshot captured when this pipeline was built; the Cwd is
// this pipeline's base dir, so a call keeps the checkout it was dispatched in
// even when the agent switches while the call is still in flight.
func (p toolExecutionPipeline) effectivePathScope() permission.PathScope {
	scope := p.pathScope
	scope.Cwd = p.effectiveToolBaseDir()
	return scope
}

// withWebFetchAuthorizer installs the redirect re-check on a WebFetch call's
// context: every hop re-runs the live ruleset so a redirect cannot reach a
// host the pre-fetch decision never approved. It evaluates the same ruleset
// the pre-fetch check used — the main agent's executionRuleset (whose YOLO
// transformation already lifted ask decisions and in-scope call-level limits)
// or the SubAgent's configured ruleset — and installs nothing when that
// ruleset is absent, matching the pre-fetch check that would also have been
// skipped. An unmatched host or a surviving deny rejects the hop.
func (p toolExecutionPipeline) withWebFetchAuthorizer(ctx context.Context) context.Context {
	if p.currentRuleset == nil {
		return ctx
	}
	if len(p.currentRuleset()) == 0 {
		return ctx
	}
	return tools.WithWebFetchAuthorizer(ctx, func(rawURL string) error {
		match := p.currentRuleset().EvaluateWebFetch(rawURL)
		switch {
		case match.Found && match.Rule.Action == permission.ActionAllow:
			return nil
		case match.Found && match.Rule.Action == permission.ActionAsk && p.yoloDowngradeAsk != nil && p.yoloDowngradeAsk(tools.NameWebFetch):
			// SubAgent inheritance: an ask relaxes while the parent's YOLO is
			// on. The main agent reaches allow through the executionRuleset
			// transformation instead, so this branch stays nil there.
			return nil
		default:
			return fmt.Errorf("redirect to %q not allowed by WebFetch permission rules", rawURL)
		}
	})
}

// toolActivityJournalRequired reports whether a finalized tool call needs a
// started journal record before execution. It skips calls in the read-only
// concurrency class, except for shell: every shell invocation is journaled
// even when the read-only classifier admits it, so a crash can never replay
// a misclassified write as not_started ("safe to retry"). TodoWrite is
// journaled on the normal path, while its side-effect-free speculative
// preview is journaled only when promoted.
//
// A read-only tool that consumes state (see tools.IsConsumingRead) still needs a
// record: re-running it after a crash would report success while returning
// nothing, so the journal keeps that retry classified outcome_unknown instead of
// "never started, safe to retry".
func toolActivityJournalRequired(registry *tools.Registry, tc message.ToolCall) bool {
	name := tools.NormalizeName(tc.Name)
	if tools.IsConsumingRead(name) {
		return true
	}
	if name == tools.NameShell {
		return true
	}
	return tools.ConcurrencyClassForTool(registry, name, llm.UnwrapToolArgs(tc.Args)) != tools.ToolConcurrencyClassReadOnly
}

// recordToolActivityStarted appends a started journal record for non-read-only
// calls right before their execution body runs so a crash afterwards can be
// distinguished from "never started" during restore. Read-only calls are
// skipped (safe to re-run). A failed append aborts execution: running a
// mutation without the record would let restore classify it as not_started
// ("safe to retry") after its side effects already hit disk.
func (p toolExecutionPipeline) recordToolActivityStarted(tc message.ToolCall) error {
	if p.appendToolActivity == nil || !toolActivityJournalRequired(p.registry, tc) {
		return nil
	}
	turnID := uint64(0)
	if p.currentTurnID != nil {
		turnID = p.currentTurnID()
	}
	rec := recovery.ToolActivityRecord{
		CallID:            tc.ID,
		AgentID:           p.toolActivityAgentID(),
		TurnID:            turnID,
		Tool:              tc.Name,
		State:             recovery.ToolActivityStateStarted,
		WorkDir:           p.effectiveToolBaseDir(),
		WorkDirGeneration: p.toolBaseDirGeneration,
		TS:                time.Now().UnixNano(),
	}
	if err := p.appendToolActivity(rec); err != nil {
		log.Warnf("tool-activity journal append failed agent=%v call_id=%v error=%v", p.toolActivityAgentID(), tc.ID, err)
		return fmt.Errorf("tool %q not executed: failed to record started state before execution: %w", tc.Name, err)
	}
	return nil
}

// validateToolCallArgs runs every argument check a tool call must pass before
// it executes. Malformed or empty arguments get their own truncation guidance;
// otherwise the schema check strips fields the tool does not recognize instead
// of rejecting the call, so a call whose required and known parameters are
// correct still runs when the model hallucinates an extra field. Duplicate
// object keys use JSON's last-value-wins semantics, with every shadowed value
// recorded alongside stripped fields for model and UI feedback.
//
// This runs after permission edits and hooks so arguments introduced by the
// user or a hook are held to the same contract as the model's, and it updates
// the effective arguments so downstream consumers see the parameters that
// actually ran. OriginalArgsJSON keeps meaning "what the model asked for before
// an upstream edit": sanitization never touches it and never flips
// UserModified. Values removed from a successful call are recorded in
// IgnoredArgs; fields that prevent validation are recorded in InvalidArgs.
func (p toolExecutionPipeline) validateToolCallArgs(tc *message.ToolCall, execResult *ToolExecutionResult) ([]message.IgnoredToolArg, []message.InvalidToolArg, error) {
	if err := guardAbnormalToolArgs(p.registry, *tc, p.logPrefix, p.agentID); err != nil {
		return nil, nil, err
	}
	if p.registry == nil {
		return nil, nil, nil
	}
	tool, ok := p.registry.Get(tc.Name)
	if !ok {
		return nil, nil, nil
	}
	original := tc.Args
	if execResult != nil && len(execResult.originalArgsForValidation) > 0 {
		original = execResult.originalArgsForValidation
	}
	sanitized, ignored, invalid, err := tools.SanitizeUnknownArgsWithDiagnostics(tool, llm.UnwrapToolArgs(original))
	if err != nil {
		if execResult != nil && (len(ignored) > 0 || len(invalid) > 0) {
			if execResult.Audit == nil {
				execResult.Audit = &message.ToolArgsAudit{}
			}
			execResult.Audit.IgnoredArgs = slices.Clone(ignored)
			execResult.Audit.InvalidArgs = slices.Clone(invalid)
		}
		return ignored, invalid, err
	}
	if len(ignored) == 0 && len(invalid) == 0 {
		return nil, nil, nil
	}
	if execResult != nil {
		if execResult.Audit == nil {
			execResult.Audit = &message.ToolArgsAudit{}
		}
		if len(ignored) > 0 {
			tc.Args = sanitized
			execResult.EffectiveArgsJSON = string(sanitized)
			execResult.Audit.EffectiveArgsJSON = string(sanitized)
		}
		if len(execResult.originalArgsForValidation) > 0 {
			execResult.Audit = syncAuditEffectiveArgs(execResult.Audit, execResult.originalArgsForValidation, tc.Args)
			execResult.originalArgsForValidation = nil
		}
		execResult.Audit.IgnoredArgs = slices.Clone(ignored)
		execResult.Audit.InvalidArgs = slices.Clone(invalid)
	}
	return ignored, invalid, nil
}

// maxIgnoredArgNotePathRunes caps how much of an ignored argument path is
// surfaced in a tool result, so a pathological parameter name cannot inflate
// the model context; it mirrors the 80-rune preview limit used by
// describeJSONValue in validation errors.
const maxIgnoredArgNotePathRunes = 80

func truncateIgnoredArgPath(path string) string {
	if utf8.RuneCountInString(path) <= maxIgnoredArgNotePathRunes {
		return path
	}
	runes := []rune(path)
	return string(runes[:maxIgnoredArgNotePathRunes]) + "…"
}

// maxIgnoredArgNotePaths caps how many paths one note lists. The note exists so
// the model can correct its next call, and a model that invented dozens of
// fields learns that from the first handful; listing every one would echo an
// entire hallucinated argument object back into the context.
const maxIgnoredArgNotePaths = 20

func joinIgnoredArgPaths(paths []string) string {
	if len(paths) <= maxIgnoredArgNotePaths {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(paths[:maxIgnoredArgNotePaths], ", "), len(paths)-maxIgnoredArgNotePaths)
}

// appendIgnoredArgsNote surfaces every value that did not participate in
// execution. Unrecognized fields and shadowed duplicate occurrences are kept
// separate so the model knows whether to remove a field or split a call.
func appendIgnoredArgsNote(result string, ignored []message.IgnoredToolArg) string {
	return appendNotes(result, ignoredArgsNotes(ignored))
}

// ignoredArgsNotes renders the diagnostics appendIgnoredArgsNote appends after
// the payload, as discrete lines so they can also be recorded beside the clean
// payload instead of being recovered by parsing the combined text.
func ignoredArgsNotes(ignored []message.IgnoredToolArg) []string {
	if len(ignored) == 0 {
		return nil
	}
	var unrecognized, shadowed, nullOptional []string
	for _, item := range ignored {
		path := truncateIgnoredArgPath(item.Path)
		switch item.Reason {
		case message.IgnoredToolArgReasonShadowed:
			shadowed = appendUniqueString(shadowed, path)
		case message.IgnoredToolArgReasonNull:
			nullOptional = appendUniqueString(nullOptional, path)
		default:
			unrecognized = appendUniqueString(unrecognized, path)
		}
	}
	notes := make([]string, 0, 3)
	if len(unrecognized) > 0 {
		notes = append(notes, "Note: ignored unrecognized parameter(s): "+joinIgnoredArgPaths(unrecognized))
	}
	if len(shadowed) > 0 {
		notes = append(notes, "Note: ignored earlier duplicate parameter value(s): "+joinIgnoredArgPaths(shadowed)+"; the last values were used")
	}
	if len(nullOptional) > 0 {
		notes = append(notes, "Note: ignored null parameter(s): "+joinIgnoredArgPaths(nullOptional)+"; treated as unset, so pass a value or omit the parameter")
	}
	return notes
}

// appendNotes appends diagnostic lines after a tool's payload for the model.
// The same lines are recorded on ToolExecutionResult.Notes, so the UI reads the
// payload and the notes separately instead of splitting one combined string.
func appendNotes(result string, notes []string) string {
	if len(notes) == 0 {
		return result
	}
	result = strings.TrimRight(result, "\n")
	if result == "" {
		return strings.Join(notes, "\n")
	}
	return result + "\n" + strings.Join(notes, "\n")
}

// toolPayloadIsStructured reports whether a tool's raw output is a structured
// payload the UI parses back, rather than free text shown verbatim. Only those
// tools keep a clean pre-note copy: everything else is truncated or artifacted
// into Content already, so a second copy would double large results for nothing.
func toolPayloadIsStructured(toolName string) bool {
	return toolName == tools.NameQuestion || toolName == tools.NameGenerateImage || tools.NormalizeName(toolName) == tools.NameSaveArtifact
}

func appendUniqueString(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

// withScriptNotify gives Shell jobs started by this call what they need to
// issue a script notification capability. notifySessionEpoch is the MainAgent
// session epoch that persistScriptNotification checks; a SubAgent's recovery
// epoch must not stand in for it.
func (p toolExecutionPipeline) withScriptNotify(ctx context.Context) context.Context {
	ctx = tools.WithNotifyIssuer(ctx, p.notifyIssuer)
	ctx = tools.WithRuntimeID(ctx, p.notifyRuntimeID)
	return tools.WithSessionEpoch(ctx, p.notifySessionEpoch)
}

func (p toolExecutionPipeline) execute(ctx context.Context, tc message.ToolCall) (execResult ToolExecutionResult, returnedErr error) {
	p = p.directoryAttemptSnapshot()
	finalized, _ := ctx.Value(finalizedToolBatchKey{}).(bool)
	frozen := p.executionGate.Frozen()
	if finalized {
		frozen = p.executionGate.FinalizedToolsFrozen()
	}
	executionAdmitted := false
	preparationCtx, stopPreparation := executionPreparationContext(ctx, frozen)
	defer stopPreparation()
	defer func() {
		if !executionAdmitted && returnedErr != nil && preparationCtx.Err() != nil {
			select {
			case <-frozen:
				returnedErr = &executiongate.ErrSessionPaused{}
			default:
			}
		}
	}()
	tc.Name = tools.NormalizeName(tc.Name)
	execResult = ToolExecutionResult{EffectiveArgsJSON: string(tc.Args), ReceiptSessionEpoch: p.skillSessionEpoch}
	select {
	case <-frozen:
		return execResult, &executiongate.ErrSessionPaused{}
	default:
	}
	// Visibility is advisory only: hidden file-tool siblings still execute,
	// steered by the nudge installed before arg normalization (so even a
	// malformed envelope that fails normalize still carries the redirect).
	// Manual disables stay hard — the permission layer below rejects them
	// before anything runs.
	if cleanup := p.deferredHiddenSiblingNudge(&execResult, tc.Name, tc.Args); cleanup != nil {
		defer cleanup()
	}
	if err := normalizeCompatibleToolCallArgs(&tc, &execResult); err != nil {
		return execResult, err
	}
	p = p.withMachineStateBaseDir(tc)
	if p.reservedToolError != nil {
		if err := p.reservedToolError(tc.Name); err != nil {
			return execResult, err
		}
	}

	if err := p.validateKnownTool(tc.Name, tc.Args); err != nil {
		return execResult, err
	}

	var approvedDeliveries []message.FileLocator
	captureDeliveryTargets := func() error {
		if tc.Name != tools.NamePresent {
			return nil
		}
		args, err := tools.ParsePresentArgs(tc.Args)
		if err != nil {
			return err
		}
		approvedDeliveries, err = tools.PresentLocators(args, p.effectiveToolBaseDir())
		return err
	}
	if err := captureDeliveryTargets(); err != nil {
		return execResult, err
	}
	if err := p.applyPermission(preparationCtx, &tc, &execResult); err != nil {
		return execResult, err
	}
	modified, err := p.applyToolHook(preparationCtx, &tc, &execResult)
	if err != nil {
		return execResult, err
	}
	if modified {
		if err := normalizeCompatibleToolCallArgs(&tc, &execResult); err != nil {
			return execResult, err
		}
		// A hook may rewrite the target, so re-anchor from the binding dir.
		p = p.withMachineStateBaseDir(tc)
		if err := captureDeliveryTargets(); err != nil {
			return execResult, err
		}
		if err := p.applyPermission(preparationCtx, &tc, &execResult); err != nil {
			return execResult, err
		}
	}
	ignored, _, err := p.validateToolCallArgs(&tc, &execResult)
	if err != nil {
		return execResult, err
	}
	if err := p.applyPatchRetry.reject(tc.Name, tc.Args, p.effectiveToolBaseDir()); err != nil {
		return execResult, err
	}
	if err := p.validateLiveCapability(tc); err != nil {
		return execResult, err
	}

	var executionLease *executiongate.Lease
	var gateErr error
	if finalized {
		executionLease, gateErr = p.executionGate.TryBeginFinalizedTool(p.taskID)
	} else {
		executionLease, gateErr = p.executionGate.TryBegin(executiongate.Tool, p.taskID)
	}
	if gateErr != nil {
		return execResult, gateErr
	}
	executionAdmitted = true
	defer executionLease.Finish()
	// Once permission, hooks, and argument validation pass, takeover waits for
	// this call to finish even while it is queued for execution resources.

	// Wall-clock execution anchor: set after permission confirmation, hooks,
	// and argument validation all passed, before resource acquisition (file
	// locks, workspace lease), backups, and the journal write. Everything from
	// here to the registry Execute — including lock/lease waits — counts as
	// tool execution time; ask / question / done confirmation waits happened
	// before this point and are excluded.
	execResult.ExecStartedAt = time.Now()
	if p.captureWalltimeTarget != nil {
		execResult.walltimeTarget = p.captureWalltimeTarget()
	}

	agentCtx := buildToolExecContext(ctx, tc, p.agentID, p.taskID, p.taskAttempt, p.sessionDir, p.projectSessionsDir, p.effectiveToolBaseDir(), p.requestVisibleToolNames, p.requestArtifactIDs, p.eventSender, p.jobAccess, p.emit)
	agentCtx = p.withScriptNotify(agentCtx)
	agentCtx = tools.WithArtifactEditAccessEvaluator(agentCtx, p.artifactEditAccessEvaluator())
	if p.currentTurnID != nil {
		agentCtx = tools.WithTurnID(agentCtx, p.currentTurnID())
	}
	if p.imageAccessGuard != nil {
		agentCtx = tools.WithImageAccessGuard(agentCtx, p.imageAccessGuard)
	}
	if tc.Name == tools.NameWebFetch {
		agentCtx = p.withWebFetchAuthorizer(agentCtx)
	}
	deliverySink := &tools.DeliveryCollector{}
	agentCtx = tools.WithDeliveryCollector(agentCtx, deliverySink)
	agentCtx = tools.WithApprovedDeliveryTargets(agentCtx, approvedDeliveries)
	imageSink := &tools.ImageCollector{}
	agentCtx = tools.WithImageSink(agentCtx, imageSink)
	resultRefSink := &tools.ResultRefCollector{}
	agentCtx = tools.WithResultRefSink(agentCtx, resultRefSink)
	readObservationSink := &tools.ReadObservationCollector{}
	agentCtx = tools.WithReadObservationSink(agentCtx, readObservationSink)
	deleteAuditSink := &tools.DeleteAuditCollector{}
	agentCtx = tools.WithDeleteAuditSink(agentCtx, deleteAuditSink)
	var patchDiffCollector *tools.ApplyPatchDiffCollector
	var patchMutation *speculativeFileMutation
	if tc.Name == tools.NameApplyPatch {
		patchDiffCollector = &tools.ApplyPatchDiffCollector{}
		agentCtx = tools.WithApplyPatchDiffCollector(agentCtx, patchDiffCollector)
		paths, pathErr := applyPatchToolPaths(tc.Args, p.effectiveToolBaseDir())
		if pathErr != nil {
			return execResult, pathErr
		}
		mutation, mutationErr := newSpeculativeFileMutation(p.fileTrack, p.agentID, paths, "")
		if mutationErr != nil {
			return execResult, wrapTrackedWriteError(mutationErr)
		}
		patchMutation = mutation
		defer patchMutation.Abort()
	}
	artifactKey := toolCallArtifactKey(tc)

	trackedFilePath, deleteLocks, err := p.prepareTrackedToolFileAccess(tc)
	if err != nil {
		return execResult, err
	}
	if deleteLocks != nil {
		defer deleteLocks.Release()
	}
	releaseWrite, writeStatus, err := acquireTrackedWriteLock(p.fileTrack, p.agentID, trackedFilePath, tc.Name)
	if err != nil {
		return execResult, err
	} else if releaseWrite != nil {
		defer releaseWrite.release()
	}
	staleWrite, unobservedWrite, err := requireObservedDestructiveWrite(p.fileTrack, p.agentID, tc.Name, trackedFilePath, writeStatus, releaseWrite)
	if err != nil {
		return execResult, err
	}
	// Acquire the workspace lease after per-file tracking locks so that same-path
	// conflicts serialize on the cheaper file lock first; a blocking tool that
	// holds a tracked write can then yield its lease slot without deadlocking
	// against a sibling waiting for the same resource ordering.
	releaseLease, err := p.acquireWorkspaceLease(ctx, tc)
	if err != nil {
		return execResult, err
	}
	defer releaseLease()
	if err := p.validateLiveCapability(tc); err != nil {
		return execResult, err
	}
	if writeStatus.ExternalChanged {
		staleWrite = true
	}
	if deleteLocks != nil {
		staleWrite = deleteLocks.hasStalePath()
	} else if patchMutation != nil {
		staleWrite = patchMutation.stale
	}
	// CapturePreWriteState only handles edit/write; for apply_patch the diff
	// comes from the ApplyPatchDiffCollector and file state from the
	// patchMutation snapshots, so the pre-write fields stay zero.
	execResult.PreFilePath, execResult.PreContent, execResult.PreExisted = agentdiff.CapturePreWriteState(tc, p.effectiveToolBaseDir())

	var backupOutcome fileBackupOutcome
	if patchMutation != nil {
		backupOutcome = p.backupRiskyPatchState(tc, patchMutation.stale, patchMutation.backupSources())
	} else {
		backupOutcome = p.backupRiskyPreWriteState(tc, trackedFilePath, staleWrite, execResult.PreContent, execResult.PreExisted, deleteLocks)
	}

	// Started journal: see recordToolActivityStarted.
	// Admission linearizes with turn cancellation closeout: whichever wins
	// decides whether the call may touch the external world.
	if turn := turnFromContext(ctx); !turn.admitToolExecution(tc.ID) {
		return execResult, context.Canceled
	}
	if err := p.recordToolActivityStarted(tc); err != nil {
		return execResult, err
	}

	agentCtx = executiongate.WithLease(agentCtx, executionLease)
	result, err := p.executeToolForCall(agentCtx, tc, &execResult)
	if tools.NormalizeName(tc.Name) == tools.NameSaveArtifact && err == nil {
		execResult.Payload = result
		result = projectSaveArtifactResult(result, visibleArtifactReader(p.requestVisibleToolNames))
	}
	execResult.Images = p.normalizeToolResultImages(imageSink.Drain())
	execResult.ResultRefs = resultRefSink.Drain()
	if err == nil {
		execResult.DeliveredFiles = deliverySink.Drain()
	}
	deleteAudit, hasDeleteAudit := deleteAuditSink.Audit()
	if deleteLocks != nil && hasDeleteAudit {
		deleteLocks.CommitAudit(deleteAudit)
	}
	if err != nil && staleWrite && (tc.Name == tools.NameEdit || tc.Name == tools.NameApplyPatch) {
		err = wrapStaleEditError(err)
	}
	if !toolExecutionCommitted(err) {
		if result != "" && staleWrite && tools.ErrorDescribedInResult(err) {
			// Described-in-result errors are not appended to the model-visible
			// text, so surface the stale-read root cause in the result itself.
			result += "\nWarning: the target changed on disk since it was last read; failed hunks may be based on stale content. Re-read the failed targets and revise against current contents."
		}
		// The model must learn about stripped fields even when the call
		// went on to fail, or it cannot tell which parameters took effect.
		if toolPayloadIsStructured(tc.Name) {
			execResult.Payload = result
		}
		execResult.Notes = ignoredArgsNotes(ignored)
		result = appendIgnoredArgsNote(result, ignored)
		if result != "" {
			execResult.Result = formatToolExecutionOutput(result, p.sessionDir, artifactKey, tc.Name, err, p.guidance)
		}
		return execResult, err
	}
	if tc.Name == tools.NameDelete {
		if deleteLocks != nil && !hasDeleteAudit {
			deleteLocks.Commit(result)
		}
		if hasDeleteAudit {
			execResult.FileState = buildDeleteFileState(deleteAudit.Deleted)
		} else {
			execResult.FileState = buildDeleteFileStateFromResultInDir(result, p.effectiveToolBaseDir())
		}
	}
	if patchMutation != nil {
		execResult.Diff = patchDiffCollector.Summary()
		patchMutation.CaptureAfter()
		execResult.FileState = patchMutation.postState()
		attachApplyPatchFileChanges(execResult.FileState, patchDiffCollector.Changes())
		patchMutation.Commit()
		execResult.LSPReviews = lspReviewsForFileState(p.registry, tc.Name, execResult.FileState)
	}
	execResult.Result = result
	readObservation, _ := readObservationSink.Observation()
	execResult.SkillActivation = p.captureSkillActivation(tc, readObservation)
	p.applySuccessfulFileState(&execResult, tc, trackedFilePath, readObservation, releaseWrite)
	p.discoverAfterToolSuccess(ctx, tc, readObservation, &execResult)
	result = appendNotes(result, execResult.Notes)
	stalePathCount := staleWritePathCount(trackedFilePath, deleteLocks)
	var changeModTime time.Time
	switch {
	case releaseWrite != nil:
		changeModTime = releaseWrite.preModTime
	case patchMutation != nil:
		changeModTime = patchMutation.staleModTime
	case deleteLocks != nil:
		changeModTime = deleteLocks.staleModTime()
	}
	if patchMutation != nil {
		stalePathCount = len(patchMutation.paths)
	}
	// Payload is captured before anything is appended: what follows describes
	// the call, not the tool's output, and the two must stay separable.
	if toolPayloadIsStructured(tc.Name) && execResult.Payload == "" {
		execResult.Payload = result
	}
	backup := backupNotes(tc.Name, driftReport{
		stale:      staleWrite,
		unobserved: unobservedWrite,
		// An unreadable pre-state is not a drift: the wording must not claim
		// the file changed when only its readability did, and the mtime (the
		// file's original one) must not feed an age.
		unverifiable:     releaseWrite != nil && releaseWrite.preVerifyErr != nil,
		paths:            stalePathCount,
		modTime:          changeModTime,
		runtimeStartedAt: p.runtimeStartedAt,
	}, backupOutcome)
	execResult.Notes = append(execResult.Notes, backup...)
	execResult.Notes = append(execResult.Notes, ignoredArgsNotes(ignored)...)
	result = appendNotes(result, backup)
	result = appendNotes(result, ignoredArgsNotes(ignored))
	execResult.Result = formatToolExecutionOutput(result, p.sessionDir, artifactKey, tc.Name, err, p.guidance)
	return execResult, err
}

func (p toolExecutionPipeline) toolActivityAgentID() string {
	if strings.TrimSpace(p.journalAgentID) != "" {
		return p.journalAgentID
	}
	return p.agentID
}

func (p toolExecutionPipeline) executeSpeculative(ctx context.Context, tc message.ToolCall) (execResult ToolExecutionResult, returnedErr error) {
	p = p.directoryAttemptSnapshot()
	executionAdmitted := false
	preparationCtx, stopPreparation := executionPreparationContext(ctx, p.executionGate.Frozen())
	defer stopPreparation()
	defer func() {
		if !executionAdmitted && returnedErr != nil && preparationCtx.Err() != nil && p.executionGate.Snapshot().Paused {
			returnedErr = &executiongate.ErrSessionPaused{}
		}
	}()
	if p.executionGate.Snapshot().Paused {
		return ToolExecutionResult{EffectiveArgsJSON: string(tc.Args)}, &executiongate.ErrSessionPaused{}
	}
	tc.Name = tools.NormalizeName(tc.Name)
	execResult = ToolExecutionResult{EffectiveArgsJSON: string(tc.Args)}
	// Mirror execute(): visibility stays advisory on the speculative path as
	// well; manual disables are enforced by permission (Allow-only start).
	if cleanup := p.deferredHiddenSiblingNudge(&execResult, tc.Name, tc.Args); cleanup != nil {
		defer cleanup()
	}
	if err := normalizeCompatibleToolCallArgs(&tc, &execResult); err != nil {
		return execResult, err
	}
	p = p.withMachineStateBaseDir(tc)
	if err := p.validateKnownTool(tc.Name, tc.Args); err != nil {
		return execResult, err
	}
	// Mirror execute(): the speculative run has no permission edits or hooks to
	// wait for, but it owes the model the same argument contract — truncation
	// guidance for malformed/empty args, unknown fields stripped and reported.
	ignored, _, err := p.validateToolCallArgs(&tc, &execResult)
	if err != nil {
		return execResult, err
	}
	if err := p.applyPatchRetry.reject(tc.Name, tc.Args, p.effectiveToolBaseDir()); err != nil {
		return execResult, err
	}
	if err := p.validateLiveCapability(tc); err != nil {
		return execResult, err
	}
	executionLease, gateErr := p.executionGate.TryBegin(executiongate.Tool, p.taskID)
	if gateErr != nil {
		return execResult, gateErr
	}
	executionAdmitted = true
	defer executionLease.Finish()
	// Wall-clock execution anchor for the speculative run: after schema
	// validation, before workspace lease acquisition, so lease waits count as
	// tool time. Speculative execution never includes confirmation waits
	// (permission must already be Allow), so this anchor is exact.
	execResult.ExecStartedAt = time.Now()
	if p.captureWalltimeTarget != nil {
		execResult.walltimeTarget = p.captureWalltimeTarget()
	}
	releaseLease, err := p.acquireWorkspaceLease(ctx, tc)
	if err != nil {
		return execResult, err
	}
	// The lease covers only the speculative execution itself. Holding it until
	// commit/rollback would let one agent's stream-length speculation block
	// other agents and creates hold-and-wait cycles; post-execution conflicts
	// are instead detected by file tracking and hash-guarded rollback.
	defer releaseLease()
	if turn := turnFromContext(ctx); !turn.admitToolExecution(tc.ID) {
		return execResult, context.Canceled
	}
	hooks, err := prepareSpeculativeToolCall(tc, p.registry, p.fileTrack, p.agentID, p.effectiveToolBaseDir())
	if err != nil {
		return execResult, err
	}
	execResult.speculativeHooks = hooks
	if err := p.validateLiveCapability(tc); err != nil {
		rollbackSpeculativeToolHooks(execResult)
		return execResult, err
	}

	agentCtx := buildToolExecContext(ctx, tc, p.agentID, p.taskID, p.taskAttempt, p.sessionDir, p.projectSessionsDir, p.effectiveToolBaseDir(), p.requestVisibleToolNames, p.requestArtifactIDs, p.eventSender, p.jobAccess, p.emit)
	agentCtx = p.withScriptNotify(agentCtx)
	agentCtx = tools.WithArtifactEditAccessEvaluator(agentCtx, p.artifactEditAccessEvaluator())
	if p.currentTurnID != nil {
		agentCtx = tools.WithTurnID(agentCtx, p.currentTurnID())
	}
	if tc.Name == tools.NameTodoWrite {
		agentCtx = tools.WithTodoWriteSpeculativePreview(agentCtx)
	}
	if p.imageAccessGuard != nil {
		agentCtx = tools.WithImageAccessGuard(agentCtx, p.imageAccessGuard)
	}
	if tc.Name == tools.NameWebFetch {
		agentCtx = p.withWebFetchAuthorizer(agentCtx)
	}
	imageSink := &tools.ImageCollector{}
	agentCtx = tools.WithImageSink(agentCtx, imageSink)
	resultRefSink := &tools.ResultRefCollector{}
	agentCtx = tools.WithResultRefSink(agentCtx, resultRefSink)
	readObservationSink := &tools.ReadObservationCollector{}
	agentCtx = tools.WithReadObservationSink(agentCtx, readObservationSink)
	var patchDiffCollector *tools.ApplyPatchDiffCollector
	if tc.Name == tools.NameApplyPatch {
		patchDiffCollector = &tools.ApplyPatchDiffCollector{}
		agentCtx = tools.WithApplyPatchDiffCollector(agentCtx, patchDiffCollector)
	}
	// See execute(): apply_patch keeps zero pre-write fields; its diff and
	// backups come from the diff collector and the speculative mutation.
	execResult.PreFilePath, execResult.PreContent, execResult.PreExisted = agentdiff.CapturePreWriteState(tc, p.effectiveToolBaseDir())
	artifactKey := toolCallArtifactKey(tc)
	staleWrite := hooks != nil && hooks.stale
	unobservedWrite := hooks != nil && hooks.unobserved
	trackedFilePath := speculativeTrackedFilePath(tc.Name, execResult.PreFilePath, hooks)
	var backupOutcome fileBackupOutcome
	if tc.Name == tools.NameApplyPatch && hooks != nil && hooks.backupSources != nil {
		// A patch can touch several files, so back up every snapshot the
		// speculative mutation captured instead of the single tracked path.
		backupOutcome = p.backupRiskyPatchState(tc, staleWrite, hooks.backupSources())
	} else {
		backupOutcome = p.backupRiskyPreWriteState(tc, trackedFilePath, staleWrite, execResult.PreContent, execResult.PreExisted, speculativeDeleteLocks(tc.Name, hooks))
	}
	// Started journal: mirror execute() so a crash after a speculative file
	// mutation is classified outcome_unknown during restore, never not_started
	// ("safe to retry"). TodoWrite stays promote-journaled — its speculative
	// run is a side-effect-free preview.
	if tc.Name != tools.NameTodoWrite {
		if err := p.recordToolActivityStarted(tc); err != nil {
			rollbackSpeculativeToolHooks(execResult)
			return execResult, err
		}
	}
	agentCtx = executiongate.WithLease(agentCtx, executionLease)
	result, err := p.executeToolForCall(agentCtx, tc, &execResult)
	execResult.Images = p.normalizeToolResultImages(imageSink.Drain())
	execResult.ResultRefs = resultRefSink.Drain()
	if err != nil && staleWrite && (tc.Name == tools.NameEdit || tc.Name == tools.NameApplyPatch) {
		err = wrapStaleEditError(err)
	}
	if !toolExecutionCommitted(err) {
		rollbackSpeculativeToolHooks(execResult)
		if result != "" {
			execResult.Result = formatToolExecutionOutput(result, p.sessionDir, artifactKey, tc.Name, err, p.guidance)
		}
		return execResult, err
	}
	if hooks != nil && hooks.captureAfter != nil {
		hooks.captureAfter()
	}
	if patchDiffCollector != nil {
		execResult.Diff = patchDiffCollector.Summary()
	}
	readObservation, _ := readObservationSink.Observation()
	execResult.SkillActivation = p.captureSkillActivation(tc, readObservation)
	applySpeculativeFileState(&execResult, p.registry, tc, result, p.effectiveToolBaseDir(), readObservation, hooks)
	p.discoverAfterToolSuccess(ctx, tc, readObservation, &execResult)
	if patchDiffCollector != nil {
		attachApplyPatchFileChanges(execResult.FileState, patchDiffCollector.Changes())
	}
	var changeModTime time.Time
	if hooks != nil {
		changeModTime = hooks.staleModTime
	}
	if toolPayloadIsStructured(tc.Name) {
		execResult.Payload = result
	}
	backup := backupNotes(tc.Name, driftReport{
		stale:      staleWrite,
		unobserved: unobservedWrite,
		// Writes with an unreadable pre-state never speculate (they are
		// deferred at Start), so the unverifiable wording has no speculative
		// call site.
		paths:            speculativeStaleWritePathCount(tc.Name, trackedFilePath, hooks),
		modTime:          changeModTime,
		runtimeStartedAt: p.runtimeStartedAt,
	}, backupOutcome)
	execResult.Notes = append(execResult.Notes, backup...)
	execResult.Notes = append(execResult.Notes, ignoredArgsNotes(ignored)...)
	result = appendNotes(result, backup)
	result = appendNotes(result, ignoredArgsNotes(ignored))
	execResult.Result = formatToolExecutionOutput(result, p.sessionDir, artifactKey, tc.Name, err, p.guidance)
	return execResult, err
}

func attachApplyPatchFileChanges(state *message.ToolFileState, changes []tools.ApplyPatchChange) {
	if state == nil || len(changes) == 0 {
		return
	}
	state.Changes = make([]message.ToolFileChange, 0, len(changes))
	for _, change := range changes {
		fileChange := message.ToolFileChange{
			Path:    change.SourcePath,
			Added:   change.Added,
			Removed: change.Removed,
		}
		switch change.Kind {
		case tools.MutationAdd, tools.MutationUpdate:
			fileChange.Path = change.TargetPath
		case tools.MutationDelete:
			fileChange.Deleted = true
		case tools.MutationMove:
			fileChange.TargetPath = change.TargetPath
		}
		state.Changes = append(state.Changes, fileChange)
	}
}

// toolExecutionCommitted distinguishes an ordinary failure from a tool result
// that reports an error after committing a subset of its file mutations. The
// latter still needs error handling at the model/UI boundary, but runtime
// bookkeeping must follow the actual committed FileState.
func toolExecutionCommitted(err error) bool {
	return err == nil || tools.ErrorHasCommittedChanges(err)
}

func toolExecutionDiff(tc message.ToolCall, result ToolExecutionResult) agentdiff.Summary {
	if tools.NormalizeName(tc.Name) == tools.NameApplyPatch {
		return agentdiff.Summary{Text: result.Diff.Text, Added: result.Diff.Added, Removed: result.Diff.Removed}
	}
	return agentdiff.GenerateToolDiff(tc, result.PreContent, result.PreFilePath, result.PreExisted)
}

func normalizeCompatibleToolCallArgs(tc *message.ToolCall, result *ToolExecutionResult) error {
	if tc == nil || tc.Name != tools.NameApplyPatch {
		return nil
	}
	original := append(json.RawMessage(nil), tc.Args...)
	normalized, err := tools.NormalizeApplyPatchArgs(tc.Args)
	if err != nil {
		return err
	}
	if string(normalized) == string(tc.Args) {
		return nil
	}
	tc.Args = normalized
	if result != nil {
		result.originalArgsForValidation = original
	}
	return nil
}

func toolExecDuration(toolName string, execResult ToolExecutionResult, completedAt time.Time) time.Duration {
	// Question measures explicit answer waits as UserWait. Creating a question
	// is interaction bookkeeping, so neither path contributes to tool execution time.
	if tools.NormalizeName(toolName) == tools.NameQuestion {
		return 0
	}
	start := execResult.ExecStartedAt
	if start.IsZero() || completedAt.Before(start) {
		return 0
	}
	return completedAt.Sub(start)
}

func (p toolExecutionPipeline) acquireWorkspaceLease(ctx context.Context, tc message.ToolCall) (func(), error) {
	if p.governor == nil {
		return func() {}, nil
	}
	policy := p.concurrencyPolicyForCall(tc)
	release, err := p.governor.acquireWorkspaceLease(ctx, policy)
	if err != nil {
		return nil, fmt.Errorf("acquire workspace lease for %s: %w", tc.Name, err)
	}
	return release, nil
}

func speculativeTrackedFilePath(toolName, preFilePath string, hooks *speculativeToolHooks) string {
	if toolName != tools.NameDelete && hooks != nil && len(hooks.paths) == 1 {
		return hooks.paths[0]
	}
	return preFilePath
}

func speculativeDeleteLocks(toolName string, hooks *speculativeToolHooks) *deleteLockSet {
	if toolName != tools.NameDelete || hooks == nil || len(hooks.paths) == 0 {
		return nil
	}
	required := map[string]bool(nil)
	if hooks.deleteBackupRequired != nil {
		required = hooks.deleteBackupRequired()
	}
	locked := make([]deleteLockedPath, 0, len(hooks.paths))
	for _, path := range hooks.paths {
		info, err := os.Lstat(path)
		locked = append(locked, deleteLockedPath{
			path:           path,
			symlink:        err == nil && info.Mode()&os.ModeSymlink != 0,
			backupRequired: required[path],
		})
	}
	return &deleteLockSet{paths: hooks.paths, locked: locked}
}

func speculativeStaleWritePathCount(toolName, trackedPath string, hooks *speculativeToolHooks) int {
	if (toolName == tools.NameDelete || toolName == tools.NameApplyPatch) && hooks != nil {
		return len(hooks.paths)
	}
	if strings.TrimSpace(trackedPath) != "" {
		return 1
	}
	return 0
}

func staleWritePathCount(trackedFilePath string, deleteLocks *deleteLockSet) int {
	if deleteLocks != nil {
		return len(deleteLocks.paths)
	}
	if strings.TrimSpace(trackedFilePath) != "" {
		return 1
	}
	return 0
}

// hiddenFileToolName normalizes name and reports which member of the per-model
// file-tool family it is, or "" for every other tool. Membership is settled
// before the visible set is consulted: building that set walks the whole tool
// registry, and almost every tool call is not a file mutation at all.
func hiddenFileToolName(name string) string {
	switch n := tools.NormalizeName(name); n {
	case tools.NameApplyPatch, tools.NameEdit, tools.NameWrite, tools.NameDelete:
		return n
	default:
		return ""
	}
}

// hiddenSiblingNudge reports a one-line redirect when name is hidden by the
// per-model file-tool selection but still executes: the visible surface only
// decides what is advertised, never what may run. Empty when the call is on
// the visible surface, outside the file-tool family, or names no useful
// redirect (e.g. every sibling is hidden too, in which case the permission
// layer owns the rejection).
//
// Manual disables stay hard: a permission deny still rejects the call at
// applyPermission time, before anything runs — the edit/patch fallback
// inheritance (permission.evaluateWithEditPatchFallback) and the write/delete
// operation thresholds inside the envelope evaluation
// (evaluateApplyPatchPermissionInDir) both apply to hidden-sibling calls. The
// wording stays short on purpose: it names the alternative once and claims
// nothing about whether the call ran, so the same line fits success and
// failure results.
func (p toolExecutionPipeline) hiddenSiblingNudge(name string, args json.RawMessage) string {
	hidden := hiddenFileToolName(name)
	if hidden == "" || p.visibleToolNames == nil {
		return ""
	}
	visible := p.visibleToolNames()
	if visible == nil {
		return ""
	}
	if _, ok := visible[hidden]; ok {
		return ""
	}
	switch hidden {
	case tools.NameApplyPatch:
		if target := patchRedirectTarget(visible, args); target != "" {
			return fmt.Sprintf("Note: %q is hidden for the current model; use %s next time.", tools.NameApplyPatch, target)
		}
	case tools.NameEdit:
		if _, ok := visible[tools.NameApplyPatch]; ok {
			return fmt.Sprintf("Note: %q is hidden for the current model; use %q (`*** Update File:`) next time.", tools.NameEdit, tools.NameApplyPatch)
		}
	case tools.NameWrite:
		if _, ok := visible[tools.NameApplyPatch]; ok {
			return fmt.Sprintf("Note: %q is hidden for the current model; use %q (`*** Add File:` to create, `*** Update File:` to rewrite) next time.", tools.NameWrite, tools.NameApplyPatch)
		}
	case tools.NameDelete:
		if _, ok := visible[tools.NameApplyPatch]; ok {
			return fmt.Sprintf("Note: %q is hidden for the current model; use %q (`*** Delete File:`) next time.", tools.NameDelete, tools.NameApplyPatch)
		}
	}
	return ""
}

// deferredHiddenSiblingNudge returns the deferred attach for a hidden
// file-tool sibling call, or nil when the call needs no redirect. Callers
// install it before arg normalization so even a malformed hidden-sibling
// envelope (which fails normalize) still carries the redirect; the deferred
// attach then covers every later exit, including validation, permission, and
// execution failures.
func (p toolExecutionPipeline) deferredHiddenSiblingNudge(execResult *ToolExecutionResult, name string, args json.RawMessage) func() {
	nudge := p.hiddenSiblingNudge(name, args)
	if nudge == "" {
		return nil
	}
	return func() {
		attachHiddenSiblingNudge(execResult, nudge)
	}
}

// patchRedirectTarget picks the visible file tool(s) a hidden apply_patch
// call maps to, from the envelope's operations: updates to edit, additions
// to write, deletions to delete. Only visible names are reported, and an
// envelope that mixes operations names every tool it needs, because no single
// one covers add, update, and delete. Empty when none of the needed tools is
// visible (the permission layer then owns the rejection). An unparsable patch
// falls back to the edit counterpart.
//
// The envelope is parsed here and parsed again when apply_patch executes:
// execution owns its own normalization, this lookahead only needs the
// operation kinds, and the path only runs while apply_patch is hidden, so the
// two parses stay local rather than sharing parse state across the tool
// boundary.
func patchRedirectTarget(visible map[string]struct{}, args json.RawMessage) string {
	needed := map[string]bool{tools.NameEdit: true}
	if targets, err := tools.ApplyPatchDisplayTargets(args); err == nil {
		needed = make(map[string]bool, 3)
		for _, target := range targets {
			switch target.Kind {
			case tools.MutationAdd:
				needed[tools.NameWrite] = true
			case tools.MutationDelete:
				needed[tools.NameDelete] = true
			default:
				needed[tools.NameEdit] = true
			}
			// A move rewrites the destination, so it needs the update tool too.
			if target.TargetPath != "" && target.TargetPath != target.SourcePath {
				needed[tools.NameEdit] = true
			}
		}
	}
	kept := make([]string, 0, len(needed))
	for _, name := range []string{tools.NameEdit, tools.NameWrite, tools.NameDelete} {
		if _, ok := visible[name]; ok && needed[name] {
			kept = append(kept, fmt.Sprintf("%q", name))
		}
	}
	return strings.Join(kept, "/")
}

// attachHiddenSiblingNudge records the redirect both beside the payload
// (Notes, for the UI/persisted split) and inside the model-visible result
// text. execResult is the named return of the execute/executeSpeculative
// paths, so a deferred call covers every exit after the visibility gate,
// including validation, permission, and execution failures.
func attachHiddenSiblingNudge(execResult *ToolExecutionResult, nudge string) {
	if execResult == nil || strings.TrimSpace(nudge) == "" {
		return
	}
	execResult.Notes = append(execResult.Notes, nudge)
	if strings.TrimSpace(execResult.Result) == "" {
		execResult.Result = nudge
		return
	}
	execResult.Result = appendNotes(execResult.Result, []string{nudge})
}

func (p toolExecutionPipeline) validateKnownTool(name string, args json.RawMessage) error {
	name = tools.NormalizeName(name)
	if name == "" {
		return fmt.Errorf("malformed tool call: missing tool name")
	}
	if p.isInternalTool != nil && p.isInternalTool(name) {
		return nil
	}
	if p.registry == nil {
		return nil
	}
	if _, ok := p.registry.Get(name); !ok {
		return fmt.Errorf("tool not found: %s%s", name, p.unknownToolArgsHint(args))
	}
	return nil
}

// unknownToolArgsHint names the one available tool whose schema the arguments
// fit, so a garbled tool name the model cannot map back by spelling still gets
// a concrete retry target. Tools the current ruleset disables are excluded: the
// model cannot call them, so pointing at one would only trade this error for a
// permission denial. Several fits are left unnamed rather than guessed.
func (p toolExecutionPipeline) unknownToolArgsHint(args json.RawMessage) string {
	candidates := p.registry.ToolsSnapshot()
	if p.visibleToolNames != nil {
		visible := p.visibleToolNames()
		candidates = slices.DeleteFunc(candidates, func(tool tools.Tool) bool {
			_, ok := visible[tools.NormalizeName(tool.Name())]
			return !ok
		})
	} else if p.currentRuleset != nil {
		toolRules := p.currentRuleset()
		candidates = slices.DeleteFunc(candidates, func(tool tools.Tool) bool {
			return toolRules.IsDisabled(tool.Name())
		})
	}
	fits := tools.ToolsAcceptingArgs(candidates, args)
	if len(fits) != 1 {
		return ""
	}
	return fmt.Sprintf("; the arguments match the %s tool, so call %s with these arguments if that is what you meant", fits[0], fits[0])
}

func (p *toolExecutionPipeline) applyPermission(ctx context.Context, tc *message.ToolCall, execResult *ToolExecutionResult) (err error) {
	var approvedRules permission.Ruleset
	defer func() {
		if err == nil && (tc.Name == tools.NameGenerateImage || tc.Name == tools.NameViewImage) {
			p.imageAccessGuard = p.imagePermissionGuard(*tc, approvedRules)
		}
	}()
	if p.currentRuleset == nil {
		return nil
	}
	ruleset := p.currentRuleset()
	approvedRules = ruleset
	if len(ruleset) == 0 {
		return nil
	}
	if p.isInternalTool != nil && p.isInternalTool(tc.Name) {
		return nil
	}

	pctx := toolPermissionContext{}
	if tc.Name == tools.NameGenerateImage || tc.Name == tools.NameViewImage {
		pctx.SessionDir = p.sessionDir
	}
	if p.loopExitAuthorized != nil {
		pctx.LoopExitAuthorized = p.loopExitAuthorized()
	}
	if p.preapprovedPermission != nil && p.preapprovedPermission(tc.ID, tc.Name, tc.Args, p.effectiveToolBaseDir(), pctx) {
		return nil
	}
	decision := evaluateToolPermissionInDirWithContext(ruleset, tc.Name, tc.Args, p.effectivePathScope(), pctx)
	switch decision.Action {
	case permission.ActionDeny:
		logToolPermissionDenied(p.logPrefix, p.agentID, tc.Name, decision.MatchArgument)
		return wrapToolPermissionDenied(tc.Name)
	case permission.ActionAsk:
		if tc.Name == tools.NameDone {
			return nil
		}
		if p.yoloDowngradeAsk != nil && p.yoloDowngradeAsk(tc.Name) {
			// SubAgent inheritance only: an ask relaxes to an implicit allow
			// while the parent agent's YOLO mode is on, so the user is not
			// prompted. The main agent does not install this hook — its
			// executionRuleset transformation lifts ask decisions before they
			// reach this branch. Deny decisions never reach it; done returns
			// before it and an explicit compact_context ask reports false, so
			// those stay as they are.
			return nil
		}
		if p.denyToolAsks && toolAskPolicyApplies(tc.Name) {
			if err := ctx.Err(); err != nil {
				return err
			}
			log.Infof("%s tool auto-denied by ask policy agent=%v tool=%v", p.logPrefix, p.agentID, tc.Name)
			if p.emit != nil {
				p.emit(ToolAskPolicyDeniedEvent{
					CallID: tc.ID, ToolName: tc.Name, AgentID: p.toolActivityAgentID(),
					Policy: config.ConfirmAskPolicyDeny, Reason: askPolicyDenyReason,
				})
			}
			return wrapToolAskPolicyDenied(tc.Name)
		}
		if p.confirm == nil {
			return wrapToolRequiresConfirmation(tc.Name)
		}
		// Carry the owning agent ID into the confirmation flow so its user-wait
		// walltime is attributed to the right agent (SubAgent confirmations
		// resolve through the shared parent confirmFn).
		confirmCtx := tools.WithAgentID(ctx, p.agentID)
		if p.currentTurnID != nil {
			confirmCtx = tools.WithTurnID(confirmCtx, p.currentTurnID())
		}
		// The receiving agent derives rule-suggestion paths from this scope, so
		// carry the scope this call was evaluated against through the shared
		// confirm callback.
		confirmCtx = withRulePathScope(confirmCtx, p.effectivePathScope())
		resp, err := p.confirm(confirmCtx, tc.Name, string(tc.Args), decision.NeedsApprovalPaths, decision.AlreadyAllowedPaths, decision.NeedsApprovalRules, decision.AlreadyAllowedRules)
		if err != nil {
			return wrapToolConfirmationFailed(tc.Name, err)
		}
		if !resp.Approved {
			denyReason := normalizeDenyReason(resp.DenyReason)
			logToolRejectedByUser(p.logPrefix, p.agentID, tc.Name, decision.MatchArgument, denyReason)
			return wrapToolRejectedByUser(tc.Name, denyReason)
		}
		if resp.RuleIntent != nil && p.refreshRulesetAfterRuleIntent != nil {
			ruleset, ruleResults := p.refreshRulesetAfterRuleIntent(tc.Name, resp.RuleIntent)
			if resp.RuleIntent.RequestID != "" && p.emit != nil {
				p.emit(ConfirmRuleIntentResultEvent{RequestID: resp.RuleIntent.RequestID, Results: ruleResults})
			}
			approvedRules = ruleset
		}
		originalArgs := append(json.RawMessage(nil), execResult.EffectiveArgsJSON...)
		if len(originalArgs) == 0 {
			originalArgs = append(json.RawMessage(nil), tc.Args...)
		}
		editedBinding := *p
		if strings.TrimSpace(resp.FinalArgsJSON) != "" {
			candidate := *tc
			candidate.Args = json.RawMessage(resp.FinalArgsJSON)
			editedBinding = p.withMachineStateBaseDir(candidate)
		}
		editedArgs, err := applyConfirmedArgsEdits(p.registry, ruleset, tc.Name, tc.Args, resp.FinalArgsJSON, editedBinding.effectivePathScope(), pctx)
		if err != nil {
			return err
		}
		*p = editedBinding
		argsChanged := string(editedArgs) != string(tc.Args)
		tc.Args = editedArgs
		if argsChanged {
			execResult.originalArgsForValidation = nil
		}
		execResult.EffectiveArgsJSON = string(tc.Args)
		execResult.Audit = mergeConfirmedToolArgsAudit(execResult.Audit, originalArgs, tc.Args, resp.EditSummary)
		p.notePendingToolCall(*tc, execResult)
	case permission.ActionAllow:
		// no-op
	}
	return nil
}

func (p toolExecutionPipeline) applyToolHook(ctx context.Context, tc *message.ToolCall, execResult *ToolExecutionResult) (bool, error) {
	if p.fireHook == nil {
		return false, nil
	}
	turnID := uint64(0)
	if p.currentTurnID != nil {
		turnID = p.currentTurnID()
	}
	hookResult, hookErr := p.fireHook(ctx, hook.OnToolCall, turnID, p.effectiveToolBaseDir(), buildToolHookData(*tc, p.effectiveToolBaseDir()))
	if hookErr != nil || hookResult == nil {
		return false, nil
	}
	switch hookResult.Action {
	case hook.ActionBlock:
		msg := "blocked by hook"
		if hookResult.Message != "" {
			msg = hookResult.Message
		}
		return false, fmt.Errorf("tool %q %s", tc.Name, msg)
	case hook.ActionModify:
		modified, ok := hookResult.Data.(map[string]any)
		if !ok {
			return false, nil
		}
		newArgs, ok := modified["args"]
		if !ok {
			return false, nil
		}
		var raw json.RawMessage
		if v, ok := newArgs.(json.RawMessage); ok {
			raw = append(json.RawMessage(nil), v...)
		} else {
			var err error
			raw, err = jsonx.Marshal(newArgs)
			if err != nil {
				return false, nil
			}
		}
		originalArgs := append(json.RawMessage(nil), execResult.EffectiveArgsJSON...)
		if len(originalArgs) == 0 {
			originalArgs = append(json.RawMessage(nil), tc.Args...)
		}
		argsChanged := string(raw) != string(tc.Args)
		tc.Args = raw
		if argsChanged {
			execResult.originalArgsForValidation = nil
		}
		execResult.EffectiveArgsJSON = string(tc.Args)
		execResult.Audit = syncAuditEffectiveArgs(execResult.Audit, originalArgs, tc.Args)
		p.notePendingToolCall(*tc, execResult)
		return true, nil
	}
	return false, nil
}

func (p toolExecutionPipeline) notePendingToolCall(tc message.ToolCall, execResult *ToolExecutionResult) {
	pending := PendingToolCall{
		CallID:   tc.ID,
		Name:     tc.Name,
		AgentID:  p.eventAgentID,
		ArgsJSON: execResult.EffectiveArgsJSON,
		Audit:    execResult.Audit,
	}
	if p.updatePending != nil {
		p.updatePending(pending)
	}
	if p.emit != nil {
		p.emit(ToolCallUpdateEvent{ID: tc.ID, Name: tc.Name, ArgsJSON: modelRequestedToolArgsJSON(execResult.EffectiveArgsJSON, execResult.Audit), ArgsStreamingDone: true, AgentID: p.eventAgentID})
	}
}

func (p toolExecutionPipeline) applySuccessfulFileState(execResult *ToolExecutionResult, tc message.ToolCall, trackedFilePath string, readObservation tools.ReadObservation, writeLock *trackedWriteLock) {
	if tc.Name == tools.NameRead {
		execResult.FileState = buildObservedReadFileState(readObservation)
		if p.fileTrack != nil {
			if hash := firstReadHashForPath(execResult.FileState, readObservation.Path); hash != "" {
				p.fileTrack.TrackCommittedSnapshot(readObservation.Path, p.agentID, hash)
				if requesttrim.ReadResultShowsWholeFile(execResult.Result) {
					p.fileTrack.TrackObservedSnapshot(readObservation.Path, p.agentID, hash)
				}
			}
		}
		return
	}
	if (tc.Name == tools.NameWrite || tc.Name == tools.NameEdit || tc.Name == tools.NameApplyPatch) && trackedFilePath != "" {
		if tc.Name == tools.NameEdit || tc.Name == tools.NameApplyPatch {
			execResult.FileState = buildLocalizedWriteFileState(trackedFilePath, execResult.PreContent)
		} else {
			execResult.FileState = buildWriteFileState(trackedFilePath)
		}
		if p.fileTrack != nil {
			if hash := firstWriteHashForPath(execResult.FileState, trackedFilePath); hash != "" {
				writeLock.noteResultHash(hash)
				p.fileTrack.TrackCommittedSnapshot(trackedFilePath, p.agentID, hash)
				// A whole-file write's resulting content is exactly the bytes the
				// model supplied, so it counts as an observation: a follow-up
				// write or delete of this file must not demand a redundant
				// full re-read. Edits and patches stay committed-only — the
				// model has not seen the resulting full file.
				if tc.Name == tools.NameWrite {
					p.fileTrack.TrackObservedSnapshot(trackedFilePath, p.agentID, hash)
				}
			}
		}
		execResult.LSPReviews = speculativeWriteToolLSPReviews(p.registry, tc.Name, trackedFilePath)
	}
}

// requireObservedDestructiveWrite gates whole-file replacement behind a
// current full observation of the file. Delete paths are gated per-path in
// acquireDeleteLocks; this function only sees the write tool's tracked path.
// The pre-execution state captured while acquiring the write lock is reused so
// the same file is not read and hashed twice per call. It returns stale=true
// when the file changed after the model's last read; the caller then backs up
// the current content and continues the write instead of rejecting it. An
// existing file the model has never seen returns unobserved=true alongside
// stale=true so the caller backs up its current contents and continues instead
// of refusing: write never rejects on an unobserved target. An existing
// regular file whose contents cannot be read at all (preVerifyErr) also
// proceeds: nothing can be backed up, so the caller only reminds. Non-regular
// targets (directory, socket, FIFO, device) still refuse because opening them
// for write fails or blocks.
func requireObservedDestructiveWrite(track *filelock.FileTracker, agentID, toolName, path string, writeStatus filelock.WriteStatus, lock *trackedWriteLock) (stale, unobserved bool, err error) {
	if track == nil || path == "" || toolName != tools.NameWrite || lock == nil {
		return false, false, nil
	}
	action := strings.ToLower(toolName)
	if !lock.preExists {
		return false, false, nil
	}
	if lock.preVerifyErr != nil {
		info, statErr := os.Lstat(path)
		if statErr != nil {
			return false, false, nil // vanished since locking; treat as a fresh write
		}
		if !info.Mode().IsRegular() {
			return false, false, fmt.Errorf("refusing to %s %s: not a regular file: %w", action, path, lock.preVerifyErr)
		}
		// Regular file that cannot be read: proceed and remind instead of
		// refusing. The backup attempt inside the caller fails the same way,
		// so the result honestly shows no backup location. The empty hash
		// routes through the same observed/unobserved wording as any other
		// unread state.
		return requireCurrentFileObservation(track, agentID, path, "", action, writeStatus.ExternalChanged)
	}
	return requireCurrentFileObservation(track, agentID, path, lock.preHash, action, writeStatus.ExternalChanged)
}

// guardAbnormalToolArgs turns the two truncation signatures — the malformed-args
// sentinel and empty args for a tool that declares required fields — into
// guidance the model can act on, instead of letting them reach schema checking
// as ordinary shape errors.
func guardAbnormalToolArgs(registry *tools.Registry, tc message.ToolCall, logPrefix, agentID string) error {
	abnormality := classifyToolArgsAbnormality(registry, tc.Name, tc.Args)
	if abnormality.Malformed {
		if logPrefix != "" {
			log.Warnf("%s tool call has malformed args, returning guidance error agent=%v tool=%v", logPrefix, agentID, tc.Name)
		} else {
			log.Warnf("tool call has malformed args (sentinel detected), returning guidance error tool=%v instance=%v", tc.Name, agentID)
		}
		return fmt.Errorf(
			"tool %q was called with malformed arguments (likely due to output "+
				"truncation at max_tokens). Please reduce the number of parallel "+
				"tool calls and retry with properly structured JSON arguments "+
				"matching the tool's input schema",
			tc.Name,
		)
	}
	if abnormality.EmptyRequired {
		if logPrefix != "" {
			log.Warnf("%s tool call has empty args but tool requires parameters agent=%v tool=%v required=%v", logPrefix, agentID, tc.Name, abnormality.RequiredFields)
		} else {
			log.Warnf("tool call has empty args but tool requires parameters tool=%v required=%v", tc.Name, abnormality.RequiredFields)
		}
		return fmt.Errorf(
			"tool %q was called with empty arguments {}. This typically "+
				"happens when the model's output was truncated at max_tokens. "+
				"Please reduce the number of parallel tool calls and retry "+
				"with the complete required parameters: %v",
			tc.Name, abnormality.RequiredFields,
		)
	}
	return nil
}

func (p toolExecutionPipeline) prepareTrackedToolFileAccess(tc message.ToolCall) (string, *deleteLockSet, error) {
	switch tc.Name {
	case tools.NameDelete:
		locks, err := acquireDeleteLocks(p.fileTrack, p.agentID, tc.Args, p.effectiveToolBaseDir())
		if err != nil {
			return "", nil, fmt.Errorf("file conflict: %w", err)
		}
		return "", locks, nil
	case tools.NameEdit:
		return trackedEditPathFromArgs(tc.Args, p.effectiveToolBaseDir()), nil, nil
	case tools.NameApplyPatch:
		return "", nil, nil
	case tools.NameRead, tools.NameWrite:
		path := toolPathFromArgs(tc.Args)
		if path == "" {
			return "", nil, nil
		}
		resolved, err := tools.ResolveToolPathInDir(path, p.effectiveToolBaseDir())
		if err != nil {
			return "", nil, err
		}
		return resolved, nil, nil
	default:
		return "", nil, nil
	}
}

// trackedWriteLock owns one tracked write lease acquired before tool
// execution. It carries the pre-execution content hash for the destructive
// write gate and accepts the post-execution hash captured while building the
// tool's FileState, so neither side re-reads a file that was just hashed.
type trackedWriteLock struct {
	track        *filelock.FileTracker
	agentID      string
	path         string
	preHash      string
	preExists    bool
	preModTime   time.Time
	preVerifyErr error
	postHash     string
}

func acquireTrackedWriteLock(track *filelock.FileTracker, agentID, path, toolName string) (*trackedWriteLock, filelock.WriteStatus, error) {
	var status filelock.WriteStatus
	if track == nil || path == "" || (toolName != tools.NameWrite && toolName != tools.NameEdit && toolName != tools.NameApplyPatch) {
		return nil, status, nil
	}
	lock := &trackedWriteLock{track: track, agentID: agentID, path: path}
	// An unreadable file leaves preHash empty, matching the pre-existing
	// lease semantics for edit/patch; only the write gate turns preVerifyErr
	// into a refusal.
	lock.preHash, lock.preExists, lock.preModTime, lock.preVerifyErr = verifiedCurrentFileHash(path)
	var err error
	status, err = track.AcquireWriteStatus(path, agentID, lock.preHash)
	if err != nil {
		return nil, status, wrapTrackedWriteError(err)
	}
	return lock, status, nil
}

// noteResultHash records the post-execution content hash captured while
// building the tool's FileState, letting release skip re-hashing the file.
func (l *trackedWriteLock) noteResultHash(hash string) {
	if l != nil && hash != "" {
		l.postHash = hash
	}
}

func (l *trackedWriteLock) release() {
	if l == nil {
		return
	}
	hash := l.postHash
	if hash == "" {
		hash = computeFileHash(l.path)
	}
	l.track.ReleaseWrite(l.path, l.agentID, hash)
}

func wrapTrackedWriteError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("file conflict: %w", err)
}

func (p toolExecutionPipeline) backupRiskyPreWriteState(tc message.ToolCall, trackedPath string, stale bool, preContent string, preExisted bool, deleteLocks *deleteLockSet) fileBackupOutcome {
	if p.fileBackups == nil || !tools.IsFileMutation(tc.Name) {
		return fileBackupOutcome{}
	}
	switch tc.Name {
	case tools.NameEdit, tools.NameApplyPatch:
		if !stale || !preExisted || preContent == "" || trackedPath == "" {
			return fileBackupOutcome{}
		}
		backup, err := p.fileBackups.Backup(trackedPath, tc.Name, []byte(preContent))
		if err != nil {
			log.Warnf("failed to create stale file backup path=%v tool=%v error=%v", trackedPath, tc.Name, err)
			return fileBackupOutcome{}
		}
		return fileBackupOutcome{Records: nonEmptyBackupRecords(backup)}
	case tools.NameWrite:
		if !stale || trackedPath == "" {
			return fileBackupOutcome{}
		}
		data, existed, err := readPreWriteBytes(trackedPath)
		if err != nil {
			log.Warnf("failed to read stale file for backup path=%v tool=%v error=%v", trackedPath, tc.Name, err)
			return fileBackupOutcome{}
		}
		if !existed || len(data) == 0 {
			return fileBackupOutcome{}
		}
		backup, err := p.fileBackups.Backup(trackedPath, tc.Name, data)
		if err != nil {
			log.Warnf("failed to create stale file backup path=%v tool=%v error=%v", trackedPath, tc.Name, err)
			return fileBackupOutcome{}
		}
		return fileBackupOutcome{Records: nonEmptyBackupRecords(backup)}
	case tools.NameDelete:
		if deleteLocks == nil || len(deleteLocks.paths) == 0 {
			return fileBackupOutcome{}
		}
		backups := make([]fileBackupRecord, 0, len(deleteLocks.locked))
		for _, locked := range deleteLocks.locked {
			if !locked.backupRequired || locked.symlink {
				continue
			}
			path := locked.path
			data, existed, err := readPreWriteBytes(path)
			if err != nil {
				log.Warnf("failed to read deleted file for backup path=%v tool=%v error=%v", path, tc.Name, err)
				continue
			}
			if !existed {
				continue
			}
			backup, err := p.fileBackups.Backup(path, tc.Name, data)
			if err != nil {
				log.Warnf("failed to create deleted file backup path=%v tool=%v error=%v", path, tc.Name, err)
				continue
			}
			if backup.Path != "" {
				backups = append(backups, backup)
			}
		}
		return fileBackupOutcome{Records: backups}
	default:
		return fileBackupOutcome{}
	}
}

func (p toolExecutionPipeline) backupRiskyPatchState(tc message.ToolCall, stale bool, sources []fileBackupSource) fileBackupOutcome {
	if p.fileBackups == nil || !stale {
		return fileBackupOutcome{}
	}
	var records []fileBackupRecord
	for _, source := range sources {
		if len(source.Data) == 0 {
			continue
		}
		backup, err := p.fileBackups.Backup(source.Path, tc.Name, source.Data)
		if err != nil {
			log.Warnf("failed to create stale file backup path=%v tool=%v error=%v", source.Path, tc.Name, err)
			continue
		}
		if backup.Path != "" {
			records = append(records, backup)
		}
	}
	return fileBackupOutcome{Records: records}
}

func nonEmptyBackupRecords(backup fileBackupRecord) []fileBackupRecord {
	if strings.TrimSpace(backup.Path) == "" {
		return nil
	}
	return []fileBackupRecord{backup}
}

func toolPathFromArgs(args json.RawMessage) string {
	var parsed struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(llm.UnwrapToolArgs(args), &parsed) != nil {
		return ""
	}
	return parsed.Path
}

func applySpeculativeFileState(execResult *ToolExecutionResult, registry *tools.Registry, tc message.ToolCall, result, baseDir string, readObservation tools.ReadObservation, hooks *speculativeToolHooks) {
	switch tc.Name {
	case tools.NameRead:
		execResult.FileState = buildObservedReadFileState(readObservation)
	case tools.NameEdit:
		if path := trackedEditPathFromArgs(tc.Args, baseDir); path != "" {
			execResult.FileState = buildLocalizedWriteFileState(path, execResult.PreContent)
		}
	case tools.NameApplyPatch:
		if hooks != nil && hooks.fileState != nil {
			execResult.FileState = hooks.fileState()
		}
	case tools.NameWrite:
		if path := toolPathFromArgs(tc.Args); path != "" {
			if resolved, err := tools.ResolveToolPathInDir(path, baseDir); err == nil {
				execResult.FileState = buildWriteFileState(resolved)
			}
		}
	case tools.NameDelete:
		execResult.FileState = buildDeleteFileStateFromResultInDir(result, baseDir)
	}
	if (tc.Name == tools.NameWrite || tc.Name == tools.NameEdit || tc.Name == tools.NameApplyPatch) && execResult.PreFilePath != "" {
		execResult.LSPReviews = speculativeWriteToolLSPReviews(registry, tc.Name, execResult.PreFilePath)
	}
	if tc.Name == tools.NameApplyPatch {
		execResult.LSPReviews = lspReviewsForFileState(registry, tc.Name, execResult.FileState)
	}
}

func lspReviewsForFileState(registry *tools.Registry, toolName string, state *message.ToolFileState) []message.LSPReview {
	if state == nil {
		return nil
	}
	var reviews []message.LSPReview
	for _, write := range state.Writes {
		reviews = append(reviews, speculativeWriteToolLSPReviews(registry, toolName, write.Path)...)
	}
	return reviews
}

func trackedEditPathFromArgs(raw json.RawMessage, baseDir string) string {
	return tools.ExtractEditPathFromArgsInDir(llm.UnwrapToolArgs(raw), baseDir)
}

// shellResultPreviewBytes bounds the inline preview of Shell and JobOutput
// results. It is a preview budget, not a data cap: the full text stays in the
// saved artifact, and the smaller preview keeps repetitive command output from
// crowding the context. A truncated JobOutput result is saved as its own
// artifact even though the job also writes a log file: the job log rotates in
// place once it reaches its size cap and is pruned after a week, so it cannot
// be the restore address a truncation marker promises for the session's
// lifetime, while the artifact never changes.
const shellResultPreviewBytes = 16 * 1024

func formatToolExecutionOutput(result, sessionDir, artifactKey, toolName string, execErr error, guidance string) string {
	if toolName == tools.NameQuestion || toolName == tools.NameRead {
		return tools.NormalizeEmptySuccessOutput(toolName, result, execErr)
	}
	opts := tooloutput.Options{ArtifactKey: artifactKey}
	if toolName == tools.NameShell || toolName == tools.NameJobOutput {
		opts.MaxBytes = shellResultPreviewBytes
	}
	truncated := tooloutput.Truncate(result, sessionDir, opts)
	content := tools.NormalizeEmptySuccessOutput(toolName, truncated.Content, execErr)
	return tooloutput.AppendArtifactGuidance(content, truncated, guidance)
}

func wrapStaleEditError(err error) error {
	return fmt.Errorf("%w: file changed on disk since it was last read; hunk may be based on stale content. Re-read the target area and retry with current contents", err)
}

func toolCallArtifactKey(tc message.ToolCall) string {
	artifactKey := strings.TrimSpace(tc.ID)
	if artifactKey == "" {
		artifactKey = tc.Name + "-anonymous"
	}
	return artifactKey
}

func logToolPermissionDenied(prefix, agentID, toolName, matchArgument string) {
	if prefix != "" {
		log.Warnf("%s tool call denied by permission agent=%v tool=%v argument=%v", prefix, agentID, toolName, matchArgument)
		return
	}
	log.Warnf("tool call denied by permission tool=%v argument=%v", toolName, matchArgument)
}

func logToolRejectedByUser(prefix, agentID, toolName, matchArgument, denyReason string) {
	if prefix != "" {
		log.Infof("%s tool call rejected by user agent=%v tool=%v argument=%v deny_reason=%v", prefix, agentID, toolName, matchArgument, denyReason)
		return
	}
	log.Infof("tool call rejected by user tool=%v argument=%v deny_reason=%v", toolName, matchArgument, denyReason)
}

func commitPromotedReadToolSideEffects(track *filelock.FileTracker, agentID, toolName, result string, fileState *message.ToolFileState) {
	if toolName != tools.NameRead || track == nil || fileState == nil || len(fileState.Reads) != 1 {
		return
	}
	read := fileState.Reads[0]
	path := strings.TrimSpace(read.Path)
	hash := strings.TrimSpace(read.SHA256)
	if path == "" || hash == "" || !read.Exists {
		return
	}
	track.TrackCommittedSnapshot(path, agentID, hash)
	if requesttrim.ReadResultShowsWholeFile(result) {
		track.TrackObservedSnapshot(path, agentID, hash)
	}
}

type finalizedToolBatchKey struct{}

// Only the dispatcher may mark a batch after the assistant intent barrier.
func withFinalizedToolBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, finalizedToolBatchKey{}, true)
}

// Preparation observes freeze independently from the execution context.
func executionPreparationContext(ctx context.Context, frozen <-chan struct{}) (context.Context, func()) {
	preparation, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		select {
		case <-frozen:
			cancel()
		case <-done:
		case <-ctx.Done():
		}
	}()
	return preparation, func() { close(done); cancel() }
}
