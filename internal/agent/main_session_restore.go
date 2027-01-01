package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/filelock"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

type sessionRestoreResult struct {
	SessionPath              string
	MessageCount             int
	TodoCount                int
	AgentCount               int
	SteerOutcomeUnknownCount int
}

type loadedSessionState struct {
	Takeover                 *recovery.TakeoverCheckpointIdentity
	InputDelivery            *recovery.InputDeliveryState
	Pause                    *recovery.SessionPauseCheckpoint
	SessionPath              string
	ResponsesSteerOperations []recovery.ResponsesSteerJournalRecord
	SteerOutcomeUnknownCount int
	// UsageLastEventID is the last aggregate usage event the restore evidence
	// scan observed; the runtime ledger primes its summary freshness with it
	// so the first append does not re-scan usage.jsonl. It is only meaningful
	// when UsageScanned reports that the scan completed.
	UsageLastEventID string
	UsageScanned     bool
	// RecordedWorkDir is the checkout the session was working in when it
	// stopped, read from its metadata. The zero value means the main checkout.
	// An in-process /resume adopts it so the transcript keeps meaning the same
	// tree.
	RecordedWorkDir                 WorkDirState
	Messages                        []message.Message
	TodoItems                       []tools.TodoItem
	TaskRecords                     map[string]*DurableTaskRecord
	TaskSettlements                 map[taskAttemptKey]*TaskSettlement
	WorkflowRuns                    map[string]*workflow.RunRecord
	WorkflowRunsErr                 error
	AgentRequests                   map[string]*DurableAgentRequest
	AgentRequestsDegraded           bool
	ActiveRole                      string
	ModelPoolCurrentModelPool       string
	ModelPoolAgentOverrides         map[string]string
	UsageStats                      analytics.SessionStats
	WalltimeStats                   map[string]*analytics.WalltimeStats
	AgentModelRefs                  map[string]analytics.AgentModelRefs
	ContextUsage                    message.TokenUsage
	ContextReading                  int
	PendingCompactionResume         *recovery.PendingCompactionResume
	LastModelDrivenApplyBatch       uint64
	AutoCompactRequestGeneration    uint64
	ModelDrivenProposal             *recovery.ModelDrivenProposalSnapshot
	StageCompletionCandidateTurnID  uint64
	StageCompletionCandidatePending bool
	SubAgentStates                  []loadedSubAgentState
	MailboxMessages                 []SubAgentMailboxMessage
	MailboxSeqMax                   uint64
	MailboxWritesBlockedErr         error
	JobResultOutbox                 []tools.JobResultOutboxEntry
	JobResultOutboxErr              error
	JobOutputReceipts               []tools.JobResultOutboxKey
	JobOutputReceiptScanFailures    map[string]error
	Summary                         *SessionSummary
}

type loadedSubAgentState struct {
	skillSnapshot           *parkedSkillSnapshot
	InstanceID              string
	InstanceHistory         []string
	TaskID                  string
	AgentDefName            string
	TaskDesc                string
	PlanTaskRef             string
	SemanticTaskKey         string
	ModelPool               string
	SelectedModelRef        string
	RunningModelRef         string
	OwnerAgentID            string
	OwnerTaskID             string
	Depth                   int
	JoinToOwner             bool
	Messages                []message.Message
	State                   SubAgentState
	LastSummary             string
	PendingComplete         *AgentResult
	PendingCompleteIntent   bool
	PendingCompleteSummary  string
	PendingCompleteEnvelope json.RawMessage
	LastMailboxID           string
	LastReplyMessageID      string
	LastReplyToMailboxID    string
	LastReplyKind           string
	LastReplySummary        string
	LastArtifact            tools.ArtifactRef
	Persistence             PersistenceHealth
}

type restoredSubAgentBuilder struct {
	state loadedSubAgentState
}

func newRestoredSubAgentBuilder(instanceID string) *restoredSubAgentBuilder {
	return &restoredSubAgentBuilder{state: loadedSubAgentState{InstanceID: instanceID}}
}

func (b *restoredSubAgentBuilder) seedFromSnapshot(snap recovery.AgentSnapshot) {
	if b.state.TaskID == "" {
		b.state.TaskID = strings.TrimSpace(snap.TaskID)
	}
	if b.state.AgentDefName == "" {
		b.state.AgentDefName = strings.TrimSpace(snap.AgentDefName)
	}
	if b.state.TaskDesc == "" {
		b.state.TaskDesc = strings.TrimSpace(snap.TaskDesc)
	}
	if b.state.PlanTaskRef == "" {
		b.state.PlanTaskRef = strings.TrimSpace(snap.PlanTaskRef)
	}
	if b.state.SemanticTaskKey == "" {
		b.state.SemanticTaskKey = strings.TrimSpace(snap.SemanticTaskKey)
	}
	if b.state.ModelPool == "" {
		b.state.ModelPool = snap.ModelPool
	}
	if b.state.SelectedModelRef == "" {
		b.state.SelectedModelRef = strings.TrimSpace(snap.SelectedModelRef)
	}
	b.state.RunningModelRef = strings.TrimSpace(snap.RunningModelRef)
	b.state.State = SubAgentState(strings.TrimSpace(snap.State))
	b.state.LastSummary = strings.TrimSpace(snap.LastSummary)
	b.state.OwnerAgentID = strings.TrimSpace(snap.OwnerAgentID)
	b.state.OwnerTaskID = strings.TrimSpace(snap.OwnerTaskID)
	b.state.Depth = snap.Depth
	b.state.JoinToOwner = snap.JoinToOwner
	b.state.PendingCompleteIntent = snap.PendingCompleteIntent
	b.state.PendingCompleteSummary = strings.TrimSpace(snap.PendingCompleteSummary)
	b.state.PendingCompleteEnvelope = append(json.RawMessage(nil), snap.PendingCompleteEnvelope...)
	b.state.Persistence = PersistenceHealth{
		State:       PersistenceHealthState(snap.Persistence.State),
		LastError:   snap.Persistence.LastError,
		FailedAt:    snap.Persistence.FailedAt,
		RecoveredAt: snap.Persistence.RecoveredAt,
	}
	if b.state.PendingCompleteIntent {
		b.state.PendingComplete = &AgentResult{
			Summary:  b.state.PendingCompleteSummary,
			Envelope: unmarshalCompletionEnvelope(b.state.PendingCompleteEnvelope),
		}
		if strings.TrimSpace(b.state.PendingComplete.Summary) == "" && b.state.PendingComplete.Envelope == nil {
			b.state.PendingComplete = nil
			b.state.PendingCompleteIntent = false
		}
	}
}

func (b *restoredSubAgentBuilder) overlayMeta(meta *subAgentMeta) {
	if meta == nil {
		return
	}
	if b.state.TaskID == "" {
		b.state.TaskID = strings.TrimSpace(meta.TaskID)
	}
	// Snapshot and task-registry entries can lag the per-instance metadata by
	// one transition. The metadata is written from the concrete runtime, so its
	// role definition is authoritative for rehydrating that instance.
	if agentDefName := strings.TrimSpace(meta.AgentDefName); agentDefName != "" {
		b.state.AgentDefName = agentDefName
	}
	if b.state.PlanTaskRef == "" {
		b.state.PlanTaskRef = strings.TrimSpace(meta.PlanTaskRef)
	}
	if b.state.SemanticTaskKey == "" {
		b.state.SemanticTaskKey = strings.TrimSpace(meta.SemanticTaskKey)
	}
	if b.state.ModelPool == "" {
		b.state.ModelPool = meta.ModelPool
	}
	if b.state.SelectedModelRef == "" {
		b.state.SelectedModelRef = strings.TrimSpace(meta.SelectedModelRef)
	}
	if b.state.RunningModelRef == "" {
		b.state.RunningModelRef = strings.TrimSpace(meta.RunningModelRef)
	}
	if b.state.State == "" {
		b.state.State = SubAgentState(strings.TrimSpace(meta.State))
	}
	if b.state.LastSummary == "" {
		b.state.LastSummary = strings.TrimSpace(meta.LastSummary)
	}
	if owner := strings.TrimSpace(meta.OwnerAgentID); owner != "" {
		b.state.OwnerAgentID = owner
	}
	if ownerTask := strings.TrimSpace(meta.OwnerTaskID); ownerTask != "" {
		b.state.OwnerTaskID = ownerTask
	}
	if meta.Depth > 0 {
		b.state.Depth = meta.Depth
	}
	b.state.PendingCompleteIntent = meta.PendingCompleteIntent
	if summary := strings.TrimSpace(meta.PendingCompleteSummary); summary != "" {
		b.state.PendingCompleteSummary = summary
	}
	b.state.PendingComplete = nil
	if b.state.PendingCompleteIntent {
		b.state.PendingComplete = &AgentResult{
			Summary:  b.state.PendingCompleteSummary,
			Envelope: normalizeCompletionEnvelope(meta.PendingCompleteEnvelope),
		}
		if strings.TrimSpace(b.state.PendingComplete.Summary) == "" && b.state.PendingComplete.Envelope == nil {
			b.state.PendingComplete = nil
			b.state.PendingCompleteIntent = false
		}
	}
	b.state.LastMailboxID = strings.TrimSpace(meta.LastMailboxID)
	b.state.LastReplyMessageID = strings.TrimSpace(meta.LastReplyMessageID)
	b.state.LastReplyToMailboxID = strings.TrimSpace(meta.LastReplyToMailboxID)
	b.state.LastReplyKind = strings.TrimSpace(meta.LastReplyKind)
	b.state.LastReplySummary = strings.TrimSpace(meta.LastReplySummary)
	b.state.LastArtifact = tools.NormalizeArtifactRef(meta.LastArtifact)
	b.state.Persistence = meta.Persistence
}

func (b *restoredSubAgentBuilder) overlayMailbox(mailbox restoredMailboxAgentState) {
	if b.state.State == "" {
		b.state.State = mailbox.State
	}
	if b.state.LastSummary == "" {
		b.state.LastSummary = mailbox.LastSummary
	}
}

func (b *restoredSubAgentBuilder) overlayTaskRecord(rec *DurableTaskRecord) {
	if rec == nil {
		return
	}
	if b.state.PlanTaskRef == "" {
		b.state.PlanTaskRef = rec.PlanTaskRef
	}
	if b.state.SemanticTaskKey == "" {
		b.state.SemanticTaskKey = rec.SemanticTaskKey
	}
	if b.state.ModelPool == "" {
		b.state.ModelPool = rec.ModelPool
	}
	b.state.JoinToOwner = rec.JoinToOwner
	if b.state.Persistence.State == "" || normalizePersistenceHealthState(rec.Persistence.State) != PersistenceHealthy {
		b.state.Persistence = rec.Persistence
	}
	if len(rec.InstanceHistory) > 0 {
		b.state.InstanceHistory = slices.Clone(rec.InstanceHistory)
	}
}

func (b *restoredSubAgentBuilder) attachTranscript(msgs []message.Message) {
	b.state.Messages = append([]message.Message(nil), msgs...)
	if b.state.TaskDesc == "" {
		for _, m := range msgs {
			if !message.IsUserAuthored(m) {
				continue
			}
			if text := strings.TrimSpace(m.Content); text != "" {
				b.state.TaskDesc = text
				break
			}
		}
	}
}

func (b *restoredSubAgentBuilder) normalize() {
	if b.state.AgentDefName == "" {
		if idx := strings.LastIndex(b.state.InstanceID, "-"); idx > 0 {
			b.state.AgentDefName = b.state.InstanceID[:idx]
		}
	}
	if b.state.TaskID == "" {
		b.state.TaskID = "restored"
	}
	if b.state.State == SubAgentStateRunning || b.state.State == "" {
		b.state.State = SubAgentStateIdle
	}
	b.state.Persistence.State = normalizePersistenceHealthState(b.state.Persistence.State)
}

func (b *restoredSubAgentBuilder) build() loadedSubAgentState {
	return b.state
}

func (r sessionRestoreResult) infoMessage() string {
	msg := fmt.Sprintf("Resumed session from %s: %d messages restored", filepath.Base(r.SessionPath), r.MessageCount)
	if r.TodoCount > 0 {
		msg += fmt.Sprintf(", %d todos restored", r.TodoCount)
	}
	if r.AgentCount > 0 {
		msg += fmt.Sprintf(", %d agents restored", r.AgentCount)
	}
	if r.SteerOutcomeUnknownCount > 0 {
		msg += fmt.Sprintf(", %d steer operation(s) have unknown outcomes and were not replayed", r.SteerOutcomeUnknownCount)
	}
	return msg
}

func (a *MainAgent) projectSessionsDir() (string, error) {
	// Prefer the startup-resolved locator (custom paths.state_dir /
	// paths.sessions_dir); fall back to the default only when it was not
	// installed (e.g. tests constructing the agent directly).
	locator := a.pathLocator
	if locator == nil {
		var err error
		locator, err = config.DefaultPathLocator()
		if err != nil {
			return "", err
		}
	}
	pl, err := locator.EnsureProject(a.contentRoot)
	if err != nil {
		return "", err
	}
	return pl.ProjectSessionsDir, nil
}

