package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func TestWaitForAgentEventMicroBatchesStreamText(t *testing.T) {
	ch := make(chan agent.AgentEvent, agentEventBatchMax)
	ch <- agent.StreamTextEvent{Text: "a"}
	cmd := waitForAgentEvent(ch)

	go func() {
		time.Sleep(agentEventStreamBatchWindow / 2)
		ch <- agent.StreamTextEvent{Text: "b"}
	}()

	msg := cmd()
	batch, ok := msg.(agentEventBatchMsg)
	if !ok {
		t.Fatalf("waitForAgentEvent() = %T, want agentEventBatchMsg", msg)
	}
	if len(batch) != 2 {
		t.Fatalf("batch length = %d, want 2", len(batch))
	}
}

func TestWaitForAgentEventReducesPacedStreamTextWakeups(t *testing.T) {
	// Widen the window instead of racing it. The original pacing sent the
	// deltas across most of a 16ms window, so scheduling jitter on a loaded
	// machine pushed the tail past the deadline and failed the test for a
	// timing reason rather than a real one. The guarantee is that paced
	// deltas merge into one wakeup, so give the pacing room and assert it
	// exactly.
	restore := agentEventStreamBatchWindow
	agentEventStreamBatchWindow = 500 * time.Millisecond
	t.Cleanup(func() { agentEventStreamBatchWindow = restore })

	const events = 5
	ch := make(chan agent.AgentEvent, events)
	ch <- agent.StreamTextEvent{Text: "0"}
	cmd := waitForAgentEvent(ch)

	go func() {
		for i := 1; i < events; i++ {
			time.Sleep(2 * time.Millisecond)
			ch <- agent.StreamTextEvent{Text: "x"}
		}
	}()

	msg := cmd()
	batch, ok := msg.(agentEventBatchMsg)
	if !ok {
		t.Fatalf("waitForAgentEvent() = %T, want agentEventBatchMsg", msg)
	}
	if len(batch) != events {
		t.Fatalf("batch length = %d, want all %d paced stream events merged into one wakeup", len(batch), events)
	}
}

func TestWaitForAgentEventStopsStreamTextBatchAtMax(t *testing.T) {
	ch := make(chan agent.AgentEvent, agentEventBatchMax+1)
	for range agentEventBatchMax + 1 {
		ch <- agent.StreamTextEvent{Text: "x"}
	}
	msg := waitForAgentEvent(ch)()
	batch, ok := msg.(agentEventBatchMsg)
	if !ok {
		t.Fatalf("waitForAgentEvent() = %T, want agentEventBatchMsg", msg)
	}
	if len(batch) != agentEventBatchMax {
		t.Fatalf("batch length = %d, want %d", len(batch), agentEventBatchMax)
	}
}

func TestWaitForAgentEventDoesNotDelayNonStreamingEvent(t *testing.T) {
	ch := make(chan agent.AgentEvent, agentEventBatchMax)
	ch <- agent.IdleEvent{}
	cmd := waitForAgentEvent(ch)

	start := time.Now()
	msg := cmd()
	if elapsed := time.Since(start); elapsed >= agentEventStreamBatchWindow/2 {
		t.Fatalf("waitForAgentEvent delayed non-streaming event by %s", elapsed)
	}
	batch, ok := msg.(agentEventBatchMsg)
	if !ok {
		t.Fatalf("waitForAgentEvent() = %T, want agentEventBatchMsg", msg)
	}
	if len(batch) != 1 {
		t.Fatalf("batch length = %d, want 1", len(batch))
	}
}

func BenchmarkWaitForAgentEventStreamTextMicroBatch(b *testing.B) {
	for b.Loop() {
		ch := make(chan agent.AgentEvent, agentEventBatchMax)
		for range agentEventBatchMax {
			ch <- agent.StreamTextEvent{Text: "x"}
		}
		msg := waitForAgentEvent(ch)()
		batch := msg.(agentEventBatchMsg)
		if len(batch) != agentEventBatchMax {
			b.Fatalf("batch length = %d, want %d", len(batch), agentEventBatchMax)
		}
	}
}

func BenchmarkWaitForAgentEventPacedStreamTextMicroBatch(b *testing.B) {
	const events = 5
	var totalBatches int
	var totalEvents int
	for b.Loop() {
		completed := totalEvents
		ch := make(chan agent.AgentEvent, events)
		ch <- agent.StreamTextEvent{Text: "0"}
		go func() {
			for j := 1; j < events; j++ {
				time.Sleep(agentEventStreamBatchWindow / events)
				ch <- agent.StreamTextEvent{Text: "x"}
			}
		}()
		msg := waitForAgentEvent(ch)()
		batch := msg.(agentEventBatchMsg)
		totalBatches++
		totalEvents += len(batch)
		for totalEvents < completed+events {
			msg := waitForAgentEvent(ch)()
			batch := msg.(agentEventBatchMsg)
			totalBatches++
			totalEvents += len(batch)
		}
	}
	b.ReportMetric(float64(totalEvents)/float64(totalBatches), "events/batch")
	b.ReportMetric(float64(totalBatches)/float64(totalEvents), "batches/event")
}

