// Package agent implements the core agent loop that drives the
// LLM ↔ Tool execution cycle and exposes a stream of events for the TUI.
package agent

import (
	"context"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/ratelimit"
	"github.com/keakon/chord/internal/tools"
)

// Internal event types used by the MainAgent event loop.
const (
	EventNativeReceipt        = "native_receipt"
	EventUserMessage          = "user_message"
	eventResponsesSteerResult = "responses_steer_result"
	eventResponsesSteerState  = "responses_steer_state"
	EventAppendContext        = "append_context" // append user message to ctx without calling LLM (e.g. !shell output)
	EventLLMResponse          = "llm_response"
	EventToolResult           = "tool_result"
	EventTurnCancelled        = "turn_cancelled"
	EventTurnCancelRequested  = "turn_cancel_requested" // cancel accepted while no turn existed yet (payload: *turnCancelRequestPayload)
	EventAgentError           = "agent_error"
	EventExecutePlan          = "execute_plan" // Internal: execute a plan file after user selects target agent (payload: *executePlanPayload)
	EventSessionControl       = "session_control"
	EventModelPoolSwitch      = "model_pool_switch"
	EventMCPControl           = "mcp_control"
	EventMCPControlDone       = "mcp_control_done"

	// Multi-agent orchestration event types.
	EventAgentDone               = "agent_done" // SubAgent completed its task
	EventAgentNotify             = tools.EventAgentNotify
	EventEscalate                = tools.EventEscalate // SubAgent requests owner/MainAgent intervention
	EventSubAgentMailbox         = "subagent_mailbox"  // structured mailbox message from or about a SubAgent
	EventSubAgentStateChanged    = "subagent_state_changed"
	EventSubAgentCloseRequested  = "subagent_close_requested"
	EventSubAgentProgressUpdated = "subagent_progress_updated"
	EventSubAgentSendMessage     = "subagent_send_message"
	EventSubAgentStop            = "subagent_stop"
	// EventSubAgentIdleNudgesExhausted reports a worker that stopped after the
	// bounded idle prompts. The main loop parks it as idle and raises an
	// owner-visible risk alert instead of failing the task.
	EventSubAgentIdleNudgesExhausted = "subagent_idle_nudges_exhausted"
	eventExternalNavigationReady     = "external_navigation_ready"
	EventAgentLog                    = "agent_log"                 // Informational log from SubAgent (e.g. buffer overflow warning)
	EventSubAgentRequestBoundary     = "subagent_request_boundary" // SubAgent LLM request finished; apply deferred routing changes
	EventJobFinished                 = tools.EventBackgroundObjectFinished
	EventContinue                    = "continue"              // re-run LLM with existing context (no new user message)
	EventHandoffResolve              = "handoff_resolve"       // user decision for a pending handoff (payload: *handoffResolvePayload)
	EventLoopAssessment              = "loop_assessment"       // internal loop-controller decision point after a completed assistant round
	EventLLMFallbackBoundary         = "llm_fallback_boundary" // update a pending fallback request before provider dispatch
	EventLLMRetryBoundary            = "llm_retry_boundary"    // update a request before the first target attempt of a retry round
	eventProgressNoticeDispatch      = "progress_notice_dispatch"

	// Durable compaction (async worker); payloads are *compactionDraft / error.
	EventCompactionReady           = "compaction_ready"
	EventCompactionFailed          = "compaction_failed"
	EventCompactionCancel          = "compaction_cancel"
	EventCompactionOversizeSuspend = "compaction_oversize_suspend" // LLM call suspended due to oversize while compaction running

	// EventRefreshReductionStats recomputes the visible context-reduction
	// stats off the restore path; payload is unused.
	EventRefreshReductionStats = "refresh_reduction_stats"
)

// Event is an internal event in the MainAgent event loop.
type Event struct {
	Type     string
	TurnID   uint64
	Payload  any
	Seq      uint64
	SourceID string // identifies which agent sent the event (e.g. "main", "agent-1")
}

// LLMResponsePayload wraps an LLM response for the internal event bus.
type LLMResponsePayload struct {
	streamRequestSeq            uint64
	NativeTools                 *message.NativeToolHistory
	QuestionResults             []string
	Content                     string
	ThinkingBlocks              []message.ThinkingBlock
	ResponsesOutput             []message.ResponsesOutputItem
	ResponsesProviderResponseID string
	GeminiParts                 []message.GeminiReplayPart
	ToolCalls                   []message.ToolCall
	StopReason                  string
	ThinkingToolcallMarkerHit   bool
	ReasoningContent            string              // full reasoning text when marker hit
	Usage                       *message.TokenUsage // token usage for this round; nil when the provider did not return usage
	RequestBatch                uint64              // actual main-model request sequence assigned before dispatch
}

// ToolResultPayload wraps a tool execution result for the internal event bus.
type ToolResultPayload struct {
	deliveryCommit      *deliveryCommitAck
	DeliveredFiles      []message.DeliveredFile
	SkillActivation     *skillActivationCandidate
	DirectoryDiscovery  *directoryInstructionDiscovery
	JobOutputReceipt    *tools.JobResultOutboxKey
	receiptSessionEpoch uint64
	CallID              string
	Name                string
	ArgsJSON            string
	Audit               *message.ToolArgsAudit
	Result              string
	// Payload is Result before diagnostic notes were appended, and Notes are
	// those notes. Result stays the model-visible combination; carrying the two
	// apart lets the UI parse the tool's actual output instead of a string the
	// runtime decorated for the model.
	Payload     string
	Notes       []string
	Images      []message.ContentPart // image parts to inject into model context after the batch completes
	ResultRefs  []tools.ResultRef     // immutable results the tool stored as session artifacts
	Error       error
	TurnID      uint64
	Duration    time.Duration
	Diff        string              // unified diff for Write/Edit tools; not sent to LLM
	DiffAdded   int                 // full added-line count before any diff truncation
	DiffRemoved int                 // full removed-line count before any diff truncation
	FileCreated bool                // true when Write created a file that did not previously exist
	LSPReviews  []message.LSPReview // per-file last-review snapshots for directly edited files
	FileState   *message.ToolFileState
	// RecoveryState classifies synthetic results synthesized during session
	// restore or a failed intent barrier (not_started / outcome_unknown).
	// Ordinary runtime results leave it empty.
	RecoveryState string
	// walltimeTarget is runtime-only ownership metadata captured when the tool
	// reached its execution anchor; it is never serialized into tool messages.
	walltimeTarget *walltimeTarget
	// composedTexts carries the display/context texts when the execution
	// goroutine already ran composition and the sync append hook; the loop
	// skips its own composition then. Runtime-only, never serialized.
	composedTexts    *composedToolResultTexts
	speculativeHooks *speculativeToolHooks
}

