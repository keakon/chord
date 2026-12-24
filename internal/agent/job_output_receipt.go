package agent

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func subAgentDurableHistoryForRewrite(sub *SubAgent, manager *recovery.RecoveryManager) ([]message.Message, error) {
	if sub != nil && sub.parent != nil {
		if record := sub.parent.taskRecordByTaskID(sub.taskID); record != nil {
			return loadTaskHistoryMessagesStrict(manager, record, loadToolActivityStarted(manager))
		}
	}
	return loadMessagesStrictAllowMissing(manager, sub.instanceID)
}

func jobOutputReceiptForResult(key *tools.JobResultOutboxKey, name, callID string, isError bool, recoveryState string) *message.JobOutputReceipt {
	if key == nil || tools.NormalizeName(name) != tools.NameJobOutput ||
		strings.TrimSpace(callID) == "" || isError || recoveryState != "" ||
		strings.TrimSpace(key.SessionDir) == "" || strings.TrimSpace(key.JobID) == "" ||
		(key.TaskID == "" && key.Attempt != 0) || (key.TaskID != "" && key.Attempt == 0) {
		return nil
	}
	return &message.JobOutputReceipt{
		JobID:   strings.TrimSpace(key.JobID),
		TaskID:  strings.TrimSpace(key.TaskID),
		Attempt: key.Attempt,
	}
}

func jobOutputReceiptAfterPersistence(msg message.Message, key *tools.JobResultOutboxKey) func(error) {
	if key == nil || msg.JobOutputReceipt == nil ||
		msg.JobOutputReceipt.JobID != strings.TrimSpace(key.JobID) ||
		msg.JobOutputReceipt.TaskID != strings.TrimSpace(key.TaskID) ||
		msg.JobOutputReceipt.Attempt != key.Attempt {
		return nil
	}
	receiptKey := *key
	return func(persistErr error) {
		if persistErr != nil {
			log.Warnf("job output receipt remains unconfirmed after transcript persistence failure job_id=%v error=%v", receiptKey.JobID, persistErr)
			return
		}
		if err := tools.ConfirmJobOutputReceipt(receiptKey); err != nil {
			log.Warnf("job output receipt outbox cleanup failed job_id=%v error=%v", receiptKey.JobID, err)
		}
	}
}

type consumedBackgroundResults struct {
	taskID string
	keys   map[tools.JobResultOutboxKey]struct{}
}

func collectConsumedBackgroundResults(messages []message.Message, taskID string) consumedBackgroundResults {
	taskID = strings.TrimSpace(taskID)
	consumed := consumedBackgroundResults{taskID: taskID}
	for _, msg := range messages {
		if key, ok := jobOutputReceiptKeyFromMessage(msg); ok && key.TaskID == taskID {
			if consumed.keys == nil {
				consumed.keys = make(map[tools.JobResultOutboxKey]struct{})
			}
			consumed.keys[key] = struct{}{}
		}
	}
	return consumed
}

func projectConsumedBackgroundResults(messages []message.Message, taskID string) []message.Message {
	return collectConsumedBackgroundResults(messages, taskID).project(messages)
}

func (c consumedBackgroundResults) project(messages []message.Message) []message.Message {
	if len(c.keys) == 0 || len(messages) == 0 {
		return messages
	}
	first := -1
	for i, msg := range messages {
		if c.matches(msg) {
			first = i
			break
		}
	}
	if first < 0 {
		return messages
	}
	projected := make([]message.Message, 0, len(messages)-1)
	projected = append(projected, messages[:first]...)
	for _, msg := range messages[first+1:] {
		if c.matches(msg) {
			continue
		}
		projected = append(projected, msg)
	}
	return projected
}

func (c consumedBackgroundResults) matches(msg message.Message) bool {
	if len(c.keys) == 0 || msg.Kind != message.KindBackgroundResult {
		return false
	}
	key, ok := backgroundResultReceiptKey(msg)
	if !ok || key.TaskID != c.taskID {
		return false
	}
	_, ok = c.keys[key]
	return ok
}

