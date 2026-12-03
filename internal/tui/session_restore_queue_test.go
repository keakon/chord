package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui/composer"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

// restoredQueueStub reports a pending startup resume and serves the durable
// queue state, so the model follows the same init path as a real
// --continue / --resume startup.
type restoredQueueStub struct {
	*sessionControlAgent
	resumePending    bool
	snapshot         *agent.InputQueueSnapshot
	pending          []recovery.PendingInput
	status           recovery.SessionPauseStatus
	waitingMailboxes []agent.SubAgentMailboxMessage
}

func (s *restoredQueueStub) StartupResumeStatus() (bool, string) {
	return s.resumePending, s.sessionControlAgent.startupResumeID
}
func (s *restoredQueueStub) InputQueueSnapshot() *agent.InputQueueSnapshot { return s.snapshot }
func (s *restoredQueueStub) PendingSessionInputs() []recovery.PendingInput { return s.pending }
func (s *restoredQueueStub) CurrentSessionPauseStatus() recovery.SessionPauseStatus {
	return s.status
}
func (s *restoredQueueStub) WaitingSubAgentMailboxMessages() []agent.SubAgentMailboxMessage {
	return append([]agent.SubAgentMailboxMessage(nil), s.waitingMailboxes...)
}

func restoredQueueSnapshot(target agent.InputTarget, inputs []recovery.PendingInput) *agent.InputQueueSnapshot {
	return &agent.InputQueueSnapshot{
		Target:      target,
		ViewVersion: 1,
		State: &recovery.InputDeliveryState{
			SessionID: target.SessionID,
			Revision:  1,
			Inputs:    inputs,
		},
	}
}

// A restored session must show its durable queue. The agent publishes the
// snapshot while the restore rebuild is still pending, and that rebuild clears
// the drafts it already projected; re-projection must not be discarded just
// because the snapshot carries the same ViewVersion it had before.
func TestRestoredSessionShowsDurableQueuedInputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy recovery.InputDeliveryPolicy
	}{
		{name: "next request", policy: recovery.InputDeliveryNextRequest},
		{name: "after completion", policy: recovery.InputDeliveryAfterCompletion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &sessionControlAgent{messages: []message.Message{{Role: "user", Content: "earlier request"}}}
			backend := &restoredQueueStub{
				sessionControlAgent: base,
				resumePending:       true,
				pending: []recovery.PendingInput{{
					InputID:        "input-1",
					OwnerTaskID:    "main",
					DraftID:        "draft-1",
					Revision:       1,
					Sequence:       1,
					Stage:          recovery.PendingInputStageQueued,
					DeliveryPolicy: tc.policy,
					Content:        "queued follow-up",
					WorkDir:        t.TempDir(),
				}},
			}
			backend.snapshot = restoredQueueSnapshot(base.InputDeliveryTarget(), backend.pending)

			// NewModelWithSize runs the same init path as cmd/chord: it sees the
			// pending resume, so it defers queue restore to the rebuild.
			m := NewModelWithSize(backend, 120, 30)
			if !m.startupRestorePending {
				t.Fatal("model did not observe the pending startup resume")
			}

			// The startup order the agent actually produces: the snapshot the
			// restore publishes, then the switch and restored events, then the
			// loadOnly commit's second publish. The first waitForAgentEvent
			// drains all of them into one batch.
			m.Update(agentEventBatchMsg{
				{event: agent.ToastEvent{Message: "session restored"}},
				{event: agent.InputQueueChangedEvent{Snapshot: backend.snapshot}},
				{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "123"}},
				{event: agent.SessionRestoredEvent{}},
				{event: agent.InputQueueChangedEvent{Snapshot: backend.snapshot}},
			})
			if len(m.queuedDrafts) != 1 {
				t.Fatalf("queued drafts after the batch = %d, want 1", len(m.queuedDrafts))
			}

			m.Update(sessionRestoredRebuildMsg{reason: transcriptRestoreReasonStartup})

			visible := m.visibleQueuedDrafts()
			if len(visible) != 1 {
				t.Fatalf("visible queued drafts after restore = %d, want 1", len(visible))
			}
			draft := visible[0]
			if draft.Content != "queued follow-up" {
				t.Fatalf("queued draft content = %q", draft.Content)
			}
			if !draft.DeliveryManaged || !draft.Mirrored {
				t.Fatalf("queued draft = %+v, want the durable managed input", draft)
			}
			if draft.DeliveryPolicy != tc.policy {
				t.Fatalf("queued draft policy = %q, want %q", draft.DeliveryPolicy, tc.policy)
			}
		})
	}
}

