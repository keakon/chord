package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func createMainOwnedTestRequest(t *testing.T) (*MainAgent, *SubAgent, *DurableAgentRequest) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-request")
	request, err := a.createAgentRequest(sub, tools.AgentRequestPayload{Reason: "choose an API"})
	if err != nil {
		t.Fatalf("createAgentRequest: %v", err)
	}
	return a, sub, request
}

func seedPendingDurableAgentResponse(t *testing.T, a *MainAgent, request *DurableAgentRequest, response tools.AgentResponseRequest) {
	t.Helper()
	a.agentRequestPersistMu.Lock()
	records := a.snapshotAgentRequests()
	stored := records[request.CorrelationID]
	if stored == nil {
		a.agentRequestPersistMu.Unlock()
		t.Fatalf("missing durable request %s", request.CorrelationID)
	}
	stored.Response = &DurableAgentResponse{
		Message: response.Message, Kind: response.Kind, ResponseID: "response-" + request.CorrelationID, PersistedAt: time.Now(),
	}
	if err := a.persistAndPublishAgentRequests(records); err != nil {
		a.agentRequestPersistMu.Unlock()
		t.Fatalf("persist durable response: %v", err)
	}
	a.agentRequestPersistMu.Unlock()
}

func recordAgentResponseDelivery(t *testing.T, a *MainAgent, instanceID string, response tools.AgentResponseRequest) {
	t.Helper()
	mailbox := &message.MailboxMetadata{MessageID: "response-" + response.CorrelationID, MessageType: string(AgentMessageTypeResponse)}
	if err := a.recoveryManager().PersistMessage(instanceID, message.Message{Role: "user", Content: response.Message, Kind: message.KindSubAgentMailbox, Mailbox: mailbox}); err != nil {
		t.Fatalf("PersistMessage(response): %v", err)
	}
}

func TestAgentRequestRoundTripRestoresLedgerAndSequence(t *testing.T) {
	t.Parallel()
	a, _, request := createMainOwnedTestRequest(t)
	loaded, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatalf("loadAgentRequests: %v", err)
	}
	if got := loaded[request.CorrelationID]; got == nil || got.SourceTaskID != "adhoc-request" || got.SourceAttempt != 1 || got.State != agentRequestStatePending {
		t.Fatalf("loaded request = %#v", got)
	}
	a.resetAgentRequests(loaded)
	if got := a.agentRequestSeq.Load(); got != 1 {
		t.Fatalf("agentRequestSeq = %d, want 1", got)
	}
}

func TestAgentResponseResumesSourceWithCorrelatedMailboxMetadata(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	sub.setState(SubAgentStateWaitingOwner, "choose an API")

	handle, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "preserve compatibility", Kind: "reply",
	})
	if err != nil {
		t.Fatalf("NotifySubAgentMessage: %v", err)
	}
	if handle.TaskID != sub.taskID || sub.State() != SubAgentStateRunning {
		t.Fatalf("handle=%#v state=%q", handle, sub.State())
	}
	select {
	case input := <-sub.inputCh:
		if input.Mailbox == nil {
			t.Fatal("response mailbox metadata is nil")
		}
		want := &message.MailboxMetadata{
			MessageID: "response-" + request.CorrelationID, TaskID: sub.taskID,
			MessageType: string(AgentMessageTypeResponse), CorrelationID: request.CorrelationID,
			InReplyTo: request.RequestMessageID, TargetTaskID: sub.taskID, TargetAttempt: request.SourceAttempt,
		}
		if input.Mailbox.MessageID != want.MessageID || input.Mailbox.TaskID != want.TaskID || input.Mailbox.MessageType != want.MessageType || input.Mailbox.CorrelationID != want.CorrelationID || input.Mailbox.InReplyTo != want.InReplyTo || input.Mailbox.TargetTaskID != want.TargetTaskID || input.Mailbox.TargetAttempt != want.TargetAttempt {
			t.Fatalf("mailbox = %#v", input.Mailbox)
		}
	default:
		t.Fatal("expected correlated response input")
	}
	loaded, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded[request.CorrelationID]; got == nil || got.State != agentRequestStateResponded || got.Response == nil || got.Response.DeliveredAt.IsZero() {
		t.Fatalf("persisted response = %#v", got)
	}
}

