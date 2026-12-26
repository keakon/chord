package tui

import (
	"errors"
	"testing"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func assertProgramStatus(t *testing.T, status tea.ProgramStatus, state tea.ProgramState, kind tea.ProgramStatusKind, message string) {
	t.Helper()
	if status.State != state || status.Kind != kind || status.Message != message {
		t.Fatalf("program status = %+v, want state=%q kind=%q message=%q", status, state, kind, message)
	}
	if status.ID != "" || status.App != programStatusApp || status.Title != "" {
		t.Fatalf("program status identity = %+v, want root app %q without title", status, programStatusApp)
	}
}

func TestDeriveProgramStatusPriority(t *testing.T) {
	tests := []struct {
		name    string
		model   func() *Model
		state   tea.ProgramState
		kind    tea.ProgramStatusKind
		message string
	}{
		{
			name:    "idle",
			model:   func() *Model { return &Model{} },
			state:   tea.ProgramStateIdle,
			message: programStatusMessageIdle,
		},
		{
			name: "done latch",
			model: func() *Model {
				return &Model{programStatusResult: tea.ProgramStateDone}
			},
			state:   tea.ProgramStateDone,
			message: programStatusMessageDone,
		},
		{
			name: "error latch",
			model: func() *Model {
				return &Model{programStatusResult: tea.ProgramStateError}
			},
			state:   tea.ProgramStateError,
			message: programStatusMessageError,
		},
		{
			name: "active work overrides result",
			model: func() *Model {
				return &Model{
					programStatusResult: tea.ProgramStateError,
					activities: map[string]agent.AgentActivityEvent{
						"main": {AgentID: "main", Type: agent.ActivityStreaming},
					},
				}
			},
			state:   tea.ProgramStateWorking,
			message: programStatusMessageWorking,
		},
		{
			name: "main loop is working",
			model: func() *Model {
				return &Model{agent: loopBusyAgentStub{}}
			},
			state:   tea.ProgramStateWorking,
			message: programStatusMessageWorking,
		},
		{
			name: "job only is working",
			model: func() *Model {
				m := NewModelWithSize(nil, 80, 24)
				m.jobsSnapshotValid = true
				m.jobsSnapshotFrame = m.renderFrameGeneration
				m.activeJobsSnapshot = []tools.JobState{{}}
				return &m
			},
			state:   tea.ProgramStateWorking,
			message: programStatusMessageWorking,
		},
		{
			name: "permission overrides work",
			model: func() *Model {
				return &Model{
					activities: map[string]agent.AgentActivityEvent{
						"main": {AgentID: "main", Type: agent.ActivityStreaming},
					},
					confirm: confirmState{request: new(ConfirmRequest)},
				}
			},
			state:   tea.ProgramStateBlocked,
			kind:    tea.ProgramStatusKindPermission,
			message: programStatusMessageWaitingForPermission,
		},
		{
			name: "required question blocks",
			model: func() *Model {
				return &Model{questionRecords: map[string]agent.QuestionSnapshot{
					"q-1": {
						ID:         "q-1",
						Visible:    true,
						Dependency: agent.QuestionDependencyPending,
						Item:       tools.QuestionItem{ResponsePolicy: tools.QuestionPolicyUserRequired},
					},
				}}
			},
			state:   tea.ProgramStateBlocked,
			kind:    tea.ProgramStatusKindQuestion,
			message: programStatusMessageWaitingForAnswer,
		},
		{
			name: "queued required question blocks",
			model: func() *Model {
				return &Model{
					questionRecords: map[string]agent.QuestionSnapshot{
						"q-1": {
							ID:         "q-1",
							Visible:    true,
							Dependency: agent.QuestionDependencyPending,
							Item:       tools.QuestionItem{ResponsePolicy: tools.QuestionPolicyUserRequired},
						},
					},
					pendingDialogs: []pendingDialog{{questionID: "q-1"}},
				}
			},
			state:   tea.ProgramStateBlocked,
			kind:    tea.ProgramStatusKindQuestion,
			message: programStatusMessageWaitingForAnswer,
		},
		{
			name: "handoff blocks",
			model: func() *Model {
				return &Model{pendingDialogs: []pendingDialog{{handoff: new(handoffSelectRequestMsg)}}}
			},
			state:   tea.ProgramStateBlocked,
			kind:    tea.ProgramStatusKindQuestion,
			message: programStatusMessageWaitingForAnswer,
		},
		{
			name: "optional question does not block",
			model: func() *Model {
				return &Model{questionRecords: map[string]agent.QuestionSnapshot{
					"q-1": {
						ID:         "q-1",
						Visible:    true,
						Dependency: agent.QuestionDependencyPending,
						Item:       tools.QuestionItem{ResponsePolicy: tools.QuestionPolicyOptional},
					},
				}}
			},
			state:   tea.ProgramStateIdle,
			message: programStatusMessageIdle,
		},
		{
			name: "timed out required question does not block",
			model: func() *Model {
				return &Model{questionRecords: map[string]agent.QuestionSnapshot{
					"q-1": {
						ID:         "q-1",
						Visible:    true,
						Outcome:    tools.QuestionOutcomeNoResponse,
						Dependency: agent.QuestionDependencyTimedOut,
						Item:       tools.QuestionItem{ResponsePolicy: tools.QuestionPolicyUserRequired},
					},
				}}
			},
			state:   tea.ProgramStateIdle,
			message: programStatusMessageIdle,
		},
		{
			// The user opened this dialog; the job it targets is what reports
			// working, which "job only is working" covers.
			name: "stop job confirmation is neither blocked nor working",
			model: func() *Model {
				return &Model{stopJobConfirm: stopJobConfirmState{jobID: "job-1"}}
			},
			state:   tea.ProgramStateIdle,
			message: programStatusMessageIdle,
		},
		{
			name: "compaction is working",
			model: func() *Model {
				return &Model{
					programStatusResult: tea.ProgramStateDone,
					compactionBgStatus:  compactionBackgroundStatus{Active: true},
				}
			},
			state:   tea.ProgramStateWorking,
			message: programStatusMessageWorking,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertProgramStatus(t, deriveProgramStatus(tt.model()), tt.state, tt.kind, tt.message)
		})
	}
}

