package tui

import (
	"strings"
	"time"

	"github.com/keakon/chord/internal/tui/syntax"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tui/markdownutil"
)

// BlockImagePart stores render metadata for an attached image preview.
type BlockImagePart struct {
	FileName     string
	ImagePath    string
	MimeType     string
	Data         []byte
	Index        int
	MetadataOnly bool // Historical attachments never enter the image pipeline.

	cacheKey string // Immutable source key captured by a background image command.

	RenderStartLine int
	RenderEndLine   int
	RenderCols      int
	RenderRows      int
	RenderImageID   int // ID encoded in the rendered Kitty placeholders.
}

// ThinkingTranslationView stores translated thinking content rendered below the
// original thinking block using the same Markdown/code-highlighting pipeline.
// OriginalHash records the content fingerprint of the thinking block at the
// time the translation was generated, so a restored translation can be
// discarded if the underlying thinking text has since changed.
type ThinkingTranslationView struct {
	TargetLang   string
	Content      string
	OriginalHash string
}

// BlockType enumerates the kinds of visual elements rendered in the message viewport.
type BlockType int

const (
	BlockUser BlockType = iota
	BlockAssistant
	BlockThinking // extended thinking / reasoning (always expanded)
	BlockToolCall
	BlockToolResult
	BlockError
	BlockStatus
	BlockBoundaryMarker
	BlockCompactionSummary
)