// TurnCancelledPayload carries the pending tool calls that must be explicitly
// closed in the UI when a turn is cancelled. The main agent also persists
// synthetic terminal tool-result messages for these calls so session restore can
// show them as cancelled instead of pending forever.
type TurnCancelledPayload struct {
	TurnID uint64
	Calls  []PendingToolCall
	// MarkToolCallsFailed turns synthetic terminal tool results for already
	// declared calls into error results instead of cancelled results.
	MarkToolCallsFailed bool
	// KeepPendingUserMessagesQueued suppresses the usual idle-time pending-input
	// drain so cancellation does not immediately auto-run any remaining queued
	// work on the IdleEvent it just produced.
	KeepPendingUserMessagesQueued bool
	// PauseMailboxDelivery prevents retryable mailbox results from opening a
	// new turn until the next explicit user action.
	PauseMailboxDelivery bool
	// CommitPendingUserMessagesWithoutTurn appends queued user messages to the
	// durable context/transcript but does not start a follow-up LLM turn.
	CommitPendingUserMessagesWithoutTurn bool
}

// acceptedUserMessage is a raw main-agent user message on its way to the event
// loop. AcceptedOrder is the arrival order the sender assigned it, which is what
// an earlier cancel request is compared against: a message accepted at or below
// the cancel's watermark keeps its place in the transcript but not the work.
type acceptedUserMessage struct {
	InputID       string
	RequestID     string
	Content       string
	Parts         []message.ContentPart
	AcceptedOrder int64
}

// turnCancelRequestPayload carries the accepted-message watermark a cancel
// request observed while no turn was active. The event loop applies it to the
// turns started by messages accepted up to there, so a cancel that arrives
// between acceptance and turn creation still lands.
type turnCancelRequestPayload struct {
	AcceptedUpTo int64
}

// HandoffResult wraps the data from a Handoff tool invocation.
type HandoffResult struct {
	PlanPath string
	// ArgsJSON is the effective handoff tool arguments (holds plan_path).
	// Retained so the final ToolResultEvent can be emitted with the original args
	// once the user confirms or rejects the handoff.
	ArgsJSON string
	// CallID is the tool call the deferred result belongs to. The success or
	// rejection result is delivered against this ID after the user decides.
	CallID string
	// Result is the handoff tool's raw execution result before the user decision.
	Result string
	// Duration is the handoff tool's actual execution duration. It is recorded
	// when the tool finishes and replayed with the deferred ToolResultEvent, so
	// the card's footer shows only the tool execution, never the user wait.
	Duration time.Duration
	// RequestID correlates the TUI/headless decision callback back to this
	// handoff wait. It is assigned when the handoff becomes user-visible and is
	// used to settle the User wait and ignore stale decisions.
	RequestID string
}

type loopExitResult struct {
	CallID           string
	Reason           string
	AssistantContent string
	TurnID           uint64
	ArgsJSON         string
}

type SubAgentStateChangedPayload struct {
	State      SubAgentState
	Summary    string
	InstanceID string
	TaskID     string
	Attempt    uint64
}

// SubAgentIdleNudgesExhaustedPayload reports a worker whose plain-text stops
// outlived the bounded idle prompts. It never represents a terminal task
// outcome; the main loop parks the task as idle and alerts its owner.
type SubAgentIdleNudgesExhaustedPayload struct {
	TaskID     string
	InstanceID string
	Attempt    uint64
	// TurnID binds the exhaustion to the turn whose budget it spent. A stale
	// event that reaches the loop after the worker started a new turn (or a new
	// request) must not park it or raise an owner alert.
	TurnID uint64
	Count  int
	Reason string
}

type SubAgentCloseRequestedPayload struct {
	Reason         string
	ClosedReason   string
	FinalState     SubAgentState
	Completion     *CompletionEnvelope
	CleanupAttempt int
	ForceRelease   bool

	// worker carries the external runtime for a close request whose runtime
	// was already removed from the registry (a session switch abandoned a
	// still-running worker). It never crosses a protocol boundary; it only
	// lets the event reach its settlement after the registry lookup fails.
	worker *externalWorker
}

type SubAgentProgressUpdatedPayload struct {
	Summary string
}

type subAgentControlResult struct {
	Handle tools.TaskHandle
	Err    error
}

type SubAgentSendMessagePayload struct {
	Parts         []message.ContentPart
	RequestID     string
	Ctx           context.Context
	CallerAgentID string
	CallerTaskID  string
	TaskID        string
	Message       string
	Kind          string
	// NoWake is targeted notify with wake=false: a worker parked waiting for
	// its owner records the message instead of being resumed.
	NoWake bool
	Reply  chan subAgentControlResult
}

type SubAgentStopPayload struct {
	Ctx           context.Context
	CallerAgentID string
	CallerTaskID  string
	TaskID        string
	Reason        string
	Reply         chan subAgentControlResult
}

// ---------------------------------------------------------------------------
// AgentEvent — events sent to the TUI (or any external consumer).
// ---------------------------------------------------------------------------

// AgentEvent is the sealed interface for events emitted to the TUI layer.
type AgentEvent interface{ agentEvent() }

// StreamTextEvent carries an incremental text chunk from the LLM.
type StreamTextEvent struct {
	Text    string
	AgentID string // originating agent ("" = main agent)
	// TurnID and RequestSeq identify the streaming segment that produced this
	// chunk: the turn it belongs to plus the request sequence within that turn
	// (0 = unknown, e.g. test-built events; one turn holds several requests
	// when tools or compaction continue the turn). The pair is what
	// StreamSegmentEndedEvent reports the end of, so a late chunk can be
	// attributed to the segment that produced it even when a newer request has
	// already taken over the agent's streaming card.
	TurnID     uint64
	RequestSeq uint64
}

func (StreamTextEvent) agentEvent() {}

// StreamTextCommitEvent replaces a request's accumulated deltas with its
// sanitized final text before StreamSegmentEndedEvent. If the agent later
// discards that response, an empty commit retracts the same segment even
// after it has ended. A missing event is not an empty confirmation.
type StreamTextCommitEvent struct {
	Text       string
	AgentID    string // originating agent ("" = main agent)
	TurnID     uint64
	RequestSeq uint64
}

func (StreamTextCommitEvent) agentEvent() {}

