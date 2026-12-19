package llm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/message"
)

const (
	maxRetryDiagnosticRequests = 8
	maxRetryDiagnosticTargets  = 32
	maxRetryDiagnosticEvents   = 64
	maxRetryDiagnosticLabelLen = 128
	retryDiagnosticLogInterval = time.Minute
)

var retryDiagnosticRequestSequence atomic.Uint64

type KeyRetrySummary struct {
	Slots            int
	Available        int
	Healthy          int
	Recovering       int
	Invalid          int
	Cooling          int
	OtherUnavailable int
	NextAvailableAt  time.Time
	Keyless          bool
}

type RetryTargetDiagnostic struct {
	Index              int
	Provider           string
	Model              string
	Variant            string
	Attempts           uint64
	Dispatched         uint64
	Skipped            uint64
	LastAction         string
	LastReason         string
	LastHTTPStatus     int
	LastErrorType      string
	RetryAt            time.Time
	KeyState           KeyRetrySummary
	KeyStateObservedAt time.Time
}

type RetryRequestDiagnostic struct {
	RequestID          uint64
	ContextRequestSeq  uint64
	State              string
	Round              int
	StartedAt          time.Time
	UpdatedAt          time.Time
	FinishedAt         time.Time
	Targets            []RetryTargetDiagnostic
	Events             []RetryTargetEvent
	DroppedEvents      uint64
	OmittedTargetCount int
}

type RetryTargetEvent struct {
	Round      int
	Target     int
	Action     string
	Reason     string
	At         time.Time
	Attempts   uint64
	Dispatched uint64
	Skipped    uint64
	HTTPStatus int
	ErrorType  string
	RetryAt    time.Time
	KeyState   KeyRetrySummary
}

type RetryDiagnosticsSnapshot struct {
	Requests []RetryRequestDiagnostic
}

type retryDiagnosticsEntry struct {
	snapshot RetryRequestDiagnostic
}

type retryDiagnosticsRecorder struct {
	mu                sync.Mutex
	client            *Client
	requestID         uint64
	contextRequestSeq uint64
	startedAt         time.Time
	round             int
	lastLogged        time.Time
	loggedRouting     bool
	terminalLogged    bool
}

func (p *ProviderConfig) RetryKeySummary() KeyRetrySummary {
	if p == nil {
		return KeyRetrySummary{}
	}
	// Keep retry telemetry read-only: auth-file reloads belong to key selection.
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	summary := KeyRetrySummary{Slots: len(p.keyStates), Keyless: len(p.keyStates) == 0}
	if summary.Keyless {
		next := p.keylessTransportCooldownEnd
		if p.keylessRateLimitCooldownEnd.After(next) {
			next = p.keylessRateLimitCooldownEnd
		}
		if next.After(now) {
			summary.NextAvailableAt = next
		}
		return summary
	}

	for _, key := range p.keyStates {
		if key == nil {
			summary.Slots--
			continue
		}
		if key.Invalid {
			summary.Invalid++
			continue
		}
		if key.Recovering {
			summary.Recovering++
		} else if p.keyStateSelectableLocked(now, key) {
			summary.Healthy++
		}
		if p.keyStateSelectableLocked(now, key) {
			summary.Available++
			continue
		}
		deadline := key.CooldownEnd
		if key.ExhaustedUntil.After(deadline) {
			deadline = key.ExhaustedUntil
		}
		if deadline.After(now) {
			summary.Cooling++
			if summary.NextAvailableAt.IsZero() || deadline.Before(summary.NextAvailableAt) {
				summary.NextAvailableAt = deadline
			}
		} else {
			summary.OtherUnavailable++
		}
	}
	return summary
}

