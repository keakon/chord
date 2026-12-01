package markdownrender

import (
	"strings"
	"testing"

	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func BenchmarkRendererSettledUnmatchedCurrencyDelimiters(b *testing.B) {
	r := New(uitheme.Default())
	content := strings.Repeat("$a ", 4096)
	b.ReportAllocs()
	for b.Loop() {
		r.Render(content, 120)
	}
}
