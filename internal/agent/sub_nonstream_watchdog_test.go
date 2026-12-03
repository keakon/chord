package agent

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
)

type watchdogRoundTrip func(*http.Request) (*http.Response, error)

func (f watchdogRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSubNonStreamWatchdogFollowsHTTPFallbacks(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-http-fallback")
	prepareSubRequestDirectoryFixture(t, sub)
	sub.llmSilenceBudget = time.Minute
	sub.semHeld = true

	var attempted []string
	target := func(name string, seconds int) llm.FallbackModel {
		cfg := llm.NewProviderConfig(name, config.ProviderConfig{
			Type: config.ProviderTypeChatCompletions, APIURL: "https://example.invalid",
			NonStreamTimeout: new(60),
			Models:           map[string]config.ModelConfig{"test-model": {Stream: new(seconds == 0), NonStreamTimeout: new(seconds)}},
		}, []string{"key"})
		transport := watchdogRoundTrip(func(req *http.Request) (*http.Response, error) {
			attempted = append(attempted, name)
			activity, attempt := sub.llmAttemptActivity()
			watchdog, armed := sub.llmSilenceWatchdogDeadline()
			if !armed {
				t.Error("watchdog disarmed during HTTP attempt")
			}
			if seconds == 0 {
				if !attempt.IsZero() || !watchdog.Equal(activity.Add(sub.llmSilenceBudget)) {
					t.Errorf("streaming fallback inherited non-stream deadline %v, watchdog %v", attempt, watchdog)
				}
			} else {
				deadline, ok := req.Context().Deadline()
				remaining := time.Until(deadline)
				want := time.Duration(seconds) * time.Second
				if !ok || remaining > want || remaining < want-time.Second || !attempt.Equal(deadline) ||
					!watchdog.Equal(deadline.Add(sub.llmSilenceBudget)) {
					t.Errorf("%s: remaining=%v want=%v attempt=%v transport=%v watchdog=%v", name, remaining, want, attempt, deadline, watchdog)
				}
				if sub.handleLLMSilenceDeadline(activity.Add(sub.llmSilenceBudget)) {
					t.Errorf("%s: watchdog cancelled an active attempt", name)
				}
				if reason := runningRuntimeStallReason(sub, activity.Add(coordinationSnapshotStallAfter+time.Second)); reason != "" {
					t.Errorf("%s: premature owner stall alert: %s", name, reason)
				}
			}
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"error":{"message":"model not found"}}`))}, nil
		})
		impl, err := llm.NewOpenAIProviderWithClient(cfg, &http.Client{Transport: transport}, "")
		if err != nil {
			t.Fatal(err)
		}
		return llm.FallbackModel{ProviderConfig: cfg, ProviderImpl: impl, ModelID: "test-model", MaxTokens: 1024}
	}
	primary := target("sample-primary", 3600)
	client := llm.NewClient(primary.ProviderConfig, primary.ProviderImpl, primary.ModelID, primary.MaxTokens, "")
	client.SetFallbackModels([]llm.FallbackModel{target("sample-json", 1800), target("sample-stream", 0)})
	sub.llmClient = client
	sub.handleUserInput(pendingUserMessage{Content: "work on the task"})
	select {
	case result := <-sub.llmCh:
		if result.err == nil || !slices.Equal(attempted, []string{"sample-primary", "sample-json", "sample-stream"}) {
			t.Fatalf("attempts=%v error=%v", attempted, result.err)
		}
	case <-time.After(5 * time.Second):
		sub.cancel()
		t.Fatal("request did not finish")
	}
}

func TestSubNonStreamWatchdogAttemptExit(t *testing.T) {
	sub := newControllableTestSubAgent(t, newTestMainAgent(t, t.TempDir()), "adhoc-http-exit")
	turn := sub.newTurn()
	sub.llmRequestInFlight.Store(true)
	sub.semHeld = true
	sub.llmSilenceBudget = time.Minute
	stale := time.Now().Add(-coordinationSnapshotStallAfter - time.Minute)
	sub.runtimeState.stateChangedAt = stale
	ctx, cancel := context.WithTimeout(turn.Ctx, time.Hour)
	defer cancel()
	end := sub.beginNonStreamAttempt(turn.Ctx)(ctx)
	sub.markActivity() // real response headers do not end a total HTTP deadline
	if activity, limit := sub.llmAttemptActivity(); limit.IsZero() || !activity.After(stale) {
		t.Fatal("header activity cleared the non-streaming body deadline")
	}

	sub.runtimeState.stateChangedAt = stale
	sub.cancelCurrentTurnFromLoop()
	activity, limit := sub.llmAttemptActivity()
	if !limit.IsZero() || sub.handleLLMSilenceIfDue() || runningRuntimeStallReason(sub, activity.Add(2*coordinationSnapshotStallAfter)) == "" {
		t.Fatal("a cancelled attempt retained its long silence exemption")
	}
	end()
	if deadline, armed := sub.llmSilenceWatchdogDeadline(); !armed || !deadline.Equal(sub.StateChangedAt().Add(sub.llmSilenceBudget)) {
		t.Fatalf("watchdog after attempt exit = %v, armed=%v", deadline, armed)
	}
	if !sub.handleLLMSilenceDeadline(sub.StateChangedAt().Add(sub.llmSilenceBudget)) || sub.pendingLLMSilenceRecovery != "" {
		t.Fatal("an unresponsive request must fail without restarting an explicitly cancelled turn")
	}
}

func TestSubNonStreamWatchdogBoundsExpiredAttempt(t *testing.T) {
	sub := newControllableTestSubAgent(t, newTestMainAgent(t, t.TempDir()), "adhoc-expired-http")
	turn := sub.newTurn()
	sub.llmRequestInFlight.Store(true)
	sub.llmSilenceBudget = time.Minute
	expired := time.Now().Add(-2 * sub.llmSilenceBudget)
	sub.runtimeState.stateChangedAt = expired.Add(-sub.llmSilenceBudget)
	ctx, cancel := context.WithDeadline(turn.Ctx, expired)
	defer cancel()
	end := sub.beginNonStreamAttempt(turn.Ctx)(ctx)
	defer end()
	if deadline, armed := sub.llmSilenceWatchdogDeadline(); !armed || !deadline.Equal(expired.Add(sub.llmSilenceBudget)) {
		t.Fatalf("expired HTTP attempt has watchdog deadline %v, armed=%v", deadline, armed)
	}
	if !sub.handleLLMSilenceIfDue() || turn.Ctx.Err() == nil || sub.pendingLLMSilenceRecovery == "" {
		t.Fatal("expired HTTP attempt did not enter bounded recovery")
	}
}
