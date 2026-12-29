package ctxmgr

import "github.com/keakon/chord/internal/message"

// HistoryGeneration changes only when durable history is rewritten.
func (m *Manager) HistoryGeneration() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.historyGeneration
}

// HistoryVersion identifies an exact message list: appends change the length;
// drops, restores, orphan repair and prefix replacements change the generation.
// A derived value keyed by it is recomputed only when the history changes.
func (m *Manager) HistoryVersion() (generation uint64, length int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.historyGeneration, len(m.messages)
}

// CompactionWindowNumber reads the durable window carried by the current
// checkpoint, not the generation of an in-flight rewrite or a restored view.
func (m *Manager) CompactionWindowNumber() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, msg := range m.messages {
		if msg.IsCompactionSummary {
			return msg.CompactionWindowNumber
		}
	}
	return 0
}

// SnapshotWithGeneration reads the history and its generation atomically.
func (m *Manager) SnapshotWithGeneration() ([]message.Message, uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshotLocked(), m.historyGeneration
}

// SnapshotForRequestWithGeneration returns a request-owned shallow copy of the
// history and its generation, read atomically. The outer slice and Message
// values are independent, while nested slices, maps, pointers, and string data
// remain shared with the Manager. Callers must treat the returned messages as
// read-only and clone a nested field before changing it (copy-on-write).
func (m *Manager) SnapshotForRequestWithGeneration() ([]message.Message, uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]message.Message, len(m.messages))
	copy(out, m.messages)
	return out, m.historyGeneration
}
