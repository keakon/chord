package tui

import (
	"encoding/json"
	"image"
	"slices"
	"strings"

	"github.com/keakon/bubbles/v2/textarea"
	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/permission/rulesuggest"
	"github.com/keakon/chord/internal/tools"
)

const (
	confirmDialogMaxWidth = 90
	confirmDialogMaxRatio = 0.8
	confirmEditMinHeight  = 1
	confirmEditMaxHeight  = 10
)

type confirmRuleIntentResolver interface {
	ResolveConfirmWithRuleIntent(action, finalArgsJSON, editSummary, denyReason, requestID string, ruleIntent *agent.ConfirmRuleIntent)
}

// isConfirmGenericShortcut reports whether the key is a confirm-dialog action
// shortcut (A/D/E/M). Done dialogs intentionally omit some of these, so they
// are swallowed there instead of falling through to the generic switch.
func isConfirmGenericShortcut(key string) bool {
	switch key {
	case "a", "A", "d", "D", "e", "E", "m", "M":
		return true
	}
	return false
}

func isPlainKey(msg tea.KeyMsg, code rune) bool {
	key := msg.Key()
	return key.Code == code && key.Mod == 0
}

func (m *Model) confirmDialogArea() image.Rectangle {
	return image.Rect(0, 0, m.width, min(m.height, max(6, confirmDialogMaxHeight(m.height)+2)))
}

func confirmDialogWidth(totalWidth int) int {
	maxWidth := max(min(totalWidth-6, confirmDialogMaxWidth), 40)
	return min(maxWidth, max(totalWidth-1, 1))
}

func confirmDialogInnerWidth(totalWidth int) int {
	innerWidth := max(confirmDialogWidth(totalWidth)-currentStyles.DirectoryBorderStyle.GetHorizontalPadding()-currentStyles.DirectoryBorderStyle.GetHorizontalBorderSize(), 1)
	return innerWidth
}

func confirmDialogMaxHeight(totalHeight int) int {
	if totalHeight <= 0 {
		return 0
	}
	maxHeight := totalHeight - 4
	ratioHeight := int(float64(totalHeight) * confirmDialogMaxRatio)
	if ratioHeight > 0 && maxHeight > ratioHeight {
		maxHeight = ratioHeight
	}
	if maxHeight < 1 {
		maxHeight = 1
	}
	return maxHeight
}

func confirmEditHeight(totalHeight int) int {
	height := min(max(totalHeight/3, confirmEditMinHeight), confirmEditMaxHeight)
	return height
}

func newConfirmTextarea(width, height int, value string) textarea.Model {
	return newDialogTextarea(confirmDialogInnerWidth(width), confirmEditMinHeight, confirmEditHeight(height), value)
}

func (m *Model) activeConfirmTextarea() (*textarea.Model, string, bool) {
	if m.confirm.editing {
		return &m.confirm.editInput, "Command", true
	}
	if m.confirm.denyingWithReason {
		return &m.confirm.denyReasonInput, "Reason", true
	}
	return nil, "", false
}

func doneConfirmReportContent(req *ConfirmRequest) string {
	if req == nil {
		return ""
	}
	summary := buildConfirmSummary(req.ToolName, req.ArgsJSON, req.NeedsApproval, req.AlreadyAllowed, req.DoneReport)
	if strings.TrimSpace(summary.DoneReport) != "" {
		return summary.DoneReport
	}
	if parsed, err := tools.ParseDoneArgs(json.RawMessage(req.ArgsJSON)); err == nil && strings.TrimSpace(parsed.Report) != "" {
		return strings.TrimSpace(parsed.Report)
	}
	return req.DoneReport
}

