//go:build !darwin

package clipboardwrite

import (
	"context"
	"fmt"
	"time"

	clipboard "golang.design/x/clipboard"
)

const clipboardWriteBudget = 3 * time.Second

var (
	clipboardInit  = clipboard.Init
	clipboardWrite = clipboardWriteImpl
)

func clipboardWriteImpl(ctx context.Context, format clipboard.Format, data []byte) error {
	_, err := clipboard.Write(ctx, format, data)
	return err
}

func writePNG(pngData []byte) error {
	if err := clipboardInit(); err != nil {
		return fmt.Errorf("clipboard image write unavailable: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipboardWriteBudget)
	defer cancel()
	if err := clipboardWrite(ctx, clipboard.FmtImage, pngData); err != nil {
		return fmt.Errorf("write clipboard image: %w", err)
	}
	return nil
}
