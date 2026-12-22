package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func consumedMainBackgroundResultRow(jobID, content string) message.Message {
	return message.Message{
		Role:    message.RoleUser,
		Kind:    message.KindBackgroundResult,
		Content: "[Background job " + jobID + " finished]\nStatus: completed\n" + content,
		Mailbox: &message.MailboxMetadata{
			MessageID:   tools.JobResultMessageID(jobID),
			AgentID:     "main-1",
			Kind:        string(SubAgentMailboxKindBackgroundResult),
			MessageType: string(AgentMessageTypeNotice),
		},
	}
}

func consumedSubBackgroundResultRow(taskID string, attempt uint64, jobID, content string) message.Message {
	return message.Message{
		Role:    message.RoleUser,
		Kind:    message.KindBackgroundResult,
		Content: "[Background job " + jobID + " finished]\nStatus: completed\n" + content,
		Mailbox: &message.MailboxMetadata{
			MessageID:     tools.JobResultMessageID(jobID),
			AgentID:       "worker-1",
			TaskID:        taskID,
			Kind:          string(SubAgentMailboxKindBackgroundResult),
			MessageType:   string(AgentMessageTypeNotice),
			SourceTaskID:  taskID,
			SourceAttempt: attempt,
		},
	}
}

func jobOutputReceiptRow(callID, jobID, taskID string, attempt uint64) message.Message {
	return message.Message{
		Role:             message.RoleTool,
		ToolCallID:       callID,
		ToolStatus:       string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{JobID: jobID, TaskID: taskID, Attempt: attempt},
	}
}

func TestApplyCompactionDropsConsumedBackgroundResultFromTailAndAcksMailbox(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "compaction-consumed-background-tail")
	const (
		jobID       = "job-consumed-tail-1"
		tailContent = "TAIL_BACKGROUND_PAYLOAD_c41e"
		mailSummary = "build result already read through job_output"
	)
	messageID := tools.JobResultMessageID(jobID)
	persistCompactionMailboxRestoreSession(t, sessionDir,
		[]message.Message{
			{Role: message.RoleUser, Content: "run the tests"},
			{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-job-consumed-tail", Name: tools.NameJobOutput}}},
			jobOutputReceiptRow("call-job-consumed-tail", jobID, "", 0),
			{Role: message.RoleAssistant, Content: "Read the job result"},
			consumedMainBackgroundResultRow(jobID, tailContent),
			{Role: message.RoleUser, Content: "keep this tail request"},
		},
		[]SubAgentMailboxMessage{backgroundResultMailboxMessage(messageID, mailSummary)},
	)

	first := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := first.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if queued := mailboxQueuedIDs(first); len(queued) != 0 {
		t.Fatalf("first restore queued %v, want none", queued)
	}
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      "main-1",
		SessionDir:   sessionDir,
		Status:       "completed",
		Message:      mailSummary,
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}

	mustApplyCompactionDraft(t, first, compactionTestDraft(first, sessionDir, 4))

	snapshot := first.ctxMgr.Snapshot()
	if len(snapshot) != 2 || !snapshot[0].IsCompactionSummary || snapshot[1].Content != "keep this tail request" {
		t.Fatalf("snapshot after apply = %+v, want checkpoint plus preserved tail request", snapshot)
	}
	for _, msg := range snapshot {
		if msg.Kind == message.KindBackgroundResult || strings.Contains(msg.Content, tailContent) {
			t.Fatalf("consumed background result survived compaction: %+v", msg)
		}
	}
	if !first.isSubAgentMailboxConsumed(messageID) {
		t.Fatal("consumed background result mailbox was not marked consumed")
	}
	acks, err := loadSubAgentMailboxAcks(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	if ack, ok := acks[messageID]; !ok || ack.Outcome != mailboxAckOutcomeConsumed {
		t.Fatalf("durable acks for %q = %+v, want a consumed ack", messageID, acks[messageID])
	}
	if tools.JobResultOutboxExists(sessionDir, jobID) {
		t.Fatal("dropped job_output receipt did not settle its durable outbox")
	}

	second := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := second.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("second RestoreSessionAtStartup: %v", err)
	}
	if queued := mailboxQueuedIDs(second); len(queued) != 0 {
		t.Fatalf("crash-2 restore queued %v, want none", queued)
	}
	for _, msg := range second.ctxMgr.Snapshot() {
		if msg.Kind == message.KindBackgroundResult || strings.Contains(msg.Content, tailContent) {
			t.Fatalf("restored snapshot re-delivered consumed background result: %+v", msg)
		}
	}
}

