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
	done chan struct{}
	err  error
}

// ensureAwake connects a dormant server before a tool call resolves its client.
// Non-dormant servers return immediately. A failed wake keeps the not-connected
// state and returns the error, which callers must classify as not-sent because
// the business call never reached the transport.
func (m *Manager) ensureAwake(ctx context.Context, name string) error {
	if m == nil {
		return nil
	}
	for {
		// The in-flight check must come first: while a wake's ConnectOne runs it
		// has already replaced the dormant entry with a pending one, and a
		// concurrent caller must wait for that attempt instead of failing on the
		// not-yet-connected entry.
		m.wakeMu.Lock()
		attempt, inFlight := m.wakeInFlight[name]
		if !inFlight {
			m.mu.RLock()
			e := m.entries[name]
			dormant := e != nil && !e.retired && e.dormant && m.desiredLocked(name)
			if !dormant {
				m.mu.RUnlock()
				m.wakeMu.Unlock()
				return nil
			}
			target := e.target
			m.mu.RUnlock()
			attempt = &wakeAttempt{done: make(chan struct{})}
			if m.wakeInFlight == nil {
				m.wakeInFlight = make(map[string]*wakeAttempt)
			}
			m.wakeInFlight[name] = attempt
			m.wakeMu.Unlock()

			err := m.ConnectOne(ctx, target)

			m.wakeMu.Lock()
			delete(m.wakeInFlight, name)
			attempt.err = err
			close(attempt.done)
			m.wakeMu.Unlock()
			return err
		}
		m.wakeMu.Unlock()
		select {
		case <-attempt.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if attempt.err != nil {
			return attempt.err
		}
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
