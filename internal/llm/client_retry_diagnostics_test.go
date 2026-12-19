package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/golog"

	"github.com/keakon/chord/internal/contextdiag"
	"github.com/keakon/chord/internal/logtest"
	"github.com/keakon/chord/internal/message"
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

func TestRetryDiagnosticsFirstAttemptSuccessIsSilent(t *testing.T) {
	client := &Client{}
	provider := &ProviderConfig{name: "sample"}
	target := streamRetryTarget{provider: provider, modelID: "sample-model"}
	recorder := client.beginRetryDiagnostics(context.Background(), []streamRetryTarget{target})
	var logs bytes.Buffer

	logtest.WithDefault(logtest.NewLogger(&logs, golog.InfoLevel), func() {
		recorder.startTarget(0, 0, target)
		recorder.finishTarget(0, 0, target, streamTargetAttemptResult{resp: &message.Response{}}, nil)
		recorder.finish(&message.Response{}, nil, context.Background())
	})

	if got := logs.String(); got != "" {
		t.Fatalf("first-attempt success logs = %q, want no Info output", got)
	}
}

func TestRetryDiagnosticsTerminalSummaryWithinThrottleWindow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		response   *message.Response
		err        error
		wantState  string
		wantReason string
		wantStatus string
	}{
		{name: "completed", response: &message.Response{}, wantState: "completed"},
		{
			name:       "failed",
			err:        &APIError{StatusCode: 400, Message: "sensitive-provider-message"},
			wantState:  "failed",
			wantReason: "http_400",
			wantStatus: "http_status=400",
		},
		{
			name:       "cancelled",
			err:        fmt.Errorf("sensitive-user-content: %w", context.Canceled),
			wantState:  "cancelled",
			wantReason: "cancelled",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{}
			provider := &ProviderConfig{name: "sample"}
			target := streamRetryTarget{provider: provider, modelID: "sample-model"}
			ctx := context.WithValue(context.Background(), diagnosticsContextKey{}, &RequestDiagnostics{
				id: contextdiag.RequestID{Seq: 41},
			})
			recorder := client.beginRetryDiagnostics(ctx, []streamRetryTarget{target})
			var logs bytes.Buffer

			logtest.WithDefault(logtest.NewLogger(&logs, golog.InfoLevel), func() {
				recorder.setRound(0)
				recorder.startTarget(0, 0, target)
				recorder.finishTarget(0, 0, target, streamTargetAttemptResult{
					lastErr: &APIError{StatusCode: 503, Message: "sensitive-first-attempt-message"},
				}, nil)
				recorder.logRound(0)

				recorder.lastLogged = time.Now().Add(time.Hour)
				recorder.setRound(1)
				recorder.startTarget(1, 0, target)
				recorder.finishTarget(1, 0, target, streamTargetAttemptResult{resp: tc.response}, tc.err)
				recorder.logRound(1)
				recorder.finish(tc.response, tc.err, ctx)
				recorder.finish(tc.response, tc.err, ctx)
			})

			output := logs.String()
			if got := strings.Count(output, "llm retry routing "); got != 1 {
				t.Fatalf("routing log count = %d, want 1; logs=%q", got, output)
			}
			if got := strings.Count(output, "llm retry terminal "); got != 1 {
				t.Fatalf("terminal log count = %d, want 1; logs=%q", got, output)
			}
			terminal := output[strings.Index(output, "llm retry terminal "):]
			for _, want := range []string{
				fmt.Sprintf("request_id=%d", recorder.requestID),
				"context_request_seq=41",
				"rounds=2",
				"state=" + tc.wantState,
			} {
				if !strings.Contains(terminal, want) {
					t.Errorf("terminal summary %q missing %q", terminal, want)
				}
			}
			if tc.wantReason != "" && !strings.Contains(terminal, "reason="+tc.wantReason) {
				t.Errorf("terminal summary %q missing reason %q", terminal, tc.wantReason)
			}
			if tc.wantStatus != "" && !strings.Contains(terminal, tc.wantStatus) {
				t.Errorf("terminal summary %q missing status %q", terminal, tc.wantStatus)
			}
			for _, secret := range []string{
				"sensitive-provider-message",
				"sensitive-first-attempt-message",
				"sensitive-user-content",
			} {
				if strings.Contains(output, secret) {
					t.Errorf("logs contain sensitive value %q: %q", secret, output)
				}
			}
		})
	}
}

func TestRetryDiagnosticsNilRecorderFinishIsSafe(t *testing.T) {
	var recorder *retryDiagnosticsRecorder
	recorder.setRound(0)
	recorder.logRound(0)
	recorder.finish(nil, errors.New("private error"), context.Background())
}
