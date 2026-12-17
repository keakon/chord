package agent

import (
	"context"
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
