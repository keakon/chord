package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/texttruncate"
	"github.com/keakon/chord/internal/tools"
)

const (
	// maxCompleteRepairFollowUps is the number of correction requests one task
	// attempt may spend on repairable Complete rejections. Both argument/pairing
	// failures and declared-result-contract violations draw from this one budget:
	// they are the same class of model mistake, and a per-category budget would
	// let a model that alternates between them keep repairing forever.
	maxCompleteRepairFollowUps = 3
	// completionRejectionArtifactType marks the snapshot of a rejected Complete
	// submission. It is the only ref type that a later accepted completion
	// prunes from the durable task record.
	completionRejectionArtifactType = "complete_rejection"
	// completionRejectionChunkBytes bounds the raw bytes carried by each
	// snapshot line. A chunk is base64-encoded to 4 KiB of text, so line paging
	// can retrieve a long single-line submission in bounded pages.
	completionRejectionChunkBytes = 3 * 1024
	// completionRejectionEncoding names the reversible submission encoding.
	// A snapshot that does not declare it is rejected rather than decoded with
	// an assumption that could return bytes the model never submitted.
	completionRejectionEncoding = "base64-chunks-v1"
	// completionRejectionReasonLimit bounds the reason echoed in an error or
	// mailbox description. The full reason is in the artifact.
	completionRejectionReasonLimit  = 1000
	completionRejectionReasonHeader = "## Rejection reason\n\n"
	completionRejectionArgsHeader   = "## Rejected Complete arguments\n\n"
)

// completionRejectionContext identifies the most recent rejected Complete
// submission of the current task attempt. It is derived state: the artifact is
// the durable record, and this context only tells the owner where it lives.
type completionRejectionContext struct {
	Ref    tools.ArtifactRef
	Reason string
	CallID string
}

// completionRejectionPending is the durable half of a repairable rejection.
// It is written atomically with the repair count and snapshot ref before any
// correction request is dispatched. A crash between that write and the
// transcript writes is repaired idempotently on rehydration.
type completionRejectionPending struct {
	Attempt      uint64            `json:"attempt,omitzero"`
	CallID       string            `json:"call_id,omitempty"`
	Ref          tools.ArtifactRef `json:"ref"`
	Reason       string            `json:"reason,omitempty"`
	Contract     bool              `json:"contract,omitzero"`
	RepairNumber int               `json:"repair_number,omitzero"`
}

func cloneCompletionRejectionPending(in *completionRejectionPending) *completionRejectionPending {
	if in == nil {
		return nil
	}
	out := *in
	out.CallID = strings.TrimSpace(out.CallID)
	out.Ref = tools.NormalizeArtifactRef(out.Ref)
	return &out
}

// sameCompletionRejectionPending compares the identity that makes a pending
// clear target unique: the attempt, the rejected call, and the snapshot it
// points at. Concurrent fields such as Reason are not part of the identity.
func sameCompletionRejectionPending(left, right *completionRejectionPending) bool {
	if left == nil || right == nil {
		return false
	}
	if left.Attempt != right.Attempt || strings.TrimSpace(left.CallID) != strings.TrimSpace(right.CallID) {
		return false
	}
	leftRef := tools.NormalizeArtifactRef(left.Ref)
	rightRef := tools.NormalizeArtifactRef(right.Ref)
	return leftRef.ID == rightRef.ID && leftRef.RelPath == rightRef.RelPath &&
		leftRef.SHA256 == rightRef.SHA256 && leftRef.SizeBytes == rightRef.SizeBytes
}

// completionRejectionManifest is the validated header of a rejection
// snapshot. The submission itself lives in base64 chunks after the manifest.
type completionRejectionManifest struct {
	TaskID               string
	AgentID              string
	Attempt              uint64
	CallID               string
	OriginalAvailable    bool
	SubmissionEncoding   string
	SubmissionBytes      int64
	SubmissionSHA256     string
	SubmissionChunkBytes int
	SubmissionChunkCount int
}

// completionRejectionError attaches the latest rejected Complete submission to
// a terminal failure without replacing the underlying cause: errors.As/Is and
// classifyAgentError still see the LLM/runtime error that ended the task.
type completionRejectionError struct {
	cause     error
	rejection completionRejectionContext
}

func (e *completionRejectionError) Error() string {
	if e == nil {
		return ""
	}
	if e.cause == nil {
		return completionRejectionFailureNotice(e.rejection)
	}
	return e.cause.Error() + "; " + completionRejectionFailureNotice(e.rejection)
}

