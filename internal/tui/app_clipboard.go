package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/atotto/clipboard"
	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/clipboardread"
	"github.com/keakon/chord/internal/clipboardwrite"
	"github.com/keakon/chord/internal/imageutil"
	"github.com/keakon/chord/internal/tui/composer"
)

type clipboardWriteResultMsg struct {
	success string
	failure string
	err     error
}

type clipboardTextMsg string

type clipboardAttachmentReadyMsg struct {
	requestID uint64
	agentID   string
	data      []byte
	mimeType  string
	err       error
}

var (
	clipboardReadAll  = clipboard.ReadAll
	clipboardWriteAll = clipboard.WriteAll
)

// readAttachmentFromClipboard and writeImageToClipboard are variables so tests
// can replace the native clipboard boundaries without touching global OS
// clipboard state. macOS accesses the pasteboard through osascript; the other
// platforms access it in-process.
var (
	readAttachmentFromClipboard = clipboardread.Read
	writeImageToClipboard       = clipboardwrite.WritePNG
)

func copyImagePartToClipboardCmd(part BlockImagePart) tea.Cmd {
	return func() tea.Msg {
		entry, err := imageCache.Lookup(imageSource(part), false)
		if err != nil {
			log.Warnf("copy viewer image lookup failed file=%q error=%v", part.FileName, err)
			return clipboardWriteResultMsg{err: err, failure: "Failed to copy image to clipboard"}
		}
		defer imageCache.EnforceBudget()

		data, err := entry.Raw(imageSource(part))
		if err != nil {
			log.Warnf("copy viewer image read failed file=%q error=%v", part.FileName, err)
			return clipboardWriteResultMsg{err: err, failure: "Failed to copy image to clipboard"}
		}
		pngData, err := imageutil.ToPNG(context.Background(), data, part.MimeType)
		if err != nil {
			log.Warnf("copy viewer image encode failed file=%q error=%v", part.FileName, err)
			return clipboardWriteResultMsg{err: err, failure: "Failed to copy image to clipboard"}
		}
		if err := writeImageToClipboard(pngData); err != nil {
			log.Warnf("copy viewer image clipboard write failed file=%q error=%v", part.FileName, err)
			return clipboardWriteResultMsg{err: err, failure: "Failed to copy image to clipboard"}
		}
		return clipboardWriteResultMsg{success: "Image copied to clipboard"}
	}
}

// clipboardTerminalOnlyNotice reports a copy that reached only the terminal:
// the OSC 52 sequence was sent, but the system clipboard could not be written.
// The terminal does not acknowledge OSC 52, so the copy is neither confirmed
// nor reported as failed.
const clipboardTerminalOnlyNotice = "Sent to the terminal clipboard; the system clipboard is unavailable"

// writeClipboardCmd copies text through both clipboard paths: the terminal's
// OSC 52 sequence, which works over SSH, and the system clipboard. Only a
// system clipboard write reports success; when it fails the copy may still
// have reached the terminal, so the result says that instead of failing.
func writeClipboardCmd(text, success string) tea.Cmd {
	return tea.Sequence(
		tea.SetClipboard(text),
		func() tea.Msg {
			if err := clipboardWriteAll(text); err != nil {
				log.Debugf("system clipboard write failed; copy sent through the terminal only error=%v", err)
				return clipboardWriteResultMsg{success: clipboardTerminalOnlyNotice}
			}
			return clipboardWriteResultMsg{success: success}
		},
	)
}

func readClipboardTextMsg() tea.Msg {
	text, err := clipboardReadAll()
	if err != nil || text == "" {
		return nil
	}
	return clipboardTextMsg(text)
}

func pasteTextFromClipboard() tea.Cmd {
	return func() tea.Msg {
		return readClipboardTextMsg()
	}
}

func attachmentFromImagePath(path string, index int) (Attachment, error) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return Attachment{}, fmt.Errorf("empty attachment path")
	}
	data, mimeType, err := imageutil.ReadAttachmentFile(context.Background(), cleanPath)
	if err != nil {
		return Attachment{}, err
	}
	fileName := filepath.Base(cleanPath)
	if fileName == "." || fileName == string(filepath.Separator) || strings.TrimSpace(fileName) == "" {
		fileName = fmt.Sprintf("attachment%d%s", index, composer.AttachmentExtForMimeType(mimeType))
	}
	return Attachment{
		FileName:  fileName,
		MimeType:  mimeType,
		Data:      data,
		ImagePath: cleanPath,
	}, nil
}