func TestProduceCompactionDraftFiltersConsumedBackgroundResultsFromSummaryInput(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.globalConfig.Context.Compaction.Profile = config.CompactionProfileArchival
	a.SetProviderModelRef("sample/compact-model")
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: "stub",
		Models: map[string]config.ModelConfig{
			"compact-model": {Limit: config.ModelLimit{Context: 16384, Output: 2048}},
		},
	}, []string{"test-key"})
	provider := &countingCompactionProvider{response: &message.Response{Content: validCompactionSummaryForTest("history-1.md")}}
	client := llm.NewClient(providerCfg, provider, "compact-model", 2048, "")
	a.llmClient = client

	const (
		jobHead         = "job-auto-head-consumed"
		jobTail         = "job-auto-tail-consumed"
		headMarker      = "HEAD_BACKGROUND_PAYLOAD_7f3a"
		tailMarker      = "TAIL_BACKGROUND_PAYLOAD_9c2e"
		normalHeadText  = "HEAD_NORMAL_MARKER_1b2c"
		normalTailText  = "TAIL_NORMAL_MARKER_4d5e continue the task"
		compactionSplit = 6
	)
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "Investigate the flaky test"},
		{Role: message.RoleAssistant, Content: normalHeadText + " checking the suite"},
		jobOutputReceiptRow("call-job-auto-head", jobHead, "", 0),
		consumedMainBackgroundResultRow(jobHead, headMarker),
		jobOutputReceiptRow("call-job-auto-tail", jobTail, "", 0),
		{Role: message.RoleAssistant, Content: "Noted the head result"},
		consumedMainBackgroundResultRow(jobTail, tailMarker),
		{Role: message.RoleUser, Content: normalTailText},
	}
	draft, err := a.produceCompactionDraftAsync(t.Context(), a.testCompactionInput(snapshot, false, 1, compactionTarget{sessionEpoch: a.sessionEpoch}, compactionSplit, compactionProfileArchival, "", nil, a.captureCompactionArchiveMeta()))
	if err != nil {
		t.Fatalf("produceCompactionDraftAsync: %v", err)
	}
	if draft.Skip {
		t.Fatalf("draft skipped: %+v", draft)
	}
	if provider.calls != 1 || len(provider.prompts) != 1 {
		t.Fatalf("provider calls = %d prompts = %d, want one summarization request", provider.calls, len(provider.prompts))
	}
	prompt := provider.prompts[0]
	for _, marker := range []string{headMarker, tailMarker} {
		if strings.Contains(prompt, marker) {
			t.Fatalf("summarization prompt retained consumed background result %q:\n%s", marker, prompt)
		}
	}
	for _, want := range []string{normalHeadText, normalTailText} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("summarization prompt missing visible content %q:\n%s", want, prompt)
		}
	}
	if len(draft.SourceRefs) != compactionSplit {
		t.Fatalf("draft provenance refs = %d, want %d raw prefix rows", len(draft.SourceRefs), compactionSplit)
	}
	if err := validateCheckpointSourceRefs(draft.SourceRefs, snapshot[:compactionSplit]); err != nil {
		t.Fatalf("refs do not validate against raw prefix: %v", err)
	}
}