func jobOutputReceiptKeyFromMessage(msg message.Message) (tools.JobResultOutboxKey, bool) {
	if msg.Role != message.RoleTool || msg.ToolStatus != string(message.ToolStatusSuccess) ||
		msg.ToolRecoveryState != "" || strings.TrimSpace(msg.ToolCallID) == "" ||
		msg.JobOutputReceipt == nil {
		return tools.JobResultOutboxKey{}, false
	}
	receipt := msg.JobOutputReceipt
	taskID := strings.TrimSpace(receipt.TaskID)
	jobID := strings.TrimSpace(receipt.JobID)
	if jobID == "" || (taskID == "" && receipt.Attempt != 0) || (taskID != "" && receipt.Attempt == 0) {
		return tools.JobResultOutboxKey{}, false
	}
	return tools.JobResultOutboxKey{TaskID: taskID, Attempt: receipt.Attempt, JobID: jobID}, true
}

func backgroundResultReceiptKey(msg message.Message) (tools.JobResultOutboxKey, bool) {
	if msg.Kind != message.KindBackgroundResult {
		return tools.JobResultOutboxKey{}, false
	}
	jobID := ""
	taskID, attempt := "", uint64(0)
	if msg.Mailbox != nil {
		messageID := strings.TrimSpace(msg.Mailbox.MessageID)
		if id, ok := strings.CutPrefix(messageID, tools.JobResultMessageIDPrefix); ok {
			jobID = strings.TrimSpace(id)
		}
		if msg.Mailbox.SourceTaskID != "" || msg.Mailbox.SourceAttempt != 0 {
			taskID = strings.TrimSpace(msg.Mailbox.SourceTaskID)
			attempt = msg.Mailbox.SourceAttempt
		} else if msg.Mailbox.TaskID != "" {
			taskID = strings.TrimSpace(msg.Mailbox.TaskID)
			attempt = msg.Mailbox.TargetAttempt
		}
	}
	if jobID == "" {
		jobID = backgroundResultJobID(msg.Content)
	}
	if jobID == "" || (taskID == "" && attempt != 0) || (taskID != "" && attempt == 0) {
		return tools.JobResultOutboxKey{}, false
	}
	return tools.JobResultOutboxKey{TaskID: taskID, Attempt: attempt, JobID: jobID}, true
}

func backgroundResultJobID(content string) string {
	content = strings.TrimSpace(message.StripSystemReminderOverlay(content))
	header, _, _ := strings.Cut(content, "\n")
	header = strings.TrimSpace(header)
	id, ok := strings.CutPrefix(header, "[Background job ")
	if !ok {
		return ""
	}
	id, ok = strings.CutSuffix(id, " finished]")
	id = strings.TrimSpace(id)
	if !ok || id == "" || strings.ContainsFunc(id, unicode.IsSpace) {
		return ""
	}
	return id
}

func collectJobOutputReceipts(sessionDir string, mainMessages []message.Message, subAgents []loadedSubAgentState) []tools.JobResultOutboxKey {
	seen := make(map[tools.JobResultOutboxKey]struct{})
	var receipts []tools.JobResultOutboxKey
	add := func(keys []tools.JobResultOutboxKey) {
		for _, key := range keys {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			receipts = append(receipts, key)
		}
	}
	add(jobOutputReceiptKeysForMessages(sessionDir, "", mainMessages, false))
	for _, sub := range subAgents {
		add(jobOutputReceiptKeysForMessages(sessionDir, sub.TaskID, sub.Messages, true))
	}
	return receipts
}