// StreamSegmentEndedEvent reports that the request goroutine which produced an
// agent's streamed text has finished its final flush and will emit no more
// content for the segment identified by (AgentID, TurnID, RequestSeq). It is
// sent by the producing goroutine after its last delta on the same output
// channel, so a consumer that reaches it may settle that segment's streaming
// card; the card must never be settled on a scheduling idle signal before it,
// or a batch flushed afterwards would open a second card holding the tail of
// the same reply.
type StreamSegmentEndedEvent struct {
	AgentID    string // originating agent ("" = main agent)
	TurnID     uint64
	RequestSeq uint64
}

func (StreamSegmentEndedEvent) agentEvent() {}

// ThinkingStartedEvent is emitted when the first thinking delta is received
// in a block, so the TUI can start that agent's "thought duration" timer.
// TurnID and RequestSeq identify the streaming segment the same way
// StreamThinkingDeltaEvent does, so a placeholder thinking card created here
// is not settled by an older request's StreamSegmentEndedEvent.
type ThinkingStartedEvent struct {
	AgentID    string
	TurnID     uint64
	RequestSeq uint64
}

func (ThinkingStartedEvent) agentEvent() {}

// StreamThinkingEvent carries a complete thinking block from the LLM.
// It is emitted once per thinking block (after the block is fully assembled),
// not incrementally — this avoids flooding the output channel during extended
// thinking sessions that may produce thousands of small deltas.
type StreamThinkingEvent struct {
	Text    string // full thinking content for this block
	AgentID string // originating agent ("" = main agent)
	// TurnID and RequestSeq carry the same streaming segment identity as
	// StreamThinkingDeltaEvent, so a thinking card created by this final payload
	// — a short block that never flushed a delta — is still attributed to the
	// segment that produced it.
	TurnID     uint64
	RequestSeq uint64
}

func (StreamThinkingEvent) agentEvent() {}

// StreamThinkingDeltaEvent carries an incremental thinking chunk for streaming display.
// Emitted every ~150ms while thinking is in progress, so users see thinking as it evolves.
// The final complete thinking block is still sent via StreamThinkingEvent on thinking_end.
type StreamThinkingDeltaEvent struct {
	Text    string // incremental thinking content since last delta
	AgentID string // originating agent ("" = main agent)
	// ThinkingMode is non-empty for provider-classified streams. "summary" is
	// user-visible generated reasoning summary text; hidden reasoning never
	// produces this event.
	ThinkingMode string
	// TurnID and RequestSeq mirror StreamTextEvent's segment identity so a
	// thinking card is attributed to the same producer segment as the answer
	// text of that request.
	TurnID     uint64
	RequestSeq uint64
}

func (StreamThinkingDeltaEvent) agentEvent() {}

// StreamThinkingPartEndEvent marks the end of a visible thinking summary part
// while keeping the surrounding thinking card open. The next thinking delta
// may continue in the same card, including when a tool call is interleaved.
type StreamThinkingPartEndEvent struct {
	AgentID    string
	TurnID     uint64
	RequestSeq uint64
}

func (StreamThinkingPartEndEvent) agentEvent() {}

// StreamRollbackEvent asks the UI to discard the currently streaming assistant
// output for an agent (used when a provider-side incremental attempt must be
// rolled back and retried with full input).
type StreamRollbackEvent struct {
	Reason  string
	AgentID string
}

func (StreamRollbackEvent) agentEvent() {}

// ToolCallStartEvent is emitted when the LLM begins a tool invocation.
type ToolCallStartEvent struct {
	ID       string
	Name     string
	ArgsJSON string
	AgentID  string // originating agent ("" = main agent)
}

func (ToolCallStartEvent) agentEvent() {}

// LoopNoticeEvent displays the loop continuation/control note that is also
// sent to the model for the next continued request.
type LoopNoticeEvent struct {
	Title    string
	Text     string
	DedupKey string
}

func (LoopNoticeEvent) agentEvent() {}

// StreamContinueEvent notifies the TUI that a preserved stream interruption is
// being resumed. Text mirrors the durable KindStreamContinue user message that
// was just appended for this pool — empty when the pool resumes from the
// trailing interrupted assistant turn without extra input. The TUI settles the
// interrupted assistant card, and when Text is non-empty renders it as the
// status card for that message: Text is never display-only copy, so what the
// user sees is exactly what the model was sent.
type StreamContinueEvent struct {
	Text    string
	AgentID string // originating agent ("" = main agent)
}

func (StreamContinueEvent) agentEvent() {}

// LoopStateChangedEvent notifies the TUI that loop-controller state changed and
// any loop-dependent pills/activity text should refresh immediately.
type LoopStateChangedEvent struct{}

func (LoopStateChangedEvent) agentEvent() {}

// YoloModeChangedEvent notifies the TUI that the YOLO mode toggled.
type YoloModeChangedEvent struct {
	Enabled bool
}

func (YoloModeChangedEvent) agentEvent() {}

// ToolCallUpdateEvent refreshes the visible arguments for an already-started tool call.
// Used for streaming providers that deliver tool arguments incrementally.
// When ArgsStreamingDone is true, ArgsJSON is the final accumulated argument JSON
// for this speculative card and the temporary "chars received" indicator should
// be cleared immediately even before execution-state/result events arrive.
// InputText carries the accumulated raw text of a freeform tool input (Responses
// custom apply_patch deltas); TUI previews render it verbatim instead of
// re-deriving the text from ArgsJSON.
type ToolCallUpdateEvent struct {
	ID                string
	Name              string
	ArgsJSON          string
	InputText         string
	ArgsStreamingDone bool
	AgentID           string // originating agent ("" = main agent)
}

func (ToolCallUpdateEvent) agentEvent() {}

// ToolCallDiscardEvent asks the UI to remove a speculative tool card that did
// not become part of the finalized assistant tool_calls/request context.
type ToolCallDiscardEvent struct {
	ID      string
	Name    string
	AgentID string // originating agent ("" = main agent)
	Reason  string
}

func (ToolCallDiscardEvent) agentEvent() {}

// ToolCallExecutionState is the live execution phase of a visible tool card.
type ToolCallExecutionState string

const (
	// ToolCallExecutionStateReceiving means the provider is still streaming
	// the tool arguments. The tool has not been dispatched yet.
	ToolCallExecutionStateReceiving ToolCallExecutionState = "receiving"
	ToolCallExecutionStateQueued    ToolCallExecutionState = "queued"
	ToolCallExecutionStateRunning   ToolCallExecutionState = "running"
)

