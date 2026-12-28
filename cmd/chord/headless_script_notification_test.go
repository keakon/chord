package main

import (
	"testing"

	"github.com/keakon/chord/internal/agent"
)

func scriptNotificationMailboxForHeadless() agent.SubAgentMailboxMessage {
	return agent.SubAgentMailboxMessage{
		MessageID:     "script-notify:7:step-1",
		OwnerAgentID:  "worker-1",
		OwnerTaskID:   "task-1",
		Kind:          agent.SubAgentMailboxKindNotice,
		Subtype:       "blocked",
		Summary:       "waiting for a lock",
		SourceTaskID:  "task-1",
		SourceAttempt: 2,
		SourceJob:     "7",
		SourcePath:    "artifacts/report.txt",
		EventID:       "step-1",
		ReportOnly:    true,
	}
}

func TestHeadlessScriptNotificationPush(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{headlessScriptNotification: true}, sessionID: "sess-1"}

	envs := filterHeadlessEvent(agent.MailboxQueuedEvent{Message: scriptNotificationMailboxForHeadless()}, state)

	env := findHeadlessEnvelope(envs, headlessScriptNotification)
	if env == nil {
		t.Fatal("script_notification envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	want := map[string]any{
		"session_id":      "sess-1",
		"message_id":      "script-notify:7:step-1",
		"source_job":      "7",
		"event_id":        "step-1",
		"kind":            "blocked",
		"summary":         "waiting for a lock",
		"target_agent_id": "worker-1",
		"source_task_id":  "task-1",
		"source_attempt":  float64(2),
		"path":            "artifacts/report.txt",
	}
	for key, value := range want {
		if payload[key] != value {
			t.Errorf("payload[%q] = %v, want %v", key, payload[key], value)
		}
	}
}

func TestHeadlessScriptNotificationTargetsMainWithoutOwner(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{headlessScriptNotification: true}, sessionID: "sess-1"}
	msg := scriptNotificationMailboxForHeadless()
	msg.OwnerAgentID, msg.OwnerTaskID, msg.SourceTaskID, msg.SourceAttempt = "", "", "", 0

	env := findHeadlessEnvelope(filterHeadlessEvent(agent.MailboxQueuedEvent{Message: msg}, state), headlessScriptNotification)
	if env == nil {
		t.Fatal("script_notification envelope not emitted")
	}
	payload := headlessPayloadMap(t, env.Payload)
	if payload["target_agent_id"] != "main" {
		t.Errorf("target_agent_id = %v, want main", payload["target_agent_id"])
	}
	if _, ok := payload["source_task_id"]; ok {
		t.Errorf("payload = %v, want no source task for a main-owned job", payload)
	}
}

func TestHeadlessScriptNotificationIgnoresAgentMailbox(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{headlessScriptNotification: true}, sessionID: "sess-1"}
	msg := scriptNotificationMailboxForHeadless()
	msg.SourceJob = ""

	if env := findHeadlessEnvelope(filterHeadlessEvent(agent.MailboxQueuedEvent{Message: msg}, state), headlessScriptNotification); env != nil {
		t.Fatalf("envelope = %#v, want agent mailbox rows left to their producer events", env)
	}
}

func TestHeadlessScriptNotificationRespectsSubscription(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{}, sessionID: "sess-1"}

	if env := findHeadlessEnvelope(filterHeadlessEvent(agent.MailboxQueuedEvent{Message: scriptNotificationMailboxForHeadless()}, state), headlessScriptNotification); env != nil {
		t.Fatalf("envelope = %#v, want nothing without a subscription", env)
	}
}

func TestHeadlessScriptNotificationCarriesPath(t *testing.T) {
	state := &headlessState{subscriptions: map[string]bool{headlessScriptNotification: true}, sessionID: "sess-1"}
	msg := scriptNotificationMailboxForHeadless()
	msg.SourcePath = "build/report.txt"

	env := findHeadlessEnvelope(filterHeadlessEvent(agent.MailboxQueuedEvent{Message: msg}, state), headlessScriptNotification)
	if env == nil {
		t.Fatal("script_notification envelope not emitted")
	}
	if payload := headlessPayloadMap(t, env.Payload); payload["path"] != "build/report.txt" {
		t.Errorf("path = %v, want build/report.txt", payload["path"])
	}
}
