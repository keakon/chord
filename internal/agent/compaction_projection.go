package agent

import "github.com/keakon/chord/internal/message"

func compactionMessages(messages []message.Message) []message.Message {
	visible := filterQuestionStateMessages(messages)
	projected := make([]message.Message, 0, len(visible))
	for _, msg := range visible {
		if isCompactionTransientNotice(msg) {
			continue
		}
		msg.Question = nil
		projected = append(projected, msg)
	}
	return projected
}

func dropCompactionTransientNotices(messages []message.Message) []message.Message {
	count := 0
	for i := range messages {
		if isCompactionTransientNotice(messages[i]) {
			count++
		}
	}
	if count == 0 {
		return messages
	}
	filtered := make([]message.Message, 0, len(messages)-count)
	for _, msg := range messages {
		if !isCompactionTransientNotice(msg) {
			filtered = append(filtered, msg)
		}
	}
	return filtered
}

func isCompactionTransientNotice(msg message.Message) bool {
	return msg.Kind == message.KindProgressNotice || msg.Kind == message.KindContextNotice
}
