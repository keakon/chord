package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func TestFormatArtifactRefCitationScopesSessionPathsAndReader(t *testing.T) {
	ref := tools.ArtifactRef{
		ArtifactID: "7",
		ID:         "report-1",
		Type:       "research_report",
		RelPath:    "artifacts/subagents/worker-1/report.md",
		SHA256:     "digest-1",
	}
	visible := formatArtifactRefCitation(ref, true)
	for _, want := range []string{
		`session artifact artifact_id="7"`,
		"(type=research_report)",
		`read_artifact {"artifact_id":"7"}`,
	} {
		if !strings.Contains(visible, want) {
			t.Fatalf("visible citation missing %q: %s", want, visible)
		}
	}
	if strings.Contains(visible, ref.RelPath) || strings.Contains(visible, "expected_sha256") || strings.Contains(visible, ref.ID) {
		t.Fatalf("visible citation exposed a locator or legacy identity: %s", visible)
	}
	hidden := formatArtifactRefCitation(ref, false)
	if !strings.Contains(hidden, "session artifact path=artifacts/subagents/worker-1/report.md") || strings.Contains(hidden, "read_artifact") || strings.Contains(hidden, "artifact_id=7") {
		t.Fatalf("hidden reader citation = %q, want scoped path without a reader instruction", hidden)
	}

	image := formatArtifactRefCitation(tools.ArtifactRef{RelPath: "images/chart.png"}, true)
	if !strings.Contains(image, "session image artifact") || strings.Contains(image, "read_artifact") {
		t.Fatalf("image citation = %q, want image-specific handling", image)
	}
	unsafe := formatArtifactRefCitation(tools.ArtifactRef{RelPath: "../report.md"}, true)
	if !strings.Contains(unsafe, "path withheld") || strings.Contains(unsafe, "read_artifact") {
		t.Fatalf("unsafe citation = %q, want withheld path", unsafe)
	}
	if strings.Contains(unsafe, "../report.md") {
		t.Fatalf("unsafe citation echoed the root-escaping path: %q", unsafe)
	}
	pathOnlyUnsafe := formatArtifactRefCitation(tools.ArtifactRef{Path: "../report.md"}, true)
	if !strings.Contains(pathOnlyUnsafe, "path withheld") || strings.Contains(pathOnlyUnsafe, "../report.md") || strings.Contains(pathOnlyUnsafe, "read_artifact") {
		t.Fatalf("path-only unsafe citation = %q, want withheld path without reader guidance", pathOnlyUnsafe)
	}

	pathOnly := formatArtifactRefCitation(tools.ArtifactRef{RelPath: "artifacts/subagents/worker-1/report.md"}, true)
	if !strings.Contains(pathOnly, "session artifact path=artifacts/subagents/worker-1/report.md") || strings.Contains(pathOnly, "read_artifact") {
		t.Fatalf("citation without an artifact_id = %q, want path fallback without reader guidance", pathOnly)
	}
}

func TestFormatArtifactRefCitationWithholdsNonCanonicalPaths(t *testing.T) {
	for _, relPath := range []string{
		"../report.md",
		`artifacts/..\..\outside.md`,
		`C:/artifacts/outside.md`,
	} {
		citation := formatArtifactRefCitation(tools.ArtifactRef{RelPath: relPath}, true)
		if !strings.Contains(citation, "path withheld") || strings.Contains(citation, relPath) ||
			strings.Contains(citation, "outside.md") || strings.Contains(citation, "read_artifact") {
			t.Errorf("citation for %q = %q, want withheld path without reader guidance", relPath, citation)
		}
	}
}

