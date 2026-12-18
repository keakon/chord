package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// setCompletionRepairCount lets a test start from an already spent budget.
func (s *SubAgent) setCompletionRepairCount(count int) {
	s.completionRecoveryMu.Lock()
	s.completionRepairCount = count
	s.completionRecoveryMu.Unlock()
}

func newCompletionRecoveryTestSubAgent(t *testing.T) (*MainAgent, *SubAgent) {
	t.Helper()
	parent := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, parent, "task-complete-recovery")
	sub.newTurn()
	prepareSubRequestDirectoryFixture(t, sub)
	installContractFollowUpLLM(t, sub)
	t.Cleanup(func() {
		parent.signalStopping()
		sub.cancel()
		sub.llmWG.Wait()
		sub.llmClient.Close()
	})
	return parent, sub
}

func invalidCompleteResponse(t *testing.T, sub *SubAgent, callID string) *llmResult {
	t.Helper()
	return &llmResult{turnID: sub.turn.ID, resp: &message.Response{ToolCalls: convertCalls([]messageToolCall{
		mustJSONToolCall(t, callID, tools.NameComplete, map[string]any{"summary": "   "}),
	})}}
}

func rejectionSnapshotBody(t *testing.T, sub *SubAgent) string {
	t.Helper()
	rejection := sub.completionRejectionSnapshot()
	if rejection == nil {
		t.Fatal("missing completion rejection context")
	}
	abs, err := tools.ResolveSessionArtifactPath(sub.sessionDir, rejection.Ref.RelPath)
	if err != nil {
		t.Fatalf("ResolveSessionArtifactPath: %v", err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("read rejection snapshot: %v", err)
	}
	return string(data)
}

func TestCompletionRepairBudgetSurvivesNewTurn(t *testing.T) {
	t.Parallel()
	_, sub := newCompletionRecoveryTestSubAgent(t)

	sub.handleLLMResponse(invalidCompleteResponse(t, sub, "call-1"))
	assertNoAgentEvent(t, sub.parent.eventCh)
	if got := sub.completionRepairCountSnapshot(); got != 1 {
		t.Fatalf("repair count = %d, want 1", got)
	}
	rejection := sub.completionRejectionSnapshot()
	if rejection == nil {
		t.Fatal("missing rejection snapshot after the rejected Complete")
	}

	// The budget belongs to the task attempt, not the turn: opening a new turn
	// (which cancels the in-flight correction request) keeps both the count and
	// the snapshot the next turn needs for its failure report.
	sub.newTurn()
	if got := sub.completionRepairCountSnapshot(); got != 1 {
		t.Fatalf("repair count after new turn = %d, want 1", got)
	}
	afterTurn := sub.completionRejectionSnapshot()
	if afterTurn == nil || afterTurn.Ref.SHA256 != rejection.Ref.SHA256 {
		t.Fatalf("rejection after new turn = %#v, want %#v", afterTurn, rejection)
	}
}

func TestCompletionRepairBudgetRehydratesAndResetsOnNewAttempt(t *testing.T) {
	t.Parallel()
	newRecord := func(t *testing.T, a *MainAgent, state SubAgentState) (*DurableTaskRecord, tools.ArtifactRef) {
		t.Helper()
		body := buildCompletionRejectionSnapshot("task-rehydrate", "worker-old", 1, "call-1", "summary is required", `{"summary":""}`, true)
		id, relPath, size, digest, err := persistSubAgentArtifact(a.sessionDir, "worker-old", "rejection-rehydrate", completionRejectionArtifactType, "Rejected Complete submission (not accepted)", body)
		if err != nil {
			t.Fatalf("persistSubAgentArtifact: %v", err)
		}
		ref := tools.ArtifactRef{
			ID: id, Type: completionRejectionArtifactType, RelPath: relPath, Path: relPath,
			Description: "Complete rejected (accepted=false): summary is required",
			SizeBytes:   size, SHA256: digest,
		}
		return &DurableTaskRecord{
			TaskID:                  "task-rehydrate",
			AgentDefName:            "worker",
			TaskDesc:                "recovery work",
			State:                   string(state),
			ResumePolicy:            taskResumePolicyNotify,
			LatestInstanceID:        "worker-old",
			InstanceHistory:         []string{"worker-old"},
			RuntimeParked:           true,
			CompletionRecoveryCount: 2,
			LastArtifactRefs:        []tools.ArtifactRef{ref},
		}, ref
	}

	t.Run("running attempt keeps the budget and snapshot", func(t *testing.T) {
		a := newTestMainAgent(t, t.TempDir())
		record, ref := newRecord(t, a, SubAgentStateRunning)
		setCachedWorkDirForTest(a, a.contentRoot)
		a.SetAgentConfigs(map[string]*config.AgentConfig{
			"worker": {Name: "worker", Mode: config.AgentModeSubAgent, Models: map[string][]string{"default": {"sample/test-model"}}},
		})
		a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) { return newTestLLMClient(), nil })
		a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})

		restored, _, err := a.rehydrateTask(record)
		if err != nil {
			t.Fatalf("rehydrateTask: %v", err)
		}
		if got := restored.completionRepairCountSnapshot(); got != 2 {
			t.Fatalf("rehydrated repair count = %d, want 2", got)
		}
		snapshot := restored.completionRejectionSnapshot()
		if snapshot == nil || snapshot.Ref.SHA256 != ref.SHA256 || snapshot.Ref.RelPath != ref.RelPath {
			t.Fatalf("rehydrated rejection = %#v, want %#v", snapshot, ref)
		}
		if !strings.Contains(snapshot.Reason, "summary is required") {
			t.Fatalf("rehydrated reason = %q, want the snapshot's rejection reason", snapshot.Reason)
		}
	})

	t.Run("terminal record opens a new attempt", func(t *testing.T) {
		a := newTestMainAgent(t, t.TempDir())
		record, _ := newRecord(t, a, SubAgentStateCompleted)
		setCachedWorkDirForTest(a, a.contentRoot)
		a.SetAgentConfigs(map[string]*config.AgentConfig{
			"worker": {Name: "worker", Mode: config.AgentModeSubAgent, Models: map[string][]string{"default": {"sample/test-model"}}},
		})
		a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) { return newTestLLMClient(), nil })
		a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})

		restored, _, err := a.rehydrateTask(record)
		if err != nil {
			t.Fatalf("rehydrateTask: %v", err)
		}
		if got := restored.completionRepairCountSnapshot(); got != 0 {
			t.Fatalf("new attempt repair count = %d, want 0", got)
		}
		if restored.completionRejectionSnapshot() != nil {
			t.Fatal("a new attempt kept the previous attempt's rejection snapshot")
		}
		stored := a.taskRecordByTaskID(record.TaskID)
		if stored == nil || stored.CompletionRecoveryCount != 0 || stored.Attempt != 2 {
			t.Fatalf("stored record = %#v, want attempt 2 with a fresh budget", stored)
		}
		if _, ok := lastCompletionRejectionRef(stored.LastArtifactRefs); ok {
			t.Fatalf("stored refs = %#v, want the previous attempt's rejection pruned", stored.LastArtifactRefs)
		}
	})
}

func TestCompletionRepairBudgetResetsOnLiveNewAttempt(t *testing.T) {
	t.Parallel()
	a, sub := newCompletionRecoveryTestSubAgent(t)
	const callID = "call-pending-live"
	const reason = "summary is required"
	sub.setState(SubAgentStateRunning, "")
	a.syncTaskRecordFromSub(sub, "")
	seedRejectedCompleteCallInLog(t, sub, callID)
	if _, allowed, err := sub.prepareCompletionRejection(callID, `{"summary":"   "}`, true, false, reason); err != nil || !allowed {
		t.Fatalf("prepareCompletionRejection = (%v, %v), want a pending repair", allowed, err)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("the fixture did not leave a pending repair")
	}
	sub.setState(SubAgentStateCompleted, "done")
	a.syncTaskRecordFromSub(sub, "done")

	// Real callers hold the runtime's lifecycle lock while opening the next
	// attempt. The settle needs the settlement journal, so a settle performed
	// while that journal is already held would deadlock instead of returning.
	sub.lifecycleMu.Lock()
	done := make(chan error, 1)
	go func() { done <- a.beginNextTaskAttemptForLiveSub(sub) }()
	select {
	case err := <-done:
		sub.lifecycleMu.Unlock()
		if err != nil {
			t.Fatalf("beginNextTaskAttemptForLiveSub: %v", err)
		}
	case <-time.After(10 * time.Second):
		sub.lifecycleMu.Unlock()
		t.Fatal("beginNextTaskAttemptForLiveSub deadlocked settling the pending repair")
	}

	if got := sub.completionRepairCountSnapshot(); got != 0 {
		t.Fatalf("live new attempt repair count = %d, want 0", got)
	}
	if sub.completionRejectionSnapshot() != nil {
		t.Fatal("live new attempt kept the previous rejection context")
	}
	stored := a.taskRecordByTaskID(sub.taskID)
	if stored == nil || stored.Attempt != 2 || stored.CompletionRecoveryCount != 0 {
		t.Fatalf("stored record = %#v, want attempt 2 with a fresh budget", stored)
	}
	if stored.PendingRejection != nil {
		t.Fatalf("stored pending = %#v, want the new attempt to clear it", stored.PendingRejection)
	}
	if _, ok := lastCompletionRejectionRef(stored.LastArtifactRefs); ok {
		t.Fatalf("stored refs = %#v, want the rejection pruned", stored.LastArtifactRefs)
	}
	logged, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	assertCompletionRepairRecorded(t, logged, callID, reason)
}

func TestLiveNewAttemptRefusesUnsettledCompleteRejection(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-live-unsettled-attempt")
	sub.setState(SubAgentStateRunning, "")
	a.syncTaskRecordFromSub(sub, "")
	ref := tools.ArtifactRef{
		ID: "snap", Type: completionRejectionArtifactType, RelPath: "artifacts/subagents/worker-1/snap-complete_rejection.md",
	}
	a.subs.mu.Lock()
	rec := a.subs.taskRecords[sub.taskID]
	rec.PendingRejection = &completionRejectionPending{
		Attempt: rec.Attempt, CallID: "call-unsettled", RepairNumber: 1, Ref: ref,
	}
	a.subs.mu.Unlock()
	sub.setState(SubAgentStateCompleted, "done")
	a.syncTaskRecordFromSub(sub, "done")

	err := a.beginNextTaskAttemptForLiveSub(sub)
	if err == nil || !strings.Contains(err.Error(), "unsettled Complete rejection") {
		t.Fatalf("beginNextTaskAttemptForLiveSub error = %v, want a refused bump", err)
	}
	stored := a.taskRecordByTaskID(sub.taskID)
	if stored == nil || stored.Attempt != 1 || stored.PendingRejection == nil {
		t.Fatalf("stored record = %#v, want the settled attempt and its pending repair kept", stored)
	}
	if state := sub.State(); state != SubAgentStateCompleted {
		t.Fatalf("runtime state = %q, want the terminal attempt preserved", state)
	}
}

func TestAcceptedCompleteClearsStaleRejectionContext(t *testing.T) {
	t.Parallel()
	a, sub := newCompletionRecoveryTestSubAgent(t)
	sub.setState(SubAgentStateRunning, "")
	a.syncTaskRecordFromSub(sub, "")
	kept := tools.ArtifactRef{ID: "kept", Type: "report", RelPath: "artifacts/kept.md"}
	a.subs.mu.Lock()
	a.subs.taskRecords[sub.taskID].LastArtifactRefs = []tools.ArtifactRef{kept}
	a.subs.mu.Unlock()

	rejection, repairAllowed, err := sub.prepareCompletionRejection("call-1", `{"summary":""}`, true, false, "summary is required")
	if err != nil || rejection == nil || !repairAllowed {
		t.Fatalf("prepareCompletionRejection = (%#v, %v, %v), want a recorded repair request", rejection, repairAllowed, err)
	}
	if _, ok := lastCompletionRejectionRef(a.taskRecordByTaskID(sub.taskID).LastArtifactRefs); !ok {
		t.Fatal("the durable record is missing the rejection snapshot")
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("the rejected Complete did not leave a pending repair to clear")
	}

	sub.finishCompletion("call-2", &AgentResult{Summary: "done"})
	if sub.completionRejectionSnapshot() != nil {
		t.Fatal("an accepted Complete kept the previous rejection context")
	}
	if completionPendingSnapshot(sub) != nil {
		t.Fatal("an accepted Complete kept the pending repair")
	}
	stored := a.taskRecordByTaskID(sub.taskID)
	if stored.PendingRejection != nil {
		t.Fatalf("stored pending = %#v, want the accepted Complete to clear it", stored.PendingRejection)
	}
	if _, ok := lastCompletionRejectionRef(stored.LastArtifactRefs); ok {
		t.Fatalf("stored refs = %#v, want the rejection snapshot pruned", stored.LastArtifactRefs)
	}
	keptFound := false
	for _, ref := range stored.LastArtifactRefs {
		if ref.ID == kept.ID {
			keptFound = true
		}
	}
	if !keptFound {
		t.Fatalf("stored refs = %#v, want the unrelated ref preserved", stored.LastArtifactRefs)
	}
}