// handleConfirmKey processes key events while in ModeConfirm.
func (m *Model) handleConfirmKey(msg tea.KeyMsg) tea.Cmd {
	if m.confirm.editing {
		return m.handleConfirmEditKey(msg)
	}
	if m.confirm.pickingRule && m.confirm.editingRulePattern {
		return m.handleConfirmRulePatternEditKey(msg)
	}
	if m.confirm.pickingRule {
		return m.handleConfirmRulePickerKey(msg)
	}
	if m.confirm.denyingWithReason {
		return m.handleConfirmDenyReasonKey(msg)
	}

	if m.confirm.scroll.handleKey(msg) {
		return nil
	}

	if m.confirm.request != nil && toolNameKey(m.confirm.request.ToolName) == tools.NameDone {
		if msg.String() == "v" || msg.String() == "V" {
			return m.handleConfirmAction(confirmDialogView)
		}
		if m.confirm.request.ForceDenyReason {
			if msg.Key().Code == tea.KeyEscape || msg.String() == "r" || msg.String() == "R" {
				return m.handleConfirmAction(confirmDialogDenyReason)
			}
			// Force-deny Done dialog only exposes V/R/esc; swallow generic
			// shortcuts (A/D/E/M) so the handler stays consistent with the
			// rendered options. Other keys (e.g. scroll) fall through below.
			if isConfirmGenericShortcut(msg.String()) {
				return nil
			}
		} else {
			switch {
			case isPlainKey(msg, tea.KeyEnter) || msg.String() == "a" || msg.String() == "A":
				return m.handleConfirmAction(confirmDialogAllow)
			case msg.Key().Code == tea.KeyEscape || msg.String() == "r" || msg.String() == "R":
				return m.handleConfirmAction(confirmDialogDenyReason)
			}
			// Done dialog only exposes A/V/R/esc; swallow generic shortcuts
			// (D/E/M) so the handler stays consistent with the rendered
			// options. Other keys (e.g. scroll) fall through below.
			if isConfirmGenericShortcut(msg.String()) {
				return nil
			}
		}
	}

	switch {
	case keyMatches(msg.String(), m.keyMap.ScrollDown):
		m.confirm.scroll.move(1)
		return nil
	case keyMatches(msg.String(), m.keyMap.ScrollUp):
		m.confirm.scroll.move(-1)
		return nil
	case keyMatches(msg.String(), m.keyMap.ScrollToBottom):
		m.confirm.scroll.move(m.confirm.scroll.total)
		return nil
	}

	switch {
	case isPlainKey(msg, tea.KeyEnter) || msg.String() == "a" || msg.String() == "A":
		return m.handleConfirmAction(confirmDialogAllow)

	case msg.String() == "d" || msg.String() == "D":
		return m.handleConfirmAction(confirmDialogDeny)

	case msg.String() == "r" || msg.String() == "R":
		return m.handleConfirmAction(confirmDialogDenyReason)

	case msg.String() == "e" || msg.String() == "E":
		return m.handleConfirmAction(confirmDialogEdit)

	case msg.String() == "m" || msg.String() == "M":
		return m.handleConfirmAction(confirmDialogAddRule)

	case msg.Key().Code == tea.KeyEscape:
		return m.handleConfirmAction(confirmDialogDeny)
	}

	return nil
}

// enterRulePicker initializes the rule picker sub-mode.
func (m *Model) enterRulePicker() {
	if m.confirm.request == nil {
		return
	}
	req := m.confirm.request
	candidates := rulesuggest.Suggest(req.ToolName, req.ArgsJSON, req.NeedsApproval, req.NeedsApprovalRules, req.PathScope)
	if len(candidates) == 0 {
		return
	}

	// Pre-select every default candidate so a command blocked by multiple
	// matched ask rules pre-checks all of them, not just the first. The cursor
	// starts on the first default. When no candidate is a default, pre-select
	// nothing and leave the cursor on the first row.
	cursorIdx := 0
	selected := make(map[int]struct{})
	for i, c := range candidates {
		if c.Default {
			if len(selected) == 0 {
				cursorIdx = i
			}
			selected[i] = struct{}{}
		}
	}

	m.confirm.pickingRule = true
	m.confirm.ruleScroll = dialogScrollState{}
	m.confirm.ruleFollowCursor = true
	m.confirm.candidates = candidates
	m.confirm.patternIdx = cursorIdx
	m.confirm.selectedPatterns = selected
	m.confirm.scopeIdx = 0
	m.confirm.scopes = []permission.RuleScope{
		permission.ScopeSession,
		permission.ScopeProject,
		permission.ScopeUserGlobal,
	}
}

