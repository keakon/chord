package message

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/keakon/chord/internal/ratelimit"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ContentPartType string

func (t ContentPartType) String() string {
	return string(t)
}

const (
	ContentPartText  ContentPartType = "text"
	ContentPartImage ContentPartType = "image"
	ContentPartPDF   ContentPartType = "pdf"
)

// StatusDelta.Type values emitted by provider implementations and the retry
// loop. They are the wire-level names shared with every consumer that maps a
// request phase onto UI state, so both sides must agree on the exact string.
const (
	StatusDeltaConnecting     = "connecting"
	StatusDeltaWaitingHeaders = "waiting_headers"
	StatusDeltaWaitingToken   = "waiting_token"
	StatusDeltaStreaming      = "streaming"
	StatusDeltaRetrying       = "retrying"
	StatusDeltaRetryingKey    = "retrying_key"
	StatusDeltaCooling        = "cooling"
	StatusDeltaCompacting     = "compacting"
)

const (
	ToolStatusSuccess   = "success"
	ToolStatusError     = "error"
	ToolStatusCancelled = "cancelled"
)

// ToolRecoveryState classifies a synthetic tool result produced during session
// restore, distinguishing "never started" from "started but outcome unknown".
// Ordinary results leave the field empty.
const (
	ToolRecoveryStateNotStarted     = "not_started"
	ToolRecoveryStateOutcomeUnknown = "outcome_unknown"
)

// ContentPart is one part of a multi-part user message (text, image, or pdf).
type ContentPart struct {
	ArtifactID  string          `json:"artifact_id,omitempty"`  // immutable generated original kept even for text-only callers
	Type        ContentPartType `json:"type"`                   // "text", "image", or "pdf"
	Text        string          `json:"text,omitempty"`         // for type="text"
	DisplayText string          `json:"display_text,omitempty"` // optional TUI-only summary for large hidden text parts
	InlineToken string          `json:"inline_token,omitempty"` // optional TUI-only marker for atomic inline composer tokens; InlineImageTokenMarker marks image references
	MimeType    string          `json:"mime_type,omitempty"`    // for type="image"/"pdf", e.g. "image/png" or "application/pdf"
	Data        []byte          `json:"data,omitempty"`         // for type="image"/"pdf", raw bytes (not persisted; loaded from ImagePath)
	ImagePath   string          `json:"image_path,omitempty"`   // for type="image"/"pdf", path to persisted file on disk
	FileName    string          `json:"file_name,omitempty"`    // optional display name for image/pdf attachments
	// DataBytes records the size of the blob persisted at ImagePath. It is
	// stamped when the part is materialized to disk, so byte/token estimates
	// account for the payload without loading it: restored parts keep Data
	// empty (the blob is resolved lazily) while still reporting their size.
	DataBytes int64 `json:"data_bytes,omitzero"`
}

// IsBinary reports whether the part carries out-of-band binary bytes (an image
// or a PDF) rather than inline text. Binary parts have their Data persisted to
// a session file and reloaded on restore, so persistence/restore/clone paths
// treat image and pdf parts identically.
func (p ContentPart) IsBinary() bool {
	return p.Type == ContentPartImage || p.Type == ContentPartPDF
}

// ContentPartsEqual reports whether two part lists carry identical content.
// Data is compared by bytes, so a lazily resolved part (Data empty, ImagePath
// set) differs from an in-memory copy holding the same bytes — callers
// comparing request-surface projections against durable history compare the
// same resolution state on both sides, which is the state that matters.
func ContentPartsEqual(a, b []ContentPart) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ap, bp := &a[i], &b[i]
		if ap.Type != bp.Type || ap.ArtifactID != bp.ArtifactID || ap.Text != bp.Text ||
			ap.DisplayText != bp.DisplayText || ap.InlineToken != bp.InlineToken ||
			ap.MimeType != bp.MimeType || ap.ImagePath != bp.ImagePath ||
			ap.FileName != bp.FileName || ap.DataBytes != bp.DataBytes ||
			!bytes.Equal(ap.Data, bp.Data) {
			return false
		}
	}
	return true
}

// PayloadBytes reports the binary payload size of the part: the inline bytes
// when they are held in memory, otherwise the size recorded when the blob was
// materialized to disk. Wire/estimate paths use this so a lazily resolved
// part (Data empty, ImagePath set) still accounts for its payload.
func (p ContentPart) PayloadBytes() int64 {
	if len(p.Data) > 0 {
		return int64(len(p.Data))
	}
	if p.DataBytes > 0 {
		return p.DataBytes
	}
	return 0
}

type IgnoredToolArgReason string

// Each ignored-argument reason describes why a value did not participate in
// execution: the field was never declared ("unrecognized"), an earlier
// duplicate occurrence lost to last-value-wins ("shadowed"), or an optional
// field was given an explicit null, which validation accepts as omission
// ("null").
const (
	IgnoredToolArgReasonUnrecognized IgnoredToolArgReason = "unrecognized"
	IgnoredToolArgReasonShadowed     IgnoredToolArgReason = "shadowed"
	IgnoredToolArgReasonNull         IgnoredToolArgReason = "null"
)

// IgnoredToolArg records one argument value that was present in the requested
// JSON but did not participate in execution. ValueJSON preserves the original
// JSON value for user-visible tool-card rendering.
type IgnoredToolArg struct {
	Path      string               `json:"path"`
	ValueJSON string               `json:"value_json,omitempty"`
	Reason    IgnoredToolArgReason `json:"reason"`
}

