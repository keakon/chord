package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/keakon/golog/log"
	"golang.org/x/net/proxy"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/httpheader"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/ratelimit"
)

const (
	codexResponsesWebsocketsBeta = "responses_websockets=2026-02-06"
	codexWSMaxMessageBytesHeader = "X-Codex-Websocket-Max-Message-Bytes"
	codexWSConnectionLimitCode   = "websocket_connection_limit_reached"
	codexWSMissingResponseCode   = "previous_response_not_found"
	codexWSPreviousResponseParam = "previous_response_id"
	codexWSGenerateParam         = "generate"
	codexWSCreateEvent           = "response.create"
	codexWSRouteIdentityChanged  = "route_identity_changed"
	codexWSIdleTimeout           = 90 * time.Second
	codexWSHandshakeTimeout      = 45 * time.Second
)

var errCodexWSInvalidEventJSON = errors.New("codex ws invalid event json")
var errCodexWSMessageTooLarge = errors.New("responses WebSocket request exceeds the endpoint's message size limit")

var errCodexWSNoConnection = errors.New("codex ws: no active connection")

// codexWSSessionError marks a failure raised after the endpoint accepted the
// WebSocket handshake, after which the provider must not fall back to HTTP.
type codexWSSessionError struct {
	err error
}

func (e *codexWSSessionError) Error() string { return e.err.Error() }

func (e *codexWSSessionError) Unwrap() error { return e.err }

// codexWSOutcomeUnknownError prevents automatic replay when a create might
// have reached the endpoint but the client did not get a conclusive result.
type codexWSOutcomeUnknownError struct {
	err error
}

func (e *codexWSOutcomeUnknownError) Error() string {
	return "Responses WebSocket request outcome unknown: " + e.err.Error()
}

func (e *codexWSOutcomeUnknownError) Unwrap() error { return e.err }

type codexWSRecoveryExhaustedError struct {
	err error
}

func (e *codexWSRecoveryExhaustedError) Error() string {
	return "Responses WebSocket recovery exhausted: " + e.err.Error()
}

func (e *codexWSRecoveryExhaustedError) Unwrap() error { return e.err }

// IsTerminalResponsesWebSocketError reports that automatic replay must stop
// because the request outcome is unknown or the recovery was already tried.
func IsTerminalResponsesWebSocketError(err error) bool {
	if _, unknown := errors.AsType[*codexWSOutcomeUnknownError](err); unknown {
		return true
	}
	_, exhausted := errors.AsType[*codexWSRecoveryExhaustedError](err)
	return exhausted
}

type codexWSModelRoute struct {
	apiURL string
	model  string
}

// parseCodexWebSocketErrorJSON extracts an APIError (and optional Codex rate-limit headers) from a
// WebSocket text frame with type "error", matching ChatGPT/Codex Responses WebSocket payloads.
// Returns nil, nil when the body is not a structured API error.
func parseCodexWebSocketErrorJSON(msg []byte) (*APIError, http.Header) {
	var frame struct {
		Status     int `json:"status"`
		StatusCode int `json:"status_code"`
		Error      struct {
			responsesProviderError
			ResetsInSeconds *int64 `json:"resets_in_seconds"`
		} `json:"error"`
		Headers json.RawMessage `json:"headers"`
	}
	if err := json.Unmarshal(msg, &frame); err != nil {
		return nil, nil
	}
	msgText := strings.TrimSpace(frame.Error.Message)
	if msgText == "" && frame.Error.Code == "" && frame.Error.Type == "" {
		return nil, nil
	}
	status := cmp.Or(frame.Status, frame.StatusCode)
	apiErr := &APIError{
		StatusCode: status,
		Origin:     APIErrorOriginWebSocketEvent,
		Message:    msgText,
		Code:       cmp.Or(frame.Error.Code, frame.Error.Type),
		Type:       frame.Error.Type,
		Param:      frame.Error.Param,
	}
	if status == http.StatusTooManyRequests && frame.Error.ResetsInSeconds != nil && *frame.Error.ResetsInSeconds > 0 {
		apiErr.RetryAfter = durationFromPositiveSecondsClamped(*frame.Error.ResetsInSeconds, 0)
	}
	h := responseErrorHeaders(frame.Headers)
	if delay, ok := httpheader.ParseRetryAfter(cmp.Or(h.Get("Retry-After"), responseErrorHeaders(frame.Error.Headers).Get("Retry-After"))); ok {
		apiErr.RetryAfter = delay
	}
	if len(h) == 0 {
		return apiErr, nil
	}
	return apiErr, h
}

func isOfficialOpenAIResponsesURL(apiURL string) bool {
	u, err := url.Parse(apiURL)
	return err == nil && u.Scheme == "https" && u.User == nil && strings.EqualFold(u.Hostname(), "api.openai.com") &&
		(u.Port() == "" || u.Port() == "443")
}

