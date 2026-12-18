package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type retainedJobEventSender struct {
	finished chan *tools.JobFinishedPayload
}

func (s *retainedJobEventSender) SendAgentEvent(eventType, sourceID string, payload any) {
	if eventType != EventJobFinished {
		return
	}
	finished, _ := payload.(*tools.JobFinishedPayload)
	if finished == nil {
		return
	}
	select {
	case s.finished <- finished:
	default:
	}
}

func TestParentCancelRetainsJobResultForTerminalOwner(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-retain")
	sub.setState(SubAgentStateRunning, "working")
	a.syncTaskRecordFromSub(sub, "")

	ctx := tools.WithAgentID(context.Background(), sub.instanceID)
	ctx = tools.WithTaskID(ctx, sub.taskID)
	ctx = tools.WithTaskAttempt(ctx, sub.Attempt())
	ctx = tools.WithSessionDir(ctx, a.SessionDir())
	sender := &retainedJobEventSender{finished: make(chan *tools.JobFinishedPayload, 1)}
	ctx = tools.WithEventSender(ctx, sender)
	jobID, err := tools.ExecuteJobForTest(ctx, "sleep 60", "retained job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	if _, err := a.CancelSubAgent(context.Background(), sub.taskID, "stop the worker"); err != nil {
		t.Fatalf("CancelSubAgent: %v", err)
	}
	var payload *tools.JobFinishedPayload
	select {
	case payload = <-sender.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("parent-cancelled job did not report its terminal result")
	}
	if !payload.RetainForOwner || !payload.ParentCancelled {
		t.Fatalf("finished payload flags = retain %v parent_cancelled %v, want both true", payload.RetainForOwner, payload.ParentCancelled)
	}
	if rec := a.taskRecordByTaskID(sub.taskID); rec == nil || rec.State != string(SubAgentStateCancelled) {
		t.Fatalf("task record = %#v, want cancelled", rec)
	}

	a.handleJobFinished(Event{Type: EventJobFinished, Payload: payload})

	rows, err := loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("load mailbox rows: %v", err)
	}
	var retained *SubAgentMailboxMessage
	for i := range rows {
		if rows[i].BackgroundID == jobID {
			retained = &rows[i]
			break
		}
	}
	if retained == nil {
		t.Fatal("retained job result was not persisted to the mailbox log")
	}
	if !retained.RetainForOwner || retained.OwnerTaskID != sub.taskID || retained.OwnerAgentID != sub.instanceID {
		t.Fatalf("retained row = %#v, want owner task %s and retain flag", retained, sub.taskID)
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(*retained); route != ownedMailboxRouteNone {
		t.Fatalf("terminal owner route = %v, want none (no wake, no main forward)", route)
	}
	if len(a.pendingSubAgentMailboxes) != 0 || a.subAgentInbox.urgent != nil || a.subAgentInbox.normal != nil {
		t.Fatalf("retained result leaked into the main inbox: pending=%d urgent=%d normal=%d", len(a.pendingSubAgentMailboxes), len(a.subAgentInbox.urgent), len(a.subAgentInbox.normal))
	}
}