// handleConfirmRulePickerKey processes key events in the rule picker sub-mode.
func (m *Model) handleConfirmRulePickerKey(msg tea.KeyMsg) tea.Cmd {
	if m.confirm.ruleScroll.handleKey(msg) {
		m.confirm.ruleFollowCursor = false
		return nil
	}
	if msg.Key().Code == tea.KeySpace {
		if len(m.confirm.candidates) == 0 {
			return nil
		}
		if m.confirm.selectedPatterns == nil {
			m.confirm.selectedPatterns = make(map[int]struct{})
		}
		if _, ok := m.confirm.selectedPatterns[m.confirm.patternIdx]; ok {
			delete(m.confirm.selectedPatterns, m.confirm.patternIdx)
		} else {
			m.confirm.selectedPatterns[m.confirm.patternIdx] = struct{}{}
		}
		m.confirm.renderCacheText = ""
		m.recalcViewportSize()
		return nil
	}

	switch {
	case msg.Key().Code == tea.KeyUp || msg.String() == "k":
		m.confirm.ruleFollowCursor = true
		if m.confirm.patternIdx > 0 {
			m.confirm.patternIdx--
			m.confirm.renderCacheText = ""
			m.recalcViewportSize()
		}
		return nil

	case msg.Key().Code == tea.KeyDown || msg.String() == "j":
		m.confirm.ruleFollowCursor = true
		if m.confirm.patternIdx < len(m.confirm.candidates)-1 {
			m.confirm.patternIdx++
			m.confirm.renderCacheText = ""
			m.recalcViewportSize()
		}
		return nil

	case msg.Key().Code == tea.KeyTab:
		// Cycle scope
		m.confirm.scopeIdx = (m.confirm.scopeIdx + 1) % len(m.confirm.scopes)
		m.confirm.renderCacheText = ""
		m.recalcViewportSize()
		return nil

	case isPlainKey(msg, tea.KeyEnter):
		// Submit: allow + add rule
		if len(m.confirm.candidates) == 0 || len(m.confirm.scopes) == 0 {
			m.clearProgramStatusResult()
			return m.resolveConfirm(ConfirmResult{Action: ConfirmAllow})
		}
		rules := m.confirmSelectedRules()
		if len(rules) == 0 {
			m.confirm.editError = "Pattern is required."
			m.recalcViewportSize()
			return nil
		}
		scope := m.confirm.scopes[m.confirm.scopeIdx]
		m.clearProgramStatusResult()
		return m.resolveConfirm(ConfirmResult{
			Action: ConfirmAllow,
			RuleIntent: &ConfirmRuleIntent{
				Rules: rules,
				Scope: scope,
			},
		})

	case msg.String() == "e" || msg.String() == "E":
		if len(m.confirm.candidates) == 0 {
			return nil
		}
		m.confirm.editingRulePattern = true
		m.confirm.editError = ""
		m.confirm.rulePatternInput = newConfirmTextarea(m.width, m.height, m.confirm.candidates[m.confirm.patternIdx].Pattern)
		m.recalcViewportSize()
		return textareaBlinkCmd()

	case msg.Key().Code == tea.KeyEscape:
		// Back to main confirm dialog
		m.confirm.pickingRule = false
		m.confirm.candidates = nil
		m.confirm.selectedPatterns = nil
		m.confirm.renderCacheText = ""
		m.recalcViewportSize()
		return nil
	}
	return nil
}

func (m *Model) confirmSelectedRules() []ConfirmRule {
	if len(m.confirm.candidates) == 0 {
		return nil
	}
	selected := m.confirm.selectedPatterns
	if len(selected) == 0 {
		selected = map[int]struct{}{m.confirm.patternIdx: {}}
	}
	rules := make([]ConfirmRule, 0, len(selected))
	seen := make(map[ConfirmRule]struct{}, len(selected))
	for i := range m.confirm.candidates {
		if _, ok := selected[i]; !ok {
			continue
		}
		rule := ConfirmRule{
			Tool:    strings.TrimSpace(m.confirm.candidates[i].Tool),
			Pattern: strings.TrimSpace(m.confirm.candidates[i].Pattern),
		}
		if rule.Pattern == "" {
			continue
		}
		if _, ok := seen[rule]; ok {
			continue
		}
		seen[rule] = struct{}{}
		rules = append(rules, rule)
	}
	return rules
}

