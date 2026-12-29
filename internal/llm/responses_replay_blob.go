package llm

import (
	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/replayblob"
)

// materializeResponsesReplayBlobs reads the sidecar payloads of the replay
// items this request actually sends. A payload that cannot be read or fails
// its digest is dropped from the request instead of failing it: the item then
// replays like reasoning without encrypted content, which every replay policy
// already handles, and a damaged sidecar costs that reasoning rather than the
// session. The input messages are never modified.
func materializeResponsesReplayBlobs(messages []message.Message) []message.Message {
	needsMaterialization := false
	for _, msg := range messages {
		for _, item := range msg.ResponsesOutput {
			if item.EncryptedContentRef != nil && item.EncryptedContent == "" {
				needsMaterialization = true
				break
			}
		}
		if needsMaterialization {
			break
		}
	}
	if !needsMaterialization {
		return messages
	}

	out := append([]message.Message(nil), messages...)
	var reader replayblob.Reader
	defer reader.Close()
	dropped := 0
	var firstErr error
	for messageIndex, msg := range messages {
		clonedOutput := false
		for itemIndex, item := range msg.ResponsesOutput {
			if item.EncryptedContentRef == nil || item.EncryptedContent != "" {
				continue
			}
			if !clonedOutput {
				out[messageIndex].ResponsesOutput = append([]message.ResponsesOutputItem(nil), msg.ResponsesOutput...)
				clonedOutput = true
			}
			content, err := reader.Materialize(item)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				dropped++
				content = ""
			}
			out[messageIndex].ResponsesOutput[itemIndex].EncryptedContent = content
			out[messageIndex].ResponsesOutput[itemIndex].EncryptedContentRef = nil
		}
	}
	if dropped > 0 {
		log.Warnf("dropped unreadable Responses replay payloads from request count=%v first_error=%v", dropped, firstErr)
	}
	return out
}
