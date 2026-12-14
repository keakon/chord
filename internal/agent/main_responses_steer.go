package agent

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

type responsesSteerResult struct {
	turnID    uint64
	session   *llm.ResponsesSteerSession
	requestID string
	err       error
}

type responsesSteerLifecycleResult struct {
	turnID  uint64
	session *llm.ResponsesSteerSession
	event   llm.ResponsesSteerEvent
	record  recovery.ResponsesSteerJournalRecord
}

type pendingAppliedResponsesSteer struct {
	event  llm.ResponsesSteerEvent
	record recovery.ResponsesSteerJournalRecord
}

func (a *MainAgent) newResponsesSteerSession(turn *Turn) *llm.ResponsesSteerSession {
	session := llm.NewResponsesSteerSession(turn.Ctx)
	owner := a.currentRecoveryOwnership()
	if owner == nil {
		return session
	}
	turnID := turn.ID
	sessionEpoch := a.sessionEpoch
	persistEvent := func(event llm.ResponsesSteerEvent) error {
		state := ""
		switch event.State {
		case "intent_synced":
			state = recovery.ResponsesSteerJournalStateIntentSynced
		case "written":
			state = recovery.ResponsesSteerJournalStateWritten
		case "accepted":
			state = recovery.ResponsesSteerJournalStateAccepted
		case "completed":
			state = recovery.ResponsesSteerJournalStateCompleted
		case "not_sent":
			state = recovery.ResponsesSteerJournalStateNotSent
		case "pending":
			state = recovery.ResponsesSteerJournalStatePending
		case "applied":
			state = recovery.ResponsesSteerJournalStateApplied
		case "failed":
			state = recovery.ResponsesSteerJournalStateFailed
		case "outcome_unknown":
			state = recovery.ResponsesSteerJournalStateOutcomeUnknown
		default:
			return fmt.Errorf("unsupported Responses steer state %q", event.State)
		}
		kind := ""
		switch event.Kind {
		case "create":
			kind = recovery.ResponsesSteerJournalKindCreate
		case "continuation":
			kind = recovery.ResponsesSteerJournalKindContinuation
		case "steer":
			kind = recovery.ResponsesSteerJournalKindSteer
		default:
			return fmt.Errorf("unsupported Responses operation kind %q", event.Kind)
		}
		var requiredInput []recovery.ResponsesSteerRequiredInput
		if state == recovery.ResponsesSteerJournalStatePending {
			for _, item := range event.RequiredInput {
				requiredInput = append(requiredInput, recovery.ResponsesSteerRequiredInput(item))
			}
		}
		record := recovery.ResponsesSteerJournalRecord{
			OperationID:         event.OperationID,
			Kind:                kind,
			State:               state,
			AgentID:             identity.MainAgentID,
			TurnID:              turnID,
			SessionEpoch:        sessionEpoch,
			ConnectionID:        session.ConnectionID(),
			Lane:                "default",
			ParentResponseID:    event.ParentResponseID,
			SuccessorResponseID: event.SuccessorResponseID,
			SteerID:             event.SteerID,
			ErrorCode:           event.ErrorCode,
			RequiredInput:       requiredInput,
		}
		if _, err := owner.manager.AppendResponsesSteerRecord(record); err != nil {
			return err
		}
		if event.Kind == "steer" && event.State != "written" {
			a.sendEventUntil(Event{Type: eventResponsesSteerState, TurnID: turnID, Payload: responsesSteerLifecycleResult{
				turnID: turnID, session: session, event: event, record: record,
			}}, turn.Ctx.Done())
		}
		return nil
	}
	session.SetEventHandler(func(event llm.ResponsesSteerEvent) error {
		if event.Kind != "steer" {
			return nil
		}
		return persistEvent(event)
	})
	session.SetOperationHandler(func(event llm.ResponsesSteerEvent) error {
		if event.Kind == "steer" {
			return nil
		}
		return persistEvent(event)
	})
	return session
}

func parseResponsesSteerCommand(content string) (string, bool) {
	content = strings.TrimSpace(content)
	if content != "/steer" && !strings.HasPrefix(content, "/steer ") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(content, "/steer")), true
}