func (a *MainAgent) resolveResumeSessionPath(sessionID string) (string, error) {
	if sessionID == "" {
		return "", fmt.Errorf("no session to resume")
	}
	if !recovery.ValidResumeSessionID(sessionID) {
		return "", fmt.Errorf("session %s not found or has no messages", sessionID)
	}
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		return "", err
	}
	sessionPath := filepath.Join(sessionsDir, sessionID)
	mainPath := filepath.Join(sessionPath, identity.MainSessionLogFilename)
	info, err := os.Stat(mainPath)
	if err != nil || info.Size() == 0 {
		// Pre-lock gate: a structurally valid staged compaction marker means
		// main.jsonl may be temporarily absent or a partially rewritten target,
		// and only the post-lock recovery can decide. Recognizing the marker here
		// is not a recovery proof, and corrupt evidence is an error instead of
		// "no messages".
		pending, pendingErr := StagedCompactionRecoveryPending(sessionPath)
		if pendingErr != nil {
			return "", fmt.Errorf("inspect staged compaction transaction in session %s: %w", sessionID, pendingErr)
		}
		if !pending {
			manager := recovery.NewRecoveryManager(sessionPath)
			if (err != nil && !os.IsNotExist(err)) || !completePausedSessionWithoutMessages(manager, sessionPath) {
				return "", fmt.Errorf("session %s not found or has no messages", sessionID)
			}
		}
	}
	return sessionPath, nil
}

// sessionDirHoldsTranscript re-verifies after this process owns the session
// lock that the directory still holds a usable session. It closes the window
// between resolveResumeSessionPath (or a candidate listing) and the lock
// acquisition, which the deletion protocol's rename can exploit.
func (a *MainAgent) sessionDirHoldsTranscript(sessionPath string) bool {
	mainPath := filepath.Join(sessionPath, identity.MainSessionLogFilename)
	if info, err := os.Stat(mainPath); err == nil && info.Size() > 0 {
		return true
	}
	return completePausedSessionWithoutMessages(recovery.NewRecoveryManager(sessionPath), sessionPath)
}

// acquireLatestResumeCandidate opens the most recent session this process can
// actually own, matching --continue's "carry on where I left off" meaning for
// the in-app /resume with no ID. Ownership is decided by an actual lock
// acquisition (returned to the caller), not a probe, so two processes resuming
// the same session race on the lock instead of both seeing the candidate as
// free. A candidate this process cannot own (a faster contender won the lock)
// is skipped rather than failing the whole resume; an error is only reported
// when no candidate was openable at all.
func (a *MainAgent) acquireLatestResumeCandidate() (string, *recovery.SessionLock, error) {
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		return "", nil, err
	}
	candidates, err := RecentResumeSessionCandidates(sessionsDir, a.sessionDir)
	if err != nil {
		return "", nil, err
	}
	for _, sessionDir := range candidates {
		lock, err := recovery.AcquireExistingSessionLock(sessionDir)
		if err == nil {
			// A staged compaction transaction is settled before the transcript
			// admission check: its publication may have removed main.jsonl without
			// yet restoring it, and a recovery failure is fail-closed instead of a
			// silent fall-through to an older session.
			if recoverErr := recoverStagedCompactionTransactions(sessionDir); recoverErr != nil {
				_ = lock.Release()
				return "", nil, fmt.Errorf("recover staged compaction transaction in session %s: %w", filepath.Base(sessionDir), recoverErr)
			}
			if !a.sessionDirHoldsTranscript(sessionDir) {
				// The candidate vanished between the listing and the lock;
				// fall through to the next one.
				_ = lock.Release()
				continue
			}
			return sessionDir, lock, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if _, ok := errors.AsType[*recovery.SessionLockedError](err); ok {
			log.Infof("latest recent session %s became owned by another process; trying an earlier candidate", filepath.Base(sessionDir))
			continue
		}
		log.Warnf("resume: checking recent session %s: %v", filepath.Base(sessionDir), err)
	}
	return "", nil, fmt.Errorf("no session to resume")
}

func (a *MainAgent) loadMainTranscript(tmpRecovery *recovery.RecoveryManager, sessionPath string, started map[recovery.ToolActivityKey]struct{}) ([]message.Message, time.Duration, time.Duration, error) {
	mainLoadStarted := time.Now()
	if changed, migrateErr := tmpRecovery.MigrateInlineReplayBlobs(identity.MainAgentID); migrateErr != nil {
		log.Warnf("migrate inline replay blobs session=%v error=%v", filepath.Base(sessionPath), migrateErr)
	} else if changed {
		log.Debugf("migrated inline replay blobs session=%v", filepath.Base(sessionPath))
	}
	msgs, err := tmpRecovery.LoadMessages(identity.MainAgentID)
	mainLoadDuration := time.Since(mainLoadStarted)
	if err != nil {
		return nil, mainLoadDuration, 0, fmt.Errorf("load session %s transcript: %w", filepath.Base(sessionPath), err)
	}
	if len(msgs) == 0 && !completePausedSessionWithoutMessages(tmpRecovery, sessionPath) {
		queue, queueErr := tmpRecovery.LoadInputDelivery()
		if queueErr != nil {
			return nil, mainLoadDuration, 0, queueErr
		}
		if queue == nil || len(queue.Inputs) == 0 {
			return nil, mainLoadDuration, 0, fmt.Errorf("no messages found in session %s", filepath.Base(sessionPath))
		}
	}
	normalizeStarted := time.Now()
	msgs = normalizeRestoredMessages(msgs, started, identity.MainAgentID)
	return msgs, mainLoadDuration, time.Since(normalizeStarted), nil
}

// restoreSessionEvidence rebuilds token/cost stats, model refs, and walltime
// from the usage ledger in a single scan. It never fails the restore: a
// corrupt or missing ledger yields empty baselines and the affected sections
// show nothing.
func (a *MainAgent) restoreSessionEvidence(loaded *loadedSessionState, sessionPath string) (time.Duration, int64) {
	if loaded == nil {
		return 0, 0
	}
	if ledger := analytics.NewUsageLedger(sessionPath, a.contentRoot); ledger != nil {
		usageStarted := time.Now()
		stats, eventCount, modelRefs, walltime, lastEventID, ledgerErr := ledger.BuildSessionEvidence()
		if ledgerErr != nil {
			log.Warnf("failed to rebuild session evidence from usage ledger session=%v error=%v", sessionPath, ledgerErr)
			return time.Since(usageStarted), 0
		}
		loaded.UsageStats = stats
		loaded.AgentModelRefs = modelRefs
		loaded.ContextUsage = tokenUsageFromSessionStats(stats)
		loaded.WalltimeStats = walltime
		loaded.UsageLastEventID = lastEventID
		loaded.UsageScanned = true
		return time.Since(usageStarted), eventCount
	}
	return 0, 0
}

func legacyUsageSnapshotPresent(sessionPath string) bool {
	data, err := os.ReadFile(filepath.Join(sessionPath, "snapshot.json"))
	if err != nil {
		return false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return false
	}
	for _, key := range []string{"usage_input_tokens", "usage_output_tokens", "usage_cache_read_tokens", "usage_cache_write_tokens", "usage_llm_calls"} {
		if value, ok := raw[key]; ok && len(value) > 0 && string(value) != "null" {
			return true
		}
	}
	return false
}

func (a *MainAgent) applySessionSnapshot(loaded *loadedSessionState, sessionPath string, tmpRecovery *recovery.RecoveryManager, started map[recovery.ToolActivityKey]struct{}) (time.Duration, time.Duration) {
	if loaded == nil || tmpRecovery == nil {
		return 0, 0
	}
	var subAgentRestoreDuration time.Duration
	snapshotStarted := time.Now()
	snap, snapErr := tmpRecovery.Recover()
	snapshotDuration := time.Since(snapshotStarted)
	if snapErr != nil {
		return 0, 0
	}
	loaded.Pause = snap.Pause.Clone()
	loaded.TodoItems = restoreSnapshotTodos(snap.Todos)
	loaded.ActiveRole = strings.TrimSpace(snap.ActiveRole)
	loaded.ModelPoolCurrentModelPool = strings.TrimSpace(snap.ModelPoolCurrentModelPool)
	loaded.ModelPoolAgentOverrides = cloneStringMap(snap.ModelPoolAgentOverrides)
	loaded.ContextReading = snap.ContextReading
	loaded.PendingCompactionResume = clonePendingCompactionResume(snap.PendingCompactionResume)
	loaded.LastModelDrivenApplyBatch = snap.LastModelDrivenApplyBatch
	loaded.AutoCompactRequestGeneration = snap.AutoCompactRequestGeneration
	loaded.ModelDrivenProposal = cloneModelDrivenProposalSnapshot(snap.ModelDrivenProposal)
	loaded.StageCompletionCandidateTurnID = snap.StageCompletionCandidateTurnID
	loaded.StageCompletionCandidatePending = snap.StageCompletionCandidatePending
	subAgentStarted := time.Now()
	loaded.SubAgentStates = a.loadRestoredSubAgentStates(sessionPath, tmpRecovery, snap, loaded.MailboxMessages, loaded.TaskRecords, started)
	subAgentRestoreDuration = time.Since(subAgentStarted)
	return snapshotDuration, subAgentRestoreDuration
}

// loadToolActivityStarted loads the tool-activity journal once for a restore
// pass. A nil map means no classification information is available (missing
// journal), which normalizeRestoredMessages treats conservatively.
func loadToolActivityStarted(rm *recovery.RecoveryManager) map[recovery.ToolActivityKey]struct{} {
	if rm == nil {
		return nil
	}
	started, err := rm.LoadToolActivity()
	if err != nil {
		log.Warnf("failed to load tool-activity journal error=%v", err)
		return nil
	}
	if len(started) > 0 {
		log.Debugf("loaded tool-activity journal started_records=%d", len(started))
	}
	return started
}