func TestFormatResultRefCitationUsesArtifactIDReaderContract(t *testing.T) {
	ref := &tools.ResultRef{ArtifactID: "9", ID: "result-1", ResultType: "type/report", RelPath: "artifacts/results/long-path.json", SHA256: "digest", SizeBytes: 10}
	citation := formatResultRefCitation(ref, "", true)
	for _, want := range []string{"result_type=type/report", "size_bytes=10", `read_artifact {"artifact_id":"9"}`} {
		if !strings.Contains(citation, want) {
			t.Fatalf("citation missing %q: %q", want, citation)
		}
	}
	for _, unwanted := range []string{"id=result-1", "sha256=", ref.RelPath, "expected_sha256"} {
		if strings.Contains(citation, unwanted) {
			t.Fatalf("reader citation exposed %q: %q", unwanted, citation)
		}
	}
	hidden := formatResultRefCitation(ref, "", false)
	if strings.Contains(hidden, "read_artifact") || strings.Contains(hidden, "artifact_id") || !strings.Contains(hidden, "result_type=type/report") || !strings.Contains(hidden, "size_bytes=10") {
		t.Fatalf("hidden citation = %q, want result metadata without reader guidance", hidden)
	}
	if fallback := formatResultRefCitation(&tools.ResultRef{ArtifactID: "9", SizeBytes: 3}, "fallback/type", false); !strings.Contains(fallback, "result_type=fallback/type") {
		t.Fatalf("envelope result type fallback = %q", fallback)
	}
	worker := formatResultRefForWorker(*ref, true)
	for _, want := range []string{"id=result-1", "result_type=type/report", "sha256=digest", "size_bytes=10", `read_artifact {"artifact_id":"9"}`} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker citation missing %q: %q", want, worker)
		}
	}
	if strings.Contains(worker, ref.RelPath) {
		t.Fatalf("worker citation exposed result path: %q", worker)
	}
	if hiddenWorker := formatResultRefForWorker(*ref, false); strings.Contains(hiddenWorker, "read_artifact") || strings.Contains(hiddenWorker, "artifact_id") || !strings.Contains(hiddenWorker, "sha256=digest") {
		t.Fatalf("hidden worker citation = %q", hiddenWorker)
	}
}

func TestCompactMailboxArtifactPayloadLeavesLocatorToStructuredRef(t *testing.T) {
	payload := compactMailboxArtifactPayload("handoff summary", "artifacts/subagents/worker-1/handoff.md")
	if !strings.Contains(payload, "session artifact") || strings.Contains(payload, "artifacts/subagents/worker-1/handoff.md") {
		t.Fatalf("payload = %q, want a session-scoped notice without an unstructured locator", payload)
	}
}

func TestCompletionRejectionCitationDefersReaderGuidanceToStructuredRef(t *testing.T) {
	ref := tools.ArtifactRef{
		ArtifactID: "5",
		Type:       completionRejectionArtifactType,
		RelPath:    "artifacts/subagents/worker-1/rejection.md",
		SHA256:     "digest-1",
	}
	rejection := completionRejectionContext{Ref: ref, Reason: "result was rejected"}
	fields := completionRejectionFailureFields(rejection)
	if !strings.Contains(fields, "see the session artifact reference under artifact_refs") || strings.Contains(fields, "read_artifact") || strings.Contains(fields, ref.RelPath) {
		t.Fatalf("failure fields = %q, want guidance to use the audience-aware ref citation", fields)
	}
	if notice := completionRejectionFailureNotice(rejection); strings.Contains(notice, "read_artifact") || strings.Contains(notice, ref.RelPath) {
		t.Fatalf("failure notice = %q, want no hardcoded reader or unscoped locator", notice)
	}
	text := formatSubAgentMailboxText(&SubAgentMailboxMessage{
		ArtifactRefs: mergeCompletionRejectionRef(nil, &rejection),
	}, true)
	if !strings.Contains(text, `read_artifact {"artifact_id":"5"}`) || strings.Contains(text, "expected_sha256") || strings.Contains(text, ref.RelPath) {
		t.Fatalf("rejection artifact ref omitted the artifact_id reader citation:\n%s", text)
	}
}