func (a *MainAgent) startResponsesSteerSubmission(turn *Turn, input, requestID string) {
	if turn == nil || turn.ResponsesSteer == nil {
		return
	}
	owner := a.currentRecoveryOwnership()
	parentID := turn.ResponsesSteer.ActiveResponseID()
	if owner == nil || parentID == "" || turn.Ctx.Err() != nil || a.sessionExecutionPaused() ||
		a.questions.waiting || a.hasPendingToolSideEffectsForRecovery() {
		a.emitInputResult(requestID, InputRejected, "no active response is available for steering", turn.ID)
		return
	}
	submission := llm.ResponsesSteerSubmission{
		OperationID: makeRequestID(), ParentResponseID: parentID, RequestID: requestID, Input: input,
	}
	record := steerSubmissionRecord(turn, owner.epoch, submission)
	if _, err := owner.manager.AppendResponsesSteerRecord(record); err != nil {
		a.emitInputResult(requestID, InputRejected, err.Error(), turn.ID)
		return
	}
	turn.responsesSteerQueue = append(turn.responsesSteerQueue, submission)
	a.emitInputResult(requestID, InputHandled, "Steer queued", turn.ID)
	a.dispatchResponsesSteer(turn)
}

func steerSubmissionRecord(turn *Turn, epoch uint64, submission llm.ResponsesSteerSubmission) recovery.ResponsesSteerJournalRecord {
	return recovery.ResponsesSteerJournalRecord{
		OperationID: submission.OperationID, Kind: recovery.ResponsesSteerJournalKindSteer,
		State: recovery.ResponsesSteerJournalStateQueuedLocal, AgentID: identity.MainAgentID,
		TurnID: turn.ID, SessionEpoch: epoch, ConnectionID: turn.ResponsesSteer.ConnectionID(),
		Lane: "default", ParentResponseID: submission.ParentResponseID, Input: submission.Input,
	}
}

func (a *MainAgent) retireResponsesSteerQueue(turn *Turn, parentID string) error {
	for len(turn.responsesSteerQueue) != 0 {
		submission := turn.responsesSteerQueue[0]
		if parentID != "" && submission.ParentResponseID != parentID {
			break
		}
		owner := a.currentRecoveryOwnership()
		if owner == nil || owner.epoch != a.sessionEpoch {
			return errors.New("responses steer journal unavailable")
		}
		record := steerSubmissionRecord(turn, owner.epoch, submission)
		record.Input = ""
		record.State = recovery.ResponsesSteerJournalStateNotSent
		if _, err := owner.manager.AppendResponsesSteerRecord(record); err != nil {
			return err
		}
		turn.responsesSteerQueue = turn.responsesSteerQueue[1:]
		a.emitToTUI(ToastEvent{Message: "Queued steer was not sent. Use /steer status to retrieve it.", Level: "warn"})
	}
	return nil
}

func (a *MainAgent) dispatchResponsesSteer(turn *Turn) {
	if turn.responsesSteerSending || len(turn.responsesSteerQueue) == 0 || turn.ResponsesSteer.HasPendingSteer() {
		return
	}
	owner := a.currentRecoveryOwnership()
	if owner == nil || turn.Ctx.Err() != nil {
		return
	}
	submission := turn.responsesSteerQueue[0]
	turn.responsesSteerQueue = turn.responsesSteerQueue[1:]
	turn.responsesSteerSending = true
	session := turn.ResponsesSteer
	turnID := turn.ID
	record := steerSubmissionRecord(turn, owner.epoch, submission)
	record.Input = ""
	record.State = recovery.ResponsesSteerJournalStateIntentSynced
	a.outputWg.Go(func() {
		_, err := owner.manager.AppendResponsesSteerRecord(record)
		if err == nil {
			if a.currentRecoveryOwnership() != owner || turn.Ctx.Err() != nil {
				err = errors.New("steer target changed before send")
			} else {
				err = session.SubmitSteer(submission)
			}
		}
		if err != nil {
			record.State = recovery.ResponsesSteerJournalStateNotSent
			if _, unknown := errors.AsType[*llm.ResponsesSteerOutcomeUnknownError](err); unknown {
				record.State = recovery.ResponsesSteerJournalStateOutcomeUnknown
			}
			if _, persistErr := owner.manager.AppendResponsesSteerRecord(record); persistErr != nil {
				err = errors.Join(err, persistErr)
			}
		}
		a.sendEventUntil(Event{Type: eventResponsesSteerResult, Payload: responsesSteerResult{turnID: turnID, session: session, requestID: submission.RequestID, err: err}}, turn.Ctx.Done())
	})
}