func TestGlobalIdleLatchesRootResult(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.activities = map[string]agent.AgentActivityEvent{
		"main": {AgentID: "main", Type: agent.ActivityStreaming},
	}

	m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
}

func TestGlobalIdleDoesNotLatchWhenSuppressedOrWorkRemains(t *testing.T) {
	tests := []struct {
		name  string
		event agent.GlobalIdleEvent
		setup func(*Model)
	}{
		{
			name:  "suppressed",
			event: agent.GlobalIdleEvent{SuppressUserNotification: true},
			setup: func(m *Model) {
				m.activities = map[string]agent.AgentActivityEvent{
					"main": {AgentID: "main", Type: agent.ActivityStreaming},
				}
			},
		},
		{
			name:  "running jobs",
			event: agent.GlobalIdleEvent{RunningJobs: 1},
			setup: func(m *Model) {
				m.activities = map[string]agent.AgentActivityEvent{
					"main": {AgentID: "main", Type: agent.ActivityStreaming},
				}
			},
		},
		{
			name:  "queued continuation",
			event: agent.GlobalIdleEvent{},
			setup: func(m *Model) {
				m.queuedDrafts = []queuedDraft{{Content: "follow up"}}
			},
		},
		{
			name:  "subagent remains active",
			event: agent.GlobalIdleEvent{},
			setup: func(m *Model) {
				m.activities = map[string]agent.AgentActivityEvent{
					"agent-1": {AgentID: "agent-1", Type: agent.ActivityStreaming},
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewModelWithSize(nil, 80, 24)
			tt.setup(&m)
			m.handleAgentEvent(agentEventMsg{event: tt.event})
			if m.programStatusResult != "" {
				t.Fatalf("program status result = %q, want no latch", m.programStatusResult)
			}
		})
	}
}

func TestMainErrorLatchesButSubAgentAndLocalErrorsDoNot(t *testing.T) {
	t.Run("main error", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("main failure")}})
		if m.programStatusResult != "" {
			t.Fatalf("program status result before idle = %q, want no result until the cycle ends", m.programStatusResult)
		}
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateError, "", programStatusMessageError)
	})

	t.Run("subagent error", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{AgentID: "agent-1", Err: errors.New("worker failure")}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})

	t.Run("main reply after forwarded subagent failure", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		// MainAgent forwards a SubAgent failure as a main error event, then
		// handles it and answers.
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("SubAgent agent-1 error: worker failure")}})
		m.handleAgentEvent(agentEventMsg{event: agent.AssistantMessageEvent{Text: "Recovered"}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})

	t.Run("subagent reply does not clear main error", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("main failure")}})
		m.handleAgentEvent(agentEventMsg{event: agent.AssistantMessageEvent{AgentID: "agent-1", Text: "worker reply"}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateError, "", programStatusMessageError)
	})

	t.Run("error outside a work cycle", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("export failed")}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{SuppressUserNotification: true}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)
	})

	t.Run("model switch UI error", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleModelSwitchResult(modelSwitchResultMsg{err: errors.New("switch failed")})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
		if m.programStatusResult == tea.ProgramStateError {
			t.Fatal("model switch UI error must not latch root error")
		}
	})

	t.Run("user input drops a pending error", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("main failure")}})
		m.handleAgentEvent(agentEventMsg{event: agent.UserMessageCommittedEvent{}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})
}

