package tui

import (
	"testing"

	"github.com/keakon/chord/internal/tools"
)

func TestReadArtifactHeaderShowsArtifactIDAndPagingOptions(t *testing.T) {
	tests := []struct {
		name   string
		args   string
		main   string
		gray   string
		params string
	}{
		{
			name:   "artifact id with options",
			args:   `{"artifact_id":"7","offset":1,"limit":50,"byte_offset":16,"byte_limit":4096}`,
			main:   "7",
			gray:   "(limit=50, byte_offset=16, byte_limit=4096)",
			params: "7 (limit=50, byte_offset=16, byte_limit=4096)",
		},
		{
			name:   "non-default offset",
			args:   `{"artifact_id":"7","offset":3}`,
			main:   "7",
			gray:   "(offset=3)",
			params: "7 (offset=3)",
		},
		{
			name:   "default offset hidden",
			args:   `{"artifact_id":"7","offset":0}`,
			main:   "7",
			gray:   "",
			params: "7",
		},
		{
			name:   "path fallback",
			args:   `{"path":"artifacts/report.md","limit":20}`,
			main:   "artifacts/report.md",
			gray:   "(limit=20)",
			params: "artifacts/report.md (limit=20)",
		},
		{
			name:   "rel path fallback",
			args:   `{"rel_path":"artifacts/report.md"}`,
			main:   "artifacts/report.md",
			gray:   "",
			params: "artifacts/report.md",
		},
		{
			name:   "artifact id takes precedence",
			args:   `{"artifact_id":"7","path":"artifacts/report.md"}`,
			main:   "7",
			gray:   "",
			params: "7",
		},
		{
			name:   "expected digest",
			args:   `{"artifact_id":"7","expected_sha256":"abc"}`,
			main:   "7",
			gray:   "(expected_sha256=abc)",
			params: "7 (expected_sha256=abc)",
		},
		{
			name:   "missing subject",
			args:   `{"limit":50}`,
			main:   "",
			gray:   "",
			params: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys, vals := parseToolArgs(tt.args)
			mainPart, grayPart := formatToolHeaderPartsWithParsed(tools.NameReadArtifact, keys, vals)
			if mainPart != tt.main || grayPart != tt.gray {
				t.Fatalf("header parts = (%q, %q), want (%q, %q)", mainPart, grayPart, tt.main, tt.gray)
			}
			if got := formatToolHeaderParamsWithParsed(tools.NameReadArtifact, keys, vals); got != tt.params {
				t.Fatalf("header params = %q, want %q", got, tt.params)
			}
		})
	}
}

func TestConfirmSummaryLabelsArtifactID(t *testing.T) {
	if got := confirmFieldLabel("artifact_id"); got != "Artifact" {
		t.Fatalf("confirmFieldLabel(artifact_id) = %q, want Artifact", got)
	}
}