func (c *Client) beginRetryDiagnostics(ctx context.Context, targets []streamRetryTarget) *retryDiagnosticsRecorder {
	if c == nil {
		return nil
	}
	now := time.Now()
	id := retryDiagnosticRequestSequence.Add(1)
	contextRequestSeq := retryDiagnosticContextSequence(ctx)
	request := RetryRequestDiagnostic{
		RequestID:         id,
		ContextRequestSeq: contextRequestSeq,
		State:             "active",
		StartedAt:         now,
		UpdatedAt:         now,
		Events:            make([]RetryTargetEvent, 0, maxRetryDiagnosticEvents),
	}
	request.Targets = make([]RetryTargetDiagnostic, 0, min(len(targets), maxRetryDiagnosticTargets))
	for i, target := range targets {
		if i >= maxRetryDiagnosticTargets {
			request.OmittedTargetCount = len(targets) - i
			break
		}
		diagnostic := RetryTargetDiagnostic{
			Index:   i,
			Model:   boundedRetryDiagnosticLabel(target.modelID),
			Variant: boundedRetryDiagnosticLabel(target.variant),
		}
		if target.provider != nil {
			diagnostic.Provider = boundedRetryDiagnosticLabel(target.provider.Name())
		}
		request.Targets = append(request.Targets, diagnostic)
	}

	c.retryDiagnosticsMu.Lock()
	c.retryDiagnostics = append(c.retryDiagnostics, retryDiagnosticsEntry{snapshot: request})
	for len(c.retryDiagnostics) > maxRetryDiagnosticRequests {
		remove := 0
		for i := range c.retryDiagnostics {
			if c.retryDiagnostics[i].snapshot.State != "active" {
				remove = i
				break
			}
		}
		copy(c.retryDiagnostics[remove:], c.retryDiagnostics[remove+1:])
		c.retryDiagnostics = c.retryDiagnostics[:len(c.retryDiagnostics)-1]
	}
	c.retryDiagnosticsMu.Unlock()
	return &retryDiagnosticsRecorder{
		client: c, requestID: id, contextRequestSeq: contextRequestSeq, startedAt: now,
	}
}

func retryDiagnosticContextSequence(ctx context.Context) uint64 {
	if ctx == nil {
		return 0
	}
	if request, _ := ctx.Value(diagnosticsContextKey{}).(*RequestDiagnostics); request != nil {
		return request.id.Seq
	}
	return 0
}

func (c *Client) RetryDiagnosticsSnapshot() RetryDiagnosticsSnapshot {
	if c == nil {
		return RetryDiagnosticsSnapshot{}
	}
	c.retryDiagnosticsMu.RLock()
	defer c.retryDiagnosticsMu.RUnlock()
	out := RetryDiagnosticsSnapshot{Requests: make([]RetryRequestDiagnostic, len(c.retryDiagnostics))}
	for i, entry := range c.retryDiagnostics {
		out.Requests[i] = entry.snapshot
		out.Requests[i].Targets = append([]RetryTargetDiagnostic(nil), entry.snapshot.Targets...)
		out.Requests[i].Events = append([]RetryTargetEvent(nil), entry.snapshot.Events...)
	}
	return out
}

func (r *retryDiagnosticsRecorder) setRound(round int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	currentRound := round + 1
	r.round = currentRound
	r.mu.Unlock()
	r.update(func(request *RetryRequestDiagnostic) {
		request.Round = currentRound
	})
}

func (r *retryDiagnosticsRecorder) skip(round, index int, target streamRetryTarget, reason string, retryAt time.Time) {
	keyState := target.provider.RetryKeySummary()
	now := time.Now()
	r.updateTarget(round, index, func(request *RetryRequestDiagnostic, diagnostic *RetryTargetDiagnostic) {
		diagnostic.Skipped++
		diagnostic.LastAction = "skipped"
		diagnostic.LastReason = reason
		diagnostic.RetryAt = retryAt
		diagnostic.KeyState = keyState
		diagnostic.KeyStateObservedAt = now
		appendRetryDiagnosticEvent(request, RetryTargetEvent{
			Round: round + 1, Target: index, Action: diagnostic.LastAction, Reason: reason,
			At: now, Attempts: diagnostic.Attempts, Dispatched: diagnostic.Dispatched,
			Skipped: diagnostic.Skipped, RetryAt: retryAt, KeyState: keyState,
		})
	})
}

func (r *retryDiagnosticsRecorder) startTarget(round, index int, target streamRetryTarget) {
	keyState := target.provider.RetryKeySummary()
	now := time.Now()
	firstAttempt := false
	r.updateTarget(round, index, func(request *RetryRequestDiagnostic, diagnostic *RetryTargetDiagnostic) {
		diagnostic.Attempts++
		firstAttempt = diagnostic.Attempts == 1
		diagnostic.LastAction = "attempting"
		diagnostic.LastReason = ""
		diagnostic.LastHTTPStatus = 0
		diagnostic.LastErrorType = ""
		diagnostic.RetryAt = time.Time{}
		diagnostic.KeyState = keyState
		diagnostic.KeyStateObservedAt = now
		appendRetryDiagnosticEvent(request, RetryTargetEvent{
			Round: round + 1, Target: index, Action: diagnostic.LastAction, At: now,
			Attempts: diagnostic.Attempts, Dispatched: diagnostic.Dispatched,
			Skipped: diagnostic.Skipped, KeyState: keyState,
		})
	})
	// The first attempt of a target is the normal path of every request and
	// only reaches the debug log; a failed round is reported by logRound.
	if firstAttempt {
		log.Debugf("llm retry target started request_id=%d context_request_seq=%d round=%d target=%d",
			r.requestID, r.contextRequestSequence(), round+1, index)
	}
}

