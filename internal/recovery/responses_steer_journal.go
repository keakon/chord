package recovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/privatefs"
)

const (
	ResponsesSteerJournalFilename  = "responses-steer.jsonl"
	responsesSteerMaxEnvelopeBytes = 64 << 10
	responsesSteerMaxTurnRecords   = 4096
	responsesSteerMaxTurnBytes     = 4 << 20
	responsesSteerMaxSessionBytes  = 16 << 20
	responsesSteerReserveRecords   = 4
	responsesSteerReserveBytes     = responsesSteerReserveRecords * responsesSteerMaxEnvelopeBytes
)

const (
	ResponsesSteerJournalKindCreate       = "create"
	ResponsesSteerJournalKindContinuation = "continuation"
	ResponsesSteerJournalKindSteer        = "steer"

	ResponsesSteerJournalStateQueuedLocal      = "queued_local"
	ResponsesSteerJournalStateIntentSynced     = "intent_synced"
	ResponsesSteerJournalStateWritten          = "written"
	ResponsesSteerJournalStateAccepted         = "accepted"
	ResponsesSteerJournalStatePending          = "pending"
	ResponsesSteerJournalStateApplied          = "applied"
	ResponsesSteerJournalStateCompleted        = "completed"
	ResponsesSteerJournalStateNotSent          = "not_sent"
	ResponsesSteerJournalStateFailed           = "failed"
	ResponsesSteerJournalStateOutcomeUnknown   = "outcome_unknown"
	ResponsesSteerJournalStateReleased         = "released"
	ResponsesSteerJournalStateHistoryCommitted = "history_committed"
)

type ResponsesSteerRequiredInput struct {
	Type              string `json:"type"`
	CallID            string `json:"call_id,omitempty"`
	ApprovalRequestID string `json:"approval_request_id,omitempty"`
	Execution         string `json:"execution,omitempty"`
}

// ResponsesSteerJournalRecord stores one durable operation fact.
type ResponsesSteerJournalRecord struct {
	Sequence            uint64                        `json:"sequence"`
	OperationID         string                        `json:"operation_id"`
	Kind                string                        `json:"kind"`
	State               string                        `json:"state"`
	AgentID             string                        `json:"agent_id"`
	TurnID              uint64                        `json:"turn_id"`
	SessionEpoch        uint64                        `json:"session_epoch,omitzero"`
	ConnectionID        string                        `json:"connection_id"`
	Lane                string                        `json:"lane"`
	ParentResponseID    string                        `json:"parent_response_id"`
	SuccessorResponseID string                        `json:"successor_response_id,omitempty"`
	SteerID             string                        `json:"steer_id,omitempty"`
	Input               string                        `json:"input,omitempty"`
	Resolution          string                        `json:"resolution,omitempty"`
	ErrorCode           string                        `json:"error_code,omitempty"`
	RequiredInput       []ResponsesSteerRequiredInput `json:"required_input,omitempty"`
	TimestampUnixNano   int64                         `json:"timestamp_unix_ns"`
}

type responsesSteerJournalUsage struct {
	records                  int
	bytes                    int64
	operationReservedRecords int
	operationReservedBytes   int64
	reservedRecords          int
	reservedBytes            int64
}