func TestAgentResponseIsIdempotentAndRejectsConflict(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A"}
	if _, err := a.NotifySubAgentMessage(context.Background(), response); err != nil {
		t.Fatal(err)
	}
	if handle, err := a.NotifySubAgentMessage(context.Background(), response); err != nil || handle.Message != "response already recorded" {
		t.Fatalf("idempotent response handle=%#v error=%v", handle, err)
	}
	response.Message = "option B"
	if _, err := a.NotifySubAgentMessage(context.Background(), response); err == nil || !strings.Contains(err.Error(), agentRequestStateResponded) {
		t.Fatalf("conflicting response error = %v", err)
	}
}

func TestAgentResponseRetryAfterFinalPersistenceFailureDoesNotRedeliver(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	originalSessionDir := a.sessionDir
	response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A"}

	sub.lifecycleMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := a.NotifySubAgentMessage(context.Background(), response)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		loaded, err := loadAgentRequests(originalSessionDir)
		if err != nil {
			sub.lifecycleMu.Unlock()
			t.Fatal(err)
		}
		if got := loaded[request.CorrelationID]; got != nil && got.Response != nil {
			break
		}
		if time.Now().After(deadline) {
			sub.lifecycleMu.Unlock()
			t.Fatal("response was not durably prepared")
		}
		time.Sleep(time.Millisecond)
	}
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		sub.lifecycleMu.Unlock()
		t.Fatal(err)
	}
	a.sessionDir = blocked
	sub.lifecycleMu.Unlock()
	if err := <-done; err == nil {
		t.Fatal("expected final response persistence failure")
	}
	a.sessionDir = originalSessionDir

	if _, err := a.NotifySubAgentMessage(context.Background(), response); err != nil {
		t.Fatalf("retry response: %v", err)
	}
	select {
	case first := <-sub.inputCh:
		if first.Mailbox == nil || first.Mailbox.MessageID != "response-"+request.CorrelationID {
			t.Fatalf("first mailbox = %#v", first.Mailbox)
		}
	default:
		t.Fatal("expected original response delivery")
	}
	select {
	case duplicate := <-sub.inputCh:
		t.Fatalf("response was delivered twice: %#v", duplicate.Mailbox)
	default:
	}
}

func TestRespondedAgentRequestRedeliversWhenDeliveryWasNotDurable(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A"}
	if _, err := a.NotifySubAgentMessage(context.Background(), response); err != nil {
		t.Fatalf("first response: %v", err)
	}
	select {
	case <-sub.inputCh:
	default:
		t.Fatal("expected first response delivery")
	}
	sub.inputQueueMu.Lock()
	sub.inputQueueBytes = 0
	sub.acceptedMailboxIDs = make(map[string]struct{})
	sub.inputQueueMu.Unlock()

	if _, err := a.NotifySubAgentMessage(context.Background(), response); err != nil {
		t.Fatalf("recovery response: %v", err)
	}
	select {
	case recovered := <-sub.inputCh:
		if recovered.Mailbox == nil || recovered.Mailbox.MessageID != "response-"+request.CorrelationID {
			t.Fatalf("recovered mailbox = %#v", recovered.Mailbox)
		}
	default:
		t.Fatal("responded request without durable delivery was not redelivered")
	}
}

