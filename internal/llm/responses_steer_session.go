package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	responsesSteerMaxDeferredFrames = 4096
	responsesSteerMaxDeferredBytes  = 4 << 20
	responsesSteerMaxConnectionAge  = 60 * time.Minute

	responsesSteerOperationKindCreate       = "create"
	responsesSteerOperationKindContinuation = "continuation"
	responsesSteerOperationKindSteer        = "steer"

	responsesSteerStateIntentSynced = "intent_synced"
	responsesSteerStateWritten      = "written"
	responsesSteerStateAccepted     = "accepted"
	responsesSteerStateCompleted    = "completed"
	responsesSteerStateNotSent      = "not_sent"
	responsesSteerStatePending      = "pending"
	responsesSteerStateApplied      = "applied"
	responsesSteerStateFailed       = "failed"
	responsesSteerStateUnknown      = "outcome_unknown"
)

type ResponsesSteerRequiredInput struct {
	Type              string `json:"type"`
	CallID            string `json:"call_id,omitempty"`
	ApprovalRequestID string `json:"approval_request_id,omitempty"`
	Execution         string `json:"execution,omitempty"`
}

type ResponsesSteerSubmission struct {
	OperationID      string
	RequestID        string
	ParentResponseID string
	Input            string
}

type ResponsesSteerEvent struct {
	OperationID         string
	Kind                string
	RequestID           string
	State               string
	ParentResponseID    string
	SuccessorResponseID string
	SteerID             string
	ErrorCode           string
	Input               string
	RequiredInput       []ResponsesSteerRequiredInput
}

type ResponsesSteerSession struct {
	ctx                context.Context
	cancel             context.CancelFunc
	connectionLifetime time.Duration

	mu                      sync.Mutex
	eventMu                 sync.Mutex
	conn                    *websocket.Conn
	connectedAt             time.Time
	connectionID            string
	createStarted           bool
	readerStarted           bool
	createOperationID       string
	createResponseID        string
	continuationOperationID string
	continuationResponseID  string
	activeResponseID        string
	activeResponseIDs       map[string]struct{}
	lastResponseID          string
	continuationParentID    string
	responseSuccessors      map[string]string
	outstandingParentID     string
	steerSuccessorReady     bool
	steerOperationID        string
	steerRequestID          string
	steerInput              string
	steerParentID           string
	steerID                 string
	steerAccepted           bool
	steerState              string
	steerRequiredInput      []ResponsesSteerRequiredInput
	lastResolvedSteerParent string
	lastResolvedSteerID     string
	lastResolvedSteerState  string
	lastResolvedSteerError  string
	successorCandidate      string
	eventHandler            func(ResponsesSteerEvent) error
	lastContinuationID      string
	boundEndpoint           string
	boundModel              string
	boundCredentialID       string
	frames                  chan []byte
	deferredFrames          map[string][][]byte
	deferredOrder           []string
	deferredFrameCount      int
	deferredFrameBytes      int
	activeUpdates           chan struct{}
	steerUpdates            chan struct{}
	readerDone              chan struct{}
	readerErr               error
	writeMu                 sync.Mutex
	writeAttempted          atomic.Bool
	operationHandler        func(ResponsesSteerEvent) error
	closeOnce               sync.Once
}

func NewResponsesSteerSession(ctx context.Context) *ResponsesSteerSession {
	sessionCtx, cancel := context.WithCancel(ctx)
	return &ResponsesSteerSession{
		ctx:                sessionCtx,
		cancel:             cancel,
		connectionLifetime: responsesSteerMaxConnectionAge,
		connectionID:       newRandomUUID(),
		frames:             make(chan []byte, 1),
		activeUpdates:      make(chan struct{}, 1),
		steerUpdates:       make(chan struct{}, 1),
		readerDone:         make(chan struct{}),
		activeResponseIDs:  make(map[string]struct{}),
		deferredFrames:     make(map[string][][]byte),
		responseSuccessors: make(map[string]string),
	}
}

func (s *ResponsesSteerSession) ConnectionID() string {
	return s.connectionID
}

func (s *ResponsesSteerSession) SetEventHandler(handler func(ResponsesSteerEvent) error) {
	s.mu.Lock()
	s.eventHandler = handler
	s.mu.Unlock()
}

func (s *ResponsesSteerSession) SetOperationHandler(handler func(ResponsesSteerEvent) error) {
	s.mu.Lock()
	s.operationHandler = handler
	s.mu.Unlock()
}

func (s *ResponsesSteerSession) bindTarget(endpoint, model, credentialID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.boundEndpoint == "" {
		s.boundEndpoint = endpoint
		s.boundModel = model
		s.boundCredentialID = credentialID
		return nil
	}
	if s.boundEndpoint != endpoint || s.boundModel != model || s.boundCredentialID != credentialID {
		return fmt.Errorf("responses steer session target changed")
	}
	return nil
}

func (s *ResponsesSteerSession) attach(conn *websocket.Conn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return fmt.Errorf("responses steer session already has a connection")
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.conn = conn
	s.connectedAt = time.Now()
	s.readerStarted = true
	go s.readLoop(conn)
	go s.expireAtLifetime(conn, s.connectedAt)
	return nil
}

func (s *ResponsesSteerSession) expireAtLifetime(conn *websocket.Conn, connectedAt time.Time) {
	timer := time.NewTimer(time.Until(connectedAt.Add(s.connectionLifetime)))
	defer timer.Stop()
	select {
	case <-timer.C:
		s.mu.Lock()
		hasSteer := s.steerOperationID != ""
		s.mu.Unlock()
		if hasSteer {
			if err := s.noteSteerOutcomeUnknown("connection_expired"); err != nil {
				s.mu.Lock()
				s.readerErr = errors.Join(s.readerErr, err)
				s.mu.Unlock()
			}
		}
		s.expireConnection(conn)
		s.signalSteerUpdate()
		select {
		case s.activeUpdates <- struct{}{}:
		default:
		}
		select {
		case s.steerUpdates <- struct{}{}:
		default:
		}
	case <-s.ctx.Done():
	}
}