func codexWSParameterUnsupported(err *APIError, param string) bool {
	return err.Param == param && apiErrorSignalEquals(err, "unsupported_parameter", "unknown_parameter")
}

func codexWSCreateError(err *APIError, accepted bool) error {
	// These structured errors describe request rejection, not an interrupted
	// response, even when a relay emitted response.created first.
	if IsContextLengthExceeded(err) || isReasoningReplayRejection(err) ||
		hasStructuredRequestShapeSignal(err) ||
		(err.StatusCode < http.StatusInternalServerError && isRequestOrParamError(err)) {
		return err
	}
	if !accepted {
		// A generic server error can arrive after generation even when the
		// gateway did not forward response.created, so require a refusal signal
		// before treating it as a routine error. Only structured capacity
		// rejections prove the request was not accepted.
		if apiErrorSignalEquals(err, codexWSConnectionLimitCode) ||
			codexWSParameterUnsupported(err, codexWSPreviousResponseParam) ||
			codexWSParameterUnsupported(err, codexWSGenerateParam) ||
			isCodexWSChainStateMismatch(err) || confirmedCodexUsageLimitError(err) ||
			codexWSStructuredCapacityRejection(err) {
			return err
		}
		switch err.StatusCode {
		case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
			return err
		}
	}
	return &codexWSOutcomeUnknownError{err: err}
}

func codexWSStructuredCapacityRejection(err *APIError) bool {
	if apiErrorSignalEquals(err,
		"overloaded",
		"temporarily_unavailable",
		"server_busy",
		"service_unavailable",
		"concurrency_limit",
		"concurrency_limit_reached",
		"too_many_requests",
		"too_many_requests_error",
		"rate_limit",
		"rate_limit_exceeded",
		"resource_exhausted",
	) {
		return true
	}
	return apiErrMessageContains(err, "every provider key", "cooling down or rate limited")
}

func codexWSRecovery(err error, incremental bool) (reason string, unsupported bool) {
	if errors.Is(err, errCodexWSNoConnection) {
		return "peer_closed", false
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		return "", false
	}
	if _, unknown := errors.AsType[*codexWSOutcomeUnknownError](err); unknown {
		return "", false
	}
	switch {
	case apiErrorSignalEquals(apiErr, codexWSConnectionLimitCode):
		return codexWSConnectionLimitCode, false
	case incremental && codexWSParameterUnsupported(apiErr, codexWSPreviousResponseParam):
		return "incremental_unsupported", true
	case incremental && isCodexWSChainStateMismatch(err):
		return "chain_state_mismatch", false
	default:
		return "", false
	}
}