func (m *Model) handleConfirmRulePatternEditKey(msg tea.KeyMsg) tea.Cmd {
	switch {
	case isPlainKey(msg, tea.KeyEnter):
		pattern := strings.TrimSpace(m.confirm.rulePatternInput.Value())
		if pattern == "" {
			m.confirm.editError = "Pattern is required."
			m.recalcViewportSize()
			return nil
		}
		if len(m.confirm.candidates) == 0 {
			m.confirm.candidates = []rulesuggest.Candidate{{Pattern: pattern, Summary: "custom pattern", Default: true}}
			m.confirm.patternIdx = 0
		} else {
			m.confirm.candidates[m.confirm.patternIdx].Pattern = pattern
			m.confirm.candidates[m.confirm.patternIdx].Summary = "custom pattern"
			m.confirm.candidates[m.confirm.patternIdx].Broad = pattern == "*"
		}
		if m.confirm.selectedPatterns == nil {
			m.confirm.selectedPatterns = make(map[int]struct{})
		}
		m.confirm.selectedPatterns[m.confirm.patternIdx] = struct{}{}
		m.confirm.editingRulePattern = false
		m.confirm.rulePatternInput.Blur()
		m.confirm.editError = ""
		m.recalcViewportSize()
		return nil
	case msg.Key().Code == tea.KeyEscape:
		m.confirm.editingRulePattern = false
		m.confirm.rulePatternInput.Blur()
		m.confirm.editError = ""
		m.recalcViewportSize()
		return nil
	default:
		if m.confirm.editError != "" {
			m.confirm.editError = ""
		}
		var cmd tea.Cmd
		m.confirm.rulePatternInput, cmd = m.confirm.rulePatternInput.Update(msg)
		return cmd
	}
}

// handleConfirmDenyReasonKey processes key events in the deny-reason sub-mode.
func (m *Model) handleConfirmDenyReasonKey(msg tea.KeyMsg) tea.Cmd {
	switch {
	case isPlainKey(msg, tea.KeyEnter):
		reason := normalizeConfirmDenyReason(m.confirm.denyReasonInput.Value())
		if m.confirm.request != nil && toolNameKey(m.confirm.request.ToolName) == tools.NameDone && reason == "" {
			m.confirm.editError = "Done rejection requires a reason."
			m.recalcViewportSize()
			return nil
		}
		m.clearProgramStatusResult()
		return m.resolveConfirm(ConfirmResult{
			Action:     ConfirmDeny,
			DenyReason: reason,
		})

	case msg.Key().Code == tea.KeyEscape:
		if m.confirm.request != nil && m.confirm.request.ForceDenyReason {
			return nil
		}
		// Back to main confirm dialog.
		m.confirm.denyingWithReason = false
		m.confirm.denyReasonInput.Blur()
		m.confirm.renderCacheText = ""
		m.recalcViewportSize()
		return nil

	default:
		if m.confirm.editError != "" {
			m.confirm.editError = ""
		}
		var cmd tea.Cmd
		m.confirm.denyReasonInput, cmd = m.confirm.denyReasonInput.Update(msg)
		return cmd
	}
}

func normalizeConfirmDenyReason(reason string) string {
	return strings.TrimSpace(reason)
}

// handleConfirmEditKey processes key events in the confirm-edit sub-mode.
func (m *Model) handleConfirmEditKey(msg tea.KeyMsg) tea.Cmd {
	switch {
	case isPlainKey(msg, tea.KeyEnter):
		edited := m.confirm.editInput.Value()
		if !json.Valid([]byte(edited)) {
			m.confirm.editError = "Arguments must be valid JSON before submission."
			m.recalcViewportSize()
			return nil
		}
		m.clearProgramStatusResult()
		return m.resolveConfirm(ConfirmResult{
			Action:        ConfirmAllow,
			FinalArgsJSON: edited,
		})

	case msg.Key().Code == tea.KeyEscape:
		// Leave edit sub-mode but stay in ModeConfirm.
		m.confirm.editing = false
		m.confirm.editError = ""
		m.confirm.editInput.Blur()
		m.recalcViewportSize()
		return nil

	default:
		if m.confirm.editError != "" {
			m.confirm.editError = ""
		}
		var cmd tea.Cmd
		m.confirm.editInput, cmd = m.confirm.editInput.Update(msg)
		return cmd
	}
}