func (r *ResponsesProvider) connectResponsesSteer(
	ctx context.Context,
	apiURL string,
	apiKey string,
	model string,
	session *ResponsesSteerSession,
) error {
	if session.hasConnection() {
		return nil
	}
	if r.responsesSteerConnectFn != nil {
		return r.responsesSteerConnectFn(ctx, apiURL, apiKey, model, session)
	}
	wsURL, err := responsesHTTPSBaseToWSS(apiURL)
	if err != nil {
		return fmt.Errorf("build responses WebSocket URL: %w", err)
	}
	dialer, err := newResponsesWebsocketDialer(r.dialProxyURL, r.provider.WebSocketHandshakeTimeout())
	if err != nil {
		return fmt.Errorf("create responses WebSocket dialer: %w", err)
	}
	headers := make(http.Header)
	applyProviderAuthHeader(headers, r.provider.AuthScheme(), apiKey)
	setProviderLLMUserAgent(headers, r.provider, model)
	headers.Set(headerOpenAIBeta, responsesWebsocketsBeta)
	conn, response, err := dialer.DialContext(ctx, wsURL, headers)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("connect responses WebSocket: %w", err)}
	}
	if err := session.attach(conn); err != nil {
		_ = conn.Close()
		return err
	}
	return nil
}

func (s *ResponsesSteerSession) readLoop(conn *websocket.Conn) {
	defer close(s.readerDone)
	defer close(s.frames)
	defer conn.Close()
	conn.SetReadLimit(8 << 20)
	stopOnCancel := context.AfterFunc(s.ctx, func() { _ = conn.Close() })
	defer stopOnCancel()
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			s.mu.Lock()
			s.readerErr = fmt.Errorf("read responses WebSocket frame: %w", err)
			s.mu.Unlock()
			return
		}
		eventType, eventData, parseErr := parseResponsesEvent(frame, "", nil)
		if parseErr != nil {
			s.mu.Lock()
			s.readerErr = fmt.Errorf("parse Responses WebSocket event: %w", parseErr)
			s.mu.Unlock()
			return
		}
		if err := s.noteEvent(eventType, eventData); err != nil {
			s.mu.Lock()
			s.readerErr = err
			s.mu.Unlock()
			return
		}
		select {
		case s.frames <- frame:
		case <-s.ctx.Done():
			s.mu.Lock()
			s.readerErr = s.ctx.Err()
			s.mu.Unlock()
			return
		}
	}
}

func (s *ResponsesSteerSession) sendCreate(payload []byte) error {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if s.createStarted {
		s.mu.Unlock()
		return fmt.Errorf("responses steer create already started")
	}
	s.createStarted = true
	s.createOperationID = s.connectionID + "/create"
	operationID := s.createOperationID
	s.mu.Unlock()
	if err := s.emitOperationEvent(ResponsesSteerEvent{
		OperationID: operationID,
		Kind:        responsesSteerOperationKindCreate,
		State:       responsesSteerStateIntentSynced,
	}); err != nil {
		s.mu.Lock()
		s.createStarted = false
		s.createOperationID = ""
		s.mu.Unlock()
		return fmt.Errorf("persist Responses create intent: %w", err)
	}
	attempted, err := s.write(payload)
	if err != nil {
		state := responsesSteerStateNotSent
		if attempted {
			state = responsesSteerStateUnknown
		}
		if persistErr := s.emitOperationEvent(ResponsesSteerEvent{
			OperationID: operationID,
			Kind:        responsesSteerOperationKindCreate,
			State:       state,
		}); persistErr != nil {
			err = errors.Join(err, fmt.Errorf("persist Responses create outcome: %w", persistErr))
		}
		if !attempted {
			s.mu.Lock()
			s.createStarted = false
			s.mu.Unlock()
			return err
		}
		return &ResponsesSteerOutcomeUnknownError{Cause: err}
	}
	if err := s.emitOperationEvent(ResponsesSteerEvent{
		OperationID: operationID,
		Kind:        responsesSteerOperationKindCreate,
		State:       responsesSteerStateWritten,
	}); err != nil {
		return &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("persist written Responses create: %w", err)}
	}
	return nil
}

func (s *ResponsesSteerSession) sendContinuation(parentResponseID string, payload []byte) error {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	steerForParent := s.outstandingParentID == parentResponseID &&
		s.steerParentID == parentResponseID && s.steerAccepted &&
		(s.steerState == responsesSteerStateAccepted || s.steerState == responsesSteerStatePending) &&
		!(s.lastResolvedSteerState == responsesSteerStateFailed && s.lastResolvedSteerParent == parentResponseID && s.lastResolvedSteerID == "")
	if !(s.createStarted && s.lastResponseID == parentResponseID) ||
		(s.outstandingParentID != "" && !steerForParent) || parentResponseID == s.lastContinuationID {
		err := fmt.Errorf("responses steer continuation target is not available: create_started=%t last_response=%q parent=%q outstanding=%q steer_parent=%q accepted=%t state=%q last_continuation=%q",
			s.createStarted, s.lastResponseID, parentResponseID, s.outstandingParentID, s.steerParentID,
			s.steerAccepted, s.steerState, s.lastContinuationID)
		s.mu.Unlock()
		return err
	}
	operationID := s.connectionID + "/continuation/" + parentResponseID
	s.continuationOperationID = operationID
	s.continuationParentID = parentResponseID
	s.mu.Unlock()
	if err := s.emitOperationEvent(ResponsesSteerEvent{
		OperationID:      operationID,
		Kind:             responsesSteerOperationKindContinuation,
		State:            responsesSteerStateIntentSynced,
		ParentResponseID: parentResponseID,
	}); err != nil {
		s.mu.Lock()
		s.continuationOperationID = ""
		s.continuationParentID = ""
		s.mu.Unlock()
		return fmt.Errorf("persist Responses continuation intent: %w", err)
	}
	attempted, err := s.write(payload)
	if err != nil {
		state := responsesSteerStateNotSent
		if attempted {
			state = responsesSteerStateUnknown
		}
		if persistErr := s.emitOperationEvent(ResponsesSteerEvent{
			OperationID:      operationID,
			Kind:             responsesSteerOperationKindContinuation,
			State:            state,
			ParentResponseID: parentResponseID,
		}); persistErr != nil {
			err = errors.Join(err, fmt.Errorf("persist Responses continuation outcome: %w", persistErr))
		}
		if attempted {
			return &ResponsesSteerOutcomeUnknownError{Cause: err}
		}
		return err
	}
	if err := s.emitOperationEvent(ResponsesSteerEvent{
		OperationID:      operationID,
		Kind:             responsesSteerOperationKindContinuation,
		State:            responsesSteerStateWritten,
		ParentResponseID: parentResponseID,
	}); err != nil {
		return &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("persist written Responses continuation: %w", err)}
	}
	s.mu.Lock()
	s.lastContinuationID = parentResponseID
	s.mu.Unlock()
	return nil
}