// AppendResponsesSteerRecord syncs one operation fact before returning.
func (r *RecoveryManager) AppendResponsesSteerRecord(rec ResponsesSteerJournalRecord) (uint64, error) {
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	if r.journalClosed {
		return 0, ErrClosed
	}
	if err := r.loadResponsesSteerJournalLocked(); err != nil {
		return 0, err
	}
	if err := validateResponsesSteerRecord(rec, false); err != nil {
		return 0, err
	}
	previous, exists := r.responsesSteerJournalLatestByOperation[rec.OperationID]
	if exists {
		if !sameResponsesSteerOperation(previous, rec) || !stableResponsesSteerIDs(previous, rec) {
			return 0, fmt.Errorf("responses steer operation %q changed owner or target", rec.OperationID)
		}
		if !validResponsesSteerTransition(rec.Kind, previous.State, rec.State) {
			return 0, fmt.Errorf("responses steer operation %q cannot transition from %q to %q", rec.OperationID, previous.State, rec.State)
		}
	} else if !validResponsesSteerInitialState(rec) {
		return 0, fmt.Errorf("responses steer operation %q cannot start in state %q", rec.OperationID, rec.State)
	}
	rec.Sequence = r.responsesSteerJournalLastSeq + 1
	if rec.TimestampUnixNano == 0 {
		rec.TimestampUnixNano = time.Now().UnixNano()
	}
	data, err := jsonx.Marshal(rec)
	if err != nil {
		return 0, fmt.Errorf("marshal responses steer journal record: %w", err)
	}
	if len(data)+1 > responsesSteerMaxEnvelopeBytes {
		return 0, fmt.Errorf("responses steer journal record exceeds %d-byte limit", responsesSteerMaxEnvelopeBytes)
	}
	turnUsage := r.responsesSteerJournalTurnUsage[rec.TurnID]
	previousReservedRecords, previousReservedBytes := responsesSteerOperationReserve(previous)
	if !exists {
		previousReservedRecords, previousReservedBytes = 0, 0
	}
	nextReservedRecords, nextReservedBytes := responsesSteerOperationReserve(rec)
	operationReservedRecords := turnUsage.operationReservedRecords - previousReservedRecords + nextReservedRecords
	operationReservedBytes := turnUsage.operationReservedBytes - previousReservedBytes + nextReservedBytes
	reservedRecords, reservedBytes := effectiveResponsesSteerReserve(operationReservedRecords, operationReservedBytes)
	if turnUsage.records+1+reservedRecords > responsesSteerMaxTurnRecords {
		return 0, fmt.Errorf("responses steer journal turn record limit reached")
	}
	if turnUsage.bytes+int64(len(data)+1)+reservedBytes > responsesSteerMaxTurnBytes {
		return 0, fmt.Errorf("responses steer journal turn byte limit reached")
	}
	sessionReservedBytes := r.responsesSteerJournalReservedBytes - turnUsage.reservedBytes + reservedBytes
	if r.responsesSteerJournalBytes+int64(len(data)+1)+sessionReservedBytes > responsesSteerMaxSessionBytes {
		return 0, fmt.Errorf("responses steer journal session byte limit reached")
	}
	if err := r.openResponsesSteerJournalLocked(); err != nil {
		return 0, err
	}
	data = append(data, '\n')
	n, writeErr := r.responsesSteerJournalHandle.Write(data)
	if writeErr != nil || n != len(data) {
		r.invalidateResponsesSteerJournalHandleLocked()
		if writeErr != nil {
			return 0, fmt.Errorf("append responses steer journal record: %w", writeErr)
		}
		return 0, fmt.Errorf("append responses steer journal record: %w", io.ErrShortWrite)
	}
	if err := r.responsesSteerJournalHandle.Sync(); err != nil {
		r.invalidateResponsesSteerJournalHandleLocked()
		return 0, fmt.Errorf("sync responses steer journal record: %w", err)
	}
	if r.responsesSteerJournalDirSyncPending {
		syncDir := r.syncJournalDir
		if syncDir == nil {
			syncDir = func() error { return privatefs.SyncDir(r.sessionDir) }
		}
		if err := syncDir(); err != nil {
			r.invalidateResponsesSteerJournalHandleLocked()
			return 0, fmt.Errorf("sync responses steer journal directory: %w", err)
		}
		r.responsesSteerJournalDirSyncPending = false
	}
	r.responsesSteerJournalLastSeq = rec.Sequence
	r.responsesSteerJournalBytes += int64(len(data))
	turnUsage.records++
	turnUsage.bytes += int64(len(data))
	turnUsage.operationReservedRecords = operationReservedRecords
	turnUsage.operationReservedBytes = operationReservedBytes
	turnUsage.reservedRecords = reservedRecords
	turnUsage.reservedBytes = reservedBytes
	r.responsesSteerJournalReservedBytes = sessionReservedBytes
	r.responsesSteerJournalTurnUsage[rec.TurnID] = turnUsage
	r.responsesSteerJournalLatestByOperation[rec.OperationID] = rec
	return rec.Sequence, nil
}

