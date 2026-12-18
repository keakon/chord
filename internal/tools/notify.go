package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/permission"
)

// SubAgentMessenger is the interface used by NotifyTool to continue or reply to
// an existing worker without importing the agent package.
type SubAgentMessenger interface {
	NotifySubAgent(ctx context.Context, taskID, message, kind string) (TaskHandle, error)
}

type StructuredSubAgentMessenger interface {
	NotifySubAgentMessage(ctx context.Context, request AgentResponseRequest) (TaskHandle, error)
}

// UnwakingSubAgentMessenger delivers a plain targeted message with wake=false:
// a worker parked waiting for its owner's reply records the message in its own
// transcript and stays parked instead of being resumed for it.
type UnwakingSubAgentMessenger interface {
	NotifySubAgentWithoutWake(ctx context.Context, taskID, message, kind string) (TaskHandle, error)
}

type AgentResponseRequest struct {
	TargetTaskID  string
	Message       string
	Kind          string
	CorrelationID string
	// NoWake is the wake=false choice: a parked worker records the response
	// and stays waiting instead of being resumed for it.
	NoWake bool
}

// NotifyParamWake is the optional targeted-notify boolean that decides whether
// a worker parked waiting for its owner is resumed for the message.
const NotifyParamWake = "wake"

type NotifyTool struct {
	sender      EventSender
	messenger   SubAgentMessenger
	allowOwner  bool
	allowTarget bool
}

func NewNotifyTool(sender EventSender, messenger SubAgentMessenger, allowOwner, allowTarget bool) *NotifyTool {
	return &NotifyTool{
		sender:      sender,
		messenger:   messenger,
		allowOwner:  allowOwner,
		allowTarget: allowTarget,
	}
}

