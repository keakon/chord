package identity

import (
	"context"
	"strings"
)

const (
	MainAgentID            = "main"
	MainSessionLogFilename = "main.jsonl"
	OSC7577TokenEnv        = "OSC7577_TOKEN"
)

// contextKey is an unexported type for identity values shared across packages.
type contextKey int

const agentIDContextKey contextKey = iota

// WithAgentID returns a new context that carries the given agent ID.
func WithAgentID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, agentIDContextKey, id)
}

// AgentIDFromContext extracts the agent ID from the context, or returns "" if
// absent.
func AgentIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(agentIDContextKey).(string); ok {
		return v
	}
	return ""
}

// FilterOSC7577TokenEnvironment removes entries for the OSC 7577 program resume
// token from child-process environments. Environment keys are matched without
// case sensitivity because Windows treats them case-insensitively.
func FilterOSC7577TokenEnvironment(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, OSC7577TokenEnv) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