func (s *ResponsesSteerSession) hasConnection() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil
}

func (s *ResponsesSteerSession) createStartedAlready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createStarted
}

// SubmitSteer writes one already-durable operation. Callers persist the
// operation intent before invoking it; every write error is outcome-unknown.
func (s *ResponsesSteerSession) SubmitSteer(submission ResponsesSteerSubmission) error {
	if submission.OperationID == "" {
		return fmt.Errorf("responses steer operation id is empty")
	}
	if submission.Input == "" {
		return fmt.Errorf("responses steer input is empty")
	}
	payload, err := marshalResponsesSteer(submission.ParentResponseID, submission.Input)
	if err != nil {
		return err
	}
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if s.steerState == responsesSteerStateUnknown {
		s.mu.Unlock()
		return fmt.Errorf("previous Responses steer outcome is unknown")
	}
	if s.lastResolvedSteerState == responsesSteerStateFailed &&
		s.lastResolvedSteerParent == submission.ParentResponseID && s.lastResolvedSteerID == "" {
		s.mu.Unlock()
		return errors.New("previous failed steer receipt omitted the operation ID; stopped before sending the next operation")
	}
	if s.activeResponseID == "" || s.activeResponseID != submission.ParentResponseID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer target is no longer active")
	}
	if s.outstandingParentID != "" {
		s.mu.Unlock()
		return fmt.Errorf("responses steer already has an outstanding operation")
	}
	s.outstandingParentID = submission.ParentResponseID
	s.steerOperationID = submission.OperationID
	s.steerRequestID = submission.RequestID
	s.steerInput = submission.Input
	s.steerParentID = submission.ParentResponseID
	s.steerAccepted = false
	s.steerState = ""
	s.steerRequiredInput = nil
	s.steerID = ""
	s.successorCandidate = ""
	s.mu.Unlock()
	attempted, err := s.write(payload)
	if err != nil && attempted {
		return &ResponsesSteerOutcomeUnknownError{Cause: err}
	}
	if err != nil {
		s.resolveSteer(submission.ParentResponseID)
		return err
	}
	if err := s.emitSteerEvent(ResponsesSteerEvent{
		OperationID:      submission.OperationID,
		Kind:             responsesSteerOperationKindSteer,
		RequestID:        submission.RequestID,
		State:            responsesSteerStateWritten,
		ParentResponseID: submission.ParentResponseID,
		Input:            submission.Input,
	}); err != nil {
		return &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("persist written steer state: %w", err)}
	}
	s.mu.Lock()
	if s.steerOperationID == submission.OperationID {
		s.steerState = responsesSteerStateWritten
	}
	s.mu.Unlock()
	s.signalSteerUpdate()
	return nil
}

func (s *ResponsesSteerSession) emitSteerEvent(event ResponsesSteerEvent) error {
	s.mu.Lock()
	handler := s.eventHandler
	s.mu.Unlock()
	if handler == nil {
		return nil
	}
	return handler(event)
}

func (s *ResponsesSteerSession) emitOperationEvent(event ResponsesSteerEvent) error {
	s.mu.Lock()
	handler := s.operationHandler
	s.mu.Unlock()
	if handler == nil {
		return nil
	}
	return handler(event)
}

func (s *ResponsesSteerSession) write(payload []byte) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return false, fmt.Errorf("responses steer session has no connection")
	}
	if !s.connectedAt.IsZero() && time.Since(s.connectedAt) >= responsesSteerMaxConnectionAge {
		s.expireConnection(conn)
		return false, &ResponsesSteerOutcomeUnknownError{Cause: errors.New("responses steer connection lifetime expired")}
	}
	if err := s.ctx.Err(); err != nil {
		return false, err
	}
	s.writeAttempted.Store(true)
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return true, fmt.Errorf("write Responses WebSocket event: %w", err)
	}
	return true, nil
}

func (s *ResponsesSteerSession) expireConnection(conn *websocket.Conn) {
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return
	}
	s.conn = nil
	s.mu.Unlock()
	s.cancel()
	_ = conn.Close()
}

func (s *ResponsesSteerSession) nextFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case frame, ok := <-s.frames:
		if ok {
			return frame, nil
		}
		s.mu.Lock()
		err := s.readerErr
		s.mu.Unlock()
		if err == nil {
			err = errors.New("responses steer connection closed")
		}
		return nil, err
	}
}

