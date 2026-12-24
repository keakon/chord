package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func snapshotSubAgentSessionFiles(t *testing.T, dir string) map[string]struct{} {
	t.Helper()
	files := make(map[string]struct{})
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("walk session directory %q: %v", dir, err)
	}
	return files
}

func TestSubAgentDurableHistoryForRewriteRejectsCorruptTranscript(t *testing.T) {
	parent, sub := newMixedBatchTestSubAgent(t)
	record := &DurableTaskRecord{
		TaskID:           sub.taskID,
		LatestInstanceID: sub.instanceID,
		InstanceHistory:  []string{sub.instanceID},
		Attempt:          1,
	}
	parent.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: record})
	path := sub.recoveryManager().MessageLogPath(sub.instanceID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{invalid record}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	messages := []message.Message{{Role: message.RoleUser, Content: "initial task"}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	_, applied := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "context budget protection")
	if applied {
		t.Fatal("compaction rewrote a corrupt durable transcript")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatal("failed compaction changed the corrupt durable transcript")
	}
}

func configureSubAgentTestContext(t *testing.T, sub *SubAgent, contextBudget, inputBudget, compactionBudget int) string {
	t.Helper()
	provider := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{"context-test": {}},
	}, []string{"key"})
	client := llm.NewClient(provider, stubProvider{}, "context-test", 1024, "")
	sub.switchModel(client, "context-test", 0)
	sub.ctxMgr.SetTokenBudgets(contextBudget, inputBudget, compactionBudget, 0)
	return client.RunningModelRef()
}

func reportSubAgentTestUsage(t *testing.T, sub *SubAgent, modelRef string, inputTokens int) {
	t.Helper()
	if !sub.updateContextUsageForModel(modelRef, message.TokenUsage{InputTokens: inputTokens}) {
		t.Fatalf("failed to record observed context usage for %q", modelRef)
	}
}

func TestSubAgentContextBudgetBeforeFirstUsage(t *testing.T) {
	parent := newTestMainAgent(t, t.TempDir())
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Reserved = 128
	sub := newControllableTestSubAgent(t, parent, "task-1")
	sub.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "task"})
	ref := sub.llmClient.NextRequestModelRef()
	if sub.noteMissingContextUsageForModel(ref) {
		t.Fatal("missing usage without a sample must not produce an estimate")
	}
	const wantBudget = 8192 - 1024 - 128
	if current, limit := sub.GetContextStats(); current != 0 || limit != wantBudget {
		t.Fatalf("context before first usage = (%d, %d), want (0, %d)", current, limit, wantBudget)
	}
	if state := sub.GetContextUsageState(); state != ctxmgr.ContextUsageUnknown {
		t.Fatalf("initial usage state = %v, want unknown", state)
	}
}

func TestSubAgentContextLengthRecoveryCompressesAndRetriesOnce(t *testing.T) {
	t.Parallel()
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{
		{err: &llm.APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "input is too long"}},
		{resp: &message.Response{Content: "recovered", StopReason: "stop"}},
	}}
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model": {Limit: config.ModelLimit{Context: 12000, Input: 10000, Output: 1024}},
		},
	}, []string{"key"})
	client := llm.NewClient(providerCfg, provider, "model", 1024, "")

	parent, sub := newMixedBatchTestSubAgent(t)
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0.5
	// The test drives the LLM loop by hand, so give the turn its own cancellable
	// context: the join at the end must be able to abort the request the
	// SubAgent issues after a plain-text reply.
	ctx, cancel := context.WithCancel(sub.parentCtx)
	defer cancel()
	sub.turn.Ctx = ctx
	sub.llmMu.Lock()
	sub.llmClient = client
	sub.llmMu.Unlock()
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	messages := []message.Message{{Role: message.RoleUser, Content: "task"}}
	for range 14 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 420)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	sub.ctxMgr.RestoreMessages(messages)
	sub.llmRequestInFlight.Store(true)
	sub.asyncCallLLMWithFlightMarked(sub.turn)

	deadline := time.After(3 * time.Second)
	for sub.turn.SubAgentContextRecoveryCount == 0 {
		select {
		case result := <-sub.llmCh:
			sub.finishLLMRequest()
			sub.handleLLMResponse(result)
		case <-deadline:
			t.Fatal("timed out waiting for context recovery")
		}
	}
	select {
	case result := <-sub.llmCh:
		sub.finishLLMRequest()
		sub.handleLLMResponse(result)
	case <-deadline:
		t.Fatal("timed out waiting for context recovery retry")
	}

	got := sub.ctxMgr.Snapshot()
	if len(got) >= len(messages) {
		t.Fatalf("recovered message count = %d, want less than %d", len(got), len(messages))
	}
	checkpointFound := false
	archiveRef := ""
	for _, msg := range got {
		if strings.Contains(msg.Content, "SubAgent context checkpoint") {
			checkpointFound = true
			if idx := strings.Index(msg.Content, "Full pre-checkpoint history: "); idx >= 0 {
				archiveRef = strings.TrimSuffix(msg.Content[idx+len("Full pre-checkpoint history: "):], ".")
			}
			break
		}
	}
	if !checkpointFound {
		t.Fatal("context checkpoint message not found")
	}
	if archiveRef == "" || archiveRef == "unavailable" {
		t.Fatalf("context checkpoint archive ref = %q, want durable artifact path", archiveRef)
	}
	archivePath := filepath.Join(sub.sessionDir, filepath.FromSlash(archiveRef))
	archiveData, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("ReadFile(context archive): %v", err)
	}
	if !strings.Contains(string(archiveData), strings.Repeat("analysis ", 100)) {
		t.Fatal("context archive does not contain pre-checkpoint history")
	}
	if sub.turn.SubAgentContextRecoveryCount != 1 {
		t.Fatalf("context recovery count = %d, want 1", sub.turn.SubAgentContextRecoveryCount)
	}
	select {
	case evt := <-parent.eventCh:
		if evt.Type == EventAgentError {
			t.Fatalf("unexpected agent error after successful recovery: %v", evt.Payload)
		}
	default:
	}
	// "recovered" carries no coordination tool, so the SubAgent keeps going: it
	// issues one more request, the stub answers with a transport error, and the
	// client retries it with backoff. That call runs on a tracked goroutine, so
	// cancel the turn and join it before returning — otherwise it logs after
	// this test ends and races the next test's global logger swap.
	cancel()
	sub.llmWG.Wait()
}

