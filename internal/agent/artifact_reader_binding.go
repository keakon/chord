package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

// artifactProjectSessionsDir resolves the configured project session parent
// without creating project metadata or directories. A missing locator is
// intentionally left unbound so the artifact reader fails closed.
func (a *MainAgent) artifactProjectSessionsDir() string {
	if a == nil || a.pathLocator == nil {
		return ""
	}
	project, err := a.pathLocator.LocateProject(a.ContentRoot())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(project.ProjectSessionsDir)
}

func (s *SubAgent) artifactProjectSessionsDir() string {
	if s == nil || s.parent == nil {
		return ""
	}
	return s.parent.artifactProjectSessionsDir()
}

func (s *SubAgent) validateArtifactReaderBinding(tc message.ToolCall, sessionDir string, sessionEpoch uint64, visibleToolNames map[string]struct{}) error {
	if tools.NormalizeName(tc.Name) != tools.NameReadArtifact {
		return nil
	}
	if _, ok := visibleToolNames[tools.NameReadArtifact]; !ok {
		return fmt.Errorf("tool %q was not available in the originating request", tools.NameReadArtifact)
	}
	if s.sessionDir != sessionDir || s.sessionEpoch != sessionEpoch ||
		(s.parent != nil && (s.parent.SessionDir() != sessionDir || s.parent.currentSessionEpoch() != sessionEpoch)) {
		return fmt.Errorf("tool %q is unavailable because the active session changed", tools.NameReadArtifact)
	}
	if _, ok := s.visibleToolNames()[tools.NameReadArtifact]; !ok {
		return fmt.Errorf("tool %q is unavailable in the active session", tools.NameReadArtifact)
	}
	return nil
}

func artifactEditAccessEvaluatorForRequest(
	ruleset permission.Ruleset,
	scope permission.PathScope,
	visibleToolNames map[string]struct{},
) tools.ArtifactEditAccessEvaluator {
	_, editVisible := visibleToolNames[tools.NameEdit]
	_, applyPatchVisible := visibleToolNames[tools.NameApplyPatch]
	if !editVisible && !applyPatchVisible {
		return nil
	}
	ruleset = append(permission.Ruleset(nil), ruleset...)
	scope.Roots = append([]string(nil), scope.Roots...)
	scope.Containers = append([]string(nil), scope.Containers...)
	return func(resolvedPath string) tools.ArtifactEditAccess {
		access := tools.ArtifactEditAccess{
			EditVisible:       editVisible,
			ApplyPatchVisible: applyPatchVisible,
		}
		if editVisible {
			access.Edit = ruleset.EvaluatePath(tools.NameEdit, resolvedPath, scope)
		}
		if applyPatchVisible {
			access.ApplyPatch = evaluateApplyPatchTargetsPermissionInDir(ruleset, []tools.ApplyPatchDisplayTarget{{
				Kind:       tools.MutationUpdate,
				SourcePath: resolvedPath,
			}}, scope).Action
		}
		return access
	}
}

func (p toolExecutionPipeline) artifactEditAccessEvaluator() tools.ArtifactEditAccessEvaluator {
	if !p.hasRequestBinding {
		return nil
	}
	return artifactEditAccessEvaluatorForRequest(p.requestRuleset, p.requestPathScope, p.requestVisibleToolNames)
}

func (a *MainAgent) refreshArtifactReaderBinding(turn *Turn, messages []message.Message) {
	if a == nil || turn == nil {
		return
	}
	binding, ok := turn.toolRequestBindingSnapshot()
	if !ok {
		return
	}
	binding = toolRequestBindingForSnapshot(binding, messages, a.SessionDir(), a.currentSessionEpoch())
	turn.setToolRequestBinding(binding)
}

func toolRequestBindingForSnapshot(
	binding toolRequestBinding,
	messages []message.Message,
	activeSessionDir string,
	activeSessionEpoch uint64,
) toolRequestBinding {
	binding = cloneToolRequestBinding(binding)
	binding.artifactRefAliases = nil
	if binding.sessionDir != activeSessionDir || binding.sessionEpoch != activeSessionEpoch {
		return binding
	}
	binding.artifactRefAliases = artifactRefAliasesForRequest(
		messages,
		binding.projectSessionsDir,
		binding.sessionDir,
		binding.visibleToolNames,
		nil,
	)
	return binding
}

func artifactRefAliasesForRequest(
	messages []message.Message,
	projectSessionsDir, sessionDir string,
	visibleToolNames map[string]struct{},
	extraRefs []tools.ArtifactRef,
) tools.ArtifactRefAliasMap {
	if _, ok := visibleToolNames[tools.NameReadArtifact]; !ok {
		return nil
	}
	refs := append([]tools.ArtifactRef(nil), extraRefs...)
	refs = append(refs, artifactRefsFromRequestOverlays(messages)...)
	refs = append(refs, artifactRefsFromMailboxMessages(messages)...)
	refs = append(refs, artifactRefsFromSaveArtifactResults(messages)...)
	aliases, err := tools.BuildArtifactRefAliasMap(projectSessionsDir, sessionDir, refs)
	if err != nil {
		return nil
	}
	return aliases
}

func artifactRefsFromRequestOverlays(messages []message.Message) []tools.ArtifactRef {
	var refs []tools.ArtifactRef
	for _, msg := range messages {
		if len(msg.RequestArtifactRefs) == 0 {
			continue
		}
		var stored []tools.ArtifactRef
		if err := json.Unmarshal(msg.RequestArtifactRefs, &stored); err == nil {
			refs = append(refs, stored...)
		}
	}
	return refs
}