// Both policies are queued at once and each keeps its own presentation: the
// next-request input is runnable on the next send, the follow-up waits for the
// gate. The restored durable input must be projected once, not twice.
func TestRestoredSessionProjectsEachQueuedInputOnce(t *testing.T) {
	base := &sessionControlAgent{messages: []message.Message{{Role: "user", Content: "earlier request"}}}
	inputs := []recovery.PendingInput{
		{InputID: "input-next", OwnerTaskID: "main", DraftID: "draft-next", Revision: 1, Sequence: 1, Stage: recovery.PendingInputStageQueued, DeliveryPolicy: recovery.InputDeliveryNextRequest, Content: "next request", WorkDir: t.TempDir()},
		{InputID: "input-after", OwnerTaskID: "main", DraftID: "draft-after", Revision: 1, Sequence: 2, Stage: recovery.PendingInputStageQueued, DeliveryPolicy: recovery.InputDeliveryAfterCompletion, Content: "after completion", WorkDir: t.TempDir()},
	}
	backend := &restoredQueueStub{
		sessionControlAgent: base,
		resumePending:       true,
		pending:             inputs,
	}
	backend.snapshot = restoredQueueSnapshot(base.InputDeliveryTarget(), inputs)
	m := NewModelWithSize(backend, 120, 30)
	m.Update(agentEventBatchMsg{
		{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "123"}},
		{event: agent.SessionRestoredEvent{}},
		{event: agent.InputQueueChangedEvent{Snapshot: backend.snapshot}},
	})
	m.Update(sessionRestoredRebuildMsg{reason: transcriptRestoreReasonStartup})

	visible := m.visibleQueuedDrafts()
	if len(visible) != 2 {
		t.Fatalf("visible queued drafts = %d, want 2", len(visible))
	}
	byPolicy := make(map[recovery.InputDeliveryPolicy]queuedDraft, len(visible))
	for _, draft := range visible {
		if draft.InputID == "" || !draft.DeliveryManaged {
			t.Fatalf("queued draft = %+v, want the managed durable input", draft)
		}
		if _, dup := byPolicy[draft.DeliveryPolicy]; dup {
			t.Fatalf("policy %q projected twice: %+v", draft.DeliveryPolicy, visible)
		}
		byPolicy[draft.DeliveryPolicy] = draft
	}
	if got := byPolicy[recovery.InputDeliveryNextRequest].DeliveryStatus; got != "Next request" {
		t.Fatalf("next request status = %q", got)
	}
	if got := byPolicy[recovery.InputDeliveryAfterCompletion].DeliveryStatus; !strings.HasPrefix(got, "After completion") {
		t.Fatalf("after completion status = %q", got)
	}
}

