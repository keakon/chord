package tui

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/lipgloss/v2"

	"github.com/keakon/chord/internal/tui/imageprotocol"
	"github.com/keakon/chord/internal/tui/terminaltext"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func TestOpenImageViewerUsesRequestedImageIndex(t *testing.T) {
	ApplyTheme(uitheme.Default())
	model := NewModelWithSize(nil, 80, 24)
	m := model
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         42,
		Type:       BlockUser,
		ImageCount: 2,
		ImageParts: []BlockImagePart{
			{FileName: "image1.png", MimeType: "image/png", Data: pngData, RenderStartLine: -1, RenderEndLine: -1},
			{FileName: "image2.png", MimeType: "image/png", Data: pngData, RenderStartLine: -1, RenderEndLine: -1},
		},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}

	m.openImageViewer(block.ID, 1)
	if !m.imageViewer.Open {
		t.Fatal("image viewer should be open")
	}
	if got := m.imageViewer.Index; got != 1 {
		t.Fatalf("imageViewer.Index = %d, want 1", got)
	}
	if got := len(m.imageViewer.Items); got != 2 {
		t.Fatalf("imageViewer.Total = %d, want 2", got)
	}
	if got := m.imageViewer.currentPart().FileName; got != "image2.png" {
		t.Fatalf("imageViewer.Part.FileName = %q, want %q", got, "image2.png")
	}
}

func TestStepImageViewerUsesSequenceForKittyPhysicalPlacement(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         7,
		Type:       BlockUser,
		ImageCount: 2,
		ImageParts: []BlockImagePart{
			{FileName: "image1.png", MimeType: "image/png", Data: pngData, RenderStartLine: -1, RenderEndLine: -1},
			{FileName: "image2.png", MimeType: "image/png", Data: pngData, RenderStartLine: -1, RenderEndLine: -1},
		},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)
	m.imageViewer.ImageID = 123
	m.imageViewer.PlacementID = 456
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)

	cmd := m.stepImageViewer(1)
	if cmd == nil {
		t.Fatal("stepImageViewer() returned nil")
	}
	msg := cmd()
	if _, ok := msg.(tea.RawMsg); ok {
		t.Fatal("stepImageViewer() should return a sequence, not a single raw command")
	}
	if got := fmt.Sprintf("%T", msg); got != "tea.sequenceMsg" {
		t.Fatalf("stepImageViewer() msg = %s, want tea.sequenceMsg", got)
	}
	if got := m.imageViewer.Index; got != 1 {
		t.Fatalf("imageViewer.Index = %d, want 1", got)
	}
}

func TestCloseImageViewerAvoidsClearScreenBatch(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.imageViewer = imageViewerState{Open: true, ImageID: 11, PlacementID: 22}

	cmd := m.closeImageViewer()
	if cmd == nil {
		t.Fatal("closeImageViewer() returned nil")
	}
	msg := cmd()
	if _, ok := msg.(tea.BatchMsg); ok {
		t.Fatal("closeImageViewer() should not batch clear screen with delete command")
	}
	raw, ok := msg.(tea.RawMsg)
	if !ok {
		t.Fatalf("closeImageViewer() msg = %T, want tea.RawMsg", msg)
	}
	if got, want := fmt.Sprint(raw.Msg), imageprotocol.KittyDelete(11, 22); got != want {
		t.Fatalf("closeImageViewer() raw msg = %q, want %q", got, want)
	}
	if m.imageViewer.Open {
		t.Fatal("image viewer should be closed")
	}
}