func TestPendingAgentResponseRetryUsesDurableDeliveryWithoutRehydrating(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	configureNestedDelegationTestRuntime(a, 2)
	response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A"}
	a.agentRequestPersistMu.Lock()
	records := a.snapshotAgentRequests()
	stored := records[request.CorrelationID]
	stored.Response = &DurableAgentResponse{
		Message: response.Message, Kind: response.Kind, ResponseID: "response-" + request.CorrelationID, PersistedAt: time.Now(),
	}
	if err := a.persistAndPublishAgentRequests(records); err != nil {
		a.agentRequestPersistMu.Unlock()
		t.Fatalf("persist response: %v", err)
	}
	a.agentRequestPersistMu.Unlock()
	mailbox := &message.MailboxMetadata{MessageID: stored.Response.ResponseID, MessageType: string(AgentMessageTypeResponse)}
	if err := a.recoveryManager().PersistMessage(sub.instanceID, message.Message{Role: "user", Content: response.Message, Kind: message.KindSubAgentMailbox, Mailbox: mailbox}); err != nil {
		t.Fatal(err)
	}
	if err := a.recoveryManager().PersistMessage("worker-2", message.Message{Role: message.RoleUser, IsCompactionSummary: true, Content: "checkpoint"}); err != nil {
		t.Fatal(err)
	}
	record := cloneDurableTaskRecord(a.taskRecordByTaskID(sub.taskID))
	record.State = string(SubAgentStateIdle)
	record.ResumePolicy = taskResumePolicyNotify
	record.LatestInstanceID = "worker-2"
	record.InstanceHistory = append(record.InstanceHistory, record.LatestInstanceID)
	record.RuntimeParked = true
	record.EscalationCount = 1
	record.EscalationMailboxID = request.RequestMessageID
	a.subs.mu.Lock()
	a.subs.taskRecords[sub.taskID] = record
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.mu.Unlock()

	handle, err := a.NotifySubAgentMessage(context.Background(), response)
	if err != nil {
		t.Fatalf("NotifySubAgentMessage: %v", err)
	}
	if handle.TaskID != sub.taskID || handle.Message != "response already recorded" {
		t.Fatalf("handle = %#v, want already recorded response", handle)
	}
	if live := a.subAgentByTaskID(sub.taskID); live != nil {
		t.Fatalf("pending retry rehydrated source task: %#v", live)
	}
	got := a.taskRecordByTaskID(sub.taskID)
	if got == nil || got.LatestInstanceID != "worker-2" || !got.RuntimeParked || got.EscalationCount != 0 || got.EscalationMailboxID != "" {
		t.Fatalf("task record after retry = %#v, want parked instance and cleared escalation", got)
	}
	loaded, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if final := loaded[request.CorrelationID]; final == nil || final.State != agentRequestStateResponded || final.Response == nil || final.Response.DeliveredAt.IsZero() {
		t.Fatalf("persisted request after retry = %#v", final)
	}
}

func TestPendingRecordedAgentResponseStillValidatesSourceLifecycle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*MainAgent, *DurableAgentRequest)
		want  string
		state string
	}{
		{name: "stale source attempt", setup: func(a *MainAgent, request *DurableAgentRequest) {
			a.subs.mu.Lock()
			a.subs.taskRecords[request.SourceTaskID].Attempt++
			a.subs.mu.Unlock()
		}, want: "source attempt is no longer current", state: agentRequestStateOrphaned},
		{name: "terminal source", setup: func(a *MainAgent, request *DurableAgentRequest) {
			a.subs.mu.Lock()
			a.subs.taskRecords[request.SourceTaskID].State = string(SubAgentStateCancelled)
			a.subs.mu.Unlock()
		}, want: "source task is terminal", state: agentRequestStateCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, sub, request := createMainOwnedTestRequest(t)
			response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "answer"}
			seedPendingDurableAgentResponse(t, a, request, response)
			recordAgentResponseDelivery(t, a, sub.instanceID, response)
			tc.setup(a, request)
			_, err := a.NotifySubAgentMessage(context.Background(), response)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			requestResponseAssertsRejectedAndUndelivered(t, a, sub, request.CorrelationID, tc.state)
		})
	}
}

func TestPendingRecordedAgentResponseRejectsStaleOwnerAttempt(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	source := newControllableTestSubAgent(t, a, "task-recorded-source-owned")
	owner := newControllableTestSubAgent(t, a, "task-recorded-owner")
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[source.taskID]; rec != nil {
		rec.OwnerAgentID = owner.instanceID
		rec.OwnerTaskID = owner.taskID
	}
	if rec := a.subs.taskRecords[owner.taskID]; rec != nil {
		rec.State = string(SubAgentStateRunning)
	}
	a.subs.mu.Unlock()
	request, err := a.createAgentRequest(source, tools.AgentRequestPayload{Reason: "choose an API"})
	if err != nil {
		t.Fatalf("createAgentRequest: %v", err)
	}
	response := tools.AgentResponseRequest{TargetTaskID: source.taskID, CorrelationID: request.CorrelationID, Message: "answer"}
	seedPendingDurableAgentResponse(t, a, request, response)
	recordAgentResponseDelivery(t, a, source.instanceID, response)
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[owner.taskID]; rec != nil {
		rec.Attempt++
	}
	a.subs.mu.Unlock()
	ctx := tools.WithTaskID(tools.WithAgentID(context.Background(), owner.instanceID), owner.taskID)
	_, err = a.NotifySubAgentMessage(ctx, response)
	if err == nil || !strings.Contains(err.Error(), "owner attempt is no longer current") {
		t.Fatalf("stale owner attempt error = %v, want owner attempt rejection", err)
	}
	requestResponseAssertsRejectedAndUndelivered(t, a, source, request.CorrelationID, agentRequestStateOrphaned)
}

