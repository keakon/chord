package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func TestMailboxArtifactRefsRestoreRequestAlias(t *testing.T) {
	projectSessionsDir := filepath.Join(t.TempDir(), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	relPath := filepath.Join("artifacts", "subagents", "worker", "task", "handoff.md")
	artifactPath := filepath.Join(sessionDir, relPath)
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "restored handoff\n"
	if err := os.WriteFile(artifactPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := tools.ArtifactRef{
		ID:      "handoff",
		Type:    "execution_spec",
		RelPath: filepath.ToSlash(relPath),
	}
	mailbox := &SubAgentMailboxMessage{
		MessageID:    "mailbox-1",
		ArtifactRefs: []tools.ArtifactRef{ref},
	}
	metadata := mailboxMetadata(mailbox)
	if metadata == nil || len(metadata.ArtifactRefs) == 0 {
		t.Fatal("mailbox metadata did not persist structured ArtifactRefs")
	}
	stored, err := jsonx.Marshal(subAgentMailboxConversationMessage(mailbox, "handoff available"))
	if err != nil {
		t.Fatal(err)
	}
	var restored message.Message
	if decodeErr := json.Unmarshal(stored, &restored); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	aliases := artifactRefAliasesForRequest(
		[]message.Message{restored},
		projectSessionsDir,
		sessionDir,
		map[string]struct{}{tools.NameReadArtifact: {}},
		nil,
	)
	alias, _, err := tools.ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := aliases[alias]; !ok {
		t.Fatalf("restored request alias map omitted %q: %+v", alias, aliases)
	}
	ctx := tools.WithArtifactRefAliases(
		tools.WithProjectSessionsDir(tools.WithSessionDir(context.Background(), sessionDir), projectSessionsDir),
		aliases,
	)
	output, err := (tools.ReadArtifactTool{}).Execute(ctx, []byte(`{"artifact_id":"`+alias+`"}`))
	if err != nil {
		t.Fatalf("read alias restored from mailbox metadata: %v", err)
	}
	if !strings.HasSuffix(output, content) || strings.Contains(output, ref.RelPath) {
		t.Fatalf("restored alias output = %q, want content without the long path", output)
	}
	citation := formatArtifactRefCitationForSession(ref, true, projectSessionsDir, sessionDir)
	if !strings.Contains(citation, "artifact_id="+alias) || strings.Contains(citation, ref.RelPath) {
		t.Fatalf("model-facing citation = %q, want alias without path", citation)
	}
}

func TestSaveArtifactResultPersistsRawRefAndProjectsAlias(t *testing.T) {
	projectSessionsDir := filepath.Join(t.TempDir(), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	args, err := jsonx.Marshal(map[string]any{
		"filename":    "report.md",
		"type":        "research_report",
		"description": "Sample report",
		"content":     "sample artifact content",
	})
	if err != nil {
		t.Fatal(err)
	}
	rawRef, err := (tools.SaveArtifactTool{}).Execute(
		tools.WithTaskID(tools.WithAgentID(tools.WithSessionDir(context.Background(), sessionDir), "worker-1"), "task-1"),
		args,
	)
	if err != nil {
		t.Fatal(err)
	}
	modelContent := projectSaveArtifactResult(rawRef, projectSessionsDir, sessionDir, true, nil)
	if strings.Contains(modelContent, "rel_path") || strings.Contains(modelContent, "artifacts/subagents/") {
		t.Fatalf("model-facing SaveArtifact output leaked the structured path: %s", modelContent)
	}
	if !strings.Contains(modelContent, "artifact_id=art-") {
		t.Fatalf("model-facing SaveArtifact output omitted the alias: %s", modelContent)
	}
	history := []message.Message{
		{
			Role:      message.RoleAssistant,
			ToolCalls: []message.ToolCall{{ID: "save-1", Name: tools.NameSaveArtifact}},
		},
		{
			Role:        message.RoleTool,
			ToolCallID:  "save-1",
			ToolStatus:  message.ToolStatusSuccess,
			Content:     modelContent,
			ToolPayload: rawRef,
		},
	}
	aliases := artifactRefAliasesForRequest(history, projectSessionsDir, sessionDir, map[string]struct{}{
		tools.NameReadArtifact: {},
	}, nil)
	if len(aliases) != 1 {
		t.Fatalf("SaveArtifact result did not reconstruct exactly one request alias: %+v", aliases)
	}
	if history[1].ToolPayload != rawRef {
		t.Fatal("model-facing alias projection changed the persisted raw ArtifactRef JSON")
	}
	var ref tools.ArtifactRef
	if decodeErr := json.Unmarshal([]byte(rawRef), &ref); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	alias, _, err := tools.ArtifactRefAlias(projectSessionsDir, sessionDir, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := aliases[alias]; !ok {
		t.Fatalf("restored SaveArtifact alias map omitted %q", alias)
	}
}

func TestSaveArtifactResultModeProjectsTypedIDAndRestoresExactPair(t *testing.T) {
	projectSessionsDir := filepath.Join(t.TempDir(), "sessions")
	sessionDir := filepath.Join(projectSessionsDir, "session-1")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	args, err := jsonx.Marshal(map[string]any{
		"result_type": "sample/report",
		"result":      map[string]any{"value": "immutable sample"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawRef, err := (tools.SaveArtifactTool{}).Execute(tools.WithSessionDir(context.Background(), sessionDir), args)
	if err != nil {
		t.Fatal(err)
	}
	modelContent := projectSaveArtifactResult(rawRef, projectSessionsDir, sessionDir, true, nil)
	if strings.Contains(modelContent, "rel_path") || strings.Contains(modelContent, "artifacts/results/") ||
		!strings.Contains(modelContent, "artifact_id=sha256-") || !strings.Contains(modelContent, "result_type=sample/report") {
		t.Fatalf("model-facing ResultRef projection = %s", modelContent)
	}
	var ref tools.ResultRef
	if decodeErr := json.Unmarshal([]byte(rawRef), &ref); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	call := message.Message{
		Role:      message.RoleAssistant,
		ToolCalls: []message.ToolCall{{ID: "save-result-1", Name: tools.NameSaveArtifact}},
	}
	success := message.Message{
		Role:        message.RoleTool,
		ToolCallID:  "save-result-1",
		ToolStatus:  message.ToolStatusSuccess,
		Content:     modelContent,
		ToolPayload: rawRef,
	}
	history := []message.Message{call, success}
	restored := resultRefsFromSaveArtifactResults(history)
	if len(restored) != 1 || restored[0].ID != ref.ID || restored[0].ResultType != ref.ResultType {
		t.Fatalf("restored ResultRefs = %+v, want exact typed result %#v", restored, ref)
	}
	if refs := artifactRefsFromSaveArtifactResults(history); len(refs) != 0 {
		t.Fatalf("typed ResultRef was misclassified as an ordinary ArtifactRef: %+v", refs)
	}
	if success.ToolPayload != rawRef {
		t.Fatal("model-facing ResultRef projection changed its raw structured ToolPayload")
	}
	ctx := tools.WithProjectSessionsDir(tools.WithSessionDir(context.Background(), sessionDir), projectSessionsDir)
	readArgs, err := jsonx.Marshal(map[string]any{
		"artifact_id": ref.ID,
		"result_type": ref.ResultType,
	})
	if err != nil {
		t.Fatal(err)
	}
	readback, err := (tools.ReadArtifactTool{}).Execute(ctx, readArgs)
	if err != nil || !strings.Contains(readback, "immutable sample") {
		t.Fatalf("read restored ResultRef by artifact_id: %v, %s", err, readback)
	}

	for _, tc := range []struct {
		name     string
		messages []message.Message
		want     int
	}{
		{name: "matching successful pair", messages: history, want: 1},
		{name: "mismatched ToolCallID", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: "other-call", ToolStatus: message.ToolStatusSuccess, ToolPayload: rawRef}}},
		{name: "failed result", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: call.ToolCalls[0].ID, ToolStatus: message.ToolStatusError, ToolPayload: rawRef}}},
		{name: "malformed payload", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: call.ToolCalls[0].ID, ToolStatus: message.ToolStatusSuccess, ToolPayload: `{"id":`}}},
		{name: "similar JSON from another tool", messages: []message.Message{{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: call.ToolCalls[0].ID, Name: tools.NameQuestion}}}, success}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := len(resultRefsFromSaveArtifactResults(tc.messages)); got != tc.want {
				t.Fatalf("resultRefsFromSaveArtifactResults() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestArtifactEditAccessUsesRequestRulesAndVisibleTools(t *testing.T) {
	root := t.TempDir()
	scope := permission.PathScope{Cwd: root}
	target := filepath.Join(root, "session", "artifacts", "report.md")
	rel := filepath.ToSlash(filepath.Join("session", "artifacts", "report.md"))
	tests := []struct {
		name             string
		visible          map[string]struct{}
		rules            permission.Ruleset
		target           string
		wantEditVisible  bool
		wantEdit         permission.Action
		wantPatchVisible bool
		wantPatch        permission.Action
	}{
		{
			name:            "edit allow only",
			visible:         map[string]struct{}{tools.NameEdit: {}},
			rules:           permission.Ruleset{{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionAllow}},
			wantEditVisible: true, wantEdit: permission.ActionAllow,
		},
		{
			name:            "edit ask only",
			visible:         map[string]struct{}{tools.NameEdit: {}},
			rules:           permission.Ruleset{{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionAsk}},
			wantEditVisible: true, wantEdit: permission.ActionAsk,
		},
		{
			name:            "edit deny only",
			visible:         map[string]struct{}{tools.NameEdit: {}},
			rules:           permission.Ruleset{{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionDeny}},
			wantEditVisible: true, wantEdit: permission.ActionDeny,
		},
		{
			name:             "patch allow only",
			visible:          map[string]struct{}{tools.NameApplyPatch: {}},
			rules:            permission.Ruleset{{Permission: tools.NameApplyPatch, Pattern: rel, Action: permission.ActionAllow}},
			wantPatchVisible: true, wantPatch: permission.ActionAllow,
		},
		{
			name:             "patch ask only",
			visible:          map[string]struct{}{tools.NameApplyPatch: {}},
			rules:            permission.Ruleset{{Permission: tools.NameApplyPatch, Pattern: rel, Action: permission.ActionAsk}},
			wantPatchVisible: true, wantPatch: permission.ActionAsk,
		},
		{
			name:             "patch deny only",
			visible:          map[string]struct{}{tools.NameApplyPatch: {}},
			rules:            permission.Ruleset{{Permission: tools.NameApplyPatch, Pattern: rel, Action: permission.ActionDeny}},
			wantPatchVisible: true, wantPatch: permission.ActionDeny,
		},
		{
			name:    "different explicit tool rules",
			visible: map[string]struct{}{tools.NameEdit: {}, tools.NameApplyPatch: {}},
			rules: permission.Ruleset{
				{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionAsk},
				{Permission: tools.NameApplyPatch, Pattern: rel, Action: permission.ActionAllow},
			},
			wantEditVisible: true, wantEdit: permission.ActionAsk,
			wantPatchVisible: true, wantPatch: permission.ActionAllow,
		},
		{
			name:    "different explicit rules opposite direction",
			visible: map[string]struct{}{tools.NameEdit: {}, tools.NameApplyPatch: {}},
			rules: permission.Ruleset{
				{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionAllow},
				{Permission: tools.NameApplyPatch, Pattern: rel, Action: permission.ActionDeny},
			},
			wantEditVisible: true, wantEdit: permission.ActionAllow,
			wantPatchVisible: true, wantPatch: permission.ActionDeny,
		},
		{
			name:            "counterpart fallback",
			visible:         map[string]struct{}{tools.NameEdit: {}, tools.NameApplyPatch: {}},
			rules:           permission.Ruleset{{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionAllow}},
			wantEditVisible: true, wantEdit: permission.ActionAllow,
			wantPatchVisible: true, wantPatch: permission.ActionAllow,
		},
		{
			name:    "out of scope remains denied",
			visible: map[string]struct{}{tools.NameEdit: {}, tools.NameApplyPatch: {}},
			rules: permission.Ruleset{
				{Permission: tools.NameEdit, Pattern: rel, Action: permission.ActionAllow},
				{Permission: tools.NameApplyPatch, Pattern: rel, Action: permission.ActionAllow},
			},
			target:          filepath.Join(t.TempDir(), "session", "artifacts", "report.md"),
			wantEditVisible: true, wantEdit: permission.ActionDeny,
			wantPatchVisible: true, wantPatch: permission.ActionDeny,
		},
		{
			name:    "neither visible",
			visible: map[string]struct{}{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluate := artifactEditAccessEvaluatorForRequest(tt.rules, scope, tt.visible)
			if evaluate == nil {
				if tt.wantEditVisible || tt.wantPatchVisible {
					t.Fatal("evaluator is nil despite a visible edit tool")
				}
				return
			}
			evalTarget := tt.target
			if evalTarget == "" {
				evalTarget = target
			}
			got := evaluate(evalTarget)
			if got.EditVisible != tt.wantEditVisible || got.Edit != tt.wantEdit ||
				got.ApplyPatchVisible != tt.wantPatchVisible || got.ApplyPatch != tt.wantPatch {
				t.Fatalf("access = %+v, want edit (%t, %v) and apply_patch (%t, %v)",
					got, tt.wantEditVisible, tt.wantEdit, tt.wantPatchVisible, tt.wantPatch)
			}
		})
	}
}

func TestRetrySnapshotRefreshesArtifactReaderBinding(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "test")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	projectSessionsDir := a.artifactProjectSessionsDir()
	makeRef := func(name, content string) tools.ArtifactRef {
		t.Helper()
		rel := filepath.ToSlash(filepath.Join("artifacts", "subagents", "worker", "task", name))
		path := filepath.Join(sessionDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return tools.ArtifactRef{ID: name, Type: "execution_spec", RelPath: rel, Path: rel}
	}
	oldRef := makeRef("old.md", "old artifact\n")
	newRef := makeRef("new.md", "new artifact\n")
	oldRaw, err := jsonx.Marshal([]tools.ArtifactRef{oldRef})
	if err != nil {
		t.Fatal(err)
	}
	newRaw, err := jsonx.Marshal([]tools.ArtifactRef{newRef})
	if err != nil {
		t.Fatal(err)
	}
	visible := map[string]struct{}{tools.NameReadArtifact: {}}
	base := toolRequestBinding{
		sessionDir:         sessionDir,
		projectSessionsDir: projectSessionsDir,
		sessionEpoch:       a.currentSessionEpoch(),
		visibleToolNames:   visible,
	}
	initialSnapshot := []message.Message{{
		Role:                message.RoleUser,
		Kind:                message.KindTurnOverlay,
		Content:             "coordination result: artifact_id=old",
		RequestArtifactRefs: oldRaw,
	}}
	retrySnapshot := []message.Message{{
		Role:    message.RoleUser,
		Kind:    message.KindTurnOverlay,
		Content: "new mailbox result",
		Mailbox: &message.MailboxMetadata{ArtifactRefs: newRaw},
	}}
	base = toolRequestBindingForSnapshot(base, initialSnapshot, sessionDir, a.currentSessionEpoch())
	oldAlias, _, err := tools.ArtifactRefAlias(projectSessionsDir, sessionDir, oldRef)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := base.artifactRefAliases[oldAlias]; !ok {
		t.Fatalf("initial snapshot binding omitted overlay alias %q: %+v", oldAlias, base.artifactRefAliases)
	}
	a.newTurn("")
	turn := a.currentTurn()
	if turn == nil {
		t.Fatal("MainAgent did not create retry test turn")
	}
	turn.setToolRequestBinding(base)
	a.refreshArtifactReaderBinding(turn, retrySnapshot)
	updated, ok := turn.toolRequestBindingSnapshot()
	if !ok {
		t.Fatal("retry request binding was lost")
	}
	newAlias, _, err := tools.ArtifactRefAlias(projectSessionsDir, sessionDir, newRef)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := updated.artifactRefAliases[newAlias]; !ok {
		t.Fatalf("retry snapshot binding omitted newly visible alias %q: %+v", newAlias, updated.artifactRefAliases)
	}
	if _, ok := updated.artifactRefAliases[oldAlias]; ok {
		t.Fatalf("retry snapshot retained dropped alias %q: %+v", oldAlias, updated.artifactRefAliases)
	}
	if _, ok := updated.visibleToolNames[tools.NameReadArtifact]; !ok || updated.sessionEpoch != base.sessionEpoch {
		t.Fatalf("refresh changed fixed tool visibility/session epoch: %+v", updated)
	}
	ctx := tools.WithArtifactRefAliases(
		tools.WithProjectSessionsDir(tools.WithSessionDir(context.Background(), sessionDir), projectSessionsDir),
		updated.artifactRefAliases,
	)
	out, err := (tools.ReadArtifactTool{}).Execute(ctx, []byte(`{"artifact_id":"`+newAlias+`"}`))
	if err != nil || !strings.HasSuffix(out, "new artifact\n") {
		t.Fatalf("retry-visible ref read = %q, %v", out, err)
	}
	if out, err := (tools.ReadArtifactTool{}).Execute(ctx, []byte(`{"artifact_id":"`+oldAlias+`"}`)); err == nil || out != "" {
		t.Fatalf("dropped ref read = %q, %v; want fail closed", out, err)
	}

	for _, tc := range []struct {
		name               string
		activeSessionDir   string
		activeSessionEpoch uint64
	}{
		{name: "changed epoch", activeSessionDir: sessionDir, activeSessionEpoch: a.currentSessionEpoch() + 1},
		{name: "changed session directory", activeSessionDir: filepath.Join(projectSessionsDir, "session-2"), activeSessionEpoch: a.currentSessionEpoch()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failedClosed := toolRequestBindingForSnapshot(base, retrySnapshot, tc.activeSessionDir, tc.activeSessionEpoch)
			if len(failedClosed.artifactRefAliases) != 0 {
				t.Fatalf("session change retained artifact aliases: %+v", failedClosed.artifactRefAliases)
			}
			if _, ok := failedClosed.visibleToolNames[tools.NameReadArtifact]; !ok ||
				failedClosed.sessionEpoch != base.sessionEpoch || failedClosed.sessionDir != base.sessionDir {
				t.Fatalf("session change mutated request's fixed binding: %+v", failedClosed)
			}
		})
	}
}

func TestCoordinationSnapshotOverlayCarriesStructuredArtifactRefs(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "test")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	ref := tools.ArtifactRef{
		ID:      "worker-report",
		Type:    "execution_spec",
		RelPath: "artifacts/subagents/worker/task/report.md",
		Path:    "artifacts/subagents/worker/task/report.md",
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-1": {
			TaskID:           "task-1",
			State:            string(SubAgentStateWaitingOwner),
			LastArtifactRefs: []tools.ArtifactRef{ref},
			LastSummary:      "worker report is ready",
		},
	})
	overlays, refs := a.buildTurnOverlayMessagesWithArtifactRefs()
	if len(refs) != 1 || refs[0].RelPath != ref.RelPath {
		t.Fatalf("coordination overlay refs = %+v, want report ref", refs)
	}
	var requestOverlay *message.Message
	for i := range overlays {
		if overlays[i].Kind == message.KindTurnOverlay && len(overlays[i].RequestArtifactRefs) > 0 {
			requestOverlay = &overlays[i]
			break
		}
	}
	if requestOverlay == nil {
		t.Fatalf("coordination overlay omitted structured request ArtifactRefs: %+v", overlays)
	}
	var stored []tools.ArtifactRef
	if err := json.Unmarshal(requestOverlay.RequestArtifactRefs, &stored); err != nil || len(stored) != 1 || stored[0].RelPath != ref.RelPath {
		t.Fatalf("request overlay refs = %+v, %v; want report ref", stored, err)
	}
	aliases := artifactRefAliasesForRequest(
		[]message.Message{*requestOverlay},
		a.artifactProjectSessionsDir(),
		a.SessionDir(),
		map[string]struct{}{tools.NameReadArtifact: {}},
		nil,
	)
	alias, _, err := tools.ArtifactRefAlias(a.artifactProjectSessionsDir(), a.SessionDir(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := aliases[alias]; !ok {
		t.Fatalf("request overlay binding omitted %q: %+v", alias, aliases)
	}
}
