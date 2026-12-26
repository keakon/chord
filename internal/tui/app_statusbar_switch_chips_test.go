package tui

import (
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

// Status bar switches (LOOP / YOLO / MEMORY / PERSIST-FAIL) render as chips:
// a themed fill plus one space of padding groups each switch into one token,
// and they are the only status bar elements that carry a background.
// Backgrounds may arrive as ANSI 256 indices (48;5;N) or truecolor (48;2;r;g;b).
var statusBarChipBackgroundPattern = regexp.MustCompile(`48;(?:5;([0-9]+)|2;([0-9]+);([0-9]+);([0-9]+))`)

type statusBarChipSpec struct {
	padded string // plain chip text after padding is applied
	style  string // exact styled segment the status bar must embed
	bg     string // theme color spec expected behind the chip
}

func statusBarChipBackgrounds(s string) map[string]bool {
	got := map[string]bool{}
	for _, match := range statusBarChipBackgroundPattern.FindAllStringSubmatch(s, -1) {
		if match[1] != "" {
			got[match[1]] = true
			continue
		}
		r, _ := strconv.Atoi(match[2])
		g, _ := strconv.Atoi(match[3])
		b, _ := strconv.Atoi(match[4])
		got[fmt.Sprintf("#%02x%02x%02x", r, g, b)] = true
	}
	return got
}

func assertStatusBarSwitchChips(t *testing.T, out string, chips ...statusBarChipSpec) {
	t.Helper()
	plain := terminaltext.StripANSI(out)
	wantBgs := map[string]bool{}
	for _, chip := range chips {
		if !strings.Contains(plain, chip.padded) {
			t.Fatalf("status bar plain text %q does not contain padded chip %q", plain, chip.padded)
		}
		if !strings.Contains(out, chip.style) {
			t.Fatalf("status bar does not contain styled chip %q; got %q", chip.style, out)
		}
		wantBgs[chip.bg] = true
	}
	gotBgs := statusBarChipBackgrounds(out)
	if !maps.Equal(gotBgs, wantBgs) {
		t.Fatalf("status bar background colors = %v, want exactly the chip surfaces %v; got %q", gotBgs, wantBgs, out)
	}
}

func TestStatusBarSwitchChipsCarryGroupingSurface(t *testing.T) {
	t.Run("enabled switches", func(t *testing.T) {
		backend := &sessionControlAgent{
			loopState:         agent.LoopStateExecuting,
			loopIteration:     2,
			loopMaxIterations: 5,
			yoloEnabled:       true,
			memoryEnabled:     true,
		}
		m := NewModelWithSize(backend, 180, 24)

		assertStatusBarSwitchChips(t, m.renderStatusBar(),
			statusBarChipSpec{
				padded: " LOOP 2/5 ",
				style:  currentStyles.StatusChipStyle.Render("LOOP 2/5"),
				bg:     currentStyles.Palette.StatusBg,
			},
			statusBarChipSpec{
				padded: " YOLO ",
				style:  currentStyles.StatusChipWarnStyle.Render("YOLO"),
				bg:     currentStyles.Palette.InfoPanelDiagWarnFg,
			},
			statusBarChipSpec{
				padded: " MEMORY ",
				style:  currentStyles.StatusChipStyle.Render("MEMORY"),
				bg:     currentStyles.Palette.StatusBg,
			},
		)
	})

	t.Run("degraded switches", func(t *testing.T) {
		backend := &sessionControlAgent{
			yoloEnabled:    true,
			memoryDegraded: true,
		}
		m := NewModelWithSize(backend, 180, 24)
		m.persistenceDegraded = true

		assertStatusBarSwitchChips(t, m.renderStatusBar(),
			statusBarChipSpec{
				padded: " YOLO ",
				style:  currentStyles.StatusChipWarnStyle.Render("YOLO"),
				bg:     currentStyles.Palette.InfoPanelDiagWarnFg,
			},
			statusBarChipSpec{
				padded: " MEMORY-FAIL ",
				style:  currentStyles.StatusChipErrorStyle.Render("MEMORY-FAIL"),
				bg:     currentStyles.Palette.ErrorFg,
			},
			statusBarChipSpec{
				padded: " PERSIST-FAIL ",
				style:  currentStyles.StatusChipErrorStyle.Render("PERSIST-FAIL"),
				bg:     currentStyles.Palette.ErrorFg,
			},
		)
	})
}
