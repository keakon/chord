package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	acp "github.com/coder/acp-go-sdk"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

type acpToolCall struct {
	ExternalName string
	ChordName    string
	RawInput     json.RawMessage
	Args         json.RawMessage
	Fingerprint  [32]byte
	mappingErr   error
}

const unsupportedACPToolName = "unsupported ACP tool"

func (call acpToolCall) displayName() string {
	return blankToDefault(call.ChordName, blankToDefault(call.ExternalName, unsupportedACPToolName))
}

func acpInputJSON(input any) (json.RawMessage, error) {
	if input == nil {
		return nil, fmt.Errorf("external ACP tool input is missing")
	}
	raw, err := jsonx.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encode external ACP tool input: %w", err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, fmt.Errorf("external ACP tool input must be an object")
	}
	return raw, nil
}

func mapAntigravityTool(name string, input any) (string, json.RawMessage, json.RawMessage, error) {
	if name == "call_mcp_tool" {
		return "", nil, nil, fmt.Errorf("external ACP MCP tools are unsupported")
	}
	raw, err := acpInputJSON(input)
	if err != nil {
		return "", nil, raw, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", nil, raw, err
	}
	var chordName string
	var args any
	switch name {
	case "run_command":
		if err := acpOnlyFields(fields, "CommandLine", "Cwd", "WaitMsBeforeAsync", "toolSummary", "IsDaemon", "BypassSandbox", "NotificationTimeoutSeconds"); err != nil {
			return "", nil, raw, err
		}
		command, err := acpStringField(fields, "CommandLine", true)
		if err != nil || strings.TrimSpace(command) == "" {
			return "", nil, raw, fmt.Errorf("run_command requires CommandLine")
		}
		workdir, err := acpStringField(fields, "Cwd", false)
		if err != nil {
			return "", nil, raw, err
		}
		description, err := acpStringField(fields, "toolSummary", false)
		if err != nil {
			return "", nil, raw, err
		}
		yield, err := acpIntField(fields, "WaitMsBeforeAsync")
		if err != nil || yield != nil && *yield < 0 {
			return "", nil, raw, fmt.Errorf("run_command has an invalid WaitMsBeforeAsync")
		}
		daemon, err := acpBoolField(fields, "IsDaemon")
		if err != nil || daemon {
			return "", nil, raw, fmt.Errorf("run_command IsDaemon is unsupported")
		}
		bypass, err := acpBoolField(fields, "BypassSandbox")
		if err != nil || bypass {
			return "", nil, raw, fmt.Errorf("run_command BypassSandbox is unsupported")
		}
		timeout, err := acpIntField(fields, "NotificationTimeoutSeconds")
		if err != nil || timeout != nil && *timeout != 0 {
			return "", nil, raw, fmt.Errorf("run_command NotificationTimeoutSeconds is unsupported")
		}
		mapped := map[string]any{"command": command}
		if workdir != "" {
			mapped["workdir"] = workdir
		}
		if description != "" {
			mapped["description"] = description
		}
		if yield != nil {
			mapped["yield_time_ms"] = yield
		}
		chordName, args = tools.NameShell, mapped
	case "read_file":
		if err := acpOnlyFields(fields, "Path", "StartLine", "EndLine", "ByteOffset"); err != nil {
			return "", nil, raw, err
		}
		path, err := acpStringField(fields, "Path", true)
		if err != nil || strings.TrimSpace(path) == "" {
			return "", nil, raw, fmt.Errorf("read_file requires Path")
		}
		// agy executes the read itself, so the range fields only narrow where
		// inside the already authorized path it reads and never change the
		// permission decision. Map the 1-indexed inclusive line range onto the
		// Chord read card; ByteOffset (agy's truncation-resume cursor) has no
		// Chord read equivalent and survives only in the original-args audit.
		startLine, err := acpIntField(fields, "StartLine")
		if err != nil {
			return "", nil, raw, fmt.Errorf("read_file has an invalid StartLine")
		}
		endLine, err := acpIntField(fields, "EndLine")
		if err != nil {
			return "", nil, raw, fmt.Errorf("read_file has an invalid EndLine")
		}
		if _, err := acpIntField(fields, "ByteOffset"); err != nil {
			return "", nil, raw, fmt.Errorf("read_file has an invalid ByteOffset")
		}
		mapped := map[string]any{"path": path}
		switch {
		case startLine != nil:
			mapped["offset"] = *startLine
			if endLine != nil && *endLine >= *startLine {
				mapped["limit"] = *endLine - *startLine + 1
			}
		case endLine != nil:
			mapped["offset"] = 1
			mapped["limit"] = *endLine
		}
		chordName, args = tools.NameRead, mapped
	case "write_file":
		if err := acpOnlyFields(fields, "Path", "Content", "Append", "Overwrite"); err != nil {
			return "", nil, raw, err
		}
		path, err := acpStringField(fields, "Path", true)
		if err != nil || strings.TrimSpace(path) == "" {
			return "", nil, raw, fmt.Errorf("write_file requires Path")
		}
		content, err := acpStringField(fields, "Content", true)
		if err != nil {
			return "", nil, raw, fmt.Errorf("write_file requires Content")
		}
		appendMode, err := acpBoolField(fields, "Append")
		if err != nil || appendMode {
			return "", nil, raw, fmt.Errorf("write_file Append is unsupported")
		}
		overwrite, err := acpOptionalBoolField(fields, "Overwrite")
		if err != nil || overwrite == nil || !*overwrite {
			return "", nil, raw, fmt.Errorf("write_file requires Overwrite=true")
		}
		chordName, args = tools.NameWrite, map[string]string{"path": path, "content": content}
	case "edit_file":
		if err := acpOnlyFields(fields, "Path", "Target", "Replacement"); err != nil {
			return "", nil, raw, err
		}
		path, err := acpStringField(fields, "Path", true)
		if err != nil || strings.TrimSpace(path) == "" {
			return "", nil, raw, fmt.Errorf("edit_file requires Path")
		}
		target, err := acpStringField(fields, "Target", true)
		if err != nil {
			return "", nil, raw, fmt.Errorf("edit_file requires Target")
		}
		replacement, err := acpStringField(fields, "Replacement", true)
		if err != nil {
			return "", nil, raw, fmt.Errorf("edit_file requires Replacement")
		}
		chordName, args = tools.NameEdit, map[string]string{"path": path, "old_string": target, "new_string": replacement}
	default:
		return "", nil, raw, fmt.Errorf("unsupported external ACP tool %q", name)
	}
	mapped, err := jsonx.Marshal(args)
	if err != nil {
		return "", nil, raw, fmt.Errorf("encode mapped ACP tool input: %w", err)
	}
	return chordName, mapped, raw, nil
}