func TestCompletionRecoveryBudgetPersistIsLinearized(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-budget-linearized")
	sub.setState(SubAgentStateRunning, "")
	a.syncTaskRecordFromSub(sub, "")

	entered := make(chan struct{})
	release := make(chan struct{})
	a.taskRegistryCommitHook = func() {
		close(entered)
		<-release
	}
	saveErr := make(chan error, 1)
	go func() {
		saveErr <- a.saveCompletionRecoveryState(sub.taskID, 1, tools.ArtifactRef{
			ID: "snap", Type: completionRejectionArtifactType, RelPath: "artifacts/subagents/worker-1/snap-complete_rejection.md",
		}, &completionRejectionPending{
			Attempt: 1, CallID: "call-1", RepairNumber: 1,
			Ref: tools.ArtifactRef{ID: "snap", Type: completionRejectionArtifactType, RelPath: "artifacts/subagents/worker-1/snap-complete_rejection.md"},
		})
	}()
	<-entered
	// A state sync may commit other fields while the budget write is in flight.
	// Its update must survive the budget commit instead of being replaced by the
	// pre-write snapshot.
	sub.setLastMailboxID("mailbox-during-save")
	if !a.updateTaskRecordFromSub(sub, "") {
		t.Fatal("updateTaskRecordFromSub did not commit")
	}
	// The durable write and the in-memory commit must be one critical section:
	// a full-registry writer must not be able to snapshot the old count between
	// them and persist it back over the new one.
	if a.taskRegistryPersistMu.TryLock() {
		a.taskRegistryPersistMu.Unlock()
		t.Fatal("budget commit released taskRegistryPersistMu between the durable write and the memory commit")
	}
	persistErr := make(chan error, 1)
	go func() { persistErr <- a.persistTaskRegistry() }()
	select {
	case err := <-persistErr:
		t.Fatalf("full registry write completed while the budget commit was pending: %v", err)
	default:
	}
	close(release)
	if err := <-saveErr; err != nil {
		t.Fatalf("saveCompletionRecoveryState: %v", err)
	}
	if err := <-persistErr; err != nil {
		t.Fatalf("persistTaskRegistry: %v", err)
	}

	stored := a.taskRecordByTaskID(sub.taskID)
	if stored == nil || stored.CompletionRecoveryCount != 1 {
		t.Fatalf("in-memory record = %#v, want recovery count 1", stored)
	}
	if stored.LastMailboxID != "mailbox-during-save" {
		t.Fatalf("in-memory record lost the concurrent state update: %#v", stored)
	}
	if _, ok := lastCompletionRejectionRef(stored.LastArtifactRefs); !ok {
		t.Fatalf("in-memory refs = %#v, want the rejection snapshot", stored.LastArtifactRefs)
	}
	durable, err := loadDurableTaskRecords(a.SessionDir())
	if err != nil {
		t.Fatalf("loadDurableTaskRecords: %v", err)
	}
	disk := durable[sub.taskID]
	if disk == nil || disk.CompletionRecoveryCount != 1 {
		t.Fatalf("durable record = %#v, want recovery count 1 (the concurrent full write regressed it)", disk)
	}
	if disk.LastMailboxID != "mailbox-during-save" {
		t.Fatalf("durable record lost the concurrent state update: %#v", disk)
	}
	if _, ok := lastCompletionRejectionRef(disk.LastArtifactRefs); !ok {
		t.Fatalf("durable refs = %#v, want the rejection snapshot", disk.LastArtifactRefs)
	}
}

func snapshotSubmissionSection(t *testing.T, body string) string {
	t.Helper()
	section, err := completionRejectionSubmissionSection(body)
	if err != nil {
		t.Fatalf("completionRejectionSubmissionSection: %v", err)
	}
	return section
}

func decodeSnapshotSubmission(t *testing.T, body string) string {
	t.Helper()
	manifest, err := parseCompletionRejectionManifest(body)
	if err != nil {
		t.Fatalf("parseCompletionRejectionManifest: %v", err)
	}
	got, err := decodeCompletionRejectionSubmission(manifest, snapshotSubmissionSection(t, body))
	if err != nil {
		t.Fatalf("decodeCompletionRejectionSubmission: %v", err)
	}
	return got
}

func TestCompletionRejectionSnapshotPreservesRawSubmissionBytes(t *testing.T) {
	t.Parallel()
	raw := `{"summary":"` + "\u200b" + `"}   ` + "\n\t "
	body := buildCompletionRejectionSnapshot("task-raw", "worker-1", 1, "call-1", "summary is required", raw, true)
	if got := decodeSnapshotSubmission(t, body); got != raw {
		t.Fatalf("decoded submission = %q, want the exact raw bytes", got)
	}
	if !strings.Contains(body, fmt.Sprintf("submission_bytes: %d", len(raw))) ||
		!strings.Contains(body, "submission_sha256: "+sha256HexString(raw)) ||
		!strings.Contains(body, "submission_encoding: "+completionRejectionEncoding) {
		t.Fatalf("manifest does not describe the actual raw bytes: %q", body)
	}
}

func TestLoadCompletionRejectionContextValidatesSnapshotIdentityAndSubmission(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	const reason = "summary is required"
	const submission = `{"summary":"   "}`
	persist := func(t *testing.T, body, artifactID string) tools.ArtifactRef {
		t.Helper()
		id, relPath, size, digest, err := persistSubAgentArtifact(a.sessionDir, "worker-1", artifactID, completionRejectionArtifactType, "Rejected Complete submission (not accepted)", body)
		if err != nil {
			t.Fatalf("persistSubAgentArtifact: %v", err)
		}
		return tools.ArtifactRef{
			ID: id, Type: completionRejectionArtifactType, RelPath: relPath, Path: relPath,
			Description: "Complete rejected (accepted=false): " + reason,
			SizeBytes:   size, SHA256: digest,
		}
	}
	body := buildCompletionRejectionSnapshot("task-load", "worker-1", 1, "call-1", reason, submission, true)
	valid := persist(t, body, "load-valid")

	if _, err := loadCompletionRejectionContext(a.sessionDir, "task-load", 1, valid); err != nil {
		t.Fatalf("valid snapshot rejected: %v", err)
	}
	if _, err := loadCompletionRejectionContext(a.sessionDir, "other-task", 1, valid); err == nil || !strings.Contains(err.Error(), "belongs to task") {
		t.Fatalf("task mismatch error = %v, want a task mismatch", err)
	}
	if _, err := loadCompletionRejectionContext(a.sessionDir, "task-load", 2, valid); err == nil || !strings.Contains(err.Error(), "attempt") {
		t.Fatalf("attempt mismatch error = %v, want an attempt mismatch", err)
	}

	chunkDigest := sha256HexString(submission)
	if !strings.Contains(body, "sha256="+chunkDigest) {
		t.Fatal("fixture does not carry the submission chunk digest")
	}
	tampered := strings.Replace(body, "sha256="+chunkDigest, "sha256="+strings.Repeat("0", 64), 1)
	if len(tampered) != len(body) {
		t.Fatalf("tampered snapshot length = %d, want the original %d", len(tampered), len(body))
	}
	corrupt := persist(t, tampered, "load-corrupt")
	if _, err := loadCompletionRejectionContext(a.sessionDir, "task-load", 1, corrupt); err == nil || !strings.Contains(err.Error(), "validate rejected submission") {
		t.Fatalf("undecodable submission error = %v, want a validation failure", err)
	}
}

func TestCompletionRejectionSnapshotUsesPreSanitizeRawArgs(t *testing.T) {
	t.Parallel()
	_, sub := newCompletionRecoveryTestSubAgent(t)
	raw := `{"summary":"` + "\u200b" + `"}   ` + "\n\t "
	resp := &message.Response{ToolCalls: []message.ToolCall{{
		ID: "call-1", Name: tools.NameComplete, Args: json.RawMessage(raw),
	}}}
	sanitizeResponseZeroWidth(resp)
	if got := resp.ToolCalls[0].RawArgs; got != raw {
		t.Fatalf("RawArgs = %q, want the bytes before zero-width sanitization", got)
	}
	if got := string(resp.ToolCalls[0].Args); got == raw {
		t.Fatal("the sanitized Args unexpectedly still holds the original bytes; the snapshot would not prove pre-sanitize capture")
	}
	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: resp})
	if got := sub.completionRepairCountSnapshot(); got != 1 {
		t.Fatalf("repair count = %d, want one repairable rejection", got)
	}
	body := rejectionSnapshotBody(t, sub)
	if got := decodeSnapshotSubmission(t, body); got != raw {
		t.Fatalf("decoded submission = %q, want the pre-sanitize raw bytes", got)
	}
	if !strings.Contains(body, "submission_bytes: "+fmt.Sprint(len(raw))) ||
		!strings.Contains(body, "submission_sha256: "+sha256HexString(raw)) {
		t.Fatal("manifest does not describe the pre-sanitize raw bytes")
	}
}

func assertTerminalResultStoreFailure(t *testing.T, parent *MainAgent, sub *SubAgent) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-parent.eventCh:
			if evt.Type != EventAgentError {
				continue
			}
			err, ok := evt.Payload.(error)
			if !ok {
				t.Fatalf("payload = %T, want an error", evt.Payload)
			}
			if !errors.Is(err, tools.ErrResultStoreIO) {
				t.Fatalf("payload = %v, want the result-store cause preserved", err)
			}
			if got := sub.completionRepairCountSnapshot(); got != 1 {
				t.Fatalf("repair count = %d, want the pre-failure budget unchanged", got)
			}
			if sub.completionRejectionSnapshot() != nil {
				t.Fatal("a store failure must not create a repairable rejection snapshot")
			}
			return
		case <-deadline:
			t.Fatal("result-store failure did not terminate the task")
		}
	}
}

func TestResultStoreIOFailureIsTerminalWithoutSpendingRepairBudget(t *testing.T) {
	t.Parallel()
	t.Run("save failure", func(t *testing.T) {
		t.Parallel()
		parent, sub := newCompletionRecoveryTestSubAgent(t)
		sub.setCompletionRepairCount(1)
		resultsPath := filepath.Join(sub.sessionDir, "artifacts", "results")
		if err := os.MkdirAll(filepath.Dir(resultsPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(resultsPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(resultsPath, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: &message.Response{ToolCalls: convertCalls([]messageToolCall{
			mustJSONToolCall(t, "call-save", tools.NameComplete, map[string]any{
				"summary": "done", "result_type": "review_report", "result": map[string]any{"value": 1},
			}),
		})}})
		assertTerminalResultStoreFailure(t, parent, sub)
	})

	t.Run("corrupt ref content", func(t *testing.T) {
		t.Parallel()
		parent, sub := newCompletionRecoveryTestSubAgent(t)
		sub.setCompletionRepairCount(1)
		ref, _, err := tools.SaveImmutableResult(sub.sessionDir, "review_report", json.RawMessage(`{"value":"original"}`))
		if err != nil {
			t.Fatalf("SaveImmutableResult: %v", err)
		}
		path := filepath.Join(sub.sessionDir, filepath.FromSlash(ref.RelPath))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read stored result: %v", err)
		}
		tampered := strings.Replace(string(data), "original", "modified", 1)
		if len(tampered) != len(data) {
			t.Fatalf("tampered content length = %d, want %d", len(tampered), len(data))
		}
		if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
			t.Fatalf("corrupt stored result: %v", err)
		}
		sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: &message.Response{ToolCalls: convertCalls([]messageToolCall{
			mustJSONToolCall(t, "call-ref", tools.NameComplete, map[string]any{
				"summary": "done", "result_type": "review_report", "result_ref": ref,
			}),
		})}})
		assertTerminalResultStoreFailure(t, parent, sub)
	})
}