func TestPendingAgentResponseDeliversWhenDeliveryNotRecorded(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	sub.setState(SubAgentStateWaitingOwner, "choose an API")
	response := tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A"}
	seedPendingDurableAgentResponse(t, a, request, response)

	handle, err := a.NotifySubAgentMessage(context.Background(), response)
	if err != nil {
		t.Fatalf("NotifySubAgentMessage: %v", err)
	}
	if handle.TaskID != sub.taskID {
		t.Fatalf("handle = %#v, want task %s", handle, sub.taskID)
	}
	select {
	case input := <-sub.inputCh:
		if input.Mailbox == nil || input.Mailbox.MessageID != "response-"+request.CorrelationID || input.Mailbox.MessageType != string(AgentMessageTypeResponse) || input.Mailbox.CorrelationID != request.CorrelationID || input.Mailbox.InReplyTo != request.RequestMessageID {
			t.Fatalf("delivered mailbox = %#v, want response %s replying to %s", input.Mailbox, "response-"+request.CorrelationID, request.RequestMessageID)
		}
	default:
		t.Fatal("pending response without recorded delivery was not delivered")
	}
	select {
	case duplicate := <-sub.inputCh:
		t.Fatalf("response was delivered twice: %#v", duplicate.Mailbox)
	default:
	}
	loaded, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if final := loaded[request.CorrelationID]; final == nil || final.State != agentRequestStateResponded || final.Response == nil || final.Response.DeliveredAt.IsZero() {
		t.Fatalf("persisted request after delivery = %#v", final)
	}
}

func TestRespondedAgentRequestUsesDurableTranscriptEvidence(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	request.State = agentRequestStateResponded
	request.Response = &DurableAgentResponse{
		Message: "option A", ResponseID: "response-" + request.CorrelationID, PersistedAt: time.Now(), DeliveredAt: time.Now(),
	}
	a.subs.mu.Lock()
	a.subs.agentRequests[request.CorrelationID] = cloneDurableAgentRequest(request)
	a.subs.mu.Unlock()
	mailbox := &message.MailboxMetadata{MessageID: request.Response.ResponseID, MessageType: string(AgentMessageTypeResponse)}
	if err := a.recoveryManager().PersistMessage(sub.instanceID, message.Message{Role: "user", Content: "option A", Kind: message.KindSubAgentMailbox, Mailbox: mailbox}); err != nil {
		t.Fatal(err)
	}
	if err := a.recoveryManager().PersistMessage("worker-2", message.Message{Role: message.RoleUser, IsCompactionSummary: true, Content: "checkpoint"}); err != nil {
		t.Fatal(err)
	}
	record := cloneDurableTaskRecord(a.taskRecordByTaskID(sub.taskID))
	record.LatestInstanceID = "worker-2"
	record.InstanceHistory = append(record.InstanceHistory, record.LatestInstanceID)
	a.subs.mu.Lock()
	a.subs.taskRecords[sub.taskID] = record
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.mu.Unlock()

	handle, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A",
	})
	if err != nil {
		t.Fatalf("idempotent response: %v", err)
	}
	if handle.Message != "response already recorded" {
		t.Fatalf("handle = %#v", handle)
	}
}

