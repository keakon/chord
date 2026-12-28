package tui

import (
	"fmt"
	"image"
	"os"
	"strings"
	"sync"
	"time"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/golog/log"
	uv "github.com/keakon/ultraviolet"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/desktop"
	"github.com/keakon/chord/internal/inputhistory"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/composer"
	"github.com/keakon/chord/internal/tui/filecompletion"
	"github.com/keakon/chord/internal/tui/filepreview"
	"github.com/keakon/chord/internal/tui/overlaylist"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

// ---------------------------------------------------------------------------
// Modes
// ---------------------------------------------------------------------------

// Mode represents the current interaction mode of the TUI.
type Mode int

const (
	ModeInsert               Mode = iota // text input is active
	ModeNormal                           // vim-style navigation
	ModeDirectory                        // Ctrl+T message directory overlay
	ModeConfirm                          // tool permission confirmation dialog
	ModeQuestion                         // Question tool multi-choice dialog
	ModeSearch                           // search input active
	ModeModelSelect                      // model pool selector overlay
	ModeRoleSelect                       // main role selector overlay (/role)
	ModeMCPSelect                        // MCP server selector overlay (/mcp)
	ModeSessionSelect                    // session picker overlay (/resume)
	ModeSessionDeleteConfirm             // delete-session confirmation overlay from session picker
	ModeHandoffSelect                    // Handoff agent selector overlay
	ModeUsageStats                       // stats panel overlay ($, /stats)
	ModeErrorPanel                       // error panel overlay (ctrl+e)
	ModeHelp                             // full-screen help overlay
	ModeFileViewer
	ModeImageViewer    // fullscreen image viewer overlay
	ModeContentViewer  // fullscreen markdown content viewer overlay
	ModeRules          // /rules overlay
	ModeStopJobConfirm // stop-background-job confirmation overlay
	ModeContext
	ModeJobsOverlay // background jobs overlay (status-bar pill)
	ModeSkillSelect // skill selector overlay (/skill)
	ModeInputHistorySearch
	ModeInputHistoryClearConfirm
	ModeMemoryPanel // project memory management overlay
	ModeStatus      // full-screen runtime overview (/status)
	ModeInputQueue
)

// ---------------------------------------------------------------------------
// Custom messages
// ---------------------------------------------------------------------------

type sessionDeleteConfirmState struct {
	scroll            dialogScrollState
	renderCacheHeight int
	renderCacheOffset int
	session           *agent.SessionSummary
	prevMode          Mode

	renderCacheWidth  int
	renderCacheTheme  string
	renderCacheID     string
	renderCacheForked string
	renderCacheMsg    string
	renderCacheText   string
}

// focusInputMsg is sent once from Init to kick-start cursor blinking.
type focusInputMsg struct{}

// agentEventMsg wraps an event (or closure signal) from the agent channel.
type agentEventMsg struct {
	event  agent.AgentEvent
	closed bool
}

// agentEventBatchMsg carries a batch of agent events drained in one shot.
type agentEventBatchMsg []agentEventMsg

// keyPoolTickMsg triggers a sidebar refresh when key HTTP cooldown may have
// elapsed (see scheduleKeyPoolTick).
type keyPoolTickMsg struct {
	gen int
}

type statusBarTickMsg struct {
	generation uint64
}

const codexActiveRateLimitPollInterval = time.Minute

type toastTickMsg struct{ generation uint64 }

// clearPendingQuitMsg is sent after pendingQuitWindow (2s) to auto-clear the
// "press again to quit" hint. The generation field must match Model.quit.gen
// for the message to take effect, preventing stale timers from clearing newer
// pending quit state after the user pressed esc or another key.
type clearPendingQuitMsg struct{ generation uint64 }

type streamFlushTickMsg struct{ generation uint64 }
type scrollFlushTickMsg struct{ generation uint64 }

// Clipboard, local shell, and cached render helpers are in split files.

func shouldTrackSidebarFileEdit(toolName string) bool {
	return tools.IsFileMutation(toolName)
}

// reconnectedMsg is sent when auto-reconnect succeeds and carries the new agent.
type reconnectedMsg struct {
	agent agent.AgentForTUI
}

// reconnectFailedMsg is sent when auto-reconnect exhausts all retries.
type reconnectFailedMsg struct{}

type sessionRestoredRebuildMsg struct {
	reason                  string
	preserveRequestActivity bool
}

type statusBarCopyRegionState struct {
	value   string
	display string
	startX  int
	endX    int
}

type infoPanelSectionID string

const (
	infoPanelSectionLSP       infoPanelSectionID = "lsp"
	infoPanelSectionMCP       infoPanelSectionID = "mcp"
	infoPanelSectionGit       infoPanelSectionID = "git"
	infoPanelSectionTodos     infoPanelSectionID = "todos"
	infoPanelSectionFiles     infoPanelSectionID = "files"
	infoPanelSectionSkills    infoPanelSectionID = "skills"
	infoPanelSectionAgents    infoPanelSectionID = "agents"
	infoPanelSectionJobs      infoPanelSectionID = "jobs"
	infoPanelSectionWorkflows infoPanelSectionID = "workflows"
)

type infoPanelSectionHitBox struct {
	filePath    string
	section     infoPanelSectionID
	agentID     string
	jobID       string
	clickAction infoPanelClickAction
	skillName   string
	startX      int
	endX        int
	startY      int
	endY        int
	// stopZoneStartX/stopZoneEndX bound the row's stop affordance ("x") in
	// panel-local columns; both are zero for rows without one.
	stopZoneStartX int
	stopZoneEndX   int
}

type statusPathState = statusBarCopyRegionState

// statusJobsRegionState is the clickable read-only region of the narrow-layout
// background-activity pill. It mirrors statusBarCopyRegionState but opens the
// jobs overlay instead of copying text.
type statusJobsRegionState struct {
	runningJobs    int
	fallbackAgents int
	display        string
	startX         int
	endX           int
}

// ---------------------------------------------------------------------------
// Model
// ---------------------------------------------------------------------------

type kittyTerminalMetrics struct {
	CellWidthPx    int
	CellHeightPx   int
	WindowWidthPx  int
	WindowHeightPx int
	Valid          bool
}

// Model is the top-level Bubble Tea model for the Chord TUI.
type Model struct {
	fileActionToken                                  uint64
	filePreviewCache                                 *filepreview.Cache
	fileActionsBusy                                  map[string]uint64
	fileViewer                                       fileViewerState
	fileViewerGeneration                             uint64
	fileViewerBusy                                   bool
	fileViewerNext                                   *fileViewerRequest
	desktopService                                   desktop.Service
	inputHistoryStore                                *inputhistory.Store
	inputHistoryProjectKey, inputHistoryProjectLabel string
	inputHistoryRuntime                              *historySearchRuntime
	inputHistory                                     inputHistorySearchState
	inputHistoryLastIssue                            time.Time
	inputHistoryIssueCount                           uint64

	agent                       agent.AgentForTUI
	usageStatsPathLocator       *config.PathLocator
	viewport                    *Viewport
	input                       composer.Input
	mode                        Mode
	width                       int
	height                      int
	expectedAgentClose          bool
	completedExpectedAgentClose bool
	theme                       uitheme.Palette
	keyMap                      KeyMap
	ime                         imeState

	// Normal-mode Vim chord state
	chord               chordState
	chordTickGeneration uint64

	// Message-directory state (Ctrl+T)
	dirEntries  []DirectoryEntry
	dirList     *overlaylist.List
	help        helpState
	statusPanel statusPanelState
	memoryPanel memoryPanelState
	usageStats  usageStatsState

	// Streaming assistant block (nil when idle)
	currentAssistantBlock  *Block
	assistantBlockAppended bool   // true once we've appended the block (avoids empty blocks)
	currentThinkingBlock   *Block // standalone streaming thinking block (nil when idle)
	thinkingBlockAppended  bool   // true once thinking block has been appended to viewport
	subAgentStreamStates   map[string]agentStreamState
	// settledStreamSegments records, per agent, the newest streaming segment
	// (turn + request sequence) whose card has stopped streaming — either its
	// producer reported the segment end or a boundary that only settles
	// (IdleEvent, a resumed interruption) recorded it. A delta of a settled
	// segment folds back into the card that segment produced instead of opening
	// a second card holding the tail of the same reply. Only the newest segment
	// per agent is kept: a newer segment subsumes older ones.
	//
	// Cleared on transcript rebuild, deliberately: a rebuild can land while a
	// producer is still streaming, and keeping the record would make its
	// remaining deltas merge into a card the rebuild dropped — i.e. lose them.
	settledStreamSegments map[string]streamSegmentIdentity
	// streamEndedSegments records, per agent, the newest producer segment
	// (turn + request sequence) whose StreamSegmentEndedEvent has arrived. It is
	// what tells streamSegmentPending that a streaming card's producer is done,
	// so a scheduling idle signal may settle it. Cleared on transcript rebuild
	// with the cards it described: nothing is left to gate, and a segment that
	// starts after the rebuild reports its own end.
	streamEndedSegments      map[string]streamSegmentIdentity
	thinkingStreamMsgIndex   int
	thinkingStreamBlockIndex int
	nextBlockID              int
	jobOutputReceipts        map[jobOutputReceiptIdentity]struct{}
	backgroundResultMessages map[jobOutputReceiptIdentity]string
	lastDisplaySequence      map[string]int
	// sessionTranscriptEpoch increments whenever the viewport is about to hold a
	// different session's transcript; viewportBlockEpoch records the epoch the
	// blocks currently in the viewport were built in. A rebuild that crosses an
	// epoch must not adopt their IDs or view state — two sessions can carry
	// identical content without being the same card.
	sessionTranscriptEpoch uint64
	viewportBlockEpoch     uint64
	streamFlushGeneration  uint64
	streamFlushScheduled   bool
	streamFlushDelay       time.Duration
	scrollFlushGeneration  uint64
	scrollFlushScheduled   bool
	pendingScrollDelta     int

	selectionState

	// Lifecycle
	quitting bool

	// Exit confirmation: first q or Ctrl+C sets these; second same key within 2s quits.
	quit quitState

	composerRuntimeState
	takeover takeoverRuntimeState

	// Confirmation dialog channels and state
	confirmCh       chan ConfirmRequest
	confirmResultCh chan ConfirmResult
	confirm         confirmState

	// Question dialog state
	question            questionState
	questionGeneration  uint64
	questionRecords     map[string]agent.QuestionSnapshot
	questionShown       map[string]bool
	questionSubmissions map[string]questionSubmission
	questionDrafts      map[string]questionSubmission
	questionWaiting     map[string]bool
	questionWaitBinding string

	// pendingDialogs holds model-initiated dialogs (permission confirm, Done
	// approval, question) that arrived while another dialog was on screen. The
	// TUI renders a single modal at a time, so they are presented in arrival
	// priority order as each dialog closes.
	pendingDialogs []pendingDialog

	// Search state
	search                          SearchModel
	startupDeferredSearchGeneration uint64

	// Model selector state
	modelSelect               modelSelectState
	pendingPoolSwitches       map[string]pendingPoolSwitchState
	poolSwitchGeneration      uint64
	pendingModelSelectTargets []agent.ModelPoolSelectorTarget

	// Main-role selector state (/role)
	roleSelect roleSelectState

	// MCP server selector state (/mcp)
	mcpSelect mcpSelectState

	// Skill selector state (/skill)
	skillSelect skillSelectState

	// Session picker state (/resume)
	sessionSelect sessionSelectState

	// Delete confirmation state for a session selected in the session picker.
	sessionDeleteConfirm sessionDeleteConfirmState

	// /rules state
	rules rulesState

	// sessionSwitch tracks transient loading feedback for local session-control
	// operations such as /resume, /new, and fork. It is rendered in the status
	// bar until the switch completes or fails.
	sessionSwitch sessionSwitchState

	// Handoff agent selector state
	handoffSelect handoffSelectState

	// Fullscreen Markdown content viewer state
	contentViewer contentViewerState

	// Read-only compaction history browser. It is independent of the live
	// mode on purpose: opening it must not clear an open viewer, drop the
	// composer draft, or make the session look idle.
	compactionHistory compactionHistoryState

	// Pending image attachments (shown above input box, sent with next message)
	attachments  []Attachment
	composerUndo composerUndoState
	// Session restore rebuilds are deferred; when a ForkSessionEvent in the same
	// event batch has already repopulated the composer, the deferred rebuild must
	// not wipe those restored attachments.
	preserveAttachmentsOnNextRebuild bool
	pendingSessionRestoreRebuild     bool
	// In-place history rewrites (durable compaction) keep the same session, so
	// the deferred rebuild must keep the whole composer: pending attachments,
	// queued input, and per-agent drafts.
	preserveComposerStateOnNextRebuild bool

	completionState
	workflowCompletion workflowCompletionState
	workflowProgress   workflowProgressState
	// agentSessionEpoch is the agent session epoch represented by the TUI.
	// SessionRestoredEvent publishes it; persistence notifications from another
	// epoch are ignored so they cannot register the wrong session.
	agentSessionEpoch uint64
	activityRuntimeState
	renderRuntimeState
	renderCacheState
	viewCacheState
	toolArgRenderState map[string]toolArgRenderState

	// terminalTitleView is the effective window title for the next View(). It is
	// rendered via Bubble Tea's View.WindowTitle, rather than writing directly to
	// stdout, to avoid interleaving OSC sequences with renderer output.
	terminalTitleView string

	// OSC 7501 root status inputs. programStatusResult is the latched done or
	// error result of the last work cycle; programStatusErrorPending holds a
	// main-agent error until that cycle ends; programStatusLoopWaiting and
	// programStatusNotifyWaiting track non-modal main-agent input waits.
	programStatusResult        tea.ProgramState
	programStatusErrorPending  bool
	programStatusLoopWaiting   bool
	programStatusNotifyWaiting bool

	// Terminal title state
	terminalTitleBase string // derived from first user message (no spinner)
	// terminalTitleBackgroundCompletedAgentID is set once when the focused agent
	// becomes idle while the terminal is blurred. It is cleared on focus and when
	// that same agent starts new work, so ordinary focus/tab/window switches do
	// not re-add the completion marker.
	terminalTitleBackgroundCompletedAgentID string
	agentHadEvent                           bool

	// keyPoolTickGen invalidates in-flight key-pool refresh ticks when agent events arrive.
	keyPoolTickGen int
	// reconnectFunc, when set, is called asynchronously after a connection drop.
	// It should return a new AgentForTUI on success, or an error after exhausting retries.
	reconnectFunc func() (agent.AgentForTUI, error)

	// Agent view isolation.
	// Empty string = main agent / show all blocks.
	focusedAgentID string

	// Multi-agent sidebar.
	sidebar Sidebar

	// Git status shown in the right info panel.
	gitStatus gitStatusState

	// Toast notifications
	toastQueue      []toastItem
	activeToast     *toastItem
	toastGeneration uint64

	// OSC terminal notifications (local TUI): OSC sequence plus a BEL; both are
	// suppressed while focused when desktop_notification_foreground is false.
	terminalAppFocused             bool
	desktopNotificationsEnabled    bool
	desktopNotificationsForeground bool
	terminalNotificationProtocol   terminalNotificationProtocol
	programResumeReporter          *ProgramResumeReporter
	programResumePID               int

	visibilityState
	cadenceProfiles cadenceProfiles
	startupRestoreState
	infoPanelCollapsedSections map[infoPanelSectionID]bool
	infoPanelHitBoxes          []infoPanelSectionHitBox
	infoPanelRenderCursorY     int
	infoPanelScrollOffset      int
	infoPanelContentHeight     int
	infoPanelViewportHeight    int

	// Background job state. tools.SnapshotJobs takes a registry-wide lock, so a
	// frame shares one result: jobsSnapshot/activeJobsSnapshot are refreshed at
	// most once per rendered frame (jobsSnapshotFrame holds the frame that
	// produced them) and every consumer — the JOBS info-panel section, the
	// status-bar pill, and the title spinner — reads the same snapshot.
	jobsSnapshot       []tools.JobState
	activeJobsSnapshot []tools.JobState
	jobsSnapshotValid  bool
	jobsSnapshotFrame  uint64
	// jobsOverlay is the background jobs overlay (opened by clicking the
	// narrow-layout status pill), stopJobConfirm the operator's stop dialog.
	contextOverlay contextOverlayState
	jobsOverlay    jobsOverlayState
	stopJobConfirm stopJobConfirmState
	// statusJobs is the clickable region of the narrow-layout activity pill.
	statusJobs statusJobsRegionState

	// Layered drawing layout.
	layout tuiLayout
	// renderFrameGeneration increments for every drawFrame call. Diagnostics use
	// it to correlate captured buffers with rendered frames.
	renderFrameGeneration uint64
	// renderFrameDiag caches the last recorded render-frame diagnostic signature
	// so drawFrame records a new diagnostic only when a separator-relevant input
	// changes, keeping the steady-state render path free of diagnostic formatting.
	renderFrameDiag         renderFrameDiagSignature
	renderFrameDiagRecorded bool

	// rightPanelVisible tracks whether the right panel (info + agents) is shown.
	// Hysteresis: enabled at >=120 cols, disabled only when width drops below 116,
	// preventing flicker when the terminal sends transient intermediate sizes during
	// startup or tab switches.
	rightPanelVisible bool

	// persistenceDegraded mirrors the main agent's persistence health: true
	// between a PersistenceHealthEvent{Degraded: true} and its clearing event.
	// Rendered as a persistent status-bar pill so the paused tool execution
	// stays explained after the transient toast is gone.
	persistenceDegraded bool

	// Resize handling keeps layout stable for small shrink jitter while avoiding visible
	// blank space when the terminal grows. We always remember the latest observed
	// dimensions in pendingResizeW/H. Width/height growth is applied immediately so
	// the canvas keeps filling the terminal; small width/height shrink is debounced
	// for 40 ms so transient smaller sizes from tab switches do not yank the right
	// panel left. Large shrink (>= 6 cols or >= 4 rows) is applied immediately so
	// deliberate window drags do not feel laggy.
	pendingResizeW int
	pendingResizeH int
	resizeVersion  int

	resizeCacheSweepScheduled  bool
	resizeCacheSweepGeneration uint64

	runtimeCacheMgr          runtimeCacheManager
	runtimeCacheHandle       runtimeCacheSessionHandle
	runtimeCacheSession      string
	workingDir               string
	workingDirID             string
	workingDirGeneration     uint64
	homeDir                  string
	instanceID               string
	statusPath               statusPathState
	imageCaps                TerminalImageCapabilities
	imageProbeEnv            map[string]string
	imageProbe               imageProtocolProbeState
	imageViewer              imageViewerState
	imageViewerGeneration    uint64
	inlineImageGeneration    uint64
	inlineImageLoading       bool
	inlineImageSignature     string
	inlineImageCancel        func()
	imageViewerCleanup       tea.Cmd
	inputImageClick          inputImageClickState
	kittyMetrics             kittyTerminalMetrics
	kittyImageCache          map[int]time.Time // Zero timestamps denote visible images; others start the off-screen grace.
	kittyPlacementCache      map[int]struct{}
	lastImageProtocolAt      time.Time
	lastImageProtocolReason  string
	lastImageProtocolSummary string
	screenBuf                uv.ScreenBuffer

	imageMemorySweepGeneration uint64

	// screenBlankLine caches one EmptyCell-filled row matching the current
	// screen buffer width, so Draw can clear the reused buffer with row copies
	// instead of per-cell loops.
	screenBlankLine uv.Line
	// canvasBgDisabled leaves default-background cells to the terminal
	// because the detected colour profile cannot carry the canvas colour.
	canvasBgDisabled bool
	// renderScratch renders one line of a region's text into cells while a
	// cachedRenderable is rebuilt. Every region shares it because the cells are
	// copied out before the next line is rendered; a buffer per region would
	// only retain another row of cells (48 bytes each).
	renderScratch   uv.ScreenBuffer
	renderScratchW  int
	renderScratchOK bool

	// Compaction background status (dual-lane status bar)
	compactionBgStatus compactionBackgroundStatus

	// tuiDiagnosticEvents keeps a small ring buffer of recent resize/focus/
	// block-update events so intermittent rendering issues can be dumped on
	// demand without spamming the hot path with synchronous logging.
	tuiDiagnosticEvents [maxTUIDiagnosticEvents]tuiDiagnosticEvent
	tuiDiagnosticNext   int
	tuiDiagnosticCount  int
	diagnosticsPending  bool

	// agentErrors keeps a ring buffer of recent agent error events for the error panel.
	agentErrors      [maxAgentErrors]agentErrorRecord
	agentErrorsNext  int
	agentErrorsCount int

	errorPanel errorPanelState

	pendingLocalStatusCards []localStatusCard
}

type localStatusCard struct {
	title   string
	content string
}

type toolArgRenderState struct {
	lastBytes int
	lastAt    time.Time
}

// compactionBackgroundStatus tracks background compaction activity for dual-lane status bar
type compactionBackgroundStatus struct {
	Active     bool      // True when compaction is running or draft is ready
	StartedAt  time.Time // When compaction started
	Bytes      int64     // Optional dedicated compaction-progress bytes
	Events     int64     // Optional dedicated compaction-progress events
	ReadyAt    time.Time // When the draft became ready and the pill froze its elapsed; zero while still summarizing
	Terminal   string    // Status: "" / "succeeded" / "failed" / "skipped" / "cancelled"
	TerminalAt time.Time // When status terminal was set (1-2s flush window)
	Trigger    string    // Compaction trigger kind (manual | usage_driven | ... | model_driven)
	Reason     string    // Optional terminal reason (e.g. low-gain skip cause)
	PlanID     string    // Plan id of the compaction this slot shows; "" when idle/terminal
}

// tuiLayout defines the positioning of UI elements for Draw(scr, area).
type tuiLayout struct {
	area            image.Rectangle
	main            image.Rectangle
	infoPanel       image.Rectangle
	attachments     image.Rectangle // attachment bar (above input, when attachments present)
	queue           image.Rectangle // queued drafts bar (above attachments/input, when queue non-empty)
	input           image.Rectangle
	statusSeparator image.Rectangle
	status          image.Rectangle
	toast           image.Rectangle
}

type toastItem struct {
	Message  string
	Level    string // info|warn|error
	Category string // same-category toasts in queue are merged; empty = no merge
}

// NewModelWithSize creates a fully initialised TUI model using the provided
// initial terminal dimensions. Callers should pass the real terminal size when
// it is already known before p.Run() so the first render does not use the 80×24
// placeholder layout.
func NewModelWithSize(a agent.AgentForTUI, width, height int) Model {
	initStarted := time.Now()
	theme := uitheme.Default()
	z := newZoneManager()
	wd, _ := os.Getwd()
	homeDir, _ := os.UserHomeDir()
	// Seed the checkout from the agent when it already has one, so a session
	// that starts in a worktree renders its identity on the first frame and the
	// first event batch does not look like a change.
	workDirSnap := agent.WorkDirSnapshot{}
	if a != nil {
		workDirSnap = a.WorkDirSnapshot()
	}
	workDirSnap.Path = strings.TrimSpace(workDirSnap.Path)
	workDirSnap.WorktreeID = strings.TrimSpace(workDirSnap.WorktreeID)
	if workDirSnap.Path == "" {
		workDirSnap.Path = wd
	}
	caps := detectTerminalImageCapabilitiesFromProcessEnv()
	setCurrentTerminalImageCapabilities(caps)
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	m := Model{
		agent:           a,
		viewport:        NewViewport(width, height),
		input:           newComposer(),
		mode:            ModeInsert,
		width:           width,
		height:          height,
		theme:           theme,
		keyMap:          DefaultKeyMap(),
		ime:             imeState{mu: &sync.Mutex{}},
		confirmCh:       make(chan ConfirmRequest, 1),
		confirmResultCh: make(chan ConfirmResult, 1),
		sidebar:         NewSidebar(theme),

		// composerRuntimeState
		agentComposerStates: make(map[string]agentComposerState),

		// activityRuntimeState
		activities:          make(map[string]agent.AgentActivityEvent),
		activityStartTime:   make(map[string]time.Time),
		activityLastChanged: make(map[string]time.Time),
		requestProgress:     make(map[string]requestProgressState),
		workStartedAt:       make(map[string]time.Time),
		turnBusyStartedAt:   make(map[string]time.Time),
		streamLastDeltaAt:   make(map[string]time.Time),

		toolArgRenderState:  make(map[string]toolArgRenderState),
		lastDisplaySequence: make(map[string]int),

		// selectionState
		focusedBlockID: -1,
		zone:           z,
		statusSession:  statusBarCopyRegionState{},

		programResumePID:             os.Getpid(),
		workingDir:                   workDirSnap.Path,
		workingDirID:                 workDirSnap.WorktreeID,
		workingDirGeneration:         workDirSnap.Generation,
		homeDir:                      homeDir,
		imageCaps:                    caps,
		kittyImageCache:              make(map[int]time.Time),
		kittyPlacementCache:          make(map[int]struct{}),
		statusPath:                   statusPathState{},
		terminalAppFocused:           true,
		terminalNotificationProtocol: detectTerminalNotificationProtocolFromProcessEnv(),

		// visibilityState
		displayState:              stateForeground,
		lastForegroundAt:          initStarted,
		lastForegroundUserInputAt: initStarted,
		foregroundIdleSince:       initStarted,

		cadenceProfiles:            defaultCadenceProfiles(),
		infoPanelCollapsedSections: make(map[infoPanelSectionID]bool),
		runtimeCacheMgr:            newRuntimeCacheManager(),

		// renderCacheState
		statusBarAgentSnapshotDirty: true,
	}
	m.viewport.SetWorkingDir(workDirSnap.Path)
	m.sidebar.SetWorkingDir(workDirSnap.Path)
	m.viewport.SetErrorDetailsHint(errorDetailsHint(m.keyMap))
	if a != nil {
		if preparer, ok := a.(interface{ UseSessionPauseEventPreparer() }); ok {
			preparer.UseSessionPauseEventPreparer()
		}
		pending, sessionID := a.StartupResumeStatus()
		if pending {
			m.startupRestorePending = true
			m.beginSessionSwitch("resume", sessionID)
		} else {
			m.ensureRuntimeCacheSession(false)
		}
		if !pending && a.FocusedAgentID() == "" && len(a.GetMessages()) > 0 {
			m.setFocusedAgent("")
			m.rebuildViewportFromMessagesWithReason(transcriptRestoreReasonModelInit)
		}
		if !pending {
			m.restoreTakeoverPendingInputs()
		}
	}

	m.refreshKittyTerminalMetrics()
	m.invalidateDrawCaches()
	m.syncWorkflowCompletionCapability()

	ApplyTheme(theme)
	m.input.SetWidth(m.width - 2)
	// Default to main-only view: subagent blocks not shown in main view.
	m.viewport.SetFilter("main")
	m.updateRightPanelVisible()
	m.recalcViewportSize()
	if a != nil {
		log.Debugf("tui model init timing startup_restore_pending=%v blocks=%v width=%v height=%v total_ms=%v", m.startupRestorePending, len(m.viewport.blocks), m.width, m.height, time.Since(initStarted).Milliseconds())
	}
	return m
}

// workDirSnapshotFromAgent reads the agent's checkout in one atomic step. The
// model keeps its own copy of the release, so an invalidation that races a
// newer switch still renders whichever state the agent has already published.
func (m *Model) workDirSnapshotFromAgent() agent.WorkDirSnapshot {
	snap := agent.WorkDirSnapshot{}
	if m.agent != nil {
		snap = m.agent.WorkDirSnapshot()
	}
	snap.Path = strings.TrimSpace(snap.Path)
	snap.WorktreeID = strings.TrimSpace(snap.WorktreeID)
	if snap.Path == "" {
		snap.Path = m.workingDir
	}
	return snap
}

// applyWorkDirSnapshot stores the checkout state the UI renders and pushes the
// working directory into both views. They are updated on every call, not only
// on change: a view constructed after the last change still needs it. It
// reports whether anything derived from the checkout changed — a switch between
// two checkouts that share a path (a session started in a worktree that then
// leaves it falls back to that same path with the identity cleared) counts as a
// change because the identity did.
func (m *Model) applyWorkDirSnapshot(snap agent.WorkDirSnapshot) bool {
	changed := snap.Path != m.workingDir || snap.WorktreeID != m.workingDirID || snap.Generation != m.workingDirGeneration
	m.workingDir = snap.Path
	m.workingDirID = snap.WorktreeID
	m.workingDirGeneration = snap.Generation
	if m.viewport != nil {
		m.viewport.SetWorkingDir(snap.Path)
	}
	m.sidebar.SetWorkingDir(snap.Path)
	if !changed {
		return false
	}
	// File completion results are produced asynchronously against a specific
	// checkout. A checkout change invalidates both the old index and any in-flight
	// load; the next open/query starts a scan rooted at the new published path.
	m.atMentionLoaded = false
	m.atMentionLoading = false
	m.atMentionLoadedAt = time.Time{}
	m.atMentionFiles = nil
	m.atMentionFilesLower = nil
	m.atMentionNarrow = filecompletion.NarrowCache{}
	m.atMentionList = nil
	m.invalidateStatusBarAgentSnapshot()
	m.invalidateDrawCaches()
	return true
}

// reconcileWorkDirSnapshot picks up a checkout change whose notification never
// arrived: the invalidation is delivered best-effort, so every batch of agent
// events compares the published state before rendering it. It reports whether
// the checkout changed, which is also the signal that the git status of the
// previous checkout is now stale.
func (m *Model) reconcileWorkDirSnapshot() bool {
	if m == nil || m.agent == nil {
		return false
	}
	snap := m.workDirSnapshotFromAgent()
	if snap.Generation == m.workingDirGeneration && snap.Path == m.workingDir && snap.WorktreeID == m.workingDirID {
		return false
	}
	return m.applyWorkDirSnapshot(snap)
}

func (m *Model) syncWorkingDirFromAgent() {
	if m == nil {
		return
	}
	m.applyWorkDirSnapshot(m.workDirSnapshotFromAgent())
}

func (m *Model) SetTheme(t uitheme.Palette) {
	m.theme = t
	ApplyTheme(t)
	m.sidebar.theme = t
	m.invalidateDrawCaches()
}

func (m *Model) SetInstanceID(id string) {
	m.instanceID = strings.TrimSpace(id)
}

func (m *Model) SetProgramResumeReporter(reporter *ProgramResumeReporter) {
	m.programResumeReporter = reporter
}

// SetDesktopNotification configures local TUI terminal notifications: an OSC
// sequence followed by a BEL on every notification. When foreground is false,
// both are suppressed while the terminal is focused.
func (m *Model) SetDesktopNotification(enabled, foreground bool) {
	m.desktopNotificationsEnabled = enabled
	m.desktopNotificationsForeground = foreground
}

// SetKeyMap replaces the active key bindings. Call this after NewModel and
// before the Bubble Tea program starts (p.Run).
func (m *Model) SetKeyMap(km KeyMap) {
	m.keyMap = km
	m.input.SyncNewlineKeys(km.InsertNewline)
	m.viewport.SetErrorDetailsHint(errorDetailsHint(km))
}

// ConfirmCh returns the send-only channel for submitting confirmation
// requests to the TUI. The agent (or its ConfirmFunc) writes to this channel.
func (m Model) ConfirmCh() chan<- ConfirmRequest { return m.confirmCh }

// ConfirmResultCh returns the receive-only channel for reading confirmation
// results from the TUI.
func (m Model) ConfirmResultCh() <-chan ConfirmResult { return m.confirmResultCh }

// ---------------------------------------------------------------------------
// tea.Model interface
// ---------------------------------------------------------------------------

// Init returns the initial set of commands.
func (m *Model) Init() tea.Cmd {
	m.ensureViewportCallbacks()
	m.foregroundIdleCacheReclaimArmed = true
	cmds := []tea.Cmd{
		func() tea.Msg { return focusInputMsg{} },
		m.startAtMentionFileLoad(),
		m.waitInputHistoryStore(),
		m.waitInputHistorySearch(),
		m.startImageMemorySweep(),
		m.updateForegroundIdleCacheReclaimState(),
		m.syncProgramResume(),
	}
	if cmd := m.startRuntimeCacheCleanup(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if m.agent != nil {
		cmds = append(cmds, waitForAgentEvent(m.agent.Events()))
		cmds = append(cmds, m.scheduleKeyPoolTick())
		cmds = append(cmds, m.scheduleStatusBarTick())
	}
	if cmd := m.startImageProtocolProbe(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.requestGitStatusRefresh(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	cmds = append(cmds, waitForConfirmRequest(m.confirmCh))
	if cmd := m.startSplashReveal(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// startSplashReveal animates the startup wordmark, but only when the welcome
// screen is what the user is about to see. Resuming into an existing
// transcript renders no wordmark, so there is nothing to reveal.
func (m *Model) startSplashReveal() tea.Cmd {
	if m.viewport == nil || len(m.viewport.blocks) > 0 {
		return nil
	}
	m.splashAnimating = true
	m.splashStep = 0
	return splashTickCmd(1)
}

// handleSplashTick reveals the next glyph and schedules the following one,
// stopping the chain for good on the last step.
func (m *Model) handleSplashTick() tea.Cmd {
	if !m.splashAnimating {
		return nil
	}
	m.splashStep++
	// Recomputed each tick: a resize mid-run can swap the large wordmark for
	// the compact one, which has fewer swash steps.
	if m.viewport == nil || m.splashStep >= splashStepCount(m.viewport.width, m.viewport.height) {
		m.splashAnimating = false
		return nil
	}
	return splashTickCmd(m.splashStep + 1)
}

func streamFlushTick(generation uint64, delay time.Duration) tea.Cmd {
	if delay <= 0 {
		delay = foregroundCadence.contentFlushDelay
		if delay <= 0 {
			delay = 200 * time.Millisecond
		}
	}
	return tickCmd(delay, func(time.Time) tea.Msg {
		return streamFlushTickMsg{generation: generation}
	})
}

func scrollFlushTick(generation uint64, delay time.Duration) tea.Cmd {
	if delay <= 0 {
		delay = foregroundScrollFlushCadence
	}
	return tickCmd(delay, func(time.Time) tea.Msg {
		return scrollFlushTickMsg{generation: generation}
	})
}

// applyResizeMsg is fired 40 ms after the last WindowSizeMsg to debounce rapid
// resize events (e.g. terminal scrollbar appearing/disappearing during startup
// or after a tab switch).
type applyResizeMsg struct{ version int }

// Update is the central message dispatcher.
func (m *Model) Update(msg tea.Msg) (model tea.Model, cmd tea.Cmd) {
	var foregroundInputAt time.Time
	if isForegroundUserInputMsg(msg) {
		foregroundInputAt = time.Now()
	}
	// Run last so every early return below still records foreground activity and
	// reconciles the idle window against the state the handler produced.
	defer func() {
		if !foregroundInputAt.IsZero() {
			m.noteForegroundUserInput(foregroundInputAt)
		}
		if reclaimCmd := m.updateForegroundIdleCacheReclaimState(); reclaimCmd != nil {
			cmd = tea.Batch(cmd, reclaimCmd)
		}
	}()
	if key, ok := msg.(tea.KeyMsg); ok {
		if isCtrlC(key) {
			return m, m.handleCtrlC()
		}
		if m.quit.by == "ctrl+c" {
			m.clearPendingQuit()
		}
	}
	defer func() {
		if m.compactionHistoryActive() {
			m.input.Suspend()
		}
	}()
	defer func() {
		if m.mode == ModeContext && !m.contextOverlay.polling {
			m.contextOverlay.polling = true
			m.contextOverlay.generation++
			m.refreshContextOverlay()
			cmd = tea.Batch(cmd, m.contextOverlayTick())
		}
	}()

	defer func() {
		if m.mode == ModeInputHistorySearch && m.inputHistory.token.owner != m.inputHistoryOwner() {
			m.closeInputHistory()
		}
	}()
	// A bottom-left overlay can go away without anything else on that row
	// changing (dismissing the slash completion dropdown, leaving insert mode),
	// and the incremental renderer then never rewrites the stale cell it left
	// behind. Force one full repaint on that transition, and re-announce the
	// inline images the repaint can drop, like the resize path does.
	overlayWasDrawn := m.bottomLeftOverlayDrawn()
	inlineImagesWereAllowed := m.inlineImagesAllowed()
	defer func() {
		if overlayWasDrawn && !m.bottomLeftOverlayDrawn() {
			m.resetKittyPlacements()
			cmd = tea.Batch(cmd, tea.Sequence(tea.ClearScreen, m.imageProtocolCmdWithReason("overlay-dismissed")))
		} else if !inlineImagesWereAllowed && m.inlineImagesAllowed() {
			cmd = tea.Batch(cmd, m.imageProtocolCmdWithReason("dialog-dismissed"))
		} else if inlineImagesWereAllowed && !m.inlineImagesAllowed() {
			m.cancelInlineImages()
		}
	}()
	defer func() {
		if m.imageViewerCleanup != nil {
			cmd = tea.Sequence(m.imageViewerCleanup, cmd)
			m.imageViewerCleanup = nil
		}
		if m.fileViewer.open && ((m.mode != ModeFileViewer && (m.mode != ModeImageViewer || m.imageViewer.ReturnMode != ModeFileViewer)) || m.fileViewer.owner != m.imageViewerOwner() || m.fileViewer.checkout != m.workingDir || m.fileViewer.checkoutGeneration != m.workingDirGeneration) {
			if m.fileViewer.cancel != nil {
				m.fileViewer.cancel()
			}
			m.fileViewerNext = nil
			m.fileViewerGeneration++
			m.fileViewer = fileViewerState{}
			if m.mode == ModeFileViewer {
				cmd = tea.Sequence(cmd, m.switchModeWithIME(ModeNormal))
			}
		}
		if m.fileViewer.open && m.fileViewer.showing && m.fileViewer.theme != m.theme.Name {
			cmd = tea.Batch(cmd, m.prepareFileViewer())
		}
		if m.imageViewer.Open && (m.mode != ModeImageViewer || m.imageViewer.Owner != m.imageViewerOwner()) {
			cmd = tea.Sequence(m.dismissImageViewer(), cmd)
			if m.mode == ModeImageViewer {
				cmd = tea.Sequence(cmd, m.switchModeWithIME(ModeNormal))
			}
			m.recalcViewportSize()
		}
	}()
	// Background maintenance (halo preheat, archive spill, idle oversized spill)
	// is requested by handlers that cannot return a command; turn the pending
	// flags into ticks here so every Update path shares one scheduler.
	defer func() {
		if maintenance := m.scheduleStartupDeferredMaintenance(); maintenance != nil {
			cmd = tea.Batch(cmd, maintenance)
		}
	}()
	defer func() {
		if len(m.pendingDialogs) > 0 {
			if next := m.tryPresentNextDialog(); next != nil {
				cmd = tea.Batch(cmd, next)
			}
		}
		cmd = tea.Batch(cmd, m.tryReplayCompactionHistoryIntent())
	}()
	m.ensureViewportCallbacks()
	if cmd, ok := m.handleInputHistoryMessage(msg); ok {
		return m, cmd
	}
	if cmd, ok := m.handleCompactionHistoryMessage(msg); ok {
		return m, cmd
	}
	switch msg := msg.(type) {
	case workflowNotice:
		return m, m.enqueueToast(msg.text, msg.level)
	case workflowNamesRefreshedMsg:
		return m, m.applyWorkflowNames(msg)
	case takeoverPreparedMsg:
		return m, m.applyTakeoverPrepared(msg)
	case takeoverWaitMsg:
		return m, m.applyTakeoverWait(msg)
	case takeoverResultMsg:
		return m, m.applyTakeoverResult(msg)
	case takeoverObserveMsg:
		return m, m.applyTakeoverObservation(msg)

	// -- bootstrap cursor blink ------------------------------------------
	case focusInputMsg:
		if m.compactionHistoryActive() {
			return m, nil
		}
		cmd := m.input.Focus()
		return m, cmd

	case focusedContinueActionMsg:
		if m.takeoverInputFrozen() {
			return m, nil
		}
		if m.agent == nil || m.focusedAgentID != msg.target.AgentID {
			m.stopActiveAnimationIfIdle()
			return m, nil
		}
		backend := m.agent
		targeted, hasTargeted := backend.(agent.TargetedConversationController)
		switch msg.action {
		case 0:
			m.stopActiveAnimationIfIdle()
			return m, nil
		case focusedContinueFromContext:
			if isProgramStatusMainAgent(msg.target.AgentID) {
				m.clearProgramStatusMainInputState()
			}
			return m, func() tea.Msg {
				if hasTargeted {
					targeted.ContinueFromContextForTarget(msg.target)
				} else {
					backend.ContinueFromContext()
				}
				return nil
			}
		case focusedContinueWithDraft:
			draft := queuedDraft{Content: "continue", AgentID: msg.target.AgentID}
			m.finalizeAgentStream(msg.target.AgentID)
			staged := m.stageDraft(draft)
			if isProgramStatusMainAgent(msg.target.AgentID) {
				m.clearProgramStatusMainInputState()
			}
			send := func() tea.Msg {
				if hasTargeted {
					targeted.SendUserMessageToTarget(msg.target, "continue")
				} else {
					backend.SendUserMessage("continue")
				}
				return nil
			}
			return m, tea.Batch(staged, send)
		case focusedContinueNothing:
			m.stopActiveAnimationIfIdle()
			return m, m.enqueueToast("Nothing to continue in this conversation", "warn")
		default:
			m.stopActiveAnimationIfIdle()
			return m, nil
		}

	case sessionRestoredRebuildMsg:
		m.syncWorkingDirFromAgent()
		shouldResetRuntimeCache := m.startupRestorePending || m.sessionSwitch.active()
		m.startupRestorePending = false
		if shouldResetRuntimeCache {
			m.lastDisplaySequence = make(map[string]int)
			// The viewport still holds the outgoing session's cards. Advancing
			// the epoch retires them so the rebuild below matches nothing: two
			// sessions can carry identical text without it being the same card,
			// and adopting by content would lend a fresh card the outgoing one's
			// ID, focus, and fold state.
			m.sessionTranscriptEpoch++
		}
		var (
			staleErr  error
			oldStore  *ViewportSpillStore
			oldHandle runtimeCacheSessionHandle
		)
		if shouldResetRuntimeCache {
			oldStore, oldHandle, staleErr = m.prepareRuntimeCacheSession(true)
		}
		m.rebuildViewportFromMessagesPreservingActivity(msg.reason, msg.preserveRequestActivity)
		m.restoreTakeoverPendingInputs()
		m.invalidateJobSnapshot()
		animationCmd := m.startActiveAnimation()
		m.finishRuntimeCacheSessionSwap(oldStore, oldHandle)
		m.clearSessionSwitch()
		resumeCmd := m.syncProgramResume()
		// Update terminal title from the restored session's first user message.
		m.updateTerminalTitleFromRestoredSession()
		if staleErr != nil {
			log.Warnf("tui runtime cache reset failed error=%v", staleErr)
		}
		return m, tea.Batch(animationCmd, m.notifyInterruptedTail(), m.imageProtocolCmd(), resumeCmd, m.scheduleStartupDeferredTranscriptPreheat(startupDeferredTranscriptPreheatDelay))

	// -- IME: got current IM before switching to English; save and switch to target
	case imeCurrentMsg:
		// Guard: if the user switched back to a mode that should not force English before
		// im-select returned, discard the result to avoid clobbering that mode's IME. Also
		// ignore stale switch completions once a newer IME apply request has already been queued.
		if !modeNeedsEnglishIME(m.mode) || !m.imeSwitchAllowed() {
			return m, nil
		}
		m.ime.mu.Lock()
		stale := msg.seq != m.ime.seq
		hasPending := m.ime.pending && strings.TrimSpace(m.ime.pendingTarget) != ""
		pendingTarget := m.ime.pendingTarget
		m.ime.mu.Unlock()
		if stale {
			if hasPending {
				m.queueIMEApply(pendingTarget)
			}
			return m, nil
		}
		m.ime.beforeNormal = msg.current
		if m.ime.switchTarget != "" {
			m.queueIMEApply(m.ime.switchTarget)
		}
		return m, nil

	case uv.KittyGraphicsEvent:
		m.handleImageProtocolProbeReply(msg)
		return m, nil

	case uv.PrimaryDeviceAttributesEvent:
		return m, m.finishImageProtocolProbe(false)

	case imageProtocolProbeTimeoutMsg:
		return m, m.finishImageProtocolProbe(true)

	case tea.EnvMsg:
		env := mapFromEnvMsg(msg)
		m.terminalNotificationProtocol = detectTerminalNotificationProtocolFromMap(env)
		m.cadenceProfiles = detectCadenceProfilesFromMap(env)
		return m, m.applyImageEnvironment(env)

	// -- attachment loaded ----------------------------------------------
	case diagnosticsBundleMsg:
		m.diagnosticsPending = false
		if msg.err != nil {
			m.recordTUIDiagnostic("diagnostics-bundle-error", "%v", msg.err)
			return m, m.enqueueToast(fmt.Sprintf("Diagnostics export failed: %v", msg.err), "error")
		}
		m.recordTUIDiagnostic("diagnostics-bundle-written", "%s", msg.path)
		m.appendDiagnosticsStatusCard(formatDiagnosticsStatusCard(msg.path))
		return m, tea.Batch(
			m.enqueueToast("Diagnostics bundle exported", "info"),
		)

	case attachmentReadyMsg:
		return m, m.handleAttachmentReadyMsg(msg)

	case clipboardAttachmentReadyMsg:
		return m, m.handleClipboardAttachmentReady(msg)

	case inlineImagesLoadedMsg:
		return m, m.handleInlineImagesLoaded(msg)

	case ruleFileOpenedMsg:
		if msg.owner != m.imageViewerOwner() {
			return m, nil
		}
		if msg.err != nil {
			return m, m.enqueueToast(fmt.Sprintf("Failed to open rule file: %v", msg.err), "error")
		}
		return m, m.enqueueToast("Open request handed to the system", "info")
	case fileLinksLoadedMsg:
		return m, m.handleFileLinksLoaded(msg)
	case fileViewerLoadedMsg:
		return m, m.handleFileViewerLoaded(msg)
	case fileDesktopSlowMsg:
		return m, m.handleFileDesktopSlow(msg)
	case fileDesktopResult:
		return m, m.handleFileDesktopResult(msg)
	case imageViewerLoadedMsg:
		return m, m.handleImageViewerLoaded(msg)

	case openImageResultMsg:
		if msg.err != nil {
			return m, m.enqueueToast(msg.err.Error(), "warn")
		}
		return m, nil

	case openImageViewerMsg:
		m.clearMouseSelection()
		if msg.blockID >= 0 {
			if blk := m.viewport.GetFocusedBlock(msg.blockID); blk != nil && isSelectableBlockType(blk.Type) {
				m.focusedBlockID = msg.blockID
			} else {
				m.focusedBlockID = -1
			}
			m.refreshBlockFocus()
		}
		return m, m.openImageViewer(msg.blockID, msg.imageIndex)

	// -- clipboard text paste ---------------------------------------------
	case composerClipboardTextMsg:
		return m, m.handleComposerClipboardText(msg)

	case clipboardTextMsg:
		if m.mode == ModeConfirm && m.confirm.editing {
			m.confirm.editInput.InsertString(string(msg))
			m.recalcViewportSize()
			return m, nil
		}
		if m.mode == ModeConfirm && m.confirm.denyingWithReason {
			m.confirm.denyReasonInput.InsertString(string(msg))
			m.recalcViewportSize()
			return m, nil
		}
		if m.mode == ModeHandoffSelect && m.handoffSelect.denyingWithReason {
			m.handoffSelect.denyReasonInput.InsertString(string(msg))
			m.recalcViewportSize()
			return m, nil
		}
		return m, nil

	case atMentionFilesLoadedMsg:
		if msg.workDir != m.workingDir || msg.generation != m.workingDirGeneration {
			// A previous checkout's scan completed after the active checkout
			// changed. Keep the invalidation state so a fresh query starts a new
			// load instead of accepting stale candidates.
			return m, m.syncAtMentionIfOpen()
		}
		m.atMentionFiles = msg.files
		m.atMentionFilesLower = filecompletion.BuildLowerIndex(msg.files)
		// The candidate set the narrowing cache remembers belongs to the
		// previous index; a reload invalidates it.
		m.atMentionNarrow = filecompletion.NarrowCache{}
		m.atMentionLoaded = true
		m.atMentionLoadedAt = time.Now()
		m.atMentionLoading = false
		return m, m.syncAtMentionIfOpen()

	// -- terminal resize -------------------------------------------------
	case tea.ColorProfileMsg:
		m.handleColorProfile(msg)
		return m, nil

	case tea.BlurMsg:
		return m, m.handleBlurUpdate()

	case chordTimeoutMsg:
		if msg.generation != m.chordTickGeneration {
			return m, nil
		}
		m.clearChordState()
		return m, nil

	case tea.FocusMsg:
		return m, m.handleFocusUpdate()

	case tea.WindowSizeMsg:
		resize := m.handleWindowSizeUpdate(msg)
		return m, tea.Batch(resize, m.startCompactionHistoryReflow())

	case applyResizeMsg:
		resize := m.handleApplyResize(msg)
		var preview tea.Cmd
		if m.fileViewer.open && m.fileViewer.showing {
			preview = m.prepareFileViewer()
		}
		return m, tea.Batch(resize, preview, m.confirmQuestionPresentation(), m.startCompactionHistoryReflow())

	// -- agent events ----------------------------------------------------
	case agentEventBatchMsg:
		var cmds []tea.Cmd
		needKeyPoolTick := false
		jobStateMaybeChanged := false
		// Notifications are best-effort: pick up a checkout change whose event
		// was dropped before rendering this batch. The refresh belongs here,
		// next to the change: the per-event branch below reads the same
		// snapshot this reconcile already applied, so its own change check is
		// false by then and cannot be what requests the refresh.
		if m.reconcileWorkDirSnapshot() {
			cmds = append(cmds, m.requestGitStatusRefresh())
			cmds = append(cmds, m.syncProgramResume())
		}
		for _, item := range msg {
			cmds = append(cmds, m.handleAgentEvent(item))
			if agentEventMayChangeJobState(item) {
				// Observe work state against the post-event job registry, not the
				// frame-old snapshot that still shows a finished job as running.
				m.invalidateJobSnapshot()
			}
			if idleCmd := m.updateForegroundIdleCacheReclaimState(); idleCmd != nil {
				cmds = append(cmds, idleCmd)
			}
			if m.displayState == stateBackground {
				if idleCmd := m.updateBackgroundIdleSweepState(); idleCmd != nil {
					cmds = append(cmds, idleCmd)
				}
			}
			if agentEventMayChangeKeyPool(item) {
				needKeyPoolTick = true
			}
			if agentEventMayChangeJobState(item) {
				jobStateMaybeChanged = true
			}
		}
		if jobStateMaybeChanged {
			cmds = append(cmds, m.syncJobAnimation())
		}
		// Re-subscribe once after processing the whole batch to avoid spawning
		// N goroutines for N events in a single batch.
		if m.agent != nil {
			cmds = append(cmds, waitForAgentEvent(m.agent.Events()))
		}
		if needKeyPoolTick {
			m.keyPoolTickGen++
			cmds = append(cmds, m.scheduleKeyPoolTick())
		}
		cmds = append(cmds, m.restartStatusBarTick())
		if !m.renderFreezeActive && m.currentCadence().contentFlushDelay > 0 {
			cmds = append(cmds, m.scheduleStreamFlush(0))
		}
		return m, tea.Batch(cmds...)

	case contextOverlayTickMsg:
		if msg.generation == m.contextOverlay.generation && m.mode != ModeContext {
			m.contextOverlay.polling = false
		}
		if m.mode == ModeContext && msg.generation == m.contextOverlay.generation {
			m.refreshContextOverlay()
			return m, m.contextOverlayTick()
		}
		return m, nil
	case keyPoolTickMsg:
		if msg.gen != m.keyPoolTickGen {
			return m, nil
		}
		// If a Codex rate-limit reset timestamp has been reached, trigger a usage poll
		// so the sidebar can move from an expired window to the new one quickly. While
		// the agent is active, also poll at most once per minute in case the Responses
		// stream stops emitting inline rate_limits events after a quota window recovers.
		type codexUsagePoller interface {
			WakeCodexRateLimitPolling()
		}
		if p, ok := m.agent.(codexUsagePoller); ok && m.agent != nil {
			now := time.Now()
			wake := false
			if snap := m.agent.CurrentRateLimitSnapshot(); snap != nil {
				expiredPrimary := snap.Primary != nil && !snap.Primary.ResetsAt.IsZero() && !snap.Primary.ResetsAt.After(now)
				expiredSecondary := snap.Secondary != nil && !snap.Secondary.ResetsAt.IsZero() && !snap.Secondary.ResetsAt.After(now)
				staleSnapshot := !snap.CapturedAt.IsZero() && now.Sub(snap.CapturedAt) >= codexActiveRateLimitPollInterval
				wake = expiredPrimary || expiredSecondary || (staleSnapshot && m.hasActiveAgentActivity())
			}
			if wake {
				p.WakeCodexRateLimitPolling()
			}
		}

		m.invalidateUsageStatsCache()
		m.refreshSidebar()
		return m, m.scheduleKeyPoolTick()

	case statusBarTickMsg:
		if msg.generation != m.statusBarTickGeneration {
			return m, nil
		}
		m.statusBarTickScheduled = false
		return m, tea.Batch(m.scheduleStatusBarTick(), m.pollTakeoverObservation(time.Now()))

	case gitStatusRefreshedMsg:
		return m, m.handleGitStatusRefreshed(msg)

	case gitStatusTickMsg:
		return m, m.handleGitStatusTick(msg)

	case reconnectedMsg:
		return m, m.handleReconnected(msg)

	case reconnectFailedMsg:
		return m, m.handleReconnectFailed()

	case terminalTitleTickMsg:
		return m, m.handleTerminalTitleTick(msg)

	case animTickMsg:
		return m, m.handleAnimTick(msg)

	case splashTickMsg:
		return m, m.handleSplashTick()

	case kittyImagesReleasedMsg:
		return m, m.handleKittyImagesReleased(msg)

	case imageMemorySweepTickMsg:
		return m, m.handleImageMemorySweepTick(msg)

	case idleSweepTickMsg:
		return m, m.handleIdleSweepTick(msg)

	case foregroundIdleCacheReclaimTickMsg:
		return m, m.handleForegroundIdleCacheReclaimTick(msg)

	case resizeCacheSweepTickMsg:
		m.handleResizeCacheSweep(msg)
		return m, nil

	case freeOSMemoryResultMsg:
		return m, m.handleFreeOSMemoryResult(msg)

	case startupDeferredPreheatTickMsg:
		return m, m.handleStartupDeferredTranscriptPreheat(msg)

	case startupDeferredArchiveSpillTickMsg:
		return m, m.handleStartupDeferredArchiveSpillTick(msg)

	case idleOversizedSpillTickMsg:
		return m, m.handleIdleOversizedSpillTick(msg)

	case startupDeferredSearchResultMsg:
		return m, m.handleStartupDeferredSearchResult(msg)

	case streamFlushTickMsg:
		return m, m.handleStreamFlushTick(msg)

	case scrollFlushTickMsg:
		return m, m.consumeScrollFlush(msg)

	case shellBangResultMsg:
		return m, m.handleShellBangResult(msg)

	case toastTickMsg:
		if msg.generation != m.toastGeneration {
			return m, nil
		}
		return m, m.handleToastTick()

	case clipboardWriteResultMsg:
		return m, m.handleClipboardWriteResult(msg)

	case *selectionYankFinishedMsg:
		msg.finished = true
		return m, msg.copyCard

	case memoryPanelResultMsg:
		return m, m.handleMemoryPanelResult(msg)

	case sessionSummariesLoadedMsg:
		return m, m.handleSessionSummariesLoaded(msg)

	case sessionSummaryDetailsLoadedMsg:
		return m, m.handleSessionSummaryDetailsLoaded(msg)

	case projectUsageLoadedMsg:
		return m, m.handleProjectUsageLoaded(msg)

	case globalUsageLoadedMsg:
		return m, m.handleGlobalUsageLoaded(msg)

	case taskUsageLoadedMsg:
		return m, m.handleTasksUsageLoaded(msg)

	case clearPendingQuitMsg:
		if msg.generation == m.quit.gen {
			m.clearPendingQuit()
		}
		return m, nil

	// -- confirmation request from agent ---------------------------------
	case confirmRequestMsg:
		return m, m.handleConfirmRequest(msg)

	case confirmTimeoutTickMsg:
		return m, m.handleConfirmTimeoutTick()

	case handoffSelectRequestMsg:
		return m, m.handleHandoffSelectRequest(msg)

	case modelSwitchResultMsg:
		return m, m.handleModelSwitchResult(msg)

	case roleSwitchResultMsg:
		return m, m.handleRoleSwitchResult(msg)

	// -- question timeout tick ------------------------------------------
	case questionOperationMsg:
		return m, m.handleQuestionOperation(msg)
	case questionTimeoutTickMsg:
		return m, m.handleQuestionTimeoutTick(msg)
	case questionInteractTickMsg:
		return m, m.handleQuestionInteractTick(msg)

	// -- mouse (v2: MouseMsg has Mouse() for X,Y,Button; use type switch for action) --
	case tea.MouseMsg:
		return m, m.handleMouseMsg(msg)

	case tea.KeyReleaseMsg:
		return m, nil
	case tea.KeyMsg:
		return m, m.handleKeyMsg(msg)
	}

	// Route non-key messages (cursor blink, paste etc.) to the active input.
	return m, m.handleNonKeyInputMsg(msg)
}

// ---------------------------------------------------------------------------
// Animation tick (replaces Bubble Tea spinner for status-bar + tool-call anim)
// ---------------------------------------------------------------------------

type animTickSource uint8

const (
	animTickSourceVisual animTickSource = iota
	animTickSourceHousekeeping
)

type animTickMsg struct {
	generation uint64
	source     animTickSource
}

type requestProgressState struct {
	RawBytes      int64
	RawEvents     int64
	VisibleBytes  int64
	VisibleEvents int64
	BaseBytes     int64
	BaseEvents    int64
	LastUpdatedAt time.Time
	Done          bool
}

// ---------------------------------------------------------------------------
// View helpers
// ---------------------------------------------------------------------------