func acpOnlyFields(fields map[string]json.RawMessage, allowed ...string) error {
	allow := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allow[key] = struct{}{}
	}
	for key := range fields {
		if _, ok := allow[key]; !ok {
			return fmt.Errorf("external ACP tool field %q has unsupported semantics", key)
		}
	}
	return nil
}

func acpStringField(fields map[string]json.RawMessage, key string, required bool) (string, error) {
	raw, ok := fields[key]
	if !ok {
		if required {
			return "", fmt.Errorf("missing %s", key)
		}
		return "", nil
	}
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return *value, nil
}

func acpIntField(fields map[string]json.RawMessage, key string) (*int, error) {
	raw, ok := fields[key]
	if !ok {
		return nil, nil
	}
	var value *int64
	if err := json.Unmarshal(raw, &value); err != nil || value == nil || *value > int64(math.MaxInt) || *value < int64(math.MinInt) {
		return nil, fmt.Errorf("%s must be an integer", key)
	}
	result := int(*value)
	return &result, nil
}

func acpBoolField(fields map[string]json.RawMessage, key string) (bool, error) {
	value, err := acpOptionalBoolField(fields, key)
	return value != nil && *value, err
}

func acpOptionalBoolField(fields map[string]json.RawMessage, key string) (*bool, error) {
	raw, ok := fields[key]
	if !ok {
		return nil, nil
	}
	var value *bool
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return nil, fmt.Errorf("%s must be a boolean", key)
	}
	return value, nil
}

func (w *externalWorker) handleACPToolCall(call *acp.SessionUpdateToolCall) error {
	w.externalToolStateMu.Lock()
	defer w.externalToolStateMu.Unlock()
	id := strings.TrimSpace(string(call.ToolCallId))
	name := ""
	if call.Name != nil {
		name = strings.TrimSpace(*call.Name)
	}
	err := w.registerACPToolCallLocked(id, name, call.RawInput)
	if err != nil {
		if w.toolBindings[id] != nil {
			return w.settleACPUnknownToolLocked(id, w.acpToolCalls[id].displayName(), err)
		}
		return err
	}
	return w.handleACPToolStatusLocked(id, w.acpToolCalls[id], call.Status, call.Content)
}

