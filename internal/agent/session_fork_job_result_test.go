package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type forkJobResultFixture struct {
	agent       *MainAgent
	projectRoot string
}

func newForkJobResultFixture(t *testing.T) forkJobResultFixture {
	t.Helper()
	stopAllJobsForTest(t)
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	a.ctxMgr.RestoreMessages([]message.Message{
		{Role: message.RoleUser, Content: "original request"},
		{
			Role:    message.RoleUser,
			Kind:    message.KindBackgroundResult,
			Content: "previous job result",
			Mailbox: &message.MailboxMetadata{
				MessageID: tools.JobResultMessageID("1"),
				Kind:      string(SubAgentMailboxKindBackgroundResult),
			},
		},
		{Role: message.RoleUser, Content: "fork here"},
		{Role: message.RoleAssistant, Content: "later response"},
	})

	oldSessionDir := a.SessionDir()
	a.handleForkSessionCommand(2)
	if a.SessionDir() == oldSessionDir {
		t.Fatal("handleForkSessionCommand did not create a fork")
	}
	if !hasBackgroundResultForIDContaining(a.GetMessages(), tools.JobResultMessageID("1"), "previous job result") {
		t.Fatal("fork did not retain the prior job result and mailbox ID")
	}
	return forkJobResultFixture{agent: a, projectRoot: projectRoot}
}

func finishForkJobForTest(t *testing.T, a *MainAgent) *tools.JobFinishedPayload {
	t.Helper()
	sender := &capturingJobEventSender{ch: make(chan *tools.JobFinishedPayload, 1)}
	ctx := tools.WithAgentID(context.Background(), a.instanceID)
	ctx = tools.WithSessionDir(ctx, a.SessionDir())
	ctx = tools.WithEventSender(ctx, sender)
	jobID, err := tools.ExecuteJobForTest(ctx, "printf done", "forked background job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	payload := takeJobFinishedPayload(t, sender)
	if payload.BackgroundID != jobID {
		t.Fatalf("finished job id = %q, want allocated id %q", payload.BackgroundID, jobID)
	}
	payload.Message = "the new fork job completed"
	return payload
}

func hasBackgroundResultForIDContaining(messages []message.Message, messageID, content string) bool {
	for _, msg := range messages {
		if msg.Kind == message.KindBackgroundResult && msg.Mailbox != nil &&
			msg.Mailbox.MessageID == messageID && strings.Contains(msg.Content, content) {
			return true
		}
	}
	return false
}

func TestForkedJobResultWithRetainedIDIsDeliveredLive(t *testing.T) {
	fixture := newForkJobResultFixture(t)
	a := fixture.agent
	payload := finishForkJobForTest(t, a)

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: payload})
	a.buildTurnOverlayMessages()
	a.flushPersist()

	messageID := tools.JobResultMessageID(payload.BackgroundID)
	delivered := hasBackgroundResultForIDContaining(a.ctxMgr.Snapshot(), messageID, payload.Message)
	a.setIdleAndDrainPending()
	if !a.isSubAgentMailboxConsumed(messageID) {
		t.Fatalf("live fork result %q was not acknowledged at turn closeout", messageID)
	}
	if tools.JobResultOutboxExists(a.SessionDir(), payload.BackgroundID) {
		t.Fatalf("live fork result outbox %q remains after consumed acknowledgment", payload.BackgroundID)
	}
	if !delivered {
		t.Fatalf("fork turn acknowledged result %q without appending the newly completed job %q to the transcript", messageID, payload.BackgroundID)
	}
}

func TestForkedSessionSeedsJobCounterFromSuccessfulJobToolCalls(t *testing.T) {
	for _, toolName := range []string{tools.NameJobOutput, tools.NameJobKill} {
		t.Run(toolName, func(t *testing.T) {
			stopAllJobsForTest(t)
			a := newTestMainAgent(t, t.TempDir())
			a.markAgentsMDReady()
			a.MarkSkillsReady()
			a.markMCPReady()
			a.ctxMgr.RestoreMessages([]message.Message{
				{Role: message.RoleUser, Content: "original request"},
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID:   "job-reference",
					Name: toolName,
					Args: []byte(`{"job_id":"41"}`),
				}}},
				{Role: message.RoleTool, ToolCallID: "job-reference", ToolStatus: message.ToolStatusSuccess},
				{Role: message.RoleUser, Content: "fork here"},
				{Role: message.RoleAssistant, Content: "later response"},
			})

			a.handleForkSessionCommand(3)
			ctx := tools.WithSessionDir(context.Background(), a.SessionDir())
			jobID, err := tools.ExecuteJobForTest(ctx, "sleep 60", "fork job ID test", nil)
			if err != nil {
				t.Fatalf("start forked-session job: %v", err)
			}
			if jobID != "42" {
				t.Fatalf("forked session job id = %q, want 42 after successful %s reference", jobID, toolName)
			}
		})
	}
}