func TestSubAgentProactiveContextCompressionRecordsReductionStats(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.taskDesc = "Preserve the task contract.\nKeep the reporting format unchanged."
	sub.ownerAgentID = "main"
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0.5
	messages := []message.Message{{Role: message.RoleUser, Content: sub.taskDesc}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	sub.ctxMgr.RestoreMessages(messages)
	estimated := estimateMessagesTokens(sub.ctxMgr, messages)
	modelRef := configureSubAgentTestContext(t, sub, 3000, 2400, 2400)
	sub.ctxMgr.RestoreMessages(messages)
	reportSubAgentTestUsage(t, sub, modelRef, estimated)
	sub.setCompactionTransient("Context checkpoint not applied: stale outcome.")

	prepared := sub.prepareContextForLLM(llmRequestInput{Messages: messages}).Messages
	if len(prepared) >= len(messages) {
		t.Fatalf("prepared message count = %d, want less than %d", len(prepared), len(messages))
	}
	if transient := sub.takeCompactionTransient(); transient != "" {
		t.Fatalf("deterministic compaction retained stale transient %q", transient)
	}
	stats := sub.GetContextReductionStats()
	if stats.Messages <= 0 || stats.TokensSaved <= 0 {
		t.Fatalf("reduction stats = %+v, want positive savings", stats)
	}
	orchestration := parent.OrchestrationStats()
	if orchestration.SubAgentCompactions != 1 || orchestration.SubAgentTokensSaved == 0 {
		t.Fatalf("orchestration stats = %+v, want one compaction with savings", orchestration)
	}
	if len(prepared) < 2 || !prepared[0].IsCompactionSummary || prepared[1].IsCompactionSummary {
		t.Fatal("proactive compression must put the checkpoint first")
	}
	if got := sub.GetContextUsageState(); got != ctxmgr.ContextUsageUnknown {
		t.Fatalf("context usage state after compaction = %v, want unknown until the next provider response", got)
	}
	preparedAgain := sub.prepareContextForLLM(llmRequestInput{Messages: prepared}).Messages
	if len(preparedAgain) != len(prepared) {
		t.Fatalf("second request preparation changed message count after compaction: %d -> %d", len(prepared), len(preparedAgain))
	}
	foundCheckpoint := false
	for _, msg := range prepared {
		if msg.IsCompactionSummary && strings.Contains(msg.Content, "Initial assignment: Preserve the task contract.") && strings.Contains(msg.Content, "Full pre-checkpoint history") {
			foundCheckpoint = true
			break
		}
	}
	if !foundCheckpoint {
		t.Fatal("proactive compression checkpoint did not preserve task contract and archive reference")
	}
	sub.cancel()
}

func TestSubAgentDeterministicCompactionDropsInitialMessageAndPutsCheckpointFirst(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	sub.taskDesc = "initial task"
	messages := []message.Message{{Role: message.RoleUser, Content: "initial task"}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	compressed, ok := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "context budget protection")
	if !ok {
		t.Fatal("deterministic compaction did not run")
	}
	if !compressed[0].IsCompactionSummary || !strings.Contains(compressed[0].Content, "Initial assignment: initial task") {
		t.Fatalf("first compacted message = %+v, want checkpoint carrying initial task", compressed[0])
	}
	for _, msg := range compressed[1:] {
		if msg.Role == message.RoleUser && msg.Content == "initial task" {
			t.Fatal("initial task survived as a raw user message after the checkpoint")
		}
	}
}

func TestRetainedCompactionResponseReceiptIDsFollowDurableRequests(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	request := &DurableAgentRequest{
		CorrelationID: "corr-live",
		SourceTaskID:  sub.taskID,
		Response:      &DurableAgentResponse{ResponseID: "response-live"},
	}
	parent.subs.mu.Lock()
	parent.subs.agentRequests = map[string]*DurableAgentRequest{request.CorrelationID: request}
	parent.subs.mu.Unlock()
	history := []message.Message{
		{Role: message.RoleUser, Mailbox: &message.MailboxMetadata{MessageID: "response-live", MessageType: string(AgentMessageTypeResponse)}},
		{Role: message.RoleUser, IsCompactionSummary: true, CompactionResponseReceiptIDs: []string{"response-old", "response-live", "response-live"}},
	}
	got := sub.retainedCompactionResponseReceiptIDs(history)
	if !reflect.DeepEqual(got, []string{"response-live"}) {
		t.Fatalf("retained response receipts = %v, want [response-live]", got)
	}
}

func TestSubAgentCompactionOmitsUnpersistedResponseReceipt(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	request := &DurableAgentRequest{
		CorrelationID: "corr-live",
		SourceTaskID:  sub.taskID,
		Response:      &DurableAgentResponse{ResponseID: "response-live"},
	}
	parent.subs.mu.Lock()
	parent.subs.agentRequests = map[string]*DurableAgentRequest{request.CorrelationID: request}
	parent.subs.mu.Unlock()

	if got := sub.retainedCompactionResponseReceiptIDs(nil); len(got) != 0 {
		t.Fatalf("receipts without durable transcript evidence = %v, want none", got)
	}
	if got := sub.retainedCompactionResponseReceiptIDs([]message.Message{{
		Role: message.RoleUser, Mailbox: &message.MailboxMetadata{
			MessageID: "response-live", MessageType: string(AgentMessageTypeResponse),
		},
	}}); !reflect.DeepEqual(got, []string{"response-live"}) {
		t.Fatalf("durable response receipts = %v, want [response-live]", got)
	}
}

func TestSubAgentCompactionSettlesReceiptAcrossMergedHistoryBeforeRestartReplay(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	const (
		oldInstanceID = "worker-prior"
		callID        = "call-job-output-prior"
	)
	key := tools.JobResultOutboxKey{
		SessionDir: sub.sessionDir,
		TaskID:     sub.taskID,
		Attempt:    1,
		JobID:      "job-output-prior",
	}
	receipt := &message.JobOutputReceipt{JobID: key.JobID, TaskID: key.TaskID, Attempt: key.Attempt}
	messages := []message.Message{
		{Role: message.RoleUser, Content: "do work"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameJobOutput}}},
		{Role: message.RoleTool, ToolCallID: callID, ToolStatus: message.ToolStatusSuccess, JobOutputReceipt: receipt},
	}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	if err := sub.recoveryManager().RewriteLog(oldInstanceID, messages); err != nil {
		t.Fatalf("RewriteLog(old instance): %v", err)
	}
	record := &DurableTaskRecord{
		TaskID:           sub.taskID,
		TaskDesc:         "do work",
		Attempt:          key.Attempt,
		LatestInstanceID: sub.instanceID,
		InstanceHistory:  []string{oldInstanceID, sub.instanceID},
		State:            string(SubAgentStateIdle),
	}
	parent.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: record})
	if err := parent.persistTaskRegistry(); err != nil {
		t.Fatalf("persist task registry: %v", err)
	}
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: key.JobID,
		AgentID:      oldInstanceID,
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	sub.ctxMgr.RestoreMessages(messages)
	compressed, applied := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "context budget protection")
	if !applied {
		t.Fatal("compaction did not run")
	}
	if keys := jobOutputReceiptKeysForMessages(sub.sessionDir, sub.taskID, compressed, true); len(keys) != 0 {
		t.Fatalf("compressed history retained receipt rows: %+v", keys)
	}
	if tools.JobResultOutboxExists(sub.sessionDir, key.JobID) {
		t.Fatal("dropped receipt from a prior instance did not settle its outbox")
	}

	if err := sub.recoveryManager().Close(); err != nil {
		t.Fatalf("close recovery manager before restart: %v", err)
	}
	restartedManager := recovery.NewRecoveryManager(sub.sessionDir)
	defer restartedManager.Close()
	restartedRecords, err := loadDurableTaskRecords(sub.sessionDir)
	if err != nil {
		t.Fatalf("load task registry after restart: %v", err)
	}
	restartedHistory, err := loadTaskHistoryMessages(restartedManager, restartedRecords[sub.taskID], nil)
	if err != nil {
		t.Fatalf("load merged task history after restart: %v", err)
	}
	receipts := jobOutputReceiptKeysForMessages(sub.sessionDir, sub.taskID, restartedHistory, true)
	outbox, err := tools.LoadJobResultOutbox(sub.sessionDir)
	if err != nil {
		t.Fatalf("LoadJobResultOutbox after restart: %v", err)
	}
	parent.replayRestoredJobResultOutbox(nil, outbox, receipts, nil)
	mailbox, err := loadSubAgentMailboxMessages(sub.sessionDir)
	if err != nil {
		t.Fatalf("load mailbox after restart replay: %v", err)
	}
	if len(mailbox) != 0 {
		t.Fatalf("restart replay created mailbox rows despite the durable compaction: %#v", mailbox)
	}
}

