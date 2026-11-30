package mcp

import (
	"context"
	"time"

	"github.com/keakon/chord/internal/config"
)

// catalogCacheTTL bounds how long a cached catalog may serve a dormant entry
// after its last successful connection. Restore calls that find an older cache
// fall back to an immediate eager connection.
const catalogCacheTTL = 30 * time.Minute

// ConnectOneDeferred is the restore-path connection entry point: an eligible
// stdio server (startup: deferred, desired enabled, valid in-process cached
// catalog) is left dormant on its cached catalog instead of spawning, and the
// first tool call wakes it. Everything else connects exactly like ConnectOne.
// Cold starts and first connections have no cache and therefore always connect
// eagerly.
func (m *Manager) ConnectOneDeferred(ctx context.Context, target Target) error {
	return m.connectTarget(ctx, target, true)
}

// ConnectAllDeferred runs ConnectOneDeferred for every target, mirroring
// ConnectAll's manual-server admission. Idle-unload and session-switch restore
// paths use this entry point.
func (m *Manager) ConnectAllDeferred(ctx context.Context, targets []Target) {
	m.connectAll(ctx, targets, true)
}

// dormantCatalogReadyLocked reports whether this entry may resume dormant from
// its cached catalog: the cache must be nonempty, still within the reuse TTL,
// and captured for exactly the same connection-defining configuration content.
func (e *connectionEntry) dormantCatalogReadyLocked(cfg ServerConfig) bool {
	if len(e.definitions) == 0 {
		return false
	}
	if time.Since(e.cachedAt) > catalogCacheTTL {
		return false
	}
	return e.cacheKey != "" && e.cacheKey == catalogCacheKey(cfg)
}

// catalogCacheKey hashes the explicit connection-defining content the cached
// catalog belongs to. It is a content hash, never a parse-generation or
// credential identity: any change to the listed fields invalidates the cache.
func catalogCacheKey(cfg ServerConfig) string {
	return identityHash(struct {
		Command      string            `json:"command,omitempty"`
		Args         []string          `json:"args,omitempty"`
		Env          []string          `json:"env,omitempty"`
		URL          string            `json:"url,omitempty"`
		Headers      map[string]string `json:"headers,omitempty"`
		AllowedTools []string          `json:"allowed_tools,omitempty"`
	}{
		Command:      cfg.Command,
		Args:         cfg.Args,
		Env:          cfg.Env,
		URL:          cfg.URL,
		Headers:      cfg.Headers,
		AllowedTools: cfg.AllowedTools,
	})
}

// wakeAttempt is the per-server single flight behind dormant wake-up.
// Concurrent first tool calls wait on one connection attempt; once the
// connection is ready they proceed independently.
type wakeAttempt struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// ensureAwake connects a dormant server before a tool call resolves its client.
// Non-dormant servers return immediately. The manager owns the shared probe;
// each caller may stop waiting without cancelling that probe or another caller.
func (m *Manager) ensureAwake(ctx context.Context, name string) error {
	if m == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	e := m.entries[name]
	if m.closed || e == nil || !m.desiredLocked(name) || (e.wake == nil && !e.dormant) {
		m.mu.Unlock()
		return nil
	}
	attempt := e.wake
	if attempt == nil {
		wakeCtx, cancel := context.WithCancel(m.ctx)
		attempt = &wakeAttempt{done: make(chan struct{}), cancel: cancel}
		e.wake = attempt
		e.dormant = false
		e.generation++
		ticket := m.beginConnectionLocked(e)
		target := e.target
		go func() {
			defer cancel()
			m.publish()
			err := m.connectCandidate(wakeCtx, target, ticket)
			m.mu.Lock()
			if e.wake == attempt {
				e.wake = nil
			}
			attempt.err = err
			close(attempt.done)
			m.mu.Unlock()
		}()
	}
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-attempt.done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return attempt.err
	}
}

// EffectiveStartup returns the startup mode a server will actually run with:
// startup: deferred changes behavior for stdio servers only, so a remote server
// configured with it runs eagerly.
func EffectiveStartup(cfg ServerConfig) string {
	if cfg.WakeOnCall() {
		return config.MCPStartupDeferred
	}
	return config.MCPStartupEager
}