func TestRespondedAgentRequestUsesCompactionReceipt(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	request.State = agentRequestStateResponded
	request.Response = &DurableAgentResponse{
		Message: "option A", ResponseID: "response-" + request.CorrelationID, PersistedAt: time.Now(), DeliveredAt: time.Now(),
	}
	a.subs.mu.Lock()
	a.subs.agentRequests[request.CorrelationID] = cloneDurableAgentRequest(request)
	a.subs.mu.Unlock()
	if err := a.recoveryManager().PersistMessage(sub.instanceID, message.Message{
		Role: message.RoleUser, IsCompactionSummary: true, CompactionResponseReceiptIDs: []string{request.Response.ResponseID},
	}); err != nil {
		t.Fatal(err)
	}
	record := cloneDurableTaskRecord(a.taskRecordByTaskID(sub.taskID))
	record.LatestInstanceID = "worker-compacted"
	record.InstanceHistory = append(record.InstanceHistory, record.LatestInstanceID)
	a.subs.mu.Lock()
	a.subs.taskRecords[sub.taskID] = record
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.mu.Unlock()

	handle, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A",
	})
	if err != nil || handle.Message != "response already recorded" {
		t.Fatalf("idempotent response = (%#v, %v)", handle, err)
	}
}

func TestAgentResponseDeliveryRequiresDurableEvidence(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	request.Response = &DurableAgentResponse{
		Message: "option A", ResponseID: "response-" + request.CorrelationID, PersistedAt: time.Now(),
	}
	mailbox := &message.MailboxMetadata{MessageID: request.Response.ResponseID, MessageType: string(AgentMessageTypeResponse)}
	sub.inputQueueMu.Lock()
	sub.acceptedMailboxIDs = map[string]struct{}{request.Response.ResponseID: {}}
	sub.inputQueueMu.Unlock()
	sub.ctxMgr.Append(message.Message{Role: message.RoleUser, Mailbox: mailbox})

	if recorded, err := a.agentResponseDeliveryRecorded(request); err != nil || recorded {
		t.Fatalf("in-memory transcript must not prove durable delivery: recorded=%v err=%v", recorded, err)
	}
}

func TestRetainAgentRequestsKeepsPendingAndNewestClosed(t *testing.T) {
	records := make(map[string]*DurableAgentRequest, maxRetainedClosedAgentRequests+3)
	for i := range maxRetainedClosedAgentRequests + 2 {
		id := fmt.Sprintf("corr-%d", i+1)
		records[id] = &DurableAgentRequest{CorrelationID: id, State: agentRequestStateResponded, CreatedAt: time.Unix(int64(i+1), 0)}
	}
	records["corr-pending"] = &DurableAgentRequest{CorrelationID: "corr-pending", State: agentRequestStatePending, CreatedAt: time.Unix(1, 0)}
	retained := retainAgentRequests(records)
	if len(retained) != maxRetainedClosedAgentRequests+1 {
		t.Fatalf("retained requests = %d", len(retained))
	}
	if retained["corr-pending"] == nil {
		t.Fatal("pending request was pruned")
	}
	if retained["corr-1"] != nil || retained["corr-2"] != nil {
		t.Fatalf("oldest closed requests were retained: %#v %#v", retained["corr-1"], retained["corr-2"])
	}
	if retained[fmt.Sprintf("corr-%d", maxRetainedClosedAgentRequests+2)] == nil {
		t.Fatal("newest closed request was pruned")
	}
}

