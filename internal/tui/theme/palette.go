package theme

// Palette holds colour definitions for all TUI elements as 24-bit hex RGB
// strings. When the detected colour profile is truecolor, the palette stays
// independent of terminal theme remapping of the 256-colour table (for example
// Rex's extended theme palette rewrites indices 16-255, which greys out every
// indexed colour). The renderer still downsamples to the nearest 256 or 16
// colour index when the profile detected from TERM, COLORTERM, terminfo and
// tmux is lower, so those terminals keep the indexed behaviour.
// Build derives a complete Styles snapshot from a Palette.
// Lipgloss v2 uses lipgloss.Color(s) to convert these strings to colors in styles.
//
// Chord only ships a dark palette. A light variant existed historically but was
// removed after audit — it had lifelong collisions (user==tool surfaces,
// labelBadgeFg on pale badge bgs producing ~1.5:1 contrast, 1-step grey ladder
// invisible on white) that went unreported for years, which was the signal
// that no user actually ran it. If light-mode support is ever re-added, do it
// behind an explicit config flag plus a real audit, not an untested mirror of
// this file.
//
// Message card palette constraints (dark theme)
//
// The current UI uses a single background per card kind (resting surface).
// Focus indication is provided by the 1-column left rail, not by changing the
// full card background.
//
// When picking surface values, honour the following rules — they encode past
// bugs that were painful to debug:
//
//  1. No surface may collide with another surface. A collision makes adjacent
//     cards visually merge.
//
//  2. Every card surface must stay clearly distinguishable from CanvasBg,
//     which fills every cell around the cards. With the pure-black canvas,
//     surfaceUser must not be near-black (#080808, the darkest xterm
//     greyscale step): #080808 on #000000 is indistinguishable and the USER
//     card disappears. Start from #121212 at minimum. CodeBlockBg is allowed
//     to sit at #080808 because it only renders inside other cards, never
//     adjacent to the canvas.
//
//  3. InlineCodeBg / CodeBlockBg should remain visually distinct from the
//     common card surfaces they render inside so inline and fenced code never
//     "disappear" into the surrounding paragraph background.
//
//  4. CompactionSummaryBg intentionally reuses the assistant surface —
//     compaction summaries are rendered as assistant-shaped recaps. Do not
//     diverge them.
//
//  5. Values reused by non-card surfaces (InfoPanelBg, StatusBg, StatsTabBg,
//     SidebarFocusedBg, SelectedBg, etc.) may equal a card surface because
//     they live in separate screen regions; collisions there are cosmetic at
//     worst.
//
// If you ever re-introduce whole-card focus backgrounds, add explicit fields
// and tests for them. The current UI treats the rail as the only focus
// indicator.
type Palette struct {
	Name string

	// CanvasBg replaces the terminal's default background on every screen cell
	// that does not set its own background, so the card ladder is judged
	// against the same backdrop in every terminal instead of whatever
	// background the user's terminal theme picked.
	CanvasBg string
	// CanvasFg replaces the terminal's default foreground the same way. It
	// must be set together with CanvasBg: a light terminal profile's default
	// black text is invisible on the dark canvas and card surfaces.
	CanvasFg string

	// Header bar
	HeaderBg string
	HeaderFg string

	// Startup splash wordmark (see assets/logo/chord-wordmark.svg). SplashFg inks the
	// letters, SplashAccentFg the quarter note and the swash beneath — the same
	// two-colour split the SVG wordmark uses.
	SplashFg       string
	SplashAccentFg string

	// Message labels
	UserFg      string
	AssistantFg string

	// Message cards
	UserCardBg      string
	AssistantCardBg string

	// Thinking block (reasoning / extended thinking)
	ThinkingCardBg      string
	ThinkingCardFg      string
	CompactionSummaryBg string

	// Tool blocks
	ToolCallFg           string
	ToolCallBg           string
	ToolResultFg         string
	ToolResultBg         string
	ToolResultExpandedFg string
	// ToolFieldConnectorFg colours the "↳" that opens a field row. It is
	// deliberately quieter than the label and its value: the connector only
	// says "this row is a child of the header", so it must not compete with
	// the label for attention.
	ToolFieldConnectorFg string
	ParamKeyFg           string
	ParamValFg           string
	DiffAddFg            string
	DiffDelFg            string
	DiffHunkFg           string
	DiffAddLineBg        string
	DiffDelLineBg        string
	DiffAddInlineBg      string
	DiffDelInlineBg      string
	InlineCodeBg         string
	CodeBlockBg          string
	CodeBlockFg          string
	CodeBlockLabelFg     string

	// Errors
	ErrorFg     string
	ErrorCardBg string
	ErrorCardFg string

	// Labels / badges
	LabelBadgeFg     string
	UserLabelBg      string
	AssistantLabelBg string
	ToolLabelBg      string
	ThinkingLabelBg  string

	// Status / utility surfaces
	FocusedCardBg    string
	StatsTabLabelFg  string
	StatsTabFg       string
	StatsTabBg       string
	SidebarAddedFg   string
	SidebarRemovedFg string

	// Status bar
	StatusBg string
	StatusFg string

	// Mode badges (rendered on StatusBg)
	ModeInsertFg      string
	ModeNormalFg      string
	ModeConfirmFg     string
	ModeQuestionFg    string
	ModeSearchFg      string
	ModeModelSelectFg string // MODEL SELECT badge foreground
	RolePlanFg        string // PLAN role badge foreground

	// Search match highlight (gentler than full selected/reverse-video)
	SearchMatchFg string
	SearchMatchBg string

	// Selected item (directory overlay)
	SelectedBg string
	SelectedFg string

	// Input prompt
	InputPromptFg string

	// Separator
	SeparatorFg string

	// Directory border
	DirectoryBorderFg string

	// Dialog surfaces
	DialogBg          string
	DialogCodeBlockBg string

	// Dim / secondary text
	DimFg string

	// Confirmation dialog
	ConfirmSeparatorFg string
	ConfirmToolFg      string
	DialogPrimaryFg    string
	DialogDangerFg     string
	DialogWarningFg    string

	// Sidebar (multi-agent)
	SidebarBorderFg  string
	SidebarFocusedFg string
	SidebarFocusedBg string
	SidebarEntryFg   string
	SidebarTaskFg    string
	SidebarStatusFg  string

	// Info panel
	InfoPanelBg string

	// Info panel semantic colors
	InfoPanelSuccessFg      string
	InfoPanelWarningFg      string
	InfoPanelCriticalFg     string
	InfoPanelPendingFg      string
	InfoPanelDiagErrorFg    string
	InfoPanelDiagWarnFg     string
	InfoPanelDiagInfoFg     string
	InfoPanelDiagHintFg     string
	InfoPanelKeyWarnFg      string
	InfoPanelKeyCriticalFg  string
	InfoPanelRateWarnFg     string
	InfoPanelRateCriticalFg string

	// Animated accents
	AccentGradientFromFg string
	AccentGradientToFg   string
	StatusPulseFromFg    string
	StatusPulseToFg      string

	// Conversation rail (left-side colored border per card kind)
	RailUserFg             string
	RailAssistantFg        string
	RailToolFg             string
	RailThinkingFg         string
	RailErrorFg            string
	RailUserFocusedFg      string
	RailAssistantFocusedFg string
	RailToolFocusedFg      string
	RailThinkingFocusedFg  string
	RailErrorFocusedFg     string

	// Toast notifications
	ToastInfoBg  string
	ToastInfoFg  string
	ToastWarnBg  string
	ToastWarnFg  string
	ToastErrorBg string
	ToastErrorFg string
}

