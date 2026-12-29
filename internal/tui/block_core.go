package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func cloneBlockForDeferredSource(src *Block) *Block {
	if src == nil {
		return nil
	}
	clone := *src
	clone.Audit = src.Audit.Clone()
	clone.codeHL = nil
	clone.diffSectionHL = nil
	clone.previewHL = nil
	clone.patchPreviewLen = 0
	clone.patchPreviewText = ""
	clone.clearApplyPatchPreviewMemo()
	clone.richMarkdownHL = nil
	clone.compactionSectionHL = nil
	clone.thinkingStreamSettled = nil
	clone.streamArgs = nil
	clone.toolArgsCacheToolName = ""
	clone.toolArgsCacheContent = ""
	clone.toolArgsCacheKeys = nil
	clone.toolArgsCacheVals = nil
	clone.toolHeaderCacheToolName = ""
	clone.toolHeaderCacheContent = ""
	clone.toolHeaderCacheHeaderParams = ""
	clone.toolHeaderCacheHeaderParamsOK = false
	clone.toolHeaderCacheHeaderMain = ""
	clone.toolHeaderCacheHeaderGray = ""
	clone.toolHeaderCacheHeaderPartsOK = false
	clone.toolHeaderCacheCollapsedMain = ""
	clone.toolHeaderCacheCollapsedGray = ""
	clone.toolHeaderCacheCollapsedOK = false
	clone.toolHeaderCacheCollapsedReady = false
	clone.toolHeaderCacheParamLines = nil
	clone.toolHeaderCacheParamLinesOK = false
	clone.displayWorkingDir = src.displayWorkingDir
	if src.ToolProgress != nil {
		progress := *src.ToolProgress
		clone.ToolProgress = &progress
	}
	clone.FileRefs = append([]string(nil), src.FileRefs...)
	clone.ImageParts = append([]BlockImagePart(nil), src.ImageParts...)
	clone.PDFNames = append([]string(nil), src.PDFNames...)
	clone.ThinkingParts = append([]string(nil), src.ThinkingParts...)
	clone.mdCache = nil
	clone.mdCacheWidth = 0
	clone.mdCacheContent = ""
	clone.mdCacheThemeVersion = 0
	clone.mdCacheSyntheticPrefixWidths = nil
	clone.mdCacheSoftWrapContinuations = nil
	clone.deliveryHits = nil
	clone.compactionEntry = nil
	clone.searchTextLower = ""
	clone.searchTextReady = false
	clone.searchMatchQueryLower = ""
	clone.searchMatchWidth = 0
	clone.searchMatchOffset = 0
	clone.searchMatchFound = false
	clone.searchMatchReady = false
	clone.bodyVisibilityKey = ""
	clone.bodyVisibilityText = false
	clone.bodyVisibilityPlaceholder = false
	clone.bodyVisibilityValid = false
	clone.hotBytesMemo = 0
	clone.hotBytesMemoValid = false
	// The deferred clone is the archive source of record, not a render
	// source: hydrated blocks rebuild their render caches on first paint, so
	// deep-copying the streaming/render line caches here would multiply the
	// per-event clone cost and keep every synced block's rendered lines hot
	// outside the viewport's spill budget.
	clone.InvalidateStreamingSettledCache()
	clone.lineCache = nil
	clone.packedRender = nil
	clone.lineCacheWidth = 0
	clone.lineCountCache = 0
	clone.viewportCache = nil
	clone.renderSyntheticPrefixWidths = nil
	clone.renderSoftWrapContinuations = nil
	clone.renderSyntheticPrefixWidthsStart = 0
	clone.virtualAssistant = nil
	clone.renderLineCountChanged = nil
	clone.spillRef = nil
	clone.spillStore = nil
	clone.spillSummary = ""
	clone.spillLineCounts = cloneLineCounts(src.spillLineCounts)
	clone.spillCold = false
	clone.spillIdentityKey = ""
	clone.lastAccess = 0
	clone.spillRecover = nil
	return &clone
}