type InvalidToolArgReason string

const (
	InvalidToolArgReasonMissing InvalidToolArgReason = "missing"
	InvalidToolArgReasonInvalid InvalidToolArgReason = "invalid"
)

// InvalidToolArg records an argument that prevented a tool call from passing
// schema validation. Missing arguments have no ValueJSON; invalid arguments
// retain the value supplied by the caller for inline TUI highlighting.
type InvalidToolArg struct {
	Path      string               `json:"path"`
	ValueJSON string               `json:"value_json,omitempty"`
	Reason    InvalidToolArgReason `json:"reason"`
}

// ToolArgsAudit records how a tool call's requested arguments differ from the
// effective execution arguments after confirmation, hooks, and automatic
// argument sanitization.
type ToolArgsAudit struct {
	OriginalArgsJSON  string           `json:"original_args_json,omitempty"`
	EffectiveArgsJSON string           `json:"effective_args_json,omitempty"`
	UserModified      bool             `json:"user_modified,omitzero"`
	EditSummary       string           `json:"edit_summary,omitempty"`
	IgnoredArgs       []IgnoredToolArg `json:"ignored_args,omitempty"`
	InvalidArgs       []InvalidToolArg `json:"invalid_args,omitempty"`
}

// ToolFileState records durable file-state metadata emitted by file tools.
// It is used only to restore runtime safety sentinels across session restore;
// file contents are not persisted here or re-injected into model context.
type ToolFileState struct {
	Reads   []TrackedFileState `json:"reads,omitempty"`
	Writes  []TrackedFileState `json:"writes,omitempty"`
	Deletes []TrackedFileState `json:"deletes,omitempty"`
	Changes []ToolFileChange   `json:"changes,omitempty"`
}

// ToolFileChange records one committed file mutation for UI attribution.
// TargetPath is set only for moves; Deleted distinguishes deletes from
// zero-line-delta writes such as mode-only or binary changes.
type ToolFileChange struct {
	Path       string `json:"path"`
	TargetPath string `json:"target_path,omitempty"`
	Added      int    `json:"added,omitzero"`
	Removed    int    `json:"removed,omitzero"`
	Deleted    bool   `json:"deleted,omitzero"`
}

// TrackedFileState records the observed state of one file at tool completion.
type TrackedFileState struct {
	Path         string `json:"path"`
	SHA256       string `json:"sha256,omitempty"`
	Exists       bool   `json:"exists"`
	ChangedStart int    `json:"changed_start,omitzero"` // 1-based pre-edit line range; zero means whole file/unknown
	ChangedEnd   int    `json:"changed_end,omitzero"`
	LineDelta    int    `json:"line_delta,omitzero"`
}

func (s *ToolFileState) Clone() *ToolFileState {
	if s == nil {
		return nil
	}
	cloned := &ToolFileState{}
	if len(s.Reads) > 0 {
		cloned.Reads = append([]TrackedFileState(nil), s.Reads...)
	}
	if len(s.Writes) > 0 {
		cloned.Writes = append([]TrackedFileState(nil), s.Writes...)
	}
	if len(s.Deletes) > 0 {
		cloned.Deletes = append([]TrackedFileState(nil), s.Deletes...)
	}
	if len(s.Changes) > 0 {
		cloned.Changes = append([]ToolFileChange(nil), s.Changes...)
	}
	return cloned
}

// HasChanges reports whether the persisted state records committed writes or
// deletes. FileState is the source of truth for per-file mutations: a tool can
// end with an error status because some file groups failed while still
// committing the mutations recorded here. Safe to call on a nil receiver.
func (s *ToolFileState) HasChanges() bool {
	return s != nil && (len(s.Writes) > 0 || len(s.Deletes) > 0)
}

type LSPReview struct {
	Path     string `json:"path,omitempty"`
	ServerID string `json:"server_id,omitempty"`
	Errors   int    `json:"errors,omitzero"`
	Warnings int    `json:"warnings,omitzero"`
}

// JobOutputReceipt records that an owner durably consumed a terminal job
// result through job_output.
type JobOutputReceipt struct {
	JobID   string `json:"job_id"`
	TaskID  string `json:"task_id,omitempty"`
	Attempt uint64 `json:"attempt,omitzero"`
}

// Clone returns a deep copy of the audit payload.
func (a *ToolArgsAudit) Clone() *ToolArgsAudit {
	if a == nil {
		return nil
	}
	cloned := *a
	cloned.IgnoredArgs = append([]IgnoredToolArg(nil), a.IgnoredArgs...)
	cloned.InvalidArgs = append([]InvalidToolArg(nil), a.InvalidArgs...)
	return &cloned
}

// KindQuestionState identifies a local-only durable question fact.
const KindQuestionState = "question_state"

// KindLSPReview records completed LSP review counts without model content.
const KindLSPReview = "lsp_review"

// KindQuestionResult identifies a decision the runtime recorded for a question
// outside the tool result that asked it: an asynchronous answer, or a default
// the system adopted on the user's behalf. Such a message is delivered to the
// model with the user role, but it is never prose the user typed, so it does
// not count as a user turn. The outcome — not this kind — says whether the
// decision came from the user; "defaulted" is explicitly not user consent.
const KindQuestionResult = "question_result"