func TestMissingResultRefReachesRepairBudget(t *testing.T) {
	t.Parallel()
	parent, sub := newCompletionRecoveryTestSubAgent(t)
	ref, _, err := tools.SaveImmutableResult(sub.sessionDir, "review_report", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatalf("SaveImmutableResult: %v", err)
	}
	if err := os.Remove(filepath.Join(sub.sessionDir, filepath.FromSlash(ref.RelPath))); err != nil {
		t.Fatalf("remove stored result: %v", err)
	}
	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: &message.Response{ToolCalls: convertCalls([]messageToolCall{
		mustJSONToolCall(t, "call-ref-missing", tools.NameComplete, map[string]any{
			"summary": "done", "result_type": "review_report", "result_ref": ref,
		}),
	})}})
	assertNoAgentEvent(t, parent.eventCh)
	if result := waitForSubAgentLLMResult(t, sub, time.Second); result.err != nil {
		t.Fatalf("follow-up failed: %v", result.err)
	}
	if got := sub.completionRepairCountSnapshot(); got != 1 {
		t.Fatalf("repair count = %d, want 1", got)
	}
	if sub.completionRejectionSnapshot() == nil {
		t.Fatal("a missing result ref should be recorded as a repairable rejection")
	}
	if msg := toolResultForCall(t, sub, "call-ref-missing"); !strings.Contains(msg.Content, "no such file") {
		t.Fatalf("tool result = %q, want the missing-file reason", msg.Content)
	}
}

func TestCompletionRejectionSnapshotReachesLiveFailureAlert(t *testing.T) {
	t.Parallel()
	a, sub := newCompletionRecoveryTestSubAgent(t)
	sub.setCompletionRepairCount(maxCompleteRepairFollowUps)
	sub.handleLLMResponse(invalidCompleteResponse(t, sub, "call-1"))

	var failure Event
	select {
	case failure = <-a.eventCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the terminal rejection")
	}
	if failure.Type != EventAgentError {
		t.Fatalf("event.Type = %q, want %q", failure.Type, EventAgentError)
	}
	err, ok := failure.Payload.(error)
	if !ok {
		t.Fatalf("payload = %#v, want an error", failure.Payload)
	}
	if !strings.Contains(err.Error(), "accepted=false") || strings.Contains(err.Error(), "read_artifact") {
		t.Fatalf("terminal error = %q, want rejection notice without audience-specific reader guidance", err.Error())
	}

	snapshot := sub.completionRejectionSnapshot()
	if snapshot == nil {
		t.Fatal("missing rejection snapshot")
	}
	a.handleAgentError(failure)

	var mailbox *SubAgentMailboxMessage
	deadline := time.After(time.Second)
	for mailbox == nil {
		select {
		case evt := <-a.eventCh:
			if evt.Type != EventSubAgentMailbox {
				continue
			}
			mailbox, _ = evt.Payload.(*SubAgentMailboxMessage)
		case <-deadline:
			t.Fatal("timed out waiting for the risk alert mailbox")
		}
	}
	if mailbox.Kind != SubAgentMailboxKindRiskAlert {
		t.Fatalf("mailbox kind = %q, want risk alert", mailbox.Kind)
	}
	if !strings.Contains(mailbox.Payload, "accepted=false") && !strings.Contains(mailbox.Payload, "accepted: false") {
		t.Fatalf("mailbox payload = %q, want accepted=false", mailbox.Payload)
	}
	if strings.Contains(mailbox.Payload, "read_artifact path=") {
		t.Fatalf("mailbox payload = %q, want reader guidance deferred to the audience-aware artifact reference", mailbox.Payload)
	}
	found := false
	for _, ref := range mailbox.ArtifactRefs {
		if ref.Type == completionRejectionArtifactType && ref.SHA256 == snapshot.Ref.SHA256 {
			found = true
		}
	}
	if !found {
		t.Fatalf("mailbox artifact refs = %#v, want the rejection snapshot", mailbox.ArtifactRefs)
	}
	hiddenMailboxText := formatSubAgentMailboxInjectionTextForReader(mailbox, false)
	if strings.Contains(hiddenMailboxText, "read_artifact") {
		t.Fatalf("mailbox text with a hidden reader includes guidance:\n%s", hiddenMailboxText)
	}
	visibleMailboxText := formatSubAgentMailboxInjectionTextForReader(mailbox, true)
	if !strings.Contains(visibleMailboxText, "read_artifact path="+snapshot.Ref.RelPath+" expected_sha256="+snapshot.Ref.SHA256) {
		t.Fatalf("mailbox text with a visible reader omitted rejection citation:\n%s", visibleMailboxText)
	}
	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil {
		t.Fatal("task record missing after failure")
	}
	if _, ok := lastCompletionRejectionRef(record.LastArtifactRefs); !ok {
		t.Fatalf("record refs = %#v, want the rejection snapshot", record.LastArtifactRefs)
	}
	if record.LatestSettlement == nil {
		t.Fatal("terminal settlement missing after failure")
	}
	foundSettlement := false
	for _, ref := range record.LatestSettlement.ArtifactRefs {
		if ref.Type == completionRejectionArtifactType && ref.SHA256 == snapshot.Ref.SHA256 {
			foundSettlement = true
		}
	}
	if !foundSettlement {
		t.Fatalf("settlement refs = %#v, want the rejection snapshot", record.LatestSettlement.ArtifactRefs)
	}
}

func TestTerminalLLMErrorCarriesLatestRejectionWithoutReplay(t *testing.T) {
	t.Parallel()
	_, sub := newCompletionRecoveryTestSubAgent(t)
	sub.setCompletionRepairCount(1)
	sub.setCompletionRejection(&completionRejectionContext{
		Ref:    tools.ArtifactRef{Type: completionRejectionArtifactType, RelPath: "artifacts/subagents/worker-1/snap-complete_rejection.md", SHA256: strings.Repeat("a", 64)},
		Reason: "summary is required",
	})
	cause := errors.New("upstream stream closed")
	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, err: cause})

	select {
	case evt := <-sub.parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event.Type = %q, want %q", evt.Type, EventAgentError)
		}
		err, ok := evt.Payload.(error)
		if !ok {
			t.Fatalf("payload = %#v, want an error", evt.Payload)
		}
		if !errors.Is(err, cause) {
			t.Fatalf("payload = %v, want the terminal cause preserved", err)
		}
		if !strings.Contains(err.Error(), "accepted=false") || !strings.Contains(err.Error(), "summary is required") {
			t.Fatalf("payload = %q, want the latest rejection context", err.Error())
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the terminal error")
	}
	if sub.llmRequestInFlight.Load() {
		t.Fatal("a terminal error must not replay the correction request")
	}
}

func TestRestoredTerminalAlertCarriesRejectionSnapshot(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	body := buildCompletionRejectionSnapshot("task-restore", "worker-old", 1, "call-1", "summary is required", `{"summary":""}`, true)
	id, relPath, size, digest, err := persistSubAgentArtifact(a.sessionDir, "worker-old", "restore-rejection", completionRejectionArtifactType, "Rejected Complete submission (not accepted)", body)
	if err != nil {
		t.Fatalf("persistSubAgentArtifact: %v", err)
	}
	ref := tools.ArtifactRef{
		ID: id, Type: completionRejectionArtifactType, RelPath: relPath, Path: relPath,
		Description: "Complete rejected (accepted=false): summary is required",
		SizeBytes:   size, SHA256: digest,
	}
	rec := &DurableTaskRecord{
		TaskID:           "task-restore",
		Attempt:          1,
		State:            string(SubAgentStateFailed),
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: "worker-old",
		LastSummary:      "SubAgent failed",
		LastArtifactRefs: []tools.ArtifactRef{ref},
		LatestSettlement: &TaskSettlement{
			TaskID: "task-restore", Attempt: 1, Outcome: string(SubAgentStateFailed), Summary: "SubAgent failed",
		},
	}

	msg := a.buildRestoredTerminalMailboxMessage(rec, "worker-old", SubAgentMailboxKindRiskAlert, nil, time.Now())
	if msg == nil {
		t.Fatal("missing restore-synthesized risk alert")
	}
	if !strings.Contains(msg.Payload, "accepted: false") ||
		!strings.Contains(msg.Payload, "rejection_reason:") ||
		strings.Contains(msg.Payload, "read_artifact path=") {
		t.Fatalf("restored payload = %q, want accepted=false, reason and no hardcoded reader guidance", msg.Payload)
	}
	found := false
	for _, got := range msg.ArtifactRefs {
		if got.Type == completionRejectionArtifactType && got.SHA256 == ref.SHA256 {
			found = true
		}
	}
	if !found {
		t.Fatalf("restored artifact refs = %#v, want the rejection snapshot", msg.ArtifactRefs)
	}
}

func TestRestoredTerminalAlertWithholdsUnverifiedRejectionSnapshot(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	const originalReason = "good reason text"
	body := buildCompletionRejectionSnapshot("task-restore", "worker-old", 1, "call-1", originalReason, `{"summary":""}`, true)
	id, relPath, size, digest, err := persistSubAgentArtifact(a.sessionDir, "worker-old", "restore-rejection-tampered", completionRejectionArtifactType, "Rejected Complete submission (not accepted)", body)
	if err != nil {
		t.Fatalf("persistSubAgentArtifact: %v", err)
	}
	ref := tools.ArtifactRef{
		ID: id, Type: completionRejectionArtifactType, RelPath: relPath, Path: relPath,
		Description: "Complete rejected (accepted=false): summary is required",
		SizeBytes:   size, SHA256: digest,
	}
	rec := &DurableTaskRecord{
		TaskID:           "task-restore",
		Attempt:          1,
		State:            string(SubAgentStateFailed),
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: "worker-old",
		LastSummary:      "SubAgent failed",
		LastArtifactRefs: []tools.ArtifactRef{ref},
		LatestSettlement: &TaskSettlement{
			TaskID: "task-restore", Attempt: 1, Outcome: string(SubAgentStateFailed), Summary: "SubAgent failed",
		},
	}
	abs, err := tools.ResolveSessionArtifactPath(a.sessionDir, relPath)
	if err != nil {
		t.Fatalf("ResolveSessionArtifactPath: %v", err)
	}
	tampered := strings.Replace(body, originalReason, "evil reason text", 1)
	if len(tampered) != len(body) {
		t.Fatalf("tampered snapshot length = %d, want the original %d", len(tampered), len(body))
	}
	if err := os.WriteFile(abs, []byte(tampered), 0o600); err != nil {
		t.Fatalf("tamper snapshot: %v", err)
	}

	msg := a.buildRestoredTerminalMailboxMessage(rec, "worker-old", SubAgentMailboxKindRiskAlert, nil, time.Now())
	if msg == nil {
		t.Fatal("missing restore-synthesized risk alert")
	}
	if strings.Contains(msg.Payload, "evil reason text") {
		t.Fatalf("restored payload rendered unverified artifact text:\n%s", msg.Payload)
	}
	if !strings.Contains(msg.Payload, "accepted: false") || !strings.Contains(msg.Payload, "rejection_context_unavailable") {
		t.Fatalf("restored payload = %q, want the accepted=false and unavailable notices", msg.Payload)
	}
	if !strings.Contains(msg.Payload, "last_rejection_summary: Complete rejected (accepted=false): summary is required") {
		t.Fatalf("restored payload = %q, want the durable registry summary", msg.Payload)
	}
	for _, got := range msg.ArtifactRefs {
		if got.Type == completionRejectionArtifactType {
			t.Fatalf("restored alert carries the unverified rejection ref: %#v", got)
		}
	}
}

