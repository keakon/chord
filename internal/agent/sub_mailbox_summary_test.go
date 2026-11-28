package agent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateMailboxReplySummaryPreservesUTF8Boundary(t *testing.T) {
	const maxLen = 240
	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "fits byte limit",
			text: strings.Repeat("a", maxLen-3) + "汉",
			want: strings.Repeat("a", maxLen-3) + "汉",
		},
		{
			name: "limit splits multibyte rune",
			text: strings.Repeat("a", maxLen-1) + "汉tail",
			want: strings.Repeat("a", maxLen-1) + "...",
		},
		{
			name: "limit ends at rune boundary",
			text: strings.Repeat("a", maxLen-3) + "汉tail",
			want: strings.Repeat("a", maxLen-3) + "汉...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateMailboxReplySummary(tt.text)
			if got != tt.want {
				t.Fatalf("truncateMailboxReplySummary() = %q, want %q", got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncateMailboxReplySummary() returned invalid UTF-8: %q", got)
			}
		})
	}
}