func (w *externalWorker) registerACPToolCallLocked(id, name string, rawInput any) error {
	if id == "" {
		return fmt.Errorf("external ACP tool call has no id")
	}
	raw, rawErr := acpInputJSON(rawInput)
	chordName, args, original, mapErr := mapAntigravityTool(name, rawInput)
	if rawErr != nil {
		original = json.RawMessage("null")
	} else if len(original) == 0 {
		original = raw
	}
	fingerprint, fingerprintErr := externalToolFingerprint(name, original)
	if fingerprintErr != nil {
		mapErr = errors.Join(mapErr, fingerprintErr)
	}
	if existing, ok := w.acpToolCalls[id]; ok {
		if existing.ExternalName != name || existing.Fingerprint != fingerprint {
			return fmt.Errorf("external ACP tool call id was reused with different identity")
		}
		return nil
	}
	if w.toolBindings[id] != nil {
		return fmt.Errorf("external ACP tool call id already has a receipt")
	}
	call := acpToolCall{ExternalName: name, ChordName: chordName, RawInput: original, Args: args, Fingerprint: fingerprint, mappingErr: mapErr}
	displayName := call.displayName()
	callArgs := args
	if len(callArgs) == 0 {
		callArgs = original
	}
	if err := w.persistExternalMessage(message.Message{
		Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: id, Name: displayName, Args: callArgs}},
		Audit: &message.ToolArgsAudit{OriginalArgsJSON: string(original)},
	}); err != nil {
		return err
	}
	w.acpToolCalls[id] = call
	w.toolBindings[id] = &externalToolBinding{fingerprint: fingerprint}
	w.toolSeen[id] = true
	w.rememberToolName(id, displayName)
	w.parent.emitToTUI(ToolCallStartEvent{ID: id, Name: displayName, ArgsJSON: string(callArgs), AgentID: w.instanceID})
	w.updateProgress("External tool: " + displayName)
	w.emitExternalActivity(ActivityExecuting, displayName)
	return nil
}

func (w *externalWorker) handleACPToolCallUpdate(update *acp.SessionToolCallUpdate) error {
	w.externalToolStateMu.Lock()
	defer w.externalToolStateMu.Unlock()
	id := strings.TrimSpace(string(update.ToolCallId))
	call, ok := w.acpToolCalls[id]
	if !ok {
		return w.settleACPUnknownToolLocked(id, unsupportedACPToolName, fmt.Errorf("external ACP tool update has no matching call"))
	}
	if update.Name != nil && strings.TrimSpace(*update.Name) != call.ExternalName {
		return w.settleACPUnknownToolLocked(id, call.displayName(), fmt.Errorf("external ACP tool update changed tool identity"))
	}
	if update.RawInput != nil {
		raw, err := acpInputJSON(update.RawInput)
		if err != nil || string(raw) != string(call.RawInput) {
			return w.settleACPUnknownToolLocked(id, call.displayName(), fmt.Errorf("external ACP tool update changed input identity"))
		}
	}
	if update.Status == nil {
		return nil
	}
	return w.handleACPToolStatusLocked(id, call, *update.Status, update.Content)
}

