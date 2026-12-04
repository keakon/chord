package tui

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

// defaultViewportHotBytes is the hot-payload target, not a hard cap. It bounds
// the payload and derived render caches of blocks outside the visible window;
// returning to a spilled block pays a disk read and a full re-render. Blocks
// larger than 4 MiB are exempt from spilling (see blockTooLargeToSpill), so the
// resident hot payload can settle above this value whenever such a block is in
// the transcript.
const defaultViewportHotBytes int64 = 8 << 20

type BlockSpillRef struct {
	File   string
	Offset int64
	Length int64
}

type ViewportSpillStore struct {
	mu         sync.Mutex
	file       *os.File
	path       string
	cleanupDir string
}

func newViewportSpillStore() (*ViewportSpillStore, error) {
	dir, err := os.MkdirTemp("", "chord-viewport-")
	if err != nil {
		return nil, err
	}
	return newViewportSpillStoreAt(filepath.Join(dir, "spill.log"), dir)
}

func newViewportSpillStoreAt(path string, cleanupDir string) (*ViewportSpillStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("spill path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &ViewportSpillStore{file: f, path: path, cleanupDir: cleanupDir}, nil
}

func (s *ViewportSpillStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	file := s.file
	cleanupDir := s.cleanupDir
	s.file = nil
	s.cleanupDir = ""
	s.mu.Unlock()

	var firstErr error
	if file != nil {
		if err := file.Close(); err != nil {
			firstErr = err
		}
	}
	if cleanupDir != "" {
		if err := os.RemoveAll(cleanupDir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *ViewportSpillStore) Append(block *Block) (*BlockSpillRef, error) {
	if s == nil || s.file == nil || block == nil {
		return nil, fmt.Errorf("spill store unavailable")
	}

	payloadBlock := *block
	payloadBlock.spillRef = nil
	payloadBlock.spillStore = nil
	payloadBlock.spillSummary = ""
	payloadBlock.spillLineCounts = nil
	payloadBlock.spillCold = false
	payloadBlock.spillIdentityKey = ""
	payloadBlock.lastAccess = 0
	payloadBlock.mdCache = nil
	payloadBlock.mdCacheWidth = 0
	payloadBlock.mdCacheContent = ""
	payloadBlock.mdCacheThemeVersion = 0
	payloadBlock.lineCache = nil
	payloadBlock.lineCacheWidth = 0
	payloadBlock.lineCountCache = 0
	payloadBlock.searchTextLower = ""
	payloadBlock.searchTextReady = false
	payloadBlock.searchMatchQueryLower = ""
	payloadBlock.searchMatchWidth = 0
	payloadBlock.searchMatchOffset = 0
	payloadBlock.searchMatchFound = false
	payloadBlock.searchMatchReady = false
	payloadBlock.streamTailRaw = ""
	payloadBlock.streamTailWidth = 0
	payloadBlock.streamTailLines = nil
	payloadBlock.streamTailSyntheticPrefixWidths = nil
	payloadBlock.streamTailSoftWrapContinuations = nil

	payload, err := jsonx.Marshal(&payloadBlock)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	offset, err := s.file.Seek(0, 2)
	if err != nil {
		return nil, err
	}

	var header [8]byte
	binary.LittleEndian.PutUint64(header[:], uint64(len(payload)))
	if _, err := s.file.Write(header[:]); err != nil {
		return nil, err
	}
	if _, err := s.file.Write(payload); err != nil {
		return nil, err
	}
	return &BlockSpillRef{
		File:   s.path,
		Offset: offset + 8,
		Length: int64(len(payload)),
	}, nil
}

func (s *ViewportSpillStore) Load(ref *BlockSpillRef) (*Block, error) {
	if s == nil || ref == nil {
		return nil, fmt.Errorf("spill ref unavailable")
	}
	data := make([]byte, ref.Length)

	s.mu.Lock()
	defer s.mu.Unlock()

	f := s.file
	if f == nil || s.path != ref.File {
		var err error
		f, err = os.Open(ref.File)
		if err != nil {
			return nil, err
		}
		defer f.Close()
	}

	if _, err := f.ReadAt(data, ref.Offset); err != nil {
		return nil, err
	}

	var block Block
	if err := json.Unmarshal(data, &block); err != nil {
		return nil, err
	}
	return &block, nil
}

func (b *Block) ensureMaterialized() error {
	if b == nil || !b.spillCold || b.spillStore == nil || b.spillRef == nil {
		return nil
	}

	loaded, err := b.spillStore.Load(b.spillRef)
	if err != nil {
		if b.tryRecoverFromSpillFailure() {
			return nil
		}
		if b.spillSummary == "" {
			b.spillSummary = b.fallbackSummary()
		}
		b.Content = b.spillSummary + "\n(content unavailable)"
		b.spillCold = false
		b.hotBytesMemoValid = false
		return err
	}

	preserveMutableBlockState(b, loaded)
	loaded.displayWorkingDir = b.displayWorkingDir
	loaded.errorHint = b.errorHint
	loaded.spillRef = b.spillRef
	loaded.spillStore = b.spillStore
	loaded.spillSummary = b.spillSummary
	loaded.spillLineCounts = b.spillLineCounts
	loaded.spillRecover = b.spillRecover
	loaded.spillCold = false
	loaded.renderLineCountChanged = b.renderLineCountChanged
	loaded.lastAccess = b.lastAccess
	*b = *loaded
	return nil
}

func (b *Block) inspectionBlock() (*Block, bool) {
	if b == nil || !b.spillCold || b.spillStore == nil || b.spillRef == nil {
		return b, false
	}
	loaded, err := b.spillStore.Load(b.spillRef)
	if err != nil {
		if b.tryRecoverFromSpillFailure() {
			return b, false
		}
		return b, false
	}
	preserveMutableBlockState(b, loaded)
	loaded.displayWorkingDir = b.displayWorkingDir
	loaded.errorHint = b.errorHint
	loaded.spillStore = b.spillStore
	loaded.spillSummary = b.spillSummary
	loaded.spillLineCounts = b.spillLineCounts
	loaded.spillRecover = b.spillRecover
	return loaded, true
}

func (b *Block) tryRecoverFromSpillFailure() bool {
	if b == nil || b.spillRecover == nil {
		return false
	}
	recovered := b.spillRecover(b.ID)
	if recovered == nil {
		return false
	}
	*b = *recovered
	return true
}

func preserveMutableBlockState(src, dst *Block) {
	dst.Focused = src.Focused
	copyMutableBlockViewState(dst, src)
	dst.CompactionSummaryRaw = src.CompactionSummaryRaw
	dst.CompactionSummaryMode = src.CompactionSummaryMode
	dst.CompactionManual = src.CompactionManual
}

// estimatedHotBytes reports the unloadable hot payload: the bytes of the fields
// spillBlock clears. It is not the block's real memory footprint — residentBytes
// covers that. The invariant that matters is one-directional: every field
// counted here must be released by spillBlock, otherwise v.hotBytes subtracts
// bytes that are still held and the budget understates real usage.
//
// Deliberately excluded because spillBlock keeps them resident: UserLocalShellCmd,
// DoneSummary (both feed fallbackSummary), the small ImageParts metadata
// (FileName/ImagePath/MimeType), ImageParts[].Data, FileRefs and DeliveredFiles.
// The last two are activation targets: a cold block is never materialized just
// because the user pressed Enter on it, so clearing them would silently break
// "open the delivered file" and image viewing rather than save real payload.
func (b *Block) estimatedHotBytes() int64 {
	if b == nil || b.spillCold {
		return 0
	}
	// A newly decoded packed window changes this block's hot footprint; drop
	// the memo once per decode instead of on every packed render call.
	if b.packedRender != nil && b.packedRender.hotDirty {
		b.packedRender.hotDirty = false
		b.hotBytesMemoValid = false
	}
	if b.hotBytesMemoValid {
		return b.hotBytesMemo
	}
	var total int
	total += b.packedRender.bytes()
	total += len(b.Content)
	total += len(b.ResultContent)
	total += len(b.Diff)
	total += len(b.UserLocalShellResult)
	total += len(b.RawArgs)
	total += len(b.ResultPayload)
	for _, note := range b.ResultNotes {
		total += len(note)
	}
	total += len(b.DoneReport)
	total += len(b.BackgroundCopyContent)
	for _, part := range b.ThinkingParts {
		total += len(part)
	}
	total += len(b.streamSettledRaw)
	total += len(b.streamTailRaw)
	total += len(b.streamCardHeadBody)
	total += len(b.streamingPatchText)
	total += len(b.patchPreviewText)
	total += len(b.previewRenderedPatch)
	total += len(b.streamingPatchLineStarts) * 8
	total += len(b.streamingPatchLineStates) * 2
	total += len(b.streamingPatchLineBoundaries)
	total += len(b.streamingPatchLineRowOffsets) * 8
	for _, line := range b.previewRenderedLines {
		total += len(line)
	}
	total += len(b.previewRenderedBoundaries)
	for _, line := range b.mdCache {
		total += len(line)
	}
	total += len(b.searchTextLower)
	total += len(b.searchMatchQueryLower)
	for _, line := range b.streamSettledLines {
		total += len(line)
	}
	for _, line := range b.streamSettledPrefixedLines {
		total += len(line)
	}
	for _, line := range b.streamTailLines {
		total += len(line)
	}
	for _, line := range b.streamCardHeadLines {
		total += len(line)
	}
	for i := range b.thinkingStreamSettled {
		cache := &b.thinkingStreamSettled[i]
		total += cache.headings.CacheBytes()
		for _, line := range cache.lines {
			total += len(line)
		}
		for _, line := range cache.tailLines {
			total += len(line)
		}
		for _, line := range cache.styledLines {
			total += len(line)
		}
	}
	for _, line := range b.lineCache {
		total += len(line)
	}
	if b.lineCountCache > 0 {
		total += b.lineCountCache * 4
	}
	for _, line := range b.viewportCache {
		total += len(line)
	}
	if b.virtualAssistant != nil {
		total += int(b.virtualAssistant.hotBytes())
	}
	total += b.codeHL.RenderCacheBytes()
	for _, hl := range b.diffSectionHL {
		total += hl.RenderCacheBytes()
	}
	total += b.previewHL.RenderCacheBytes()
	total += b.richMarkdownHL.RenderCacheBytes()
	for _, hl := range b.compactionSectionHL {
		total += hl.RenderCacheBytes()
	}
	if total < 512 {
		total = 512
	}
	b.hotBytesMemo = int64(total)
	b.hotBytesMemoValid = true
	return b.hotBytesMemo
}

// residentBytes estimates every large byte field the block still holds. It is a
// strict superset of estimatedHotBytes: hot bytes are the part spillBlock
// reclaims, while this total also counts the fields spillBlock leaves in place
// (UserLocalShellCmd, DoneSummary, ImageParts, FileRefs, DeliveredFiles, the
// spill summary, compaction history, and translated thinking). Diagnostics
// only — the hot budget must keep using estimatedHotBytes, or it would stop
// bounding reclaimable memory.
func (b *Block) residentBytes() int64 {
	if b == nil {
		return 0
	}
	total := b.estimatedHotBytes()
	total += int64(len(b.UserLocalShellCmd))
	total += int64(len(b.DoneSummary))
	total += int64(len(b.CompactionSummaryRaw))
	for _, translation := range b.ThinkingTranslations {
		total += int64(len(translation.TargetLang) + len(translation.Content) + len(translation.OriginalHash))
	}
	total += int64(len(b.toolArgsCacheToolName) + len(b.toolArgsCacheContent))
	for _, key := range b.toolArgsCacheKeys {
		total += int64(len(key))
	}
	for key, value := range b.toolArgsCacheVals {
		total += int64(len(key) + len(value))
	}
	total += int64(len(b.toolHeaderCacheToolName) + len(b.toolHeaderCacheContent))
	total += int64(len(b.toolHeaderCacheHeaderParams) + len(b.toolHeaderCacheHeaderMain) + len(b.toolHeaderCacheHeaderGray))
	total += int64(len(b.toolHeaderCacheCollapsedMain) + len(b.toolHeaderCacheCollapsedGray))
	for _, line := range b.toolHeaderCacheParamLines {
		total += int64(len(line))
	}
	if b.streamContentBuilder != nil {
		total += int64(len(b.streamContentBuilder.String()))
	}
	for _, img := range b.ImageParts {
		total += int64(len(img.FileName) + len(img.ImagePath) + len(img.MimeType))
		total += int64(len(img.Data))
	}
	for _, name := range b.PDFNames {
		total += int64(len(name))
	}
	for _, ref := range b.FileRefs {
		total += int64(len(ref))
	}
	for _, file := range b.DeliveredFiles {
		total += int64(len(file.ID) + len(file.DisplayName) + len(file.Description) + len(file.MIME) + len(file.SHA256))
	}
	total += int64(len(b.spillSummary))
	return total
}

func (b *Block) fallbackSummary() string {
	if b == nil {
		return ""
	}
	if b.spillSummary != "" {
		return b.spillSummary
	}
	switch {
	case b.ToolName != "":
		return "Tool: " + b.ToolName
	case b.DoneSummary != "":
		return b.DoneSummary
	case b.Content != "":
		return terminaltext.TruncateOneLine(strings.TrimSpace(b.Content), 60)
	default:
		return "(empty block)"
	}
}

func (v *Viewport) spillBlock(block *Block) bool {
	return v.spillBlockWithMeasure(block, true)
}

// spillBlockForIdle is the idle-sweep variant: it preserves an existing line
// count but does not render the whole block just to measure it. A missing
// count is filled on demand if the block becomes visible again.
func (v *Viewport) spillBlockForIdle(block *Block) bool {
	return v.spillBlockWithMeasure(block, false)
}

func (v *Viewport) spillBlockWithMeasure(block *Block, measureLineCount bool) bool {
	if v.spill == nil || block == nil || block.spillCold {
		return false
	}
	sizeBefore, ok := spillBlockPayload(block, v.spill, v.width, measureLineCount)
	sizeAfter := block.estimatedHotBytes()
	if sizeAfter > sizeBefore {
		// A failed spill may still have created caches while measuring; the
		// viewport total never counted them, so account for them without
		// subtracting anything the block still holds.
		v.hotBytes += sizeAfter - sizeBefore
	}
	if !ok {
		return false
	}
	v.hotBytes -= sizeBefore
	if v.hotBytes < 0 {
		v.hotBytes = 0
	}
	return true
}

// spillBlockPayload serializes block into store and clears every field the hot
// budget counts, returning the hot bytes the block held before the spill. The
// caller owns the byte accounting. measureLineCount records a rendered count
// for width before the content is cleared; the deferred archive already keeps
// per-width counts in its metadata and passes false so spilling a hidden card
// never pays a full card assembly.
func spillBlockPayload(block *Block, store *ViewportSpillStore, width int, measureLineCount bool) (int64, bool) {
	if store == nil || block == nil || block.spillCold {
		return 0, false
	}
	if block.spillSummary == "" {
		block.spillSummary = block.Summary()
	}
	if block.spillLineCounts == nil {
		block.spillLineCounts = make(map[int]int)
	}
	sizeBefore := block.estimatedHotBytes()
	if block.lineCacheWidth > 0 && len(block.lineCache) > 0 {
		block.spillLineCounts[block.lineCacheWidth] = block.lineCountCache
	}
	if measureLineCount && width > 0 {
		if block.lineCountCache > 0 && block.lineCacheWidth == width {
			// The count survives a derived-cache release; reusing it avoids a
			// whole-block re-render just to spill content that is about to be
			// written out.
			block.spillLineCounts[width] = block.lineCountCache
		} else {
			block.spillLineCounts[width] = block.LineCount(width)
		}
	}

	ref, err := store.Append(block)
	if err != nil {
		return 0, false
	}
	block.spillRef = ref
	block.spillStore = store
	// Capture the identity before clearing Content so a later transcript
	// rebuild can still pair this cold card with its rebuilt counterpart.
	block.spillIdentityKey = rebuiltBlockIdentityKey(block)
	block.spillCold = true
	block.Content = ""
	block.ResultContent = ""
	block.Diff = ""
	block.UserLocalShellResult = ""
	block.RawArgs = ""
	block.ResultPayload = ""
	block.ResultNotes = nil
	block.DoneReport = ""
	block.BackgroundCopyContent = ""
	block.BackgroundHeadlineLines = nil
	block.ThinkingParts = nil
	block.streamContentBuilder = nil
	block.bodyVisibilityKey = ""
	block.bodyVisibilityValid = false
	block.InvalidateStreamingSettledCache()
	block.thinkingStreamSettled = nil
	block.clearApplyPatchPreviewMemo()
	block.toolArgsCacheToolName = ""
	block.toolArgsCacheContent = ""
	block.toolArgsCacheKeys = nil
	block.toolArgsCacheVals = nil
	block.toolHeaderCacheToolName = ""
	block.toolHeaderCacheContent = ""
	block.toolHeaderCacheHeaderParams = ""
	block.toolHeaderCacheHeaderMain = ""
	block.toolHeaderCacheHeaderGray = ""
	block.toolHeaderCacheCollapsedMain = ""
	block.toolHeaderCacheCollapsedGray = ""
	block.toolHeaderCacheParamLines = nil
	block.virtualAssistant = nil
	block.renderSyntheticPrefixWidthsStart = 0
	block.mdCache = nil
	block.mdCacheWidth = 0
	block.mdCacheContent = ""
	block.mdCacheThemeVersion = 0
	block.lineCache = nil
	block.packedRender = nil
	block.lineCacheWidth = 0
	block.lineCountCache = 0
	block.searchTextLower = ""
	block.searchTextReady = false
	block.searchMatchQueryLower = ""
	block.searchMatchWidth = 0
	block.searchMatchOffset = 0
	block.searchMatchFound = false
	block.searchMatchReady = false
	block.viewportCache = nil
	block.viewportCacheWidth = 0
	block.codeHL = nil
	block.diffSectionHL = nil
	block.previewHL = nil
	block.richMarkdownHL = nil
	block.compactionSectionHL = nil
	return sizeBefore, true
}
