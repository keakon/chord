package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/tools"
)

type scriptNotificationEvent struct {
	binding notify.CapabilityBinding
	request notify.Request
	result  chan scriptNotificationEventResult
}

type scriptNotificationEventResult struct {
	delivery notify.DeliveryResult
	err      error
}

func (a *MainAgent) SetScriptNotifyIssuer(issuer notify.Issuer, runtimeID string) {
	if a == nil {
		return
	}
	a.runtimeWiringMu.Lock()
	a.scriptNotifyIssuer = issuer
	a.scriptNotifyRuntimeID = strings.TrimSpace(runtimeID)
	a.runtimeWiringMu.Unlock()
}

func (a *MainAgent) revokeScriptNotifySession() {
	if a == nil {
		return
	}
	issuer, _ := a.scriptNotifyBinding()
	if revoker, ok := issuer.(notify.SessionRevoker); ok {
		revoker.RevokeSession(a.SessionDir(), a.currentSessionEpoch())
	}
}

func (a *MainAgent) HandleScriptNotification(ctx context.Context, binding notify.CapabilityBinding, request notify.Request) (notify.DeliveryResult, error) {
	if a == nil {
		return notify.DeliveryResult{}, errors.New("script notification agent is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result := make(chan scriptNotificationEventResult, 1)
	evt := Event{
		Type: EventScriptNotification,
		Payload: scriptNotificationEvent{
			binding: binding,
			request: request,
			result:  result,
		},
	}
	if !a.sendEventUntil(evt, ctx.Done()) {
		if err := ctx.Err(); err != nil {
			return notify.DeliveryResult{}, fmt.Errorf("%w: event loop did not accept the notification: %w", notify.ErrOutcomeUnknown, err)
		}
		return notify.DeliveryResult{}, errors.New("MainAgent stopped before accepting script notification")
	}
	select {
	case outcome := <-result:
		return outcome.delivery, outcome.err
	case <-ctx.Done():
		// The event is queued and may still be persisted after this returns.
		return notify.DeliveryResult{}, fmt.Errorf("%w: %w", notify.ErrOutcomeUnknown, ctx.Err())
	}
}

func (a *MainAgent) handleScriptNotificationEvent(event scriptNotificationEvent) {
	delivery, err := a.persistScriptNotification(event.binding, event.request)
	event.result <- scriptNotificationEventResult{delivery: delivery, err: err}
}

func (a *MainAgent) persistScriptNotification(binding notify.CapabilityBinding, request notify.Request) (notify.DeliveryResult, error) {
	if err := request.Validate(); err != nil {
		return notify.DeliveryResult{}, err
	}
	sessionDir := a.SessionDir()
	_, runtimeID := a.scriptNotifyBinding()
	if binding.RuntimeID != runtimeID || binding.RuntimeID == "" {
		return notify.DeliveryResult{}, errors.New("script notification capability belongs to another runtime")
	}
	if binding.SessionEpoch != a.currentSessionEpoch() || binding.SessionDir != sessionDir {
		return notify.DeliveryResult{}, errors.New("script notification capability is stale for the current session")
	}
	if strings.TrimSpace(sessionDir) == "" || strings.TrimSpace(binding.OwnerID) == "" || strings.TrimSpace(binding.SourceJob) == "" {
		return notify.DeliveryResult{}, errors.New("script notification capability target is incomplete")
	}
	job, found := tools.JobStateByID(sessionDir, binding.SourceJob)
	if !found || job.SessionDir != sessionDir || job.TaskID != binding.TaskID || job.TaskAttempt != binding.Attempt {
		return notify.DeliveryResult{}, errors.New("script notification source job does not match its capability")
	}
	isMainJob := binding.OwnerID == identity.MainAgentID
	if isMainJob && (binding.TaskID != "" || binding.Attempt != 0) {
		return notify.DeliveryResult{}, errors.New("main script notification capability has a SubAgent task binding")
	}
	if !isMainJob && (strings.TrimSpace(binding.TaskID) == "" || binding.OwnerID != binding.TaskID || binding.Attempt == 0) {
		return notify.DeliveryResult{}, errors.New("script notification capability owner task is invalid")
	}
	// Deduplicate before any check that can change between a timed-out send
	// and its retry: a retry of an event that is already durable must report
	// success, not a rejection that claims nothing was written.
	fingerprints, err := a.scriptNotifyFingerprintIndex(sessionDir)
	if err != nil {
		return notify.DeliveryResult{}, fmt.Errorf("%w: load script notification idempotency log: %w", notify.ErrOutcomeUnknown, err)
	}
	fingerprint, err := scriptNotificationFingerprint(request)
	if err != nil {
		return notify.DeliveryResult{}, err
	}
	key := scriptNotificationKey(binding.SourceJob, request.EventID)
	if prior, ok := fingerprints[key]; ok {
		if prior != fingerprint {
			return notify.DeliveryResult{}, errors.New("script notification event_id conflicts with a previously persisted event")
		}
		return notify.DeliveryResult{Duplicate: true}, nil
	}
	// A new event from a job that already finished would land behind its
	// terminal result; the capability is revoked at finish, so only a send
	// racing that revocation gets here.
	if !job.Active() {
		return notify.DeliveryResult{}, errors.New("script notification source job has finished")
	}
	ownerAgentID, ownerTaskID := "", ""
	if !isMainJob {
		// A job left running by an earlier attempt, or whose task record is
		// gone, reports to main like that attempt's job result would, instead
		// of reaching the task's current attempt.
		if record := a.taskRecordByTaskID(binding.TaskID); record != nil && record.Attempt == binding.Attempt {
			ownerAgentID = strings.TrimSpace(record.LatestInstanceID)
			ownerTaskID = binding.TaskID
		}
	}
	msg := SubAgentMailboxMessage{
		MessageID:     "script-notify:" + binding.SourceJob + ":" + request.EventID,
		OwnerAgentID:  ownerAgentID,
		OwnerTaskID:   ownerTaskID,
		Kind:          SubAgentMailboxKindNotice,
		Priority:      SubAgentMailboxPriorityNotify,
		Summary:       request.Summary,
		Payload:       request.Summary,
		CreatedAt:     time.Now(),
		MessageType:   AgentMessageTypeNotice,
		Subtype:       string(request.Kind),
		SourceTaskID:  binding.TaskID,
		SourceAttempt: binding.Attempt,
		SourceJob:     binding.SourceJob,
		SourcePath:    request.Path,
		EventID:       request.EventID,
		Fingerprint:   fingerprint,
		Durability:    AgentMessageDurabilityRequired,
		ReportOnly:    true,
	}
	if err := a.prepareSubAgentMailboxMessage(&msg); err != nil {
		row, found, loadErr := a.findPersistedScriptNotification(sessionDir, binding.SourceJob, request.EventID)
		if loadErr != nil {
			// The append failed and the log cannot be reread, so the row may or
			// may not be durable.
			a.noteMailboxDurabilityDegraded(err)
			return notify.DeliveryResult{}, fmt.Errorf("%w: persist script notification mailbox message: %w (reread: %w)", notify.ErrOutcomeUnknown, err, loadErr)
		}
		if !found {
			a.noteMailboxDurabilityDegraded(err)
			return notify.DeliveryResult{}, fmt.Errorf("persist script notification mailbox message: %w", err)
		}
		if row.Fingerprint != fingerprint {
			return notify.DeliveryResult{}, errors.New("script notification event_id conflicts with a previously persisted event")
		}
		fingerprints[key] = fingerprint
		if row.Consumed {
			return notify.DeliveryResult{Duplicate: true}, nil
		}
		// The append reported failure but the row is durable and unread: this
		// is still the event's first delivery, so it gets the same card, toast,
		// and headless push as a clean append.
		msg = row
		a.applyPersistedSubAgentMailboxMessage(&msg)
	}
	fingerprints[key] = fingerprint
	a.markSubAgentMailboxSeen(msg.MessageID)
	a.deliverLiveSubAgentMailbox(msg)
	if !a.mailboxDeliveryPaused.Load() {
		// A main-owned notification lands in the main inbox; drain it so an
		// idle main is woken now rather than at the user's next message.
		a.drainSubAgentInbox()
	}
	return notify.DeliveryResult{}, nil
}

func (a *MainAgent) scriptNotifyFingerprintIndex(sessionDir string) (map[string]string, error) {
	if a.scriptNotifyFingerprints != nil {
		return a.scriptNotifyFingerprints, nil
	}
	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		return nil, err
	}
	a.scriptNotifyFingerprints = make(map[string]string)
	for _, row := range rows {
		key := scriptNotificationKey(row.SourceJob, row.EventID)
		if key != "" && row.Fingerprint != "" {
			a.scriptNotifyFingerprints[key] = row.Fingerprint
		}
	}
	return a.scriptNotifyFingerprints, nil
}

func (a *MainAgent) findPersistedScriptNotification(sessionDir, sourceJob, eventID string) (SubAgentMailboxMessage, bool, error) {
	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		return SubAgentMailboxMessage{}, false, err
	}
	for _, row := range rows {
		if row.SourceJob == sourceJob && row.EventID == eventID {
			return row, true, nil
		}
	}
	return SubAgentMailboxMessage{}, false, nil
}

func scriptNotificationKey(sourceJob, eventID string) string {
	if strings.TrimSpace(sourceJob) == "" || strings.TrimSpace(eventID) == "" {
		return ""
	}
	return sourceJob + "\x00" + eventID
}

func scriptNotificationFingerprint(request notify.Request) (string, error) {
	data, err := jsonx.Marshal(struct {
		Kind    notify.Kind `json:"kind"`
		Summary string      `json:"summary"`
		Path    string      `json:"path,omitempty"`
	}{Kind: request.Kind, Summary: request.Summary, Path: request.Path})
	if err != nil {
		return "", fmt.Errorf("encode script notification fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
