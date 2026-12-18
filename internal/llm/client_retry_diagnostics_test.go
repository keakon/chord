package llm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/contextdiag"
)

func TestRetryKeySummaryReportsCountsAndEarliestCooldown(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	provider := &ProviderConfig{
		name: "sample",
		keyStates: []*KeyState{
			{Key: "secret-available"},
			{Key: "secret-cooling", CooldownEnd: deadline, Recovering: true},
			{Key: "secret-invalid", Invalid: true},
		},
	}

	got := provider.RetryKeySummary()
	if got.Slots != 3 || got.Available != 1 || got.Healthy != 1 || got.Recovering != 1 ||
		got.Cooling != 1 || got.Invalid != 1 || got.OtherUnavailable != 0 {
		t.Fatalf("key summary = %+v", got)
	}
	if !got.NextAvailableAt.Equal(deadline) {
		t.Fatalf("next available at = %v, want %v", got.NextAvailableAt, deadline)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), "secret-") {
		t.Fatalf("key summary contains credential values: %+v", got)
	}
}

func TestRetryKeySummaryReportsKeylessCooldown(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	provider := &ProviderConfig{keylessTransportCooldownEnd: deadline}

	got := provider.RetryKeySummary()
	if !got.Keyless || got.Slots != 0 || !got.NextAvailableAt.Equal(deadline) {
		t.Fatalf("keyless summary = %+v", got)
	}
}

func TestRetryDiagnosticsRetainsBoundedPerTargetEvents(t *testing.T) {
	client := &Client{}
	provider := &ProviderConfig{
		name:      "sample",
		keyStates: []*KeyState{{Key: "secret-key"}},
	}
	target := streamRetryTarget{provider: provider, modelID: "sample-model"}
	ctx := context.WithValue(context.Background(), diagnosticsContextKey{}, &RequestDiagnostics{
		id: contextdiag.RequestID{Seq: 41},
	})
	recorder := client.beginRetryDiagnostics(ctx, []streamRetryTarget{target})
	if recorder == nil {
		t.Fatal("beginRetryDiagnostics returned nil")
	}

	deadline := time.Now().Add(time.Minute)
	for range maxRetryDiagnosticEvents + 5 {
		recorder.skip(2, 0, target, "target_retry_wait", deadline)
	}
	snapshot := client.RetryDiagnosticsSnapshot()
	if len(snapshot.Requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(snapshot.Requests))
	}
	request := snapshot.Requests[0]
	if request.ContextRequestSeq != 41 || request.Round != 3 || request.State != "active" {
		t.Fatalf("request snapshot = %+v", request)
	}
	if len(request.Events) != maxRetryDiagnosticEvents || request.DroppedEvents != 5 {
		t.Fatalf("event history retained=%d dropped=%d", len(request.Events), request.DroppedEvents)
	}
	if event := request.Events[len(request.Events)-1]; event.Action != "skipped" ||
		event.Reason != "target_retry_wait" || event.Target != 0 || !event.RetryAt.Equal(deadline) {
		t.Fatalf("last route event = %+v", event)
	}
	if targetDiag := request.Targets[0]; targetDiag.Skipped != uint64(maxRetryDiagnosticEvents+5) ||
		targetDiag.KeyState.Available != 1 || targetDiag.LastReason != "target_retry_wait" {
		t.Fatalf("target summary = %+v", targetDiag)
	}
	if strings.Contains(fmt.Sprintf("%+v", snapshot), "secret-key") {
		t.Fatalf("retry diagnostics contain a credential value: %+v", snapshot)
	}

	request.Events[0].Reason = "mutated"
	if got := client.RetryDiagnosticsSnapshot().Requests[0].Events[0].Reason; got == "mutated" {
		t.Fatal("snapshot events alias client state")
	}

	activeID := request.RequestID
	for range maxRetryDiagnosticRequests {
		completed := client.beginRetryDiagnostics(context.Background(), nil)
		completed.finish(nil, context.Canceled, context.Background())
	}
	recorder.finish(nil, context.Canceled, context.Background())
	bounded := client.RetryDiagnosticsSnapshot()
	if len(bounded.Requests) != maxRetryDiagnosticRequests {
		t.Fatalf("retained request count = %d, want %d", len(bounded.Requests), maxRetryDiagnosticRequests)
	}
	foundActive := false
	for _, retained := range bounded.Requests {
		if retained.RequestID == activeID {
			foundActive = retained.State == "cancelled"
		}
	}
	if !foundActive {
		t.Fatal("active request was evicted before completed snapshots")
	}
}