func TestRetainedJobResultOutboxReplaysOnceAndStaysQueued(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-restored-retained": {
			TaskID:           "task-restored-retained",
			Attempt:          2,
			LatestInstanceID: "worker-restored-retained",
			State:            string(SubAgentStateCompleted),
			RuntimeParked:    true,
			ResumePolicy:     taskResumePolicyExplicitOnly,
		},
	})
	jobID := "job-restored-retained"
	payload := &tools.JobFinishedPayload{
		BackgroundID:    jobID,
		AgentID:         "worker-restored-retained",
		TaskID:          "task-restored-retained",
		TaskAttempt:     1,
		SessionDir:      a.SessionDir(),
		Status:          "cancelled",
		Message:         "sample restored retained output",
		RetainForOwner:  true,
		ParentCancelled: true,
	}
	if _, err := tools.WriteJobResultOutbox(payload); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	outbox, err := tools.LoadJobResultOutbox(a.SessionDir())
	if err != nil || len(outbox) != 1 {
		t.Fatalf("LoadJobResultOutbox() = %d, %v; want one", len(outbox), err)
	}
	a.replayRestoredJobResultOutbox(nil, outbox, nil, nil)
	rows, err := loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	a.replayRestoredJobResultOutbox(rows, outbox, nil, nil)

	rows, err = loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages after replay: %v", err)
	}
	var retained []SubAgentMailboxMessage
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult {
			retained = append(retained, row)
		}
	}
	if len(retained) != 1 {
		t.Fatalf("background_result rows = %d, want the replay deduped by MessageID", len(retained))
	}
	if !retained[0].RetainForOwner || retained[0].Attempt != 1 || retained[0].OwnerTaskID != "task-restored-retained" {
		t.Fatalf("retained row = %#v, want the original owner/attempt and retention flag", retained[0])
	}
	// A restored row must read exactly like the live retained row that was
	// persisted: the attempt header is what tells the owner this output belongs
	// to an attempt that was already cancelled.
	const wantSummary = "Retained result from cancelled attempt 1:\nsample restored retained output"
	if retained[0].Summary != wantSummary {
		t.Fatalf("restored summary = %q, want %q", retained[0].Summary, wantSummary)
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(retained[0]); route != ownedMailboxRouteNone {
		t.Fatalf("restored retained result route = %v, want it to stay queued for a terminal owner", route)
	}
	if !tools.JobResultOutboxExists(a.SessionDir(), jobID) {
		t.Fatal("outbox row was consumed before the retained result reached the owner")
	}
}

