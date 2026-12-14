package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/keakon/x/ansi"
	"github.com/mattn/go-runewidth"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui/composer"
)

// queuedDraft holds a user message submitted while the agent was busy.
// It is stored locally in the TUI and sent to the agent after the main turn's
// IdleEvent barrier. User-facing idle notifications wait for GlobalIdleEvent.
type queuedDraft struct {
	Withdrawn        bool // Local draft retained after withdrawal; never auto-send.
	DeliveryRunnable bool
	DeliveryManaged  bool
	InputID          string
	Revision         uint64
	DeliveryPolicy   recovery.InputDeliveryPolicy
	DeliveryStage    string
	DeliveryStatus   string
	EditHeld         bool
	ID               string
	AgentID          string // "" = main agent; non-empty = focused subagent at submit time
	Content          string
	DisplayContent   string
	Parts            []message.ContentPart // non-nil for multi-part (text+images)
	FileRefs         []string              // @-mentioned file paths (deduped, display only)
	Mirrored         bool                  // true when also mirrored into MainAgent pending queue
	QueuedAt         time.Time             // local enqueue/submission time for status-bar timing
	LoopAnchor       bool                  // UI-only marker for the user prompt that started loop mode
}

type agentComposerState struct {
	input                composer.State
	attachments          []Attachment
	editingQueuedDraftID string
}

type composerRuntimeState struct {
	inputQueue                  inputQueueUI
	queuedDrafts                []queuedDraft
	mailboxQueue                []queuedMailbox
	agentComposerStates         map[string]agentComposerState
	editingQueuedDraftID        string
	inflightDraft               *queuedDraft
	clipboardAttachmentPending  bool
	clipboardAttachmentAgentID  string
	clipboardAttachmentSeq      uint64
	clipboardPasteSuppressUntil time.Time
	queueSyncEnabled            bool
	pauseQueuedDraftDrainOnce   bool
	nextQueuedDraftID           int
}

func fileRefsFromParts(parts []message.ContentPart) []string {
	var refs []string
	seen := make(map[string]bool)
	for _, p := range parts {
		if p.Type != message.ContentPartText {
			continue
		}
		for _, ref := range message.FileRefs(p.Text) {
			if ref.Path == "" {
				continue
			}
			display := ref.Path
			if ref.Lines != "" {
				display += ":" + ref.Lines
			}
			if seen[display] {
				continue
			}
			seen[display] = true
			refs = append(refs, display)
		}
	}
	return refs
}

func queuedDraftTextAndImageCount(draft queuedDraft) (string, int) {
	text := draft.DisplayContent
	if draft.DeliveryStatus != "" {
		text = draft.DeliveryStatus + " · " + text
	}
	if text == "" {
		text = composer.DisplayTextFromParts(draft.Parts, draft.Content)
	}
	imageCount := 0
	for _, part := range draft.Parts {
		if part.Type == message.ContentPartImage {
			imageCount++
		}
	}
	return text, imageCount
}

func queuedDraftFromParts(parts []message.ContentPart) queuedDraft {
	copied := make([]message.ContentPart, len(parts))
	copy(copied, parts)
	display, _ := composer.DisplayTextAndInlinePastes(copied, "")
	return queuedDraft{
		Parts:          copied,
		DisplayContent: display,
		Content:        display,
	}
}

func (d queuedDraft) contentParts() []message.ContentPart {
	if len(d.Parts) > 0 {
		copied := make([]message.ContentPart, len(d.Parts))
		copy(copied, d.Parts)
		return copied
	}
	if d.Content == "" {
		return nil
	}
	return []message.ContentPart{{Type: message.ContentPartText, Text: d.Content}}
}

func normalizeDraftAgentID(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return identity.MainAgentID
	}
	return agentID
}

// Attachment holds a pending binary attachment to be sent with the next user message.
type Attachment struct {
	FileName               string
	MimeType               string
	Data                   []byte
	SizeBytes              int
	ImagePath              string
	Unsupported            bool
	Encrypted              bool
	InlineImagePlaceholder bool
}