func (e *completionRejectionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// completionRejectionFailureFields renders the structured failure report fields
// shared by the live risk alert and the restore-synthesized one. Callers append
// it to their own "task terminated" payload so both surfaces disclose that the
// last Complete submission was not accepted and where its full text lives.
func completionRejectionFailureFields(rejection completionRejectionContext) string {
	ref := tools.NormalizeArtifactRef(rejection.Ref)
	var b strings.Builder
	b.WriteString("- accepted: false\n")
	reason := texttruncate.Runes(strings.TrimSpace(rejection.Reason), completionRejectionReasonLimit, "...(truncated; full reason in the artifact)")
	if reason != "" {
		b.WriteString("- rejection_reason: ")
		b.WriteString(reason)
		b.WriteByte('\n')
	}
	if ref.RelPath != "" {
		b.WriteString("- rejected_submission: ")
		b.WriteString(ref.RelPath)
		b.WriteByte('\n')
		if ref.SHA256 != "" {
			b.WriteString("- rejected_submission_sha256: ")
			b.WriteString(ref.SHA256)
			b.WriteByte('\n')
		}
		b.WriteString("- read_rejected_submission: read_artifact path=")
		b.WriteString(ref.RelPath)
		if ref.SHA256 != "" {
			b.WriteString(" expected_sha256=")
			b.WriteString(ref.SHA256)
		}
		b.WriteString(" (line offset/limit, or byte_offset/byte_limit for a long single line)\n")
	}
	return b.String()
}

// completionRejectionUnavailableFields renders the fail-closed failure-report
// fields when a durable rejection ref cannot be validated. It deliberately does
// not echo the artifact content or claim the ref is readable: only the registry
// metadata and the validation error are trusted.
func completionRejectionUnavailableFields(ref tools.ArtifactRef, cause error) string {
	ref = tools.NormalizeArtifactRef(ref)
	var b strings.Builder
	b.WriteString("- accepted: false\n")
	if summary := texttruncate.Runes(strings.TrimSpace(ref.Description), completionRejectionReasonLimit, "..."); summary != "" {
		// The registry description is a short, durable summary written when the
		// rejection happened. It is not artifact content, so it may be shown
		// even when the snapshot itself cannot be validated.
		b.WriteString("- last_rejection_summary: ")
		b.WriteString(summary)
		b.WriteByte('\n')
	}
	b.WriteString("- rejection_context_unavailable: ")
	b.WriteString(cause.Error())
	b.WriteByte('\n')
	if ref.RelPath != "" {
		fmt.Fprintf(&b, "- rejected_submission_ref: type=%s path=%s size=%d sha256=%s (unverified; not used as the rejection reason)\n", ref.Type, ref.RelPath, ref.SizeBytes, ref.SHA256)
	}
	return b.String()
}

// mergeCompletionRejectionRef adds the rejection snapshot to a ref list without
// changing the completion envelope's Result/ResultRef contract.
func mergeCompletionRejectionRef(refs []tools.ArtifactRef, rejection *completionRejectionContext) []tools.ArtifactRef {
	if rejection == nil || tools.NormalizeArtifactRef(rejection.Ref).RelPath == "" {
		return refs
	}
	return mergeArtifactRefs(refs, []tools.ArtifactRef{rejection.Ref})
}

func completionRejectionFailureNotice(rejection completionRejectionContext) string {
	ref := tools.NormalizeArtifactRef(rejection.Ref)
	reason := texttruncate.Runes(strings.TrimSpace(rejection.Reason), completionRejectionReasonLimit, "...(truncated; full reason in the artifact)")
	var b strings.Builder
	b.WriteString("accepted=false: the most recent Complete submission was rejected and was not treated as the task result")
	if reason != "" {
		b.WriteString("; rejection_reason: ")
		b.WriteString(reason)
	}
	if ref.RelPath != "" {
		b.WriteString("; rejected_submission: ")
		b.WriteString(ref.RelPath)
		if ref.SHA256 != "" {
			b.WriteString(" sha256=")
			b.WriteString(ref.SHA256)
		}
		b.WriteString("; read it with read_artifact path=")
		b.WriteString(ref.RelPath)
		if ref.SHA256 != "" {
			b.WriteString(" expected_sha256=")
			b.WriteString(ref.SHA256)
		}
		b.WriteString(" (line offset/limit, or byte_offset/byte_limit for a long single line)")
	}
	return b.String()
}

// completionRepairCountSnapshot returns the current attempt's repair count.
func (s *SubAgent) completionRepairCountSnapshot() int {
	if s == nil {
		return 0
	}
	s.completionRecoveryMu.Lock()
	defer s.completionRecoveryMu.Unlock()
	return s.completionRepairCount
}

// completionRejectionSnapshot returns a copy so callers on the main event loop
// never share mutable state with the worker's run loop.
func (s *SubAgent) completionRejectionSnapshot() *completionRejectionContext {
	if s == nil {
		return nil
	}
	s.completionRecoveryMu.Lock()
	defer s.completionRecoveryMu.Unlock()
	if s.lastCompletionRejection == nil {
		return nil
	}
	out := *s.lastCompletionRejection
	return &out
}

func (s *SubAgent) setCompletionRejection(ctx *completionRejectionContext) {
	if s == nil {
		return
	}
	s.completionRecoveryMu.Lock()
	s.lastCompletionRejection = ctx
	s.completionRecoveryMu.Unlock()
}

// withCompletionRejectionContext wraps a terminal worker error with the latest
// rejected Complete submission. The cause stays first-class, so callers can
// still classify and inspect it; the notice only explains that the submission
// was not accepted and where its full text lives.
func (s *SubAgent) withCompletionRejectionContext(err error) error {
	if err == nil {
		return nil
	}
	rejection := s.completionRejectionSnapshot()
	if rejection == nil {
		return err
	}
	if _, already := errorsAsCompletionRejection(err); already {
		return err
	}
	return &completionRejectionError{cause: err, rejection: *rejection}
}

func errorsAsCompletionRejection(err error) (*completionRejectionError, bool) {
	if err == nil {
		return nil, false
	}
	wrapper, ok := errors.AsType[*completionRejectionError](err)
	return wrapper, ok
}

// prepareCompletionRejection snapshots the rejected submission and advances the
// durable repair budget before any correction request is dispatched. It returns
// repairAllowed=false when the budget is already exhausted (the rejection is
// terminal) and a non-nil error when the snapshot or budget could not be made
// durable; in that case the caller must fail closed and must not send a
// correction request.
func (s *SubAgent) prepareCompletionRejection(callID, submission string, originalAvailable, contract bool, reason string) (*completionRejectionContext, bool, error) {
	attempt := uint64(1)
	if s.parent != nil {
		attempt = s.parent.taskAttemptFor(s.taskID)
	}
	baseID := sanitizeArtifactType(fmt.Sprintf("complete-rejection-%s-%d", callID, attempt))
	if baseID == "" {
		baseID = fmt.Sprintf("complete-rejection-call-%d", attempt)
	}
	body := buildCompletionRejectionSnapshot(s.taskID, s.instanceID, attempt, callID, reason, submission, originalAvailable)
	artifactID, relPath, size, digest, err := persistSubAgentArtifactExact(s.sessionDir, s.instanceID, baseID, completionRejectionArtifactType, "Rejected Complete submission (not accepted)", body)
	if err != nil {
		return nil, false, fmt.Errorf("store rejected Complete snapshot: %w", err)
	}
	if strings.TrimSpace(relPath) == "" {
		// persistSubAgentArtifact returns an empty path only for missing inputs;
		// a rejected submission must never be reported as safely captured.
		return nil, false, fmt.Errorf("store rejected Complete snapshot: empty artifact path")
	}
	ref := tools.ArtifactRef{
		ID:             artifactID,
		Type:           completionRejectionArtifactType,
		RelPath:        relPath,
		Path:           relPath,
		Description:    "Complete rejected (accepted=false): " + texttruncate.Runes(strings.TrimSpace(reason), 300, "..."),
		MimeType:       "text/markdown",
		SizeBytes:      size,
		CreatedByTask:  s.taskID,
		CreatedByAgent: s.instanceID,
		SHA256:         digest,
	}
	ctx := &completionRejectionContext{Ref: tools.NormalizeArtifactRef(ref), Reason: reason, CallID: callID}

	s.completionRecoveryMu.Lock()
	next := s.completionRepairCount + 1
	repairAllowed := next <= maxCompleteRepairFollowUps
	durableCount := min(next, maxCompleteRepairFollowUps)
	s.completionRecoveryMu.Unlock()

	var pending *completionRejectionPending
	if repairAllowed {
		// A terminal rejection has no correction request to recover, so it
		// clears any pending repair from the previous rejection instead.
		pending = &completionRejectionPending{
			Attempt:      attempt,
			CallID:       strings.TrimSpace(callID),
			Ref:          ctx.Ref,
			Reason:       reason,
			Contract:     contract,
			RepairNumber: durableCount,
		}
	}
	if s.parent != nil {
		if err := s.parent.saveCompletionRecoveryState(s.taskID, durableCount, ctx.Ref, pending); err != nil {
			// Keep the in-memory context so a live failure report can still point
			// at the snapshot that did land; the caller fails closed regardless.
			s.setCompletionRejection(ctx)
			return ctx, false, fmt.Errorf("persist Complete repair budget: %w", err)
		}
	}
	s.completionRecoveryMu.Lock()
	s.completionRepairCount = durableCount
	s.lastCompletionRejection = ctx
	s.pendingCompletionRejection = cloneCompletionRejectionPending(pending)
	s.completionRecoveryMu.Unlock()
	return ctx, repairAllowed, nil
}

func buildCompletionRejectionSnapshot(taskID, agentID string, attempt uint64, callID, reason, submission string, originalAvailable bool) string {
	var b strings.Builder
	b.WriteString("- accepted: false\n")
	fmt.Fprintf(&b, "- task_id: %s\n- agent_id: %s\n- attempt: %d\n- call_id: %s\n- tool: complete\n", strings.TrimSpace(taskID), strings.TrimSpace(agentID), attempt, strings.TrimSpace(callID))
	fmt.Fprintf(&b, "- rejection_reason_bytes: %d\n", len(reason))
	fmt.Fprintf(&b, "- rejection_reason_sha256: %s\n", sha256HexString(reason))
	if originalAvailable {
		b.WriteString("- submission_original_available: true\n")
		fmt.Fprintf(&b, "- submission_encoding: %s\n", completionRejectionEncoding)
		fmt.Fprintf(&b, "- submission_bytes: %d\n", len(submission))
		fmt.Fprintf(&b, "- submission_sha256: %s\n", sha256HexString(submission))
		fmt.Fprintf(&b, "- submission_chunk_bytes: %d\n", completionRejectionChunkBytes)
		fmt.Fprintf(&b, "- submission_chunk_count: %d\n", completionRejectionChunkCount(len(submission)))
	} else {
		b.WriteString("- submission_original_available: false\n")
		b.WriteString("- submission_note: the provider could not supply the original argument bytes; the stored tool-call argument is a parser fallback and is not the model's original submission.\n")
	}
	b.WriteString("\n")
	b.WriteString(completionRejectionReasonHeader)
	writeBoundedTextLines(&b, strings.TrimSpace(reason))
	b.WriteString("\n")
	b.WriteString(completionRejectionArgsHeader)
	if originalAvailable {
		writeCompletionRejectionSubmission(&b, submission)
	} else {
		b.WriteString("Original argument bytes were unavailable at the provider boundary; no original submission is asserted here.\n")
	}
	return b.String()
}

func completionRejectionChunkCount(size int) int {
	if size <= 0 {
		return 0
	}
	return (size + completionRejectionChunkBytes - 1) / completionRejectionChunkBytes
}

// writeCompletionRejectionSubmission stores the exact submission bytes as
// bounded base64 lines. Unlike a line split, this encoding is injective: a
// natural newline, a chunk boundary, CRLF, or a missing trailing newline all
// survive a decode. Each line is self-describing so missing, duplicated,
// reordered, or corrupted chunks are detected instead of silently concatenated.
func writeCompletionRejectionSubmission(b *strings.Builder, submission string) {
	data := []byte(submission)
	total := completionRejectionChunkCount(len(data))
	for index := range total {
		start := index * completionRejectionChunkBytes
		end := min(start+completionRejectionChunkBytes, len(data))
		chunk := data[start:end]
		fmt.Fprintf(b, "@@chunk %d/%d raw_bytes=%d sha256=%s %s\n", index, total, len(chunk), sha256HexBytes(chunk), base64.StdEncoding.EncodeToString(chunk))
	}
}

// decodeCompletionRejectionSubmission rebuilds the exact submission bytes from
// a snapshot section, verifying the chunk sequence, each chunk's length and
// digest, and the whole-submission length and digest from the manifest.
func decodeCompletionRejectionSubmission(manifest completionRejectionManifest, section string) (string, error) {
	if !manifest.OriginalAvailable {
		return "", fmt.Errorf("snapshot does not contain the original submission bytes")
	}
	if manifest.SubmissionEncoding != completionRejectionEncoding {
		return "", fmt.Errorf("unsupported submission encoding %q", manifest.SubmissionEncoding)
	}
	lines := strings.Split(strings.TrimRight(section, "\n"), "\n")
	// The manifest is artifact content, so do not size an allocation from its
	// byte count alone: a forged count must fail the final length check instead
	// of reserving an arbitrary amount of memory.
	capacity := manifest.SubmissionBytes
	capacity = min(capacity, int64(len(section)))
	out := make([]byte, 0, capacity)
	next := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 5)
		if len(fields) != 5 || fields[0] != "@@chunk" {
			return "", fmt.Errorf("malformed submission chunk line %q", texttruncate.Runes(line, 80, "..."))
		}
		var index, count int
		if _, err := fmt.Sscanf(fields[1], "%d/%d", &index, &count); err != nil {
			return "", fmt.Errorf("malformed submission chunk sequence %q: %w", fields[1], err)
		}
		if count != manifest.SubmissionChunkCount {
			return "", fmt.Errorf("submission chunk count %d does not match manifest %d", count, manifest.SubmissionChunkCount)
		}
		if index != next {
			return "", fmt.Errorf("submission chunk out of order: got %d, want %d", index, next)
		}
		rawBytes, ok := strings.CutPrefix(fields[2], "raw_bytes=")
		if !ok {
			return "", fmt.Errorf("malformed submission chunk size field %q", fields[2])
		}
		wantBytes, err := strconv.Atoi(rawBytes)
		if err != nil || wantBytes <= 0 || wantBytes > completionRejectionChunkBytes {
			return "", fmt.Errorf("invalid submission chunk size %q", rawBytes)
		}
		digest, ok := strings.CutPrefix(fields[3], "sha256=")
		if !ok {
			return "", fmt.Errorf("malformed submission chunk digest field %q", fields[3])
		}
		// Reject an oversized payload before decoding it: the declared chunk
		// size is already bounded, so a longer base64 field is damaged.
		if len(fields[4]) != base64.StdEncoding.EncodedLen(wantBytes) {
			return "", fmt.Errorf("submission chunk %d base64 length %d does not match %d raw bytes", index, len(fields[4]), wantBytes)
		}
		chunk, err := base64.StdEncoding.DecodeString(fields[4])
		if err != nil {
			return "", fmt.Errorf("decode submission chunk %d: %w", index, err)
		}
		if len(chunk) != wantBytes {
			return "", fmt.Errorf("submission chunk %d has %d bytes, want %d", index, len(chunk), wantBytes)
		}
		if got := sha256HexBytes(chunk); got != digest {
			return "", fmt.Errorf("submission chunk %d digest mismatch: got %s, want %s", index, got, digest)
		}
		out = append(out, chunk...)
		next++
	}
	if next != manifest.SubmissionChunkCount {
		return "", fmt.Errorf("submission has %d chunks, want %d", next, manifest.SubmissionChunkCount)
	}
	if int64(len(out)) != manifest.SubmissionBytes {
		return "", fmt.Errorf("submission has %d bytes, want %d", len(out), manifest.SubmissionBytes)
	}
	if got := sha256HexBytes(out); got != manifest.SubmissionSHA256 {
		return "", fmt.Errorf("submission digest mismatch: got %s, want %s", got, manifest.SubmissionSHA256)
	}
	return string(out), nil
}

