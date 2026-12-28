// Package notify implements the runtime-local script notification channel.
// It deliberately has no dependency on agent or tools so the wire protocol and
// bearer capability lifecycle can be shared by the CLI and the local runtime.
package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/jsonx"
)

const (
	EndpointEnv = "CHORD_NOTIFY_ENDPOINT"
	TokenEnv    = "CHORD_NOTIFY_TOKEN"

	ProtocolVersion = 1
	RequestType     = "script_notification"
	AckType         = "script_notification_ack"
	BinaryEnv       = "CHORD_BIN"

	MaxFrameBytes                  = 32 * 1024
	MaxSummaryBytes                = 4 * 1024
	MaxEventIDBytes                = 128
	MaxPathBytes                   = 4 * 1024
	MaxTokenBytes                  = 256
	MaxAckErrorBytes               = 1024
	readWriteDeadline              = 2 * time.Second
	requestDeadline                = 3 * time.Second
	maxConcurrentCalls             = 32
	maxInFlightPerCapability       = 4
	maxRequestsPerSec              = 128
	maxRequestsPerCapabilityPerSec = 16
	acceptRetryMinDelay            = 5 * time.Millisecond
	acceptRetryMaxDelay            = time.Second

	// ExitOutcomeUnknown is the `chord notify` exit status when the event may
	// or may not have been delivered (EX_TEMPFAIL). A rejected event exits 1.
	ExitOutcomeUnknown = 75
)

// Acknowledgement statuses. "unknown" means the receiver could not confirm
// whether the event was persisted; the client reports it as SendUnknown.
const (
	ackStatusAccepted = "accepted"
	ackStatusError    = "error"
	ackStatusUnknown  = "unknown"
)

// ErrOutcomeUnknown marks a Handler error whose persistence outcome is not
// known: the event may already be durable. The receiver acknowledges such an
// error as "unknown"; every other Handler error is a definite rejection.
var ErrOutcomeUnknown = errors.New("script notification outcome is unknown")

// clientAckDeadline bounds how long Send waits for the acknowledgement. It
// exceeds the receiver's own read, handling, and write budget, so a receiver
// that finishes in time is never reported as an unknown outcome.
const clientAckDeadline = requestDeadline + 2*readWriteDeadline

type Kind string

const (
	KindNotice         Kind = "notice"
	KindNeedsAttention Kind = "needs_attention"
	KindBlocked        Kind = "blocked"
)

// Request is the typed version 1 notification payload. The CLI only exposes
// these fields; the receiver obtains its target from the bearer capability.
type Request struct {
	Version int    `json:"version"`
	Type    string `json:"type"`
	EventID string `json:"event_id"`
	Kind    Kind   `json:"kind"`
	Summary string `json:"summary"`
	Path    string `json:"path,omitempty"`
}

func (r Request) withDefaults() Request {
	if r.Version == 0 {
		r.Version = ProtocolVersion
	}
	if strings.TrimSpace(r.Type) == "" {
		r.Type = RequestType
	}
	return r
}

// Validate checks the protocol and all request bounds. Bounds use bytes so a
// multi-byte summary cannot exceed the frame budget through character count.
func (r Request) Validate() error {
	if r.Version != ProtocolVersion {
		return fmt.Errorf("unsupported notify protocol version %d", r.Version)
	}
	if r.Type != RequestType {
		return fmt.Errorf("invalid notify request type %q", r.Type)
	}
	if strings.TrimSpace(r.EventID) == "" {
		return errors.New("event_id is required")
	}
	if len([]byte(r.EventID)) > MaxEventIDBytes {
		return fmt.Errorf("event_id exceeds %d bytes", MaxEventIDBytes)
	}
	switch r.Kind {
	case KindNotice, KindNeedsAttention, KindBlocked:
	default:
		return fmt.Errorf("invalid notify kind %q", r.Kind)
	}
	if strings.TrimSpace(r.Summary) == "" {
		return errors.New("summary is required")
	}
	if len([]byte(r.Summary)) > MaxSummaryBytes {
		return fmt.Errorf("summary exceeds %d bytes", MaxSummaryBytes)
	}
	if len([]byte(r.Path)) > MaxPathBytes {
		return fmt.Errorf("path exceeds %d bytes", MaxPathBytes)
	}
	return nil
}