func (r *retryDiagnosticsRecorder) finishTarget(round, index int, target streamRetryTarget, result streamTargetAttemptResult, targetErr error) {
	keyState := target.provider.RetryKeySummary()
	now := time.Now()
	reason, status, errType := retryDiagnosticError(targetErr)
	if targetErr == nil {
		reason, status, errType = retryDiagnosticError(result.lastErr)
	}
	r.updateTarget(round, index, func(request *RetryRequestDiagnostic, diagnostic *RetryTargetDiagnostic) {
		if result.requestDispatched {
			diagnostic.Dispatched++
		}
		diagnostic.KeyState = keyState
		diagnostic.KeyStateObservedAt = now
		diagnostic.LastHTTPStatus = status
		diagnostic.LastErrorType = errType
		switch {
		case result.resp != nil:
			diagnostic.LastAction = "succeeded"
			diagnostic.LastReason = ""
		case targetErr != nil:
			diagnostic.LastAction = "failed"
			diagnostic.LastReason = reason
		case result.pendingRoundWait.recovery > 0:
			diagnostic.LastAction = "waiting"
			diagnostic.LastReason = "key_cooldown"
		case result.lastErr != nil:
			diagnostic.LastAction = "failed"
			diagnostic.LastReason = reason
		default:
			diagnostic.LastAction = "completed"
			diagnostic.LastReason = ""
		}
		appendRetryDiagnosticEvent(request, RetryTargetEvent{
			Round: round + 1, Target: index, Action: diagnostic.LastAction, Reason: diagnostic.LastReason,
			At: now, Attempts: diagnostic.Attempts, Dispatched: diagnostic.Dispatched,
			Skipped: diagnostic.Skipped, HTTPStatus: diagnostic.LastHTTPStatus,
			ErrorType: diagnostic.LastErrorType, RetryAt: diagnostic.RetryAt,
			KeyState: keyState,
		})
	})
}

func retryDiagnosticError(err error) (reason string, status int, errType string) {
	if err == nil {
		return "", 0, ""
	}
	errType = fmt.Sprintf("%T", err)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr != nil {
		return fmt.Sprintf("http_%d", apiErr.StatusCode), apiErr.StatusCode, errType
	}
	if _, ok := errors.AsType[*AllKeysCoolingError](err); ok {
		return "all_keys_cooling", 0, errType
	}
	if _, ok := errors.AsType[*NoUsableKeysError](err); ok {
		return "no_usable_keys", 0, errType
	}
	if _, ok := errors.AsType[*retryRoundCredentialsExhaustedError](err); ok {
		return "retry_round_credentials_exhausted", 0, errType
	}
	if errors.Is(err, context.Canceled) || executiongate.IsPaused(err) {
		return "cancelled", 0, errType
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded", 0, errType
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return "timeout", 0, errType
	}
	return "error", 0, errType
}

func (r *retryDiagnosticsRecorder) logRound(round int) {
	if r == nil || r.client == nil {
		return
	}
	now := time.Now()
	request, ok := r.requestSnapshot()
	if !ok {
		return
	}
	r.mu.Lock()
	if round != 0 && now.Sub(r.lastLogged) < retryDiagnosticLogInterval {
		r.mu.Unlock()
		return
	}
	r.lastLogged = now
	r.mu.Unlock()
	for _, target := range request.Targets {
		retryAt := diagnosticTime(target.RetryAt)
		nextKey := diagnosticTime(target.KeyState.NextAvailableAt)
		log.Infof("llm retry routing request_id=%d round=%d target=%d action=%s reason=%s attempts=%d dispatched=%d skipped=%d http_status=%d retry_at=%s keyless=%t keys_available=%d/%d keys_healthy=%d keys_recovering=%d keys_cooling=%d keys_invalid=%d keys_other_unavailable=%d key_next_available_at=%s",
			request.RequestID, request.Round, target.Index, target.LastAction,
			target.LastReason, target.Attempts, target.Dispatched, target.Skipped, target.LastHTTPStatus, retryAt,
			target.KeyState.Keyless, target.KeyState.Available, target.KeyState.Slots, target.KeyState.Healthy, target.KeyState.Recovering,
			target.KeyState.Cooling, target.KeyState.Invalid, target.KeyState.OtherUnavailable, nextKey)
		r.mu.Lock()
		r.loggedRouting = true
		r.mu.Unlock()
	}
}

