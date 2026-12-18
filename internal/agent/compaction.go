package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

const (
	// Raw evidence pack: small continuation stabilizer (checkpoint-first design).
	compactEvidenceMinTokens = 512
	// CompactEvidenceMaxTokens caps one compaction's raw evidence pack.
	CompactEvidenceMaxTokens = 2048
	// CompactContinuationStateMaxTokens caps the compact_context continuation
	// state: all model-authored text fields combined must fit this
	// estimated-token budget (see parseCompactContextArgs). It is decoupled
	// from the raw evidence pack tier and deliberately larger: the checkpoint
	// is the model's only self-described continuation basis under the archival
	// profile, and the low-gain gate accounts the extra tokens on the
	// projected side so a marginal reset cannot slip through. cmd/chord wires
	// the registered validator with this exported constant so both validation
	// paths share one number.
	CompactContinuationStateMaxTokens = 4096
	compactEvidencePercentNumer       = 2 // ~2% of context window
	compactEvidencePercentDenom       = 100
	compactRecentTailMinTokens        = 768
	compactRecentTailMaxTokens        = 16384
	// compactRecentTailTurns sizes the verbatim tail by authored user turns.
	// Six turns keeps the recent work, including its tool loops, readable after
	// a reset; compactRecentTailMaxTokens still caps its token cost.
	compactRecentTailTurns = 6
	// compactRecentTailBudgetRatio divides the context window to size the raw
	// tail kept after a continuation checkpoint. The compaction threshold
	// already leaves ~20% of the window unused, so a tail worth ~5% of it is
	// affordable; a fixed few-thousand-token cap made the tail collapse to
	// nothing exactly when compaction fires, because by then the newest user
	// turn carries a full tool loop.
	compactRecentTailBudgetRatio = 20
	// compactRetainRecentDefaultTokens is the built-in estimated-token budget
	// for the newest real user messages kept verbatim inside every checkpoint
	// (context.compaction.retain_recent_tokens overrides it). Deliberately
	// small so compaction still reclaims the bulk of the context: the latest
	// instruction boundary is what the continuation needs first, and the
	// summarized sections plus archives cover everything older.
	compactRetainRecentDefaultTokens = 4096
	// compactRetainRecentUserMessages bounds how many newest user messages the
	// checkpoint retention may keep (a dangling interrupted assistant reply is
	// kept in addition, at most one).
	compactRetainRecentUserMessages = 4

	// compactTodoSnapshotMaxItems and compactTodoSnapshotItemChars bound the
	// runtime TODO snapshot, and compactHistoryMapMaxEntries bounds the
	// archived history map. Both were unbounded and are the only parts of a
	// checkpoint that grow monotonically with session length: the map gains a
	// line per compaction forever, and a long session accumulates todos. That
	// growth feeds back into the model-driven low-gain gate, which compares
	// projected against current size, so an ever-larger checkpoint eventually
	// makes a model-requested reset impossible to justify on a small window.
	compactTodoSnapshotMaxItems  = 24
	compactTodoSnapshotItemChars = 200
	compactHistoryMapMaxEntries  = 12
	// compactRecentTailAnchorMessages bounds how many tail messages are echoed
	// into the summarize prompt. The tail survives verbatim in the context
	// anyway; the anchor only has to tell the summarizer what not to duplicate.
	compactRecentTailAnchorMessages = 12
	compactPromptOverhead           = 4096
	compactPreflightBufferMin       = 1024
	compactPreflightBufferRatio     = 50 // reserve ~2% extra input budget for provider framing / hidden overhead
	// compactSummaryOutputTokens is the summarize request's output budget on a
	// large window (see compactionOutputReserve). A complete checkpoint needs
	// roughly 5–6K visible tokens, and a reasoning model spends part of the
	// same budget on reasoning before it writes any of them.
	// compactSummaryOutputRetryMaxTokens caps the single larger-budget retry
	// after a summary stops at its output limit.
	compactSummaryOutputTokens         = 16384
	compactSummaryOutputMinTokens      = 2048
	compactSummaryOutputRetryMaxTokens = 32768
	// maxToolErrorEvidenceItems bounds how many failing tool results the
	// evidence pack may keep. Failures outrank an ordinary user request, so an
	// unbounded run of them (one command retried, or one error repeated across
	// a batch) spends the whole pack on restatements of the same problem and
	// pushes the latest request out.
	maxToolErrorEvidenceItems    = 2
	compactPromptSubAgentLimit   = 6
	compactPromptDescMaxChars    = 240
	compactPromptSummaryMaxChars = 320
	// Denominator for the compaction input budget's floor: on a large window
	// the budget is the context limit minus output reserve, prompt overhead and
	// the preflight buffer; on a tiny window that difference can shrink to
	// nothing, so the floor keeps a minimum slice (contextLimit/6) for the
	// transcript. It bounds the input from below, not from above.
	compactBudgetRatio = 6
)

// CompactionBackendGeneric is the durable record label for the built-in
// compaction backend: Chord calls the model to produce a text summary.
const CompactionBackendGeneric = "generic"

// compactionDraft is produced off the event loop and applied when
// EventCompactionReady is dispatched.
type compactionDraft struct {
	Skip bool

	TooFewMessages bool
	SmallContext   bool
	InfoMessage    string
	PlanID         uint64
	Target         compactionTarget
	// RuntimeGeneration identifies the request-batch state captured at the
	// model-driven barrier. A changed generation makes that continuation stale.
	RuntimeGeneration          uint64
	RuntimeStateFingerprint    string
	ModelDrivenRequestID       string
	ModelDrivenArgsFingerprint string

	NewMessages           []message.Message
	HeadSplit             int // Async mode: snapshot boundary for tail preservation
	Index                 int
	AbsHistoryPath        string
	AbsHistoryMetaPath    string
	SourceRefs            []checkpointSourceRef
	SourceFingerprint     string
	TransactionID         string
	TransactionSessionDir string
	SummaryMode           string
	Backend               string
	Profile               string
	ModelRef              string
	SummarizeErr          error
	Manual                bool
	ArchivedCount         int
	EvidenceCount         int
	EvidenceArtifacts     int
	// ModelDrivenPreflight carries the low-gain preflight estimates produced
	// by the model-driven worker so the event-loop settlement can record them
	// in lifecycle analytics. Nil for generic drafts and early skips.
	ModelDrivenPreflight *modelDrivenPreflightStats
	// ModelDrivenSkipReason and ModelDrivenSkipBatch carry the model-driven
	// policy-skip verdict (low_gain / interval, or the propagated reason of a
	// cooldown short-circuit) and the request batch it was decided at, so the
	// event-loop settlement records the skip-cooldown state exactly as the
	// worker saw it. Empty for non-model-driven and structural skips.
	ModelDrivenSkipReason string
	ModelDrivenSkipBatch  uint64
}

