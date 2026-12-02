package agent

import (
	"fmt"
	"maps"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func (w *externalWorker) persistExternalMessage(msg message.Message) error {
	manager := w.parent.recoveryManagerForEpoch(w.sessionEpoch)
	if manager == nil {
		return fmt.Errorf("external worker requires durable session storage")
	}
	w.historyMu.Lock()
	defer w.historyMu.Unlock()
	if err := manager.PersistMessageDurable(w.instanceID, msg); err != nil {
		w.persistence.markDegraded(err)
		return fmt.Errorf("persist external worker message: %w", err)
	}
	w.ctxMgr.Append(msg.Clone())
	return nil
}

func (w *externalWorker) replaceExternalUserMessage(inputID, content string) error {
	manager := w.parent.recoveryManagerForEpoch(w.sessionEpoch)
	if manager == nil {
		return fmt.Errorf("external worker requires durable session storage")
	}
	w.historyMu.Lock()
	defer w.historyMu.Unlock()
	history, err := manager.LoadMessages(w.instanceID)
	if err != nil {
		return fmt.Errorf("load external worker history: %w", err)
	}
	found := false
	for i := range history {
		if history[i].Role != message.RoleUser || history[i].InputID != inputID {
			continue
		}
		if found {
			return fmt.Errorf("external worker history has duplicate input %q", inputID)
		}
		history[i].Content = content
		found = true
	}
	if !found {
		return fmt.Errorf("external worker history is missing input %q", inputID)
	}
	if err := manager.RewriteLog(w.instanceID, history); err != nil {
		return fmt.Errorf("persist external worker history: %w", err)
	}
	w.ctxMgr.RestoreMessages(history)
	return nil
}

func (w *externalWorker) messageSnapshot() []message.Message {
	if w.ctxMgr == nil {
		return nil
	}
	return w.ctxMgr.Snapshot()
}

func (w *externalWorker) persistExternalToolStarted(id, name string, audit *message.ToolArgsAudit) error {
	manager := w.parent.recoveryManagerForEpoch(w.sessionEpoch)
	if manager == nil {
		return fmt.Errorf("external tool authorization requires durable session storage")
	}
	err := manager.AppendToolActivity(recovery.ToolActivityRecord{
		AgentID: w.instanceID, CallID: id, Tool: name, State: recovery.ToolActivityStateStarted,
		WorkDir: w.workDir, WorkDirGeneration: w.workDirState.Generation,
		Audit: audit, TS: time.Now().UnixNano(),
	})
	if err != nil {
		w.persistence.markDegraded(err)
		return fmt.Errorf("persist external tool authorization: %w", err)
	}
	return nil
}

func (w *externalWorker) settleUnresolvedExternalTools() error {
	w.externalToolStateMu.Lock()
	defer w.externalToolStateMu.Unlock()
	return w.settleUnresolvedExternalToolsLocked()
}

func (w *externalWorker) settleUnresolvedExternalToolsLocked() error {
	w.toolMu.Lock()
	names := make(map[string]string, len(w.toolNames))
	maps.Copy(names, w.toolNames)
	w.toolMu.Unlock()
	for id, name := range names {
		state := message.ToolRecoveryStateNotStarted
		_, acpCall := w.acpToolCalls[id]
		if binding := w.toolBindings[id]; acpCall || binding != nil && binding.started {
			state = message.ToolRecoveryStateOutcomeUnknown
		}
		w.settleExternalTool(id, name, "External execution did not produce a recorded result; do not replay automatically.", message.ToolStatusError, state)
	}
	if len(names) != 0 {
		return fmt.Errorf("external agent left %d tool results unknown", len(names))
	}
	return nil
}

func (w *externalWorker) settleExternalTool(id, name, text, status, recoveryState string) {
	if binding := w.toolBindings[id]; binding != nil && binding.settled {
		return
	}
	diff := w.buildToolDiff(id)
	msg := message.Message{
		Role: message.RoleTool, ToolCallID: id, Content: text, ToolStatus: status,
		ToolRecoveryState: recoveryState, ToolDiff: diff.Text,
		ToolDiffAdded: diff.Added, ToolDiffRemoved: diff.Removed,
	}
	if err := w.persistExternalMessage(msg); err != nil {
		w.setResultError(err)
		status = message.ToolStatusError
		text = "External tool result could not be persisted; execution outcome is unknown."
		recoveryState = message.ToolRecoveryStateOutcomeUnknown
	}
	w.parent.emitToTUI(ToolResultEvent{
		CallID: id, Name: name, Result: text, Payload: text,
		Status: message.ToolResultStatus(status), AgentID: w.instanceID, RecoveryState: recoveryState,
		Diff: diff.Text, DiffAdded: diff.Added, DiffRemoved: diff.Removed,
	})
	if binding := w.toolBindings[id]; binding != nil {
		binding.settled = true
	}
	w.forgetToolName(id)
}

// An external execution report can supersede an earlier Chord denial. Keep
// the original call and replace its receipt so restore sees the same outcome.
func (w *externalWorker) markExternalToolOutcomeUnknown(id, name, text string) error {
	manager := w.parent.recoveryManagerForEpoch(w.sessionEpoch)
	if manager == nil {
		return fmt.Errorf("external tool receipt requires durable session storage")
	}
	w.historyMu.Lock()
	defer w.historyMu.Unlock()
	history, err := manager.LoadMessages(w.instanceID)
	if err != nil {
		return fmt.Errorf("load external tool receipt: %w", err)
	}
	for i := range history {
		msg := &history[i]
		if msg.Role != message.RoleTool || msg.ToolCallID != id {
			continue
		}
		if msg.ToolRecoveryState != message.ToolRecoveryStateNotStarted {
			return nil
		}
		msg.Content = text
		msg.ToolRecoveryState = message.ToolRecoveryStateOutcomeUnknown
		if err := manager.RewriteLog(w.instanceID, history); err != nil {
			return fmt.Errorf("persist external tool receipt: %w", err)
		}
		w.ctxMgr.RestoreMessages(history)
		w.parent.emitToTUI(ToolResultEvent{
			CallID: id, Name: name, Result: text, Payload: text, AgentID: w.instanceID,
			Status: message.ToolStatusError, RecoveryState: message.ToolRecoveryStateOutcomeUnknown,
		})
		return nil
	}
	return fmt.Errorf("external tool receipt %q is missing", id)
}

func (w *externalWorker) setResultError(err error) {
	w.resultMu.Lock()
	if err == nil {
		w.resultError = nil
	} else if w.resultError == nil {
		w.resultError = err
	}
	w.resultMu.Unlock()
}

func (w *externalWorker) getResultError() error {
	w.resultMu.Lock()
	defer w.resultMu.Unlock()
	return w.resultError
}
