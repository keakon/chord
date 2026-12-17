package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

func TestHeadlessWorkflowPushAndStatus(t *testing.T) {
	state := &headlessState{sessionID: "first", sessionEpoch: 1, subscriptions: map[string]bool{}}
	evt := agent.WorkflowRunChangedEvent{Epoch: 1, Progress: workflow.RunProgress{
		RunID: "run", Name: "review", Status: workflow.RunStatusRunning, Total: 1, Running: 1,
	}}
	if envs := filterHeadlessEvent(evt, state); len(envs) != 0 || state.workflowRuns["run"].Running != 1 {
		t.Fatalf("unsubscribed progress: pushes=%v, cached=%v", envs, state.workflowRuns)
	}
	state.subscriptions[headlessWorkflowRunChanged] = true
	evt.Progress.Status, evt.Progress.Running, evt.Progress.Done = workflow.RunStatusSucceeded, 0, 1
	env := findHeadlessEnvelope(filterHeadlessEvent(evt, state), headlessWorkflowRunChanged)
	if env == nil {
		t.Fatal("terminal workflow state not pushed")
	}
	push := headlessPayloadMap(t, env.Payload)
	if push["session_id"] != "first" || push["progress"].(map[string]any)["status"] != workflow.RunStatusSucceeded {
		t.Fatalf("terminal push = %v", push)
	}
	out := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, &mockBackend{}, state, out.writer())
	status := findHeadlessEnvelopeValue(out.drain(), "status_response")
	if status == nil || status.Seq != env.Seq {
		t.Fatalf("status = %+v, want terminal version %d", status, env.Seq)
	}
	runs := headlessPayloadMap(t, status.Payload)["workflow_runs"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["status"] != workflow.RunStatusSucceeded {
		t.Fatalf("status workflow_runs = %v", runs)
	}
	filterHeadlessEvent(agent.SessionRestoredEvent{Epoch: 2}, state, sessionDirBackend{mockBackend: &mockBackend{}, dir: "/tmp/second"})
	if len(state.workflowRuns) != 0 || len(filterHeadlessEvent(evt, state)) != 0 {
		t.Fatal("old session progress survived session switch")
	}
}

// sessionDirBackend wraps mockBackend with a configurable session directory so
// session-switch contract tests can drive headlessBackendSessionID without
// touching the shared mock.
type sessionDirBackend struct {
	*mockBackend
	dir string
}

func (b sessionDirBackend) SessionDir() string { return b.dir }

func headlessPayloadMap(t *testing.T, payload any) map[string]any {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return out
}

// Silent retry telemetry must never surface as an integration-visible error:
// the TUI records it in the error panel only, and a terminal failure is always
// followed by a non-silent error.
func TestHeadlessSilentErrorEventDropped(t *testing.T) {
	state := &headlessState{}

	envs := filterHeadlessEvent(agent.ErrorEvent{Err: errors.New("retry 1/6"), AgentID: "", Silent: true}, state)
	if env := findHeadlessEnvelope(envs, "error"); env != nil {
		t.Fatalf("silent ErrorEvent must not emit an error envelope: %#v", env)
	}

	state.mu.Lock()
	po, lastErr := state.pendingOutcome, state.lastError
	state.mu.Unlock()
	if po != "" {
		t.Errorf("pendingOutcome after silent ErrorEvent = %q, want empty", po)
	}
	if lastErr != "" {
		t.Errorf("lastError after silent ErrorEvent = %q, want empty", lastErr)
	}
}

func TestHeadlessConfirmRuleIntentResultEnvelope(t *testing.T) {
	state := &headlessState{}
	result := agent.ConfirmRuleIntentResultEvent{
		RequestID: "confirm-1",
		Results: []agent.ConfirmRuleIntentResult{
			{Tool: "Shell", Pattern: "git status"},
			{Tool: "Delete", Pattern: "sample.txt", Error: "permission file is read-only"},
		},
	}
	envs := filterHeadlessEvent(result, state)
	if len(envs) != 1 || envs[0].Type != "confirm_rule_intent_result" {
		t.Fatalf("envelopes = %#v, want one correlated confirmation receipt", envs)
	}
	payload := headlessPayloadMap(t, envs[0].Payload)
	if payload["request_id"] != "confirm-1" {
		t.Fatalf("request_id = %v, want confirm-1", payload["request_id"])
	}
	results, ok := payload["results"].([]any)
	if !ok || len(results) != 2 {
		t.Fatalf("results = %#v, want two per-rule persistence results", payload["results"])
	}
	first, ok := results[0].(map[string]any)
	if !ok || first["tool"] != "Shell" || first["pattern"] != "git status" {
		t.Fatalf("first result = %#v", results[0])
	}
	second, ok := results[1].(map[string]any)
	if !ok || second["tool"] != "Delete" || second["error"] != "permission file is read-only" {
		t.Fatalf("second result = %#v", results[1])
	}
}

// A turn that hits a silent retry and then recovers must still report
// last_outcome=completed at global idle: the recovered retry must not stick as
// the gateway-visible terminal outcome.
func TestHeadlessSilentErrorDoesNotStickAfterRecovery(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{"idle": true}}

	filterHeadlessEvent(agent.ErrorEvent{Err: errors.New("retry 1/6"), Silent: true}, state)
	filterHeadlessEvent(agent.AgentActivityEvent{Type: agent.ActivityStreaming, Detail: "working"}, state)
	envs := filterHeadlessEvent(agent.GlobalIdleEvent{}, state)

	env := findHeadlessEnvelope(envs, "idle")
	if env == nil {
		t.Fatal("idle envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	if payload["last_outcome"] != "completed" {
		t.Errorf("last_outcome = %v, want completed after a recovered silent retry", payload["last_outcome"])
	}
}