func attachmentsFromParts(parts []message.ContentPart) []Attachment {
	attachments := make([]Attachment, 0, len(parts))
	imageIndex := 0
	pdfIndex := 0
	for _, part := range parts {
		if !part.IsBinary() {
			continue
		}
		var ordinal int
		if part.Type == message.ContentPartImage {
			imageIndex++
			ordinal = imageIndex
		} else {
			pdfIndex++
			ordinal = pdfIndex
		}
		fileName := composer.ImagePartDisplayName(part.FileName, part.ImagePath, part.MimeType, ordinal)
		attachments = append(attachments, Attachment{
			FileName:               fileName,
			MimeType:               part.MimeType,
			Data:                   part.Data,
			SizeBytes:              int(part.PayloadBytes()),
			ImagePath:              part.ImagePath,
			InlineImagePlaceholder: part.Type == message.ContentPartImage,
		})
	}
	return attachments
}

// slashCommand describes one slash command for autocomplete.
const contextCommand = "/context"

const statusCommand = "/status"

const workflowCommand = "/workflow"

const mcpCommand = "/mcp"

type slashCommand struct {
	Cmd        string // e.g. "/resume"
	Desc       string // short description for the dropdown
	Scope      string // custom command scope, e.g. "project" or "global"; empty for built-ins
	Workflow   bool
	EnterGuard bool // Enter preserves free-text input instead of accepting this row.
}

// CustomCommand is the exported DTO used to inject custom slash commands into
// the TUI for autocomplete display only. The expansion is handled by the agent.
type CustomCommand struct {
	Cmd   string // must start with "/"
	Desc  string // short description shown in the dropdown; may be empty
	Scope string // command scope shown on its own row; may be empty
}

// slashCommands is the list of available slash commands (alphabetical by Cmd).
var slashCommands = []slashCommand{
	{Cmd: historyCommand, Desc: "search saved inputs"},
	{Cmd: historyClearCommand, Desc: "clear saved inputs from all projects"},
	{Cmd: "/compact", Desc: "compact old context"},
	{Cmd: "/export", Desc: "export session (Markdown/JSON)"},
	{Cmd: "/help", Desc: "show keyboard help"},
	{Cmd: mcpCommand, Desc: "manage MCP servers"},
	{Cmd: "/models", Desc: "switch current view pool"},
	{Cmd: "/new", Desc: "start a fresh session"},
	{Cmd: "/resume", Desc: "resume previous session"},
	{Cmd: "/role", Desc: "switch main agent role"},
	{Cmd: "/queue", Desc: "manage queued inputs"},
	{Cmd: "/rules", Desc: "manage permission rules"},
	{Cmd: agent.MemoryCommand, Desc: "view and manage project memory"},
	{Cmd: agent.MemoryOrganizeCommand, Desc: "organize all active memories (uses model)"},
	{Cmd: "/stats", Desc: "usage statistics"},
	{Cmd: "/steer", Desc: "start or guide a response; inspect or abandon an unknown operation"},
	{Cmd: contextCommand, Desc: "context composition, reduction and cache"},
	{Cmd: statusCommand, Desc: "runtime overview"},
	{Cmd: takeoverCommand, Desc: "take over an active local session"},
	{Cmd: "/rename", Desc: "set or clear session title"},
}

// slashCompletionLine formats a single completion row. Custom command scope stays
// inline so each command consumes exactly one menu row.
func slashCompletionLine(c slashCommand) string {
	if c.Scope == "" {
		return fmt.Sprintf("%s  %s", c.Cmd, c.Desc)
	}
	return fmt.Sprintf("%s  [%s] %s", c.Cmd, c.Scope, c.Desc)
}

// mcpArgRows are the parameter-level completion rows for /mcp. They mirror the
// subcommands the agent's /mcp handler accepts: status, enable/disable with
// their "all" argument, and the auth actions. Server names and --agent
// definitions are free text and are never listed.
var mcpArgRows = []slashCommand{
	{Cmd: mcpCommand + " status", Desc: "print server status"},
	{Cmd: mcpCommand + " enable", Desc: "enable a server by name"},
	{Cmd: mcpCommand + " enable all", Desc: "enable all available manual servers", EnterGuard: true},
	{Cmd: mcpCommand + " disable", Desc: "disable a server by name"},
	{Cmd: mcpCommand + " disable all", Desc: "disable all manual servers", EnterGuard: true},
	{Cmd: mcpCommand + " login", Desc: "start OAuth login for a server"},
	{Cmd: mcpCommand + " reauth", Desc: "reauthorize a server"},
	{Cmd: mcpCommand + " logout", Desc: "log out of a server"},
	{Cmd: mcpCommand + " reconnect", Desc: "reconnect a server"},
	{Cmd: mcpCommand + " cancel", Desc: "cancel a running auth operation"},
}