func TestQueuedRequiredQuestionBehindActiveOptionalBlocks(t *testing.T) {
	optional := agent.QuestionSnapshot{
		ID:         "q-opt",
		Visible:    true,
		Dependency: agent.QuestionDependencyPending,
		Item:       tools.QuestionItem{Question: "Optional?", ResponsePolicy: tools.QuestionPolicyOptional},
	}
	required := agent.QuestionSnapshot{
		ID:         "q-req",
		Visible:    true,
		Dependency: agent.QuestionDependencyPending,
		Item:       tools.QuestionItem{Question: "Required?", ResponsePolicy: tools.QuestionPolicyUserRequired},
	}

	m := NewModelWithSize(nil, 80, 24)
	m.questionRecords = map[string]agent.QuestionSnapshot{"q-opt": optional}
	m.question = questionState{request: &QuestionRequest{Item: optional.Item}, requestID: "q-opt"}
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)

	m.questionRecords["q-req"] = required
	m.pendingDialogs = []pendingDialog{{questionID: "q-req"}}
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)
}

func TestSessionSwitchClearsProgramStatusResultAndPendingError(t *testing.T) {
	t.Run("latched error does not follow new session", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("main failure")}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateError, "", programStatusMessageError)

		m.handleAgentEvent(agentEventMsg{event: agent.SessionSwitchStartedEvent{Kind: "new"}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{SuppressUserNotification: true}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)
	})

	t.Run("latched done does not follow resume", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)

		m.handleAgentEvent(agentEventMsg{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "other"}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{SuppressUserNotification: true}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)
	})

	t.Run("pending error from replaced session does not latch in target session", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("export failed before switch")}})
		m.handleAgentEvent(agentEventMsg{event: agent.SessionSwitchStartedEvent{Kind: "resume", SessionID: "other"}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})
}

func TestComposerContentDoesNotReportWorking(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Model)
	}{
		{name: "attachment", setup: func(m *Model) { m.attachments = append(m.attachments, Attachment{}) }},
		{name: "pending clipboard attachment", setup: func(m *Model) { m.clipboardAttachmentPending = true }},
		{name: "editing queued draft", setup: func(m *Model) { m.editingQueuedDraftID = "draft-1" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewModelWithSize(nil, 80, 24)
			tt.setup(&m)
			if !m.hasActiveWorkForIdleReclaim() {
				t.Fatal("composer content must still hold off idle reclaim")
			}
			assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)

			m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
			assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
		})
	}
}

