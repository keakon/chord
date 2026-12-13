package llm

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestClassifyHostedFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		kind  HostedFailureKind
		retry bool
	}{
		{"rate", &APIError{StatusCode: 429}, HostedFailureRateLimited, true},
		{"quota", &APIError{StatusCode: 429, Code: "insufficient_quota"}, HostedFailureQuota, false},
		{"payment", &APIError{StatusCode: 402}, HostedFailureQuota, false},
		{"upstream", &APIError{StatusCode: 503}, HostedFailureUnavailable, true},
		{"structured_dependency", &APIError{StatusCode: 424, Code: "service_unavailable"}, HostedFailureUnavailable, true},
		{"unclassified_dependency", &APIError{StatusCode: 424, Message: "required resource missing"}, HostedFailureExecution, true},
		{"unclassified_declaration_text", &APIError{StatusCode: 400, Message: "unsupported tool type"}, HostedFailureExecution, true},
		{"structured_declaration", &APIError{StatusCode: 400, Code: "unsupported_tool_type"}, HostedFailureDeclaration, false},
		{"unclassified_event", &APIError{StatusCode: 400, Origin: APIErrorOriginSSEEvent, Message: "unsupported tool type"}, HostedFailureExecution, true},
		{"local_rate", &HostedAdmissionError{}, HostedFailureRateLimited, true},
		{"local_budget", &HostedAdmissionError{RetryBudget: true}, HostedFailureRetryBudget, true},
		{"upstream_auth_code", &APIError{StatusCode: 400, Code: "invalid_grant"}, HostedFailureAuth, false},
		{"unstructured_auth_message", &APIError{StatusCode: 400, Message: "upstream: token endpoint HTTP 400: invalid_grant"}, HostedFailureExecution, true},
		{"upstream_client", &APIError{StatusCode: 503, Code: "invalid_client"}, HostedFailureAuth, false},
		{"auth", &APIError{StatusCode: 401}, HostedFailureAuth, false},
		{"terminal_target", &APIError{StatusCode: 404}, HostedFailureExecution, false},
		{"unknown_http_status", &APIError{StatusCode: 418}, HostedFailureExecution, true},
		{"target_cooling", &HostedTargetCoolingError{Tool: "sample_tool"}, HostedFailureCooling, true},
		{"probe_in_flight", &HostedTargetCoolingError{Tool: "sample_tool", ProbeInFlight: true}, HostedFailureCooling, true},
		{"future_cooling_deadline", &HostedTargetCoolingError{Tool: "sample_tool", Until: time.Now().Add(time.Hour)}, HostedFailureCooling, true},
		{"no_call", &HostedCallNotObservedError{Tool: "sample_tool"}, HostedFailureNotObserved, false},
		{"network", &net.OpError{Op: "dial", Net: "tcp", Err: io.EOF}, HostedFailureTransport, true},
		{"truncated", io.ErrUnexpectedEOF, HostedFailureTransport, true},
		{"cancel", context.Canceled, HostedFailureExecution, false},
		{"cooling_quota", &AllKeysCoolingError{cause: &keyCooldownCause{Err: &APIError{StatusCode: 429, Code: "usage_limit_reached"}}}, HostedFailureQuota, false},
		{"cooling", &AllKeysCoolingError{}, HostedFailureRateLimited, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("request failed: %w", tc.err)
			if got := ClassifyHostedFailure(err); got != tc.kind {
				t.Fatalf("kind=%s want=%s", got, tc.kind)
			}
			if got := HostedFailureAllowsRetryRound(err); got != tc.retry {
				t.Fatalf("retry=%t want=%t", got, tc.retry)
			}
		})
	}
}