func (a *MainAgent) handleResponsesSteerResult(result responsesSteerResult) {
	if a.turn == nil || a.turn.ID != result.turnID || a.turn.ResponsesSteer != result.session {
		return
	}
	a.turn.responsesSteerSending = false
	if result.err != nil {
		a.emitToTUI(ToastEvent{Message: "Steer was not confirmed; check the operation journal before retrying", Level: "warn"})
		a.handleAgentError(Event{Type: EventAgentError, TurnID: result.turnID, Payload: result.err})
		return
	}
	a.dispatchResponsesSteer(a.turn)
}

func (a *MainAgent) handleResponsesSteerLifecycle(result responsesSteerLifecycleResult) {
	if result.event.Kind != "steer" {
		return
	}
	if a.turn == nil || a.turn.ID != result.turnID || a.turn.ResponsesSteer != result.session {
		return
	}
	switch result.event.State {
	case "accepted":
		a.emitToTUI(ToastEvent{Message: "Steer accepted; waiting for the response to apply it", Level: "info"})
	case "pending":
		a.emitToTUI(ToastEvent{Message: "Steer is waiting for required input", Level: "info"})
	case "applied":
		if err := a.retireResponsesSteerQueue(a.turn, result.event.ParentResponseID); err != nil {
			a.handleAgentError(Event{Type: EventAgentError, TurnID: result.turnID, Payload: err})
			return
		}
		a.turn.pendingAppliedResponsesSteer = append(a.turn.pendingAppliedResponsesSteer, pendingAppliedResponsesSteer{
			event: result.event, record: result.record,
		})
		if _, ready := a.turn.responsesSteerReadyParents[result.event.ParentResponseID]; ready {
			if err := a.commitAppliedResponsesSteer(result.event.ParentResponseID); err != nil {
				a.handleAgentError(Event{Type: EventAgentError, TurnID: result.turnID, Payload: err})
			}
		}
	case "failed":
		message := "Steer failed"
		if result.event.ErrorCode != "" {
			message += " (" + result.event.ErrorCode + ")"
		}
		a.emitToTUI(ToastEvent{Message: message + "; the original text remains recoverable", Level: "warn"})
		a.dispatchResponsesSteer(a.turn)
	case "outcome_unknown":
		a.emitToTUI(ToastEvent{Message: "Steer outcome is unknown; the original text remains in the operation journal", Level: "warn"})
	}
}