func TestUserInputClearsProgramStatusResultButFocusDoesNot(t *testing.T) {
	m := NewModelWithSize(loopBusyAgentStub{}, 80, 24)
	m.programStatusResult = tea.ProgramStateError
	m.sendDraft(queuedDraft{Content: "continue"})

	if m.programStatusResult != "" {
		t.Fatalf("program status result after dispatch = %q, want cleared", m.programStatusResult)
	}

	m.programStatusResult = tea.ProgramStateDone
	m.setFocusedAgent("agent-1")
	if m.programStatusResult != tea.ProgramStateDone {
		t.Fatalf("program status result after focus change = %q, want retained", m.programStatusResult)
	}
}

func TestUserMessageCommittedClearsProgramStatusResult(t *testing.T) {
	t.Run("main input clears root result and non-modal waits", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.programStatusResult = tea.ProgramStateError
		m.programStatusLoopWaiting = true
		m.programStatusNotifyWaiting = true

		m.handleAgentEvent(agentEventMsg{event: agent.UserMessageCommittedEvent{}})

		if m.programStatusResult != "" || m.programStatusLoopWaiting || m.programStatusNotifyWaiting {
			t.Fatalf("program status after committed main input = {result:%q loop:%t notify:%t}, want cleared",
				m.programStatusResult, m.programStatusLoopWaiting, m.programStatusNotifyWaiting)
		}
	})

	t.Run("subagent input preserves main waits", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.programStatusLoopWaiting = true
		m.programStatusNotifyWaiting = true

		m.handleAgentEvent(agentEventMsg{event: agent.UserMessageCommittedEvent{AgentID: "agent-1"}})

		if !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
			t.Fatalf("subagent committed input cleared main waits: loop=%t notify=%t",
				m.programStatusLoopWaiting, m.programStatusNotifyWaiting)
		}
	})
}

func TestPendingDraftConsumedClearsMainProgramStatusWait(t *testing.T) {
	setWaiting := func(m *Model) {
		m.programStatusResult = tea.ProgramStateDone
		m.programStatusLoopWaiting = true
		m.programStatusNotifyWaiting = true
	}

	t.Run("main draft clears waits and result", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		setWaiting(&m)
		m.handleAgentEvent(agentEventMsg{event: agent.PendingDraftConsumedEvent{
			AgentID: identity.MainAgentID,
			DraftID: "draft-1",
			Parts:   []message.ContentPart{{Type: message.ContentPartText, Text: "continue"}},
		}})

		if m.programStatusResult != "" || m.programStatusLoopWaiting || m.programStatusNotifyWaiting || m.programStatusErrorPending {
			t.Fatalf("program status after main draft consumption = {result:%q error:%t loop:%t notify:%t}, want cleared",
				m.programStatusResult, m.programStatusErrorPending, m.programStatusLoopWaiting, m.programStatusNotifyWaiting)
		}
	})

	t.Run("subagent draft preserves main waits", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		setWaiting(&m)
		m.handleAgentEvent(agentEventMsg{event: agent.PendingDraftConsumedEvent{
			AgentID: "agent-1",
			DraftID: "draft-sub",
			Parts:   []message.ContentPart{{Type: message.ContentPartText, Text: "worker direction"}},
		}})

		if m.programStatusResult != tea.ProgramStateDone || !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
			t.Fatalf("subagent draft consumption cleared main status: result=%q loop=%t notify=%t",
				m.programStatusResult, m.programStatusLoopWaiting, m.programStatusNotifyWaiting)
		}
	})

	t.Run("stale binding does not clear waits", func(t *testing.T) {
		m := NewModelWithSize(&sessionControlAgent{}, 80, 24)
		setWaiting(&m)
		m.handleAgentEvent(agentEventMsg{event: agent.PendingDraftConsumedEvent{
			AgentID: identity.MainAgentID,
			InputID: "input-1",
			Target:  agent.InputTarget{RuntimeID: "stale-runtime", SessionID: "test-session", OwnerTaskID: identity.MainAgentID},
			DraftID: "draft-stale",
			Parts:   []message.ContentPart{{Type: message.ContentPartText, Text: "stale"}},
		}})

		if m.programStatusResult != tea.ProgramStateDone || !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
			t.Fatalf("stale draft consumption cleared main status: result=%q loop=%t notify=%t",
				m.programStatusResult, m.programStatusLoopWaiting, m.programStatusNotifyWaiting)
		}
	})
}

