package mcp

import "github.com/keakon/chord/internal/config"

// ServerConfigsFromConfig converts config.MCPConfig (keyed by server name)
// into a flat slice of ServerConfig suitable for NewManager.
func ServerConfigsFromConfig(mc config.MCPConfig) []ServerConfig {
	if len(mc) == 0 {
		return nil
	}
	configs := make([]ServerConfig, 0, len(mc))
	for name, sc := range mc {
		configs = append(configs, cloneServerConfig(ServerConfig{
			Name:         name,
			Auth:         sc.Auth,
			OAuth:        sc.OAuth,
			Command:      sc.Command,
			Args:         sc.Args,
			Env:          sc.Env,
			URL:          sc.URL,
			Headers:      sc.Headers,
			AllowedTools: sc.AllowedTools,
			Manual:       sc.Manual,
			Deferred:     sc.Deferred,
			TimeoutMs:    sc.TimeoutMs,
			Startup:      sc.Startup,
		}))
	}
	return configs
}