// A non-silent error keeps the established contract: error envelope,
// pendingOutcome=error, and lastError recorded.
func TestHeadlessNonSilentErrorEventStillReported(t *testing.T) {
	state := &headlessState{}

	envs := filterHeadlessEvent(agent.ErrorEvent{Err: errors.New("boom"), AgentID: ""}, state)
	if env := findHeadlessEnvelope(envs, "error"); env == nil {
		t.Fatal("non-silent ErrorEvent must emit an error envelope")
	}

	state.mu.Lock()
	po, lastErr := state.pendingOutcome, state.lastError
	state.mu.Unlock()
	if po != "error" {
		t.Errorf("pendingOutcome = %q, want error", po)
	}
	if lastErr != "boom" {
		t.Errorf("lastError = %q, want boom", lastErr)
	}
}

// An in-band session switch must be announced explicitly: the tracked session
// id moves to the backend's committed session and subscribers get a
// session_switched push (the startup snapshot alone never counts as the
// gateway having seen the new session).
func TestHeadlessSessionRestoredPushesSessionSwitched(t *testing.T) {
	state := &headlessState{
		sessionID:     "sess-old",
		subscriptions: map[string]bool{"session_switched": true},
	}
	backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: "/tmp/chord/sess-new"}

	envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, backend)

	env := findHeadlessEnvelope(envs, "session_switched")
	if env == nil {
		t.Fatal("session_switched envelope not emitted")
	}
	if payload := headlessPayloadMap(t, env.Payload); payload["session_id"] != "sess-new" {
		t.Errorf("session_id = %v, want sess-new", payload["session_id"])
	}

	state.mu.Lock()
	got := state.sessionID
	state.mu.Unlock()
	if got != "sess-new" {
		t.Errorf("tracked sessionID = %q, want sess-new", got)
	}
}

// Restores that keep the session (startup replay, durable compaction rewrite)
// must not push: only an actual change is announced.
func TestHeadlessSessionRestoredSameSessionNoPush(t *testing.T) {
	state := &headlessState{
		sessionID:     "sess-1",
		subscriptions: map[string]bool{"session_switched": true},
	}
	backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: "/tmp/chord/sess-1"}

	if envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, backend); len(envs) != 0 {
		t.Fatalf("same-session restore must not emit envelopes, got %v", envs)
	}
}

// Backends that cannot report a session directory (and empty resolutions)
// leave the tracked id untouched and emit nothing.
func TestHeadlessSessionRestoredWithoutSessionBackend(t *testing.T) {
	state := &headlessState{
		sessionID:     "sess-1",
		subscriptions: map[string]bool{"session_switched": true},
	}

	if envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, &mockBackend{}); len(envs) != 0 {
		t.Fatalf("restore without a session backend must not emit envelopes, got %v", envs)
	}
	emptyDir := sessionDirBackend{mockBackend: &mockBackend{}}
	if envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, emptyDir); len(envs) != 0 {
		t.Fatalf("restore with an empty session dir must not emit envelopes, got %v", envs)
	}

	state.mu.Lock()
	got := state.sessionID
	state.mu.Unlock()
	if got != "sess-1" {
		t.Errorf("tracked sessionID = %q, want sess-1", got)
	}
}

// session_switched honors subscriptions like every other push event.
func TestHeadlessSessionSwitchedRespectsSubscription(t *testing.T) {
	state := &headlessState{sessionID: "sess-old", subscriptions: map[string]bool{}}
	backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: "/tmp/chord/sess-new"}

	if envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, backend); len(envs) != 0 {
		t.Fatalf("session_switched must not be forwarded without a subscription, got %v", envs)
	}

	// The tracked id still moves: status_response must report the new session
	// even for clients that did not subscribe to the push.
	state.mu.Lock()
	got := state.sessionID
	state.mu.Unlock()
	if got != "sess-new" {
		t.Errorf("tracked sessionID = %q, want sess-new", got)
	}
}

// The TUI's checkout notification is not forwarded when the client has not
// subscribed to workdir_changed; status_response remains the snapshot source.
func TestHeadlessWorkDirChangedEventHasNoEnvelope(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{"session_switched": true}}
	if envs := filterHeadlessEvent(agent.WorkDirChangedEvent{Generation: 1}, state, &mockBackend{}); len(envs) != 0 {
		t.Fatalf("checkout invalidation must not emit envelopes, got %v", envs)
	}
}

func TestHeadlessInitialStatusSeqSurvivesWireEncoding(t *testing.T) {
	var output bytes.Buffer
	writer := newStdoutWriter(t.Context(), &output)
	go writer.run()
	state := &headlessState{sessionID: "session-start"}
	handleHeadlessCommand(headlessCommand{Type: "status"}, &mockBackend{}, state, writer)
	if !writer.closeUntil(nil) {
		t.Fatal("closeUntil returned false")
	}

	var envelope struct {
		Type string  `json:"type"`
		Seq  *uint64 `json:"seq"`
	}
	if err := json.Unmarshal(output.Bytes(), &envelope); err != nil {
		t.Fatalf("decode status envelope: %v", err)
	}
	if envelope.Type != "status_response" || envelope.Seq == nil || *envelope.Seq != headlessGenesisSeq {
		t.Fatalf("initial status must carry genesis seq %d: %s", headlessGenesisSeq, output.String())
	}
}

