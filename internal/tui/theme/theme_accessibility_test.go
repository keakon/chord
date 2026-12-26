package theme

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

// The built-in palette uses 24-bit hex colors. This checks nominal text
// contrast; terminals detected below truecolor receive downsampled indices
// that terminal themes may remap.
func themeColorLuminance(t *testing.T, color string) float64 {
	t.Helper()
	r, g, b := parseThemeHex(t, color)
	weights := [3]float64{.2126, .7152, .0722}
	luminance := 0.0
	for i, v := range [3]int{r, g, b} {
		c := float64(v) / 255
		if c <= .04045 {
			c /= 12.92
		} else {
			c = math.Pow((c+.055)/1.055, 2.4)
		}
		luminance += c * weights[i]
	}
	return luminance
}

// parseThemeHex parses a "#rrggbb" palette entry into 8-bit channels.
func parseThemeHex(t *testing.T, color string) (r, g, b int) {
	t.Helper()
	hex, ok := strings.CutPrefix(color, "#")
	if !ok || len(hex) != 6 {
		t.Fatalf("expected #rrggbb palette entry, got %q", color)
	}
	channels := [3]int{}
	for i := range channels {
		v, err := strconv.ParseUint(hex[i*2:i*2+2], 16, 8)
		if err != nil {
			t.Fatalf("invalid hex palette entry %q: %v", color, err)
		}
		channels[i] = int(v)
	}
	return channels[0], channels[1], channels[2]
}

func TestDefaultThemeReadableTextContrast(t *testing.T) {
	theme := Default()
	for _, pair := range []struct{ name, fg, bg string }{
		{"tool error", theme.ErrorFg, theme.ToolCallBg},
		{"file name", theme.SelectedFg, theme.ToolCallBg},
		{"error body", theme.ErrorCardFg, theme.ErrorCardBg},
		{"dialog deny", theme.DialogDangerFg, theme.DialogBg},
		{"key hint", theme.ConfirmToolFg, theme.DialogBg},
		{"primary action", theme.DialogPrimaryFg, theme.DialogBg},
		{"danger action", theme.DialogDangerFg, theme.DialogBg},
		{"agent focus marker", theme.SidebarFocusedFg, theme.InfoPanelBg},
		{"assistant badge", theme.LabelBadgeFg, theme.AssistantLabelBg},
		{"thinking body", theme.ThinkingCardFg, theme.ThinkingCardBg},
	} {
		fg, bg := themeColorLuminance(t, pair.fg), themeColorLuminance(t, pair.bg)
		contrast := (max(fg, bg) + .05) / (min(fg, bg) + .05)
		if contrast < 4.5 {
			t.Errorf("%s contrast=%.2f, want at least 4.5", pair.name, contrast)
		}
	}
}