// KindSubAgentMailbox identifies a durable SubAgent mailbox message.
const KindSubAgentMailbox = "subagent_mailbox"

// KindSubAgentCancellation identifies a durable, metadata-only SubAgent cancellation fact.
const KindSubAgentCancellation = "subagent_cancellation"

// KindLoopNotice identifies a synthetic loop-control message.
const KindLoopNotice = "loop_notice"

// KindBackgroundResult identifies a synthetic user-role message containing a
// completion notification for a background job. It is persisted so the TUI can
// restore it as a JOB RESULT card instead of treating it as user input.
const KindBackgroundResult = "background_result"

// KindHookFeedback identifies a synthetic user-role message appended by an
// on_tool_batch_complete hook automation. It is persisted like a user message
// (the model must see the feedback) but is not user-authored: it must never
// become the latest-request anchor of a context checkpoint, a terminal title,
// or any other "what did the user ask" surface, so IsUserAuthored excludes it.
const KindHookFeedback = "hook_feedback"

// KindStreamContinue identifies a synthetic user-role continuation message
// durably appended after a streamed assistant reply was interrupted, for pools
// whose models cannot resume from a trailing assistant turn. It is real
// transcript content: the same text is sent to the model in this and every
// later request and rendered as the card the user sees, so the visible card
// always equals what the model was told. The IsUserAuthored exclusion keeps it
// away from user-authored surfaces (latest-request anchor, terminal title,
// input statistics), like the other synthetic control kinds.
const KindStreamContinue = "stream_continue"

// KindContextNotice identifies a durable synthetic user-role message that
// mirrors a context-pressure notice sent to the model. The notice rides the
// request that crosses the threshold as a turn-tail overlay, and the same text
// is appended to the transcript on that first delivery: keeping it only in the
// request would drop the signal once that request is gone, and a TUI-only card
// would make the visible transcript disagree with history. The IsUserAuthored
// exclusion keeps the synthetic notice away from user-authored surfaces
// (latest-request anchor, terminal title, input statistics).
const KindContextNotice = "context_notice"

// KindProgressNotice identifies a durable runtime reminder to report progress;
// it is not a user request or a new turn boundary.
const KindProgressNotice = "progress_notice"

// KindLSPFollowup identifies a durable synthetic user-role message carrying
// LSP diagnostics that a language server published for files written in the
// current turn after their tool results were already returned (gopls reports
// its analyzer pass about a second after the type-check pass a write waits
// for). The tool results stay unchanged; this message rides the next request
// as a turn-tail addition and is appended to the transcript when that request
// dispatches, so the card the user sees and the history the model replays
// carry the same text. LSPReviews holds the files' review counts at delivery.
// The IsUserAuthored exclusion keeps it away from user-authored surfaces.
const KindLSPFollowup = "lsp_followup"

// KindCompletionRepair identifies a durable synthetic user-role message that
// asks a worker to fix a rejected Complete call. It is transcript content (the
// model must see the rejection and the repair request), but it is engine
// authored, so the IsUserAuthored exclusion keeps it away from user-authored
// surfaces. The kind also lets restore recognize an already-written repair
// prompt instead of duplicating it.
const KindCompletionRepair = "completion_repair"

// KindReplayEvidence and KindReplayContinuation mark the pair of messages that
// modelcompat synthesizes when a target cannot replay a native tool trajectory.
// They exist only on the request face built for one provider call and are never
// written to ctxmgr or the session file, so no persisted-message predicate
// (IsUserAuthored and friends) has to recognize them. They live here so the
// Kind vocabulary stays in one place and cannot collide with a durable kind.
const (
	KindReplayEvidence     = "replay_evidence"
	KindReplayContinuation = "replay_continuation"
	// KindTurnOverlay marks request-scoped turn overlays (runtime hints such
	// as <system-reminder> blocks) appended after the conversation tail for a
	// single request. They never enter ctxmgr or the session file, and they
	// must not count as a user boundary: treating an overlay as the last user
	// message would push the reasoning-strip / validation window past the
	// current turn and strip the reasoning the backend actually consumes in
	// this turn's tool chain.
	KindTurnOverlay = "turn_overlay"
	// KindThinkingReplayPrefix marks a request-only assistant message carrying
	// reasoning from a truncated response. It is removed when a target rejects
	// the gateway-specific replay shape and must never enter durable history.
	KindThinkingReplayPrefix = "thinking_replay_prefix"
)

// Message represents a conversation message (user, assistant, or tool result).
const (
	DiagnosticSourceInstructions = "instructions"
	DiagnosticSourceMixed        = "mixed"
)

