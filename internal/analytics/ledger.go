package analytics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/privatefs"
)

const maxUsageSummaryFirstUserPreview = 80

// UsageEvent is one immutable usage record in usage.jsonl.
type UsageEvent struct {
	EventID          string          `json:"event_id"`
	SessionID        string          `json:"session_id"`
	ProjectID        string          `json:"project_id,omitempty"`
	ProjectPath      string          `json:"project_path,omitempty"`
	OccurredAt       time.Time       `json:"occurred_at"`
	Timezone         string          `json:"timezone,omitempty"`
	LocalDate        string          `json:"local_date,omitempty"`
	AgentID          string          `json:"agent_id"`
	AgentKind        string          `json:"agent_kind,omitempty"`
	AgentName        string          `json:"agent_name,omitempty"`
	TaskID           string          `json:"task_id,omitempty"`
	Purpose          string          `json:"purpose,omitempty"`
	TurnID           uint64          `json:"turn_id,omitzero"`
	SelectedModelRef string          `json:"selected_model_ref,omitempty"`
	RunningModelRef  string          `json:"running_model_ref,omitempty"`
	Provider         string          `json:"provider,omitempty"`
	ModelID          string          `json:"model_id,omitempty"`
	UsageRaw         UsageSnapshot   `json:"usage_raw"`
	BillingUsage     BillingUsage    `json:"billing_usage"`
	Cost             UsageCost       `json:"cost"`
	PricingSnapshot  PricingSnapshot `json:"pricing_snapshot"`
	// RequestNs is the successful attempt's wall-clock duration and
	// FirstOutputNs the first-visible-output latency, both int64 nanoseconds.
	// A failed attempt can carry FirstOutputNs without a request duration.
	RequestNs     int64 `json:"request_ns,omitzero"`
	FirstOutputNs int64 `json:"first_output_ns,omitzero"`
	// FirstOutputOnly records timing for a discarded attempt without changing
	// usage, call counts, or the agent's last known model.
	FirstOutputOnly bool              `json:"first_output_only,omitzero"`
	Diagnostic      map[string]string `json:"diagnostic,omitempty"`
}

// AgentModelRefs is the last known selected and effective model for an agent.
type AgentModelRefs struct {
	Selected string
	Running  string
}

// UsageAggregate is a rollup used in usage-summary.json.
type UsageAggregate struct {
	LLMCalls            int64   `json:"llm_calls"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens,omitzero"`
	CacheWriteTokens    int64   `json:"cache_write_tokens,omitzero"`
	ReasoningTokens     int64   `json:"reasoning_tokens,omitzero"`
	ProviderTotalTokens int64   `json:"provider_total_tokens,omitzero"`
	BillingTotalTokens  int64   `json:"billing_total_tokens,omitzero"`
	TotalCost           float64 `json:"total_cost"`
	// Throughput and first-output sums fold only main-agent chat requests
	// with measured timing, consistently across every summary grouping.
	// ThroughputTokens is the output token sum over throughput samples —
	// deliberately independent of OutputTokens, which spans every agent and
	// purpose. GenerationNs sums first-output-to-completion intervals.
	// Summary persistence and range slicing merge sums, never rates.
	ThroughputTokens   int64 `json:"throughput_tokens,omitzero"`
	GenerationNs       int64 `json:"generation_ns,omitzero"`
	ThroughputSamples  int64 `json:"throughput_samples,omitzero"`
	FirstOutputTotalNs int64 `json:"first_output_total_ns,omitzero"`
	FirstOutputSamples int64 `json:"first_output_samples,omitzero"`
}

