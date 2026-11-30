package agent

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

func TestNoteMissingUsageAfterLLMTimeoutRequiresDispatchedRequest(t *testing.T) {
	manager := ctxmgr.NewManagerWithTokenBudgets(100_000, 100_000, 100_000, 0, 0.8)
	messageText := strings.Repeat("a", 3000)
	manager.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: messageText}})
	manager.UpdateFromUsage(message.TokenUsage{InputTokens: 600})
	manager.Append(message.Message{Role: message.RoleUser, Content: messageText})

	noteMissingUsageAfterLLMTimeout(manager, false, context.DeadlineExceeded)
	noteMissingUsageAfterLLMTimeout(manager, true, errors.New("request failed"))
	if manager.EffectiveContextTokens() != 600 || manager.ContextUsageState() != ctxmgr.ContextUsageObserved {
		t.Fatal("a request that was not dispatched or did not time out changed the observed reading")
	}

	noteMissingUsageAfterLLMTimeout(manager, true, context.DeadlineExceeded)
	if manager.EffectiveContextTokens() != 1200 || manager.ContextUsageState() != ctxmgr.ContextUsageEstimated {
		t.Fatalf("timed-out request reading = %d (%s), want estimated 1200", manager.EffectiveContextTokens(), manager.ContextUsageState())
	}
}

func TestIsLLMRequestTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "context deadline", err: context.DeadlineExceeded, want: true},
		{name: "stream timeout", err: &llm.ChunkTimeoutError{}, want: true},
		{name: "request timeout response", err: &llm.APIError{StatusCode: http.StatusRequestTimeout}, want: true},
		{name: "gateway timeout response", err: &llm.APIError{StatusCode: http.StatusGatewayTimeout}, want: true},
		{name: "ordinary error", err: errors.New("failed"), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLLMRequestTimeout(tc.err); got != tc.want {
				t.Fatalf("isLLMRequestTimeout(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
