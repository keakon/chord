package tools

import "testing"

func TestIsCanonicalArtifactPath(t *testing.T) {
	for _, path := range []string{
		"artifacts/report.md",
		"images/chart.png",
	} {
		if !IsCanonicalArtifactPath(path) {
			t.Errorf("IsCanonicalArtifactPath(%q) = false, want true", path)
		}
	}
	for _, path := range []string{
		"",
		".",
		"..",
		"../report.md",
		"artifacts/../report.md",
		"artifacts//report.md",
		"artifacts/./report.md",
		`artifacts/..\..\outside.md`,
		"C:/artifacts/outside.md",
		"/artifacts/outside.md",
		"artifacts/report.md\x00suffix",
		" artifacts/report.md",
		"artifacts/report.md ",
	} {
		if IsCanonicalArtifactPath(path) {
			t.Errorf("IsCanonicalArtifactPath(%q) = true, want false", path)
		}
	}
}
