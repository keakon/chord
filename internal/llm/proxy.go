package llm

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/keakon/golog/log"

	"golang.org/x/net/proxy"

	"github.com/keakon/chord/internal/executiongate"
)

const (
	defaultHTTPDialTimeout           = 15 * time.Second
	defaultHTTPTLSHandshakeTimeout   = 10 * time.Second
	defaultHTTPResponseHeaderTimeout = 25 * time.Second
	noResponseHeaderTimeout          = -1
)

// NewHTTPClientWithProxyAndHeaderTimeout creates an *http.Client with proxy support,
// caller-controlled total timeout, and caller-controlled response header timeout.
// Connection-establishment timeout semantics remain unchanged.
func NewHTTPClientWithProxyAndHeaderTimeout(proxyURL string, totalTimeout, responseHeaderTimeout time.Duration) (*http.Client, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   defaultHTTPDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: responseHeaderTimeout,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   defaultHTTPTLSHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
	}

	if proxyURL != "" {
		if proxyURL == "direct" {
			transport.Proxy = nil
		} else {
			parsed, err := url.Parse(proxyURL)
			if err != nil {
				return nil, fmt.Errorf("parse proxy URL %q: %w", proxyURL, err)
			}
			scheme := strings.ToLower(parsed.Scheme)
			switch scheme {
			case "http", "https":
				transport.Proxy = http.ProxyURL(parsed)
			case "socks5":
				dialer, err := proxy.FromURL(parsed, proxy.Direct)
				if err != nil {
					return nil, fmt.Errorf("create SOCKS5 dialer from %q: %w", proxyURL, err)
				}
				contextDialer, ok := dialer.(proxy.ContextDialer)
				if !ok {
					return nil, fmt.Errorf("SOCKS5 dialer from %q does not support context", proxyURL)
				}
				transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					return dialSOCKS5WithTimeout(ctx, contextDialer, network, addr, defaultHTTPDialTimeout)
				}
			default:
				return nil, fmt.Errorf("unsupported proxy scheme %q", scheme)
			}
			log.Infof("LLM HTTP client using proxy scheme=%v", scheme)
		}
	}

	return &http.Client{Timeout: totalTimeout, Transport: transport}, nil
}

func dialSOCKS5WithTimeout(ctx context.Context, dialer proxy.ContextDialer, network, addr string, timeout time.Duration) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dialer.DialContext(dialCtx, network, addr)
}

func NewHTTPClientWithProxy(proxyURL string, totalTimeout time.Duration) (*http.Client, error) {
	return NewHTTPClientWithProxyAndHeaderTimeout(proxyURL, totalTimeout, defaultHTTPResponseHeaderTimeout)
}

func newModelHTTPClientWithProxy(proxyURL string) (*http.Client, error) {
	// Header deadlines are applied by doRequestUntilHeaders so each request
	// can choose the streaming default or disable that cap for whole-response
	// JSON requests without creating a second transport.
	return NewHTTPClientWithProxyAndHeaderTimeout(proxyURL, 0, 0)
}

func providerResponseHeaderTimeout(provider *ProviderConfig) time.Duration {
	if provider == nil {
		return 0
	}
	return provider.ResponseHeaderTimeout()
}

// doRequestUntilHeaders bounds all work before response headers arrive,
// including connection setup and writing the request body. The watchdog is
// stopped once Do returns so long-lived streaming response bodies remain valid.
func doRequestUntilHeaders(client *http.Client, req *http.Request, timeout time.Duration) (*http.Response, error) {
	prepareDiagnosticSubmission(req.Context(), "http")
	markRequestPrepared(req.Context())
	lease, err := executiongate.Begin(req.Context(), executiongate.LLM)
	if err != nil {
		return nil, err
	}
	// Redirects can issue a second model request without a new admission.
	requestClient := *client
	requestClient.Transport = nonReplayTransport{next: client.Transport}
	requestClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if client.CheckRedirect != nil {
			if err := client.CheckRedirect(req, via); err != nil {
				return err
			}
		}
		return &RequestRedirectError{}
	}
	markRequestSent(req.Context())
	headerTimeoutEnabled := timeout != noResponseHeaderTimeout
	if timeout <= 0 && headerTimeoutEnabled {
		timeout = defaultHTTPResponseHeaderTimeout
	}

	requestCtx, cancel := context.WithCancel(req.Context())
	request := req.Clone(requestCtx)

	var mu sync.Mutex
	done := false
	timedOut := false
	var timer *time.Timer
	if headerTimeoutEnabled {
		timer = time.AfterFunc(timeout, func() {
			mu.Lock()
			if !done {
				timedOut = true
				cancel()
			}
			mu.Unlock()
		})
	}

	resp, err := requestClient.Do(request)
	mu.Lock()
	done = true
	if timer != nil {
		timer.Stop()
	}
	requestTimedOut := timedOut
	mu.Unlock()

	if requestTimedOut {
		lease.Finish()
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancel()
		return nil, &preResponseTimeoutError{timeout: timeout}
	}
	if err != nil {
		lease.Finish()
		cancel()
		return nil, err
	}

	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel, lease: lease}
	return resp, nil
}

// nonReplayTransport prevents net/http from replaying a model POST internally
// on a reused connection. Client retries re-enter session admission explicitly.
type nonReplayTransport struct{ next http.RoundTripper }

func (t nonReplayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	request := req.Clone(req.Context())
	request.GetBody = nil
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(request)
}

// RequestRedirectError requires configuring the destination explicitly rather
// than submitting a second model request without a fresh request boundary.
type RequestRedirectError struct{}

func (*RequestRedirectError) Error() string {
	return "model request redirect refused: configure the destination endpoint explicitly"
}

type preResponseTimeoutError struct {
	timeout time.Duration
}

func (e *preResponseTimeoutError) Error() string {
	return fmt.Sprintf("request timed out before response headers after %s", e.timeout)
}

func (e *preResponseTimeoutError) Unwrap() error { return context.DeadlineExceeded }
func (e *preResponseTimeoutError) Timeout() bool { return true }

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	lease  *executiongate.Lease
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	b.lease.Finish()
	return err
}

// ProxyScheme returns the scheme of proxyURL ("http", "https", "socks5") or "" if none.
// Used for request-level logging to confirm the client is using a proxy.
func ProxyScheme(proxyURL string) string {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" || proxyURL == "direct" {
		return ""
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return ""
	}
	s := strings.ToLower(parsed.Scheme)
	if s == "http" || s == "https" || s == "socks5" {
		return s
	}
	return ""
}

// ResolveEffectiveProxy determines the effective proxy URL for a provider.
// Per-provider proxy (non-nil pointer) takes precedence over the global proxy.
//   - providerProxy == nil → use globalProxy (may be "")
//   - providerProxy != nil && *providerProxy == "" → "direct" (explicitly disabled, bypass env vars)
//   - providerProxy != nil && *providerProxy != "" → use *providerProxy
//
// An empty return value means "no proxy configured" (default transport, env vars
// still respected). The sentinel "direct" means "explicitly no proxy, override
// env vars".
func ResolveEffectiveProxy(providerProxy *string, globalProxy string) string {
	if providerProxy != nil {
		if *providerProxy == "" {
			return "direct" // sentinel: explicitly disabled by user
		}
		return *providerProxy
	}
	return globalProxy
}