func TestModelDrivenDraftPreflightExcludesConsumedBackgroundResultFromTail(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	const (
		jobID     = "job-model-driven-tail-consumed"
		marker    = "MODEL_DRIVEN_TAIL_BACKGROUND_PAYLOAD_a81d"
		headSplit = 6
	)
	headChunk := strings.Repeat("analysis of the refactor ", 1200)
	backgroundTail := consumedMainBackgroundResultRow(jobID, marker+" "+strings.Repeat("consumed payload ", 25000))
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "start the refactor"},
		{Role: message.RoleAssistant, Content: headChunk},
		jobOutputReceiptRow("call-job-model-driven-tail", jobID, "", 0),
		{Role: message.RoleAssistant, Content: headChunk},
		{Role: message.RoleUser, Content: "continue the refactor"},
		{Role: message.RoleAssistant, Content: headChunk},
		backgroundTail,
	}
	bundle := modelDrivenBarrierSnapshot{
		snapshot:                    snapshot,
		maxTokens:                   a.ctxMgr.GetMaxTokens(),
		sessionDir:                  a.sessionDir,
		prepareReducedRequest:       func(messages []message.Message) []message.Message { return messages },
		fixedRequestTokens:          1000,
		postResetFixedRequestTokens: 4000,
		archiveMeta:                 a.captureCompactionArchiveMeta(),
	}
	req := &modelDrivenCheckpointRequest{
		ToolCallID: "call-cc-tail-bg",
		Args: tools.CompactContextArgs{
			ActiveObjective: "finish the refactor",
			NextStep:        "continue",
		},
	}

	draft, err := a.produceModelDrivenDraftAsync(t.Context(), bundle, 1, compactionTarget{sessionEpoch: a.sessionEpoch}, headSplit, req)
	if err != nil {
		t.Fatalf("produceModelDrivenDraftAsync: %v", err)
	}
	if draft.Skip {
		t.Fatalf("consumed background result tail tripped the low-gain gate: %+v", draft)
	}
	if draft.ModelDrivenPreflight == nil || draft.ModelDrivenPreflight.SavedTokens < modelDrivenLowGainMinTokens {
		t.Fatalf("draft preflight = %+v, want savings above %d", draft.ModelDrivenPreflight, modelDrivenLowGainMinTokens)
	}
	for _, msg := range draft.NewMessages {
		if strings.Contains(msg.Content, marker) {
			t.Fatalf("model-driven draft retained consumed background result: %+v", msg)
		}
	}
	if len(draft.SourceRefs) != headSplit {
		t.Fatalf("draft provenance refs = %d, want %d raw prefix rows", len(draft.SourceRefs), headSplit)
	}
	if err := validateCheckpointSourceRefs(draft.SourceRefs, snapshot[:headSplit]); err != nil {
		t.Fatalf("refs do not validate against raw prefix: %v", err)
	}
}

func TestSubAgentCompactionFiltersConsumedBackgroundResultAndArchivesRawHistory(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0.5

	const (
		jobID  = "job-sub-consumed-auto"
		marker = "SUB_BACKGROUND_PAYLOAD_5e17"
		callID = "call-job-sub-consumed-auto"
	)
	key := tools.JobResultOutboxKey{
		SessionDir: sub.sessionDir,
		TaskID:     sub.taskID,
		Attempt:    1,
		JobID:      jobID,
	}
	messages := []message.Message{
		{Role: message.RoleUser, Content: "refactor the parser"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameJobOutput}}},
		jobOutputReceiptRow(callID, jobID, sub.taskID, key.Attempt),
	}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	messages = append(messages, consumedSubBackgroundResultRow(sub.taskID, key.Attempt, jobID, marker))
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      sub.instanceID,
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	sub.ctxMgr.RestoreMessages(messages)
	if err := sub.recoveryManager().RewriteLog(sub.instanceID, messages); err != nil {
		t.Fatalf("RewriteLog(initial messages): %v", err)
	}

	compressed, applied := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "context budget protection")
	if !applied {
		t.Fatal("deterministic SubAgent compaction did not run")
	}
	if len(compressed) >= len(messages) {
		t.Fatalf("compressed history = %d messages, want fewer than %d", len(compressed), len(messages))
	}
	for _, msg := range compressed {
		if msg.Kind == message.KindBackgroundResult || strings.Contains(msg.Content, marker) {
			t.Fatalf("consumed background result survived SubAgent compaction: %+v", msg)
		}
	}
	persisted, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	for _, msg := range persisted {
		if msg.Kind == message.KindBackgroundResult || strings.Contains(msg.Content, marker) {
			t.Fatalf("consumed background result survived durable SubAgent rewrite: %+v", msg)
		}
	}
	if tools.JobResultOutboxExists(sub.sessionDir, jobID) {
		t.Fatal("dropped SubAgent receipt did not settle its durable outbox")
	}
	archiveRef := checkpointArchiveRefFromContent(t, compressed[0].Content)
	archived, err := os.ReadFile(filepath.Join(sub.sessionDir, filepath.FromSlash(archiveRef)))
	if err != nil {
		t.Fatalf("ReadFile(context archive): %v", err)
	}
	if !strings.Contains(string(archived), marker) {
		t.Fatal("raw SubAgent context archive lost the pre-compaction background result")
	}
}