func (r *retryDiagnosticsRecorder) finish(resp *message.Response, err error, ctx context.Context) {
	if r == nil || r.client == nil {
		return
	}
	r.mu.Lock()
	if r.terminalLogged {
		r.mu.Unlock()
		return
	}
	r.terminalLogged = true
	loggedRouting := r.loggedRouting
	rounds := r.round
	r.mu.Unlock()
	state := "failed"
	switch {
	case resp != nil && err == nil:
		state = "completed"
	case ctx != nil && ctx.Err() != nil:
		state = "cancelled"
	case err != nil && (errors.Is(err, context.Canceled) || executiongate.IsPaused(err)):
		state = "cancelled"
	}
	now := time.Now()
	requestID := r.requestID
	contextRequestSeq := r.contextRequestSeq
	duration := now.Sub(r.startedAt)
	reason, httpStatus, _ := retryDiagnosticError(err)
	if reason == "" {
		reason = state
	}
	r.update(func(request *RetryRequestDiagnostic) {
		request.State = state
		request.FinishedAt = now
		contextRequestSeq = request.ContextRequestSeq
		rounds = request.Round
		duration = now.Sub(request.StartedAt)
	})
	if loggedRouting {
		log.Infof("llm retry terminal request_id=%d context_request_seq=%d rounds=%d state=%s reason=%s http_status=%d duration_ms=%d",
			requestID, contextRequestSeq, rounds, state, reason, httpStatus, duration.Milliseconds())
	}
}

func (r *retryDiagnosticsRecorder) updateTarget(round, index int, update func(*RetryRequestDiagnostic, *RetryTargetDiagnostic)) {
	r.update(func(request *RetryRequestDiagnostic) {
		request.Round = round + 1
		if index < 0 || index >= len(request.Targets) {
			return
		}
		update(request, &request.Targets[index])
	})
}

func appendRetryDiagnosticEvent(request *RetryRequestDiagnostic, event RetryTargetEvent) {
	if len(request.Events) == maxRetryDiagnosticEvents {
		copy(request.Events, request.Events[1:])
		request.Events = request.Events[:len(request.Events)-1]
		request.DroppedEvents++
	}
	request.Events = append(request.Events, event)
}

func (r *retryDiagnosticsRecorder) update(update func(*RetryRequestDiagnostic)) {
	if r == nil || r.client == nil || update == nil {
		return
	}
	r.client.retryDiagnosticsMu.Lock()
	defer r.client.retryDiagnosticsMu.Unlock()
	for i := range r.client.retryDiagnostics {
		request := &r.client.retryDiagnostics[i].snapshot
		if request.RequestID != r.requestID {
			continue
		}
		update(request)
		request.UpdatedAt = time.Now()
		return
	}
}

func (r *retryDiagnosticsRecorder) requestSnapshot() (RetryRequestDiagnostic, bool) {
	if r == nil || r.client == nil {
		return RetryRequestDiagnostic{}, false
	}
	r.client.retryDiagnosticsMu.RLock()
	defer r.client.retryDiagnosticsMu.RUnlock()
	for _, entry := range r.client.retryDiagnostics {
		if entry.snapshot.RequestID != r.requestID {
			continue
		}
		out := entry.snapshot
		out.Targets = append([]RetryTargetDiagnostic(nil), entry.snapshot.Targets...)
		out.Events = append([]RetryTargetEvent(nil), entry.snapshot.Events...)
		return out, true
	}
	return RetryRequestDiagnostic{}, false
}

func (r *retryDiagnosticsRecorder) contextRequestSequence() uint64 {
	request, ok := r.requestSnapshot()
	if !ok {
		return 0
	}
	return request.ContextRequestSeq
}

func diagnosticTime(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func boundedRetryDiagnosticLabel(value string) string {
	if len(value) <= maxRetryDiagnosticLabelLen {
		return value
	}
	end := maxRetryDiagnosticLabelLen
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "…"
}