func TestSubAgentCompactionKeepsMergedReceiptWhenOutboxCleanupFails(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	const (
		oldInstanceID = "worker-prior"
		callID        = "call-job-output-prior"
	)
	key := tools.JobResultOutboxKey{
		SessionDir: sub.sessionDir,
		TaskID:     sub.taskID,
		Attempt:    1,
		JobID:      "job-output-prior",
	}
	messages := []message.Message{
		{Role: message.RoleUser, Content: "do work"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameJobOutput}}},
		{Role: message.RoleTool, ToolCallID: callID, ToolStatus: message.ToolStatusSuccess,
			JobOutputReceipt: &message.JobOutputReceipt{JobID: key.JobID, TaskID: key.TaskID, Attempt: key.Attempt}},
	}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	manager := sub.recoveryManager()
	if err := manager.RewriteLog(oldInstanceID, messages); err != nil {
		t.Fatalf("RewriteLog(old instance): %v", err)
	}
	parent.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: {
		TaskID:           sub.taskID,
		TaskDesc:         "do work",
		Attempt:          key.Attempt,
		LatestInstanceID: sub.instanceID,
		InstanceHistory:  []string{oldInstanceID, sub.instanceID},
		State:            string(SubAgentStateIdle),
	}})
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: key.JobID,
		AgentID:      oldInstanceID,
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	outboxPath := filepath.Join(sub.sessionDir, "subagents", "job-results", key.JobID+".json")
	if err := os.WriteFile(outboxPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("corrupt outbox fixture: %v", err)
	}
	sub.ctxMgr.RestoreMessages(messages)

	compressed, applied := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "context budget protection")
	if applied || compressed != nil {
		t.Fatalf("compaction = (%d messages, %v), want cleanup failure before durable rewrite", len(compressed), applied)
	}
	current, err := manager.LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages(current instance): %v", err)
	}
	if len(current) != 0 {
		t.Fatalf("current instance was rewritten despite receipt cleanup failure: %#v", current)
	}
	prior, err := manager.LoadMessages(oldInstanceID)
	if err != nil {
		t.Fatalf("LoadMessages(prior instance): %v", err)
	}
	if keys := jobOutputReceiptKeysForMessages(sub.sessionDir, sub.taskID, prior, true); len(keys) != 1 || keys[0] != key {
		t.Fatalf("prior receipt evidence = %+v, want %+v", keys, key)
	}
	if !tools.JobResultOutboxExists(sub.sessionDir, key.JobID) {
		t.Fatal("outbox evidence disappeared after cleanup failure")
	}
}