func (a *MainAgent) handleResponsesSteerControlCommand(content, requestID string, hasParts bool) bool {
	fields := strings.Fields(content)
	if len(fields) < 2 || fields[0] != "/steer" ||
		(fields[1] != "status" && fields[1] != "abandon") {
		return false
	}
	if hasParts {
		a.emitInputResult(requestID, InputRejected, "Responses steer controls accept text only", 0)
		return true
	}
	owner := a.currentRecoveryOwnership()
	if owner == nil {
		a.emitInputResult(requestID, InputRejected, "Responses steer journal is unavailable", 0)
		return true
	}
	records, err := owner.manager.LoadResponsesSteerJournal()
	if err != nil {
		a.emitInputResult(requestID, InputRejected, "Could not read Responses steer operations", 0)
		return true
	}
	latest := make(map[string]recovery.ResponsesSteerJournalRecord)
	inputs := make(map[string]string)
	for _, record := range records {
		latest[record.OperationID] = record
		if record.State == recovery.ResponsesSteerJournalStateQueuedLocal {
			inputs[record.OperationID] = record.Input
		}
	}
	operations := make([]recovery.ResponsesSteerJournalRecord, 0, len(latest))
	for _, record := range latest {
		if record.AgentID == identity.MainAgentID &&
			(record.State == recovery.ResponsesSteerJournalStateQueuedLocal ||
				record.State == recovery.ResponsesSteerJournalStateNotSent ||
				record.State == recovery.ResponsesSteerJournalStateFailed ||
				record.State == recovery.ResponsesSteerJournalStateOutcomeUnknown ||
				record.State == recovery.ResponsesSteerJournalStateReleased) {
			operations = append(operations, record)
		}
	}
	slices.SortFunc(operations, func(a, b recovery.ResponsesSteerJournalRecord) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return 0
	})
	switch fields[1] {
	case "status":
		if len(fields) != 2 {
			a.emitInputResult(requestID, InputRejected, "usage: /steer status", 0)
			return true
		}
		if len(operations) == 0 {
			a.emitInputResult(requestID, InputHandled, "No unresolved Responses operations", 0)
			return true
		}
		var lines []string
		for _, record := range operations {
			text := inputs[record.OperationID]
			if text == "" {
				text = "(no steer text is stored for this operation)"
			}
			status := "outcome unknown"
			switch record.State {
			case recovery.ResponsesSteerJournalStateQueuedLocal, recovery.ResponsesSteerJournalStateNotSent:
				status = "not sent; saved input is safe to submit again"
			case recovery.ResponsesSteerJournalStateFailed:
				status = "failed; saved input can be reviewed before resubmitting"
			case recovery.ResponsesSteerJournalStateReleased:
				status = "waiting abandoned; outcome remains unknown"
			}
			line := fmt.Sprintf("%s: %s; kind=%s parent=%s error=%s; input=%q",
				record.OperationID, status, record.Kind, record.ParentResponseID, record.ErrorCode, text)
			if record.State == recovery.ResponsesSteerJournalStateOutcomeUnknown ||
				record.State == recovery.ResponsesSteerJournalStateReleased {
				line += fmt.Sprintf("; use /steer abandon %s to stop waiting (this does not mean it was not applied)", record.OperationID)
			}
			lines = append(lines, line)
		}
		a.emitToTUI(ToastEvent{Message: strings.Join(lines, "\n"), Level: "warn"})
		a.emitInputResult(requestID, InputHandled, "", 0)
		return true
	case "abandon":
		if len(fields) != 3 {
			a.emitInputResult(requestID, InputRejected, "usage: /steer abandon <operation-id>", 0)
			return true
		}
		if a.turn != nil {
			a.emitInputResult(requestID, InputRejected, "wait for the active turn to settle before resolving an unknown operation", a.turn.ID)
			return true
		}
		record, exists := latest[fields[2]]
		if !exists || record.AgentID != identity.MainAgentID ||
			record.State != recovery.ResponsesSteerJournalStateOutcomeUnknown {
			a.emitInputResult(requestID, InputRejected, "operation is not outcome-unknown; use /steer status to inspect unresolved operations", 0)
			return true
		}
		record.State = recovery.ResponsesSteerJournalStateReleased
		record.Input = ""
		record.Resolution = "abandon_wait"
		if _, err := owner.manager.AppendResponsesSteerRecord(record); err != nil {
			a.emitInputResult(requestID, InputRejected, "could not persist the Responses operation resolution", 0)
			return true
		}
		a.emitToTUI(ToastEvent{Message: "Stopped waiting for this operation. Its outcome remains unknown and it may have been applied; it was not retried.", Level: "warn"})
		a.emitInputResult(requestID, InputHandled, "", 0)
		return true
	}
	return false
}

func (a *MainAgent) markResponsesSteerParentDurable(parentResponseID string) error {
	if a.turn == nil || a.turn.ResponsesSteer == nil || parentResponseID == "" {
		return errors.New("missing Responses steer parent")
	}
	if err := a.transcriptPublicationUncertain(); err != nil {
		return err
	}
	if err := a.syncResponsesSteerUsageLedger(); err != nil {
		return err
	}
	owner := a.currentRecoveryOwnership()
	if owner == nil || owner.epoch != a.sessionEpoch || a.turn.BarrierFailureRounds != 0 {
		return errors.New("responses steer transcript is unavailable")
	}
	if err := a.persist.syncMainTranscript(owner.manager, a.stoppingCh); err != nil {
		return fmt.Errorf("sync Responses steer transcript: %w", err)
	}
	if a.currentRecoveryOwnership() != owner || a.turn.Ctx.Err() != nil {
		return errors.New("responses steer owner changed during transcript sync")
	}
	a.markPersistenceRecoveredAfterBarrier()
	a.turn.ResponsesSteer.SetContinuationParentID(parentResponseID)
	if a.turn.responsesSteerReadyParents == nil {
		a.turn.responsesSteerReadyParents = make(map[string]struct{})
	}
	a.turn.responsesSteerReadyParents[parentResponseID] = struct{}{}
	if a.turn.ResponsesSteer.ActiveResponseID() == "" {
		if err := a.pruneCompletedResponsesSteerCreate(owner, parentResponseID); err != nil {
			return err
		}
	}
	return a.commitAppliedResponsesSteer(parentResponseID)
}