// copyMutableBlockViewState copies the per-card view state a rebuilt or
// spill-restored block must keep from the live block it replaces: the fold and
// toggle state plus the timing the status rows render. New per-card view state
// belongs in this list, or a rebuilt card silently loses it.
func copyMutableBlockViewState(dst, src *Block) {
	dst.Collapsed = src.Collapsed
	dst.ToolCallDetailExpanded = src.ToolCallDetailExpanded
	dst.ThinkingCollapsed = src.ThinkingCollapsed
	dst.Streaming = src.Streaming
	dst.UserLocalShellPending = src.UserLocalShellPending
	dst.UserLocalShellFailed = src.UserLocalShellFailed
	dst.StartedAt = src.StartedAt
	dst.SettledAt = src.SettledAt
}

func (b *Block) toolResultIsError() bool {
	return b.ResultStatus == message.ToolStatusError
}

func (b *Block) toolResultIsCancelled() bool {
	return b.ResultStatus == message.ToolStatusCancelled
}

func (b *Block) toolExecutionIsRunning() bool {
	if b == nil || b.ResultDone {
		return false
	}
	return b.ToolExecutionState == agent.ToolCallExecutionStateRunning
}

func (b *Block) toolArgumentsAreReceiving() bool {
	return b != nil && !b.ResultDone && b.ToolExecutionState == agent.ToolCallExecutionStateReceiving
}

func (b *Block) toolExecutionIsQueued() bool {
	return b != nil && !b.ResultDone && b.ToolExecutionState == agent.ToolCallExecutionStateQueued
}

func (b *Block) toolElapsed() time.Duration {
	if b == nil {
		return 0
	}
	if b.ResultDone && b.PersistedDuration > 0 {
		return time.Duration(b.PersistedDuration)
	}
	if !b.StartedAt.IsZero() {
		end := b.SettledAt
		if end.IsZero() {
			end = time.Now()
		}
		if end.Before(b.StartedAt) {
			return 0
		}
		return end.Sub(b.StartedAt)
	}
	return 0
}

// toolElapsedLabelMin is the shortest total a finished card bothers to print.
// Sub-second calls are the common case and a header slot that reads "0s" or
// "1s" says nothing about the work, so the card stays quiet and the status bar
// carries the live time while the call runs.
const toolElapsedLabelMin = time.Second

func (b *Block) toolElapsedLabel() string {
	elapsed := b.toolElapsed()
	if elapsed < toolElapsedLabelMin {
		return ""
	}
	return tools.FormatElapsed(elapsed)
}

// IsUserLocalShell reports a merged USER + local !shell block.
func (b *Block) IsUserLocalShell() bool {
	return b != nil && b.Type == BlockUser && (b.UserLocalShell || b.UserLocalShellCmd != "")
}

func blockLabelWithID(label string, id int) string {
	if id < 0 {
		return label
	}
	return fmt.Sprintf("%s #%d", label, id+1)
}

func (b *Block) displayLabelID() int {
	if b == nil {
		return -1
	}
	if b.DisplaySequence > 0 {
		return b.DisplaySequence - 1
	}
	return b.ID
}