func TestPersistAgentRequestStatePrunesMemoryAndDiskTogether(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	records := make(map[string]*DurableAgentRequest, maxRetainedClosedAgentRequests+2)
	for i := range maxRetainedClosedAgentRequests + 1 {
		id := fmt.Sprintf("corr-%d", i+1)
		records[id] = &DurableAgentRequest{
			Version: agentRequestSchemaVersion, CorrelationID: id, RequestMessageID: "msg-" + id,
			SourceTaskID: "task", SourceAttempt: 1, State: agentRequestStateResponded, CreatedAt: time.Unix(int64(i+1), 0),
		}
	}
	pending := &DurableAgentRequest{
		Version: agentRequestSchemaVersion, CorrelationID: "corr-pending", RequestMessageID: "msg-pending",
		SourceTaskID: "task", SourceAttempt: 1, State: agentRequestStatePending, CreatedAt: time.Now(),
	}
	records[pending.CorrelationID] = pending
	if err := a.persistAgentRequestStateLocked(records, pending, agentRequestStateCancelled); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadAgentRequests(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	a.subs.mu.RLock()
	memoryCount := len(a.subs.agentRequests)
	a.subs.mu.RUnlock()
	if memoryCount != maxRetainedClosedAgentRequests || len(loaded) != memoryCount {
		t.Fatalf("memory=%d disk=%d", memoryCount, len(loaded))
	}
}

func TestAgentResponseDoesNotPersistAcrossSessionChange(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	sub.lifecycleMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
			TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "option A",
		})
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		loaded, err := loadAgentRequests(a.sessionDir)
		if err != nil {
			sub.lifecycleMu.Unlock()
			t.Fatal(err)
		}
		if got := loaded[request.CorrelationID]; got != nil && got.Response != nil {
			break
		}
		if time.Now().After(deadline) {
			sub.lifecycleMu.Unlock()
			t.Fatal("response was not durably prepared")
		}
		time.Sleep(time.Millisecond)
	}
	a.admissionPaused.Store(true)
	a.admissionEpoch.Add(1)
	a.resetAgentRequests(nil)
	newSessionDir := t.TempDir()
	a.sessionDir = newSessionDir
	sub.lifecycleMu.Unlock()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "session change") {
		t.Fatalf("error = %v", err)
	}
	if _, err := loadAgentRequests(newSessionDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(newSessionDir, "subagents", "agent-requests.json")); !os.IsNotExist(err) {
		t.Fatalf("new session request ledger stat error = %v", err)
	}
}

func TestAgentResponseExpiresAndOrphansChangedSourceAttempt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*MainAgent, *DurableAgentRequest)
		want  string
		state string
	}{
		{name: "changed attempt", setup: func(a *MainAgent, request *DurableAgentRequest) {
			a.subs.mu.Lock()
			a.subs.taskRecords[request.SourceTaskID].Attempt++
			a.subs.mu.Unlock()
		}, want: "no longer current", state: agentRequestStateOrphaned},
		{name: "terminal source", setup: func(a *MainAgent, request *DurableAgentRequest) {
			a.subs.mu.Lock()
			a.subs.taskRecords[request.SourceTaskID].State = string(SubAgentStateCancelled)
			a.subs.mu.Unlock()
		}, want: "source task is terminal", state: agentRequestStateCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, sub, request := createMainOwnedTestRequest(t)
			tc.setup(a, request)
			_, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{TargetTaskID: sub.taskID, CorrelationID: request.CorrelationID, Message: "answer"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v", err)
			}
			a.subs.mu.RLock()
			state := a.subs.agentRequests[request.CorrelationID].State
			a.subs.mu.RUnlock()
			if state != tc.state {
				t.Fatalf("state = %q, want %q", state, tc.state)
			}
		})
	}
}

// requestResponseAssertsRejectedAndUndelivered is a shared tail for the
// rejection tests below: the ledger entry must stay in its given state and
// nothing may be delivered to the source worker.
func requestResponseAssertsRejectedAndUndelivered(t *testing.T, a *MainAgent, sub *SubAgent, correlationID, wantState string) {
	t.Helper()
	a.subs.mu.RLock()
	state := a.subs.agentRequests[correlationID].State
	a.subs.mu.RUnlock()
	if state != wantState {
		t.Fatalf("request state = %q, want %q", state, wantState)
	}
	select {
	case delivered := <-sub.inputCh:
		t.Fatalf("rejected response was delivered to the worker: %#v", delivered)
	default:
	}
}

// TestAgentResponseRejectsUnknownOrWrongTargetAndStaysPending pins the
// targeted-response rejection branches for a correlation id with no ledger
// record and for a record whose source task is not the requested target. Both
// must reject before any delivery and leave the request pending.
func TestAgentResponseRejectsUnknownOrWrongTargetAndStaysPending(t *testing.T) {
	t.Parallel()
	a, sub, request := createMainOwnedTestRequest(t)
	// No ledger record at all.
	if _, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID, CorrelationID: "corr-999999", Message: "answer",
	}); err == nil || !strings.Contains(err.Error(), "unknown pending request") {
		t.Fatalf("unknown correlation error = %v, want unknown pending request", err)
	}
	requestResponseAssertsRejectedAndUndelivered(t, a, sub, request.CorrelationID, agentRequestStatePending)
	// The record exists, but the caller answers under a different target task.
	if _, err := a.NotifySubAgentMessage(context.Background(), tools.AgentResponseRequest{
		TargetTaskID: sub.taskID + "-other", CorrelationID: request.CorrelationID, Message: "answer",
	}); err == nil || !strings.Contains(err.Error(), "unknown pending request") {
		t.Fatalf("wrong target error = %v, want unknown pending request", err)
	}
	requestResponseAssertsRejectedAndUndelivered(t, a, sub, request.CorrelationID, agentRequestStatePending)
}

