package agent

import (
	"context"
	"testing"
	"time"
)

func drainNotificationEvent(t *testing.T, a *MainAgent) NotificationEvent {
	t.Helper()
	for len(a.outputCh) > 0 {
		if evt, ok := (<-a.outputCh).(NotificationEvent); ok {
			return evt
		}
	}
	t.Fatal("expected NotificationEvent on output channel")
	return NotificationEvent{}
}

func TestAwaitConfirmSetsPermissionWaitKind(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	done := make(chan error, 1)
	go func() {
		_, err := a.AwaitConfirm(ctx, "shell", `{}`, 5*time.Second, []string{"shell"}, nil)
		done <- err
	}()

	var sawConfirm bool
	var notif NotificationEvent
	deadline := time.After(2 * time.Second)
	for !sawConfirm {
		select {
		case evt := <-a.outputCh:
			switch e := evt.(type) {
			case ConfirmRequestEvent:
				sawConfirm = true
				a.ResolveConfirm("allow", "", "", "", e.RequestID)
			case NotificationEvent:
				notif = e
			}
		case <-deadline:
			t.Fatal("timed out waiting for ConfirmRequestEvent")
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("AwaitConfirm: %v", err)
	}
	for len(a.outputCh) > 0 {
		if evt, ok := (<-a.outputCh).(NotificationEvent); ok {
			notif = evt
		}
	}
	if notif.Reason != NotificationReasonUserInputRequired || notif.WaitKind != NotificationWaitKindPermission {
		t.Fatalf("notification = %+v, want reason=%q wait_kind=%q", notif, NotificationReasonUserInputRequired, NotificationWaitKindPermission)
	}
}

func TestPendingHandoffSetsHandoffWaitKind(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.turn.PendingToolCalls.Store(1)
	a.pendingHandoff = &HandoffResult{
		CallID:   "call-1",
		PlanPath: "/tmp/plan.md",
		ArgsJSON: `{}`,
		Result:   "ok",
	}

	a.handleToolResult(Event{
		Type:   EventToolResult,
		TurnID: a.turn.ID,
		Payload: &ToolResultPayload{
			CallID: "call-1",
			Name:   "handoff",
			Result: "ok",
		},
	})
	notif := drainNotificationEvent(t, a)
	if notif.Reason != NotificationReasonUserInputRequired || notif.WaitKind != NotificationWaitKindHandoff {
		t.Fatalf("notification = %+v, want reason=%q wait_kind=%q", notif, NotificationReasonUserInputRequired, NotificationWaitKindHandoff)
	}
}
