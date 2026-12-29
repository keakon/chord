package recovery

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/replayblob"
)

// resolveReplayRefs resolves the replay references of one freshly decoded
// record and returns how many it dropped. A reference whose sidecar extent is
// missing, out of range, or invalid is removed so the record still loads: its
// reasoning item then replays like one without encrypted content. Such
// references are left by a crash that kept the transcript record but not the
// sidecar bytes behind it, or by a session copied without its sidecar; losing
// that reasoning is preferred over a session that cannot be resumed. The
// on-disk record is not rewritten, so restoring a sidecar that was only
// missing makes the payloads available again.
func resolveReplayRefs(sessionDir string, msg *message.Message) int {
	dropped := 0
	for i := range msg.ResponsesOutput {
		ref := msg.ResponsesOutput[i].EncryptedContentRef
		if ref == nil {
			continue
		}
		if err := replayblob.ResolvePath(sessionDir, ref); err != nil {
			if dropped == 0 {
				log.Debugf("dropping unresolvable replay blob reference error=%v", err)
			}
			msg.ResponsesOutput[i].EncryptedContentRef = nil
			dropped++
		}
	}
	return dropped
}

func logDroppedReplayRefs(agentID string, dropped int) {
	if dropped > 0 {
		log.Warnf("dropped unresolvable Responses replay references while loading transcript agent=%v count=%v", agentID, dropped)
	}
}

// externalizeReplayPayloads moves inline Responses encrypted reasoning
// payloads into the session sidecar blob and returns a shallow message copy
// carrying references. The caller's message and nested slices are never
// mutated.
func (r *RecoveryManager) externalizeReplayPayloads(msg message.Message, durable bool) (message.Message, error) {
	if len(msg.ResponsesOutput) == 0 {
		return msg, nil
	}
	var payloads []string
	var indices []int
	for i := range msg.ResponsesOutput {
		if msg.ResponsesOutput[i].EncryptedContent == "" {
			continue
		}
		payloads = append(payloads, msg.ResponsesOutput[i].EncryptedContent)
		indices = append(indices, i)
	}
	if len(payloads) == 0 {
		return msg, nil
	}
	if r.blob == nil {
		return msg, fmt.Errorf("replay blob store is not initialized")
	}
	refs, err := r.blob.Append(payloads, durable)
	if err != nil {
		return msg, err
	}
	out := msg
	out.ResponsesOutput = append([]message.ResponsesOutputItem(nil), msg.ResponsesOutput...)
	for i, index := range indices {
		ref := refs[i]
		out.ResponsesOutput[index].EncryptedContent = ""
		out.ResponsesOutput[index].EncryptedContentRef = &ref
	}
	return out, nil
}

// ExternalizeReplayPayloads moves msg's inline encrypted replay payloads into
// the session sidecar without waiting for them to reach disk and returns a copy
// carrying references, so a live session keeps only references in memory like
// a resumed one. The caller's message is never mutated. On failure msg is
// returned unchanged; its payloads are externalized again when it is
// persisted.
func (r *RecoveryManager) ExternalizeReplayPayloads(msg message.Message) message.Message {
	if r == nil {
		return msg
	}
	out, err := r.externalizeReplayPayloads(msg, false)
	if err != nil {
		log.Warnf("keeping Responses replay payloads in memory session=%v error=%v", r.sessionDir, err)
		return msg
	}
	return out
}

// MigrateInlineReplayBlobs externalizes inline encrypted replay payloads in an
// agent's transcript so restored sessions keep only references in memory. It
// is a no-op (false, nil) when the log has no inline payloads. The rewrite is
// atomic: the blob is written and synced before the transcript is replaced.
func (r *RecoveryManager) MigrateInlineReplayBlobs(agentID string) (bool, error) {
	path := r.messageLogPath(agentID)
	hasInline, err := transcriptHasInlineReplayPayload(path)
	if err != nil {
		return false, fmt.Errorf("scan inline replay payloads: %w", err)
	}
	if !hasInline {
		return false, nil
	}
	msgs, err := r.LoadMessages(agentID)
	if err != nil {
		return false, err
	}
	hasInline = false
	for i := range msgs {
		for j := range msgs[i].ResponsesOutput {
			if msgs[i].ResponsesOutput[j].EncryptedContent != "" {
				hasInline = true
				break
			}
		}
		if hasInline {
			break
		}
	}
	if !hasInline {
		return false, nil
	}
	if err := r.RewriteLog(agentID, msgs); err != nil {
		return false, fmt.Errorf("migrate inline replay blobs: %w", err)
	}
	return true, nil
}

// transcriptHasInlineReplayPayload scans the raw JSONL bytes without decoding
// so already-migrated transcripts do not pay a second full parse on restore.
func transcriptHasInlineReplayPayload(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	needle := []byte(`"encrypted_content":`)
	buf := make([]byte, 64*1024+len(needle)-1)
	filled := 0
	for {
		n, readErr := f.Read(buf[filled:])
		total := filled + n
		if bytes.Contains(buf[:total], needle) {
			return true, nil
		}
		keep := min(len(needle)-1, total)
		copy(buf[:keep], buf[total-keep:total])
		filled = keep
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return false, nil
			}
			return false, readErr
		}
	}
}