// TestAgentResponseRejectsNonOwnerCaller pins the ownership branch: only the
// agent the request is addressed to may answer it. A caller that is neither
// main nor the addressed owner must be rejected before any delivery and must
// not mutate the ledger.
func TestAgentResponseRejectsNonOwnerCaller(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	// The source worker belongs to an owner agent task.
	source := newControllableTestSubAgent(t, a, "task-source-owned")
	owner := newControllableTestSubAgent(t, a, "task-owner-request")
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[source.taskID]; rec != nil {
		rec.OwnerAgentID = owner.instanceID
		rec.OwnerTaskID = owner.taskID
	}
	if rec := a.subs.taskRecords[owner.taskID]; rec != nil {
		rec.State = string(SubAgentStateRunning)
	}
	a.subs.mu.Unlock()
	request, err := a.createAgentRequest(source, tools.AgentRequestPayload{Reason: "choose an API"})
	if err != nil {
		t.Fatalf("createAgentRequest: %v", err)
	}
	if request.TargetTaskID != owner.taskID {
		t.Fatalf("request target = %q, want owner task %q", request.TargetTaskID, owner.taskID)
	}
	// An unrelated live worker tries to answer the request addressed to owner.
	intruder := newControllableTestSubAgent(t, a, "task-intruder")
	ctx := tools.WithTaskID(tools.WithAgentID(context.Background(), intruder.instanceID), intruder.taskID)
	_, err = a.NotifySubAgentMessage(ctx, tools.AgentResponseRequest{
		TargetTaskID: source.taskID, CorrelationID: request.CorrelationID, Message: "answer",
	})
	if err == nil || !strings.Contains(err.Error(), "not owned by caller") {
		t.Fatalf("non-owner response error = %v, want not owned by caller", err)
	}
	requestResponseAssertsRejectedAndUndelivered(t, a, source, request.CorrelationID, agentRequestStatePending)
}

// TestAgentResponseRejectsStaleOwnerAttempt pins the owner-attempt branch of a
// request addressed to a non-main owner: once the owner task moves to a newer
// attempt, an answer to the stale request is orphaned instead of delivered.
func TestAgentResponseRejectsStaleOwnerAttempt(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	source := newControllableTestSubAgent(t, a, "task-source-owner-attempt")
	owner := newControllableTestSubAgent(t, a, "task-owner-attempt")
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[source.taskID]; rec != nil {
		rec.OwnerAgentID = owner.instanceID
		rec.OwnerTaskID = owner.taskID
	}
	if rec := a.subs.taskRecords[owner.taskID]; rec != nil {
		rec.State = string(SubAgentStateRunning)
	}
	a.subs.mu.Unlock()
	request, err := a.createAgentRequest(source, tools.AgentRequestPayload{Reason: "choose an API"})
	if err != nil {
		t.Fatalf("createAgentRequest: %v", err)
	}
	// The addressed owner moves to a fresh attempt before answering.
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[owner.taskID]; rec != nil {
		rec.Attempt++
	}
	a.subs.mu.Unlock()
	ctx := tools.WithTaskID(tools.WithAgentID(context.Background(), owner.instanceID), owner.taskID)
	_, err = a.NotifySubAgentMessage(ctx, tools.AgentResponseRequest{
		TargetTaskID: source.taskID, CorrelationID: request.CorrelationID, Message: "answer",
	})
	if err == nil || !strings.Contains(err.Error(), "owner attempt is no longer current") {
		t.Fatalf("stale owner attempt error = %v, want owner attempt rejection", err)
	}
	requestResponseAssertsRejectedAndUndelivered(t, a, source, request.CorrelationID, agentRequestStateOrphaned)
}