// LoadResponsesSteerJournal loads durable facts and removes only a torn final line.
func (r *RecoveryManager) LoadResponsesSteerJournal() ([]ResponsesSteerJournalRecord, error) {
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	if r.journalClosed {
		return nil, ErrClosed
	}
	return r.readResponsesSteerJournalLocked()
}

// PruneSettledResponsesSteerRecords removes operations whose complete durable
// summaries are stored elsewhere. The caller must sync their transcript,
// tool results, usage, and operation summaries before listing their IDs.
func (r *RecoveryManager) PruneSettledResponsesSteerRecords(operationIDs []string) error {
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	if r.journalClosed {
		return ErrClosed
	}
	if err := r.loadResponsesSteerJournalLocked(); err != nil {
		return err
	}
	if len(operationIDs) == 0 {
		return nil
	}
	prune := make(map[string]struct{}, len(operationIDs))
	for _, operationID := range operationIDs {
		if operationID == "" {
			return fmt.Errorf("responses steer prune operation ID is empty")
		}
		if _, duplicate := prune[operationID]; duplicate {
			return fmt.Errorf("responses steer prune operation %q is duplicated", operationID)
		}
		record, exists := r.responsesSteerJournalLatestByOperation[operationID]
		if !exists {
			return fmt.Errorf("responses steer prune operation %q does not exist", operationID)
		}
		switch record.State {
		case ResponsesSteerJournalStateCompleted, ResponsesSteerJournalStateHistoryCommitted, ResponsesSteerJournalStateReleased:
		default:
			return fmt.Errorf("responses steer operation %q is not settled: %s", operationID, record.State)
		}
		prune[operationID] = struct{}{}
	}

	records, err := r.readResponsesSteerJournalLocked()
	if err != nil {
		return err
	}
	var data []byte
	var sequence uint64
	for _, record := range records {
		if _, remove := prune[record.OperationID]; remove {
			continue
		}
		sequence++
		record.Sequence = sequence
		line, marshalErr := jsonx.Marshal(record)
		if marshalErr != nil {
			return fmt.Errorf("marshal responses steer journal during prune: %w", marshalErr)
		}
		if len(line)+1 > responsesSteerMaxEnvelopeBytes {
			return fmt.Errorf("responses steer journal record exceeds %d-byte limit during prune", responsesSteerMaxEnvelopeBytes)
		}
		data = append(data, line...)
		data = append(data, '\n')
	}
	if _, _, _, err := decodeResponsesSteerJournal(data); err != nil {
		return fmt.Errorf("validate responses steer journal after prune: %w", err)
	}

	if r.responsesSteerJournalHandle != nil {
		handle := r.responsesSteerJournalHandle
		r.responsesSteerJournalHandle = nil
		r.responsesSteerJournalLoaded = false
		if closeErr := handle.Close(); closeErr != nil {
			return fmt.Errorf("close responses steer journal before prune: %w", closeErr)
		}
	}
	path := filepath.Join(r.sessionDir, ResponsesSteerJournalFilename)
	if replaceErr := privatefs.WriteFileAtomic(r.sessionDir, path, data); replaceErr != nil {
		r.responsesSteerJournalLoaded = false
		return fmt.Errorf("replace responses steer journal after prune: %w", replaceErr)
	}
	syncDir := r.syncJournalDir
	if syncDir == nil {
		syncDir = func() error { return privatefs.SyncDir(r.sessionDir) }
	}
	if syncErr := syncDir(); syncErr != nil {
		r.responsesSteerJournalLoaded = false
		return fmt.Errorf("sync responses steer journal directory after prune: %w", syncErr)
	}
	r.responsesSteerJournalDirSyncPending = false
	r.responsesSteerJournalLoaded = false
	if _, reloadErr := r.readResponsesSteerJournalLocked(); reloadErr != nil {
		return fmt.Errorf("reload responses steer journal after prune: %w", reloadErr)
	}
	return nil
}

func (r *RecoveryManager) loadResponsesSteerJournalLocked() error {
	if r.responsesSteerJournalLoaded {
		return nil
	}
	_, err := r.readResponsesSteerJournalLocked()
	return err
}

