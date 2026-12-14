package tui

import (
	"time"

	tea "github.com/keakon/bubbletea/v2"
	uv "github.com/keakon/ultraviolet"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/composer"
	"github.com/keakon/chord/internal/tui/filecompletion"
	"github.com/keakon/chord/internal/tui/overlaylist"
)

// quitState tracks the two-press exit confirmation: the first q or Ctrl+C sets
// it, and a second press of the same key within pendingQuitWindow quits.
// Previously three loose Model fields (pendingQuitAt/By/Gen).
type quitState struct {
	at  time.Time // when the first press happened
	by  string    // "q" or "ctrl+c"; only the same key counts as the second press
	gen uint64    // generation so clearPendingQuitMsg ignores stale timers
}

type activityRuntimeState struct {
	activities          map[string]agent.AgentActivityEvent
	activityStartTime   map[string]time.Time
	activityLastChanged map[string]time.Time
	requestProgress     map[string]requestProgressState
	workStartedAt       map[string]time.Time
	turnBusyStartedAt   map[string]time.Time
	streamLastDeltaAt   map[string]time.Time
	runningModelDisplay runningModelDisplayState
}

type renderCacheState struct {
	statusBarCadence            statusBarCadenceState
	statusBarAgentSnapshotDirty bool
}

type startupRestoreState struct {
	startupRestorePending bool
}

type renderRuntimeState struct {
	// One identity snapshot is shared by every surface in the current draw.
	frameModelState       agent.FocusedModelState
	frameModelStateActive bool

	// Startup wordmark reveal. splashStep is only consulted while
	// splashAnimating is set, so a zero-value Model renders the finished mark
	// instead of an empty one. No tick generation is needed: the step only
	// climbs and clamps, making a stray duplicate tick harmless.
	splashAnimating                  bool
	splashStep                       int
	animRunning                      bool
	animTickGeneration               uint64
	activitySpinnerFrameIndex        int
	statusBarTickGeneration          uint64
	statusBarTickScheduled           bool
	statusBarTickAt                  time.Time
	terminalTitleTickRunning         bool
	terminalTitleTickGeneration      uint64
	terminalTitleTickerMode          terminalTitleMode
	terminalTitleTickerDelay         time.Duration
	terminalTitleRequestBlinkOff     bool
	terminalTitleRequestSeen         bool
	startupDeferredTranscript        *startupDeferredTranscriptState
	startupDeferredPreheatGeneration uint64
	startupDeferredPreheatPending    bool
	// Archive spill keeps the hidden part of the deferred transcript cold.
	// Pending is set by whoever changes the hidden set; the scheduler turns it
	// into one in-flight batch tick.
	startupDeferredArchiveSpillPending    bool
	startupDeferredArchiveSpillScheduled  bool
	startupDeferredArchiveSpillGeneration uint64
}

type selectionState struct {
	focusedBlockID int // ID of the block selected by mouse/keyboard
	zone           *ZoneManager

	// In-app mouse text selection (drag to select, release to copy)
	mouseSelection     viewportSelection
	inputMouseDown     bool
	inputLastClickTime time.Time
	inputLastClickY    int
	inputLastClickX    int
	inputClickCount    int

	// Status bar copy targets (working directory / session ID).
	statusPathLastClickTime time.Time
	statusPathLastClickX    int
	statusPathLastClickY    int
	statusPathClickCount    int
	statusSession           statusBarCopyRegionState
}

type completionState struct {
	// File reference completion ("@path" in composer)
	atMentionOpen       bool
	atMentionLine       int
	atMentionTriggerCol int
	atMentionQuery      string
	atMentionLoaded     bool
	atMentionLoading    bool
	atMentionLoadedAt   time.Time
	atMentionFiles      []string
	// atMentionFilesLower caches the lowercase form of every indexed path,
	// built once per index load so per-keystroke scoring skips 10k ToLower
	// allocations.
	atMentionFilesLower map[string]string
	// atMentionNarrow remembers the previous fuzzy match's full candidate set
	// so appending queries rescore only the previous matches.
	atMentionNarrow filecompletion.NarrowCache
	atMentionList   *overlaylist.List

	// Slash command completion (when input starts with "/")
	slashCompleteSelected int            // index into current completion list
	customCommands        []slashCommand // extra commands injected from config
}

