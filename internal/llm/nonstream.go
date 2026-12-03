package llm

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"time"

	"github.com/keakon/chord/internal/config"
)

const maxNonStreamResponseBodyBytes = 64 << 20

var errNonStreamDeadline = fmt.Errorf("non-streaming HTTP attempt timed out: %w", context.DeadlineExceeded)

type nonRetriableError struct {
	err error
}

func (e *nonRetriableError) Error() string { return e.err.Error() }
func (e *nonRetriableError) Unwrap() error { return e.err }

func markNonRetriable(err error) error {
	if err == nil {
		return nil
	}
	return &nonRetriableError{err: err}
}

type nonStreamAttemptObserverKey struct{}

// WithNonStreamAttempt observes the actual timed context of each non-streaming
// HTTP attempt. Its returned callback runs as the attempt exits, before retry
// or fallback. Both callbacks run synchronously on the request goroutine.
func WithNonStreamAttempt(ctx context.Context, begin func(context.Context) func()) context.Context {
	return context.WithValue(ctx, nonStreamAttemptObserverKey{}, begin)
}

func nonStreamRequestContext(ctx context.Context, provider *ProviderConfig, model string) (context.Context, context.CancelFunc, func()) {
	requestCtx, cancel := context.WithTimeoutCause(ctx, provider.NonStreamTimeout(model), errNonStreamDeadline)
	var end func()
	if begin, _ := ctx.Value(nonStreamAttemptObserverKey{}).(func(context.Context) func()); begin != nil {
		end = begin(requestCtx)
	}
	finalizeTimeoutObserver := func() {
		if end != nil {
			end()
		}
		if context.Cause(requestCtx) == errNonStreamDeadline {
			NotifyRequestTimedOut(ctx)
		}
	}
	return requestCtx, cancel, finalizeTimeoutObserver
}

func nonStreamHeaderTimeout(provider *ProviderConfig) time.Duration {
	if provider != nil && provider.ResponseHeaderTimeout() > 0 {
		return provider.ResponseHeaderTimeout()
	}
	return noResponseHeaderTimeout
}

func applyRequestBodyOverridesWithStreamMode(body []byte, overrides config.RequestOverridesConfig, stream, bodyHasStream, removeStreamOptions bool) ([]byte, error) {
	for source, target := range overrides.RenameBodyFields {
		if source == "stream" || target != nil && *target == "stream" {
			return nil, markNonRetriable(fmt.Errorf("request overrides cannot rename the transport field %q", "stream"))
		}
	}
	_, overridesStream := overrides.Body["stream"]
	if !overridesStream && (stream || !bodyHasStream) {
		return applyRequestBodyOverrides(body, overrides)
	}
	overrides.Body = maps.Clone(overrides.Body)
	if overrides.Body == nil {
		overrides.Body = make(map[string]any)
	}
	if bodyHasStream {
		overrides.Body["stream"] = stream
	} else {
		delete(overrides.Body, "stream")
	}
	if removeStreamOptions && !stream {
		overrides.Body["stream_options"] = nil
	}
	return applyRequestBodyOverrides(body, overrides)
}

func readNonStreamJSONResponse(body io.Reader, result any) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxNonStreamResponseBodyBytes+1))
	if err != nil {
		return raw, fmt.Errorf("read non-stream response body: %w", err)
	}
	if len(raw) > maxNonStreamResponseBodyBytes {
		return nil, markNonRetriable(fmt.Errorf("non-stream response body exceeds %d-byte limit", maxNonStreamResponseBodyBytes))
	}
	if err := json.Unmarshal(raw, result); err != nil {
		return raw, markNonRetriable(fmt.Errorf("decode non-stream response JSON: %w", err))
	}
	return raw, nil
}

func readHTTPErrorResponseBody(resp *http.Response) ([]byte, error) {
	body := io.Reader(resp.Body)
	if resp.Header.Get(headerContentEncoding) == headerValueGzip {
		reader, err := gzip.NewReader(body)
		if err != nil {
			return nil, fmt.Errorf("create gzip reader: %w", err)
		}
		defer reader.Close()
		body = reader
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxHTTPErrorBodyBytes))
	if err != nil {
		return raw, fmt.Errorf("read HTTP error response body: %w", err)
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		return raw, fmt.Errorf("drain HTTP error response body: %w", err)
	}
	return raw, nil
}

func httpErrorResponseReadFailure(provider string, statusCode int, apiErr *APIError, readErr error) error {
	message := fmt.Sprintf("read %s HTTP %d error response", provider, statusCode)
	if errors.Is(readErr, context.Canceled) || isTimeoutLikeError(readErr) {
		return fmt.Errorf("%s: %w", message, readErr)
	}
	return fmt.Errorf("%s: %w; response body read failed: %w", message, apiErr, readErr)
}
