package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/texttruncate"
	"github.com/keakon/chord/internal/tooloutput"
)

// ErrResultStoreIO marks a result-store read, write, or integrity failure that
// a model cannot repair by resubmitting different Complete arguments. Callers
// classify it as terminal: retrying cannot create a working store.
var ErrResultStoreIO = errors.New("result store I/O failure")

// ArtifactRef is a typed reference to a runtime-managed artifact.
// Paths are session-relative and must stay within the active session directory.
type ArtifactRef struct {
	// ArtifactID is the session-unique number read_artifact accepts for this
	// artifact. The runtime allocates it when the artifact is stored. It is a
	// handle, not a locator or a grant: it resolves only through the structured
	// references a request carries.
	ArtifactID     string `json:"artifact_id,omitempty"`
	ID             string `json:"id,omitempty"`
	Type           string `json:"type,omitempty"`
	RelPath        string `json:"rel_path,omitempty"`
	Path           string `json:"path,omitempty"`
	Description    string `json:"description,omitempty"`
	MimeType       string `json:"mime_type,omitempty"`
	SizeBytes      int64  `json:"size_bytes,omitzero"`
	CreatedByTask  string `json:"created_by_task,omitempty"`
	CreatedByAgent string `json:"created_by_agent,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
}

// ResultRef is a reference to an immutable, content-addressed result. ID binds
// the result type to the content digest and names the stored object; ArtifactID
// is the handle readers use.
type ResultRef struct {
	ArtifactID string `json:"artifact_id,omitempty"`
	ID         string `json:"id"`
	ResultType string `json:"result_type"`
	RelPath    string `json:"rel_path"`
	SHA256     string `json:"sha256"`
	SizeBytes  int64  `json:"size_bytes"`
}

func NormalizeArtifactRef(ref ArtifactRef) ArtifactRef {
	ref.ArtifactID = strings.TrimSpace(ref.ArtifactID)
	ref.ID = strings.TrimSpace(ref.ID)
	ref.Type = strings.TrimSpace(ref.Type)
	ref.RelPath = strings.TrimSpace(ref.RelPath)
	ref.Path = strings.TrimSpace(ref.Path)
	ref.Description = strings.TrimSpace(ref.Description)
	ref.MimeType = strings.TrimSpace(ref.MimeType)
	ref.CreatedByTask = strings.TrimSpace(ref.CreatedByTask)
	ref.CreatedByAgent = strings.TrimSpace(ref.CreatedByAgent)
	ref.SHA256 = strings.ToLower(strings.TrimSpace(ref.SHA256))
	if ref.RelPath == "" && ref.Path != "" {
		ref.RelPath = ref.Path
	}
	if ref.Path == "" && ref.RelPath != "" {
		ref.Path = ref.RelPath
	}
	return ref
}

func NormalizeArtifactRefs(refs []ArtifactRef) []ArtifactRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]ArtifactRef, 0, len(refs))
	seen := make(map[ArtifactRef]struct{}, len(refs))
	for _, ref := range refs {
		ref = NormalizeArtifactRef(ref)
		if ref.ID == "" && ref.RelPath == "" && ref.Description == "" {
			continue
		}
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func writeArtifactString(f *os.File, content string) error {
	n, err := f.WriteString(content)
	if err != nil {
		return err
	}
	if n != len(content) {
		return io.ErrShortWrite
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

const (
	maxImmutableResultBytes = 10 * 1024 * 1024
	MaxInlineResultBytes    = 32 * 1024
)

// canonicalResultObject validates a typed result and returns its canonical
// encoding: the trimmed result type plus the re-marshalled object with a
// trailing newline. The size ceiling is maxImmutableResultBytes, the limit of
// the store the canonical form is written to.
func canonicalResultObject(resultType string, raw json.RawMessage) (string, []byte, error) {
	resultType = strings.TrimSpace(resultType)
	if resultType == "" {
		return "", nil, fmt.Errorf("result_type is required")
	}
	if len(resultType) > 256 {
		return "", nil, fmt.Errorf("result_type exceeds maximum size 256 bytes")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil, fmt.Errorf("result must be a JSON object")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
		return "", nil, fmt.Errorf("result must be a JSON object")
	}
	canonical, err := jsonx.Marshal(object)
	if err != nil {
		return "", nil, fmt.Errorf("canonicalize result: %w", err)
	}
	canonical = append(canonical, '\n')
	if len(canonical) > maxImmutableResultBytes {
		return "", nil, fmt.Errorf("result exceeds maximum size %d bytes", maxImmutableResultBytes)
	}
	return resultType, canonical, nil
}

func resultRefID(resultType, digest string) string {
	typeSum := sha256.Sum256([]byte(resultType + "\x00" + digest))
	return "sha256-" + hex.EncodeToString(typeSum[:])
}

func SaveImmutableResult(sessionDir, resultType string, raw json.RawMessage) (ResultRef, json.RawMessage, error) {
	resultType, canonical, err := canonicalResultObject(resultType, raw)
	if err != nil {
		return ResultRef{}, nil, err
	}
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return ResultRef{}, nil, fmt.Errorf("%w: session directory is unavailable", ErrResultStoreIO)
	}
	sum := sha256.Sum256(canonical)
	digest := hex.EncodeToString(sum[:])
	id := resultRefID(resultType, digest)
	relPath := filepath.ToSlash(filepath.Join("artifacts", "results", id+".json"))
	abs := filepath.Join(sessionDir, filepath.FromSlash(relPath))
	f, err := privatefs.OpenFile(sessionDir, abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		if !os.IsExist(err) {
			return ResultRef{}, nil, fmt.Errorf("%w: open immutable result: %w", ErrResultStoreIO, err)
		}
		existingDigest, hashErr := fileSHA256(abs)
		if hashErr != nil {
			return ResultRef{}, nil, fmt.Errorf("%w: verify existing immutable result %s: %w", ErrResultStoreIO, id, hashErr)
		}
		if existingDigest != digest {
			return ResultRef{}, nil, fmt.Errorf("%w: immutable result path collision for %s", ErrResultStoreIO, id)
		}
	} else {
		written, err := f.Write(canonical)
		if err == nil && written != len(canonical) {
			err = io.ErrShortWrite
		}
		if err != nil {
			_ = f.Close()
			_ = os.Remove(abs)
			return ResultRef{}, nil, fmt.Errorf("%w: write immutable result: %w", ErrResultStoreIO, err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(abs)
			return ResultRef{}, nil, fmt.Errorf("%w: sync immutable result: %w", ErrResultStoreIO, err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(abs)
			return ResultRef{}, nil, fmt.Errorf("%w: close immutable result: %w", ErrResultStoreIO, err)
		}
	}
	ref := ResultRef{ID: id, ResultType: resultType, RelPath: relPath, SHA256: digest, SizeBytes: int64(len(canonical))}
	inline := append(json.RawMessage(nil), canonical[:len(canonical)-1]...)
	return ref, inline, nil
}

// ValidResultRef reports whether ref is internally consistent: its id is the
// content address of its result type and digest, and it names the object at
// the path that address maps to. The store is not consulted.
func ValidResultRef(ref ResultRef) bool {
	ref.ID = strings.TrimSpace(ref.ID)
	ref.ResultType = strings.TrimSpace(ref.ResultType)
	ref.RelPath = filepath.ToSlash(strings.TrimSpace(ref.RelPath))
	ref.SHA256 = strings.ToLower(strings.TrimSpace(ref.SHA256))
	if ref.ID == "" || ref.ResultType == "" || ref.RelPath == "" || len(ref.SHA256) != sha256.Size*2 || ref.SizeBytes <= 0 {
		return false
	}
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return false
	}
	if ref.ID != resultRefID(ref.ResultType, ref.SHA256) {
		return false
	}
	return ref.RelPath == filepath.ToSlash(filepath.Join("artifacts", "results", ref.ID+".json"))
}

func ValidateResultRef(sessionDir string, ref ResultRef, expectedType string) (ResultRef, error) {
	ref.ID = strings.TrimSpace(ref.ID)
	ref.ResultType = strings.TrimSpace(ref.ResultType)
	ref.RelPath = filepath.ToSlash(strings.TrimSpace(ref.RelPath))
	ref.SHA256 = strings.ToLower(strings.TrimSpace(ref.SHA256))
	if ref.ID == "" || ref.ResultType == "" || ref.SHA256 == "" || ref.SizeBytes <= 0 {
		return ResultRef{}, fmt.Errorf("result_ref requires id, result_type, sha256, and positive size_bytes")
	}
	if expectedType = strings.TrimSpace(expectedType); expectedType != "" && ref.ResultType != expectedType {
		return ResultRef{}, fmt.Errorf("result_ref result_type %q does not match %q", ref.ResultType, expectedType)
	}
	if len(ref.SHA256) != sha256.Size*2 {
		return ResultRef{}, fmt.Errorf("result_ref sha256 must be a 64-character digest")
	}
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return ResultRef{}, fmt.Errorf("result_ref sha256 must be hexadecimal")
	}
	if ref.ID != resultRefID(ref.ResultType, ref.SHA256) {
		return ResultRef{}, fmt.Errorf("result_ref id does not match result_type and sha256")
	}
	expectedRelPath := filepath.ToSlash(filepath.Join("artifacts", "results", ref.ID+".json"))
	if ref.RelPath == "" {
		ref.RelPath = expectedRelPath
	} else if ref.RelPath != expectedRelPath {
		return ResultRef{}, fmt.Errorf("result_ref rel_path does not match id")
	}
	validated, err := validateResultRefFile(sessionDir, ref)
	if err != nil {
		return ResultRef{}, err
	}
	return validated, nil
}

// validateResultRefFile separates model-repairable ref mistakes from store
// failures. The digest is checked before the caller-supplied size: a wrong
// size with the right content is a typo the model can fix, while a digest that
// does not match the content-addressed file is store corruption (or a tampered
// file) that resubmitting different arguments cannot repair.
func validateResultRefFile(sessionDir string, ref ResultRef) (ResultRef, error) {
	abs, err := ResolveSessionArtifactPath(sessionDir, ref.RelPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ResultRef{}, fmt.Errorf("result_ref path: %w", err)
		}
		return ResultRef{}, fmt.Errorf("%w: resolve result %s path: %w", ErrResultStoreIO, ref.ID, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		// A missing ref is stale or malformed input the worker can correct.
		if errors.Is(err, os.ErrNotExist) {
			return ResultRef{}, fmt.Errorf("result_ref %s: %w", ref.ID, err)
		}
		return ResultRef{}, fmt.Errorf("%w: stat result %s: %w", ErrResultStoreIO, ref.ID, err)
	}
	if !info.Mode().IsRegular() {
		return ResultRef{}, fmt.Errorf("%w: result_ref %s is not a regular file", ErrResultStoreIO, ref.ID)
	}
	digest, err := fileSHA256(abs)
	if err != nil {
		return ResultRef{}, fmt.Errorf("%w: hash result %s: %w", ErrResultStoreIO, ref.ID, err)
	}
	if digest != ref.SHA256 {
		return ResultRef{}, fmt.Errorf("%w: result %s digest mismatch: expected %s, got %s", ErrResultStoreIO, ref.ID, ref.SHA256, digest)
	}
	if info.Size() != ref.SizeBytes {
		return ResultRef{}, fmt.Errorf("result_ref size_bytes mismatch for %s: expected %d, got %d; resubmit the size_bytes returned by save_artifact", ref.ID, ref.SizeBytes, info.Size())
	}
	return ref, nil
}

// RegisterArtifactRefs turns caller-supplied artifact references into the
// runtime-owned form. Each reference is validated against the session store,
// carries the digest and size of the file as stored, and is issued the
// artifact id readers use. An id the caller supplies itself is never trusted.
func RegisterArtifactRefs(ctx context.Context, sessionDir string, known ArtifactIDMap, refs []ArtifactRef) ([]ArtifactRef, error) {
	refs, err := ValidateArtifactRefs(sessionDir, refs)
	if err != nil {
		return nil, err
	}
	issued := issuedIDsFor(known)
	for i := range refs {
		ref := NormalizeArtifactRef(refs[i])
		if ref.SHA256 == "" || ref.SizeBytes <= 0 {
			abs, err := ResolveSessionArtifactPath(sessionDir, ref.RelPath)
			if err != nil {
				return nil, fmt.Errorf("artifact %d: %w", i+1, err)
			}
			if ref.SHA256 == "" {
				if ref.SHA256, err = fileSHA256(abs); err != nil {
					return nil, fmt.Errorf("%w: artifact %d hash: %w", ErrResultStoreIO, i+1, err)
				}
			}
			info, err := os.Stat(abs)
			if err != nil {
				return nil, fmt.Errorf("%w: artifact %d: %w", ErrResultStoreIO, i+1, err)
			}
			ref.SizeBytes = info.Size()
		}
		if isReadableArtifactRefPath(ref.RelPath) {
			if ref.ArtifactID, err = issued.issue(ctx, sessionDir, ref); err != nil {
				return nil, fmt.Errorf("artifact %d: %w", i+1, err)
			}
		} else {
			// Images and other non-artifact locators keep their own reference
			// form; read_artifact resolves only artifacts/ by artifact_id.
			ref.ArtifactID = ""
		}
		refs[i] = ref
	}
	return refs, nil
}

// RegisterResultRef gives a typed result reference the artifact id readers
// use, so the completion carrying it can be read by artifact_id.
func RegisterResultRef(ctx context.Context, sessionDir string, known ArtifactIDMap, ref ResultRef) (ResultRef, error) {
	id, err := issuedIDsFor(known).issue(ctx, sessionDir, ArtifactRefFromResult(ref))
	if err != nil {
		return ResultRef{}, err
	}
	ref.ArtifactID = id
	return ref, nil
}

// issuedArtifactIDs maps the artifacts a request already carries to their
// ids. Issuing through it keeps one stored artifact under one id: a worker
// handing back what it was given does not mint a second number for it.
type issuedArtifactIDs map[string]string

func issuedIDsFor(known ArtifactIDMap) issuedArtifactIDs {
	issued := make(issuedArtifactIDs, len(known))
	for id, ref := range known {
		issued[artifactRefIdentity(ref)] = id
	}
	return issued
}

func (issued issuedArtifactIDs) issue(ctx context.Context, sessionDir string, ref ArtifactRef) (string, error) {
	identity := artifactRefIdentity(ref)
	if id := issued[identity]; id != "" {
		return id, nil
	}
	id, err := AllocateArtifactID(ctx, sessionDir)
	if err != nil {
		return "", err
	}
	issued[identity] = id
	return id, nil
}

// LoadResultContent reads back the immutable result a validated ref points at.
// Callers must have validated the ref with ValidateResultRef first: the digest
// is what binds the ref to its content, and this helper only maps that
// validated path back to bytes.
func LoadResultContent(sessionDir string, ref ResultRef) (json.RawMessage, error) {
	abs, err := ResolveSessionArtifactPath(sessionDir, ref.RelPath)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("%w: read result %s: %w", ErrResultStoreIO, ref.ID, err)
	}
	return data, nil
}

// SaveArtifactTool writes a runtime artifact under the active session artifacts dir.
type SaveArtifactTool struct{}

type saveArtifactArgs struct {
	Filename    string          `json:"filename"`
	Type        string          `json:"type,omitempty"`
	Description string          `json:"description,omitempty"`
	Content     string          `json:"content"`
	MimeType    string          `json:"mime_type,omitempty"`
	Mode        string          `json:"mode,omitempty"`
	ResultType  string          `json:"result_type,omitempty"`
	Result      json.RawMessage `json:"result,omitzero"`
}

func (SaveArtifactTool) Name() string { return NameSaveArtifact }

func (SaveArtifactTool) Description() string {
	return "Save a runtime artifact for optional downstream worker handoff, such as a research report, task graph, review report, or verification log. This writes only under the current session's artifacts directory and does not modify project files. Multiple artifacts are allowed. File mode: provide filename and content, and use mode=create for a new artifact, mode=append to add to an existing artifact, and mode=overwrite to replace an existing artifact intentionally. " +
		"Result mode: provide result_type with a JSON-object result instead of filename, content, and mode to store it as an immutable content-addressed result under artifacts/results/; the returned ResultRef can be passed directly as complete's result_ref. The two modes are mutually exclusive: one call uses either the file fields or result_type/result, never both."
}

func (SaveArtifactTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"filename": map[string]any{
				"type":        "string",
				"description": "Artifact filename, for example research.md. Path separators are stripped.",
			},
			"type": map[string]any{
				"type":        "string",
				"description": "Artifact type, for example research_report, task_graph, review_report, or verification_log. Defaults to handoff_note.",
			},
			"description": map[string]any{
				"type":        "string",
				"description": "Short description of the artifact.",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "Content to write. For append mode, this content is appended as a new block.",
			},
			"mime_type": map[string]any{
				"type":        "string",
				"description": "Optional MIME type, defaults to text/markdown.",
			},
			"mode": map[string]any{
				"type":        "string",
				"description": "Write mode: create (default, fail if file exists), append (append content), or overwrite (replace existing content).",
				"enum":        []string{"create", "append", "overwrite"},
			},
			"result_type": map[string]any{
				"type":        "string",
				"description": "Application-defined result media type. Must be given together with result and without filename, content, or mode.",
			},
			"result": map[string]any{
				"type":        "object",
				"description": "JSON object to persist without runtime interpretation. Must be given together with result_type and without filename, content, or mode.",
			},
		},
		"additionalProperties": false,
	}
}

func (SaveArtifactTool) IsReadOnly() bool { return false }

func (SaveArtifactTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args saveArtifactArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	sessionDir := SessionDirFromContext(ctx)
	if strings.TrimSpace(sessionDir) == "" {
		return "", fmt.Errorf("session directory is unavailable")
	}
	content := strings.TrimSpace(args.Content)
	rawResult := bytes.TrimSpace(args.Result)
	// A present-but-invalid result (including explicit JSON null) counts as
	// provided, so it falls through to canonicalResultObject's object check
	// instead of being reported as an absent result. This check is what a
	// model-issued call and an unvalidated direct call both rely on.
	resultProvided := len(rawResult) > 0
	if args.ResultType != "" || resultProvided {
		if strings.TrimSpace(args.Filename) != "" || content != "" || strings.TrimSpace(args.Mode) != "" {
			return "", fmt.Errorf("result_type/result cannot be combined with filename, content, or mode")
		}
		if strings.TrimSpace(args.ResultType) == "" {
			return "", fmt.Errorf("result_type is required when result is provided")
		}
		if !resultProvided {
			return "", fmt.Errorf("result is required when result_type is provided")
		}
		ref, _, err := SaveImmutableResult(sessionDir, args.ResultType, args.Result)
		if err != nil {
			return "", err
		}
		if ref.ArtifactID, err = AllocateArtifactID(ctx, sessionDir); err != nil {
			return "", err
		}
		out, err := jsonx.Marshal(ref)
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	filename := sanitizeArtifactFilename(args.Filename)
	if filename == "" && content == "" {
		return "", fmt.Errorf("filename and content are required when result_type/result are not provided")
	}
	if content == "" {
		return "", fmt.Errorf("content is required")
	}
	if filename == "" {
		return "", fmt.Errorf("filename is required")
	}
	artifactID, err := AllocateArtifactID(ctx, sessionDir)
	if err != nil {
		return "", err
	}
	agentID := sanitizeArtifactPathComponent(AgentIDFromContext(ctx))
	if agentID == "" {
		agentID = "agent"
	}
	taskID := sanitizeArtifactPathComponent(TaskIDFromContext(ctx))
	if taskID == "" {
		taskID = "task"
	}
	artifactType := sanitizeArtifactPathComponent(args.Type)
	if artifactType == "" {
		artifactType = "handoff_note"
	}
	dir := filepath.Join(sessionDir, "artifacts", "subagents", agentID, taskID)
	abs := filepath.Join(dir, filename)
	mode := strings.TrimSpace(strings.ToLower(args.Mode))
	if mode == "" {
		mode = "create"
	}
	var writeErr error
	switch mode {
	case "create":
		f, err := privatefs.OpenFile(sessionDir, abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			if os.IsExist(err) {
				return "", fmt.Errorf("artifact already exists; use mode=append or mode=overwrite to update it")
			}
			return "", err
		}
		writeErr = writeArtifactString(f, content+"\n")
		closeErr := f.Close()
		if writeErr == nil {
			writeErr = closeErr
		}
	case "append":
		f, err := privatefs.OpenFile(sessionDir, abs, os.O_WRONLY|os.O_CREATE|os.O_APPEND)
		if err != nil {
			return "", err
		}
		if info, err := f.Stat(); err == nil && info.Size() > 0 {
			writeErr = writeArtifactString(f, "\n")
		}
		if writeErr == nil {
			writeErr = writeArtifactString(f, content+"\n")
		}
		closeErr := f.Close()
		if writeErr == nil {
			writeErr = closeErr
		}
	case "overwrite":
		f, err := privatefs.OpenFile(sessionDir, abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return "", err
		}
		writeErr = writeArtifactString(f, content+"\n")
		closeErr := f.Close()
		if writeErr == nil {
			writeErr = closeErr
		}
	default:
		return "", fmt.Errorf("invalid mode %q: expected create, append, or overwrite", args.Mode)
	}
	if writeErr != nil {
		return "", writeErr
	}
	rel, err := filepath.Rel(sessionDir, abs)
	if err != nil {
		return "", err
	}
	info, _ := os.Stat(abs)
	mimeType := strings.TrimSpace(args.MimeType)
	if mimeType == "" {
		mimeType = "text/markdown"
	}
	ref := ArtifactRef{
		ArtifactID:     artifactID,
		ID:             strings.TrimSuffix(filename, filepath.Ext(filename)),
		Type:           artifactType,
		RelPath:        filepath.ToSlash(rel),
		Path:           filepath.ToSlash(rel),
		Description:    strings.TrimSpace(args.Description),
		MimeType:       mimeType,
		CreatedByTask:  TaskIDFromContext(ctx),
		CreatedByAgent: AgentIDFromContext(ctx),
	}
	if info != nil {
		ref.SizeBytes = info.Size()
	}
	ref.SHA256, err = fileSHA256(abs)
	if err != nil {
		return "", fmt.Errorf("hash artifact: %w", err)
	}
	out, err := jsonx.Marshal(NormalizeArtifactRef(ref))
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func sanitizeArtifactPathComponent(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func sanitizeArtifactFilename(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = filepath.Base(filepath.FromSlash(s))
	s = strings.TrimSpace(s)
	if s == "." || s == ".." {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "._-")
}

// ReadArtifactTool reads only artifacts under the active session artifacts dir.
type ReadArtifactTool struct{}

type readArtifactArgs struct {
	ArtifactID     json.RawMessage `json:"artifact_id,omitzero"`
	Path           string          `json:"path,omitempty"`
	RelPath        string          `json:"rel_path,omitempty"`
	Offset         *int            `json:"offset,omitzero"`
	Limit          *int            `json:"limit,omitzero"`
	ByteOffset     *int            `json:"byte_offset,omitzero"`
	ByteLimit      *int            `json:"byte_limit,omitzero"`
	ExpectedSHA256 string          `json:"expected_sha256,omitempty"`
}

func parseReadArtifactID(raw json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", fmt.Errorf("artifact_id must be a string or positive JSON integer: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return "", fmt.Errorf("artifact_id must contain one JSON value: %w", err)
		}
		return "", fmt.Errorf("artifact_id must contain one JSON value")
	}
	switch value := value.(type) {
	case nil:
		return "", nil
	case string:
		return strings.TrimSpace(value), nil
	case json.Number:
		id := value.String()
		if !ValidArtifactID(id) {
			return "", fmt.Errorf("artifact_id must be a canonical positive decimal integer")
		}
		return id, nil
	default:
		return "", fmt.Errorf("artifact_id must be a string or positive JSON integer")
	}
}

func (ReadArtifactTool) Name() string { return NameReadArtifact }

func (ReadArtifactTool) Description() string {
	return "Read a runtime artifact by artifact_id or session-relative path. artifact_id is the decimal ID carried by a mailbox message, task result, save_artifact output, or stored hosted-tool result; pass it as a JSON string (for example, {\"artifact_id\":\"24\"}). A bare positive JSON integer is also accepted and normalized, but prefer the string form. artifact_id cannot be combined with path or rel_path. Line paging uses a 1-based offset (1 = first line) and defaults to 2000 lines. For content with an extremely long single line, supply byte_offset (0-based UTF-8 rune boundary) and optional byte_limit; pages contain complete runes and may exceed byte_limit by up to 3 bytes. The result reports the page range and whole-file SHA-256. expected_sha256 optionally checks content against an ArtifactRef snapshot."
}

func (ReadArtifactTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"artifact_id": map[string]any{
				"type":        "string",
				"description": "Canonical positive decimal string from an artifact reference. A bare positive JSON integer is also accepted and normalized. Provide instead of path or rel_path.",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Session-relative artifact path, for example artifacts/subagents/agent-1/report.md. Provide path or rel_path.",
			},
			"rel_path": map[string]any{
				"type":        "string",
				"description": "Alias for path.",
			},
			"offset":          map[string]any{"type": "integer", "minimum": 0, "description": "1-based line number to start reading from (1 = the first line); 0 or omitted means the first line. Defaults to 1."},
			"limit":           map[string]any{"type": "integer", "minimum": 1, "maximum": tooloutput.MaxOutputLines, "description": "Maximum lines to return. Defaults to 2000."},
			"byte_offset":     map[string]any{"type": "integer", "minimum": 0, "description": "0-based byte offset for byte paging; must be a UTF-8 rune boundary. Use byte_offset/byte_limit when a single line is too long for line paging. Cannot be combined with offset/limit."},
			"byte_limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": maxArtifactBytePage, "description": "Maximum bytes to return for byte paging. A page may exceed this by up to 3 bytes to finish a UTF-8 rune. Defaults to 8192. Cannot be combined with offset/limit."},
			"expected_sha256": map[string]any{"type": "string", "description": "Optional lowercase SHA-256 digest expected for the complete artifact."},
		},
		"additionalProperties": false,
	}
}

func (ReadArtifactTool) shapeArgumentValue(key string, value any) (any, bool) {
	if key != "artifact_id" {
		return nil, false
	}
	id, ok := value.(json.Number)
	if !ok || !ValidArtifactID(id.String()) {
		return nil, false
	}
	return id.String(), true
}

func (ReadArtifactTool) IsReadOnly() bool { return true }

func (ReadArtifactTool) ConcurrencySafeReadOnly(json.RawMessage) bool { return true }

// ConcurrencyPolicy names the artifact as the resource so a read never
// serializes against unrelated reads; an unusable path falls back to the
// exclusive default.
func (ReadArtifactTool) ConcurrencyPolicy(args json.RawMessage) ConcurrencyPolicy {
	var parsed readArtifactArgs
	if err := json.Unmarshal(unwrapToolArgs(args), &parsed); err != nil {
		return ConcurrencyPolicy{}
	}
	path := strings.TrimSpace(parsed.Path)
	if path == "" {
		path = strings.TrimSpace(parsed.RelPath)
	}
	artifactID, err := parseReadArtifactID(parsed.ArtifactID)
	if err != nil {
		return ConcurrencyPolicy{}
	}
	if artifactID != "" {
		return ConcurrencyPolicy{Resources: []string{"artifact-id:" + artifactID}, Mode: ConcurrencyModeRead}
	}
	if path == "" {
		return ConcurrencyPolicy{}
	}
	return ConcurrencyPolicy{Resources: []string{"artifact:" + path}, Mode: ConcurrencyModeRead}
}

func (ReadArtifactTool) CanRenderBeforeToolUseEnd(json.RawMessage) bool { return true }

func (ReadArtifactTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args readArtifactArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	artifactID, err := parseReadArtifactID(args.ArtifactID)
	if err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	sessionDir := SessionDirFromContext(ctx)
	if strings.TrimSpace(sessionDir) == "" {
		return "", fmt.Errorf("session directory is unavailable")
	}
	rel := strings.TrimSpace(args.Path)
	if rel == "" {
		rel = strings.TrimSpace(args.RelPath)
	}
	expected := strings.ToLower(strings.TrimSpace(args.ExpectedSHA256))
	var boundRef *ArtifactRef
	if artifactID != "" {
		if rel != "" {
			return "", fmt.Errorf("artifact_id cannot be combined with path or rel_path")
		}
		if !ValidArtifactID(artifactID) {
			return "", fmt.Errorf("artifact_id must be the number carried by an artifact reference")
		}
		ref, err := ResolveArtifactID(ArtifactIDsFromContext(ctx), artifactID)
		if err != nil {
			return "", err
		}
		if expected != "" && expected != ref.SHA256 {
			return "", fmt.Errorf("expected_sha256 does not match the bound artifact ref")
		}
		expected = ref.SHA256
		rel = ref.RelPath
		boundRef = &ref
	} else if rel == "" {
		return "", fmt.Errorf("artifact path is required. Pass the artifact_id of a referenced artifact, or copy the exact, complete session-relative path into path or rel_path. Do not guess the path")
	}
	opened, err := openArtifactFile(ProjectSessionsDirFromContext(ctx), sessionDir, rel)
	if err != nil {
		return "", err
	}
	defer opened.Close()
	result, err := readArtifactPageOrBytesFile(opened.file, opened.info, args)
	if err != nil {
		return "", err
	}
	if err := opened.verifyStable(); err != nil {
		return "", err
	}
	if expected != "" {
		if len(expected) != sha256.Size*2 {
			return "", fmt.Errorf("expected_sha256 must be a 64-character hexadecimal SHA-256 digest")
		}
		if _, err := hex.DecodeString(expected); err != nil {
			return "", fmt.Errorf("expected_sha256 must be hexadecimal")
		}
		if expected != result.SHA256 {
			return "", fmt.Errorf("artifact digest mismatch: expected %s, got %s", expected, result.SHA256)
		}
	}
	// An id issued for an ordinary ArtifactRef may name an editable file; a
	// typed ResultRef is immutable and never returns an edit path.
	ordinaryArtifactRef := boundRef != nil && !strings.HasPrefix(rel, "artifacts/results/")
	if boundRef != nil {
		result.ArtifactID = artifactID
		if !ordinaryArtifactRef {
			result.ResultType = boundRef.Type
		}
	}
	if ordinaryArtifactRef && !isImmutableResultArtifactPath(opened.sessionPath, opened.resolvedPath) {
		if evaluate := ArtifactEditAccessEvaluatorFromContext(ctx); evaluate != nil {
			result.EditAccess = evaluate(opened.resolvedPath)
			if result.EditAccess.EditVisible && result.EditAccess.Edit == permission.ActionAllow ||
				result.EditAccess.ApplyPatchVisible && result.EditAccess.ApplyPatch == permission.ActionAllow {
				result.EditablePath = artifactEditPath(ToolBaseDirFromContext(ctx), opened.resolvedPath)
			} else if result.EditAccess.EditVisible && result.EditAccess.Edit == permission.ActionAsk ||
				result.EditAccess.ApplyPatchVisible && result.EditAccess.ApplyPatch == permission.ActionAsk {
				result.ConfirmationPath = artifactEditPath(ToolBaseDirFromContext(ctx), opened.resolvedPath)
			}
		}
	}
	return result.render(), nil
}

func artifactEditPath(baseDir, artifactPath string) string {
	artifactAbs, err := filepath.Abs(artifactPath)
	if err != nil {
		return ""
	}
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return artifactAbs
	}
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return artifactAbs
	}
	rel, err := filepath.Rel(resolveArtifactSymlinks(baseAbs), resolveArtifactSymlinks(artifactAbs))
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return rel
	}
	return artifactAbs
}

// resolveArtifactSymlinks returns path with symbolic links resolved, or the
// cleaned path when it cannot be resolved. An artifact path is always
// compared against a resolved directory: the reader resolves the artifact
// itself, so a session or tool base directory reached through a symbolic
// link (a symlinked home or temp directory) would otherwise never match it.
func resolveArtifactSymlinks(path string) string {
	if resolved, err := filepath.EvalSymlinks(filepath.Clean(path)); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// isImmutableResultArtifactPath reports whether artifactPath is a typed
// ResultRef under artifacts/results, by the file it really names: an ordinary
// alias that is a symbolic link to a result file is immutable as well. It
// fails closed: a session directory or artifact that cannot be resolved locks
// the artifact.
func isImmutableResultArtifactPath(sessionDir, artifactPath string) bool {
	sessionDir, err := filepath.EvalSymlinks(filepath.Clean(sessionDir))
	if err != nil {
		return true
	}
	artifactPath, err = filepath.EvalSymlinks(filepath.Clean(artifactPath))
	if err != nil {
		return true
	}
	rel, err := filepath.Rel(sessionDir, artifactPath)
	if err != nil {
		return true
	}
	rel = filepath.ToSlash(rel)
	return rel == "artifacts/results" || strings.HasPrefix(rel, "artifacts/results/")
}

const (
	// artifactBytePageDefault is the default byte-range page size. It keeps the
	// rendered page well under tooloutput.MaxOutputBytes even after the header.
	artifactBytePageDefault = 8 * 1024
	// maxArtifactBytePage leaves room for the ARTIFACT_RESULT header inside the
	// shared inline output cap.
	maxArtifactBytePage = tooloutput.MaxOutputBytes - 1024
)

// readArtifactPageOrBytesFile dispatches between line paging and byte-range
// paging. Byte paging exists because a single-line JSON result can exceed the
// inline output cap, and line-offset paging cannot return any part of that line
// after its prefix.
func readArtifactPageOrBytesFile(f *os.File, info os.FileInfo, args readArtifactArgs) (artifactReadResult, error) {
	bytePaging := args.ByteOffset != nil || args.ByteLimit != nil
	if bytePaging {
		if args.Offset != nil || args.Limit != nil {
			return artifactReadResult{}, fmt.Errorf("byte_offset/byte_limit cannot be combined with offset/limit")
		}
		return readArtifactBytePageFile(f, info, args.ByteOffset, args.ByteLimit)
	}
	return readArtifactPageFile(f, info, args.Offset, args.Limit)
}

func readArtifactBytePageFile(f *os.File, info os.FileInfo, offsetArg, limitArg *int) (artifactReadResult, error) {
	offset := int64(0)
	if offsetArg != nil {
		if *offsetArg < 0 {
			return artifactReadResult{}, fmt.Errorf("byte_offset must be non-negative")
		}
		offset = int64(*offsetArg)
	}
	limit := int64(artifactBytePageDefault)
	if limitArg != nil {
		if *limitArg <= 0 || *limitArg > maxArtifactBytePage {
			return artifactReadResult{}, fmt.Errorf("byte_limit must be between 1 and %d", maxArtifactBytePage)
		}
		limit = int64(*limitArg)
	}
	if f == nil || info == nil {
		return artifactReadResult{}, fmt.Errorf("artifact file is unavailable")
	}
	total := info.Size()
	if offset > total || (offset == total && total > 0) {
		return artifactReadResult{}, fmt.Errorf("byte_offset %d exceeds artifact length (%d bytes)", offset, total)
	}
	if offset > 0 {
		var first [1]byte
		if _, err := f.ReadAt(first[:], offset); err != nil {
			return artifactReadResult{}, err
		}
		// Byte paging returns text, so an offset inside a multi-byte rune has no
		// valid page: reject it instead of emitting U+FFFD or continuation bytes.
		if !utf8.RuneStart(first[0]) {
			return artifactReadResult{}, fmt.Errorf("byte_offset %d is inside a multi-byte UTF-8 rune; use a rune-boundary offset", offset)
		}
	}
	remaining := total - offset
	maxRead := min(limit+int64(utf8.UTFMax-1), remaining)
	data := make([]byte, maxRead)
	if maxRead > 0 {
		if n, err := f.ReadAt(data, offset); err != nil || n != len(data) {
			if err != nil {
				return artifactReadResult{}, err
			}
			return artifactReadResult{}, io.ErrUnexpectedEOF
		}
	}
	n := int64(len(data))
	if n > limit {
		// Cut at the first rune boundary at or after byte_limit. A page therefore
		// contains only complete runes and may exceed byte_limit by at most three
		// bytes; a boundary already at byte_limit keeps the page at the limit.
		n = artifactBytePageBoundary(data, limit)
		data = data[:n]
	}
	if !utf8.Valid(data) {
		return artifactReadResult{}, fmt.Errorf("artifact byte range at offset %d is not valid UTF-8", offset)
	}
	digest, err := hashArtifactFile(f, total)
	if err != nil {
		return artifactReadResult{}, err
	}
	if err := verifyArtifactFileStable(f, info); err != nil {
		return artifactReadResult{}, err
	}
	return artifactReadResult{
		Lines:      []string{string(data)},
		SHA256:     digest,
		BytePage:   true,
		ByteStart:  offset,
		ByteEnd:    offset + n,
		TotalBytes: total,
		HasMore:    offset+n < total,
	}, nil
}

// artifactBytePageBoundary returns the first UTF-8 rune boundary at or after
// limit within data, or len(data) when the remaining bytes end at EOF. The
// caller reads up to limit+UTFMax-1 bytes, so a rune straddling limit always
// has its following boundary within data.
func artifactBytePageBoundary(data []byte, limit int64) int64 {
	if limit >= int64(len(data)) {
		return int64(len(data))
	}
	for i := int(limit); i < len(data); i++ {
		if utf8.RuneStart(data[i]) {
			return int64(i)
		}
	}
	return int64(len(data))
}

type artifactReadResult struct {
	Lines            []string
	ArtifactID       string
	ResultType       string
	EditablePath     string
	ConfirmationPath string
	EditAccess       ArtifactEditAccess
	StartLine        int
	EndLine          int
	TotalLines       int
	SHA256           string
	Truncated        bool
	BytePage         bool
	ByteStart        int64
	ByteEnd          int64 // exclusive
	TotalBytes       int64
	HasMore          bool
}

func (r artifactReadResult) render() string {
	if r.BytePage {
		rangeText := "none"
		if r.ByteEnd > r.ByteStart {
			rangeText = fmt.Sprintf("%d-%d", r.ByteStart, r.ByteEnd-1)
		}
		header := fmt.Sprintf("ARTIFACT_RESULT bytes=%s total_bytes=%d sha256=%s", rangeText, r.TotalBytes, r.SHA256)
		header = artifactResultHeader(header, r)
		if r.HasMore {
			header += fmt.Sprintf(" more=true next_byte_offset=%d", r.ByteEnd)
		}
		return buildReadContent(header, r.Lines)
	}
	rangeText := "none"
	if r.StartLine > 0 && r.EndLine >= r.StartLine {
		rangeText = fmt.Sprintf("%d-%d", r.StartLine, r.EndLine)
	}
	header := fmt.Sprintf("ARTIFACT_RESULT lines=%s total=%d sha256=%s", rangeText, r.TotalLines, r.SHA256)
	header = artifactResultHeader(header, r)
	if r.Truncated {
		header += " truncated=budget"
	}
	return buildReadContent(header, r.Lines)
}

func artifactResultHeader(header string, result artifactReadResult) string {
	if result.ArtifactID != "" {
		identity := fmt.Sprintf("artifact_id=%s ", result.ArtifactID)
		if result.ResultType != "" {
			identity += "result_type=" + result.ResultType + " "
		}
		header = strings.Replace(header, "ARTIFACT_RESULT ", "ARTIFACT_RESULT "+identity, 1)
	}
	if result.EditablePath != "" {
		header += fmt.Sprintf(" editable_path=%q", result.EditablePath)
	} else if result.ConfirmationPath != "" {
		header += fmt.Sprintf(" confirmation_required_path=%q", result.ConfirmationPath)
	}
	if result.EditAccess.EditVisible {
		header += " edit_access=" + artifactEditAccessLabel(result.EditAccess.Edit)
	}
	if result.EditAccess.ApplyPatchVisible {
		header += " apply_patch_access=" + artifactEditAccessLabel(result.EditAccess.ApplyPatch)
	}
	return header
}

func artifactEditAccessLabel(action permission.Action) string {
	switch action {
	case permission.ActionAllow:
		return "allow"
	case permission.ActionAsk:
		return "confirmation_required"
	default:
		return "unavailable"
	}
}

func readArtifactPageFile(f *os.File, info os.FileInfo, offsetArg, limitArg *int) (artifactReadResult, error) {
	// The public offset is a 1-based start line (1 = the first line); 0 or
	// absent also mean the first line, matching Read. Internally this maps back
	// to a 0-based slice index.
	startLine := 1
	if offsetArg != nil {
		if *offsetArg < 0 {
			return artifactReadResult{}, fmt.Errorf("offset must be non-negative")
		}
		if *offsetArg > 0 {
			startLine = *offsetArg
		}
	}
	offset := startLine - 1
	limit := tooloutput.MaxOutputLines
	if limitArg != nil {
		if *limitArg <= 0 || *limitArg > tooloutput.MaxOutputLines {
			return artifactReadResult{}, fmt.Errorf("limit must be between 1 and %d", tooloutput.MaxOutputLines)
		}
		limit = *limitArg
	}
	if f == nil || info == nil {
		return artifactReadResult{}, fmt.Errorf("artifact file is unavailable")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return artifactReadResult{}, fmt.Errorf("seek artifact: %w", err)
	}
	h := sha256.New()
	reader := bufio.NewReaderSize(f, 32*1024)
	result := artifactReadResult{}
	lineIndex := 0
	line := make([]byte, 0, 1024)
	outputBytes := 0
	lineTruncated := false
	for {
		fragment, readErr := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			_, _ = h.Write(fragment)
			if lineIndex >= offset && lineIndex < offset+limit {
				contentFragment := fragment
				if readErr != bufio.ErrBufferFull {
					contentFragment = bytesTrimLineEnding(contentFragment)
				}
				// Reserve one byte for buildReadContent's trailing newline so an
				// oversized requested line still returns a bounded prefix instead
				// of being dropped in favor of a later line.
				remaining := tooloutput.MaxOutputBytes - outputBytes - len(line) - 1
				if remaining > 0 {
					line = append(line, contentFragment[:min(len(contentFragment), remaining)]...)
				}
				if len(contentFragment) > max(remaining, 0) {
					lineTruncated = true
				}
			}
		}
		lineDone := readErr != bufio.ErrBufferFull
		if lineDone && (len(fragment) > 0 || len(line) > 0) {
			result.TotalLines++
			if lineIndex >= offset && lineIndex < offset+limit {
				candidate := texttruncate.PrefixBytes(string(line), len(line))
				candidateBytes := len(candidate) + 1
				if outputBytes+candidateBytes <= tooloutput.MaxOutputBytes {
					if len(result.Lines) == 0 {
						result.StartLine = lineIndex + 1
					}
					result.Lines = append(result.Lines, candidate)
					outputBytes += candidateBytes
					result.EndLine = lineIndex + 1
				} else {
					result.Truncated = true
				}
				result.Truncated = result.Truncated || lineTruncated
			}
			lineIndex++
			line = line[:0]
			lineTruncated = false
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			return artifactReadResult{}, readErr
		}
	}
	result.SHA256 = hex.EncodeToString(h.Sum(nil))
	if err := verifyArtifactFileStable(f, info); err != nil {
		return artifactReadResult{}, err
	}
	if offset > result.TotalLines {
		return artifactReadResult{}, readOffsetPastEndError(startLine, result.TotalLines, limitArg)
	}
	return result, nil
}

func bytesTrimLineEnding(line []byte) []byte {
	text := strings.TrimSuffix(string(line), "\n")
	text = strings.TrimSuffix(text, "\r")
	return []byte(text)
}

func ResolveSessionArtifactPath(sessionDir, relPath string) (string, error) {
	sessionDir = strings.TrimSpace(sessionDir)
	relPath = strings.TrimSpace(relPath)
	if sessionDir == "" {
		return "", fmt.Errorf("session directory is required")
	}
	if relPath == "" {
		return "", fmt.Errorf("artifact path is required")
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("artifact path must be session-relative")
	}
	relPath = filepath.Clean(filepath.FromSlash(relPath))
	if relPath == "." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) || relPath == ".." {
		return "", fmt.Errorf("artifact path escapes session directory")
	}
	parts := strings.Split(relPath, string(filepath.Separator))
	if len(parts) == 0 || (parts[0] != "artifacts" && parts[0] != "images") {
		return "", fmt.Errorf("artifact path must be under artifacts/ or images/")
	}
	sessionAbs, err := filepath.Abs(sessionDir)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(sessionAbs, relPath)
	abs, err = filepath.Abs(abs)
	if err != nil {
		return "", err
	}
	artifactsRoot := filepath.Join(sessionAbs, parts[0])
	if abs != artifactsRoot && !strings.HasPrefix(abs, artifactsRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact path escapes artifacts directory")
	}
	resolvedRoot, err := filepath.EvalSymlinks(artifactsRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", err
		}
		resolvedRoot = artifactsRoot
	}
	if rootInfo, lstatErr := os.Lstat(artifactsRoot); lstatErr == nil && rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("artifacts directory must not be a symbolic link")
	} else if lstatErr != nil && !os.IsNotExist(lstatErr) {
		return "", lstatErr
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return abs, nil
		}
		return "", err
	}
	if resolved != resolvedRoot && !strings.HasPrefix(resolved, resolvedRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact path escapes artifacts directory through symbolic link")
	}
	abs = resolved
	return abs, nil
}

func ValidateArtifactRefs(sessionDir string, refs []ArtifactRef) ([]ArtifactRef, error) {
	refs = NormalizeArtifactRefs(refs)
	for i := range refs {
		ref := refs[i]
		path := ref.RelPath
		if path == "" {
			path = ref.Path
		}
		abs, err := ResolveSessionArtifactPath(sessionDir, path)
		if err != nil {
			return nil, fmt.Errorf("artifact %d: %w", i+1, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			// A missing caller-supplied artifact is repairable input, not a store
			// failure. Permission or other I/O errors cannot be fixed by asking
			// the model for different Complete arguments.
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("artifact %d: %w", i+1, err)
			}
			return nil, fmt.Errorf("%w: artifact %d: %w", ErrResultStoreIO, i+1, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("artifact %d is not a regular file", i+1)
		}
		if ref.SizeBytes != 0 && ref.SizeBytes != info.Size() {
			return nil, fmt.Errorf("artifact %d size mismatch: expected %d, got %d", i+1, ref.SizeBytes, info.Size())
		}
		if ref.SHA256 != "" {
			digest, err := fileSHA256(abs)
			if err != nil {
				return nil, fmt.Errorf("%w: artifact %d hash: %w", ErrResultStoreIO, i+1, err)
			}
			if digest != ref.SHA256 {
				return nil, fmt.Errorf("artifact %d digest mismatch: expected %s, got %s", i+1, ref.SHA256, digest)
			}
		}
		refs[i].RelPath = filepath.ToSlash(path)
		refs[i].Path = ""
	}
	return refs, nil
}