func responsesHTTPSBaseToWSS(httpsBase string) (string, error) {
	parsed, err := url.Parse(httpsBase)
	if err != nil {
		return "", fmt.Errorf("parse responses URL: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", fmt.Errorf("expected http(s) responses URL, got scheme %q", parsed.Scheme)
	}
	return parsed.String(), nil
}

func newResponsesWebsocketDialer(proxyURL string, handshakeTimeout time.Duration) (*websocket.Dialer, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	if handshakeTimeout <= 0 {
		handshakeTimeout = codexWSHandshakeTimeout
	}
	d := &websocket.Dialer{
		HandshakeTimeout: handshakeTimeout,
	}
	switch {
	case proxyURL == "":
		d.Proxy = http.ProxyFromEnvironment
		return d, nil
	case proxyURL == "direct":
		d.Proxy = nil
		return d, nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("parse proxy URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		d.Proxy = http.ProxyURL(u)
		return d, nil
	case "socks5":
		host := u.Hostname()
		if host == "" {
			return nil, fmt.Errorf("socks5 proxy: missing host")
		}
		port := u.Port()
		if port == "" {
			port = "1080"
		}
		addr := net.JoinHostPort(host, port)
		base := &net.Dialer{}
		socksDialer, err := proxy.SOCKS5("tcp", addr, nil, base)
		if err != nil {
			return nil, fmt.Errorf("socks5 dialer: %w", err)
		}
		if cd, ok := socksDialer.(proxy.ContextDialer); ok {
			d.NetDialContext = cd.DialContext
		} else {
			d.NetDial = socksDialer.Dial
		}
		return d, nil
	default:
		return nil, fmt.Errorf("unsupported proxy scheme for websocket: %q", u.Scheme)
	}
}

func applyCodexWebSocketHeaders(h http.Header, provider *ProviderConfig, model, apiKey, sessionID string) {
	scheme := config.AuthSchemeBearer
	if provider != nil && !provider.isOpenAIOAuthKey(apiKey) {
		scheme = provider.AuthScheme()
	}
	applyProviderAuthHeader(h, scheme, apiKey)
	h.Set(headerOpenAIBeta, codexResponsesWebsocketsBeta)
	setProviderLLMUserAgent(h, provider, model)
	h.Set(headerOriginator, codexOriginator(provider, model))
	applyCodexSessionIdentity(h, sessionID)
	if provider != nil {
		if info := provider.oauthInfoForKey(apiKey); info != nil && info.AccountID != "" {
			h.Set("ChatGPT-Account-ID", info.AccountID)
		}
	}
}

func (r *ResponsesProvider) codexWSCloseConnUnlocked(reason string) bool {
	hadConn := r.codexWSConn != nil
	if hadConn {
		r.codexWSConn.close()
		r.codexWSConn = nil
		log.Debugf("responses codex ws: connection closed reason=%v", reason)
	}
	return hadConn
}

// resetCodexWebSocketChain closes the WebSocket and clears in-connection incremental state.
func (r *ResponsesProvider) resetCodexWebSocketChain(reason string) {
	r.codexWSMu.Lock()
	defer r.codexWSMu.Unlock()
	hadConn := r.codexWSCloseConnUnlocked(reason)
	hadPrevRespID := r.codexWSLastRespID != ""
	hadReqSig := r.codexWSLastReqSig != ""
	r.codexWSClearChainStateLocked()
	if hadConn || hadPrevRespID || hadReqSig {
		log.Debugf("responses codex ws: chain reset reason=%v had_conn=%v had_previous_response_id=%v had_request_signature=%v", reason, hadConn, hadPrevRespID, hadReqSig)
	}
}

// codexWSParseFailureReason normalizes transport and parse errors for the close frame reason.
func codexWSParseFailureReason(err error) string {
	if err == nil {
		return "parse_failed"
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr != nil {
		if apiErr.StatusCode > 0 {
			return fmt.Sprintf("api_error_%d", apiErr.StatusCode)
		}
		return "api_error"
	}
	if isTimeoutLikeError(err) {
		return "stream_timeout"
	}
	if errors.Is(err, errCodexWSInvalidEventJSON) {
		return "invalid_event_json"
	}
	return "parse_failed"
}

// codexWSProgressTracker keeps request-scoped transport progress in the same
// cumulative shape used by SSE paths:
// - Bytes starts with waiting_headers baseline (non-zero approximation).
// - Each subsequent WS event message contributes one event and its frame bytes.
type codexWSProgressTracker struct {
	bytes  int64
	events int64
}

func newCodexWSProgressTracker(headerBytes int64) codexWSProgressTracker {
	if headerBytes < 0 {
		headerBytes = 0
	}
	return codexWSProgressTracker{bytes: headerBytes}
}

func (p *codexWSProgressTracker) addMessageFrame(msg []byte) message.StreamProgressDelta {
	if p == nil {
		return message.StreamProgressDelta{}
	}
	// Keep parity with SSE accounting that includes per-line separator bytes.
	p.bytes += int64(len(msg) + 1)
	p.events++
	return message.StreamProgressDelta{Bytes: p.bytes, Events: p.events}
}

func codexWSBuildBaseline(fullInput []responsesInputItem, outputItems []responsesInputItem, includeItemIDs bool) ([]responsesInputItem, int, string) {
	if !includeItemIDs {
		outputItems = responsesInputItemsWithoutIDs(outputItems)
	}
	baseline := make([]responsesInputItem, 0, len(fullInput)+len(outputItems))
	baseline = append(baseline, fullInput...)
	baseline = append(baseline, outputItems...)
	return baseline, len(baseline), responsesInputSignature(baseline)
}

func responsesInputItemsWithoutIDs(items []responsesInputItem) []responsesInputItem {
	if len(items) == 0 {
		return nil
	}
	normalized := make([]responsesInputItem, 0, len(items))
	for _, item := range items {
		item.ID = ""
		if item.Type == "reasoning" && strings.TrimSpace(item.EncryptedContent) == "" {
			continue
		}
		normalized = append(normalized, item)
	}
	return normalized
}

func (r *ResponsesProvider) codexWSClearChainStateLocked() {
	r.codexWSLastKey = ""
	r.codexWSLastAPIURL = ""
	r.codexWSLastModel = ""
	r.codexWSLastSessionKey = ""
	r.codexWSLastRespID = ""
	r.codexWSLastInpLen = 0
	r.codexWSLastInpSig = ""
	r.codexWSLastReqSig = ""
}

func (r *ResponsesProvider) codexWSStoreChainStateLocked(apiKey, apiURL, model, sessionKey, reqSig string, baselineLen int, baselineSig, respID string) {
	r.codexWSLastKey = apiKey
	r.codexWSLastAPIURL = apiURL
	r.codexWSLastModel = model
	r.codexWSLastSessionKey = sessionKey
	r.codexWSLastRespID = respID
	r.codexWSLastInpLen = baselineLen
	r.codexWSLastInpSig = baselineSig
	r.codexWSLastReqSig = reqSig
}

func (r *ResponsesProvider) codexWSRouteIdentityMatchesLocked(apiKey, apiURL, model, sessionKey string) bool {
	return r.codexWSLastKey == apiKey && r.codexWSLastAPIURL == apiURL && r.codexWSLastModel == model && r.codexWSLastSessionKey == sessionKey
}

func (r *ResponsesProvider) codexWSCanUseIncrementalLocked(
	apiKey string,
	apiURL string,
	model string,
	sessionKey string,
	reqSig string,
	fullInput []responsesInputItem,
	allowEmptyDelta bool,
) (bool, int, string) {
	if r.codexWSConn == nil {
		return false, 0, "no_connection"
	}
	if r.codexWSLastRespID == "" {
		return false, 0, "no_previous_response_id"
	}
	if r.codexWSLastReqSig == "" {
		return false, 0, "no_previous_request_signature"
	}
	if !r.codexWSRouteIdentityMatchesLocked(apiKey, apiURL, model, sessionKey) {
		return false, 0, codexWSRouteIdentityChanged
	}
	if reqSig == "" || reqSig != r.codexWSLastReqSig {
		return false, 0, "request_signature_changed"
	}
	n := r.codexWSLastInpLen
	if n < 0 || len(fullInput) < n {
		return false, 0, "input_shortened"
	}
	if !allowEmptyDelta && len(fullInput) == n {
		return false, 0, "empty_delta_not_allowed"
	}
	if n == 0 {
		return true, 0, "ok"
	}
	pref := responsesInputPrefixSignature(fullInput, n)
	if pref == "" || pref != r.codexWSLastInpSig {
		return false, 0, "input_prefix_mismatch"
	}
	return true, n, "ok"
}

type codexWSOutput struct {
	items         []responsesInputItem
	chainConflict bool
}

func (r *ResponsesProvider) codexWSExecuteRequestLocked(
	ctx context.Context,
	apiKey string,
	model string,
	env responsesRequest,
	cb StreamCallback,
	collectDump bool,
	start time.Time,
	reusingConn bool,
	turnState *ResponsesTurnState,
	turnStateIdentity string,
	freeform bool,
) (*message.Response, codexWSOutput, error) {
	if err := executiongate.Check(ctx); err != nil {
		return nil, codexWSOutput{}, err
	}
	payload, err := jsonx.Marshal(env)
	if err != nil {
		return nil, codexWSOutput{}, fmt.Errorf("codex ws marshal: %w", err)
	}
	conn := r.codexWSConn
	if conn == nil || conn.closed() {
		return nil, codexWSOutput{}, errCodexWSNoConnection
	}
	if limit := conn.maxMessageBytes; limit > 0 && len(payload) > limit {
		return nil, codexWSOutput{}, fmt.Errorf("%w (%d bytes, limit %d)", errCodexWSMessageTooLarge, len(payload), limit)
	}
	dumpWriter := r.dumpWriter.Load()

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	if r.provider != nil {
		if d := r.provider.StreamTotalTimeout(); d > 0 {
			var totalCancel context.CancelFunc
			streamCtx, totalCancel = context.WithTimeoutCause(streamCtx, d, &StreamTotalTimeoutError{d})
			defer totalCancel()
		}
	}

	// Only emit "connecting" when establishing a new WebSocket; on a reused
	// connection the write is immediate — skip the misleading state.
	// Note: for the completeStreamCodexWebSocket path, "connecting" is emitted
	// before dial, so reusingConn should always be true for the real-request
	// call to avoid a duplicate.
	if cb != nil && !reusingConn {
		cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaConnecting}})
	}

	if env.PreviousResponseID != "" {
		diagnosticServerContextReuse(ctx)
	}
	prepareDiagnosticSubmission(ctx, "websocket")
	markRequestPrepared(ctx)
	lease, err := executiongate.Begin(ctx, executiongate.LLM)
	if err != nil {
		return nil, codexWSOutput{}, err
	}
	defer lease.Finish()
	if err := streamCtx.Err(); err != nil {
		return nil, codexWSOutput{}, websocketStreamContextError(streamCtx)
	}
	if conn.closed() {
		return nil, codexWSOutput{}, errCodexWSNoConnection
	}
	_ = conn.conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
	stopWriteOnCancel := context.AfterFunc(streamCtx, func() { _ = conn.conn.Close() })
	if collectDump {
		recordToolChoiceRequest(ctx, payload)
		log.Debugf("responses websocket request model=%v request_bytes=%v incremental=%v", model, len(payload), env.PreviousResponseID != "")
	}
	markRequestSent(ctx)
	writeErr := conn.conn.WriteMessage(websocket.TextMessage, payload)
	stopWriteOnCancel()
	if writeErr != nil {
		r.codexWSCloseConnUnlocked("write_failed")
		if streamCtx.Err() != nil {
			writeErr = websocketStreamContextError(streamCtx)
		}
		return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: fmt.Errorf("codex ws write: %w", writeErr)}
	}

	waitingHeaderBytes := responseHeaderBytes(&http.Response{Header: http.Header{"Upgrade": []string{"websocket"}}})
	if cb != nil {
		cb(message.StreamDelta{
			Type:   message.StreamDeltaStatus,
			Status: &message.StatusDelta{Type: message.StatusDeltaWaitingHeaders},
			Progress: &message.StreamProgressDelta{
				Bytes: waitingHeaderBytes,
			},
		})
	}

	resp, output, parseErr := r.codexWSReadResponseLocked(streamCtx, apiKey, cb, newCodexWSProgressTracker(waitingHeaderBytes), turnState, turnStateIdentity, freeform)
	streamCancel()

	if collectDump && dumpWriter != nil {
		go func() {
			dump := &LLMDump{
				Timestamp:   start.Format(time.RFC3339Nano),
				Provider:    "responses_ws",
				Model:       model,
				RequestBody: payload,
				Response:    DumpResponseFromResponse(resp),
				DurationMS:  time.Since(start).Milliseconds(),
			}
			if parseErr != nil {
				dump.Error = parseErr.Error()
			}
			if wErr := dumpWriter.Write(dump); wErr != nil {
				log.Warnf("failed to write LLM dump error=%v", wErr)
			}
		}()
	}

	if parseErr != nil {
		r.codexWSCloseConnUnlocked(codexWSParseFailureReason(parseErr))
		return nil, codexWSOutput{}, parseErr
	}
	return resp, output, nil
}

