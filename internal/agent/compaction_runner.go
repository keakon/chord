package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/pathutil"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func (a *MainAgent) scheduleCompaction(manual bool, userGuidance string) bool {
	ok, _ := a.scheduleCompactionPlan(manual, userGuidance)
	return ok
}

// scheduleCompactionPlan starts a compaction and reports the plan id of the
// worker it started (0 when a compaction was already running). userGuidance is
// the optional /compact focus guidance; automatic triggers pass "".
func (a *MainAgent) scheduleCompactionPlan(manual bool, userGuidance string) (bool, uint64) {
	if a.sessionExecutionPaused() {
		return false, 0
	}
	if err := a.transcriptPublicationUncertain(); err != nil {
		// A rewrite must not start while an earlier staged publication is
		// unresolved: it could destroy the only target-prefix proof.
		log.Warnf("context compaction refused while the transcript publication is unresolved error=%v", err)
		if manual {
			a.emitToTUI(ErrorEvent{Err: err})
		}
		return false, 0
	}
	if a.IsCompactionRunning() {
		log.Debugf("context compaction already in progress; skipping duplicate schedule manual=%v", manual)
		if manual {
			a.emitToTUI(InfoEvent{Message: "Context compaction is already in progress"})
		}
		return false, 0
	}
	snapshot := a.ctxMgr.Snapshot()
	a.fireBeforeCompressHook(snapshot, manual)
	planID, target := a.nextCompactionPlan()
	trigger := compactionTriggerUsageDriven
	if manual {
		trigger = compactionTriggerManual
	}
	a.scheduleCompactionAsync(snapshot, planID, target, trigger, userGuidance)
	return true, planID
}

// scheduleCompactionAsync starts a non-blocking compaction. The main event loop
// continues processing events while compaction runs in the background.
//
// Manual /compact uses a compactionResumeIdle continuation: when the summary
// is applied the agent goes back to idle and waits for the user. Automatic
// compaction (usage-driven / threshold-based) uses compactionResumeAutoContinue
// so the agent proactively spawns a new LLM turn with the compacted context
// after the summary is applied — otherwise the work would silently stall the
// moment auto compaction succeeds while no fresh user input is queued.
func (a *MainAgent) scheduleCompactionAsync(snapshot []message.Message, planID uint64, target compactionTarget, trigger compactionTrigger, userGuidance string) {
	resumeKind := compactionResumeAutoContinue
	if trigger == compactionTriggerManual {
		resumeKind = compactionResumeIdle
	}
	a.startCompactionAsyncWithContinuation(snapshot, planID, target, trigger, continuationPlan{kind: resumeKind, turnEpoch: target.turnEpoch}, trigger == compactionTriggerManual, userGuidance)
}

// Draft production must reach a terminal event within this window. The
// summarize calls derive their own 5-minute timeouts from the draft context
// (one initial call plus one validation-repair retry), so the deadline and
// user cancellation interrupt them mid-request; the remaining steps are local
// file I/O. The watchdog grace covers a goroutine stuck in a call that ignores
// context cancellation (e.g. blocking file-lock or filesystem I/O): after it
// fires, a synthetic failure event releases the compaction state so automatic
// compaction can trigger again.
const (
	compactionDraftTimeout  = 12 * time.Minute
	compactionWatchdogGrace = time.Minute
	// compactionKeepAliveInterval is how often the keep-alive re-emits the
	// compacting activity during a compaction LLM request. Compaction progress
	// events only reach the TUI pill (the headless control plane drops them),
	// so without this heartbeat a long compaction leaves gateway-side
	// last-activity timestamps frozen until the 5-minute request timeout.
	compactionKeepAliveInterval = 30 * time.Second
)

// errCompactionWatchdog is the synthetic failure emitted when the draft
// goroutine never reaches a terminal event. It classifies as transient like
// other timeouts so the failure breaker still allows a retry.
var errCompactionWatchdog = errors.New("compaction draft production timed out (watchdog)")

// compactionActivityDetail is the stable detail string carried by every
// compaction-originated compacting activity emission.
const compactionActivityDetail = "context"

// compactionWorkerInput carries every schedule-time capture the draft
// goroutine consumes. The worker must not read live MainAgent state: the
// archived head, the evidence slice and the runtime snapshot sections (todos,
// sub-agents, background jobs) must all describe the same moment, mirroring
// the frozen-barrier discipline the model-driven path enforces.
type compactionWorkerInput struct {
	snapshot          []message.Message
	planID            uint64
	target            compactionTarget
	headSplit         int
	profile           compactionProfile
	manual            bool
	originalRequest   string
	evidenceItems     []evidenceItem
	archiveMeta       compactionArchiveMeta
	todos             []tools.TodoItem
	subAgents         []SubAgentInfo
	backgroundObjects []recovery.BackgroundObjectState
	jobSnapshotAt     time.Time
	// userGuidance is the optional focus guidance captured from the /compact
	// argument at schedule time. It only shapes the summarizer's emphasis;
	// automatic compactions and restarted workers without an armed command
	// carry "".
	userGuidance string
}

func (a *MainAgent) startCompactionAsyncWithContinuation(snapshot []message.Message, planID uint64, target compactionTarget, trigger compactionTrigger, continuation continuationPlan, manual bool, userGuidance string) {
	if a.sessionExecutionPaused() {
		return
	}
	a.recordCompactionLifecycleEvent("started", map[string]string{"trigger": trigger.analyticsName(), "message_count": strconv.Itoa(len(snapshot))})
	// Runtime snapshot inputs are read on the event loop together with the
	// evidence slice (which owns the tracker discipline) so the checkpoint's
	// runtime sections describe the same moment as the archived head instead
	// of a later build-time re-read.
	todos := a.GetTodos()
	subAgents := a.taskInfosForCompaction()
	backgroundObjects, jobSnapshotAt := jobStatesForSnapshotWithTime(a.SessionDir())
	// evidenceItemsForCompaction reads the event-loop-owned evidence tracker;
	// capture the slice here and hand it to the worker so the draft never
	// touches the tracker from another goroutine.
	evidenceItems := a.evidenceItemsForCompaction(a.ctxMgr.GetMaxTokens())
	profile := a.resolveCompactionProfile(todos, subAgents, backgroundObjects, evidenceItems)
	if a.configuredCompactionProfile() == compactionProfileAuto && continuationRequiresRawTail(continuation.kind) {
		profile = compactionProfileContinuation
	}
	headSplit := compactionHeadSplitForProfile(a.ctxMgr, profile, snapshot, a.ctxMgr.GetMaxTokens())
	headSplit = responsesSteerCompactionHeadSplit(snapshot, headSplit)
	// Read the original request on the event loop: captureOriginalFirstUserHint
	// consults the usage ledger and the pre-rewrite session log, and must not
	// race the apply step that replaces both.
	originalRequest := a.captureOriginalFirstUserHint()
	// Capture the archive metadata on the event loop: the worker exports the
	// head to the session directory and stamps model/project/session identity,
	// and must not read live MainAgent fields from its goroutine. The command's
	// focus guidance (already validated and trimmed by the caller) is schedule
	// input like the rest of the capture, so it rides on the same snapshot.
	archiveMeta := a.captureCompactionArchiveMeta()
	archiveMeta.userGuidance = userGuidance

	ctx, cancel := context.WithTimeout(a.parentCtx, compactionDraftTimeout)
	// The worker may outlive the turn that scheduled it because compaction runs
	// in parallel with the main request. Capture the scheduler's turn state now
	// instead of reading whichever turn happens to be current at HTTP dispatch.
	ctx = llm.WithResponsesTurnState(ctx, a.currentTurnResponsesState())
	a.beginCompactionState(planID, target, trigger, continuation, headSplit, cancel)
	if a.ctxMgr != nil {
		a.notePressureStage(pressureStageCompacting, a.currentOverlayWindowKey())
	}
	if a.walltime != nil {
		a.walltime.startCompactionAt(planID, a.currentAgentName(), target.turnID)
		ctx = withCompactionUsageTarget(ctx, a.walltime, planID)
	}

	a.emitCompactionSlotActivity()
	a.emitToTUI(a.compactionStatusEvent(CompactionStatusStarted, ""))
	input := compactionWorkerInput{
		snapshot:          snapshot,
		planID:            planID,
		target:            target,
		headSplit:         headSplit,
		profile:           profile,
		manual:            manual,
		originalRequest:   originalRequest,
		evidenceItems:     evidenceItems,
		archiveMeta:       archiveMeta,
		todos:             todos,
		subAgents:         subAgents,
		backgroundObjects: backgroundObjects,
		jobSnapshotAt:     jobSnapshotAt,
		userGuidance:      userGuidance,
	}
	a.compactionWg.Add(1)
	go func(ctx context.Context, input compactionWorkerInput) {
		defer a.compactionWg.Done()
		defer cancel()

		// Watchdog: if this goroutine never reaches a terminal event (stuck in
		// a call that ignores ctx), emit a synthetic failure so the event loop
		// releases the compaction state. A late genuine Ready/Failed event is
		// then ignored by the plan-ID stale checks in its handler.
		draftDone := make(chan struct{})
		defer close(draftDone)
		go func() {
			timer := time.NewTimer(compactionDraftTimeout + compactionWatchdogGrace)
			defer timer.Stop()
			select {
			case <-draftDone:
			case <-timer.C:
				log.Errorf("compaction draft watchdog fired plan_id=%v head_split=%v", input.planID, input.headSplit)
				a.sendEvent(Event{Type: EventCompactionFailed, Payload: &compactionFailure{planID: input.planID, target: input.target, err: errCompactionWatchdog}})
			}
		}()

		draft, err := a.produceCompactionDraftAsync(ctx, input)
		if err != nil {
			a.sendEvent(Event{Type: EventCompactionFailed, Payload: &compactionFailure{planID: input.planID, target: input.target, err: err, absHistoryPath: getAbsHistoryPathFromDraft(draft)}})
			return
		}
		if draft != nil {
			draft.PlanID = input.planID
			draft.Target = input.target
			draft.HeadSplit = input.headSplit
		}
		a.sendEvent(Event{Type: EventCompactionReady, Payload: draft})
	}(ctx, input)
}