func (a *MainAgent) pruneCompletedResponsesSteerCreate(owner *recoveryOwnership, responseID string) error {
	if owner == nil || owner.manager == nil || responseID == "" || a.currentRecoveryOwnership() != owner {
		return errors.New("responses steer owner changed before create journal pruning")
	}
	records, err := owner.manager.LoadResponsesSteerJournal()
	if err != nil {
		return err
	}
	latest := make(map[string]recovery.ResponsesSteerJournalRecord, len(records))
	responsePersisted := false
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.Role == message.RoleAssistant && msg.ResponsesProviderResponseID == responseID {
			responsePersisted = true
			break
		}
	}
	if !responsePersisted {
		return nil
	}
	for _, record := range records {
		if record.Kind == recovery.ResponsesSteerJournalKindCreate &&
			record.SuccessorResponseID == responseID {
			latest[record.OperationID] = record
		}
	}
	var settled []string
	for operationID, record := range latest {
		if record.State == recovery.ResponsesSteerJournalStateCompleted {
			settled = append(settled, operationID)
		}
	}
	if len(settled) == 0 {
		return nil
	}
	if err := a.syncResponsesSteerUsageLedger(); err != nil {
		return err
	}
	if err := owner.manager.SyncMessages(identity.MainAgentID); err != nil {
		return fmt.Errorf("sync transcript before Responses create journal pruning: %w", err)
	}
	if a.currentRecoveryOwnership() != owner || a.turn == nil || a.turn.Ctx.Err() != nil {
		return errors.New("responses steer owner changed before create journal pruning")
	}
	if err := owner.manager.PruneSettledResponsesSteerRecords(settled); err != nil {
		return fmt.Errorf("prune completed Responses create journal: %w", err)
	}
	return nil
}

func (a *MainAgent) commitAppliedResponsesSteer(parentResponseID string) error {
	if a.turn == nil {
		return fmt.Errorf("no active turn for applied Responses steer")
	}
	manager := a.recoveryManager()
	if manager == nil {
		return fmt.Errorf("session recovery is unavailable for applied Responses steer")
	}
	pending := a.turn.pendingAppliedResponsesSteer
	remaining := pending[:0]
	for _, item := range pending {
		if item.event.ParentResponseID != parentResponseID {
			remaining = append(remaining, item)
			continue
		}
		if item.event.Input == "" || item.event.OperationID == "" {
			return fmt.Errorf("applied Responses steer is missing its operation or input")
		}
		found := false
		for _, existing := range a.ctxMgr.Snapshot() {
			if existing.ResponsesSteerOperationID != item.event.OperationID {
				continue
			}
			if existing.Role != message.RoleUser || existing.Content != item.event.Input {
				return fmt.Errorf("responses steer operation %q conflicts with transcript", item.event.OperationID)
			}
			found = true
			break
		}
		if !found {
			msg := message.Message{
				Role:                      message.RoleUser,
				InputRequestID:            item.event.RequestID,
				Content:                   item.event.Input,
				ResponsesSteerOperationID: item.event.OperationID,
			}
			if err := manager.PersistMessageDurable(identity.MainAgentID, msg); err != nil {
				return fmt.Errorf("persist applied Responses steer input: %w", err)
			}
			a.recordCommittedUserMessageInMemory(msg)
			a.emitUserMessageCommitted(msg, a.ctxMgr.MessageCount()-1, "")
		}
		record := item.record
		record.State = recovery.ResponsesSteerJournalStateHistoryCommitted
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			return fmt.Errorf("persist Responses steer history commit: %w", err)
		}
		a.emitToTUI(ToastEvent{Message: "Steer applied to the active response", Level: "info"})
	}
	a.turn.pendingAppliedResponsesSteer = remaining
	return nil
}

func (a *MainAgent) syncResponsesSteerUsageLedger() error {
	if a.usageLedger == nil {
		return nil
	}
	if err := a.usageLedger.Sync(); err != nil {
		return fmt.Errorf("sync Responses steer usage ledger: %w", err)
	}
	return nil
}