// A queued image must survive the restore projection: the attachment stays
// session-owned after the durable write, so the restored draft still carries it.
func TestRestoredSessionShowsQueuedImageAttachment(t *testing.T) {
	imagesDir := filepath.Join(t.TempDir(), "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(images): %v", err)
	}
	imagePath := filepath.Join(imagesDir, "queued-image.png")
	if err := os.WriteFile(imagePath, []byte("image-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile(image): %v", err)
	}
	base := &sessionControlAgent{messages: []message.Message{{Role: "user", Content: "earlier request"}}}
	inputs := []recovery.PendingInput{{
		InputID:        "input-image",
		OwnerTaskID:    "main",
		DraftID:        "draft-image",
		Revision:       1,
		Sequence:       1,
		Stage:          recovery.PendingInputStageQueued,
		DeliveryPolicy: recovery.InputDeliveryNextRequest,
		Content:        "queued image",
		WorkDir:        t.TempDir(),
		Parts: []message.ContentPart{{
			Type:      message.ContentPartImage,
			MimeType:  "image/png",
			FileName:  "queued-image.png",
			ImagePath: imagePath,
		}},
	}}
	backend := &restoredQueueStub{
		sessionControlAgent: base,
		resumePending:       true,
		pending:             inputs,
	}
	backend.snapshot = restoredQueueSnapshot(base.InputDeliveryTarget(), inputs)
	m := NewModelWithSize(backend, 120, 30)
	m.Update(agentEventBatchMsg{
		{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "123"}},
		{event: agent.SessionRestoredEvent{}},
		{event: agent.InputQueueChangedEvent{Snapshot: backend.snapshot}},
	})
	m.Update(sessionRestoredRebuildMsg{reason: transcriptRestoreReasonStartup})

	visible := m.visibleQueuedDrafts()
	if len(visible) != 1 {
		t.Fatalf("visible queued drafts = %d, want 1", len(visible))
	}
	_, images := queuedDraftTextAndImageCount(visible[0])
	if images != 1 {
		t.Fatalf("restored queued image count = %d, want 1", images)
	}
}

func TestAttachmentsFromPartsNumbersImagesIndependentlyOfPDFs(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartPDF, MimeType: "application/pdf", Data: []byte("pdf")},
		{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("png")},
	}
	attachments := attachmentsFromParts(parts)
	if len(attachments) != 2 {
		t.Fatalf("attachmentsFromParts() = %#v, want PDF and image", attachments)
	}
	if got := attachments[1].FileName; got != "image1.png" {
		t.Fatalf("image file name after PDF = %q, want image1.png", got)
	}
}

func TestQueuedDraftRestoresImageReferenceLabelsWithoutDuplicateDisplay(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "queued image"},
		{Type: message.ContentPartText, Text: composer.ImagePlaceholder(1), InlineToken: message.InlineImageTokenMarker},
		{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("image"), FileName: "queued-image.png"},
	}
	draft := queuedDraftFromParts(parts)
	if got := draft.DisplayContent; got != "queued image[queued-image.png]" {
		t.Fatalf("draft display = %q, want the image rendered once", got)
	}
	if strings.Contains(draft.DisplayContent, composer.ImagePlaceholder(1)) {
		t.Fatalf("draft display = %q, want no structural image label", draft.DisplayContent)
	}
	if _, images := queuedDraftTextAndImageCount(draft); images != 1 {
		t.Fatalf("draft image count = %d, want 1", images)
	}

	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeNormal
	m.queuedDrafts = []queuedDraft{draft}
	if rendered := terminaltext.StripANSI(m.renderQueuedDrafts(80, 3)); !strings.Contains(rendered, "queued image[queued-image.png]") || strings.Contains(rendered, composer.ImagePlaceholder(1)) {
		t.Fatalf("draft row = %q, want one image display without the structural label", rendered)
	}
	_ = m.loadQueuedDraftIntoComposer(draft)
	if got := m.input.Value(); got != "queued image[queued-image.png]" {
		t.Fatalf("composer value = %q, want one image token", got)
	}
	if got := m.input.InlinePastes(); len(got) != 1 || got[0].RawContent != composer.ImagePlaceholder(1) {
		t.Fatalf("composer inline tokens = %#v, want one image token", got)
	}
	if got := len(m.attachments); got != 1 || m.attachments[0].FileName != "queued-image.png" {
		t.Fatalf("composer attachments = %#v, want the queued image", m.attachments)
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if got := len(backend.submittedInputs); got != 1 {
		t.Fatalf("SubmitUserInput() calls = %d, want 1", got)
	}
	sent := backend.submittedInputs[0].Parts
	if len(sent) != 3 {
		t.Fatalf("sent parts = %#v, want text, image reference, image", sent)
	}
	if sent[1].Type != message.ContentPartText || sent[1].Text != composer.ImagePlaceholder(1) || sent[1].InlineToken != message.InlineImageTokenMarker {
		t.Fatalf("sent image reference = %#v, want [image1] with the inline marker", sent[1])
	}
	if sent[2].Type != message.ContentPartImage || sent[2].FileName != "queued-image.png" {
		t.Fatalf("sent image = %#v, want the queued image", sent[2])
	}
}