func (s *ResponsesSteerSession) nextFrameForResponse(ctx context.Context, expectedResponseID *string) ([]byte, error) {
	for {
		s.mu.Lock()
		if *expectedResponseID == "" {
			*expectedResponseID = s.nextDeferredResponseIDLocked()
			if *expectedResponseID == "" {
				*expectedResponseID = s.activeResponseID
			}
		}
		if frame, ok := s.popDeferredResponseFrameLocked(*expectedResponseID); ok {
			s.mu.Unlock()
			return frame, nil
		}
		s.mu.Unlock()

		frame, err := s.nextFrame(ctx)
		if err != nil {
			return nil, err
		}
		eventType, data, err := parseResponsesEvent(frame, "", nil)
		if err != nil {
			return nil, fmt.Errorf("parse Responses WebSocket event: %w", err)
		}
		responseID := responsesEventResponseID(data)
		if responseID != "" {
			if *expectedResponseID == "" {
				*expectedResponseID = responseID
			}
			if responseID != *expectedResponseID {
				if err := s.deferResponseFrame(responseID, frame); err != nil {
					return nil, err
				}
				continue
			}
			return frame, nil
		}
		if responseEventNeedsID(eventType) {
			s.mu.Lock()
			activeCount := len(s.activeResponseIDs)
			if *expectedResponseID == "" && activeCount == 1 {
				*expectedResponseID = s.activeResponseID
			}
			s.mu.Unlock()
			if activeCount > 1 || *expectedResponseID == "" {
				return nil, fmt.Errorf("responses event %q has ambiguous response ownership", eventType)
			}
		}
		return frame, nil
	}
}

func (s *ResponsesSteerSession) deferResponseFrame(responseID string, frame []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deferredFrameCount >= responsesSteerMaxDeferredFrames ||
		len(frame) > responsesSteerMaxDeferredBytes-s.deferredFrameBytes {
		return fmt.Errorf("responses successor event buffer exceeded its limit")
	}
	if _, exists := s.deferredFrames[responseID]; !exists {
		s.deferredOrder = append(s.deferredOrder, responseID)
	}
	s.deferredFrames[responseID] = append(s.deferredFrames[responseID], frame)
	s.deferredFrameCount++
	s.deferredFrameBytes += len(frame)
	return nil
}

func (s *ResponsesSteerSession) nextDeferredResponseIDLocked() string {
	for _, responseID := range s.deferredOrder {
		if len(s.deferredFrames[responseID]) > 0 {
			return responseID
		}
	}
	return ""
}

func (s *ResponsesSteerSession) popDeferredResponseFrameLocked(responseID string) ([]byte, bool) {
	frames := s.deferredFrames[responseID]
	if len(frames) == 0 {
		return nil, false
	}
	frame := frames[0]
	if len(frames) == 1 {
		delete(s.deferredFrames, responseID)
		for i, queuedID := range s.deferredOrder {
			if queuedID == responseID {
				s.deferredOrder = append(s.deferredOrder[:i], s.deferredOrder[i+1:]...)
				break
			}
		}
	} else {
		s.deferredFrames[responseID] = frames[1:]
	}
	s.deferredFrameCount--
	s.deferredFrameBytes -= len(frame)
	return frame, true
}

func responsesEventResponseID(data json.RawMessage) string {
	var event struct {
		ResponseID string `json:"response_id"`
		Response   struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		return ""
	}
	if event.Response.ID != "" {
		return event.Response.ID
	}
	return event.ResponseID
}

func responseEventNeedsID(eventType string) bool {
	return strings.HasPrefix(eventType, "response.") && !strings.HasPrefix(eventType, "response.steer.")
}

func (s *ResponsesSteerSession) streamReader(ctx context.Context) io.Reader {
	s.mu.Lock()
	expected := s.nextDeferredResponseIDLocked()
	if expected == "" {
		expected = s.activeResponseID
	}
	s.mu.Unlock()
	return &responsesSteerFrameReader{ctx: ctx, session: s, expectedResponseID: expected}
}

type responsesSteerFrameReader struct {
	ctx                context.Context
	session            *ResponsesSteerSession
	expectedResponseID string
	current            []byte
}

func (r *responsesSteerFrameReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.current) == 0 {
		frame, err := r.session.nextFrameForResponse(r.ctx, &r.expectedResponseID)
		if err != nil {
			if persistErr := r.session.noteSteerOutcomeUnknown("connection_read_failed"); persistErr != nil {
				return 0, errors.Join(err, persistErr)
			}
			return 0, err
		}
		r.current = make([]byte, 0, len(frame)+10)
		r.current = append(r.current, "data: "...)
		r.current = append(r.current, frame...)
		r.current = append(r.current, '\n', '\n')
	}
	n := copy(p, r.current)
	r.current = r.current[n:]
	return n, nil
}