func (r *RecoveryManager) readResponsesSteerJournalLocked() ([]ResponsesSteerJournalRecord, error) {
	path := filepath.Join(r.sessionDir, ResponsesSteerJournalFilename)
	info, err := privatefs.Stat(r.sessionDir, path)
	if err != nil {
		if os.IsNotExist(err) {
			r.responsesSteerJournalLoaded = true
			r.responsesSteerJournalTurnUsage = make(map[uint64]responsesSteerJournalUsage)
			r.responsesSteerJournalReservedBytes = 0
			r.responsesSteerJournalLatestByOperation = make(map[string]ResponsesSteerJournalRecord)
			return nil, nil
		}
		return nil, fmt.Errorf("stat responses steer journal: %w", err)
	}
	if info.Size() > responsesSteerMaxSessionBytes {
		return nil, fmt.Errorf("responses steer journal exceeds %d-byte limit", responsesSteerMaxSessionBytes)
	}
	f, err := privatefs.OpenFile(r.sessionDir, path, os.O_RDONLY)
	if err != nil {
		return nil, fmt.Errorf("open responses steer journal: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(f, responsesSteerMaxSessionBytes+1))
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, fmt.Errorf("read responses steer journal: %w", err)
	}
	if len(data) > responsesSteerMaxSessionBytes {
		return nil, fmt.Errorf("responses steer journal exceeds %d-byte limit", responsesSteerMaxSessionBytes)
	}
	lastNewline := bytes.LastIndexByte(data, '\n')
	completeLen := lastNewline + 1
	if completeLen != len(data) {
		if err := truncateResponsesSteerJournal(path, r.sessionDir, int64(completeLen)); err != nil {
			return nil, fmt.Errorf("truncate incomplete responses steer journal tail: %w", err)
		}
		data = data[:completeLen]
	}
	records, lastSeq, usage, err := decodeResponsesSteerJournal(data)
	if err != nil {
		return nil, err
	}
	r.responsesSteerJournalLastSeq = lastSeq
	r.responsesSteerJournalBytes = int64(len(data))
	r.responsesSteerJournalTurnUsage = usage
	r.responsesSteerJournalReservedBytes = 0
	for _, turnUsage := range usage {
		r.responsesSteerJournalReservedBytes += turnUsage.reservedBytes
	}
	r.responsesSteerJournalLatestByOperation = make(map[string]ResponsesSteerJournalRecord, len(records))
	for _, rec := range records {
		r.responsesSteerJournalLatestByOperation[rec.OperationID] = rec
	}
	r.responsesSteerJournalLoaded = true
	return records, nil
}

func decodeResponsesSteerJournal(data []byte) ([]ResponsesSteerJournalRecord, uint64, map[uint64]responsesSteerJournalUsage, error) {
	lines := bytes.Split(data, []byte{'\n'})
	records := make([]ResponsesSteerJournalRecord, 0, len(lines)-1)
	usage := make(map[uint64]responsesSteerJournalUsage)
	latestByOperation := make(map[string]ResponsesSteerJournalRecord)
	var previousSeq uint64
	var totalBytes int64
	for i, line := range lines[:len(lines)-1] {
		if len(line) == 0 {
			return nil, 0, nil, fmt.Errorf("responses steer journal line %d is empty", i+1)
		}
		if len(line)+1 > responsesSteerMaxEnvelopeBytes {
			return nil, 0, nil, fmt.Errorf("responses steer journal line %d exceeds %d-byte limit", i+1, responsesSteerMaxEnvelopeBytes)
		}
		var rec ResponsesSteerJournalRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, 0, nil, fmt.Errorf("decode responses steer journal line %d: %w", i+1, err)
		}
		if err := validateResponsesSteerRecord(rec, true); err != nil {
			return nil, 0, nil, fmt.Errorf("validate Responses steer journal line %d: %w", i+1, err)
		}
		if rec.Sequence != previousSeq+1 {
			return nil, 0, nil, fmt.Errorf("responses steer journal sequence %d follows %d", rec.Sequence, previousSeq)
		}
		previous, exists := latestByOperation[rec.OperationID]
		if !exists {
			if !validResponsesSteerInitialState(rec) {
				return nil, 0, nil, fmt.Errorf("responses steer journal operation %q starts in state %q", rec.OperationID, rec.State)
			}
		} else {
			if !sameResponsesSteerOperation(previous, rec) || !stableResponsesSteerIDs(previous, rec) {
				return nil, 0, nil, fmt.Errorf("responses steer journal operation %q changed owner or target", rec.OperationID)
			}
			if !validResponsesSteerTransition(rec.Kind, previous.State, rec.State) {
				return nil, 0, nil, fmt.Errorf("responses steer journal operation %q transitioned from %q to %q", rec.OperationID, previous.State, rec.State)
			}
		}
		latestByOperation[rec.OperationID] = rec
		encodedBytes := int64(len(line) + 1)
		totalBytes += encodedBytes
		turnUsage := usage[rec.TurnID]
		turnUsage.records++
		turnUsage.bytes += encodedBytes
		if turnUsage.records > responsesSteerMaxTurnRecords || turnUsage.bytes > responsesSteerMaxTurnBytes {
			return nil, 0, nil, fmt.Errorf("responses steer journal turn %d exceeds its limit", rec.TurnID)
		}
		usage[rec.TurnID] = turnUsage
		records = append(records, rec)
		previousSeq = rec.Sequence
	}
	if totalBytes > responsesSteerMaxSessionBytes {
		return nil, 0, nil, fmt.Errorf("responses steer journal exceeds %d-byte limit", responsesSteerMaxSessionBytes)
	}
	for _, rec := range latestByOperation {
		reservedRecords, reservedBytes := responsesSteerOperationReserve(rec)
		turnUsage := usage[rec.TurnID]
		turnUsage.operationReservedRecords += reservedRecords
		turnUsage.operationReservedBytes += reservedBytes
		usage[rec.TurnID] = turnUsage
	}
	var totalReservedBytes int64
	for turnID, turnUsage := range usage {
		turnUsage.reservedRecords, turnUsage.reservedBytes = effectiveResponsesSteerReserve(
			turnUsage.operationReservedRecords,
			turnUsage.operationReservedBytes,
		)
		if turnUsage.records+turnUsage.reservedRecords > responsesSteerMaxTurnRecords ||
			turnUsage.bytes+turnUsage.reservedBytes > responsesSteerMaxTurnBytes {
			return nil, 0, nil, fmt.Errorf("responses steer journal turn %d exceeds its limit including reservations", turnID)
		}
		totalReservedBytes += turnUsage.reservedBytes
		usage[turnID] = turnUsage
	}
	if totalBytes+totalReservedBytes > responsesSteerMaxSessionBytes {
		return nil, 0, nil, fmt.Errorf("responses steer journal exceeds %d-byte limit including reservations", responsesSteerMaxSessionBytes)
	}
	return records, previousSeq, usage, nil
}

