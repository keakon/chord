package mcp

import (
	"testing"

	"github.com/keakon/chord/internal/tools"
)

func TestMCPToolDiscoveryRemoteNameKeepsRegisteredID(t *testing.T) {
	tests := []struct {
		remote     string
		registered string
	}{
		{remote: "setTimeout", registered: "mcp_sample_settimeout"},
		{remote: "listIssues", registered: "mcp_sample_listissues"},
	}
	for _, tc := range tests {
		t.Run(tc.remote, func(t *testing.T) {
			tool := testMCPTool(t, nil, "sample", tc.remote)
			if got := tool.Name(); got != tc.registered {
				t.Fatalf("Name() = %q, want %q", got, tc.registered)
			}
			if got := tool.DiscoveryRemoteName(); got != tc.remote {
				t.Fatalf("DiscoveryRemoteName() = %q, want %q", got, tc.remote)
			}
			registry := tools.NewRegistry()
			registry.Register(tool)
			if _, ok := registry.Get(tc.remote); ok {
				t.Fatalf("remote name %q became a callable id", tc.remote)
			}
		})
	}
}