func TestForkSessionKeepsSourceWhenJobIDFloorMigrationFails(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	a.ctxMgr.RestoreMessages([]message.Message{
		{Role: message.RoleUser, Content: "original request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID:   "job-reference",
			Name: tools.NameJobOutput,
			Args: []byte(`{"job_id":"41"}`),
		}}},
		{Role: message.RoleTool, ToolCallID: "job-reference", ToolStatus: message.ToolStatusSuccess},
		{Role: message.RoleUser, Content: "fork here"},
		{Role: message.RoleAssistant, Content: "later response"},
	})

	sourceDir := a.SessionDir()
	sourceLock := a.sessionLock
	targetDir := ""
	migrationErr := errors.New("job id migration failed")
	a.ensureForkJobIDCounter = func(_ context.Context, sessionDir string, floor uint64) error {
		targetDir = sessionDir
		if floor != 41 {
			t.Errorf("fork job ID floor = %d, want 41", floor)
		}
		return migrationErr
	}

	a.handleForkSessionCommand(3)

	if a.SessionDir() != sourceDir {
		t.Fatalf("active session after failed fork = %q, want source %q", a.SessionDir(), sourceDir)
	}
	if a.sessionLock != sourceLock {
		t.Fatal("failed fork replaced the source session lock")
	}
	if targetDir == "" {
		t.Fatal("fork migration hook did not receive a target session")
	}
	if _, err := os.Stat(targetDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed fork target still exists: stat error = %v", err)
	}
	if _, err := os.Stat(sourceDir); err != nil {
		t.Fatalf("source session was removed after failed fork: %v", err)
	}
}

func TestForkSeedsJobCounterFromSourceHighWaterWithoutStructuredPrefixReference(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()

	sourceDir := a.SessionDir()
	t.Cleanup(func() {
		if _, err := tools.StopAllJobsForSessionSwitch(sourceDir); err != nil {
			t.Errorf("stop source job after fork counter test: %v", err)
		}
	})
	sourceCtx := tools.WithSessionDir(context.Background(), sourceDir)
	sourceJobID, err := tools.ExecuteJobForTest(sourceCtx, "sleep 60", "source background job", nil)
	if err != nil {
		t.Fatalf("start source background job: %v", err)
	}
	sourceHighWater, err := tools.JobIDCounterHighWater(t.Context(), sourceDir)
	if err != nil {
		t.Fatalf("read source job ID high-water: %v", err)
	}
	sourceIDNumber, err := strconv.ParseUint(sourceJobID, 10, 64)
	if err != nil {
		t.Fatalf("parse source job id %q: %v", sourceJobID, err)
	}
	if sourceHighWater != sourceIDNumber {
		t.Fatalf("source job ID high-water = %d, want allocated source ID %d", sourceHighWater, sourceIDNumber)
	}

	a.ctxMgr.RestoreMessages([]message.Message{
		{Role: message.RoleUser, Content: "original request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID:   "shell-background",
			Name: tools.NameShell,
			Args: []byte(`{"command":"sleep 60"}`),
		}}},
		{
			Role:       message.RoleTool,
			ToolCallID: "shell-background",
			ToolStatus: message.ToolStatusSuccess,
			Content:    fmt.Sprintf("[background job %s]", sourceJobID),
		},
		{Role: message.RoleUser, Content: "fork here"},
		{Role: message.RoleAssistant, Content: "later response"},
	})
	if got := structuredJobIDSequenceFloor(a.GetMessages()[:3]); got != 0 {
		t.Fatalf("structured prefix floor = %d, want 0 for a shell background handle", got)
	}

	a.handleForkSessionCommand(3)
	forkDir := a.SessionDir()
	if forkDir == sourceDir {
		t.Fatal("handleForkSessionCommand did not create a fork")
	}
	for _, msg := range a.GetMessages() {
		if msg.Kind == message.KindBackgroundResult {
			t.Fatal("shell background handle unexpectedly created a background result card")
		}
	}
	t.Cleanup(func() {
		if _, err := tools.StopAllJobsForSessionSwitch(forkDir); err != nil {
			t.Errorf("stop fork job after source high-water test: %v", err)
		}
	})

	forkCtx := tools.WithSessionDir(context.Background(), forkDir)
	forkJobID, err := tools.ExecuteJobForTest(forkCtx, "sleep 60", "forked background job", nil)
	if err != nil {
		t.Fatalf("start forked background job: %v", err)
	}
	forkIDNumber, err := strconv.ParseUint(forkJobID, 10, 64)
	if err != nil {
		t.Fatalf("parse fork job id %q: %v", forkJobID, err)
	}
	if forkIDNumber <= sourceIDNumber {
		t.Fatalf("fork job ID = %d, want greater than source high-water %d", forkIDNumber, sourceIDNumber)
	}
}

