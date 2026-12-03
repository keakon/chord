package agent

import (
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func pumpMainAgentEvents(t *testing.T, a *MainAgent, what string, done func() bool) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for !done() {
		select {
		case evt := <-a.eventCh:
			a.dispatch(evt)
		case <-a.outputCh:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func nextMainAgentEvent(t *testing.T, a *MainAgent, want string) Event {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case evt := <-a.eventCh:
			if evt.Type == want {
				return evt
			}
			a.dispatch(evt)
		case <-a.outputCh:
		case <-deadline.C:
			t.Fatalf("timed out waiting for event %s", want)
		}
	}
}

func queuedDeliveryInputForTest(a *MainAgent, id string) (recovery.PendingInput, bool) {
	if state := a.InputQueueSnapshot().State; state != nil {
		for _, input := range state.Inputs {
			if input.InputID == id {
				return input, true
			}
		}
	}
	return recovery.PendingInput{}, false
}

// Editing a queued row after cancelling the active turn is a new user intent:
// it must outrank the cancel watermark, release the parked drain, and start a
// turn on its own. A policy-only update and an unedited covered row must stay
// parked.
func TestInputDeliveryExplicitEditAfterCancelStartsNewTurn(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	cancelledWork := a.newDeliveryWork(recovery.DeliveryWorkUser)
	a.newTurn(cancelledWork)
	a.recordCommittedUserMessage(message.Message{Role: message.RoleUser, Content: "initial request"})

	oldOrder := a.acceptedRawMessages.Add(1)
	submitted := runDeliveryOperation(t, a, &deliveryOperation{
		acceptedOrder: oldOrder,
		submit: &SubmitInput{
			OperationID:    "queued-before-cancel",
			Target:         a.InputDeliveryTarget(),
			DeliveryPolicy: recovery.InputDeliveryNextRequest,
			Content:        "queued before cancel",
		},
	})
	if submitted.Result != InputQueueCommitted || submitted.InputID == "" {
		t.Fatalf("queued submit: %+v", submitted)
	}

	if !a.CancelCurrentTurn() {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}
	cancelEvt := nextMainAgentEvent(t, a, EventTurnCancelled)
	a.handleTurnCancelled(cancelEvt)
	pumpMainAgentEvents(t, a, "the cancelled turn to settle", func() bool {
		return a.turn == nil && a.delivery.inflight == nil && len(a.delivery.pending) == 0
	})

	if !a.pendingUserDrainSuspended {
		t.Fatal("cancelling the turn did not park the queued drain")
	}
	if current := a.delivery.acceptedOrders[submitted.InputID]; current != oldOrder {
		t.Fatalf("queued accepted order = %d, want %d", current, oldOrder)
	}
	if !a.cancelCoversAcceptedOrder(oldOrder) {
		t.Fatal("the cancel watermark did not cover the queued row")
	}

	queued, exists := queuedDeliveryInputForTest(a, submitted.InputID)
	if !exists || queued.Stage != recovery.PendingInputStageQueued {
		t.Fatalf("queued row after cancel: %+v", queued)
	}
	a.advanceInputDelivery()
	if a.turn != nil {
		t.Fatal("an unedited cancel-covered row started a turn")
	}

	// A policy-only update is not a new intent: it bumps the row revision but
	// keeps the cancel coverage and the parked drain.
	policyRevision := queued.Revision
	if !a.UpdateQueuedInput(UpdateInput{
		OperationID:      "policy-only",
		Target:           a.InputDeliveryTarget(),
		InputID:          submitted.InputID,
		ExpectedRevision: policyRevision,
		DeliveryPolicy:   recovery.InputDeliveryNextRequest,
	}) {
		t.Fatal("policy-only update was not admitted")
	}
	pumpMainAgentEvents(t, a, "the policy-only update to commit", func() bool {
		input, ok := queuedDeliveryInputForTest(a, submitted.InputID)
		return ok && input.Revision == policyRevision+1
	})
	if !a.pendingUserDrainSuspended {
		t.Fatal("a policy-only update released the parked drain")
	}
	if current := a.delivery.acceptedOrders[submitted.InputID]; current != oldOrder {
		t.Fatalf("policy-only update refreshed the accepted order to %d", current)
	}
	if !a.cancelCoversAcceptedOrder(a.delivery.acceptedOrders[submitted.InputID]) {
		t.Fatal("policy-only update cleared the cancel coverage")
	}
	a.advanceInputDelivery()
	if a.turn != nil {
		t.Fatal("a policy-only update started a turn")
	}

	// The cancelled turn may have left a request boundary or permit behind.
	// Neither can resume without a turn, and both must not swallow the advance
	// scheduled by the edit.
	a.delivery.request = &deliveryRequest{turnID: cancelEvt.TurnID}
	a.delivery.permit = &deliveryOperation{resumePermitted: func() bool { return false }}
	a.delivery.restoredHeld = true

	edited, ok := queuedDeliveryInputForTest(a, submitted.InputID)
	if !ok {
		t.Fatal("queued row disappeared before the edit")
	}
	if !a.UpdateQueuedInput(UpdateInput{
		OperationID:      "content-edit",
		Target:           a.InputDeliveryTarget(),
		InputID:          submitted.InputID,
		ExpectedRevision: edited.Revision,
		DeliveryPolicy:   recovery.InputDeliveryNextRequest,
		Content:          new("edited after cancel"),
	}) {
		t.Fatal("content edit was not admitted")
	}
	pumpMainAgentEvents(t, a, "the content edit to commit", func() bool {
		return !a.pendingUserDrainSuspended && a.delivery.acceptedOrders[submitted.InputID] > oldOrder
	})
	if a.delivery.request != nil || a.delivery.permit != nil {
		t.Fatalf("stale turn boundary survived the edit: request=%v permit=%v", a.delivery.request != nil, a.delivery.permit != nil)
	}
	if a.delivery.restoredHeld {
		t.Fatal("content edit left the restored hold in place")
	}
	newOrder := a.delivery.acceptedOrders[submitted.InputID]
	if a.cancelCoversAcceptedOrder(newOrder) {
		t.Fatalf("edited accepted order %d is still covered by cancel watermark %d", newOrder, a.cancelUpTo.Load())
	}

	pumpMainAgentEvents(t, a, "the edited input to start a turn", func() bool {
		return a.turn != nil
	})
	pumpMainAgentEvents(t, a, "the edited permit to settle", func() bool {
		return a.delivery.inflight == nil && len(a.delivery.pending) == 0
	})
	if a.turn == nil || a.turn.DeliveryWorkID == cancelledWork {
		t.Fatalf("edit did not start an independent turn: %+v", a.turn)
	}
	started, ok := queuedDeliveryInputForTest(a, submitted.InputID)
	if !ok || started.Stage != recovery.PendingInputStageStarted || started.WorkID != a.turn.DeliveryWorkID {
		t.Fatalf("edited input was not started: %+v", started)
	}
	found := false
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.Role == message.RoleUser && msg.InputID == submitted.InputID && msg.Content == "edited after cancel" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("edited content did not reach the transcript")
	}
}