type notifyArgs struct {
	Message       string          `json:"message"`
	TargetTaskID  string          `json:"target_task_id,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	MessageType   string          `json:"message_type,omitempty"`
	Subtype       string          `json:"subtype,omitempty"`
	CorrelationID string          `json:"correlation_id,omitempty"`
	Payload       json.RawMessage `json:"payload,omitzero"`
	// Wake is NotifyParamWake; nil means the default, true.
	Wake *bool `json:"wake,omitzero"`
}

// AgentNotifyPayload is the structured owner-update payload emitted by Notify.
type AgentNotifyPayload struct {
	Message       string          `json:"message"`
	Kind          string          `json:"kind,omitempty"`
	MessageType   string          `json:"message_type,omitempty"`
	Subtype       string          `json:"subtype,omitempty"`
	CorrelationID string          `json:"correlation_id,omitempty"`
	Payload       json.RawMessage `json:"payload,omitzero"`
}

func (NotifyTool) Name() string { return NameNotify }

// targetedNotifyResumeNote states which workers a targeted message can still
// reach. A worker that finished or failed is restarted with its full transcript,
// which is what makes "tell the worker what to fix" cheaper than delegating the
// same work to someone who has to rediscover the context.
const targetedNotifyResumeNote = "A worker that already finished or failed is resumed with its own history, " +
	"so send it the correction rather than delegating the same work to a fresh worker. " +
	"A cancelled task is not resumable; delegate again if the work should still happen."

// notifyResponseCorrelationHint is appended to response-delivery rejections
// (a missing correlation_id, or one that does not match a pending request) so
// the model can recover instead of retrying the same response with a guessed
// id: message_type=response answers exactly one pending request, and a plain
// follow-up is not a response.
// notifyWakeParamDescription tells the owner when a reply should leave a
// waiting worker parked. Resuming a worker only to hear "keep waiting" costs a
// model request and invites it to escalate the same blocker again.
const notifyWakeParamDescription = "Targeted messages only; defaults to true. Set false when the worker should keep waiting and your message adds no new instruction " +
	"(for example an acknowledgement, or confirmation that its dependency is still pending): a worker parked waiting for your reply then records the message and reads it before its next real wake, instead of being resumed now. " +
	"Keep the default when you deliver the dependency, a decision it must act on, or any new instruction. wake=false applies only to a worker that is waiting for your reply."

const notifyResponseCorrelationHint = "message_type=response answers only a real pending request: " +
	"correlation_id must be the id that request actually carries, and must never be invented, guessed, or reused. " +
	"If you meant a plain follow-up to the target, call notify again without the message_type and correlation_id keys, " +
	"keeping target_task_id, message, and optionally kind. " +
	"If you do need to answer but cannot find the genuine correlation_id, stop this response and ask for coordination instead of substituting any other id."

func (t *NotifyTool) Description() string {
	// How to answer a pending request is owned by the message_type and
	// correlation_id parameter descriptions.
	const usageRule = "For a plain targeted note, provide target_task_id, message, and optionally kind; message_type and correlation_id are only for answering a pending request, as their parameter descriptions state. " +
		"To a worker waiting for your reply, send " + NotifyParamWake + "=false when it should keep waiting and your message adds no new instruction, so it is not resumed just to wait again. "
	switch {
	case t.allowOwner && t.allowTarget:
		return "Send a non-blocking update. Without target_task_id, notify your owner agent and continue working. " +
			"With target_task_id, deliver a clarification, correction, or follow-up to a specific delegated worker without escalating. " + usageRule + targetedNotifyResumeNote
	case t.allowTarget:
		return "Send a non-blocking clarification, decision, or correction to a delegated worker identified by target_task_id. " + usageRule + targetedNotifyResumeNote
	default:
		return "Send a non-blocking progress update or intermediate result to your owner agent and continue working."
	}
}

func (t *NotifyTool) Parameters() map[string]any {
	// Each variant describes only the message shapes it can send, so a
	// target-only surface never mentions owner notifications and vice versa.
	const responseCorrelation = "Required for message_type=response: the exact correlation_id of the pending request being answered, never an invented, guessed, or reused one. Omit it for a plain targeted message."
	var messageTypeDesc, correlationDesc string
	switch {
	case t.allowOwner && t.allowTarget:
		messageTypeDesc = "progress or notice for an owner notification; response only to answer a pending request from a delegated worker, together with its correlation_id. Omit it for a plain targeted message."
		correlationDesc = responseCorrelation + " Optional for an owner notification."
	case t.allowTarget:
		messageTypeDesc = "Set response only to answer a pending request from the delegated worker, together with its correlation_id. Omit it for a plain targeted message."
		correlationDesc = responseCorrelation
	default:
		messageTypeDesc = "progress or notice for this owner notification."
		correlationDesc = "Optional correlation id for this owner notification."
	}
	properties := map[string]any{
		"message": map[string]any{
			"type":        "string",
			"description": "The update, clarification, or intermediate result to deliver.",
		},
		"kind": map[string]any{
			"type":        "string",
			"description": "Optional message kind hint such as progress, clarification, correction, or constraint_update.",
		},
		"message_type":   map[string]any{"type": "string", "description": messageTypeDesc},
		"correlation_id": map[string]any{"type": "string", "description": correlationDesc},
	}
	messageTypes := []string{"response"}
	if t.allowOwner {
		messageTypes = []string{"progress", "notice"}
		if t.allowTarget {
			messageTypes = append(messageTypes, "response")
		}
		properties["subtype"] = map[string]any{"type": "string", "description": "Optional application-defined subtype for an owner notification, not a targeted message."}
		properties["payload"] = map[string]any{"type": "object", "description": "Optional JSON object for an owner notification, limited to 32 KiB. Not available for targeted messages."}
	}
	properties["message_type"].(map[string]any)["enum"] = messageTypes
	required := []string{"message"}
	if t.allowTarget {
		targetDesc := "Durable task handle of the delegated worker to notify."
		if t.allowOwner {
			targetDesc += " Omit it to notify your owner instead."
		} else {
			required = append(required, "target_task_id")
		}
		properties["target_task_id"] = map[string]any{"type": "string", "description": targetDesc}
		properties[NotifyParamWake] = map[string]any{"type": "boolean", "description": notifyWakeParamDescription}
	}
	params := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             required,
		"additionalProperties": false,
	}
	return params
}

func (NotifyTool) IsReadOnly() bool { return false }

func (t *NotifyTool) IsAvailable() bool {
	return t.allowOwner || t.allowTarget
}

func (t *NotifyTool) VisibleWithRuleset(ruleset permission.Ruleset) bool {
	return !ruleset.IsDisabled(NameNotify)
}

func (t *NotifyTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a notifyArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	a.Message = strings.TrimSpace(a.Message)
	a.TargetTaskID = strings.TrimSpace(a.TargetTaskID)
	a.Kind = strings.TrimSpace(a.Kind)
	a.MessageType = strings.TrimSpace(a.MessageType)
	a.Subtype = strings.TrimSpace(a.Subtype)
	a.CorrelationID = strings.TrimSpace(a.CorrelationID)
	if len(a.Subtype) > 256 || len(a.CorrelationID) > 256 || len(a.Payload) > 32*1024 {
		return "", fmt.Errorf("structured message metadata exceeds size limit")
	}
	if len(a.Payload) > 0 {
		trimmed := []byte(strings.TrimSpace(string(a.Payload)))
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return "", fmt.Errorf("payload must be a JSON object")
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
			return "", fmt.Errorf("payload must be a JSON object")
		}
		a.Payload = append(json.RawMessage(nil), trimmed...)
	}

	if a.Message == "" {
		return "", fmt.Errorf("message is required")
	}
	if a.MessageType == "response" && a.TargetTaskID == "" {
		return "", fmt.Errorf("message_type=response requires target_task_id and correlation_id")
	}
	if a.MessageType != "" && a.MessageType != "progress" && a.MessageType != "notice" && a.MessageType != "response" {
		return "", fmt.Errorf("message_type must be progress, notice, or response")
	}

	if a.Wake != nil && a.TargetTaskID == "" {
		return "", fmt.Errorf("%s applies only to a targeted message with target_task_id", NotifyParamWake)
	}
	noWake := a.Wake != nil && !*a.Wake

	if a.TargetTaskID != "" {
		if !t.allowTarget {
			return "", fmt.Errorf("target_task_id is not available in this role")
		}
		if a.MessageType == "response" {
			messenger, ok := t.messenger.(StructuredSubAgentMessenger)
			if !ok {
				return "", fmt.Errorf("structured response delivery is unavailable")
			}
			if a.CorrelationID == "" {
				return "", fmt.Errorf("correlation_id is required for response: %s", notifyResponseCorrelationHint)
			}
			if a.Subtype != "" || len(a.Payload) != 0 {
				return "", fmt.Errorf("subtype and payload are unavailable for response")
			}
			handle, err := messenger.NotifySubAgentMessage(ctx, AgentResponseRequest{
				TargetTaskID: a.TargetTaskID, Message: a.Message, Kind: a.Kind, CorrelationID: a.CorrelationID, NoWake: noWake,
			})
			if err != nil {
				if strings.Contains(err.Error(), "unknown pending request") {
					return "", fmt.Errorf("%w: %s", err, notifyResponseCorrelationHint)
				}
				return "", err
			}
			out, err := jsonx.Marshal(handle)
			if err != nil {
				return "", fmt.Errorf("marshal notify handle: %w", err)
			}
			return string(out), nil
		}
		if a.MessageType != "" || a.Subtype != "" || a.CorrelationID != "" || len(a.Payload) != 0 {
			return "", fmt.Errorf("plain targeted notify accepts message, kind, and %s; structured replies require message_type=response and correlation_id, without subtype or payload", NotifyParamWake)
		}
		if t.messenger == nil {
			return "", fmt.Errorf("targeted notify is not available")
		}
		var handle TaskHandle
		var err error
		if noWake {
			unwaking, ok := t.messenger.(UnwakingSubAgentMessenger)
			if !ok {
				return "", fmt.Errorf("%s=false is unavailable for targeted messages", NotifyParamWake)
			}
			handle, err = unwaking.NotifySubAgentWithoutWake(ctx, a.TargetTaskID, a.Message, a.Kind)
		} else {
			handle, err = t.messenger.NotifySubAgent(ctx, a.TargetTaskID, a.Message, a.Kind)
		}
		if err != nil {
			return "", err
		}
		out, err := jsonx.Marshal(handle)
		if err != nil {
			return "", fmt.Errorf("marshal notify handle: %w", err)
		}
		return string(out), nil
	}

	if !t.allowOwner {
		return "", fmt.Errorf("target_task_id is required in this context")
	}
	if t.sender == nil {
		return "", fmt.Errorf("event sender not available (no EventSender configured)")
	}
	if a.MessageType == "" {
		a.MessageType = "progress"
	}
	if a.MessageType != "progress" && a.MessageType != "notice" {
		return "", fmt.Errorf("message_type must be progress or notice")
	}
	agentID := AgentIDFromContext(ctx)
	t.sender.SendAgentEvent(EventAgentNotify, agentID, AgentNotifyPayload{
		Message: a.Message, Kind: a.Kind, MessageType: a.MessageType, Subtype: a.Subtype,
		CorrelationID: a.CorrelationID, Payload: a.Payload,
	})
	return "Your owner agent has been notified. Continue working.", nil
}
