package agent

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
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
	binding.artifactIDs = nil
	if binding.sessionDir != activeSessionDir || binding.sessionEpoch != activeSessionEpoch {
		return binding
	}
	binding.artifactIDs = artifactIDsForRequest(messages, binding.visibleToolNames, nil)
	return binding
}

// artifactIDsForRequest indexes the artifact references a request carries:
// the ones this session's structured holders hand the model, plus any refs the
// request adds on top. Model-visible text is never read to recover a reference.
func artifactIDsForRequest(
	messages []message.Message,
	visibleToolNames map[string]struct{},
	extraRefs []tools.ArtifactRef,
) tools.ArtifactIDMap {
	if _, ok := visibleToolNames[tools.NameReadArtifact]; !ok {
		return nil
	}
	refs := append([]tools.ArtifactRef(nil), extraRefs...)
	for _, msg := range messages {
		refs = append(refs, artifactRefsStoredOn(msg)...)
	}
	for _, payload := range saveArtifactResultPayloads(messages) {
		if ref, ok := saveArtifactResultRef(payload); ok {
			refs = append(refs, ref)
		}
	}
	return tools.BuildArtifactIDMap(refs)
}

// artifactRefsStoredOn returns the references a message holds as structured
// metadata: the refs of a request overlay or a mailbox message, and the
// immutable results a tool stored while producing it.
func artifactRefsStoredOn(msg message.Message) []tools.ArtifactRef {
	var refs []tools.ArtifactRef
	if len(msg.RequestArtifactRefs) > 0 {
		_ = json.Unmarshal(msg.RequestArtifactRefs, &refs)
	}
	if msg.Mailbox != nil && len(msg.Mailbox.ArtifactRefs) > 0 {
		_ = json.Unmarshal(msg.Mailbox.ArtifactRefs, &refs)
	}
	if len(msg.ResultRefs) > 0 {
		var results []tools.ResultRef
		if err := json.Unmarshal(msg.ResultRefs, &results); err == nil {
			for _, result := range results {
				if validStoredResultRef(result) {
					refs = append(refs, tools.ArtifactRefFromResult(result))
				}
			}
		}
	}
	return refs
}

// storedResultRefs encodes the immutable results a successful tool result
// stored, for the message field later requests read them back from.
func storedResultRefs(refs []tools.ResultRef, failed bool) json.RawMessage {
	if failed || len(refs) == 0 {
		return nil
	}
	raw, err := jsonx.Marshal(refs)
	if err != nil {
		return nil
	}
	return raw
}

// saveArtifactResultRef decodes the reference a successful save_artifact
// result stored, or reports false when the payload is not one.
func saveArtifactResultRef(payload string) (tools.ArtifactRef, bool) {
	if ref, ok := decodeSaveArtifactRefPayload(payload); ok {
		return ref, true
	}
	if ref, ok := decodeSaveArtifactResultRefPayload(payload); ok {
		return tools.ArtifactRefFromResult(ref), true
	}
	return tools.ArtifactRef{}, false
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

// artifactRefPayloadKeys and resultRefPayloadKeys are the only members a
// stored reference payload may carry.
var (
	artifactRefPayloadKeys = map[string]struct{}{
		"artifact_id": {}, "id": {}, "type": {}, "rel_path": {}, "path": {}, "description": {},
		"mime_type": {}, "size_bytes": {}, "created_by_task": {}, "created_by_agent": {}, "sha256": {},
	}
	resultRefPayloadKeys = map[string]struct{}{
		"artifact_id": {}, "id": {}, "result_type": {}, "rel_path": {}, "sha256": {}, "size_bytes": {},
	}
)

// decodeSaveArtifactRefPayload strictly decodes the file-mode reference a
// save_artifact result stored.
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
	if !tools.ValidArtifactID(ref.ArtifactID) || ref.ID == "" || ref.Type == "" || ref.RelPath == "" || ref.Path != ref.RelPath ||
		ref.SHA256 == "" || len(ref.SHA256) != 64 || ref.SizeBytes <= 0 || !tools.IsCanonicalArtifactPath(ref.RelPath) ||
		!strings.HasPrefix(ref.RelPath, "artifacts/") {
		return tools.ArtifactRef{}, false
	}
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return tools.ArtifactRef{}, false
	}
	if !uniqueJSONKeys(raw, artifactRefPayloadKeys) {
		return tools.ArtifactRef{}, false
	}
	return ref, true
}

// decodeSaveArtifactResultRefPayload strictly decodes the result-mode
// reference a save_artifact result stored.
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
	if !uniqueJSONKeys(raw, resultRefPayloadKeys) || !validStoredResultRef(ref) {
		return tools.ResultRef{}, false
	}
	return ref, true
}

// validStoredResultRef reports whether ref is a complete typed result
// reference carrying the artifact id readers use.
func validStoredResultRef(ref tools.ResultRef) bool {
	return tools.ValidArtifactID(ref.ArtifactID) && tools.ValidResultRef(ref)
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