// Render produces the styled lines for this block, word-wrapped to width.
func (b *Block) Render(width int, spinnerFrame string) (lines []string) {
	if b == nil {
		return terminaltext.Wrap("[render error: nil block]", width)
	}
	_ = b.ensureMaterialized()
	if width <= 0 {
		width = 80
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			lines = blockRenderPanicFallback(b, width, recovered)
		}
	}()
	if cache := b.packedRenderAt(width); cache != nil {
		return cache.lines(0, cache.count)
	}
	if b.Type == BlockAssistant {
		if layout, ok := b.assistantVirtualLayout(width); ok {
			if lines := b.renderVirtualAssistantRange(layout, width, 0, layout.totalCard); lines != nil {
				return lines
			}
			return b.renderAssistantVirtualFallback(width)
		}
	}
	switch b.Type {
	case BlockUser:
		return b.renderUser(width, spinnerFrame)
	case BlockAssistant:
		return b.renderAssistant(width)
	case BlockThinking:
		return b.renderThinking(width)
	case BlockToolCall:
		return b.renderToolCall(width, spinnerFrame)
	case BlockToolResult:
		return b.renderToolResult(width)
	case BlockError:
		return b.renderError(width)
	case BlockStatus:
		return b.renderStatus(width)
	case BlockBoundaryMarker:
		return b.renderBoundaryMarker(width)
	case BlockCompactionSummary:
		return b.renderCompactionSummary(width)
	default:
		return terminaltext.Wrap(b.Content, width)
	}
}

func blockRenderPanicFallback(b *Block, width int, recovered any) []string {
	if width <= 0 {
		width = 80
	}
	label := fmt.Sprintf("[render error: %v]", recovered)
	if b == nil {
		return terminaltext.Wrap(label, width)
	}
	content := b.Content
	if strings.TrimSpace(content) == "" && b.ResultContent != "" {
		content = b.ResultContent
	}
	content = terminaltext.Sanitize(content)
	if strings.TrimSpace(content) == "" {
		return terminaltext.Wrap(label, width)
	}
	lines := terminaltext.Wrap(label, width)
	lines = append(lines, terminaltext.Wrap(content, width)...)
	return lines
}

// LineCount returns how many terminal lines this block occupies.
func (b *Block) LineCount(width int) int {
	_ = b.ensureMaterialized()
	if cache := b.packedRenderAt(width); cache != nil {
		return cache.count
	}
	if b.Type == BlockAssistant {
		virtualWidth := width
		if virtualWidth <= 0 {
			virtualWidth = 80
		}
		if count, ok := b.virtualAssistantLineCount(virtualWidth); ok {
			b.lineCache = nil
			b.lineCacheWidth = width
			b.lineCountCache = count
			b.hotBytesMemoValid = false
			return count
		}
	}
	if b.streamingApplyPatchRangeEligible() {
		if width <= 0 {
			width = 80
		}
		count := b.streamingApplyPatchLineCount(width)
		b.lineCache = nil
		b.lineCacheWidth = width
		b.lineCountCache = count
		b.hotBytesMemoValid = false
		return count
	}
	if b.lineCacheWidth != width || (b.lineCache == nil && b.lineCountCache == 0) {
		b.cacheRenderedLines(width, b.Render(width, ""))
	}
	return b.lineCountCache
}

// RenderRange returns the rendered block lines in [start,end). It prefers
// cached full-render results and slices them when available.
func (b *Block) RenderRange(width int, spinnerFrame string, start, end int) []string {
	if b.streamingApplyPatchRangeEligible() {
		if width <= 0 {
			width = 80
		}
		return b.renderStreamingApplyPatchRange(width, spinnerFrame, start, end)
	}
	if start < 0 {
		start = 0
	}
	if end <= start {
		return nil
	}
	if cache := b.packedRenderAt(width); cache != nil {
		return cache.lines(start, end)
	}
	if b.Type == BlockAssistant && spinnerFrame == "" {
		virtualWidth := width
		if virtualWidth <= 0 {
			virtualWidth = 80
		}
		if layout, ok := b.assistantVirtualLayout(virtualWidth); ok {
			if start >= layout.totalCard {
				return nil
			}
			if lines := b.renderVirtualAssistantRange(layout, virtualWidth, start, end); lines != nil {
				return lines
			}
			lines := b.renderAssistantVirtualFallback(virtualWidth)
			start = min(start, len(lines))
			return lines[start:min(end, len(lines))]
		}
	}
	if cached := b.GetViewportCache(width, spinnerFrame); cached != nil {
		if start >= len(cached) {
			return nil
		}
		if end > len(cached) {
			end = len(cached)
		}
		return cached[start:end]
	}
	if b.lineCache != nil && b.lineCacheWidth == width && spinnerFrame == "" {
		if start >= len(b.lineCache) {
			return nil
		}
		if end > len(b.lineCache) {
			end = len(b.lineCache)
		}
		return b.lineCache[start:end]
	}
	lines := b.Render(width, spinnerFrame)
	if spinnerFrame == "" {
		b.cacheRenderedLines(width, lines)
		if cache := b.packedRenderAt(width); cache != nil {
			return cache.lines(start, end)
		}
	}
	if start >= len(lines) {
		return nil
	}
	if end > len(lines) {
		end = len(lines)
	}
	return lines[start:end]
}