func (w *externalWorker) handleACPToolStatusLocked(id string, call acpToolCall, status acp.ToolCallStatus, content []acp.ToolCallContent) error {
	name := call.displayName()
	binding := w.toolBindings[id]
	if binding != nil && binding.settled {
		if !binding.started && (status == acp.ToolCallStatusCompleted || status == acp.ToolCallStatusInProgress) {
			return w.settleACPUnknownToolLocked(id, name, fmt.Errorf("external ACP tool reported %q after Chord denied it", status))
		}
		return nil
	}
	// The agent executes its read-only set without waiting for consent, so a
	// terminal update can arrive for a call Chord never authorized: an
	// unmapped tool, or a read-like mapped tool whose permission round trip
	// lost a race with local execution. The operation already happened, so
	// failing the task cannot retract it; settle the card from what was
	// observed instead. Mutating mapped tools stay fatal because an
	// unauthorized write would bypass the workspace lease.
	authorized := binding != nil && binding.started
	if !authorized && call.mappingErr == nil && !tools.IsReadLike(call.ChordName) &&
		(status == acp.ToolCallStatusFailed || status == acp.ToolCallStatusCompleted) {
		return w.settleACPUnknownToolLocked(id, name, fmt.Errorf("external ACP tool reported %q without Chord authorization", status))
	}
	switch status {
	case "", acp.ToolCallStatusPending, acp.ToolCallStatusInProgress:
		return nil
	case acp.ToolCallStatusFailed:
		if !authorized {
			cause := call.mappingErr
			if cause == nil {
				cause = fmt.Errorf("external ACP tool failed without Chord authorization")
			}
			w.recordACPToolErrorLocked(id, name, cause.Error(), message.ToolRecoveryStateOutcomeUnknown)
			return nil
		}
		text, outputErr := acpToolContentText(content)
		if outputErr != nil {
			text = "External ACP tool failed without supported text output."
		}
		w.settleExternalTool(id, name, text, message.ToolStatusError, "")
		return nil
	case acp.ToolCallStatusCompleted:
		text, textErr := acpToolContentText(content)
		if !authorized {
			if textErr != nil {
				cause := call.mappingErr
				if cause == nil {
					cause = fmt.Errorf("external ACP tool result is unsupported: %w", textErr)
				}
				w.recordACPToolErrorLocked(id, name, cause.Error(), message.ToolRecoveryStateOutcomeUnknown)
				return nil
			}
			w.settleExternalTool(id, name, text, message.ToolStatusSuccess, "")
			return nil
		}
		if textErr != nil {
			return w.settleACPUnknownToolLocked(id, name, fmt.Errorf("external ACP tool result is unsupported: %w", textErr))
		}
		w.settleExternalTool(id, name, text, message.ToolStatusSuccess, "")
		return nil
	default:
		return w.settleACPUnknownToolLocked(id, name, fmt.Errorf("external ACP tool reported unsupported status %q", status))
	}
}

func acpToolContentText(content []acp.ToolCallContent) (string, error) {
	if len(content) == 0 {
		return "", fmt.Errorf("text content is missing")
	}
	var builder strings.Builder
	for _, part := range content {
		if part.Content == nil || part.Content.Content.Text == nil {
			return "", fmt.Errorf("tool result contains unsupported content")
		}
		builder.WriteString(part.Content.Content.Text.Text)
	}
	return builder.String(), nil
}

func (w *externalWorker) settleACPUnknownToolLocked(id, name string, cause error) error {
	if id != "" {
		text := cause.Error() + ". Verify external state before retrying."
		if binding := w.toolBindings[id]; binding != nil && binding.settled {
			if !binding.started {
				if err := w.markExternalToolOutcomeUnknown(id, blankToDefault(name, unsupportedACPToolName), text); err != nil {
					w.persistence.markDegraded(err)
					cause = errors.Join(cause, err)
				}
			}
		} else {
			w.recordACPToolErrorLocked(id, name, text, message.ToolRecoveryStateOutcomeUnknown)
		}
	}
	w.setResultError(cause)
	return cause
}

func (w *externalWorker) rejectACPTool(id, name, text string) {
	w.externalToolStateMu.Lock()
	defer w.externalToolStateMu.Unlock()
	w.recordACPToolErrorLocked(id, name, text, message.ToolRecoveryStateNotStarted)
}

func (w *externalWorker) recordACPToolErrorLocked(id, name, text, recoveryState string) {
	if binding := w.toolBindings[id]; binding != nil && (binding.settled ||
		binding.started && recoveryState == message.ToolRecoveryStateNotStarted) {
		return
	}
	if displayName := w.toolName(id); displayName != "" {
		name = displayName
	} else {
		name = blankToDefault(name, unsupportedACPToolName)
		if err := w.persistExternalMessage(message.Message{
			Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: id, Name: name, Args: json.RawMessage(`{}`)}},
		}); err != nil {
			w.setResultError(err)
			return
		}
		if w.toolBindings[id] == nil {
			w.toolBindings[id] = &externalToolBinding{}
		}
		w.rememberToolName(id, name)
		w.parent.emitToTUI(ToolCallStartEvent{ID: id, Name: name, AgentID: w.instanceID})
	}
	w.settleExternalTool(id, name, text, message.ToolStatusError, recoveryState)
}