func (a *MainAgent) maybeRunAutoCompaction() {
	if !a.autoCompactRequested.Load() {
		return
	}
	// The arm can predate the model the sidebar has since realigned to: a
	// non-narrowing fallback boundary commits nothing, and the gate-side
	// re-evaluation only runs when a request is prepared — a round can end
	// without any further request. Re-apply the per-model compaction config so
	// the decision below reads the current model's line; an armed request that
	// line no longer justifies is cleared instead of force-compacting the
	// wider window.
	a.applyModelCompactionConfig()
	decision := a.ctxMgr.AutoCompactDecision()
	if decision.UsageState == ctxmgr.ContextUsageEstimated {
		// The request was armed by an observed threshold crossing. A missing or
		// retired reading cannot revoke that evidence; wait for provider usage or
		// an explicit window reset.
		return
	}
	if !decision.ShouldCompact {
		log.Infof("automatic context compaction request cleared before idle compaction last_input_tokens=%v threshold_tokens=%v input_budget=%v reserved_input=%v usable_input_budget=%v compaction_budget=%v usable_compaction_budget=%v threshold=%v", decision.LastInputTokens, decision.ThresholdTokens, decision.InputBudget, decision.ReservedInput, decision.UsableInputBudget, decision.CompactionBudget, decision.UsableCompactionBudget, decision.Threshold)
		a.clearUsageDrivenAutoCompactRequest()
		a.resetAutoCompactionFailureState()
		if a.contextPressureBelowReminderLine(decision, -1) {
			// A live manual /compact intent keeps its own notice row justified
			// even when usage falls back below the reminder line.
			if a.manualNoticeActive() {
				a.armContextNoticeCleanupExceptManual()
			} else {
				a.armContextNoticeCleanup()
			}
		}
		return
	}
	if a.isUsageDrivenAutoCompactSuppressed() {
		log.Debugf("automatic context compaction suppressed after repeated failures suppressed_until_turn=%v current_turn=%v", a.autoCompactFailureState.SuppressedUntilTurn, a.usageDrivenAutoCompactCheckTurn())
		return
	}
	if a.IsCompactionRunning() {
		return
	}
	if a.turn != nil {
		log.Warn("automatic context compaction skipped: agent not idle")
		return
	}
	log.Infof("automatic context compaction starting from idle last_input_tokens=%v threshold_tokens=%v input_budget=%v reserved_input=%v usable_input_budget=%v compaction_budget=%v usable_compaction_budget=%v threshold=%v", decision.LastInputTokens, decision.ThresholdTokens, decision.InputBudget, decision.ReservedInput, decision.UsableInputBudget, decision.CompactionBudget, decision.UsableCompactionBudget, decision.Threshold)
	a.scheduleCompaction(false, "")
}

// handleCompactCommand dispatches /compact with an optional focus guidance
// (the free-text remainder after the command word; whitespace-only counts as
// absent). Idle and model-invisible runs keep the plain runtime path; a busy
// run with a visible compact_context also arms the manual intent so the next
// request carries the imperative notice and the model can submit its
// checkpoint before the worker applies (see compaction_manual_intent.go). The
// guidance reaches both paths: the summarize prompt as an emphasis hint and
// the notice for the model-driven checkpoint; it never changes the checkpoint's
// required structure. busy mirrors handleMCPCommand: a true caller runs inside
// an active turn, so the handler must not settle the runtime on its own — the
// validation-failure path settles only when the command came in idle.
func (a *MainAgent) handleCompactCommand(guidance string, busy ...bool) {
	isBusy := len(busy) > 0 && busy[0]
	guidance = strings.TrimSpace(guidance)
	if runes := utf8.RuneCountInString(guidance); runes > maxCompactGuidanceRunes {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("/compact: focus guidance is %d runes; the limit is %d", runes, maxCompactGuidanceRunes)})
		if !isBusy {
			a.setIdleAndDrainPending()
		}
		return
	}
	if a.turn == nil || !a.compactContextVisible() {
		a.scheduleCompaction(true, guidance)
		return
	}
	if ok, planID := a.scheduleCompactionPlan(true, guidance); ok {
		a.armManualCompactionIntent(planID, guidance)
	}
}

// maxCompactGuidanceRunes bounds the /compact focus guidance. Longer input is
// rejected instead of truncated: a silently cut focus hint would steer the
// summary toward something the user did not ask for.
const maxCompactGuidanceRunes = 500