// writeBoundedTextLines keeps the human-readable reason section pageable. It is
// intentionally only used for generated rejection text, not for the original
// submission: splitting a line inserts a byte the original never had.
func writeBoundedTextLines(b *strings.Builder, text string) {
	if text == "" {
		return
	}
	for len(text) > 0 {
		lineEnd := strings.IndexByte(text, '\n')
		if lineEnd < 0 {
			lineEnd = len(text)
		}
		line := text[:lineEnd]
		if lineEnd == len(text) {
			text = ""
		} else {
			text = text[lineEnd+1:]
		}
		for len(line) > completionRejectionChunkBytes {
			cut := completionRejectionChunkBytes
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			if cut == 0 {
				cut = completionRejectionChunkBytes
			}
			b.WriteString(line[:cut])
			b.WriteByte('\n')
			line = line[cut:]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func sha256HexString(text string) string {
	return sha256HexBytes([]byte(text))
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validSHA256Hex(digest string) bool {
	digest = strings.TrimSpace(digest)
	if len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// loadCompletionRejectionContext rebuilds the context a restored attempt needs
// to report a terminal failure after a rejection. The ref is validated as a
// regular session artifact with the recorded size and digest, the manifest
// identity must match the durable task, and a recorded submission must decode
// before any of its content is trusted.
func loadCompletionRejectionContext(sessionDir, taskID string, attempt uint64, ref tools.ArtifactRef) (*completionRejectionContext, error) {
	ref = tools.NormalizeArtifactRef(ref)
	if ref.Type != completionRejectionArtifactType {
		return nil, fmt.Errorf("rejection ref type is %q, want %q", ref.Type, completionRejectionArtifactType)
	}
	if ref.RelPath == "" {
		return nil, fmt.Errorf("rejection ref is missing its path")
	}
	if ref.SizeBytes <= 0 {
		return nil, fmt.Errorf("rejection ref is missing its size")
	}
	if !validSHA256Hex(ref.SHA256) {
		return nil, fmt.Errorf("rejection ref is missing a valid sha256")
	}
	if _, err := tools.ValidateArtifactRefs(sessionDir, []tools.ArtifactRef{ref}); err != nil {
		return nil, fmt.Errorf("validate rejection snapshot %s: %w", ref.RelPath, err)
	}
	text, err := readCompletionRejectionSnapshot(sessionDir, ref.RelPath)
	if err != nil {
		return nil, err
	}
	manifest, err := parseCompletionRejectionManifest(text)
	if err != nil {
		return nil, err
	}
	if manifest.OriginalAvailable {
		// The failure report tells the owner the rejected submission can be read
		// back from this artifact. Decode it now so a snapshot whose chunks do
		// not reconstruct the recorded submission is reported as unusable
		// instead of surfacing a reason next to unreadable evidence.
		section, err := completionRejectionSubmissionSection(text)
		if err != nil {
			return nil, err
		}
		if _, err := decodeCompletionRejectionSubmission(manifest, section); err != nil {
			return nil, fmt.Errorf("validate rejected submission: %w", err)
		}
	}
	if taskID = strings.TrimSpace(taskID); taskID != "" && manifest.TaskID != taskID {
		return nil, fmt.Errorf("rejection snapshot belongs to task %q, want %q", manifest.TaskID, taskID)
	}
	if attempt != 0 && manifest.Attempt != attempt {
		return nil, fmt.Errorf("rejection snapshot attempt %d does not match task attempt %d", manifest.Attempt, attempt)
	}
	reason, err := completionRejectionReasonSection(text)
	if err != nil {
		return nil, err
	}
	if reason == "" {
		reason = strings.TrimPrefix(strings.TrimSpace(ref.Description), "Complete rejected (accepted=false): ")
	}
	return &completionRejectionContext{Ref: ref, Reason: reason, CallID: manifest.CallID}, nil
}

func parseCompletionRejectionManifest(text string) (completionRejectionManifest, error) {
	var manifest completionRejectionManifest
	start := strings.Index(text, "- accepted: ")
	if start < 0 {
		return manifest, fmt.Errorf("snapshot is missing its manifest")
	}
	for line := range strings.SplitSeq(text[start:], "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			break
		}
		if !strings.HasPrefix(line, "- ") {
			return manifest, fmt.Errorf("malformed snapshot manifest line %q", texttruncate.Runes(line, 80, "..."))
		}
		key, value, ok := strings.Cut(strings.TrimPrefix(line, "- "), ": ")
		if !ok {
			return manifest, fmt.Errorf("malformed snapshot manifest line %q", texttruncate.Runes(line, 80, "..."))
		}
		value = strings.TrimSpace(value)
		switch key {
		case "accepted":
			if value != "false" {
				return manifest, fmt.Errorf("snapshot accepted=%q, want false", value)
			}
		case "task_id":
			manifest.TaskID = value
		case "agent_id":
			manifest.AgentID = value
		case "attempt":
			attempt, err := strconv.ParseUint(value, 10, 64)
			if err != nil || attempt == 0 {
				return manifest, fmt.Errorf("invalid snapshot attempt %q", value)
			}
			manifest.Attempt = attempt
		case "call_id":
			manifest.CallID = value
		case "submission_original_available":
			manifest.OriginalAvailable = value == "true"
		case "submission_encoding":
			manifest.SubmissionEncoding = value
		case "submission_bytes":
			bytesCount, err := strconv.ParseInt(value, 10, 64)
			if err != nil || bytesCount < 0 {
				return manifest, fmt.Errorf("invalid snapshot submission_bytes %q", value)
			}
			manifest.SubmissionBytes = bytesCount
		case "submission_sha256":
			manifest.SubmissionSHA256 = strings.ToLower(value)
		case "submission_chunk_bytes":
			chunkBytes, err := strconv.Atoi(value)
			if err != nil || chunkBytes <= 0 {
				return manifest, fmt.Errorf("invalid snapshot submission_chunk_bytes %q", value)
			}
			manifest.SubmissionChunkBytes = chunkBytes
		case "submission_chunk_count":
			chunkCount, err := strconv.Atoi(value)
			if err != nil || chunkCount < 0 {
				return manifest, fmt.Errorf("invalid snapshot submission_chunk_count %q", value)
			}
			manifest.SubmissionChunkCount = chunkCount
		}
	}
	if manifest.TaskID == "" || manifest.CallID == "" || manifest.Attempt == 0 {
		return manifest, fmt.Errorf("snapshot manifest is missing task_id, call_id, or attempt")
	}
	if manifest.OriginalAvailable {
		if manifest.SubmissionEncoding != completionRejectionEncoding {
			return manifest, fmt.Errorf("unsupported snapshot encoding %q", manifest.SubmissionEncoding)
		}
		if manifest.SubmissionBytes < 0 || !validSHA256Hex(manifest.SubmissionSHA256) || manifest.SubmissionChunkBytes <= 0 {
			return manifest, fmt.Errorf("snapshot submission manifest is incomplete")
		}
		if want := completionRejectionChunkCount(int(manifest.SubmissionBytes)); manifest.SubmissionChunkCount != want {
			return manifest, fmt.Errorf("snapshot chunk count %d does not match %d bytes", manifest.SubmissionChunkCount, manifest.SubmissionBytes)
		}
	}
	return manifest, nil
}

func completionRejectionReasonSection(text string) (string, error) {
	start := strings.Index(text, completionRejectionReasonHeader)
	if start < 0 {
		return "", fmt.Errorf("snapshot is missing the rejection reason section")
	}
	text = text[start+len(completionRejectionReasonHeader):]
	if end := strings.Index(text, "\n"+strings.TrimSuffix(completionRejectionArgsHeader, "\n\n")); end >= 0 {
		text = text[:end]
	}
	return strings.TrimSpace(text), nil
}

func completionRejectionSubmissionSection(text string) (string, error) {
	_, section, ok := strings.Cut(text, completionRejectionArgsHeader)
	if !ok {
		return "", fmt.Errorf("snapshot is missing the rejected arguments section")
	}
	return section, nil
}

func readCompletionRejectionSnapshot(sessionDir, relPath string) (string, error) {
	abs, err := tools.ResolveSessionArtifactPath(sessionDir, relPath)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

const (
	completionRejectionResultPrefix = "Completion rejected: "
	completionRepairPromptPrefix    = "Completion was rejected: "
)

func completionRejectionToolResultContent(reason string) string {
	return completionRejectionResultPrefix + reason
}

func completionRepairInstruction(reason string, contract bool, repairNumber int) string {
	if contract {
		return fmt.Sprintf(completionRepairPromptPrefix+"%v. Call %s again with a result that satisfies the task's result contract. This is repair request %d of %d for this task attempt; the submission was rejected and must not be treated as accepted.", reason, toolPromptName(tools.NameComplete), repairNumber, maxCompleteRepairFollowUps)
	}
	return fmt.Sprintf(completionRepairPromptPrefix+"%v. Call %s again with corrected, valid arguments. This is repair request %d of %d for this task attempt; the submission was rejected and must not be treated as accepted.", reason, toolPromptName(tools.NameComplete), repairNumber, maxCompleteRepairFollowUps)
}

// reconcilePendingCompletionRejection repairs the transcript a crash left
// between the durable pending record and the rejected tool result / correction
// prompt. It validates the durable identity first, then only edits messages:
// it never dispatches an LLM request and never re-runs a tool.
func reconcilePendingCompletionRejection(msgs []message.Message, record *DurableTaskRecord, sessionDir string) ([]message.Message, *completionRejectionContext, error) {
	if record == nil || record.PendingRejection == nil {
		return msgs, nil, nil
	}
	ctx, reason, instruction, err := resolvePendingCompletionRejection(record, sessionDir)
	if err != nil {
		return nil, nil, err
	}
	repaired, _, err := repairRejectedCompleteTranscript(msgs, record.PendingRejection.CallID, reason, instruction)
	if err != nil {
		return nil, nil, err
	}
	return repaired, ctx, nil
}

// resolvePendingCompletionRejection validates the durable pending identity and
// rebuilds the snapshot context. The reason and repair instruction come from
// the same snapshot the pending points at, so every repair path writes the
// exact text the original rejection used.
func resolvePendingCompletionRejection(record *DurableTaskRecord, sessionDir string) (*completionRejectionContext, string, string, error) {
	pending := record.PendingRejection
	if pending.Attempt == 0 || pending.Attempt != record.Attempt {
		return nil, "", "", fmt.Errorf("pending Complete rejection attempt %d does not match task %s attempt %d", pending.Attempt, record.TaskID, record.Attempt)
	}
	if strings.TrimSpace(pending.CallID) == "" {
		return nil, "", "", fmt.Errorf("pending Complete rejection is missing its call id")
	}
	if pending.RepairNumber <= 0 || pending.RepairNumber > record.CompletionRecoveryCount {
		return nil, "", "", fmt.Errorf("pending Complete rejection repair number %d is outside the durable budget %d", pending.RepairNumber, record.CompletionRecoveryCount)
	}
	ctx, err := loadCompletionRejectionContext(sessionDir, record.TaskID, pending.Attempt, pending.Ref)
	if err != nil {
		return nil, "", "", fmt.Errorf("restore pending Complete rejection: %w", err)
	}
	if ctx.CallID != strings.TrimSpace(pending.CallID) {
		return nil, "", "", fmt.Errorf("rejection snapshot call id %q does not match pending call id %q", ctx.CallID, pending.CallID)
	}
	reason := strings.TrimSpace(ctx.Reason)
	if strings.TrimSpace(reason) == "" {
		reason = strings.TrimSpace(pending.Reason)
	}
	if reason == "" {
		return nil, "", "", fmt.Errorf("pending Complete rejection has no recoverable reason")
	}
	instruction := completionRepairInstruction(reason, pending.Contract, pending.RepairNumber)
	return ctx, reason, instruction, nil
}

// transcriptDeclaresCall reports whether msgs contains the assistant tool call
// with the given id, regardless of tool name. A pending id that resolves to a
// different tool is rejected later by the repair itself.
func transcriptDeclaresCall(msgs []message.Message, callID string) bool {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return false
	}
	for i := range msgs {
		msg := &msgs[i]
		if msg.Role != "assistant" {
			continue
		}
		for _, call := range msg.ToolCalls {
			if strings.TrimSpace(call.ID) == callID {
				return true
			}
		}
	}
	return false
}

// transcriptRecordsCompletionRejection reports whether the transcript already
// holds exactly one rejection result and the correction prompt immediately
// after it. It is the persisted-state check the pending clear must pass: memory
// alone cannot prove a barrier succeeded, and a matching prompt anywhere else
// belongs to a different repair record.
func transcriptRecordsCompletionRejection(msgs []message.Message, callID, reason, instruction string) bool {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return false
	}
	resultIndex := -1
	for i := range msgs {
		msg := &msgs[i]
		if msg.Role != "tool" || strings.TrimSpace(msg.ToolCallID) != callID {
			continue
		}
		if resultIndex >= 0 {
			return false
		}
		resultIndex = i
	}
	if resultIndex < 0 {
		return false
	}
	result := &msgs[resultIndex]
	if result.ToolStatus != string(message.ToolStatusError) || !completionRejectionToolResultMatches(result.Content, reason) {
		return false
	}
	promptIndex := -1
	for i := range msgs {
		msg := &msgs[i]
		if msg.Role != "user" || msg.Kind != message.KindCompletionRepair || !completionRepairPromptMatches(msg.Content, instruction, reason) {
			continue
		}
		if promptIndex >= 0 {
			return false
		}
		promptIndex = i
	}
	return promptIndex == resultIndex+1
}

// completionRepairPromptMatches accepts the exact generated instruction, or a
// historical prompt that differs only in the reason echo's leading and
// trailing whitespace. The reason echo itself must match verbatim: internal
// spaces, newlines, template markers, the contract sentence, the repair number,
// and the budget suffix are never relaxed.
func completionRepairPromptMatches(content, instruction, reason string) bool {
	return completionRejectionEchoMatches(content, instruction, reason, completionRepairPromptPrefix)
}

// completionRejectionToolResultMatches accepts the exact generated rejection
// result, or its historical variant with whitespace around the reason echo. It
// is shared by the transcript/archive verifier and the repair path so both
// prove the same persisted rejection.
func completionRejectionToolResultMatches(content, reason string) bool {
	return completionRejectionEchoMatches(content, completionRejectionToolResultContent(reason), reason, completionRejectionResultPrefix)
}

// completionRejectionEchoMatches compares a generated rejection message with a
// persisted one. Old records wrote the reason before sub_completion.go trimmed
// it, so the only tolerated difference is leading/trailing whitespace around
// the reason echo. The template prefix and suffix must match exactly, and the
// middle must keep every internal space and newline, so a different reason or
// an extra prefix/suffix can never prove the repair was recorded.
func completionRejectionEchoMatches(got, generated, reason, prefix string) bool {
	if got == generated {
		return true
	}
	if reason == "" || reason != strings.TrimSpace(reason) {
		return false
	}
	if !strings.HasPrefix(generated, prefix) || !strings.HasPrefix(generated[len(prefix):], reason) {
		return false
	}
	suffix := generated[len(prefix)+len(reason):]
	if !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, suffix) || len(got) < len(prefix)+len(suffix) {
		return false
	}
	middle := got[len(prefix) : len(got)-len(suffix)]
	return strings.TrimSpace(middle) == reason
}

// repairRejectedCompleteTranscript inserts the missing rejection result and
// repair prompt when they are absent. An orphan-repair synthetic result for the
// same call id is replaced in place: it described an unknown interruption, not
// this rejection, and a second tool result for one call would break provider
// pairing.
func repairRejectedCompleteTranscript(msgs []message.Message, callID, reason, instruction string) ([]message.Message, bool, error) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil, false, fmt.Errorf("missing rejected Complete call id")
	}
	assistantIndex := -1
	for i, msg := range msgs {
		if msg.Role != "assistant" {
			continue
		}
		for _, call := range msg.ToolCalls {
			if strings.TrimSpace(call.ID) != callID {
				continue
			}
			if tools.NormalizeName(call.Name) != tools.NameComplete {
				return nil, false, fmt.Errorf("pending Complete rejection call %s is tool %q, not %s", callID, call.Name, tools.NameComplete)
			}
			assistantIndex = i
			break
		}
		if assistantIndex >= 0 {
			break
		}
	}
	if assistantIndex < 0 {
		return nil, false, fmt.Errorf("pending Complete rejection call %s is missing from the transcript", callID)
	}
	blockEnd := assistantIndex + 1
	siblingCalls := make(map[string]struct{}, len(msgs[assistantIndex].ToolCalls))
	for _, call := range msgs[assistantIndex].ToolCalls {
		if id := strings.TrimSpace(call.ID); id != "" {
			siblingCalls[id] = struct{}{}
		}
	}
	for blockEnd < len(msgs) && msgs[blockEnd].Role == "tool" {
		if _, ok := siblingCalls[strings.TrimSpace(msgs[blockEnd].ToolCallID)]; !ok {
			break
		}
		blockEnd++
	}

	out := slices.Clone(msgs)
	resultIndex := -1
	for i := assistantIndex + 1; i < len(out); i++ {
		if out[i].Role != "tool" || strings.TrimSpace(out[i].ToolCallID) != callID {
			continue
		}
		if resultIndex >= 0 {
			return nil, false, fmt.Errorf("rejected Complete call %s has duplicate tool results", callID)
		}
		resultIndex = i
	}
	toolContent := completionRejectionToolResultContent(reason)
	changed := false
	switch {
	case resultIndex < 0:
		out = slices.Insert(out, blockEnd, message.Message{
			Role:       "tool",
			ToolCallID: callID,
			Content:    toolContent,
			ToolStatus: string(message.ToolStatusError),
		})
		resultIndex = blockEnd
		changed = true
	case out[resultIndex].ToolRecoveryState != "":
		replacement := out[resultIndex]
		replacement.Content = toolContent
		replacement.ToolStatus = string(message.ToolStatusError)
		replacement.ToolRecoveryState = ""
		out[resultIndex] = replacement
		changed = true
	default:
		if out[resultIndex].ToolStatus != string(message.ToolStatusError) || !completionRejectionToolResultMatches(out[resultIndex].Content, reason) {
			return nil, false, fmt.Errorf("existing tool result for rejected Complete call %s is not a rejection result", callID)
		}
	}

	// The correction prompt is valid only when it directly follows the
	// rejection result. A matching prompt anywhere else, or a different repair
	// prompt already in that slot, means the transcript disagrees with the
	// pending record; fail closed instead of adding a second prompt.
	promptIndex := -1
	for i := resultIndex + 1; i < len(out); i++ {
		msg := &out[i]
		if msg.Role != "user" || msg.Kind != message.KindCompletionRepair {
			continue
		}
		if !completionRepairPromptMatches(msg.Content, instruction, reason) {
			if i == resultIndex+1 {
				return nil, false, fmt.Errorf("transcript has a different repair prompt after rejected Complete call %s", callID)
			}
			continue
		}
		if promptIndex >= 0 || i != resultIndex+1 {
			return nil, false, fmt.Errorf("transcript has a non-adjacent or duplicate repair prompt for rejected Complete call %s", callID)
		}
		promptIndex = i
	}
	if promptIndex < 0 {
		out = slices.Insert(out, resultIndex+1, message.Message{
			Role:    "user",
			Content: instruction,
			Kind:    message.KindCompletionRepair,
		})
		changed = true
	}
	return out, changed, nil
}