// MeasureLineCount returns the block's rendered line count without populating
// lineCache. Use this only when the rendered lines will not be needed afterward
// (e.g. spill inspection or debug dumps); hot paths that render the block right
// after measuring should prefer LineCount so the render is reused.
func (b *Block) MeasureLineCount(width int) int {
	_ = b.ensureMaterialized()
	return len(b.Render(width, ""))
}

// userLocalShellToggleable reports whether a `!shell` user card has something
// to fold: the disclosure marker is only rendered when the card can actually
// toggle, so the marker and the toggle gate must agree.
func userLocalShellToggleable(b *Block) bool {
	return b.UserLocalShellCmd != "" && !b.UserLocalShellPending && strings.TrimSpace(b.UserLocalShellResult) != ""
}

func (b *Block) canToggleAtWidth(width int) bool {
	switch b.Type {
	case BlockUser:
		return userLocalShellToggleable(b)
	case BlockToolCall, BlockToolResult:
		if toolCardAlwaysExpanded(b.ToolName) {
			return false
		}
		if b.Type == BlockToolCall && b.ToolName == tools.NameRead && width > 0 && !b.readCardHasDisclosure(newWideHeaderToolCardMetrics(width).contentWidth) {
			return false
		}
		if b.Type == BlockToolCall && toolUsesCompactDetailToggle(b.ToolName) {
			if (b.ToolName == tools.NameGrep || b.ToolName == tools.NameGlob) && !b.searchResultCanExpand() {
				return false
			}
			if width > 0 && b.compactToolResultForceExpandedForRenderWidth(width) {
				return false
			}
		}
		return true
	case BlockAssistant:
		return len(b.ThinkingParts) > 0
	case BlockStatus:
		if b.QuestionDecision {
			return false
		}
		return b.isBackgroundResultCard() || b.statusCardBodyFoldable(b.statusCardBodyLines(width))
	}
	return false
}

// ToggleAtWidth uses the same applicability predicate as Normal Enter routing.
func (b *Block) ToggleAtWidth(width int) bool {
	if !b.canToggleAtWidth(width) {
		return false
	}
	switch {
	case b.Type == BlockAssistant:
		b.ThinkingCollapsed = !b.ThinkingCollapsed
	case b.Type == BlockToolCall && toolUsesCompactDetailToggle(b.ToolName):
		b.ToolCallDetailExpanded = !b.ToolCallDetailExpanded
	default:
		b.Collapsed = !b.Collapsed
	}
	b.InvalidateCache()
	return true
}