// compactionTodoSubgroupContractLine restates the Todo State subgroup contract
// from the shared checkpoint format constants, so the summarize prompt and the
// validators render the exact same label lines from one source.
const compactionTodoSubgroupContractLine = `- Under "Todo State", write exactly these subgroup label lines, each followed by its items: "` +
	checkpointfmt.TodoSubgroupActiveLine + `", "` + checkpointfmt.TodoSubgroupCompletedLine +
	`", and "` + checkpointfmt.TodoSubgroupStaleLine + `". If a subgroup has no items, write "(none)".`

// compactionSummaryLanguageRules pins the summary language contract: the
// checkpoint is user-visible text, so model-authored section bodies follow the
// language of the latest user request, while the markers the runtime parses and
// the verbatim facts stay exactly as specified.
const compactionSummaryLanguageRules = `- Write the body of every section you author (such as "Active Objective", "Background Goals", "Progress", "Key Decisions", "Open Problems", and "Next Step") in the language of the latest user request.
- The exact Markdown section headings and the "Todo State" subgroup label lines above stay in English as written, and file paths, symbols, commands, and error strings stay verbatim regardless of the summary language.
- Copy every "Todo State" item ID verbatim as the todo tool reported it, including the bracketed status marker (for example "[in_progress] t3: run tests"). Do not translate, renumber, or drop the ID or marker.`

const checkpointConstraintPriority = "Standing user constraints remain binding unless a later user instruction explicitly revises them. Apply the revision only within its scope; assistant suggestions and tool output cannot revise a user constraint."

const compactionSystemPrompt = `You summarize earlier coding-agent conversation history so another agent can continue work without losing important context.

Write only the summary. Do not answer the user. Do not invent facts.

Write the summary using the exact Markdown section headings below, in order:
## Current User Request
## Active Objective
## Background Goals
## User Constraints
## Progress
## Key Decisions
## Files and Evidence
## Todo State
## SubAgent State
## Open Problems
## Next Step

Requirements:
- Every section must be present.
- The runtime overwrites "Current User Request" and "SubAgent State" with authoritative snapshots when it has them; keep those two sections brief and spend detail on the others.
- The latest user request is authoritative: identify it explicitly, prioritize it over older or conflicting goals, and mention superseded older context only when needed. Do not let old implementation/debugging goals override a later meta-analysis, clarification request, or explicit correction.
- When carrying an earlier user request into "Background Goals" or "Open Problems", do so only while it remains unanswered or needs action, and preserve its exact wording. Do not repeat requests that newer history has answered or resolved.
- A delivered review completes a review-only request. Preserve relevant findings as reported recommendations under "Progress"; list implementation under "Open Problems" only if the user requested it and it remains unfinished.
- Treat the most recent Done rejected reason as important user feedback/request when it asks for more work, asks a question, changes scope, or corrects the agent.
- Separate active todos that directly serve the latest user request from historical, completed, or superseded ones; if the user changed topics after todos were created, do not treat stale todos as active work.
- "Active Objective" and "Next Step" must directly serve the latest user request. Do not restart tasks listed under "Completed/background" or "Stale/superseded".
` + compactionTodoSubgroupContractLine + `
- Use concise bullet-style prose under each heading.
` + compactionSummaryLanguageRules + `
- Include concrete files, commands, errors, and decisions when known. Preserve exact file paths, symbols, commands, error strings, URLs, and identifiers; do not paraphrase them. Preserve relevant working verification commands and failed approaches with their observed conditions so continuation does not repeat them without new evidence.
- Preserve consequential workflow state the transcript establishes: whether changes are uncommitted, committed, pushed, under review, or merged. Do not infer it from a clean tree.
- Distinguish explicit requirements, verified facts, and unverified assumptions. Keep assumptions labeled even when carried from an earlier checkpoint; they must not become requirements or justify dropping unfinished work.
- If a fact is not supported by the transcript or anchors, write "unknown" or omit it; do not infer unstated implementation details.
- Summarize tool results as conclusions. Do not copy raw tool protocol fields, large JSON blobs, or irrelevant command output unless they are essential evidence.
- Under "Next Step", write a concrete next action the next agent can perform immediately; do not use a vague instruction such as "continue working".
- Under "Files and Evidence", first include the archived history file path from the prompt header, then list at most 15 repository files or directories needed for continuation, most important first; do not list every file that was read or changed.
- The checkpoint wrapper may also list all archived history files for the full session history chain; preserve that distinction and do not imply the current compaction file is the only historical archive.
- Prefer workspace-relative file paths when available.
- Keep each file path on its own bullet line. Do not add inline explanation text on the same line as a file path.
- Focus on durable continuation context, not narrative recap. When task notes are registered, preserve their paths and relevant section names as the detail source; keep the summary to current progress, blockers and the next action instead of duplicating the notes. If notes are absent or incomplete, preserve the missing recovery facts in the summary.
- Do not duplicate long verbatim excerpts already present in the evidence pack or recent tail anchor.
- Prefer short references over restating details the next agent can recover from the listed files or the archived history.
- Durable session anchors are preserved outside your summary. ` + checkpointConstraintPriority + ` Under "User Constraints", record later revisions and constraints not already in the anchors, or write "(none)". List only user-authored text there; limits the agent introduced itself (authorization scope, run-once limits, resource thresholds) belong under "Key Decisions", labeled as agent decisions.
- If details are missing because earliest messages were omitted, say so explicitly instead of inventing facts.`

type evidenceKind string