// A retained outbox payload can lose its attempt and carry a stale task
// identity: a terminal notification reported after the runtime that knew the
// attempt is gone carries TaskAttempt 0, and a replaced task leaves a TaskID
// that no longer resolves. Live retention resolves the durable record and
// labels the row with its canonical task/instance identity while only a missing
// attempt comes from the record; restore must do the same, or the replayed row
// loses the cancelled-attempt marker and is attached to a task identity that no
// longer exists. A payload with no matching record keeps its own identity and
// attempt.
func TestRetainedJobResultOutboxReplayFallsBackToRecordAttempt(t *testing.T) {
	const (
		recordTaskID     = "task-restored-attempt-fallback"
		recordInstanceID = "worker-restored-attempt-fallback"
	)
	tests := []struct {
		name             string
		taskID           string
		agentID          string
		latestInstanceID string
		noRecord         bool
		payloadAttempt   uint64
		wantAttempt      uint64
		wantTaskID       string
		wantOwnerAgentID string
		wantSummary      string
	}{
		{
			name:             "task record lookup",
			taskID:           recordTaskID,
			agentID:          recordInstanceID,
			latestInstanceID: recordInstanceID,
			wantAttempt:      4,
			wantTaskID:       recordTaskID,
			wantOwnerAgentID: recordInstanceID,
			wantSummary:      "Retained result from cancelled attempt 4:\nsample restored retained output",
		},
		{
			name:             "instance fallback",
			taskID:           recordTaskID + "-replaced",
			agentID:          recordInstanceID,
			latestInstanceID: recordInstanceID,
			wantAttempt:      4,
			wantTaskID:       recordTaskID,
			wantOwnerAgentID: recordInstanceID,
			wantSummary:      "Retained result from cancelled attempt 4:\nsample restored retained output",
		},
		{
			name:             "instance fallback keeps nonzero attempt",
			taskID:           recordTaskID + "-replaced",
			agentID:          recordInstanceID,
			latestInstanceID: recordInstanceID,
			payloadAttempt:   2,
			wantAttempt:      2,
			wantTaskID:       recordTaskID,
			wantOwnerAgentID: recordInstanceID,
			wantSummary:      "Retained result from cancelled attempt 2:\nsample restored retained output",
		},
		{
			name:             "instance fallback without latest instance",
			taskID:           recordTaskID + "-replaced",
			agentID:          recordInstanceID,
			latestInstanceID: "",
			wantAttempt:      4,
			wantTaskID:       recordTaskID,
			wantOwnerAgentID: recordInstanceID,
			wantSummary:      "Retained result from cancelled attempt 4:\nsample restored retained output",
		},
		{
			name:             "no record",
			taskID:           recordTaskID + "-missing",
			agentID:          recordInstanceID + "-missing",
			noRecord:         true,
			wantAttempt:      0,
			wantTaskID:       recordTaskID + "-missing",
			wantOwnerAgentID: recordInstanceID + "-missing",
			wantSummary:      "sample restored retained output",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			if !tt.noRecord {
				rec := &DurableTaskRecord{
					TaskID:           recordTaskID,
					Attempt:          4,
					LatestInstanceID: tt.latestInstanceID,
					State:            string(SubAgentStateCompleted),
					RuntimeParked:    true,
					ResumePolicy:     taskResumePolicyExplicitOnly,
				}
				// The instance lookup matches through history when the record
				// lost its latest instance ID; the row still falls back to the
				// payload agent, as live retention does.
				if tt.latestInstanceID == "" {
					rec.InstanceHistory = []string{recordInstanceID}
				}
				a.setTaskRecords(map[string]*DurableTaskRecord{recordTaskID: rec})
			}
			jobID := "job-restored-attempt-fallback"
			payload := &tools.JobFinishedPayload{
				BackgroundID:    jobID,
				AgentID:         tt.agentID,
				TaskID:          tt.taskID,
				TaskAttempt:     tt.payloadAttempt,
				SessionDir:      a.SessionDir(),
				Status:          "cancelled",
				Message:         "sample restored retained output",
				RetainForOwner:  true,
				ParentCancelled: true,
			}
			if _, err := tools.WriteJobResultOutbox(payload); err != nil {
				t.Fatalf("WriteJobResultOutbox: %v", err)
			}
			outbox, err := tools.LoadJobResultOutbox(a.SessionDir())
			if err != nil || len(outbox) != 1 {
				t.Fatalf("LoadJobResultOutbox() = %d, %v; want one", len(outbox), err)
			}

			a.replayRestoredJobResultOutbox(nil, outbox, nil, nil)

			rows, err := loadSubAgentMailboxMessages(a.SessionDir())
			if err != nil {
				t.Fatalf("loadSubAgentMailboxMessages: %v", err)
			}
			var retained []SubAgentMailboxMessage
			for _, row := range rows {
				if row.Kind == SubAgentMailboxKindBackgroundResult {
					retained = append(retained, row)
				}
			}
			if len(retained) != 1 {
				t.Fatalf("background_result rows = %d, want the replayed row", len(retained))
			}
			if !retained[0].RetainForOwner || retained[0].Attempt != tt.wantAttempt {
				t.Fatalf("retained row = %#v, want attempt %d", retained[0], tt.wantAttempt)
			}
			if retained[0].MessageID != tools.JobResultMessageID(jobID) {
				t.Fatalf("restored message id = %q, want the stable job result id", retained[0].MessageID)
			}
			if retained[0].TaskID != tt.wantTaskID || retained[0].OwnerTaskID != tt.wantTaskID {
				t.Fatalf("restored row task = %q owner task = %q, want canonical task %q", retained[0].TaskID, retained[0].OwnerTaskID, tt.wantTaskID)
			}
			if retained[0].OwnerAgentID != tt.wantOwnerAgentID {
				t.Fatalf("restored owner agent = %q, want %q", retained[0].OwnerAgentID, tt.wantOwnerAgentID)
			}
			if retained[0].Summary != tt.wantSummary {
				t.Fatalf("restored summary = %q, want %q", retained[0].Summary, tt.wantSummary)
			}
		})
	}
}