type wireRequest struct {
	Request
	Token string `json:"token"`
}

type wireAck struct {
	Version   int    `json:"version"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Duplicate bool   `json:"duplicate,omitzero"`
	Error     string `json:"error,omitempty"`
}

// CapabilityBinding is the immutable task-attempt target attached to one job
// capability. Session identity is retained for MainAgent validation and
// revocation; the receiver does not consult a separate session epoch source.
type CapabilityBinding struct {
	RuntimeID    string
	SessionDir   string
	SessionEpoch uint64
	OwnerID      string
	TaskID       string
	Attempt      uint64
	SourceJob    string
}

type Capability struct {
	Endpoint string
	Token    string
	Binding  CapabilityBinding
}

type DeliveryResult struct {
	Duplicate bool
}

type SendOutcome uint8

const (
	SendRejected SendOutcome = iota + 1
	SendUnknown
)

type SendError struct {
	Outcome SendOutcome
	Err     error
}

func (e *SendError) Error() string {
	if e == nil || e.Err == nil {
		return "script notification failed"
	}
	if e.Outcome == SendUnknown {
		return fmt.Sprintf("%v; the event may have been delivered, retry with the same event_id", e.Err)
	}
	return e.Err.Error()
}

func (e *SendError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func IsOutcomeUnknown(err error) bool {
	sendErr, ok := errors.AsType[*SendError](err)
	return ok && sendErr.Outcome == SendUnknown
}

type Handler func(context.Context, CapabilityBinding, Request) (DeliveryResult, error)

// Issuer is the small interface JobRegistry needs to issue and revoke a
// per-job bearer capability. Receiver implements it directly.
type Issuer interface {
	Issue(CapabilityBinding) (Capability, error)
	Revoke(Capability)
}

type SessionRevoker interface {
	RevokeSession(sessionDir string, sessionEpoch uint64)
}

type ReceiverOptions struct {
	RuntimeID                      string
	Handler                        Handler
	ReadDeadline                   time.Duration
	WriteDeadline                  time.Duration
	RequestDeadline                time.Duration
	MaxConcurrent                  int
	MaxInFlightPerCapability       int
	MaxRequestsPerCapabilityPerSec int
	MaxRequestsSec                 int
}

type Receiver struct {
	listener                                     net.Listener
	endpoint                                     string
	runtimeID                                    string
	handler                                      Handler
	readDeadline, writeDeadline, requestDeadline time.Duration
	maxRequestsPerCapabilitySec                  int
	maxRequestsSec                               int
	sem                                          chan struct{}
	ctx                                          context.Context
	cancel                                       context.CancelFunc
	done                                         chan struct{}
	handlers                                     sync.WaitGroup

	mu              sync.Mutex
	capabilities    map[string]CapabilityBinding
	connections     map[net.Conn]struct{}
	capabilityRates map[string]rateWindow
	inFlight        map[string]int
	maxInFlight     int
	closed          bool
	rateStart       time.Time
	rateCount       int
}

type rateWindow struct {
	start time.Time
	count int
}

func NewReceiver(parent context.Context, options ReceiverOptions) (*Receiver, error) {
	if parent == nil {
		parent = context.Background()
	}
	if options.Handler == nil {
		return nil, errors.New("notify receiver requires a handler")
	}
	if strings.TrimSpace(options.RuntimeID) == "" {
		return nil, errors.New("notify receiver requires a runtime id")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for script notifications: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	readDeadline := options.ReadDeadline
	if readDeadline <= 0 {
		readDeadline = readWriteDeadline
	}
	writeDeadline := options.WriteDeadline
	if writeDeadline <= 0 {
		writeDeadline = readWriteDeadline
	}
	requestDeadlineValue := options.RequestDeadline
	if requestDeadlineValue <= 0 {
		requestDeadlineValue = requestDeadline
	}
	maxConcurrent := options.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = maxConcurrentCalls
	}
	maxPerSecond := options.MaxRequestsSec
	if maxPerSecond <= 0 {
		maxPerSecond = maxRequestsPerSec
	}
	maxPerCapability := options.MaxRequestsPerCapabilityPerSec
	if maxPerCapability <= 0 {
		maxPerCapability = maxRequestsPerCapabilityPerSec
	}
	maxInFlight := options.MaxInFlightPerCapability
	if maxInFlight <= 0 {
		maxInFlight = maxInFlightPerCapability
	}
	r := &Receiver{
		listener:                    listener,
		endpoint:                    listener.Addr().String(),
		runtimeID:                   strings.TrimSpace(options.RuntimeID),
		handler:                     options.Handler,
		readDeadline:                readDeadline,
		writeDeadline:               writeDeadline,
		requestDeadline:             requestDeadlineValue,
		maxRequestsPerCapabilitySec: maxPerCapability,
		maxRequestsSec:              maxPerSecond,
		sem:                         make(chan struct{}, maxConcurrent),
		ctx:                         ctx,
		cancel:                      cancel,
		done:                        make(chan struct{}),
		capabilities:                make(map[string]CapabilityBinding),
		connections:                 make(map[net.Conn]struct{}),
		capabilityRates:             make(map[string]rateWindow),
		inFlight:                    make(map[string]int),
		maxInFlight:                 maxInFlight,
	}
	go r.acceptLoop()
	go func() {
		<-ctx.Done()
		_ = r.Close()
	}()
	return r, nil
}

func (r *Receiver) Endpoint() string {
	if r == nil {
		return ""
	}
	return r.endpoint
}

func (r *Receiver) Issue(binding CapabilityBinding) (Capability, error) {
	if r == nil {
		return Capability{}, errors.New("notify receiver is nil")
	}
	binding.RuntimeID = strings.TrimSpace(binding.RuntimeID)
	if binding.RuntimeID != r.runtimeID {
		return Capability{}, errors.New("notify capability runtime mismatch")
	}
	if strings.TrimSpace(binding.SourceJob) == "" {
		return Capability{}, errors.New("notify capability source job is required")
	}
	if strings.TrimSpace(binding.OwnerID) == "" {
		return Capability{}, errors.New("notify capability owner is required")
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return Capability{}, fmt.Errorf("generate notify capability: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Capability{}, errors.New("notify receiver is closed")
	}
	r.capabilities[token] = binding
	return Capability{Endpoint: r.endpoint, Token: token, Binding: binding}, nil
}

func (r *Receiver) Revoke(capability Capability) {
	if r == nil || capability.Token == "" {
		return
	}
	r.mu.Lock()
	delete(r.capabilities, capability.Token)
	delete(r.capabilityRates, capability.Token)
	r.mu.Unlock()
}

func (r *Receiver) RevokeSession(sessionDir string, sessionEpoch uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	for token, binding := range r.capabilities {
		if binding.SessionDir == sessionDir && binding.SessionEpoch == sessionEpoch {
			delete(r.capabilities, token)
			delete(r.capabilityRates, token)
		}
	}
	r.mu.Unlock()
}

func (r *Receiver) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		<-r.done
		r.handlers.Wait()
		return nil
	}
	r.closed = true
	clear(r.capabilities)
	clear(r.capabilityRates)
	listener := r.listener
	connections := make([]net.Conn, 0, len(r.connections))
	for conn := range r.connections {
		connections = append(connections, conn)
	}
	r.mu.Unlock()
	r.cancel()
	_ = listener.Close()
	for _, conn := range connections {
		_ = conn.Close()
	}
	<-r.done
	r.handlers.Wait()
	return nil
}

func (r *Receiver) acceptLoop() {
	defer close(r.done)
	var retryDelay time.Duration
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			select {
			case <-r.ctx.Done():
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				r.markClosed()
				log.Warnf("script notification listener closed unexpectedly error=%v", err)
				return
			}
			// Accept failures such as EMFILE clear up when connections close;
			// back off instead of spinning, and keep serving afterwards.
			retryDelay = min(max(2*retryDelay, acceptRetryMinDelay), acceptRetryMaxDelay)
			log.Warnf("script notification accept failed, retrying delay=%v error=%v", retryDelay, err)
			select {
			case <-time.After(retryDelay):
				continue
			case <-r.ctx.Done():
				return
			}
		}
		retryDelay = 0
		select {
		case r.sem <- struct{}{}:
		case <-r.ctx.Done():
			_ = conn.Close()
			return
		default:
			_ = conn.Close()
			continue
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			<-r.sem
			_ = conn.Close()
			return
		}
		r.handlers.Add(1)
		r.connections[conn] = struct{}{}
		r.mu.Unlock()
		go func() {
			defer func() {
				r.mu.Lock()
				delete(r.connections, conn)
				r.mu.Unlock()
				<-r.sem
				_ = conn.Close()
				r.handlers.Done()
			}()
			r.handleConnection(conn)
		}()
	}
}

// markClosed stops issuing capabilities after the listener died on its own, so
// a new job fails to start instead of receiving an endpoint nobody serves.
func (r *Receiver) markClosed() {
	r.mu.Lock()
	r.closed = true
	clear(r.capabilities)
	clear(r.capabilityRates)
	r.mu.Unlock()
}

func (r *Receiver) handleConnection(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(r.readDeadline))
	frame, err := readFrame(conn)
	if err != nil {
		return
	}
	var wire wireRequest
	if err := decodeStrict(frame, &wire); err != nil {
		r.reject(conn, err.Error())
		return
	}
	request := wire.Request
	if err := request.Validate(); err != nil {
		r.reject(conn, err.Error())
		return
	}
	if len(wire.Token) == 0 || len([]byte(wire.Token)) > MaxTokenBytes {
		r.reject(conn, "notify capability token is required")
		return
	}
	binding, ok := r.lookupCapability(wire.Token)
	if !ok {
		r.reject(conn, "notify capability is invalid or revoked")
		return
	}
	release, ok := r.admitRequest(wire.Token)
	if !ok {
		r.reject(conn, "notify rate limit exceeded")
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.ctx, r.requestDeadline)
	defer cancel()
	result, err := r.handler(ctx, binding, request)
	if err != nil {
		status := ackStatusError
		if errors.Is(err, ErrOutcomeUnknown) {
			status = ackStatusUnknown
		}
		log.Debugf("script notification not accepted source_job=%v event_id=%v status=%v error=%v", binding.SourceJob, request.EventID, status, err)
		r.writeAck(conn, wireAck{Status: status, Error: trimAckError(err.Error())})
		return
	}
	r.writeAck(conn, wireAck{Status: ackStatusAccepted, Duplicate: result.Duplicate})
}

func (r *Receiver) reject(conn net.Conn, reason string) {
	log.Debugf("script notification rejected reason=%v", reason)
	r.writeAck(conn, wireAck{Status: ackStatusError, Error: reason})
}

func (r *Receiver) lookupCapability(token string) (CapabilityBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for stored, binding := range r.capabilities {
		if len(stored) == len(token) && subtle.ConstantTimeCompare([]byte(stored), []byte(token)) == 1 {
			return binding, true
		}
	}
	return CapabilityBinding{}, false
}

// admitRequest applies the per-capability in-flight cap and the per-capability
// and global rate windows. One job therefore cannot hold every connection slot
// or exhaust the global budget for others. The returned release must run when
// the request finishes.
func (r *Receiver) admitRequest(token string) (func(), bool) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight[token] >= r.maxInFlight {
		return nil, false
	}
	perCapability := r.capabilityRates[token]
	if perCapability.start.IsZero() || now.Sub(perCapability.start) >= time.Second {
		perCapability = rateWindow{start: now}
	}
	if perCapability.count >= r.maxRequestsPerCapabilitySec {
		return nil, false
	}
	if r.rateStart.IsZero() || now.Sub(r.rateStart) >= time.Second {
		r.rateStart = now
		r.rateCount = 0
	}
	if r.rateCount >= r.maxRequestsSec {
		return nil, false
	}
	r.rateCount++
	perCapability.count++
	r.capabilityRates[token] = perCapability
	r.inFlight[token]++
	return func() {
		r.mu.Lock()
		if r.inFlight[token] <= 1 {
			delete(r.inFlight, token)
		} else {
			r.inFlight[token]--
		}
		r.mu.Unlock()
	}, true
}

func (r *Receiver) writeAck(conn net.Conn, ack wireAck) {
	if ack.Version == 0 {
		ack.Version = ProtocolVersion
	}
	if ack.Type == "" {
		ack.Type = AckType
	}
	ack.Error = trimAckError(ack.Error)
	data, err := jsonx.Marshal(ack)
	if err != nil || len(data) > MaxFrameBytes {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(r.writeDeadline))
	_ = writeFrame(conn, data)
}

func trimAckError(text string) string {
	if len([]byte(text)) <= MaxAckErrorBytes {
		return text
	}
	return string([]byte(text)[:MaxAckErrorBytes])
}

// SendFromEnv sends one request using the capability environment inherited by
// a Chord-owned Shell job.
func SendFromEnv(ctx context.Context, request Request) error {
	return Send(ctx, os.Getenv(EndpointEnv), os.Getenv(TokenEnv), request)
}

func Send(ctx context.Context, endpoint, token string, request Request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return fmt.Errorf("%s is not set", EndpointEnv)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("%s is not set", TokenEnv)
	}
	request = request.withDefaults()
	if err := request.Validate(); err != nil {
		return err
	}
	wire := wireRequest{Request: request, Token: token}
	data, err := jsonx.Marshal(wire)
	if err != nil {
		return fmt.Errorf("encode notify request: %w", err)
	}
	if len(data) > MaxFrameBytes {
		return fmt.Errorf("notify request frame exceeds %d bytes", MaxFrameBytes)
	}
	if err := requireLoopbackEndpoint(endpoint); err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: readWriteDeadline}
	conn, err := dialer.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return fmt.Errorf("connect to notify receiver: %w", err)
	}
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(readWriteDeadline))
	if err := writeFrame(conn, data); err != nil {
		return &SendError{Outcome: SendUnknown, Err: fmt.Errorf("send notify request: %w", err)}
	}
	_ = conn.SetReadDeadline(time.Now().Add(clientAckDeadline))
	ackFrame, err := readFrame(conn)
	if err != nil {
		return &SendError{Outcome: SendUnknown, Err: fmt.Errorf("read notify acknowledgement: %w", err)}
	}
	var ack wireAck
	if err := decodeStrict(ackFrame, &ack); err != nil {
		return &SendError{Outcome: SendUnknown, Err: fmt.Errorf("decode notify acknowledgement: %w", err)}
	}
	if ack.Version != ProtocolVersion || ack.Type != AckType {
		return &SendError{Outcome: SendUnknown, Err: errors.New("invalid notify acknowledgement")}
	}
	switch ack.Status {
	case ackStatusAccepted:
		return nil
	case ackStatusUnknown:
		if ack.Error == "" {
			ack.Error = "notify receiver did not confirm the result"
		}
		return &SendError{Outcome: SendUnknown, Err: errors.New(ack.Error)}
	case ackStatusError:
		if ack.Error == "" {
			ack.Error = "notify request rejected"
		}
		return &SendError{Outcome: SendRejected, Err: errors.New(ack.Error)}
	}
	detail := strings.TrimSpace(ack.Error)
	if detail == "" {
		detail = "notify receiver returned an invalid acknowledgement status"
	}
	return &SendError{Outcome: SendUnknown, Err: errors.New(detail)}
}

// requireLoopbackEndpoint keeps the bearer token on this machine even when the
// endpoint variable is overridden by mistake.
func requireLoopbackEndpoint(endpoint string) error {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", EndpointEnv, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s must be a loopback address, got %q", EndpointEnv, host)
	}
	return nil
}

func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid JSON frame: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("JSON frame contains multiple values")
		}
		return fmt.Errorf("invalid trailing JSON: %w", err)
	}
	return nil
}

func readFrame(reader io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > MaxFrameBytes {
		return nil, fmt.Errorf("invalid notify frame length %d", length)
	}
	data := make([]byte, int(length))
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, err
	}
	return data, nil
}

func writeFrame(writer io.Writer, data []byte) error {
	if len(data) == 0 || len(data) > MaxFrameBytes {
		return fmt.Errorf("invalid notify frame length %d", len(data))
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	if _, err := writer.Write(header[:]); err != nil {
		return err
	}
	if _, err := writer.Write(data); err != nil {
		return err
	}
	return nil
}