// produceCompactionDraftAsync archives the head, summarizes it, and builds the
// new message list. Safe to call from a background goroutine (read-only use of
// MainAgent fields + LLM / filesystem). Tail messages [headSplit:) are preserved
// by ReplacePrefixAtomic at apply time, so the draft only carries the summary.
// Every input arrives through the schedule-time compactionWorkerInput capture.
func (a *MainAgent) produceCompactionDraftAsync(ctx context.Context, input compactionWorkerInput) (*compactionDraft, error) {
	// Check for cancellation before starting expensive work
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	snapshot := input.snapshot
	manual := input.manual
	planID := input.planID
	target := input.target
	headSplit := input.headSplit
	profile := input.profile
	originalRequest := input.originalRequest
	evidenceItems := input.evidenceItems
	archiveMeta := input.archiveMeta
	todos := input.todos
	subAgents := input.subAgents
	backgroundObjects := input.backgroundObjects
	jobSnapshotAt := input.jobSnapshotAt

	if len(snapshot) < 4 {
		return &compactionDraft{
			Skip:           true,
			TooFewMessages: true,
			InfoMessage:    "Not enough history to compact.",
			Manual:         manual,
			PlanID:         planID,
			Target:         target,
		}, nil
	}

	if headSplit <= 0 {
		return &compactionDraft{
			Skip:         true,
			SmallContext: true,
			InfoMessage:  "Cannot find a safe compaction boundary; nothing to compact.",
			Manual:       manual,
			PlanID:       planID,
			Target:       target,
		}, nil
	}

	consumedBackground := collectConsumedBackgroundResults(snapshot, "")
	visibleSnapshot := consumedBackground.project(snapshot)
	visibleHead := consumedBackground.project(snapshot[:headSplit])
	visibleHeadSplit := len(visibleHead)
	headSnapshot := compactionMessages(visibleHead)

	evidenceItems = applyCompactionProfileToEvidence(profile, evidenceItems)
	// Anchors are inherited from the previous checkpoint rather than re-derived,
	// so recursive compaction cannot erode the original request or a standing
	// constraint one summary at a time.
	sessionAnchors := buildCompactionAnchors(latestCompactionAnchors(visibleSnapshot), originalRequest, evidenceItems)
	recentTail := compactionMessages(visibleSnapshot[visibleHeadSplit:])
	keyFiles := extractCompactionKeyFileCandidates(visibleSnapshot, a.effectiveToolBaseDir(), 8)
	head, evidenceMsgs := splitMessagesForCompactionWithSelections(headSnapshot, nil, evidenceItems)
	if len(head) == 0 {
		return &compactionDraft{
			Skip:         true,
			SmallContext: true,
			InfoMessage:  "Current context is already small enough; nothing to compact.",
			Manual:       manual,
			PlanID:       planID,
			Target:       target,
		}, nil
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	index, indexErr := a.nextCompactionIndexForAgent(archiveMeta.sessionDir)
	if indexErr != nil {
		return nil, fmt.Errorf("determine compaction index: %w", indexErr)
	}

	// head is the filtered archive view; the refs must cover the raw prefix
	// the apply validates against.
	absHistoryPath, sourceRefs, sourceFingerprint, err := a.exportCompactionHistory(head, snapshot[:headSplit], index, evidenceItemTopics(evidenceItems), archiveMeta)
	if err != nil {
		return nil, fmt.Errorf("export compacted history: %w", err)
	}
	absHistoryMetaPath := compactionHistoryMetaPath(absHistoryPath)
	transactionID := fmt.Sprintf("%d-%d", planID, index)
	if manifestErr := writeCompactionTransactionManifest(archiveMeta.sessionDir, compactionTransactionManifest{TransactionID: transactionID, SourceFingerprint: sourceFingerprint, ArchivePath: absHistoryPath, ArchiveMetaPath: absHistoryMetaPath, TranscriptIndex: index, Status: compactionTransactionPrepared}); manifestErr != nil {
		return nil, fmt.Errorf("write compaction transaction: %w", manifestErr)
	}
	// Any failure after the archive is written must remove it: a cancelled
	// worker otherwise leaves orphan history-*.md / .status.json files behind.
	historyCommitted := false
	defer func() {
		if !historyCommitted {
			cleanupOrphanCompactionFiles(absHistoryPath)
			_ = os.Remove(compactionTransactionManifestPath(archiveMeta.sessionDir, transactionID))
		}
	}()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	summaryMode := message.CompactionSummaryModeModelSummary
	backendName := CompactionBackendGeneric
	modelRef := ""
	keepAlive := newCompactionKeepAlive(a)
	defer keepAlive.Stop()
	summaryText, usedModel, summarizeErr := a.summarizeCompactionHead(ctx, head, pathutil.AbbreviateHome(absHistoryPath), evidenceItems, recentTail, todos, subAgents, backgroundObjects, sessionAnchors, input.userGuidance)
	if errors.Is(summarizeErr, errCompactionSummaryProjection) {
		return nil, fmt.Errorf("preserve history after invalid summary projection: %w", summarizeErr)
	}
	// The authoritative latest request is resolved once, from the whole
	// transcript: it may live in the preserved tail or be inherited from the
	// previous checkpoint. The structured fallback derives its objective, todo
	// classification and next step from it, the truncate-only fallback its
	// request and todo classification, and the recovery state below
	// writes the same anchor into Current User Request for every mode.
	latestRequest := resolveLatestUserRequestAnchor(visibleSnapshot)
	if summarizeErr != nil {
		summaryMode = message.CompactionSummaryModeStructuredFallback
		modelRef = "fallback"
		input, inputErr := a.buildCompactionInputWithOptions(head, a.ctxMgr.GetMaxTokens(), evidenceItems, recentTail, sessionAnchors)
		if errors.Is(inputErr, errCompactionSummaryProjection) {
			return nil, fmt.Errorf("preserve history after invalid fallback projection: %w", inputErr)
		}
		if inputErr == nil {
			input.EvidenceItems = evidenceItems
			input.OriginalRequestSource = checkpointRequestSource(originalRequest)
			summaryText = buildStructuredFallbackSummary(pathutil.AbbreviateHome(absHistoryPath), input, latestRequest, summarizeErr, keyFiles, todos, subAgents)
		} else {
			summaryMode = message.CompactionSummaryModeTruncateOnly
			summaryText = buildTruncateOnlySummary(pathutil.AbbreviateHome(absHistoryPath), latestRequest, summarizeErr, keyFiles, todos, subAgents)
		}
	} else {
		modelRef = usedModel
	}
	// The model may classify todos by relevance, but it must not be able to
	// erase the runtime's complete todo state from the durable checkpoint.
	summaryText = ensureCompactionTodoSnapshot(summaryText, todos)
	// Active workers are the same kind of runtime fact: the model may restate
	// the snapshot it was given, but must not be able to drop a delegated task
	// from the checkpoint. The deterministic rendering below replaces the
	// model's section in place; it is idempotent for the fallback paths, which
	// already render the authoritative section themselves.
	summaryText = ensureCompactionSubAgentSnapshot(summaryText, subAgents)
	// Live background jobs are the third runtime-owned snapshot: the model was
	// shown the objects but cannot know their live state, and after the reset
	// the job handles are gone from the transcript. Rendering from the frozen
	// capture also keeps the snapshot_at label and the deadline remaining
	// consistent with the moment the states were read.
	summaryText = ensureActiveBackgroundJobSnapshot(summaryText, backgroundObjects, jobSnapshotAt)
	// These bounded machine sections describe the archived work and the
	// repository at build time. Later observations take precedence.
	summaryText = applyCheckpointMachineState(summaryText, headSnapshot, buildCheckpointRepositoryState(ctx, a.workDir()), func(text string) int {
		return estimateMessageTokens(a.ctxMgr, message.Message{Role: message.RoleUser, Content: text})
	})

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	historyChain, historyMetas, err := listCheckpointHistoryReferences(archiveMeta.sessionDir, absHistoryPath)
	if err != nil {
		return nil, fmt.Errorf("list history references: %w", err)
	}
	// The checkpoint lists the archived history files as a content map (path +
	// topics) so the model knows what each archive covers and can read the exact
	// archive back by its stable relative address. Archives still pending apply
	// (a concurrently cancelled draft whose cleanup has not landed) are left
	// out; only this draft's own archive is listed while pending.
	historyRefs := formatHistoryMapLines(historyChain, historyMetas)
	summaryText = ensureCompactionSummaryKeyFiles(strings.TrimSpace(summaryText), keyFiles)
	// The archived head is the only place a loaded skill's instructions ever
	// existed (the system prompt lists names, not bodies), so the checkpoint
	// records the names before the head goes away. Runtime-owned like the todo
	// snapshot above: whatever the summarizer wrote is replaced.
	skillNames, skillsOmitted := collectCheckpointSkillNames(headSnapshot)
	summaryText = ensureCheckpointSkillsSection(summaryText, skillNames, skillsOmitted, checkpointModelLoadable(a.callableSkillsSnapshot()))
	// The runtime owns the continuation state a weak or fallback summary must
	// not drop: the authoritative latest request (a Done rejected reason
	// included) and the tool calls whose results never reached the transcript.
	// Every mode below — model summary, structured fallback, truncate-only —
	// composes the same runtime-owned state here.
	summaryText = applyCompactionRecoveryState(summaryText, buildCompactionRecoveryStateWithAnchor(latestRequest, headSnapshot))
	// A prior checkpoint inside the archived head is carried forward verbatim
	// as a final section, so the checkpoint that replaces it always references
	// the structured content of the one before (recursive compaction must not
	// erode it one summary at a time). The append runs on every mode — the
	// model summary, the structured fallback, and the truncate-only fallback —
	// because the guarantee is deterministic, not summarizer-dependent.
	summaryText = appendPriorCheckpointCarry(summaryText, latestPriorCheckpointBody(head))
	// Anchor coherence (duplicate, co-existing, or mutually contradictory
	// active/superseded constraints) is a diagnostic, not a gate: refusing the
	// checkpoint here would leave the context that triggered compaction growing
	// unchecked, which is worse than shipping a checkpoint with a redundant
	// constraint line. Problems go to the log only — they are maintainer-facing
	// and must not reach the model or the UI as conversation text.
	if problems := verifyAnchorsCoherence(sessionAnchors); len(problems) > 0 {
		log.Warnf("compaction checkpoint anchor coherence problems: %v", problems)
	}
	// The newest real user messages of the archived head (and any dangling
	// interrupted reply) are kept verbatim inside the checkpoint within the
	// retention budget, so the continuation can resume the actual work
	// boundary without re-reading the archives.
	retainedRecent := renderCheckpointRetainedRecentMessages(headSnapshot, compactRetainRecentUserMessages, a.effectiveCompactionRetainRecentTokens(), func(text string) int {
		return estimateMessageTokens(a.ctxMgr, message.Message{Role: message.RoleUser, Content: text})
	})
	checkpointContent := buildCompactionCheckpointMessage(withCompactionAnchors(summaryText, sessionAnchors), historyRefs, summaryMode, evidenceItems, retainedRecent)
	checkpointKeyFiles := extractCompactionKeyFiles(checkpointContent, a.effectiveToolBaseDir())
	keyFileRevisions := captureCompactionFileRevisions(checkpointKeyFiles, a.resolveCheckpointFilePath)
	contextSummaryMsg := message.Message{
		Role:                     "user",
		Content:                  checkpointContent,
		IsCompactionSummary:      true,
		CompactionSummaryMode:    summaryMode,
		CompactionManual:         manual,
		CompactionFileRevisions:  keyFileRevisions,
		CompactionRequestSources: buildCheckpointRequestSources(checkpointContent, headSnapshot, originalRequest, evidenceItems),
	}

	// Async mode: NewMessages only contains [summary + evidence], no recentTail
	newMessages := []message.Message{contextSummaryMsg}

	historyCommitted = true
	return &compactionDraft{
		PlanID:                planID,
		Target:                target,
		NewMessages:           newMessages,
		HeadSplit:             headSplit,
		Index:                 index,
		AbsHistoryPath:        absHistoryPath,
		AbsHistoryMetaPath:    absHistoryMetaPath,
		SourceRefs:            sourceRefs,
		SourceFingerprint:     sourceFingerprint,
		TransactionID:         transactionID,
		TransactionSessionDir: archiveMeta.sessionDir,
		SummaryMode:           summaryMode,
		Backend:               backendName,
		Profile:               string(profile),
		ModelRef:              modelRef,
		SummarizeErr:          summarizeErr,
		Manual:                manual,
		ArchivedCount:         len(head),
		EvidenceCount:         len(evidenceItems),
		EvidenceArtifacts:     len(evidenceMsgs),
	}, nil
}

func (a *MainAgent) fireBeforeCompressHook(snapshot []message.Message, manual bool) {
	beforeData := map[string]any{
		"message_count":  len(snapshot),
		"context_tokens": a.ctxMgr.LastInputTokens(),
		"target_tokens":  a.ctxMgr.GetMaxTokens(),
		"manual":         manual,
	}
	if _, err := a.fireHook(a.parentCtx, hook.OnBeforeCompress, 0, beforeData); err != nil {
		log.Warnf("on_before_compress hook error error=%v", err)
	}
}

// applyCompactionDraft commits a draft produced by produceCompactionDraftAsync,
// using ReplacePrefixAtomic to preserve tail messages added during compaction.
func (a *MainAgent) applyCompactionDraft(d *compactionDraft) error {
	if d == nil || d.Skip {
		a.clearUsageObservation()
		a.clearUsageDrivenAutoCompactRequest()
		a.resetAutoCompactionFailureState()
		if d != nil && d.Manual {
			// A manual skip is a legitimate terminal state: the user's request
			// has its answer (nothing to compact), so the intent and its
			// notice die here. No retry, no restart.
			a.clearManualCompactionIntentAndWithdrawNotice()
			if d.InfoMessage != "" {
				a.emitToTUI(InfoEvent{Message: d.InfoMessage})
			}
		}
		return nil
	}

	err := a.applyCompactionDraftAsync(d)
	if err != nil && d.Manual {
		// A failed manual apply is terminal, just like a failed summary worker.
		// Keep displaced model-driven checkpoints eligible for the manual fallback.
		a.clearManualCompactionIntentAndWithdrawNotice()
	}
	return err
}

// applyCompactionDraftAsync applies a compaction draft using ReplacePrefixAtomic,
// preserving tail messages that were added during the async compaction goroutine.
func (a *MainAgent) applyCompactionDraftAsync(d *compactionDraft) (applyErr error) {
	if a.questions.failed || a.questions.active != nil {
		return errQuestionHistoryRewriteUnsettled
	}
	transactionCommitted := false
	if d.TransactionID != "" {
		defer func() {
			if transactionCommitted {
				return
			}
			if errors.Is(applyErr, errCompactionTranscriptUncertain) {
				// The prepared manifest, backup and staging file are the evidence a
				// restore replays. Recording an abort here would claim the rewrite
				// never touched main.jsonl and erase the only proof of its state.
				log.Warnf("keeping compaction transaction evidence after an unresolved publication transaction_id=%v", d.TransactionID)
				return
			}
			if err := updateCompactionTransactionStatus(d.TransactionSessionDir, d.TransactionID, compactionTransactionAborted); err != nil {
				log.Warnf("failed to abort compaction transaction transaction_id=%v error=%v", d.TransactionID, err)
			}
			// The failed apply is terminal: the manifest has no further
			// reconciliation role (reconcile only ever flips prepared
			// manifests) and must not accumulate in the session dir.
			removeCompactionTransactionManifest(d.TransactionSessionDir, d.TransactionID)
		}()
	}
	headSplit := responsesSteerCompactionHeadSplit(a.ctxMgr.Snapshot(), d.HeadSplit)
	// One snapshot serves every pre-replace read below: the apply runs on the
	// event loop, the only ctxmgr appender, and nothing between here and
	// ReplacePrefixAtomic mutates the history except reconcileAfterFlush —
	// which runs after the last of these uses and keeps its own snapshot.
	current := a.ctxMgr.Snapshot()
	if d.SummaryMode == compactionSummaryModeModelDriven && d.RuntimeGeneration > 0 {
		// One transcript snapshot serves both staleness guards; the runtime
		// input capture below fetches only the four state slices the
		// fingerprint hashes (never the full barrier bundle), so the apply
		// never rebuilds the barrier for a fingerprint re-check.
		if currentGeneration := a.currentRequestBatch(current); currentGeneration != d.RuntimeGeneration {
			return fmt.Errorf("model-driven compaction draft is stale: runtime generation changed from %d to %d; new input was received after the checkpoint was prepared — process that input first, then retry compact_context", d.RuntimeGeneration, currentGeneration)
		}
		if d.RuntimeStateFingerprint != "" {
			currentRuntime := a.captureModelDrivenRuntimeInput()
			if modelDrivenRuntimeInputFingerprint(currentRuntime) != d.RuntimeStateFingerprint {
				return fmt.Errorf("model-driven compaction draft is stale: runtime state fingerprint changed; new input or state arrived after the checkpoint was prepared — process the new state first, then retry compact_context")
			}
		}
	}
	if len(d.SourceRefs) > 0 {
		started := time.Now()
		currentMessages := current
		if headSplit > len(currentMessages) {
			a.recordCompactionProvenanceEvent("boundary_mismatch", map[string]string{"source_ref_count": strconv.Itoa(len(d.SourceRefs)), "head_split": strconv.Itoa(headSplit), "current_message_count": strconv.Itoa(len(currentMessages)), "duration_us": strconv.FormatInt(time.Since(started).Microseconds(), 10)})
			return fmt.Errorf("compaction source boundary %d exceeds current message count %d", headSplit, len(currentMessages))
		}
		if err := validateCheckpointSourceRefs(d.SourceRefs, currentMessages[:headSplit]); err != nil {
			result := "source_identity_mismatch"
			if strings.Contains(err.Error(), "fingerprint changed") {
				result = "payload_fingerprint_mismatch"
			}
			a.recordCompactionProvenanceEvent(result, map[string]string{"source_ref_count": strconv.Itoa(len(d.SourceRefs)), "head_split": strconv.Itoa(headSplit), "current_message_count": strconv.Itoa(len(currentMessages)), "duration_us": strconv.FormatInt(time.Since(started).Microseconds(), 10)})
			return fmt.Errorf("validate compaction source provenance: %w", err)
		}
		if got := checkpointSourceFingerprint(d.SourceRefs); got != d.SourceFingerprint {
			a.recordCompactionProvenanceEvent("source_fingerprint_mismatch", map[string]string{"source_ref_count": strconv.Itoa(len(d.SourceRefs)), "head_split": strconv.Itoa(headSplit), "current_message_count": strconv.Itoa(len(currentMessages)), "duration_us": strconv.FormatInt(time.Since(started).Microseconds(), 10)})
			return fmt.Errorf("validate compaction source provenance: fingerprint changed")
		}
		a.recordCompactionProvenanceEvent("success", map[string]string{"source_ref_count": strconv.Itoa(len(d.SourceRefs)), "head_split": strconv.Itoa(headSplit), "current_message_count": strconv.Itoa(len(currentMessages)), "duration_us": strconv.FormatInt(time.Since(started).Microseconds(), 10)})
	} else {
		a.recordCompactionProvenanceEvent("legacy_unvalidated", map[string]string{"head_split": strconv.Itoa(headSplit)})
	}
	d.NewMessages = a.refreshCompactionFileRevisions(d.NewMessages)
	for i := range d.NewMessages {
		if d.NewMessages[i].IsCompactionSummary {
			d.NewMessages[i].CompactionDeliveredFiles = message.CollectDeliveredFiles(current[:min(max(0, headSplit), len(current))])
			break
		}
	}
	// Stamp the checkpoint message with the request batch of this apply — the
	// same value lastModelDrivenApplyBatch records below. RequestBatch is
	// otherwise only stamped on assistant messages, so after a restart whose
	// transcript is a lone checkpoint (archival apply left no live tail) the
	// restored counter would restart from 0 and read as a stale anchor,
	// re-admitting requests the interval gate meant to throttle. The stamp
	// keeps the persisted sequence continuous across the restart.
	applyBatch := a.currentRequestBatch(current)
	d.NewMessages[0].RequestBatch = applyBatch

	// Capture the original first user message BEFORE entering ReplacePrefixAtomic,
	// because the rewrite callback runs while ctxmgr's write lock is held and
	// cannot itself call Snapshot() (which RLocks the same mutex). The shared
	// snapshot keeps this lock-free with respect to ctxmgr.
	originalFirstUserHint := a.originalFirstUserHintFromSnapshot(current)
	// Measured before the replace so the apply log can report what durable
	// compaction actually reclaimed. Without it the only published number is
	// "archived N messages", which says nothing about the context those
	// messages occupied and cannot be compared against what request-level
	// reduction saves.
	tokensBeforeApply := estimateMessagesTokens(a.ctxMgr, current)
	var compactedMessages []message.Message

	// Use ReplacePrefixAtomic: replace [0, headSplit) with d.NewMessages,
	// preserving [headSplit:) as tail. The under callback atomically rewrites
	// the session file. The persistence pump is drained here, outside the
	// ctxmgr write lock: the rewrite's rename must observe a drained pump, but
	// waiting inside the callback would stall every Snapshot/Append reader for
	// the drain duration.
	a.flushPersist()
	if err := a.skillPublisher.reconcileAfterFlush(a.persist, a.ctxMgr.Snapshot(), a.ctxMgr.Append); err != nil {
		return err
	}
	if err := a.reconcileDirectoryInstructionsAfterFlush(); err != nil {
		return err
	}
	skillView := a.skillActivationView()
	var backupPath string
	questionHistory := a.ctxMgr.Snapshot()
	consumedBackground := collectConsumedBackgroundResults(questionHistory, "")
	// Mailbox delivery rows destroyed by the replace, and consumed background
	// results filtered out of it, are settled durably before that replace. The
	// replay IDs must be re-enqueued after the replace commits.
	mailboxReplayIDs, mailboxSettleErr := a.settleCompactionDroppedMailboxRows(questionHistory, headSplit, consumedBackground)
	if mailboxSettleErr != nil {
		return mailboxSettleErr
	}
	visibleQuestionHistory := consumedBackground.project(questionHistory)
	windowNumber := a.ctxMgr.CompactionWindowNumber() + 1
	err := a.ctxMgr.ReplacePrefixAtomic(headSplit, d.NewMessages, func(tail []message.Message) ([]message.Message, error) {
		// Build the complete new message list: prefix (summary + evidence) + tail
		visibleTail := consumedBackground.project(tail)
		newMessages := make([]message.Message, 0, len(d.NewMessages)+len(visibleTail))
		newMessages = append(newMessages, consumedBackground.project(d.NewMessages)...)
		newMessages = append(newMessages, visibleTail...)
		// A successful compaction starts a fresh context window. Pressure and
		// progress notices describe the old window and must not survive in the
		// checkpoint or its retained tail.
		newMessages = dropCompactionTransientNotices(newMessages)
		newMessages = retainQuestionFacts(visibleQuestionHistory, newMessages)
		newMessages = retainDirectoryInstructionFacts(visibleQuestionHistory, newMessages)
		activationHistory := append(append([]message.Message(nil), visibleQuestionHistory...), visibleTail...)
		for i := range newMessages {
			if newMessages[i].IsCompactionSummary {
				newMessages[i].CompactionWindowNumber = windowNumber
				newMessages[i].CompactionSkillActivation = buildSkillActivationCarry(activationHistory, skillView, skillActivationEpoch(activationHistory, skillView.TaskID)+1)
				break
			}
		}
		compactedMessages = newMessages

		// The target transcript fingerprint and the staged-rewrite evidence are
		// recorded BEFORE the session file is touched, inside the same replace
		// critical section. Both writes are durable and ordered (manifest first),
		// so a crash at any later point reconciles deterministically: the
		// manifest names the exact prefix that publication would produce and the
		// exact original transcript the backup must hold. Recording it after
		// ReplacePrefixAtomic returned would open a crash window in which a
		// committed rewrite still reconciles as aborted. The fingerprint is
		// supplied by the rewrite itself and hashes the exact JSONL records it
		// publishes, so both the raw-prefix recovery and the restore-side
		// fingerprint over the reloaded transcript match byte for byte.
		beforeWrite := func(evidence compactionRewriteEvidence) (string, error) {
			if d.TransactionID == "" {
				return compactionRewriteProtocolLegacy, nil
			}
			if err := recordCompactionRewriteEvidence(d.TransactionSessionDir, d.TransactionID, evidence); err != nil {
				return "", fmt.Errorf("record compaction transcript evidence: %w", err)
			}
			return compactionRewriteProtocolStagedAtomic, nil
		}

		// Rewrite session file atomically
		var rewriteErr error
		backupPath, rewriteErr = a.rewriteSessionAfterCompaction(d.Index, newMessages, originalFirstUserHint, beforeWrite)
		if rewriteErr != nil {
			return nil, fmt.Errorf("rewrite compacted session: %w", rewriteErr)
		}
		return newMessages, nil
	})
	if err != nil {
		return err
	}
	// ReplacePrefixAtomic succeeded: the in-memory context and main.jsonl now
	// hold the new checkpoint. This is the point of no return — nothing below
	// may fail the apply. A durable compaction's audit records (the txn
	// manifest) are best-effort after this point: if they cannot be written,
	// the apply still happened and the runtime must settle consistently with
	// the new transcript, so a failure is logged rather than reported to the
	// caller (which would otherwise treat the applied compaction as failed,
	// delete its still-referenced archive and skip the runtime settlement).
	// A manifest left in prepared state self-heals on the next restore: the
	// reconciliation re-checks its target fingerprint against the transcript.
	transactionCommitted = true
	confirmRetainedJobOutputReceipts(a.sessionDir, "", false, compactedMessages)
	if d.TransactionID != "" {
		if err := updateCompactionTransactionStatus(d.TransactionSessionDir, d.TransactionID, compactionTransactionCommitted); err != nil {
			log.Warnf("failed to commit compaction transaction transaction_id=%v error=%v", d.TransactionID, err)
		}
	}
	// The dropped rows are gone for good now: re-enqueue the unconsumed
	// mailbox messages that were never presented to the model so they are
	// delivered on a later dispatch (see requeueMailboxMessagesAfterCompaction).
	if len(mailboxReplayIDs) > 0 {
		a.requeueMailboxMessagesAfterCompaction(mailboxReplayIDs)
	}

	// Durable compaction rewrites the message prefix, so existing dynamic MCP
	// mount anchors cannot be replayed. Reset the mount bookkeeping at this
	// cold-cache boundary: the next build re-baselines every currently enabled
	// manual MCP tool into the top-level tools array, and enablements after
	// the boundary resume dynamic declarations against the compacted history.
	a.resetMCPMountSurface()
	// Everything after the session head is new now, so a pending Memory
	// commit costs only the reminder itself here.
	a.applyLoadedMemoryAtCacheBreak()

	// Rebuild the runtime evidence candidates from the complete compacted message
	// list (checkpoint + preserved tail), not just the checkpoint. The summary
	// itself is exempt (recordEvidenceFromMessage skips IsCompactionSummary), but
	// the latest user request / correction / tool error in the preserved tail must
	// re-enter the candidates so the next compaction cannot erode them away one
	// round at a time; the archived head is replaced by the checkpoint and never
	// re-scanned.
	a.resetRuntimeEvidenceFromMessages(compactedMessages)
	// Skill instructions only ever existed in the archived tool results, so the
	// invoked-skill state is recomputed from what survived the apply (the
	// checkpoint plus the preserved tail — a skill loaded in that tail is still
	// in context and stays marked). The checkpoint's `## Skills Invoked
	// Earlier` section is deliberately not counted: it records names, not
	// instructions, and a name is not what "invoked" claims.
	a.resetInvokedSkillsFromMessages(compactedMessages)
	// The applied analytics record runs before the interval anchor advances
	// below: it reports request_batches_since_last_apply against the previous
	// anchor, which is exactly what the reset just made history.
	a.recordCompactionAppliedAnalyticsEvent(d, headSplit, compactedMessages)
	if d.SummaryMode == compactionSummaryModeModelDriven {
		if d.ModelDrivenArgsFingerprint != "" {
			runtimeFingerprint := modelDrivenRuntimeInputFingerprint(a.captureModelDrivenRuntimeInput())
			a.lastModelDrivenCheckpointFingerprint = modelDrivenCheckpointFingerprint(d.ModelDrivenArgsFingerprint, runtimeFingerprint)
		}
		// A successful model-driven apply records its request batch as the new
		// interval anchor: the next model-driven request must wait
		// minModelDrivenApplyIntervalBatches batches. The anchor is assigned
		// BEFORE the applied transition persists its recovery snapshot, so the
		// snapshot that marks the proposal applied also carries the new anchor
		// — a crash between "applied saved" and "anchor saved" could otherwise
		// leave an applied record with the previous anchor on disk.
		a.lastModelDrivenApplyBatch = applyBatch
		a.transitionModelDrivenProposal(modelDrivenProposalApplied, "durable checkpoint applied")
	}
	// A durable apply starts a fresh compaction window: drop any overlay texts
	// queued for the pre-apply window (the reminder reported the old usage
	// baseline and the warning is moot once auto-compact applied). The next
	// beginMainLLMAfterPreparation re-queues against the new window claims.
	a.setPendingContextNoticeText(contextNoticePressure, "")
	a.setPendingContextNoticeText(contextNoticeWarning, "")
	// The apply ends the pressure cycle it was serving: the terminal reason is
	// "applied", not a window reset, and the cycle's durable row went away with
	// the rewrite above.
	a.endPressureCycle(pressureEndApplied)
	a.contextNoticesPersisted.Store(containsContextNotice(compactedMessages))
	a.disarmContextNoticeCleanup()
	// The apply itself — not the worker's history export — advances the
	// overlay window key, so requests dispatched while an async compaction is
	// still running (or was discarded) stay on the pre-apply window claim.
	a.compactionWindowGeneration++
	// Every durable apply — model-driven, usage-driven, or manual — clears the
	// skip-cooldown state and the threshold grace window: the prepared surface
	// the last low-gain verdict was computed on no longer exists, and the new
	// window re-derives its own grace from a fresh crossing.
	a.lastModelDrivenSkipBatch = 0
	a.lastModelDrivenSkipReason = ""
	a.clearCompactionGrace()
	a.resetContextReductionStats()
	a.clearPreparedReductionCache()
	if a.llmClient != nil {
		a.llmClient.ResetReplayCompatibility()
		a.llmClient.InvalidateRouting("context_compacted")
	}
	a.ctxMgr.ClearLastTokenUsage()
	// The next sample belongs to whichever model answers next.
	a.setUsageObservationModelRef("")
	// A model-driven apply's manifest removal is gated on durable evidence
	// that the applied proposal state and the new interval anchor were
	// actually persisted: the recovery snapshot carries both, and once it is
	// durably saved the committed manifest has no further reconcile role. If
	// the save fails, the apply still succeeded — nothing below may fail it —
	// but the manifest stays as the crash-window proof a restore reconciles
	// against. Other apply modes keep the best-effort save: their manifests
	// carry no proposal record to prove, so they are removed unconditionally
	// below.
	appliedSettlementDurable := true
	if d.SummaryMode == compactionSummaryModeModelDriven {
		if err := a.saveRecoverySnapshotChecked(); err != nil {
			appliedSettlementDurable = false
			log.Warnf("applied model-driven checkpoint but its recovery snapshot could not be saved; keeping the transaction manifest as the crash-window proof transaction_id=%v error=%v", d.TransactionID, err)
		}
	} else {
		a.saveRecoverySnapshot()
	}
	a.clearUsageDrivenAutoCompactRequest()
	a.resetAutoCompactionFailureState()
	// Any successful apply — manual, usage-driven, or a model checkpoint —
	// answers the manual /compact intent: the notice rows are gone with the
	// rewritten history above, so only the flag remains to clear.
	a.clearManualCompactionIntent()
	// The committed transaction record has served its purpose once the apply
	// settlement is durable: the crash-window reconciliation (restore
	// reconcileCompactionTransactions plus the model-driven proposal fix)
	// only ever needs it while the applied state was not persisted, which is
	// exactly the case where this removal did not run. Removing it here keeps
	// terminal manifests from accumulating in the session directory with
	// every compaction.
	if d.TransactionID != "" && appliedSettlementDurable {
		removeCompactionTransactionManifest(d.TransactionSessionDir, d.TransactionID)
	}
	if d.AbsHistoryMetaPath != "" {
		meta := compactionHistoryMeta{
			Version:           1,
			HistoryFile:       filepath.Base(d.AbsHistoryPath),
			Status:            compactionHistoryApplied,
			AppliedAt:         time.Now(),
			SourceRefs:        append([]checkpointSourceRef(nil), d.SourceRefs...),
			SourceFingerprint: d.SourceFingerprint,
		}
		if len(d.SourceRefs) > 0 {
			meta.SourceGeneration = d.SourceRefs[0].TranscriptGeneration
		}
		if existing, err := readCompactionHistoryMeta(d.AbsHistoryMetaPath); err == nil {
			if existing.Version != 0 {
				meta.Version = existing.Version
			}
			if strings.TrimSpace(existing.HistoryFile) != "" {
				meta.HistoryFile = existing.HistoryFile
			}
			meta.ExportedAt = existing.ExportedAt
			if existing.SourceGeneration != "" {
				meta.SourceGeneration = existing.SourceGeneration
			}
			if len(existing.SourceRefs) > 0 {
				meta.SourceRefs = existing.SourceRefs
			}
			if existing.SourceFingerprint != "" {
				meta.SourceFingerprint = existing.SourceFingerprint
			}
		} else if !os.IsNotExist(err) {
			log.Warnf("failed to read compaction history meta before apply path=%v error=%v", d.AbsHistoryMetaPath, err)
		}
		if err := writeCompactionHistoryMeta(a.sessionDir, d.AbsHistoryMetaPath, meta); err != nil {
			log.Warnf("failed to update compaction history meta path=%v error=%v", d.AbsHistoryMetaPath, err)
		}
	}

	modeLabel := "automatically"
	if d.Manual {
		modeLabel = "manually"
	}
	info := fmt.Sprintf(
		"Context compacted %s: archived %d messages into %s, preserved %d evidence item(s) (%s via %s, profile=%s). Backup: %s",
		modeLabel,
		d.ArchivedCount,
		pathutil.AbbreviateHome(d.AbsHistoryPath),
		d.EvidenceCount,
		d.SummaryMode,
		blankToDefault(d.Backend, d.ModelRef),
		blankToDefault(d.Profile, string(compactionProfileContinuation)),
		pathutil.AbbreviateHome(backupPath),
	)
	if d.SummarizeErr != nil {
		info += fmt.Sprintf(" Summary fallback reason: %v", d.SummarizeErr)
	}
	a.emitToTUI(ToastEvent{Message: info, Level: "info"})
	a.emitToTUI(a.compactionStatusEvent(CompactionStatusSucceeded, ""))
	a.emitToTUI(SessionRestoredEvent{PreserveRequestActivity: true, PreserveComposerState: true})

	tokensAfterApply := estimateMessagesTokens(a.ctxMgr, compactedMessages)
	modelDrivenSavedTokens, modelDrivenSavedRatioPct, retainedRecords, retainedTokens := 0, 0, 0, 0
	if d.ModelDrivenPreflight != nil {
		modelDrivenSavedTokens = d.ModelDrivenPreflight.SavedTokens
		modelDrivenSavedRatioPct = d.ModelDrivenPreflight.SavedRatioPct
		retainedRecords = d.ModelDrivenPreflight.RetainedRecords
		retainedTokens = d.ModelDrivenPreflight.RetainedTokens
	}
	log.Infof("context compacted (async) mode=%v summary_mode=%v backend=%v profile=%v model=%v history_path=%v backup_path=%v archived_messages=%v evidence_artifacts=%v head_split=%v tokens_before=%v tokens_after=%v tokens_reclaimed=%v model_driven_saved_tokens=%v model_driven_saved_ratio_pct=%v retained_records=%v retained_tokens=%v", modeLabel, d.SummaryMode, d.Backend, d.Profile, d.ModelRef, d.AbsHistoryPath, backupPath, d.ArchivedCount, d.EvidenceArtifacts, headSplit, tokensBeforeApply, tokensAfterApply, max(tokensBeforeApply-tokensAfterApply, 0), modelDrivenSavedTokens, modelDrivenSavedRatioPct, retainedRecords, retainedTokens)
	if _, err := a.fireHook(a.parentCtx, hook.OnAfterCompress, 0, map[string]any{
		"message_count":      a.ctxMgr.MessageCount(),
		"context_tokens":     a.ctxMgr.LastTotalContextTokens(),
		"manual":             d.Manual,
		"summary_mode":       d.SummaryMode,
		"backend":            d.Backend,
		"profile":            d.Profile,
		"model":              d.ModelRef,
		"archived_messages":  d.ArchivedCount,
		"evidence_artifacts": d.EvidenceArtifacts,
		"history_path":       d.AbsHistoryPath,
		"backup_path":        backupPath,
	}); err != nil {
		log.Warnf("on_after_compress hook error error=%v", err)
	}
	return nil
}

// summarizeCompactionHead builds the summarizer prompt and runs it. The
// userGuidance rides outside the budget fit: it is bounded by
// maxCompactGuidanceRunes at dispatch and must survive every degradation step
// the fit applies to the auxiliary sections.
func (a *MainAgent) summarizeCompactionHead(ctx context.Context, head []message.Message, historyPath string, evidenceItems []evidenceItem, recentTail []message.Message, todos []tools.TodoItem, subAgents []SubAgentInfo, backgroundObjects []recovery.BackgroundObjectState, sessionAnchors compactionAnchors, userGuidance string) (summary string, modelRef string, err error) {
	modelRef = a.compactionModelRef()
	client, utilityContextLimit, err := a.newCompactionClient(modelRef)
	if err != nil {
		return "", "", err
	}
	reserve := compactionOutputReserve(utilityContextLimit)
	client.SetOutputTokenMax(reserve)
	keyFiles := extractCompactionKeyFileCandidates(head, a.effectiveToolBaseDir(), 8)

	input, err := a.buildCompactionInputWithOptions(head, utilityContextLimit, evidenceItems, recentTail, sessionAnchors)
	if err != nil {
		return "", modelRef, err
	}
	input, promptInputs, err := a.fitCompactionInputToContextLimit(head, input, utilityContextLimit, historyPath, keyFiles, todos, subAgents, backgroundObjects, reserve)
	if err != nil {
		return "", modelRef, err
	}
	input.UserGuidance = userGuidance

	// The prompt is assembled from the exact inputs the budget fit admitted.
	// fitCompactionInputToContextLimit degrades the auxiliary sections (and
	// trims the transcript) until the assembled prompt fits the reserved
	// budget; sending anything else — the original transcript or the full
	// auxiliary lists — would dispatch an over-budget prompt that was never
	// admitted.
	prompt := buildCompactionPromptWithKeyFiles(
		input,
		historyPath,
		promptInputs.KeyFiles,
		promptInputs.Todos,
		promptInputs.SubAgents,
		promptInputs.BackgroundObjects,
	)

	progress := newCompactionProgressReporter(a)
	summary, modelRef, err = a.callCompactionSummary(ctx, client, modelRef, prompt, progress)
	if err == nil {
		return summary, modelRef, nil
	}
	if errors.Is(err, errCompactionSummaryTruncated) {
		// A format repair would ask for the same summary under the budget the
		// truncated call just exhausted; only a larger budget gives a second
		// call a chance.
		return a.retryTruncatedCompactionSummary(ctx, client, modelRef, prompt, progress, reserve, err)
	}
	if !errors.Is(err, errInvalidCompactionSummary) {
		return "", modelRef, err
	}
	repairPrompt := buildCompactionRepairPrompt(prompt, err)
	if repairPrompt != "" {
		log.Debugf("compaction summary validation failed; requesting corrected summary model=%v summary_chars=%v missing_headings=%v error=%v",
			modelRef, len([]rune(summary)), strings.Join(compactionMissingHeadings(err), ", "), err)
		progress.startAttempt()
		repairedSummary, repairedModelRef, repairErr := a.callCompactionSummary(ctx, client, modelRef, repairPrompt, progress)
		if repairErr == nil {
			return repairedSummary, repairedModelRef, nil
		}
		log.Debugf("compaction summary repair failed model=%v summary_chars=%v missing_headings=%v error=%v",
			repairedModelRef, len([]rune(repairedSummary)), strings.Join(compactionMissingHeadings(repairErr), ", "), repairErr)
		return "", modelRef, fmt.Errorf("%w; repair attempt failed: %w", err, repairErr)
	}
	return "", modelRef, err
}

// retryTruncatedCompactionSummary re-sends the admitted prompt once with a
// larger output cap after the summary stopped at its output limit. The prompt
// stays unchanged, and the LLM client still clamps the larger cap to the
// serving model's output limit and the remaining context window. When the
// target the retry would start from cannot produce more output than the first
// request was allowed, the retry would repeat that request unchanged, so the
// truncation fails without one.
func (a *MainAgent) retryTruncatedCompactionSummary(ctx context.Context, client *llm.Client, modelRef, prompt string, progress *compactionProgressReporter, reserve int, truncatedErr error) (string, string, error) {
	next := min(2*reserve, compactSummaryOutputRetryMaxTokens)
	if limit := client.NextRequestOutputLimit(); limit > 0 {
		next = min(next, limit)
	}
	if next <= reserve {
		log.Warnf("compaction summary truncated with no larger output budget available model=%v output_budget=%v", modelRef, reserve)
		return "", modelRef, truncatedErr
	}
	log.Infof("retrying truncated compaction summary with a larger output budget model=%v output_budget=%v retry_output_budget=%v", modelRef, reserve, next)
	client.SetOutputTokenMax(next)
	progress.startAttempt()
	summary, retriedModelRef, err := a.callCompactionSummary(ctx, client, modelRef, prompt, progress)
	if err == nil {
		return summary, retriedModelRef, nil
	}
	return "", modelRef, fmt.Errorf("%w; retry with output budget %d failed: %w", truncatedErr, next, err)
}

func (a *MainAgent) callCompactionSummary(ctx context.Context, client *llm.Client, fallbackModelRef, prompt string, progress *compactionProgressReporter) (string, string, error) {
	if client == nil {
		return "", fallbackModelRef, fmt.Errorf("compaction client is nil")
	}
	client.SetSystemPrompt(compactionSystemPrompt)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	preparationCtx, finishPreparation := a.newSessionPreparationContext(ctx)
	defer finishPreparation()
	releaseLLM, err := a.governor.acquireLLM(preparationCtx, client.PrimaryModelRef())
	if err != nil {
		return "", fallbackModelRef, a.preparationError(fmt.Errorf("acquire compaction LLM request capacity: %w", err))
	}
	defer releaseLLM()
	usageTarget, _ := ctx.Value(continuationWalltimeKey{}).(*walltimeTarget)
	resp, err := client.CompleteStreamWithOptions(
		ctx,
		[]message.Message{{Role: "user", Content: prompt}},
		nil,
		progress.Callback(),
		llm.CompleteStreamOptions{OnContinuationUsage: a.continuationUsageObserver(client, usageTarget, usageAttribution{AgentID: identity.MainAgentID, AgentKind: identity.MainAgentID, Purpose: analytics.UsagePurposeCompaction, SelectedModelRef: client.PrimaryModelRef()})},
	)
	if err != nil {
		return "", fallbackModelRef, err
	}
	progress.EmitCurrent()
	return a.finishCompactionCall(client, fallbackModelRef, resp)
}

type compactionProgressReporter struct {
	agent *MainAgent

	bytes  int64
	events int64

	attemptBytesBase     int64
	attemptEventsBase    int64
	hasTransportProgress bool
	transportBytes       int64
	transportEvents      int64
	lastEmitAt           time.Time
	lastEmitBytes        int64
	lastEmitEvents       int64
}

// compactionKeepAlive re-emits the compacting activity while a compaction LLM
// request is in flight. CompactionStatusEvent progress updates are TUI-only,
// so this timer-driven signal is the only heartbeat external control planes
// (headless gateways tracking last-activity for idle reaping) receive during
// a request that streams no transport progress at all. It must live for the
// whole summarize phase, not per request attempt, because key/model retries
// and summary-repair attempts replace each other back-to-back.
type compactionKeepAlive struct {
	agent *MainAgent
	done  chan struct{}
	stop  chan struct{}
}

func newCompactionKeepAlive(a *MainAgent) *compactionKeepAlive {
	k := &compactionKeepAlive{
		agent: a,
		done:  make(chan struct{}),
		stop:  make(chan struct{}),
	}
	go k.run()
	return k
}

func (k *compactionKeepAlive) run() {
	defer close(k.done)
	ticker := time.NewTicker(compactionKeepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-k.agent.stoppingCh:
			return
		case <-ticker.C:
			k.tick()
		}
	}
}

