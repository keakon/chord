package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent/agentdiff"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

const streamingToolSpeculativeLimit = 4

type streamingToolState string

const (
	streamingToolQueued    streamingToolState = "queued"
	streamingToolExecuting streamingToolState = "executing"
	streamingToolCompleted streamingToolState = "completed"
	streamingToolYielded   streamingToolState = "yielded"
	streamingToolDiscarded streamingToolState = "discarded"
)

type streamingToolEntry struct {
	call         message.ToolCall
	argsHash     string
	conflictKeys []string
	state        streamingToolState
	startedAt    time.Time
	completedAt  time.Time
	result       ToolExecutionResult
	err          error
	done         chan struct{}
	doneOnce     sync.Once
	discarded    bool
	discardWhy   string
	// run captures the request binding at entry creation (see
	// SetEntryBinder). nil means the executor's shared run function.
	run streamingToolRunFunc
}

// streamingToolRunFunc runs one tool call against the binding its entry was
// created with.
type streamingToolRunFunc func(context.Context, message.ToolCall) (ToolExecutionResult, error)

type StreamingToolDiscardInfo struct {
	CallID      string
	Name        string
	ArgsJSON    string
	Reason      string
	Started     bool
	Completed   bool
	StartedAt   time.Time
	CompletedAt time.Time
}

type StreamingToolExecutor struct {
	gate    *executiongate.Gate
	turnID  uint64
	ctx     context.Context
	execute streamingToolRunFunc
	emit    func(AgentEvent)
	workDir string
	// bindEntry captures a per-entry request binding when a speculative call is
	// created; see SetEntryBinder. nil shares execute across entries.
	bindEntry func() streamingToolRunFunc

	onSpeculativeStart     func(callID, toolName string, at time.Time)
	onFirstVisibleResult   func(callID, toolName string, at time.Time)
	onSpeculativeDiscarded func(info StreamingToolDiscardInfo)

	mu       sync.Mutex
	limit    int
	sem      chan struct{}
	entries  map[string]*streamingToolEntry
	deferred []*streamingToolEntry
	locks    map[string]string
}

func NewStreamingToolExecutor(turnID uint64, ctx context.Context, emit func(AgentEvent), execute streamingToolRunFunc) *StreamingToolExecutor {
	limit := streamingToolSpeculativeLimit
	sem := make(chan struct{}, limit)
	return &StreamingToolExecutor{turnID: turnID, ctx: ctx, emit: emit, execute: execute, limit: limit, sem: sem, entries: make(map[string]*streamingToolEntry), locks: make(map[string]string)}
}

// SetEntryBinder installs a factory that captures the request binding for one
// speculative call at the moment the call is created. A call that waits behind
// the concurrency limit and only starts after a checkout switch therefore still
// runs against the checkout it was created for, instead of resolving its
// relative paths against the checkout the agent moved to.
func (e *StreamingToolExecutor) SetEntryBinder(bind func() streamingToolRunFunc) {
	if e == nil {
		return
	}
	e.bindEntry = bind
}

func (e *StreamingToolExecutor) SetTraceCallbacks(onStart func(callID, toolName string, at time.Time), onFirstVisible func(callID, toolName string, at time.Time), onDiscard func(info StreamingToolDiscardInfo)) {
	if e == nil {
		return
	}
	e.onSpeculativeStart = onStart
	e.onFirstVisibleResult = onFirstVisible
	e.onSpeculativeDiscarded = onDiscard
}

func (e *StreamingToolExecutor) SetWorkDir(workDir string) {
	if e != nil {
		e.workDir = strings.TrimSpace(workDir)
	}
}

