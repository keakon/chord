package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tools"
)

func flushTestPersistBounded(t *testing.T, a *MainAgent) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	if !a.persist.flushUntil(timer.C) {
		t.Fatal("timed out waiting for async persistence to drain")
	}
}

func TestFocusedIdleSubAgentManualInputKeepsOriginalText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		content   string
		wantSkill bool
	}{{
		name:    "plain_text",
		content: "plain user input\nwith a second line",
	}, {
		name:      "skill_command",
		content:   "/skill manual-skill",
		wantSkill: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := newTestMainAgent(t, t.TempDir())
			meta := writeTempSkill(t, t.TempDir(), "manual-skill", "Manual workflow.", true)
			parent.SetSkills([]*skill.Meta{meta})
			parent.SetAgentConfigs(map[string]*config.AgentConfig{
				"worker": {
					Name:       "worker",
					Mode:       config.AgentModeSubAgent,
					Permission: parsePermissionNode(t, "skill:\n  '*': allow\n"),
				},
			})
			if got := parent.InvokedSkills(); len(got) != 0 {
				t.Fatalf("main agent InvokedSkills() before input = %+v, want empty", got)
			}
			sub := newControllableTestSubAgent(t, parent, "adhoc-idle-manual")
			sub.setState(SubAgentStateIdle, "idle")
			parent.syncTaskRecordFromSub(sub, "")
			parent.SwitchFocus(sub.instanceID)

			parent.SendUserMessage(tc.content)

			var input pendingUserMessage
			select {
			case input = <-sub.inputCh:
			default:
				t.Fatal("focused idle subagent did not receive input")
			}
			if got := pendingUserMessageText(input); got != tc.content {
				t.Fatalf("queued message = %q, want %q", got, tc.content)
			}
			if !input.FromUser {
				t.Fatal("focused user input was not marked as user input")
			}
			if input.Mailbox != nil {
				t.Fatalf("focused user input carried mailbox metadata: %#v", input.Mailbox)
			}

			sub.appendPendingUserMessage(input)
			flushTestPersistBounded(t, parent)

			msgs := sub.GetMessages()
			if len(msgs) < 1 || msgs[0].Role != message.RoleUser || msgs[0].Content != tc.content || msgs[0].Mailbox != nil {
				t.Fatalf("subagent messages = %+v, want the original user message first", msgs)
			}
			if tc.wantSkill {
				if len(msgs) != 3 || msgs[1].Role != message.RoleAssistant || msgs[2].Role != message.RoleTool || len(msgs[1].ToolCalls) != 1 {
					t.Fatalf("subagent messages = %+v, want user message plus assistant/tool skill pair", msgs)
				}
				if got := sub.InvokedSkills(); len(got) != 1 || got[0].Name != "manual-skill" {
					t.Fatalf("subagent InvokedSkills() = %+v, want manual-skill", got)
				}
			} else {
				if len(msgs) != 1 {
					t.Fatalf("subagent messages = %+v, want only the user message", msgs)
				}
				if got := sub.InvokedSkills(); len(got) != 0 {
					t.Fatalf("subagent InvokedSkills() = %+v, want empty", got)
				}
			}
			parent.SwitchFocus("")
			if got := parent.InvokedSkills(); len(got) != 0 {
				t.Fatalf("main agent InvokedSkills() = %+v, want unchanged", got)
			}
		})
	}
}

func TestReopenedAdmissionPlainUserEventKeepsOriginalText(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-reopened-user-event")
	sub.setState(SubAgentStateRunning, "working")
	a.syncTaskRecordFromSub(sub, "")

	a.handleSubAgentSendMessageEvent(Event{Payload: &SubAgentSendMessagePayload{
		TaskID: sub.taskID, RequestID: "request-1", Message: "keep the original text", Kind: "follow_up",
	}})

	select {
	case input := <-sub.inputCh:
		if got := pendingUserMessageText(input); got != "keep the original text" {
			t.Fatalf("queued message = %q, want %q", got, "keep the original text")
		}
		if !input.FromUser || input.Mailbox != nil {
			t.Fatalf("queued input = %#v, want plain manual input", input)
		}
	default:
		t.Fatal("reopened admission did not deliver the user event")
	}
}

