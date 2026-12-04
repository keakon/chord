package clipboardwrite

import (
	"strings"
	"testing"
)

func TestWritePNGRejectsEmptyAndNonPNG(t *testing.T) {
	if err := WritePNG(nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("WritePNG(nil) error = %v, want empty error", err)
	}
	if err := WritePNG([]byte("not a png")); err == nil || !strings.Contains(err.Error(), "PNG") {
		t.Fatalf("WritePNG(non-png) error = %v, want PNG error", err)
	}
}