// tick emits one heartbeat. Split out of run so tests can drive a single beat
// without waiting a full interval.
func (k *compactionKeepAlive) tick() {
	k.agent.emitCompactionSlotActivity()
}

func (k *compactionKeepAlive) Stop() {
	select {
	case <-k.stop:
	default:
		close(k.stop)
	}
	<-k.done
}

func newCompactionProgressReporter(a *MainAgent) *compactionProgressReporter {
	return &compactionProgressReporter{agent: a}
}

func (p *compactionProgressReporter) Callback() llm.StreamCallback {
	return func(delta message.StreamDelta) {
		if p == nil {
			return
		}
		if p.update(delta) {
			p.emitIfDue(time.Now())
		}
	}
}

func (p *compactionProgressReporter) update(delta message.StreamDelta) bool {
	// Compaction is a background request, but its callback is the only channel
	// it has: forwarding key-state and retry deltas keeps a failure it consumed
	// (a cooling cause or a permanently invalidated credential) visible instead
	// of dropping it.
	switch delta.Type {
	case message.StreamDeltaRetryError:
		if p.agent != nil {
			p.agent.recordRetryError(delta.Err, delta.Provider, delta.Model, delta.MaskedKey, delta.AccountID, delta.Email)
		}
		return false
	case message.StreamDeltaKeyDeactivated, message.StreamDeltaKeyInvalidated, message.StreamDeltaKeyExpired:
		if p.agent != nil {
			p.agent.emitKeyStateChange(delta.Type, delta.Email, delta.AccountID)
		}
		return false
	}

	if delta.Status != nil && strings.HasPrefix(delta.Status.Type, message.StatusDeltaRetrying) {
		p.startAttempt()
		return false
	}

	if delta.Progress != nil {
		progress := delta.Progress
		if p.hasTransportProgress && (progress.Bytes < p.transportBytes || progress.Events < p.transportEvents) {
			p.startAttempt()
		}
		p.hasTransportProgress = true
		p.transportBytes = progress.Bytes
		p.transportEvents = progress.Events
		nextBytes := p.attemptBytesBase + progress.Bytes
		nextEvents := p.attemptEventsBase + progress.Events
		if nextBytes < p.bytes {
			nextBytes = p.bytes
		}
		if nextEvents < p.events {
			nextEvents = p.events
		}
		updated := nextBytes != p.bytes || nextEvents != p.events
		p.bytes = nextBytes
		p.events = nextEvents
		return updated
	}

	// Keep compaction progress on the same transport-only contract as the main
	// request lane. Content deltas are not response-byte or stream-event counts.
	return false
}