func (a *MainAgent) loadSessionState(sessionPath string) (*loadedSessionState, error) {
	loadStarted := time.Now()
	// The caller owns the session lock. A prepared staged compaction transaction
	// is settled from raw bytes before any transcript admission, so the loaded
	// history is always a complete old or complete new transcript.
	if err := recoverStagedCompactionTransactions(sessionPath); err != nil {
		return nil, fmt.Errorf("recover staged compaction transaction in session %s: %w", filepath.Base(sessionPath), err)
	}
	tmpRecovery := recovery.NewRecoveryManager(sessionPath)
	defer tmpRecovery.Close()

	queue, err := tmpRecovery.LoadInputDelivery()
	if err != nil {
		return nil, fmt.Errorf("load input queue: %w", err)
	}
	started := loadToolActivityStarted(tmpRecovery)

	msgs, mainLoadDuration, normalizeDuration, err := a.loadMainTranscript(tmpRecovery, sessionPath, started)
	if err != nil {
		return nil, err
	}
	_ = tools.EnsureJobIDCounterAtLeast(a.parentCtx, sessionPath, structuredJobIDSequenceFloor(msgs))
	steerRecords, err := tmpRecovery.LoadResponsesSteerJournal()
	if err != nil {
		return nil, fmt.Errorf("load Responses steer journal: %w", err)
	}
	steerRecords, msgs, steerUnknownCount, err := reconcileResponsesSteerJournal(tmpRecovery, steerRecords, msgs)
	if err != nil {
		return nil, fmt.Errorf("reconcile Responses steer journal: %w", err)
	}
	transcriptMailboxSeq := seedMailboxSeqFromTranscript(msgs)

	summaryStarted := time.Now()
	summary := buildSessionSummaryForDir(sessionPath, false)
	summaryDuration := time.Since(summaryStarted)

	loaded := &loadedSessionState{
		InputDelivery:            queue,
		SessionPath:              sessionPath,
		ResponsesSteerOperations: steerRecords,
		SteerOutcomeUnknownCount: steerUnknownCount,
		Messages:                 append([]message.Message(nil), msgs...),
		Summary:                  summary,
	}
	if meta, metaErr := recovery.LoadSessionMeta(sessionPath); metaErr != nil {
		log.Warnf("failed to load session metadata session=%v error=%v", sessionPath, metaErr)
	} else if meta != nil {
		loaded.RecordedWorkDir = WorkDirState{
			Path:       meta.WorktreePath,
			WorktreeID: meta.WorktreeName,
			Branch:     meta.WorktreeBranch,
		}
	}
	if err := reconcileCompactionTransactions(sessionPath, loaded.Messages); err != nil {
		log.Warnf("failed to reconcile compaction transactions session=%v error=%v", sessionPath, err)
	}

	var (
		usageLedgerDuration     time.Duration
		usageLedgerEventCount   int64
		snapshotDuration        time.Duration
		subAgentRestoreDuration time.Duration
		todoFallbackDuration    time.Duration
	)

	usageLedgerDuration, usageLedgerEventCount = a.restoreSessionEvidence(loaded, sessionPath)
	if mailboxMsgs, mailboxErr := loadSubAgentMailboxMessages(sessionPath); mailboxErr != nil {
		log.Warnf("failed to load subagent mailbox log session=%v error=%v", sessionPath, mailboxErr)
		loaded.MailboxMessages = mailboxMsgs
		loaded.MailboxWritesBlockedErr = mailboxErr
		// The valid prefix (with its consumed acks already applied) still owns
		// its message ids: the watermark must start above it, or a later append
		// would reuse a prefix id and be deduped away once the corrupt row is
		// repaired. The log is deliberately left untouched.
		loaded.MailboxSeqMax = max(maxSubAgentMailboxSeq(sessionPath, mailboxMsgs), transcriptMailboxSeq)
	} else {
		migrationErr := tools.EnsureJobIDCounterAtLeast(a.parentCtx, sessionPath, structuredJobIDSequenceFloor(msgs))
		loaded.MailboxSeqMax = max(maxSubAgentMailboxSeq(sessionPath, mailboxMsgs), transcriptMailboxSeq)
		if migrationErr != nil {
			log.Warnf("failed to migrate session job id sequence after mailbox repair session=%v error=%v", sessionPath, migrationErr)
		} else {
			if compactErr := compactSubAgentMailboxLogs(sessionPath, mailboxMsgs); compactErr != nil {
				log.Warnf("failed to compact SubAgent mailbox logs session=%v error=%v", sessionPath, compactErr)
			}
			if compacted, reloadErr := loadSubAgentMailboxMessages(sessionPath); reloadErr != nil {
				log.Warnf("failed to reload compacted SubAgent mailbox log session=%v error=%v", sessionPath, reloadErr)
			} else {
				mailboxMsgs = compacted
			}
		}
		loaded.MailboxMessages = mailboxMsgs
	}
	if outbox, outboxErr := tools.LoadJobResultOutbox(sessionPath); outboxErr != nil {
		log.Warnf("failed to load job result outbox session=%v error=%v", sessionPath, outboxErr)
		loaded.JobResultOutbox = outbox
		loaded.JobResultOutboxErr = outboxErr
	} else {
		loaded.JobResultOutbox = outbox
	}
	if taskRecords, taskErr := loadDurableTaskRecords(sessionPath); taskErr != nil {
		if isDurableTaskRegistryCorruption(taskErr) {
			quarantinePath, quarantineErr := quarantineCorruptTaskRegistry(sessionPath)
			if quarantineErr != nil {
				log.Warnf("failed to quarantine corrupt durable task registry session=%v error=%v", sessionPath, quarantineErr)
			} else if quarantinePath != "" {
				log.Warnf("quarantined corrupt durable task registry session=%v path=%v error=%v", sessionPath, quarantinePath, taskErr)
			} else {
				log.Warnf("failed to load durable task registry session=%v error=%v", sessionPath, taskErr)
			}
		} else {
			log.Warnf("failed to load durable task registry session=%v error=%v", sessionPath, taskErr)
		}
	} else {
		loaded.TaskRecords = taskRecords
	}
	settlementMigrationDir := sessionPath
	// Coordination files degrade like the mailbox and task registry above: a
	// corrupt file costs that slice of coordination state, not the whole
	// session restore — the transcript itself is intact either way.
	if settlements, settlementErr := loadTaskSettlements(sessionPath); settlementErr != nil {
		log.Warnf("failed to load task settlements session=%v error=%v", sessionPath, settlementErr)
		loaded.TaskSettlements = settlements
		if !isTaskSettlementJournalCorruption(settlementErr) {
			settlementMigrationDir = ""
		} else if quarantinePath, quarantineErr := quarantineCorruptTaskSettlementJournal(sessionPath); quarantineErr != nil {
			// Rebuild settlements in memory only rather than appending after a
			// corrupt complete line and growing the broken journal every restore.
			settlementMigrationDir = ""
			log.Warnf("failed to quarantine corrupt task settlements session=%v error=%v", sessionPath, quarantineErr)
		} else if quarantinePath != "" {
			log.Warnf("quarantined corrupt task settlements session=%v path=%v", sessionPath, quarantinePath)
			// Re-seed the fresh journal with the recovered valid prefix so those
			// settlements keep their existing-wins protection even if the task
			// registry is lost later; repair marks them durable on this basis.
			if reseedErr := reseedTaskSettlementJournal(sessionPath, settlements); reseedErr != nil {
				settlementMigrationDir = ""
				log.Warnf("failed to re-seed recovered task settlements session=%v error=%v", sessionPath, reseedErr)
			}
		}
	} else {
		loaded.TaskSettlements = settlements
	}
	if requests, requestErr := loadAgentRequests(sessionPath); requestErr != nil {
		log.Warnf("failed to load agent requests session=%v error=%v", sessionPath, requestErr)
		loaded.AgentRequestsDegraded = true
	} else {
		loaded.AgentRequests = requests
	}
	if modelRefs := loaded.AgentModelRefs; len(modelRefs) > 0 {
		for _, rec := range loaded.TaskRecords {
			if rec == nil {
				continue
			}
			refs := modelRefs[strings.TrimSpace(rec.LatestInstanceID)]
			if rec.SelectedModelRef == "" {
				rec.SelectedModelRef = refs.Selected
			}
			if rec.RunningModelRef == "" {
				rec.RunningModelRef = refs.Running
			}
		}
	}

	snapshotDuration, subAgentRestoreDuration = a.applySessionSnapshot(loaded, sessionPath, tmpRecovery, started)
	loaded.JobOutputReceipts, loaded.JobOutputReceiptScanFailures = collectRestoredJobOutputReceipts(
		sessionPath,
		tmpRecovery,
		started,
		loaded.Messages,
		loaded.SubAgentStates,
		loaded.TaskRecords,
		loaded.JobResultOutbox,
	)
	if loaded.Pause != nil {
		if err := tmpRecovery.ValidateInputDeliveryCheckpoint(loaded.Pause); err != nil {
			return nil, err
		}
		var err error
		loaded.Pause.PendingInputs, err = tmpRecovery.RestorePendingInputs(loaded.Pause.PendingInputs)
		if err != nil {
			return nil, fmt.Errorf("restore paused input: %w", err)
		}
		histories := map[string][]message.Message{identity.MainAgentID: loaded.Messages}
		for _, state := range loaded.SubAgentStates {
			histories[state.TaskID] = state.Messages
		}
		loaded.Pause.PendingInputs = recovery.ReconcilePendingInputs(loaded.Pause.PendingInputs, histories)
	}
	if err := restoreNativeSessionReceipts(loaded, tmpRecovery); err != nil {
		return nil, fmt.Errorf("restore native request receipts: %w", err)
	}
	// Crash-window reconciliation of a model-driven apply. A crash between
	// the durable transcript rewrite and the applied settlement leaves the
	// recovery snapshot's proposal record reading accepted/preparing although
	// the applied checkpoint is the live transcript head: without this step
	// the restore would show the misleading "requested but not applied"
	// notice and lose the apply-interval anchor. Runs after the snapshot
	// fields are loaded (reconcileCompactionTransactions above has already
	// flipped any prepared manifest whose target matches the transcript) and
	// before activation consumes the loaded proposal. States that cannot be
	// proven from durable evidence are left untouched.
	reconcileLoadedModelDrivenCrashWindow(loaded, sessionPath)
	if usageLedgerEventCount == 0 && legacyUsageSnapshotPresent(sessionPath) {
		log.Warnf("session restore: legacy usage fields found but not migrated; session=%v", filepath.Base(sessionPath))
	}
	// Snapshots carry runtime projections, not attempt identity. In particular,
	// their synthetic attempt 1 must not replace a resumed task's durable
	// attempt and select an earlier settlement during repair.
	loaded.TaskRecords = mergeDurableTaskRecords(buildDurableTaskRecordsFromLoadedStates(loaded.SubAgentStates), loaded.TaskRecords)
	loaded.WorkflowRuns, loaded.WorkflowRunsErr = workflow.LoadRuns(sessionPath)
	cancellingRoots := workflowCancellationRoots(loaded.TaskRecords, workflow.CancellingTaskRefs(loaded.WorkflowRuns))
	if repairRestoredTaskTree(loaded.TaskRecords, cancellingRoots) {
		log.Warnf("repaired inconsistent SubAgent task tree during restore session=%v", sessionPath)
	}
	var settlementErr error
	loaded.TaskSettlements, settlementErr = migrateLegacyTaskSettlements(settlementMigrationDir, loaded.TaskRecords, loaded.TaskSettlements)
	if settlementErr != nil {
		return nil, settlementErr
	}
	if repairTaskRecordsFromSettlements(loaded.TaskRecords, loaded.TaskSettlements) {
		log.Warnf("repaired durable task records from settlement journal session=%v", sessionPath)
	}
	for _, state := range loaded.SubAgentStates {
		rec := loaded.TaskRecords[state.TaskID]
		if rec == nil || len(rec.InvokedSkillNames) > 0 {
			continue
		}
		rec.InvokedSkillNames = append(rec.InvokedSkillNames, invokedSkillNamesFromMessages(state.Messages)...)
		rec.InvokedSkillNames = normalizeSkillNames(rec.InvokedSkillNames)
	}
	loaded.SubAgentStates = filterRestorableSubAgentStates(loaded.SubAgentStates)

	if len(loaded.TodoItems) == 0 {
		todoStarted := time.Now()
		if rebuilt := rebuildTodosFromMessages(msgs); len(rebuilt) > 0 {
			loaded.TodoItems = rebuilt
		}
		todoFallbackDuration = time.Since(todoStarted)
	}

	if err := a.validatePausedSessionRestore(loaded); err != nil {
		return nil, err
	}
	log.Debugf("session restore load timing session=%v messages=%v subagents=%v usage_events=%v load_main_ms=%v normalize_main_ms=%v build_summary_ms=%v usage_ledger_ms=%v snapshot_ms=%v restore_subagents_ms=%v todos_fallback_ms=%v total_ms=%v", filepath.Base(sessionPath), len(loaded.Messages), len(loaded.SubAgentStates), usageLedgerEventCount, mainLoadDuration.Milliseconds(), normalizeDuration.Milliseconds(), summaryDuration.Milliseconds(), usageLedgerDuration.Milliseconds(), snapshotDuration.Milliseconds(), subAgentRestoreDuration.Milliseconds(), todoFallbackDuration.Milliseconds(), time.Since(loadStarted).Milliseconds())

	return loaded, nil
}

func (a *MainAgent) loadRestoredSubAgentStates(sessionPath string, rm *recovery.RecoveryManager, snap *recovery.SessionSnapshot, mailboxMsgs []SubAgentMailboxMessage, taskRecords map[string]*DurableTaskRecord, started map[recovery.ToolActivityKey]struct{}) []loadedSubAgentState {
	if rm == nil || snap == nil || a.llmFactory == nil {
		return nil
	}
	snapMeta := make(map[string]recovery.AgentSnapshot, len(snap.ActiveAgents))
	snapIDs := make([]string, 0, len(snap.ActiveAgents))
	for _, as := range snap.ActiveAgents {
		id := strings.TrimSpace(as.InstanceID)
		if id == "" {
			continue
		}
		snapMeta[id] = as
		snapIDs = append(snapIDs, id)
	}
	metaCache := make(map[string]*subAgentMeta)
	loadMeta := func(id string) *subAgentMeta {
		if meta, ok := metaCache[id]; ok {
			return meta
		}
		meta, err := loadSubAgentMeta(sessionPath, id)
		if err != nil {
			log.Warnf("loadRestoredSubAgentStates: failed to load subagent meta id=%v error=%v", id, err)
		}
		metaCache[id] = meta
		return meta
	}
	subIDs := snapIDs
	if len(taskRecords) == 0 || len(subIDs) == 0 {
		metaIDs := listSubAgentMetaIDs(sessionPath)
		if len(taskRecords) == 0 {
			// A missing or unreadable registry must not downgrade tasks to
			// their latest instance transcript: rebuild each task's instance
			// history from the per-instance metadata and restore it through
			// the same checkpoint-bounded path as a registry-backed restore.
			taskRecords = restoredTaskRecordsFromMeta(snapMeta, metaIDs, loadMeta)
			subIDs = slices.Concat(snapIDs, metaIDs)
		} else {
			subIDs = metaIDs
		}
	}
	subIDs = canonicalRestoredSubAgentIDs(subIDs, taskRecords)
	if len(subIDs) == 0 {
		return nil
	}
	recordsByLatest := make(map[string]*DurableTaskRecord, len(taskRecords))
	for _, rec := range taskRecords {
		if rec == nil {
			continue
		}
		if latest := strings.TrimSpace(rec.LatestInstanceID); latest != "" {
			recordsByLatest[latest] = rec
		}
	}
	mailboxByAgent := latestMailboxByAgentFromMessages(mailboxMsgs)
	migrateRestoredReplayBlobAgents(rm, subIDs, taskRecords)

	states := make([]loadedSubAgentState, 0, len(subIDs))
	for _, id := range subIDs {
		builder := newRestoredSubAgentBuilder(id)
		if snapState, ok := snapMeta[id]; ok {
			builder.seedFromSnapshot(snapState)
		}
		meta := loadMeta(id)
		builder.overlayMeta(meta)
		taskID := strings.TrimSpace(builder.state.TaskID)
		rec := cloneDurableTaskRecord(taskRecords[taskID])
		if rec == nil && taskID == "" {
			if latest := recordsByLatest[id]; latest != nil {
				rec = cloneDurableTaskRecord(latest)
				builder.state.TaskID = strings.TrimSpace(rec.TaskID)
			}
		}
		var (
			msgs []message.Message
			err  error
		)
		if rec != nil {
			msgs, err = loadTaskHistoryMessages(rm, rec, started)
		} else {
			msgs, err = rm.LoadMessages(id)
			msgs = normalizeRestoredMessages(msgs, started, id)
		}
		if err != nil {
			log.Warnf("loadRestoredSubAgentStates: failed to load messages, skipping id=%v error=%v", id, err)
			continue
		}
		builder.overlayMailbox(mailboxByAgent[id])
		builder.overlayTaskRecord(rec)
		builder.attachTranscript(msgs)
		builder.normalize()
		workDir := ""
		if meta != nil {
			workDir = meta.WorkDir
		}
		builder.state.skillSnapshot = restoredParkedSkillSnapshot(msgs, workDir, a.ContentRoot())
		states = append(states, builder.build())
	}
	return states
}