func TestFocusedWaitingOwnerManualReplyKeepsOriginalText(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-waiting-reply")
	sub.setState(SubAgentStateWaitingOwner, "need approval")
	a.syncTaskRecordFromSub(sub, "")
	a.enqueueSubAgentMailbox(SubAgentMailboxMessage{
		MessageID:   "worker-1-1",
		AgentID:     sub.instanceID,
		TaskID:      sub.taskID,
		Kind:        SubAgentMailboxKindDecisionRequired,
		Priority:    SubAgentMailboxPriorityInterrupt,
		Summary:     "need approval",
		RequiresAck: true,
	})
	a.SwitchFocus(sub.instanceID)

	a.SendUserMessage("continue with option B")

	select {
	case input := <-sub.inputCh:
		if got := pendingUserMessageText(input); got != "continue with option B" {
			t.Fatalf("queued message = %q, want %q", got, "continue with option B")
		}
		if !input.FromUser {
			t.Fatal("focused reply was not marked as user input")
		}
		if input.Mailbox != nil {
			t.Fatalf("focused reply carried mailbox metadata: %#v", input.Mailbox)
		}
	default:
		t.Fatal("waiting_owner subagent did not receive the focused reply")
	}
	acks, err := loadSubAgentMailboxAcks(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	ack, ok := acks["worker-1-1"]
	if !ok || ack.ReplyKind != "reply" {
		t.Fatalf("mailbox ack = %#v (present=%v), want a reply acknowledgement", ack, ok)
	}
}

func TestFocusedLongManualInputIsNotReplacedByArtifact(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		waitingOwner bool
	}{
		{name: "running"},
		{name: "waiting_owner_reply", waitingOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newTestMainAgent(t, t.TempDir())
			sub := newControllableTestSubAgent(t, a, "adhoc-long-manual")
			if tc.waitingOwner {
				sub.setState(SubAgentStateWaitingOwner, "need decision")
				a.enqueueSubAgentMailbox(SubAgentMailboxMessage{
					MessageID:   "worker-1-1",
					AgentID:     sub.instanceID,
					TaskID:      sub.taskID,
					Kind:        SubAgentMailboxKindDecisionRequired,
					Priority:    SubAgentMailboxPriorityInterrupt,
					Summary:     "need decision",
					RequiresAck: true,
				})
			} else {
				sub.setState(SubAgentStateRunning, "working")
			}
			a.syncTaskRecordFromSub(sub, "")
			a.SwitchFocus(sub.instanceID)
			long := strings.Repeat("manual user instruction ", 20)
			if len(long) <= replyArtifactPayloadThreshold {
				t.Fatalf("test message length = %d, want > %d", len(long), replyArtifactPayloadThreshold)
			}

			a.SendUserMessage(long)

			var input pendingUserMessage
			select {
			case input = <-sub.inputCh:
			default:
				t.Fatal("focused subagent did not receive the long manual input")
			}
			if got := pendingUserMessageText(input); got != long {
				t.Fatalf("queued message = %q, want the original long user input", got)
			}
			if !input.FromUser || input.Mailbox != nil {
				t.Fatalf("queued input = %#v, want plain user input", input)
			}

			sub.appendPendingUserMessage(input)
			flushTestPersistBounded(t, a)
			msgs := sub.GetMessages()
			if len(msgs) != 1 || msgs[0].Role != message.RoleUser || msgs[0].Content != long || msgs[0].Mailbox != nil {
				t.Fatalf("subagent messages = %#v, want the full original manual input", msgs)
			}
			if sub.LastArtifact().RelPath == "" {
				t.Fatal("manual input lost its reply-tracking artifact metadata")
			}
			if tc.waitingOwner {
				acks, err := loadSubAgentMailboxAcks(a.sessionDir)
				if err != nil {
					t.Fatalf("loadSubAgentMailboxAcks: %v", err)
				}
				ack, ok := acks["worker-1-1"]
				if !ok || ack.ReplyKind != "reply" || ack.ArtifactRelPath == "" || !tools.ValidArtifactID(ack.ArtifactID) {
					t.Fatalf("mailbox ack = %#v (present=%v), want reply metadata with numeric artifact_id", ack, ok)
				}
			}
		})
	}
}