func (p *compactionProgressReporter) startAttempt() {
	p.attemptBytesBase = p.bytes
	p.attemptEventsBase = p.events
	p.hasTransportProgress = false
	p.transportBytes = 0
	p.transportEvents = 0
}

func (p *compactionProgressReporter) EmitCurrent() {
	if p == nil || p.agent == nil {
		return
	}
	p.agent.emitToTUI(CompactionStatusEvent{Status: CompactionStatusProgress, Bytes: p.bytes, Events: p.events})
}

func (p *compactionProgressReporter) emitIfDue(now time.Time) bool {
	if p == nil || !shouldEmitRequestProgress(now, p.lastEmitAt, p.bytes, p.events, p.lastEmitBytes, p.lastEmitEvents) {
		return false
	}
	p.lastEmitAt = now
	p.lastEmitBytes = p.bytes
	p.lastEmitEvents = p.events
	p.EmitCurrent()
	return true
}

func (p *compactionProgressReporter) Bytes() int64 {
	if p == nil {
		return 0
	}
	return p.bytes
}

// finishCompactionCall settles a completed summarize response: record the
// call's usage under the compaction purpose (otherwise these full-context
// requests are invisible in analytics or attributed to chat), resolve which
// model actually ran, and validate the summary.
func (a *MainAgent) finishCompactionCall(client *llm.Client, fallbackModelRef string, resp *message.Response) (string, string, error) {
	selectedRef := client.PrimaryModelRef()
	runningRef := client.RunningModelRef()
	callStatus := client.LastCallStatus()
	serviceTier := callStatus.ServiceTier
	if serviceTier == "" {
		serviceTier = client.EffectiveServiceTierForModelRef(runningRef)
	}
	if !resp.UsageReported {
		a.recordUsage(usageAttribution{
			AgentID:          identity.MainAgentID,
			AgentKind:        identity.MainAgentID,
			AgentName:        a.currentAgentName(),
			Purpose:          analytics.UsagePurposeCompaction,
			SelectedModelRef: selectedRef,
			RunningModelRef:  runningRef,
		}, resp.Usage, serviceTier, nil, responseUsageTiming(resp))
	}
	modelRef := fallbackModelRef
	if strings.TrimSpace(runningRef) != "" {
		modelRef = runningRef
	} else if strings.TrimSpace(selectedRef) != "" {
		modelRef = selectedRef
	}
	summary := compactionSummaryFromResponseContent(resp.Content)
	if llm.IsOutputLimitStopReason(resp.StopReason) {
		// Rejected even when the visible text happens to validate: the cut
		// is always at the tail, and the final Next Step section is what the
		// resumed turn acts on.
		outputTokens, reasoningTokens := 0, 0
		if resp.Usage != nil {
			outputTokens, reasoningTokens = resp.Usage.OutputTokens, resp.Usage.ReasoningTokens
		}
		log.Warnf("compaction summary stopped at its output limit model=%v stop_reason=%v output_tokens=%v reasoning_tokens=%v summary_chars=%v",
			modelRef, resp.StopReason, outputTokens, reasoningTokens, len([]rune(summary)))
		return summary, modelRef, fmt.Errorf("%w: stop_reason=%s output_tokens=%d reasoning_tokens=%d", errCompactionSummaryTruncated, resp.StopReason, outputTokens, reasoningTokens)
	}
	if err := checkpointfmt.ValidateSummary(summary); err != nil {
		return summary, modelRef, fmt.Errorf("%w: %w", errInvalidCompactionSummary, err)
	}
	return summary, modelRef, nil
}