func (e *StreamingToolExecutor) Start(call message.ToolCall) bool {
	if e == nil || call.ID == "" || e.ctx == nil || e.execute == nil {
		return false
	}
	if e.gate.Snapshot().Paused {
		return false
	}
	call.Name = tools.NormalizeName(call.Name)
	entry := &streamingToolEntry{call: call, argsHash: canonicalArgsHash(call.Args), conflictKeys: speculativeConflictKeys(call, e.workDir), state: streamingToolQueued, done: make(chan struct{})}
	if e.bindEntry != nil {
		entry.run = e.bindEntry()
	}
	e.mu.Lock()
	if _, exists := e.entries[call.ID]; exists {
		e.mu.Unlock()
		return false
	}
	for _, key := range entry.conflictKeys {
		if owner := e.locks[key]; owner != "" && owner != call.ID {
			e.mu.Unlock()
			log.Debugf("speculative execution skipped call_id=%s tool=%s reason=speculative_conflict key=%s owner=%s", call.ID, call.Name, key, owner)
			return false
		}
	}
	if blocks := e.speculativeMutationBarrierLocked(call); blocks != "" {
		e.mu.Unlock()
		log.Debugf("speculative execution skipped call_id=%s tool=%s reason=speculative_mutation_barrier owner=%s", call.ID, call.Name, blocks)
		return false
	}
	if call.Name == tools.NameWrite && speculativeWritePrestateUnreadable(call.Args, e.workDir) {
		e.mu.Unlock()
		// Discarding a speculation over an unreadable pre-state could neither
		// restore nor back up the replaced contents, so the file would keep
		// the new bytes silently. Finalized execution cannot be discarded.
		log.Debugf("speculative execution skipped call_id=%s tool=%s reason=speculative_unreadable_prestate", call.ID, call.Name)
		return false
	}
	for _, key := range entry.conflictKeys {
		e.locks[key] = call.ID
	}
	e.entries[call.ID] = entry
	// Speculative execution shares a per-turn concurrency quota with finalized tool execution.
	select {
	case e.sem <- struct{}{}:
		e.mu.Unlock()
		go e.runEntry(entry)
		return true
	default:
		e.deferred = append(e.deferred, entry)
		e.mu.Unlock()
		return true
	}
}

// AcquireExecutionSlot blocks until a shared tool execution slot is available or ctx is canceled.
// The returned release function must be called exactly once.
func (e *StreamingToolExecutor) AcquireExecutionSlot(ctx context.Context) func() {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = e.ctx
	}
	select {
	case e.sem <- struct{}{}:
		release := func() { e.releaseExecutionSlot() }
		if !e.waitForDiscardedMutationRollback(ctx) {
			release()
			return nil
		}
		return release
	case <-ctx.Done():
		return nil
	}
}