func artifactRefsFromMailboxMessages(messages []message.Message) []tools.ArtifactRef {
	var refs []tools.ArtifactRef
	for _, msg := range messages {
		if msg.Mailbox == nil || len(msg.Mailbox.ArtifactRefs) == 0 {
			continue
		}
		var stored []tools.ArtifactRef
		if err := json.Unmarshal(msg.Mailbox.ArtifactRefs, &stored); err == nil {
			refs = append(refs, stored...)
		}
	}
	return refs
}

func artifactRefsFromSaveArtifactResults(messages []message.Message) []tools.ArtifactRef {
	var refs []tools.ArtifactRef
	for _, raw := range saveArtifactResultPayloads(messages) {
		if ref, ok := decodeSaveArtifactRefPayload(raw); ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func resultRefsFromSaveArtifactResults(messages []message.Message) []tools.ResultRef {
	var refs []tools.ResultRef
	for _, raw := range saveArtifactResultPayloads(messages) {
		if ref, ok := decodeSaveArtifactResultRefPayload(raw); ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func saveArtifactResultPayloads(messages []message.Message) []string {
	callCounts := make(map[string]int)
	saveArtifactCallCounts := make(map[string]int)
	resultCounts := make(map[string]int)
	for _, msg := range messages {
		if msg.Role == message.RoleAssistant {
			for _, call := range msg.ToolCalls {
				if call.ID != "" && strings.TrimSpace(call.ID) == call.ID {
					callCounts[call.ID]++
					if call.Name == tools.NameSaveArtifact {
						saveArtifactCallCounts[call.ID]++
					}
				}
			}
		}
		if msg.Role == message.RoleTool && msg.ToolCallID != "" && strings.TrimSpace(msg.ToolCallID) == msg.ToolCallID {
			resultCounts[msg.ToolCallID]++
		}
	}
	var payloads []string
	for _, msg := range messages {
		callID := msg.ToolCallID
		if msg.Role != message.RoleTool || !message.IsToolResultSuccessStatus(msg.ToolStatus) ||
			callID == "" || strings.TrimSpace(callID) != callID || callCounts[callID] != 1 ||
			saveArtifactCallCounts[callID] != 1 || resultCounts[callID] != 1 ||
			strings.TrimSpace(msg.ToolPayload) == "" {
			continue
		}
		payloads = append(payloads, msg.ToolPayload)
	}
	return payloads
}

func decodeSaveArtifactRefPayload(raw string) (tools.ArtifactRef, bool) {
	var ref tools.ArtifactRef
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ref); err != nil {
		return tools.ArtifactRef{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return tools.ArtifactRef{}, false
	}
	ref = tools.NormalizeArtifactRef(ref)
	if ref.ID == "" || ref.Type == "" || ref.RelPath == "" || ref.Path != ref.RelPath ||
		ref.SHA256 == "" || ref.SizeBytes <= 0 || !tools.IsCanonicalArtifactPath(ref.RelPath) ||
		!strings.HasPrefix(ref.RelPath, "artifacts/") || len(ref.SHA256) != 64 {
		return tools.ArtifactRef{}, false
	}
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return tools.ArtifactRef{}, false
	}
	if !uniqueJSONKeys(raw, map[string]struct{}{
		"id": {}, "type": {}, "rel_path": {}, "path": {}, "description": {},
		"mime_type": {}, "size_bytes": {}, "created_by_task": {}, "created_by_agent": {}, "sha256": {},
	}) {
		return tools.ArtifactRef{}, false
	}
	return ref, true
}

func decodeSaveArtifactResultRefPayload(raw string) (tools.ResultRef, bool) {
	var ref tools.ResultRef
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ref); err != nil {
		return tools.ResultRef{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return tools.ResultRef{}, false
	}
	if !uniqueJSONKeys(raw, map[string]struct{}{
		"id": {}, "result_type": {}, "rel_path": {}, "sha256": {}, "size_bytes": {},
	}) {
		return tools.ResultRef{}, false
	}
	if ref.ResultType == "" || ref.RelPath == "" ||
		!tools.IsCanonicalArtifactPath(ref.RelPath) || ref.SHA256 == "" || len(ref.SHA256) != 64 || ref.SizeBytes <= 0 {
		return tools.ResultRef{}, false
	}
	digestBytes, err := hex.DecodeString(ref.SHA256)
	if err != nil || ref.SHA256 != strings.ToLower(ref.SHA256) {
		return tools.ResultRef{}, false
	}
	typeSum := sha256.Sum256([]byte(ref.ResultType + "\x00" + hex.EncodeToString(digestBytes)))
	expectedID := "sha256-" + hex.EncodeToString(typeSum[:])
	if ref.ID != expectedID || ref.RelPath != "artifacts/results/"+expectedID+".json" {
		return tools.ResultRef{}, false
	}
	return ref, true
}

func uniqueJSONKeys(raw string, known map[string]struct{}) bool {
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	seen := make(map[string]struct{}, len(known))
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok {
			return false
		}
		if _, ok := known[key]; !ok {
			return false
		}
		if _, ok := seen[key]; ok {
			return false
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return false
		}
	}
	if _, err := decoder.Token(); err != nil {
		return false
	}
	return decoder.Decode(new(any)) == io.EOF
}