func TestSubAgentCompactionRewriteFailureRetainsMergedReceiptAndOutbox(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	const (
		oldInstanceID = "worker-prior"
		callID        = "call-job-output-prior"
	)
	key := tools.JobResultOutboxKey{
		SessionDir: sub.sessionDir,
		TaskID:     sub.taskID,
		Attempt:    1,
		JobID:      "job-output-prior",
	}
	messages := []message.Message{{Role: message.RoleUser, Content: "do work"}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	messages = append(messages,
		message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameJobOutput}}},
		message.Message{Role: message.RoleTool, ToolCallID: callID, ToolStatus: message.ToolStatusSuccess,
			JobOutputReceipt: &message.JobOutputReceipt{JobID: key.JobID, TaskID: key.TaskID, Attempt: key.Attempt}},
	)
	target := estimateMessagesTokens(sub.ctxMgr, messages) / 2
	candidate := ctxmgr.CompressForTarget(messages, target)
	if keys := jobOutputReceiptKeysForMessages(sub.sessionDir, sub.taskID, candidate, true); len(keys) != 1 || keys[0] != key {
		t.Fatalf("compaction candidate receipt rows = %+v, want %+v retained", keys, key)
	}
	manager := sub.recoveryManager()
	if err := manager.RewriteLog(oldInstanceID, messages); err != nil {
		t.Fatalf("RewriteLog(old instance): %v", err)
	}
	parent.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: {
		TaskID:           sub.taskID,
		TaskDesc:         "do work",
		Attempt:          key.Attempt,
		LatestInstanceID: sub.instanceID,
		InstanceHistory:  []string{oldInstanceID, sub.instanceID},
		State:            string(SubAgentStateIdle),
	}})
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: key.JobID,
		AgentID:      oldInstanceID,
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	sub.ctxMgr.RestoreMessages(messages)

	_, applied, reason := sub.compactContextForTargetWithCheckpoint(messages, target, "context budget protection", func(removed int, archiveRef string) string {
		if err := manager.Close(); err != nil {
			t.Fatalf("close recovery manager before rewrite: %v", err)
		}
		return buildSubAgentStructuredCheckpoint(sub, messages, removed, "context budget protection", archiveRef)
	})
	if applied || reason != subModelDrivenSkipRewriteFailed {
		t.Fatalf("compaction = (%v, %q), want rewrite failure", applied, reason)
	}
	if !tools.JobResultOutboxExists(sub.sessionDir, key.JobID) {
		t.Fatal("retained receipt outbox was removed before the rewritten history was published")
	}
	restartedManager := recovery.NewRecoveryManager(sub.sessionDir)
	defer restartedManager.Close()
	prior, err := restartedManager.LoadMessages(oldInstanceID)
	if err != nil {
		t.Fatalf("LoadMessages(prior instance) after rewrite failure: %v", err)
	}
	if keys := jobOutputReceiptKeysForMessages(sub.sessionDir, sub.taskID, prior, true); len(keys) != 1 || keys[0] != key {
		t.Fatalf("prior receipt evidence after rewrite failure = %+v, want %+v", keys, key)
	}
}