func TestPausedFollowupQueueDistinguishesUserInputFromAgentNotify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		message     string
		parts       []message.ContentPart
		ownerAgent  string
		callerAgent string
		callerTask  string
		withReply   bool
		wantContent string
		wantUser    bool
		wantMailbox bool
		wantParts   int
	}{
		{
			name:        "user_text",
			message:     "raw user follow-up",
			wantContent: "raw user follow-up",
			wantUser:    true,
		},
		{
			name:        "user_text_whitespace",
			message:     "  raw user follow-up\n",
			wantContent: "  raw user follow-up\n",
			wantUser:    true,
		},
		{
			name:      "user_attachment_only",
			parts:     []message.ContentPart{{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("image")}},
			wantUser:  true,
			wantParts: 1,
		},
		{
			name:        "agent_notify",
			message:     "agent follow-up",
			ownerAgent:  "main-owner",
			callerAgent: "main-owner",
			wantContent: "[follow_up] agent follow-up",
			wantMailbox: true,
		},
		{
			name:        "agent_notify_whitespace",
			message:     "  agent follow-up \n",
			ownerAgent:  "main-owner",
			callerAgent: "main-owner",
			wantContent: "[follow_up] agent follow-up",
			wantMailbox: true,
		},
		{
			name:        "agent_notify_main_reply",
			message:     "agent follow-up from main",
			withReply:   true,
			wantContent: "[follow_up] agent follow-up from main",
			wantMailbox: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newTestMainAgent(t, t.TempDir())
			sub := newControllableTestSubAgent(t, a, "adhoc-paused-followup")
			if tc.ownerAgent != "" {
				sub.ownerAgentID = tc.ownerAgent
			}
			sub.setState(SubAgentStateIdle, "paused")
			a.syncTaskRecordFromSub(sub, "")
			a.executionGate = &executiongate.Gate{}
			a.executionGate.Freeze()

			var reply chan subAgentControlResult
			if tc.withReply {
				reply = make(chan subAgentControlResult, 1)
			}
			a.queuePausedFollowup(&SubAgentSendMessagePayload{
				TaskID:        sub.taskID,
				RequestID:     "request-1",
				Message:       tc.message,
				Parts:         tc.parts,
				Kind:          "follow_up",
				CallerAgentID: tc.callerAgent,
				CallerTaskID:  tc.callerTask,
				Reply:         reply,
			})

			wantMailboxAgent := tc.callerAgent
			if wantMailboxAgent == "" {
				wantMailboxAgent = identity.MainAgentID
			}
			inputs := a.pause.parkedInputs[sub.taskID]
			if len(inputs) != 1 {
				t.Fatalf("parked inputs = %#v, want one queued follow-up", inputs)
			}
			parked := inputs[0]
			if parked.Content != tc.wantContent {
				t.Fatalf("parked content = %q, want %q", parked.Content, tc.wantContent)
			}
			if parked.FromUser != tc.wantUser {
				t.Fatalf("parked FromUser = %v, want %v", parked.FromUser, tc.wantUser)
			}
			if (parked.Mailbox != nil) != tc.wantMailbox {
				t.Fatalf("parked Mailbox = %#v, want present=%v", parked.Mailbox, tc.wantMailbox)
			}
			if tc.wantMailbox && (parked.Mailbox.AgentID != wantMailboxAgent || parked.Mailbox.TaskID != tc.callerTask || parked.Mailbox.Kind != "follow_up") {
				t.Fatalf("parked mailbox metadata = %#v", parked.Mailbox)
			}
			if len(parked.Parts) != tc.wantParts {
				t.Fatalf("parked parts = %d, want %d", len(parked.Parts), tc.wantParts)
			}

			sub.llmMu.Lock()
			sub.llmClient = nil
			sub.llmMu.Unlock()
			restored := restorePauseInput(pendingPauseInput(parked, sub.taskID))
			sub.appendPendingUserMessage(restored)
			flushTestPersistBounded(t, a)
			msgs := sub.GetMessages()
			if len(msgs) != 1 {
				t.Fatalf("restored messages = %d, want 1", len(msgs))
			}
			msg := msgs[0]
			if msg.Content != tc.wantContent {
				t.Fatalf("restored content = %q, want %q", msg.Content, tc.wantContent)
			}
			if (msg.Mailbox != nil) != tc.wantMailbox {
				t.Fatalf("restored Mailbox = %#v, want present=%v", msg.Mailbox, tc.wantMailbox)
			}
			if tc.wantMailbox && (msg.Mailbox.AgentID != wantMailboxAgent || msg.Mailbox.TaskID != tc.callerTask || msg.Mailbox.Kind != "follow_up") {
				t.Fatalf("restored mailbox metadata = %#v", msg.Mailbox)
			}
			wantKind := ""
			if tc.wantMailbox {
				wantKind = message.KindSubAgentMailbox
			}
			if msg.Kind != wantKind {
				t.Fatalf("restored kind = %q, want %q", msg.Kind, wantKind)
			}
			if len(msg.Parts) != tc.wantParts {
				t.Fatalf("restored parts = %d, want %d", len(msg.Parts), tc.wantParts)
			}
		})
	}
}