// collectRestoredJobOutputReceipts returns the durable job_output receipts a
// restore can prove and, per SubAgent task, why that task's unresolved outbox
// rows must stay pending.
//
// Only the exact owner attempt can claim a job result, so a receipt for task T
// is written only into a transcript of one of T's instances. Restored
// histories are checked first. An outbox row they do not settle is checked
// against every committed record of the instance logs that may belong to T,
// and it may replay only when all of those logs were read. Waiting tasks that
// were not restored as SubAgents contribute receipts for wait reconciliation;
// other unrestored tasks are not read.
func collectRestoredJobOutputReceipts(
	sessionDir string,
	manager *recovery.RecoveryManager,
	started map[recovery.ToolActivityKey]struct{},
	mainMessages []message.Message,
	subAgents []loadedSubAgentState,
	taskRecords map[string]*DurableTaskRecord,
	outbox []tools.JobResultOutboxEntry,
) ([]tools.JobResultOutboxKey, map[string]error) {
	receipts := collectJobOutputReceipts(sessionDir, mainMessages, subAgents)
	seen := make(map[tools.JobResultOutboxKey]struct{}, len(receipts))
	for _, key := range receipts {
		seen[key] = struct{}{}
	}
	add := func(keys []tools.JobResultOutboxKey) {
		for _, key := range keys {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			receipts = append(receipts, key)
		}
	}

	restored := make(map[string]struct{}, len(subAgents))
	for _, state := range subAgents {
		if taskID := strings.TrimSpace(state.TaskID); taskID != "" {
			restored[taskID] = struct{}{}
		}
	}
	owners := make(map[string]string)
	registered := make(map[string]struct{}, len(taskRecords))
	for registryTaskID, record := range taskRecords {
		if record == nil {
			continue
		}
		taskID := strings.TrimSpace(record.TaskID)
		if taskID == "" {
			taskID = strings.TrimSpace(registryTaskID)
		}
		historyIDs := taskInstanceHistoryIDs(record)
		if taskID == "" || len(historyIDs) == 0 {
			continue
		}
		registered[taskID] = struct{}{}
		for _, id := range historyIDs {
			owners[id] = taskID
		}
		if _, ok := restored[taskID]; ok || SubAgentState(strings.TrimSpace(record.State)) != SubAgentStateWaitingJob {
			continue
		}
		taskMessages, err := loadTaskHistoryMessages(manager, record, started)
		if err != nil {
			log.Warnf("failed to load waiting task history for job output receipt scan session=%v task_id=%v error=%v", sessionDir, taskID, err)
			continue
		}
		add(jobOutputReceiptKeysForMessages(sessionDir, taskID, taskMessages, true))
	}

	unresolved := make(map[string]map[tools.JobResultOutboxKey]struct{})
	for _, entry := range outbox {
		taskID := strings.TrimSpace(entry.Key.TaskID)
		if taskID == "" {
			continue
		}
		if _, ok := seen[entry.Key]; ok {
			continue
		}
		if unresolved[taskID] == nil {
			unresolved[taskID] = make(map[tools.JobResultOutboxKey]struct{})
		}
		unresolved[taskID][entry.Key] = struct{}{}
	}
	if len(unresolved) == 0 {
		return receipts, nil
	}

	scan := scanSubAgentJobOutputReceipts(sessionDir, manager, owners, registered, unresolved)
	add(scan.found)
	deferred := make(map[string]error)
	for taskID, keys := range unresolved {
		cause := scan.incompleteFor(taskID, registered)
		if cause == nil {
			continue
		}
		for key := range keys {
			if _, ok := seen[key]; !ok {
				deferred[taskID] = fmt.Errorf("job output receipt scan is incomplete: %w", cause)
				log.Warnf("job output receipt scan incomplete; unresolved outbox entries will be deferred task_id=%v error=%v", taskID, cause)
				break
			}
		}
	}
	if len(deferred) == 0 {
		return receipts, nil
	}
	return receipts, deferred
}

// jobOutputReceiptScan is the result of reading the instance logs that may
// hold receipts for unresolved outbox rows.
type jobOutputReceiptScan struct {
	found      []tools.JobResultOutboxKey
	listErr    error            // the instance logs could not be enumerated
	taskErrs   map[string]error // an instance log owned by the task was not fully read
	unownedErr error            // an instance log with no known owner was not fully read
}

// incompleteFor reports why the scan cannot prove that taskID has no further
// receipt. A log with no known owner only matters for a task whose instances
// the registry does not list.
func (s jobOutputReceiptScan) incompleteFor(taskID string, registered map[string]struct{}) error {
	if s.listErr != nil {
		return s.listErr
	}
	if err := s.taskErrs[taskID]; err != nil {
		return err
	}
	if _, ok := registered[taskID]; !ok && s.unownedErr != nil {
		return s.unownedErr
	}
	return nil
}