func TestSubAgentCompactionSeparatesFixedThresholdFromRequestSafety(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		fixedScale int
		requestPct int
		compact    bool
		observed   bool
	}{
		{"fixed threshold crossed with roomy request", 1, 400, true, true},
		{"below fixed threshold and request limit", 4, 200, false, true},
		{"request limit exceeded below fixed threshold", 4, 75, true, true},
		{"estimated usage is display-only", 2, 400, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, sub := newMixedBatchTestSubAgent(t)
			t.Cleanup(sub.cancel)
			parent.globalConfig = config.DefaultConfig()
			parent.globalConfig.Context.Compaction.Threshold = 0.5
			messages := []message.Message{{Role: message.RoleUser, Content: "task"}}
			for range 12 {
				messages = append(messages,
					message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
					message.Message{Role: message.RoleUser, Content: "continue"},
				)
			}
			sub.ctxMgr.RestoreMessages(messages)
			estimated := estimateMessagesTokens(sub.ctxMgr, messages)
			modelRef := configureSubAgentTestContext(t, sub, estimated*5, estimated*tc.requestPct/100, estimated*tc.fixedScale)
			sub.ctxMgr.RestoreMessages(messages)
			if tc.observed {
				reportSubAgentTestUsage(t, sub, modelRef, estimated)
			}
			prepared := sub.prepareContextForLLM(llmRequestInput{Messages: messages}).Messages
			if got := len(prepared) < len(messages); got != tc.compact {
				t.Fatalf("compacted = %v, want %v; messages before/after = %d/%d", got, tc.compact, len(messages), len(prepared))
			}
		})
	}
}

func TestSubAgentContextLengthRecoveryDisabledThreshold(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	mixed := &llm.MixedCandidatesContextLengthExceededError{Inner: &llm.APIError{StatusCode: 400, Code: "context_length_exceeded"}}
	if sub.recoverFromContextLength(mixed) {
		t.Fatal("disabled automatic compaction must reject mixed context-length recovery")
	}
}