// ToolCallExecutionEvent updates the live execution phase for an already-visible
// tool card after finalize. It distinguishes truly queued work from actively
// running work so the TUI does not animate tools that are only waiting on a
// later batch.
type ToolCallExecutionEvent struct {
	ID       string
	Name     string
	ArgsJSON string
	State    ToolCallExecutionState
	AgentID  string // originating agent ("" = main agent)
}

func (ToolCallExecutionEvent) agentEvent() {}

// ToolProgressSnapshot is a best-effort structured progress snapshot for a
// visible running tool card. Zero values mean "no known progress".
type ToolProgressSnapshot struct {
	Label   string
	Current int64
	Total   int64
	Text    string
}

// ToolProgressEvent updates the visible progress for an already-started tool
// call. It never replaces start/end lifecycle events.
type ToolProgressEvent struct {
	CallID   string
	Name     string
	AgentID  string // originating agent ("" = main agent)
	Progress ToolProgressSnapshot
}

func (ToolProgressEvent) agentEvent() {}

// ToolResultEvent is emitted after a tool execution completes.
type ToolResultEvent struct {
	DeliveredFiles []message.DeliveredFile
	// JobOutputReceipt identifies a successful terminal job_output read so the
	// TUI can suppress the duplicate background completion card while keeping
	// both durable transcript rows.
	JobOutputReceipt *message.JobOutputReceipt
	// Diagnostic adds a non-fatal error-panel record without emitting an agent-loop error.
	Diagnostic *ToolErrorDiagnostic
	CallID     string
	Name       string
	ArgsJSON   string // full tool arguments (available after streaming completes)
	Audit      *message.ToolArgsAudit
	Result     string
	// Payload is Result before diagnostic notes were appended, Notes are those
	// notes. They travel separately so the card can parse the tool's own output
	// instead of a string the runtime decorated for the model.
	Payload     string
	Notes       []string
	DoneReport  string
	Status      message.ToolResultStatus
	AgentID     string // originating agent ("" = main agent)
	Parts       []message.ContentPart
	Diff        string                 // unified diff for Write/Edit tools (not sent to LLM)
	DiffAdded   int                    // full added-line count before any diff truncation
	DiffRemoved int                    // full removed-line count before any diff truncation
	FileCreated bool                   // true when Write created a file that did not previously exist
	FileState   *message.ToolFileState // committed file states, including successful subsets of error results
	Duration    time.Duration          // wall-clock execution time for the completed tool
	// RecoveryState mirrors message.ToolRecoveryState for synthetic restore /
	// barrier-failure results; ordinary results leave it empty.
	RecoveryState string
}

func (ToolResultEvent) agentEvent() {}

// ErrorEvent carries an error that occurred during the agent loop.
type ErrorEvent struct {
	Err       error
	AgentID   string // originating agent ("" = main agent)
	Silent    bool   // if true, do not render BlockError in conversation flow (only record to error panel)
	Provider  string // provider name (for Silent retry errors)
	Model     string // model ID (for Silent retry errors)
	Key       string // masked key label (for Silent retry errors; not guaranteed unique)
	AccountID string // OAuth account ID (for Silent retry errors)
	Email     string // OAuth account email (for Silent retry errors)
}

func (ErrorEvent) agentEvent() {}

// AssistantMessageEvent is emitted when a finalized assistant message has been
// appended to the conversation context. This is the stable, post-streaming
// representation — no rollback or retry will change it.
//
// Consumers that need "what the assistant just said" should use this event
// rather than watching StreamTextEvent deltas or waiting for IdleEvent.
type AssistantMessageEvent struct {
	FileLinkBaseDir string
	AgentID         string // originating agent ("" = main agent)
	TaskID          string // delegated task ID; empty for the main agent
	AgentType       string // delegated agent definition name; empty for the main agent
	ParentAgentID   string // owner agent instance ID; empty for the main agent
	Text            string // assistant text content (may be empty if only tool calls)
	ToolCalls       int    // number of tool calls in this response
}

func (AssistantMessageEvent) agentEvent() {}

// IdleEvent signals that the agent has finished processing and is waiting
// for new user input.
type IdleEvent struct{}

func (IdleEvent) agentEvent() {}

// GlobalIdleEvent signals that the main agent and all SubAgents have no
// active work. Unlike IdleEvent, it is safe to use for user-facing completion
// notifications and external idle protocols.
//
// SuppressUserNotification is set when the agent reaches global quiescence
// without a real work cycle since the previous GlobalIdleEvent. This includes
// startup, session/navigation, and configuration actions. Consumer-side idle
// state (headless control plane, hooks) must keep processing the event
// regardless; only user-facing completion notifications (such as terminal OSC)
// should honor this flag.
type GlobalIdleEvent struct {
	SuppressUserNotification bool
	// RunningJobs counts the session's background jobs that still owe an agent
	// a completion notification, captured on the main loop when idle is
	// emitted so it is ordered with the loop's notification consumption.
	RunningJobs int
}

func (GlobalIdleEvent) agentEvent() {}

// NotificationEvent requests a user-facing notification for a condition that
// is not global idle. Confirm and Question keep their structured interaction
// events; this event covers explicit waits that do not have a modal response
// channel, such as a loop decision after the automatic Done limit is reached.
type NotificationEvent struct {
	Reason   string
	Message  string
	WaitKind string
}

func (NotificationEvent) agentEvent() {}

const (
	NotificationReasonUserInputRequired = "user_input_required"

	NotificationWaitKindPermission = "permission"
	NotificationWaitKindHandoff    = "handoff"
	NotificationWaitKindLoop       = "loop"
	NotificationWaitKindNotify     = "notify"
)

// PendingDraftConsumedEvent signals that a queued draft was actually appended
// to the conversation context and is now part of the transcript.
type PendingDraftConsumedEvent struct {
	Target   InputTarget
	InputID  string
	Revision uint64
	WorkID   string
	DraftID  string
	Parts    []message.ContentPart
	AgentID  string // "" = main agent
}

func (PendingDraftConsumedEvent) agentEvent() {}

// UserMessageCommittedEvent reports the canonical parts of a user submission.
// The TUI replaces its transient attachment copies, including parts dropped by
// the model's capability filter.
type UserMessageCommittedEvent struct {
	AgentID      string
	RequestID    string
	MessageIndex int
	Parts        []message.ContentPart
}

func (UserMessageCommittedEvent) agentEvent() {}

// RequestCycleStartedEvent signals that the runtime has started a new main
// request cycle. TUI should reset request-scoped display progress immediately;
// subsequent transport progress belongs to the new cycle.
type RequestCycleStartedEvent struct {
	AgentID string // "" = main agent
	TurnID  uint64
}

