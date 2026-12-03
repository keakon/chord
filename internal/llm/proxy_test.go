package llm

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/proxy"
)

func TestNewHTTPClientWithProxyUsesDocumentedTimeouts(t *testing.T) {
	client, err := NewHTTPClientWithProxy("", 0)
	if err != nil {
		t.Fatalf("NewHTTPClientWithProxy returned error: %v", err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if transport.ResponseHeaderTimeout != 25*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 25s", transport.ResponseHeaderTimeout)
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 10s", transport.TLSHandshakeTimeout)
	}
	if transport.ExpectContinueTimeout != time.Second {
		t.Fatalf("ExpectContinueTimeout = %v, want 1s", transport.ExpectContinueTimeout)
	}
	if transport.DialContext == nil {
		t.Fatal("transport.DialContext = nil, want configured dialer")
	}
}

func TestModelHTTPClientUsesPerRequestHeaderTimeout(t *testing.T) {
	client, err := newModelHTTPClientWithProxy("")
	if err != nil {
		t.Fatalf("newModelHTTPClientWithProxy returned error: %v", err)
	}
	if client.Timeout != 0 {
		t.Fatalf("client.Timeout = %v, want 0", client.Timeout)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if transport.ResponseHeaderTimeout != 0 {
		t.Fatalf("ResponseHeaderTimeout = %v, want 0 so requests choose their own deadline", transport.ResponseHeaderTimeout)
	}
}

func TestDialSOCKS5WithTimeoutUsesDefaultDialBudget(t *testing.T) {
	started := time.Now()
	var gotDeadline time.Time
	dialer := contextDialerFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
		gotDeadline, _ = ctx.Deadline()
		return nil, nil
	})
	if _, err := dialSOCKS5WithTimeout(context.Background(), dialer, "tcp", "example.test:443", defaultHTTPDialTimeout); err != nil {
		t.Fatalf("dialSOCKS5WithTimeout: %v", err)
	}
	if gotDeadline.IsZero() {
		t.Fatal("SOCKS dial context has no deadline")
	}
	if remaining := gotDeadline.Sub(started); remaining < defaultHTTPDialTimeout-time.Second || remaining > defaultHTTPDialTimeout+time.Millisecond {
		t.Fatalf("SOCKS dial context deadline is %v after start, want about %v", remaining, defaultHTTPDialTimeout)
	}
}

func TestDialSOCKS5WithTimeoutRespectsParentContext(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		result := make(chan error, 1)
		dialer := contextDialerFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		go func() {
			_, err := dialSOCKS5WithTimeout(ctx, dialer, "tcp", "example.test:443", defaultHTTPDialTimeout)
			result <- err
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("SOCKS dial did not start")
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("dial error = %v, want context canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("SOCKS dial did not stop after parent cancellation")
		}
	})

	t.Run("shorter deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		dialer := contextDialerFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		started := time.Now()
		_, err := dialSOCKS5WithTimeout(ctx, dialer, "tcp", "example.test:443", defaultHTTPDialTimeout)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("dial error = %v, want deadline exceeded", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("SOCKS dial took %v after shorter parent deadline", elapsed)
		}
	})
}

func TestDialSOCKS5WithTimeoutClearsNegotiationDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer listener.Close()

	serverConn := make(chan net.Conn, 1)
	serverResult := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverResult <- err
			return
		}
		serverConn <- conn
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			serverResult <- err
			return
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf[:3]); err != nil {
			serverResult <- err
			return
		}
		if _, err := conn.Write([]byte{5, 0}); err != nil {
			serverResult <- err
			return
		}
		if _, err := io.ReadFull(conn, buf); err != nil {
			serverResult <- err
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, 6)); err != nil {
			serverResult <- err
			return
		}
		if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
			serverResult <- err
			return
		}
		if _, err := io.ReadFull(conn, buf); err != nil {
			serverResult <- err
			return
		}
		if string(buf) != "ping" {
			serverResult <- errors.New("unexpected client payload")
			return
		}
		_, err = conn.Write([]byte("pong"))
		serverResult <- err
	}()
	defer func() {
		select {
		case conn := <-serverConn:
			_ = conn.Close()
		default:
		}
	}()

	proxyURL, err := url.Parse("socks5://" + listener.Addr().String())
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	dialer, err := proxy.FromURL(proxyURL, proxy.Direct)
	if err != nil {
		t.Fatalf("proxy.FromURL: %v", err)
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		t.Fatalf("SOCKS dialer type %T does not implement proxy.ContextDialer", dialer)
	}
	conn, err := dialSOCKS5WithTimeout(context.Background(), contextDialer, "tcp", "192.0.2.1:443", 40*time.Millisecond)
	if err != nil {
		t.Fatalf("dialSOCKS5WithTimeout: %v", err)
	}
	defer conn.Close()

	readResult := make(chan error, 1)
	go func() {
		buf := make([]byte, 4)
		_, err := io.ReadFull(conn, buf)
		if err == nil && string(buf) != "pong" {
			err = errors.New("unexpected proxy response")
		}
		readResult <- err
	}()
	select {
	case err := <-readResult:
		t.Fatalf("connection read returned before data after the dial deadline: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write after dial deadline: %v", err)
	}
	select {
	case err := <-readResult:
		if err != nil {
			t.Fatalf("read after dial deadline: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("connection did not remain usable after the dial deadline")
	}
	select {
	case err := <-serverResult:
		if err != nil {
			t.Fatalf("SOCKS test server: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SOCKS test server did not finish")
	}
}

func TestDoRequestUntilHeadersAllowsDisabledHeaderTimeout(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		select {
		case <-time.After(30 * time.Millisecond):
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{}`)),
				Request:    req,
			}, nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.test", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := doRequestUntilHeaders(client, req, noResponseHeaderTimeout)
	if err != nil {
		t.Fatalf("doRequestUntilHeaders: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
}

func TestDoRequestUntilHeadersTimesOutWhileWritingRequestBody(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		buf := make([]byte, 1)
		_, _ = req.Body.Read(buf)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.test", strings.NewReader("request body"))
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}

	started := time.Now()
	_, err = doRequestUntilHeaders(client, req, 20*time.Millisecond)
	if err == nil {
		t.Fatal("doRequestUntilHeaders error = nil, want timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("doRequestUntilHeaders error = %v, want context deadline exceeded", err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("doRequestUntilHeaders error = %v, want net.Error timeout", err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("doRequestUntilHeaders took %v, want prompt timeout", time.Since(started))
	}
}

func TestDoRequestUntilHeadersDoesNotTimeoutStreamingBody(t *testing.T) {
	responseBody := newBlockingResponseBody()
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: responseBody, Header: make(http.Header)}, nil
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.test", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}

	resp, err := doRequestUntilHeaders(client, req, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("doRequestUntilHeaders: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	select {
	case <-responseBody.closed:
		t.Fatal("response body closed after pre-response timeout elapsed")
	default:
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("response body Close: %v", err)
	}
	select {
	case <-responseBody.closed:
	default:
		t.Fatal("response body was not closed")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type contextDialerFunc func(context.Context, string, string) (net.Conn, error)

func (f contextDialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

type blockingResponseBody struct {
	closed chan struct{}
	once   sync.Once
}

func newBlockingResponseBody() *blockingResponseBody {
	return &blockingResponseBody{closed: make(chan struct{})}
}

func (b *blockingResponseBody) Read([]byte) (int, error) {
	<-b.closed
	return 0, io.EOF
}

func (b *blockingResponseBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}