func TestImageViewerOutsideClickClosesWithoutClearScreenSequence(t *testing.T) {
	ApplyTheme(uitheme.Default())
	model := NewModelWithSize(nil, 80, 24)
	m := model
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         5,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{FileName: "image.png", MimeType: "image/png", Data: pngData}},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)
	m.imageViewer.ImageID = 11
	m.imageViewer.PlacementID = 22
	m.layout = m.generateLayout(m.width, m.height)
	rect, _ := m.imageViewerOverlayRect()
	if rect.Empty() {
		t.Fatal("expected non-empty image viewer rect")
	}

	updated, cmd := m.Update(tea.MouseClickMsg{X: rect.Min.X - 1, Y: rect.Min.Y, Button: tea.MouseLeft})
	modelPtr := updated.(*Model)
	if cmd == nil {
		t.Fatal("outside click should close viewer")
	}
	msg := cmd()
	if _, ok := msg.(tea.BatchMsg); ok {
		t.Fatal("outside click close should not batch clear screen")
	}
	raw, ok := msg.(tea.RawMsg)
	if !ok {
		t.Fatalf("outside click close msg = %T, want tea.RawMsg", msg)
	}
	if got, want := fmt.Sprint(raw.Msg), imageprotocol.KittyDelete(11, 22); got != want {
		t.Fatalf("outside click close raw msg = %q, want %q", got, want)
	}
	if modelPtr.imageViewer.Open {
		t.Fatal("image viewer should be closed after outside click")
	}
}

func TestToggleCollapseOnFocusedImageReturnsImageProtocolCmd(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         17,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{FileName: "image.png", MimeType: "image/png", Data: pngData}},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)

	cmd := m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: tea.KeySpace}))
	if cmd == nil {
		t.Fatal("space on focused image should return image protocol command")
	}
	if !m.imageViewer.Open {
		t.Fatal("space on focused image should open viewer")
	}
	msg := cmd()
	loaded, ok := msg.(imageViewerLoadedMsg)
	if !ok {
		t.Fatalf("open command returned %T, want asynchronous load", msg)
	}
	protocol := m.handleImageViewerLoaded(loaded)
	if protocol == nil {
		t.Fatal("loaded image should produce protocol command")
	}
	raw, ok := protocol().(tea.RawMsg)
	if !ok {
		t.Fatalf("space open viewer msg = %T, want tea.RawMsg", msg)
	}
	if got := fmt.Sprint(raw.Msg); got == "" {
		t.Fatal("space open viewer should emit non-empty image protocol sequence")
	}
}

func TestSingleImageViewerDoesNotNavigateOrShowSwitchHint(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         18,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{FileName: "solo.png", MimeType: "image/png", Data: pngData}},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)
	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)
	m.imageViewer.ImageID = 123
	m.imageViewer.PlacementID = 456

	if cmd := m.stepImageViewer(1); cmd != nil {
		t.Fatal("single-image viewer should not navigate on right switch")
	}
	if got := m.imageViewer.Index; got != 0 {
		t.Fatalf("imageViewer.Index = %d, want 0", got)
	}
	if got := imageViewerHintText(m.imageCaps, len(m.imageViewer.Items)); got != imageViewerSingleHint {
		t.Fatalf("imageViewerHintText(single) = %q, want %q", got, imageViewerSingleHint)
	}
	overlay := terminaltext.StripANSI(m.renderImageViewerOverlay())
	if !strings.Contains(overlay, imageViewerCloseBadge) {
		t.Fatalf("single-image overlay title should include close badge %q, got %q", imageViewerCloseBadge, overlay)
	}
	if !strings.Contains(overlay, "Image Viewer · solo.png") {
		t.Fatalf("single-image overlay title should include filename, got %q", overlay)
	}
}

func TestOpenImageViewerMarksNeedsRetransmit(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{ID: 21, Type: BlockUser, ImageCount: 1, ImageParts: []BlockImagePart{{FileName: "img.png", MimeType: "image/png", Data: pngData}}}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}

	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)
	if !m.imageViewer.NeedsRetransmit {
		t.Fatal("opening image viewer should mark it for retransmit")
	}
}

func TestImageViewerFitSizeLimitsUpscaleWithKittyMetrics(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 160, 60)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         19,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{FileName: "tiny.png", MimeType: "image/png", Data: pngData}},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 1280, WindowHeightPx: 960, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)
	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)

	cols, rows, err := m.imageViewerFitSize()
	if err != nil {
		t.Fatalf("imageViewerFitSize() error = %v", err)
	}
	if cols > 2 || rows > 1 {
		t.Fatalf("tiny 2x2 image should not upscale beyond 2x1 cells under 2x cap, got %dx%d", cols, rows)
	}
}