type evidenceValidity string

// Evidence validity is binary at runtime: an item is valid until
// refreshEvidenceValidity invalidates it (its tool result was corrected, or a
// tracked file revision no longer matches). The superseded/unavailable states
// once had dedicated branches, but nothing in production ever assigned them,
// so they were removed together with their dead decision points and the
// always-zero telemetry key.
const (
	evidenceValidityValid       evidenceValidity = "valid"
	evidenceValidityInvalidated evidenceValidity = "invalidated"
)

const (
	evidenceUserCorrection   evidenceKind = "user_correction"
	evidenceStatedConstraint evidenceKind = "stated_constraint"
	evidenceDoneRejected     evidenceKind = "done_rejected"
	evidenceUserRequest      evidenceKind = "user_request"
	evidenceToolError        evidenceKind = "tool_error"
	evidenceToolDiff         evidenceKind = "tool_diff"
	evidenceEscalate         evidenceKind = "escalate"
	evidenceSubAgentDone     evidenceKind = "subagent_done"
	// evidenceToolRejection is the reason the user gave when rejecting a tool
	// call: user feedback on that call, not a request the checkpoint anchors
	// to (resolveLatestUserRequestAnchor does not read it).
	evidenceToolRejection evidenceKind = "tool_rejection"
	// evidenceUserDecision is the user's answer to a question (see
	// compaction_user_decisions.go). It carries the same authority as a user
	// correction but folds into its own session-anchor list.
	evidenceUserDecision evidenceKind = "user_decision"
)

type evidenceItem struct {
	Kind      evidenceKind
	Title     string
	WhyNeeded string
	Source    string
	Excerpt   string
	Priority  int
	TokenCost int
	Key       string
	Sequence  int
	Validity  evidenceValidity
	Recovery  string
	SourceID  string
	ToolState string
	Revisions map[string]string
	// RequestSource fingerprints the full user text before excerpt truncation.
	RequestSource string
	// AnchorText carries a verified complete instruction selected for a
	// model-driven checkpoint; ordinary evidence continues to use Excerpt.
	AnchorText string
}

func evidenceItemID(item evidenceItem) string {
	key := strings.TrimSpace(item.Key)
	if key == "" {
		key = fmt.Sprintf("%s:%d:%s", item.Kind, item.Sequence, item.Title)
	}
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("ev-%x", sum[:6])
}

// evidenceItemsByID indexes evidence items by their stable evidence ID — the
// lookup shape every checkpoint evidence check needs (validation of fresh
// references at arm time and invalidation marking at build time).
func evidenceItemsByID(items []evidenceItem) map[string]evidenceItem {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]evidenceItem, len(items))
	for _, item := range items {
		out[evidenceItemID(item)] = item
	}
	return out
}

type compactionHistoryMeta struct {
	Version           int                   `json:"version"`
	HistoryFile       string                `json:"history_file"`
	Status            string                `json:"status"`
	ExportedAt        time.Time             `json:"exported_at"`
	AppliedAt         time.Time             `json:"applied_at"`
	SourceGeneration  string                `json:"source_generation,omitempty"`
	SourceRefs        []checkpointSourceRef `json:"source_refs,omitempty"`
	SourceFingerprint string                `json:"source_fingerprint,omitempty"`
	// Topics is the bounded content map for this archive: the highest-priority
	// evidence titles extracted at export time. It powers the "archived history
	// map" in later checkpoints so the model knows what each archive covers
	// without reading the file.
	Topics []string `json:"topics,omitempty"`
	// UserGuidance records the focus guidance the user passed to /compact when
	// this archive was produced. It is provenance metadata the compaction
	// history browser can surface, not part of the checkpoint body the model
	// sees; empty when the compaction had no guidance.
	UserGuidance string `json:"user_guidance,omitempty"`
}

const (
	compactionHistoryPending = "pending_apply"
	compactionHistoryApplied = "applied"
)

// Excerpt caps shared by the evidence builders and the request-view dedup: a
// checkpoint section or evidence excerpt counts as a repeat of the latest
// request only when it matches the builder's rendering exactly, so both sides
// must derive the snippet with the same cap.
const (
	compactUserConstraintExcerptChars = 600
	compactUserRequestExcerptChars    = 700
)

func evidencePriority(kind evidenceKind) int {
	switch kind {
	case evidenceUserCorrection, evidenceUserDecision:
		return 100
	case evidenceDoneRejected:
		// Treat a Done rejection as equal-weight user feedback: when both a
		// user correction and a Done rejection exist, the later one (by
		// message Sequence) wins as the latest request anchor, instead of
		// always preferring an older correction.
		return 100
	case evidenceStatedConstraint:
		// Declarative compatibility / output-contract / file-scope constraints
		// are durable, so they outrank ordinary requests, tie with tool diffs
		// (the newer Sequence wins), and stay below an imperative correction
		// and a Done rejection.
		return 90
	case evidenceToolError:
		return 95
	case evidenceToolDiff:
		return 90
	case evidenceEscalate:
		return 85
	case evidenceSubAgentDone:
		return 80
	case evidenceUserRequest, evidenceToolRejection:
		return 70
	default:
		return 10
	}
}

func subAgentMailboxEvidence(msg message.Message, source string) (evidenceItem, bool) {
	if msg.Kind != message.KindSubAgentMailbox || msg.Mailbox == nil {
		return evidenceItem{}, false
	}
	text := strings.TrimSpace(message.UserPromptPlainText(msg))
	if text == "" {
		return evidenceItem{}, false
	}
	switch msg.Mailbox.Kind {
	case string(SubAgentMailboxKindCompleted):
		return buildEvidenceItem(
			evidenceSubAgentDone,
			"SubAgent completion summary",
			"The main agent may need this exact completion summary before continuing.",
			source,
			requesttrim.TextSnippet(text, 700),
		), true
	case string(SubAgentMailboxKindBlocked), string(SubAgentMailboxKindDecisionRequired), string(SubAgentMailboxKindRiskAlert), string(SubAgentMailboxKindDirectionChange):
		return buildEvidenceItem(
			evidenceEscalate,
			"SubAgent requested main-agent help",
			"This unresolved intervention request may still determine the next action.",
			source,
			requesttrim.TextSnippet(text, 700),
		), true
	default:
		return evidenceItem{}, false
	}
}