// Block represents a single visual element in the conversation.
type Block struct {
	deliveryHits     []deliveryCardHit
	compactionEntry  *compactionCardEntryHit
	FileLinkBaseDir  string
	DeliveredFiles   []message.DeliveredFile
	ID               int
	DisplaySequence  int // one-based card number within the originating agent transcript
	Type             BlockType
	Content          string // raw content (args JSON for tool calls, result text for tool results)
	streamArgs       *streamingToolArguments
	RawArgs          string // full args JSON for tool calls when Content is display-trimmed
	Collapsed        bool   // card detail folded; default true for tool and JOB RESULT cards
	ToolName         string // for tool blocks
	ToolID           string // tool call ID
	IsError          bool   // for tool results
	Streaming        bool   // true while the block is still receiving deltas
	Focused          bool   // true when selected by mouse/keyboard
	AgentID          string // originating agent ID (for future TUI Agent View Isolation)
	MailboxMessageID string // durable mailbox identity for live-to-history reconciliation

	// StartedAt is the wall clock when this block first became a live, visible
	// card in the current process. Zero after session restore from JSONL (no
	// fabricated times) or for blocks reconstructed from persisted history.
	StartedAt time.Time

	// SettledAt is the wall clock when this block reached a stable, final-visible
	// state in the current process. Zero after session restore from JSONL (no
	// fabricated times) or while still streaming / awaiting tool result / !shell.
	SettledAt time.Time

	// Tool result fields — set when the tool execution completes.
	// Stored on the same Block as the tool call so call+result render together.
	ResultContent string // tool execution result text
	// ResultPayload is ResultContent before the runtime appended diagnostic
	// notes, and ResultNotes are those notes. Empty for tools whose output is
	// free text and for results restored from a transcript written before the
	// split, where ResultContent is the only copy.
	ResultPayload      string
	ResultNotes        []string
	ResultStatus       message.ToolResultStatus     // success, error, or cancelled
	ResultDone         bool                         // true once a terminal tool event has been received (even if result is empty)
	RecoveryState      string                       // tool_recovery_state for synthetic restore / barrier-failure results
	ToolExecutionState agent.ToolCallExecutionState // empty while speculative/unknown; receiving while arguments stream; queued or running once finalize dispatches execution state
	// ToolQueuedByExecutionEvent is true when ToolExecutionState=queued originated from
	// ToolCallExecutionEvent (i.e. a real scheduler queue, such as later batches).
	// It is false for speculative cards that temporarily use queued to stop/adjust
	// animation while waiting for execution to be dispatched.
	ToolQueuedByExecutionEvent bool
	ToolProgress               *agent.ToolProgressSnapshot // optional structured progress for running tools with real progress signals
	Audit                      *message.ToolArgsAudit      // optional audit metadata for user-modified approved arguments
	PersistedDuration          int64                       // restored final elapsed time in nanoseconds from durable tool result metadata; the spill payload is wire-visible and the v2 engine has no integer representation for time.Duration

	// BackgroundObjectID links a durable status/result block to a background
	// service/job identifier so repeated finish notifications can update the same
	// visible card instead of appending duplicates.
	BackgroundObjectID string
	// BackgroundCopyContent preserves the bare background result (without the
	// system-reminder wrapper) for copy actions while Content contains the
	// card-specific display form.
	BackgroundCopyContent string
	// BackgroundHeadlineLines records which Content lines the JOB RESULT
	// formatter emitted as job headlines. Job output is free-form and may open
	// lines with the same ✓/✗/• glyphs a headline uses, so the renderer matches
	// headlines by these indices instead of re-deriving them from the text.
	// Exported so the spill round-trip keeps it alongside the Content the
	// indices point into.
	BackgroundHeadlineLines []int

	// LinkedAgentID is set for Delegate tool blocks when the result contains the
	// created subagent's instance ID (e.g. "agent-1"). The card is always
	// expanded and cannot be collapsed; pressing space/enter on the focused card
	// (not a mouse click) switches the view to that agent.
	LinkedAgentID string
	LinkedTaskID  string

	// DoneSummary is set when the linked SubAgent completes its task.
	// Displayed in the collapsed tool call view instead of the raw result.
	DoneSummary string

	// DoneReport stores the assistant's final Markdown report associated with a
	// Done tool call. It is rendered with assistant Markdown styling in the Done
	// tool card and confirmation dialog so users can review the actual completion
	// report instead of the synthetic Done tool result text.
	DoneReport string

	// Diff holds a unified diff string for Write/Edit tool calls.
	// Not sent to the LLM; used only for TUI display.
	Diff string

	// ToolCallDetailExpanded: for generic tools (not Write/Edit/Read/Todo/Question), space toggles
	// between compact (first param + 10 result lines) and full (all params + full output).
	ToolCallDetailExpanded bool

	// codeHL is a lazily-initialised syntax highlighter shared by code-like
	// tool renderers (Read/Write/Edit) and assistant markdown code blocks. It
	// caches lexer detection and rendered snippets across renders of the same block.
	codeHL *syntax.Highlighter

	// diffSectionHL holds one highlighter slot per additional file section in a
	// multi-file apply_patch diff (the first section reuses codeHL). Sharing one
	// slot across files would reset the lexer and snippet cache on every file
	// boundary during re-renders.
	diffSectionHL []*syntax.Highlighter

	// previewHL is the syntax highlighter for the live apply_patch patch
	// preview. It is separate from codeHL because the two render different
	// samples of the same block during streaming.
	previewHL *syntax.Highlighter

	// patchPreview caches the live apply_patch streaming preview: patchPreviewLen
	// gates extraction by growth (see cachedApplyPatchStreamingArgs), and
	// patchPreviewVersion identifies each distinct displayed preview so the
	// range renderer can reuse the sanitized text and line starts.
	patchPreviewLen     int
	patchPreviewText    string
	patchPreviewVersion uint64

	// previewRendered memoizes the rendered lines of the live apply_patch
	// preview so a growing patch only re-renders its tail. Keyed by
	// previewRenderedPatch (the patch text they were rendered from),
	// previewRenderedWidth, and the highlighter that produced them
	// (previewRenderedHL plus the file path it was resolved for): all of them
	// must still match for the memo to be reused. The highlighter belongs in the
	// key because a multi-file patch resolves a new file path mid-stream and
	// rebuilds the lexer in place — reusing lines rendered by the previous one
	// would leave the card in two colour schemes, with no way to recover until
	// the stream ends and the memo is dropped. Without the memo, every coalesced
	// stream step re-highlights all N lines, which is linear per step and
	// quadratic over the stream.
	previewRenderedPatch      string
	previewRenderedWidth      int
	previewRenderedHL         *syntax.Highlighter
	previewRenderedHLPath     string
	previewRenderedLines      []string
	previewRenderedBoundaries []bool

	// streamingPatchMemo caches the normalized patch, byte offsets, per-line
	// preview rule states, section boundaries and screen-row offsets for the
	// live apply_patch range renderer. It avoids splitting the complete patch
	// again when LineCount and RenderRange serve the same frame; the key is the
	// preview version, or the args length while no preview text is available.
	// The states hold the fold before each line, so an append-only growth only
	// refolds from the previous last line; boundaries and row offsets follow the
	// same truncation point because that line can flip classification while it
	// completes.
	streamingPatchPreviewVersion uint64
	streamingPatchArgsLen        int
	streamingPatchFromPreview    bool
	streamingPatchMemoValid      bool
	streamingPatchText           string
	streamingPatchLineStarts     []int
	streamingPatchLineStates     []applyPatchPreviewState
	streamingPatchLineBoundaries []bool
	streamingPatchLineRowOffsets []int

	// toolArgsCache memoizes parsed JSON arguments for tool-call rendering.
	// It must be invalidated whenever ToolName or Content changes.
	toolArgsCacheToolName string
	toolArgsCacheContent  string
	toolArgsCacheKeys     []string
	toolArgsCacheVals     map[string]string

	// toolHeaderCache memoizes derived header/detail metadata built from parsed
	// tool args. It is invalidated alongside toolArgsCache.
	toolHeaderCacheToolName       string
	toolHeaderCacheContent        string
	toolHeaderCacheHeaderParams   string
	toolHeaderCacheHeaderParamsOK bool
	toolHeaderCacheHeaderMain     string
	toolHeaderCacheHeaderGray     string
	toolHeaderCacheHeaderPartsOK  bool
	toolHeaderCacheCollapsedMain  string
	toolHeaderCacheCollapsedGray  string
	toolHeaderCacheCollapsedOK    bool
	toolHeaderCacheCollapsedReady bool
	toolHeaderCacheParamLines     []string
	toolHeaderCacheParamLinesOK   bool

	// displayWorkingDir is UI-only context used to shorten absolute tool paths
	// for rendering. It does not affect tool execution or persisted arguments.
	displayWorkingDir string
	errorHint         string

	// MsgIndex is the index of the corresponding message in the agent's message
	// list. Set for transcript-backed blocks; -1 for dynamically appended blocks
	// whose source message is not yet known.
	MsgIndex int
	// InputRequestID links an optimistic user card to its committed submission.
	InputRequestID string

	// ThinkingBlockIndex identifies which thinking block within an assistant
	// message this card represents. It is meaningful only for thinking blocks.
	ThinkingBlockIndex int

	// StreamTurnID and StreamRequestSeq identify the producer segment that owns
	// this streaming card (0 = unknown, e.g. transcript-restored or test-built
	// cards). A delta carrying the same identity continues the card; an older
	// segment's delta merges back into the card it produced; a newer one opens
	// a new card. The card is settled by the StreamSegmentEndedEvent of this
	// identity, not by a scheduling idle signal (see streamSegmentPending).
	StreamTurnID     uint64
	StreamRequestSeq uint64

	// FileRefs holds the @-mentioned file paths injected with this user message.
	// Used only for TUI display; not sent to the LLM separately (content is in Parts).
	FileRefs []string

	// ImageCount is the number of image attachments in this user message (> 0 when Parts contain images).
	ImageCount int

	// ImageParts holds metadata for each image attachment when available.
	ImageParts []BlockImagePart

	// PDFNames holds the display filenames of PDF attachments in this user
	// message. PDFs cannot be rendered inline, so they are shown as chips.
	PDFNames []string

	// UserLocalShell: merged USER + Shell-style !shell card (Type must be BlockUser).
	UserLocalShellCmd     string
	UserLocalShell        bool
	UserLocalShellPending bool
	UserLocalShellResult  string
	UserLocalShellFailed  bool

	// StatusTitle is the badge label for BlockStatus cards (e.g. "LOOP", "LOOP CONTINUE").
	StatusTitle string

	// QuestionDecision marks a status card created from a durable Question fact.
	// Its question and answer remain visible and retain their field boundaries.
	QuestionDecision bool

	// NoticeLevel is set on status cards built from a durable
	// message.KindContextNotice message and holds the context-pressure level
	// the card badged. It also marks the card for the context-notice cleanup
	// path, which drops these cards after a model switch removed their backing
	// messages; no other status card sets it.
	NoticeLevel string

	// StatusFrom / StatusKind carry the structured sender and kind of a
	// sub-agent mailbox card, so the card can render them as field rows
	// instead of flattening them into the body's prose. Both are empty for
	// every other status card.
	StatusFrom string
	StatusKind string

	// LoopAnchor marks the user block whose prompt text started or resumed loop mode.
	// It is UI-only metadata and must not be treated as transcript content.
	LoopAnchor bool

	// ThinkingParts holds per-round thinking/reasoning text for assistant
	// blocks. Each entry is one LLM round's complete thinking content,
	// rendered dimmed above the main response text.
	ThinkingParts []string

	// ThinkingMarkdownProvisional allows a visible summary stream to render
	// its active tail through the Markdown pipeline before the whole thinking
	// block ends. Hidden/raw reasoning never sets this flag.
	ThinkingMarkdownProvisional bool
	// A completed part gets a display separator only when another part starts,
	// avoiding a synthetic trailing blank line when the stream ends here.
	streamingSummaryPartEnded bool

	// ThinkingTranslations holds post-processed translated thinking content for
	// the corresponding ThinkingParts index. Empty entries mean no translated
	// content is currently available for that thinking block.
	ThinkingTranslations []ThinkingTranslationView

	// ThinkingCollapsed controls whether thinking sections are collapsed
	// to maxCollapsedThinkingLines or shown in full.
	ThinkingCollapsed bool

	// CompactionSummaryRaw stores the full persisted compaction message so the
	// TUI can switch between preview and full preserved-context views without
	// losing the expanded content.
	CompactionSummaryRaw string
	// CompactionSummaryMode records how the archived history was preserved
	// (message.CompactionSummaryMode*), so the card can say whether the
	// checkpoint is model-driven, model-summarized, a structured fallback or a
	// bare truncation. Empty for sessions written before the mode was recorded.
	CompactionSummaryMode string
	// CompactionManual records whether the checkpoint came from a manual
	// /compact. The summary mode alone cannot distinguish a manual model
	// summary from an automatic one because both use the same mode.
	CompactionManual bool
	// richMarkdownHL caches lexer detection and rendered snippets for Chord-owned
	// markdown cards that share assistant fenced-code rendering.
	richMarkdownHL *syntax.Highlighter
	// compactionSectionHL holds one highlighter slot per checkpoint section. The
	// section split is deterministic for a given card content, so a slot's
	// sample stays stable across re-renders; sharing one slot across sections would
	// reset the lexer cache once per section on every render.
	compactionSectionHL []*syntax.Highlighter

	// Render caches - invalidated when content or width changes
	mdCache                      []string
	mdCacheWidth                 int
	mdCacheContent               string
	mdCacheThemeVersion          uint64
	mdCacheSyntheticPrefixWidths []int
	mdCacheSoftWrapContinuations []bool
	// thinkingStreamSettled caches the rendered settled markdown prefix for each
	// in-flight thinking part independently from assistant body streaming caches.
	thinkingStreamSettled []thinkingStreamSettledCache
	// streamFrontierScanner incrementally tracks the settled frontier for
	// the assistant body content, avoiding full re-scans on each flush.
	streamFrontierScanner *markdownutil.StreamingFrontierScanner
	// streamSettled* caches the rendered markdown for the stable prefix of
	// in-flight streaming content. They survive append-only streaming updates so
	// unchanged settled prefixes can be reused across deltas.
	streamSettledRaw                   string
	streamProse                        streamProseCache
	streamSettledFrontier              int
	streamSettledWidth                 int
	streamSettledLines                 []string
	streamSettledPrefixedLines         []string // settled lines with the card content prefix pre-applied
	streamSettledSyntheticPrefixWidths []int
	streamSettledSoftWrapContinuations []bool
	streamTailRaw                      string
	streamTailWidth                    int
	streamTailLines                    []string
	streamTailSyntheticPrefixWidths    []int
	streamTailSoftWrapContinuations    []bool
	// streamCardHead* caches the final card-wrapped output for the stable head
	// of an in-flight streaming card (label + settled prefix) so each flush
	// only re-wraps the cheap tail lines. streamCardHeadBody holds the raw
	// (pre-background-preservation) head body lines so a growing head can be
	// verified as a prefix of the previous one and extended incrementally
	// instead of being fully re-wrapped. See Block.renderStreamingCardLines.
	streamCardHeadLines []string
	streamCardHeadBody  []string
	streamCardHeadKey   streamCardHeadKey
	// streamTableCheckedLen/streamTableFound cache the markdown-table scan over
	// the settled portion of in-flight content so each flush only scans the
	// unsettled tail. Settled frontiers sit on paragraph boundaries outside
	// code fences, so scanning regions independently matches a full scan.
	streamTableCheckedLen            int
	streamTableFound                 bool
	streamContentBuilder             *strings.Builder
	lineCache                        []string
	packedRender                     *packedRenderCache
	lineCacheWidth                   int
	lineCountCache                   int
	viewportCache                    []string
	viewportCacheWidth               int
	renderSyntheticPrefixWidths      []int
	renderSoftWrapContinuations      []bool
	renderSyntheticPrefixWidthsW     int
	renderSyntheticPrefixWidthsStart int
	virtualAssistant                 *assistantVirtualLayout
	renderLineCountChanged           func(width int)
	searchTextLower                  string
	searchTextReady                  bool
	searchMatchQueryLower            string
	searchMatchWidth                 int
	searchMatchOffset                int
	searchMatchFound                 bool
	searchMatchReady                 bool
	// bodyVisibility* memoizes the visible-text / placeholder check for the
	// streaming body it was computed from. The check strips ANSI and scans the
	// whole body, and renders with unchanged content (idle ticks, theme
	// redraws) would otherwise repeat it, so the answer is kept per body text.
	bodyVisibilityKey         string
	bodyVisibilityText        bool
	bodyVisibilityPlaceholder bool
	bodyVisibilityValid       bool
	// hotBytesMemo caches estimatedHotBytes; invalidated whenever render caches
	// are cleared (InvalidateCache) or repopulated, so the viewport hot-budget
	// recompute stays O(blocks) instead of O(total cached lines).
	hotBytesMemo      int64
	hotBytesMemoValid bool

	spillRef        *BlockSpillRef
	spillStore      *ViewportSpillStore
	spillSummary    string
	spillLineCounts map[int]int
	spillCold       bool
	// spillIdentityKey carries the card identity across a spill: spilling
	// clears Content, so a cold card could otherwise not be paired with the
	// card rebuilt from the agent messages.
	spillIdentityKey string
	lastAccess       uint64
	spillRecover     func(blockID int) *Block
}