func TestImageViewerPhysicalPlacementMatchesOverlayContentGeometry(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         29,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{FileName: "image.png", MimeType: "image/png", Data: pngData}},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)
	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)

	rect, _ := m.imageViewerOverlayRect()
	if rect.Empty() {
		t.Fatal("imageViewerOverlayRect() returned empty rect")
	}
	fitCols, fitRows, err := m.imageViewerFitSize()
	if err != nil {
		t.Fatalf("imageViewerFitSize() error = %v", err)
	}
	placementID, row, col, _, _, ok := m.imageViewerPhysicalPlacement()
	if !ok {
		t.Fatal("imageViewerPhysicalPlacement() returned not ok")
	}
	if placementID <= 0 {
		t.Fatalf("placementID = %d, want > 0", placementID)
	}

	availableCols := rect.Dx() - 2 - currentStyles.DirectoryBorderStyle.GetHorizontalPadding() - 2*imageViewerInnerPadX
	if availableCols < fitCols {
		t.Fatalf("availableCols = %d, want >= fitCols %d", availableCols, fitCols)
	}
	expectedCol := rect.Min.X + 1 + currentStyles.DirectoryBorderStyle.GetPaddingLeft() + imageViewerInnerPadX + (availableCols-fitCols)/2
	if col != expectedCol {
		t.Fatalf("anchor col = %d, want %d", col, expectedCol)
	}
	expectedRow := rect.Min.Y + 2 + imageViewerInnerPadY
	if row != expectedRow {
		t.Fatalf("anchor row = %d, want %d", row, expectedRow)
	}
	if m.imageViewer.Prepared.Rows != fitRows {
		t.Fatalf("imageViewer.FitHeight = %d, want %d or 0 before render", m.imageViewer.Prepared.Rows, fitRows)
	}
}

func TestStepImageViewerDeleteCmdIsImmediateForKittyPhysicalPlacement(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         9,
		Type:       BlockUser,
		ImageCount: 2,
		ImageParts: []BlockImagePart{
			{FileName: "image1.png", MimeType: "image/png", Data: pngData, RenderStartLine: -1, RenderEndLine: -1},
			{FileName: "image2.png", MimeType: "image/png", Data: pngData, RenderStartLine: -1, RenderEndLine: -1},
		},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)
	m.imageViewer.ImageID = 123
	m.imageViewer.PlacementID = 456
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)

	cmd := m.stepImageViewer(1)
	if cmd == nil {
		t.Fatal("stepImageViewer() returned nil")
	}
	msg := cmd()
	if got := fmt.Sprintf("%T", msg); got != "tea.sequenceMsg" {
		t.Fatalf("stepImageViewer() msg = %T, want tea.sequenceMsg", msg)
	}
	seqVal := reflect.ValueOf(msg)
	if seqVal.Kind() != reflect.Slice {
		t.Fatalf("stepImageViewer() msg kind = %s, want slice", seqVal.Kind())
	}
	if seqVal.Len() < 2 {
		t.Fatalf("stepImageViewer() sequence len = %d, want >= 2", seqVal.Len())
	}
	firstCmd, ok := reflect.TypeAssert[tea.Cmd](seqVal.Index(0))
	if !ok {
		t.Fatalf("first sequence entry = %T, want tea.Cmd", seqVal.Index(0).Interface())
	}
	first := firstCmd()
	raw, ok := first.(tea.RawMsg)
	if !ok {
		t.Fatalf("first sequence msg = %T, want tea.RawMsg", first)
	}
	if got, want := fmt.Sprint(raw.Msg), imageprotocol.KittyDelete(123, 456); got != want {
		t.Fatalf("delete raw msg = %q, want %q", got, want)
	}
}