func TestUserInputRequiredNotificationBlocksUntilInputDispatch(t *testing.T) {
	tests := []struct {
		name     string
		message  string
		waitKind string
	}{
		{name: "loop limit", message: "Chord: Loop requires your decision", waitKind: agent.NotificationWaitKindLoop},
		{name: "protocol correction", message: "Chord: notify needs your correction", waitKind: agent.NotificationWaitKindNotify},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewModelWithSize(nil, 80, 24)
			m.programStatusResult = tea.ProgramStateDone

			m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
				Reason:   agent.NotificationReasonUserInputRequired,
				Message:  tt.message,
				WaitKind: tt.waitKind,
			}})

			assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)

			m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
			assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)
			if m.programStatusResult != tea.ProgramStateDone {
				t.Fatalf("GlobalIdleEvent changed result latch to %q, want prior result preserved while blocked", m.programStatusResult)
			}

			m.sendDraft(queuedDraft{Content: "Continue"})
			assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)

			m.agent = loopBusyAgentStub{}
			m.sendDraft(queuedDraft{Content: "Continue"})
			if m.programStatusLoopWaiting || m.programStatusNotifyWaiting {
				t.Fatalf("user input dispatch did not clear non-modal waits: loop=%t notify=%t",
					m.programStatusLoopWaiting, m.programStatusNotifyWaiting)
			}
			if m.programStatusResult != "" {
				t.Fatalf("program status result after input dispatch = %q, want cleared", m.programStatusResult)
			}
		})
	}
}

func TestLoopDisableClearsLoopWaitWithoutClearingNotifyWait(t *testing.T) {
	m := NewModelWithSize(loopBusyAgentStub{}, 80, 24)
	m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
		Reason:   agent.NotificationReasonUserInputRequired,
		Message:  "Chord: Loop requires your decision",
		WaitKind: agent.NotificationWaitKindLoop,
	}})
	m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
		Reason:   agent.NotificationReasonUserInputRequired,
		Message:  "Chord: notify needs your correction",
		WaitKind: agent.NotificationWaitKindNotify,
	}})
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)

	// Loop state transitions while loop remains enabled keep the loop wait.
	m.handleAgentEvent(agentEventMsg{event: agent.LoopStateChangedEvent{}})
	if !m.programStatusLoopWaiting {
		t.Fatal("LoopStateChangedEvent cleared loop wait while loop is still active")
	}

	// Disabling loop (e.g. Esc -> DisableLoopMode) clears loop wait even when idle.
	m.agent = nil
	m.handleAgentEvent(agentEventMsg{event: agent.LoopStateChangedEvent{}})
	if m.programStatusLoopWaiting {
		t.Fatal("disabling loop left programStatusLoopWaiting set")
	}
	if !m.programStatusNotifyWaiting {
		t.Fatal("disabling loop unexpectedly cleared unrelated notify wait")
	}

	// Once notify wait is also resolved, GlobalIdleEvent can latch Done normally.
	m.handleAgentEvent(agentEventMsg{event: agent.AssistantMessageEvent{Text: "Corrected"}})
	m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
}