// scanSubAgentJobOutputReceipts reads the instance logs that may hold a
// receipt for an unresolved row. An instance belongs to the task the registry
// lists it under, else to the task in its meta file. Logs of tasks without
// unresolved rows are skipped, as are logs with no known owner once every
// unresolved row of an unregistered task is settled.
func scanSubAgentJobOutputReceipts(
	sessionDir string,
	manager *recovery.RecoveryManager,
	owners map[string]string,
	registered map[string]struct{},
	unresolved map[string]map[tools.JobResultOutboxKey]struct{},
) jobOutputReceiptScan {
	scan := jobOutputReceiptScan{taskErrs: make(map[string]error)}
	if manager == nil {
		scan.listErr = errors.New("transcript manager is unavailable")
		return scan
	}
	agentIDs, err := manager.ListSubAgentIDsChecked()
	if err != nil {
		log.Warnf("failed to enumerate subagent transcripts for job output receipt scan session=%v error=%v", sessionDir, err)
		scan.listErr = err
		return scan
	}
	remaining := make(map[string]int, len(unresolved))
	total, unregisteredRemaining := 0, 0
	for taskID, keys := range unresolved {
		remaining[taskID] = len(keys)
		total += len(keys)
		if _, ok := registered[taskID]; !ok {
			unregisteredRemaining += len(keys)
		}
	}
	found := make(map[tools.JobResultOutboxKey]struct{})
	for _, agentID := range agentIDs {
		if total == 0 {
			break
		}
		owner := owners[agentID]
		if owner == "" {
			meta, err := loadSubAgentMeta(sessionDir, agentID)
			if err != nil {
				log.Warnf("failed to read subagent meta for job output receipt scan session=%v agent_id=%v error=%v", sessionDir, agentID, err)
			} else if meta != nil {
				owner = strings.TrimSpace(meta.TaskID)
			}
		}
		if (owner != "" && remaining[owner] == 0) || (owner == "" && unregisteredRemaining == 0) {
			continue
		}
		messages, err := manager.LoadMessagesStrict(agentID)
		if err != nil {
			log.Warnf("failed to read subagent transcript for job output receipt scan session=%v agent_id=%v error=%v", sessionDir, agentID, err)
			if owner != "" {
				scan.taskErrs[owner] = err
			} else {
				scan.unownedErr = err
			}
			// Receipts before the damage are still committed proof.
			messages, _ = manager.LoadMessages(agentID)
		}
		for _, msg := range messages {
			if msg.JobOutputReceipt == nil {
				continue
			}
			for _, key := range jobOutputReceiptKeysForMessages(sessionDir, msg.JobOutputReceipt.TaskID, []message.Message{msg}, true) {
				if _, ok := unresolved[key.TaskID][key]; !ok {
					continue
				}
				if _, ok := found[key]; ok {
					continue
				}
				found[key] = struct{}{}
				scan.found = append(scan.found, key)
				remaining[key.TaskID]--
				total--
				if _, ok := registered[key.TaskID]; !ok {
					unregisteredRemaining--
				}
			}
		}
	}
	return scan
}

