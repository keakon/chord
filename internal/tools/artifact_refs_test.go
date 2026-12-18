package tools

import "testing"

func TestNormalizeArtifactRefsDeduplicatesOnlyCompleteIdentity(t *testing.T) {
	refs := []ArtifactRef{
		{ID: "same", Type: "report", RelPath: "artifacts/one.md", SHA256: "ABC"},
		{ID: "same", Type: "report", RelPath: "artifacts/one.md", SHA256: "def"},
		{ID: "same", Type: "report", RelPath: "artifacts/two.md", SHA256: "abc"},
		{ID: "same", Type: "summary", RelPath: "artifacts/one.md", SHA256: "abc"},
		{ID: "same", Type: "report", RelPath: "artifacts/one.md", SHA256: "abc"},
	}

	got := NormalizeArtifactRefs(refs)
	if len(got) != 4 {
		t.Fatalf("normalized refs = %#v, want four distinct references", got)
	}
	for _, ref := range got {
		if ref.Path != ref.RelPath {
			t.Fatalf("normalized ref aliases differ: %#v", ref)
		}
	}
	if got[0].SHA256 != "abc" || got[1].SHA256 != "def" || got[2].RelPath != "artifacts/two.md" || got[3].Type != "summary" {
		t.Fatalf("normalized refs order/content = %#v", got)
	}
}

func TestNormalizeArtifactRefsPreservesConflictingIDLessReferences(t *testing.T) {
	refs := []ArtifactRef{
		{RelPath: "artifacts/report.md", Type: "report"},
		{RelPath: "artifacts/report.md", Type: "summary"},
		{RelPath: "artifacts/report.md", Type: "report"},
	}

	got := NormalizeArtifactRefs(refs)
	if len(got) != 2 {
		t.Fatalf("normalized refs = %#v, want both metadata variants", got)
	}
	if got[0].Type != "report" || got[1].Type != "summary" {
		t.Fatalf("normalized refs = %#v, want stable first-seen order", got)
	}
}
