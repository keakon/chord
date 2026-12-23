package lsp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"
	pnprotocol "github.com/keakon/x/powernap/pkg/lsp/protocol"

	"github.com/keakon/chord/internal/config"
)

func (m *Manager) afterWritePythonToolResult(ctx context.Context, absPath, content, base string, includeOtherFiles bool, ranges []EditRange, changeType pnprotocol.FileChangeType, displayBaseDir string) FileWriteResult {
	pyCfg := m.cfg.Diagnostics.Python
	metrics := measureContent(content)
	availability := diagnosticBackendAvailability{
		Semantic: m.pythonSemanticBackendAvailable(absPath, pyCfg),
		Quick:    m.pythonQuickBackendAvailable(pyCfg),
	}
	selection := selectPythonDiagnosticBackend(pyCfg, metrics, availability)
	switch selection.Backend {
	case pythonDiagnosticBackendQuick:
		return m.afterWritePythonQuickResult(ctx, absPath, content, pyCfg, selection, base, ranges, changeType, true, displayBaseDir)
	case pythonDiagnosticBackendSemantic:
		return m.afterWriteLSPToolResult(ctx, absPath, content, base, includeOtherFiles, ranges, changeType, displayBaseDir)
	default:
		result := unavailableFileWrite(ctx, base, FileWriteStatusBackendUnavailable)
		if result.Status != FileWriteStatusCancelled {
			result.Detail = "no Python diagnostics backend available"
			if selection.Reason == "large-file-quick-unavailable" {
				result.Detail = "large file; Ruff unavailable and semantic diagnostics skipped"
			}
			logPythonDiagnosticsUnavailable(absPath, result.Detail)
		}
		return result
	}
}

// logPythonDiagnosticsUnavailable records why a Python write got no checker
// result. A missing or failing checker is a problem with the local setup, not
// with the edit: the model cannot install or repair it, so the reason stays
// out of the tool result and the log is where the user finds it.
func logPythonDiagnosticsUnavailable(absPath, detail string) {
	log.Warnf("lsp: python diagnostics unavailable path=%v detail=%v", absPath, detail)
}

func (m *Manager) afterWriteLSPToolResult(ctx context.Context, absPath, content, base string, includeOtherFiles bool, ranges []EditRange, changeType pnprotocol.FileChangeType, displayBaseDir string) FileWriteResult {
	return m.afterWriteLSPToolResultWithWatchedNotification(ctx, absPath, content, base, includeOtherFiles, ranges, changeType, true, displayBaseDir)
}

func (m *Manager) afterWriteLSPToolResultWithWatchedNotification(ctx context.Context, absPath, content, base string, includeOtherFiles bool, ranges []EditRange, changeType pnprotocol.FileChangeType, notifyWatched bool, displayBaseDir string) FileWriteResult {
	// Unassociated file type: skip LSP entirely (no Start, no note).
	if !m.HasServerForPath(absPath) {
		return resultForFileWrite(base, FileWriteStatusNoServer, "")
	}

	m.pruneExitedServers(ctx, absPath)
	coldStart := !afterWriteHasReadyClient(m, absPath)
	afterWriteStart(m, ctx, absPath)

	// Start is asynchronous, so wait briefly for the matching client to appear
	// before treating the first post-write sync as a startup failure.
	_, ok := afterWriteWaitForClient(m, ctx, absPath, 3*time.Second)
	if !ok {
		if ctx.Err() == nil {
			m.logStartFailures(absPath, false)
		}
		return unavailableFileWrite(ctx, base, FileWriteStatusStartFailed)
	}

	baseline := m.currentFileDiagnostics(absPath)
	// Register the waiter BEFORE sending didChange so we cannot miss a fast response.
	waiterCh := m.PrepareWaiter(absPath)
	sync := m.syncAfterWrite(ctx, absPath, content, changeType, notifyWatched)
	if !m.settleAfterWriteSyncFailure(ctx, absPath, waiterCh, sync) {
		return unavailableFileWrite(ctx, base, FileWriteStatusSyncFailed)
	}

	waitTimeout := diagnosticsWaitTimeout
	if coldStart {
		waitTimeout = coldStartDiagnosticsWaitTimeout
	}

	waited := afterWriteAwaitWaiter(m, ctx, absPath, waiterCh, diagnosticsWaitRequest{serverVersions: sync.serverVersions, after: sync.token.after}, waitTimeout)
	if waited.notified && len(waited.missingServers) == 0 && sync.token.confirmable {
		m.confirmDiagnosticsSync(sync.token)
	}
	if !waited.notified && ctx.Err() == nil {
		// A successful quick-backend fallback replaces the unverified semantic
		// result; otherwise the timeout stays in this log line only.
		log.Warnf("lsp: diagnostics wait timeout path=%v timeout=%v", absPath, waitTimeout)
		if isPythonPath(absPath) {
			pyCfg := m.cfg.Diagnostics.Python
			if m.pythonQuickBackendAvailable(pyCfg) {
				selection := pythonDiagnosticSelection{Backend: pythonDiagnosticBackendQuick, Reason: "semantic-timeout", SkipFullTypeCheck: true}
				return m.afterWritePythonQuickResult(ctx, absPath, content, pyCfg, selection, base, ranges, changeType, false, displayBaseDir)
			}
		}
	}
	var result FileWriteResult
	switch {
	case waited.notified:
		m.recordReviewSnapshot(absPath)
		result.FileWriteDiagnosticsState = verifiedFileWriteState(sync, waited)
		result.Diagnostics = waited.diagnostics
	case ctx.Err() != nil:
		return unavailableFileWrite(ctx, base, FileWriteStatusTimeout)
	default:
		// This path does not register a late watch, so it cannot promise a
		// diagnostic follow-up on the next request.
		result = resultForFileWrite(base, FileWriteStatusTimeout, diagnosticsWaitDetail(waitTimeout))
	}
	byPath := make(map[string][]Diagnostic, 1)
	if includeOtherFiles {
		byPath = m.diagnosticsForPaths([]string{absPath})
	}
	byPath[absPath] = result.Diagnostics
	out := m.appendFileDiagnosticsToToolOutput(base, absPath, includeOtherFiles, ranges, diagnosticsOutputConfig(m.cfg, absPath), displayBaseDir, byPath, result.FileWriteDiagnosticsState)
	if result.Status == FileWriteStatusReported {
		out = appendDiagnosticChangeSummary(out, baseline, result.Diagnostics)
	}
	result.Output = out
	return result
}