type Message struct {
	DeliveredFiles               []DeliveredFile           `json:"delivered_files,omitempty"`
	CompactionDeliveredFiles     []DeliveredFile           `json:"compaction_delivered_files,omitempty"`
	FileLinkBaseDir              string                    `json:"file_link_base_dir,omitempty"`
	DiagnosticSource             string                    `json:"-"`
	DirectoryInstructions        *DirectoryInstructions    `json:"directory_instructions,omitzero"`
	DirectoryInstructionRefs     []DirectoryInstructionRef `json:"-"`
	DirectoryInstructionDigest   string                    `json:"-"`
	SkillActivation              *SkillActivationFact      `json:"skill_activation,omitzero"`
	SkillDiscovery               *SkillDiscoveryRecord     `json:"skill_discovery,omitzero"`
	CompactionSkillActivation    *SkillActivationCarry     `json:"compaction_skill_activation,omitzero"`
	CompactionTaskEvidence       *TaskEvidence             `json:"compaction_task_evidence,omitzero"`
	CompactionResponseReceiptIDs []string                  `json:"compaction_response_receipt_ids,omitempty"`
	// Input and Responses IDs are local recovery/control-plane metadata;
	// they are not sent to providers or included in independent exports.
	InputRequestID              string                `json:"input_request_id,omitempty"`
	InputID                     string                `json:"input_id,omitempty"`
	ResponsesSteerOperationID   string                `json:"responses_steer_operation_id,omitempty"`
	ResponsesProviderResponseID string                `json:"responses_provider_response_id,omitempty"`
	NativeTools                 *NativeToolHistory    `json:"native_tools,omitzero"`
	JobOutputReceipt            *JobOutputReceipt     `json:"job_output_receipt,omitzero"`
	Question                    json.RawMessage       `json:"question,omitzero"`
	Role                        Role                  `json:"role"` // "user", "assistant", "tool"
	Content                     string                `json:"content"`
	Parts                       []ContentPart         `json:"parts,omitempty"`             // multi-part content (text + images); when set, supersedes Content
	ThinkingBlocks              []ThinkingBlock       `json:"thinking_blocks,omitempty"`   // assistant only; must be replayed verbatim
	ResponsesOutput             []ResponsesOutputItem `json:"responses_output,omitempty"`  // assistant only; ordered native Responses API output items
	GeminiParts                 []GeminiReplayPart    `json:"gemini_parts,omitempty"`      // assistant only; ordered native Gemini parts with positional signatures
	ReasoningContent            string                `json:"reasoning_content,omitempty"` // assistant only; OpenAI-compatible reasoning/thinking text for chain replay
	ToolCalls                   []ToolCall            `json:"tool_calls,omitempty"`        // non-nil for assistant tool_use
	ToolCallID                  string                `json:"tool_call_id,omitempty"`      // non-empty for tool results
	RequestBatch                uint64                `json:"request_batch,omitzero"`      // main-model request sequence that produced this assistant message
	ToolDiff                    string                `json:"tool_diff,omitempty"`         // unified diff for Write/Edit tool results
	ToolDiffAdded               int                   `json:"tool_diff_added,omitzero"`    // total added lines for Write/Edit; computed before diff truncation
	ToolDiffRemoved             int                   `json:"tool_diff_removed,omitzero"`  // total removed lines for Write/Edit; computed before diff truncation
	ToolDurationMs              int64                 `json:"tool_duration_ms,omitzero"`   // final tool elapsed time in milliseconds for restored footer display
	ToolStatus                  string                `json:"tool_status,omitempty"`       // terminal tool status: success|error|cancelled
	// ToolPayload is the tool's raw output before diagnostic notes were
	// appended, and ToolNotes are those notes. Content stays the model-visible
	// combination of both, so the UI can read the payload cleanly instead of
	// splitting the notes back out of it. Empty for tools whose output is free
	// text (see agent.toolPayloadIsStructured) and for transcripts written
	// before the split, where Content is the only copy.
	ToolPayload               string             `json:"tool_payload,omitempty"`
	ToolNotes                 []string           `json:"tool_notes,omitempty"`
	FileState                 *ToolFileState     `json:"file_state,omitzero"`
	ToolChangedPaths          []string           `json:"tool_changed_paths,omitempty"`         // runtime-observed workspace paths attributed to this tool result
	FileAttributionIncomplete bool               `json:"file_attribution_incomplete,omitzero"` // successful mutation could not be mapped to exact workspace paths
	LSPReviews                []LSPReview        `json:"lsp_reviews,omitempty"`                // per-file, per-server last-review snapshots for directly edited files
	Audit                     *ToolArgsAudit     `json:"audit,omitzero"`
	IsCompactionSummary       bool               `json:"is_compaction_summary,omitzero"`      // first user message after compaction (summary of archived history)
	CompactionSummaryMode     string             `json:"compaction_summary_mode,omitempty"`   // how the archived history was preserved (see CompactionSummaryMode* constants)
	CompactionManual          bool               `json:"compaction_manual,omitzero"`          // checkpoint came from the runtime summarizer started by a manual /compact; false for model-driven checkpoints submitted during that compaction
	CompactionWindowNumber    uint64             `json:"compaction_window_number,omitzero"`   // committed context window carried by the checkpoint
	CompactionFileRevisions   map[string]string  `json:"compaction_file_revisions,omitempty"` // key-file revisions captured when this checkpoint was created
	StopReason                string             `json:"stop_reason,omitempty"`               // assistant only; e.g. "stop", "end_turn", "max_tokens", "tool_use"
	Provenance                *MessageProvenance `json:"provenance,omitzero"`
	// CompactionRequestSources holds full-source fingerprints for request-copy
	// projection. It is persisted for resume and never sent as prompt content.
	CompactionRequestSources map[string]string `json:"compaction_request_sources,omitempty"`
	// Usage carries provider usage on imported messages; runtime session totals
	// are restored from the usage ledger, not by re-aggregating this field.
	Usage *TokenUsage `json:"usage,omitzero"`
	Kind  string      `json:"kind,omitempty"` // control/display subtype, e.g. "loop_notice"
	// NoticeLevel carries the context-pressure level of a KindContextNotice
	// message (pressure|imminent|warning). It is TUI metadata for the card
	// badge; the model only ever sees Content.
	NoticeLevel string `json:"notice_level,omitempty"`
	// ResultRefs holds the JSON array of immutable ResultRefs a tool stored
	// while producing this result. It is runtime-written, so later requests can
	// resolve the artifact ids without reading the model-visible content.
	ResultRefs json.RawMessage `json:"result_refs,omitzero"`
	// RequestArtifactRefs carries structured refs for a request-only overlay
	// without requiring consumers to recover them from model-visible text.
	RequestArtifactRefs json.RawMessage `json:"-"`
	// PressureCycleID identifies the runtime pressure cycle that produced a
	// KindContextNotice row. One cycle writes at most one row, and a restore
	// continues the cycle counter past the IDs already on disk instead of
	// opening a duplicate cycle for pressure the transcript already records.
	PressureCycleID      uint64                        `json:"pressure_cycle_id,omitzero"`
	Mailbox              *MailboxMetadata              `json:"mailbox,omitzero"`
	SubAgentCancellation *SubAgentCancellationMetadata `json:"subagent_cancellation,omitzero"`
	MailboxAckID         string                        `json:"-"` // transient runtime-only mailbox ack marker; never persisted
	// MCPTools carries a request-only provider mount. It never enters ctxmgr or
	// session JSONL; MainAgent reconstructs it at a fixed conversation anchor.
	MCPTools []ToolDefinition `json:"-"`
	// ToolRecoveryState classifies synthetic tool results synthesized during
	// session restore (not_started / outcome_unknown). Ordinary runtime tool
	// results leave it empty.
	ToolRecoveryState string `json:"tool_recovery_state,omitempty"`
}