func TestSubAgentContextLengthRecoveryAcceptsMixedCandidatesSignal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"mixed candidates", &llm.MixedCandidatesContextLengthExceededError{Inner: &llm.APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "input is too long"}}},
		{"explicit context length exceeded", &llm.APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "input is too long"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{Content: "recovered", StopReason: "stop"}}}}
			providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
				Type: config.ProviderTypeChatCompletions,
				Models: map[string]config.ModelConfig{
					"model": {Limit: config.ModelLimit{Context: 12000, Input: 10000, Output: 1024}},
				},
			}, []string{"key"})
			client := llm.NewClient(providerCfg, provider, "model", 1024, "")
			parent, sub := newMixedBatchTestSubAgent(t)
			t.Cleanup(sub.cancel)
			parent.globalConfig = config.DefaultConfig()
			parent.globalConfig.Context.Compaction.Threshold = 0.5
			ctx, cancel := context.WithCancel(sub.parentCtx)
			defer cancel()
			sub.turn.Ctx = ctx
			sub.llmMu.Lock()
			sub.llmClient = client
			sub.llmMu.Unlock()
			messages := []message.Message{{Role: message.RoleUser, Content: "task"}}
			for i := range 10 {
				callID := "call-" + string(rune('a'+i))
				messages = append(messages,
					message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: "Read"}}},
					message.Message{Role: message.RoleTool, ToolCallID: callID, Content: strings.Repeat("output ", 600)},
				)
			}
			sub.ctxMgr.RestoreMessages(messages)
			if !sub.recoverFromContextLength(tc.err) {
				t.Fatalf("recoverFromContextLength(%T) = false, want true", tc.err)
			}
			if sub.turn.SubAgentContextRecoveryCount != 1 {
				t.Fatalf("context recovery count = %d, want 1", sub.turn.SubAgentContextRecoveryCount)
			}
			result := waitForSubAgentLLMResult(t, sub, 2*time.Second)
			if result == nil || result.err != nil || result.resp == nil || result.resp.Content != "recovered" {
				t.Fatalf("recovery continuation = %+v, want successful recovered response", result)
			}
			got := sub.ctxMgr.Snapshot()
			if len(got) >= len(messages) {
				t.Fatalf("recovered message count = %d, want less than %d", len(got), len(messages))
			}
			if len(got) == 0 || !got[0].IsCompactionSummary {
				t.Fatalf("recovered first message = %+v, want compaction checkpoint", got[:min(1, len(got))])
			}
			if _, dropped := message.RepairOrphanToolResults(got); dropped != 0 {
				t.Fatalf("context recovery left %d orphan tool results", dropped)
			}
			seen, _ := provider.snapshot()
			if len(seen) != 1 {
				t.Fatalf("recovery continuation requests = %d, want 1", len(seen))
			}
			if _, dropped := message.RepairOrphanToolResults(seen[0]); dropped != 0 {
				t.Fatalf("recovery continuation request left %d orphan tool results", dropped)
			}
		})
	}
}

func TestSubAgentContextLengthRecoveryIgnoresOrdinary400(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0.5
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	before := sub.ctxMgr.Snapshot()
	if sub.recoverFromContextLength(&llm.APIError{StatusCode: 400, Message: "invalid request"}) {
		t.Fatal("ordinary 400 must be ignored by context-length recovery")
	}
	if sub.turn.SubAgentContextRecoveryCount != 0 {
		t.Fatalf("context recovery count = %d, want 0", sub.turn.SubAgentContextRecoveryCount)
	}
	if !reflect.DeepEqual(sub.ctxMgr.Snapshot(), before) {
		t.Fatal("ordinary 400 changed the in-memory transcript")
	}
}

func TestSubAgentTimeoutRecordsMissingUsageBeforeTransportRecovery(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	sub.parent.globalConfig = config.DefaultConfig()
	ctx, cancel := context.WithCancel(sub.parentCtx)
	sub.turn.Ctx = ctx
	messages := []message.Message{{Role: message.RoleUser, Content: strings.Repeat("task ", 200)}}
	sub.ctxMgr.RestoreMessages(messages)
	modelRef := configureSubAgentTestContext(t, sub, 12000, 10000, 10000)
	sub.ctxMgr.RestoreMessages(messages)
	reportSubAgentTestUsage(t, sub, modelRef, 1000)
	sub.ctxMgr.Append(message.Message{Role: message.RoleTool, Content: strings.Repeat("result ", 200)})

	sub.handleLLMResponse(&llmResult{
		turnID:                  sub.turn.ID,
		modelRef:                modelRef,
		requestTimedOut:         true,
		requestTimedOutModelRef: modelRef,
		err:                     context.DeadlineExceeded,
	})
	if got := sub.GetContextUsageState(); got != ctxmgr.ContextUsageEstimated {
		t.Fatalf("context usage state after timeout = %v, want estimated before terminal recovery", got)
	}

	cancel()
	sub.llmWG.Wait()
}

func TestSubAgentContextLengthRecoveryIsBounded(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	sub.turn.SubAgentContextRecoveryCount = 1
	err := &llm.MixedCandidatesContextLengthExceededError{Inner: &llm.APIError{StatusCode: 400, Code: "context_length_exceeded"}}
	if sub.recoverFromContextLength(err) {
		t.Fatal("second context recovery attempt should be rejected")
	}
	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, err: err})
	select {
	case evt := <-parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event type = %q, want %q", evt.Type, EventAgentError)
		}
	default:
		t.Fatal("bounded context recovery did not report AgentError")
	}
	if sub.turn.SubAgentIdleNudgeCount != 0 {
		t.Fatalf("idle nudge count = %d, want 0 for context-length error", sub.turn.SubAgentIdleNudgeCount)
	}
}