func jobOutputReceiptKeysForMessages(sessionDir, taskID string, messages []message.Message, subAgent bool) []tools.JobResultOutboxKey {
	sessionDir = strings.TrimSpace(sessionDir)
	taskID = strings.TrimSpace(taskID)
	if sessionDir == "" || (subAgent && taskID == "") {
		return nil
	}
	seen := make(map[tools.JobResultOutboxKey]struct{})
	var keys []tools.JobResultOutboxKey
	for _, msg := range messages {
		receipt := msg.JobOutputReceipt
		if msg.Role != message.RoleTool || strings.TrimSpace(msg.ToolCallID) == "" ||
			msg.ToolStatus != message.ToolStatusSuccess || msg.ToolRecoveryState != "" ||
			receipt == nil || strings.TrimSpace(receipt.JobID) == "" {
			continue
		}
		if subAgent {
			if strings.TrimSpace(receipt.TaskID) != taskID || receipt.Attempt == 0 {
				continue
			}
		} else if receipt.TaskID != "" || receipt.Attempt != 0 {
			continue
		}
		key := tools.JobResultOutboxKey{
			SessionDir: sessionDir,
			TaskID:     strings.TrimSpace(receipt.TaskID),
			Attempt:    receipt.Attempt,
			JobID:      strings.TrimSpace(receipt.JobID),
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

func settleDroppedJobOutputReceipts(sessionDir, taskID string, subAgent bool, persisted, replacement []message.Message) error {
	replacementKeys := make(map[tools.JobResultOutboxKey]struct{})
	for _, key := range jobOutputReceiptKeysForMessages(sessionDir, taskID, replacement, subAgent) {
		replacementKeys[key] = struct{}{}
	}
	for _, key := range jobOutputReceiptKeysForMessages(sessionDir, taskID, persisted, subAgent) {
		if _, ok := replacementKeys[key]; ok {
			continue
		}
		if err := tools.ConfirmJobOutputReceipt(key); err != nil {
			return fmt.Errorf("settle dropped job output receipt job_id=%q: %w", key.JobID, err)
		}
	}
	return nil
}

func confirmRetainedJobOutputReceipts(sessionDir, taskID string, subAgent bool, messages []message.Message) {
	for _, key := range jobOutputReceiptKeysForMessages(sessionDir, taskID, messages, subAgent) {
		if err := tools.ConfirmJobOutputReceipt(key); err != nil {
			log.Warnf("failed to clean retained job output receipt job_id=%v error=%v", key.JobID, err)
		}
	}
}

func (a *MainAgent) persistToolResultMessage(payload *ToolResultPayload, msg message.Message) {
	if payload == nil {
		return
	}
	if after := jobOutputReceiptAfterPersistence(msg, payload.JobOutputReceipt); after != nil {
		if a.recoveryManagerForEpoch(payload.receiptSessionEpoch) == nil {
			log.Warnf("job output receipt remains unconfirmed because its transcript manager is unavailable job_id=%v", payload.JobOutputReceipt.JobID)
			return
		}
		enqueued := a.persistAsyncForEpochWithJobOutputReceipt(
			payload.receiptSessionEpoch,
			identity.MainAgentID,
			msg,
			payload.JobOutputReceipt,
			func(err error) {
				a.notePersistenceFailure(err)
				after(err)
			},
		)
		if !enqueued {
			log.Warnf("job output receipt remains unconfirmed because its transcript write was not queued job_id=%v", payload.JobOutputReceipt.JobID)
		}
		return
	}
	if a.recoveryManager() != nil || requiresDurableMessage(msg) {
		a.persistAsync(identity.MainAgentID, msg)
	}
}

func (s *SubAgent) persistToolResultMessage(msg message.Message, key *tools.JobResultOutboxKey, description string) {
	after := jobOutputReceiptAfterPersistence(msg, key)
	if after == nil {
		s.persistMessageAsync(msg, description, nil)
		return
	}
	manager := s.recoveryManager()
	if manager == nil {
		log.Warnf("SubAgent job output receipt remains unconfirmed because its transcript manager is unavailable job_id=%v", key.JobID)
		return
	}
	persisted := func(err error) {
		if err != nil {
			s.notePersistenceFailure(err)
		}
		after(err)
	}
	if s.parent == nil {
		if err := manager.PersistMessage(s.instanceID, msg); err != nil {
			log.Warnf("SubAgent: failed to persist %s agent=%v error=%v", description, s.instanceID, err)
			persisted(err)
			return
		}
		persisted(nil)
		return
	}
	enqueued := s.parent.persistAsyncForEpochWithJobOutputReceipt(
		s.sessionEpoch,
		s.instanceID,
		msg,
		key,
		persisted,
	)
	s.notePersistenceEnqueue(enqueued)
	if !enqueued {
		log.Warnf("SubAgent job output receipt remains unconfirmed because its transcript write was not queued job_id=%v", key.JobID)
	}
}
