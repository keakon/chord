package lsp

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/keakon/golog/log"
	pnprotocol "github.com/keakon/x/powernap/pkg/lsp/protocol"
)

// afterWriteSync describes the notifications one post-write synchronization
// sent, which the diagnostics wait needs to recognize a fresh publish.
type afterWriteSync struct {
	// Only servers whose entire notification sequence succeeded may verify
	// this write. Failed servers are removed even if didChange succeeded.
	serverVersions map[string]int32
	generations    map[clientKey]uint64
	// serverErrors holds the first failed notification of every server whose
	// share of the sync failed. Together with serverVersions' keys it covers
	// every server the sync reached, so a server absent from both maps was
	// never an owner.
	serverErrors map[string]error
	token        diagnosticSyncToken
}

// syncAfterWrite pushes a written file to the language servers that own it:
// the workspace file-change notification (when notifyWatched), then didChange
// and didSave. Every failure is logged and attributed to its server in the
// returned sync, because a server that missed a notification cannot publish
// diagnostics that verify this write. The pending-write resync
// (resyncAfterWait) mirrors this sequence with a buffer-ownership rule; when
// this sequence gains a step, check that one too.
func (m *Manager) syncAfterWrite(ctx context.Context, absPath, content string, changeType pnprotocol.FileChangeType, notifyWatched bool) afterWriteSync {
	sync := afterWriteSync{serverErrors: make(map[string]error)}
	m.dropLateDiagnostics(absPath)
	if notifyWatched {
		if errs := afterWriteNotifyWatchedFileChanged(m, ctx, absPath, changeType); len(errs) > 0 {
			mergeServerErrors(sync.serverErrors, errs)
			m.logLSPServiceNote(absPath, "Failed to notify language server about workspace file change: "+formatServerErrors(errs))
		}
	}
	sync.token = m.beginDiagnosticsSync(absPath)
	versions, generations, errs := afterWriteDidChange(m, ctx, absPath, content)
	sync.serverVersions = versions
	sync.generations = generations
	if len(errs) > 0 {
		mergeServerErrors(sync.serverErrors, errs)
		m.logLSPServiceNote(absPath, "Failed to sync buffer to language server: "+formatServerErrors(errs))
	}
	if errs := afterWriteDidSave(m, ctx, absPath, content); len(errs) > 0 {
		mergeServerErrors(sync.serverErrors, errs)
		m.logLSPServiceNote(absPath, "Failed to notify language server about the saved file: "+formatServerErrors(errs))
	}
	finalizeAfterWriteSync(&sync)
	return sync
}

// finalizeAfterWriteSync excludes servers that missed any notification from
// the synced versions and stamps the fail-closed confirmable flag: the token
// may clear the path's stale flag only when every notification succeeded, so
// a server that missed one can never bless diagnostics for older content as
// current. Every after-write sync sequence must end with this.
func finalizeAfterWriteSync(sync *afterWriteSync) {
	for name := range sync.serverErrors {
		delete(sync.serverVersions, name)
	}
	sync.token.confirmable = len(sync.serverErrors) == 0
}

// mergeServerErrors records each server's first failed notification: the sync
// steps run in pipeline order, so an error already present is from an earlier
// step and is kept.
func mergeServerErrors(into, from map[string]error) {
	for name, err := range from {
		if _, failed := into[name]; !failed {
			into[name] = err
		}
	}
}

// formatServerErrors renders per-server notification errors for the service
// log; servers are sorted so repeated failures log identically.
func formatServerErrors(errs map[string]error) string {
	out := make([]string, 0, len(errs))
	for _, name := range slices.Sorted(maps.Keys(errs)) {
		out = append(out, name+": "+errs[name].Error())
	}
	return strings.Join(out, "; ")
}

// settleAfterWriteSyncFailure handles the servers whose share of a post-write
// synchronization failed. It reclaims the failed instances whose connection is
// gone — dropping their orphaned diagnostics so the next write relaunches them
// — and reports whether the diagnostics wait may still run: only when every
// owning server failed must the waiter be dropped, because a server that holds
// the new content can still publish diagnostics that verify this write, and
// its result is awaited normally while the failed servers' share stays flagged
// as unverified. The failure is logged here and stays out of the tool result
// like every other language-server failure: the model cannot repair a server
// connection.
func (m *Manager) settleAfterWriteSyncFailure(ctx context.Context, absPath string, waiterCh chan diagnosticsEvent, sync afterWriteSync) bool {
	if len(sync.serverErrors) == 0 {
		return true
	}
	if ctx.Err() == nil {
		log.Warnf("lsp: file synchronization failed path=%v servers=%v", absPath, formatServerErrors(sync.serverErrors))
	}
	// syncAfterWrite excludes every server that missed any notification.
	survived := len(sync.serverVersions) > 0
	if !survived {
		m.waitersMu.Lock()
		m.removeWaiter(absPath, waiterCh)
		m.waitersMu.Unlock()
	}
	// The prune only touches instances that stopped running, so the surviving
	// owners waiting below are never reclaimed by it.
	m.pruneExitedClientsForPath(ctx, absPath)
	return survived
}