func (r *ResponsesProvider) codexWSReadResponseLocked(
	streamCtx context.Context,
	apiKey string,
	cb StreamCallback,
	progress codexWSProgressTracker,
	turnState *ResponsesTurnState,
	turnStateIdentity string,
	freeform bool,
) (*message.Response, codexWSOutput, error) {
	var (
		resp            message.Response
		textItems       responsesItemTexts
		toolCalls       = make(map[int]*responsesToolAccumulator)
		customItemToIdx = make(map[string]int) // custom tool item_id → index
		finalizedCalls  = make(map[string]bool)
		incompleteCalls = make(map[string]bool)
		truncated       bool
		output          codexWSOutput
		gotData         bool
		accepted        bool
	)

	// Codex WS streams do not reliably emit codex.rate_limits frames for long periods.
	// When we see continued activity but no usage events for a while, trigger a
	// best-effort /wham/usage poll so the UI can refresh.
	lastUsageEventAt := time.Now()
	var lastUsageProbeAt time.Time
	maybeWakeUsagePoll := func(now time.Time) {
		if r.provider == nil {
			return
		}
		const staleAfter = time.Minute
		if now.Sub(lastUsageEventAt) < staleAfter {
			return
		}
		if !lastUsageProbeAt.IsZero() && now.Sub(lastUsageProbeAt) < staleAfter {
			return
		}
		lastUsageProbeAt = now
		r.provider.WakeCodexRateLimitPolling()
	}

	flushContent := func() {
		joined, hasText := textItems.join()
		if !hasText {
			// Same no-wipe rule as the SSE parser: keep content backfilled
			// from terminal payloads that never passed through the delta
			// accumulator.
			return
		}
		resp.Content = joined
	}
	streamDiag := &responsesStreamDiagnostics{}
	for {
		select {
		case <-streamCtx.Done():
			return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: websocketStreamContextError(streamCtx)}
		default:
		}
		msg, err := r.codexWSReadMessageWithIdleTimeoutLocked(streamCtx)
		if err != nil {
			return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: fmt.Errorf("reading websocket stream: %w", err)}
		}
		if cb != nil {
			snap := progress.addMessageFrame(msg)
			cb(message.StreamDelta{Progress: &snap})
		}
		if !gotData {
			if cb != nil {
				cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaWaitingToken}})
			}
			gotData = true
		}
		// Reuse the envelope's event type instead of decoding it separately.
		eventType, eventData, err := parseResponsesEvent(msg, "", streamDiag)
		if err != nil {
			return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: fmt.Errorf("%w: %w", errCodexWSInvalidEventJSON, err)}
		}
		// Non-JSON frames never carried a type and were rejected before any
		// processing; keep rejecting them instead of treating them as events.
		if obj := bytes.TrimSpace(msg); len(obj) == 0 || obj[0] != '{' {
			return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: fmt.Errorf("%w: event is not a JSON object", errCodexWSInvalidEventJSON)}
		}
		now := time.Now()
		if eventType == "error" {
			if apiErr, errHdr := parseCodexWebSocketErrorJSON(msg); apiErr != nil {
				if len(errHdr) > 0 {
					if snap := ratelimit.ParseCodexHeaders(errHdr); snap != nil && r.provider != nil {
						snap.Provider = r.provider.Name()
						r.provider.UpdateKeySnapshot(apiKey, snap)
						lastUsageEventAt = now
						if cb != nil {
							cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
						}
					}
				}
				return nil, codexWSOutput{}, codexWSCreateError(apiErr, accepted)
			}
			apiErr, parseErr := parseResponsesProviderErrorEvent(eventType, eventData)
			if parseErr != nil {
				return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: fmt.Errorf("codex ws error event: %w", parseErr)}
			}
			apiErr.Origin = APIErrorOriginWebSocketEvent
			return nil, codexWSOutput{}, codexWSCreateError(apiErr, accepted)
		}
		if eventType == "codex.rate_limits" {
			snap := ratelimit.ParseCodexRateLimitWebSocketEvent(msg)
			providerName := ""
			if r.provider != nil {
				providerName = r.provider.Name()
			}
			if snap == nil {
				// Debug-only breadcrumbs: helps distinguish "server didn't send" vs
				// "client failed to parse" when rate-limit UI looks stale.
				log.Debugf("responses codex ws: rate_limits event ignored provider=%v key_id=%v payload_len=%v", providerName, keyLogID(apiKey), len(msg))
				continue
			}
			snap.Provider = providerName
			lastUsageEventAt = now
			if r.provider != nil {
				r.provider.UpdateKeySnapshot(apiKey, snap)
			}

			formatWindow := func(w *ratelimit.RateLimitWindow) string {
				if w == nil {
					return "-"
				}
				reset := "-"
				if !w.ResetsAt.IsZero() {
					reset = w.ResetsAt.UTC().Format(time.RFC3339)
				}
				return fmt.Sprintf("pct=%.2f window=%dm resets_at=%s", w.UsedPct, w.WindowMinutes, reset)
			}
			credits := "-"
			if snap.Credits != nil {
				credits = fmt.Sprintf("has=%v unlimited=%v balance=%q", snap.Credits.HasCredits, snap.Credits.Unlimited, snap.Credits.Balance)
			}
			log.Debugf("responses codex ws: rate_limits event provider=%v key_id=%v limit_id=%v plan=%v primary={%s} secondary={%s} credits={%s}", providerName, keyLogID(apiKey), snap.LimitID, snap.PlanType, formatWindow(snap.Primary), formatWindow(snap.Secondary), credits)

			if cb != nil {
				cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
			}
			continue
		}
		if strings.HasPrefix(eventType, "response.") &&
			eventType != "response.metadata" &&
			eventType != "response.failed" {
			accepted = true
		}
		state := responsesEventState{
			resp:              &resp,
			textItems:         &textItems,
			toolCalls:         toolCalls,
			customItemToIndex: customItemToIdx,
			finalizedCalls:    finalizedCalls,
			incompleteCalls:   incompleteCalls,
			truncated:         &truncated,
			outputItems:       &output.items,
			chainConflict:     &output.chainConflict,
			cb:                cb,
			turnState:         turnState,
			turnStateID:       turnStateIdentity,
			freeform:          freeform,
		}
		outResp, _, done, err := processResponsesEventPayload(state, eventType, eventData, flushContent)
		if err != nil {
			if apiErr, ok := errors.AsType[*APIError](err); ok {
				apiErr.Origin = APIErrorOriginWebSocketEvent
				return nil, codexWSOutput{}, codexWSCreateError(apiErr, accepted)
			}
			return nil, codexWSOutput{}, &codexWSOutcomeUnknownError{err: err}
		}
		if done {
			return outResp, output, nil
		}
		maybeWakeUsagePoll(now)
	}
}