func TestForkedSessionSeedsCounterFromEffectiveJobToolArgs(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	rawArgs := `{"job_id":"1"}`
	effectiveArgs := `{"job_id":"43"}`
	a.ctxMgr.RestoreMessages([]message.Message{
		{Role: message.RoleUser, Content: "original request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID:   "effective-job-reference",
			Name: tools.NameJobOutput,
			Args: []byte(rawArgs),
		}}},
		{
			Role:       message.RoleTool,
			ToolCallID: "effective-job-reference",
			ToolStatus: message.ToolStatusSuccess,
			Audit: &message.ToolArgsAudit{
				OriginalArgsJSON:  rawArgs,
				EffectiveArgsJSON: effectiveArgs,
			},
		},
		{Role: message.RoleUser, Content: "fork here"},
		{Role: message.RoleAssistant, Content: "later response"},
	})
	sourceDir := a.SessionDir()
	if _, err := os.Stat(filepath.Join(sourceDir, "job-id-sequence")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source unexpectedly has a job ID counter before fork: %v", err)
	}

	a.handleForkSessionCommand(3)
	forkDir := a.SessionDir()
	if forkDir == sourceDir {
		t.Fatal("handleForkSessionCommand did not create a fork")
	}
	t.Cleanup(func() {
		if _, err := tools.StopAllJobsForSessionSwitch(forkDir); err != nil {
			t.Errorf("stop fork job after effective args test: %v", err)
		}
	})

	forkCtx := tools.WithSessionDir(context.Background(), forkDir)
	jobID, err := tools.ExecuteJobForTest(forkCtx, "sleep 60", "forked background job", nil)
	if err != nil {
		t.Fatalf("start forked background job: %v", err)
	}
	idNumber, err := strconv.ParseUint(jobID, 10, 64)
	if err != nil {
		t.Fatalf("parse fork job id %q: %v", jobID, err)
	}
	if idNumber <= 43 {
		t.Fatalf("fork job ID = %d, want greater than effective job ID 43", idNumber)
	}
}