func TestModalNotificationsDoNotStickAfterDialogCloses(t *testing.T) {
	t.Run("late handoff notification after user cancel", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handoffSelect.requestID = "handoff-1"
		m.closeHandoffSelect()

		m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
			Reason:   agent.NotificationReasonUserInputRequired,
			Message:  "Chord: Handoff requires your decision",
			WaitKind: agent.NotificationWaitKindHandoff,
		}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})

	t.Run("handoff rejected with no eligible targets", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.handleAgentEvent(agentEventMsg{event: agent.HandoffEvent{
			PlanPath:  "/tmp/plan.md",
			RequestID: "handoff-empty",
			AgentID:   "main",
		}})
		m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
			Reason:   agent.NotificationReasonUserInputRequired,
			Message:  "Chord: Handoff requires your decision",
			WaitKind: agent.NotificationWaitKindHandoff,
		}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})

	t.Run("late permission notification after confirm resolved", func(t *testing.T) {
		backend := &sessionControlAgent{}
		m := NewModelWithSize(backend, 80, 24)
		m.handleConfirmRequest(confirmRequestMsg{request: ConfirmRequest{ToolName: tools.NameEdit, RequestID: "req-1"}})
		m.handleAgentEvent(agentEventMsg{event: agent.ConfirmResolvedEvent{
			RequestID: "req-1", Outcome: agent.ConfirmOutcomeApproved,
		}})
		m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
			Reason:   agent.NotificationReasonUserInputRequired,
			Message:  "Chord: Permission confirmation required",
			WaitKind: agent.NotificationWaitKindPermission,
		}})
		m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})

		assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateDone, "", programStatusMessageDone)
	})
}

func TestUnrelatedDialogsAndSubAgentInputPreserveMainNonModalWait(t *testing.T) {
	m := NewModelWithSize(loopBusyAgentStub{}, 80, 24)
	m.handleAgentEvent(agentEventMsg{event: agent.NotificationEvent{
		Reason:   agent.NotificationReasonUserInputRequired,
		Message:  "Chord: Loop requires your decision",
		WaitKind: agent.NotificationWaitKindLoop,
	}})

	// A concurrent SubAgent permission confirmation resolving must not clear main's loop wait.
	m.handleConfirmRequest(confirmRequestMsg{request: ConfirmRequest{ToolName: tools.NameEdit, RequestID: "req-sub", AgentID: "agent-1"}})
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindPermission, programStatusMessageWaitingForPermission)
	m.handleAgentEvent(agentEventMsg{event: agent.ConfirmResolvedEvent{
		RequestID: "req-sub", AgentID: "agent-1", Outcome: agent.ConfirmOutcomeTimeout,
	}})
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)

	// Resolving an unrelated question must not clear main's loop wait.
	m.handleQuestionState(agent.QuestionSnapshot{
		ID:         "q-opt",
		Visible:    true,
		Dependency: agent.QuestionDependencyPending,
		Item:       tools.QuestionItem{Question: "Optional?", ResponsePolicy: tools.QuestionPolicyOptional},
	})
	m.handleQuestionState(agent.QuestionSnapshot{
		ID:         "q-opt",
		Version:    2,
		Visible:    false,
		Outcome:    tools.QuestionOutcomeNoResponse,
		Dependency: agent.QuestionDependencyTimedOut,
		Item:       tools.QuestionItem{Question: "Optional?", ResponsePolicy: tools.QuestionPolicyOptional},
	})
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)

	// Sending input to a focused SubAgent must not clear main's loop wait.
	m.setFocusedAgent("agent-1")
	m.sendDraft(queuedDraft{Content: "continue worker"})
	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMessageWaitingForAnswer)

	next, _ := m.Update(focusedContinueActionMsg{
		action: focusedContinueFromContext,
		target: agent.ConversationTarget{AgentID: "agent-1"},
	})
	m = *next.(*Model)
	if !m.programStatusLoopWaiting {
		t.Fatal("subagent continue cleared main loop wait")
	}
}

func TestExpiredConfirmStopsReportingBlocked(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.pendingDialogs = []pendingDialog{{
		confirm:   &confirmRequestMsg{request: ConfirmRequest{Timeout: time.Second}},
		arrivedAt: time.Now().Add(-2 * time.Second),
	}}

	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateBlocked, tea.ProgramStatusKindPermission, programStatusMessageWaitingForPermission)

	m.prunePendingDialogs()

	assertProgramStatus(t, deriveProgramStatus(&m), tea.ProgramStateIdle, "", programStatusMessageIdle)
}

func TestGlobalIdleDoesNotLatchWhileModalBlockActive(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.confirm.request = new(ConfirmRequest)

	m.handleAgentEvent(agentEventMsg{event: agent.GlobalIdleEvent{}})
	if m.programStatusResult != "" {
		t.Fatalf("GlobalIdleEvent latched %q while permission confirmation was active", m.programStatusResult)
	}
}