// MailboxMetadata identifies a durable SubAgent mailbox message in an agent's
// conversation. Content remains the exact user message sent to the model.
// SourceJob and EventID identify a Shell job notification sent with `chord
// notify`; both are empty for agent-to-agent mailbox messages.
type MailboxMetadata struct {
	MessageID     string          `json:"message_id,omitempty"`
	ArtifactRefs  json.RawMessage `json:"artifact_refs,omitzero"`
	AgentID       string          `json:"agent_id,omitempty"`
	TaskID        string          `json:"task_id,omitempty"`
	OwnerAgentID  string          `json:"owner_agent_id,omitempty"`
	OwnerTaskID   string          `json:"owner_task_id,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	MessageType   string          `json:"message_type,omitempty"`
	Subtype       string          `json:"subtype,omitempty"`
	SourceTaskID  string          `json:"source_task_id,omitempty"`
	SourceAttempt uint64          `json:"source_attempt,omitzero"`
	SourceJob     string          `json:"source_job,omitempty"`
	EventID       string          `json:"event_id,omitempty"`
	TargetTaskID  string          `json:"target_task_id,omitempty"`
	TargetAttempt uint64          `json:"target_attempt,omitzero"`
	CorrelationID string          `json:"correlation_id,omitempty"`
	InReplyTo     string          `json:"in_reply_to,omitempty"`
}

// SubAgentCancellationMetadata identifies the cancelled task attempt and its
// actor. This local runtime fact is stored for the transcript card, not sent
// to a model as a user request.
type SubAgentCancellationMetadata struct {
	AgentID       string `json:"agent_id,omitempty"`
	TaskID        string `json:"task_id,omitempty"`
	Attempt       uint64 `json:"attempt,omitzero"`
	Actor         string `json:"actor,omitempty"`
	Reason        string `json:"reason,omitempty"`
	DroppedInputs int    `json:"dropped_inputs,omitzero"`
}

// IsUserAuthored reports whether msg represents input authored by the user
// rather than a synthetic user-role control or mailbox message.
//
// This is the single source of truth for that distinction: every surface that
// asks "did the user say this" — the latest-request anchor of a context
// checkpoint, terminal titles, input statistics, and the model-compat
// current-turn boundary — must agree, so a synthetic user-role message never
// counts as a new turn just because it carries the user role.
func IsUserAuthored(msg Message) bool {
	if msg.Role != RoleUser || msg.IsCompactionSummary {
		return false
	}
	switch msg.Kind {
	case KindDirectoryInstructions, KindDirectoryInstructionProjection, KindSkillDiscovery, KindQuestionState, KindQuestionResult, KindSubAgentMailbox, KindSubAgentCancellation, KindLoopNotice, KindBackgroundResult, KindHookFeedback, KindStreamContinue, KindContextNotice, KindProgressNotice, KindLSPFollowup, KindLSPReview, KindCompletionRepair:
		return false
	case KindTurnOverlay:
		// Request-scoped runtime hints ride the request tail as user-role
		// messages. They never reach durable history, but a consumer that
		// inspects a request face still must not treat one as a user turn.
		return false
	default:
		return !IsQuestionDecision(msg)
	}
}

// A durable checkpoint that keeps an unsuccessful tool batch in the live
// transcript elides the successful siblings' bodies and leaves this marker in
// their place. The marker stays model-visible, so it is a persisted content
// contract: producers format it with FormatToolResultElided, and surfaces that
// must not print it verbatim (anything rendering for the user) recognize it
// with ToolResultElidedBytes.
const (
	toolResultElidedPrefix = "[result elided by checkpoint: "
	toolResultElidedSuffix = " bytes]"
)

// FormatToolResultElided renders the marker a durable checkpoint writes in
// place of a tool result body it removed, reporting the payload bytes the
// elision took out of the request surface.
func FormatToolResultElided(bytes int) string {
	return fmt.Sprintf("%s%d%s", toolResultElidedPrefix, bytes, toolResultElidedSuffix)
}

// ToolResultElidedBytes reports the payload bytes a durable checkpoint removed
// from a tool result body when content is exactly the elision marker. It
// returns false for ordinary output that merely mentions the marker text.
func ToolResultElidedBytes(content string) (int, bool) {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, toolResultElidedPrefix) || !strings.HasSuffix(trimmed, toolResultElidedSuffix) {
		return 0, false
	}
	digits := trimmed[len(toolResultElidedPrefix) : len(trimmed)-len(toolResultElidedSuffix)]
	size, err := strconv.Atoi(digits)
	if err != nil || size < 0 {
		return 0, false
	}
	return size, true
}

// ToolCall represents a single tool invocation by the LLM.
type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
	// RawArgs preserves the provider's original argument text before any
	// zero-width sanitization or malformed-sentinel replacement. It is
	// in-memory only: it must never be persisted or replayed, and it is not
	// proof of what the model meant — only of the bytes the provider delivered.
	RawArgs string `json:"-"`
	// ThoughtSignature is Gemini's per-part thought signature attached to this
	// function call. It must be replayed verbatim with the functionCall part on
	// subsequent Gemini requests (Gemini 3 rejects function-call history that
	// is missing it). Other providers ignore it.
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// ToolDefinition describes a tool for the LLM API's tools parameter.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

// NewSystemToolsMessage builds a request-only dynamic tool declaration. Wire
// adapters encode it using their provider-specific late-loading item shape.
func NewSystemToolsMessage(tools []ToolDefinition) Message {
	return Message{Role: RoleSystem, MCPTools: append([]ToolDefinition(nil), tools...)}
}

// StreamDelta represents an incremental piece of a streaming LLM response.
type StreamDelta struct {
	// Type is one of: "text", "tool_use_start", "tool_use_delta", "tool_use_end",
	// "thinking", "thinking_part_end", "thinking_end", "reasoning_item", "error", "status",
	// "rate_limits", "rollback", "key_switched", "key_confirmed",
	// "key_deactivated", "key_invalidated", "key_expired", "retry_error".
	//
	// key_confirmed may carry Status.ModelRef/Status.Reason to identify the
	// effective model that produced the first visible token for the current
	// streaming attempt (used for confirming fallback/key-switch UI toasts).
	//
	// key_switched may carry ModelRef to identify the attempt target whose key
	// rotated, so provider-scoped snapshots are invalidated for that provider
	// instead of whichever model the sidebar currently shows.
	//
	// reasoning_item carries a finalized reasoning output item (with its
	// encrypted_content) so an interrupted turn can persist the reasoning
	// alongside its partial message and replay it as the message's required
	// preceding item.
	Type string // delta category
	Text string // for Type="text" or "thinking"
	// ThinkingMode identifies the semantics of a thinking delta. Empty keeps
	// the provider's existing generic thinking behavior; summary is user-visible
	// generated summary text; hidden is provider-internal reasoning that must
	// never reach the TUI.
	ThinkingMode  string
	ToolCall      *ToolCallDelta                  // for Type="tool_use_*"
	Status        *StatusDelta                    // for Type="status"
	RateLimit     *ratelimit.KeyRateLimitSnapshot // for Type="rate_limits"
	Rollback      *RollbackDelta                  // for Type="rollback"
	ReasoningItem *ResponsesOutputItem            // for Type="reasoning_item"
	ModelRef      string                          // for Type="key_switched": the attempt target whose key rotated (provider/model[@variant])
	AccountID     string                          // for Type="key_deactivated"/"key_invalidated"/"key_expired"/"retry_error": the OAuth account ID
	Email         string                          // for Type="key_deactivated"/"key_invalidated"/"key_expired"/"retry_error": the OAuth account email, if available
	Err           error                           // for Type="retry_error": the error from a failed retry attempt
	Provider      string                          // for Type="retry_error": provider name
	Model         string                          // for Type="retry_error": model ID
	MaskedKey     string                          // for Type="retry_error": masked key label (safe for logs/UI, not guaranteed unique)
	Progress      *StreamProgressDelta            // optional cumulative/request progress hint for status bar or transport diagnostics
	Event         *StreamEventDelta               // optional low-level provider stream event diagnostics
}

const (
	StreamDeltaText     = "text"
	StreamDeltaThinking = "thinking"
	// StreamDeltaThinkingPartEnd marks the end of a visible thinking summary
	// part without closing the surrounding thinking block. Providers use it
	// when the current summary is complete but more reasoning or a tool call
	// may follow in the same response.
	StreamDeltaThinkingPartEnd = "thinking_part_end"
	StreamDeltaThinkingEnd     = "thinking_end"
	StreamDeltaReasoningItem   = "reasoning_item"
	StreamDeltaError           = "error"
	StreamDeltaStatus          = "status"
	StreamDeltaRateLimits      = "rate_limits"
	StreamDeltaRollback        = "rollback"

	StreamDeltaToolUseStart = "tool_use_start"
	StreamDeltaToolUseDelta = "tool_use_delta"
	StreamDeltaToolUseEnd   = "tool_use_end"

	StreamDeltaKeySwitched    = "key_switched"
	StreamDeltaKeyConfirmed   = "key_confirmed"
	StreamDeltaKeyDeactivated = "key_deactivated"
	StreamDeltaKeyInvalidated = "key_invalidated"
	StreamDeltaKeyExpired     = "key_expired"
	StreamDeltaRetryError     = "retry_error"

	StreamThinkingModeSummary = "summary"
	StreamThinkingModeHidden  = "hidden"
)

// StatusDelta represents a technical state change during an LLM request.
type StatusDelta struct {
	Type     string // e.g. "connecting", "waiting_headers", etc.
	Detail   string // e.g. "retry 2/5"
	ModelRef string // non-empty when a model switch is in progress (e.g. fallback: "provider/model")
	Reason   string // optional machine-readable reason for model routing changes (e.g. fallback cause)
	// Deadline is the wall-clock time a bounded wait is expected to end
	// ("cooling" while every API key is rate-limited), so consumers can show
	// the remaining time instead of parsing Detail.
	Deadline time.Time
}

// StreamProgressDelta reports cumulative response transport progress observed by
// the provider/parser for the current request.
type StreamProgressDelta struct {
	Bytes  int64 // cumulative response bytes received so far; provider may include response headers
	Events int64 // cumulative stream event/data count received so far
}

// StreamEventDelta reports a parsed low-level provider stream event for trace
// diagnostics. Consumers that render user-visible output should ignore it.
type StreamEventDelta struct {
	Type string // provider event type, e.g. "response.output_text.delta"
}

// ToolCallDelta represents incremental tool call data during streaming.
type ToolCallDelta struct {
	DeferExecution bool
	ID             string
	Name           string
	Input          string // partial JSON
	// InputText carries a freeform tool input as bare text (Responses custom
	// tool deltas, e.g. apply_patch patch text). It is mutually exclusive with
	// Input: consumers accumulate it verbatim instead of treating it as JSON.
	InputText string
}

// RollbackScopeRequest discards the current request's partial text for every agent.
const RollbackScopeRequest = "request"

// RollbackDelta indicates that the current streamed assistant output is discarded.
type RollbackDelta struct {
	Scope  string
	Reason string
}

// ContextTokenUsage describes the logical window independently of billable requests.
type ContextTokenUsage struct {
	Known        bool `json:"known"`
	PromptTokens int  `json:"prompt_tokens"`
	OutputTokens int  `json:"output_tokens"`
}

// TokenUsage records billable usage and an optional logical context observation.
// OutputTokens includes reasoning; cache and reasoning fields are subsets where indicated.
type TokenUsage struct {
	Context            *ContextTokenUsage `json:"context,omitzero"`
	InputTokens        int                `json:"input_tokens"`
	OutputTokens       int                `json:"output_tokens"`
	CacheReadTokens    int                `json:"cache_read_input_tokens"`
	CacheWriteTokens   int                `json:"cache_creation_input_tokens"`
	CacheWrite1hTokens int                `json:"cache_creation_1h_input_tokens,omitzero"`
	ReasoningTokens    int                `json:"reasoning_tokens"`

	// Transient raw-provider semantics. The LLM client normalizes successful
	// responses to InputTokens including cache reads and excluding cache writes
	// before usage reaches agents or persistence.
	InputSemanticsKnown     bool `json:"-"`
	InputIncludesCacheRead  bool `json:"-"`
	InputIncludesCacheWrite bool `json:"-"`
}

// ThinkingBlock holds extended-thinking content returned by Anthropic models.
// Both fields must be preserved and sent back verbatim in subsequent API calls
// so the API can validate the conversation chain.
type ThinkingBlock struct {
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
	// Data holds an Anthropic redacted_thinking block (encrypted payload with
	// no visible text). When set, Thinking/Signature are empty and the block
	// must be replayed verbatim as a redacted_thinking content block.
	Data string `json:"data,omitempty"`
}

// Replayable reports whether the block carries the content required to be
// replayed verbatim to a provider: either thinking text plus its signature, or
// an encrypted redacted_thinking payload. Blocks with neither cannot be sent
// back as assistant history.
func (b ThinkingBlock) Replayable() bool {
	if strings.TrimSpace(b.Data) != "" {
		return true
	}
	// With display=omitted Anthropic intentionally returns an empty thinking
	// string plus a signature that still has to be replayed verbatim.
	return strings.TrimSpace(b.Signature) != ""
}

// HasReplayableThinkingBlocks reports whether any block in blocks is replayable.
func HasReplayableThinkingBlocks(blocks []ThinkingBlock) bool {
	for _, block := range blocks {
		if block.Replayable() {
			return true
		}
	}
	return false
}

// ResponsesOutputItem preserves one Responses API output item in provider
// order. Stateless replay needs the complete sequence rather than separate
// message/tool/reasoning buckets because newer models may interleave phases.
type ResponsesOutputItem struct {
	Type                string                      `json:"type"`
	ID                  string                      `json:"id,omitempty"`
	CallID              string                      `json:"call_id,omitempty"`
	Role                string                      `json:"role,omitempty"`
	Name                string                      `json:"name,omitempty"`
	Arguments           string                      `json:"arguments,omitempty"`
	Status              string                      `json:"status,omitempty"`
	Phase               string                      `json:"phase,omitempty"`
	Content             []ResponsesOutputContent    `json:"content,omitempty"`
	EncryptedContent    string                      `json:"encrypted_content,omitempty"`
	EncryptedContentRef *ReplayBlobRef              `json:"encrypted_content_ref,omitempty"`
	Summary             []ResponsesReasoningSummary `json:"summary,omitempty"`
}

type ResponsesOutputContent struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Refusal string `json:"refusal,omitempty"`
}

type ResponsesReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// GeminiReplayPart preserves the original part boundary for thought
// signatures. Type is text, thought, or function_call; ToolCallID links a
// function_call part to Message.ToolCalls without duplicating its arguments.
type GeminiReplayPart struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	ToolCallID       string `json:"tool_call_id,omitempty"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// MessageProvenance captures the producer/source metadata of a persisted
// message. It is optional and primarily used for request-time model-compat
// normalization, where provider-specific payloads may need to be replayed,
// downgraded, or dropped depending on the current target model.
type MessageProvenance struct {
	Source       string `json:"source,omitempty"`      // chord|import:claude|import:codex|import:opencode
	ProviderID   string `json:"provider_id,omitempty"` // anthropic-main / openai / gemini ...
	ModelID      string `json:"model_id,omitempty"`
	Variant      string `json:"variant,omitempty"`
	ModelRef     string `json:"model_ref,omitempty"`   // provider/model[@variant]
	WireFamily   string `json:"wire_family,omitempty"` // anthropic|openai-chat|openai-responses|gemini|unknown
	NativeFamily string `json:"native_family,omitempty"`
	Imported     bool   `json:"imported,omitzero"`
	// Origin names who triggered a synthesized message when that is not the
	// model. It stays empty for ordinary messages; a skill pair injected by the
	// user's explicit /skill request carries OriginUser, so exports and
	// session-analysis projections can tell a user-triggered load from a model
	// tool call that produced the same message shape.
	Origin string `json:"origin,omitempty"`
}

// WireFamilyResponses identifies the OpenAI Responses wire protocol in
// MessageProvenance.WireFamily. modelcompat names the same wire families for
// request normalization; message cannot import it without an import cycle.
const WireFamilyResponses = "openai-responses"

// RawReasoningDisplayable reports whether ReasoningContent may stand in for
// structured thinking blocks on display surfaces when none were captured.
// Responses reasoning_text is wire replay data unless the target explicitly
// exposes it, in which case the parser also projects it into ThinkingBlocks;
// other protocols carry user-visible reasoning in ReasoningContent directly.
func (m Message) RawReasoningDisplayable() bool {
	if strings.TrimSpace(m.ReasoningContent) == "" {
		return false
	}
	prov := m.Provenance
	if prov == nil || prov.WireFamily != WireFamilyResponses {
		return true
	}
	// Imported Responses transcripts already decided visibility at import
	// time: visible mode attaches reasoning for display, strict mode drops it.
	return prov.Imported
}

// Origin values carried by MessageProvenance.Origin.
const (
	// OriginUser marks a message the user triggered directly.
	OriginUser = "user"
)

// Response represents a complete LLM response. NativeRequestDuration is plain
// int64 nanoseconds: the value is wire-visible and the v2 engine has no
// integer representation for time.Duration.
type Response struct {
	UsageReported         bool
	NativeRequestDuration int64 `json:"native_request_duration_ns"`
	// RequestNs is the wall-clock duration of the successfully completed
	// physical request attempt, measured from just before the transport
	// submission (including connection setup) to the client's success
	// terminal. Failed attempts and interruptions have no request duration.
	RequestNs int64 `json:"request_ns,omitzero"`
	// FirstOutputNs is the latency to the first visible content delta
	// (non-blank text or summary thinking, or a tool-use delta carrying
	// actual payload), even for a failed attempt. Zero timing means "not
	// measured"; hidden-mode reasoning deltas never count as content.
	FirstOutputNs   int64 `json:"first_output_ns,omitzero"`
	NativeTools     *NativeToolHistory
	Content         string
	ThinkingBlocks  []ThinkingBlock // non-nil when extended thinking was enabled
	ResponsesOutput []ResponsesOutputItem
	GeminiParts     []GeminiReplayPart
	ToolCalls       []ToolCall
	Usage           *TokenUsage
	StopReason      string
	// ThinkingToolcallMarkerHit is true when provider-side reasoning content
	// contained pseudo tool-call template markers (e.g. "<|tool_call_begin|>").
	// This is observational metadata only; tool execution must still come from
	// structured ToolCalls.
	ThinkingToolcallMarkerHit bool
	// ReasoningContent holds the full accumulated reasoning/thinking text from
	// OpenAI-compatible providers. It is populated whenever the transport emits
	// reasoning/thinking text, and marker hits only add observational metadata so
	// the agent layer can decide whether pseudo tool-call parsing is applicable.
	ReasoningContent string
	// ProviderResponseID is the server-assigned response ID from the Responses API
	// (response.completed / response.incomplete). Used by the Codex WebSocket
	// transport for connection-scoped previous_response_id incremental requests.
	ProviderResponseID string
	// ReportedModel is the last non-empty model ID or version reported by the
	// provider in its response stream. A gateway may echo the configured name,
	// so this is runtime-only diagnostic metadata: never persisted or replayed.
	ReportedModel string `json:"-"`
	RequestBatch  uint64
	// Hosted captures provider-side (hosted) tool activity when the request
	// declared a hosted tool. In-memory only: it is never persisted or
	// replayed (see HostedObservation).
	Hosted *HostedObservation
}
