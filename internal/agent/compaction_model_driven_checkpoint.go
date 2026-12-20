package agent

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
)

// --------------------------------------------------------------- checkpoint ---

// modelDrivenCheckpointBuilder holds the parts of a model-driven checkpoint
// that are identical on both renders of the same draft: the deterministic
// summary body, the archival evidence selection, the retained recent messages
// and the archived-history map of the already-committed chain. The draft
// renders the checkpoint twice — once for the pre-export low-gain preflight
// and once after the archive was written — and only the history map differs
// between them (by exactly the one line of the just-exported archive). Sharing
// the builder keeps the expensive parts (anchor resolution over the whole
// snapshot, one directory listing plus one meta read per archive) to a single
// pass instead of paying them twice per checkpoint.
type modelDrivenCheckpointBuilder struct {
	bundle              modelDrivenBarrierSnapshot
	req                 *modelDrivenCheckpointRequest
	summaryText         string
	evidenceItems       []evidenceItem
	expandedConstraints []string
	// requestSources identifies full instruction sources across renderings.
	requestSources map[string]string
	// retainedRecent is the rendered `## Retained Recent Messages` section.
	retainedRecent string
	// historyLines are the rendered map lines of the committed archive chain
	// (this draft's own archive is added at render time by the post-export
	// call, which is the only caller that knows its path).
	historyLines []string
}

// newModelDrivenCheckpointBuilder performs the one-time work for a draft's
// checkpoint renders. All inputs come from the immutable barrier snapshot;
// ctx bounds the build-time repository probe. The runtime-owned machine
// sections (worklog and repository state) are applied here so both renders of
// one draft share them.
func (a *MainAgent) newModelDrivenCheckpointBuilder(ctx context.Context, bundle modelDrivenBarrierSnapshot, snapshot []message.Message, headSplit int, req *modelDrivenCheckpointRequest) *modelDrivenCheckpointBuilder {
	historyChain, historyMetas, err := listCheckpointHistoryReferences(bundle.sessionDir, "")
	if err != nil {
		log.Warnf("model-driven checkpoint: list history references error=%v", err)
	}
	headSnapshot := snapshot[:headSplit]
	selected, _ := resolveCheckpointConstraints(snapshot, req.Args.Constraints)
	expandedConstraints := make([]string, len(selected))
	for i := range selected {
		expandedConstraints[i] = selected[i].AnchorText
	}
	constraintItems := checkpointConstraintEvidence(snapshot, bundle.evidenceItems, selected)
	summaryText := applyCheckpointMachineState(a.buildModelDrivenCheckpointSummary(bundle, snapshot, headSplit, req), headSnapshot, buildCheckpointRepositoryState(ctx, bundle.workDir), func(text string) int {
		return bundle.estimateTokens([]message.Message{{Role: message.RoleUser, Content: text}})
	})
	return &modelDrivenCheckpointBuilder{
		bundle:              bundle,
		req:                 req,
		summaryText:         summaryText,
		expandedConstraints: expandedConstraints,
		requestSources:      buildCheckpointRequestSources(summaryText, headSnapshot, bundle.originalRequest, constraintItems),
		evidenceItems:       filterCompactionEvidenceForArchival(bundle.evidenceItems),
		// The newest real user messages of the archived head (and any dangling
		// interrupted reply) stay verbatim inside the checkpoint within the
		// retention budget, deterministic like the rest of this path — no model
		// call is involved, and the preflight counts the section because it is
		// part of checkpointContent.
		retainedRecent: renderCheckpointRetainedRecentMessages(headSnapshot, compactRetainRecentUserMessages, bundle.retainRecentTokens, func(text string) int {
			return ctxmgr.EstimateMessagesTokensWithRatio([]message.Message{{Role: message.RoleUser, Content: text}}, bundle.calibratedRatio)
		}),
		historyLines: formatHistoryMapLines(historyChain, historyMetas),
	}
}

// coverage reports how much resumable state the submission externalizes. It
// feeds the low-gain gate: the relative size gate is waived only when the
// checkpoint points at working-state files and still carries something to
// resume from.
func (b *modelDrivenCheckpointBuilder) coverage() modelDrivenCheckpointCoverage {
	return modelDrivenCheckpointCoverage{
		StateFiles: len(b.req.Args.StateFiles),
		OpenIssues: len(b.req.Args.OpenIssues),
	}
}

// render renders the deterministic checkpoint the way it will appear in the
// transcript: the summary sections wrapped in the canonical checkpoint
// envelope (header, archived history map, evidence artifact) plus the
// model-driven wrapper copy. exportedArchive, when non-empty, is this
// draft's freshly written archive: it is appended to the map with its own
// topics (it is the newest index, so it sorts last). The returned stats
// describe the checkpoint for the low-gain preflight and lifecycle telemetry.
func (b *modelDrivenCheckpointBuilder) render(exportedArchive string) (string, modelDrivenPreflightStats) {
	historyRefs := b.historyLines
	if exportedArchive != "" {
		base := filepath.Base(exportedArchive)
		exportedLine := formatHistoryMapLines([]string{exportedArchive}, map[string]*compactionHistoryMeta{
			base: {Topics: evidenceItemTopics(b.evidenceItems)},
		})
		historyRefs = append(append(make([]string, 0, len(b.historyLines)+1), b.historyLines...), exportedLine...)
	}
	checkpointContent := buildCompactionCheckpointMessage(b.summaryText, historyRefs, compactionSummaryModeModelDriven, b.evidenceItems, b.retainedRecent)

	var historyMapBytes int
	for _, ref := range historyRefs {
		historyMapBytes += len(ref)
	}
	// AnchorBytes measures the latest-request anchor section (the checkpoint's
	// continuation core), not the raw summary head/tail whitespace.
	anchorBytes := 0
	if _, section, ok := strings.Cut(b.summaryText, "## Current User Request"); ok {
		if before, _, found := strings.Cut(section, "\n## "); found {
			section = before
		}
		anchorBytes = len("## Current User Request") + len(section)
	}
	req := b.req
	return checkpointContent, modelDrivenPreflightStats{
		CheckpointBytes:    len(checkpointContent),
		AnchorBytes:        anchorBytes,
		HistoryMapBytes:    historyMapBytes,
		ContinuationTokens: b.bundle.estimateTokens([]message.Message{{Role: message.RoleUser, Content: req.Args.ActiveObjective + "\n" + req.Args.NextStep + "\n" + strings.Join(req.Args.Completed, "\n") + "\n" + strings.Join(req.Args.Decisions, "\n") + "\n" + strings.Join(b.expandedConstraints, "\n") + "\n" + strings.Join(req.Args.OpenIssues, "\n") + "\n" + strings.Join(req.Args.StateFiles, "\n")}}),
	}
}
