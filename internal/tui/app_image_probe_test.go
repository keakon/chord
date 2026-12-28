package tui

import (
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/keakon/bubbletea/v2"
	uv "github.com/keakon/ultraviolet"
	"github.com/keakon/x/ansi/kitty"

	"github.com/keakon/chord/internal/tui/imagecache"
)

const unknownTerminalTERM = "xterm-256color"

func newImageProtocolProbeTestModel(t *testing.T) *Model {
	t.Helper()
	oldCaps := currentImageCapabilities()
	m := NewModelWithSize(nil, 80, 24)
	t.Cleanup(func() {
		setCurrentTerminalImageCapabilities(oldCaps)
		if m.viewport != nil {
			_ = m.viewport.Close()
		}
	})
	return &m
}

func startedImageProtocolProbeTestModel(t *testing.T) *Model {
	t.Helper()
	m := newImageProtocolProbeTestModel(t)
	m.imageProbeEnv = map[string]string{"TERM": unknownTerminalTERM}
	m.imageProbe.enabled = true
	m.imageProbe.started = true
	return m
}

func kittyProbeReply(id int, payload string) uv.KittyGraphicsEvent {
	return uv.KittyGraphicsEvent{Options: kitty.Options{ID: id}, Payload: []byte(payload)}
}

func TestKittyImageProtocolProbeSequence(t *testing.T) {
	want := "\x1b_Gf=24,i=2147483647,s=1,v=1,a=q;AAAA\x1b\\\x1b[c"
	if got := kittyImageProtocolProbeSequence(); got != want {
		t.Fatalf("probe sequence = %q, want %q", got, want)
	}
}

func TestImageProtocolProbeStartsOnlyWhenEnabledAndEligible(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		env     map[string]string
		want    bool
	}{
		{name: "enabled unknown terminal", enabled: true, env: map[string]string{"TERM": unknownTerminalTERM}, want: true},
		{name: "not a terminal", env: map[string]string{"TERM": unknownTerminalTERM}},
		{name: "recognized terminal", enabled: true, env: map[string]string{"TERM": "xterm-kitty"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newImageProtocolProbeTestModel(t)
			m.imageProbe.enabled = tt.enabled
			m.imageProbeEnv = tt.env
			cmd := m.startImageProtocolProbe()
			if (cmd != nil) != tt.want || m.imageProbe.started != tt.want {
				t.Fatalf("probe started = %t (cmd %t), want %t", m.imageProbe.started, cmd != nil, tt.want)
			}
			if !tt.want {
				return
			}
			batch, ok := cmd().(tea.BatchMsg)
			if !ok || len(batch) != 2 {
				t.Fatalf("probe command = %T, want tea.BatchMsg with 2 commands", cmd())
			}
			rawMsg, ok := batch[0]().(tea.RawMsg)
			if !ok || rawMsg.Msg != kittyImageProtocolProbeSequence() {
				t.Fatalf("first probe command = %#v, want raw probe sequence", batch[0]())
			}
			if m.startImageProtocolProbe() != nil {
				t.Fatal("probe started twice")
			}
		})
	}
}