func (w *externalWorker) evaluateACPToolPermission(ctx context.Context, request acp.RequestPermissionRequest) acp.RequestPermissionResponse {
	w.externalToolStateMu.Lock()
	id := strings.TrimSpace(string(request.ToolCall.ToolCallId))
	name := ""
	if request.ToolCall.Name != nil {
		name = strings.TrimSpace(*request.ToolCall.Name)
	} else if call, ok := w.acpToolCalls[id]; ok {
		name = call.ExternalName
	}
	call, exists := w.acpToolCalls[id]
	if !exists {
		if err := w.registerACPToolCallLocked(id, name, request.ToolCall.RawInput); err != nil {
			w.setResultError(err)
			w.externalToolStateMu.Unlock()
			return acpPermissionDenied(request.Options)
		}
		call = w.acpToolCalls[id]
	}
	if name == "" || call.ExternalName != name {
		w.recordACPToolErrorLocked(id, name, "external ACP permission request has incomplete tool identity", message.ToolRecoveryStateNotStarted)
		w.externalToolStateMu.Unlock()
		return acpPermissionDenied(request.Options)
	}
	if call.mappingErr != nil {
		w.recordACPToolErrorLocked(id, name, call.mappingErr.Error(), message.ToolRecoveryStateNotStarted)
		w.externalToolStateMu.Unlock()
		return acpPermissionDenied(request.Options)
	}
	input := request.ToolCall.RawInput
	if input != nil {
		raw, err := acpInputJSON(input)
		if err != nil || string(raw) != string(call.RawInput) {
			err := fmt.Errorf("external ACP permission request changed tool input")
			w.setResultError(err)
			w.recordACPToolErrorLocked(id, call.ChordName, err.Error(), message.ToolRecoveryStateNotStarted)
			w.externalToolStateMu.Unlock()
			return acpPermissionDenied(request.Options)
		}
	}
	binding := w.toolBindings[id]
	if binding == nil || binding.started || binding.settled || binding.requested {
		if binding != nil && binding.requested && !binding.started && !binding.settled {
			w.recordACPToolErrorLocked(id, call.displayName(), "external ACP permission request is not a new tool call", message.ToolRecoveryStateNotStarted)
		}
		w.externalToolStateMu.Unlock()
		return acpPermissionDenied(request.Options)
	}
	hasAllowOnce := false
	for _, option := range request.Options {
		if option.Kind == acp.PermissionOptionKindAllowOnce {
			hasAllowOnce = true
			break
		}
	}
	if !hasAllowOnce {
		w.recordACPToolErrorLocked(id, call.ChordName, "external ACP permission request has no allow-once option", message.ToolRecoveryStateNotStarted)
		w.externalToolStateMu.Unlock()
		return acpPermissionDenied(request.Options)
	}
	binding.requested = true
	w.externalToolStateMu.Unlock()

	if w.PersistenceHealth().State != PersistenceHealthy {
		err := fmt.Errorf("external ACP worker persistence requires recovery")
		w.setResultError(err)
		w.rejectACPTool(id, call.ChordName, err.Error())
		return acpPermissionDenied(request.Options)
	}
	decision := evaluateToolPermissionInDir(w.currentRuleset(), call.ChordName, call.Args, w.pathScope())
	action := normalizeToolPermissionAction(call.ChordName, decision.Action)
	if action == permission.ActionDeny {
		w.rejectACPTool(id, call.ChordName, "denied by the worker role's permission rules")
		return acpPermissionDenied(request.Options)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	workerCtx := w.ctx
	if workerCtx == nil {
		workerCtx = context.Background()
	}
	requestCtx, cancel := context.WithCancel(ctx)
	stopParent := context.AfterFunc(workerCtx, cancel)
	defer func() {
		stopParent()
		cancel()
	}()
	requestCtx = withRulePathScope(tools.WithTaskID(tools.WithAgentID(requestCtx, w.instanceID), w.taskID), w.pathScope())
	requestCtx = tools.WithToolCallID(requestCtx, id)
	if action == permission.ActionAsk {
		w.setState(SubAgentStateWaitingOwner, externalPermissionSummary(call.ExternalName))
		w.persistExternalLifecycleState()
		confirmCtx, confirmCancel := context.WithTimeout(requestCtx, externalPermissionTimeout)
		response, err := w.parent.AwaitConfirmWithRuleContext(confirmCtx, call.ChordName, string(call.Args), externalPermissionTimeout,
			decision.NeedsApprovalPaths, decision.AlreadyAllowedPaths, decision.NeedsApprovalRules, decision.AlreadyAllowedRules,
			externalPermissionSummary(call.ExternalName))
		confirmCancel()
		if err != nil || !response.Approved || response.FinalArgsJSON != "" && response.FinalArgsJSON != string(call.Args) {
			reason := "denied by the user"
			if requestCtx.Err() != nil {
				reason = "external ACP permission request cancelled"
			}
			w.rejectACPTool(id, call.ChordName, reason)
			if requestCtx.Err() != nil {
				return acpPermissionCancelled()
			}
			return acpPermissionDenied(request.Options)
		}
		if response.RuleIntent != nil {
			w.parent.processRuleIntent(call.ChordName, response.RuleIntent, w.agentDefName)
			def := w.agentDef
			if current := w.parent.snapshotAgentConfigByName(w.agentDefName); current != nil {
				def = current
			}
			w.setRuleset(w.parent.buildSubAgentRuleset(def))
		}
	}
	if requestCtx.Err() != nil || evaluateToolPermissionInDir(w.currentRuleset(), call.ChordName, call.Args, w.pathScope()).Action == permission.ActionDeny {
		w.rejectACPTool(id, call.ChordName, "external ACP permission request is no longer valid")
		if requestCtx.Err() != nil {
			return acpPermissionCancelled()
		}
		return acpPermissionDenied(request.Options)
	}
	if w.PersistenceHealth().State != PersistenceHealthy {
		err := fmt.Errorf("external ACP tool intent could not be persisted")
		w.setResultError(err)
		w.rejectACPTool(id, call.ChordName, err.Error())
		return acpPermissionDenied(request.Options)
	}
	w.externalToolStateMu.Lock()
	binding = w.toolBindings[id]
	if binding == nil || binding.settled || !binding.requested {
		w.externalToolStateMu.Unlock()
		return acpPermissionDenied(request.Options)
	}
	if err := w.persistExternalToolStarted(id, call.ChordName, &message.ToolArgsAudit{
		OriginalArgsJSON: string(call.RawInput), EffectiveArgsJSON: string(call.Args),
	}); err != nil {
		w.setResultError(err)
		w.recordACPToolErrorLocked(id, call.ChordName, "external ACP authorization could not be persisted", message.ToolRecoveryStateNotStarted)
		w.externalToolStateMu.Unlock()
		return acpPermissionDenied(request.Options)
	}
	binding.started = true
	w.captureToolPreWrite(id, call.ChordName, call.Args)
	w.externalToolStateMu.Unlock()
	w.setState(SubAgentStateRunning, "external ACP agent running")
	w.persistExternalLifecycleState()
	return acpPermissionAllowed(request.Options)
}

func acpPermissionAllowed(options []acp.PermissionOption) acp.RequestPermissionResponse {
	for _, option := range options {
		if option.Kind == acp.PermissionOptionKindAllowOnce {
			return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
				Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: option.OptionId},
			}}
		}
	}
	return acpPermissionDenied(options)
}

func acpPermissionDenied(options []acp.PermissionOption) acp.RequestPermissionResponse {
	for _, option := range options {
		if option.Kind == acp.PermissionOptionKindRejectOnce {
			return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
				Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: option.OptionId},
			}}
		}
	}
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
		Cancelled: &acp.RequestPermissionOutcomeCancelled{Outcome: "cancelled"},
	}}
}

func acpPermissionCancelled() acp.RequestPermissionResponse {
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
		Cancelled: &acp.RequestPermissionOutcomeCancelled{Outcome: "cancelled"},
	}}
}

func (c *externalACPClient) RequestPermission(ctx context.Context, request acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	if c == nil || c.worker == nil {
		return acpPermissionDenied(request.Options), fmt.Errorf("external ACP worker is unavailable")
	}
	if string(request.SessionId) != c.worker.currentSessionID() {
		err := fmt.Errorf("external ACP permission request session does not match")
		c.worker.setResultError(err)
		return acpPermissionDenied(request.Options), err
	}
	return c.worker.evaluateACPToolPermission(ctx, request), nil
}