func TestPausedUserFollowupRestoresAsPlainUserMessage(t *testing.T) {
	t.Parallel()
	a, mainProvider := scenarioAgent(t)
	sub := newControllableTestSubAgent(t, a, "sample-task")
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{Content: "Finished.", StopReason: "stop"}}}}
	sub.llmClient.Close()
	providerConfig := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeMessages, Models: map[string]config.ModelConfig{"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}}}}, []string{"test-key"})
	sub.llmClient = llm.NewClient(providerConfig, provider, "test-model", 1024, "")
	sub.setState(SubAgentStateIdle, "paused")
	a.syncTaskRecordFromSub(sub, "")
	a.executionGate = &executiongate.Gate{}
	a.executionGate.Freeze()
	a.pause.restored = true
	a.pause.checkpoint = &recovery.SessionPauseCheckpoint{Identity: testPauseIdentity(a), CheckpointID: "sample-checkpoint", Paused: true, CheckpointComplete: true, FrozenAt: time.Now()}
	a.suspendPendingUserDrain()
	sub.startRunLoop()
	t.Cleanup(func() {
		sub.cancel()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-sub.done:
		case <-timer.C:
			t.Error("timed out waiting for SubAgent run loop to stop")
		}
		sub.llmClient.Close()
	})
	const text = "  Please check the user request\n"
	a.handleSubAgentSendMessageEvent(Event{Payload: &SubAgentSendMessagePayload{Ctx: context.Background(), TaskID: sub.taskID, RequestID: "request-1", Message: text, Kind: "follow_up"}})

	var result sessionPauseResult
	select {
	case evt := <-a.eventCh:
		if evt.Type != eventSessionPauseResumeReady {
			t.Fatalf("unexpected owner event: %s", evt.Type)
		}
		result = evt.Payload.(sessionPauseResult)
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up checkpoint did not finish")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	snapshot, err := a.recoveryManager().Recover()
	if err != nil {
		t.Fatal(err)
	}
	foundInput := false
	for _, input := range snapshot.Pause.PendingInputs {
		if input.RequestID != "request-1" {
			continue
		}
		foundInput = true
		if input.Content != text || !input.FromUser || input.Mailbox != nil || input.Kind != "" {
			t.Fatalf("parked user input = %#v, want plain raw user input", input)
		}
	}
	if !foundInput {
		t.Fatal("paused checkpoint lost the user follow-up")
	}
	a.finishPausedSessionResume(result)
	waitForBlockingStreamProviderCalls(t, provider, 1)
	requests, _ := provider.snapshot()
	foundRequest := false
	for _, msg := range requests[0] {
		if msg.InputRequestID != "request-1" {
			continue
		}
		foundRequest = true
		if msg.Content != text || msg.Mailbox != nil || msg.Kind == message.KindSubAgentMailbox {
			t.Fatalf("restored user message = %#v, want plain user message with original text", msg)
		}
	}
	if !foundRequest {
		t.Fatal("restored user message did not reach the provider request")
	}
	if requests, _ := mainProvider.snapshot(); len(requests) != 0 {
		t.Fatal("targeted follow-up automatically started the main conversation")
	}
}

