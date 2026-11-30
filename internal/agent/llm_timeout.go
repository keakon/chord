package agent

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/llm"
)

func noteMissingUsageAfterLLMTimeout(manager *ctxmgr.Manager, requestStarted bool, err error) {
	if !requestStarted || !isLLMRequestTimeout(err) {
		return
	}
	manager.NoteMissingUsage()
}

func isLLMRequestTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	if apiErr, ok := errors.AsType[*llm.APIError](err); ok && (apiErr.StatusCode == http.StatusRequestTimeout || apiErr.StatusCode == http.StatusGatewayTimeout) {
		return true
	}
	return false
}