func TestHeadlessStatusSeqOrdersSnapshotAgainstPushes(t *testing.T) {
	state := &headlessState{
		sessionID:     "sess-old",
		subscriptions: map[string]bool{"session_switched": true},
	}
	backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: "/tmp/chord/sess-new"}

	// Snapshot taken before the switch: still the old session.
	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	// The switch commits and pushes after the snapshot was copied.
	envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, backend)
	push := findHeadlessEnvelope(envs, "session_switched")
	if push == nil {
		t.Fatal("session_switched envelope not emitted")
	}

	// Snapshot taken after the switch: the new session, same version as the push.
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}

	if stale.Seq == 0 {
		t.Fatal("initial status snapshot must have a nonzero version")
	}
	if stale.Seq >= push.Seq {
		t.Errorf("stale status seq = %d, want < push seq = %d", stale.Seq, push.Seq)
	}
	if fresh.Seq != push.Seq {
		t.Errorf("fresh status seq = %d, want push seq = %d", fresh.Seq, push.Seq)
	}
	stalePayload := headlessPayloadMap(t, stale.Payload)
	freshPayload := headlessPayloadMap(t, fresh.Payload)
	if stalePayload["session_id"] != "sess-old" {
		t.Errorf("stale session_id = %v, want sess-old", stalePayload["session_id"])
	}
	if freshPayload["session_id"] != "sess-new" {
		t.Errorf("fresh session_id = %v, want sess-new", freshPayload["session_id"])
	}
}

// Push envelopes are versioned in emission order across event types.
func TestHeadlessPushSeqIncreasesInEmissionOrder(t *testing.T) {
	state := &headlessState{}

	first := filterHeadlessEvent(agent.AgentActivityEvent{Type: agent.ActivityStreaming, Detail: "one"}, state)
	second := filterHeadlessEvent(agent.AgentActivityEvent{Type: agent.ActivityStreaming, Detail: "two"}, state)

	find := func(envs []*headlessEnvelope) *headlessEnvelope {
		for _, env := range envs {
			if env.Type == "activity" {
				return env
			}
		}
		return nil
	}
	a, b := find(first), find(second)
	if a == nil || b == nil {
		t.Fatalf("activity envelopes not emitted: %v %v", first, second)
	}
	if a.Seq <= headlessGenesisSeq || b.Seq != a.Seq+1 {
		t.Errorf("push seqs = %d, %d, want consecutive versions after genesis %d", a.Seq, b.Seq, headlessGenesisSeq)
	}
}

// A role set announces role_change on the command path. That push must bump
// seq so a status snapshot copied before the switch is strictly older and a
// later snapshot shares the announcement's version.
func TestHeadlessCommandPathRoleChangeSeqOrdersSnapshot(t *testing.T) {
	backend := &mockBackend{availableRoles: []string{"builder", "planner"}, currentRole: "builder"}
	state := &headlessState{role: "builder", subscriptions: map[string]bool{"role_change": true}}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	handleHeadlessCommand(headlessCommand{Type: "role", Action: "set", Role: "planner"}, backend, state, to.writer())
	push := findHeadlessEnvelopeValue(to.drain(), "role_change")
	if push == nil {
		t.Fatal("role_change not emitted")
	}
	if push.Seq == 0 {
		t.Fatal("command-path role_change must be versioned")
	}
	if stale.Seq >= push.Seq {
		t.Errorf("stale status seq = %d, want < role_change seq = %d", stale.Seq, push.Seq)
	}

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if fresh.Seq != push.Seq {
		t.Errorf("fresh status seq = %d, want role_change seq = %d", fresh.Seq, push.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["current_role"] != "planner" {
		t.Errorf("current_role = %v, want planner", payload["current_role"])
	}
}

// A status snapshot copies role and seq under one lock. An event-loop
// RoleChangedEvent that races the copy must not bind the previous role to the
// announcement's version — gateway would then treat that snapshot as current
// and roll CurrentRole back.
func TestHeadlessStatusSnapshotRoleMatchesSeqAgainstEventLoop(t *testing.T) {
	backend := &mockBackend{availableRoles: []string{"builder", "planner"}, currentRole: "builder"}
	state := &headlessState{role: "builder", subscriptions: map[string]bool{"role_change": true}}
	to := newTestOut(t)

	const goroutines = 6
	const statusesPer = 24
	var start sync.WaitGroup
	start.Add(1)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			start.Wait()
			for range statusesPer {
				handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
			}
		})
	}
	start.Done()
	pushEnvs := filterHeadlessEvent(agent.RoleChangedEvent{Role: "planner"}, state)
	wg.Wait()

	if len(pushEnvs) != 1 || pushEnvs[0].Type != "role_change" {
		t.Fatalf("role_change envelopes = %#v, want one announcement", pushEnvs)
	}
	pushSeq := pushEnvs[0].Seq
	if pushSeq == 0 {
		t.Fatal("event-loop role_change must be versioned")
	}

	sawStatus := false
	for _, env := range to.drain() {
		if env.Type != "status_response" {
			continue
		}
		sawStatus = true
		role := headlessPayloadMap(t, env.Payload)["current_role"]
		switch {
		case env.Seq < pushSeq:
			if role != "builder" {
				t.Errorf("pre-switch status seq=%d current_role=%v, want builder", env.Seq, role)
			}
		case env.Seq == pushSeq:
			if role != "planner" {
				t.Errorf("status seq=%d (role_change version) current_role=%v, want planner", env.Seq, role)
			}
		default:
			t.Errorf("status seq=%d > role_change seq=%d", env.Seq, pushSeq)
		}
	}
	if !sawStatus {
		t.Fatal("expected status_response envelopes from the racing status commands")
	}
}