// lastCompletionRejectionRef finds the newest rejection snapshot on a durable
// task record. LastArtifactRefs is append-ordered and normalizes duplicates, so
// the last matching ref is the most recent rejection.
func lastCompletionRejectionRef(refs []tools.ArtifactRef) (tools.ArtifactRef, bool) {
	normalized := tools.NormalizeArtifactRefs(refs)
	for _, ref := range slices.Backward(normalized) {
		if ref.Type == completionRejectionArtifactType {
			return ref, true
		}
	}
	return tools.ArtifactRef{}, false
}

func pruneCompletionRejectionRefs(refs []tools.ArtifactRef) []tools.ArtifactRef {
	normalized := tools.NormalizeArtifactRefs(refs)
	if len(normalized) == 0 {
		return nil
	}
	out := make([]tools.ArtifactRef, 0, len(normalized))
	for _, ref := range normalized {
		if ref.Type == completionRejectionArtifactType {
			continue
		}
		out = append(out, ref)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// saveCompletionRecoveryState durably records the repair count, the latest
// rejection ref, and the pending correction in one registry write before the
// worker is allowed to ask for a correction. It is the fail-closed boundary: if
// this write fails, no correction request is sent. A nil pending clears any
// previous pending repair.
func (a *MainAgent) saveCompletionRecoveryState(taskID string, count int, ref tools.ArtifactRef, pending *completionRejectionPending) error {
	if a == nil {
		return nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("missing task ID")
	}
	pending = cloneCompletionRejectionPending(pending)
	if pending != nil {
		if pending.CallID == "" || pending.Ref.RelPath == "" {
			return fmt.Errorf("pending Complete rejection is missing call id or snapshot ref")
		}
		if pending.RepairNumber != count {
			return fmt.Errorf("pending Complete rejection repair number %d does not match budget %d", pending.RepairNumber, count)
		}
	}
	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	// Hold taskRegistryPersistMu across the durable write and the in-memory
	// commit. A full-registry writer that snapshotted memory while this budget
	// was only on disk would persist the old count/ref back over it; keeping
	// both sides of this update under one lock makes that snapshot observe the
	// committed record.
	a.taskRegistryPersistMu.Lock()
	defer a.taskRegistryPersistMu.Unlock()
	a.subs.mu.RLock()
	records := cloneDurableTaskRecordMap(a.subs.taskRecords)
	a.subs.mu.RUnlock()
	current := records[taskID]
	if current == nil {
		// A runtime that is not registered as a durable task (direct unit tests,
		// or a worker already being torn down) has no durable budget to update.
		// The live event path still carries the in-memory context.
		return nil
	}
	if isTerminalSubAgentState(SubAgentState(strings.TrimSpace(current.State))) {
		return fmt.Errorf("task %s is already terminal", taskID)
	}
	if pending != nil && pending.Attempt != current.Attempt {
		return fmt.Errorf("pending Complete rejection attempt %d does not match task %s attempt %d", pending.Attempt, taskID, current.Attempt)
	}
	next := cloneDurableTaskRecord(current)
	next.CompletionRecoveryCount = count
	next.LastArtifactRefs = mergeArtifactRefs(next.LastArtifactRefs, []tools.ArtifactRef{ref})
	next.PendingRejection = pending
	next.UpdatedAt = time.Now()
	records[taskID] = next
	if err := persistDurableTaskRecords(a.SessionDir(), records); err != nil {
		return fmt.Errorf("persist task %s Complete recovery state: %w", taskID, err)
	}
	if hook := a.taskRegistryCommitHook; hook != nil {
		hook()
	}
	a.subs.mu.Lock()
	latest := a.subs.taskRecords[taskID]
	if latest == nil || latest.Attempt != current.Attempt {
		a.subs.mu.Unlock()
		return fmt.Errorf("task %s attempt changed while recording Complete recovery", taskID)
	}
	// updateTaskRecordFromSub commits other fields under subs.mu without taking
	// taskRegistryPersistMu. Merge this budget into the latest record instead of
	// replacing it with the pre-write snapshot, or that concurrent update is lost.
	if latest != next {
		merged := cloneDurableTaskRecord(latest)
		merged.CompletionRecoveryCount = count
		merged.LastArtifactRefs = mergeArtifactRefs(merged.LastArtifactRefs, []tools.ArtifactRef{ref})
		merged.PendingRejection = cloneCompletionRejectionPending(pending)
		merged.UpdatedAt = next.UpdatedAt
		next = merged
	}
	a.subs.taskRecords[taskID] = next
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()
	return nil
}

// clearCompletionRejectionPending removes only the durable pending repair once
// its transcript entries are known to be durable. The spent budget and the
// snapshot ref stay on the record: the rejection happened, and a compaction
// must not make a consumed budget look unused or lose the terminal evidence.
func (a *MainAgent) clearCompletionRejectionPending(taskID string, pending *completionRejectionPending) error {
	if a == nil {
		return nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("missing task ID")
	}
	pending = cloneCompletionRejectionPending(pending)
	if pending == nil {
		return nil
	}
	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	a.taskRegistryPersistMu.Lock()
	defer a.taskRegistryPersistMu.Unlock()
	a.subs.mu.RLock()
	records := cloneDurableTaskRecordMap(a.subs.taskRecords)
	a.subs.mu.RUnlock()
	current := records[taskID]
	if current == nil || !sameCompletionRejectionPending(current.PendingRejection, pending) {
		// A missing record, an already-cleared pending, or a newer repair that
		// replaced this one: there is nothing of this identity left to clear.
		return nil
	}
	next := cloneDurableTaskRecord(current)
	next.PendingRejection = nil
	next.UpdatedAt = time.Now()
	records[taskID] = next
	if err := persistDurableTaskRecords(a.SessionDir(), records); err != nil {
		return fmt.Errorf("persist task %s cleared Complete rejection pending: %w", taskID, err)
	}
	if hook := a.taskRegistryCommitHook; hook != nil {
		hook()
	}
	a.subs.mu.Lock()
	latest := a.subs.taskRecords[taskID]
	if latest == nil || latest.Attempt != current.Attempt || !sameCompletionRejectionPending(latest.PendingRejection, pending) {
		a.subs.mu.Unlock()
		return nil
	}
	// Merge into the latest record instead of replacing it with the pre-write
	// snapshot, so a concurrent field update is not lost.
	merged := cloneDurableTaskRecord(latest)
	merged.PendingRejection = nil
	merged.UpdatedAt = next.UpdatedAt
	a.subs.taskRecords[taskID] = merged
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()
	return nil
}

// clearCompletionRejection drops the stale rejection context after an accepted
// Complete. Persistence is best-effort: the terminal settlement records the
// accepted result, and a registry write failure must not turn success into
// failure.
func (s *SubAgent) clearCompletionRejection() {
	if s == nil {
		return
	}
	s.completionRecoveryMu.Lock()
	s.lastCompletionRejection = nil
	s.pendingCompletionRejection = nil
	s.completionRecoveryMu.Unlock()
	if s.parent == nil || strings.TrimSpace(s.taskID) == "" {
		return
	}
	if err := s.parent.clearCompletionRejectionState(s.taskID); err != nil {
		log.Warnf("clear accepted task's stale Complete rejection state task_id=%v error=%v", s.taskID, err)
	}
}

func (a *MainAgent) clearCompletionRejectionState(taskID string) error {
	if a == nil {
		return nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	a.subs.mu.Lock()
	current := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	if current == nil {
		a.subs.mu.Unlock()
		return nil
	}
	next := cloneDurableTaskRecord(current)
	next.LastArtifactRefs = pruneCompletionRejectionRefs(next.LastArtifactRefs)
	next.PendingRejection = nil
	if len(next.LastArtifactRefs) == len(current.LastArtifactRefs) && current.PendingRejection == nil {
		a.subs.mu.Unlock()
		return nil
	}
	a.subs.taskRecords[taskID] = next
	a.subs.mu.Unlock()
	if err := a.persistTaskRegistry(); err != nil {
		return err
	}
	return nil
}

func (a *MainAgent) taskAttemptFor(taskID string) uint64 {
	if a == nil {
		return 1
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return 1
	}
	a.subs.mu.RLock()
	rec := a.subs.taskRecords[taskID]
	a.subs.mu.RUnlock()
	if rec == nil || rec.Attempt == 0 {
		return 1
	}
	return rec.Attempt
}

// resetCompletionRecovery clears the runtime mirror when an explicit new task
// attempt begins. The durable count is cleared by the attempt-bump paths.
func (s *SubAgent) resetCompletionRecovery() {
	if s == nil {
		return
	}
	s.completionRecoveryMu.Lock()
	s.completionRepairCount = 0
	s.lastCompletionRejection = nil
	s.pendingCompletionRejection = nil
	s.completionRecoveryMu.Unlock()
}

// settleCompletionRejectionInstanceLog makes the rejection result and the
// correction prompt durable in one instance log. It returns false when the
// call is absent from that log (for example after compaction), so the caller
// can decide whether archived history proves the repair.
func settleCompletionRejectionInstanceLog(rm *recovery.RecoveryManager, instanceID, callID, reason, instruction string) (bool, error) {
	if rm == nil {
		return false, fmt.Errorf("cannot settle a Complete rejection without a recovery manager")
	}
	msgs, err := rm.LoadMessages(instanceID)
	if err != nil {
		return false, fmt.Errorf("load instance %s history: %w", instanceID, err)
	}
	if !transcriptDeclaresCall(msgs, callID) {
		return false, nil
	}
	repaired, changed, err := repairRejectedCompleteTranscript(msgs, callID, reason, instruction)
	if err != nil {
		return false, fmt.Errorf("repair instance %s transcript: %w", instanceID, err)
	}
	if changed {
		if err := rm.RewriteLog(instanceID, repaired); err != nil {
			return false, fmt.Errorf("rewrite instance %s transcript: %w", instanceID, err)
		}
	}
	return true, nil
}

// settlePendingCompletionRejectionForRecord repairs the instance log that owns
// the rejected call. When compaction removed the call from every instance log,
// only an existing context-history archive that recorded the complete repair
// may stand in for the missing transcript; anything else leaves the pending
// record in place for the caller to fail closed.
func (a *MainAgent) settlePendingCompletionRejectionForRecord(rm *recovery.RecoveryManager, record *DurableTaskRecord, reason, instruction string, fallback []message.Message) error {
	pending := record.PendingRejection
	callID := strings.TrimSpace(pending.CallID)
	if rm == nil {
		return fmt.Errorf("cannot settle a Complete rejection without a recovery manager")
	}
	ownerID := ""
	for _, instanceID := range taskInstanceHistoryIDs(record) {
		msgs, err := rm.LoadMessages(instanceID)
		if err != nil {
			return fmt.Errorf("load instance %s history: %w", instanceID, err)
		}
		if !transcriptDeclaresCall(msgs, callID) {
			continue
		}
		if ownerID != "" {
			return fmt.Errorf("rejected Complete call %s appears in instances %s and %s", callID, ownerID, instanceID)
		}
		ownerID = instanceID
	}
	if ownerID == "" {
		verified, err := pendingRejectionRecordedInContextHistory(a.SessionDir(), fallback, pending, reason, instruction)
		if err != nil {
			return err
		}
		if !verified {
			return fmt.Errorf("pending Complete rejection call %s is missing from the transcript and no context history archive verifies it", callID)
		}
		return nil
	}
	if _, err := settleCompletionRejectionInstanceLog(rm, ownerID, callID, reason, instruction); err != nil {
		return err
	}
	return nil
}

// reconcilePendingCompletionRejectionOnRestore durably repairs the transcript a
// crash left between a pending repair and its writes, then clears the pending
// record before the runtime starts. The repair is written only to the instance
// log that owns the call: the merged history is a read view, and rewriting it
// into one instance would duplicate the other instances' messages.
func (a *MainAgent) reconcilePendingCompletionRejectionOnRestore(rm *recovery.RecoveryManager, msgs []message.Message, record *DurableTaskRecord) ([]message.Message, *completionRejectionContext, error) {
	if record == nil || record.PendingRejection == nil {
		return msgs, nil, nil
	}
	ctx, reason, instruction, err := resolvePendingCompletionRejection(record, a.SessionDir())
	if err != nil {
		return nil, nil, err
	}
	if err := a.settlePendingCompletionRejectionForRecord(rm, record, reason, instruction, msgs); err != nil {
		return nil, nil, err
	}
	// The merged view still reflects the pre-repair logs. Apply the same repair
	// to it only when the call is present there; a compacted history has no
	// call to repair and keeps the checkpoint as its visible record.
	if transcriptDeclaresCall(msgs, record.PendingRejection.CallID) {
		repaired, _, err := reconcilePendingCompletionRejection(msgs, record, a.SessionDir())
		if err != nil {
			return nil, nil, err
		}
		msgs = repaired
	}
	if err := a.clearCompletionRejectionPending(record.TaskID, record.PendingRejection); err != nil {
		return nil, nil, fmt.Errorf("clear pending Complete rejection: %w", err)
	}
	return msgs, ctx, nil
}

// ensureCompletionRejectionSettled retries the registry clear for a repair
// whose transcript writes are already durable. Every request and compaction
// path calls it first: until the pending record is gone, a compaction could
// rewrite away the only transcript evidence of the repair. When the persisted
// log is missing a write, it reconciles that log first and never clears the
// pending on memory alone.
func (s *SubAgent) ensureCompletionRejectionSettled() error {
	if s == nil {
		return nil
	}
	s.completionRecoveryMu.Lock()
	pending := cloneCompletionRejectionPending(s.pendingCompletionRejection)
	s.completionRecoveryMu.Unlock()
	if pending == nil {
		return nil
	}
	if s.parent == nil {
		// A standalone runtime has no durable record to clear; the in-memory
		// marker only gates requests and has nothing else to protect.
		s.clearInMemoryCompletionRejectionPending(pending)
		return nil
	}
	reason := strings.TrimSpace(pending.Reason)
	if reason == "" {
		ctx, err := loadCompletionRejectionContext(s.parent.SessionDir(), s.taskID, pending.Attempt, pending.Ref)
		if err != nil {
			return fmt.Errorf("load pending Complete rejection snapshot: %w", err)
		}
		reason = strings.TrimSpace(ctx.Reason)
	}
	if reason == "" {
		return fmt.Errorf("pending Complete rejection has no recoverable reason")
	}
	instruction := completionRepairInstruction(reason, pending.Contract, pending.RepairNumber)
	ownerFound, err := settleCompletionRejectionInstanceLog(s.recoveryManager(), s.instanceID, pending.CallID, reason, instruction)
	if err != nil {
		return fmt.Errorf("settle Complete rejection before request: %w", err)
	}
	if !ownerFound {
		verified, err := pendingRejectionRecordedInContextHistory(s.parent.SessionDir(), s.ctxMgr.Snapshot(), pending, reason, instruction)
		if err != nil {
			return err
		}
		if !verified {
			return fmt.Errorf("pending Complete rejection call %s is not durably recorded", pending.CallID)
		}
	}
	if err := s.parent.clearCompletionRejectionPending(s.taskID, pending); err != nil {
		return fmt.Errorf("clear pending Complete rejection: %w", err)
	}
	s.clearInMemoryCompletionRejectionPending(pending)
	return nil
}

func (s *SubAgent) clearInMemoryCompletionRejectionPending(expected *completionRejectionPending) {
	if s == nil {
		return
	}
	s.completionRecoveryMu.Lock()
	if sameCompletionRejectionPending(s.pendingCompletionRejection, expected) {
		s.pendingCompletionRejection = nil
	}
	s.completionRecoveryMu.Unlock()
}

// contextHistoryRef extracts the archive address from a compaction checkpoint.
func contextHistoryRef(content string) (string, bool) {
	const marker = "Full pre-checkpoint history: "
	_, ref, ok := strings.CutLast(content, marker)
	if !ok {
		return "", false
	}
	ref = strings.TrimSuffix(strings.TrimSpace(ref), ".")
	if ref == "" || ref == "unavailable" {
		return "", false
	}
	return ref, true
}

// loadContextHistoryMessages reads the JSON body a compaction checkpoint
// archived before rewriting the transcript.
func loadContextHistoryMessages(sessionDir, relPath string) ([]message.Message, error) {
	abs, err := tools.ResolveSessionArtifactPath(sessionDir, relPath)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	text := string(data)
	const fence = "```json\n"
	_, body, ok := strings.Cut(text, fence)
	if !ok {
		return nil, fmt.Errorf("context history %s has no JSON body", relPath)
	}
	if end := strings.LastIndex(body, "\n```"); end >= 0 {
		body = body[:end]
	}
	var msgs []message.Message
	if err := json.Unmarshal([]byte(body), &msgs); err != nil {
		return nil, fmt.Errorf("decode context history %s: %w", relPath, err)
	}
	return msgs, nil
}

// pendingRejectionRecordedInContextHistory proves a repair survives a
// compaction that removed the rejected call from the live log. Only an
// existing archive that records the same call, rejection result, and repair
// prompt may clear the pending record; an unreadable or incomplete archive
// leaves the caller to fail closed.
func pendingRejectionRecordedInContextHistory(sessionDir string, msgs []message.Message, pending *completionRejectionPending, reason, instruction string) (bool, error) {
	callID := strings.TrimSpace(pending.CallID)
	for i := range msgs {
		msg := &msgs[i]
		if !msg.IsCompactionSummary {
			continue
		}
		ref, ok := contextHistoryRef(msg.Content)
		if !ok {
			continue
		}
		archive, err := loadContextHistoryMessages(sessionDir, ref)
		if err != nil {
			return false, fmt.Errorf("verify pending Complete rejection against context history: %w", err)
		}
		if !transcriptDeclaresCall(archive, callID) {
			continue
		}
		if transcriptRecordsCompletionRejection(archive, callID, reason, instruction) {
			return true, nil
		}
	}
	return false, nil
}
