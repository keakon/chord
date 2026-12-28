package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/notify"
)

func TestNotifyCommandSendsWithoutWritingSuccessOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	received := make(chan notify.Request, 1)
	receiver, err := notify.NewReceiver(ctx, notify.ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(_ context.Context, _ notify.CapabilityBinding, request notify.Request) (notify.DeliveryResult, error) {
			received <- request
			return notify.DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(notify.CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	t.Setenv(notify.EndpointEnv, capability.Endpoint)
	t.Setenv(notify.TokenEnv, capability.Token)

	var output bytes.Buffer
	root := newRootCmd()
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{
		"notify",
		"--event-id", "event-1",
		"--kind", "needs_attention",
		"--summary", "Checkpoint reached",
		"--path", "artifacts/checkpoint.txt",
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("notify command: %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("notify success wrote output %q", output.String())
	}
	select {
	case request := <-received:
		if request.EventID != "event-1" || request.Kind != notify.KindNeedsAttention ||
			request.Summary != "Checkpoint reached" || request.Path != "artifacts/checkpoint.txt" {
			t.Fatalf("received request = %+v", request)
		}
	case <-ctx.Done():
		t.Fatal("receiver did not receive notify command before timeout")
	}
}

func TestNotifyCommandReturnsErrorWithoutCapability(t *testing.T) {
	t.Setenv(notify.EndpointEnv, "")
	t.Setenv(notify.TokenEnv, "")
	root := newRootCmd()
	root.SetArgs([]string{"notify", "--event-id", "event-1", "--kind", "notice", "--summary", "Checkpoint"})
	if err := root.Execute(); err == nil || cliExitCode(err) != 1 {
		t.Fatal("notify command succeeded without a capability")
	}
}

func TestNotifyCommandUnknownOutcomeUsesTemporaryFailureExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	receiver, err := notify.NewReceiver(ctx, notify.ReceiverOptions{
		RuntimeID:       "runtime-1",
		RequestDeadline: 25 * time.Millisecond,
		Handler: func(ctx context.Context, _ notify.CapabilityBinding, _ notify.Request) (notify.DeliveryResult, error) {
			<-ctx.Done()
			return notify.DeliveryResult{}, fmt.Errorf("%w: %w", notify.ErrOutcomeUnknown, ctx.Err())
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(notify.CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	t.Setenv(notify.EndpointEnv, capability.Endpoint)
	t.Setenv(notify.TokenEnv, capability.Token)

	root := newRootCmd()
	root.SetArgs([]string{"notify", "--event-id", "event-1", "--kind", "notice", "--summary", "Checkpoint"})
	err = root.Execute()
	if err == nil || cliExitCode(err) != notify.ExitOutcomeUnknown || !notify.IsOutcomeUnknown(err) {
		t.Fatalf("notify command error = %v, want unknown outcome exit 75", err)
	}
	if !strings.Contains(err.Error(), "same event_id") {
		t.Fatalf("notify command error = %v, want retry guidance", err)
	}
}

func TestNotifyCommandRejectedEventExitsOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	receiver, err := notify.NewReceiver(ctx, notify.ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(context.Context, notify.CapabilityBinding, notify.Request) (notify.DeliveryResult, error) {
			return notify.DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	capability, err := receiver.Issue(notify.CapabilityBinding{RuntimeID: "runtime-1", OwnerID: "owner-1", SourceJob: "job-1"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	receiver.Revoke(capability)
	t.Setenv(notify.EndpointEnv, capability.Endpoint)
	t.Setenv(notify.TokenEnv, capability.Token)

	root := newRootCmd()
	root.SetArgs([]string{"notify", "--event-id", "event-1", "--kind", "notice", "--summary", "Checkpoint"})
	err = root.Execute()
	if err == nil || cliExitCode(err) != 1 || notify.IsOutcomeUnknown(err) {
		t.Fatalf("notify command error = %v, want a rejection with exit 1", err)
	}
}