func finishImageViewerLoad(t *testing.T, m *Model) {
	t.Helper()
	// Complete a command explicitly, without starting timers or goroutines.
	cmd := m.prepareImageViewer()
	var run func(tea.Cmd)
	run = func(command tea.Cmd) {
		if command == nil {
			return
		}
		msg := command()
		if loaded, ok := msg.(imageViewerLoadedMsg); ok {
			if loaded.Err != nil {
				t.Fatal(loaded.Err)
			}
			m.handleImageViewerLoaded(loaded)
			return
		}
		value := reflect.ValueOf(msg)
		if value.IsValid() && value.Kind() == reflect.Slice {
			for idx := 0; idx < value.Len(); idx++ {
				if c, ok := reflect.TypeAssert[tea.Cmd](value.Index(idx)); ok {
					run(c)
				}
			}
		}
	}
	run(cmd)
	if m.imageViewer.Loading || m.imageViewer.Prepared == nil {
		t.Fatal("viewer preparation did not finish")
	}
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: 20, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImageViewerYankCopiesInlineAndPathImagesAsPNG(t *testing.T) {
	ApplyTheme(uitheme.Default())
	resetImageRuntimeCache()

	origWriteImage := writeImageToClipboard
	origWriteText := clipboardWriteAll
	t.Cleanup(func() {
		writeImageToClipboard = origWriteImage
		clipboardWriteAll = origWriteText
	})

	var copiedImages [][]byte
	writeImageToClipboard = func(data []byte) error {
		copiedImages = append(copiedImages, append([]byte(nil), data...))
		return nil
	}
	textWrites := 0
	clipboardWriteAll = func(string) error {
		textWrites++
		return nil
	}

	jpegPath := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(jpegPath, makeTestJPEG(t, 6, 4), 0o600); err != nil {
		t.Fatal(err)
	}
	inlinePNG := makeTestPNG(t)

	m := NewModelWithSize(nil, 80, 24)
	m.input.SetValue("keep draft out of clipboard")
	block := &Block{
		ID:         77,
		Type:       BlockUser,
		Content:    "user text should not be copied",
		ImageCount: 2,
		ImageParts: []BlockImagePart{
			{FileName: "inline.png", MimeType: "image/png", Data: inlinePNG, RenderStartLine: -1, RenderEndLine: -1},
			{FileName: "photo.jpg", MimeType: "image/jpeg", ImagePath: jpegPath, RenderStartLine: -1, RenderEndLine: -1},
		},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)

	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)

	// Press 'y' on inline PNG: passes PNG bytes verbatim and shows success toast.
	cmd := m.handleKeyMsg(tea.KeyPressMsg(tea.Key{Text: "y", Code: 'y'}))
	if cmd == nil {
		t.Fatal("y in image viewer returned nil cmd")
	}
	msg := cmd()
	updated, _ := m.Update(msg)
	m = *updated.(*Model)
	if len(copiedImages) != 1 || !bytes.Equal(copiedImages[0], inlinePNG) {
		t.Fatalf("y copied %d images, first len=%d (want inline PNG len=%d)", len(copiedImages), len(copiedImages[0]), len(inlinePNG))
	}
	if m.activeToast == nil || m.activeToast.Message != "Image copied to clipboard" || m.activeToast.Level != "info" {
		t.Fatalf("activeToast = %+v, want info toast %q", m.activeToast, "Image copied to clipboard")
	}
	if !m.imageViewer.Open || m.mode != ModeImageViewer {
		t.Fatal("copying image should keep the image viewer open")
	}

	// Switch to second (path-backed JPEG) image and copy via Cmd+C and 'Y'.
	m.handleImageViewerKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyRight}))
	finishImageViewerLoad(t, &m)

	for _, keyMsg := range []tea.KeyPressMsg{
		tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModSuper}),
		tea.KeyPressMsg(tea.Key{Text: "Y", Code: 'y', Mod: tea.ModShift}),
	} {
		copyCmd := m.handleKeyMsg(keyMsg)
		if copyCmd == nil {
			t.Fatalf("%q in image viewer returned nil cmd", keyMsg.String())
		}
		res := copyCmd()
		resMsg, ok := res.(clipboardWriteResultMsg)
		if !ok || resMsg.err != nil || resMsg.success != "Image copied to clipboard" {
			t.Fatalf("%q clipboard result = %#v", keyMsg.String(), res)
		}
	}
	if textWrites != 0 {
		t.Fatalf("Cmd+C in image viewer leaked to text clipboard (%d writes)", textWrites)
	}
	if len(copiedImages) != 3 {
		t.Fatalf("copiedImages len = %d, want 3", len(copiedImages))
	}
	for i := 1; i < len(copiedImages); i++ {
		decoded, format, err := image.Decode(bytes.NewReader(copiedImages[i]))
		if err != nil {
			t.Fatalf("copied JPEG->PNG #%d is invalid: %v", i, err)
		}
		if format != "png" || decoded.Bounds().Dx() != 6 || decoded.Bounds().Dy() != 4 {
			t.Fatalf("copied JPEG->PNG #%d = %s %v, want png 6x4", i, format, decoded.Bounds())
		}
	}
}