// appendMCPArgRows appends the /mcp parameter rows once the input commits to
// the /mcp command space ("/mcp" exactly or "/mcp ..."). Rows go through the
// regular prefix filter, so a typed argument prefix narrows them and an
// unmatched argument drops them all. Callers append them after the built-in
// command rows and before the custom rows, so the bare "/mcp" row stays the
// first match and the default highlight: Enter on it opens the MCP selector
// instead of running a subcommand.
func appendMCPArgRows(out []slashCommand, prefix string) []slashCommand {
	if prefix != mcpCommand && !strings.HasPrefix(prefix, mcpCommand+" ") {
		return out
	}
	for _, row := range mcpArgRows {
		if strings.HasPrefix(row.Cmd, prefix) {
			// Only suggest "all" after the user starts typing its prefix.
			if row.EnterGuard && len(prefix) <= strings.LastIndexByte(row.Cmd, ' ')+1 {
				continue
			}
			out = append(out, row)
		}
	}
	return out
}

// getSlashCompletions returns slash commands that match the current input.
// input should start with "/"; the part after "/" is used as prefix filter.
// It merges built-in commands with any custom commands on the model.
func (m *Model) getSlashCompletions(input string) []slashCommand {
	if input == "" || input[0] != '/' {
		return nil
	}
	prefix := strings.ToLower(input)
	var out []slashCommand
	if m.workflowCompletionAvailable() {
		if workflowInput(input) {
			return m.workflowChoices(prefix)
		}
		if strings.HasPrefix(workflowCommand, prefix) {
			out = append(out, slashCommand{Cmd: workflowCommand, Desc: "select a saved workflow", Workflow: true})
		}
	}
	loopCommands := []slashCommand{}
	if m.focusedAgentID == "" && strings.HasPrefix("/loop", prefix) && (m.agent == nil || m.agent.CanUseLoopMode()) {
		if m.agent == nil || m.agent.CurrentLoopState() == "" {
			loopCommands = append(loopCommands, slashCommand{Cmd: "/loop on", Desc: "enable loop mode"})
		} else {
			loopCommands = append(loopCommands, slashCommand{Cmd: "/loop off", Desc: "disable loop mode"})
		}
	}
	out = append(out, loopCommands...)
	yoloCommands := []slashCommand{}
	if m.focusedAgentID == "" && strings.HasPrefix("/yolo", prefix) {
		if m.yoloEnabled() {
			yoloCommands = append(yoloCommands, slashCommand{Cmd: "/yolo off", Desc: "disable YOLO mode"})
		} else {
			yoloCommands = append(yoloCommands, slashCommand{Cmd: "/yolo on", Desc: "enable YOLO mode: release in-scope confirmations and call-level permission limits"})
		}
	}
	out = append(out, yoloCommands...)
	tierCommands := []slashCommand{}
	for _, tier := range m.supportedServiceTiers() {
		cmd := "/tier " + string(tier)
		if strings.HasPrefix(cmd, prefix) {
			tierCommands = append(tierCommands, slashCommand{Cmd: cmd, Desc: "switch to " + string(tier) + " tier"})
		}
	}
	out = append(out, tierCommands...)
	for _, c := range slashCommands {
		if strings.HasPrefix(strings.ToLower(c.Cmd), prefix) {
			out = append(out, c)
		}
	}
	out = appendMCPArgRows(out, prefix)
	for _, c := range m.customCommands {
		if c.Cmd == historyCommand || strings.HasPrefix(c.Cmd, historyCommand+" ") {
			continue
		}
		if c.Cmd == workflowCommand && m.workflowCompletionAvailable() {
			continue
		}
		if strings.HasPrefix(strings.ToLower(c.Cmd), prefix) {
			out = append(out, c)
		}
	}
	return out
}

// slashCompletionOverlay returns the dropdown text to draw and the number of
// rows it occupies, or "" with zero rows when there is nothing to draw. The
// renderer and bottomLeftOverlayDrawn both go through it, so the condition the
// predicate reports can never drift from the condition the renderer draws
// under: a dropdown taller than the main area is not drawn, and reporting it as
// drawn would cost a needless full repaint on dismissal.
func (m *Model) slashCompletionOverlay() (text string, rows int) {
	drop := m.renderSlashCompletionDropdown(m.input.DisplayValue())
	if drop == "" {
		return "", 0
	}
	return drop, strings.Count(drop, "\n") + 1
}