// InvalidateCache clears render caches that must be recomputed after content
// changes. A streaming block preserves the streamSettled* and
// thinkingStreamSettled caches so append-only updates can reuse already-rendered
// stable prefixes across deltas; a block that stopped streaming can no longer
// extend them, so they are reclaimed along with the rest.
func (b *Block) InvalidateCache() {
	b.lineCache = nil
	b.packedRender = nil
	b.lineCacheWidth = 0
	b.lineCountCache = 0
	b.hotBytesMemoValid = false
	if b.Streaming {
		b.mdCache = nil
		b.mdCacheWidth = 0
		b.mdCacheContent = ""
		b.mdCacheThemeVersion = 0
		b.mdCacheSyntheticPrefixWidths = nil
		b.mdCacheSoftWrapContinuations = nil
	}
	b.viewportCache = nil
	b.viewportCacheWidth = 0
	b.renderSyntheticPrefixWidths = nil
	b.renderSoftWrapContinuations = nil
	b.renderSyntheticPrefixWidthsW = 0
	b.renderSyntheticPrefixWidthsStart = 0
	b.virtualAssistant = nil
	b.searchTextLower = ""
	b.searchTextReady = false
	b.searchMatchQueryLower = ""
	b.searchMatchWidth = 0
	b.searchMatchOffset = 0
	b.searchMatchFound = false
	b.searchMatchReady = false
	if !b.Streaming {
		b.InvalidateStreamingSettledCache()
		b.InvalidateThinkingStreamingSettledCache()
	}
}

// ReleaseDerivedRenderCaches drops everything a card can rebuild from its own
// content — the rendered Markdown body, the syntax highlighters and the
// search-match caches — for memory reclaim rather than content invalidation.
// Content, thinking parts, image parts and the line-count metadata all stay, so
// a released card renders again after one re-render pass and the transcript's
// cached block offsets remain valid. Streaming blocks are skipped: their settled
// prefixes are still being extended by the next delta.
func (b *Block) ReleaseDerivedRenderCaches() {
	if b == nil || b.Streaming {
		return
	}
	lineCount := b.lineCountCache
	lineWidth := b.lineCacheWidth
	b.InvalidateCache()
	b.lineCountCache = lineCount
	b.lineCacheWidth = lineWidth
	b.bodyVisibilityKey = ""
	b.bodyVisibilityValid = false
	b.virtualAssistant = nil
	b.mdCache = nil
	b.mdCacheWidth = 0
	b.mdCacheContent = ""
	b.mdCacheThemeVersion = 0
	b.mdCacheSyntheticPrefixWidths = nil
	b.mdCacheSoftWrapContinuations = nil
	b.codeHL = nil
	b.diffSectionHL = nil
	b.previewHL = nil
	b.richMarkdownHL = nil
	b.compactionSectionHL = nil
	b.hotBytesMemoValid = false
}

// InvalidateStreamingSettledCache clears the cached rendered markdown for the
// stable prefix of a streaming assistant block. Call this when the content is
// replaced non-monotonically, streaming mode ends, or other state changes make
// prefix reuse invalid.
func (b *Block) InvalidateStreamingSettledCache() {
	b.streamSettledRaw = ""
	b.streamProse = streamProseCache{}
	b.streamSettledFrontier = 0
	b.streamSettledWidth = 0
	b.streamSettledLines = nil
	b.streamSettledPrefixedLines = nil
	b.streamSettledSyntheticPrefixWidths = nil
	b.streamSettledSoftWrapContinuations = nil
	b.streamTailRaw = ""
	b.streamTailWidth = 0
	b.streamTailLines = nil
	b.streamTailSyntheticPrefixWidths = nil
	b.streamTailSoftWrapContinuations = nil
	b.streamCardHeadLines = nil
	b.streamCardHeadBody = nil
	b.streamCardHeadKey = streamCardHeadKey{}
	b.streamTableCheckedLen = 0
	b.streamTableFound = false
	b.streamFrontierScanner = nil
	b.streamContentBuilder = nil
	b.hotBytesMemoValid = false
}

// InvalidateThinkingStreamingSettledCache clears cached rendered markdown for
// in-flight thinking parts. Call this when thinking content is replaced
// non-monotonically or part ordering changes.
func (b *Block) InvalidateThinkingStreamingSettledCache() {
	b.thinkingStreamSettled = nil
	b.streamCardHeadLines = nil
	b.streamCardHeadBody = nil
	b.streamCardHeadKey = streamCardHeadKey{}
	b.hotBytesMemoValid = false
}

