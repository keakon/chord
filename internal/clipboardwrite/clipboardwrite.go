// Package clipboardwrite writes PNG image data to the system clipboard.
//
// Like internal/clipboardread, macOS writes through a short-lived `osascript`
// process so the main Chord process never loads AppKit. Other platforms write
// in-process through golang.design/x/clipboard.
package clipboardwrite

import (
	"bytes"
	"errors"
)

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// WritePNG writes PNG-encoded image bytes to the system clipboard.
func WritePNG(pngData []byte) error {
	if len(pngData) == 0 {
		return errors.New("clipboard image data is empty")
	}
	if !bytes.HasPrefix(pngData, pngSignature) {
		return errors.New("clipboard image data must be PNG")
	}
	return writePNG(pngData)
}