func (r *ResponsesProvider) codexWSReadMessageWithIdleTimeoutLocked(streamCtx context.Context) ([]byte, error) {
	conn := r.codexWSConn
	if conn == nil {
		return nil, errCodexWSNoConnection
	}
	idleTimeout := codexWSIdleTimeout
	if r.provider != nil {
		if d := r.provider.StreamIdleTimeout(); d > 0 {
			idleTimeout = d
		}
	}
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()

	select {
	case <-streamCtx.Done():
		return nil, websocketStreamContextError(streamCtx)
	case <-timer.C:
		return nil, fmt.Errorf("idle timeout waiting for websocket message: no data from model for %s", idleTimeout)
	case frame, ok := <-conn.frames:
		if !ok {
			return nil, conn.readErr
		}
		return frame, nil
	}
}

// websocketStreamContextError reports a cancelled WebSocket stream as the
// timeout that caused it when one is recorded, so retry classification sees
// StreamTotalTimeoutError instead of an opaque context.Canceled.
func websocketStreamContextError(streamCtx context.Context) error {
	if timeout, ok := errors.AsType[*StreamTotalTimeoutError](context.Cause(streamCtx)); ok {
		return timeout
	}
	if err := streamCtx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

type codexWSCompleteOptions struct {
	SkipPrewarm bool
	// FullInput disables response chaining, including the use of a warmup as a baseline.
	FullInput         bool
	SessionKey        string // per-request prompt-cache identity (RequestTuning.SessionKey)
	TurnState         *ResponsesTurnState
	TurnStateIdentity string
}

// completeStreamCodexWebSocket streams a turn over an existing or new Codex WebSocket.
// The caller must not hold codexWSMu.
func (r *ResponsesProvider) completeStreamCodexWebSocket(
	ctx context.Context,
	httpsURL string,
	apiKey string,
	model string,
	req *responsesRequest,
	fullInput []responsesInputItem,
	cb StreamCallback,
	start time.Time,
	opts codexWSCompleteOptions,
) (*message.Response, bool, error) {
	r.codexWSMu.Lock()
	defer r.codexWSMu.Unlock()
	if err := executiongate.Check(ctx); err != nil {
		return nil, false, err
	}

	wsURL, err := responsesHTTPSBaseToWSS(httpsURL)
	if err != nil {
		return nil, false, err
	}
	var handshakeTimeout time.Duration
	if r.provider != nil {
		handshakeTimeout = r.provider.WebSocketHandshakeTimeout()
	}
	dialer, err := newResponsesWebsocketDialer(r.dialProxyURL, handshakeTimeout)
	if err != nil {
		return nil, false, err
	}

	// The handshake identity belongs to the connection, even when the next
	// request sends a full input instead of extending the incremental chain.
	sessionKey := strings.TrimSpace(opts.SessionKey)
	route := codexWSModelRoute{apiURL: httpsURL, model: model}
	_, incrementalUnsupported := r.codexWSNoIncremental[route]
	fullOnly := opts.FullInput || incrementalUnsupported
	if r.codexWSConn != nil && !r.codexWSRouteIdentityMatchesLocked(apiKey, httpsURL, model, sessionKey) {
		r.codexWSCloseConnUnlocked(codexWSRouteIdentityChanged)
		r.codexWSClearChainStateLocked()
	}

	var reqSig string
	if !fullOnly {
		reqSig = responsesRequestSignature(req)
	}
	freeform := shouldEmitFreeformApplyPatch(r.provider, model)

	// dial opens the connection for this request. "connecting" is emitted before
	// the potentially slow dial (DNS + TCP + TLS + WS upgrade) so the TUI
	// transitions from "Switching key" immediately, rather than staying on that
	// status for the entire dial + prewarm duration. After this point the
	// connection is considered established, so the real-request call below
	// passes reusingConn=true to avoid a duplicate.
	dial := func() error {
		if cb != nil {
			cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaConnecting}})
		}
		hdr := http.Header{}
		applyCodexWebSocketHeaders(hdr, r.provider, model, apiKey, sessionKey)
		applyResponsesTurnStateHeader(hdr, opts.TurnState, opts.TurnStateIdentity)
		dialLease, admissionErr := executiongate.Begin(ctx, executiongate.LLM)
		if admissionErr != nil {
			return admissionErr
		}
		conn, httpResp, dialErr := dialer.DialContext(ctx, wsURL, hdr)
		dialLease.Finish()
		if httpResp != nil && httpResp.Body != nil {
			defer httpResp.Body.Close()
		}
		if httpResp != nil {
			captureResponsesTurnState(opts.TurnState, httpResp.Header, opts.TurnStateIdentity)
		}
		if dialErr != nil {
			if httpResp != nil && httpResp.StatusCode >= 400 {
				body, readErr := readHTTPErrorResponseBody(httpResp)
				apiErr := parseOpenAIHTTPErrorFromBytes(httpResp.StatusCode, httpResp.Header, body)
				if readErr != nil {
					return httpErrorResponseReadFailure("Responses WebSocket handshake", httpResp.StatusCode, apiErr, readErr)
				}
				return apiErr
			}
			return fmt.Errorf("codex ws dial: %w", dialErr)
		}
		if r.provider != nil && httpResp != nil {
			if snap := ratelimit.ParseCodexHeaders(httpResp.Header); snap != nil {
				snap.Provider = r.provider.Name()
				r.provider.UpdateKeySnapshot(apiKey, snap)
				if cb != nil {
					cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
				}
			}
		}
		var maxMessageBytes int
		if httpResp != nil {
			if limit, err := strconv.Atoi(strings.TrimSpace(httpResp.Header.Get(codexWSMaxMessageBytesHeader))); err == nil {
				maxMessageBytes = limit
			}
		}
		r.codexWSConn = newCodexWSConnection(conn, maxMessageBytes)
		r.codexWSStoreChainStateLocked(apiKey, httpsURL, model, sessionKey, "", 0, "", "")
		return nil
	}

	advanceChain := func(resp *message.Response, output codexWSOutput) {
		if fullOnly || output.chainConflict || resp.ProviderResponseID == "" {
			r.codexWSStoreChainStateLocked(apiKey, httpsURL, model, sessionKey, "", 0, "", "")
			return
		}
		_, baselineLen, baselineSig := codexWSBuildBaseline(fullInput, output.items, req.Store)
		r.codexWSStoreChainStateLocked(apiKey, httpsURL, model, sessionKey, reqSig, baselineLen, baselineSig, resp.ProviderResponseID)
		log.Debugf("responses codex ws baseline updated model=%v baseline_len=%v output_items=%v request_signature_set=%v", model, baselineLen, len(output.items), reqSig != "")
	}

	for retried := false; ; retried = true {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if r.codexWSConn != nil && r.codexWSConn.closed() {
			r.codexWSCloseConnUnlocked("peer_closed")
		}
		env := *req
		env.Type = codexWSCreateEvent
		env.Input = fullInput
		env.Stream = true
		if r.codexWSConn == nil {
			r.codexWSClearChainStateLocked()
			if err := dial(); err != nil {
				return nil, false, err
			}
			if !fullOnly && !opts.SkipPrewarm && !retried {
				warmup := env
				warmup.Generate = new(false)
				resp, output, err := r.codexWSExecuteRequestLocked(withoutRequestDiagnostics(ctx), apiKey, model, warmup, nil, false, start, false, opts.TurnState, opts.TurnStateIdentity, freeform)
				if err == nil {
					advanceChain(resp, output)
				} else if !errors.Is(err, errCodexWSMessageTooLarge) {
					reason, _ := codexWSRecovery(err, false)
					// The warmup disables generation; the real request has not
					// been submitted and cannot be duplicated by this recovery.
					if _, unknown := errors.AsType[*codexWSOutcomeUnknownError](err); unknown && ctx.Err() == nil {
						reason = "prewarm_outcome_unknown"
					}
					if apiErr, ok := errors.AsType[*APIError](err); ok && !IsTerminalResponsesWebSocketError(err) &&
						codexWSParameterUnsupported(apiErr, codexWSGenerateParam) {
						reason = "prewarm_unsupported"
					}
					if reason != "" {
						r.codexWSCloseConnUnlocked(reason)
						continue
					}
					return nil, false, &codexWSSessionError{err: err}
				}
			}
		}

		incremental, prefix, reason := false, 0, "full_input_only"
		if !fullOnly && !retried {
			incremental, prefix, reason = r.codexWSCanUseIncrementalLocked(apiKey, httpsURL, model, sessionKey, reqSig, fullInput, true)
		}
		if incremental {
			env.Input = fullInput[prefix:]
			env.PreviousResponseID = r.codexWSLastRespID
		}
		log.Debugf("responses websocket incremental decision used=%v reason=%v wire_items=%v full_items=%v model=%v", incremental, reason, len(env.Input), len(fullInput), model)
		resp, output, reqErr := r.codexWSExecuteRequestLocked(ctx, apiKey, model, env, cb, true, start, true, opts.TurnState, opts.TurnStateIdentity, freeform)
		if reqErr == nil {
			advanceChain(resp, output)
			return resp, incremental, nil
		}
		finishDiagnosticAttempt(ctx, nil, reqErr, "")
		if errors.Is(reqErr, errCodexWSMessageTooLarge) {
			r.codexWSCloseConnUnlocked("message_too_large")
			r.codexWSClearChainStateLocked()
			return nil, incremental, reqErr
		}
		recovery, unsupported := codexWSRecovery(reqErr, incremental)
		if unsupported {
			if r.codexWSNoIncremental == nil {
				r.codexWSNoIncremental = make(map[codexWSModelRoute]struct{})
			}
			r.codexWSNoIncremental[route] = struct{}{}
			fullOnly = true
		}
		if recovery != "" {
			if !retried && ctx.Err() == nil {
				log.Debugf("responses websocket retrying with full input reason=%v model=%v", recovery, model)
				r.codexWSCloseConnUnlocked(recovery)
				restartResponseTiming(ctx)
				continue
			}
			reqErr = &codexWSRecoveryExhaustedError{err: reqErr}
		}
		return nil, incremental, &codexWSSessionError{err: reqErr}
	}
}