var errInvalidCompactionSummary = errors.New("invalid compaction summary")

// errCompactionSummaryTruncated marks a summary response that stopped at its
// output limit. It deliberately does not wrap errInvalidCompactionSummary: a
// format repair cannot fix a summary the output budget cut short.
var errCompactionSummaryTruncated = errors.New("compaction summary truncated at the output limit")

var (
	leadingThinkBlockRe = regexp.MustCompile(`(?is)^\s*<think\b[^>]*>.*?</think>\s*`)
	// Some providers emit reasoning on a separate channel but still leak the
	// closing </think> into the visible content, leaving an orphan close tag at
	// the very start. Strip that leading orphan directly instead of forcing a
	// summary repair retry. Inline tags mid-body are left for validation.
	leadingOrphanThinkCloseRe = regexp.MustCompile(`(?is)^\s*</think>\s*`)
)

func compactionSummaryFromResponseContent(content string) string {
	summary := strings.TrimSpace(content)
	for {
		stripped := strings.TrimSpace(leadingThinkBlockRe.ReplaceAllString(summary, ""))
		if stripped == summary {
			stripped = strings.TrimSpace(leadingOrphanThinkCloseRe.ReplaceAllString(summary, ""))
		}
		if stripped == summary {
			return summary
		}
		summary = stripped
	}
}

