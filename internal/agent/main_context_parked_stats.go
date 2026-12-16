package agent

import (
	"os"
	"slices"
	"sync"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/recovery"
)

type parkedContextLogMarker struct {
	exists bool
	info   os.FileInfo
}

func (m parkedContextLogMarker) equal(other parkedContextLogMarker) bool {
	if m.exists != other.exists {
		return false
	}
	if !m.exists {
		return true
	}
	if m.info == nil || other.info == nil {
		return m.info == other.info
	}
	return m.info.Size() == other.info.Size() &&
		m.info.Mode() == other.info.Mode() &&
		m.info.ModTime().Equal(other.info.ModTime()) &&
		os.SameFile(m.info, other.info)
}

// parkedContextStatsCache memoizes the focused parked or settled task's
// transcript stats. The TUI asks for those stats on every animation frame, and
// a settled task's transcript is immutable while other agents keep appending to
// the shared tool-activity journal. The marker therefore tracks the task's own
// transcript files plus per-agent journal revisions instead of the journal as a
// whole, so unrelated tool calls do not force a full transcript reload.
type parkedContextStatsCache struct {
	mu                sync.Mutex
	valid             bool
	manager           *recovery.RecoveryManager
	taskID            string
	latestInstanceID  string
	taskDesc          string
	historyIDs        []string
	logs              []parkedContextLogMarker
	activityRevisions []uint64
	stats             ContextPayloadStats
}

func (c *parkedContextStatsCache) lookup(manager *recovery.RecoveryManager, rec *DurableTaskRecord, historyIDs []string, logs []parkedContextLogMarker, revisions []uint64) (ContextPayloadStats, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.manager != manager ||
		c.taskID != rec.TaskID ||
		c.latestInstanceID != rec.LatestInstanceID ||
		c.taskDesc != rec.TaskDesc ||
		!slices.Equal(c.historyIDs, historyIDs) ||
		!slices.Equal(c.activityRevisions, revisions) ||
		len(c.logs) != len(logs) {
		return ContextPayloadStats{}, false
	}
	for i := range logs {
		if !c.logs[i].equal(logs[i]) {
			return ContextPayloadStats{}, false
		}
	}
	return c.stats, true
}

func (c *parkedContextStatsCache) publish(manager *recovery.RecoveryManager, rec *DurableTaskRecord, historyIDs []string, logs []parkedContextLogMarker, revisions []uint64, stats ContextPayloadStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.valid = true
	c.manager = manager
	c.taskID = rec.TaskID
	c.latestInstanceID = rec.LatestInstanceID
	c.taskDesc = rec.TaskDesc
	c.historyIDs = slices.Clone(historyIDs)
	c.logs = slices.Clone(logs)
	c.activityRevisions = slices.Clone(revisions)
	c.stats = stats
}

func (c *parkedContextStatsCache) invalidate() {
	c.mu.Lock()
	c.valid = false
	c.mu.Unlock()
}

// focusedParkedContextPayloadStats computes the focused parked or settled
// task's context payload stats, reusing the last snapshot while the task's
// transcript files and its journal evidence are unchanged.
func (a *MainAgent) focusedParkedContextPayloadStats(manager *recovery.RecoveryManager, rec *DurableTaskRecord) ContextPayloadStats {
	if manager == nil || rec == nil {
		return ContextPayloadStats{}
	}
	historyIDs := taskInstanceHistoryIDs(rec)
	logs, logsOK := statParkedContextLogs(manager, historyIDs)
	if !logsOK {
		a.parkedContextStatsCache.invalidate()
		stats, err := computeParkedContextPayloadStats(manager, rec)
		if err != nil {
			return ContextPayloadStats{}
		}
		return stats
	}
	revisions := manager.ToolActivityRevisions(historyIDs)
	if cached, ok := a.parkedContextStatsCache.lookup(manager, rec, historyIDs, logs, revisions); ok {
		return cached
	}
	stats, err := computeParkedContextPayloadStats(manager, rec)
	if err != nil {
		a.parkedContextStatsCache.invalidate()
		return ContextPayloadStats{}
	}
	a.parkedContextStatsCache.publish(manager, rec, historyIDs, logs, revisions, stats)
	return stats
}

func statParkedContextLogs(manager *recovery.RecoveryManager, historyIDs []string) ([]parkedContextLogMarker, bool) {
	markers := make([]parkedContextLogMarker, len(historyIDs))
	for i, id := range historyIDs {
		info, err := os.Stat(manager.MessageLogPath(id))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, false
		}
		markers[i] = parkedContextLogMarker{exists: true, info: info}
	}
	return markers, true
}

func computeParkedContextPayloadStats(manager *recovery.RecoveryManager, rec *DurableTaskRecord) (ContextPayloadStats, error) {
	msgs, err := loadTaskHistoryMessages(manager, rec, loadToolActivityStarted(manager))
	if err != nil {
		return ContextPayloadStats{}, err
	}
	return ContextPayloadStats{Messages: len(msgs), Bytes: ctxmgr.MessagePayloadBytes(msgs)}, nil
}