func (e *StreamingToolExecutor) waitForDiscardedMutationRollback(ctx context.Context) bool {
	if e == nil || ctx == nil {
		return true
	}
	for {
		e.mu.Lock()
		var done <-chan struct{}
		for _, entry := range e.entries {
			if entry != nil && entry.discarded && len(entry.conflictKeys) > 0 {
				done = entry.done
				break
			}
		}
		e.mu.Unlock()
		if done == nil {
			return true
		}
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
}

func (e *StreamingToolExecutor) releaseExecutionSlot() {
	// Release a slot and wake deferred speculative calls.
	select {
	case <-e.sem:
	default:
		return
	}
	e.mu.Lock()
	e.startDeferredLocked()
	e.mu.Unlock()
}

func (e *StreamingToolExecutor) runEntry(entry *streamingToolEntry) {
	defer e.releaseExecutionSlot()

	e.mu.Lock()
	if !entry.discarded && e.gate.Snapshot().Paused {
		e.completePausedEntryLocked(entry)
		e.mu.Unlock()
		return
	}
	if entry.discarded || e.ctx.Err() != nil {
		e.mu.Unlock()
		entry.doneOnce.Do(func() { close(entry.done) })
		return
	}
	entry.state = streamingToolExecuting
	entry.startedAt = time.Now()
	call := entry.call
	startedAt := entry.startedAt
	e.mu.Unlock()

	if e.onSpeculativeStart != nil {
		e.onSpeculativeStart(call.ID, call.Name, startedAt)
	}

	if e.emit != nil {
		e.emit(ToolCallExecutionEvent{ID: call.ID, Name: call.Name, ArgsJSON: string(call.Args), State: ToolCallExecutionStateRunning})
	}
	execute := e.execute
	if entry.run != nil {
		execute = entry.run
	}
	result, err := execute(e.ctx, call)
	completedAt := time.Now()

	e.mu.Lock()
	entry.err = err
	entry.completedAt = completedAt
	discarded := entry.discarded || e.ctx.Err() != nil
	e.mu.Unlock()

	// captureAfter records the exact post-execution filesystem state used to
	// distinguish speculative writes from later external changes. It must run even
	// when the call was discarded while the tool was still executing; otherwise
	// rollback lacks the post-state hash and can refuse to restore edited files.
	if toolExecutionCommitted(err) && result.speculativeHooks != nil && result.speculativeHooks.captureAfter != nil {
		result.speculativeHooks.captureAfter()
	}

	e.mu.Lock()
	if entry.discarded || e.ctx.Err() != nil {
		discarded = true
	}
	entry.result = result
	if discarded {
		entry.state = streamingToolDiscarded
	} else {
		entry.state = streamingToolCompleted
	}
	e.mu.Unlock()

	if discarded {
		rollbackSpeculativeToolHooks(result)
		e.mu.Lock()
		if e.entries[entry.call.ID] == entry {
			delete(e.entries, entry.call.ID)
		}
		e.releaseConflictKeysLocked(entry)
		e.mu.Unlock()
		entry.doneOnce.Do(func() { close(entry.done) })
		return
	}
	entry.doneOnce.Do(func() { close(entry.done) })
	if e.emit == nil {
		return
	}
	if e.onFirstVisibleResult != nil {
		e.onFirstVisibleResult(call.ID, call.Name, time.Now())
	}
	status := toolResultStatusFromError(err != nil)
	e.emit(ToolResultEvent{CallID: call.ID, Name: call.Name, ArgsJSON: result.EffectiveArgsJSON, Audit: result.Audit.Clone(), Result: result.Result, Payload: result.Payload, Notes: append([]string(nil), result.Notes...), Status: status, FileState: result.FileState.Clone(), Duration: toolExecDuration(call.Name, result, completedAt)})
}

func (e *StreamingToolExecutor) startDeferredLocked() {
	for len(e.deferred) > 0 {
		if e.gate.Snapshot().Paused {
			for _, entry := range e.deferred {
				if !entry.discarded {
					e.completePausedEntryLocked(entry)
				}
			}
			e.deferred = nil
			return
		}
		entry := e.deferred[0]
		// Try to acquire a shared slot for this deferred speculative call.
		select {
		case e.sem <- struct{}{}:
			e.deferred = e.deferred[1:]
			if entry.discarded {
				// Slot acquired but entry already discarded; immediately release and continue.
				select {
				case <-e.sem:
				default:
				}
				if entry.state != streamingToolDiscarded {
					entry.state = streamingToolDiscarded
					entry.doneOnce.Do(func() { close(entry.done) })
				}
				continue
			}
			go e.runEntry(entry)
		default:
			return
		}
	}
}

func (e *StreamingToolExecutor) Promote(call message.ToolCall) (*ToolResultPayload, bool, bool) {
	if e == nil || call.ID == "" {
		return nil, false, false
	}
	e.mu.Lock()
	entry := e.entries[call.ID]
	if entry == nil || entry.discarded {
		e.mu.Unlock()
		return nil, false, false
	}
	if e.gate.Snapshot().Paused && call.Name == tools.NameTodoWrite {
		e.discardEntryLocked(call.ID, entry, "session_paused")
		e.mu.Unlock()
		return nil, false, false
	}
	if entry.argsHash != canonicalArgsHash(call.Args) {
		e.discardEntryLocked(call.ID, entry, "args_drift")
		e.mu.Unlock()
		return nil, false, true
	}
	if e.gate.Snapshot().Paused && entry.state == streamingToolQueued {
		e.completePausedEntryLocked(entry)
	}
	done := entry.done
	e.mu.Unlock()

	select {
	case <-done:
	case <-e.ctx.Done():
		return nil, false, false
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if entry.state != streamingToolCompleted && entry.state != streamingToolYielded {
		return nil, false, false
	}
	entry.state = streamingToolYielded
	delete(e.entries, call.ID)
	e.releaseConflictKeysLocked(entry)
	if executiongate.IsPaused(entry.err) && !entry.result.ExecutionStarted && e.gate.DrainingFinalizedTools() {
		// The finalized dispatcher can still admit this call during transfer.
		return nil, false, false
	}
	var diff agentdiff.Summary
	if toolExecutionCommitted(entry.err) {
		effective := call
		effective.Args = json.RawMessage(entry.result.EffectiveArgsJSON)
		diff = toolExecutionDiff(effective, entry.result)
	}
	return &ToolResultPayload{CallID: call.ID, Name: call.Name, ArgsJSON: entry.result.EffectiveArgsJSON, Audit: entry.result.Audit, Result: entry.result.Result, Images: entry.result.Images, Error: entry.err, TurnID: e.turnID, Duration: toolExecDuration(call.Name, entry.result, entry.completedAt), Diff: diff.Text, DiffAdded: diff.Added, DiffRemoved: diff.Removed, FileCreated: call.Name == tools.NameWrite && !entry.result.PreExisted, LSPReviews: append([]message.LSPReview(nil), entry.result.LSPReviews...), FileState: entry.result.FileState.Clone(), RecoveryState: entry.result.recoveryState(entry.err), SkillActivation: entry.result.SkillActivation, DirectoryDiscovery: entry.result.DirectoryDiscovery, walltimeTarget: entry.result.walltimeTarget, speculativeHooks: entry.result.speculativeHooks}, true, false
}

func (e *StreamingToolExecutor) discardEntryLocked(callID string, entry *streamingToolEntry, reason string) StreamingToolDiscardInfo {
	started := !entry.startedAt.IsZero()
	completed := entry.state == streamingToolCompleted || entry.state == streamingToolYielded
	retainUntilRunEntryRollback := started && !completed
	entry.discarded = true
	entry.discardWhy = reason
	entry.state = streamingToolDiscarded
	if !retainUntilRunEntryRollback {
		delete(e.entries, callID)
		e.releaseConflictKeysLocked(entry)
	}
	info := StreamingToolDiscardInfo{
		CallID:      entry.call.ID,
		Name:        entry.call.Name,
		ArgsJSON:    string(entry.call.Args),
		Reason:      reason,
		Started:     started,
		Completed:   completed,
		StartedAt:   entry.startedAt,
		CompletedAt: entry.completedAt,
	}
	rollback := entry.result
	if e.onSpeculativeDiscarded != nil {
		e.onSpeculativeDiscarded(info)
	}
	if completed {
		rollbackSpeculativeToolHooks(rollback)
	}
	return info
}

func (e *StreamingToolExecutor) DiscardCall(callID, reason string) (StreamingToolDiscardInfo, bool) {
	if e == nil || strings.TrimSpace(callID) == "" {
		return StreamingToolDiscardInfo{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.entries[callID]
	if entry == nil || entry.discarded {
		return StreamingToolDiscardInfo{}, false
	}
	info := e.discardEntryLocked(callID, entry, reason)
	return info, true
}
func (e *StreamingToolExecutor) DiscardExcept(valid map[string]struct{}, reason string) []PendingToolCall {
	info := e.DiscardExceptInfo(valid, reason)
	if len(info) == 0 {
		return nil
	}
	out := make([]PendingToolCall, 0, len(info))
	for _, it := range info {
		out = append(out, PendingToolCall{CallID: it.CallID, Name: it.Name, ArgsJSON: it.ArgsJSON})
	}
	return out
}

func (e *StreamingToolExecutor) DiscardExceptInfo(valid map[string]struct{}, reason string) []StreamingToolDiscardInfo {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var discarded []StreamingToolDiscardInfo
	for id, entry := range e.entries {
		if entry == nil || entry.discarded {
			continue
		}
		if _, ok := valid[id]; ok {
			continue
		}
		info := e.discardEntryLocked(id, entry, reason)
		discarded = append(discarded, info)
	}
	return discarded
}

func (e *StreamingToolExecutor) DiscardAll(reason string) []PendingToolCall {
	return e.DiscardExcept(map[string]struct{}{}, reason)
}

// DrainCompletedResults extracts tool results for calls that have finished
// execution (state == completed or yielded) without waiting for promotion.
// Returns a map of callID -> ToolResultPayload for completed tools.
// This allows turn cancellation to preserve results from speculative execution
// that finished before the turn was interrupted.
func (e *StreamingToolExecutor) DrainCompletedResults() map[string]*ToolResultPayload {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	results := make(map[string]*ToolResultPayload)
	for callID, entry := range e.entries {
		if entry == nil || entry.discarded {
			continue
		}
		// Only extract results from entries that completed execution
		if entry.state != streamingToolCompleted && entry.state != streamingToolYielded {
			continue
		}
		// Wait for execution to finish if it's still running
		if entry.done != nil {
			select {
			case <-entry.done:
			default:
				continue
			}
		}

		var diff agentdiff.Summary
		if toolExecutionCommitted(entry.err) && entry.result.EffectiveArgsJSON != "" {
			effective := entry.call
			effective.Args = json.RawMessage(entry.result.EffectiveArgsJSON)
			diff = toolExecutionDiff(effective, entry.result)
		}

		payload := &ToolResultPayload{
			CallID:           callID,
			Name:             entry.call.Name,
			ArgsJSON:         entry.result.EffectiveArgsJSON,
			Audit:            entry.result.Audit,
			Result:           entry.result.Result,
			Payload:          entry.result.Payload,
			Notes:            append([]string(nil), entry.result.Notes...),
			Images:           entry.result.Images,
			Error:            entry.err,
			TurnID:           e.turnID,
			Duration:         toolExecDuration(entry.call.Name, entry.result, entry.completedAt),
			Diff:             diff.Text,
			DiffAdded:        diff.Added,
			DiffRemoved:      diff.Removed,
			FileCreated:      entry.call.Name == tools.NameWrite && !entry.result.PreExisted,
			LSPReviews:       append([]message.LSPReview(nil), entry.result.LSPReviews...),
			FileState:        entry.result.FileState.Clone(),
			walltimeTarget:   entry.result.walltimeTarget,
			speculativeHooks: entry.result.speculativeHooks,
			RecoveryState:    entry.result.recoveryState(entry.err),
			SkillActivation:  entry.result.SkillActivation, DirectoryDiscovery: entry.result.DirectoryDiscovery,
		}
		results[callID] = payload
	}

	return results
}

func (e *StreamingToolExecutor) releaseConflictKeysLocked(entry *streamingToolEntry) {
	if e == nil || entry == nil || len(entry.conflictKeys) == 0 {
		return
	}
	for _, key := range entry.conflictKeys {
		if e.locks[key] == entry.call.ID {
			delete(e.locks, key)
		}
	}
}

func (e *StreamingToolExecutor) speculativeMutationBarrierLocked(call message.ToolCall) string {
	if e == nil || tools.IsFileMutation(call.Name) {
		return ""
	}
	for _, entry := range e.entries {
		if entry == nil || len(entry.conflictKeys) == 0 {
			continue
		}
		if tools.IsFileMutation(entry.call.Name) {
			return entry.call.ID
		}
	}
	return ""
}

func speculativeConflictKeys(call message.ToolCall, workDir string) []string {
	switch tools.NormalizeName(call.Name) {
	case tools.NameWrite:
		if path, ok := singlePathToolPath(call.Args, workDir); ok {
			return []string{"file:" + path}
		}
	case tools.NameEdit:
		if path := trackedEditPathFromArgs(call.Args, workDir); path != "" {
			return []string{"file:" + path}
		}
	case tools.NameApplyPatch:
		paths, err := applyPatchToolPaths(call.Args, workDir)
		if err == nil && len(paths) > 0 {
			keys := make([]string, 0, len(paths))
			for _, path := range paths {
				keys = append(keys, "file:"+path)
			}
			return keys
		}
	case tools.NameDelete:
		paths, err := deleteToolPaths(call.Args, workDir)
		if err == nil && len(paths) > 0 {
			normalized := normalizeSpeculativeMutationPaths(paths)
			keys := make([]string, 0, len(normalized))
			for _, path := range normalized {
				keys = append(keys, "file:"+path)
			}
			return keys
		}
	}
	return nil
}

func canonicalArgsHash(args json.RawMessage) string {
	var v any
	if len(args) > 0 && json.Unmarshal(args, &v) == nil {
		if canonical, err := jsonx.Marshal(v); err == nil {
			sum := sha256.Sum256(canonical)
			return hex.EncodeToString(sum[:])
		}
	}
	sum := sha256.Sum256(args)
	return hex.EncodeToString(sum[:])
}

func logStreamingToolDiscard(reason string, calls []PendingToolCall) {
	if len(calls) == 0 {
		return
	}
	log.Debugf("discarded speculative streaming tools reason=%s count=%d", reason, len(calls))
}

func logStreamingToolDiscardInfo(reason string, calls []StreamingToolDiscardInfo) {
	if len(calls) == 0 {
		return
	}
	started := 0
	for _, c := range calls {
		if c.Started {
			started++
		}
	}
	log.Debugf("discarded speculative streaming tools reason=%s count=%d started=%d", reason, len(calls), started)
}

// SetExecutionGate binds speculative admission to this session. Queued entries
// are settled at promotion after freeze; running executions retain their context.
func (e *StreamingToolExecutor) SetExecutionGate(gate *executiongate.Gate) { e.gate = gate }

func (e *StreamingToolExecutor) completePausedEntryLocked(entry *streamingToolEntry) {
	if entry.state == streamingToolCompleted {
		return
	}
	entry.err = &executiongate.ErrSessionPaused{}
	entry.result.EffectiveArgsJSON = string(entry.call.Args)
	entry.state = streamingToolCompleted
	entry.completedAt = time.Now()
	entry.doneOnce.Do(func() { close(entry.done) })
}

// WaitForSessionPause joins speculative work and settles entries not yet begun.
func (e *StreamingToolExecutor) WaitForSessionPause(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	var pending []<-chan struct{}
	for _, entry := range e.entries {
		if entry.discarded && entry.startedAt.IsZero() {
			entry.doneOnce.Do(func() { close(entry.done) })
		}
		if entry.state == streamingToolQueued && !entry.discarded {
			e.completePausedEntryLocked(entry)
		}
		pending = append(pending, entry.done)
	}
	e.deferred = nil
	e.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
