package convformat

import "testing"

func TestRuntimeNoticeLabelRoundTrip(t *testing.T) {
	for _, kind := range []string{"", "subagent_mailbox", "checkpoint"} {
		label := RuntimeNoticeLabel(kind)
		got, ok := ParseRuntimeNoticeLabel(label)
		if !ok || got != kind {
			t.Fatalf("ParseRuntimeNoticeLabel(%q) = %q, %v; want %q, true", label, got, ok, kind)
		}
	}
	for _, line := range []string{LabelUser, "Runtime notice", "Runtime notice ():", "Runtime notice (a(b)):", "Runtime notice (mailbox)"} {
		if _, ok := ParseRuntimeNoticeLabel(line); ok {
			t.Fatalf("ParseRuntimeNoticeLabel(%q) accepted a non-label line", line)
		}
	}
}
