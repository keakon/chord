package tui

import (
	"fmt"
	"strings"

	"github.com/keakon/lipgloss/v2"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/tui/modelref"
)

func formatTokens(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func formatPercent(p float64) string {
	return fmt.Sprintf("%.0f%%", p*100)
}

func formatCost(cost float64) string {
	if cost == 0 {
		return "$0.00"
	}
	if cost < 0.01 {
		return fmt.Sprintf("$%.4f", cost)
	}
	return fmt.Sprintf("$%.2f", cost)
}

func (m *Model) appendStatusBarModelPills(pills []string, snap statusBarAgentSnapshot, effectiveWidth, leftWidth int) []string {
	if snap.backend != "" {
		// An external backend owns its model, provider, tier, and usage; Chord
		// has no reading to show, and "unknown" would describe the wrong thing.
		return pills
	}
	modelRef := snap.modelRef

	const modelPillPrefixRunes = 2
	modelSlotMax := max(effectiveWidth-leftWidth-modelPillPrefixRunes-1, 8)

	var modelPill string
	if m.cachedModelPillRef == modelRef &&
		m.cachedModelPillEffW == effectiveWidth && m.cachedModelPillLeftW == leftWidth {
		modelPill = m.cachedModelPill
	} else {
		modelStr := "unknown"
		if modelRef != "" {
			modelStr = modelref.TruncateRunningModelRef(modelRef, modelSlotMax)
		}
		modelPill = currentStyles.PillStyle.Render("◇ " + modelStr)
		m.cachedModelPillRef = modelRef
		m.cachedModelPillEffW = effectiveWidth
		m.cachedModelPillLeftW = leftWidth
		m.cachedModelPill = modelPill
	}
	pills = append(pills, modelPill)
	tier := snap.effectiveTier
	if tier != config.ServiceTierStandard {
		pills = append(pills, currentStyles.StatusHintStyle.Render("TIER "+string(tier)))
	}

	if snap.proxyInUse {
		pills = append(pills, currentStyles.PillStyle.Render("↗"))
	}

	usage := snap.tokenUsage
	fullInputTokens := usage.InputTokens + usage.CacheWriteTokens
	if fullInputTokens != 0 || usage.OutputTokens != 0 {
		tokenParts := make([]string, 0, 2)
		if fullInputTokens != 0 {
			tokenParts = append(tokenParts, "↑ "+formatTokens(fullInputTokens))
		}
		if usage.OutputTokens != 0 {
			tokenParts = append(tokenParts, "↓ "+formatTokens(usage.OutputTokens))
		}
		pills = append(pills, currentStyles.PillStyle.Render(strings.Join(tokenParts, "  ")))
	}
	if snap.cost != 0 {
		pills = append(pills, currentStyles.PillStyle.Render(formatCost(snap.cost)))
	}

	ctxStr := formatContextPillState(snap.contextCurrent, snap.contextLimit, snap.contextApproximate)
	if ctxStr != "" {
		pills = append(pills, renderContextPill(ctxStr, snap.contextCurrent, snap.contextLimit, snap.contextReminder, snap.contextThreshold))
	}
	return pills
}

func renderStatusBarViewingPill(label, color string) string {
	if strings.TrimSpace(color) == "" {
		return currentStyles.PillStyle.Render("◉ " + label)
	}
	return currentStyles.PillStyle.Foreground(lipgloss.Color(color)).Render("◉ " + label)
}

func formatContextPillState(current, limit int, approximate bool) string {
	if current == 0 {
		return ""
	}
	tok := formatTokens(current)
	if approximate {
		tok = "≈" + tok
	}
	if limit <= 0 {
		return "(" + tok + ")"
	}
	pct := int(float64(current) / float64(limit) * 100)
	return fmt.Sprintf("%d%% (%s)", pct, tok)
}

func renderContextPill(text string, current, limit int, reminder, threshold float64) string {
	if limit <= 0 {
		return currentStyles.PillStyle.Render(text)
	}
	pct := float64(current) / float64(limit)
	fg := currentStyles.Palette.InfoPanelSuccessFg
	switch contextUsageSeverityFor(pct, reminder, threshold) {
	case contextUsageCritical:
		fg = currentStyles.Palette.InfoPanelCriticalFg
	case contextUsageWarning:
		fg = currentStyles.Palette.InfoPanelWarningFg
	}
	return currentStyles.PillStyle.Foreground(lipgloss.Color(fg)).Render(text)
}