func responsesSteerOperationReserve(rec ResponsesSteerJournalRecord) (int, int64) {
	var records int
	switch rec.Kind {
	case ResponsesSteerJournalKindSteer:
		switch rec.State {
		case ResponsesSteerJournalStateQueuedLocal:
			records = 6
		case ResponsesSteerJournalStateIntentSynced:
			records = 5
		case ResponsesSteerJournalStateWritten:
			records = 4
		case ResponsesSteerJournalStateAccepted, ResponsesSteerJournalStatePending:
			records = 3
		case ResponsesSteerJournalStateApplied:
			records = 1
		case ResponsesSteerJournalStateOutcomeUnknown:
			records = 1
		}
	case ResponsesSteerJournalKindCreate, ResponsesSteerJournalKindContinuation:
		switch rec.State {
		case ResponsesSteerJournalStateIntentSynced:
			records = 3
		case ResponsesSteerJournalStateWritten:
			records = 2
		case ResponsesSteerJournalStateAccepted, ResponsesSteerJournalStateOutcomeUnknown:
			records = 2
		}
	}
	return records, int64(records) * responsesSteerMaxEnvelopeBytes
}

func effectiveResponsesSteerReserve(operationRecords int, operationBytes int64) (int, int64) {
	if operationRecords == 0 && operationBytes == 0 {
		return 0, 0
	}
	return max(operationRecords, responsesSteerReserveRecords), max(operationBytes, int64(responsesSteerReserveBytes))
}

