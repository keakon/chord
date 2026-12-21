package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type mainSessionToolCapabilities struct {
	delegateAvailable bool
	saveAvailable     bool
	readAvailable     bool
	notifyAvailable   bool
	cancelAvailable   bool
}

func (a *MainAgent) filterMainSessionCapabilityTools(visible []tools.Tool) []tools.Tool {
	capabilities := a.mainSessionToolCapabilities(visible)
	filtered := make([]tools.Tool, 0, len(visible))
	for _, tool := range visible {
		keep := true
		switch tools.NormalizeName(tool.Name()) {
		case tools.NameSaveArtifact:
			keep = capabilities.saveAvailable
		case tools.NameReadArtifact:
			keep = capabilities.readAvailable
		case tools.NameNotify:
			keep = capabilities.notifyAvailable
		case tools.NameCancel:
			keep = capabilities.cancelAvailable
		}
		if keep {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

// mainSessionToolCapabilities decides which session capability tools the
// MainAgent may use. A TUI render asks for the visible tools on every frame,
// so the task registry is read in place and the task archive and the
// transcript are consulted through memoized derivations.
func (a *MainAgent) mainSessionToolCapabilities(visible []tools.Tool) mainSessionToolCapabilities {
	capabilities := mainSessionToolCapabilities{}
	for _, tool := range visible {
		switch tools.NormalizeName(tool.Name()) {
		case tools.NameDelegate:
			capabilities.delegateAvailable = true
		}
		if _, ok := tool.(tools.HostedTool); ok {
			capabilities.readAvailable = true
		}
	}

	a.applyMainSessionTaskCapabilities(&capabilities)
	if a.ctxMgr != nil && a.capabilityCaches.transcript.get(a.ctxMgr, transcriptHasReadableArtifacts) {
		capabilities.readAvailable = true
	}
	capabilities.saveAvailable = capabilities.saveAvailable || capabilities.delegateAvailable
	return capabilities
}

// applyMainSessionTaskCapabilities folds the tasks the MainAgent owns into
// capabilities. A live record supersedes the archived snapshots of its task,
// and the latest archived snapshot supersedes earlier ones. A task without a
// live runtime is decided from its record alone; a task with one is decided by
// the runtime-aware predicates.
func (a *MainAgent) applyMainSessionTaskCapabilities(capabilities *mainSessionToolCapabilities) {
	archived := a.capabilityCaches.archived.load(a, a.SessionDir())
	var runtimeTaskIDs []string
	var superseded []int
	var runtimeFacts []mainSessionTaskFacts
	a.subs.mu.RLock()
	for _, runtime := range a.subs.subAgents {
		if runtime != nil {
			runtimeTaskIDs = append(runtimeTaskIDs, strings.TrimSpace(runtime.TaskID()))
		}
	}
	slices.Sort(runtimeTaskIDs)
	for _, record := range a.subs.taskRecords {
		if record == nil {
			continue
		}
		// The task registry is keyed by TaskID. Use that identity here, just
		// as targeted calls and the previous cloned snapshot did.
		taskID := strings.TrimSpace(record.TaskID)
		if taskID == "" {
			continue
		}
		if index, ok := archivedTaskIndex(archived, taskID); ok {
			superseded = append(superseded, index)
		}
		if !mainAgentOwnsTaskRecord(record) {
			continue
		}
		facts := a.mainSessionTaskFactsFromRecord(record)
		if _, running := slices.BinarySearch(runtimeTaskIDs, taskID); running {
			runtimeFacts = append(runtimeFacts, facts)
			continue
		}
		capabilities.fold(facts.notifyWithoutRuntime(), facts.runningWithoutRuntime(), facts.readable)
	}
	a.subs.mu.RUnlock()

	slices.Sort(superseded)
	skipped := 0
	for index := range archived {
		for skipped < len(superseded) && superseded[skipped] < index {
			skipped++
		}
		if skipped < len(superseded) && superseded[skipped] == index {
			continue
		}
		facts := archived[index]
		if _, running := slices.BinarySearch(runtimeTaskIDs, facts.taskID); running {
			runtimeFacts = append(runtimeFacts, facts)
			continue
		}
		capabilities.fold(facts.notifyWithoutRuntime(), facts.runningWithoutRuntime(), facts.readable)
	}
	for _, facts := range runtimeFacts {
		capabilities.fold(a.mainTaskFactsAllowNotify(facts), a.mainTaskFactsRunning(facts), facts.readable)
	}
}

func (c *mainSessionToolCapabilities) fold(notify, running, readable bool) {
	c.readAvailable = c.readAvailable || readable
	c.notifyAvailable = c.notifyAvailable || notify
	c.cancelAvailable = c.cancelAvailable || running
	if notify || running {
		c.saveAvailable = true
	}
}

// mainSessionTaskFacts is what the session capability decision reads from one
// MainAgent-owned task record, captured without copying the record.
type mainSessionTaskFacts struct {
	taskID        string
	readable      bool // the task produced a readable artifact or a ResultRef
	runtimeParked bool
	waitingJob    bool
	terminal      bool
	rehydratable  bool // a targeted notify may resume the task
	external      bool // the task runs in an external session
	followup      bool // the external session accepts a follow-up input
}

func (a *MainAgent) mainSessionTaskFactsFromRecord(record *DurableTaskRecord) mainSessionTaskFacts {
	state := SubAgentState(strings.TrimSpace(record.State))
	facts := mainSessionTaskFacts{
		taskID:        strings.TrimSpace(record.TaskID),
		readable:      slices.ContainsFunc(record.LastArtifactRefs, hasReadableArtifactRefID),
		runtimeParked: record.RuntimeParked,
		waitingJob:    state == SubAgentStateWaitingJob,
		terminal:      isTerminalSubAgentState(state),
		rehydratable:  record.allowsRehydrate(taskResumeByTargetedNotify) && a.settledWorkflowTaskFollowupError(record, nil) == nil,
	}
	if record.LastCompletion != nil && record.LastCompletion.ResultRef != nil {
		resultRef := *record.LastCompletion.ResultRef
		facts.readable = facts.readable || (tools.ValidArtifactID(resultRef.ArtifactID) && tools.ValidResultRef(resultRef))
	}
	if session := record.ExternalSession; session != nil {
		facts.external = true
		facts.followup = externalSessionSupportsFollowup(session.Backend, session.SessionEstablished, session.ResumeSupported)
	}
	return facts
}

// notifyWithoutRuntime decides notify for a task that has no live runtime.
func (f mainSessionTaskFacts) notifyWithoutRuntime() bool {
	if f.external {
		return f.rehydratable && f.followup
	}
	return !f.waitingJob && f.rehydratable
}

// runningWithoutRuntime decides cancel for a task that has no live runtime.
func (f mainSessionTaskFacts) runningWithoutRuntime() bool {
	return f.runtimeParked && !f.terminal
}

func (a *MainAgent) mainTaskFactsAllowNotify(facts mainSessionTaskFacts) bool {
	if facts.external {
		if worker, ok := a.subs.runtimeByTaskID(facts.taskID).(*externalWorker); ok {
			return worker.State() != SubAgentStateCancelled && worker.canAcceptInput()
		}
		return facts.notifyWithoutRuntime()
	}
	if facts.waitingJob {
		return false
	}
	sub := a.subAgentByTaskID(facts.taskID)
	if sub == nil || facts.terminal || isTerminalSubAgentState(sub.State()) {
		return facts.rehydratable
	}
	return true
}

func (a *MainAgent) mainTaskFactsRunning(facts mainSessionTaskFacts) bool {
	if facts.external {
		if worker, ok := a.subs.runtimeByTaskID(facts.taskID).(*externalWorker); ok {
			return !isTerminalSubAgentState(worker.State())
		}
	}
	if sub := a.subAgentByTaskID(facts.taskID); sub != nil {
		return !isTerminalSubAgentState(sub.State())
	}
	return facts.runningWithoutRuntime()
}

// mainSessionCapabilityCaches memoizes what the session capability decision
// derives from the task archive and the transcript. A render asks for the
// visible tools on every frame; both derivations change only with their
// source.
type mainSessionCapabilityCaches struct {
	archived   archivedTaskFactsMemo
	transcript historyFlagMemo
}

// archivedTaskFactsMemo holds the facts of the archived task records that the
// MainAgent owns: the latest snapshot of each task, in task ID order.
type archivedTaskFactsMemo struct {
	mu          sync.Mutex
	sessionDir  string
	archiveSize int64
	facts       []mainSessionTaskFacts
}

// load returns the memoized facts of sessionDir's task archive. The archive
// only grows by append, so its size identifies its content; nil is returned
// while it cannot be read.
func (m *archivedTaskFactsMemo) load(a *MainAgent, sessionDir string) []mainSessionTaskFacts {
	size, err := archivedTaskArchiveSize(sessionDir)
	if err == nil {
		m.mu.Lock()
		if m.sessionDir == sessionDir && m.archiveSize == size {
			facts := m.facts
			m.mu.Unlock()
			return facts
		}
		var records []*DurableTaskRecord
		records, err = loadArchivedTaskRecords(sessionDir)
		if err == nil {
			m.facts = a.archivedTaskFacts(records)
			m.sessionDir, m.archiveSize = sessionDir, size
			facts := m.facts
			m.mu.Unlock()
			return facts
		}
		m.mu.Unlock()
	}
	log.Warnf("failed to load archived task records for MainAgent tool visibility error=%v", err)
	return nil
}

func (a *MainAgent) archivedTaskFacts(records []*DurableTaskRecord) []mainSessionTaskFacts {
	latest := make(map[string]*DurableTaskRecord, len(records))
	for _, record := range records {
		if record != nil && record.TaskID != "" {
			latest[record.TaskID] = record
		}
	}
	facts := make([]mainSessionTaskFacts, 0, len(latest))
	for _, record := range latest {
		if mainAgentOwnsTaskRecord(record) {
			facts = append(facts, a.mainSessionTaskFactsFromRecord(record))
		}
	}
	slices.SortFunc(facts, func(left, right mainSessionTaskFacts) int {
		return strings.Compare(left.taskID, right.taskID)
	})
	return facts
}

// historyFlagMemo memoizes a boolean derived from a transcript. It is
// recomputed only when the manager or its history version changes.
type historyFlagMemo struct {
	mu         sync.Mutex
	manager    *ctxmgr.Manager
	generation uint64
	length     int
	valid      bool
	value      bool
}

// get returns the flag for manager's current history.
func (m *historyFlagMemo) get(manager *ctxmgr.Manager, compute func(*ctxmgr.Manager) bool) bool {
	// The version is read before the history: a concurrent change then
	// stores the newer value under the older version, which only costs one
	// recomputation.
	generation, length := manager.HistoryVersion()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.valid && m.manager == manager && m.generation == generation && m.length == length {
		return m.value
	}
	m.manager, m.generation, m.length = manager, generation, length
	m.value = compute(manager)
	m.valid = true
	return m.value
}

func transcriptHasReadableArtifacts(manager *ctxmgr.Manager) bool {
	return len(artifactIDsForRequest(manager.Snapshot(), map[string]struct{}{tools.NameReadArtifact: {}}, nil)) > 0
}

func archivedTaskIndex(archived []mainSessionTaskFacts, taskID string) (int, bool) {
	return slices.BinarySearchFunc(archived, taskID, func(facts mainSessionTaskFacts, id string) int {
		return strings.Compare(facts.taskID, id)
	})
}

func hasReadableArtifactRefID(ref tools.ArtifactRef) bool {
	ref = tools.NormalizeArtifactRef(ref)
	return tools.ValidArtifactID(ref.ArtifactID) && strings.HasPrefix(ref.RelPath, "artifacts/") && tools.IsCanonicalArtifactPath(ref.RelPath)
}

func (a *MainAgent) validateMainSessionCapability(tc message.ToolCall, sessionDir string, sessionEpoch uint64, requestVisibleToolNames map[string]struct{}) error {
	name := tools.NormalizeName(tc.Name)
	if !isMainSessionCapabilityTool(name) {
		return nil
	}
	if _, ok := requestVisibleToolNames[name]; !ok {
		return fmt.Errorf("tool %q was not available in the originating request", name)
	}
	if a.currentSessionEpoch() != sessionEpoch || a.SessionDir() != sessionDir {
		return fmt.Errorf("tool %q is unavailable because the active session changed", name)
	}
	if _, ok := toolNamesFromVisibleTools(a.mainVisibleCatalogTools())[name]; !ok {
		return fmt.Errorf("tool %q is unavailable in the active session", name)
	}
	switch name {
	case tools.NameNotify:
		if !a.mainTaskCapabilityForCall(tc.Args, a.mainTaskFactsAllowNotify) {
			return fmt.Errorf("tool %q is unavailable for the target task in the active session", name)
		}
	case tools.NameCancel:
		if !a.mainTaskCapabilityForCall(tc.Args, a.mainTaskFactsRunning) {
			return fmt.Errorf("tool %q is unavailable for the target task in the active session", name)
		}
	}
	return nil
}

func (a *MainAgent) mainTaskCapabilityForCall(args json.RawMessage, allows func(mainSessionTaskFacts) bool) bool {
	var parsed struct {
		TaskID string `json:"target_task_id"`
	}
	if json.Unmarshal(args, &parsed) != nil {
		return false
	}
	facts, ok := a.currentMainSessionTaskFacts(parsed.TaskID)
	return ok && allows(facts)
}

func (a *MainAgent) currentMainSessionTaskFacts(taskID string) (mainSessionTaskFacts, bool) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || a == nil {
		return mainSessionTaskFacts{}, false
	}
	a.subs.mu.RLock()
	if record := a.subs.taskRecords[taskID]; record != nil {
		defer a.subs.mu.RUnlock()
		// Even a record owned by another agent supersedes the archived one.
		if !mainAgentOwnsTaskRecord(record) {
			return mainSessionTaskFacts{}, false
		}
		return a.mainSessionTaskFactsFromRecord(record), true
	}
	a.subs.mu.RUnlock()
	archived := a.capabilityCaches.archived.load(a, a.SessionDir())
	index, ok := archivedTaskIndex(archived, taskID)
	if !ok {
		return mainSessionTaskFacts{}, false
	}
	return archived[index], true
}

func mainAgentOwnsTaskRecord(record *DurableTaskRecord) bool {
	return record != nil && strings.TrimSpace(record.OwnerAgentID) == "" && strings.TrimSpace(record.OwnerTaskID) == ""
}

func isMainSessionCapabilityTool(name string) bool {
	switch name {
	case tools.NameDelegate, tools.NameSaveArtifact, tools.NameReadArtifact, tools.NameNotify, tools.NameCancel:
		return true
	default:
		return false
	}
}