func TestCompletionRejectionSnapshotFailureFailsClosed(t *testing.T) {
	t.Parallel()
	_, sub := newCompletionRecoveryTestSubAgent(t)
	badDir := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(badDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub.sessionDir = badDir

	sub.handleLLMResponse(invalidCompleteResponse(t, sub, "call-1"))
	select {
	case evt := <-sub.parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event.Type = %q, want %q", evt.Type, EventAgentError)
		}
		err, ok := evt.Payload.(error)
		if !ok || !strings.Contains(err.Error(), "could not be recorded") {
			t.Fatalf("payload = %#v, want a fail-closed recording error", evt.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("a snapshot failure must be terminal")
	}
	if got := sub.completionRepairCountSnapshot(); got != 0 {
		t.Fatalf("repair count = %d, want 0 after the snapshot failed", got)
	}
	if sub.llmRequestInFlight.Load() {
		t.Fatal("a failed snapshot must not dispatch a correction request")
	}
}

func TestMalformedCompleteSnapshotKeepsOriginalOrMarksItUnavailable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rawArgs   string
		wantBody  []string
		wantAvail bool
	}{
		{
			name:      "provider captured the raw bytes",
			rawArgs:   `{"summary": "done"`,
			wantBody:  []string{"submission_original_available: true"},
			wantAvail: true,
		},
		{
			name:      "provider did not capture the raw bytes",
			rawArgs:   "",
			wantBody:  []string{"submission_original_available: false", "Original argument bytes were unavailable"},
			wantAvail: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, sub := newCompletionRecoveryTestSubAgent(t)
			resp := &message.Response{ToolCalls: []message.ToolCall{{
				ID:      "call-1",
				Name:    tools.NameComplete,
				Args:    []byte(llm.MalformedArgsSentinel),
				RawArgs: tc.rawArgs,
			}}}
			// Exercise the real sanitizer path: an absent provider capture must
			// not be filled from the sentinel or from the empty-args fallback.
			sanitizeResponseZeroWidth(resp)
			if got := resp.ToolCalls[0].RawArgs; got != tc.rawArgs {
				t.Fatalf("RawArgs after sanitize = %q, want %q", got, tc.rawArgs)
			}
			sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: resp})
			assertNoAgentEvent(t, sub.parent.eventCh)
			if result := waitForSubAgentLLMResult(t, sub, time.Second); result.err != nil {
				t.Fatalf("follow-up failed: %v", result.err)
			}
			if got := sub.completionRepairCountSnapshot(); got != 1 {
				t.Fatalf("repair count = %d, want 1", got)
			}
			body := rejectionSnapshotBody(t, sub)
			for _, want := range tc.wantBody {
				if !strings.Contains(body, want) {
					t.Fatalf("snapshot body missing %q:\n%s", want, body)
				}
			}
			if got := strings.Contains(body, "submission_original_available: true"); got != tc.wantAvail {
				t.Fatalf("snapshot raw-args availability = %t, want %t:\n%s", got, tc.wantAvail, body)
			}
			if tc.wantAvail {
				if got := decodeSnapshotSubmission(t, body); got != tc.rawArgs {
					t.Fatalf("decoded submission = %q, want the exact rejected arguments %q", got, tc.rawArgs)
				}
			}
			if !tc.wantAvail && strings.Contains(body, llm.MalformedArgsSentinel) {
				t.Fatalf("snapshot treated the malformed sentinel as the submission:\n%s", body)
			}
		})
	}
}

func TestEmptyCompleteFallbackDoesNotClaimOriginalSubmission(t *testing.T) {
	t.Parallel()
	_, sub := newCompletionRecoveryTestSubAgent(t)
	resp := &message.Response{ToolCalls: []message.ToolCall{{
		ID:   "call-1",
		Name: tools.NameComplete,
		Args: []byte("{}"),
	}}}
	// Exercise the real sanitizer path: the empty-object execution fallback is
	// not a provider submission and must not be promoted to RawArgs.
	sanitizeResponseZeroWidth(resp)
	if got := resp.ToolCalls[0].RawArgs; got != "" {
		t.Fatalf("RawArgs after sanitize = %q, want unavailable", got)
	}
	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: resp})
	assertNoAgentEvent(t, sub.parent.eventCh)
	if result := waitForSubAgentLLMResult(t, sub, time.Second); result.err != nil {
		t.Fatalf("follow-up failed: %v", result.err)
	}
	body := rejectionSnapshotBody(t, sub)
	for _, want := range []string{"submission_original_available: false", "Original argument bytes were unavailable"} {
		if !strings.Contains(body, want) {
			t.Fatalf("snapshot body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "submission_original_available: true") {
		t.Fatalf("empty-object fallback was reported as the original submission:\n%s", body)
	}
	if strings.Contains(body, "submission_sha256: "+sha256HexString("{}")) {
		t.Fatalf("snapshot hashed the empty-object fallback as a submission:\n%s", body)
	}
}

func TestCompletionRejectionErrorPreservesTerminalCause(t *testing.T) {
	t.Parallel()
	_, sub := newCompletionRecoveryTestSubAgent(t)
	sub.setCompletionRejection(&completionRejectionContext{
		Ref:    tools.ArtifactRef{Type: completionRejectionArtifactType, RelPath: "artifacts/subagents/worker-1/snap-complete_rejection.md", SHA256: strings.Repeat("a", 64)},
		Reason: "summary is required",
	})
	cause := errors.New("stream interrupted")
	wrapped := sub.withCompletionRejectionContext(cause)
	if !errors.Is(wrapped, cause) {
		t.Fatalf("wrapped error = %v, want the cause preserved", wrapped)
	}
	if !strings.Contains(wrapped.Error(), "accepted=false") {
		t.Fatalf("wrapped error = %q, want the rejection notice", wrapped.Error())
	}
	if again := sub.withCompletionRejectionContext(wrapped); again != wrapped {
		t.Fatal("the rejection context must not be wrapped twice")
	}
}

func TestCompletionRejectionSnapshotRoundTripsSubmissionBytes(t *testing.T) {
	t.Parallel()
	boundary := completionRejectionChunkBytes
	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty submission", raw: ""},
		{name: "newline at the end of the first chunk", raw: strings.Repeat("a", boundary-1) + "\n" + "tail"},
		{name: "newline at the start of the second chunk", raw: strings.Repeat("a", boundary) + "\n" + "tail"},
		{name: "newline one byte after the chunk boundary", raw: strings.Repeat("a", boundary+1) + "\ntail"},
		{name: "CRLF crossing the chunk boundary", raw: strings.Repeat("a", boundary-1) + "\r\n" + "tail"},
		{name: "no trailing newline", raw: `{"summary":"done"}`},
		{name: "UTF-8 rune crossing the chunk boundary", raw: strings.Repeat("a", boundary-1) + "汉" + "tail"},
		{name: "arbitrary bytes", raw: "\x00\xff\xfe raw \x01"},
		{name: "multiple chunks", raw: strings.Repeat("0123456789abcdef", boundary)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := buildCompletionRejectionSnapshot("task-roundtrip", "worker-1", 1, "call-1", "summary is required", tc.raw, true)
			if got := decodeSnapshotSubmission(t, body); got != tc.raw {
				t.Fatalf("decoded submission = %q, want %q", got, tc.raw)
			}
			if !strings.Contains(body, fmt.Sprintf("submission_bytes: %d", len(tc.raw))) ||
				!strings.Contains(body, "submission_sha256: "+sha256HexString(tc.raw)) {
				t.Fatalf("manifest does not describe the exact submission bytes: %q", body)
			}
		})
	}
}

func TestDecodeCompletionRejectionSubmissionRejectsDamagedChunks(t *testing.T) {
	t.Parallel()
	raw := strings.Repeat("a", completionRejectionChunkBytes) + "tail"
	body := buildCompletionRejectionSnapshot("task-damage", "worker-1", 1, "call-1", "summary is required", raw, true)
	manifest, err := parseCompletionRejectionManifest(body)
	if err != nil {
		t.Fatalf("parseCompletionRejectionManifest: %v", err)
	}
	lines := strings.Split(strings.TrimRight(snapshotSubmissionSection(t, body), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("snapshot chunks = %d, want 2", len(lines))
	}
	corruptBase64 := func(line string) string {
		replacement := byte('A')
		if line[len(line)-1] == replacement {
			replacement = 'B'
		}
		return line[:len(line)-1] + string(replacement)
	}
	oversizedChunk := func() string {
		fields := strings.SplitN(lines[0], " ", 5)
		return strings.Join([]string{fields[0], fields[1], fields[2], fields[3], fields[4] + "AAAA"}, " ")
	}()
	cases := []struct {
		name     string
		manifest completionRejectionManifest
		section  string
	}{
		{name: "missing chunk", manifest: manifest, section: lines[0] + "\n"},
		{name: "out of order chunks", manifest: manifest, section: lines[1] + "\n" + lines[0] + "\n"},
		{name: "duplicate chunk", manifest: manifest, section: lines[0] + "\n" + lines[0] + "\n"},
		{name: "corrupt chunk digest", manifest: manifest, section: corruptBase64(lines[0]) + "\n" + lines[1] + "\n"},
		{name: "encoded length mismatch", manifest: manifest, section: oversizedChunk + "\n" + lines[1] + "\n"},
		{name: "tampered chunk size", manifest: manifest, section: strings.Replace(lines[0], "raw_bytes=3072", "raw_bytes=3071", 1) + "\n" + lines[1] + "\n"},
		{name: "malformed chunk header", manifest: manifest, section: "chunk 0\n" + lines[1] + "\n"},
		{
			name: "whole submission digest mismatch",
			manifest: func() completionRejectionManifest {
				m := manifest
				m.SubmissionSHA256 = strings.Repeat("0", 64)
				return m
			}(),
			section: strings.Join(lines, "\n") + "\n",
		},
		{
			name:     "unsupported encoding",
			manifest: func() completionRejectionManifest { m := manifest; m.SubmissionEncoding = "line-split-v0"; return m }(),
			section:  strings.Join(lines, "\n") + "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, err := decodeCompletionRejectionSubmission(tc.manifest, tc.section); err == nil {
				t.Fatalf("damaged chunks decoded as %q", got)
			}
		})
	}
}

func pendingRejectionFixture(t *testing.T, a *MainAgent, callID string) *DurableTaskRecord {
	t.Helper()
	const taskID = "task-pending-restore"
	body := buildCompletionRejectionSnapshot(taskID, "worker-1", 1, callID, "summary is required", `{"summary":"   "}`, true)
	id, relPath, size, digest, err := persistSubAgentArtifact(a.sessionDir, "worker-1", "pending-"+callID, completionRejectionArtifactType, "Rejected Complete submission (not accepted)", body)
	if err != nil {
		t.Fatalf("persistSubAgentArtifact: %v", err)
	}
	ref := tools.ArtifactRef{
		ID: id, Type: completionRejectionArtifactType, RelPath: relPath, Path: relPath,
		Description: "Complete rejected (accepted=false): summary is required",
		SizeBytes:   size, SHA256: digest,
	}
	return &DurableTaskRecord{
		TaskID:                  taskID,
		Attempt:                 1,
		State:                   string(SubAgentStateRunning),
		CompletionRecoveryCount: 1,
		LastArtifactRefs:        []tools.ArtifactRef{ref},
		PendingRejection: &completionRejectionPending{
			Attempt:      1,
			CallID:       callID,
			Ref:          ref,
			Reason:       "summary is required",
			RepairNumber: 1,
		},
	}
}

func pendingRejectionMessages(callID string) []message.Message {
	return []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
	}
}