func TestImageViewerYankHandlesWriteFailureAndBrokenImage(t *testing.T) {
	ApplyTheme(uitheme.Default())
	resetImageRuntimeCache()

	origWriteImage := writeImageToClipboard
	t.Cleanup(func() { writeImageToClipboard = origWriteImage })

	writeCalls := 0
	writeImageToClipboard = func([]byte) error {
		writeCalls++
		return errors.New("clipboard backend unavailable")
	}

	m := NewModelWithSize(nil, 80, 24)
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.openImageViewerItems([]BlockImagePart{{FileName: "img.png", MimeType: "image/png", Data: makeTestPNG(t)}}, 0, ModeNormal)
	finishImageViewerLoad(t, &m)

	cmd := m.handleImageViewerKey(tea.KeyPressMsg(tea.Key{Text: "y", Code: 'y'}))
	if cmd == nil {
		t.Fatal("y returned nil cmd")
	}
	res := cmd()
	resMsg, ok := res.(clipboardWriteResultMsg)
	if !ok || resMsg.err == nil || resMsg.success != "" {
		t.Fatalf("failed copy result = %#v, want empty success and non-nil err", res)
	}
	updated, _ := m.Update(resMsg)
	m = *updated.(*Model)
	if m.activeToast == nil || m.activeToast.Message != "Failed to copy image to clipboard" || m.activeToast.Level != "warn" {
		t.Fatalf("failure toast = %+v, want warn %q", m.activeToast, "Failed to copy image to clipboard")
	}

	// Broken viewer state must fail fast without touching clipboard writer.
	beforeCalls := writeCalls
	m.imageViewer.Error = "read image file: not found"
	m.activeToast = nil
	if cmd := m.handleImageViewerKey(tea.KeyPressMsg(tea.Key{Text: "y", Code: 'y'})); cmd == nil {
		t.Fatal("y on error viewer should return toast cmd")
	}
	if writeCalls != beforeCalls {
		t.Fatalf("writeImageToClipboard called %d times on broken viewer, want 0", writeCalls-beforeCalls)
	}
	if m.activeToast == nil || m.activeToast.Message != "Image is unavailable to copy" || m.activeToast.Level != "warn" {
		t.Fatalf("broken viewer toast = %+v, want warn %q", m.activeToast, "Image is unavailable to copy")
	}
}

func runImageViewerClipboardSequence(t *testing.T, cmd tea.Cmd) clipboardWriteResultMsg {
	t.Helper()
	var result clipboardWriteResultMsg
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		msg := c()
		if copied, ok := msg.(clipboardWriteResultMsg); ok {
			result = copied
			return
		}
		value := reflect.ValueOf(msg)
		if !value.IsValid() || value.Kind() != reflect.Slice {
			return
		}
		for i := 0; i < value.Len(); i++ {
			if child, ok := reflect.TypeAssert[tea.Cmd](value.Index(i)); ok {
				run(child)
			}
		}
	}
	run(cmd)
	return result
}