func TestActivityAnchorResetsForEachConnectionAttempt(t *testing.T) {
	m := NewModelWithSize(nil, 180, 24)
	send := func(typ agent.ActivityType) {
		t.Helper()
		_ = m.handleAgentEvent(agentEventMsg{event: agent.AgentActivityEvent{AgentID: "main", Type: typ}})
	}
	send(agent.ActivityConnecting)
	firstAttempt := m.activityStartTime["main"]
	if firstAttempt.IsZero() {
		t.Fatal("connecting did not set the elapsed anchor")
	}
	staleAnchor := firstAttempt.Add(-time.Minute)
	m.activityStartTime["main"] = staleAnchor
	m.activityLastChanged["main"] = time.Now()
	send(agent.ActivityRetrying)
	if got := m.activityStartTime["main"]; !got.Equal(staleAnchor) {
		t.Fatalf("retry wait moved the elapsed anchor: %v -> %v", staleAnchor, got)
	}
	send(agent.ActivityRetryingKey)
	if got := m.activityStartTime["main"]; !got.Equal(staleAnchor) {
		t.Fatalf("key retry moved the elapsed anchor: %v -> %v", staleAnchor, got)
	}
	send(agent.ActivityConnecting)
	secondAttempt := m.activityStartTime["main"]
	if !secondAttempt.After(staleAnchor) {
		t.Fatalf("new connection did not reset the elapsed anchor: got %v, want after %v", secondAttempt, staleAnchor)
	}
	if got := m.statusBarElapsedTextAt("main", time.Now()); got != "0s" {
		t.Fatalf("new connection elapsed = %q, want 0s", got)
	}

	// The transport can emit connecting again without an intervening retry
	// status; a repeated connection event still starts a fresh attempt.
	staleAnchor = secondAttempt.Add(-time.Minute)
	m.activityStartTime["main"] = staleAnchor
	m.activityLastChanged["main"] = time.Now()
	send(agent.ActivityConnecting)
	if got := m.activityStartTime["main"]; !got.After(staleAnchor) {
		t.Fatalf("repeated connecting did not reset the elapsed anchor: got %v, want after %v", got, staleAnchor)
	}
}

func TestStatusBarShowsCurrentConnectingActivityAfterRetry(t *testing.T) {
	m := NewModelWithSize(nil, 180, 24)
	assertConnecting := func(got string) {
		t.Helper()
		if strings.Contains(got, "↻") {
			t.Fatalf("connecting activity rendered as retrying: %q", got)
		}
		for _, frame := range statusBarConnectingFrames {
			if strings.Contains(got, frame) {
				return
			}
		}
		t.Fatalf("connecting activity rendered %q, want a connecting indicator", got)
	}
	send := func(typ agent.ActivityType, deadline time.Time) {
		t.Helper()
		_ = m.handleAgentEvent(agentEventMsg{event: agent.AgentActivityEvent{AgentID: "main", Type: typ, Deadline: deadline}})
	}
	now := time.Now()
	send(agent.ActivityRetrying, time.Time{})
	send(agent.ActivityConnecting, time.Time{})
	got := terminaltext.StripANSI(m.renderActivityAt(agent.AgentActivityEvent{AgentID: "main", Type: agent.ActivityConnecting}, 80, now))
	assertConnecting(got)
	// A started connection is the current activity even when the retry event
	// carried a deadline.
	send(agent.ActivityRetrying, now.Add(30*time.Second))
	send(agent.ActivityConnecting, time.Time{})
	got = terminaltext.StripANSI(m.renderActivityAt(agent.AgentActivityEvent{AgentID: "main", Type: agent.ActivityConnecting}, 80, now))
	assertConnecting(got)

	// The retry state itself still shows its scheduled countdown before the
	// next attempt starts.
	retrying := agent.AgentActivityEvent{AgentID: "main", Type: agent.ActivityRetrying, Deadline: now.Add(30 * time.Second)}
	got = terminaltext.StripANSI(m.renderActivityAt(retrying, 80, now))
	if !strings.Contains(got, "↻ 30s") {
		t.Fatalf("scheduled retry rendered %q, want its countdown", got)
	}

	// A response arriving replaces the connecting state immediately.
	send(agent.ActivityWaitingHeaders, time.Time{})
	got = terminaltext.StripANSI(m.renderActivityAt(agent.AgentActivityEvent{AgentID: "main", Type: agent.ActivityWaitingHeaders}, 80, now))
	if !strings.Contains(got, "◷") {
		t.Fatalf("waiting-for-headers did not take over the lane: %q", got)
	}
}