func TestReconcilePendingCompleteRejectionRepairsMissingWrites(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	record := pendingRejectionFixture(t, a, "call-crash")
	msgs := []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{
			{ID: "other-call", Name: tools.NameRead, Args: []byte(`{"path":"README.md"}`)},
			{ID: "call-crash", Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)},
		}},
		{Role: "tool", ToolCallID: "other-call", Content: "ok", ToolStatus: message.ToolStatusSuccess},
	}
	repaired, rejection, err := reconcilePendingCompletionRejection(msgs, record, a.sessionDir)
	if err != nil {
		t.Fatalf("reconcilePendingCompletionRejection: %v", err)
	}
	if rejection == nil || rejection.CallID != "call-crash" || rejection.Reason != "summary is required" {
		t.Fatalf("rejection = %#v, want the pending call and snapshot reason", rejection)
	}
	if len(repaired) != 5 {
		t.Fatalf("repaired transcript length = %d, want 5:\n%#v", len(repaired), repaired)
	}
	if got := repaired[3]; got.Role != "tool" || got.ToolCallID != "call-crash" || got.ToolStatus != string(message.ToolStatusError) || got.Content != "Completion rejected: summary is required" {
		t.Fatalf("rejection tool result = %#v, want it inserted after the sibling result", got)
	}
	if got := repaired[4]; got.Role != "user" || got.Kind != message.KindCompletionRepair || !strings.Contains(got.Content, "repair request 1 of 3") {
		t.Fatalf("repair prompt = %#v, want the durable correction request", got)
	}

	again, _, err := reconcilePendingCompletionRejection(repaired, record, a.sessionDir)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if len(again) != len(repaired) {
		t.Fatalf("second reconcile length = %d, want idempotent %d", len(again), len(repaired))
	}
	if again[3].Content != repaired[3].Content || again[4].Content != repaired[4].Content {
		t.Fatal("second reconcile rewrote the rejection result or the repair prompt")
	}
}

func TestReconcilePendingCompleteRejectionReplacesOrphanSyntheticResult(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	record := pendingRejectionFixture(t, a, "call-crash")
	msgs := []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "call-crash", Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: "call-crash", Content: errRestoreToolResultNotStarted, ToolStatus: message.ToolStatusError, ToolRecoveryState: message.ToolRecoveryStateNotStarted},
		{Role: "assistant", Content: "continuing"},
	}
	repaired, _, err := reconcilePendingCompletionRejection(msgs, record, a.sessionDir)
	if err != nil {
		t.Fatalf("reconcilePendingCompletionRejection: %v", err)
	}
	if len(repaired) != 5 {
		t.Fatalf("repaired transcript length = %d, want 5:\n%#v", len(repaired), repaired)
	}
	got := repaired[2]
	if got.Content != "Completion rejected: summary is required" || got.ToolStatus != string(message.ToolStatusError) || got.ToolRecoveryState != "" {
		t.Fatalf("orphan synthetic result = %#v, want it replaced by the rejection result", got)
	}
	if got := repaired[3]; got.Kind != message.KindCompletionRepair {
		t.Fatalf("message after the rejection = %#v, want the repair prompt", got)
	}
	if repaired[4].Role != "assistant" || repaired[4].Content != "continuing" {
		t.Fatalf("transcript tail = %#v, want the pre-existing continuation after the repair prompt", repaired[4])
	}
}

func TestReconcilePendingCompleteRejectionRejectsInvalidDurableState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		mutate  func(*DurableTaskRecord)
		msgs    []message.Message
		wantErr string
	}{
		{
			name:    "attempt mismatch",
			mutate:  func(r *DurableTaskRecord) { r.Attempt = 2 },
			msgs:    pendingRejectionMessages("call-crash"),
			wantErr: "attempt",
		},
		{
			name:    "missing call id",
			mutate:  func(r *DurableTaskRecord) { r.PendingRejection.CallID = " " },
			msgs:    pendingRejectionMessages("call-crash"),
			wantErr: "call id",
		},
		{
			name:    "repair number outside the durable budget",
			mutate:  func(r *DurableTaskRecord) { r.PendingRejection.RepairNumber = 2 },
			msgs:    pendingRejectionMessages("call-crash"),
			wantErr: "outside the durable budget",
		},
		{
			name:    "snapshot digest does not match",
			mutate:  func(r *DurableTaskRecord) { r.PendingRejection.Ref.SHA256 = strings.Repeat("0", 64) },
			msgs:    pendingRejectionMessages("call-crash"),
			wantErr: "validate rejection snapshot",
		},
		{
			name:    "call id does not match the snapshot",
			mutate:  func(r *DurableTaskRecord) { r.PendingRejection.CallID = "call-other" },
			msgs:    pendingRejectionMessages("call-other"),
			wantErr: "does not match pending call id",
		},
		{
			name:    "rejected call missing from the transcript",
			mutate:  func(*DurableTaskRecord) {},
			msgs:    []message.Message{{Role: "user", Content: "do work"}},
			wantErr: "missing from the transcript",
		},
		{
			name:   "existing result is not a rejection",
			mutate: func(*DurableTaskRecord) {},
			msgs: append(pendingRejectionMessages("call-crash"),
				message.Message{Role: "tool", ToolCallID: "call-crash", Content: "ok", ToolStatus: message.ToolStatusSuccess}),
			wantErr: "is not a rejection result",
		},
		{
			name:   "duplicate results for the rejected call",
			mutate: func(*DurableTaskRecord) {},
			msgs: append(pendingRejectionMessages("call-crash"),
				message.Message{Role: "tool", ToolCallID: "call-crash", Content: "Completion rejected: old", ToolStatus: message.ToolStatusError},
				message.Message{Role: "tool", ToolCallID: "call-crash", Content: "Completion rejected: old", ToolStatus: message.ToolStatusError}),
			wantErr: "duplicate tool results",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newTestMainAgent(t, t.TempDir())
			record := pendingRejectionFixture(t, a, "call-crash")
			tc.mutate(record)
			if _, _, err := reconcilePendingCompletionRejection(tc.msgs, record, a.sessionDir); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

func TestReconcilePendingCompleteRejectionWithoutPendingIsNoop(t *testing.T) {
	t.Parallel()
	msgs := pendingRejectionMessages("call-crash")
	got, rejection, err := reconcilePendingCompletionRejection(msgs, &DurableTaskRecord{TaskID: "task", Attempt: 1}, t.TempDir())
	if err != nil || rejection != nil {
		t.Fatalf("reconcile without pending = (%#v, %v), want no-op", rejection, err)
	}
	if len(got) != len(msgs) {
		t.Fatalf("transcript length = %d, want unchanged %d", len(got), len(msgs))
	}
}

func TestCompletionRejectionPersistBarrierFailureFailsClosed(t *testing.T) {
	t.Parallel()
	parent, sub := newCompletionRecoveryTestSubAgent(t)
	// Closing the session manager makes the transcript write fail. The rejected
	// Complete snapshot and the repair budget still land durably, but the tool
	// result and correction prompt cannot be recorded, so no repair request may
	// be sent.
	if rm := parent.recoveryManager(); rm != nil {
		if err := rm.Close(); err != nil {
			t.Fatalf("close recovery manager: %v", err)
		}
	}
	cause := fmt.Errorf("invalid %s args: summary is required", toolPromptName(tools.NameComplete))
	sub.rejectInvalidCompleteArguments("call-1", `{"summary":"   "}`, true, cause)
	select {
	case evt := <-parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event.Type = %q, want %q", evt.Type, EventAgentError)
		}
		err, ok := evt.Payload.(error)
		if !ok || !strings.Contains(err.Error(), "could not be persisted") {
			t.Fatalf("payload = %#v, want a fail-closed persistence error", evt.Payload)
		}
	case <-time.After(time.Second):
		t.Fatalf("a failed persistence barrier must be terminal (repair=%d rejection=%t inflight=%t)",
			sub.completionRepairCountSnapshot(), sub.completionRejectionSnapshot() != nil, sub.llmRequestInFlight.Load())
	}
	if sub.llmRequestInFlight.Load() {
		t.Fatal("a failed persistence barrier must not dispatch a correction request")
	}
	if got := sub.completionRepairCountSnapshot(); got != 1 {
		t.Fatalf("repair count = %d, want the durable budget of 1", got)
	}
	if sub.completionRejectionSnapshot() == nil {
		t.Fatal("the durable rejection snapshot must still be reported")
	}
}

func completionPendingSnapshot(sub *SubAgent) *completionRejectionPending {
	sub.completionRecoveryMu.Lock()
	defer sub.completionRecoveryMu.Unlock()
	return cloneCompletionRejectionPending(sub.pendingCompletionRejection)
}

func seedRejectedCompleteCallInLog(t *testing.T, sub *SubAgent, callID string) {
	t.Helper()
	rm := sub.recoveryManager()
	if rm == nil {
		t.Fatal("missing recovery manager")
	}
	msg := message.Message{
		Role:      "assistant",
		ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}},
	}
	if err := rm.PersistMessageDurable(sub.instanceID, msg); err != nil {
		t.Fatalf("persist rejected Complete call: %v", err)
	}
}

func assertCompletionRepairRecorded(t *testing.T, msgs []message.Message, callID, reason string) {
	t.Helper()
	toolContent := completionRejectionToolResultContent(reason)
	results := 0
	prompts := 0
	for i := range msgs {
		msg := &msgs[i]
		if msg.Role == "tool" && msg.ToolCallID == callID {
			results++
			if msg.ToolStatus != string(message.ToolStatusError) || msg.Content != toolContent {
				t.Fatalf("tool result = %#v, want the rejection result", msg)
			}
		}
		if msg.Role == "user" && msg.Kind == message.KindCompletionRepair {
			prompts++
		}
	}
	if results != 1 || prompts != 1 {
		t.Fatalf("transcript has %d rejection results and %d repair prompts, want 1 of each:\n%#v", results, prompts, msgs)
	}
}

func persistContextHistoryArchive(t *testing.T, a *MainAgent, instanceID, baseID string, msgs []message.Message) string {
	t.Helper()
	data, err := jsonx.MarshalIndent(msgs, "", "  ")
	if err != nil {
		t.Fatalf("marshal context history: %v", err)
	}
	_, relPath, _, _, err := persistSubAgentArtifact(a.sessionDir, instanceID, baseID, "context_history", "SubAgent context recovery history", "```json\n"+string(data)+"\n```")
	if err != nil {
		t.Fatalf("persist context history: %v", err)
	}
	if relPath == "" {
		t.Fatal("context history archive has no path")
	}
	return filepath.ToSlash(relPath)
}

func newPendingCompletionSubAgent(t *testing.T, taskID, callID, reason string) (*MainAgent, *SubAgent) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, taskID)
	sub.setState(SubAgentStateRunning, "")
	a.syncTaskRecordFromSub(sub, "")
	if _, allowed, err := sub.prepareCompletionRejection(callID, `{"summary":"   "}`, true, false, reason); err != nil || !allowed {
		t.Fatalf("prepareCompletionRejection = (%v, %v), want a pending repair", allowed, err)
	}
	return a, sub
}

func TestAppendCompletionRejectionRepairClearsPendingAfterBothBarriers(t *testing.T) {
	t.Parallel()
	a, sub := newCompletionRecoveryTestSubAgent(t)
	const callID = "call-clear-pending"
	const reason = "summary is required"
	seedRejectedCompleteCallInLog(t, sub, callID)
	if _, allowed, err := sub.prepareCompletionRejection(callID, `{"summary":"   "}`, true, false, reason); err != nil || !allowed {
		t.Fatalf("prepareCompletionRejection = (%v, %v), want a pending repair", allowed, err)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("prepareCompletionRejection did not mirror the pending repair")
	}
	if err := sub.appendCompletionRejectionRepair(callID, reason, completionRepairInstruction(reason, false, 1)); err != nil {
		t.Fatalf("appendCompletionRejectionRepair: %v", err)
	}
	if pending := completionPendingSnapshot(sub); pending != nil {
		t.Fatalf("pending after both barriers = %#v, want nil", pending)
	}
	stored := a.taskRecordByTaskID(sub.taskID)
	if stored == nil || stored.PendingRejection != nil {
		t.Fatalf("stored record = %#v, want the pending repair cleared", stored)
	}
	if stored.CompletionRecoveryCount != 1 {
		t.Fatalf("stored recovery count = %d, want the spent budget preserved", stored.CompletionRecoveryCount)
	}
	if _, ok := lastCompletionRejectionRef(stored.LastArtifactRefs); !ok {
		t.Fatalf("stored refs = %#v, want the rejection snapshot preserved", stored.LastArtifactRefs)
	}
	durable, err := loadDurableTaskRecords(a.SessionDir())
	if err != nil {
		t.Fatalf("loadDurableTaskRecords: %v", err)
	}
	disk := durable[sub.taskID]
	if disk == nil || disk.PendingRejection != nil || disk.CompletionRecoveryCount != 1 {
		t.Fatalf("durable record = %#v, want a cleared pending with the spent budget", disk)
	}
	logged, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	assertCompletionRepairRecorded(t, logged, callID, reason)
}