func TestSubAgentCompactionClearsClientInputBaseline(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		messages    []message.Message
		run         func(t *testing.T, sub *SubAgent, messages []message.Message) bool
		wantApplied bool
	}{
		{
			name:     "applied deterministic compaction",
			messages: workerCompactionHistory(),
			run: func(t *testing.T, sub *SubAgent, messages []message.Message) bool {
				compressed, ok := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "provider rejected an oversized request")
				if !ok || len(compressed) >= len(messages) {
					t.Fatalf("deterministic compaction = (%d messages, %v), want applied", len(compressed), ok)
				}
				return true
			},
			wantApplied: true,
		},
		{
			name:     "applied model-driven compaction",
			messages: workerCompactionHistory(),
			run: func(t *testing.T, sub *SubAgent, messages []message.Message) bool {
				raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
				callID := armWorkerCompactCall(t, sub, raw)
				acceptSubCompactContextAtOpenBatch(sub, callID, raw)
				if sub.turn.PendingModelDrivenCompaction == nil {
					t.Fatal("compact_context call must arm pending model-driven compaction")
				}
				sub.turn.PendingToolCalls.Store(0)
				sub.consumePendingModelDrivenCompaction()
				snapshot := sub.ctxMgr.Snapshot()
				if len(snapshot) >= len(messages)+2 || !snapshot[0].IsCompactionSummary || snapshot[0].CompactionSummaryMode != message.CompactionSummaryModeModelDriven {
					t.Fatalf("model-driven compaction did not apply: before=%d after=%d first=%+v", len(messages)+2, len(snapshot), snapshot[0])
				}
				return true
			},
			wantApplied: true,
		},
		{
			name: "skipped short history",
			messages: []message.Message{
				{Role: message.RoleUser, Content: "short task"},
				{Role: message.RoleAssistant, Content: "short reply"},
			},
			run: func(t *testing.T, sub *SubAgent, messages []message.Message) bool {
				compressed, ok := sub.compactContextForTarget(messages, 100, "context budget protection")
				if ok || compressed != nil {
					t.Fatalf("compaction = (%d messages, %v), want skipped for short history", len(compressed), ok)
				}
				return false
			},
		},
		{
			name:     "missing recovery manager",
			messages: workerCompactionHistory(),
			run: func(t *testing.T, sub *SubAgent, messages []message.Message) bool {
				manager := sub.parent.recoveryManager()
				if manager == nil {
					t.Fatal("test setup must have a parent recovery manager for durable snapshots")
				}
				persistedBefore, err := manager.LoadMessages(sub.instanceID)
				if err != nil {
					t.Fatalf("load persisted messages before compaction: %v", err)
				}
				sessionFilesBefore := snapshotSubAgentSessionFiles(t, sub.sessionDir)
				sub.sessionEpoch = recoveryEpochNone
				if sub.recoveryManager() != nil {
					t.Fatal("test setup must resolve no recovery manager")
				}
				pendingSkill := &message.Message{Role: message.RoleUser, Content: "pending skill discovery", SkillDiscovery: &message.SkillDiscoveryRecord{ID: "pending-skill"}}
				sub.skillPublisher.candidate = pendingSkill
				sub.skillPublisher.waiting = true
				sub.skillPublisher.manager = manager
				pendingDirectory := &message.Message{Role: message.RoleUser, Kind: message.KindDirectoryInstructions, Content: "pending directory instructions"}
				directoryPrep := &directoryInstructionPreparation{
					binding:   directoryInstructionBinding{SessionEpoch: sub.parent.sessionEpoch, AgentID: sub.instanceID},
					candidate: pendingDirectory,
				}
				sub.directoryPreparation = directoryPrep
				sub.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 321})
				before := sub.ctxMgr.Snapshot()
				target := estimateMessagesTokens(sub.ctxMgr, messages) / 2
				compressed, applied, reason := sub.compactContextForTargetWithCheckpoint(messages, target, "context budget protection", nil)
				if applied || compressed != nil || reason != subModelDrivenSkipRewriteFailed {
					t.Fatalf("compaction = (%d messages, %v, %q), want rewrite failure with no recovery manager", len(compressed), applied, reason)
				}
				if !reflect.DeepEqual(sub.ctxMgr.Snapshot(), before) {
					t.Fatal("compaction without a recovery manager changed the in-memory transcript")
				}
				if got := sub.ctxMgr.LastInputTokens(); got != 321 {
					t.Fatalf("LastInputTokens() = %d, want preserved 321", got)
				}
				persistedAfter, err := manager.LoadMessages(sub.instanceID)
				if err != nil {
					t.Fatalf("load persisted messages after compaction: %v", err)
				}
				if !reflect.DeepEqual(persistedAfter, persistedBefore) {
					t.Fatal("compaction without a recovery manager changed persisted history")
				}
				if sessionFilesAfter := snapshotSubAgentSessionFiles(t, sub.sessionDir); !reflect.DeepEqual(sessionFilesAfter, sessionFilesBefore) {
					t.Fatalf("compaction without a recovery manager changed session artifacts: before=%v after=%v", sessionFilesBefore, sessionFilesAfter)
				}
				if sub.skillPublisher.candidate != pendingSkill || !sub.skillPublisher.waiting || sub.skillPublisher.manager != manager {
					t.Fatal("compaction without a recovery manager consumed pending skill discovery state")
				}
				if sub.directoryPreparation != directoryPrep || directoryPrep.adopted || directoryPrep.candidate != pendingDirectory {
					t.Fatal("compaction without a recovery manager consumed pending directory instruction state")
				}
				return false
			},
		},
		{
			name:     "failed durable rewrite",
			messages: workerCompactionHistory(),
			run: func(t *testing.T, sub *SubAgent, messages []message.Message) bool {
				manager := sub.recoveryManager()
				if manager == nil {
					t.Fatal("missing durable recovery manager")
				}
				target := estimateMessagesTokens(sub.ctxMgr, messages) * 2 / 3
				compressed, applied, reason := sub.compactContextForTargetWithCheckpoint(messages, target, "context budget protection", func(removed int, archiveRef string) string {
					if err := manager.Close(); err != nil {
						t.Fatalf("close recovery manager: %v", err)
					}
					return buildSubAgentStructuredCheckpoint(sub, messages, removed, "context budget protection", archiveRef)
				})
				if applied || compressed != nil || reason != subModelDrivenSkipRewriteFailed {
					t.Fatalf("compaction = (%#v, %v, %q), want rewrite failure", compressed, applied, reason)
				}
				return false
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent, sub := newMixedBatchTestSubAgent(t)
			parent.modelDrivenCompactionEnabled.Store(true)
			sub.compactContextRegistered = true
			sub.taskDesc = "preserve the delegated task"
			sub.ownerAgentID = "main"
			provider := &countingCompactionProvider{responses: []*message.Response{
				{Content: "primed", StopReason: "stop", Usage: &message.TokenUsage{InputTokens: 900, OutputTokens: 1}},
				{Content: "after compaction", StopReason: "stop"},
			}}
			providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
				Type: config.ProviderTypeChatCompletions,
				Models: map[string]config.ModelConfig{
					"context-test": {Limit: config.ModelLimit{Context: 1000, Output: 256}},
				},
			}, []string{"key"})
			client := llm.NewClient(providerCfg, provider, "context-test", 256, "")
			t.Cleanup(client.Close)
			sub.llmMu.Lock()
			sub.llmClient = client
			sub.llmMu.Unlock()
			sub.ctxMgr.SetTokenBudgets(1000, 1000, 1000, 0)
			sub.ctxMgr.RestoreMessages(tc.messages)

			send := func() (*message.Response, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				return client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "next"}}, nil, nil)
			}
			if resp, err := send(); err != nil || resp.Content != "primed" {
				t.Fatalf("prime CompleteStream = (%v, %v), want primed", resp, err)
			}
			if _, err := send(); !llm.IsAllAttemptedCandidatesContextLengthExceeded(err) {
				t.Fatalf("pre-compaction CompleteStream error = %v, want local context-window rejection", err)
			}
			if provider.calls != 1 {
				t.Fatalf("provider calls before compaction = %d, want 1", provider.calls)
			}

			applied := tc.run(t, sub, tc.messages)
			if applied != tc.wantApplied {
				t.Fatalf("compaction applied = %v, want %v", applied, tc.wantApplied)
			}
			if !tc.wantApplied {
				if len(provider.invalidations) != 0 {
					t.Fatalf("routing invalidations = %#v, want none for not-applied compaction", provider.invalidations)
				}
				if _, err := send(); !llm.IsAllAttemptedCandidatesContextLengthExceeded(err) {
					t.Fatalf("post-compaction CompleteStream error = %v, want preserved local context-window rejection", err)
				}
				if provider.calls != 1 {
					t.Fatalf("provider calls after not-applied compaction = %d, want 1", provider.calls)
				}
				return
			}
			if len(provider.invalidations) != 1 || provider.invalidations[0] != "context_compacted" {
				t.Fatalf("routing invalidations = %#v, want [context_compacted]", provider.invalidations)
			}
			resp, err := send()
			if err != nil {
				t.Fatalf("CompleteStream after compaction: %v", err)
			}
			if resp.Content != "after compaction" || provider.calls != 2 {
				t.Fatalf("post-compaction response = (%q, calls=%d), want (after compaction, 2)", resp.Content, provider.calls)
			}
		})
	}
}

func TestSubAgentRejectsExcessiveToolCalls(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	calls := make([]message.ToolCall, maxToolCallsPerResponse+1)
	for i := range calls {
		calls[i] = message.ToolCall{ID: fmt.Sprintf("call-%d", i), Name: "Read", Args: json.RawMessage(`{"path":"README.md"}`)}
	}
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp:   &message.Response{ToolCalls: calls, StopReason: "tool_use"},
	})
	select {
	case evt := <-parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event type = %q, want %q", evt.Type, EventAgentError)
		}
	case <-time.After(time.Second):
		t.Fatal("oversized SubAgent response did not report an error")
	}
	if got := len(sub.ctxMgr.Snapshot()); got != 0 {
		t.Fatalf("persisted messages = %d, want 0 for rejected response", got)
	}
}