func TestStartupRestoreKeepsQueuedMailboxEvents(t *testing.T) {
	base := &sessionControlAgent{messages: []message.Message{{Role: "user", Content: "earlier request"}}}
	background := agent.SubAgentMailboxMessage{
		MessageID: "job-result-1",
		Kind:      agent.SubAgentMailboxKindBackgroundResult,
		AgentID:   "job-1",
		Summary:   "Build finished",
	}
	progress := agent.SubAgentMailboxMessage{
		MessageID: "worker-progress-1",
		Kind:      agent.SubAgentMailboxKindProgress,
		AgentID:   "worker-1",
		Summary:   "Checking results",
	}
	backend := &restoredQueueStub{
		sessionControlAgent: base,
		resumePending:       true,
	}
	backend.snapshot = restoredQueueSnapshot(base.InputDeliveryTarget(), nil)
	m := NewModelWithSize(backend, 120, 30)

	// A progress row or a spooled result can be absent from the in-memory
	// inbox snapshot even though startup already replayed its durable row.
	m.Update(agentEventBatchMsg{
		{event: agent.MailboxQueuedEvent{Message: background}},
		{event: agent.MailboxQueuedEvent{Message: progress}},
		{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "123"}},
		{event: agent.SessionRestoredEvent{}},
	})
	m.Update(sessionRestoredRebuildMsg{reason: transcriptRestoreReasonStartup})

	visible := m.visibleQueuedMailboxes()
	if len(visible) != 2 || visible[0].MessageID != background.MessageID || visible[1].MessageID != progress.MessageID {
		t.Fatalf("startup queued mailboxes = %+v, want the replayed result and progress", visible)
	}

	next := agent.SubAgentMailboxMessage{
		MessageID: "job-result-2",
		Kind:      agent.SubAgentMailboxKindBackgroundResult,
		AgentID:   "job-2",
		Summary:   "Tests finished",
	}
	m.Update(agentEventBatchMsg{
		{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "456"}},
		{event: agent.MailboxQueuedEvent{Message: next}},
		{event: agent.SessionRestoredEvent{}},
	})
	m.Update(sessionRestoredRebuildMsg{reason: transcriptRestoreReasonSession})
	if got := m.visibleQueuedMailboxes(); len(got) != 1 || got[0].MessageID != next.MessageID {
		t.Errorf("mailboxes after switching sessions = %+v, want only %q", got, next.MessageID)
	}
}

// The rebuild's drop flag is consumed by the re-projection that follows it. A
// backend that publishes no queue leaves nothing to project, so the flag must
// not stay set and keep the ViewVersion guard disabled for the rest of the run.
func TestRestoreClearsProjectionStaleWithoutQueue(t *testing.T) {
	base := &sessionControlAgent{messages: []message.Message{{Role: "user", Content: "earlier request"}}}
	backend := &restoredQueueStub{sessionControlAgent: base, resumePending: true}
	m := NewModelWithSize(backend, 120, 30)
	m.Update(agentEventBatchMsg{
		{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "123"}},
		{event: agent.SessionRestoredEvent{}},
	})
	m.Update(sessionRestoredRebuildMsg{reason: transcriptRestoreReasonStartup})

	if m.inputQueue.projectionStale {
		t.Fatal("projectionStale outlived the restore re-projection point")
	}
}