func TestNotifyLongMessageKeepsSummaryArtifactPayload(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "test")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.tools.Register(tools.ReadArtifactTool{})
	sub := newControllableTestSubAgent(t, a, "adhoc-long-notify")
	sub.setState(SubAgentStateRunning, "working")
	sub.setRuleset(permission.Ruleset{{Permission: tools.NameReadArtifact, Pattern: "*", Action: permission.ActionAllow}})
	a.syncTaskRecordFromSub(sub, "")
	if !visibleArtifactReader(sub.visibleToolNames()) {
		t.Fatal("test SubAgent does not have read_artifact visible")
	}
	long := strings.Repeat("agent notification detail ", 20)
	if len(long) <= replyArtifactPayloadThreshold {
		t.Fatalf("test message length = %d, want > %d", len(long), replyArtifactPayloadThreshold)
	}

	handle, err := a.NotifySubAgent(context.Background(), sub.taskID, long, "follow_up")
	if err != nil {
		t.Fatalf("NotifySubAgent: %v", err)
	}
	if handle.Status != "queued" {
		t.Fatalf("handle.Status = %q, want queued", handle.Status)
	}
	select {
	case input := <-sub.inputCh:
		got := pendingUserMessageText(input)
		if !strings.HasPrefix(got, "[follow_up] Summary: "+truncateMailboxReplySummary(long)+"\nDetailed instruction session artifact artifact_id=\"") {
			t.Fatalf("queued notify message = %q, want summary with alias citation", got)
		}
		if input.Mailbox == nil || input.Mailbox.Kind != "follow_up" || input.FromUser {
			t.Fatalf("queued notify input = %#v, want mailbox metadata and not user input", input)
		}
		requestMessages := []message.Message{{
			Role:    message.RoleUser,
			Content: got,
			Mailbox: input.Mailbox,
			Kind:    input.Kind,
		}}
		artifactIDs := artifactIDsForRequest(requestMessages, sub.visibleToolNames(), nil)
		if len(artifactIDs) != 1 {
			t.Fatalf("SubAgent request artifact IDs = %+v, want the generated follow-up artifact", artifactIDs)
		}
		artifactID := ""
		for id := range artifactIDs {
			artifactID = id
		}
		if !strings.Contains(got, `artifact_id="`+artifactID+`"`) {
			t.Fatalf("queued follow-up artifact citation does not match its structured metadata: %q", got)
		}
		ctx := tools.WithArtifactIDs(
			tools.WithProjectSessionsDir(tools.WithSessionDir(context.Background(), sub.sessionDir), a.artifactProjectSessionsDir()),
			artifactIDs,
		)
		readback, err := (tools.ReadArtifactTool{}).Execute(ctx, []byte(`{"artifact_id":"`+artifactID+`"}`))
		if err != nil || !strings.HasSuffix(readback, strings.TrimSpace(long)+"\n") {
			t.Fatalf("read generated follow-up from resumed SubAgent request: %v, %q", err, readback)
		}
	default:
		t.Fatal("expected the running worker to receive the notified message")
	}
}