func TestImageProtocolProbeEligibility(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "unknown auto terminal", env: map[string]string{"TERM": unknownTerminalTERM}, want: true},
		{name: "explicit auto", env: map[string]string{"TERM": unknownTerminalTERM, "CHORD_IMAGE_BACKEND": "auto"}, want: true},
		{name: "kitty is already recognized", env: map[string]string{"TERM": "xterm-kitty"}},
		{name: "ghostty is already recognized", env: map[string]string{"TERM_PROGRAM": "ghostty"}},
		{name: "wezterm is already recognized", env: map[string]string{"TERM_PROGRAM": "WezTerm"}},
		{name: "iterm2 is already recognized", env: map[string]string{"TERM_PROGRAM": "iTerm.app"}},
		{name: "explicit none", env: map[string]string{"CHORD_IMAGE_BACKEND": "none"}},
		{name: "explicit kitty", env: map[string]string{"CHORD_IMAGE_BACKEND": "kitty"}},
		{name: "invalid backend override", env: map[string]string{"CHORD_IMAGE_BACKEND": "other"}},
		{name: "tmux", env: map[string]string{"TERM": unknownTerminalTERM, "TMUX": "/tmp/tmux"}},
		{name: "zellij", env: map[string]string{"TERM": unknownTerminalTERM, "ZELLIJ": "0"}},
		{name: "macOS Terminal prints the query", env: map[string]string{"TERM": unknownTerminalTERM, "TERM_PROGRAM": "Apple_Terminal"}},
		{name: "Linux console prints the query", env: map[string]string{"TERM": "linux"}},
		{name: "GNU screen takes the query as hardstatus", env: map[string]string{"TERM": unknownTerminalTERM, "STY": "1234.pts-0.host"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := imageProtocolProbeEligible(tt.env); got != tt.want {
				t.Fatalf("imageProtocolProbeEligible() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestImageProtocolProbeReplies(t *testing.T) {
	supported := TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, SupportsFullscreen: true, Reason: "kitty graphics query ok"}
	unsupported := TerminalImageCapabilities{Backend: ImageBackendNone, Reason: "kitty graphics query unanswered"}
	tests := []struct {
		name   string
		events []tea.Msg
		want   TerminalImageCapabilities
	}{
		{
			name:   "query OK before DA1",
			events: []tea.Msg{kittyProbeReply(kittyImageProbeID, "OK"), uv.PrimaryDeviceAttributesEvent{}},
			want:   supported,
		},
		{
			name:   "DA1 only",
			events: []tea.Msg{uv.PrimaryDeviceAttributesEvent{}},
			want:   unsupported,
		},
		{
			name: "error and wrong ID do not confirm",
			events: []tea.Msg{
				kittyProbeReply(kittyImageProbeID+1, "OK"),
				kittyProbeReply(kittyImageProbeID, "EINVAL: dimensions required"),
				uv.PrimaryDeviceAttributesEvent{},
			},
			want: unsupported,
		},
		{
			name:   "late reply after DA1 is ignored",
			events: []tea.Msg{uv.PrimaryDeviceAttributesEvent{}, kittyProbeReply(kittyImageProbeID, "OK"), uv.PrimaryDeviceAttributesEvent{}},
			want:   unsupported,
		},
		{
			name:   "timeout keeps an answered query",
			events: []tea.Msg{kittyProbeReply(kittyImageProbeID, "OK"), imageProtocolProbeTimeoutMsg{}},
			want:   TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, SupportsFullscreen: true, Reason: "kitty graphics query ok; DA1 timeout"},
		},
		{
			name:   "timeout without reply",
			events: []tea.Msg{imageProtocolProbeTimeoutMsg{}, kittyProbeReply(kittyImageProbeID, "OK")},
			want:   TerminalImageCapabilities{Backend: ImageBackendNone, Reason: "kitty graphics query unanswered; DA1 timeout"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := startedImageProtocolProbeTestModel(t)
			for _, event := range tt.events {
				m.Update(event)
			}
			if m.imageCaps != tt.want {
				t.Fatalf("capabilities = %+v, want %+v", m.imageCaps, tt.want)
			}
			if currentImageCapabilities() != tt.want {
				t.Fatalf("render capabilities = %+v, want %+v", currentImageCapabilities(), tt.want)
			}
		})
	}
}

// An unanswered query may have been printed by the terminal, so finishing the
// probe without a Kitty reply repaints the whole screen; a confirmed terminal
// skips the repaint.
func TestImageProtocolProbeRepaintsUnlessKittyAnswered(t *testing.T) {
	clearScreen := reflect.TypeOf(tea.ClearScreen())
	tests := []struct {
		name   string
		events []tea.Msg
		want   bool
	}{
		{name: "DA1 only", events: []tea.Msg{uv.PrimaryDeviceAttributesEvent{}}, want: true},
		{name: "timeout without reply", events: []tea.Msg{imageProtocolProbeTimeoutMsg{}}, want: true},
		{name: "query OK", events: []tea.Msg{kittyProbeReply(kittyImageProbeID, "OK"), uv.PrimaryDeviceAttributesEvent{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := startedImageProtocolProbeTestModel(t)
			var cmd tea.Cmd
			for _, event := range tt.events {
				_, cmd = m.Update(event)
			}
			got := false
			for _, msg := range flattenCmdMsgs(cmd) {
				if reflect.TypeOf(msg) == clearScreen {
					got = true
				}
			}
			if got != tt.want {
				t.Fatalf("finish requests a full repaint = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestImageProtocolRepliesWithoutProbeAreIgnored(t *testing.T) {
	m := newImageProtocolProbeTestModel(t)
	m.imageProbeEnv = map[string]string{"TERM": unknownTerminalTERM}
	before := m.imageCaps
	m.Update(kittyProbeReply(kittyImageProbeID, "OK"))
	m.Update(uv.PrimaryDeviceAttributesEvent{})
	if m.imageCaps != before || m.imageProbe.finished {
		t.Fatalf("capabilities changed without a probe: %+v", m.imageCaps)
	}
}

func TestImageProtocolProbeMergesEnvironmentOverrides(t *testing.T) {
	probe := imageProtocolProbeState{started: true, finished: true, kittyQueryOK: true}
	tests := []struct {
		name string
		env  map[string]string
		want TerminalImageCapabilities
	}{
		{
			name: "auto probe",
			env:  map[string]string{"TERM": unknownTerminalTERM},
			want: TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, SupportsFullscreen: true, Reason: probe.reason()},
		},
		{
			name: "explicit inline disable",
			env:  map[string]string{"TERM": unknownTerminalTERM, "CHORD_IMAGE_INLINE": "0"},
			want: TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true, Reason: probe.reason()},
		},
		{
			name: "explicit fullscreen disable",
			env:  map[string]string{"TERM": unknownTerminalTERM, "CHORD_IMAGE_FULLSCREEN": "0"},
			want: TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, Reason: probe.reason()},
		},
		{
			name: "explicit backend disable wins",
			env:  map[string]string{"TERM": unknownTerminalTERM, "CHORD_IMAGE_BACKEND": "none"},
			want: TerminalImageCapabilities{Backend: ImageBackendNone, Reason: "disabled by CHORD_IMAGE_BACKEND=none"},
		},
		{
			name: "recognized terminal ignores probe",
			env:  map[string]string{"TERM_PROGRAM": "WezTerm"},
			want: TerminalImageCapabilities{Backend: ImageBackendITerm2, SupportsInline: true, SupportsFullscreen: true, Reason: "WezTerm iTerm2 inline image protocol detected"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := composeTerminalImageCapabilities(tt.env, probe); got != tt.want {
				t.Fatalf("capabilities = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestImageProtocolProbeEnvMsgPreservesProbeResult(t *testing.T) {
	m := startedImageProtocolProbeTestModel(t)
	m.Update(kittyProbeReply(kittyImageProbeID, "OK"))
	m.Update(uv.PrimaryDeviceAttributesEvent{})
	want := m.imageCaps
	if want.Backend != ImageBackendKitty {
		t.Fatalf("probe did not select Kitty: %+v", want)
	}

	updated, _ := m.Update(tea.EnvMsg{"TERM=" + unknownTerminalTERM})
	model, ok := updated.(*Model)
	if !ok {
		t.Fatalf("Update returned %T, want *Model", updated)
	}
	if model.imageCaps != want {
		t.Fatalf("EnvMsg capabilities = %+v, want %+v", model.imageCaps, want)
	}
}

func TestImageProtocolUnknownEventDoesNotEnterComposer(t *testing.T) {
	m := newImageProtocolProbeTestModel(t)
	m.mode = ModeInsert
	m.input.SetValue("draft")
	m.input.CursorEnd()
	m.Update(uv.UnknownEvent("\x1b_Gi=2147483647,e=T,U=1"))
	if got := m.input.Value(); got != "draft" {
		t.Fatalf("unknown terminal event changed composer text to %q", got)
	}
}

func TestImageCapabilityChangeInvalidatesImageCachesAndPreservesReaderAnchor(t *testing.T) {
	oldImageCache := imageCache
	imageCache = imagecache.New()
	t.Cleanup(func() { imageCache = oldImageCache })

	m := newImageProtocolProbeTestModel(t)
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendNone}
	setCurrentTerminalImageCapabilities(m.imageCaps)
	m.viewport.SetSize(80, 6)
	store, err := newViewportSpillStore()
	if err != nil {
		t.Fatalf("newViewportSpillStore: %v", err)
	}
	m.viewport.spill = store
	before := &Block{ID: 1, Type: BlockAssistant, Content: "before"}
	imageBlock := &Block{
		ID:         2,
		Type:       BlockUser,
		Content:    "picture",
		ImageCount: 1,
		ImageParts: []BlockImagePart{{
			Index:    0,
			FileName: "sample.png",
			MimeType: "image/png",
			Data:     makeTestPNG(t),
		}},
	}
	after := &Block{ID: 3, Type: BlockAssistant, Content: "anchor line\nnext line\nlast line"}
	tail := &Block{ID: 4, Type: BlockAssistant, Content: strings.Repeat("tail\n", 20)}
	for _, block := range []*Block{before, imageBlock, after, tail} {
		m.viewport.AppendBlock(block)
	}
	m.viewport.SetSticky(false)
	start, ok := m.viewport.LineOffsetForBlockID(after.ID)
	if !ok {
		t.Fatal("missing reader anchor block")
	}
	m.viewport.offset = start + 1
	oldVersion := m.viewport.RenderVersion()
	oldKey := m.mainRenderKey(m.mode, m.viewport.width)
	fallbackLines := imageBlock.LineCount(m.viewport.width)
	if got := imageBlock.ImageParts[0].RenderRows; got != 1 {
		t.Fatalf("fallback image preview rows = %d, want 1", got)
	}
	if !m.viewport.spillBlock(imageBlock) {
		t.Fatal("failed to cold-spill image block")
	}
	if !imageBlock.spillCold || imageBlock.spillLineCounts[m.viewport.width] != fallbackLines {
		t.Fatalf("cold image block line-count cache = %v, want %d", imageBlock.spillLineCounts, fallbackLines)
	}
	m.kittyImageCache = map[int]time.Time{123: {}}
	m.kittyPlacementCache = map[int]struct{}{123: {}}

	archivedImage := &Block{
		ID:              5,
		Type:            BlockUser,
		ImageParts:      []BlockImagePart{{FileName: "archived.png"}},
		spillCold:       true,
		spillLineCounts: map[int]int{m.viewport.width: 1},
	}
	m.startupDeferredTranscript = &startupDeferredTranscriptState{
		allBlocks: []*Block{archivedImage},
		blockMeta: []startupDeferredBlockMeta{{
			BlockID:    archivedImage.ID,
			Type:       archivedImage.Type,
			block:      archivedImage,
			LineCounts: map[int]int{m.viewport.width: 1},
		}},
	}

	m.applyTerminalImageCapabilities(TerminalImageCapabilities{
		Backend:        ImageBackendKitty,
		SupportsInline: true,
		Reason:         "probe confirmed",
	})

	inlineLines := m.viewport.blockSpanLines(imageBlock)
	if inlineLines <= fallbackLines {
		t.Fatal("inline capability did not change the existing image layout")
	}
	if got := imageBlock.spillLineCounts[m.viewport.width]; got != inlineLines {
		t.Fatalf("cold spill line-count cache = %d, want recomputed inline count %d", got, inlineLines)
	}
	if archivedImage.spillLineCounts != nil ||
		m.startupDeferredTranscript.blockMeta[0].LineCounts != nil {
		t.Fatal("image spill or startup archive line-count cache survived the capability change")
	}
	newStart, ok := m.viewport.LineOffsetForBlockID(after.ID)
	if !ok || newStart != start+inlineLines-fallbackLines ||
		m.viewport.offset != newStart+1 || m.viewport.sticky {
		t.Fatalf("reader anchor moved: offset=%d oldStart=%d newStart=%d spanDelta=%d sticky=%t",
			m.viewport.offset, start, newStart, inlineLines-fallbackLines, m.viewport.sticky)
	}
	if m.viewport.RenderVersion() <= oldVersion || m.mainRenderKey(m.mode, m.viewport.width) == oldKey {
		t.Fatal("capability change did not invalidate viewport/main render caches")
	}
	if len(m.kittyImageCache) != 0 || len(m.kittyPlacementCache) != 0 {
		t.Fatal("Kitty image state survived the capability change")
	}
}

func TestImageProtocolProbeInvalidatesCompactionHistoryImageLayout(t *testing.T) {
	m := startedImageProtocolProbeTestModel(t)
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendNone}
	setCurrentTerminalImageCapabilities(m.imageCaps)
	history := &m.compactionHistory
	history.active = true
	history.viewport = NewViewport(80, 6)
	t.Cleanup(func() { _ = history.viewport.Close() })

	imageBlock := &Block{
		ID:         1,
		Type:       BlockUser,
		Content:    "picture",
		ImageCount: 1,
		ImageParts: []BlockImagePart{{
			FileName: "sample.png",
			MimeType: "image/png",
			Data:     makeTestPNG(t),
		}},
	}
	anchorBlock := &Block{ID: 2, Type: BlockAssistant, Content: "anchor line\nnext line\nlast line"}
	tail := &Block{ID: 3, Type: BlockAssistant, Content: strings.Repeat("tail\n", 20)}
	history.viewport.AppendBlocks([]*Block{imageBlock, anchorBlock, tail})
	if !history.viewport.spillBlock(imageBlock) {
		t.Fatal("failed to cold-spill history image block")
	}
	fallbackLines := history.viewport.blockSpanLines(imageBlock)
	fallbackTotalLines := history.viewport.TotalLines()
	oldVersion := history.viewport.RenderVersion()
	start, ok := history.viewport.LineOffsetForBlockID(anchorBlock.ID)
	if !ok {
		t.Fatal("missing history reader anchor block")
	}
	history.viewport.SetSticky(false)
	history.viewport.offset = start + 1

	pendingImage := &Block{
		ID:         4,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{
			FileName: "pending.png",
			MimeType: "image/png",
			Data:     makeTestPNG(t),
		}},
	}
	pendingFallbackLines := pendingImage.LineCount(history.viewport.width)
	if pendingImage.lineCache == nil {
		t.Fatal("pending history image did not cache its fallback layout")
	}
	pendingImage.spillLineCounts = map[int]int{history.viewport.width: pendingFallbackLines}
	history.pendingBlocks = []*Block{imageBlock, pendingImage}

	m.Update(kittyProbeReply(kittyImageProbeID, kittyImageProbeOK))
	m.Update(uv.PrimaryDeviceAttributesEvent{})

	inlineLines := history.viewport.blockSpanLines(imageBlock)
	if inlineLines <= fallbackLines {
		t.Fatalf("Kitty probe did not update history image layout: got %d lines, fallback was %d", inlineLines, fallbackLines)
	}
	if got, want := history.viewport.TotalLines(), fallbackTotalLines+inlineLines-fallbackLines; got != want {
		t.Fatalf("history total lines = %d, want %d after image layout change", got, want)
	}
	if got := imageBlock.spillLineCounts[history.viewport.width]; got != inlineLines {
		t.Fatalf("history cold-spill line-count cache = %d, want recomputed inline count %d", got, inlineLines)
	}
	if pendingImage.lineCache != nil || pendingImage.spillLineCounts != nil {
		t.Fatal("pending history image caches survived the capability change")
	}
	newStart, ok := history.viewport.LineOffsetForBlockID(anchorBlock.ID)
	if !ok || newStart != start+inlineLines-fallbackLines ||
		history.viewport.offset != newStart+1 || history.viewport.sticky {
		t.Fatalf("history reader anchor moved: offset=%d oldStart=%d newStart=%d spanDelta=%d sticky=%t",
			history.viewport.offset, start, newStart, inlineLines-fallbackLines, history.viewport.sticky)
	}
	if history.viewport.RenderVersion() <= oldVersion {
		t.Fatal("capability change did not invalidate the history viewport render version")
	}
}
