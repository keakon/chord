package agent

import (
	"context"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/notify"
)

// Accessors for runtime-wired callbacks. Each copies the callback under
// runtimeWiringMu so callers never invoke a provider or hook while holding the
// lock, and concurrent installs from the runtime startup goroutine are safe.

func (a *MainAgent) confirmCallback() ConfirmFunc {
	a.runtimeWiringMu.RLock()
	fn := a.confirmFn
	a.runtimeWiringMu.RUnlock()
	return fn
}

func (a *MainAgent) scriptNotifyBinding() (notify.Issuer, string) {
	a.runtimeWiringMu.RLock()
	issuer := a.scriptNotifyIssuer
	runtimeID := a.scriptNotifyRuntimeID
	a.runtimeWiringMu.RUnlock()
	return issuer, runtimeID
}

func (a *MainAgent) lspFollowupSourceSnapshot() LSPFollowupSource {
	a.runtimeWiringMu.RLock()
	source := a.lspFollowupSource
	a.runtimeWiringMu.RUnlock()
	return source
}

func (a *MainAgent) lspSessionCallbacks() (reset func(), load func([]message.Message)) {
	a.runtimeWiringMu.RLock()
	reset = a.lspSessionResetFn
	load = a.lspSessionLoadFn
	a.runtimeWiringMu.RUnlock()
	return reset, load
}

func (a *MainAgent) lspServerListProvider() func() []LSPServerDisplay {
	a.runtimeWiringMu.RLock()
	fn := a.lspServerListFn
	a.runtimeWiringMu.RUnlock()
	return fn
}

func (a *MainAgent) mcpServerListProvider() func() []MCPServerDisplay {
	a.runtimeWiringMu.RLock()
	fn := a.mcpServerListFn
	a.runtimeWiringMu.RUnlock()
	return fn
}

func (a *MainAgent) mcpKnownToolNamesProvider() func(string) []string {
	a.runtimeWiringMu.RLock()
	fn := a.mcpKnownToolNamesFn
	a.runtimeWiringMu.RUnlock()
	return fn
}

func (a *MainAgent) mcpControlCallback() func(context.Context, MCPControlRequest) (MCPControlResult, error) {
	a.runtimeWiringMu.RLock()
	fn := a.mcpControlFn
	a.runtimeWiringMu.RUnlock()
	return fn
}