func validateResponsesSteerRecord(rec ResponsesSteerJournalRecord, persisted bool) error {
	if persisted && rec.Sequence == 0 {
		return fmt.Errorf("sequence is zero")
	}
	if strings.TrimSpace(rec.OperationID) == "" || strings.TrimSpace(rec.Kind) == "" || strings.TrimSpace(rec.State) == "" {
		return fmt.Errorf("operation_id, kind, and state are required")
	}
	if strings.TrimSpace(rec.AgentID) == "" || rec.TurnID == 0 || strings.TrimSpace(rec.ConnectionID) == "" || strings.TrimSpace(rec.Lane) == "" {
		return fmt.Errorf("agent_id, turn_id, connection_id, and lane are required")
	}
	if (rec.Kind == ResponsesSteerJournalKindSteer || rec.Kind == ResponsesSteerJournalKindContinuation) && strings.TrimSpace(rec.ParentResponseID) == "" {
		return fmt.Errorf("parent_response_id is required for steer and continuation operations")
	}
	switch rec.Kind {
	case ResponsesSteerJournalKindSteer, ResponsesSteerJournalKindCreate, ResponsesSteerJournalKindContinuation:
	default:
		return fmt.Errorf("unsupported operation kind %q", rec.Kind)
	}
	if rec.TimestampUnixNano < 0 {
		return fmt.Errorf("timestamp is negative")
	}
	if rec.Kind == ResponsesSteerJournalKindSteer && rec.State == ResponsesSteerJournalStateQueuedLocal && rec.Input == "" {
		return fmt.Errorf("queued steer record has no input")
	}
	if rec.Kind == ResponsesSteerJournalKindSteer && rec.State == ResponsesSteerJournalStateAccepted && strings.TrimSpace(rec.SteerID) == "" {
		return fmt.Errorf("accepted steer record has no steer_id")
	}
	if rec.Kind != ResponsesSteerJournalKindSteer && rec.State == ResponsesSteerJournalStateAccepted && strings.TrimSpace(rec.SuccessorResponseID) == "" {
		return fmt.Errorf("accepted create or continuation record has no successor_response_id")
	}
	if rec.Kind != ResponsesSteerJournalKindSteer && (rec.State == ResponsesSteerJournalStateApplied || rec.State == ResponsesSteerJournalStateHistoryCommitted || rec.State == ResponsesSteerJournalStatePending) {
		return fmt.Errorf("state %q is only valid for steer operations", rec.State)
	}
	if rec.Kind == ResponsesSteerJournalKindSteer && rec.State == ResponsesSteerJournalStateCompleted {
		return fmt.Errorf("completed state is only valid for create or continuation operations")
	}
	if rec.Kind == ResponsesSteerJournalKindSteer && rec.State == ResponsesSteerJournalStateApplied && strings.TrimSpace(rec.SuccessorResponseID) == "" {
		return fmt.Errorf("applied steer record has no successor_response_id")
	}
	if rec.Kind != ResponsesSteerJournalKindSteer && rec.Input != "" {
		return fmt.Errorf("input is only allowed for steer operations")
	}
	if rec.State != ResponsesSteerJournalStateQueuedLocal && rec.Input != "" {
		return fmt.Errorf("input is only allowed in queued_local records")
	}
	if len(rec.RequiredInput) > 128 {
		return fmt.Errorf("required_input has too many entries")
	}
	if len(rec.RequiredInput) > 0 && rec.State != ResponsesSteerJournalStatePending {
		return fmt.Errorf("required_input is only allowed in pending records")
	}
	if rec.State == ResponsesSteerJournalStateReleased && rec.Resolution != "abandon_wait" {
		return fmt.Errorf("released operation requires an explicit resolution")
	}
	if rec.State != ResponsesSteerJournalStateReleased && rec.Resolution != "" {
		return fmt.Errorf("resolution is only allowed for released operations")
	}
	for _, input := range rec.RequiredInput {
		if input.Type == "" || (input.CallID == "" && input.ApprovalRequestID == "") {
			return fmt.Errorf("required_input entry is missing its type or identifier")
		}
	}
	return nil
}