func TestSubAgentModelDrivenCheckpointFiltersConsumedBackgroundResult(t *testing.T) {
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	sub.taskDesc = "preserve the delegated task"
	sub.ownerAgentID = "main"

	const (
		jobID  = "job-sub-consumed-model"
		marker = "SUB_MODEL_BACKGROUND_PAYLOAD_c6d3"
	)
	messages := workerCompactionHistory()
	messages = append([]message.Message{
		messages[0],
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-job-sub-model", Name: tools.NameJobOutput}}},
		jobOutputReceiptRow("call-job-sub-model", jobID, sub.taskID, 1),
	}, messages[1:]...)
	messages = append(messages, consumedSubBackgroundResultRow(sub.taskID, 1, jobID, marker))
	sub.ctxMgr.RestoreMessages(messages)

	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	acceptSubCompactContextAtOpenBatch(sub, callID, raw)
	sub.turn.PendingToolCalls.Store(0)
	sub.consumePendingModelDrivenCompaction()

	snapshot := sub.ctxMgr.Snapshot()
	if len(snapshot) == 0 || !snapshot[0].IsCompactionSummary || snapshot[0].CompactionSummaryMode != message.CompactionSummaryModeModelDriven {
		t.Fatalf("model-driven SubAgent checkpoint was not applied: %+v", snapshot)
	}
	for _, msg := range snapshot {
		if msg.Kind == message.KindBackgroundResult || strings.Contains(msg.Content, marker) {
			t.Fatalf("consumed background result survived model-driven SubAgent checkpoint: %+v", msg)
		}
	}
	persisted, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	for _, msg := range persisted {
		if msg.Kind == message.KindBackgroundResult || strings.Contains(msg.Content, marker) {
			t.Fatalf("consumed background result survived durable model-driven rewrite: %+v", msg)
		}
	}
	archiveRef := checkpointArchiveRefFromContent(t, snapshot[0].Content)
	archived, err := os.ReadFile(filepath.Join(sub.sessionDir, filepath.FromSlash(archiveRef)))
	if err != nil {
		t.Fatalf("ReadFile(context archive): %v", err)
	}
	if !strings.Contains(string(archived), marker) {
		t.Fatal("raw model-driven SubAgent archive lost the pre-checkpoint background result")
	}
}

func TestModelDrivenDuplicateCheckIgnoresConsumedBackgroundResultProgress(t *testing.T) {
	const jobID = "job-duplicate-consumed-bg"
	runtime := modelDrivenRuntimeInputFingerprint(modelDrivenRuntimeInput{})
	args := tools.CompactContextArgs{ActiveObjective: "finish the refactor", NextStep: "verify"}
	req := &modelDrivenCheckpointRequest{
		Args:            args,
		ArgsFingerprint: modelDrivenArgsFingerprint(args),
	}
	prefix := []message.Message{
		{Role: message.RoleUser, Content: "work before checkpoint"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-dup-bg", Name: tools.NameJobOutput}}},
		jobOutputReceiptRow("call-dup-bg", jobID, "", 0),
		{Role: message.RoleUser, Content: "checkpoint", IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven},
	}
	bundle := modelDrivenBarrierSnapshot{
		snapshot:                             append(append([]message.Message(nil), prefix...), consumedMainBackgroundResultRow(jobID, "already consumed")),
		runtimeStateFingerprint:              runtime,
		lastModelDrivenCheckpointFingerprint: modelDrivenCheckpointFingerprint(req.ArgsFingerprint, runtime),
	}
	if _, skipReason, skip := (&MainAgent{}).modelDrivenCheckpointSkipVerdict(bundle, req); !skip || skipReason != modelDrivenSkipReasonDuplicate {
		t.Fatalf("consumed background result after the checkpoint must not count as progress: skip_reason=%q skip=%v", skipReason, skip)
	}

	fresh := bundle
	fresh.snapshot = append(append([]message.Message(nil), prefix...), consumedMainBackgroundResultRow("job-fresh-bg", "not consumed yet"))
	if _, skipReason, skip := (&MainAgent{}).modelDrivenCheckpointSkipVerdict(fresh, req); skip || skipReason == modelDrivenSkipReasonDuplicate {
		t.Fatalf("unconsumed background result must still count as progress: skip_reason=%q skip=%v", skipReason, skip)
	}
}

func checkpointArchiveRefFromContent(t *testing.T, content string) string {
	t.Helper()
	_, rest, ok := strings.Cut(content, "Full pre-checkpoint history: ")
	if !ok {
		t.Fatalf("checkpoint missing archive reference:\n%s", content)
	}
	line, _, _ := strings.Cut(rest, "\n")
	ref := strings.TrimSuffix(strings.TrimSpace(line), ".")
	if ref == "" || ref == "unavailable" {
		t.Fatalf("checkpoint archive reference = %q", ref)
	}
	return ref
}
