package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequestValidateBounds(t *testing.T) {
	valid := Request{Version: ProtocolVersion, Type: RequestType, EventID: "event-1", Kind: KindNotice, Summary: "Ready"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid request: %v", err)
	}
	tests := []struct {
		name    string
		request Request
	}{
		{name: "missing id", request: Request{Version: ProtocolVersion, Type: RequestType, Kind: KindNotice, Summary: "Ready"}},
		{name: "unknown kind", request: Request{Version: ProtocolVersion, Type: RequestType, EventID: "event-1", Kind: "unknown", Summary: "Ready"}},
		{name: "large id", request: Request{Version: ProtocolVersion, Type: RequestType, EventID: strings.Repeat("x", MaxEventIDBytes+1), Kind: KindNotice, Summary: "Ready"}},
		{name: "large summary", request: Request{Version: ProtocolVersion, Type: RequestType, EventID: "event-1", Kind: KindNotice, Summary: strings.Repeat("x", MaxSummaryBytes+1)}},
		{name: "large path", request: Request{Version: ProtocolVersion, Type: RequestType, EventID: "event-1", Kind: KindNotice, Summary: "Ready", Path: strings.Repeat("x", MaxPathBytes+1)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.request.Validate(); err == nil {
				t.Fatal("Validate() error = nil, want an error")
			}
		})
	}
}

func TestReceiverCapabilityLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	calls := make(chan CapabilityBinding, 2)
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(_ context.Context, binding CapabilityBinding, _ Request) (DeliveryResult, error) {
			calls <- binding
			return DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	binding := CapabilityBinding{
		RuntimeID:    "runtime-1",
		SessionDir:   "/session-1",
		SessionEpoch: 3,
		OwnerID:      "owner-1",
		TaskID:       "task-1",
		Attempt:      2,
		SourceJob:    "job-1",
	}
	capability, err := receiver.Issue(binding)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	request := Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"}
	if err := Send(ctx, capability.Endpoint, capability.Token, request); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case got := <-calls:
		if got != binding {
			t.Fatalf("handler binding = %+v, want %+v", got, binding)
		}
	case <-ctx.Done():
		t.Fatal("handler was not called before timeout")
	}
	receiver.Revoke(capability)
	if err := Send(ctx, capability.Endpoint, capability.Token, request); err == nil {
		t.Fatal("Send with revoked capability succeeded")
	}
}

func TestReceiverRevokeSessionInvalidatesCapability(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var handled atomic.Bool
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(context.Context, CapabilityBinding, Request) (DeliveryResult, error) {
			handled.Store(true)
			return DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: "/session-1", SessionEpoch: 1, OwnerID: "owner-1", SourceJob: "job-1",
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	receiver.RevokeSession("/session-1", 1)
	err = Send(ctx, capability.Endpoint, capability.Token, Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"})
	if err == nil || !strings.Contains(err.Error(), "invalid or revoked") {
		t.Fatalf("Send error = %v, want revoked capability rejection", err)
	}
	if handled.Load() {
		t.Fatal("handler ran for a stale capability")
	}
	if _, ok := receiver.lookupCapability(capability.Token); ok {
		t.Fatal("RevokeSession retained capability")
	}
}

func TestReceiverRateLimitIsBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID:                      "runtime-1",
		MaxRequestsSec:                 10,
		MaxRequestsPerCapabilityPerSec: 1,
		Handler: func(context.Context, CapabilityBinding, Request) (DeliveryResult, error) {
			return DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: "/session-1", OwnerID: "owner-1", SourceJob: "job-1",
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	otherCapability, err := receiver.Issue(CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: "/session-1", OwnerID: "owner-2", SourceJob: "job-2",
	})
	if err != nil {
		t.Fatalf("Issue second capability: %v", err)
	}
	request := Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"}
	if err := Send(ctx, capability.Endpoint, capability.Token, request); err != nil {
		t.Fatalf("first Send: %v", err)
	}
	if err := Send(ctx, otherCapability.Endpoint, otherCapability.Token, request); err != nil {
		t.Fatalf("other capability Send: %v", err)
	}
	if err := Send(ctx, capability.Endpoint, capability.Token, request); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("second Send for one capability error = %v, want rate-limit rejection", err)
	}
}

func TestReceiverGlobalRateLimitIsBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID:                      "runtime-1",
		MaxRequestsSec:                 1,
		MaxRequestsPerCapabilityPerSec: 10,
		Handler: func(context.Context, CapabilityBinding, Request) (DeliveryResult, error) {
			return DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	first, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue first capability: %v", err)
	}
	second, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-2", SourceJob: "job-2"})
	if err != nil {
		t.Fatalf("Issue second capability: %v", err)
	}
	request := Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"}
	if err := Send(ctx, first.Endpoint, first.Token, request); err != nil {
		t.Fatalf("first capability Send: %v", err)
	}
	if err := Send(ctx, second.Endpoint, second.Token, request); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("second capability Send error = %v, want global rate-limit rejection", err)
	}
}

func TestReceiverReportsUnknownHandlerOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID:       "runtime-1",
		RequestDeadline: 25 * time.Millisecond,
		Handler: func(ctx context.Context, _ CapabilityBinding, _ Request) (DeliveryResult, error) {
			<-ctx.Done()
			return DeliveryResult{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, ctx.Err())
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	err = Send(ctx, capability.Endpoint, capability.Token, Request{
		EventID: "event-1", Kind: KindNotice, Summary: "Ready",
	})
	if err == nil || !IsOutcomeUnknown(err) || !strings.Contains(err.Error(), "same event_id") {
		t.Fatalf("Send error = %v, want unknown outcome with retry guidance", err)
	}
}

func TestDecodeStrictRejectsUnknownAndTrailingValues(t *testing.T) {
	var request Request
	for _, raw := range []string{
		`{"version":1,"type":"script_notification","unknown":true}`,
		`{"version":1,"type":"script_notification"} {}`,
	} {
		if err := decodeStrict([]byte(raw), &request); err == nil {
			t.Fatalf("decodeStrict(%s) error = nil", raw)
		}
	}
	if err := decodeStrict([]byte(`{"version":1,"type":"script_notification"}`), &request); err != nil {
		t.Fatalf("decodeStrict(valid): %v", err)
	}
}

func TestReceiverTreatsUnmarkedHandlerErrorAsRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(context.Context, CapabilityBinding, Request) (DeliveryResult, error) {
			return DeliveryResult{}, fmt.Errorf("stale capability: %w", context.DeadlineExceeded)
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	err = Send(ctx, capability.Endpoint, capability.Token, Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"})
	if sendErr, ok := errors.AsType[*SendError](err); !ok || sendErr.Outcome != SendRejected {
		t.Fatalf("Send error = %v, want a rejection: only ErrOutcomeUnknown marks an unknown outcome", err)
	}
}

func TestReceiverLimitsInFlightRequestsPerCapability(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID:                "runtime-1",
		MaxInFlightPerCapability: 1,
		Handler: func(ctx context.Context, binding CapabilityBinding, _ Request) (DeliveryResult, error) {
			if binding.SourceJob == "job-1" {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	busy, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue busy: %v", err)
	}
	other, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-2", SourceJob: "job-2"})
	if err != nil {
		t.Fatalf("Issue other: %v", err)
	}
	request := Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"}
	firstDone := make(chan error, 1)
	go func() { firstDone <- Send(ctx, busy.Endpoint, busy.Token, request) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first request never reached the handler")
	}
	if err := Send(ctx, busy.Endpoint, busy.Token, request); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("second in-flight Send error = %v, want a rejection", err)
	}
	if err := Send(ctx, other.Endpoint, other.Token, request); err != nil {
		t.Fatalf("another capability's Send: %v, want it unaffected by the busy one", err)
	}
	close(release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Send: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("first Send did not finish")
	}
}

func TestReceiverCloseDuringRequestIsUnknownOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{}, 1)
	receiver, err := NewReceiver(ctx, ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(ctx context.Context, _ CapabilityBinding, _ Request) (DeliveryResult, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return DeliveryResult{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, ctx.Err())
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	capability, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- Send(ctx, capability.Endpoint, capability.Token, Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("request never reached the handler")
	}
	if err := receiver.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := receiver.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case err := <-sendDone:
		if !IsOutcomeUnknown(err) {
			t.Fatalf("Send error = %v, want an unknown outcome", err)
		}
	case <-ctx.Done():
		t.Fatal("Send did not finish after Close")
	}
	if _, err := receiver.Issue(CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-2"}); err == nil {
		t.Fatal("Issue after Close succeeded")
	}
}

func TestSendRejectsNonLoopbackEndpoint(t *testing.T) {
	for _, endpoint := range []string{"192.0.2.1:9000", "example.invalid:9000", "no-port"} {
		err := Send(t.Context(), endpoint, "token", Request{EventID: "event-1", Kind: KindNotice, Summary: "Ready"})
		if err == nil || IsOutcomeUnknown(err) {
			t.Fatalf("Send(%q) error = %v, want a definite local rejection", endpoint, err)
		}
	}
}

func TestIssueRequiresRuntimeID(t *testing.T) {
	receiver, err := NewReceiver(t.Context(), ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(context.Context, CapabilityBinding, Request) (DeliveryResult, error) {
			return DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	if _, err := receiver.Issue(CapabilityBinding{OwnerID: "owner-1", SourceJob: "job-1"}); err == nil {
		t.Fatal("Issue without a runtime ID succeeded")
	}
}