func TestImageViewerCopyPathInNormalAndErrorState(t *testing.T) {
	ApplyTheme(uitheme.Default())
	original := clipboardWriteAll
	t.Cleanup(func() { clipboardWriteAll = original })
	var writes []string
	clipboardWriteAll = func(text string) error {
		writes = append(writes, text)
		return nil
	}

	m := NewModelWithSize(nil, 80, 24)
	m.imageViewer = imageViewerState{
		Open:     true,
		Items:    []BlockImagePart{{FileName: "vector.svg", ImagePath: "/tmp/vector.svg", MimeType: "image/svg+xml"}},
		Prepared: &imageViewerPrepared{Cols: 4, Rows: 2},
	}
	if plain := terminaltext.StripANSI(m.renderImageViewerOverlay()); !strings.Contains(plain, "[p] copy path") {
		t.Fatalf("normal overlay has no path hint:\n%s", plain)
	}
	cmd := m.handleImageViewerKey(tea.KeyPressMsg{Code: 'p', Text: "p"})
	if cmd == nil {
		t.Fatal("p returned no command")
	}
	result := runImageViewerClipboardSequence(t, cmd)
	if result.err != nil || result.success != "File path copied" {
		t.Fatalf("copy result = %#v", result)
	}

	m.imageViewer.Prepared = nil
	m.imageViewer.Error = "decode image config: image: unknown format"
	if plain := terminaltext.StripANSI(m.renderImageViewerOverlay()); !strings.Contains(plain, "[p] copy path") {
		t.Fatalf("error overlay has no path hint:\n%s", plain)
	}
	cmd = m.handleImageViewerKey(tea.KeyPressMsg{Code: 'p', Text: "p"})
	if cmd == nil {
		t.Fatal("p in error state returned no command")
	}
	result = runImageViewerClipboardSequence(t, cmd)
	if result.err != nil || result.success != "File path copied" {
		t.Fatalf("error-state copy result = %#v", result)
	}
	if len(writes) != 2 || writes[0] != "/tmp/vector.svg" || writes[1] != "/tmp/vector.svg" {
		t.Fatalf("clipboard writes = %q", writes)
	}
}

func TestImageViewerOverlayShowsCopyHintAndFitsSmallTerminals(t *testing.T) {
	wantBg := dialogBgColor(t)
	m := NewModelWithSize(nil, 80, 24)
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         31,
		Type:       BlockUser,
		ImageCount: 2,
		ImageParts: []BlockImagePart{
			{FileName: "first.png", MimeType: "image/png", Data: pngData},
			{FileName: "second.png", MimeType: "image/png", Data: pngData},
		},
	}
	m.viewport.AppendBlock(block)
	m.focusedBlockID = block.ID
	m.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	m.kittyMetrics = kittyTerminalMetrics{CellWidthPx: 8, CellHeightPx: 16, WindowWidthPx: 640, WindowHeightPx: 384, Valid: true}
	m.layout = m.generateLayout(m.width, m.height)

	m.openImageViewer(block.ID, 0)
	finishImageViewerLoad(t, &m)
	overlay := m.renderImageViewerOverlay()
	plain := terminaltext.StripANSI(overlay)
	for _, want := range []string{"[←/→] switch", "[y] copy", "1 / 2", "[Esc/q]"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("multi-image overlay missing %q:\n%s", want, plain)
		}
	}
	hintRow := findRenderedLineContaining(overlay, "[y] copy")
	if hintRow == "" {
		t.Fatalf("missing hint row in overlay:\n%s", plain)
	}
	requireCellBg(t, hintRow, "[y] copy", "c", wantBg)

	// Single image shows [y] copy without switch hint, and fits in a small 30x12 terminal.
	mSmall := NewModelWithSize(nil, 30, 12)
	mSmall.imageCaps = TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsFullscreen: true}
	mSmall.openImageViewerItems([]BlockImagePart{{FileName: "solo.png", MimeType: "image/png", Data: pngData}}, 0, ModeNormal)
	finishImageViewerLoad(t, &mSmall)
	smallOverlay := mSmall.renderImageViewerOverlay()
	smallPlain := terminaltext.StripANSI(smallOverlay)
	if !strings.Contains(smallPlain, "[y] copy") || strings.Contains(smallPlain, "switch") {
		t.Fatalf("single-image overlay footer unexpected:\n%s", smallPlain)
	}
	if lipgloss.Width(smallOverlay) > mSmall.width || lipgloss.Height(smallOverlay) > mSmall.height {
		t.Fatalf("small overlay %dx%d exceeds terminal %dx%d", lipgloss.Width(smallOverlay), lipgloss.Height(smallOverlay), mSmall.width, mSmall.height)
	}
}