func TestAppendCompletionRejectionRepairClearFailureKeepsPendingSettleable(t *testing.T) {
	t.Parallel()
	a, sub := newCompletionRecoveryTestSubAgent(t)
	const callID = "call-clear-failure"
	const reason = "summary is required"
	seedRejectedCompleteCallInLog(t, sub, callID)
	if _, allowed, err := sub.prepareCompletionRejection(callID, `{"summary":"   "}`, true, false, reason); err != nil || !allowed {
		t.Fatalf("prepareCompletionRejection = (%v, %v), want a pending repair", allowed, err)
	}
	registryPath := durableTaskRegistryPath(a.SessionDir())
	if registryPath == "" {
		t.Fatal("missing durable task registry path")
	}
	if err := os.MkdirAll(filepath.Dir(registryPath), 0o755); err != nil {
		t.Fatalf("mkdir registry dir: %v", err)
	}
	if err := os.Remove(registryPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove task registry: %v", err)
	}
	if err := os.Mkdir(registryPath, 0o755); err != nil {
		t.Fatalf("block task registry: %v", err)
	}
	err := sub.appendCompletionRejectionRepair(callID, reason, completionRepairInstruction(reason, false, 1))
	if err == nil || !strings.Contains(err.Error(), "clear pending Complete rejection") {
		t.Fatalf("append error = %v, want the failed registry clear", err)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("a failed clear dropped the in-memory pending repair")
	}
	if stored := a.taskRecordByTaskID(sub.taskID); stored == nil || stored.PendingRejection == nil {
		t.Fatalf("stored record = %#v, want the pending repair retained", stored)
	}
	logged, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	assertCompletionRepairRecorded(t, logged, callID, reason)

	if err := os.Remove(registryPath); err != nil {
		t.Fatalf("unblock task registry: %v", err)
	}
	if err := sub.ensureCompletionRejectionSettled(); err != nil {
		t.Fatalf("settle after unblock: %v", err)
	}
	if completionPendingSnapshot(sub) != nil {
		t.Fatal("the settled pending repair was not cleared in memory")
	}
	stored := a.taskRecordByTaskID(sub.taskID)
	if stored == nil || stored.PendingRejection != nil {
		t.Fatalf("stored record = %#v, want the retried clear committed", stored)
	}
	durable, err := loadDurableTaskRecords(a.SessionDir())
	if err != nil {
		t.Fatalf("loadDurableTaskRecords: %v", err)
	}
	if disk := durable[sub.taskID]; disk == nil || disk.PendingRejection != nil {
		t.Fatalf("durable record = %#v, want the pending repair cleared", disk)
	}
	if err := sub.ensureCompletionRejectionSettled(); err != nil {
		t.Fatalf("second settle: %v", err)
	}
}

func TestEnsureCompletionRejectionSettledRepairsMissingTranscriptWrites(t *testing.T) {
	t.Parallel()
	a, sub := newCompletionRecoveryTestSubAgent(t)
	const callID = "call-ensure-repair"
	const reason = "summary is required"
	seedRejectedCompleteCallInLog(t, sub, callID)
	if _, allowed, err := sub.prepareCompletionRejection(callID, `{"summary":"   "}`, true, false, reason); err != nil || !allowed {
		t.Fatalf("prepareCompletionRejection = (%v, %v), want a pending repair", allowed, err)
	}
	logged, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	for _, msg := range logged {
		if msg.Role == "tool" && msg.ToolCallID == callID {
			t.Fatal("fixture unexpectedly already records the rejection result")
		}
	}
	if err := sub.ensureCompletionRejectionSettled(); err != nil {
		t.Fatalf("ensureCompletionRejectionSettled: %v", err)
	}
	if completionPendingSnapshot(sub) != nil {
		t.Fatal("ensure did not clear the settled pending repair")
	}
	logged, err = sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages after ensure: %v", err)
	}
	assertCompletionRepairRecorded(t, logged, callID, reason)
	stored := a.taskRecordByTaskID(sub.taskID)
	if stored == nil || stored.PendingRejection != nil {
		t.Fatalf("stored record = %#v, want the pending repair cleared", stored)
	}
	if stored.CompletionRecoveryCount != 1 || len(stored.LastArtifactRefs) == 0 {
		t.Fatalf("stored record = %#v, want the budget and snapshot preserved", stored)
	}
	// A second settle must not duplicate the transcript repair.
	if err := sub.ensureCompletionRejectionSettled(); err != nil {
		t.Fatalf("second ensureCompletionRejectionSettled: %v", err)
	}
	logged, err = sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages after second ensure: %v", err)
	}
	assertCompletionRepairRecorded(t, logged, callID, reason)
}

func TestReconcilePendingCompletionRejectionOnRestoreRepairsOwnerInstanceLog(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	rm := a.recoveryManager()
	if rm == nil {
		t.Fatal("missing recovery manager")
	}
	record := pendingRejectionFixture(t, a, "call-owner")
	record.InstanceHistory = []string{"worker-1", "worker-2"}
	record.LatestInstanceID = "worker-2"
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})
	owner := []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "call-owner", Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
	}
	later := []message.Message{{Role: "user", Content: "continue later"}}
	if err := rm.RewriteLog("worker-1", owner); err != nil {
		t.Fatalf("RewriteLog worker-1: %v", err)
	}
	if err := rm.RewriteLog("worker-2", later); err != nil {
		t.Fatalf("RewriteLog worker-2: %v", err)
	}
	merged := append(append([]message.Message{}, owner...), later...)
	repaired, rejection, err := a.reconcilePendingCompletionRejectionOnRestore(rm, merged, record)
	if err != nil {
		t.Fatalf("reconcilePendingCompletionRejectionOnRestore: %v", err)
	}
	if rejection == nil || rejection.CallID != "call-owner" {
		t.Fatalf("rejection = %#v, want the pending call", rejection)
	}
	if stored := a.taskRecordByTaskID(record.TaskID); stored == nil || stored.PendingRejection != nil {
		t.Fatalf("stored record = %#v, want the pending repair cleared", stored)
	}
	ownerLog, err := rm.LoadMessages("worker-1")
	if err != nil {
		t.Fatalf("LoadMessages worker-1: %v", err)
	}
	if len(ownerLog) != 4 {
		t.Fatalf("owner log length = %d, want the repair inserted:\n%#v", len(ownerLog), ownerLog)
	}
	assertCompletionRepairRecorded(t, ownerLog, "call-owner", "summary is required")
	laterLog, err := rm.LoadMessages("worker-2")
	if err != nil {
		t.Fatalf("LoadMessages worker-2: %v", err)
	}
	if len(laterLog) != 1 || laterLog[0].Content != "continue later" {
		t.Fatalf("non-owner log = %#v, want it unchanged", laterLog)
	}
	if len(repaired) != 5 {
		t.Fatalf("merged transcript length = %d, want the repair applied once:\n%#v", len(repaired), repaired)
	}
	assertCompletionRepairRecorded(t, repaired, "call-owner", "summary is required")
}

func TestEnsureCompletionRejectionSettledAcceptsArchivedCompactedHistory(t *testing.T) {
	t.Parallel()
	const callID = "call-compacted-approved"
	const reason = "summary is required"
	a, sub := newPendingCompletionSubAgent(t, "task-compacted-approved", callID, reason)
	instruction := completionRepairInstruction(reason, false, 1)
	archiveRef := persistContextHistoryArchive(t, a, sub.instanceID, "archive-approved", []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: callID, Content: completionRejectionToolResultContent(reason), ToolStatus: string(message.ToolStatusError)},
		{Role: "user", Content: instruction, Kind: message.KindCompletionRepair},
	})
	checkpoint := message.Message{
		Role:                "user",
		Content:             "[system] SubAgent context checkpoint: 3 earlier messages were removed.\nFull pre-checkpoint history: " + archiveRef + ".",
		IsCompactionSummary: true,
	}
	if err := sub.recoveryManager().PersistMessageDurable(sub.instanceID, checkpoint); err != nil {
		t.Fatalf("persist compaction checkpoint: %v", err)
	}
	sub.ctxMgr.Append(checkpoint)
	logged, err := sub.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if transcriptDeclaresCall(logged, callID) {
		t.Fatal("compacted live log unexpectedly still declares the rejected call")
	}
	if err := sub.ensureCompletionRejectionSettled(); err != nil {
		t.Fatalf("ensure with an archived repair: %v", err)
	}
	if completionPendingSnapshot(sub) != nil {
		t.Fatal("the archive-verified pending repair was not cleared")
	}
	if stored := a.taskRecordByTaskID(sub.taskID); stored == nil || stored.PendingRejection != nil {
		t.Fatalf("stored record = %#v, want the pending repair cleared", stored)
	}
}

func TestEnsureCompletionRejectionSettledRejectsIncompleteArchive(t *testing.T) {
	t.Parallel()
	const callID = "call-compacted-incomplete"
	const reason = "summary is required"
	a, sub := newPendingCompletionSubAgent(t, "task-compacted-incomplete", callID, reason)
	archiveRef := persistContextHistoryArchive(t, a, sub.instanceID, "archive-incomplete", []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: callID, Content: completionRejectionToolResultContent(reason), ToolStatus: string(message.ToolStatusError)},
	})
	checkpoint := message.Message{
		Role:                "user",
		Content:             "[system] SubAgent context checkpoint: 2 earlier messages were removed.\nFull pre-checkpoint history: " + archiveRef + ".",
		IsCompactionSummary: true,
	}
	if err := sub.recoveryManager().PersistMessageDurable(sub.instanceID, checkpoint); err != nil {
		t.Fatalf("persist compaction checkpoint: %v", err)
	}
	sub.ctxMgr.Append(checkpoint)
	err := sub.ensureCompletionRejectionSettled()
	if err == nil || !strings.Contains(err.Error(), "is not durably recorded") {
		t.Fatalf("ensure error = %v, want a fail-closed unsettled rejection", err)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("a failed settle dropped the pending repair")
	}
	if stored := a.taskRecordByTaskID(sub.taskID); stored == nil || stored.PendingRejection == nil {
		t.Fatalf("stored record = %#v, want the pending repair retained", stored)
	}
}

func TestEnsureCompletionRejectionSettledRejectsMismatchedLiveResult(t *testing.T) {
	t.Parallel()
	const callID = "call-mismatched-live"
	const reason = "summary is required"
	a, sub := newPendingCompletionSubAgent(t, "task-mismatched-live", callID, reason)
	const instruction = "Completion was rejected: summary is required. Call complete again with corrected, valid arguments. This is repair request 1 of 3 for this task attempt; the submission was rejected and must not be treated as accepted."
	msgs := []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: callID, Content: completionRejectionToolResultContent("different reason"), ToolStatus: string(message.ToolStatusError)},
		{Role: "user", Content: instruction, Kind: message.KindCompletionRepair},
	}
	if err := sub.recoveryManager().RewriteLog(sub.instanceID, msgs); err != nil {
		t.Fatalf("RewriteLog: %v", err)
	}
	err := sub.ensureCompletionRejectionSettled()
	if err == nil || !strings.Contains(err.Error(), "is not a rejection result") {
		t.Fatalf("ensure error = %v, want the mismatched result rejected", err)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("a mismatched live result dropped the pending repair")
	}
	if stored := a.taskRecordByTaskID(sub.taskID); stored == nil || stored.PendingRejection == nil {
		t.Fatalf("stored record = %#v, want the pending repair retained", stored)
	}
}