// compactionMissingHeadings extracts the required headings a rejected summary
// omitted so repair prompts and diagnostics can name them.
func compactionMissingHeadings(err error) []string {
	if validationErr, ok := errors.AsType[*checkpointfmt.MissingSectionsError](err); ok {
		return validationErr.Missing
	}
	return nil
}

// renderCompactionRequiredHeadings lists the required summary headings so a
// repair prompt restates the exact section contract instead of asking the
// model to recall it.
func renderCompactionRequiredHeadings() string {
	headings := checkpointfmt.RequiredHeadings()
	lines := make([]string, 0, len(headings))
	for _, heading := range headings {
		lines = append(lines, "- "+heading)
	}
	return strings.Join(lines, "\n")
}

func buildCompactionRepairPrompt(originalPrompt string, validationErr error) string {
	originalPrompt = strings.TrimSpace(originalPrompt)
	if originalPrompt == "" || validationErr == nil {
		return ""
	}
	missingLine := ""
	if missing := compactionMissingHeadings(validationErr); len(missing) > 0 {
		missingLine = "\n- The missing sections are: " + strings.Join(missing, ", ") + "."
	}
	// The compaction system prompt stays attached during the repair call and
	// already carries the full summary rules, so this prompt restates only the
	// section contract and the output discipline; copying more rules here would
	// create a second copy that drifts.
	return fmt.Sprintf(`Write a valid compaction summary from the original compaction input below.

Requirements:
- Write only the summary, starting directly with the first heading and without private thinking tags.
- Use only facts from the original compaction input; do not invent details.
- Use exactly these Markdown headings, in this order, each on its own line:
%s%s

Original compaction input:
%s`, renderCompactionRequiredHeadings(), missingLine, originalPrompt)
}