func TestViewDerivesProgramStatusForEveryRenderPath(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Model)
	}{
		{
			name: "normal",
			setup: func(m *Model) {
				m.programStatusResult = tea.ProgramStateDone
			},
		},
		{
			name: "frozen",
			setup: func(m *Model) {
				m.renderFreezeActive = true
				m.cachedFrozenView = tea.View{Content: "frozen"}
				m.cachedFrozenViewValid = true
				m.activities = map[string]agent.AgentActivityEvent{
					"main": {AgentID: "main", Type: agent.ActivityStreaming},
				}
			},
		},
		{
			name: "deferred",
			setup: func(m *Model) {
				m.streamRenderDeferred = true
				m.cachedFullView = tea.View{Content: "cached"}
				m.cachedFullViewValid = true
				m.activities = map[string]agent.AgentActivityEvent{
					"main": {AgentID: "main", Type: agent.ActivityStreaming},
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewModelWithSize(nil, 80, 24)
			tt.setup(&m)

			view := m.View()
			if view.ProgramStatus == nil {
				t.Fatal("View.ProgramStatus = nil, want a report")
			}
			wantState := tea.ProgramStateDone
			wantMessage := programStatusMessageDone
			if tt.name != "normal" {
				wantState = tea.ProgramStateWorking
				wantMessage = programStatusMessageWorking
			}
			assertProgramStatus(t, *view.ProgramStatus, wantState, "", wantMessage)
		})
	}
}

func TestQuittingViewClearsProgramStatus(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.quitting = true
	m.renderFreezeActive = true
	m.cachedFrozenView = tea.View{
		Content:       "cached",
		ProgramStatus: new(tea.ProgramStatus{State: tea.ProgramStateWorking, App: programStatusApp}),
	}
	m.cachedFrozenViewValid = true

	view := m.View()
	if view.ProgramStatus != nil {
		t.Fatalf("quitting View.ProgramStatus = %+v, want nil to clear terminal state", view.ProgramStatus)
	}
}

func TestInteractiveAgentDecisionsClearProgramStatusResult(t *testing.T) {
	t.Run("permission confirmation", func(t *testing.T) {
		m := NewModelWithSize(nil, 80, 24)
		m.programStatusResult = tea.ProgramStateError
		m.programStatusLoopWaiting = true
		m.programStatusNotifyWaiting = true
		m.confirm.request = &ConfirmRequest{AgentID: "agent-1"}

		m.handleConfirmAction(confirmDialogAllow)

		if !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
			t.Fatal("subagent confirmation cleared main input waits")
		}
		if m.programStatusResult != "" || m.confirm.request != nil {
			t.Fatalf("program status after confirm = {result:%q confirm:%t}, want cleared", m.programStatusResult, m.confirm.request != nil)
		}
	})

	t.Run("question answer", func(t *testing.T) {
		m := NewModelWithSize(loopBusyAgentStub{}, 80, 24)
		m.programStatusResult = tea.ProgramStateError
		m.question.request = &QuestionRequest{Item: tools.QuestionItem{Question: "Choose"}}
		m.question.requestID = "q-1"

		m.submitQuestionOperation(agent.QuestionOperation{Operation: agent.QuestionOpAnswer, QuestionID: "q-1"})

		if m.programStatusResult != "" {
			t.Fatalf("program status after question answer = %q, want cleared", m.programStatusResult)
		}
	})

	t.Run("handoff cancellation", func(t *testing.T) {
		m := NewModelWithSize(loopBusyAgentStub{}, 80, 24)
		m.programStatusResult = tea.ProgramStateError
		m.handoffSelect.requestID = "handoff-1"

		m.closeHandoffSelect()

		if m.programStatusResult != "" || m.handoffSelect.active() {
			t.Fatalf("program status after handoff decision = {result:%q active:%t}, want cleared", m.programStatusResult, m.handoffSelect.active())
		}
	})
}