func migrateRestoredReplayBlobAgents(rm *recovery.RecoveryManager, subIDs []string, taskRecords map[string]*DurableTaskRecord) {
	if rm == nil {
		return
	}
	seen := make(map[string]struct{}, len(subIDs))
	migrate := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		if _, err := rm.MigrateInlineReplayBlobs(id); err != nil {
			log.Warnf("migrate inline replay blobs agent=%v error=%v", id, err)
		}
	}
	for _, id := range subIDs {
		migrate(id)
	}
	for _, rec := range taskRecords {
		if rec == nil {
			continue
		}
		for _, id := range taskInstanceHistoryIDs(rec) {
			migrate(id)
		}
	}
}

type restoredInstanceMeta struct {
	id     string
	meta   *subAgentMeta
	seq    uint64
	active bool
}

// restoredTaskRecordsFromMeta rebuilds durable task records from per-instance
// metadata when the registry is unavailable. Grouping by task ID and ordering
// by instance allocation sequence keeps every recorded instance in the task's
// merged history.
func restoredTaskRecordsFromMeta(snapMeta map[string]recovery.AgentSnapshot, metaIDs []string, loadMeta func(string) *subAgentMeta) map[string]*DurableTaskRecord {
	ids := make([]string, 0, len(snapMeta)+len(metaIDs))
	seen := make(map[string]struct{}, len(snapMeta)+len(metaIDs))
	for id := range snapMeta {
		if id == "" {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, id := range metaIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	sort.Strings(ids)

	groups := make(map[string][]restoredInstanceMeta)
	for _, id := range ids {
		meta := loadMeta(id)
		taskID := ""
		if snap, ok := snapMeta[id]; ok {
			taskID = strings.TrimSpace(snap.TaskID)
		}
		if taskID == "" && meta != nil {
			taskID = strings.TrimSpace(meta.TaskID)
		}
		if taskID == "" {
			taskID = id
		}
		_, active := snapMeta[id]
		groups[taskID] = append(groups[taskID], restoredInstanceMeta{
			id:     id,
			meta:   meta,
			seq:    instanceSequence(id),
			active: active,
		})
	}

	records := make(map[string]*DurableTaskRecord, len(groups))
	for taskID, instances := range groups {
		sort.Slice(instances, func(i, j int) bool {
			left, right := instances[i], instances[j]
			if left.seq != right.seq {
				return left.seq < right.seq
			}
			if left.active != right.active {
				return !left.active
			}
			return left.id < right.id
		})
		history := make([]string, 0, len(instances))
		for _, instance := range instances {
			history = append(history, instance.id)
		}
		latest := instances[len(instances)-1]
		builder := newRestoredSubAgentBuilder(latest.id)
		if snap, ok := snapMeta[latest.id]; ok {
			builder.seedFromSnapshot(snap)
		}
		builder.overlayMeta(latest.meta)
		if strings.TrimSpace(builder.state.TaskID) == "" {
			builder.state.TaskID = taskID
		}
		builder.state.InstanceHistory = history
		records[taskID] = taskRecordFromLoadedState(builder.build())
	}
	return records
}

func canonicalRestoredSubAgentIDs(ids []string, taskRecords map[string]*DurableTaskRecord) []string {
	if len(ids) == 0 || len(taskRecords) == 0 {
		return ids
	}
	historical := make(map[string]string)
	for _, rec := range taskRecords {
		if rec == nil {
			continue
		}
		latest := strings.TrimSpace(rec.LatestInstanceID)
		if latest == "" {
			continue
		}
		historical[latest] = latest
		for _, id := range rec.InstanceHistory {
			if id = strings.TrimSpace(id); id != "" && id != latest {
				historical[id] = latest
			}
		}
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if latest := historical[id]; latest != "" {
			id = latest
		}
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (a *MainAgent) activateLoadedSession(loaded *loadedSessionState) sessionRestoreResult {
	if loaded == nil {
		return sessionRestoreResult{}
	}
	// A restore is the only in-process transition that proves the transcript
	// again: the staged transaction was replayed from raw bytes above, so the
	// uncertain-publication gate no longer applies.
	a.transcriptUncertain.clear()

	// Activation is a session boundary: model-driven checkpoint intent is
	// session-scoped, so the replaced session's proposal lifecycle and any
	// unconsumed one-shot notice must not leak into the loaded one. The
	// proposal is re-populated below only when the loaded snapshot carries
	// one (the frozen session already persisted its own).
	a.modelDrivenProposal = modelDrivenProposalState{}
	a.pendingModelDrivenNotice = ""
	// Checkpoint file snapshots are a request-only cache of the replaced
	// session; the loaded one starts from fresh permission-checked reads.
	a.compactionFiles.reset()
	a.resetCacheEvidence()
	a.restoreCacheHitStats(loaded.UsageStats)
	a.clearReductionCache(true)
	a.resetLLMModelRun()
	loaded.Messages = restoreQuestionMessages(loaded.Messages)
	if r := a.directoryInstructions.Swap(nil); r != nil {
		r.cancel()
	}
	a.directoryPreparation = nil
	// Resume restores the target transcript before the session identity advances.
	// Open the body-history boundary against the current (replaced) history so
	// the restored target is admitted while the old body is retired.
	a.beginSkillBodyHistoryTransition()
	a.ctxMgr.RestoreMessages(append([]message.Message(nil), loaded.Messages...))
	a.restoreQuestions(loaded.Messages)
	a.installContextNoticePresence(loaded.Messages)
	a.mailboxDeliveryPaused.Store(true)
	a.mailboxRestoreHeld = loaded.Takeover == nil
	// Activation replaces the session: the replaced session's in-memory
	// mailbox pipeline is dropped wholesale (see
	// resetSubAgentMailboxRuntime); the mailbox ids and queues are rebuilt
	// below from the loaded mailbox log before its unconsumed messages are
	// replayed.
	a.resetSubAgentMailboxRuntime()
	if cause := loaded.MailboxWritesBlockedErr; cause != nil {
		a.blockMailboxWrites("load mailbox log", loaded.SessionPath, "", mailboxWriteBlockLogPath(loaded.SessionPath, cause), cause)
	}
	restoredMessages := a.ctxMgr.Snapshot()
	a.resetRuntimeEvidenceFromMessages(restoredMessages)
	a.fileTrack = filelock.NewFileTracker()
	a.lazyReadMemo.reset()
	a.restoreMainTrackedFileState(restoredMessages)
	a.ctxMgr.RestoreStats(loaded.ContextUsage)
	if len(restoredMessages) > 0 {
		a.ctxMgr.RestoreContextReading(loaded.ContextReading)
		// Restored readings are display-only until this run receives a response.
		a.setUsageObservationModelRef("")
	}
	a.setPendingCompactionResume(loaded.PendingCompactionResume)
	a.lastModelDrivenApplyBatch = loaded.LastModelDrivenApplyBatch
	if proposal := loaded.ModelDrivenProposal; proposal != nil {
		a.modelDrivenProposal = modelDrivenProposalState{
			requestID: strings.TrimSpace(proposal.RequestID),
			status:    strings.TrimSpace(proposal.Status),
			reason:    strings.TrimSpace(proposal.Reason),
			updatedAt: proposal.UpdatedAt,
			argsJSON:  strings.TrimSpace(proposal.ArgsJSON),
		}
		if strings.TrimSpace(proposal.RequestID) != "" && modelDrivenProposalNeedsRecoveryNotice(proposal.Status) {
			a.pendingModelDrivenNotice = "A model-driven checkpoint request was accepted before the previous session ended but was not applied; the previous context remains authoritative. The request arguments were preserved for audit only and will not be applied automatically."
		}
	}
	a.stageCompletionCandidateTurnID = loaded.StageCompletionCandidateTurnID
	a.stageCompletionCandidatePending = loaded.StageCompletionCandidatePending
	// Restore starts a fresh compaction window for the reminder-class overlay
	// claims (the session epoch also advances, so the claim keys change
	// anyway; resetting the generation keeps the two windows consistent).
	a.compactionWindowGeneration = 0
	a.clearCompactionGrace()
	a.autoCompactRequestGeneration.Store(loaded.AutoCompactRequestGeneration)
	if resume := a.pendingCompactionResume; resume != nil &&
		resume.Kind == string(compactionResumeAutoContinue) &&
		strings.TrimSpace(resume.UserIntent) == "" &&
		!a.hasQueuedUserInputForRecovery() {
		for _, msg := range slices.Backward(restoredMessages) {
			// A request after the summary can have no replayable text.
			if message.IsUserAuthored(msg) && len(msg.Parts) > 0 {
				break
			}
			if !msg.IsCompactionSummary {
				continue
			}
			if compactionSummaryHasUnknownUserRequest(msg.Content) {
				resume.AwaitUserInput = true
			}
			break
		}
	}
	// Retention signal totals follow the usage-tracker lifecycle: the /new
	// reset clears them with the usage tracker, and a restore must do the
	// same so the replaced session's counts never feed the resumed session's
	// apply windows.
	a.resetSessionRetentionSignals()
	if a.usageTracker != nil {
		a.usageTracker.RestoreStats(loaded.UsageStats)
	}
	a.todoMu.Lock()
	a.todoItems = filterRestoredTodosByLatestCompactionSummary(restoredMessages, loaded.TodoItems)
	restoredTodoCount := len(a.todoItems)
	a.todoMu.Unlock()
	if _, load := a.lspSessionCallbacks(); load != nil {
		load(restoredMessages)
	}
	// Shared with the post-compaction reset so a restored session and a live
	// compacted one always derive the same state from the same messages.
	a.resetInvokedSkillsFromMessages(restoredMessages)

	if manager := a.recoveryManager(); manager != nil {
		if a.walltime != nil {
			a.walltime.flush()
		}
		a.clearRecoveryManagerIf(manager)
		manager.Close()
	}
	a.resetThinkingTranslationSeen()
	a.advanceSessionIdentity(loaded.SessionPath)
	a.installPausedSession(loaded)
	tools.ResumeJobSession(loaded.SessionPath)
	// The restored directory may have been compacted by another process since
	// this snapshot was taken; see installSessionTarget.
	if err := a.reseedCompactionIndexAllocator(loaded.SessionPath); err != nil {
		log.Warnf("reseed compaction index allocator for restored session error=%v path=%v", err, loaded.SessionPath)
	}
	// Allocators for directories this process no longer works on are dropped
	// so the per-directory map cannot grow with every restore.
	a.pruneCompactionIndexAllocators(loaded.SessionPath)
	cleanupStalePendingCompactions(a.sessionDir, 5*time.Minute)
	a.resetInputDeliverySession()
	a.installRecoveryManager(recovery.NewRecoveryManager(loaded.SessionPath))
	if loaded.InputDelivery != nil {
		a.delivery.committed = loaded.InputDelivery.Clone()
		a.delivery.loading = true
		a.delivery.restoredHeld = deliveryHasQueuedInput(a.delivery.committed)
		a.publishInputDelivery()
	}
	a.ensureLLMSessionIdentity(a.llmClient)
	if a.usageLedger != nil {
		a.usageLedger.Close()
	}
	a.usageLedger = analytics.NewUsageLedger(loaded.SessionPath, a.contentRoot)
	if loaded.UsageScanned {
		a.usageLedger.PrimeSummaryCursor(loaded.UsageLastEventID)
	}
	if a.fileBackups != nil {
		// activateLoadedSession bypasses installSessionTarget (which switches
		// the backup directory for /new and fork); without this the resumed
		// session would keep writing risky-write backups into the replaced
		// session's directory.
		a.fileBackups.SetSessionDir(loaded.SessionPath)
	}
	if a.walltime != nil {
		a.walltime.repointLedger(a.usageLedger)
		a.walltime.restoreStats(loaded.WalltimeStats)
	}
	summary := cloneSessionSummary(loaded.Summary)
	if summary != nil {
		summary.Locked = a.sessionLock != nil
	}
	a.setSessionSummary(summary)
	a.resetSessionBuildState()
	// Persistence health is a per-session property; see installSessionTarget.
	a.resetPersistenceHealthForSessionTarget()
	a.setTaskRecords(loaded.TaskRecords)
	a.normalizeRestoredExternalTaskRecords()
	a.reconcileRestoredWaitingJobTasks(loaded.SessionPath, loaded.MailboxMessages, loaded.JobResultOutbox, loaded.JobResultOutboxErr, loaded.JobOutputReceipts, loaded.JobOutputReceiptScanFailures)
	a.resetTaskCoordination(a.sessionEpoch, loaded.TaskSettlements)
	a.resetAgentRequests(loaded.AgentRequests)
	a.guardDegradedAgentRequestSeq(loaded.AgentRequestsDegraded)
	advanceInstanceCountersForTaskRecords(loaded.TaskRecords)
	if nextAdhoc := nextAdhocSeqFromTaskRecords(loaded.TaskRecords); nextAdhoc > 0 {
		a.adhocSeq.Store(nextAdhoc)
	}
	a.persistTaskRegistry()
	a.applySessionModelPoolState(loaded)
	if err := a.restoreMainRoleFromSession(loaded.ActiveRole); err != nil {
		log.Warnf("restore session role failed session=%v role=%v error=%v", loaded.SessionPath, loaded.ActiveRole, err)
	}
	a.scheduleReductionStatsRefresh()
	a.restoreWorkflowRuns(loaded.WorkflowRuns, loaded.WorkflowRunsErr)
	if loaded.MailboxSeqMax > 0 {
		a.subAgentMailboxSeq.Store(loaded.MailboxSeqMax)
	}
	if a.sessionTargetChangedFn != nil {
		a.sessionTargetChangedFn(loaded.SessionPath)
	}
	a.orchestrationMetrics.resetCorrelations()
	for _, rec := range loaded.TaskRecords {
		if rec != nil && rec.RuntimeParked {
			a.orchestrationMetrics.trackParked(rec.TaskID, rec.UpdatedAt)
		}
	}
	a.subAgentMailboxIDsMu.Lock()
	a.subAgentMailboxIDs = make(map[string]struct{}, len(loaded.MailboxMessages))
	a.subAgentMailboxConsumed = make(map[string]struct{})
	a.scriptNotifyFingerprints = make(map[string]string)
	for _, msg := range loaded.MailboxMessages {
		if messageID := strings.TrimSpace(msg.MessageID); messageID != "" {
			a.subAgentMailboxIDs[messageID] = struct{}{}
			if msg.Consumed {
				a.subAgentMailboxConsumed[messageID] = struct{}{}
			}
		}
		if key := scriptNotificationKey(msg.SourceJob, msg.EventID); key != "" && msg.Fingerprint != "" {
			if _, exists := a.scriptNotifyFingerprints[key]; !exists {
				a.scriptNotifyFingerprints[key] = msg.Fingerprint
			}
		}
	}
	a.subAgentMailboxIDsMu.Unlock()
	// A mailbox message whose delivery already reached the restored main
	// transcript is not replayed. The message is appended to the main
	// conversation at request dispatch (buildTurnOverlayMessages) but its
	// consumed ack is only written at turn teardown, so a process that dies
	// inside that window would otherwise re-deliver a report the model has
	// already seen and acted on; the replayed copy would make the main agent
	// act on the same report a second time. The at-least-once delivery window
	// therefore ends at the durable transcript row, which is why restore
	// treats an unconsumed-but-appended message as already delivered.
	deliveredMessageIDs := conversationMailboxIDs(restoredMessages)
	for _, msg := range loaded.MailboxMessages {
		if msg.Consumed {
			continue
		}
		if _, delivered := deliveredMessageIDs[strings.TrimSpace(msg.MessageID)]; delivered {
			continue
		}
		a.enqueueRestoredMailboxMessage(msg)
	}
	// Rebuild notifications missing from committed terminal outcomes. A
	// prepared mailbox without its settlement is not a terminal outcome.
	a.restoreSynthesizeUndeliveredTerminalMailboxes(loaded.MailboxMessages)
	a.replayRestoredJobResultOutbox(loaded.MailboxMessages, loaded.JobResultOutbox, loaded.JobOutputReceipts, loaded.JobOutputReceiptScanFailures)
	a.refreshSubAgentInboxSummary()

	agentCount := a.restoreLoadedSubAgents(loaded.SubAgentStates)
	a.restoreMissingSubAgentCancellationNotices()
	return sessionRestoreResult{
		SessionPath:              loaded.SessionPath,
		MessageCount:             len(restoredMessages),
		TodoCount:                restoredTodoCount,
		AgentCount:               agentCount,
		SteerOutcomeUnknownCount: loaded.SteerOutcomeUnknownCount,
	}
}

func modelDrivenProposalNeedsRecoveryNotice(status string) bool {
	switch strings.TrimSpace(status) {
	case "", modelDrivenProposalAccepted, modelDrivenProposalPreparing:
		return true
	default:
		return false
	}
}

// reconcileLoadedModelDrivenCrashWindow corrects the loaded model-driven
// proposal record when the durable transcript proves the checkpoint apply
// landed before the crash (see modelDrivenCommittedApplyBatch). A pre-apply
// proposal record (accepted/preparing) is moved to applied, its audit args
// copy is cleared, and the lastModelDrivenApplyBatch anchor is restored from
// the batch the checkpoint message stamped. A record that was already
// persisted as applied can still carry the previous anchor: the apply used to
// persist the applied transition before assigning the new interval anchor, so
// a crash between the two writes left an applied record with a stale anchor
// that the next interval gate would read as an older apply. The anchor is
// bumped whenever the committed transcript proves a newer apply than the
// restored anchor, so the anchor is never lost for either crash shape. It only
// ever upgrades a pre-apply or applied proposal record that
// modelDrivenCommittedApplyBatch can prove against durable state; terminal
// settles (skipped/failed/cancelled) and everything else keep the recorded
// state untouched.
func reconcileLoadedModelDrivenCrashWindow(loaded *loadedSessionState, sessionDir string) {
	if loaded == nil {
		return
	}
	proposal := loaded.ModelDrivenProposal
	if proposal == nil || strings.TrimSpace(proposal.RequestID) == "" {
		return
	}
	// A terminal settle other than applied never produced a committed apply
	// manifest, so there is nothing to prove or heal.
	if isModelDrivenProposalTerminal(proposal.Status) && proposal.Status != modelDrivenProposalApplied {
		return
	}
	batch, ok := modelDrivenCommittedApplyBatch(sessionDir, loaded.Messages, proposal.RequestID)
	if !ok {
		return
	}
	if modelDrivenProposalNeedsRecoveryNotice(proposal.Status) {
		proposal.Status = modelDrivenProposalApplied
		proposal.Reason = "checkpoint apply was reconciled as applied after a crash between the durable rewrite and its settlement"
		proposal.UpdatedAt = time.Now()
		proposal.ArgsJSON = ""
	}
	if loaded.LastModelDrivenApplyBatch < batch {
		loaded.LastModelDrivenApplyBatch = batch
	}
	log.Infof("restore reconciled model-driven apply crash window session=%v proposal_id=%v apply_batch=%v", filepath.Base(sessionDir), proposal.RequestID, batch)
}

// enqueueRestoredMailboxMessage delivers a mailbox message that is already
// durably persisted (loaded from the mailbox log, or synthesized during
// restore) into the owner's inbox without re-writing it.
func (a *MainAgent) enqueueRestoredMailboxMessage(msg SubAgentMailboxMessage) {
	if terminalMailboxOutcome(msg) != "" {
		a.subs.mu.RLock()
		settlement := a.subs.settlements[taskAttemptKey{TaskID: msg.TaskID, Attempt: msg.Attempt}]
		committed := terminalMailboxMatchesSettlement(msg, settlement)
		a.subs.mu.RUnlock()
		if !committed {
			return
		}
	}
	a.orchestrationMetrics.recordMailboxCreated(msg.MessageID, msg.CreatedAt)
	// The durable row is the source of truth for the TUI queue. Emit this
	// before routing so restore rebuilds the same waiting view as a live
	// persisted enqueue; delivery will later replace it with the transcript
	// card after the target history append succeeds.
	a.emitToTUI(MailboxQueuedEvent{Message: msg})
	a.deliverSubAgentMailbox(msg)
}

// replayRestoredJobResultOutbox turns a durable outbox row whose mailbox append
// never landed into a normal background_result mailbox row. The row is persisted
// before delivery (durable-first); a failure keeps the outbox row for the next
// restore instead of losing the result. Rows whose MessageID is already in the
// mailbox log are left to the normal mailbox replay/dedupe path, and nothing is
// deleted here: only the consumed boundary may clean an outbox row.
func (a *MainAgent) replayRestoredJobResultOutbox(mailboxMsgs []SubAgentMailboxMessage, outbox []tools.JobResultOutboxEntry, receipts []tools.JobResultOutboxKey, receiptScanFailures map[string]error) {
	if a == nil || len(outbox) == 0 {
		return
	}
	consumed := make(map[tools.JobResultOutboxKey]struct{}, len(receipts))
	for _, key := range receipts {
		consumed[key] = struct{}{}
	}
	persisted := make(map[string]struct{}, len(mailboxMsgs))
	for _, msg := range mailboxMsgs {
		if messageID := strings.TrimSpace(msg.MessageID); messageID != "" {
			persisted[messageID] = struct{}{}
		}
	}
	for _, entry := range outbox {
		if _, ok := consumed[entry.Key]; ok {
			if err := tools.ConfirmJobOutputReceipt(entry.Key); err != nil {
				log.Warnf("failed to clean consumed job result outbox; keeping receipt evidence job_id=%v error=%v", entry.Key.JobID, err)
			}
			continue
		}
		outboxTaskID := strings.TrimSpace(entry.Key.TaskID)
		if cause, failed := receiptScanFailures[outboxTaskID]; outboxTaskID != "" && failed {
			log.Warnf("job result outbox replay deferred task_id=%v job_id=%v error=%v", outboxTaskID, entry.Key.JobID, cause)
			continue
		}
		jobID := strings.TrimSpace(entry.Key.JobID)
		if jobID == "" {
			continue
		}
		payload := entry.Payload
		if payload.EffectiveID() != jobID {
			log.Warnf("job result outbox payload id mismatch job_id=%v payload_id=%v", jobID, payload.EffectiveID())
			continue
		}
		if payload.SessionDir != "" && payload.SessionDir != a.SessionDir() {
			log.Warnf("job result outbox belongs to another session job_id=%v outbox_session=%v active_session=%v", jobID, payload.SessionDir, a.SessionDir())
			continue
		}
		messageID := strings.TrimSpace(entry.MessageID)
		if messageID == "" {
			messageID = tools.JobResultMessageID(jobID)
		}
		if _, ok := persisted[messageID]; ok {
			// The mailbox row is already durable. If it was consumed, the outbox
			// row is only leftover evidence from a crash between the ack and its
			// unlink; finish that cleanup without replaying the result.
			if a.isSubAgentMailboxConsumed(messageID) {
				if err := tools.MarkJobResultConsumed(a.SessionDir(), jobID); err != nil {
					log.Warnf("failed to finish consumed job result outbox cleanup job_id=%v error=%v", jobID, err)
				}
			}
			continue
		}
		attempt := payload.TaskAttempt
		taskID := strings.TrimSpace(payload.TaskID)
		ownerTaskID := taskID
		ownerAgentID := strings.TrimSpace(payload.AgentID)
		if payload.RetainForOwner && payload.ParentCancelled {
			// The live retention path resolves the durable record and labels
			// the row with its canonical task/instance identity; only a missing
			// payload attempt is replaced from the record. Replay must do the
			// same, or restore loses the cancelled-attempt marker and attaches
			// the retained result to a stale task identity.
			rec := a.taskRecordByTaskID(payload.TaskID)
			if rec == nil && ownerAgentID != "" {
				rec = a.taskRecordByInstanceID(payload.AgentID)
			}
			if rec != nil {
				if attempt == 0 {
					attempt = rec.Attempt
				}
				taskID = strings.TrimSpace(rec.TaskID)
				ownerTaskID = taskID
				ownerAgentID = strings.TrimSpace(rec.LatestInstanceID)
				if ownerAgentID == "" {
					ownerAgentID = strings.TrimSpace(payload.AgentID)
				}
			}
		}
		msg := SubAgentMailboxMessage{
			MessageID:      messageID,
			Kind:           SubAgentMailboxKindBackgroundResult,
			Priority:       SubAgentMailboxPriorityNotify,
			MessageType:    AgentMessageTypeNotice,
			Summary:        retainedJobResultSummary(&payload, attempt),
			TaskID:         taskID,
			Attempt:        attempt,
			BackgroundID:   jobID,
			RetainForOwner: payload.RetainForOwner,
			OwnerAgentID:   ownerAgentID,
			OwnerTaskID:    ownerTaskID,
			CreatedAt:      entry.CommittedAt,
		}
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = time.Now()
		}
		if err := a.prepareSubAgentMailboxMessage(&msg); err != nil {
			log.Warnf("failed to restore durable job result; keeping outbox row job_id=%v error=%v", jobID, err)
			continue
		}
		a.markSubAgentMailboxSeen(msg.MessageID)
		a.deliverSubAgentMailbox(msg)
	}
}

// restoreSynthesizeUndeliveredTerminalMailboxes rebuilds notifications for
// committed outcomes not covered by the mailbox log. Retention preserves each
// current settlement's consumed terminal message and ack as delivery evidence.
// Explicit stops and cascade cancellations do not notify; only expiry does.
// If synthesis itself cannot persist, this run still delivers the notification,
// but a restart may repeat it.
func (a *MainAgent) restoreSynthesizeUndeliveredTerminalMailboxes(mailboxMsgs []SubAgentMailboxMessage) {
	now := time.Now()
	a.subs.mu.RLock()
	records := make([]*DurableTaskRecord, 0, len(a.subs.taskRecords))
	for _, rec := range a.subs.taskRecords {
		if rec != nil {
			records = append(records, cloneDurableTaskRecord(rec))
		}
	}
	a.subs.mu.RUnlock()
	for _, rec := range records {
		terminalState := SubAgentState(strings.TrimSpace(rec.State))
		var kind SubAgentMailboxKind
		var completion *CompletionEnvelope
		switch terminalState {
		case SubAgentStateCompleted:
			kind = SubAgentMailboxKindCompleted
			completion = normalizeCompletionEnvelope(rec.LastCompletion)
			if completion == nil {
				a.subs.mu.RLock()
				if settlement := a.subs.settlements[taskAttemptKey{TaskID: rec.TaskID, Attempt: rec.Attempt}]; settlement != nil {
					completion = normalizeCompletionEnvelope(settlement.Completion)
				}
				a.subs.mu.RUnlock()
			}
			if completion == nil {
				continue
			}
		case SubAgentStateFailed:
			kind = SubAgentMailboxKindRiskAlert
		case SubAgentStateCancelled:
			if !recordWasWaitingOwnerExpiry(rec) {
				continue
			}
			kind = SubAgentMailboxKindRiskAlert
		default:
			continue
		}
		if restoredTerminalNotificationCovered(mailboxMsgs, rec, kind) {
			continue
		}
		instanceID := strings.TrimSpace(rec.LatestInstanceID)
		if instanceID == "" && len(rec.InstanceHistory) > 0 {
			instanceID = strings.TrimSpace(rec.InstanceHistory[len(rec.InstanceHistory)-1])
		}
		if instanceID == "" {
			continue
		}
		msg := a.buildRestoredTerminalMailboxMessage(rec, instanceID, kind, completion, now)
		if msg == nil {
			continue
		}
		a.normalizeSubAgentMailboxMessage(msg)
		if err := a.persistSubAgentMailboxMessage(*msg); err != nil {
			log.Warnf("synthesized terminal mailbox durability degraded task_id=%v kind=%v error=%v", rec.TaskID, kind, err)
		}
		a.enqueueRestoredMailboxMessage(*msg)
		log.Infof("synthesized lost terminal mailbox for settled task task_id=%v attempt=%v instance_id=%v kind=%v", rec.TaskID, rec.Attempt, instanceID, kind)
	}
}

// buildRestoredTerminalMailboxMessage rebuilds the terminal notification
// mailbox a settled task lost to the commit-to-delivery crash window.
// Completed tasks get their persisted completion envelope; Failed and
// WaitingOwner-expiry records get the risk_alert their producers queue, rebuilt
// from the durable record alone (the producer-side error value is not durably
// retained, so the summary comes from the record).
func (a *MainAgent) buildRestoredTerminalMailboxMessage(rec *DurableTaskRecord, instanceID string, kind SubAgentMailboxKind, completion *CompletionEnvelope, now time.Time) *SubAgentMailboxMessage {
	taskID := strings.TrimSpace(rec.TaskID)
	if taskID == "" {
		return nil
	}
	msg := SubAgentMailboxMessage{
		MessageID:    a.nextSubAgentMailboxMessageID(instanceID),
		AgentID:      instanceID,
		TaskID:       taskID,
		Attempt:      rec.Attempt,
		OwnerAgentID: strings.TrimSpace(rec.OwnerAgentID),
		OwnerTaskID:  strings.TrimSpace(rec.OwnerTaskID),
		CreatedAt:    now,
	}
	switch kind {
	case SubAgentMailboxKindCompleted:
		summary := strings.TrimSpace(rec.LastSummary)
		if summary == "" && completion != nil {
			summary = strings.TrimSpace(completion.Summary)
		}
		msg.Kind = SubAgentMailboxKindCompleted
		msg.Subtype = agentMessageSubtypeTaskCompletion
		msg.Priority = SubAgentMailboxPriorityUrgent
		msg.Summary = summary
		msg.Payload = summary
		msg.Completion = completion
	case SubAgentMailboxKindRiskAlert:
		// Failed and expiry risk_alert messages share the interrupt priority and
		// the sweep's risk_alert shape; only the reason wording differs.
		msg.Kind = SubAgentMailboxKindRiskAlert
		msg.Priority = SubAgentMailboxPriorityInterrupt
		if SubAgentState(strings.TrimSpace(rec.State)) == SubAgentStateFailed {
			msg.Subtype = agentMessageSubtypeTaskFailure
			summary := strings.TrimSpace(rec.LastSummary)
			if summary == "" {
				summary = "SubAgent task failed"
			}
			msg.Summary = summary
			payload := fmt.Sprintf(
				"SubAgent task terminated without completion.\n- task_id: %s\n- agent_id: %s\n- summary: %s\n",
				taskID, instanceID, summary)
			if ref, ok := lastCompletionRejectionRef(rec.LastArtifactRefs); ok {
				rejection, rejectionErr := loadCompletionRejectionContext(a.sessionDir, rec.TaskID, rec.Attempt, ref)
				if rejectionErr != nil {
					// Do not inject unverified artifact text as the rejection
					// reason. The owner still sees that the evidence exists but
					// could not be trusted, which is the fail-closed outcome.
					payload += completionRejectionUnavailableFields(ref, rejectionErr)
				} else {
					payload += completionRejectionFailureFields(*rejection)
					msg.ArtifactRefs = mergeCompletionRejectionRef(nil, rejection)
				}
			}
			msg.Payload = payload + "- required_action: inspect the failure and retry, reassign, or report the blocker; do not treat the task as completed."
		} else {
			// WaitingOwner expiry: reuse the sweep's mailbox template so the
			// owner sees the same notification as a live expiry.
			summary := strings.TrimSpace(rec.LastSummary)
			if summary == "" {
				summary = waitingOwnerExpiryClosedReasonPrefix
			}
			expiry := a.buildWaitingOwnerExpiryAlertMailbox(nil, rec, summary)
			if expiry == nil {
				return nil
			}
			expiry.MessageID = msg.MessageID
			expiry.AgentID = instanceID
			expiry.CreatedAt = now
			expiry.Attempt = rec.Attempt
			return expiry
		}
	}
	return &msg
}

// recordWasWaitingOwnerExpiry reports whether a Cancelled task record was
// cancelled by the WaitingOwner expiry sweep rather than by a user stop or a
// cascade cancellation. Only the expiry sweep queues a risk_alert mailbox
// before its terminal commit, so only such cancellations can lose that
// notification to the commit-to-delivery crash window; the other cancellation
// producers never notify and must not gain a notification from restore. The
// sweep records its expiry reason as the terminal ClosedReason (see
// waitingOwnerExpiryClosedReasonPrefix); every cancellation variant it writes
// starts with that prefix.
func recordWasWaitingOwnerExpiry(rec *DurableTaskRecord) bool {
	return rec != nil && strings.HasPrefix(strings.TrimSpace(rec.ClosedReason), waitingOwnerExpiryClosedReasonPrefix)
}

// A missing LastMailboxID is not delivery evidence: it may belong to an earlier
// attempt, or to a non-terminal alert. Retention keeps the current settlement's
// terminal message and ack so coverage can be proven from the mailbox itself.
func restoredTerminalNotificationCovered(msgs []SubAgentMailboxMessage, rec *DurableTaskRecord, kind SubAgentMailboxKind) bool {
	for _, msg := range msgs {
		if msg.Kind == kind && terminalMailboxMatchesSettlement(msg, rec.LatestSettlement) {
			return true
		}
	}
	return false
}

func (a *MainAgent) restoreMainRoleFromSession(roleName string) error {
	roleName = strings.TrimSpace(roleName)
	if roleName == "" {
		return nil
	}
	cfg, ok := a.agentConfigs[roleName]
	if !ok || cfg == nil {
		return fmt.Errorf("unknown restored role %q", roleName)
	}

	a.stateMu.Lock()
	a.activeConfig = cfg
	a.stateMu.Unlock()
	a.rebuildRuleset()
	a.refreshSystemPrompt()

	appliedModel := false
	if nextRef := a.defaultRoleModelRef(cfg); nextRef != "" {
		if err := a.ApplyInitialModel(nextRef); err != nil {
			return fmt.Errorf("apply restored role %q model %q: %w", roleName, nextRef, err)
		}
		appliedModel = true
	}
	a.mainModelPolicyDirty.Store(!appliedModel)
	return nil
}

type mailboxAckLogError struct {
	Path string
	Line int
	Err  error
}

func (e *mailboxAckLogError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("subagent mailbox ack log is corrupt path=%s line=%d: %v", e.Path, e.Line, e.Err)
	}
	return fmt.Sprintf("read subagent mailbox ack log path=%s: %v", e.Path, e.Err)
}

func (e *mailboxAckLogError) Unwrap() error { return e.Err }

func mailboxWriteBlockLogPath(sessionPath string, cause error) string {
	if corruption, ok := errors.AsType[*MailboxLogCorruptionError](cause); ok && corruption.Path != "" {
		return corruption.Path
	}
	if ackErr, ok := errors.AsType[*mailboxAckLogError](cause); ok && ackErr.Path != "" {
		return ackErr.Path
	}
	return filepath.Join(sessionPath, "subagents", "mailbox.jsonl")
}

type restoredMailboxAgentState struct {
	State       SubAgentState
	LastSummary string
}

// MailboxLogCorruptionError reports invalid bytes in the middle of
// mailbox.jsonl. The loader still returns every valid prefix row; the file is
// left untouched because deleting unknown data could destroy a durable result.
type MailboxLogCorruptionError struct {
	Path   string
	Offset int64
	Err    error
}

func (e *MailboxLogCorruptionError) Error() string {
	return fmt.Sprintf("subagent mailbox log is corrupt path=%s offset=%d: %v", e.Path, e.Offset, e.Err)
}

func (e *MailboxLogCorruptionError) Unwrap() error { return e.Err }

func loadSubAgentMailboxMessages(sessionPath string) ([]SubAgentMailboxMessage, error) {
	path := filepath.Join(sessionPath, "subagents", "mailbox.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	out := make([]SubAgentMailboxMessage, 0, len(lines))
	var corruptionErr error
	var lastValidEnd int64
	var cursor int64
	for i, line := range lines {
		lineStart := cursor
		cursor += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if len(line) > 0 && line[len(line)-1] == '\n' {
				lastValidEnd = cursor
			}
			continue
		}
		var msg SubAgentMailboxMessage
		if decodeErr := json.Unmarshal(trimmed, &msg); decodeErr != nil {
			last := true
			for _, later := range lines[i+1:] {
				if len(bytes.TrimSpace(later)) > 0 {
					last = false
					break
				}
			}
			if !last {
				// A complete record after the bad bytes proves mid-file damage.
				// Keep the file intact and report it after the valid prefix has
				// gone through the same ack application and dedup as a clean log:
				// otherwise consumed prefix rows would be replayed and the
				// sequence watermark would restart below the corrupt row, so a
				// later append could reuse a prefix id and stay hidden forever.
				corruptionErr = &MailboxLogCorruptionError{Path: path, Offset: lineStart, Err: decodeErr}
				break
			}
			// A torn final record is recoverable only when every prefix row is
			// valid. Truncate and sync before any later append can join the tail.
			if truncErr := truncateSubAgentMailboxLog(sessionPath, lastValidEnd); truncErr != nil {
				return out, &MailboxLogCorruptionError{Path: path, Offset: lineStart, Err: errors.Join(decodeErr, truncErr)}
			}
			log.Warnf("repaired torn SubAgent mailbox tail session=%v offset=%v invalid_bytes=%v", sessionPath, lastValidEnd, len(trimmed))
			break
		}
		normalizeAgentMessageContract(&msg)
		out = append(out, msg)
		if len(line) > 0 && line[len(line)-1] == '\n' {
			lastValidEnd = cursor
		} else if err := appendMailboxLogNewline(sessionPath); err != nil {
			return out, &MailboxLogCorruptionError{Path: path, Offset: lineStart, Err: err}
		} else {
			lastValidEnd = cursor + 1
		}
	}
	acks, err := loadSubAgentMailboxAcks(sessionPath)
	if err != nil {
		return out, errors.Join(corruptionErr, err)
	}
	out = applyMailboxAcks(out, acks)
	seen := make(map[string]struct{}, len(out))
	deduped := out[:0]
	for _, msg := range out {
		messageID := strings.TrimSpace(msg.MessageID)
		if messageID != "" {
			if _, ok := seen[messageID]; ok {
				continue
			}
			seen[messageID] = struct{}{}
		}
		deduped = append(deduped, msg)
	}
	return deduped, corruptionErr
}

// appendMailboxLogNewline terminates a complete final record that lost only its
// newline, so a later append cannot join it and make both rows unreachable.
func appendMailboxLogNewline(sessionDir string) error {
	path := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	f, err := privatefs.OpenFile(sessionDir, path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte{'\n'}); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func latestMailboxByAgentFromMessages(msgs []SubAgentMailboxMessage) map[string]restoredMailboxAgentState {
	out := make(map[string]restoredMailboxAgentState)
	for _, msg := range msgs {
		if strings.TrimSpace(msg.AgentID) == "" {
			continue
		}
		state := SubAgentStateIdle
		switch msg.Kind {
		case SubAgentMailboxKindProgress:
			// Progress is historical telemetry, not proof that a restored worker
			// is still live/runnable. Restored workers do not hold semaphore slots
			// and must not be resumed through the normal focused running path.
			state = SubAgentStateIdle
		case SubAgentMailboxKindCompleted:
			state = SubAgentStateCompleted
		case SubAgentMailboxKindBlocked, SubAgentMailboxKindDecisionRequired, SubAgentMailboxKindRiskAlert, SubAgentMailboxKindDirectionChange:
			state = SubAgentStateWaitingOwner
		}
		out[msg.AgentID] = restoredMailboxAgentState{
			State:       state,
			LastSummary: msg.Summary,
		}
	}
	return out
}

func maxSubAgentMailboxSeq(sessionPath string, msgs []SubAgentMailboxMessage) uint64 {
	maxSeq := uint64(0)
	for _, msg := range msgs {
		if seq := parseSubAgentMailboxMessageSeq(msg.MessageID); seq > maxSeq {
			maxSeq = seq
		}
	}
	acks, err := loadSubAgentMailboxAcks(sessionPath)
	if err == nil {
		for id := range acks {
			if seq := parseSubAgentMailboxMessageSeq(id); seq > maxSeq {
				maxSeq = seq
			}
		}
	}
	return maxSeq
}

// seedMailboxSeqFromTranscript returns the highest mailbox message sequence
// named by durable messages in a transcript and advances the process-wide
// agent instance sequence past the agent ids those message ids encode. A fork
// does not copy the source's mailbox log, so without this a resumed fork would
// restart both sequences at 1 and could reuse a message id its copied prefix
// already holds; appendMailboxMessageToContext would then drop the new message
// as a duplicate.
func seedMailboxSeqFromTranscript(msgs []message.Message) uint64 {
	var maxSeq uint64
	for _, msg := range msgs {
		if msg.Mailbox == nil {
			continue
		}
		id := strings.TrimSpace(msg.Mailbox.MessageID)
		if id == "" {
			continue
		}
		if seq := parseSubAgentMailboxMessageSeq(id); seq > maxSeq {
			maxSeq = seq
		}
		idx := strings.LastIndex(id, "-")
		if idx <= 0 {
			continue
		}
		agentID := strings.TrimSuffix(id[:idx], "-reply")
		AdvancePastID(agentID)
	}
	return maxSeq
}

func parseSubAgentMailboxMessageSeq(id string) uint64 {
	id = strings.TrimSpace(id)
	if id == "" {
		return 0
	}
	idx := strings.LastIndex(id, "-")
	if idx < 0 || idx == len(id)-1 {
		return 0
	}
	suffix := id[idx+1:]
	n, err := strconv.ParseUint(suffix, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (a *MainAgent) restoreLoadedSubAgents(states []loadedSubAgentState) int {
	if len(states) == 0 {
		return 0
	}
	restored := 0
	for _, state := range states {
		restoreState := state.State
		if restoreState == "" {
			restoreState = SubAgentStateIdle
		}
		restoreSummary := state.LastSummary
		if strings.TrimSpace(restoreSummary) == "" {
			restoreSummary = fmt.Sprintf("Restored agent %s", state.InstanceID)
		}
		a.subs.mu.Lock()
		rec := cloneDurableTaskRecord(a.subs.taskRecords[state.TaskID])
		if rec == nil {
			rec = taskRecordFromLoadedState(state)
		}
		if rec != nil {
			if agentDefName := strings.TrimSpace(state.AgentDefName); agentDefName != "" {
				rec.AgentDefName = agentDefName
			}
			if rec.State != "" {
				restoreState = SubAgentState(rec.State)
			}
			if restoreState == SubAgentStateRunning {
				restoreState = SubAgentStateIdle
			}
			rec.State = string(restoreState)
			rec.ResumePolicy = durableTaskResumePolicy(restoreState)
			if rec.LastSummary != "" {
				restoreSummary = rec.LastSummary
			}
			rec.RuntimeParked = true
			rec.skillSnapshot = state.skillSnapshot
			rec.LastSummary = restoreSummary
			rec.Persistence = state.Persistence
			if state.PendingCompleteIntent && !isTerminalSubAgentState(restoreState) {
				pending := state.PendingComplete
				if pending == nil && strings.TrimSpace(state.PendingCompleteSummary) != "" {
					pending = &AgentResult{Summary: state.PendingCompleteSummary, Envelope: unmarshalCompletionEnvelope(state.PendingCompleteEnvelope)}
				}
				if pending != nil {
					rec.PendingCompletion = normalizeCompletionEnvelope(&CompletionEnvelope{Summary: pending.Summary})
					if pending.Envelope != nil {
						rec.PendingCompletion = normalizeCompletionEnvelope(pending.Envelope)
					}
				}
			}
			a.subs.taskRecords[state.TaskID] = rec
			// Report the record's final state (a settled terminal record stays
			// terminal) instead of the snapshot-derived restoreState.
			restoreState = SubAgentState(strings.TrimSpace(rec.State))
		}
		a.subs.mu.Unlock()
		restoreStatus := string(restoreState)
		switch restoreState {
		case SubAgentStateCompleted:
			restoreStatus = "done"
		case SubAgentStateFailed:
			restoreStatus = "error"
		}
		a.emitToTUI(AgentStatusEvent{
			AgentID: state.InstanceID,
			Status:  restoreStatus,
			Message: restoreSummary,
		})
		AdvancePastID(state.InstanceID)
		restored++
		log.Infof("SubAgent restored as parked task instance=%v task_id=%v agent_def=%v messages=%v", state.InstanceID, state.TaskID, state.AgentDefName, len(state.Messages))
	}
	a.persistTaskRegistry()
	return restored
}

func (a *MainAgent) restoreSessionState(sessionPath string) (sessionRestoreResult, error) {
	return a.restoreSessionStateForStartup(sessionPath, nil)
}

func (a *MainAgent) restoreSessionStateForStartup(sessionPath string, expected *recovery.TakeoverCheckpointIdentity) (sessionRestoreResult, error) {
	restoreStarted := time.Now()
	loaded, err := a.loadSessionState(sessionPath)
	if err != nil {
		return sessionRestoreResult{}, err
	}
	if expected != nil {
		if a.sessionLock == nil || !loaded.Pause.MatchesTakeover(*expected) {
			return sessionRestoreResult{}, pauseError("restore_failed", "complete checkpoint does not match incoming takeover")
		}
		loaded.Takeover = expected
	}
	activateStarted := time.Now()
	result := a.activateLoadedSession(loaded)
	log.Debugf("session restore activate timing session=%v messages=%v subagents=%v activate_ms=%v total_ms=%v", filepath.Base(sessionPath), len(loaded.Messages), len(loaded.SubAgentStates), time.Since(activateStarted).Milliseconds(), time.Since(restoreStarted).Milliseconds())
	return result, nil
}

func rebuildInvokedSkillsFromMessages(msgs []message.Message, visible []*skill.Meta) []*skill.Meta {
	visibleByName := make(map[string]*skill.Meta, len(visible))
	for _, meta := range visible {
		if meta == nil || strings.TrimSpace(meta.Name) == "" {
			continue
		}
		copyMeta := *meta
		copyMeta.Discovered = true
		visibleByName[copyMeta.Name] = &copyMeta
	}
	names := invokedSkillNamesFromMessages(msgs)
	if len(names) == 0 {
		return nil
	}
	out := make([]*skill.Meta, 0, len(names))
	for _, name := range names {
		if meta, ok := visibleByName[name]; ok {
			copyMeta := *meta
			copyMeta.Invoked = true
			out = append(out, &copyMeta)
			continue
		}
		out = append(out, &skill.Meta{Name: name, Invoked: true})
	}
	return out
}

func invokedSkillNamesFromMessages(msgs []message.Message) []string {
	if len(msgs) == 0 {
		return nil
	}
	assistantSkillCalls := make(map[string]string)
	for _, msg := range msgs {
		if msg.Role != "assistant" {
			continue
		}
		for _, tc := range msg.ToolCalls {
			if tools.NormalizeName(tc.Name) != tools.NameSkill || strings.TrimSpace(tc.ID) == "" {
				continue
			}
			name := strings.TrimSpace(extractToolArgument(tc.Name, tc.Args))
			if name == "" {
				continue
			}
			assistantSkillCalls[tc.ID] = name
		}
	}
	if len(assistantSkillCalls) == 0 {
		return nil
	}
	invoked := make(map[string]struct{})
	for _, msg := range msgs {
		if msg.Role != "tool" || strings.TrimSpace(msg.ToolCallID) == "" {
			continue
		}
		name, ok := assistantSkillCalls[msg.ToolCallID]
		if !ok || !restoreSkillResultSucceeded(msg) {
			continue
		}
		invoked[name] = struct{}{}
	}
	if len(invoked) == 0 {
		return nil
	}
	out := make([]string, 0, len(invoked))
	for name := range invoked {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func restoreSkillResultSucceeded(msg message.Message) bool {
	status := strings.TrimSpace(msg.ToolStatus)
	if status == "" {
		// Older transcripts did not persist terminal status; retain their
		// successful result semantics while still rejecting explicit error text.
		return !message.IsToolResultErrorMessage(msg)
	}
	return message.IsToolResultSuccessStatus(status)
}

func filterRestoredTodosByLatestCompactionSummary(messages []message.Message, todos []tools.TodoItem) []tools.TodoItem {
	if len(todos) == 0 {
		return nil
	}
	for _, msg := range slices.Backward(messages) {

		if messageHasTodoWrite(msg) {
			break
		}
		if msg.Role != "user" || !msg.IsCompactionSummary || !strings.Contains(msg.Content, "## Todo State") {
			continue
		}
		if stale := compactionSummaryStaleTodoIDs(msg.Content); len(stale) > 0 {
			drop := make(map[string]struct{}, len(stale))
			for _, id := range stale {
				drop[id] = struct{}{}
			}
			kept := make([]tools.TodoItem, 0, len(todos))
			for _, todo := range todos {
				if _, stale := drop[todo.ID]; !stale {
					kept = append(kept, todo)
				}
			}
			if len(kept) == 0 {
				return nil
			}
			return kept
		}
		break
	}
	return append([]tools.TodoItem(nil), todos...)
}

func messageHasTodoWrite(msg message.Message) bool {
	for _, tc := range msg.ToolCalls {
		if tools.NormalizeName(tc.Name) == tools.NameTodoWrite {
			return true
		}
	}
	return false
}

// compactionSummaryStaleTodoIDs reads the stable todo IDs the summary placed
// in the stale subgroup. ID matching is what makes this safe across summary
// languages: status markers can be translated, but IDs are copied verbatim, and
// an unparseable stale bucket keeps every todo rather than guessing.
func compactionSummaryStaleTodoIDs(summary string) []string {
	stale := compactionSummarySection(summary, checkpointfmt.TodoSubgroupStaleLine, "## SubAgent State")
	return checkpointfmt.TodoSubgroupIDs(stale)
}

func compactionSummarySection(summary, startMarker, endMarker string) string {
	_, after, ok := strings.Cut(summary, startMarker)
	if !ok {
		return ""
	}
	section := after
	if end := strings.Index(section, endMarker); end >= 0 {
		section = section[:end]
	}
	return section
}

// rebuildTodosFromMessages scans messages in reverse to find the last TodoWrite
// tool call and reconstructs todo items from its arguments. Returns nil if no
// TodoWrite call is found.
func rebuildTodosFromMessages(msgs []message.Message) []tools.TodoItem {
	for _, msg := range slices.Backward(msgs) {
		for _, tc := range msg.ToolCalls {
			if tools.NormalizeName(tc.Name) != tools.NameTodoWrite {
				continue
			}
			var args struct {
				Todos []struct {
					ID         string `json:"id"`
					Content    string `json:"content"`
					Status     string `json:"status"`
					ActiveForm string `json:"active_form,omitempty"`
				} `json:"todos"`
			}
			if json.Unmarshal(tc.Args, &args) != nil || len(args.Todos) == 0 {
				continue
			}
			items := make([]tools.TodoItem, len(args.Todos))
			for j, t := range args.Todos {
				items[j] = tools.TodoItem{
					ID:         t.ID,
					Content:    t.Content,
					Status:     t.Status,
					ActiveForm: t.ActiveForm,
				}
			}
			return items
		}
	}
	return nil
}

// RestoreSessionAtStartup preloads the current session directory before the
// event loop starts, so the first on_session_start hook and all new writes
// target the resumed session directly.
func (a *MainAgent) RestoreSessionAtStartup() error {
	return a.restoreSessionAtStartup(nil)
}

func (a *MainAgent) RestoreTakeoverAtStartup(expected recovery.TakeoverCheckpointIdentity) error {
	return a.restoreSessionAtStartup(&expected)
}

func (a *MainAgent) restoreSessionAtStartup(expected *recovery.TakeoverCheckpointIdentity) error {
	var result sessionRestoreResult
	var err error
	if expected == nil {
		result, err = a.restoreSessionState(a.sessionDir)
	} else {
		result, err = a.restoreSessionStateForStartup(a.sessionDir, expected)
	}
	if err != nil {
		return err
	}
	a.stateMu.Lock()
	a.startupResumePending = true
	a.startupResumeSessionID = filepath.Base(result.SessionPath)
	a.startupResumeLoadedAt = time.Now()
	a.stateMu.Unlock()
	log.Infof("session restored at startup session=%v message_count=%v todo_count=%v", result.SessionPath, result.MessageCount, result.TodoCount)
	a.llmClient.SetSessionIdentity(a.mainSessionIdentity(result.SessionPath))
	a.emitToTUI(ToastEvent{Message: result.infoMessage(), Level: "info"})
	return nil
}

// handleResumeCommand handles the /resume <sessionID> slash command. With an
// explicit ID the session must exist and be owned by this process; without one
// the most recently active openable session is chosen, and candidates another
// process owns are skipped.
func (a *MainAgent) handleResumeCommand(sessionID string) {
	if a.deferDeliverySessionSwitch(func() { a.handleResumeCommand(sessionID) }, a.notifyExternalSwitchSuperseded) {
		return
	}
	defer a.finishSessionSwitch()
	if !a.stopCompactionForSessionSwitch() {
		return
	}
	targetID := strings.TrimSpace(sessionID)

	var (
		sessionPath string
		newLock     *recovery.SessionLock
		err         error
	)
	if targetID != "" {
		sessionPath, err = a.resolveResumeSessionPath(targetID)
		if err == nil {
			newLock, err = recovery.AcquireExistingSessionLock(sessionPath)
		}
		if err == nil {
			// Settle a prepared staged compaction transaction before the
			// post-lock transcript check: its publication may have removed
			// main.jsonl without restoring it yet.
			if recoverErr := recoverStagedCompactionTransactions(sessionPath); recoverErr != nil {
				_ = newLock.Release()
				newLock = nil
				err = fmt.Errorf("recover staged compaction transaction in session %s: %w", targetID, recoverErr)
			}
		}
		if err == nil && !a.sessionDirHoldsTranscript(sessionPath) {
			_ = newLock.Release()
			err = fmt.Errorf("session %s not found or has no messages", targetID)
		}
		if err != nil {
			a.emitToTUI(ErrorEvent{Err: err})
			a.setIdleAndDrainPending()
			return
		}
	} else {
		sessionPath, newLock, err = a.acquireLatestResumeCandidate()
		if err != nil {
			a.emitToTUI(ErrorEvent{Err: err})
			a.setIdleAndDrainPending()
			return
		}
	}
	a.emitToTUI(SessionSwitchStartedEvent{Kind: "resume", SessionID: filepath.Base(sessionPath)})
	loaded, err := a.loadSessionState(sessionPath)
	if err != nil {
		_ = newLock.Release()
		a.emitToTUI(ErrorEvent{Err: err})
		a.setIdleAndDrainPending()
		return
	}

	oldRecovery, _, err := a.prepareSessionSwitch()
	if err != nil {
		_ = newLock.Release()
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("session switch: %w", err)})
		a.setIdleAndDrainPending()
		return
	}
	oldLock := a.sessionLock
	oldSessionDir := a.SessionDir()
	if err := a.freezeCurrentSession(oldRecovery); err != nil {
		tools.ResumeJobSession(oldSessionDir)
		_ = newLock.Release()
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}
	if oldLock != nil {
		if releaseErr := oldLock.Release(); releaseErr != nil {
			log.Warnf("resume: failed to release old session lock error=%v", releaseErr)
		}
	}
	a.sessionLock = newLock
	result := a.activateLoadedSession(loaded)
	// Adopt the checkout the resumed session was working in before the next
	// request is built; otherwise the resumed transcript's relative paths would
	// be interpreted against the checkout the previous session left.
	if notice := a.adoptResumedSessionCheckout(a.parentCtx, loaded.RecordedWorkDir); notice != "" {
		a.emitToTUI(ToastEvent{Message: notice, Level: "warning"})
	}
	// Freeze is complete: queue extraction for the frozen (replaced) session.
	a.scheduleMemoryExtraction(oldSessionDir)

	log.Infof("session resumed via /resume source_session=%v message_count=%v todo_count=%v", result.SessionPath, result.MessageCount, result.TodoCount)

	a.llmClient.SetSessionIdentity(a.mainSessionIdentity(a.SessionDir()))
	a.emitToTUI(SessionRestoredEvent{Epoch: a.sessionEpoch})
	a.publishRestoredQuestions()
	a.emitToTUI(ToastEvent{Message: result.infoMessage(), Level: "info"})
	a.setIdleForComposerEdit()
}

// SessionSummary holds display info for one session (current or list entry).
// MessageCount may be UnknownSessionMessageCount when the resume picker has not
// loaded full session details yet.
type SessionSummary struct {
	ID                                  string
	Title                               string
	MessageCount                        int
	LastModTime                         time.Time
	FirstUserMessage                    string
	FirstUserMessageIsCompactionSummary bool
	OriginalFirstUserMessage            string // preserved across compaction
	ForkedFrom                          string
	Locked                              bool
	// WorktreeName is the chord-managed worktree the session last worked in,
	// or empty when it ran in the main checkout. Every checkout of a repository
	// shares one session history, so the picker needs this to tell a session
	// created in a worktree from one in the main checkout.
	WorktreeName string
}

// UnknownSessionMessageCount marks SessionSummary.MessageCount as not yet computed.
const UnknownSessionMessageCount = recovery.UnknownMessageCount

func (a *MainAgent) GetSessionSummary() *SessionSummary {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return cloneSessionSummary(a.sessionSummary)
}

func (a *MainAgent) ListSessionSummaries() ([]SessionSummary, error) {
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		return nil, err
	}
	list, err := recovery.ListSessions(sessionsDir, a.sessionDir)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]SessionSummary, len(list))
	for _, s := range list {
		byID[s.ID] = SessionSummary{
			ID:                                  s.ID,
			Title:                               s.Title,
			MessageCount:                        s.MessageCount,
			LastModTime:                         s.LastModTime,
			FirstUserMessage:                    s.FirstUserMessage,
			FirstUserMessageIsCompactionSummary: s.FirstUserMessageIsCompactionSummary,
			OriginalFirstUserMessage:            s.OriginalFirstUserMessage,
			ForkedFrom:                          s.ForkedFrom,
			Locked:                              s.Locked,
			WorktreeName:                        s.WorktreeName,
		}
	}
	candidates, candidateErr := RecentResumeSessionCandidates(sessionsDir, a.sessionDir)
	if candidateErr != nil {
		return nil, candidateErr
	}
	out := make([]SessionSummary, 0, len(candidates))
	for _, sessionPath := range candidates {
		sessionID := filepath.Base(sessionPath)
		if summary, ok := byID[sessionID]; ok {
			if !summary.Locked {
				out = append(out, summary)
			}
			delete(byID, sessionID)
			continue
		}

		pending, markerErr := StagedCompactionRecoveryPending(sessionPath)
		if markerErr != nil {
			return nil, fmt.Errorf("inspect staged compaction transaction in session %s: %w", sessionID, markerErr)
		}
		if !pending {
			continue
		}
		locked, lockErr := recovery.SessionLockActive(sessionPath)
		if lockErr != nil {
			return nil, fmt.Errorf("check session lock for %s: %w", sessionID, lockErr)
		}
		if locked {
			continue
		}
		lastModTime, _ := resumeCandidateActivity(sessionPath)
		summary := SessionSummary{
			ID:           sessionID,
			MessageCount: UnknownSessionMessageCount,
			LastModTime:  lastModTime,
		}
		if metadata, metadataErr := analytics.LoadCachedSessionUsageMetadata(sessionPath); metadataErr == nil {
			summary.FirstUserMessage = metadata.FirstUserMessage
			summary.FirstUserMessageIsCompactionSummary = metadata.FirstUserMessageIsCompactionSummary
			summary.OriginalFirstUserMessage = metadata.OriginalFirstUserMessage
		}
		meta, metaErr := recovery.LoadSessionMeta(sessionPath)
		if metaErr != nil {
			return nil, fmt.Errorf("load session meta for %s: %w", sessionID, metaErr)
		}
		if meta != nil {
			summary.Title = meta.Title
			summary.ForkedFrom = meta.ForkedFrom
			summary.WorktreeName = meta.WorktreeName
		}
		out = append(out, summary)
	}
	for _, session := range list {
		if summary, ok := byID[session.ID]; ok {
			if !summary.Locked {
				out = append(out, summary)
			}
		}
	}
	return out, nil
}

func (a *MainAgent) FillSessionSummaryDetails(list []SessionSummary) []SessionSummary {
	sessionsDir, err := a.projectSessionsDir()
	if err != nil || len(list) == 0 {
		return append([]SessionSummary(nil), list...)
	}
	out := append([]SessionSummary(nil), list...)
	for i := range out {
		if strings.TrimSpace(out[i].ID) == "" {
			continue
		}
		sessionPath := filepath.Join(sessionsDir, out[i].ID)
		if out[i].MessageCount < 0 {
			count, err := recovery.CountSessionMessages(sessionPath)
			if err == nil {
				out[i].MessageCount = count
			}
		}
		if out[i].FirstUserMessage == "" {
			// Only the preview is filled in from the transcript. It must not
			// stand in for the original request: on a compacted history the
			// scan skips the checkpoint and names the first prompt *after* it,
			// and an original request is sticky — session lists prefer it and
			// every later checkpoint copies it forward as its "Original
			// request:" anchor. Leaving it empty is what lets the agent layer
			// recover the real one from the checkpoint's anchors.
			mainPath := filepath.Join(sessionPath, identity.MainSessionLogFilename)
			if firstUser, err := recovery.FirstUserMessageFromFile(mainPath); err == nil {
				out[i].FirstUserMessage = firstUser
			}
		}
	}
	return out
}

func (a *MainAgent) DeleteSession(sessionID string) ([]string, error) {
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(sessionID)
	// The external CLI keeps its transcript under the user's home, outside the
	// session directory this delete removes. Read the pinned ids first and
	// return them so the caller can tell the user what is left behind; Chord
	// never deletes an external session itself.
	externalSessionIDs := a.externalSessionIDsForSession(filepath.Join(sessionsDir, id))
	if err := recovery.DeleteSessionByID(sessionsDir, a.sessionDir, sessionID); err != nil {
		return nil, fmt.Errorf("delete session %s: %w", id, err)
	}
	return externalSessionIDs, nil
}

// externalSessionIDsForSession lists, deduplicated and sorted, the external
// coding-agent session ids a stored session pinned, read straight from that
// session's durable task records. A missing or unreadable registry yields
// nothing: the hint is best-effort and must never block the delete.
func (a *MainAgent) externalSessionIDsForSession(sessionDir string) []string {
	records, err := loadDurableTaskRecords(sessionDir)
	if err != nil {
		log.Debugf("external session hint skipped session_dir=%v error=%v", sessionDir, err)
		return nil
	}
	seen := make(map[string]struct{}, len(records))
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		if rec == nil || rec.ExternalSession == nil {
			continue
		}
		id := strings.TrimSpace(rec.ExternalSession.SessionID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (a *MainAgent) ExportSession(format, path string) {
	cmd := "/export"
	if format == "json" {
		cmd += " --json"
	}
	if path != "" {
		cmd += " " + path
	}
	a.sendEvent(Event{Type: EventUserMessage, Payload: cmd})
}

func (a *MainAgent) ResumeSession() {
	a.sendEvent(Event{Type: EventUserMessage, Payload: "/resume"})
}

func (a *MainAgent) ResumeSessionID(sessionID string) {
	a.requestSessionControl(sessionControlResumeID, strings.TrimSpace(sessionID))
}

func (a *MainAgent) NewSession() {
	a.requestSessionControl(sessionControlNew, "")
}

func (a *MainAgent) StartupResumeStatus() (pending bool, sessionID string) {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.startupResumePending, strings.TrimSpace(a.startupResumeSessionID)
}

// SessionDir returns the active session directory path. Goroutine-safe.
func (a *MainAgent) SessionDir() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.sessionDir
}

// SessionRoot returns the directory that holds this session's directory. It
// is the boundary a reader of the session's own files must stay inside.
// Returns an empty string when the paths cannot be resolved.
func (a *MainAgent) SessionRoot() string {
	dir, err := a.projectSessionsDir()
	if err != nil {
		return ""
	}
	return dir
}

// SessionID returns the unique session identifier for this agent instance.
// Used to scope session-specific event subscriptions. Goroutine-safe.
func (a *MainAgent) SessionID() string {
	return a.instanceID
}
