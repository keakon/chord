//go:build darwin

package clipboardwrite

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/keakon/golog/log"
)

// osascriptPath is the system JXA runner. The absolute path keeps a hijacked
// PATH from standing in for it.
const osascriptPath = "/usr/bin/osascript"

var (
	writeTimeout = 3500 * time.Millisecond
	waitDelay    = 500 * time.Millisecond
)

const writerScript = `ObjC.import('AppKit');
ObjC.import('Foundation');

function writeImage() {
	const data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
	if (!data || Number(data.length) === 0) {
		throw new Error('empty image payload');
	}
	const pasteboard = $.NSPasteboard.generalPasteboard;
	pasteboard.clearContents;
	if (!pasteboard.setDataForType(data, $.NSPasteboardTypePNG)) {
		throw new Error('failed to write PNG to pasteboard');
	}
}

writeImage();
`

// newWriterCommand prepares the JXA writer. It is a variable so tests can run a
// stand-in process.
var newWriterCommand = func(ctx context.Context) *exec.Cmd {
	return exec.CommandContext(ctx, osascriptPath, "-l", "JavaScript", "-e", writerScript)
}

func writePNG(pngData []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()

	cmd := newWriterCommand(ctx)
	cmd.WaitDelay = waitDelay
	cmd.Stdin = bytes.NewReader(pngData)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return writerError(ctx, err, stderr.String())
	}
	return nil
}

func writerError(ctx context.Context, runErr error, stderr string) error {
	detail := strings.TrimSpace(stderr)
	if ctx.Err() != nil {
		log.Warnf("clipboard image writer timed out after %v error=%v stderr=%q", writeTimeout, runErr, detail)
		return fmt.Errorf("writing the clipboard image timed out: %w", ctx.Err())
	}
	log.Warnf("clipboard image writer failed error=%v stderr=%q", runErr, detail)
	return fmt.Errorf("clipboard image write unavailable: %w", runErr)
}
