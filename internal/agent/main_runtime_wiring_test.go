package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
)

// Runtime startup installs status providers and callbacks from a background
// goroutine while the TUI may already be reading them. Every callback must be
// safe to replace concurrently with reads.
func TestRuntimeWiringConcurrentAccess(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const iterations = 200
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for range iterations {
			a.SetLSPStatusFunc(func() []LSPServerDisplay {
				return []LSPServerDisplay{{Name: "gopls", OK: true}}
			})
			a.SetMCPStatusFunc(func() []MCPServerDisplay {
				return []MCPServerDisplay{{Name: "sample", Enabled: true}}
			})
			a.SetMCPKnownToolNamesFunc(func(string) []string {
				return []string{"mcp_sample_lookup"}
			})
			a.SetLSPSessionFuncs(func() {}, func([]message.Message) {})
			a.SetMCPControlFunc(func(context.Context, MCPControlRequest) (MCPControlResult, error) {
				return MCPControlResult{}, nil
			})
			a.SetConfirmFunc(func(context.Context, string, string, []string, []string, []permission.Rule, []permission.Rule) (ConfirmResponse, error) {
				return ConfirmResponse{Approved: true}, nil
			})
			a.SetScriptNotifyIssuer(nil, "runtime-1")
			a.SetLSPFollowupSource(nil)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for range iterations {
			_ = a.LSPServerList()
			_ = a.MCPServerList()
			_ = a.mcpServerListRows()
			_ = a.mcpVisibilitySnapshot([]string{"sample"})
			_ = a.mcpControlTargetsVisible([]string{"sample"})
			_ = a.confirmCallback()
			_, _ = a.scriptNotifyBinding()
			_ = a.lspFollowupSourceSnapshot()
			_, _ = a.lspSessionCallbacks()
			_ = a.mcpControlCallback()
			_ = a.lspServerListProvider()
			_ = a.mcpServerListProvider()
			_ = a.mcpKnownToolNamesProvider()
		}
	}()
	close(start)
	wg.Wait()

	if got := a.LSPServerList(); len(got) != 1 || got[0].Name != "gopls" {
		t.Fatalf("LSPServerList() = %#v, want installed provider result", got)
	}
	if got := a.MCPServerList(); len(got) != 1 || got[0].Name != "sample" {
		t.Fatalf("MCPServerList() = %#v, want installed provider result", got)
	}
}