// A cancellation can be deferred while a tool result is being persisted. If
// the edit commits before that closeout, the closeout must still recognize the
// newer accepted order and release the queue it is about to park.
func TestInputDeliveryEditCommitBeforeDeferredCancelCloseout(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	cancelledWork := a.newDeliveryWork(recovery.DeliveryWorkUser)
	a.newTurn(cancelledWork)
	a.recordCommittedUserMessage(message.Message{Role: message.RoleUser, Content: "initial request"})

	oldOrder := a.acceptedRawMessages.Add(1)
	submitted := runDeliveryOperation(t, a, &deliveryOperation{
		acceptedOrder: oldOrder,
		submit: &SubmitInput{
			OperationID:    "queued-before-cancel",
			Target:         a.InputDeliveryTarget(),
			DeliveryPolicy: recovery.InputDeliveryNextRequest,
			Content:        "queued before cancel",
		},
	})
	if submitted.Result != InputQueueCommitted || submitted.InputID == "" {
		t.Fatalf("queued submit: %+v", submitted)
	}

	a.turn.deliveryPending.Store(true)
	if !a.CancelCurrentTurn() {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}
	cancelEvt := nextMainAgentEvent(t, a, EventTurnCancelled)
	a.handleTurnCancelled(cancelEvt)
	if a.turn == nil || a.turn.deliveryCancel == nil {
		t.Fatal("cancellation was not deferred behind the delivery commit")
	}

	queued, exists := queuedDeliveryInputForTest(a, submitted.InputID)
	if !exists {
		t.Fatal("queued row disappeared before the edit")
	}
	if !a.UpdateQueuedInput(UpdateInput{
		OperationID:      "edit-before-closeout",
		Target:           a.InputDeliveryTarget(),
		InputID:          submitted.InputID,
		ExpectedRevision: queued.Revision,
		DeliveryPolicy:   recovery.InputDeliveryNextRequest,
		Content:          new("edited before cancel closeout"),
	}) {
		t.Fatal("content edit was not admitted")
	}
	pumpMainAgentEvents(t, a, "the edit to commit before cancellation closeout", func() bool {
		input, found := queuedDeliveryInputForTest(a, submitted.InputID)
		return found && input.Revision == queued.Revision+1
	})
	newOrder := a.delivery.acceptedOrders[submitted.InputID]
	if newOrder <= oldOrder || a.cancelCoversAcceptedOrder(newOrder) {
		t.Fatalf("edit order %d did not outrank cancel watermark %d", newOrder, a.cancelUpTo.Load())
	}
	if a.turn == nil || a.turn.deliveryCancel == nil {
		t.Fatal("the edited turn was unexpectedly closed before its delivery acknowledgment")
	}

	a.turn.deliveryPending.Store(false)
	deferred := *a.turn.deliveryCancel
	a.handleTurnCancelled(deferred)
	if a.pendingUserDrainSuspended {
		t.Fatal("cancellation closeout parked the newer edited input")
	}

	pumpMainAgentEvents(t, a, "the committed edit to start after cancellation closeout", func() bool {
		return a.turn != nil && a.turn.DeliveryWorkID != cancelledWork
	})
	pumpMainAgentEvents(t, a, "the edited input permit to settle", func() bool {
		return a.delivery.inflight == nil && len(a.delivery.pending) == 0
	})
	started, ok := queuedDeliveryInputForTest(a, submitted.InputID)
	if !ok || started.Stage != recovery.PendingInputStageStarted || started.WorkID != a.turn.DeliveryWorkID {
		t.Fatalf("edited input was not started: %+v", started)
	}
	found := false
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.Role == message.RoleUser && msg.InputID == submitted.InputID && msg.Content == "edited before cancel closeout" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("edited content did not reach the transcript")
	}
}