func (RequestCycleStartedEvent) agentEvent() {}

// UsageUpdatedEvent signals that session usage (input/output tokens, cost)
// was just updated after an LLM round. The TUI uses this to refresh usage
// displays during tool-call loops, not only after the turn ends (IdleEvent).
type UsageUpdatedEvent struct{}

func (UsageUpdatedEvent) agentEvent() {}

// HandoffEvent signals that plan generation has finished. The TUI prompts
// the user to select a target agent for execution (default: builder). The handoff
// tool's terminal result is deferred until the user confirms, rejects, or cancels,
// so this event also carries enough data to update the originating handoff tool card.
type HandoffEvent struct {
	PlanPath string
	// CallID is the handoff tool call this decision updates.
	CallID string
	// ArgsJSON carries the original handoff tool arguments for the tool card.
	ArgsJSON string
	// RequestID correlates the TUI/headless decision callback back to this
	// handoff wait (used for user-wait settlement and stale-decision guarding).
	RequestID string
	// AgentID is the instance id of the agent whose handoff tool call triggered
	// the request, normalized so "main" identifies the main agent. Only the
	// main agent can call handoff, so this is currently always "main"; it is
	// carried so the TUI switches focus to the request's origin like it does
	// for confirm and question dialogs.
	AgentID string
}

func (HandoffEvent) agentEvent() {}

// handoffCancelledReasonSuperseded marks a handoff wait discarded because a new
// turn or session switch replaced it before the user decided.
const handoffCancelledReasonSuperseded = "superseded"

// HandoffCancelledEvent tells the TUI that a pending handoff was discarded
// before the user decided, so the selector matching RequestID must be closed.
// It is only emitted for a wait that was actually shown (a request id exists);
// dropping a not-yet-promoted handoff has no modal to close. Reason names the
// cause (currently always handoffCancelledReasonSuperseded). The deferred
// handoff tool result is settled as cancelled independently. Never emitted at
// shutdown: the process is exiting and no UI is left to update.
type HandoffCancelledEvent struct {
	RequestID string
	Reason    string
}

func (HandoffCancelledEvent) agentEvent() {}

// InfoEvent carries an informational message for display in the TUI.
// Used for non-error status messages (e.g. export/resume success).
type InfoEvent struct {
	Message string
	AgentID string // originating agent ("" = main agent)
}

func (InfoEvent) agentEvent() {}

// ToastEvent carries a transient notification message.
// Level is one of: "info", "warn", "error".
type ToastEvent struct {
	Message  string
	Level    string
	Category string // same-category queued toasts are merged; empty = no merge
	AgentID  string // originating agent ("" = main agent)
}

func (ToastEvent) agentEvent() {}

// PersistenceHealthEvent reports a change of the main transcript's persistence
// health. Degraded=true means writes are failing and tool dispatch is paused
// by the intent barrier; the TUI shows a persistent indicator until a
// Degraded=false event clears it.
type PersistenceHealthEvent struct {
	Degraded bool
	Reason   string
}

func (PersistenceHealthEvent) agentEvent() {}

// MainSessionPersistedEvent reports that the session identified by Epoch has a
// successfully persisted main transcript record. It is emitted at most once per
// session epoch so the TUI only registers a resumable session after its main log
// exists, never from a pre-write in-memory guess.
type MainSessionPersistedEvent struct {
	Epoch uint64
}

func (MainSessionPersistedEvent) agentEvent() {}

// MemoryHealthEvent reports a change of background memory health. Degraded=true
// means memory extraction is stalled — setup failed, or a commit or extraction
// cannot proceed without external intervention — so the TUI repaints the MEMORY
// pill instead of keeping the health state it happened to render first.
type MemoryHealthEvent struct {
	Degraded bool
}

func (MemoryHealthEvent) agentEvent() {}

// CompactionStatusEvent drives the TUI background compaction slot precisely.
// Status is one of the CompactionStatus* constants below.
// Progress events carry response bytes and stream event counts accumulated
// across the request attempts made by one compaction task.
// Ready is TUI-only: it marks a produced draft parked for the continuation
// barrier. Headless drops it like progress, because control-plane consumers
// resolve a compaction slot on any non-started status.
type CompactionStatusEvent struct {
	Status string
	Bytes  int64
	Events int64
	// Trigger names the compaction trigger kind (manual | usage_driven |
	// length_recovery | oversize_driven | model_driven).
	// Empty on events that
	// predate the field or do not carry a trigger.
	Trigger string
	// Reason is the optional human-readable skip/failure reason.
	Reason string
	// PlanID is the bounded compaction plan identifier so control-plane
	// consumers and the gateway can correlate a terminal outcome with the
	// specific plan that produced it.
	PlanID string
	// Synthetic marks lifecycle events that never occupied the compaction
	// slot: the synchronous interval/cooldown skip emits a
	// started + terminal pair on a fresh plan id to keep the control-plane
	// started/terminal contract, but no worker runs behind it. Single-slot
	// consumers (the TUI pill, the gateway LastCompaction snapshot) must not
	// let a synthetic pair overwrite the state of a compaction that is still
	// running; they may still show it when the slot is idle.
	Synthetic bool
}

func (CompactionStatusEvent) agentEvent() {}

const (
	CompactionStatusStarted   = "started"
	CompactionStatusProgress  = "progress"
	CompactionStatusReady     = "ready"
	CompactionStatusSucceeded = "succeeded"
	CompactionStatusSkipped   = "skipped"
	CompactionStatusFailed    = "failed"
	CompactionStatusCancelled = "cancelled"
)

// AgentStartedEvent signals that a delegated SubAgent has started running.
type AgentStartedEvent struct {
	AgentID         string
	PreviousAgentID string
	TaskID          string
	AgentType       string
	Description     string
	ParentAgentID   string
	ParentTaskID    string
}

func (AgentStartedEvent) agentEvent() {}

// AgentNotifyEvent carries a non-blocking SubAgent update to its owner.
type AgentNotifyEvent struct {
	AgentID       string
	TaskID        string
	AgentType     string
	ParentAgentID string
	ParentTaskID  string
	TargetAgentID string
	TargetTaskID  string
	Kind          string
	// Subtype refines an alert kind for the UI: the stall watchdog raises
	// risk_alert for a stalled worker and risk_alert + stall_resolved when
	// that worker recovers, so the TUI can badge the two differently instead
	// of showing "AGENT BLOCKED" for an episode that already ended.
	Subtype string
	Message string
}