// SessionUsageSummary is the materialized session-level view of usage.jsonl.
type SessionUsageSummary struct {
	SessionID     string    `json:"session_id"`
	ProjectID     string    `json:"project_id,omitempty"`
	ProjectPath   string    `json:"project_path,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	LastUpdatedAt time.Time `json:"last_updated_at"`
	LastEventID   string    `json:"last_event_id,omitempty"`
	EventCount    int64     `json:"event_count,omitzero"`
	Timezone      string    `json:"timezone,omitempty"`
	// FirstUserMessage previews the head of the current transcript. It is
	// synthetic — flagged by FirstUserMessageIsCompactionSummary — when it was
	// not typed by the user: after a compaction it is the checkpoint itself,
	// and when a rebuild or an adopt had to derive it from the transcript it
	// names the first prompt *after* that checkpoint, i.e. a mid-session one.
	// A synthetic preview is still shown to identify the session, but nothing
	// may treat it as a record of the user's first request.
	FirstUserMessage                    string `json:"first_user_message,omitempty"`
	FirstUserMessageIsCompactionSummary bool   `json:"first_user_message_is_compaction_summary,omitzero"`
	// OriginalFirstUserMessage is the user's first request, preserved across
	// compaction. It is only ever filled from a source that observed the
	// pre-compaction head, never re-derived from a replaced transcript.
	OriginalFirstUserMessage string                                `json:"original_first_user_message,omitempty"`
	Status                   string                                `json:"status,omitempty"`
	UsageTotal               UsageAggregate                        `json:"usage_total"`
	ByProvider               map[string]*UsageAggregate            `json:"by_provider,omitempty"`
	ByModelRef               map[string]*UsageAggregate            `json:"by_model_ref,omitempty"`
	ByAgent                  map[string]*UsageAggregate            `json:"by_agent,omitempty"`
	ByPurpose                map[string]*UsageAggregate            `json:"by_purpose,omitempty"`
	ByDate                   map[string]*UsageAggregate            `json:"by_date,omitempty"`
	ByDateModelRef           map[string]map[string]*UsageAggregate `json:"by_date_model_ref,omitempty"`
	ByDateAgent              map[string]map[string]*UsageAggregate `json:"by_date_agent,omitempty"`
}

// SessionUsageSummaryFileName is the cached per-session usage rollup written
// next to usage.jsonl. Its modification time doubles as a "last active" signal
// for session ordering, so callers outside this package reference it by name.
const SessionUsageSummaryFileName = "usage-summary.json"

// usageSummaryWriteInterval debounces the usage-summary.json rewrite: steady-
// state appends mutate the in-memory summary and only hit the disk once per
// interval. A pending summary stays in memory until the next append past the
// interval, Sync, Seal, or Close. The session picker sees the cached summary
// until then; reports replay stale summaries without writing. The owning
// ledger writes immediately when rebuilding or explicitly reconciling.
const usageSummaryWriteInterval = time.Second

// UsageLedger manages append-only usage.jsonl and usage-summary.json.
type UsageLedger struct {
	mu          sync.RWMutex
	sessionDir  string
	projectPath string
	projectID   string
	// firstUserMessage mirrors a recorded, non-synthetic preview only. A
	// checkpoint text must never land here: firstUserMessageLocked reports a
	// mirrored preview without the synthetic flag, so a summary rebuild reading
	// it there would record the checkpoint text as a user prompt. See
	// rewriteFirstUserMessage.
	firstUserMessage         string
	originalFirstUserMessage string // never overwritten after initial set
	eventSeq                 uint64
	summaryLoaded            bool
	summary                  *SessionUsageSummary
	// summaryDirty records that the in-memory summary carries aggregate events
	// that are not on disk yet; syncLocked flushes it before the fsync.
	summaryDirty     bool
	lastSummaryWrite time.Time
	// summaryCursorPrimed records that a full ledger scan (restore's evidence
	// pass) already observed the last aggregate event, so ensureSummaryLocked
	// can decide freshness without re-reading the file. Primed by the owner
	// before the ledger is shared with appenders.
	summaryCursorPrimed bool
	primedLastEventID   string
	// file caches the open usage.jsonl handle; guarded by mu. Dropped and
	// reopened on write errors.
	file *os.File
	// closed records that the owner released this ledger (session switch or
	// restore). Late writers legitimately still reach it — a walltime segment
	// holds the ledger it started under — so appends keep working, but the
	// handle is no longer cached: nothing would ever close it again.
	closed      bool
	sealed      bool
	reconciling bool
	failures    []ledgerFailure
	closeErr    error
}

// NewUsageLedger creates a ledger bound to one session directory.
func NewUsageLedger(sessionDir, projectPath string) *UsageLedger {
	return &UsageLedger{
		sessionDir:  sessionDir,
		projectPath: strings.TrimSpace(projectPath),
		projectID:   ProjectIDForPath(projectPath),
	}
}

// PrimeSummaryCursor records the last aggregate event ID a full ledger scan
// already observed (restore's evidence pass), so the first append can decide
// summary freshness against that cursor instead of re-reading usage.jsonl.
// Call it before the ledger is shared with appenders. The cursor is consumed
// by the first summary freshness check: later checks re-read usage.jsonl, so
// events appended after priming can never make the stale cursor match the
// on-disk summary and adopt a summary that misses them.
func (l *UsageLedger) PrimeSummaryCursor(eventID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.summaryCursorPrimed = true
	l.primedLastEventID = eventID
}

// LoadSessionUsageSummary reads a fresh summary without modifying the session.
// Only the owning ledger may replace the cache on disk.
func LoadSessionUsageSummary(sessionDir string) (*SessionUsageSummary, error) {
	l := NewUsageLedger(sessionDir, "")
	summary, fresh, err := l.readCachedSummaryLocked()
	if err != nil {
		return nil, err
	}
	if fresh {
		l.adoptSummaryLocked(summary)
		return summary, nil
	}
	return l.replaySummaryLocked(summary)
}

// CachedSessionUsageMetadata is the summary subset needed by high-fanout
// session pickers. Keeping this shape small avoids decoding the full model,
// agent, and date aggregate maps for every session directory.
type CachedSessionUsageMetadata struct {
	LastUpdatedAt                       time.Time `json:"last_updated_at"`
	FirstUserMessage                    string    `json:"first_user_message,omitempty"`
	FirstUserMessageIsCompactionSummary bool      `json:"first_user_message_is_compaction_summary,omitzero"`
	OriginalFirstUserMessage            string    `json:"original_first_user_message,omitempty"`
}

// LoadCachedSessionUsageMetadata loads the picker metadata directly from the
// cached summary without checking usage.jsonl freshness or rebuilding it.
func LoadCachedSessionUsageMetadata(sessionDir string) (CachedSessionUsageMetadata, error) {
	data, err := os.ReadFile(filepath.Join(sessionDir, SessionUsageSummaryFileName))
	if err != nil {
		return CachedSessionUsageMetadata{}, err
	}
	var metadata CachedSessionUsageMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return CachedSessionUsageMetadata{}, err
	}
	return metadata, nil
}

// SetFirstUserMessage records the first user message preview for future summary writes.
// It also sets OriginalFirstUserMessage, which is never overwritten by compaction.
func (l *UsageLedger) SetFirstUserMessage(content string) error {
	preview := usageFirstUserPreview(content)
	if preview == "" {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	summary, err := l.ensureSummaryLocked()
	if err != nil {
		return err
	}
	if summary != nil && summary.FirstUserMessage != "" {
		if summary.OriginalFirstUserMessage == "" && !summary.FirstUserMessageIsCompactionSummary {
			// A preview recorded after a compaction checkpoint is a mid-session
			// prompt even when the synthetic flag was lost. Promoting it would
			// freeze that prompt as the original request. Persist the flag so
			// later calls do not rescan the transcript.
			if _, headIsCompactionSummary := l.scanFirstUserMessageLocked(); headIsCompactionSummary {
				summary.FirstUserMessageIsCompactionSummary = true
				l.firstUserMessage = ""
				return l.writeSummaryLocked(summary)
			}
			summary.OriginalFirstUserMessage = summary.FirstUserMessage
			l.originalFirstUserMessage = summary.OriginalFirstUserMessage
			return l.writeSummaryLocked(summary)
		}
		return nil
	}

	if l.firstUserMessage != "" {
		return nil
	}
	l.firstUserMessage = preview
	if l.originalFirstUserMessage == "" {
		l.originalFirstUserMessage = preview
	}
	if l.summaryLoaded && l.summary != nil {
		if l.summary.FirstUserMessage == "" {
			l.summary.FirstUserMessage = preview
		}
		if l.summary.OriginalFirstUserMessage == "" {
			l.summary.OriginalFirstUserMessage = preview
		}
		return l.writeSummaryLocked(l.summary)
	}
	return nil
}

// RewriteFirstUserMessage replaces the cached first-user preview and updates
// usage-summary.json so session lists stay in sync after session rewrites.
// Passing empty content means the rewritten transcript has no user-authored
// prompt left; both the preview and the preserved original are then cleared.
func (l *UsageLedger) RewriteFirstUserMessage(content string) error {
	return l.rewriteFirstUserMessage(content, "", false)
}

// RewriteFirstUserMessageWithOriginalForCompaction behaves like
// RewriteFirstUserMessage but marks the rewritten first-user preview synthetic
// and lets the caller seed OriginalFirstUserMessage when neither the ledger nor
// the on-disk summary has it set yet. Both callers rewrite a transcript whose
// head sits behind a compaction checkpoint: the compaction rewrite captures the
// original first user message before main.jsonl is replaced with the summary,
// and an in-place tail edit on a compacted prefix cannot witness it either. A
// synthetic preview names a mid-session prompt, so no later call may promote it
// to the original; otherwise the transcript fallback would read the checkpoint
// — or the prompt after it — as that original.
func (l *UsageLedger) RewriteFirstUserMessageWithOriginalForCompaction(content, originalHint string) error {
	return l.rewriteFirstUserMessage(content, originalHint, true)
}

// RewriteFirstUserMessageWithOriginal behaves like RewriteFirstUserMessage but
// lets the caller seed OriginalFirstUserMessage when neither the ledger nor the
// on-disk summary has it set yet. Callers pass a hint when the rewritten
// transcript cannot witness the original request any more — an in-place tail
// edit whose prefix starts with a compaction checkpoint — so the fallback
// below is not asked to name it from a post-checkpoint prompt.
func (l *UsageLedger) RewriteFirstUserMessageWithOriginal(content, originalHint string) error {
	return l.rewriteFirstUserMessage(content, originalHint, false)
}

func (l *UsageLedger) rewriteFirstUserMessage(content, originalHint string, firstUserIsCompactionSummary bool) error {
	preview := usageFirstUserPreview(content)
	originalPreview := usageFirstUserPreview(originalHint)

	l.mu.Lock()
	defer l.mu.Unlock()

	summary, err := l.ensureSummaryLocked()
	if err != nil {
		return err
	}
	// An empty preview means the rewritten transcript holds no user-authored
	// prompt anymore: the in-place tail edit (ee chord) dropped the session's
	// only user message, so nothing is left to describe. The preserved
	// OriginalFirstUserMessage names exactly that removed message, so it has to
	// be dropped with it — session lists prefer the original over the current
	// preview, and keeping it would advertise a prompt the transcript no longer
	// contains. The next submitted prompt seeds both previews again via
	// SetFirstUserMessage.
	if preview == "" && !firstUserIsCompactionSummary {
		l.firstUserMessage = ""
		l.originalFirstUserMessage = ""
		summary.FirstUserMessage = ""
		summary.FirstUserMessageIsCompactionSummary = false
		summary.OriginalFirstUserMessage = ""
		return l.writeSummaryLocked(summary)
	}
	if l.originalFirstUserMessage == "" && summary != nil {
		l.originalFirstUserMessage = summary.OriginalFirstUserMessage
	}
	if l.originalFirstUserMessage == "" && originalPreview != "" {
		l.originalFirstUserMessage = originalPreview
	}
	// Only a non-compaction rewrite may fall back to the transcript, and only
	// when that transcript still starts with a real prompt. The compaction
	// rewrite runs *after* main.jsonl has been replaced by the checkpoint, so a
	// scan for the first user-authored message names the first prompt after it.
	// The same trap waits for a later in-place tail edit (firstUserIsCompaction
	// Summary is false there, because the prefix does hold a real prompt), so
	// the head check is what keeps this branch honest: the cached mirror is not
	// a substitute, since it can itself hold the checkpoint text the compaction
	// rewrite recorded as the preview.
	headIsCompactionSummary := firstUserIsCompactionSummary
	if l.originalFirstUserMessage == "" && !firstUserIsCompactionSummary {
		scanned, scannedPastCheckpoint := l.scanFirstUserMessageLocked()
		if scannedPastCheckpoint {
			headIsCompactionSummary = true
		} else {
			l.originalFirstUserMessage = scanned
		}
	}
	// A rewritten preview that is not itself the original request must not
	// later be promoted by SetFirstUserMessage / adoptSummaryLocked. After an
	// in-place tail edit on a compacted prefix the preview is a real
	// mid-session prompt, but nothing observed the pre-compaction head, so
	// Original stays empty. Marking that preview synthetic is what keeps
	// those later writers honest. When the original is already known the
	// preview can stay a plain prompt.
	previewIsSynthetic := firstUserIsCompactionSummary || (l.originalFirstUserMessage == "" && headIsCompactionSummary)
	if previewIsSynthetic {
		// A synthetic preview must not enter the mirror: firstUserMessageLocked
		// reports a mirrored preview without the synthetic flag, and a rebuild
		// that reads it there would record it as a user prompt.
		l.firstUserMessage = ""
	} else {
		l.firstUserMessage = preview
	}
	summary.FirstUserMessage = preview
	summary.FirstUserMessageIsCompactionSummary = previewIsSynthetic
	if summary.OriginalFirstUserMessage == "" {
		summary.OriginalFirstUserMessage = l.originalFirstUserMessage
	}
	return l.writeSummaryLocked(summary)
}

// Summary returns the cached session summary, rebuilding it from the ledger when needed.
func (l *UsageLedger) Summary() (*SessionUsageSummary, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	summary, err := l.ensureSummaryLocked()
	if err != nil {
		return nil, err
	}
	return cloneUsageSummary(summary), nil
}

// BuildSessionStats rebuilds runtime SessionStats from usage.jsonl.
func (l *UsageLedger) BuildSessionStats() (SessionStats, int64, error) {
	stats, eventCount, _, err := l.BuildSessionStatsWithAgentModelRefs()
	return stats, eventCount, err
}

// sessionScanResult holds everything rebuilt from one usage.jsonl scan. Keep
// restore and picker paths to a single pass instead of one scan per stat type.
type sessionScanResult struct {
	stats SessionStats
	count int64
	refs  map[string]AgentModelRefs
	// lastAggregateEventID is the last non-walltime event ID the scan saw,
	// the same cursor readLastCompleteUsageEvent would produce; reuse it to
	// prime a ledger's summary freshness without a second pass.
	lastAggregateEventID string
	walltime             map[string]*WalltimeStats
}

// scanSessionEvidence rebuilds token/cost stats, latest per-agent model refs,
// walltime bookkeeping, and the scanned event count in one pass over the
// ledger. Callers must hold l.mu.
func (l *UsageLedger) scanSessionEvidence() (*sessionScanResult, error) {
	res := &sessionScanResult{
		stats: SessionStats{
			ByModel: make(map[string]*ModelStats),
			ByAgent: make(map[string]*AgentStats),
		},
		refs:     make(map[string]AgentModelRefs),
		walltime: make(map[string]*WalltimeStats),
	}
	err := scanUsageEvents(l.usagePath(), func(evt UsageEvent) {
		res.count++
		agentID := normalizeAgentID(evt.AgentID)
		if !evt.FirstOutputOnly {
			ref := res.refs[agentID]
			if selected := strings.TrimSpace(evt.SelectedModelRef); selected != "" {
				ref.Selected = selected
			}
			if running := strings.TrimSpace(evt.RunningModelRef); running != "" {
				ref.Running = running
			}
			res.refs[agentID] = ref
		}
		// Walltime events are diagnostic bookkeeping: fold into walltime, do
		// not count as LLM calls.
		if IsWalltimePurpose(evt.Purpose) {
			ws := res.walltime[agentID]
			if ws == nil {
				ws = &WalltimeStats{}
				res.walltime[agentID] = ws
			}
			if ns, ok := parseDiagnosticNs(evt.Diagnostic); ok {
				addWalltimeDuration(ws, evt.Purpose, time.Duration(ns))
			}
			return
		}
		res.lastAggregateEventID = evt.EventID
		// Diagnostic events advance the count cursor and model refs but are
		// not LLM calls; keep them out of the aggregated stats. The one
		// exception is the compaction-lifecycle purpose, which folds into the
		// dedicated bucket so restore surfaces the same compaction frequency
		// the runtime tracker accumulates (mirrors UsageTracker.AddUsageEvent).
		if IsDiagnosticUsagePurpose(evt.Purpose) {
			if evt.Purpose == UsagePurposeCompactionLifecycle {
				key := compactionLifecycleKey(evt)
				if res.stats.CompactionLifecycle == nil {
					res.stats.CompactionLifecycle = make(map[string]int64)
				}
				res.stats.CompactionLifecycle[key]++
			}
			return
		}
		res.stats.applyUsage(eventContribution(evt))
	})
	return res, err
}

// BuildSessionStatsWithAgentModelRefs rebuilds runtime stats and the latest
// selected/running model refs per agent in one ledger scan.
func (l *UsageLedger) BuildSessionStatsWithAgentModelRefs() (SessionStats, int64, map[string]AgentModelRefs, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	res, err := l.scanSessionEvidence()
	if err != nil {
		return SessionStats{}, 0, nil, err
	}
	return res.stats, res.count, res.refs, nil
}

// BuildSessionEvidence rebuilds token/cost stats, model refs, walltime, and
// the event count in a single ledger scan. Restore uses this so it never
// parses usage.jsonl twice.
func (l *UsageLedger) BuildSessionEvidence() (SessionStats, int64, map[string]AgentModelRefs, map[string]*WalltimeStats, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	res, err := l.scanSessionEvidence()
	if err != nil {
		return SessionStats{}, 0, nil, nil, "", err
	}
	return res.stats, res.count, res.refs, res.walltime, res.lastAggregateEventID, nil
}

// Close releases the cached descriptor and reports synchronization failures.
func (l *UsageLedger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return l.closeErr
	}
	l.closeErr = l.syncLocked()
	l.closed = true
	if l.file != nil {
		l.closeErr = errors.Join(l.closeErr, l.file.Close())
		l.file = nil
	}
	return l.closeErr
}

// Seal rejects new producers while allowing failed writes to be reconciled.
// It first flushes a debounced summary, the last summary write this producer
// owns; a failed flush only leaves the successor to rebuild from usage.jsonl.
func (l *UsageLedger) Seal() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.flushSummaryLocked(); err != nil {
		log.Warnf("flush usage summary before seal failed session=%v error=%v", l.sessionDir, err)
	}
	l.sealed = true
}

// Sync preserves earlier append failures until explicit RetryWrites succeeds.
func (l *UsageLedger) Sync() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.syncLocked()
}

// flushSummaryLocked writes a debounced summary, if any.
func (l *UsageLedger) flushSummaryLocked() error {
	if !l.summaryDirty || l.summary == nil {
		return nil
	}
	if err := l.writeSummaryLocked(l.summary); err != nil {
		return fmt.Errorf("flush usage summary: %w", err)
	}
	l.summaryDirty = false
	l.lastSummaryWrite = time.Now()
	return nil
}

func (l *UsageLedger) syncLocked() error {
	var errs []error
	for _, failure := range l.failures {
		errs = append(errs, failure.err)
	}
	// Flush a debounced summary before the fsync so the durable state covers
	// everything the in-memory summary already carries. Seal flushes it
	// before handing ownership over.
	if !l.sealed {
		if err := l.flushSummaryLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	if l.file != nil {
		if err := l.file.Sync(); err != nil {
			errs = append(errs, fmt.Errorf("sync usage ledger: %w", err))
		}
	}
	for _, path := range []string{l.usagePath(), l.summaryPath()} {
		f, err := privatefs.OpenFile(l.sessionDir, path, os.O_RDWR)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, f.Sync(), f.Close())
	}
	if err := privatefs.SyncDir(l.sessionDir); err != nil {
		errs = append(errs, fmt.Errorf("sync usage directory: %w", err))
	}
	return errors.Join(errs...)
}

type ledgerFailure struct {
	event               UsageEvent
	err                 error
	retrySafe, appended bool
}
type ledgerWriteError struct {
	cause               error
	retrySafe, appended bool
}

func (e *ledgerWriteError) Error() string { return e.cause.Error() }
func (e *ledgerWriteError) Unwrap() error { return e.cause }

// RetryWrites only repeats writes proven not to have appended any bytes.
// Already appended events repair their derived summary without appending again.
func (l *UsageLedger) RetryWrites() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return fmt.Errorf("usage ledger is closed")
	}
	for _, failure := range l.failures {
		if !failure.retrySafe {
			return failure.err
		}
	}
	l.reconciling = true
	defer func() { l.reconciling = false }()
	pending := l.failures
	l.failures = nil
	blocked := false
	for _, failure := range pending {
		if blocked {
			l.failures = append(l.failures, failure)
			continue
		}
		var err error
		if failure.appended {
			l.summary, err = l.rebuildSummaryLocked(l.summary)
			l.summaryLoaded = err == nil
			if err != nil {
				err = &ledgerWriteError{cause: err, retrySafe: true, appended: true}
			}
		} else {
			err = l.appendEventLocked(failure.event)
		}
		if err != nil {
			l.recordFailureLocked(failure.event, err)
			blocked = true
		}
	}
	return l.syncLocked()
}

func (l *UsageLedger) recordFailureLocked(event UsageEvent, err error) {
	failure := ledgerFailure{event: event, err: err}
	if writeErr, ok := errors.AsType[*ledgerWriteError](err); ok {
		failure.retrySafe, failure.appended = writeErr.retrySafe, writeErr.appended
	}
	l.failures = append(l.failures, failure)
}

// AppendEvent appends one usage event and refreshes usage-summary.json.
func (l *UsageLedger) AppendEvent(event UsageEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	event = l.prepareEventLocked(event)
	if l.sealed {
		err := &ledgerWriteError{cause: fmt.Errorf("usage ledger producer is sealed"), retrySafe: true}
		l.recordFailureLocked(event, err)
		return err
	}
	if len(l.failures) > 0 {
		err := &ledgerWriteError{cause: fmt.Errorf("usage append blocked by earlier persistence failure"), retrySafe: true}
		l.recordFailureLocked(event, err)
		return err
	}
	err := l.appendEventLocked(event)
	if err != nil {
		l.recordFailureLocked(event, err)
	}
	return err
}

func (l *UsageLedger) appendEventLocked(event UsageEvent) error {
	data, err := jsonx.Marshal(event)
	if err != nil {
		return &ledgerWriteError{cause: fmt.Errorf("marshal usage event: %w", err), retrySafe: true}
	}
	data = append(data, '\n')

	// Walltime bookkeeping events never enter the token/cost summary (their
	// applyUsageEvent pass is a no-op), so refreshing usage-summary.json for
	// them would be a full read-rewrite per segment with zero effect. Skip the
	// summary path entirely; the ledger line itself is still appended.
	if IsWalltimePurpose(event.Purpose) {
		if err := l.appendLedgerLineLocked(data); err != nil {
			return err
		}
		return nil
	}

	summary, summaryErr := l.ensureSummaryLocked()

	if err := l.appendLedgerLineLocked(data); err != nil {
		return err
	}

	if summaryErr != nil {
		l.summaryLoaded = false
		l.summary = nil
		rebuilt, err := l.rebuildSummaryLocked(summary)
		if err != nil {
			return &ledgerWriteError{cause: fmt.Errorf("rebuild usage summary: %w", err), retrySafe: true, appended: true}
		}
		l.summary = rebuilt
		l.summaryLoaded = true
		return nil
	}

	applyUsageEvent(summary, event)
	// Steady-state summary writes are debounced: the in-memory summary is
	// already current for every reader, and syncLocked flushes the pending
	// state before the ledger closes.
	if !l.lastSummaryWrite.IsZero() && time.Since(l.lastSummaryWrite) < usageSummaryWriteInterval {
		l.summaryDirty = true
		l.summary = summary
		l.summaryLoaded = true
		return nil
	}
	if err := l.writeSummaryLocked(summary); err != nil {
		l.summaryLoaded = false
		l.summary = nil
		return &ledgerWriteError{cause: fmt.Errorf("write usage summary: %w", err), retrySafe: true, appended: true}
	}
	l.summary = summary
	l.summaryLoaded = true
	l.summaryDirty = false
	l.lastSummaryWrite = time.Now()
	return nil
}

// appendLedgerLineLocked appends one marshaled event line to usage.jsonl.
// The file handle is cached on the ledger (the ledger is per-session, and the
// session dir is fixed at construction), so an event costs one write syscall
// instead of an EnsureDir walk plus open/write/close per event. Callers must
// hold l.mu.
func (l *UsageLedger) appendLedgerLineLocked(data []byte) error {
	if l.closed {
		f, err := privatefs.OpenFile(l.sessionDir, l.usagePath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND)
		if err != nil {
			return &ledgerWriteError{cause: err, retrySafe: true}
		}
		n, writeErr := f.Write(data)
		if writeErr == nil && n != len(data) {
			writeErr = io.ErrShortWrite
		}
		closeErr := f.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return &ledgerWriteError{cause: err, retrySafe: n == 0}
		}
		return nil
	}
	if l.file == nil {
		f, err := privatefs.OpenFile(l.sessionDir, l.usagePath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND)
		if err != nil {
			return &ledgerWriteError{cause: fmt.Errorf("open usage ledger: %w", err), retrySafe: true}
		}
		l.file = f
	}
	n, err := l.file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		closeErr := l.file.Close()
		l.file = nil
		return &ledgerWriteError{cause: errors.Join(fmt.Errorf("append usage ledger: %w", err), closeErr), retrySafe: n == 0}
	}
	return nil
}

func (l *UsageLedger) prepareEventLocked(event UsageEvent) UsageEvent {
	if strings.TrimSpace(event.EventID) == "" {
		l.eventSeq++
		event.EventID = fmt.Sprintf("%d-%06d", time.Now().UnixNano(), l.eventSeq)
	}
	if strings.TrimSpace(event.SessionID) == "" {
		event.SessionID = filepath.Base(l.sessionDir)
	}
	if strings.TrimSpace(event.ProjectPath) == "" {
		event.ProjectPath = l.projectPath
	}
	if strings.TrimSpace(event.ProjectID) == "" {
		event.ProjectID = ProjectIDForPath(event.ProjectPath)
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now()
	}
	if event.Timezone == "" {
		event.Timezone = event.OccurredAt.Location().String()
	}
	if event.LocalDate == "" {
		event.LocalDate = event.OccurredAt.In(event.OccurredAt.Location()).Format("2006-01-02")
	}
	if event.RunningModelRef == "" {
		event.RunningModelRef = event.SelectedModelRef
	}
	if event.Provider == "" || event.ModelID == "" {
		event.Provider, event.ModelID = SplitModelRef(event.RunningModelRef)
	}
	if event.AgentID == "" {
		event.AgentID = identity.MainAgentID
	}
	event.BillingUsage = NormalizeBillingUsage(event.UsageRaw)
	if event.Cost.Currency == "" {
		event.Cost.Currency = "USD"
	}
	if event.PricingSnapshot.Source == "" {
		event.PricingSnapshot.Source = "config"
	}
	if event.ProjectPath != "" && l.projectPath == "" {
		l.projectPath = event.ProjectPath
	}
	if event.ProjectID != "" && l.projectID == "" {
		l.projectID = event.ProjectID
	}
	return event
}

func (l *UsageLedger) ensureSummaryLocked() (*SessionUsageSummary, error) {
	if l.summaryLoaded && l.summary != nil {
		return l.summary, nil
	}

	summary, fresh, err := l.readCachedSummaryLocked()
	if err != nil {
		return nil, err
	}
	if fresh {
		l.adoptSummaryLocked(summary)
		return l.summary, nil
	}
	rebuilt, err := l.rebuildSummaryLocked(summary)
	if err != nil {
		return nil, err
	}
	l.summary = rebuilt
	l.summaryLoaded = true
	return rebuilt, nil
}

func (l *UsageLedger) readCachedSummaryLocked() (*SessionUsageSummary, bool, error) {
	summary, summaryErr := readUsageSummaryFile(l.summaryPath())
	var lastEventID string
	var hasLastEvent bool
	if l.summaryCursorPrimed {
		// The evidence scan already walked this exact ledger file; reuse its
		// cursor instead of a second full pass. Consume it: the cursor is a
		// snapshot taken before any append, so a later ensure must re-read the
		// file — otherwise a failed summary write would leave the stale cursor
		// matching the stale on-disk summary and adopt a summary that misses
		// the appended events.
		lastEventID, hasLastEvent = l.primedLastEventID, l.primedLastEventID != ""
		l.summaryCursorPrimed = false
		l.primedLastEventID = ""
	} else {
		lastEvent, ok, err := readLastCompleteUsageEvent(l.usagePath())
		if err != nil {
			return nil, false, err
		}
		lastEventID, hasLastEvent = lastEvent.EventID, ok
	}
	if summaryErr != nil && !os.IsNotExist(summaryErr) && !hasLastEvent {
		return nil, false, fmt.Errorf("read usage summary: %w", summaryErr)
	}
	return summary, summary != nil && (!hasLastEvent || summary.LastEventID == lastEventID), nil
}

func (l *UsageLedger) rebuildSummaryLocked(previous *SessionUsageSummary) (*SessionUsageSummary, error) {
	summary, err := l.replaySummaryLocked(previous)
	if err != nil {
		return nil, err
	}
	if err := l.writeSummaryLocked(summary); err != nil {
		return nil, err
	}
	return summary, nil
}

// replaySummaryLocked recomputes the summary by replaying usage.jsonl. The
// ledger records token/cost aggregates only — no first-user metadata — so that
// metadata is carried over from the state this rebuild replaces instead of
// being re-derived; see carryFirstUserMetadataLocked for why re-deriving it
// from the transcript is not an option.
//
// previous is the summary the rebuild replaces (the one ensureSummaryLocked
// read, or nil when there was none).
func (l *UsageLedger) replaySummaryLocked(previous *SessionUsageSummary) (*SessionUsageSummary, error) {
	summary := l.newEmptySummaryLocked()
	err := scanUsageEvents(l.usagePath(), func(evt UsageEvent) {
		applyUsageEvent(summary, evt)
	})
	if err != nil {
		return nil, err
	}
	if previous == nil {
		// ensureSummaryLocked can fail before it hands the summary it read
		// over; the file is still the last durable record of the metadata, so
		// read it here rather than silently dropping what only a transcript
		// scan could stand in for.
		if cached, readErr := readUsageSummaryFile(l.summaryPath()); readErr == nil {
			previous = cached
		}
	}
	l.carryFirstUserMetadataLocked(summary, previous)
	return summary, nil
}

// carryFirstUserMetadataLocked fills a rebuilt summary's first-user metadata
// from whatever already knows it: the summary being replaced, then the
// in-memory mirrors, and only as a last resort a scan of main.jsonl. Callers
// must not reorder those — the scan is the weakest source, not the strongest.
//
// The scan must never feed OriginalFirstUserMessage. Once a session has been
// compacted its transcript starts with a checkpoint, so a scan for the first
// user-authored message names the first prompt *after* it; promoting that to
// the original request would be permanent, because session lists prefer the
// original over the current preview and every later checkpoint copies it
// forward as its "Original request:" anchor.
func (l *UsageLedger) carryFirstUserMetadataLocked(summary, previous *SessionUsageSummary) {
	if summary == nil {
		return
	}
	if previous != nil {
		summary.FirstUserMessage = strings.TrimSpace(previous.FirstUserMessage)
		summary.FirstUserMessageIsCompactionSummary = previous.FirstUserMessageIsCompactionSummary
		summary.OriginalFirstUserMessage = strings.TrimSpace(previous.OriginalFirstUserMessage)
	}
	if summary.FirstUserMessage == "" {
		// The in-memory mirror first, then the transcript scan it falls back
		// to. This is the only place a scanned preview may enter a summary, and
		// a scan that ran past a compaction checkpoint marks what it found
		// synthetic: that preview names a mid-session prompt, so nothing may
		// mistake it for a recorded one.
		if preview, headIsCompactionSummary := l.firstUserMessageLocked(); preview != "" {
			summary.FirstUserMessage = preview
			summary.FirstUserMessageIsCompactionSummary = headIsCompactionSummary
		}
	}
	if summary.OriginalFirstUserMessage == "" {
		summary.OriginalFirstUserMessage = l.originalFirstUserMessage
	}
	// Mirror the result onto the in-memory fields exactly as adoptSummaryLocked
	// does, so a later SetFirstUserMessage sees the same state it would have
	// seen had the summary been adopted instead of rebuilt.
	if summary.FirstUserMessage != "" {
		if summary.FirstUserMessageIsCompactionSummary {
			l.firstUserMessage = ""
		} else {
			l.firstUserMessage = summary.FirstUserMessage
		}
	}
	if summary.OriginalFirstUserMessage != "" {
		l.originalFirstUserMessage = summary.OriginalFirstUserMessage
	}
}

func (l *UsageLedger) adoptSummaryLocked(summary *SessionUsageSummary) {
	if summary == nil {
		return
	}
	// cachedFirstUser is the preview the summary actually recorded, before the
	// transcript fallback below. Only a recorded preview may seed the original
	// request: a preview derived by scanning the transcript is not safe for
	// that, because the transcript may already have been replaced by a
	// compaction checkpoint, in which case the scan names the first prompt
	// *after* it. An original request is sticky — session lists prefer it and
	// every later checkpoint copies it forward as its "Original request:"
	// anchor — so a mid-session prompt must never enter it.
	cachedFirstUser := strings.TrimSpace(summary.FirstUserMessage)
	if summary.FirstUserMessage == "" {
		// A preview read from behind a checkpoint is marked synthetic for the
		// same reason it may not seed the original request below: it names a
		// mid-session prompt, not a recorded preview. See
		// carryFirstUserMetadataLocked.
		if preview, headIsCompactionSummary := l.firstUserMessageLocked(); preview != "" {
			summary.FirstUserMessage = preview
			summary.FirstUserMessageIsCompactionSummary = headIsCompactionSummary
		}
	}
	if summary.FirstUserMessage != "" {
		if summary.FirstUserMessageIsCompactionSummary {
			l.firstUserMessage = ""
		} else {
			l.firstUserMessage = summary.FirstUserMessage
		}
	}
	if summary.OriginalFirstUserMessage != "" {
		l.originalFirstUserMessage = summary.OriginalFirstUserMessage
	} else if l.originalFirstUserMessage == "" && cachedFirstUser != "" && !summary.FirstUserMessageIsCompactionSummary {
		l.originalFirstUserMessage = cachedFirstUser
	}
	if summary.SessionID == "" {
		summary.SessionID = filepath.Base(l.sessionDir)
	}
	if summary.ProjectPath == "" {
		summary.ProjectPath = l.projectPath
	}
	if summary.ProjectID == "" {
		summary.ProjectID = ProjectIDForPath(summary.ProjectPath)
	}
	if summary.Status == "" {
		summary.Status = "active"
	}
	if summary.ByProvider == nil {
		summary.ByProvider = make(map[string]*UsageAggregate)
	}
	if summary.ByModelRef == nil {
		summary.ByModelRef = make(map[string]*UsageAggregate)
	}
	if summary.ByAgent == nil {
		summary.ByAgent = make(map[string]*UsageAggregate)
	}
	if summary.ByPurpose == nil {
		summary.ByPurpose = make(map[string]*UsageAggregate)
	}
	if summary.ByDate == nil {
		summary.ByDate = make(map[string]*UsageAggregate)
	}
	if summary.ByDateModelRef == nil {
		summary.ByDateModelRef = make(map[string]map[string]*UsageAggregate)
	}
	if summary.ByDateAgent == nil {
		summary.ByDateAgent = make(map[string]map[string]*UsageAggregate)
	}
	l.summary = summary
	l.summaryLoaded = true
}

// newEmptySummaryLocked returns a summary with the aggregate maps initialized
// and no first-user metadata: replaySummaryLocked is its only caller, and that
// metadata is carried over separately by carryFirstUserMetadataLocked instead
// of being re-derived here.
func (l *UsageLedger) newEmptySummaryLocked() *SessionUsageSummary {
	return &SessionUsageSummary{
		SessionID:      filepath.Base(l.sessionDir),
		ProjectID:      l.projectID,
		ProjectPath:    l.projectPath,
		Timezone:       time.Local.String(),
		Status:         "active",
		ByProvider:     make(map[string]*UsageAggregate),
		ByModelRef:     make(map[string]*UsageAggregate),
		ByAgent:        make(map[string]*UsageAggregate),
		ByPurpose:      make(map[string]*UsageAggregate),
		ByDate:         make(map[string]*UsageAggregate),
		ByDateModelRef: make(map[string]map[string]*UsageAggregate),
		ByDateAgent:    make(map[string]map[string]*UsageAggregate),
	}
}

func (l *UsageLedger) writeSummaryLocked(summary *SessionUsageSummary) error {
	if l.sealed && !l.reconciling {
		return fmt.Errorf("usage ledger producer is sealed")
	}
	if summary == nil {
		return nil
	}
	data, err := jsonx.Marshal(summary)
	if err != nil {
		return fmt.Errorf("marshal usage summary: %w", err)
	}
	tmpPath := filepath.Join(l.sessionDir, fmt.Sprintf("usage-summary.%d.json.tmp", time.Now().UnixNano()))
	if err := privatefs.WriteFile(l.sessionDir, tmpPath, data); err != nil {
		return fmt.Errorf("write temp usage summary: %w", err)
	}
	modTime, preserve, err := l.summaryModTimeToPreserve()
	if err != nil {
		return fmt.Errorf("read usage summary timestamp: %w", err)
	}
	if preserve {
		if err := os.Chtimes(tmpPath, modTime, modTime); err != nil {
			return fmt.Errorf("restore usage summary timestamp: %w", err)
		}
	}
	if err := os.Rename(tmpPath, l.summaryPath()); err != nil {
		return fmt.Errorf("rename usage summary: %w", err)
	}
	return nil
}

// summaryModTimeToPreserve reports the existing summary timestamp when a
// rewrite must not extend a session's activity window. A non-empty transcript
// is the authoritative activity signal: keeping the derived summary's old mtime
// then prevents a rebuild from making an old session look recently active.
// Without a transcript, the summary remains the fallback activity signal and
// its mtime must advance with the rewrite.
func (l *UsageLedger) summaryModTimeToPreserve() (time.Time, bool, error) {
	main, err := os.Stat(filepath.Join(l.sessionDir, identity.MainSessionLogFilename))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	if main.Size() == 0 {
		return time.Time{}, false, nil
	}
	summary, err := os.Lstat(l.summaryPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	return summary.ModTime(), true, nil
}

func applyUsageEvent(summary *SessionUsageSummary, event UsageEvent) {
	if summary == nil {
		return
	}
	// Walltime events are skipped by AppendEvent and by the last-complete-event
	// scan that decides summary freshness. A rebuild replays every ledger line,
	// so counting them here would pin LastEventID to an event the freshness scan
	// never returns, and the summary would rebuild on every subsequent open.
	if IsWalltimePurpose(event.Purpose) {
		return
	}
	if summary.SessionID == "" {
		summary.SessionID = event.SessionID
	}
	if summary.ProjectID == "" {
		summary.ProjectID = event.ProjectID
	}
	if summary.ProjectPath == "" {
		summary.ProjectPath = event.ProjectPath
	}
	if summary.Timezone == "" {
		summary.Timezone = event.Timezone
	}
	if summary.Status == "" {
		summary.Status = "active"
	}
	if summary.CreatedAt.IsZero() {
		summary.CreatedAt = event.OccurredAt
	}
	summary.LastUpdatedAt = event.OccurredAt
	summary.LastEventID = event.EventID
	summary.EventCount++

	// Diagnostic events stay in the event log (and keep advancing the
	// EventCount/LastEventID freshness cursor above) but are excluded from
	// every aggregate: they are not LLM calls.
	if IsDiagnosticUsagePurpose(event.Purpose) {
		return
	}

	contribution := eventContribution(event)
	contribution.agentID = normalizeAgentID(contribution.agentID)
	addUsageAggregate(&summary.UsageTotal, contribution)
	addUsageAggregate(summaryGroup(summary.ByProvider, event.Provider), contribution)
	addUsageAggregate(summaryGroup(summary.ByModelRef, contribution.model), contribution)
	addUsageAggregate(summaryGroup(summary.ByAgent, contribution.agentID), contribution)
	addUsageAggregate(summaryGroup(summary.ByPurpose, usageKeyOrUnknown(event.Purpose)), contribution)
	dateKey := usageKeyOrUnknown(event.LocalDate)
	addUsageAggregate(summaryGroup(summary.ByDate, dateKey), contribution)
	addUsageAggregate(summaryNestedGroup(summary.ByDateModelRef, dateKey, contribution.model), contribution)
	addUsageAggregate(summaryNestedGroup(summary.ByDateAgent, dateKey, contribution.agentID), contribution)
}

func addUsageAggregate(dst *UsageAggregate, contribution usageContribution) {
	if dst == nil {
		return
	}
	dst.LLMCalls += contribution.calls
	billing := contribution.billing
	dst.InputTokens += billing.InputTokens
	dst.OutputTokens += contribution.raw.OutputTokens
	dst.CacheReadTokens += billing.CacheReadTokens
	dst.CacheWriteTokens += billing.CacheWriteTokens
	dst.ReasoningTokens += contribution.raw.ReasoningTokens
	// ProviderTotalTokens preserves the provider-style prompt/output total:
	// cache reads are part of the provider input count, while cache writes are
	// an additional billing bucket rather than part of that top-level count.
	dst.ProviderTotalTokens += billing.InputTokens + billing.CacheReadTokens + contribution.raw.OutputTokens
	dst.BillingTotalTokens += billing.BillingTotalTokens
	dst.TotalCost += contribution.cost
	if contribution.agentID != identity.MainAgentID {
		return
	}
	if contribution.isThroughputSample() {
		dst.ThroughputTokens += contribution.raw.OutputTokens
		dst.GenerationNs += contribution.generationNs()
		dst.ThroughputSamples++
	}
	if contribution.isFirstOutputSample() {
		dst.FirstOutputTotalNs += contribution.firstOutputNs
		dst.FirstOutputSamples++
	}
}

func summaryGroup(groups map[string]*UsageAggregate, key string) *UsageAggregate {
	if groups == nil {
		return nil
	}
	key = usageKeyOrUnknown(key)
	agg, ok := groups[key]
	if !ok {
		agg = &UsageAggregate{}
		groups[key] = agg
	}
	return agg
}

func summaryNestedGroup(groups map[string]map[string]*UsageAggregate, outerKey, innerKey string) *UsageAggregate {
	if groups == nil {
		return nil
	}
	outerKey = usageKeyOrUnknown(outerKey)
	inner, ok := groups[outerKey]
	if !ok {
		inner = make(map[string]*UsageAggregate)
		groups[outerKey] = inner
	}
	return summaryGroup(inner, innerKey)
}

func cloneUsageSummary(in *SessionUsageSummary) *SessionUsageSummary {
	if in == nil {
		return nil
	}
	out := *in
	out.ByProvider = cloneUsageAggregateMap(in.ByProvider)
	out.ByModelRef = cloneUsageAggregateMap(in.ByModelRef)
	out.ByAgent = cloneUsageAggregateMap(in.ByAgent)
	out.ByPurpose = cloneUsageAggregateMap(in.ByPurpose)
	out.ByDate = cloneUsageAggregateMap(in.ByDate)
	out.ByDateModelRef = cloneUsageAggregateNestedMap(in.ByDateModelRef)
	out.ByDateAgent = cloneUsageAggregateNestedMap(in.ByDateAgent)
	return &out
}

func cloneUsageAggregateMap(in map[string]*UsageAggregate) map[string]*UsageAggregate {
	if len(in) == 0 {
		return make(map[string]*UsageAggregate)
	}
	out := make(map[string]*UsageAggregate, len(in))
	for k, v := range in {
		if v == nil {
			continue
		}
		cp := *v
		out[k] = &cp
	}
	return out
}

func cloneUsageAggregateNestedMap(in map[string]map[string]*UsageAggregate) map[string]map[string]*UsageAggregate {
	if len(in) == 0 {
		return make(map[string]map[string]*UsageAggregate)
	}
	out := make(map[string]map[string]*UsageAggregate, len(in))
	for key, inner := range in {
		out[key] = cloneUsageAggregateMap(inner)
	}
	return out
}

func readUsageSummaryFile(path string) (*SessionUsageSummary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var summary SessionUsageSummary
	if err := decodeCurrentUsageJSON(data, &summary); err != nil {
		return nil, err
	}
	return &summary, nil
}

func readLastCompleteUsageEvent(path string) (UsageEvent, bool, error) {
	var (
		last UsageEvent
		ok   bool
	)
	err := scanUsageEvents(path, func(evt UsageEvent) {
		// Walltime bookkeeping events are appended to usage.jsonl but never
		// enter usage-summary.json. Skipping them here keeps the summary's
		// LastEventID cursor pinned to a real aggregate event, so a tail of
		// walltime segments does not force a full summary rebuild on every
		// subsequent append.
		if IsWalltimePurpose(evt.Purpose) {
			return
		}
		last = evt
		ok = true
	})
	return last, ok, err
}

func scanUsageEvents(path string, fn func(UsageEvent)) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var evt UsageEvent
		// Ledger lines are decoded permissively: fields written by other chord
		// versions (for example the removed "version" field) are ignored, and a
		// line that fails to decode is skipped instead of aborting the scan, so
		// one bad line never takes down session stats or ledger appends. The
		// summary file stays on strict decoding so schema drift still triggers
		// a rebuild from this ledger.
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			continue
		}
		// A line from a foreign schema can also decode "successfully" into all
		// defaults. Without an event ID it is not a usable event: counting it
		// would record zero-usage entries, and surfacing it as the last event
		// would make its empty ID match a stale summary's empty LastEventID
		// and freeze summary freshness.
		if strings.TrimSpace(evt.EventID) == "" {
			continue
		}
		if evt.Cost.Currency == "" {
			evt.Cost.Currency = "USD"
		}
		if evt.Provider == "" || evt.ModelID == "" {
			evt.Provider, evt.ModelID = SplitModelRef(evt.RunningModelRef)
		}
		if evt.LocalDate == "" && !evt.OccurredAt.IsZero() {
			evt.LocalDate = evt.OccurredAt.In(evt.OccurredAt.Location()).Format("2006-01-02")
		}
		fn(evt)
	}
	return scanner.Err()
}

func decodeCurrentUsageJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func usageModelKey(event UsageEvent) string {
	if ref := strings.TrimSpace(event.RunningModelRef); ref != "" {
		return ref
	}
	if event.Provider != "" && event.ModelID != "" {
		return event.Provider + "/" + event.ModelID
	}
	return usageKeyOrUnknown(event.ModelID)
}

func usageKeyOrUnknown(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	return s
}

func usageFirstUserPreview(content string) string {
	content = strings.ReplaceAll(content, "\r\n", " ")
	content = strings.ReplaceAll(content, "\n", " ")
	content = strings.ReplaceAll(content, "\r", " ")
	content = strings.TrimSpace(content)
	if utf8.RuneCountInString(content) > maxUsageSummaryFirstUserPreview {
		content = string([]rune(content)[:maxUsageSummaryFirstUserPreview]) + "…"
	}
	return content
}

// firstUserMessageLocked returns the first user message preview together with
// whether the transcript scan had to read past a compaction checkpoint to find
// it. A synthetic head means the preview names a mid-session prompt: usable as a
// display preview, never as a stand-in for the original request. Only a preview
// that is not synthetic enters the mirror; a mirrored preview is therefore
// always a recorded one, and the flag it returns for it is false. Callers must
// hold l.mu.
func (l *UsageLedger) firstUserMessageLocked() (string, bool) {
	if l.firstUserMessage != "" {
		return l.firstUserMessage, false
	}
	preview, headIsCompactionSummary := l.scanFirstUserMessageLocked()
	if preview != "" && !headIsCompactionSummary {
		l.firstUserMessage = preview
	}
	return preview, headIsCompactionSummary
}

// scanFirstUserMessageLocked reads main.jsonl and returns the preview of its
// first user-authored prompt together with whether a compaction checkpoint
// precedes that prompt. A synthetic head means the transcript was compacted, so
// the preview the scan returns is a mid-session one: usable as the current
// preview, never as the original request. Callers must hold l.mu.
func (l *UsageLedger) scanFirstUserMessageLocked() (string, bool) {
	f, err := os.Open(l.mainPath())
	if err != nil {
		return "", false
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	headIsCompactionSummary := false
	for {
		var msg message.Message
		if err := dec.Decode(&msg); err != nil {
			break
		}
		if msg.Role != message.RoleUser {
			continue
		}
		// A checkpoint ahead of every real prompt means the history was
		// compacted; whatever follows it is not the session's first request.
		if msg.IsCompactionSummary {
			headIsCompactionSummary = true
			continue
		}
		// Synthetic user-role messages must not become the original user prompt.
		if !message.IsUserAuthored(msg) {
			continue
		}
		if preview := usageFirstUserPreview(message.UserPromptPlainText(msg)); preview != "" {
			return preview, headIsCompactionSummary
		}
	}
	return "", headIsCompactionSummary
}

// OriginalFirstUserMessage returns the original first user message preview,
// preserved across compaction. Returns empty string if not yet set.
func (l *UsageLedger) OriginalFirstUserMessage() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.originalFirstUserMessage
}

func (l *UsageLedger) usagePath() string {
	return filepath.Join(l.sessionDir, "usage.jsonl")
}

func (l *UsageLedger) summaryPath() string {
	return filepath.Join(l.sessionDir, SessionUsageSummaryFileName)
}

func (l *UsageLedger) mainPath() string {
	return filepath.Join(l.sessionDir, identity.MainSessionLogFilename)
}