func (a *MainAgent) configuredCompactionModelRefs() ([]string, bool, error) {
	return a.configuredAuxModelPoolRefs(func(cfg *config.Config) string {
		return cfg.Context.Compaction.ModelPool
	})
}

func (a *MainAgent) compactionModelRef() string {
	if a == nil {
		return ""
	}
	refs, configured, err := a.configuredCompactionModelRefs()
	if err == nil && configured && len(refs) > 0 {
		return refs[0]
	}
	a.llmMu.RLock()
	client := a.llmClient
	a.llmMu.RUnlock()
	if client == nil {
		return ""
	}
	return client.PrimaryModelRef()
}

func (a *MainAgent) newCompactionClient(_ string) (*llm.Client, int, error) {
	refs, configured, err := a.configuredCompactionModelRefs()
	if err != nil {
		return nil, 0, err
	}
	var client *llm.Client
	if configured {
		client, err = a.newAuxModelPoolClient(refs, 5*time.Minute, 0, 0)
		if err != nil {
			return nil, 0, err
		}
	} else {
		client = a.newCompactionClientFromMainModelPool()
		if client == nil {
			return nil, 0, fmt.Errorf("no model pool available for context compaction")
		}
	}
	entry := client.PrimaryModelEntry()
	if entry.ContextLimit <= 0 {
		if ref := strings.TrimSpace(client.PrimaryModelRef()); ref != "" {
			entry.ContextLimit = client.ContextLimitForModelRef(ref)
		}
	}
	if entry.ContextLimit <= 0 {
		entry.ContextLimit = client.ContextLimitForModelRef(client.PrimaryModelRef())
	}
	return client, entry.ContextLimit, nil
}

func (a *MainAgent) newCompactionClientFromMainModelPool() *llm.Client {
	if a == nil {
		return nil
	}
	a.llmMu.RLock()
	mainClient := a.llmClient
	a.llmMu.RUnlock()
	if mainClient == nil {
		return nil
	}
	pool, selectedIdx := mainClient.ModelPoolSnapshot()
	if len(pool) == 0 {
		return nil
	}
	return a.bindAuxClientSession(newAuxClientFromPool(pool, selectedIdx, 0, a.ServiceTier()))
}