func TestStructuredJobIDSequenceFloorRequiresSuccessfulAssociatedJobToolCalls(t *testing.T) {
	call := message.ToolCall{ID: "job-ref", Name: tools.NameJobOutput, Args: []byte(`{"job_id":"41"}`)}
	for _, tc := range []struct {
		name     string
		messages []message.Message
		want     uint64
	}{
		{
			name: "success associated",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{call}},
				{Role: message.RoleTool, ToolCallID: "job-ref", ToolStatus: message.ToolStatusSuccess},
			},
			want: 41,
		},
		{
			name: "effective args raise raw floor",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID: "job-ref", Name: tools.NameJobOutput, Args: []byte(`{"job_id":"1"}`),
				}}},
				{Role: message.RoleTool, ToolCallID: "job-ref", ToolStatus: message.ToolStatusSuccess, Audit: &message.ToolArgsAudit{
					EffectiveArgsJSON: `{"job_id":"43"}`,
				}},
			},
			want: 43,
		},
		{
			name: "raw args retain higher floor than effective args",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID: "job-ref", Name: tools.NameJobOutput, Args: []byte(`{"job_id":"47"}`),
				}}},
				{Role: message.RoleTool, ToolCallID: "job-ref", ToolStatus: message.ToolStatusSuccess, Audit: &message.ToolArgsAudit{
					EffectiveArgsJSON: `{"job_id":"43"}`,
				}},
			},
			want: 47,
		},
		{
			name: "failed result",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{call}},
				{Role: message.RoleTool, ToolCallID: "job-ref", ToolStatus: message.ToolStatusError, Audit: &message.ToolArgsAudit{
					EffectiveArgsJSON: `{"job_id":"43"}`,
				}},
			},
		},
		{
			name: "unassociated result",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{call}},
				{Role: message.RoleTool, ToolCallID: "other-call", ToolStatus: message.ToolStatusSuccess, Audit: &message.ToolArgsAudit{
					EffectiveArgsJSON: `{"job_id":"43"}`,
				}},
			},
		},
		{
			name: "other tool effective args",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID: "job-ref", Name: tools.NameShell, Args: []byte(`{"command":"sleep 1"}`),
				}}},
				{Role: message.RoleTool, ToolCallID: "job-ref", ToolStatus: message.ToolStatusSuccess, Audit: &message.ToolArgsAudit{
					EffectiveArgsJSON: `{"job_id":"43"}`,
				}},
			},
		},
		{
			name: "non-decimal ID",
			messages: []message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID: "job-ref", Name: tools.NameJobOutput, Args: []byte(`{"job_id":"job-41"}`),
				}}},
				{Role: message.RoleTool, ToolCallID: "job-ref", ToolStatus: message.ToolStatusSuccess},
			},
		},
		{
			name:     "free prose",
			messages: []message.Message{{Role: message.RoleUser, Content: "job_output returned job 41"}},
		},
		{
			name: "shell output",
			messages: []message.Message{{
				Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID: "shell-ref", Name: tools.NameShell, Args: []byte(`{"command":"echo 41"}`),
				}},
			}, {Role: message.RoleTool, ToolCallID: "shell-ref", ToolStatus: message.ToolStatusSuccess, Content: "job 41"}},
		},
		{
			name: "job list output",
			messages: []message.Message{{
				Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
					ID: "list-ref", Name: tools.NameJobList, Args: []byte(`{}`),
				}},
			}, {Role: message.RoleTool, ToolCallID: "list-ref", ToolStatus: message.ToolStatusSuccess, Content: "job 41"}},
		},
		{
			name: "background result mailbox",
			messages: []message.Message{{
				Role:    message.RoleUser,
				Kind:    message.KindBackgroundResult,
				Content: "finished",
				Mailbox: &message.MailboxMetadata{MessageID: tools.JobResultMessageID("43")},
			}},
			want: 43,
		},
		{
			name: "non-decimal mailbox ID",
			messages: []message.Message{{
				Role:    message.RoleUser,
				Kind:    message.KindBackgroundResult,
				Content: "finished",
				Mailbox: &message.MailboxMetadata{MessageID: tools.JobResultMessageID("job-44")},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := structuredJobIDSequenceFloor(tc.messages); got != tc.want {
				t.Fatalf("structuredJobIDSequenceFloor() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestForkedJobResultWithRetainedIDReplaysAfterCrash(t *testing.T) {
	fixture := newForkJobResultFixture(t)
	a := fixture.agent
	payload := finishForkJobForTest(t, a)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: payload})
	a.flushPersist()
	sessionDir := a.SessionDir()
	if !tools.JobResultOutboxExists(sessionDir, payload.BackgroundID) {
		t.Fatalf("job result outbox for %q is missing before simulated crash", payload.BackgroundID)
	}
	row := durableJobResultRow(t, a, payload.BackgroundID)
	if row.MessageID != tools.JobResultMessageID(payload.BackgroundID) {
		t.Fatalf("durable mailbox id = %q, want job result id %q", row.MessageID, tools.JobResultMessageID(payload.BackgroundID))
	}
	persisted, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages before simulated crash: %v", err)
	}
	if !hasBackgroundResultForIDContaining(persisted, tools.JobResultMessageID("1"), "previous job result") {
		t.Fatal("fork transcript lost the retained background result before simulated crash")
	}
	if hasBackgroundResultForIDContaining(persisted, tools.JobResultMessageID(payload.BackgroundID), payload.Message) {
		t.Fatal("new job result reached the transcript before simulated crash")
	}
	a.recoveryManager().Close()

	restored := newTestMainAgentForRestore(t, fixture.projectRoot, sessionDir)
	if err := restored.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	defer restored.recoveryManager().Close()
	restored.mailboxDeliveryPaused.Store(false)
	if !restored.stageNextSubAgentMailboxBatch() {
		messageID := tools.JobResultMessageID(payload.BackgroundID)
		t.Fatalf("restored fork did not stage durable unconsumed job result %q (collides with retained id: %v)", messageID, messageID == tools.JobResultMessageID("1"))
	}
	restored.buildTurnOverlayMessages()

	messageID := tools.JobResultMessageID(payload.BackgroundID)
	if !hasBackgroundResultForIDContaining(restored.ctxMgr.Snapshot(), messageID, payload.Message) {
		t.Fatalf("restored fork transcript does not contain the recovered job %q result (id %s)", payload.BackgroundID, messageID)
	}
}
