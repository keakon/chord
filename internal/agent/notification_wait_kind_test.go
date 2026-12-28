package agent

import (
	"context"
	"testing"
	"time"
)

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