// An empty role cache backfills outside the snapshot lock. If RoleChangedEvent
// commits and bumps seq while CurrentRole is still in flight, status must use
// the cached role, not the stale backfill return value, with that new seq.
func TestHeadlessStatusSnapshotIgnoresStaleRoleBackfill(t *testing.T) {
	backend := &delayedCurrentRoleBackend{
		mockBackend: &mockBackend{availableRoles: []string{"builder", "planner"}, currentRole: "builder"},
		started:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	state := &headlessState{subscriptions: map[string]bool{"role_change": true}}
	to := newTestOut(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	}()
	<-backend.started
	pushEnvs := filterHeadlessEvent(agent.RoleChangedEvent{Role: "planner"}, state)
	close(backend.release)
	<-done

	if len(pushEnvs) != 1 || pushEnvs[0].Type != "role_change" {
		t.Fatalf("role_change envelopes = %#v, want one announcement", pushEnvs)
	}
	env := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if env == nil {
		t.Fatal("status_response not emitted")
	}
	if env.Seq != pushEnvs[0].Seq {
		t.Errorf("status seq = %d, want role_change seq %d", env.Seq, pushEnvs[0].Seq)
	}
	if payload := headlessPayloadMap(t, env.Payload); payload["current_role"] != "planner" {
		t.Errorf("current_role = %v, want planner (event-loop cache), not the stale backfill", payload["current_role"])
	}
}

type delayedCurrentRoleBackend struct {
	*mockBackend
	startedOnce sync.Once
	started     chan struct{}
	release     chan struct{}
}

func (b *delayedCurrentRoleBackend) CurrentRole() string {
	b.startedOnce.Do(func() { close(b.started) })
	<-b.release
	return b.mockBackend.CurrentRole()
}

// Auto-cancelling a pending handoff on send is a command-path state mutation.
// Its handoff_cancelled push must bump seq the same way an event-loop cancel
// does, so a snapshot copied while the request was still pending is stale.
func TestHeadlessCommandPathHandoffCancelledSeqOrdersSnapshot(t *testing.T) {
	backend := &mockBackend{}
	state := &headlessState{
		subscriptions:  map[string]bool{"handoff_cancelled": true},
		pendingHandoff: &headlessHandoffPayload{RequestID: "handoff-1", PlanPath: "/tmp/plan.md"},
	}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	handleHeadlessCommand(headlessCommand{Type: "send", Content: "revise"}, backend, state, to.writer())
	push := findHeadlessEnvelopeValue(to.drain(), "handoff_cancelled")
	if push == nil {
		t.Fatal("handoff_cancelled not emitted")
	}
	if push.Seq == 0 {
		t.Fatal("command-path handoff_cancelled must be versioned")
	}
	if stale.Seq >= push.Seq {
		t.Errorf("stale status seq = %d, want < handoff_cancelled seq = %d", stale.Seq, push.Seq)
	}

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if fresh.Seq != push.Seq {
		t.Errorf("fresh status seq = %d, want handoff_cancelled seq = %d", fresh.Seq, push.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["pending_handoff"] != nil {
		t.Fatalf("pending_handoff = %#v, want null", payload["pending_handoff"])
	}
}

// Auto-denying a pending confirm on send has no cancelled envelope, but the
// cache mutation still bumps seq so a snapshot copied while the request was
// pending is strictly older than a later status that reports it gone.
func TestHeadlessCommandPathAutoDenyConfirmSeqOrdersSnapshot(t *testing.T) {
	backend := &mockBackend{}
	state := &headlessState{
		pendingConfirm: &headlessConfirmPayload{RequestID: "confirm-1", ToolName: "shell"},
	}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}
	if payload := headlessPayloadMap(t, stale.Payload); payload["pending_confirm"] == nil {
		t.Fatal("stale status should still report the pending confirm")
	}

	handleHeadlessCommand(headlessCommand{Type: "send", Content: "do something else"}, backend, state, to.writer())
	if len(backend.confirmCalls) != 1 || backend.confirmCalls[0].action != "deny" {
		t.Fatalf("auto-deny confirm calls = %#v, want one deny", backend.confirmCalls)
	}

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if stale.Seq == 0 || fresh.Seq <= stale.Seq {
		t.Errorf("stale seq = %d, fresh seq = %d, want fresh strictly newer", stale.Seq, fresh.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["pending_confirm"] != nil {
		t.Fatalf("pending_confirm = %#v, want null", payload["pending_confirm"])
	}
}

// A send that supersedes a pending question leaves the cache to the core
// resolved event; that event must bump seq so a status snapshot copied while
// the request was pending cannot restore it.
func TestHeadlessQuestionResolvedSeqOrdersSnapshot(t *testing.T) {
	backend := &mockBackend{}
	state := &headlessState{
		questions: map[string]*headlessQuestionPayload{"question-1": {RequestID: "question-1", Question: "which file?"}},
	}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}
	if payload := headlessPayloadMap(t, stale.Payload); payload["pending_questions"] == nil {
		t.Fatal("stale status should still report the pending question")
	}

	handleHeadlessCommand(headlessCommand{Type: "send", Content: "never mind"}, backend, state, to.writer())

	filterHeadlessEvent(agent.QuestionStateEvent{Question: agent.QuestionSnapshot{ID: "question-1", Outcome: tools.QuestionOutcomeSuperseded, Version: 2}}, state)

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if stale.Seq == 0 || fresh.Seq <= stale.Seq {
		t.Errorf("stale seq = %d, fresh seq = %d, want fresh strictly newer", stale.Seq, fresh.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); len(payload["pending_questions"].([]any)) != 0 {
		t.Fatalf("pending_question = %#v, want null", payload["pending_questions"])
	}
}

// An explicit confirm command also clears pending state without a push, so
// the next status_response must be a newer version than a snapshot copied
// while the request was still pending.
func TestHeadlessConfirmCommandSeqOrdersSnapshot(t *testing.T) {
	backend := &mockBackend{}
	state := &headlessState{
		pendingConfirm: &headlessConfirmPayload{RequestID: "confirm-2", ToolName: "shell"},
	}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	handleHeadlessCommand(headlessCommand{Type: "confirm", Action: "allow", RequestID: "confirm-2"}, backend, state, to.writer())

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if stale.Seq == 0 || fresh.Seq <= stale.Seq {
		t.Errorf("stale seq = %d, fresh seq = %d, want fresh strictly newer", stale.Seq, fresh.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["pending_confirm"] != nil {
		t.Fatalf("pending_confirm = %#v, want null", payload["pending_confirm"])
	}
}

// Auto-cancelling a pending handoff still bumps seq when the client is not
// subscribed to handoff_cancelled, because the pending cache changed even
// though no envelope is emitted.
func TestHeadlessCommandPathAutoCancelHandoffWithoutSubscriptionSeqOrdersSnapshot(t *testing.T) {
	backend := &mockBackend{}
	state := &headlessState{
		subscriptions:  map[string]bool{"idle": true},
		pendingHandoff: &headlessHandoffPayload{RequestID: "handoff-2", PlanPath: "/tmp/plan.md"},
	}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	handleHeadlessCommand(headlessCommand{Type: "send", Content: "revise"}, backend, state, to.writer())
	if env := findHeadlessEnvelopeValue(to.drain(), "handoff_cancelled"); env != nil {
		t.Fatalf("handoff_cancelled should not be forwarded without a subscription: %#v", env)
	}

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if stale.Seq == 0 || fresh.Seq <= stale.Seq {
		t.Errorf("stale seq = %d, fresh seq = %d, want fresh strictly newer", stale.Seq, fresh.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["pending_handoff"] != nil {
		t.Fatalf("pending_handoff = %#v, want null", payload["pending_handoff"])
	}
}

// status_response reports the tracked session id, falling back to the startup
// snapshot only before any restore was observed.
func TestHeadlessStatusReportsTrackedSession(t *testing.T) {
	to := newTestOut(t)
	state := &headlessState{sessionID: "sess-new"}

	handleHeadlessCommand(headlessCommand{Type: "status"}, &mockBackend{}, state, to.writer())

	env := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if env == nil {
		t.Fatal("status_response not emitted")
	}
	if payload := headlessPayloadMap(t, env.Payload); payload["session_id"] != "sess-new" {
		t.Errorf("session_id = %v, want sess-new (tracked id wins over startup snapshot)", payload["session_id"])
	}
}

// A finished background job's durable result is the only delivery channel for
// the JOB RESULT card, so it must be pushed explicitly.
func TestHeadlessBackgroundResultPush(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{"background_result": true}, sessionID: "sess-1"}

	envs := filterHeadlessEvent(agent.BackgroundResultAppendedEvent{
		Message:       message.Message{Content: "JOB RESULT job-1\noutput here"},
		TargetAgentID: "main",
		MessageIndex:  7,
	}, state)

	env := findHeadlessEnvelope(envs, "background_result")
	if env == nil {
		t.Fatal("background_result envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	if payload["content"] != "JOB RESULT job-1\noutput here" {
		t.Errorf("content = %v, want the durable result text", payload["content"])
	}
	if payload["target_agent_id"] != "main" {
		t.Errorf("target_agent_id = %v, want main", payload["target_agent_id"])
	}
	if payload["message_index"] != float64(7) {
		t.Errorf("message_index = %v, want 7", payload["message_index"])
	}
	if payload["session_id"] != "sess-1" {
		t.Errorf("session_id = %v, want the tracked session", payload["session_id"])
	}
}

// The durable row keeps the <system-reminder> wrapper for the model; the
// envelope integrators forward must carry the bare result text.
func TestHeadlessBackgroundResultStripsReminderWrapper(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{"background_result": true}, sessionID: "sess-1"}

	envs := filterHeadlessEvent(agent.BackgroundResultAppendedEvent{
		Message: message.Message{
			Role:    message.RoleUser,
			Kind:    message.KindBackgroundResult,
			Content: message.SystemReminderOverlayText("[Background job job-1 finished]\n\nStatus: completed (exit code 0)"),
		},
		TargetAgentID: "main",
		MessageIndex:  7,
	}, state)

	env := findHeadlessEnvelope(envs, "background_result")
	if env == nil {
		t.Fatal("background_result envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	want := "[Background job job-1 finished]\n\nStatus: completed (exit code 0)"
	if payload["content"] != want {
		t.Errorf("content = %v, want the bare result text %q", payload["content"], want)
	}
}

func TestHeadlessBackgroundResultRespectsSubscription(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{}}

	envs := filterHeadlessEvent(agent.BackgroundResultAppendedEvent{
		Message:       message.Message{Content: "JOB RESULT job-1"},
		TargetAgentID: "main",
	}, state)
	if len(envs) != 0 {
		t.Fatalf("background_result must not be forwarded without a subscription, got %v", envs)
	}
}

// Late LSP diagnostics are durable transcript rows with no other headless
// channel, so they are pushed explicitly and only to subscribers.
func TestHeadlessLSPFollowupPush(t *testing.T) {
	evt := agent.LSPFollowupEvent{Message: "main.go:\n[W] 3:1 unused value", MessageIndex: 7}
	unsubscribed := &headlessState{subscriptions: map[string]bool{"context_notice": true}, sessionID: "sess-1"}
	if envs := filterHeadlessEvent(evt, unsubscribed); findHeadlessEnvelope(envs, "lsp_followup") != nil {
		t.Fatal("lsp_followup must not be forwarded to a client that did not subscribe to it")
	}

	state := &headlessState{subscriptions: map[string]bool{"lsp_followup": true}, sessionID: "sess-1"}
	env := findHeadlessEnvelope(filterHeadlessEvent(evt, state), "lsp_followup")
	if env == nil {
		t.Fatal("lsp_followup envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	if payload["session_id"] != "sess-1" || payload["message"] != evt.Message || payload["message_index"] != float64(7) {
		t.Fatalf("payload = %v, want session, message and index", payload)
	}
}

func TestHeadlessProgressNoticePush(t *testing.T) {
	evt := agent.ProgressNoticeEvent{Message: "Report progress before continuing.", MessageIndex: 7}
	state := &headlessState{subscriptions: map[string]bool{}, sessionID: "sess-1"}
	if env := findHeadlessEnvelope(filterHeadlessEvent(evt, state), message.KindProgressNotice); env != nil {
		t.Fatal("unsubscribed client received progress notice")
	}
	state.subscriptions[message.KindProgressNotice] = true
	env := findHeadlessEnvelope(filterHeadlessEvent(evt, state), message.KindProgressNotice)
	if env == nil {
		t.Fatal("progress notice was not pushed")
	}
	payload := headlessPayloadMap(t, env.Payload)
	if payload["session_id"] != "sess-1" || payload["message"] != evt.Message || payload["message_index"] != float64(7) {
		t.Fatalf("unexpected progress notice: %v", payload)
	}
}

// Context-pressure warnings are durable user-facing alerts with no other
// headless channel, so they must be pushed explicitly. target_agent_id
// attributes the notice to the emitting SubAgent; the main session uses "main".
func TestHeadlessContextNoticePush(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{"context_notice": true}, sessionID: "sess-1"}

	envs := filterHeadlessEvent(agent.ContextNoticeEvent{
		Level:        "warning",
		Message:      "Context will be compacted at the next safe boundary.",
		MessageIndex: 12,
	}, state)

	env := findHeadlessEnvelope(envs, "context_notice")
	if env == nil {
		t.Fatal("context_notice envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	if payload["level"] != "warning" {
		t.Errorf("level = %v, want warning", payload["level"])
	}
	if payload["message"] != "Context will be compacted at the next safe boundary." {
		t.Errorf("message = %v, want the notice text", payload["message"])
	}
	if payload["message_index"] != float64(12) {
		t.Errorf("message_index = %v, want 12", payload["message_index"])
	}
	if payload["session_id"] != "sess-1" {
		t.Errorf("session_id = %v, want the tracked session", payload["session_id"])
	}
	if payload["target_agent_id"] != "main" {
		t.Errorf("target_agent_id = %v, want main for the main session", payload["target_agent_id"])
	}

	workerEnvs := filterHeadlessEvent(agent.ContextNoticeEvent{
		Level:        "imminent",
		Message:      "Compaction is imminent.",
		MessageIndex: 4,
		AgentID:      "worker-1",
	}, state)
	workerEnv := findHeadlessEnvelope(workerEnvs, "context_notice")
	if workerEnv == nil {
		t.Fatal("worker context_notice envelope not emitted")
	}
	workerPayload := headlessPayloadMap(t, workerEnv.Payload)
	if workerPayload["target_agent_id"] != "worker-1" {
		t.Errorf("target_agent_id = %v, want the emitting SubAgent", workerPayload["target_agent_id"])
	}
}

func TestHeadlessContextNoticeRespectsSubscription(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{}}

	envs := filterHeadlessEvent(agent.ContextNoticeEvent{Level: "warning", Message: "pressure"}, state)
	if len(envs) != 0 {
		t.Fatalf("context_notice must not be forwarded without a subscription, got %v", envs)
	}
}

// The new push types are part of the subscribable contract: an explicit
// subscribe listing them forwards them, and unknown names stay ignored.
func TestHeadlessSubscribeAcceptsNewPushTypes(t *testing.T) {
	to := newTestOut(t)
	state := &headlessState{}

	handleHeadlessCommand(headlessCommand{
		Type:   "subscribe",
		Events: []string{"session_switched", "background_result", "context_notice", "no_such_event"},
	}, &mockBackend{}, state, to.writer())
	to.drain()

	backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: "/sessions/sess-new"}
	state.sessionID = "sess-old"
	if envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, backend); findHeadlessEnvelope(envs, "session_switched") == nil {
		t.Error("session_switched not forwarded after subscribe")
	}
	if envs := filterHeadlessEvent(agent.BackgroundResultAppendedEvent{
		Message: message.Message{Content: "JOB RESULT"},
	}, state); findHeadlessEnvelope(envs, "background_result") == nil {
		t.Error("background_result not forwarded after subscribe")
	}
	if envs := filterHeadlessEvent(agent.ContextNoticeEvent{Level: "warning", Message: "m"}, state); findHeadlessEnvelope(envs, "context_notice") == nil {
		t.Error("context_notice not forwarded after subscribe")
	}

	state.mu.Lock()
	subscribedUnknown := state.subscriptions["no_such_event"]
	state.mu.Unlock()
	if subscribedUnknown {
		t.Error("unknown event names must not enter subscriptions")
	}
}

// An unsubscribed event-loop mutation still bumps seq: the cache moved, so a
// status snapshot copied before it must compare older than a later snapshot.
func TestHeadlessUnsubscribedEventLoopMutationBumpsSeq(t *testing.T) {
	backend := &mockBackend{}
	state := &headlessState{
		sessionID:     "sess-old",
		subscriptions: map[string]bool{"idle": true},
	}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	// session_switched is not subscribed, so no envelope is emitted, but the
	// tracked session moves and the version must advance.
	switchBackend := sessionDirBackend{mockBackend: &mockBackend{}, dir: "/tmp/chord/sess-new"}
	if envs := filterHeadlessEvent(agent.SessionRestoredEvent{}, state, switchBackend); len(envs) != 0 {
		t.Fatalf("session_switched must not be forwarded without a subscription, got %v", envs)
	}

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if stale.Seq == 0 || fresh.Seq <= stale.Seq {
		t.Errorf("stale seq = %d, fresh seq = %d, want fresh strictly newer", stale.Seq, fresh.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["session_id"] != "sess-new" {
		t.Errorf("session_id = %v, want sess-new", payload["session_id"])
	}
}

// A command-path role switch without a role_change subscription still bumps
// seq, so snapshots before and after compare ordered.
func TestHeadlessCommandPathRoleChangeWithoutSubscriptionBumpsSeq(t *testing.T) {
	backend := &mockBackend{availableRoles: []string{"builder", "planner"}, currentRole: "builder"}
	state := &headlessState{role: "builder", subscriptions: map[string]bool{"idle": true}}

	to := newTestOut(t)
	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	stale := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if stale == nil {
		t.Fatal("status_response not emitted")
	}

	handleHeadlessCommand(headlessCommand{Type: "role", Action: "set", Role: "planner"}, backend, state, to.writer())
	if env := findHeadlessEnvelopeValue(to.drain(), "role_change"); env != nil {
		t.Fatalf("role_change should not be forwarded without a subscription: %#v", env)
	}

	handleHeadlessCommand(headlessCommand{Type: "status"}, backend, state, to.writer())
	fresh := findHeadlessEnvelopeValue(to.drain(), "status_response")
	if fresh == nil {
		t.Fatal("second status_response not emitted")
	}
	if stale.Seq == 0 || fresh.Seq <= stale.Seq {
		t.Errorf("stale seq = %d, fresh seq = %d, want fresh strictly newer", stale.Seq, fresh.Seq)
	}
	if payload := headlessPayloadMap(t, fresh.Payload); payload["current_role"] != "planner" {
		t.Errorf("current_role = %v, want planner", payload["current_role"])
	}
}

// discardEventSender stands in for the agent a job reports its completion to:
// running_jobs only counts jobs whose end delivers a notification, and a job
// started without a sender can deliver none.
type discardEventSender struct{}

func (discardEventSender) SendAgentEvent(string, string, any) {}

// gatedEventSender blocks a job's completion delivery until the test releases
// it, so the "finished but not consumed" window is directly observable.
type gatedEventSender struct {
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func (s *gatedEventSender) SendAgentEvent(string, string, any) {
	s.enterOnce.Do(func() { close(s.entered) })
	<-s.release
}

func (s *gatedEventSender) releaseDelivery() {
	s.releaseOnce.Do(func() { close(s.release) })
}

// headlessJobContext is the start context a main-agent shell call gives a
// background job of the session in dir.
func headlessJobContext(ctx context.Context, dir string) context.Context {
	ctx = tools.WithSessionDir(ctx, dir)
	ctx = tools.WithAgentID(ctx, "main")
	return tools.WithEventSender(ctx, discardEventSender{})
}

func acknowledgeAndWaitForHeadlessJob(t *testing.T, sessionDir, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, ok := tools.JobStateByID(sessionDir, id)
		if !ok || (!state.Active() && !state.ResultPending) {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("job %s in session %s did not finish during cleanup: %+v", id, sessionDir, state)
			if _, err := tools.StopAllJobsForSessionSwitch(sessionDir); err != nil {
				t.Errorf("stop job %s in session %s after cleanup timeout: %v", id, sessionDir, err)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	tools.AckJobFinishedNotification(sessionDir, id)
	if err := tools.MarkJobResultConsumed(sessionDir, id); err != nil {
		t.Errorf("mark job %s result consumed during cleanup: %v", id, err)
	}
	if _, err := tools.StopAllJobsForSessionSwitch(sessionDir); err != nil {
		t.Errorf("wait for job %s settlement during cleanup: %v", id, err)
	}
}

// idle forwards the running-job count the agent captured on its loop when it
// went idle, instead of taking a later snapshot: by the time the output
// goroutine handles the event, a job may have finished and had its
// notification consumed, and a recount would report a final-looking zero.
func TestHeadlessIdleForwardsCapturedRunningJobs(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{"idle": true}}
	backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: t.TempDir()}
	env := findHeadlessEnvelope(filterHeadlessEvent(agent.GlobalIdleEvent{RunningJobs: 2}, state, backend), "idle")
	if env == nil {
		t.Fatal("idle envelope not emitted")
	}
	if got := headlessPayloadMap(t, env.Payload)["running_jobs"]; got != float64(2) {
		t.Fatalf("running_jobs = %v, want the captured 2", got)
	}
}

// A background job that is still running when the agents go quiet will wake
// the main agent once it finishes, so it counts as a running job: an
// integration waiting for the work to end must be able to tell this idle from
// a final one.
func TestHeadlessRunningJobsCountsLiveJobs(t *testing.T) {
	t.Cleanup(tools.ResetJobRegistryForTest())
	active := t.TempDir()
	other := t.TempDir()
	runningJobs := func() int {
		return headlessRunningJobs(sessionDirBackend{mockBackend: &mockBackend{}, dir: active})
	}
	if got := runningJobs(); got != 0 {
		t.Fatalf("running_jobs without jobs = %v, want 0", got)
	}
	id, err := tools.ExecuteJobForTest(headlessJobContext(context.Background(), active), "sleep 30", "sleeper", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tools.StopJobByUser(active, id, "test cleanup")
		acknowledgeAndWaitForHeadlessJob(t, active, id)
	})
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs with a live job = %v, want 1", got)
	}
	// A job another session started cannot wake this session's agent, so it
	// must not keep this idle from reading as final.
	otherID, err := tools.ExecuteJobForTest(headlessJobContext(context.Background(), other), "sleep 30", "other-sleeper", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tools.StopJobByUser(other, otherID, "test cleanup")
		acknowledgeAndWaitForHeadlessJob(t, other, otherID)
	})
	if got := runningJobs(); got != 1 {
		t.Fatalf("another session's job must not be counted = %v, want 1", got)
	}
}

// A job that has finished but whose completion notification has not been
// consumed by the agent still counts as pending work: an idle published in
// that window must not read as final, or an integration would stop consuming
// events before the JOB RESULT arrives.
func TestHeadlessRunningJobsCountsUnconsumedJobNotifications(t *testing.T) {
	t.Cleanup(tools.ResetJobRegistryForTest())
	active := t.TempDir()
	sender := &gatedEventSender{entered: make(chan struct{}), release: make(chan struct{})}
	ctx := tools.WithSessionDir(context.Background(), active)
	ctx = tools.WithAgentID(ctx, "main")
	ctx = tools.WithEventSender(ctx, sender)
	runningJobs := func() int {
		return headlessRunningJobs(sessionDirBackend{mockBackend: &mockBackend{}, dir: active})
	}
	if got := runningJobs(); got != 0 {
		t.Fatalf("running_jobs without jobs = %v, want 0", got)
	}
	id, err := tools.ExecuteJobForTest(ctx, "exit 0", "quick-finisher", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sender.releaseDelivery()
		acknowledgeAndWaitForHeadlessJob(t, active, id)
	})
	<-sender.entered
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs with an unconsumed completion = %v, want 1", got)
	}
	sender.releaseDelivery()
	// Delivery returning is not consumption: the agent has not handled the
	// queued event yet, so the job still counts.
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs after delivery but before consumption = %v, want 1", got)
	}
	tools.AckJobFinishedNotification(active, id)
	if got := runningJobs(); got != 0 {
		t.Fatalf("running_jobs after the agent consumed the notification = %v, want 0", got)
	}
}

// A standalone job_kill delivers a user-stopped result to the owner, so the
// detached job remains counted until the agent consumes that notification.
func TestHeadlessRunningJobsTracksJobKillUntilNotificationConsumed(t *testing.T) {
	t.Cleanup(tools.ResetJobRegistryForTest())
	active := t.TempDir()
	sender := &gatedEventSender{entered: make(chan struct{}), release: make(chan struct{})}
	ctx := tools.WithSessionDir(t.Context(), active)
	ctx = tools.WithAgentID(ctx, "main")
	ctx = tools.WithEventSender(ctx, sender)
	runningJobs := func() int {
		return headlessRunningJobs(sessionDirBackend{mockBackend: &mockBackend{}, dir: active})
	}

	killedID, err := tools.ExecuteJobForTest(ctx, "sleep 30", "killed-sleeper", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sender.releaseDelivery()
		tools.StopJobByUser(active, killedID, "test cleanup")
		select {
		case <-sender.entered:
		case <-time.After(3 * time.Second):
			t.Error("stopped job did not deliver its completion notification")
		}
		acknowledgeAndWaitForHeadlessJob(t, active, killedID)
	})
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs with a live background job = %v, want 1", got)
	}
	args, err := json.Marshal(map[string]string{"job_id": killedID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (tools.JobKillTool{}).Execute(ctx, args); err != nil {
		t.Fatalf("job_kill: %v", err)
	}
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs after job_kill before its result is consumed = %v, want 1", got)
	}
	select {
	case <-sender.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("job_kill did not deliver its completion notification")
	}
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs after result delivery but before consumption = %v, want 1", got)
	}
	sender.releaseDelivery()
	if got := runningJobs(); got != 1 {
		t.Fatalf("running_jobs after delivery returns but before consumption = %v, want 1", got)
	}
	tools.AckJobFinishedNotification(active, killedID)
	if got := runningJobs(); got != 0 {
		t.Fatalf("running_jobs after the agent consumed the notification = %v, want 0", got)
	}
}

// status_response is the snapshot an integration polls, so it has to report the
// same running-job count as idle, scoped to the session the backend runs: a job
// another session of this process started cannot wake this session's agent and
// must not keep the count above zero.
func TestHeadlessStatusReportsRunningJobsForTheActiveSession(t *testing.T) {
	t.Cleanup(tools.ResetJobRegistryForTest())
	active := t.TempDir()
	other := t.TempDir()

	statusJobs := func() any {
		t.Helper()
		to := newTestOut(t)
		backend := sessionDirBackend{mockBackend: &mockBackend{}, dir: active}
		handleHeadlessCommand(headlessCommand{Type: "status"}, backend, &headlessState{sessionID: filepath.Base(active)}, to.writer())
		env := findHeadlessEnvelopeValue(to.drain(), "status_response")
		if env == nil {
			t.Fatal("status_response not emitted")
		}
		return headlessPayloadMap(t, env.Payload)["running_jobs"]
	}

	if got := statusJobs(); got != float64(0) {
		t.Fatalf("running_jobs without jobs = %v, want 0", got)
	}
	activeID, err := tools.ExecuteJobForTest(headlessJobContext(t.Context(), active), "sleep 30", "active-session-sleeper", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tools.StopJobByUser(active, activeID, "test cleanup")
		acknowledgeAndWaitForHeadlessJob(t, active, activeID)
	})
	if got := statusJobs(); got != float64(1) {
		t.Fatalf("running_jobs with this session's job = %v, want 1", got)
	}
	otherID, err := tools.ExecuteJobForTest(headlessJobContext(t.Context(), other), "sleep 30", "other-session-sleeper", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tools.StopJobByUser(other, otherID, "test cleanup")
		acknowledgeAndWaitForHeadlessJob(t, other, otherID)
	})
	if got := statusJobs(); got != float64(1) {
		t.Fatalf("another session's job must not be counted = %v, want 1", got)
	}
}