// GetViewportCache returns the styled and truncated lines cached for Viewport.Render,
// or nil if the cache is invalid. If the block has a varying animation (spinner),
// it returns nil to force re-render.
func (b *Block) GetViewportCache(width int, spinnerFrame string) []string {
	if b.viewportCache == nil || b.viewportCacheWidth != width {
		return nil
	}
	if spinnerFrame != "" && b.Type == BlockToolCall && b.toolExecutionIsRunning() {
		return nil
	}
	if spinnerFrame != "" && b.Type == BlockUser && b.UserLocalShellCmd != "" && b.UserLocalShellPending {
		return nil
	}
	return b.viewportCache
}

// SetViewportCache saves the final styled and truncated lines for this block.
func (b *Block) SetViewportCache(width int, lines []string) {
	b.viewportCache = append([]string(nil), lines...)
	b.viewportCacheWidth = width
	b.hotBytesMemoValid = false
}

// Summary returns a one-line description for the message directory.
func (b *Block) Summary() string {
	if b.spillCold && b.spillSummary != "" {
		return b.spillSummary
	}
	switch b.Type {
	case BlockUser:
		if b.UserLocalShellCmd != "" {
			return "[user] " + terminaltext.TruncateOneLine(b.Content, 36) + " (!shell)"
		}
		summary := strings.TrimSpace(b.Content)
		return "[user] " + terminaltext.TruncateOneLine(summary, 60)
	case BlockAssistant:
		return "[assistant] " + terminaltext.TruncateOneLine(b.Content, 55)
	case BlockThinking:
		return "▸ thinking " + terminaltext.TruncateOneLine(b.Content, 55)
	case BlockToolCall:
		name := sanitizeToolDisplayText(b.ToolName)
		if primary := b.toolCallSummaryMainPart(); primary != "" {
			return "Tool: " + name + " " + terminaltext.TruncateOneLine(primary, 46)
		}
		return "Tool: " + name
	case BlockToolResult:
		prefix := "Result: "
		if b.IsError {
			prefix = "Error: "
		}
		return prefix + terminaltext.TruncateOneLine(b.Content, 60)
	case BlockError:
		return "✗ " + terminaltext.TruncateOneLine(b.Content, 65)
	case BlockBoundaryMarker:
		return "··· " + terminaltext.TruncateOneLine(strings.TrimSpace(b.Content), 58)
	case BlockCompactionSummary:
		return "[context summary] " + terminaltext.TruncateOneLine(b.Content, 50)
	default:
		return terminaltext.TruncateOneLine(b.Content, 70)
	}
}

func (b *Block) searchableTextLower() string {
	if b == nil {
		return ""
	}
	if b.searchTextReady {
		return b.searchTextLower
	}
	var sb strings.Builder
	appendText := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(text)
	}
	switch b.Type {
	case BlockToolCall:
		appendText(b.ToolName)
		appendText(b.Content)
		appendText(b.ResultContent)
		appendText(b.Diff)
		appendText(b.DoneSummary)
		appendText(b.DoneReport)
		appendText(formatToolProgress(b.ToolProgress))
	case BlockCompactionSummary:
		raw := strings.TrimSpace(b.CompactionSummaryRaw)
		if raw != "" {
			appendText(raw)
		} else {
			appendText(b.Content)
		}
	default:
		appendText(b.Content)
		if b.Type == BlockUser && b.UserLocalShellCmd != "" {
			appendText(b.UserLocalShellCmd)
			appendText(b.UserLocalShellResult)
		}
		for _, image := range b.ImageParts {
			appendText(image.FileName)
		}
		for _, name := range b.PDFNames {
			appendText(name)
		}
		for _, ref := range b.FileRefs {
			appendText(ref)
		}
		for _, tp := range b.ThinkingParts {
			appendText(tp)
		}
		for _, translation := range b.ThinkingTranslations {
			appendText(translation.Content)
		}
	}
	b.searchTextLower = strings.ToLower(sb.String())
	b.searchTextReady = true
	return b.searchTextLower
}