func TestRetainedJobResultSummaryPrefixesOnlyRetainedCancelledAttempts(t *testing.T) {
	tests := []struct {
		name    string
		payload tools.JobFinishedPayload
		attempt uint64
		want    string
	}{
		{
			name:    "retained cancelled attempt",
			payload: tools.JobFinishedPayload{Message: "sample output", RetainForOwner: true, ParentCancelled: true},
			attempt: 3,
			want:    "Retained result from cancelled attempt 3:\nsample output",
		},
		{
			name:    "ordinary background result",
			payload: tools.JobFinishedPayload{Message: "sample output"},
			attempt: 3,
			want:    "sample output",
		},
		{
			name:    "retained without parent cancel",
			payload: tools.JobFinishedPayload{Message: "sample output", RetainForOwner: true},
			attempt: 3,
			want:    "sample output",
		},
		{
			name:    "parent cancelled without retention",
			payload: tools.JobFinishedPayload{Message: "sample output", ParentCancelled: true},
			attempt: 3,
			want:    "sample output",
		},
		{
			name:    "retained without a resolved attempt",
			payload: tools.JobFinishedPayload{Message: "sample output", RetainForOwner: true, ParentCancelled: true},
			attempt: 0,
			want:    "sample output",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retainedJobResultSummary(&tt.payload, tt.attempt); got != tt.want {
				t.Fatalf("retainedJobResultSummary() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A live parent-cancel retention whose payload lost its attempt still resolves
// the attempt from the durable record, so the header names the attempt the
// result actually belongs to.
func TestRetainParentCancelledJobResultFallsBackToRecordAttempt(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-retain-attempt-fallback": {
			TaskID:           "task-retain-attempt-fallback",
			Attempt:          4,
			LatestInstanceID: "worker-retain-attempt-fallback",
			State:            string(SubAgentStateCancelled),
		},
	})
	jobID := "job-retain-attempt-fallback"
	payload := &tools.JobFinishedPayload{
		BackgroundID:    jobID,
		AgentID:         "worker-retain-attempt-fallback",
		TaskID:          "task-retain-attempt-fallback",
		SessionDir:      a.SessionDir(),
		Status:          "cancelled",
		Message:         "sample retained output",
		RetainForOwner:  true,
		ParentCancelled: true,
	}
	retained, durable := a.retainParentCancelledJobResult(payload, jobID)
	if !retained || !durable {
		t.Fatalf("retainParentCancelledJobResult() = retained %v durable %v, want both true", retained, durable)
	}
	rows, err := loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	var row *SubAgentMailboxMessage
	for i := range rows {
		if rows[i].MessageID == tools.JobResultMessageID(jobID) {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		t.Fatal("retained job result was not persisted to the mailbox log")
	}
	if row.Attempt != 4 {
		t.Fatalf("retained row attempt = %d, want the durable record attempt 4", row.Attempt)
	}
	const wantSummary = "Retained result from cancelled attempt 4:\nsample retained output"
	if row.Summary != wantSummary {
		t.Fatalf("retained summary = %q, want %q", row.Summary, wantSummary)
	}
}

func TestRetainedJobResultRetriesFailedMailboxAppend(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-retained-retry": {
			TaskID:           "task-retained-retry",
			Attempt:          3,
			LatestInstanceID: "worker-retained-retry",
			State:            string(SubAgentStateCompleted),
			RuntimeParked:    true,
			ResumePolicy:     taskResumePolicyExplicitOnly,
		},
	})
	jobID := "job-retained-retry"
	payload := &tools.JobFinishedPayload{
		BackgroundID:    jobID,
		AgentID:         "worker-retained-retry",
		TaskID:          "task-retained-retry",
		TaskAttempt:     3,
		SessionDir:      a.SessionDir(),
		Status:          "cancelled",
		Message:         "sample retry result",
		RetainForOwner:  true,
		ParentCancelled: true,
	}
	if _, err := tools.WriteJobResultOutbox(payload); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	a.retainedJobResultPersistHook = func(*SubAgentMailboxMessage) error {
		return errors.New("transient mailbox write")
	}
	a.handleJobFinished(Event{Type: EventJobFinished, Payload: payload})
	a.retainedJobResultsMu.Lock()
	pending := len(a.retainedJobResults)
	a.retainedJobResultsMu.Unlock()
	if pending != 1 {
		t.Fatalf("pending retained retries = %d, want 1", pending)
	}
	if !tools.JobResultOutboxExists(a.SessionDir(), jobID) {
		t.Fatal("outbox row disappeared while the retained append was failing")
	}

	a.retainedJobResultPersistHook = nil
	a.retryPendingRetainedJobResults()
	rows, err := loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	var retained []SubAgentMailboxMessage
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult {
			retained = append(retained, row)
		}
	}
	if len(retained) != 1 || !retained[0].RetainForOwner {
		t.Fatalf("retained rows after retry = %#v, want one retained result", retained)
	}
	if !tools.JobResultOutboxExists(a.SessionDir(), jobID) {
		t.Fatal("outbox row was consumed before the owner consumed the retained result")
	}
	a.retainedJobResultsMu.Lock()
	pending = len(a.retainedJobResults)
	a.retainedJobResultsMu.Unlock()
	if pending != 0 {
		t.Fatalf("pending retained retries after success = %d, want 0", pending)
	}
}