func validResponsesSteerInitialState(rec ResponsesSteerJournalRecord) bool {
	if rec.Kind == ResponsesSteerJournalKindSteer {
		return rec.State == ResponsesSteerJournalStateQueuedLocal
	}
	return rec.State == ResponsesSteerJournalStateIntentSynced
}

func sameResponsesSteerOperation(a, b ResponsesSteerJournalRecord) bool {
	return a.OperationID == b.OperationID && a.Kind == b.Kind && a.AgentID == b.AgentID &&
		a.TurnID == b.TurnID && a.SessionEpoch == b.SessionEpoch && a.ConnectionID == b.ConnectionID &&
		a.Lane == b.Lane && a.ParentResponseID == b.ParentResponseID
}

func stableResponsesSteerIDs(previous, next ResponsesSteerJournalRecord) bool {
	return (previous.SteerID == "" || previous.SteerID == next.SteerID) &&
		(previous.SuccessorResponseID == "" || previous.SuccessorResponseID == next.SuccessorResponseID)
}

func validResponsesSteerTransition(kind, from, to string) bool {
	switch from {
	case ResponsesSteerJournalStateQueuedLocal:
		return to == ResponsesSteerJournalStateIntentSynced || to == ResponsesSteerJournalStateNotSent
	case ResponsesSteerJournalStateIntentSynced:
		return to == ResponsesSteerJournalStateWritten || to == ResponsesSteerJournalStateNotSent || to == ResponsesSteerJournalStateOutcomeUnknown
	case ResponsesSteerJournalStateWritten:
		return to == ResponsesSteerJournalStateAccepted || to == ResponsesSteerJournalStateFailed || to == ResponsesSteerJournalStateOutcomeUnknown
	case ResponsesSteerJournalStateAccepted:
		if kind == ResponsesSteerJournalKindSteer {
			return to == ResponsesSteerJournalStatePending || to == ResponsesSteerJournalStateApplied || to == ResponsesSteerJournalStateFailed || to == ResponsesSteerJournalStateOutcomeUnknown
		}
		return to == ResponsesSteerJournalStateCompleted || to == ResponsesSteerJournalStateFailed || to == ResponsesSteerJournalStateOutcomeUnknown
	case ResponsesSteerJournalStatePending:
		return to == ResponsesSteerJournalStateApplied || to == ResponsesSteerJournalStateFailed || to == ResponsesSteerJournalStateOutcomeUnknown
	case ResponsesSteerJournalStateApplied:
		return to == ResponsesSteerJournalStateHistoryCommitted
	case ResponsesSteerJournalStateOutcomeUnknown:
		return to == ResponsesSteerJournalStateReleased
	case ResponsesSteerJournalStateNotSent, ResponsesSteerJournalStateFailed:
		return to == ResponsesSteerJournalStateReleased
	default:
		return false
	}
}

func (r *RecoveryManager) openResponsesSteerJournalLocked() error {
	if r.responsesSteerJournalHandle != nil {
		return nil
	}
	path := filepath.Join(r.sessionDir, ResponsesSteerJournalFilename)
	_, statErr := privatefs.Stat(r.sessionDir, path)
	created := os.IsNotExist(statErr)
	if statErr != nil && !created {
		return fmt.Errorf("stat responses steer journal: %w", statErr)
	}
	f, err := privatefs.OpenFile(r.sessionDir, path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return fmt.Errorf("open responses steer journal: %w", err)
	}
	r.responsesSteerJournalHandle = f
	r.responsesSteerJournalDirSyncPending = r.responsesSteerJournalDirSyncPending || created
	return nil
}

func (r *RecoveryManager) invalidateResponsesSteerJournalHandleLocked() {
	if r.responsesSteerJournalHandle != nil {
		_ = r.responsesSteerJournalHandle.Close()
		r.responsesSteerJournalHandle = nil
	}
	r.responsesSteerJournalLoaded = false
}

func truncateResponsesSteerJournal(path, sessionDir string, size int64) error {
	f, err := privatefs.OpenFile(sessionDir, path, os.O_WRONLY)
	if err != nil {
		return err
	}
	truncateErr := f.Truncate(size)
	syncErr := f.Sync()
	closeErr := f.Close()
	return errors.Join(truncateErr, syncErr, closeErr)
}