func (AgentNotifyEvent) agentEvent() {}

// MailboxQueuedEvent tells the TUI that a mailbox row has been durably
// accepted and is waiting for delivery. The row remains visible until the
// corresponding transcript append is durable.
type MailboxQueuedEvent struct {
	Message SubAgentMailboxMessage
}

func (MailboxQueuedEvent) agentEvent() {}

// MailboxDeliveryDroppedEvent tells the TUI that a mailbox row this process
// was holding can no longer be delivered, so its waiting row must be removed.
// It is emitted when the in-memory delivery reference is abandoned — not when
// delivery succeeds — and the durable row is deliberately left untouched: an
// unconsumed message is still replayed by a later restore, and the event only
// stops the session from showing a row that will never settle in this session.
// The operator-facing detail rides on the accompanying ToastEvent, so the
// event itself carries only the id the TUI keys its queued row by.
type MailboxDeliveryDroppedEvent struct {
	MessageID string
}

func (MailboxDeliveryDroppedEvent) agentEvent() {}

// MailboxDeliveryResolvedEvent tells the TUI that a mailbox message was
// acknowledged through a worker follow-up and is no longer waiting.
type MailboxDeliveryResolvedEvent struct {
	MessageID string
}

func (MailboxDeliveryResolvedEvent) agentEvent() {}

// MailboxTranscriptAppendedEvent tells the TUI that a mailbox message was
// appended to the target conversation and its transcript write completed.
type MailboxTranscriptAppendedEvent struct {
	Message       message.Message
	TargetAgentID string
	MessageIndex  int
}

func (MailboxTranscriptAppendedEvent) agentEvent() {}

// ContextNoticeEvent tells the TUI that a context-pressure notice became
// durable: the dispatch confirmation point appends the notice text to the
// agent's transcript before emitting this event, so the card is backed by a
// real message and a restored session rebuilds the same card from
// message.KindContextNotice instead of losing a live-only notice. MessageIndex
// is the transcript index of that persisted message.
//
// Level separates the runtime states so the card can badge them apart; it is
// one of contextNoticePressure, contextNoticeImminent or
// contextNoticeWarning. AgentID attributes the notice to the SubAgent that
// emitted it; the empty string is the main session.
type ContextNoticeEvent struct {
	Level        string
	Message      string
	MessageIndex int
	AgentID      string
}

func (ContextNoticeEvent) agentEvent() {}

// SubAgentCancellationAppendedEvent tells the TUI that a durable cancellation
// fact was appended to the SubAgent transcript. The same message builds the
// live and restored card.
type SubAgentCancellationAppendedEvent struct {
	Message      message.Message
	MessageIndex int
	AgentID      string
}

func (SubAgentCancellationAppendedEvent) agentEvent() {}

// AgentTranscriptRebuiltEvent tells the TUI that an agent's durable transcript
// was rewritten in place (a SubAgent context compaction) and every block's
// MessageIndex in a view of that transcript may have shifted. The TUI rebuilds
// the focused view from the rewritten transcript when it is focused on
// AgentID; views of other agents are unaffected.
type AgentTranscriptRebuiltEvent struct {
	AgentID string
}

func (AgentTranscriptRebuiltEvent) agentEvent() {}

// LSPFollowupEvent tells the TUI that late LSP diagnostics became durable: the
// dispatch confirmation point appended them to the main transcript as a
// message.KindLSPFollowup message before emitting this event, so the card is
// backed by that message and a restored session rebuilds it. Message is the
// bare follow-up text; MessageIndex is the transcript index of the message.
type LSPFollowupEvent struct {
	Message      string
	MessageIndex int
	AgentID      string
}

func (LSPFollowupEvent) agentEvent() {}

// ContextNoticeClearedEvent withdraws only cards whose durable messages were
// removed. MessageIndices contains sorted indices in the pre-rewrite transcript.
type ContextNoticeClearedEvent struct {
	MessageIndices []int
}

func (ContextNoticeClearedEvent) agentEvent() {}

// Context notice badges. Grace (imminent) and startup (warning) share one
// upper-threshold record; pressure is the lower-threshold record; manual is
// the user-requested /compact imperative notice. The order is also the
// injection priority ladder: a live higher level suppresses new injections of
// the levels below it.
const (
	contextNoticePressure = "pressure"
	contextNoticeImminent = "imminent"
	contextNoticeWarning  = "warning"
	contextNoticeManual   = "manual"
)

// Request-only notice based on growth since this model's usage reading.
const contextNoticeStageBoundary = "stage_boundary"

// AgentDoneEvent signals that a SubAgent has completed its task.
// Emitted to control-plane consumers and TUI so they can update state.
type AgentDoneEvent struct {
	AgentID       string // instance ID (e.g. "agent-1")
	TaskID        string // plan task ID (e.g. "3") or ad-hoc ID (e.g. "adhoc-1")
	AgentType     string // delegated agent definition name
	ParentAgentID string // owner agent instance ID
	ParentTaskID  string // owner delegated task ID; empty when owned by main
	Summary       string // completion summary from Complete tool
	Message       string // exact mailbox user message sent to the owner model
}

func (AgentDoneEvent) agentEvent() {}

// AgentStatusEvent carries a SubAgent status update for the TUI sidebar.
// Used to reflect agent lifecycle changes (running, idle, error, etc.).
type AgentStatusEvent struct {
	AgentID string // instance ID (e.g. "agent-1")
	Status  string // e.g. "running", "idle", "error", "done"
	Message string // human-readable detail
}

func (AgentStatusEvent) agentEvent() {}

// SubAgentInputDeliveryEvent reports the outcome of a follow-up sent to a
// subagent task without a reply channel (focused TUI input). The composer
// optimistically marks that input in flight; this event retires the marker when
// the message becomes a queued next attempt or is rejected outright.
type SubAgentInputDeliveryEvent struct {
	AgentID   string
	RequestID string
	Status    string // SubAgentInputDeliveryQueued or SubAgentInputDeliveryFailed
}

func (SubAgentInputDeliveryEvent) agentEvent() {}

const (
	SubAgentInputDeliveryQueued = externalInputQueued
	SubAgentInputDeliveryFailed = "failed"
)

// ModelPoolSelectorTargetKind identifies which runtime model-pool setting the
// TUI selector should edit.
type ModelPoolSelectorTargetKind string