func TestRetainedJobResultInjectedBeforeTargetedNotifyAttempt(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"fixer": {
			Name:   "fixer",
			Mode:   "subagent",
			Models: map[string][]string{"default": {"test/test-model"}},
		},
	})
	a.SetLLMFactory(func(systemPrompt string, agentModels []string, variant string) (*llm.Client, error) {
		return newTestLLMClient(), nil
	})
	sub := newControllableTestSubAgent(t, a, "task-retained-resume")
	sub.agentDefName = "fixer"
	sub.taskDesc = "fix the parser"
	sub.ctxMgr.Append(message.Message{Role: "user", Content: "fix the parser"})
	if err := a.recoveryManager().PersistMessage(sub.instanceID, message.Message{Role: "user", Content: "fix the parser"}); err != nil {
		t.Fatalf("PersistMessage: %v", err)
	}
	a.handleAgentError(Event{Type: EventAgentError, SourceID: sub.instanceID, Payload: context.DeadlineExceeded})
	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || !isTerminalSubAgentState(SubAgentState(record.State)) {
		t.Fatalf("task record = %#v, want terminal before retention", record)
	}
	oldAttempt := record.Attempt
	oldInstanceID := sub.instanceID

	jobID := "job-retained-attempt"
	payload := &tools.JobFinishedPayload{
		BackgroundID:    jobID,
		AgentID:         oldInstanceID,
		TaskID:          sub.taskID,
		TaskAttempt:     oldAttempt,
		SessionDir:      a.SessionDir(),
		Status:          "cancelled",
		Message:         "sample retained job output",
		RetainForOwner:  true,
		ParentCancelled: true,
	}
	if _, err := tools.WriteJobResultOutbox(payload); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	a.handleJobFinished(Event{Type: EventJobFinished, Payload: payload})
	if !tools.JobResultOutboxExists(a.SessionDir(), jobID) {
		t.Fatal("retained outbox row disappeared before a legal activation")
	}

	handle, err := a.NotifySubAgent(context.Background(), sub.taskID, "continue with the retained result", "correction")
	if err != nil {
		t.Fatalf("NotifySubAgent: %v", err)
	}
	if !handle.Rehydrated {
		t.Fatal("terminal task was not rehydrated for its follow-up")
	}
	restored := a.subAgentByTaskID(sub.taskID)
	if restored == nil {
		t.Fatal("resumed task has no runtime")
	}
	if restored.Attempt() <= oldAttempt {
		t.Fatalf("resumed attempt = %d, want greater than %d", restored.Attempt(), oldAttempt)
	}

	deadline := time.Now().Add(5 * time.Second)
	foundResult := false
	for time.Now().Before(deadline) {
		for _, msg := range restored.ctxMgr.Snapshot() {
			if msg.Kind == message.KindBackgroundResult &&
				strings.Contains(msg.Content, "sample retained job output") &&
				strings.Contains(msg.Content, "cancelled attempt") {
				foundResult = true
				break
			}
		}
		if foundResult {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !foundResult {
		t.Fatal("retained job result was not injected before the resumed attempt's first request")
	}
	for time.Now().Before(deadline) && tools.JobResultOutboxExists(a.SessionDir(), jobID) {
		time.Sleep(10 * time.Millisecond)
	}
	if tools.JobResultOutboxExists(a.SessionDir(), jobID) {
		t.Fatal("retained outbox row was not consumed after the durable injection")
	}
}