// dismissResolvedConfirm removes queued requests and closes a dialog whose wait
// already ended on the agent side.
// It must not answer again: the broker has no waiter for that request id, and
// a resolve would run the rule-intent path for a request nobody is waiting on.
func (m *Model) dismissResolvedConfirm(requestID string) tea.Cmd {
	m.pendingDialogs = slices.DeleteFunc(m.pendingDialogs, func(d pendingDialog) bool {
		return d.confirm != nil && d.confirm.request.RequestID == requestID
	})
	if m.confirm.request == nil || m.confirm.requestID != requestID {
		return nil
	}
	if m.mode == ModeContentViewer && m.contentViewer.prevMode == ModeConfirm {
		// Drop the viewer state without restoring its mode so finishDialog
		// restores the mode the confirm was opened over.
		m.contentViewer = contentViewerState{}
	}
	prevMode := m.confirm.prevMode
	m.confirm = confirmState{}
	m.terminalTitleRequestSeen = false
	m.recalcViewportSize()
	cmds := []tea.Cmd{waitForConfirmRequest(m.confirmCh), m.syncTerminalTitleState()}
	if m.displayState == stateBackground {
		cmds = append(cmds, m.updateBackgroundIdleSweepState())
	}
	return m.finishDialog(prevMode, cmds...)
}

// resolveConfirm sends the result back via confirmResultCh or agent.ResolveConfirm
// for request-ID based interactions, clears the confirm state, restores the
// previous mode, and returns a tea.Cmd that re-subscribes to the confirm channel
// (and optionally re-focuses the input).
func (m *Model) resolveConfirm(result ConfirmResult) tea.Cmd {
	if m.confirm.request == nil {
		return nil
	}
	if strings.TrimSpace(result.FinalArgsJSON) == "" {
		result.FinalArgsJSON = m.confirm.request.ArgsJSON
	}

	var pendingToast string
	if result.RuleIntent != nil && m.confirm.request != nil {
		if m.confirm.requestID == "" {
			// In-process: /rules reads from agent overlay; track locally as a fallback.
			for _, rule := range result.RuleIntent.Rules {
				tool := strings.TrimSpace(rule.Tool)
				if tool == "" {
					tool = m.confirm.request.ToolName
				}
				m.addSessionRule(tool, rule.Pattern, result.RuleIntent.Scope)
			}
		} else {
			// Request-ID path: never mutate local /rules state (paths/undo must come from backend).
			if _, ok := m.agent.(confirmRuleIntentResolver); !ok {
				result.RuleIntent = nil
				pendingToast = "Backend does not support adding rules from confirm"
			}
		}
	}

	if m.confirm.requestID != "" {
		// Request-ID path: resolve through the agent API.
		actionStr := confirmActionToStr(result.Action)
		if result.RuleIntent != nil {
			intent := &agent.ConfirmRuleIntent{
				Rules: make([]agent.ConfirmRule, 0, len(result.RuleIntent.Rules)),
				Scope: int(result.RuleIntent.Scope),
			}
			for _, rule := range result.RuleIntent.Rules {
				intent.Rules = append(intent.Rules, agent.ConfirmRule{Tool: rule.Tool, Pattern: rule.Pattern})
			}
			if resolver, ok := m.agent.(confirmRuleIntentResolver); ok {
				resolver.ResolveConfirmWithRuleIntent(actionStr, result.FinalArgsJSON, result.EditSummary, result.DenyReason, m.confirm.requestID, intent)
			} else {
				m.agent.ResolveConfirm(actionStr, result.FinalArgsJSON, result.EditSummary, result.DenyReason, m.confirm.requestID)
			}
		} else {
			m.agent.ResolveConfirm(actionStr, result.FinalArgsJSON, result.EditSummary, result.DenyReason, m.confirm.requestID)
		}
	} else {
		// In-process: send result back to the blocking caller.
		select {
		case m.confirmResultCh <- result:
		default:
		}
	}

	prevMode := m.confirm.prevMode
	m.confirm = confirmState{}
	m.terminalTitleRequestSeen = false
	m.recalcViewportSize()
	titleCmd := m.syncTerminalTitleState()

	// Re-subscribe to the confirmation channel, then either present the next
	// queued dialog or restore the pre-dialog mode.
	cmds := []tea.Cmd{waitForConfirmRequest(m.confirmCh), titleCmd}
	if pendingToast != "" {
		cmds = append(cmds, m.enqueueToast(pendingToast, "warn"))
	}
	if m.displayState == stateBackground {
		cmds = append(cmds, m.updateBackgroundIdleSweepState())
	}
	return m.finishDialog(prevMode, cmds...)
}