// renderSlashCompletionDropdown returns a small dropdown list when input starts
// with "/" and there are matching commands. Empty string otherwise.
func (m *Model) renderSlashCompletionDropdown(value string) string {
	matches := m.getSlashCompletions(value)
	if len(matches) == 0 {
		return ""
	}
	if _, accepted := acceptedWorkflowChoice(value, matches); accepted {
		return ""
	}
	maxVisible := min(8, len(matches))

	sel := clampSlashCompleteSelected(m.slashCompleteSelected, len(matches))
	start := 0
	if maxVisible > 0 && sel >= maxVisible {
		start = sel - maxVisible + 1
	}
	end := min(len(matches), start+maxVisible)
	if m.slashCache.text != "" &&
		m.slashCache.width == m.width &&
		m.slashCache.theme == m.theme.Name &&
		m.slashCache.value == value &&
		m.slashCache.sel == sel {
		return m.slashCache.text
	}

	help := hintLine(hint("Tab/Enter", "complete"), hint("↑/↓", "select"), hint("Esc", "close"))
	if m.workflowCompletionAvailable() && workflowInput(value) {
		help = hintLine(hint("Enter", "run"), hint("Tab", "complete"), hint("↑/↓", "select"), hint("Esc", "close"))
	} else if matches[sel].EnterGuard {
		help = hintLine(hint("Tab", "complete"), hint("Enter", "submit input"), hint("Esc", "close"))
	}

	// Calculate dynamic width based on content
	contentWidth := ansi.StringWidth(help)
	for i := start; i < end; i++ {
		c := matches[i]
		w := runewidth.StringWidth(fmt.Sprintf(" ▸ %s", slashCompletionLine(c)))
		if w > contentWidth {
			contentWidth = w
		}
	}

	// Limit width but keep it reasonable
	maxWidth := min(80, m.width-10)
	if contentWidth > maxWidth {
		contentWidth = maxWidth
	}
	if contentWidth < 30 {
		contentWidth = 30
	}

	lines := make([]string, 0, maxVisible+3)
	lines = append(lines, wrapHintLines(help, contentWidth)...)
	lines = append(lines, "")

	for i := start; i < end; i++ {
		c := matches[i]
		line := slashCompletionLine(c)
		lineLimit := contentWidth
		if i == sel {
			lineLimit -= runewidth.StringWidth(" ▸ ")
		} else {
			lineLimit -= runewidth.StringWidth("   ")
		}
		if lineLimit < 1 {
			lineLimit = 1
		}
		if runewidth.StringWidth(line) > lineLimit {
			line = runewidth.Truncate(line, lineLimit, "…")
		}

		if i == sel {
			styledLine := currentStyles.SelectedStyle.Width(contentWidth).Render(" ▸ " + line)
			lines = append(lines, styledLine)
		} else {
			lines = append(lines, "   "+line)
		}
	}

	frameWidth := currentStyles.DirectoryBorderStyle.GetHorizontalPadding() + currentStyles.DirectoryBorderStyle.GetHorizontalBorderSize()
	body := strings.Join(lines, "\n")
	body = preserveDialogBackground(body)
	out := currentStyles.DirectoryBorderStyle.Width(contentWidth + frameWidth).Render(body)
	m.slashCache = slashRenderCache{
		width:  m.width,
		theme:  m.theme.Name,
		value:  value,
		sel:    sel,
		choice: matches[sel],
		text:   out,
	}
	return out
}

// SetCustomCommands registers extra slash commands for autocomplete display.
// Expansion of these commands is handled entirely by the agent, not the TUI.
func (m *Model) SetCustomCommands(cmds []CustomCommand) {
	m.slashCache = slashRenderCache{}
	m.customCommands = make([]slashCommand, 0, len(cmds))
	for _, c := range cmds {
		cmd := c.Cmd
		if !strings.HasPrefix(cmd, "/") {
			cmd = "/" + cmd
		}
		m.customCommands = append(m.customCommands, slashCommand{Cmd: cmd, Desc: c.Desc, Scope: c.Scope})
	}
	sort.Slice(m.customCommands, func(i, j int) bool {
		return m.customCommands[i].Cmd < m.customCommands[j].Cmd
	})
}