func TestEnsureCompletionRejectionSettledRejectsMismatchedArchiveResult(t *testing.T) {
	t.Parallel()
	const callID = "call-mismatched-archive"
	const reason = "summary is required"
	a, sub := newPendingCompletionSubAgent(t, "task-mismatched-archive", callID, reason)
	archiveRef := persistContextHistoryArchive(t, a, sub.instanceID, "archive-mismatched", []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: callID, Content: completionRejectionResultPrefix + "summary  is required", ToolStatus: string(message.ToolStatusError)},
		{Role: "user", Content: completionRepairInstruction(reason, false, 1), Kind: message.KindCompletionRepair},
	})
	checkpoint := message.Message{
		Role:                "user",
		Content:             "[system] SubAgent context checkpoint: 3 earlier messages were removed.\nFull pre-checkpoint history: " + archiveRef + ".",
		IsCompactionSummary: true,
	}
	if err := sub.recoveryManager().PersistMessageDurable(sub.instanceID, checkpoint); err != nil {
		t.Fatalf("persist compaction checkpoint: %v", err)
	}
	sub.ctxMgr.Append(checkpoint)
	err := sub.ensureCompletionRejectionSettled()
	if err == nil || !strings.Contains(err.Error(), "is not durably recorded") {
		t.Fatalf("ensure error = %v, want the mismatched archive result rejected", err)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("a mismatched archive result dropped the pending repair")
	}
	if stored := a.taskRecordByTaskID(sub.taskID); stored == nil || stored.PendingRejection == nil {
		t.Fatalf("stored record = %#v, want the pending repair retained", stored)
	}
}

func TestCompactionIsBlockedByUnsettledCompletionRejection(t *testing.T) {
	t.Parallel()
	const callID = "call-compaction-gate"
	const reason = "summary is required"
	a, sub := newPendingCompletionSubAgent(t, "task-compaction-gate", callID, reason)
	before := sub.ctxMgr.MessageCount()
	compressed, ok, skip := sub.compactContextForTargetWithCheckpointExcludingCall(sub.ctxMgr.Snapshot(), 1, "proactive context budget protection", nil, "")
	if ok || skip != subModelDrivenSkipRewriteFailed {
		t.Fatalf("compaction = (%d messages, %v, %q), want it blocked with %q", len(compressed), ok, skip, subModelDrivenSkipRewriteFailed)
	}
	if got := sub.ctxMgr.MessageCount(); got != before {
		t.Fatalf("compaction changed the transcript from %d to %d messages", before, got)
	}
	if completionPendingSnapshot(sub) == nil {
		t.Fatal("the blocked compaction dropped the pending repair")
	}
	if stored := a.taskRecordByTaskID(sub.taskID); stored == nil || stored.PendingRejection == nil {
		t.Fatalf("stored record = %#v, want the pending repair retained", stored)
	}
}

func TestRepairRejectedCompleteTranscriptLeavesCompleteTranscriptUnchanged(t *testing.T) {
	t.Parallel()
	const callID = "call-complete"
	const reason = "summary is required"
	instruction := completionRepairInstruction(reason, false, 1)
	msgs := []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: callID, Content: completionRejectionToolResultContent(reason), ToolStatus: string(message.ToolStatusError)},
		{Role: "user", Content: instruction, Kind: message.KindCompletionRepair},
	}
	repaired, changed, err := repairRejectedCompleteTranscript(msgs, callID, reason, instruction)
	if err != nil {
		t.Fatalf("repairRejectedCompleteTranscript: %v", err)
	}
	if changed {
		t.Fatal("a complete transcript must not report a rewrite")
	}
	if len(repaired) != len(msgs) {
		t.Fatalf("repaired length = %d, want unchanged %d", len(repaired), len(msgs))
	}
	for i := range msgs {
		if repaired[i].Content != msgs[i].Content || repaired[i].Kind != msgs[i].Kind {
			t.Fatalf("message %d changed: %#v, want %#v", i, repaired[i], msgs[i])
		}
	}
}

func TestCompletionRepairPromptMatchesRequiresFullTemplate(t *testing.T) {
	t.Parallel()
	const reason = "summary is required"
	instruction := completionRepairInstruction(reason, false, 1)
	multilineReason := "first line\n second line"
	multilineInstruction := completionRepairInstruction(multilineReason, false, 1)
	markerReason := "reason with This is repair request 9 of 9 and\nCompletion was rejected: inside"
	markerInstruction := completionRepairInstruction(markerReason, false, 1)
	budgetChanged := strings.Replace(instruction, " of 3 for this task attempt", " of 4 for this task attempt", 1)
	if budgetChanged == instruction {
		t.Fatal("fixture did not change the repair budget")
	}

	cases := []struct {
		name        string
		content     string
		instruction string
		reason      string
		want        bool
	}{
		{"exact", instruction, instruction, reason, true},
		{"legacy leading whitespace", completionRepairInstruction("  "+reason, false, 1), instruction, reason, true},
		{"legacy trailing whitespace", completionRepairInstruction(reason+"\t\n", false, 1), instruction, reason, true},
		{"same repair number different reason", completionRepairInstruction("different reason", false, 1), instruction, reason, false},
		{"internal space mismatch", completionRepairInstruction("summary  is required", false, 1), instruction, reason, false},
		{"internal newline mismatch", completionRepairInstruction("summary is\nrequired", false, 1), instruction, reason, false},
		{"different contract", completionRepairInstruction(reason, true, 1), instruction, reason, false},
		{"different repair number", completionRepairInstruction(reason, false, 2), instruction, reason, false},
		{"different budget", budgetChanged, instruction, reason, false},
		{"extra prefix", "prefix " + instruction, instruction, reason, false},
		{"extra suffix", instruction + " suffix", instruction, reason, false},
		{"prefix only", completionRepairPromptPrefix, instruction, reason, false},
		{"multiline exact", multilineInstruction, multilineInstruction, multilineReason, true},
		{"multiline whitespace variant", completionRepairInstruction(" "+multilineReason+" ", false, 1), multilineInstruction, multilineReason, true},
		{"multiline collapsed", completionRepairInstruction("first line second line", false, 1), multilineInstruction, multilineReason, false},
		{"template marker reason exact", markerInstruction, markerInstruction, markerReason, true},
		{"template marker reason altered", strings.Replace(markerInstruction, markerReason, markerReason+" x", 1), markerInstruction, markerReason, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := completionRepairPromptMatches(tc.content, tc.instruction, tc.reason); got != tc.want {
				t.Fatalf("completionRepairPromptMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCompletionRejectionToolResultMatchesRequiresExactReason(t *testing.T) {
	t.Parallel()
	const reason = "summary is required"
	toolContent := completionRejectionToolResultContent(reason)
	multiline := "first line\n second line"
	cases := []struct {
		name    string
		content string
		reason  string
		want    bool
	}{
		{"exact", toolContent, reason, true},
		{"legacy leading whitespace", completionRejectionResultPrefix + "  " + reason, reason, true},
		{"legacy trailing whitespace", toolContent + " \t\n", reason, true},
		{"legacy both ends", completionRejectionResultPrefix + "\n " + reason + "  ", reason, true},
		{"different reason", completionRejectionToolResultContent("different reason"), reason, false},
		{"internal space mismatch", completionRejectionResultPrefix + "summary  is required", reason, false},
		{"internal newline mismatch", completionRejectionResultPrefix + "summary is\nrequired", reason, false},
		{"extra prefix", "prefix " + toolContent, reason, false},
		{"extra suffix", toolContent + " extra", reason, false},
		{"prefix only", completionRejectionResultPrefix, reason, false},
		{"multiline exact", completionRejectionToolResultContent(multiline), multiline, true},
		{"multiline whitespace variant", completionRejectionResultPrefix + " " + multiline + "\t", multiline, true},
		{"multiline collapsed", completionRejectionToolResultContent("first line second line"), multiline, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := completionRejectionToolResultMatches(tc.content, tc.reason); got != tc.want {
				t.Fatalf("completionRejectionToolResultMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

func completionRejectionTranscript(callID, reason, instruction string) []message.Message {
	return []message.Message{
		{Role: "user", Content: "do work"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameComplete, Args: []byte(`{"summary":"   "}`)}}},
		{Role: "tool", ToolCallID: callID, Content: completionRejectionToolResultContent(reason), ToolStatus: string(message.ToolStatusError)},
		{Role: "user", Content: instruction, Kind: message.KindCompletionRepair},
	}
}

func TestTranscriptRecordsCompletionRejectionRequiresAdjacentPrompt(t *testing.T) {
	t.Parallel()
	const callID = "call-adjacent"
	const reason = "summary is required"
	instruction := completionRepairInstruction(reason, false, 1)
	legacy := completionRepairInstruction("  summary is required  ", false, 1)
	base := completionRejectionTranscript(callID, reason, instruction)

	farPrompt := append([]message.Message{}, base[:3]...)
	farPrompt = append(farPrompt, message.Message{Role: "assistant", Content: "continuing"}, message.Message{Role: "user", Content: instruction, Kind: message.KindCompletionRepair})
	wrongKind := append([]message.Message{}, base[:3]...)
	wrongKind = append(wrongKind, message.Message{Role: "user", Content: instruction})
	duplicatePrompts := append(append([]message.Message{}, base...), message.Message{Role: "user", Content: instruction, Kind: message.KindCompletionRepair})
	duplicateResults := append(append([]message.Message{}, base[:3]...), message.Message{Role: "tool", ToolCallID: callID, Content: completionRejectionToolResultContent(reason), ToolStatus: string(message.ToolStatusError)}, base[3])
	successResult := append([]message.Message{}, base...)
	successResult[2].ToolStatus = string(message.ToolStatusSuccess)
	legacyEcho := append([]message.Message{}, base...)
	legacyEcho[3].Content = legacy
	legacyResult := append([]message.Message{}, base...)
	legacyResult[2].Content = completionRejectionResultPrefix + "  " + reason + " \t"
	wrongResultReason := append([]message.Message{}, base...)
	wrongResultReason[2].Content = completionRejectionToolResultContent("different reason")
	internalResultWhitespace := append([]message.Message{}, base...)
	internalResultWhitespace[2].Content = completionRejectionResultPrefix + "summary  is required"
	prefixOnlyResult := append([]message.Message{}, base...)
	prefixOnlyResult[2].Content = completionRejectionResultPrefix
	extraResultSuffix := append([]message.Message{}, base...)
	extraResultSuffix[2].Content += " extra"

	cases := []struct {
		name string
		msgs []message.Message
		want bool
	}{
		{"adjacent prompt", base, true},
		{"legacy reason echo adjacent", legacyEcho, true},
		{"legacy rejection result whitespace", legacyResult, true},
		{"matching prompt away from the result", farPrompt, false},
		{"prompt without the repair kind", wrongKind, false},
		{"duplicate matching prompts", duplicatePrompts, false},
		{"duplicate rejection results", duplicateResults, false},
		{"success result for the call", successResult, false},
		{"different rejection reason", wrongResultReason, false},
		{"internal whitespace in the rejection result", internalResultWhitespace, false},
		{"prefix-only rejection result", prefixOnlyResult, false},
		{"extra suffix in the rejection result", extraResultSuffix, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := transcriptRecordsCompletionRejection(tc.msgs, callID, reason, instruction); got != tc.want {
				t.Fatalf("transcriptRecordsCompletionRejection = %v, want %v:\n%#v", got, tc.want, tc.msgs)
			}
		})
	}
}

func TestRepairRejectedCompleteTranscriptKeepsPromptAdjacent(t *testing.T) {
	t.Parallel()
	const callID = "call-repair-adjacent"
	const reason = "summary is required"
	instruction := completionRepairInstruction(reason, false, 1)
	missingPrompt := completionRejectionTranscript(callID, reason, instruction)[:3]

	repaired, changed, err := repairRejectedCompleteTranscript(missingPrompt, callID, reason, instruction)
	if err != nil {
		t.Fatalf("repairRejectedCompleteTranscript: %v", err)
	}
	if !changed || len(repaired) != 4 {
		t.Fatalf("repaired = (%d messages, changed=%v), want the prompt inserted", len(repaired), changed)
	}
	if got := repaired[3]; got.Role != "user" || got.Kind != message.KindCompletionRepair || got.Content != instruction {
		t.Fatalf("message after the rejection result = %#v, want the repair prompt", got)
	}
	again, changed, err := repairRejectedCompleteTranscript(repaired, callID, reason, instruction)
	if err != nil {
		t.Fatalf("second repairRejectedCompleteTranscript: %v", err)
	}
	if changed || len(again) != len(repaired) {
		t.Fatalf("second repair changed=%v length=%d, want idempotent %d", changed, len(again), len(repaired))
	}

	conflict := append([]message.Message{}, missingPrompt...)
	conflict = append(conflict, message.Message{Role: "user", Content: completionRepairInstruction(reason, false, 2), Kind: message.KindCompletionRepair})
	if _, _, err := repairRejectedCompleteTranscript(conflict, callID, reason, instruction); err == nil || !strings.Contains(err.Error(), "different repair prompt") {
		t.Fatalf("adjacent conflicting prompt error = %v, want a conflict", err)
	}

	legacy := completionRejectionTranscript(callID, reason, instruction)
	legacy[2].Content = completionRejectionResultPrefix + "  " + reason + " \t"
	legacy[3].Content = completionRepairInstruction("  "+reason+" ", false, 1)
	legacyRepaired, changed, err := repairRejectedCompleteTranscript(legacy, callID, reason, instruction)
	if err != nil || changed || len(legacyRepaired) != len(legacy) {
		t.Fatalf("legacy whitespace transcript repair = (changed=%v, len=%d, err=%v), want an unchanged transcript", changed, len(legacyRepaired), err)
	}

	wrongStatus := completionRejectionTranscript(callID, reason, instruction)
	wrongStatus[2].ToolStatus = string(message.ToolStatusSuccess)
	if _, _, err := repairRejectedCompleteTranscript(wrongStatus, callID, reason, instruction); err == nil || !strings.Contains(err.Error(), "not a rejection result") {
		t.Fatalf("wrong status error = %v, want a rejected result", err)
	}
	wrongReason := completionRejectionTranscript(callID, reason, instruction)
	wrongReason[2].Content = completionRejectionToolResultContent("different reason")
	if _, _, err := repairRejectedCompleteTranscript(wrongReason, callID, reason, instruction); err == nil || !strings.Contains(err.Error(), "not a rejection result") {
		t.Fatalf("wrong reason error = %v, want a rejected result", err)
	}

	duplicate := append(append([]message.Message{}, repaired...), message.Message{Role: "user", Content: instruction, Kind: message.KindCompletionRepair})
	if _, _, err := repairRejectedCompleteTranscript(duplicate, callID, reason, instruction); err == nil || !strings.Contains(err.Error(), "duplicate repair prompt") {
		t.Fatalf("duplicate prompt error = %v, want a duplicate rejection", err)
	}

	distant := append([]message.Message{}, missingPrompt...)
	distant = append(distant, message.Message{Role: "assistant", Content: "continuing"}, message.Message{Role: "user", Content: instruction, Kind: message.KindCompletionRepair})
	if _, _, err := repairRejectedCompleteTranscript(distant, callID, reason, instruction); err == nil || !strings.Contains(err.Error(), "non-adjacent") {
		t.Fatalf("distant prompt error = %v, want a non-adjacent rejection", err)
	}
}

func newTerminalPendingRejectionAgent(t *testing.T, callID string) (*MainAgent, *DurableTaskRecord) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	record := pendingRejectionFixture(t, a, callID)
	record.State = string(SubAgentStateCompleted)
	record.AgentDefName = "worker"
	record.TaskDesc = "recovery work"
	record.ResumePolicy = taskResumePolicyNotify
	record.LatestInstanceID = "worker-1"
	record.InstanceHistory = []string{"worker-1"}
	record.RuntimeParked = true
	setCachedWorkDirForTest(a, a.contentRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"worker": {Name: "worker", Mode: config.AgentModeSubAgent, Models: map[string][]string{"default": {"sample/test-model"}}},
	})
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) { return newTestLLMClient(), nil })
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})
	return a, record
}