type visibilityState struct {
	// idleOversizedSpill* schedules small, cancellable batches for blocks the
	// active hot-budget path intentionally keeps resident.
	idleOversizedSpillPending    bool
	idleOversizedSpillScheduled  bool
	idleOversizedSpillGeneration uint64

	// displayState tracks whether the terminal is considered focused (foreground)
	// or blurred (background). This is best-effort only: driven by BlurMsg/FocusMsg.
	displayState displayState
	// lastForegroundAt records when we last received a FocusMsg.
	lastForegroundAt time.Time
	// lastBackgroundAt records when we last received a BlurMsg.
	lastBackgroundAt time.Time
	// lastForegroundUserInputAt records the last foreground keyboard, mouse,
	// paste, resize, or focus interaction. Zero means no foreground input.
	lastForegroundUserInputAt time.Time
	// foregroundIdleSince tracks when the current continuous foreground and
	// globally idle window began. Zero means no eligible window.
	foregroundIdleSince time.Time
	// foregroundIdleCacheReclaimScheduled is set while a foreground cache-reclaim
	// tick generation is live.
	foregroundIdleCacheReclaimScheduled bool
	// foregroundIdleCacheReclaimGeneration guards against stale foreground
	// cache-reclaim tick messages.
	foregroundIdleCacheReclaimGeneration uint64
	// foregroundIdleCacheReclaimArmed becomes true in Init, once a Bubble Tea
	// Update loop exists to deliver the tick. Before that no timer is scheduled.
	foregroundIdleCacheReclaimArmed bool
	// foregroundIdleCacheReclaimDone records that the current continuous idle
	// window already dropped off-screen render caches.
	foregroundIdleCacheReclaimDone bool
	// lastCacheSweepAt records when the last cache idle sweep ran.
	lastCacheSweepAt time.Time
	// idleSweepScheduled is set when an idle sweep tick generation is live.
	idleSweepScheduled bool
	// idleSweepGeneration guards against stale idle sweep tick messages.
	idleSweepGeneration uint64
	// backgroundIdleSince tracks when the terminal last became background and
	// globally idle. Zero means no active idle window.
	backgroundIdleSince time.Time
	// lastFreeOSMemoryAt records the last heap reclaim attempt, including
	// attempts skipped by the reclaimable threshold.
	lastFreeOSMemoryAt time.Time
	// freeOSMemoryPending is set while a reap command is in flight.
	freeOSMemoryPending bool
	// freeOSMemoryGate cancels an in-flight reclaim when activity resumes.
	freeOSMemoryGate *freeOSMemoryGate
	// freeOSMemoryGeneration guards against stale FreeOSMemory results.
	freeOSMemoryGeneration uint64
	// freeOSMemoryLastReclaimable records the reclaimable bytes the last attempt
	// observed, for diagnostics.
	freeOSMemoryLastReclaimable uint64
	// freeOSMemoryLastRan records whether the last attempt forced a GC.
	freeOSMemoryLastRan bool
	// deferredResumeTailOnFocus records whether the focused deferred transcript was
	// logically pinned to the tail when the terminal blurred, so focus recovery can
	// restore the true tail window instead of leaving the user at a stale page bottom.
	deferredResumeTailOnFocus bool
}

// slashRenderCache memoizes the rendered slash-completion popup so identical
// composer state reuses the previous output. All zero values mean "miss".
type slashRenderCache struct {
	width  int
	theme  string
	value  string
	sel    int
	choice slashCommand
	text   string
}