func (s *ResponsesSteerSession) noteEvent(eventType string, data json.RawMessage) error {
	switch eventType {
	case "response.created":
		var event struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses WebSocket response.created: %w", err)
		}
		return s.noteResponseCreated(event.Response.ID)
	case "response.completed", "response.incomplete", "response.failed":
		var event struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses WebSocket terminal event: %w", err)
		}
		if eventType == "response.failed" {
			if err := s.noteSteerOutcomeUnknown("response_failed"); err != nil {
				return err
			}
		}
		return s.noteResponseTerminal(event.Response.ID)
	case "response.steer.failed":
		var event struct {
			Steer struct {
				ID                 string `json:"id"`
				PreviousResponseID string `json:"previous_response_id"`
			} `json:"steer"`
			SteerID            string `json:"steer_id"`
			PreviousResponseID string `json:"previous_response_id"`
			Code               string `json:"code"`
			Error              struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses WebSocket response.steer.failed: %w", err)
		}
		steerID := event.Steer.ID
		if steerID == "" {
			steerID = event.SteerID
		}
		parentID := event.Steer.PreviousResponseID
		if parentID == "" {
			parentID = event.PreviousResponseID
		}
		errorCode := event.Error.Code
		if errorCode == "" {
			errorCode = event.Code
		}
		return s.noteSteerFailed(steerID, parentID, errorCode)
	case "response.steer.accepted":
		var event struct {
			Steer struct {
				ID                 string `json:"id"`
				PreviousResponseID string `json:"previous_response_id"`
			} `json:"steer"`
			SteerID            string `json:"steer_id"`
			PreviousResponseID string `json:"previous_response_id"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses WebSocket response.steer.accepted: %w", err)
		}
		steerID := event.Steer.ID
		if steerID == "" {
			steerID = event.SteerID
		}
		parentID := event.Steer.PreviousResponseID
		if parentID == "" {
			parentID = event.PreviousResponseID
		}
		return s.noteSteerAccepted(steerID, parentID)
	case "response.steer.pending":
		var event struct {
			Steer struct {
				ID                 string `json:"id"`
				PreviousResponseID string `json:"previous_response_id"`
			} `json:"steer"`
			SteerID            string                        `json:"steer_id"`
			PreviousResponseID string                        `json:"previous_response_id"`
			Reason             string                        `json:"reason"`
			RequiredInput      []ResponsesSteerRequiredInput `json:"required_input"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses WebSocket response.steer.pending: %w", err)
		}
		steerID := event.Steer.ID
		if steerID == "" {
			steerID = event.SteerID
		}
		parentID := event.Steer.PreviousResponseID
		if parentID == "" {
			parentID = event.PreviousResponseID
		}
		if event.Reason != "waiting_for_required_input" {
			return fmt.Errorf("unsupported Responses steer pending reason %q", event.Reason)
		}
		return s.noteSteerPending(steerID, parentID, event.RequiredInput)
	case "error":
		var event struct {
			Code  string `json:"code"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses WebSocket error event: %w", err)
		}
		errorCode := event.Error.Code
		if errorCode == "" {
			errorCode = event.Code
		}
		if errorCode == "" {
			errorCode = "provider_error"
		}
		return s.noteSteerOutcomeUnknown(errorCode)
	}
	return nil
}

func (s *ResponsesSteerSession) noteResponseCreated(responseID string) error {
	if responseID == "" {
		return nil
	}
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	parentID := s.outstandingParentID
	matchesParent := parentID != "" && (s.activeResponseID == parentID || s.lastResponseID == parentID)
	if matchesParent {
		existingSuccessor := s.responseSuccessors[parentID]
		if existingSuccessor != "" && existingSuccessor != responseID {
			s.mu.Unlock()
			return fmt.Errorf("responses steer parent has multiple successor responses")
		}
		if existingSuccessor == "" && len(s.responseSuccessors) >= responsesSteerMaxDeferredFrames {
			s.mu.Unlock()
			return fmt.Errorf("responses successor response limit exceeded")
		}
		s.successorCandidate = responseID
		s.responseSuccessors[parentID] = responseID
	}
	if s.activeResponseIDs == nil {
		s.activeResponseIDs = make(map[string]struct{})
	}
	s.activeResponseIDs[responseID] = struct{}{}
	s.activeResponseID = responseID
	var operationAccepted *ResponsesSteerEvent
	if s.createOperationID != "" && s.createResponseID == "" {
		s.createResponseID = responseID
		operationAccepted = &ResponsesSteerEvent{
			OperationID:         s.createOperationID,
			Kind:                responsesSteerOperationKindCreate,
			State:               responsesSteerStateAccepted,
			SuccessorResponseID: responseID,
		}
	} else if s.continuationOperationID != "" && s.continuationParentID == s.lastResponseID {
		s.continuationResponseID = responseID
		operationAccepted = &ResponsesSteerEvent{
			OperationID:         s.continuationOperationID,
			Kind:                responsesSteerOperationKindContinuation,
			State:               responsesSteerStateAccepted,
			ParentResponseID:    s.continuationParentID,
			SuccessorResponseID: responseID,
		}
	}
	var applied *ResponsesSteerEvent
	if matchesParent && s.steerAccepted && s.steerOperationID != "" {
		applied = &ResponsesSteerEvent{
			OperationID:         s.steerOperationID,
			Kind:                responsesSteerOperationKindSteer,
			RequestID:           s.steerRequestID,
			State:               responsesSteerStateApplied,
			ParentResponseID:    parentID,
			SuccessorResponseID: responseID,
			SteerID:             s.steerID,
			Input:               s.steerInput,
		}
	}
	s.mu.Unlock()
	if operationAccepted != nil {
		if err := s.emitOperationEvent(*operationAccepted); err != nil {
			return fmt.Errorf("persist accepted Responses operation: %w", err)
		}
	}
	if applied != nil {
		if err := s.emitSteerEvent(*applied); err != nil {
			return fmt.Errorf("persist applied Responses steer state: %w", err)
		}
		s.mu.Lock()
		if s.steerOperationID == applied.OperationID && s.successorCandidate == responseID {
			s.steerSuccessorReady = true
			s.outstandingParentID = ""
			s.steerState = responsesSteerStateApplied
		}
		s.mu.Unlock()
	}
	s.signalSteerUpdate()
	select {
	case s.activeUpdates <- struct{}{}:
	default:
	}
	return nil
}

func (s *ResponsesSteerSession) noteResponseTerminal(responseID string) error {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if responseID == "" {
		s.mu.Unlock()
		return nil
	}
	var operationCompleted *ResponsesSteerEvent
	if responseID == s.createResponseID && s.createOperationID != "" {
		operationCompleted = &ResponsesSteerEvent{
			OperationID:         s.createOperationID,
			Kind:                responsesSteerOperationKindCreate,
			State:               responsesSteerStateCompleted,
			SuccessorResponseID: responseID,
		}
		s.createOperationID = ""
	} else if responseID == s.continuationResponseID && s.continuationOperationID != "" {
		operationCompleted = &ResponsesSteerEvent{
			OperationID:         s.continuationOperationID,
			Kind:                responsesSteerOperationKindContinuation,
			State:               responsesSteerStateCompleted,
			ParentResponseID:    s.continuationParentID,
			SuccessorResponseID: responseID,
		}
		s.continuationOperationID = ""
		s.continuationParentID = ""
		s.continuationResponseID = ""
	}
	s.mu.Unlock()
	if operationCompleted != nil {
		if err := s.emitOperationEvent(*operationCompleted); err != nil {
			return fmt.Errorf("persist completed Responses operation: %w", err)
		}
	}
	s.mu.Lock()
	delete(s.activeResponseIDs, responseID)
	if s.activeResponseID != responseID {
		s.mu.Unlock()
		return nil
	}
	s.activeResponseID = ""
	s.lastResponseID = responseID
	s.mu.Unlock()
	return nil
}

// A terminal frame can arrive while the caller is still consuming its parent.
func (s *ResponsesSteerSession) responseDelivered(responseID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerSuccessorReady && s.successorCandidate == responseID {
		s.clearSteerLocked()
	}
}

func (s *ResponsesSteerSession) noteSteerAccepted(steerID, parentResponseID string) error {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if s.steerOperationID == "" {
		s.mu.Unlock()
		return fmt.Errorf("responses steer accepted event has no outstanding operation")
	}
	if parentResponseID != "" && parentResponseID != s.steerParentID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer accepted event has mismatched parent response")
	}
	if steerID == "" {
		s.mu.Unlock()
		return fmt.Errorf("responses steer accepted event has no steer id")
	}
	if s.steerID != "" && s.steerID != steerID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer accepted event changed steer id")
	}
	if s.steerAccepted {
		s.mu.Unlock()
		return nil
	}
	if s.outstandingParentID == "" {
		s.mu.Unlock()
		return fmt.Errorf("responses steer accepted event has no outstanding parent")
	}
	event := ResponsesSteerEvent{
		OperationID:      s.steerOperationID,
		Kind:             responsesSteerOperationKindSteer,
		RequestID:        s.steerRequestID,
		State:            responsesSteerStateAccepted,
		ParentResponseID: s.outstandingParentID,
		SteerID:          steerID,
		Input:            s.steerInput,
	}
	s.mu.Unlock()
	if err := s.emitSteerEvent(event); err != nil {
		return fmt.Errorf("persist accepted Responses steer state: %w", err)
	}
	s.mu.Lock()
	s.steerID = steerID
	s.steerAccepted = true
	s.steerState = responsesSteerStateAccepted
	candidate := s.successorCandidate
	s.mu.Unlock()
	s.signalSteerUpdate()
	if candidate != "" {
		return s.markSteerAppliedLocked(candidate)
	}
	return nil
}

func (s *ResponsesSteerSession) noteSteerPending(steerID, parentResponseID string, required []ResponsesSteerRequiredInput) error {
	required, err := validateResponsesSteerRequiredInput(required)
	if err != nil {
		return err
	}
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if s.steerOperationID == "" && (s.steerState == responsesSteerStateApplied || s.steerState == responsesSteerStateFailed) &&
		(steerID == "" || steerID == s.steerID) && (parentResponseID == "" || parentResponseID == s.steerParentID) {
		s.mu.Unlock()
		return nil
	}
	if s.steerOperationID == "" && (s.lastResolvedSteerState == responsesSteerStateApplied || s.lastResolvedSteerState == responsesSteerStateFailed) &&
		(steerID == "" || steerID == s.lastResolvedSteerID) &&
		(parentResponseID == "" || parentResponseID == s.lastResolvedSteerParent) {
		s.mu.Unlock()
		return nil
	}
	if s.steerOperationID == "" || s.outstandingParentID == "" || !s.steerAccepted {
		s.mu.Unlock()
		return fmt.Errorf("responses steer pending event has no accepted outstanding operation")
	}
	if parentResponseID != "" && parentResponseID != s.outstandingParentID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer pending event has mismatched parent response")
	}
	if steerID != "" && steerID != s.steerID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer pending event has mismatched steer id")
	}
	if s.steerState == responsesSteerStateApplied &&
		s.steerParentID == parentResponseID && (steerID == "" || steerID == s.steerID) {
		s.mu.Unlock()
		return nil
	}
	if s.steerState == responsesSteerStatePending {
		if !equalResponsesSteerRequiredInput(s.steerRequiredInput, required) {
			s.mu.Unlock()
			return fmt.Errorf("responses steer pending event changed required input")
		}
		s.mu.Unlock()
		return nil
	}
	if s.responseSuccessors[parentResponseID] != "" {
		s.mu.Unlock()
		return nil
	}
	event := ResponsesSteerEvent{
		OperationID:      s.steerOperationID,
		Kind:             responsesSteerOperationKindSteer,
		RequestID:        s.steerRequestID,
		State:            responsesSteerStatePending,
		ParentResponseID: s.outstandingParentID,
		SteerID:          s.steerID,
		Input:            s.steerInput,
		RequiredInput:    required,
	}
	s.mu.Unlock()
	if err := s.emitSteerEvent(event); err != nil {
		return fmt.Errorf("persist pending Responses steer state: %w", err)
	}
	s.mu.Lock()
	s.steerState = responsesSteerStatePending
	s.steerRequiredInput = required
	s.mu.Unlock()
	s.signalSteerUpdate()
	return nil
}

func (s *ResponsesSteerSession) noteSteerFailed(steerID, parentResponseID, errorCode string) error {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if s.steerOperationID == "" {
		duplicate := parentResponseID != "" && parentResponseID == s.lastResolvedSteerParent &&
			(steerID == "" || steerID == s.lastResolvedSteerID) && errorCode == s.lastResolvedSteerError
		s.mu.Unlock()
		if duplicate {
			return nil
		}
		return fmt.Errorf("responses steer failed event has no matching outstanding operation")
	}
	if steerID != "" && steerID == s.lastResolvedSteerID &&
		parentResponseID == s.lastResolvedSteerParent && errorCode == s.lastResolvedSteerError {
		s.mu.Unlock()
		return nil
	}
	ambiguousFailure := s.lastResolvedSteerState == responsesSteerStateFailed &&
		s.lastResolvedSteerParent == s.outstandingParentID
	if ambiguousFailure {
		if steerID == "" || parentResponseID == "" {
			event := ResponsesSteerEvent{
				OperationID:      s.steerOperationID,
				Kind:             responsesSteerOperationKindSteer,
				RequestID:        s.steerRequestID,
				State:            responsesSteerStateUnknown,
				ParentResponseID: s.outstandingParentID,
				SteerID:          s.steerID,
				ErrorCode:        "ambiguous_failed_receipt",
				Input:            s.steerInput,
				RequiredInput:    append([]ResponsesSteerRequiredInput(nil), s.steerRequiredInput...),
			}
			s.mu.Unlock()
			if err := s.emitSteerEvent(event); err != nil {
				return fmt.Errorf("persist ambiguous Responses steer failure: %w", err)
			}
			s.mu.Lock()
			s.steerState = responsesSteerStateUnknown
			s.outstandingParentID = ""
			s.mu.Unlock()
			return nil
		}
		if steerID != s.steerID {
			s.mu.Unlock()
			return fmt.Errorf("responses steer failed event has no matching operation ID")
		}
	}
	if parentResponseID == "" {
		s.mu.Unlock()
		return fmt.Errorf("responses steer failed event has no parent response ID")
	}
	if parentResponseID != s.outstandingParentID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer failed event has mismatched parent response")
	}
	if s.lastResolvedSteerState == responsesSteerStateFailed &&
		s.lastResolvedSteerParent == s.outstandingParentID && (steerID == "" || parentResponseID == "") {
		event := ResponsesSteerEvent{
			OperationID:      s.steerOperationID,
			Kind:             responsesSteerOperationKindSteer,
			RequestID:        s.steerRequestID,
			State:            responsesSteerStateUnknown,
			ParentResponseID: s.outstandingParentID,
			SteerID:          s.steerID,
			ErrorCode:        "ambiguous_failed_receipt",
			Input:            s.steerInput,
			RequiredInput:    append([]ResponsesSteerRequiredInput(nil), s.steerRequiredInput...),
		}
		s.mu.Unlock()
		if err := s.emitSteerEvent(event); err != nil {
			return fmt.Errorf("persist ambiguous Responses steer failure: %w", err)
		}
		s.mu.Lock()
		s.outstandingParentID = ""
		s.steerState = responsesSteerStateUnknown
		s.mu.Unlock()
		return nil
	}
	if steerID != "" && s.steerID != "" && steerID != s.steerID {
		s.mu.Unlock()
		return fmt.Errorf("responses steer failed event has mismatched steer id")
	}
	event := ResponsesSteerEvent{
		OperationID:      s.steerOperationID,
		Kind:             responsesSteerOperationKindSteer,
		RequestID:        s.steerRequestID,
		State:            responsesSteerStateFailed,
		ParentResponseID: s.outstandingParentID,
		SteerID:          s.steerID,
		ErrorCode:        errorCode,
		Input:            s.steerInput,
	}
	s.mu.Unlock()
	if err := s.emitSteerEvent(event); err != nil {
		return fmt.Errorf("persist failed Responses steer state: %w", err)
	}
	s.mu.Lock()
	s.clearSteerLocked()
	s.steerParentID = event.ParentResponseID
	s.steerID = event.SteerID
	s.steerState = responsesSteerStateFailed
	s.lastResolvedSteerParent = event.ParentResponseID
	s.lastResolvedSteerID = event.SteerID
	s.lastResolvedSteerState = responsesSteerStateFailed
	s.lastResolvedSteerError = errorCode
	s.mu.Unlock()
	s.signalSteerUpdate()
	return nil
}

func (s *ResponsesSteerSession) markSteerAppliedLocked(responseID string) error {
	s.mu.Lock()
	if s.steerOperationID == "" || !s.steerAccepted || s.outstandingParentID == "" {
		s.mu.Unlock()
		return nil
	}
	event := ResponsesSteerEvent{
		OperationID:         s.steerOperationID,
		Kind:                responsesSteerOperationKindSteer,
		RequestID:           s.steerRequestID,
		State:               responsesSteerStateApplied,
		ParentResponseID:    s.outstandingParentID,
		SuccessorResponseID: responseID,
		SteerID:             s.steerID,
		Input:               s.steerInput,
	}
	s.mu.Unlock()
	if err := s.emitSteerEvent(event); err != nil {
		return fmt.Errorf("persist applied Responses steer state: %w", err)
	}
	s.mu.Lock()
	s.steerSuccessorReady = true
	s.successorCandidate = responseID
	s.steerState = responsesSteerStateApplied
	s.mu.Unlock()
	s.signalSteerUpdate()
	return nil
}

func (s *ResponsesSteerSession) clearSteerLocked() {
	if s.steerState == responsesSteerStateApplied || s.steerState == responsesSteerStateFailed {
		s.lastResolvedSteerParent = s.steerParentID
		s.lastResolvedSteerID = s.steerID
		s.lastResolvedSteerState = s.steerState
	}
	s.outstandingParentID = ""
	s.steerSuccessorReady = false
	s.steerOperationID = ""
	s.steerRequestID = ""
	s.steerInput = ""
	s.steerParentID = ""
	s.steerID = ""
	s.steerAccepted = false
	s.steerState = ""
	s.steerRequiredInput = nil
	s.successorCandidate = ""
	s.signalSteerUpdate()
}

func validateResponsesSteerRequiredInput(required []ResponsesSteerRequiredInput) ([]ResponsesSteerRequiredInput, error) {
	if len(required) == 0 {
		return nil, fmt.Errorf("responses steer pending event has no required input")
	}
	seen := make(map[ResponsesSteerRequiredInput]struct{}, len(required))
	validated := append([]ResponsesSteerRequiredInput(nil), required...)
	for _, item := range validated {
		switch item.Type {
		case "function_call_output", "custom_tool_call_output", "computer_call_output",
			"shell_call_output", "apply_patch_call_output", "tool_search_output":
			if item.CallID == "" {
				return nil, fmt.Errorf("responses steer required input %q has no call_id", item.Type)
			}
			if item.Type == "tool_search_output" && item.Execution != "client" {
				return nil, fmt.Errorf("responses steer tool_search_output is not client-executed")
			}
		case "mcp_approval_response":
			if item.ApprovalRequestID == "" {
				return nil, fmt.Errorf("responses steer mcp_approval_response has no approval_request_id")
			}
		default:
			return nil, fmt.Errorf("unsupported responses steer required input type %q", item.Type)
		}
		if _, duplicate := seen[item]; duplicate {
			return nil, fmt.Errorf("responses steer pending event repeats required input %q", item.Type)
		}
		seen[item] = struct{}{}
	}
	return validated, nil
}

func equalResponsesSteerRequiredInput(left, right []ResponsesSteerRequiredInput) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func (s *ResponsesSteerSession) noteSteerOutcomeUnknown(errorCode string) error {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.mu.Lock()
	if s.steerOperationID == "" || s.outstandingParentID == "" || s.steerState == responsesSteerStateUnknown {
		s.mu.Unlock()
		return nil
	}
	event := ResponsesSteerEvent{
		OperationID:      s.steerOperationID,
		Kind:             responsesSteerOperationKindSteer,
		RequestID:        s.steerRequestID,
		State:            responsesSteerStateUnknown,
		ParentResponseID: s.steerParentID,
		SteerID:          s.steerID,
		ErrorCode:        errorCode,
		Input:            s.steerInput,
		RequiredInput:    append([]ResponsesSteerRequiredInput(nil), s.steerRequiredInput...),
	}
	s.mu.Unlock()
	if err := s.emitSteerEvent(event); err != nil {
		return fmt.Errorf("persist unknown Responses steer state: %w", err)
	}
	s.mu.Lock()
	s.outstandingParentID = ""
	s.steerState = responsesSteerStateUnknown
	s.mu.Unlock()
	return nil
}

func (s *ResponsesSteerSession) RequiredInput() []ResponsesSteerRequiredInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ResponsesSteerRequiredInput(nil), s.steerRequiredInput...)
}

func (s *ResponsesSteerSession) WaitForSteerContinuation(ctx context.Context, parentResponseID string) (bool, error) {
	for {
		s.mu.Lock()
		operationID := s.steerOperationID
		operationParentID := s.steerParentID
		state := s.steerState
		updates := s.steerUpdates
		if state == responsesSteerStateUnknown && operationID != "" && operationParentID == parentResponseID {
			s.mu.Unlock()
			return false, &ResponsesSteerOutcomeUnknownError{Cause: errors.New("steer outcome is unknown")}
		}
		if s.responseSuccessors[parentResponseID] != "" {
			s.mu.Unlock()
			return false, nil
		}
		if s.steerState == responsesSteerStateFailed && s.activeResponseID == parentResponseID {
			s.mu.Unlock()
			return true, nil
		}
		s.mu.Unlock()
		if operationID == "" || operationParentID != parentResponseID {
			return true, nil
		}
		switch state {
		case responsesSteerStatePending:
			return true, nil
		case responsesSteerStateApplied:
			return false, nil
		case responsesSteerStateUnknown:
			return false, &ResponsesSteerOutcomeUnknownError{Cause: errors.New("steer outcome is unknown")}
		}
		select {
		case <-ctx.Done():
			persistErr := s.noteSteerOutcomeUnknown("continuation_wait_interrupted")
			return false, &ResponsesSteerOutcomeUnknownError{Cause: errors.Join(ctx.Err(), persistErr)}
		case <-s.readerDone:
			s.mu.Lock()
			readerErr := s.readerErr
			s.mu.Unlock()
			if readerErr == nil {
				readerErr = errors.New("responses steer connection closed before continuation")
			}
			persistErr := s.noteSteerOutcomeUnknown("connection_closed_before_continuation")
			return false, &ResponsesSteerOutcomeUnknownError{Cause: errors.Join(readerErr, persistErr)}
		case <-updates:
		}
	}
}

func (s *ResponsesSteerSession) signalSteerUpdate() {
	select {
	case s.steerUpdates <- struct{}{}:
	default:
	}
}

func (s *ResponsesSteerSession) LastResponseID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastResponseID
}

func (s *ResponsesSteerSession) SetContinuationParentID(responseID string) {
	s.mu.Lock()
	s.continuationParentID = responseID
	s.mu.Unlock()
}

func (s *ResponsesSteerSession) ContinuationParentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.continuationParentID != "" {
		return s.continuationParentID
	}
	return s.lastResponseID
}

func (s *ResponsesSteerSession) HasSuccessorFor(parentResponseID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.responseSuccessors[parentResponseID] != ""
}

func (s *ResponsesSteerSession) ActiveResponseID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeResponseID
}

func (s *ResponsesSteerSession) HasPendingSteer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outstandingParentID != "" || s.steerSuccessorReady || s.steerState == responsesSteerStateUnknown
}

func (s *ResponsesSteerSession) WaitForActiveResponse(ctx context.Context) (string, error) {
	for {
		if responseID := s.ActiveResponseID(); responseID != "" {
			return responseID, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-s.ctx.Done():
			return "", s.ctx.Err()
		case <-s.activeUpdates:
		}
	}
}

func (s *ResponsesSteerSession) resolveSteer(parentResponseID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outstandingParentID != parentResponseID {
		return false
	}
	s.clearSteerLocked()
	return true
}

func (s *ResponsesSteerSession) WriteAttempted() bool {
	return s.writeAttempted.Load()
}

func (s *ResponsesSteerSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.cancel()
		s.mu.Lock()
		conn := s.conn
		readerStarted := s.readerStarted
		s.mu.Unlock()
		if conn != nil {
			err = conn.Close()
		}
		if readerStarted {
			<-s.readerDone
		}
	})
	return err
}

type ResponsesSteerOutcomeUnknownError struct {
	Cause error
}

func (e *ResponsesSteerOutcomeUnknownError) Error() string {
	return fmt.Sprintf("responses steer outcome unknown: %v", e.Cause)
}

func (e *ResponsesSteerOutcomeUnknownError) Unwrap() error {
	return e.Cause
}