const defaultInfoPanelBg = "#262626"

// Default returns the built-in dark theme matching the original
// hardcoded colours.
func Default() Palette {
	// Canvas and card surface ladder (darkest → lightest).
	// The canvas is painted by Chord rather than inherited from the terminal:
	// a fixed ladder cannot stay distinct from every terminal theme background
	// (a #111-ish default swallowed the #121212 USER card), so Chord picks the
	// backdrop itself. surfaceUser is deliberately NOT #080808: on the
	// pure-black canvas #080808 is indistinguishable and the USER card
	// disappears. #121212 keeps enough contrast without losing the "user is the
	// calmest surface" layering.
	// Adjacent steps keep a 0x14 (20) RGB gap: 10-step greyscale values
	// (~1.15:1) are invisible on most terminals, so consecutive tool/thinking
	// cards visually merged when the ladder was #121212/#262626/#303030/#3a3a3a.
	canvas := "#000000"
	surfaceUser := "#121212"
	surfaceAssistant := "#262626"
	surfaceTool := "#3a3a3a"
	surfaceThinking := "#4e4e4e"
	surfacePanel := defaultInfoPanelBg
	surfaceStatus := "#303030"
	surfaceDialog := surfacePanel

	accentUserBadge := "#5f875f"
	accentAssistantBadge := "#8787d7"
	accentToolBadge := "#008787"
	accentThinkingBadge := "#767676"

	return Palette{
		Name:     "dark",
		CanvasBg: canvas,
		CanvasFg: "#d0d0d0",
		HeaderBg: "#5f5fff",
		HeaderFg: "#ffffd7",
		// #eeeeee is the closest 256-colour match to the wordmark ink
		// #F6F4EF; #d7af5f the closest to the logo amber #E8A33D.
		SplashFg:                "#eeeeee",
		SplashAccentFg:          "#d7af5f",
		UserFg:                  "#5fff00",
		AssistantFg:             "#5f87ff",
		UserCardBg:              surfaceUser,
		AssistantCardBg:         surfaceAssistant,
		CompactionSummaryBg:     surfaceAssistant,
		ThinkingCardBg:          surfaceThinking,
		ThinkingCardFg:          "#c6c6c6", // lighter so thinking text is readable on dark bg
		ToolCallFg:              "#5f87ff",
		ToolCallBg:              surfaceTool,
		ToolResultFg:            "#bcbcbc", // lighter so tool result text is readable
		ToolResultBg:            "",
		ToolResultExpandedFg:    "#d0d0d0",
		ToolFieldConnectorFg:    "#808080",
		ParamKeyFg:              "#949494",
		ParamValFg:              "#d0d0d0",
		DiffAddFg:               "#5fd787",
		DiffDelFg:               "#d75f5f",
		DiffHunkFg:              "#5fafff",
		DiffAddLineBg:           "#1e3d2e",
		DiffDelLineBg:           "#3d2525",
		DiffAddInlineBg:         "#2d5a2d",
		DiffDelInlineBg:         "#5a2d2d",
		InlineCodeBg:            "#626262", // inline code only; keep distinct from common card surfaces (thinking now sits at #4e4e4e) so it reads as an inset surface
		CodeBlockBg:             "#080808", // darker than any card surface (user=#121212) so fenced blocks read as inset surfaces; only rendered inside cards, never adjacent to the canvas
		CodeBlockFg:             "#d0d0d0",
		CodeBlockLabelFg:        "#8a8a8a",
		ErrorFg:                 "#ff8787",
		ErrorCardBg:             "#5f0000",
		ErrorCardFg:             "#ff8787",
		LabelBadgeFg:            "#080808",
		UserLabelBg:             accentUserBadge,      // desaturated olive green (was 82)
		AssistantLabelBg:        accentAssistantBadge, // desaturated blue-purple (was 69)
		ToolLabelBg:             accentToolBadge,      // desaturated cyan (was 37)
		ThinkingLabelBg:         accentThinkingBadge,  // medium gray (was 248)
		FocusedCardBg:           "#005f87",
		StatsTabLabelFg:         "#8a8a8a",
		StatsTabFg:              "#bcbcbc",
		StatsTabBg:              "#303030",
		SidebarAddedFg:          "#5fd700",
		SidebarRemovedFg:        "#d75f5f",
		StatusBg:                surfaceStatus,
		StatusFg:                "#d0d0d0",
		ModeInsertFg:            "#5fff00",
		ModeNormalFg:            "#ffd700",
		ModeConfirmFg:           "#ff0000",
		ModeQuestionFg:          "#ffd700",
		ModeSearchFg:            "#5f87ff",
		ModeModelSelectFg:       "#5f87ff",
		RolePlanFg:              "#ffaf00",
		SearchMatchFg:           "#080808",
		SearchMatchBg:           "#ffd700",
		SelectedBg:              "#5f5fd7",
		SelectedFg:              "#ffffd7",
		InputPromptFg:           "#5fff00",
		SeparatorFg:             "#6c6c6c",
		DirectoryBorderFg:       "#5f5fff",
		DialogBg:                surfaceDialog,
		DialogCodeBlockBg:       "#303030",
		DimFg:                   "#bcbcbc", // lighter so dim text (thinking, tool body) is readable
		ConfirmSeparatorFg:      "#ffd700",
		ConfirmToolFg:           "#d0d0d0",
		DialogPrimaryFg:         "#af87ff",
		DialogDangerFg:          "#ff8787",
		DialogWarningFg:         "#ffd700",
		SidebarBorderFg:         "#5f5fff",
		SidebarFocusedFg:        "#ffffd7",
		SidebarFocusedBg:        "#5f5fd7",
		SidebarEntryFg:          "#d0d0d0",
		SidebarTaskFg:           "#8a8a8a",
		SidebarStatusFg:         "#8a8a8a",
		InfoPanelBg:             surfacePanel,
		InfoPanelSuccessFg:      "#5fff00",
		InfoPanelWarningFg:      "#ffaf00",
		InfoPanelCriticalFg:     "#ff0000",
		InfoPanelPendingFg:      "#767676",
		InfoPanelDiagErrorFg:    "#ff8787",
		InfoPanelDiagWarnFg:     "#ffaf00",
		InfoPanelDiagInfoFg:     "#a8a8a8",
		InfoPanelDiagHintFg:     "#8a8a8a",
		InfoPanelKeyWarnFg:      "#ffaf00",
		InfoPanelKeyCriticalFg:  "#ff0000",
		InfoPanelRateWarnFg:     "#ffaf00",
		InfoPanelRateCriticalFg: "#ff0000",
		AccentGradientFromFg:    "#5f5fff",
		AccentGradientToFg:      "#5fd7ff",
		StatusPulseFromFg:       "#5f5fff",
		StatusPulseToFg:         "#ff5faf",
		RailUserFg:              "#5f875f",
		RailAssistantFg:         "#5f5faf",
		RailToolFg:              "#008787",
		RailThinkingFg:          "#767676",
		RailErrorFg:             "#ff8787",
		RailUserFocusedFg:       "#87d787",
		RailAssistantFocusedFg:  "#87afff",
		RailToolFocusedFg:       "#00ffff",
		RailThinkingFocusedFg:   "#d0d0d0",
		RailErrorFocusedFg:      "#ff5f5f",
		ToastInfoBg:             "#5f5fd7",
		ToastInfoFg:             "#ffffd7",
		ToastWarnBg:             "#af5f00",
		ToastWarnFg:             "#ffffd7",
		ToastErrorBg:            "#d70000",
		ToastErrorFg:            "#ffffd7",
	}
}