func TestTerminalPendingCompletionRejectionSettlesBeforeAttemptBump(t *testing.T) {
	t.Parallel()
	t.Run("missing transcript writes are repaired", func(t *testing.T) {
		t.Parallel()
		const callID = "call-terminal-pending"
		a, record := newTerminalPendingRejectionAgent(t, callID)
		if err := a.recoveryManager().RewriteLog("worker-1", pendingRejectionMessages(callID)); err != nil {
			t.Fatalf("RewriteLog worker-1: %v", err)
		}

		restored, _, err := a.rehydrateTask(record)
		if err != nil {
			t.Fatalf("rehydrateTask: %v", err)
		}
		if restored.completionRejectionSnapshot() != nil {
			t.Fatal("the next attempt installed the closed attempt's rejection context")
		}
		if got := restored.completionRepairCountSnapshot(); got != 0 {
			t.Fatalf("new attempt repair count = %d, want 0", got)
		}
		stored := a.taskRecordByTaskID(record.TaskID)
		if stored == nil || stored.Attempt != 2 || stored.PendingRejection != nil || stored.CompletionRecoveryCount != 0 {
			t.Fatalf("stored record = %#v, want attempt 2 with a settled pending and fresh budget", stored)
		}
		if _, ok := lastCompletionRejectionRef(stored.LastArtifactRefs); ok {
			t.Fatalf("stored refs = %#v, want the closed attempt's rejection pruned", stored.LastArtifactRefs)
		}
		logged, err := a.recoveryManager().LoadMessages("worker-1")
		if err != nil {
			t.Fatalf("LoadMessages: %v", err)
		}
		assertCompletionRepairRecorded(t, logged, callID, "summary is required")
	})

	t.Run("partial transcript writes are completed", func(t *testing.T) {
		t.Parallel()
		const callID = "call-terminal-partial"
		a, record := newTerminalPendingRejectionAgent(t, callID)
		const reason = "summary is required"
		partial := append(pendingRejectionMessages(callID), message.Message{
			Role:       "tool",
			ToolCallID: callID,
			Content:    completionRejectionToolResultContent(reason),
			ToolStatus: string(message.ToolStatusError),
		})
		if err := a.recoveryManager().RewriteLog("worker-1", partial); err != nil {
			t.Fatalf("RewriteLog worker-1: %v", err)
		}

		if _, _, err := a.rehydrateTask(record); err != nil {
			t.Fatalf("rehydrateTask: %v", err)
		}
		logged, err := a.recoveryManager().LoadMessages("worker-1")
		if err != nil {
			t.Fatalf("LoadMessages: %v", err)
		}
		assertCompletionRepairRecorded(t, logged, callID, reason)
		if got := a.taskRecordByTaskID(record.TaskID); got == nil || got.Attempt != 2 || got.PendingRejection != nil {
			t.Fatalf("stored record = %#v, want attempt 2 with the pending settled", got)
		}
	})

	t.Run("rewrite failure keeps the attempt", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permission-based rewrite failure is not enforceable here")
		}
		const callID = "call-terminal-rewrite-failure"
		a, record := newTerminalPendingRejectionAgent(t, callID)
		if err := a.recoveryManager().RewriteLog("worker-1", pendingRejectionMessages(callID)); err != nil {
			t.Fatalf("RewriteLog worker-1: %v", err)
		}
		if err := os.Chmod(a.SessionDir(), 0o555); err != nil {
			t.Fatalf("chmod session dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(a.SessionDir(), 0o755) })

		_, _, err := a.rehydrateTask(record)
		if err == nil || !strings.Contains(err.Error(), "restore pending Complete rejection") {
			t.Fatalf("rehydrateTask error = %v, want the failed pending settle", err)
		}
		stored := a.taskRecordByTaskID(record.TaskID)
		if stored == nil || stored.Attempt != 1 || stored.PendingRejection == nil {
			t.Fatalf("stored record = %#v, want the attempt and its pending repair kept", stored)
		}
		if live := a.subAgentByTaskID(record.TaskID); live != nil {
			t.Fatal("a failed pending settle still published a runtime")
		}

		if err := os.Chmod(a.SessionDir(), 0o755); err != nil {
			t.Fatalf("restore session dir: %v", err)
		}
		if _, _, err := a.rehydrateTask(record); err != nil {
			t.Fatalf("retry after restoring the log: %v", err)
		}
		if got := a.taskRecordByTaskID(record.TaskID); got == nil || got.Attempt != 2 || got.PendingRejection != nil {
			t.Fatalf("stored record after retry = %#v, want attempt 2 with the pending settled", got)
		}
	})

	t.Run("archive verification failure keeps the attempt", func(t *testing.T) {
		t.Parallel()
		const callID = "call-terminal-archive-failure"
		a, record := newTerminalPendingRejectionAgent(t, callID)
		checkpoint := message.Message{
			Role:                "user",
			Content:             "[system] SubAgent context checkpoint: 2 earlier messages were removed.\nFull pre-checkpoint history: artifacts/subagents/worker-1/missing-context-history.md.",
			IsCompactionSummary: true,
		}
		if err := a.recoveryManager().RewriteLog("worker-1", []message.Message{checkpoint}); err != nil {
			t.Fatalf("RewriteLog worker-1: %v", err)
		}

		_, _, err := a.rehydrateTask(record)
		if err == nil || !strings.Contains(err.Error(), "restore pending Complete rejection") {
			t.Fatalf("rehydrateTask error = %v, want the failed archive verification", err)
		}
		stored := a.taskRecordByTaskID(record.TaskID)
		if stored == nil || stored.Attempt != 1 || stored.PendingRejection == nil {
			t.Fatalf("stored record = %#v, want the attempt and its pending repair kept", stored)
		}
		if live := a.subAgentByTaskID(record.TaskID); live != nil {
			t.Fatal("a failed archive verification still published a runtime")
		}
	})

	t.Run("registry clear failure keeps the attempt", func(t *testing.T) {
		t.Parallel()
		const callID = "call-terminal-clear-failure"
		a, record := newTerminalPendingRejectionAgent(t, callID)
		if err := a.recoveryManager().RewriteLog("worker-1", pendingRejectionMessages(callID)); err != nil {
			t.Fatalf("RewriteLog worker-1: %v", err)
		}
		registryPath := durableTaskRegistryPath(a.SessionDir())
		if registryPath == "" {
			t.Fatal("missing durable task registry path")
		}
		if err := os.MkdirAll(filepath.Dir(registryPath), 0o755); err != nil {
			t.Fatalf("mkdir registry dir: %v", err)
		}
		if err := os.Remove(registryPath); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove task registry: %v", err)
		}
		if err := os.Mkdir(registryPath, 0o755); err != nil {
			t.Fatalf("block task registry: %v", err)
		}

		_, _, err := a.rehydrateTask(record)
		if err == nil || !strings.Contains(err.Error(), "restore pending Complete rejection") {
			t.Fatalf("rehydrateTask error = %v, want the failed registry clear", err)
		}
		stored := a.taskRecordByTaskID(record.TaskID)
		if stored == nil || stored.Attempt != 1 || stored.PendingRejection == nil {
			t.Fatalf("stored record = %#v, want the attempt and its pending repair kept", stored)
		}
		if live := a.subAgentByTaskID(record.TaskID); live != nil {
			t.Fatal("a failed registry clear still published a runtime")
		}
	})

	t.Run("clear before the bump is retryable", func(t *testing.T) {
		t.Parallel()
		const callID = "call-terminal-clear-before-bump"
		const reason = "summary is required"
		a, record := newTerminalPendingRejectionAgent(t, callID)
		rm := a.recoveryManager()
		msgs := pendingRejectionMessages(callID)
		repaired, _, err := repairRejectedCompleteTranscript(msgs, callID, reason, completionRepairInstruction(reason, false, 1))
		if err != nil {
			t.Fatalf("repairRejectedCompleteTranscript: %v", err)
		}
		if err := rm.RewriteLog("worker-1", repaired); err != nil {
			t.Fatalf("RewriteLog worker-1: %v", err)
		}
		if err := a.clearCompletionRejectionPending(record.TaskID, record.PendingRejection); err != nil {
			t.Fatalf("clearCompletionRejectionPending: %v", err)
		}
		if stored := a.taskRecordByTaskID(record.TaskID); stored == nil || stored.Attempt != 1 || stored.PendingRejection != nil {
			t.Fatalf("stored record after the clear = %#v, want attempt 1 with a settled pending", stored)
		}

		if _, _, err := a.rehydrateTask(record); err != nil {
			t.Fatalf("retry rehydrate: %v", err)
		}
		if stored := a.taskRecordByTaskID(record.TaskID); stored == nil || stored.Attempt != 2 {
			t.Fatalf("stored record = %#v, want attempt 2", stored)
		}
		logged, err := rm.LoadMessages("worker-1")
		if err != nil {
			t.Fatalf("LoadMessages: %v", err)
		}
		assertCompletionRepairRecorded(t, logged, callID, reason)
	})
}