const (
	ModelPoolSelectorTargetCurrentView   ModelPoolSelectorTargetKind = "current_view"
	ModelPoolSelectorTargetMainRole      ModelPoolSelectorTargetKind = "main_role"
	ModelPoolSelectorTargetAgentOverride ModelPoolSelectorTargetKind = "agent_override"
	ModelPoolSelectorTargetSubAgentTask  ModelPoolSelectorTargetKind = "subagent_task"
)

// ModelPoolSelectorTarget describes the explicit target edited by the model-pool selector.
// Current-view selection follows the active TUI focus (main role or focused SubAgent).
// Main role selection changes the current project-scoped model pool. Agent override
// selection changes the named agent's explicit fixed pool and may also offer a
// restore-default action.
type ModelPoolSelectorTarget struct {
	Kind      ModelPoolSelectorTargetKind `json:"kind"`
	AgentName string                      `json:"agent_name,omitempty"`
	TaskID    string                      `json:"task_id,omitempty"`
}

// ModelSelectEvent signals the TUI to open the model pool selector overlay.
// Emitted in response to /models for the current view.
type ModelSelectEvent struct {
	Target ModelPoolSelectorTarget
}

func (ModelSelectEvent) agentEvent() {}

// MCPSelectEvent signals the TUI to open the MCP server selector overlay.
// Emitted in response to /mcp with no arguments.
type MCPSelectEvent struct{}

func (MCPSelectEvent) agentEvent() {}

// SkillSelectEvent signals the TUI to open the skill selector overlay. It is
// emitted for a bare `/skill`; the TUI reads the focused agent's per-skill
// visibility and load state from its state provider so the dialog renders the
// same authorization the loader applies.
type SkillSelectEvent struct{}

func (SkillSelectEvent) agentEvent() {}

// RunningModelChangedEvent signals that the active running model has changed.
// Emitted after a manual model switch or fallback switch so the TUI can
// update the sidebar without waiting for the next idle snapshot.
type RunningModelChangedEvent struct {
	AgentID          string // "" = main agent, non-empty = sub-agent instance ID
	ProviderModelRef string // selected model (user's choice)
	RunningModelRef  string // actually running model (may differ during fallback)
}

func (RunningModelChangedEvent) agentEvent() {}

// ModelPoolSelectionChangedEvent signals that a durable task's selected pool
// changed durably. Consumers should re-read FocusedModelState instead of
// deriving display state from this event; the snapshot is the source of truth.
type ModelPoolSelectionChangedEvent struct {
	AgentID      string
	TaskID       string
	SelectedPool string
	RunningPool  string
	Pending      bool
}

func (ModelPoolSelectionChangedEvent) agentEvent() {}

// RoleChangedEvent signals that the MainAgent's active role has changed.
// The TUI uses this to update the role pill in the status bar.
type RoleChangedEvent struct {
	Role string // new active role name (e.g. "planner", "builder")
}

func (RoleChangedEvent) agentEvent() {}

// RoleSelectEvent signals the TUI to open the main-role selector overlay.
// Emitted in response to /role with no arguments so the user can pick the
// active main-mode role from a dialog instead of cycling with the TUI shortcut.
type RoleSelectEvent struct{}

func (RoleSelectEvent) agentEvent() {}

// SessionSelectEvent signals the TUI to open the session picker overlay.
// Emitted when the user runs /resume with no arguments; the user then
// chooses a session from the list to restore.
// Prefetched reports that Sessions is the emitter's complete listing, so the
// TUI renders it directly instead of calling ListSessionSummaries(); without it
// an empty list is indistinguishable from a list that is still loading.
type SessionSelectEvent struct {
	Sessions   []SessionSummary // pre-fetched list when Prefetched is set
	Prefetched bool
}

func (SessionSelectEvent) agentEvent() {}

// SessionSwitchStartedEvent signals that a local session-control operation has
// started and the TUI should show transient loading feedback until the switch
// either completes (SessionRestoredEvent) or fails (ErrorEvent/IdleEvent).
// Kind is one of: "resume", "new", "fork", sessionSwitchKindPlanExecution.
type SessionSwitchStartedEvent struct {
	Kind      string
	SessionID string // optional target session ID (for /resume)
}

func (SessionSwitchStartedEvent) agentEvent() {}

// sessionSwitchKindPlanExecution marks the automatic switch that starts plan
// execution in a fresh session (the approve branch of a pending handoff). It is
// not user navigation, but it replaces the planner session just like one, so
// the TUI must drop the replaced session's scoped state (queued mailbox waiting
// rows, dead dialogs) instead of keeping it in the execution session.
const sessionSwitchKindPlanExecution = "plan"

// SessionRestoredEvent signals that the conversation was restored from
// a persisted session (e.g. after /resume <id>). The TUI should rebuild
// the viewport from the current messages so the restored history is visible.
type SessionRestoredEvent struct {
	Epoch                   uint64
	PreserveRequestActivity bool
	// PreserveComposerState marks a rebuild that rewrites only the current
	// session's history (a durable compaction) instead of replacing the
	// session. The TUI rebuilds the transcript but must keep the composer state
	// the user is still holding on to: pending attachments, queued input, and
	// per-agent drafts stay valid because the session did not change.
	PreserveComposerState bool
}

func (SessionRestoredEvent) agentEvent() {}

// SessionTitleChangedEvent signals that the current session's custom title
// changed, so title-bearing UI surfaces can refresh without rebuilding history.
type SessionTitleChangedEvent struct {
	Title string
}

func (SessionTitleChangedEvent) agentEvent() {}

// WorkDirChangedEvent signals that an agent's active checkout changed. It is
// an invalidation, not a snapshot: it carries only the new generation, and the
// consumer reads the whole state through WorkDirSnapshot, so a notification
// that races a newer switch still converges on the latest release instead of
// mixing the path of one release with the identity of another.
type WorkDirChangedEvent struct {
	Generation uint64
}

func (WorkDirChangedEvent) agentEvent() {}

// ForkSessionEvent is emitted after a fork (ee chord) operation completes.
// Parts holds the content of the forked message so the TUI can load it
// into the composer for editing.
type ForkSessionEvent struct {
	Parts []message.ContentPart
}

func (ForkSessionEvent) agentEvent() {}

// EnvStatusUpdateEvent signals that background environment state changed
// (currently MCP connectivity), so the TUI should re-read state providers.
type EnvStatusUpdateEvent struct{}

func (EnvStatusUpdateEvent) agentEvent() {}