// viewCacheState aggregates render-layer caches that the draw loop invalidates
// in bulk. Every field MUST satisfy "zero value == invalid cache" so
// invalidateDrawCaches can simply re-zero the struct (see app_cached_render.go).
// The single exception is cachedMainSearchBlockIndex (-1 == no search), which
// invalidateDrawCaches re-applies after the zero-out.
type viewCacheState struct {
	streamRenderDeferred          bool
	streamRenderForceView         bool
	streamRenderDeferNext         bool
	cachedFullView                tea.View
	cachedFullViewValid           bool
	cachedScreenLines             uv.Lines
	renderFreezeActive            bool
	renderFreezeReason            string
	renderFreezeEnteredAt         time.Time
	cachedFrozenView              tea.View
	cachedFrozenViewValid         bool
	cachedMainSpinnerFrame        string
	cachedMainSearchBlockIndex    int
	cachedMainSelActive           bool
	cachedMainSel                 SelectionRange
	cachedMainKey                 string
	cachedMainRender              cachedRenderable
	cachedInputMode               Mode
	cachedInputWidth              int
	cachedInputHeight             int
	cachedInputSuppressed         bool
	cachedInputSelectionAlive     bool
	cachedInputFocused            bool
	cachedInputBangMode           bool
	cachedInputValue              string
	cachedInputLine               int
	cachedInputColumn             int
	cachedInputScrollY            int
	cachedInputSelection          composer.Selection
	cachedInputKey                string
	cachedInputAnimKey            string
	cachedInputRender             cachedRenderable
	cachedInputCursor             tea.Cursor
	cachedInputCursorOK           bool
	cachedStatusKey               string
	cachedStatusRender            cachedRenderable
	cachedStatusPanelBody         cachedRenderable
	cachedStatusPanelHint         cachedRenderable
	cachedStatusBarModeKey        string
	cachedStatusBarModePill       string
	cachedStatusBarViewingKey     string
	cachedStatusBarViewingPill    string
	cachedStatusBarPillsKey       string
	cachedStatusBarLeftSide       string
	cachedStatusBarLeftW          int
	cachedStatusBarRightKey       string
	cachedStatusBarRightSide      string
	cachedStatusBarRightWidth     int
	cachedStatusBarRightStart     int
	cachedStatusBarRightOffsets   statusBarRightOffsets
	cachedStatusBarPathValue      string
	cachedStatusBarPathShown      string
	cachedStatusBarActivityKey    string
	cachedStatusBarActivityText   string
	cachedStatusBarActivityWidth  int
	cachedSepWidth                int
	cachedSepTheme                string
	cachedSepBusy                 bool
	cachedSepInsert               bool
	cachedSepFrame                int64
	cachedSepResult               string
	cachedQueuePresent            bool
	cachedQueueWidth              int
	cachedQueueHeight             int
	cachedQueueKey                string
	cachedQueueRender             cachedRenderable
	cachedAttachmentsPresent      bool
	cachedAttachKey               string
	cachedAttachRender            cachedRenderable
	cachedToastKey                string
	cachedToastRender             cachedRenderable
	cachedHelpRender              cachedRenderable
	cachedInfoPanelRender         cachedRenderable
	cachedOverlayRender           cachedRenderable
	cachedCompactionHistoryRender cachedRenderable
	// frameContentDirty is set during Draw whenever a layer re-rendered or a
	// visible layer stopped being drawn; View() reuses the previous frame's
	// rendered content without the full-screen per-cell comparison only when
	// the flag stayed clear.
	frameContentDirty bool
	// screenResized carries a screen buffer resize into the next drawFrame,
	// which starts each frame from a clear frameContentDirty.
	screenResized bool
	// overlayDrawnThisFrame tracks whether any mode overlay blitted during the
	// current drawFrame, so a mode change away from an overlay (which stops
	// drawing it without any renderToCache call) can mark the frame dirty.
	overlayDrawnThisFrame bool
	// popupOverlaysVisible records whether the slash-completion or @mention
	// popup drew last frame; they draw directly without renderToCache, so
	// both their content changes and their disappearance need dirty marking.
	popupOverlaysVisible               bool
	cachedInfoPanelW                   int
	cachedInfoPanelH                   int
	cachedInfoPanelFP                  string
	cachedInfoPanelLines               []string
	cachedInfoPanelContentHeight       int
	cachedInfoPanelOut                 string
	cachedInfoPanelOutValid            bool
	statusBarAgentSnapshot             statusBarAgentSnapshot
	statusBarSyntheticConnectingLogKey string
	cachedStatusBarSessionValue        string
	cachedStatusBarSessionShown        string
	cachedStatusJobsDisplay            string
	cachedStatusJobsRunning            int
	cachedStatusJobsAgents             int
	cachedModelPillRef                 string
	cachedModelPillEffW                int
	cachedModelPillLeftW               int
	cachedModelPill                    string
	slashCache                         slashRenderCache
}