func TestMainMailboxArtifactCitationFollowsMainReaderVisibility(t *testing.T) {
	ref := tools.ArtifactRef{ArtifactID: "5", RelPath: "artifacts/subagents/worker-1/report.md", SHA256: "digest-1"}
	msg := &SubAgentMailboxMessage{ArtifactRefs: []tools.ArtifactRef{ref}}

	visible := newTestMainAgent(t, t.TempDir())
	visible.tools.Register(tools.ReadArtifactTool{})
	visible.subs.mu.Lock()
	visible.subs.taskRecords["task-1"] = &DurableTaskRecord{
		TaskID:           "task-1",
		State:            string(SubAgentStateRunning),
		LastArtifactRefs: []tools.ArtifactRef{ref},
	}
	visible.subs.mu.Unlock()
	if !visible.MainToolVisible(tools.NameReadArtifact) {
		t.Fatal("MainAgent read_artifact should be visible for the structured session artifact")
	}
	text := visible.formatMainSubAgentMailbox(msg)
	if !strings.Contains(text, `session artifact artifact_id="5"`) || !strings.Contains(text, `read_artifact {"artifact_id":"5"}`) || strings.Contains(text, "expected_sha256") || strings.Contains(text, ref.RelPath) {
		t.Fatalf("MainAgent mailbox citation omitted its visible reader:\n%s", text)
	}

	hidden := newTestMainAgent(t, t.TempDir())
	hidden.tools.Register(tools.ReadArtifactTool{})
	if hidden.MainToolVisible(tools.NameReadArtifact) {
		t.Fatal("MainAgent read_artifact should be hidden without an active-session producer or artifact")
	}
	text = hidden.formatMainSubAgentMailbox(msg)
	if !strings.Contains(text, "session artifact path=artifacts/subagents/worker-1/report.md") || strings.Contains(text, "read_artifact") {
		t.Fatalf("MainAgent mailbox citation ignored hidden reader:\n%s", text)
	}
}

func TestSubAgentMailboxCitationUsesOwnerRuleset(t *testing.T) {
	parent := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, parent, "task-1")
	msg := &SubAgentMailboxMessage{
		OwnerAgentID: sub.instanceID,
		ArtifactRefs: []tools.ArtifactRef{{ArtifactID: "5", RelPath: "artifacts/subagents/worker-1/report.md", SHA256: "digest-1"}},
	}
	if visibleArtifactReader(sub.visibleToolNames()) == false {
		t.Fatal("SubAgent read_artifact should be visible under its default ruleset")
	}
	if parent.MainToolVisible(tools.NameReadArtifact) {
		t.Fatal("MainAgent surface unexpectedly includes read_artifact")
	}
	text := parent.formatSubAgentMailboxForOwner(msg)
	if !strings.Contains(text, `session artifact artifact_id="5"`) || !strings.Contains(text, `read_artifact {"artifact_id":"5"}`) || strings.Contains(text, "expected_sha256") || strings.Contains(text, "artifacts/subagents/worker-1/report.md") {
		t.Fatalf("SubAgent mailbox citation omitted its reader:\n%s", text)
	}

	sub.setRuleset(permission.Ruleset{{Permission: tools.NameReadArtifact, Pattern: "*", Action: permission.ActionDeny}})
	text = parent.formatSubAgentMailboxForOwner(msg)
	if !strings.Contains(text, "session artifact path=artifacts/subagents/worker-1/report.md") || strings.Contains(text, "read_artifact") {
		t.Fatalf("SubAgent mailbox citation ignored its ruleset:\n%s", text)
	}
}

func TestFormatResultRefForWorkerOmitsReaderGuidanceWithoutArtifactID(t *testing.T) {
	worker := formatResultRefForWorker(tools.ResultRef{ID: "result-1", ResultType: "type/report", SHA256: "digest", SizeBytes: 10}, true)
	if strings.Contains(worker, "read_artifact") || strings.Contains(worker, "artifact_id") {
		t.Fatalf("worker citation without an artifact_id exposed reader guidance: %q", worker)
	}
}