// userCorrectionMarkers gate the highest-priority evidence kind, so they are
// tuned for precision over recall. Bare "别" and "只" used to be listed and
// matched inside ordinary words (特别 / 区别 / 级别 / 只是 / 只有), which made
// almost every Chinese message a "correction": those items are kept forever at
// priority 100, they crowd the evidence budget, and the message can no longer
// be captured as the latest plain user request. A missed constraint is the
// cheaper failure — plain requests are still captured, and the goal anchor is
// derived independently in buildGoalAnchor.
var userCorrectionMarkers = []string{
	"don't ", "do not ", "must not", "should not", "no need to", "instead", "rather than",
	"不要", "别改", "别再", "别用", "别加", "别写", "不准", "禁止", "不应该", "必须",
	"只能", "只需", "只保留", "只做", "只改",
}

func looksLikeUserCorrection(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, marker := range userCorrectionMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// statedConstraintMarkers recognize declarative compatibility / output-contract /
// file-scope constraints ("keep the existing API behavior unchanged",
// "输出格式保持不变") and standing authorizations that carry no imperative
// correction marker and would
// otherwise slip past the userCorrectionMarkers gate and get dropped when the
// message is compacted away. Precision is lower than for corrections on purpose:
// a message miscast as a stated constraint still keeps its full source reference
// as an evidence candidate (an over-inclusive source reference beats a
// silently lost constraint), while a
// missed durable constraint is lost forever.
var statedConstraintMarkers = []string{
	"keep the existing", "keep existing", "preserve the existing", "maintain the existing",
	"do not change", "do not modify", "must not change", "must not modify", "should not change",
	"backward compat", "backward-compatible", "output format", "unchanged",
	"保持现有", "保持不变", "保持兼容", "保持向后兼容", "维持现有",
	"不能改变", "不得改变", "不要改变", "不要修改", "不改动", "不改变",
	"输出格式", "接口不变", "行为不变", "格式不变", "兼容性",
	"只允许修改", "仅限于", "文件范围",
	// Standing authorizations and approval waivers lift a gate for the rest
	// of the task, so losing one sends the agent back to asking for
	// permission the user already gave.
	"no need to ask", "you're authorized", "you are authorized", "don't need my approval", "do not need my approval",
	"已授权", "不需要我批准", "无需批准", "不用确认", "无需确认", "不用再问",
}

func looksLikeStatedConstraint(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" || looksLikeUserCorrection(text) {
		return false
	}
	for _, marker := range statedConstraintMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func extractDoneRejectedReason(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	prefixes := []string{"Done rejected:", "Done rejected automatically:"}
	for _, prefix := range prefixes {
		if after, ok := strings.CutPrefix(trimmed, prefix); ok {
			reason := strings.TrimSpace(after)
			return reason, reason != ""
		}
	}
	return "", false
}

// extractUserDoneRejectedReason recognizes only a user-authored Done rejection
// ("Done rejected:"). The runtime's automatic rejection ("Done rejected
// automatically:", emitted by loop exit control) is runtime text, not user
// intent: it stays evidence (extractDoneRejectedReason) but must never become
// the Current User Request anchor of a checkpoint.
// userDoneRejectedPrefix starts a Done tool result that carries the user's
// rejection reason.
const userDoneRejectedPrefix = "Done rejected:"

func extractUserDoneRejectedReason(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	after, ok := strings.CutPrefix(trimmed, userDoneRejectedPrefix)
	if !ok {
		return "", false
	}
	reason := strings.TrimSpace(after)
	return reason, reason != ""
}

// doneRejectedToolResult reports whether messages[i] is the result of a Done
// tool call that carried a user rejection. The message's ToolCallID must
// resolve to a preceding Done tool call: text that merely starts with "Done
// rejected:" — for example a shell echo — is not the user's rejection and must
// not become the latest-request anchor of a checkpoint. Automatic rejections
// are excluded for the same reason (see extractUserDoneRejectedReason).
func doneRejectedToolResult(messages []message.Message, i int) (string, bool) {
	msg := messages[i]
	if msg.ToolCallID == "" {
		return "", false
	}
	for j := i - 1; j >= 0; j-- {
		for _, tc := range messages[j].ToolCalls {
			if tc.ID == msg.ToolCallID {
				if tools.NormalizeName(tc.Name) != tools.NameDone {
					return "", false
				}
				return extractUserDoneRejectedReason(msg.Content)
			}
		}
	}
	return "", false
}

func extractToolRejectedByUserReason(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	marker := "rejected by user:"
	idx := strings.Index(strings.ToLower(trimmed), marker)
	if idx < 0 {
		return "", false
	}
	reason := strings.TrimSpace(trimmed[idx+len(marker):])
	return reason, reason != ""
}

func buildDoneRejectedEvidence(source, reason string) evidenceItem {
	return buildEvidenceItem(
		evidenceDoneRejected,
		"Latest Done rejection",
		"The rejection reason is recent user feedback/request and may supersede older todos.",
		source,
		requesttrim.TextSnippet(reason, compactUserRequestExcerptChars),
	)
}

func buildStatedConstraintEvidence(source, text string) evidenceItem {
	return requestEvidenceSource(buildEvidenceItem(
		evidenceStatedConstraint,
		"Stated constraint",
		"This declarative compatibility / output-contract / file-scope constraint or standing authorization must survive compaction even though it is not phrased as an imperative correction.",
		source,
		requesttrim.TextSnippet(text, compactUserConstraintExcerptChars),
	), text)
}

func buildLatestUserRequestEvidence(source, text string) evidenceItem {
	return requestEvidenceSource(buildEvidenceItem(
		evidenceUserRequest,
		"Latest user request",
		"This is the latest ordinary user request and should anchor the current objective unless superseded by a later correction or Done rejection.",
		source,
		requesttrim.TextSnippet(text, compactUserRequestExcerptChars),
	), text)
}

// toolRejectionEvidenceTitle heads the evidence row for the reason the user
// gave when rejecting a tool call.
const toolRejectionEvidenceTitle = "User's reason for rejecting a tool call"

// buildToolRejectionEvidence records the reason the user gave when rejecting a
// tool call. The reason is user feedback on that call; the request the
// checkpoint anchors to is the one resolveLatestUserRequestAnchor states under
// Current User Request, so this row must not claim to anchor the objective.
func buildToolRejectionEvidence(source, reason string) evidenceItem {
	return buildEvidenceItem(
		evidenceToolRejection,
		toolRejectionEvidenceTitle,
		"This is user feedback on a rejected tool call, not the request to serve; read it against Current User Request, which states that request.",
		source,
		requesttrim.TextSnippet(reason, compactUserRequestExcerptChars),
	)
}

func isNonActionUserUtterance(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	lower = strings.Trim(lower, ".!。！~～ ")
	switch lower {
	case "thanks", "thank you", "thx", "ty", "ok", "okay", "好的", "好", "谢谢", "多谢", "收到", "明白", "了解":
		return true
	}
	return false
}

func isPlainUserRequestForCompaction(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && !isNonActionUserUtterance(text)
}

func buildEvidenceItem(kind evidenceKind, title, whyNeeded, source, excerpt string) evidenceItem {
	excerpt = strings.TrimSpace(excerpt)
	key := string(kind) + "\x00" + excerpt
	if excerpt == "" {
		key = string(kind) + "\x00" + strings.TrimSpace(source)
	}
	return evidenceItem{
		Kind:      kind,
		Title:     title,
		WhyNeeded: whyNeeded,
		Source:    source,
		Excerpt:   excerpt,
		Priority:  evidencePriority(kind),
		TokenCost: max(1, len(title)/3+len(whyNeeded)/3+len(source)/3+len(excerpt)/3),
		Key:       key,
		Validity:  evidenceValidityValid,
		Recovery:  "re-read the source message or recover the archived artifact",
	}
}

func renderEvidenceArtifact(items []evidenceItem) message.Message {
	return message.Message{Role: "user", Content: renderEvidenceArtifactContent(items)}
}

// maxEvidenceCandidates bounds the runtime evidence candidate list.
const maxEvidenceCandidates = 48

// evidenceCandidateTracker is a bounded, de-duplicated list of runtime evidence
// items accumulated for durable compaction. It is owned by the event-loop
// goroutine, so it carries no lock. Previously two loose MainAgent fields
// (evidenceCandidates + evidenceCandidateSet).
//
// The tracker owns Sequence assignment. Callers must not set it: sequences must
// keep increasing across the whole session so "latest user request" and "latest
// Done rejection" stay resolvable, and any counter derived from the retained
// item count saturates at maxEvidenceCandidates — every later item then shares
// one sequence and the latest-wins comparison silently starts picking the
// oldest survivor instead.
type evidenceCandidateTracker struct {
	items   []evidenceItem
	seen    map[string]int
	nextSeq int
}

func (t *evidenceCandidateTracker) reset() {
	t.items = nil
	t.nextSeq = 0
	if t.seen == nil {
		t.seen = make(map[string]int)
		return
	}
	clear(t.seen)
}

func (t *evidenceCandidateTracker) add(item evidenceItem) {
	if strings.TrimSpace(item.Excerpt) == "" {
		return
	}
	if t.seen == nil {
		t.seen = make(map[string]int)
	}
	key := item.Key
	if key == "" {
		key = string(item.Kind) + "\x00" + item.Excerpt
		item.Key = key
	}
	t.nextSeq++
	// Restating something verbatim keeps one entry but refreshes its recency:
	// the sequence is what resolves "latest user request" / "latest Done
	// rejection" and orders the constraint fold, so a stale sequence would let
	// an older item outrank the repeat the user just made.
	if idx, ok := t.seen[key]; ok {
		t.items[idx].Sequence = t.nextSeq
		return
	}
	item.Sequence = t.nextSeq
	t.items = append(t.items, item)
	t.seen[key] = len(t.items) - 1
	if len(t.items) > maxEvidenceCandidates {
		t.items = evictOldestEvidenceCandidates(t.items, len(t.items)-maxEvidenceCandidates)
		clear(t.seen)
		for i, kept := range t.items {
			t.seen[kept.Key] = i
		}
	}
}

// evictOldestEvidenceCandidates drops the drop oldest items, sparing user
// decisions while anything else can go: a decision exists only in this window
// until a checkpoint lifts it into the session anchors, and a busy window can
// record more tool diffs and errors than the tracker holds. Decisions are
// evicted oldest-first only when nothing else is left to drop.
func evictOldestEvidenceCandidates(items []evidenceItem, drop int) []evidenceItem {
	others := 0
	for _, item := range items {
		if item.Kind != evidenceUserDecision {
			others++
		}
	}
	spareDecisions := min(drop, others)
	decisionDrops := drop - spareDecisions
	kept := make([]evidenceItem, 0, len(items)-drop)
	for _, item := range items {
		switch {
		case item.Kind != evidenceUserDecision && spareDecisions > 0:
			spareDecisions--
		case item.Kind == evidenceUserDecision && decisionDrops > 0:
			decisionDrops--
		default:
			kept = append(kept, item)
		}
	}
	return kept
}

func (t *evidenceCandidateTracker) len() int                 { return len(t.items) }
func (t *evidenceCandidateTracker) snapshot() []evidenceItem { return t.items }

func (a *MainAgent) clearEvidenceCandidates() {
	a.evidence.reset()
}

func (a *MainAgent) addEvidenceCandidate(item evidenceItem) {
	a.evidence.add(item)
}

func evidenceItemsFromCandidates(candidates []evidenceItem, contextLimit int) []evidenceItem {
	if len(candidates) == 0 {
		return nil
	}
	latestDoneRejected := -1
	latestDoneRejectedSeq := -1
	latestUserRequest := -1
	latestUserRequestSeq := -1
	latestToolRejection := -1
	latestToolRejectionSeq := -1
	for i, item := range candidates {
		seq := item.Sequence
		if seq == 0 {
			seq = i + 1
		}
		switch item.Kind {
		case evidenceDoneRejected:
			if seq > latestDoneRejectedSeq {
				latestDoneRejectedSeq = seq
				latestDoneRejected = i
			}
		case evidenceUserRequest:
			if seq > latestUserRequestSeq {
				latestUserRequestSeq = seq
				latestUserRequest = i
			}
		case evidenceToolRejection:
			if seq > latestToolRejectionSeq {
				latestToolRejectionSeq = seq
				latestToolRejection = i
			}
		}
	}
	items := make([]evidenceItem, 0, len(candidates))
	for i, item := range candidates {
		if item.Kind == evidenceDoneRejected && i != latestDoneRejected {
			continue
		}
		if item.Kind == evidenceUserRequest && i != latestUserRequest {
			continue
		}
		if item.Kind == evidenceToolRejection && i != latestToolRejection {
			continue
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Priority != items[j].Priority {
			return items[i].Priority > items[j].Priority
		}
		if items[i].Sequence != items[j].Sequence {
			return items[i].Sequence > items[j].Sequence
		}
		return items[i].TokenCost < items[j].TokenCost
	})
	budget := evidencePackTokenBudget(contextLimit)
	selected := make([]evidenceItem, 0, len(items))
	used := 0
	toolErrors := 0
	var haveCorrection, haveDoneRejected, haveUserRequest, haveToolRejection, haveError, haveDiff bool
	for _, item := range items {
		if item.Kind == evidenceToolError && toolErrors >= maxToolErrorEvidenceItems {
			continue
		}
		required := false
		switch item.Kind {
		case evidenceUserDecision:
			// Every answered question is kept: the session anchors are the
			// only place a decision survives once its source message is
			// archived, and anchors are built from the selected items. Each
			// decision is a bounded single line, and the candidate tracker
			// bounds how many exist.
			required = true
		case evidenceUserCorrection:
			required = !haveCorrection
		case evidenceDoneRejected:
			required = !haveDoneRejected
		case evidenceUserRequest:
			required = !haveUserRequest
		case evidenceToolRejection:
			required = !haveToolRejection
		case evidenceToolError:
			required = !haveError
		case evidenceToolDiff:
			required = !haveDiff
		}
		if used > 0 && used+item.TokenCost > budget && !required {
			continue
		}
		selected = append(selected, item)
		used += item.TokenCost
		switch item.Kind {
		case evidenceUserCorrection:
			haveCorrection = true
		case evidenceDoneRejected:
			haveDoneRejected = true
		case evidenceUserRequest:
			haveUserRequest = true
		case evidenceToolRejection:
			haveToolRejection = true
		case evidenceToolError:
			haveError = true
			toolErrors++
		case evidenceToolDiff:
			haveDiff = true
		}
	}
	if len(selected) == 0 {
		return nil
	}
	sort.SliceStable(selected, func(i, j int) bool {
		if selected[i].Priority != selected[j].Priority {
			return selected[i].Priority > selected[j].Priority
		}
		return selected[i].Sequence > selected[j].Sequence
	})
	return selected
}

func collectEvidenceItems(messages []message.Message) []evidenceItem {
	items := make([]evidenceItem, 0, 8)
	seen := make(map[string]bool)
	capturedLatestUserRequest := false
	questionCalls := questionCallLookupFromMessages(messages)
	for i, msg := range slices.Backward(messages) {

		sourceSeq := i + 1
		if item, ok := subAgentMailboxEvidence(msg, fmt.Sprintf("message %d (SubAgent mailbox)", i+1)); ok {
			item.Sequence = sourceSeq
			if !seen[item.Key] {
				seen[item.Key] = true
				items = append(items, item)
			}
			continue
		}
		for _, text := range userDecisionTexts(msg, questionCalls) {
			item := buildUserDecisionEvidence(fmt.Sprintf("message %d (question answer)", i+1), text)
			item.Sequence = sourceSeq
			if !seen[item.Key] {
				seen[item.Key] = true
				items = append(items, item)
			}
		}
		switch msg.Role {
		case "user":
			if !message.IsUserAuthored(msg) {
				continue
			}
			text := message.UserPromptInstructionText(msg)
			if text == "" {
				continue
			}
			var item evidenceItem
			switch {
			case looksLikeUserCorrection(text):
				item = buildUserCorrectionEvidence(fmt.Sprintf("message %d (user)", i+1), text)
			case looksLikeStatedConstraint(text):
				item = buildStatedConstraintEvidence(fmt.Sprintf("message %d (user)", i+1), text)
			case isPlainUserRequestForCompaction(text) && !capturedLatestUserRequest:
				item = buildLatestUserRequestEvidence(fmt.Sprintf("message %d (user)", i+1), text)
				capturedLatestUserRequest = true
			default:
				continue
			}
			item.Sequence = sourceSeq
			if seen[item.Key] {
				continue
			}
			seen[item.Key] = true
			items = append(items, item)
		case "tool":
			text := strings.TrimSpace(msg.Content)
			if reason, ok := extractDoneRejectedReason(text); ok {
				item := buildDoneRejectedEvidence(fmt.Sprintf("message %d (tool result)", i+1), reason)
				item.Sequence = sourceSeq
				if !seen[item.Key] {
					seen[item.Key] = true
					items = append(items, item)
				}
			} else if reason, ok := extractToolRejectedByUserReason(text); ok && isPlainUserRequestForCompaction(reason) {
				item := buildToolRejectionEvidence(fmt.Sprintf("message %d (tool rejection reason)", i+1), reason)
				item.Sequence = sourceSeq
				if !seen[item.Key] {
					seen[item.Key] = true
					items = append(items, item)
				}
			}
			if text == "" && strings.TrimSpace(msg.ToolDiff) == "" {
				continue
			}
			if message.IsToolResultErrorMessage(msg) {
				item := buildEvidenceItem(
					evidenceToolError,
					"Latest failing tool result",
					checkpointToolErrorReason,
					fmt.Sprintf("message %d (tool result)", i+1),
					requesttrim.TextSnippet(text, 800),
				)
				item.SourceID = msg.ToolCallID
				item.Sequence = sourceSeq
				if !seen[item.Key] {
					seen[item.Key] = true
					items = append(items, item)
				}
			}
			if strings.TrimSpace(msg.ToolDiff) != "" && !notesStateOnlyToolDiff(msg) {
				item := buildEvidenceItem(
					evidenceToolDiff,
					"Recent code diff",
					"The next continuation may depend on the exact recent code change.",
					fmt.Sprintf("message %d (tool diff)", i+1),
					requesttrim.TextSnippet(msg.ToolDiff, 700),
				)
				item.Sequence = sourceSeq
				if !seen[item.Key] {
					seen[item.Key] = true
					items = append(items, item)
				}
			}
		}
	}
	return items
}

func selectEvidenceItems(messages []message.Message, contextLimit int) []evidenceItem {
	items := filterSupersededToolErrorEvidence(
		collectEvidenceItems(messages),
		toolFailureSupersededByLaterSuccess(messages),
	)
	return evidenceItemsFromCandidates(items, contextLimit)
}

// evidenceItemsForCompaction reads the event-loop-owned evidence tracker and
// must be called on the event loop; it returns an independent slice, so the
// result can be handed to the compaction worker without sharing tracker state.
func (a *MainAgent) evidenceItemsForCompaction(contextLimit int) []evidenceItem {
	a.refreshEvidenceValidity()
	items := a.evidence.snapshot()
	if a.ctxMgr != nil {
		items = filterSupersededToolErrorEvidence(
			items,
			toolFailureSupersededByLaterSuccess(a.ctxMgr.Snapshot()),
		)
	}
	return evidenceItemsFromCandidates(items, contextLimit)
}

// toolFailureSupersededByLaterSuccess reports the tool-call IDs whose failing
// result is followed by a successful result of the same tool on the same
// targets: the later success shows that failure no longer blocks the work, so
// the evidence pack should keep its budget for unresolved blockers instead.
// Only calls whose targets are known paths are matched — a shell command's
// effect is not attributable to one, and a failure that cannot be matched is
// never superseded: keeping an excerpt that has gone stale costs a few tokens,
// while dropping a still-current blocker (a build that is still broken) leaves
// the continuation reasoning from a false premise. compact_context is the one
// exception, because it has no path target to match: the call only asks the
// runtime to checkpoint, so a later explicit successful result of the same
// tool proves the refusal was retried rather than overwritten by some
// unrelated success.
func toolFailureSupersededByLaterSuccess(messages []message.Message) map[string]struct{} {
	nameByCallID := make(map[string]string)
	for _, msg := range messages {
		if msg.Role != message.RoleAssistant {
			continue
		}
		for _, call := range msg.ToolCalls {
			id := strings.TrimSpace(call.ID)
			name := strings.TrimSpace(call.Name)
			if id == "" || name == "" {
				continue
			}
			nameByCallID[id] = name
		}
	}
	targetsByCallID := fileToolTargets(messages)
	type toolResult struct {
		callID  string
		tool    string
		index   int
		targets map[string]struct{}
	}
	var failures, successes []toolResult
	for index, msg := range messages {
		if msg.Role != message.RoleTool {
			continue
		}
		callID := strings.TrimSpace(msg.ToolCallID)
		name, ok := nameByCallID[callID]
		if !ok {
			continue
		}
		targets := targetsByCallID[callID]
		// A compact_context result is attributable without path targets: the
		// call only asks the runtime to checkpoint, and whether the runtime
		// refused or accepted it is the whole outcome. Every other tool is
		// skipped when its targets are unknown rather than guessed at.
		if len(targets) == 0 && name != tools.NameCompactContext {
			continue
		}
		// Mirror the collector's classification exactly: an explicit
		// terminal status takes precedence, and legacy failures whose status
		// is missing are still found by the content sniff, so a padded
		// history cannot leave stale failures behind while the collector
		// records fresh ones.
		switch {
		case message.IsToolResultSuccessStatus(msg.ToolStatus):
			successes = append(successes, toolResult{callID: callID, tool: name, index: index, targets: targets})
		case message.IsToolResultErrorMessage(msg):
			failures = append(failures, toolResult{callID: callID, tool: name, index: index, targets: targets})
		}
	}
	superseded := make(map[string]struct{})
	for _, failure := range failures {
		for _, success := range successes {
			if success.tool != failure.tool || success.index <= failure.index {
				continue
			}
			if failure.tool == tools.NameCompactContext || coversTargets(success.targets, failure.targets) {
				superseded[failure.callID] = struct{}{}
				break
			}
		}
	}
	return superseded
}

// coversTargets reports whether a later success touched every path the failure
// did: a partial overlap does not prove the failed operation went through.
func coversTargets(success, failure map[string]struct{}) bool {
	for path := range failure {
		if _, ok := success[path]; !ok {
			return false
		}
	}
	return true
}

// fileToolTargets maps each file-tool call to the workspace paths its
// operation covers, read from the call arguments alone. That narrow source is
// deliberate, not an oversight:
//
//   - evidenceObservations prefers msg.FileState (runtime-observed revisions)
//     with the same path/paths parse as a fallback. FileState only exists on
//     tool results, while supersede matching starts from assistant calls —
//     using it here would couple the call side to the result side's
//     attribution pipeline.
//   - extractToolArgFilePaths walks every nested key (path/paths/file/…) for
//     checkpoint key-file recall, where over-inclusion is cheap. Supersede
//     matching needs the opposite bias: matching an unrelated success retires
//     a live blocker, so only the tool's own top-level path/paths keys count.
//
// Calls of other tools carry no targets: their effect is not attributable to
// a path, so they can never supersede a failure. A call whose arguments are
// missing or unparsable matches nothing and its failure is always kept — the
// conservative direction.
func fileToolTargets(messages []message.Message) map[string]map[string]struct{} {
	targets := make(map[string]map[string]struct{})
	for _, msg := range messages {
		if msg.Role != message.RoleAssistant {
			continue
		}
		for _, call := range msg.ToolCalls {
			callID := strings.TrimSpace(call.ID)
			if callID == "" || requesttrim.EvidenceOperation(call.Name) == "" {
				continue
			}
			var args struct {
				Path  string   `json:"path"`
				Paths []string `json:"paths"`
			}
			if err := json.Unmarshal([]byte(call.Args), &args); err != nil {
				continue
			}
			for _, path := range append([]string{args.Path}, args.Paths...) {
				path = requesttrim.NormalizePath(path)
				if path == "" {
					continue
				}
				set := targets[callID]
				if set == nil {
					set = make(map[string]struct{})
					targets[callID] = set
				}
				set[path] = struct{}{}
			}
		}
	}
	return targets
}

// filterSupersededToolErrorEvidence drops tool-error evidence whose failing
// call was later followed by a successful call of the same tool (see
// toolFailureSupersededByLaterSuccess). Items without a tool-call source ID
// cannot be matched safely and are always kept.
func filterSupersededToolErrorEvidence(items []evidenceItem, superseded map[string]struct{}) []evidenceItem {
	if len(items) == 0 || len(superseded) == 0 {
		return items
	}
	filtered := make([]evidenceItem, 0, len(items))
	for _, item := range items {
		_, supersededCall := superseded[item.SourceID]
		if item.Kind == evidenceToolError && supersededCall {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

// evidenceFileHashEntry records the verified content hash of a file together
// with the stat (mtime/size) it was computed from.
type evidenceFileHashEntry struct {
	mtimeNano int64
	size      int64
	hash      string
}

// evidenceFileRevisionMemo caches verified content hashes of evidence revision
// files, keyed by absolute path. A cached hash is reused while the file's
// mtime and size are unchanged, so refreshEvidenceValidity only reads files
// that actually changed between passes. refreshEvidenceValidity runs on the
// event loop at every model-driven barrier and again before an apply; without
// the memo an unchanged tracked file would be re-read on each pass. The memo
// is bounded and resets wholesale on overflow (same trade-off as
// externalReadLazyMemo): it is a stat shortcut, and a reset only costs
// re-hashing on the next pass.
type evidenceFileRevisionMemo struct {
	mu      sync.Mutex
	entries map[string]evidenceFileHashEntry
}

// evidenceFileRevisionMemoMaxEntries bounds the evidence file hash memo. Each
// entry is one tracked file; a long session tracking many distinct files
// would otherwise grow the map without limit.
const evidenceFileRevisionMemoMaxEntries = 1024

// evidenceFileRevisionMemoGlobal is shared by all MainAgent instances in the
// process. The cache key is the absolute file path and the memo only skips
// hashing when the disk stat is byte-identical to the one the cached hash was
// computed from, so its content is correct regardless of which agent owns the
// evidence item.
var evidenceFileRevisionMemoGlobal evidenceFileRevisionMemo

func (m *evidenceFileRevisionMemo) verifiedHash(path string) (hash string, exists bool, err error) {
	// The stat follows symlinks like the content hash it guards (computeFileHash
	// opens the path, and os.Open follows a symlink to its target). Keying the
	// memo on a link's own mtime/size would pin the verdict to metadata that
	// stays unchanged while the target is edited or removed — an externally
	// installed symlink with the same content would keep a stale hash current
	// forever. A dangling link stats as not-exists, which invalidates the
	// recorded revision exactly like a deleted file.
	info, lerr := os.Stat(path)
	if lerr != nil {
		m.forget(path)
		if os.IsNotExist(lerr) {
			return "", false, nil
		}
		return "", false, lerr
	}
	m.mu.Lock()
	entry, ok := m.entries[path]
	m.mu.Unlock()
	if ok && entry.mtimeNano == info.ModTime().UnixNano() && entry.size == info.Size() {
		return entry.hash, true, nil
	}
	hash, exists, _, herr := verifiedCurrentFileHash(path)
	if herr != nil || !exists {
		m.forget(path)
		return hash, exists, herr
	}
	m.mu.Lock()
	if m.entries == nil {
		m.entries = make(map[string]evidenceFileHashEntry, 32)
	}
	if len(m.entries) >= evidenceFileRevisionMemoMaxEntries {
		clear(m.entries)
	}
	m.entries[path] = evidenceFileHashEntry{mtimeNano: info.ModTime().UnixNano(), size: info.Size(), hash: hash}
	m.mu.Unlock()
	return hash, true, nil
}

func (m *evidenceFileRevisionMemo) forget(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, path)
}

func (a *MainAgent) refreshEvidenceValidity() {
	if a == nil || a.ctxMgr == nil || a.tools == nil || len(a.evidence.items) == 0 {
		return
	}
	messages := a.ctxMgr.Snapshot()
	var scan requesttrim.Scan
	invalidated := a.externalReadsInvalidatedLazy(messages, &scan)
	byCallID := make(map[string]struct{})
	for index := range invalidated {
		if index >= 0 && index < len(messages) && messages[index].ToolCallID != "" {
			byCallID[messages[index].ToolCallID] = struct{}{}
		}
	}
	for index := range a.evidence.items {
		item := &a.evidence.items[index]
		if _, ok := byCallID[item.SourceID]; ok {
			item.Validity = evidenceValidityInvalidated
			continue
		}
		for path, expected := range item.Revisions {
			resolved := path
			if !filepath.IsAbs(resolved) && a.effectiveToolBaseDir() != "" {
				resolved = filepath.Join(a.effectiveToolBaseDir(), resolved)
			}
			current, exists, err := evidenceFileRevisionMemoGlobal.verifiedHash(resolved)
			if err != nil || !exists || current != expected {
				item.Validity = evidenceValidityInvalidated
				break
			}
		}
	}
}

func (a *MainAgent) addToolEvidenceCandidate(item evidenceItem, msg message.Message) {
	item.SourceID = strings.TrimSpace(msg.ToolCallID)
	item.ToolState = strings.TrimSpace(msg.ToolStatus)
	if msg.FileState != nil {
		item.Revisions = make(map[string]string)
		for _, state := range append(append(append([]message.TrackedFileState{}, msg.FileState.Reads...), msg.FileState.Writes...), msg.FileState.Deletes...) {
			if state.Path != "" && state.SHA256 != "" {
				item.Revisions[state.Path] = state.SHA256
			}
		}
		if len(item.Revisions) == 0 {
			item.Revisions = nil
		}
	}
	a.addEvidenceCandidate(item)
}
