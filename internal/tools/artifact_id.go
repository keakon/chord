package tools

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
)

// ArtifactIDMap resolves a session's artifact ids to the references they were
// issued for. A request builds it from the structured references that request
// carries; nothing about the artifact is decoded from the id itself.
type ArtifactIDMap map[string]ArtifactRef

// ValidArtifactID reports whether s is a well-formed artifact id: the decimal
// form AllocateArtifactID returns, without padding or sign.
func ValidArtifactID(s string) bool {
	value, err := strconv.ParseUint(s, 10, 64)
	return err == nil && value > 0 && strconv.FormatUint(value, 10) == s
}

// ArtifactRefFromResult expresses a typed ResultRef with the ArtifactRef
// identity artifact ids are issued for, so both kinds are read by artifact_id.
func ArtifactRefFromResult(ref ResultRef) ArtifactRef {
	return ArtifactRef{
		ArtifactID: ref.ArtifactID,
		ID:         ref.ID,
		Type:       ref.ResultType,
		RelPath:    ref.RelPath,
		Path:       ref.RelPath,
		SHA256:     ref.SHA256,
		SizeBytes:  ref.SizeBytes,
	}
}

// BuildArtifactIDMap indexes refs by artifact id. An id bound to two different
// references is withdrawn: neither can be read by id, and every other id keeps
// working.
func BuildArtifactIDMap(refs []ArtifactRef) ArtifactIDMap {
	var ids ArtifactIDMap
	withdrawn := make(map[string]struct{})
	for _, ref := range refs {
		ref = NormalizeArtifactRef(ref)
		if !ValidArtifactID(ref.ArtifactID) || !isReadableArtifactRefPath(ref.RelPath) {
			continue
		}
		if _, bad := withdrawn[ref.ArtifactID]; bad {
			continue
		}
		existing, ok := ids[ref.ArtifactID]
		if !ok {
			if ids == nil {
				ids = make(ArtifactIDMap, len(refs))
			}
			ids[ref.ArtifactID] = ref
			continue
		}
		if artifactRefIdentity(existing) != artifactRefIdentity(ref) {
			delete(ids, ref.ArtifactID)
			withdrawn[ref.ArtifactID] = struct{}{}
			log.Warnf("artifact_id is bound to conflicting references; it cannot be read artifact_id=%v rel_path=%v", ref.ArtifactID, ref.RelPath)
		}
	}
	return ids
}

// artifactRefIdentity names the stored artifact a reference points at: one
// path holding one content version under one type. It is the key that decides
// whether two references may share an artifact id.
func artifactRefIdentity(ref ArtifactRef) string {
	return strings.Join([]string{ref.RelPath, ref.ID, ref.Type, ref.SHA256}, "\x00")
}

func CloneArtifactIDMap(ids ArtifactIDMap) ArtifactIDMap {
	if len(ids) == 0 {
		return nil
	}
	clone := make(ArtifactIDMap, len(ids))
	maps.Copy(clone, ids)
	return clone
}

// isReadableArtifactRefPath reports whether relPath names a text artifact
// under the session artifacts root. Images keep their image-specific reference
// and never resolve through read_artifact's artifact_id map.
func isReadableArtifactRefPath(relPath string) bool {
	return strings.HasPrefix(relPath, "artifacts/") && IsCanonicalArtifactPath(relPath)
}

// ObserveArtifactIDFloor raises floor to id when id is a well-formed artifact
// id.
func ObserveArtifactIDFloor(floor *uint64, id string) {
	if !ValidArtifactID(id) {
		return
	}
	if value, err := strconv.ParseUint(id, 10, 64); err == nil && value > *floor {
		*floor = value
	}
}

// ObserveMessageArtifactIDFloor raises floor for every artifact id a transcript
// record carries in runtime-written structured fields. Model-visible text and
// model-supplied tool arguments are never scanned: an id the runtime never
// issued cannot advance a session's counter.
func ObserveMessageArtifactIDFloor(floor *uint64, msg message.Message) {
	observeRefs := func(raw json.RawMessage) {
		if len(raw) == 0 {
			return
		}
		var refs []ArtifactRef
		if err := json.Unmarshal(raw, &refs); err != nil {
			return
		}
		for _, ref := range refs {
			ObserveArtifactIDFloor(floor, NormalizeArtifactRef(ref).ArtifactID)
		}
	}
	observeRefs(msg.RequestArtifactRefs)
	if msg.Mailbox != nil {
		observeRefs(msg.Mailbox.ArtifactRefs)
	}
	if len(msg.ResultRefs) > 0 {
		var results []ResultRef
		if err := json.Unmarshal(msg.ResultRefs, &results); err == nil {
			for _, ref := range results {
				ObserveArtifactIDFloor(floor, strings.TrimSpace(ref.ArtifactID))
			}
		}
	}
	if msg.Role != message.RoleTool || !message.IsToolResultSuccessStatus(msg.ToolStatus) || strings.TrimSpace(msg.ToolPayload) == "" {
		return
	}
	// Only a complete save_artifact reference shape counts, so free-form JSON
	// from another tool that happens to contain an artifact_id key cannot
	// advance the counter.
	if ref, ok := decodeStoredArtifactRefPayload(msg.ToolPayload); ok {
		ObserveArtifactIDFloor(floor, ref.ArtifactID)
	} else if ref, ok := decodeStoredResultRefPayload(msg.ToolPayload); ok {
		ObserveArtifactIDFloor(floor, ref.ArtifactID)
	}
}

// ArtifactIDSequenceFloor returns the highest artifact id carried by the
// structured references of a transcript prefix.
func ArtifactIDSequenceFloor(messages []message.Message) uint64 {
	var floor uint64
	for _, msg := range messages {
		ObserveMessageArtifactIDFloor(&floor, msg)
	}
	return floor
}

func decodeStoredArtifactRefPayload(raw string) (ArtifactRef, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var ref ArtifactRef
	if err := decoder.Decode(&ref); err != nil {
		return ArtifactRef{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ArtifactRef{}, false
	}
	ref = NormalizeArtifactRef(ref)
	if !ValidArtifactID(ref.ArtifactID) || ref.ID == "" || ref.Type == "" || ref.Path != ref.RelPath ||
		!isReadableArtifactRefPath(ref.RelPath) || len(ref.SHA256) != 64 || ref.SizeBytes <= 0 {
		return ArtifactRef{}, false
	}
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return ArtifactRef{}, false
	}
	return ref, true
}

func decodeStoredResultRefPayload(raw string) (ResultRef, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var ref ResultRef
	if err := decoder.Decode(&ref); err != nil {
		return ResultRef{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ResultRef{}, false
	}
	ref.ArtifactID = strings.TrimSpace(ref.ArtifactID)
	if !ValidArtifactID(ref.ArtifactID) || !ValidResultRef(ref) {
		return ResultRef{}, false
	}
	return ref, true
}

// ResolveArtifactID returns the reference an artifact id was issued for.
func ResolveArtifactID(ids ArtifactIDMap, artifactID string) (ArtifactRef, error) {
	ref, ok := ids[artifactID]
	if !ok {
		return ArtifactRef{}, fmt.Errorf("unknown artifact_id %s: copy the artifact_id carried by an artifact reference in this session", artifactID)
	}
	return ref, nil
}