func pasteAttachmentFromPath(path string, index int) tea.Msg {
	attachment, err := attachmentFromImagePath(path, index)
	if err != nil {
		return attachmentReadyMsg{err: fmt.Errorf("failed to read attachment: %w", err)}
	}
	return attachmentReadyMsg{attachment: attachment}
}

func (m *Model) pasteAttachmentFromClipboard() tea.Cmd {
	if m.clipboardAttachmentPending {
		return m.enqueueToast("Already reading a clipboard attachment", "info")
	}
	if len(m.attachments) >= maxInlineImageAttachments {
		return m.enqueueToast(fmt.Sprintf("max %d attachments supported", maxInlineImageAttachments), "warn")
	}

	m.clipboardAttachmentSeq++
	requestID := m.clipboardAttachmentSeq
	agentID := m.focusedAgentID
	m.clipboardAttachmentPending = true
	m.clipboardAttachmentAgentID = agentID
	m.clipboardPasteSuppressUntil = time.Now().Add(150 * time.Millisecond)
	return func() tea.Msg {
		data, mimeType, err := readAttachmentFromClipboard()
		return clipboardAttachmentReadyMsg{
			requestID: requestID,
			agentID:   agentID,
			data:      data,
			mimeType:  mimeType,
			err:       err,
		}
	}
}

func (m *Model) cancelClipboardAttachmentPaste() {
	if !m.clipboardAttachmentPending {
		return
	}
	m.clipboardAttachmentPending = false
	m.clipboardAttachmentAgentID = ""
	m.clipboardAttachmentSeq++
}

func (m *Model) handleClipboardAttachmentReady(msg clipboardAttachmentReadyMsg) tea.Cmd {
	defer m.beginComposerEdit(false)()
	if !m.clipboardAttachmentPending || msg.requestID != m.clipboardAttachmentSeq {
		return nil
	}
	m.clipboardAttachmentPending = false
	m.clipboardAttachmentAgentID = ""
	if m.takeoverInputFrozen() {
		return m.enqueueToast("Attachment was not added while a session transfer is active", "warn")
	}
	if msg.agentID != m.focusedAgentID {
		return m.enqueueToast("Clipboard attachment was not added because the active composer changed", "warn")
	}
	if msg.err != nil {
		return m.enqueueToast(msg.err.Error(), "warn")
	}

	attachment := Attachment{MimeType: msg.mimeType, Data: msg.data}
	if msg.mimeType == "application/pdf" {
		attachment.FileName = fmt.Sprintf("attachment%d.pdf", len(m.attachments)+1)
		return m.handleAttachmentReadyMsg(attachmentReadyMsg{attachment: attachment})
	}

	imageOrdinal := m.nextInlineImageOrdinal()
	attachment.FileName = fmt.Sprintf("image%d%s", imageOrdinal, composer.AttachmentExtForMimeType(msg.mimeType))
	m.input.ClearSelection()
	placeholderRaw := composer.ImagePlaceholder(imageOrdinal)
	m.input.InsertImagePlaceholderWithDisplay(imageOrdinal, attachmentReferenceText(attachment))
	m.input.SyncHeight()
	syncCmd := m.syncAtMentionIfOpen()
	m.recalcViewportSize()
	return tea.Batch(syncCmd, m.handleAttachmentReadyMsg(attachmentReadyMsg{
		attachment:                attachment,
		inlineImagePlaceholderRaw: placeholderRaw,
	}))
}

func writeStatusPathClipboardCmd(text string) tea.Cmd {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return writeClipboardCmd(filepath.Clean(text), "Path copied to clipboard")
}

func writeStatusSessionClipboardCmd(text string) tea.Cmd {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return writeClipboardCmd(text, "Session ID copied to clipboard")
}

func writeStatusSessionPathClipboardCmd(text string) tea.Cmd {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	return writeClipboardCmd(filepath.Clean(text), "Session path copied to clipboard")
}