func TestInputDeliveryStalePermitCancellationSchedulesAdvance(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	oldWork := a.newDeliveryWork(recovery.DeliveryWorkUser)
	a.newTurn(oldWork)
	a.recordCommittedUserMessage(message.Message{Role: message.RoleUser, Content: "initial request"})

	oldOrder := a.acceptedRawMessages.Add(1)
	submitted := runDeliveryOperation(t, a, &deliveryOperation{
		acceptedOrder: oldOrder,
		submit: &SubmitInput{
			OperationID:    "queued-before-cancel",
			Target:         a.InputDeliveryTarget(),
			DeliveryPolicy: recovery.InputDeliveryNextRequest,
			Content:        "queued before cancel",
		},
	})
	if submitted.Result != InputQueueCommitted || submitted.InputID == "" {
		t.Fatalf("queued submit: %+v", submitted)
	}

	a.turn.deliveryPending.Store(true)
	a.delivery.request = &deliveryRequest{turnID: a.turn.ID, turnEpoch: a.turn.Epoch}
	a.delivery.permit = &deliveryOperation{resumePermitted: func() bool { return false }}
	a.delivery.acceptedOrders[submitted.InputID] = oldOrder
	a.suspendPendingUserDrain()
	if !a.CancelCurrentTurn() {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}
	cancelEvt := nextMainAgentEvent(t, a, EventTurnCancelled)
	a.handleTurnCancelled(cancelEvt)
	if a.turn == nil || a.turn.deliveryCancel == nil {
		t.Fatal("cancellation was not deferred behind the delivery commit")
	}
	a.turn.deliveryPending.Store(false)
	deferred := *a.turn.deliveryCancel
	a.handleTurnCancelled(deferred)
	if !a.pendingUserDrainSuspended {
		t.Fatal("cancellation should keep the old covered input parked")
	}
	if a.delivery.request == nil {
		t.Fatal("cancellation cleared the request boundary before a newer intent existed")
	}
	if a.delivery.permit == nil {
		t.Fatal("expected stale permit awaiting the next advance")
	}

	queued, exists := queuedDeliveryInputForTest(a, submitted.InputID)
	if !exists {
		t.Fatal("queued row disappeared before the edit")
	}
	if !a.UpdateQueuedInput(UpdateInput{
		OperationID:      "edit-after-cancel",
		Target:           a.InputDeliveryTarget(),
		InputID:          submitted.InputID,
		ExpectedRevision: queued.Revision,
		DeliveryPolicy:   recovery.InputDeliveryNextRequest,
		Content:          new("edited after cancel"),
	}) {
		t.Fatal("content edit was not admitted")
	}
	pumpMainAgentEvents(t, a, "the edit to commit", func() bool {
		input, found := queuedDeliveryInputForTest(a, submitted.InputID)
		return found && input.Revision == queued.Revision+1
	})
	pumpMainAgentEvents(t, a, "the edited request to start after stale boundary cleanup", func() bool {
		return a.turn != nil && a.turn.DeliveryWorkID != oldWork
	})
	pumpMainAgentEvents(t, a, "the edited input permit to settle", func() bool {
		return a.delivery.inflight == nil && len(a.delivery.pending) == 0
	})
	if a.delivery.permit != nil || a.delivery.request != nil {
		t.Fatal("edit commit did not discard the cancelled turn's permit and request")
	}
	started, exists := queuedDeliveryInputForTest(a, submitted.InputID)
	if !exists || started.Stage != recovery.PendingInputStageStarted || started.WorkID != a.turn.DeliveryWorkID {
		t.Fatalf("edited input was not started: %+v", started)
	}
}
