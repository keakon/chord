package agent

import (
	"strings"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

type compactionProfile string

const (
	compactionProfileAuto         compactionProfile = config.CompactionProfileAuto
	compactionProfileContinuation compactionProfile = config.CompactionProfileContinuation
	compactionProfileArchival     compactionProfile = config.CompactionProfileArchival
)

func (a *MainAgent) configuredCompactionProfile() compactionProfile {
	for _, cfg := range []*config.Config{a.projectConfig, a.globalConfig} {
		if cfg == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(cfg.Context.Compaction.Profile)) {
		case config.CompactionProfileContinuation:
			return compactionProfileContinuation
		case config.CompactionProfileArchival:
			return compactionProfileArchival
		case config.CompactionProfileAuto:
			return compactionProfileAuto
		}
	}
	return compactionProfileAuto
}

func (a *MainAgent) effectiveCompactionReservedInput() int {
	if a == nil {
		return 0
	}
	for _, cfg := range []*config.Config{a.projectConfig, a.globalConfig} {
		if cfg == nil {
			continue
		}
		if cfg.Context.Compaction.Reserved > 0 {
			return cfg.Context.Compaction.Reserved
		}
	}
	return 0
}

// effectiveCompactionRetainRecentTokens returns the configured
// context.compaction.retain_recent_tokens checkpoint-retention budget, or the
// built-in default when unset. Project wins over global, mirroring
// effectiveCompactionReservedInput; only an explicit positive value counts.
func (a *MainAgent) effectiveCompactionRetainRecentTokens() int {
	for _, cfg := range []*config.Config{a.projectConfig, a.globalConfig} {
		if cfg == nil {
			continue
		}
		if cfg.Context.Compaction.RetainRecentTokens > 0 {
			return cfg.Context.Compaction.RetainRecentTokens
		}
	}
	return compactRetainRecentDefaultTokens
}

func (a *MainAgent) resolveCompactionProfile(todos []tools.TodoItem, subAgents []SubAgentInfo, backgroundObjects []recovery.BackgroundObjectState, evidenceItems []evidenceItem) compactionProfile {
	switch profile := a.configuredCompactionProfile(); profile {
	case compactionProfileContinuation, compactionProfileArchival:
		return profile
	default:
		if hasOpenTodosForCompaction(todos) || hasActiveSubAgentsForCompaction(subAgents) || hasActiveBackgroundObjectsForCompaction(backgroundObjects) || hasContinuationPressureEvidence(evidenceItems) {
			return compactionProfileContinuation
		}
		return compactionProfileArchival
	}
}

// applyCompactionProfileToEvidence filters the evidence pack for the profile.
// The async draft carries no recent raw tail — the continuation tail is the
// live [headSplit:] range preserved at apply time, and the schedule-side
// compactionHeadSplitForProfile already sized that boundary with the same
// selectRecentTailMessages budget — so no tail selection runs here.
func applyCompactionProfileToEvidence(profile compactionProfile, evidenceItems []evidenceItem) []evidenceItem {
	if profile == compactionProfileArchival {
		return filterCompactionEvidenceForArchival(evidenceItems)
	}
	return evidenceItems
}

func compactionHeadSplitForProfile(mgr *ctxmgr.Manager, profile compactionProfile, messages []message.Message, contextLimit int) int {
	rawBoundary := len(messages)
	if profile != compactionProfileArchival {
		recentTail := selectRecentTailMessages(mgr, messages, compactRecentTailTurns, recentTailTokenBudget(contextLimit))
		if len(recentTail) > 0 {
			rawBoundary -= len(recentTail)
		}
		if rawBoundary < 4 {
			rawBoundary = min(4, len(messages))
		}
	}
	boundary := ctxmgr.SafeKeepBoundary(messages, rawBoundary)
	if boundary < 4 && len(messages) >= 4 {
		return ctxmgr.SafeKeepBoundary(messages, len(messages))
	}
	return boundary
}

func continuationRequiresRawTail(kind compactionContinuationKind) bool {
	switch kind {
	case compactionResumeMainLLM, compactionResumeLengthRecovery, compactionResumeAutoContinue:
		return true
	default:
		return false
	}
}

func filterCompactionEvidenceForArchival(items []evidenceItem) []evidenceItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]evidenceItem, 0, len(items))
	for _, item := range items {
		if item.Validity == evidenceValidityInvalidated {
			continue
		}
		switch item.Kind {
		// The pack covers every kind a committed checkpoint may cite as
		// acceptance evidence (user corrections, stated constraints, tool
		// diffs) plus the constraint/error records provisional stages lean
		// on. tool_diff is in the list so an ID the completed-evidence
		// widening admits is always visible inside the checkpoint instead of
		// passing validation but being unreachable after the apply. User
		// decisions are kept because the archival profile builds its session
		// anchors from this filtered set.
		case evidenceUserCorrection, evidenceStatedConstraint, evidenceUserDecision, evidenceToolDiff, evidenceToolError, evidenceEscalate:
			out = append(out, item)
		}
	}
	return out
}

func hasOpenTodosForCompaction(todos []tools.TodoItem) bool {
	for _, todo := range todos {
		switch strings.TrimSpace(todo.Status) {
		case "pending", "in_progress":
			return true
		}
	}
	return false
}

func hasActiveSubAgentsForCompaction(subAgents []SubAgentInfo) bool {
	for _, sub := range subAgents {
		if subAgentStateNeedsPromptContext(sub.State) {
			return true
		}
	}
	return false
}

func hasActiveBackgroundObjectsForCompaction(objects []recovery.BackgroundObjectState) bool {
	for _, obj := range objects {
		if !obj.FinishedAt.IsZero() {
			continue
		}
		switch strings.TrimSpace(strings.ToLower(obj.Status)) {
		case "", "running", "pending", "queued", "started":
			return true
		case "completed", "cancelled", "failed", "exited", "done", "finished":
			continue
		default:
			return true
		}
	}
	return false
}

func hasContinuationPressureEvidence(items []evidenceItem) bool {
	for _, item := range items {
		switch item.Kind {
		case evidenceUserCorrection, evidenceToolError, evidenceEscalate:
			return true
		}
	}
	return false
}