func (m *Manager) afterWritePythonQuickResult(ctx context.Context, absPath, content string, pyCfg config.PythonDiagnosticsConfig, selection pythonDiagnosticSelection, base string, ranges []EditRange, changeType pnprotocol.FileChangeType, notifyWatched bool, displayBaseDir string) FileWriteResult {
	watchedNotified := false
	if notifyWatched && afterWriteHasReadyClient(m, absPath) {
		if errs := afterWriteNotifyWatchedFileChanged(m, ctx, absPath, changeType); len(errs) > 0 {
			m.logLSPServiceNote(absPath, "Failed to notify language server about workspace file change: "+formatServerErrors(errs))
		} else {
			watchedNotified = true
		}
	}
	diags, err := runRuffDiagnostics(ctx, absPath, pyCfg)
	if err != nil {
		detail := "Ruff diagnostics failed: " + err.Error()
		if pyCfg.LargeFile.RunSemanticWhenQuickUnavailable && selection.Reason == "large-file" {
			if ctx.Err() == nil {
				logPythonDiagnosticsUnavailable(absPath, detail+"; falling back to semantic diagnostics")
			}
			return m.afterWriteLSPToolResultWithWatchedNotification(ctx, absPath, content, base, false, ranges, changeType, !watchedNotified, displayBaseDir)
		}
		result := unavailableFileWrite(ctx, base, FileWriteStatusBackendUnavailable)
		if result.Status != FileWriteStatusCancelled {
			result.Detail = detail
			logPythonDiagnosticsUnavailable(absPath, detail)
		}
		return result
	}
	return FileWriteResult{Output: appendRuffDiagnostics(base, diags, pyCfg.Output, ranges), Diagnostics: diags}
}

func diagnosticsOutputConfig(cfg *config.Config, path string) config.DiagnosticOutputConfig {
	if cfg == nil {
		return config.DiagnosticOutputConfig{}
	}
	if isPythonPath(path) {
		return cfg.Diagnostics.Python.Output
	}
	return config.DiagnosticOutputConfig{}
}

func appendDiagnosticChangeSummary(out string, baseline, current []Diagnostic) string {
	if !strings.Contains(out, "Diagnostics:") {
		return out
	}
	if changed := diagnosticChangeSummary(baseline, current); changed != "" {
		return out + "\n" + changed
	}
	return out
}

func diagnosticChangeSummary(baseline, current []Diagnostic) string {
	counts := diagnosticChangeCounts(baseline, current)
	if counts == "" {
		return ""
	}
	return "Diagnostics changed: " + counts + "."
}

// diagnosticChangeCounts returns "N new, M resolved" relative to baseline, or
// "" when the diagnostic set is unchanged.
func diagnosticChangeCounts(baseline, current []Diagnostic) string {
	baseKeys := make(map[diagnosticIdentity]struct{}, len(baseline))
	for _, d := range baseline {
		baseKeys[diagnosticIdentityKey(d)] = struct{}{}
	}
	currentKeys := make(map[diagnosticIdentity]struct{}, len(current))
	for _, d := range current {
		currentKeys[diagnosticIdentityKey(d)] = struct{}{}
	}
	newCount := 0
	for key := range currentKeys {
		if _, ok := baseKeys[key]; !ok {
			newCount++
		}
	}
	resolvedCount := 0
	for key := range baseKeys {
		if _, ok := currentKeys[key]; !ok {
			resolvedCount++
		}
	}
	if newCount == 0 && resolvedCount == 0 {
		return ""
	}
	return fmt.Sprintf("%d new, %d resolved", newCount, resolvedCount)
}

func (m *Manager) currentFileDiagnostics(absPath string) []Diagnostic {
	if m == nil {
		return nil
	}
	path := normalizeWaiterPath(absPath)
	diags := m.diagnosticsForPaths([]string{path})[path]
	return append([]Diagnostic(nil), diags...)
}

func appendRuffDiagnostics(base string, diags []Diagnostic, output config.DiagnosticOutputConfig, ranges []EditRange) string {
	if output.MaxTotalDiagnostics <= 0 || output.MaxTotalDiagnostics > ruffDiagnosticsOutputMax {
		output.MaxTotalDiagnostics = ruffDiagnosticsOutputMax
	}
	block := formatDiagnosticsBlockWithRanges(diags, output, ranges)
	if block == "" {
		return base
	}
	var b strings.Builder
	b.WriteString(base)
	if strings.Contains(base, "Diagnostics:") {
		b.WriteByte('\n')
	} else {
		b.WriteString("\n\nDiagnostics:\n")
	}
	b.WriteString(block)
	return b.String()
}
