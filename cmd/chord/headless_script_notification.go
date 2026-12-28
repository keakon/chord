package main

import (
	"strings"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/identity"
)

// headlessScriptNotificationPayload is the integrator-facing view of a Shell
// job notification. Source fields come from the job capability, never from the
// script; summary is the script's untrusted text.
func headlessScriptNotificationPayload(sessionID string, msg agent.SubAgentMailboxMessage) map[string]any {
	targetAgentID := strings.TrimSpace(msg.OwnerAgentID)
	if targetAgentID == "" {
		targetAgentID = identity.MainAgentID
	}
	payload := map[string]any{
		"session_id":      sessionID,
		"message_id":      strings.TrimSpace(msg.MessageID),
		"source_job":      strings.TrimSpace(msg.SourceJob),
		"event_id":        strings.TrimSpace(msg.EventID),
		"kind":            strings.TrimSpace(msg.Subtype),
		"summary":         msg.Summary,
		"target_agent_id": targetAgentID,
	}
	if taskID := strings.TrimSpace(msg.SourceTaskID); taskID != "" {
		payload["source_task_id"] = taskID
		payload["source_attempt"] = msg.SourceAttempt
	}
	if path := strings.TrimSpace(msg.SourcePath); path != "" {
		payload["path"] = path
	}
	return payload
}
