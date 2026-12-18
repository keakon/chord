package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/keakon/golog/log"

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

	for _, record := range a.currentMainSessionTaskRecords() {
		if !mainAgentOwnsTaskRecord(record) {
			continue
		}
		if hasReadableArtifactRefs(record.LastArtifactRefs) {
			capabilities.readAvailable = true
		}
		if record.LastCompletion != nil && record.LastCompletion.ResultRef != nil {
			capabilities.readAvailable = true
		}
		canNotify := a.mainTaskAllowsNotify(record)
		canCancel := a.mainTaskAllowsCancel(record)
		capabilities.notifyAvailable = capabilities.notifyAvailable || canNotify
		capabilities.cancelAvailable = capabilities.cancelAvailable || canCancel
		actionable := canNotify || a.mainTaskIsRunning(record)
		if actionable {
			capabilities.saveAvailable = true
		}
	}
	if a.ctxMgr != nil {
		messages := a.ctxMgr.Snapshot()
		if hasReadableArtifactRefs(artifactRefsFromMailboxMessages(messages)) ||
			hasReadableArtifactRefs(artifactRefsFromSaveArtifactResults(messages)) ||
			len(resultRefsFromSaveArtifactResults(messages)) > 0 {
			capabilities.readAvailable = true
		}
	}
	capabilities.saveAvailable = capabilities.saveAvailable || capabilities.delegateAvailable
	return capabilities
}

func (a *MainAgent) currentMainSessionTaskRecords() []*DurableTaskRecord {
	if a == nil {
		return nil
	}
	a.subs.mu.RLock()
	recordsByTaskID := make(map[string]*DurableTaskRecord, len(a.subs.taskRecords))
	liveTaskIDs := make(map[string]struct{}, len(a.subs.taskRecords))
	for _, record := range a.subs.taskRecords {
		if cloned := cloneDurableTaskRecord(record); cloned != nil && cloned.TaskID != "" {
			recordsByTaskID[cloned.TaskID] = cloned
			liveTaskIDs[cloned.TaskID] = struct{}{}
		}
	}
	a.subs.mu.RUnlock()
	archived, err := loadArchivedTaskRecords(a.SessionDir())
	if err != nil {
		log.Warnf("failed to load archived task records for MainAgent tool visibility error=%v", err)
	} else {
		for _, record := range archived {
			if record == nil || record.TaskID == "" {
				continue
			}
			if _, ok := liveTaskIDs[record.TaskID]; !ok {
				recordsByTaskID[record.TaskID] = record
			}
		}
	}
	taskIDs := make([]string, 0, len(recordsByTaskID))
	for taskID := range recordsByTaskID {
		taskIDs = append(taskIDs, taskID)
	}
	sort.Strings(taskIDs)
	records := make([]*DurableTaskRecord, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		records = append(records, recordsByTaskID[taskID])
	}
	return records
}

func (a *MainAgent) mainTaskAllowsNotify(record *DurableTaskRecord) bool {
	if record.ExternalSession != nil {
		if worker, ok := a.subs.runtimeByTaskID(record.TaskID).(*externalWorker); ok {
			return worker.State() != SubAgentStateCancelled && worker.canAcceptInput()
		}
		return record.allowsRehydrate(taskResumeByTargetedNotify) &&
			externalSessionSupportsFollowup(
				record.ExternalSession.Backend,
				record.ExternalSession.SessionEstablished,
				record.ExternalSession.ResumeSupported,
			)
	}
	state := SubAgentState(strings.TrimSpace(record.State))
	if state == SubAgentStateWaitingJob {
		return false
	}
	sub := a.subAgentByTaskID(record.TaskID)
	if sub == nil || taskAlreadySettled(record, sub) {
		return record.allowsRehydrate(taskResumeByTargetedNotify)
	}
	return true
}

func (a *MainAgent) mainTaskAllowsCancel(record *DurableTaskRecord) bool {
	return a.mainTaskIsRunning(record)
}

func (a *MainAgent) mainTaskIsRunning(record *DurableTaskRecord) bool {
	if record.ExternalSession != nil {
		if worker, ok := a.subs.runtimeByTaskID(record.TaskID).(*externalWorker); ok {
			return !isTerminalSubAgentState(worker.State())
		}
	}
	if sub := a.subAgentByTaskID(record.TaskID); sub != nil {
		return !isTerminalSubAgentState(sub.State())
	}
	return record.RuntimeParked && !isTerminalSubAgentState(SubAgentState(strings.TrimSpace(record.State)))
}

func validStructuredArtifactRef(ref tools.ArtifactRef) bool {
	ref = tools.NormalizeArtifactRef(ref)
	return ref.RelPath != ""
}

func hasReadableArtifactRefs(refs []tools.ArtifactRef) bool {
	for _, ref := range refs {
		if validStructuredArtifactRef(ref) {
			return true
		}
	}
	return false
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
		if !a.mainTaskCapabilityForCall(tc.Args, a.mainTaskAllowsNotify) {
			return fmt.Errorf("tool %q is unavailable for the target task in the active session", name)
		}
	case tools.NameCancel:
		if !a.mainTaskCapabilityForCall(tc.Args, a.mainTaskAllowsCancel) {
			return fmt.Errorf("tool %q is unavailable for the target task in the active session", name)
		}
	}
	return nil
}

func (a *MainAgent) mainTaskCapabilityForCall(args json.RawMessage, allows func(*DurableTaskRecord) bool) bool {
	var parsed struct {
		TaskID string `json:"target_task_id"`
	}
	if json.Unmarshal(args, &parsed) != nil || strings.TrimSpace(parsed.TaskID) == "" {
		return false
	}
	record := a.currentMainSessionTaskRecord(parsed.TaskID)
	if record == nil {
		return false
	}
	return mainAgentOwnsTaskRecord(record) && allows(record)
}

func (a *MainAgent) currentMainSessionTaskRecord(taskID string) *DurableTaskRecord {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || a == nil {
		return nil
	}
	for _, record := range a.currentMainSessionTaskRecords() {
		if record.TaskID == taskID {
			return record
		}
	}
	return nil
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