// BackgroundResultAppendedEvent reports that a finished background job's
// result was durably appended to TargetAgentID's transcript at MessageIndex.
// It is the only live source of a JOB RESULT card: the card is built after the
// backing message is persisted, so a restored session rebuilds the same card
// from the transcript (see messagesToBlocksWithThinkingTranslations) and a
// queued-but-undelivered result never shows a card without a message.
type BackgroundResultAppendedEvent struct {
	Message       message.Message
	TargetAgentID string
	MessageIndex  int
}

func (BackgroundResultAppendedEvent) agentEvent() {}

// RateLimitUpdatedEvent is emitted when a new rate-limit snapshot is available
// for the current API key. The TUI should re-read CurrentRateLimitSnapshot.
type RateLimitUpdatedEvent struct {
	Snapshot *ratelimit.KeyRateLimitSnapshot
}

func (RateLimitUpdatedEvent) agentEvent() {}

// KeyPoolChangedEvent signals that API key availability (cooldown / selection)
// changed; the TUI should re-read KeyStats and schedule key-pool ticks.
type KeyPoolChangedEvent struct{}

func (KeyPoolChangedEvent) agentEvent() {}

// ConfirmRequestEvent is sent to the TUI when a tool invocation requires user
// confirmation. The TUI shows the dialog and then calls ResolveConfirm on the
// agent with the user's choice.
type ConfirmRequestEvent struct {
	ToolName            string
	ArgsJSON            string
	RequestID           string
	Timeout             time.Duration
	NeedsApproval       []string
	AlreadyAllowed      []string
	NeedsApprovalRules  []permission.Rule
	AlreadyAllowedRules []permission.Rule
	// DoneReport is the completion report content for Done tool confirmation.
	DoneReport string
	// ForceDenyReason means the dialog must only allow denial with a non-empty reason.
	ForceDenyReason bool
	// AgentID is the instance id of the agent whose tool call triggered the
	// confirmation, normalized so "main" identifies the main agent. The TUI
	// switches focus to this agent so the user sees the context the request
	// originated from before answering.
	AgentID string
	// PathScope is the path evaluation scope of the confirmed call: the
	// executing agent's base dir plus the repository checkout roots. Clients
	// that offer a rule suggestion derive patterns from it so the offered rule
	// matches the same spelling the permission engine uses.
	PathScope permission.PathScope
}

func (ConfirmRequestEvent) agentEvent() {}

// Confirm resolution outcomes carried by ConfirmResolvedEvent.Outcome.
const (
	// ConfirmOutcomeApproved / ConfirmOutcomeDenied mean a client answered
	// through ResolveConfirm.
	ConfirmOutcomeApproved = "approved"
	ConfirmOutcomeDenied   = "denied"
	// ConfirmOutcomeTimeout means the wait deadline expired and the call was
	// auto-denied without an answer. Clients with no local countdown (headless
	// control plane) learn the request stopped being actionable only from this
	// event.
	ConfirmOutcomeTimeout = "timeout"
	// ConfirmOutcomeCancelled means the wait ended early: the turn or agent was
	// cancelled, or shutdown began.
	ConfirmOutcomeCancelled = "cancelled"
)

// ConfirmResolvedEvent tells clients that a confirmation reached a terminal
// outcome and its request id is no longer actionable. A client that still shows
// the request must close it without answering; a late ResolveConfirm for the
// same id is a no-op. Emitted for every ConfirmRequestEvent that was delivered
// to a consumer, whatever ends the wait (answer, deadline, cancellation).
type ConfirmResolvedEvent struct {
	RequestID string
	ToolName  string
	AgentID   string
	Outcome   string
}

func (ConfirmResolvedEvent) agentEvent() {}

type ConfirmRuleIntentResultEvent struct {
	RequestID string                    `json:"request_id"`
	Results   []ConfirmRuleIntentResult `json:"results"`
}

type ConfirmRuleIntentResult struct {
	Tool    string `json:"tool"`
	Pattern string `json:"pattern"`
	Error   string `json:"error,omitempty"`
}

func (ConfirmRuleIntentResultEvent) agentEvent() {}

// Question close reasons that are not model-visible question outcomes. They
// mean the request was closed by the system rather than answered or timed out.
const (
	QuestionResolvedReasonCancelled = "cancelled"
	QuestionResolvedReasonError     = "error"
)

// ---------------------------------------------------------------------------
// Granular activity tracking
// ---------------------------------------------------------------------------

// ActivityType represents the specific technical state of an agent's LLM or tool loop.
type ActivityType string

// Activity types that mirror an LLM request phase derive from the
// message.StatusDelta wire names, so a reducer can convert a status delta into
// an activity without a translation table. Idle, preparing, and executing have
// no status-delta counterpart: they describe the agent loop itself.
const (
	ActivityWaitingInput   ActivityType = "waiting_input"
	ActivityIdle           ActivityType = "idle"
	ActivityPreparing      ActivityType = "preparing"
	ActivityConnecting     ActivityType = message.StatusDeltaConnecting
	ActivityWaitingHeaders ActivityType = message.StatusDeltaWaitingHeaders
	ActivityWaitingToken   ActivityType = message.StatusDeltaWaitingToken
	ActivityStreaming      ActivityType = message.StatusDeltaStreaming
	ActivityExecuting      ActivityType = "executing"
	ActivityCompacting     ActivityType = message.StatusDeltaCompacting
	ActivityRetrying       ActivityType = message.StatusDeltaRetrying
	ActivityRetryingKey    ActivityType = message.StatusDeltaRetryingKey
	ActivityCooling        ActivityType = message.StatusDeltaCooling
)

// AgentActivityEvent is emitted to the TUI to show real-time progress.
type AgentActivityEvent struct {
	AgentID string
	Type    ActivityType
	Detail  string // e.g. "3 tools", "retry 2/6", "45s"
	// Deadline, when non-zero, is the wall-clock time a bounded wait is
	// expected to end (API key cooldown). The status bar renders the remaining
	// time for such waits instead of the elapsed phase time.
	Deadline time.Time
}

func (AgentActivityEvent) agentEvent() {}

// RequestProgressEvent reports cumulative visible response progress for the
// currently active request of an agent. Bytes are cumulative received bytes for
// visible response payload/status metadata tracked by the agent; Events counts
// visible stream/status events received so far. Zero values mean "no known
// visible progress yet".
type RequestProgressEvent struct {
	AgentID string
	Bytes   int64
	Events  int64
	Done    bool
}

func (RequestProgressEvent) agentEvent() {}

// TodosUpdatedEvent is emitted when the todo list changes via TodoWrite.
type TodosUpdatedEvent struct {
	Todos []tools.TodoItem
}

func (TodosUpdatedEvent) agentEvent() {}
