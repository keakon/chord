package reasoningtext

import (
	"strings"
	"testing"
)

func TestNormalizeReasoningSummaryHeadings(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "headings concatenated without separator",
			in:   "**Reviewing the config****Checking the loader**",
			want: "**Reviewing the config**\n\n**Checking the loader**",
		},
		{
			name: "following heading carries an underscore and parentheses",
			in:   "**Checking the loader****Reviewing native_thinking flag (off) handling**",
			want: "**Checking the loader**\n\n**Reviewing native_thinking flag (off) handling**",
		},
		{
			name: "following heading carries a slash and a code span",
			in:   "**Auditing (v2) naming****Checking path/legacy `cfg.X` names**",
			want: "**Auditing (v2) naming**\n\n**Checking path/legacy `cfg.X` names**",
		},
		{
			name: "heading glued to the previous token",
			in:   "Nothing left to do.**Planning the next step**",
			want: "Nothing left to do.\n\n**Planning the next step**",
		},
		{
			name: "heading behind a single newline",
			in:   "Nothing left to do.\n**Planning the next step**",
			want: "Nothing left to do.\n\n**Planning the next step**",
		},
		{
			name: "several glued headings",
			in:   "**First****Second****Third**",
			want: "**First**\n\n**Second**\n\n**Third**",
		},
		{
			name: "glued CJK headings split",
			in:   "**检查配置****检查加载器**",
			want: "**检查配置**\n\n**检查加载器**",
		},
		{
			name: "two-rune Latin heading is long enough as the prefix side",
			in:   "**AI****Ops**",
			want: "**AI**\n\n**Ops**",
		},
		{
			name: "very short following heading stays one run",
			in:   "**AI****OK**",
			want: "**AI****OK**",
		},
		{
			name: "following heading starts with CJK and contains Latin and digits",
			in:   "**检查配置****正在核对编号ABC123配置**",
			want: "**检查配置**\n\n**正在核对编号ABC123配置**",
		},
		{
			name: "inline CJK and Latin emphasis stays inline",
			in:   "检查**重要 API**内容",
			want: "检查**重要 API**内容",
		},
		{
			name: "inline CJK and Latin emphasis before a heading stays inline",
			in:   "这是**重要 API****检查配置**",
			want: "这是**重要 API**\n\n**检查配置**",
		},
		{
			name: "headings already separated",
			in:   "**First**\n\n**Second**",
			want: "**First**\n\n**Second**",
		},
		{
			name: "inline bold keeps its place",
			in:   "Keep the **important** part.",
			want: "Keep the **important** part.",
		},
		{
			name: "lowercase inline span is not a heading",
			in:   "word**bold**",
			want: "word**bold**",
		},
		{
			name: "inline span with an underscore stays inline",
			in:   "set the **draft_mode** flag first",
			want: "set the **draft_mode** flag first",
		},
		{
			name: "cjk inline bold stays inline",
			in:   "这是**重要**内容",
			want: "这是**重要**内容",
		},
		{
			name: "cjk heading glued to body is split",
			in:   "这是**重要**",
			want: "这是\n\n**重要**",
		},
		{
			name: "short heading glued to the following word stays inline",
			in:   "**API**Returns",
			want: "**API**Returns",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeHeadings(tt.in); got != tt.want {
				t.Fatalf("NormalizeHeadings(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestNormalizeReasoningSummaryHeadings_ShortChainTerminatesUnchanged pins the
// fixpoint bound: a chain too short to match any heading rule returns as-is
// instead of looping.
func TestNormalizeReasoningSummaryHeadings_ShortChainTerminatesUnchanged(t *testing.T) {
	in := "**A****B****C**"
	if got := NormalizeHeadings(in); got != in {
		t.Fatalf("NormalizeHeadings(%q) = %q, want unchanged", in, got)
	}
}

func TestNormalizeStreamingReasoningSummaryHeadings(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "trailing cjk bold waits for its terminator", in: "检查**配置**", want: "检查**配置**"},
		{name: "cjk bold followed by text stays inline", in: "检查**配置**文件", want: "检查**配置**文件"},
		{name: "cjk heading closed by a newline splits", in: "检查**配置**\n", want: "检查\n\n**配置**\n"},
		{name: "chained heading splits before its closing delimiter", in: "**First****Second", want: "**First**\n\n**Second"},
		{name: "short trailing heading waits", in: "**AI****OK", want: "**AI****OK"},
		{name: "leading bold delimiter run is not a heading chain", in: "****Checking heading parsing", want: "****Checking heading parsing"},
		{name: "glued heading closed by a newline splits", in: "**First****Second**\n", want: "**First**\n\n**Second**\n"},
		{name: "last heading of a chain waits", in: "Done.**Planning the next step**", want: "Done.**Planning the next step**"},
		{name: "heading chain splits before its last heading closes", in: "Done.**Planning the next step****Checking", want: "Done.\n\n**Planning the next step**\n\n**Checking"},
		{name: "mixed CJK heading chain splits as it streams", in: "**检查配置****正在核对编号ABC123配置", want: "**检查配置**\n\n**正在核对编号ABC123配置"},
		{name: "inline CJK and Latin emphasis before a streamed heading stays inline", in: "这是**重要 API****检查配置", want: "这是**重要 API**\n\n**检查配置"},
		{name: "mixed CJK heading closed by the next heading splits", in: "**检查配置****正在核对编号ABC123配置****Checking history**", want: "**检查配置**\n\n**正在核对编号ABC123配置**\n\n**Checking history**"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeStreamingHeadings(tt.in); got != tt.want {
				t.Fatalf("NormalizeStreamingHeadings(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestNormalizeStreamingReasoningSummaryHeadings_BreaksNeverRetract pins the
// streaming property the TUI relies on: feeding the text rune by rune, every
// paragraph boundary produced for a prefix stays in place once more text
// arrives, so the settled part of a streaming thinking card never regresses.
func TestNormalizeStreamingReasoningSummaryHeadings_BreaksNeverRetract(t *testing.T) {
	samples := []string{
		"检查**配置**文件，然后继续。**检查加载器**\n正文**第二节**\n\n结尾",
		"**Reviewing the config****Checking the loader****Planning next**\nBody text.\n**Wrapping up**",
		"Nothing left to do.\n**Planning the next step**\n\nKeep the **important** part.**API**Returns",
		"这是**重要**内容。这是**重要**\n**AI****Ops**\n",
		"这是**重要 API****检查配置****正在核对编号ABC123配置**",
		"****Checking heading parsing",
	}
	for _, sample := range samples {
		prevSettled := ""
		for i := range sample {
			if i == 0 {
				continue
			}
			got := NormalizeStreamingHeadings(sample[:i])
			if !strings.HasPrefix(got, prevSettled) {
				t.Fatalf("prefix %q: normalized %q dropped settled prefix %q", sample[:i], got, prevSettled)
			}
			if cut := strings.LastIndex(got, "\n\n"); cut >= 0 {
				prevSettled = got[:cut+2]
			}
		}
		final := NormalizeHeadings(sample)
		if !strings.HasPrefix(final, prevSettled) {
			t.Fatalf("final %q dropped settled prefix %q", final, prevSettled)
		}
	}
}
