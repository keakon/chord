// Package recovery implements session persistence and crash recovery for Chord.
// It uses JSONL append-only logs for high-performance message persistence and
// JSON snapshots for state recovery (todo status, active agents).
package recovery

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/privatefs"
	"github.com/keakon/chord/internal/replayblob"
	"github.com/keakon/chord/internal/tools"
)

const maxSessionDirRetries = 1000

// ErrClosed is returned when a persistence write races with or follows Close.
var ErrClosed = errors.New("recovery manager is closed")

// ToolActivityFilename is the append-only journal recording tool calls that
// reached their execution body. It is read-only during session restore and is
// deliberately separate from main.jsonl so a started fact never becomes model-
// visible transcript content.
const ToolActivityFilename = "tool-activity.jsonl"

// ToolActivityStateStarted marks that a tool call reached its execution body.
const ToolActivityStateStarted = "started"

// ToolActivityKey identifies one tool invocation in the activity journal.
type ToolActivityKey struct {
	AgentID string
	CallID  string
}

// ToolActivityRecord is one append-only line of the tool-activity journal.
type ToolActivityRecord struct {
	CallID  string `json:"call_id"`
	AgentID string `json:"agent_id"`
	TurnID  uint64 `json:"turn_id"`
	Tool    string `json:"tool"`
	State   string `json:"state"`
	// WorkDir is the agent's active checkout when the call started, and
	// WorkDirGeneration is the binding generation that produced it. They keep
	// the started fact attributable to the checkout it ran in; the resume path
	// resolves a restored agent's binding from SubAgentMeta, not from here.
	WorkDir           string                 `json:"workdir,omitempty"`
	WorkDirGeneration uint64                 `json:"workdir_generation,omitzero"`
	Audit             *message.ToolArgsAudit `json:"audit,omitzero"`
	TS                int64                  `json:"ts"` // unix nanoseconds
}

// SessionSnapshot captures the recoverable state of a session at a point in
// time. It is atomically written to snapshot.json for crash recovery.
type SessionSnapshot struct {
	Pause                     *SessionPauseCheckpoint  `json:"pause,omitzero"`
	Todos                     []TodoState              `json:"todos"`
	ActiveAgents              []AgentSnapshot          `json:"active_agents"`
	ModelName                 string                   `json:"model_name"`
	ActiveRole                string                   `json:"active_role,omitempty"`
	ModelPoolCurrentModelPool string                   `json:"model_pool_current_model_pool,omitempty"`
	ModelPoolAgentOverrides   map[string]string        `json:"model_pool_agent_overrides,omitempty"`
	CreatedAt                 time.Time                `json:"created_at"`
	ContextReading            int                      `json:"context_reading,omitzero"` // display-only; restored as stale until a new response
	CompactionGeneration      uint64                   `json:"compaction_generation,omitzero"`
	LastHistoryIndex          int                      `json:"last_history_index,omitzero"`
	SessionEpoch              uint64                   `json:"session_epoch,omitzero"`
	ActiveBackgroundObjects   []BackgroundObjectState  `json:"active_background_objects,omitempty"`
	PendingCompactionResume   *PendingCompactionResume `json:"pending_compaction_resume,omitzero"`
	// LastModelDrivenApplyBatch is the request batch of the last successful
	// model-driven apply (currentRequestBatch semantics). It survives crashes
	// so the applied lifecycle event of a restored session still reports the
	// request-batch distance from the previous model-driven apply.
	LastModelDrivenApplyBatch uint64 `json:"last_model_driven_apply_batch,omitzero"`
	// AutoCompactRequestGeneration is the monotonic id of the last armed
	// usage-driven auto-compact request. It is persisted so a restored session
	// never reuses a generation (and its externalization-warning claim).
	AutoCompactRequestGeneration uint64 `json:"auto_compact_request_generation,omitzero"`
	// ModelDrivenProposal is the single persisted record of the most recent
	// model-driven compact_context attempt (identity, lifecycle status,
	// runtime-owned reason/time and the audit copy of the accepted arguments).
	// It is written and read back as one object so a crash between acceptance
	// and apply restores a not-applied proposal instead of losing it or
	// mistaking it for an applied reset.
	ModelDrivenProposal             *ModelDrivenProposalSnapshot `json:"model_driven_proposal,omitzero"`
	StageCompletionCandidateTurnID  uint64                       `json:"stage_completion_candidate_turn_id,omitzero"`
	StageCompletionCandidatePending bool                         `json:"stage_completion_candidate_pending,omitzero"`
}

type ModelDrivenProposalSnapshot struct {
	RequestID string    `json:"request_id,omitempty"`
	Status    string    `json:"status,omitempty"`
	ArgsJSON  string    `json:"args_json,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BackgroundObjectState captures the durable summary of an active background object.
type BackgroundObjectState struct {
	ID            string    `json:"id"`
	AgentID       string    `json:"agent_id,omitempty"`
	Description   string    `json:"description,omitempty"`
	Command       string    `json:"command"`
	StartedAt     time.Time `json:"started_at"`
	MaxRuntimeSec int       `json:"max_runtime_sec,omitzero"`
	Status        string    `json:"status"`
	FinishedAt    time.Time `json:"finished_at"`
}

// TodoState represents the persisted state of a single todo item.
type TodoState struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // "pending", "in_progress", "completed", "cancelled"
	Content string `json:"content,omitempty"`
}

// SnapshotTodoStates returns an ordered recovery snapshot copy of todo items.
func SnapshotTodoStates(items []tools.TodoItem) []TodoState {
	states := make([]TodoState, len(items))
	for i, item := range items {
		states[i] = TodoState{
			ID:      item.ID,
			Status:  item.Status,
			Content: item.Content,
		}
	}
	return states
}

// RestoreTodoItems returns an ordered todo list reconstructed from snapshot state.
func RestoreTodoItems(states []TodoState) []tools.TodoItem {
	items := make([]tools.TodoItem, len(states))
	for i, state := range states {
		items[i] = tools.TodoItem{
			ID:      state.ID,
			Status:  state.Status,
			Content: state.Content,
		}
	}
	return items
}

// AgentSnapshot captures the recoverable state of a running SubAgent.
type AgentSnapshot struct {
	InstanceID       string `json:"instance_id"`    // e.g. "agent-1"
	TaskID           string `json:"task_id"`        // plan task ID or "adhoc-N"
	AgentDefName     string `json:"agent_def_name"` // agent definition name (e.g. "backend-coder")
	TaskDesc         string `json:"task_desc"`      // task description
	PlanTaskRef      string `json:"plan_task_ref,omitempty"`
	SemanticTaskKey  string `json:"semantic_task_key,omitempty"`
	ModelPool        string `json:"model_pool,omitempty"`
	SelectedModelRef string `json:"selected_model_ref,omitempty"`
	RunningModelRef  string `json:"running_model_ref,omitempty"`
	OwnerAgentID     string `json:"owner_agent_id,omitempty"`
	OwnerTaskID      string `json:"owner_task_id,omitempty"`
	Depth            int    `json:"depth,omitzero"`
	JoinToOwner      bool   `json:"join_to_owner,omitzero"`
	State            string `json:"state,omitempty"`
	LastSummary      string `json:"last_summary,omitempty"`
	// WorkDir is the agent's active checkout at snapshot time and
	// WorkDirGeneration is its binding generation. They record the checkout for
	// post-crash attribution; the resume path resolves a restored agent's
	// binding from SubAgentMeta, not from these fields.
	WorkDir                 string          `json:"work_dir,omitempty"`
	WorkDirGeneration       uint64          `json:"work_dir_generation,omitzero"`
	PendingCompleteIntent   bool            `json:"pending_complete_intent,omitzero"`
	PendingCompleteSummary  string          `json:"pending_complete_summary,omitempty"`
	PendingCompleteEnvelope json.RawMessage `json:"pending_complete_envelope,omitzero"`
	Persistence             struct {
		State       string    `json:"state"`
		LastError   string    `json:"last_error,omitempty"`
		FailedAt    time.Time `json:"failed_at"`
		RecoveredAt time.Time `json:"recovered_at"`
	} `json:"persistence"`
}

// messageLogHandle is an open JSONL message log for one agent.
type messageLogHandle struct {
	file           *os.File
	dirSyncPending bool
}

// RecoveryManager handles session persistence via JSONL message logs and
// JSON state snapshots. It keeps file handles open for performance (one
// handle per agent's JSONL file) and uses a mutex to serialise writes.
//
// All public methods are goroutine-safe.
type RecoveryManager struct {
	sessionDir string
	mu         sync.Mutex
	// messageLogHandle pairs an open JSONL file with whether the session
	// directory still owes one fsync to make the file's directory entry
	// durable. Each newly opened handle owes it once: the log may have been
	// created by this open or by an earlier process that only wrote
	// non-durably, so the directory sync runs once per opened log instead of
	// on every durable message append.
	handles         map[string]*messageLogHandle
	blob            *replayblob.Store
	closed          bool // true after Close() is called
	closeErr        error
	messageWrite    func(*os.File, []byte) (int, error)
	messageSync     func(*os.File) error
	snapshotWrite   func(string, string, []byte) error
	snapshotRename  func(string, string) error
	snapshotSyncDir func(string) error
	deliveryWrite   func(string, string, []byte) error
	deliveryRename  func(string, string) error
	deliverySyncDir func(string) error

	// The tool-activity journal is written from tool-execution goroutines, so it
	// uses its own mutex and file handle instead of sharing r.mu with message
	// writes; the two paths must not serialize against each other. journalMu also
	// guards the parsed journal snapshot so readers and appends see one order.
	journalMu                              sync.Mutex
	journalHandle                          *os.File
	journalClosed                          bool
	journalDirSyncPending                  bool
	syncJournalDir                         func() error
	toolActivityCache                      toolActivityCacheEntry
	toolActivityVersionSeq                 uint64
	responsesSteerJournalHandle            *os.File
	responsesSteerJournalDirSyncPending    bool
	responsesSteerJournalLastSeq           uint64
	responsesSteerJournalBytes             int64
	responsesSteerJournalReservedBytes     int64
	responsesSteerJournalTurnUsage         map[uint64]responsesSteerJournalUsage
	responsesSteerJournalLatestByOperation map[string]ResponsesSteerJournalRecord
	responsesSteerJournalLoaded            bool
}

// NewRecoveryManager creates a new RecoveryManager rooted at sessionDir.
// The sessionDir and its agents/ subdirectory are created if they don't exist.
func NewRecoveryManager(sessionDir string) *RecoveryManager {
	return &RecoveryManager{
		sessionDir: sessionDir,
		handles:    make(map[string]*messageLogHandle),
		blob:       replayblob.NewStore(sessionDir),
	}
}

// CreateNewSessionDir creates a new local wall-clock timestamp session
// directory using YYYYMMDDHHmmSSfff format with collision retries.
func CreateNewSessionDir(sessionsDir string) (string, error) {
	if err := privatefs.EnsureDir(sessionsDir, sessionsDir); err != nil {
		return "", fmt.Errorf("create sessions directory: %w", err)
	}
	lastID := ""
	for range maxSessionDirRetries {
		now := time.Now()
		sid := SessionIDForTime(now)
		if sid == lastID {
			time.Sleep(time.Millisecond)
			now = time.Now()
			sid = SessionIDForTime(now)
		}
		lastID = sid
		sessionDir := filepath.Join(sessionsDir, sid)
		if err := os.Mkdir(sessionDir, privatefs.DirMode); err == nil {
			return sessionDir, nil
		} else if os.IsExist(err) {
			continue
		} else {
			return "", fmt.Errorf("create session directory: %w", err)
		}
	}
	return "", fmt.Errorf("create session directory: too many collisions")
}

// SessionIDForTime renders a session ID from the local wall clock:
// YYYYMMDDHHmmSSfff. The 17 digits stay filesystem- and URL-friendly. They sort
// lexicographically by creation time only within one timezone rule: IDs written
// before this became local-time, across a DST shift, or on a machine that moved
// zones interleave. Order sessions by observed activity, not by ID.
func SessionIDForTime(t time.Time) string {
	return t.Format("20060102150405") + fmt.Sprintf("%03d", t.Nanosecond()/int(time.Millisecond))
}

// imagesDir returns the path to the directory where image files are stored.
func (r *RecoveryManager) imagesDir() string {
	return filepath.Join(r.sessionDir, "images")
}

// persistBinaryParts writes any image/pdf ContentParts with raw Data to disk,
// replacing Data with an empty slice and setting ImagePath. The returned
// message is a shallow copy safe to marshal without the large byte slices.
func (r *RecoveryManager) persistBinaryParts(msg message.Message, durable bool) (message.Message, error) {
	if len(msg.Parts) == 0 {
		return msg, nil
	}
	hasBinary := false
	for _, p := range msg.Parts {
		if p.IsBinary() && len(p.Data) > 0 && p.ImagePath == "" {
			hasBinary = true
			break
		}
	}
	if !hasBinary {
		return msg, nil
	}

	parts := make([]message.ContentPart, len(msg.Parts))
	copy(parts, msg.Parts)
	for i, p := range parts {
		if !p.IsBinary() || len(p.Data) == 0 || p.ImagePath != "" {
			continue
		}
		ext := attachmentExt(p.MimeType)
		fileName := fmt.Sprintf("%d-%d%s", time.Now().UnixNano(), i, ext)
		filePath := filepath.Join(r.imagesDir(), fileName)
		write := privatefs.WriteFile
		if durable {
			write = privatefs.WriteFileSynced
		}
		if err := write(r.sessionDir, filePath, p.Data); err != nil {
			return msg, fmt.Errorf("write attachment file: %w", err)
		}
		parts[i].Data = nil
		parts[i].ImagePath = filePath
		parts[i].DataBytes = int64(len(p.Data))
	}
	if durable {
		if err := privatefs.SyncDir(r.imagesDir()); err != nil {
			return msg, fmt.Errorf("sync attachment directory: %w", err)
		}
	}
	msg.Parts = parts
	return msg, nil
}

// PersistMessage appends a message to the agent's JSONL log file. The write
// is serialised with a mutex to prevent interleaving when multiple goroutines
// call this concurrently (e.g. handleLLMResponse and handleToolResult).
//
// Each message is written as a single JSON line terminated by '\n'.
// Image/PDF data in ContentParts is written to separate files under images/;
// only the file path is stored in the JSONL record.
// After Close is called, PersistMessage returns ErrClosed so callers never
// mistake a dropped durability write for success.
func (r *RecoveryManager) PersistMessage(agentID string, msg message.Message) error {
	return r.persistMessage(agentID, msg, false)
}

// PersistMessageDurable commits a full transcript record and synchronizes its
// file and directory before reporting success.
func (r *RecoveryManager) PersistMessageDurable(agentID string, msg message.Message) error {
	return r.persistMessage(agentID, msg, true)
}

// persistedRecord renders the exact JSONL record persistMessage appends for
// msg: binary parts are moved to image files first, then the message is
// marshaled with a trailing newline. Attachment I/O and marshal only touch the
// message value, so keep them outside r.mu: they can take milliseconds for
// large tool results while SaveSnapshot and RewriteLog wait on the same lock.
func (r *RecoveryManager) persistedRecord(msg message.Message, durable bool) ([]byte, error) {
	return r.persistedRecordWithBlobDurability(msg, durable, durable)
}

func (r *RecoveryManager) persistedRecordWithBlobDurability(msg message.Message, binaryDurable, blobDurable bool) ([]byte, error) {
	if msg.Kind == message.KindDirectoryInstructionProjection {
		return nil, fmt.Errorf("request-only directory instruction projection cannot be persisted")
	}
	if err := message.ValidateDirectoryInstructions(msg); err != nil {
		return nil, err
	}
	msg, err := r.persistBinaryParts(msg, binaryDurable)
	if err != nil {
		return nil, persistWriteError(fmt.Errorf("persist binary parts: %w", err), true)
	}
	msg, err = r.externalizeReplayPayloads(msg, blobDurable)
	if err != nil {
		return nil, persistWriteError(fmt.Errorf("externalize replay payloads: %w", err), true)
	}
	data, err := jsonx.Marshal(msg)
	if err != nil {
		return nil, persistWriteError(err, true)
	}
	return append(data, '\n'), nil
}

// PersistedRecord renders the durable JSONL record for msg without writing it.
// Compaction renders every record first so the transaction fingerprint hashes
// the exact bytes that reach the transcript, then writes them in order via
// WritePersistedRecord.
func (r *RecoveryManager) PersistedRecord(msg message.Message) ([]byte, error) {
	return r.persistedRecord(msg, true)
}

// PersistedRecords renders records for msgs exactly like PersistedRecord while
// syncing all newly appended replay blob extents once before returning.
func (r *RecoveryManager) PersistedRecords(msgs []message.Message) ([][]byte, error) {
	records := make([][]byte, len(msgs))
	for i, msg := range msgs {
		rec, err := r.persistedRecordWithBlobDurability(msg, true, false)
		if err != nil {
			return nil, err
		}
		records[i] = rec
	}
	if r.blob != nil {
		if err := r.blob.Sync(); err != nil {
			return nil, fmt.Errorf("sync replay blob: %w", err)
		}
	}
	return records, nil
}

// WritePersistedRecord appends a record rendered by PersistedRecord to the
// agent's message log and syncs it.
func (r *RecoveryManager) WritePersistedRecord(agentID string, rec []byte) error {
	return r.writePersistedRecord(agentID, rec, true)
}

func (r *RecoveryManager) writePersistedRecord(agentID string, data []byte, durable bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}

	h, ok := r.handles[agentID]
	if !ok {
		path := r.messageLogPath(agentID)
		if err := repairMessageTail(r.sessionDir, path); err != nil {
			return persistWriteError(fmt.Errorf("repair message log tail: %w", err), true)
		}
		opened, err := privatefs.OpenFile(r.sessionDir, path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
		if err != nil {
			return persistWriteError(err, true)
		}
		h = &messageLogHandle{file: opened, dirSyncPending: true}
		r.handles[agentID] = h
	}
	f := h.file

	write := r.messageWrite
	if write == nil {
		write = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
	}
	n, err := write(f, data)
	if err != nil || n != len(data) {
		_ = f.Close()
		delete(r.handles, agentID)
	}
	if err != nil {
		return persistWriteError(fmt.Errorf("write message: %w", err), n == 0)
	}
	if n != len(data) {
		return persistWriteError(fmt.Errorf("incomplete message write: %w", io.ErrShortWrite), n == 0)
	}
	if durable {
		syncFile := r.messageSync
		if syncFile == nil {
			syncFile = (*os.File).Sync
		}
		if err := syncFile(f); err != nil {
			return persistWriteError(fmt.Errorf("sync message: %w", err), false)
		}
		if h.dirSyncPending {
			if err := privatefs.SyncDir(r.sessionDir); err != nil {
				return persistWriteError(fmt.Errorf("sync message directory: %w", err), false)
			}
			h.dirSyncPending = false
		}
	}
	return nil
}

func (r *RecoveryManager) persistMessage(agentID string, msg message.Message, durable bool) error {
	data, err := r.persistedRecord(msg, durable)
	if err != nil {
		return err
	}
	return r.writePersistedRecord(agentID, data, durable)
}

// AppendToolActivity durably appends and syncs one started record to the
// tool-activity journal before the tool body may produce side effects. After
// Close it returns an error instead of silently succeeding.
func (r *RecoveryManager) AppendToolActivity(rec ToolActivityRecord) error {
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	if r.journalClosed {
		return fmt.Errorf("tool-activity journal is closed")
	}
	if r.journalHandle == nil {
		path := r.toolActivityPath()
		created := false
		if _, err := os.Stat(path); err != nil {
			if !os.IsNotExist(err) {
				return fmt.Errorf("stat tool-activity journal: %w", err)
			}
			created = true
		}
		f, err := privatefs.OpenFile(r.sessionDir, path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
		if err != nil {
			return fmt.Errorf("open tool-activity journal: %w", err)
		}
		r.journalHandle = f
		r.journalDirSyncPending = created
	}
	data, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal tool-activity record: %w", err)
	}
	if len(data)+1 >= recoveryMaxJournalLineSize {
		return fmt.Errorf("tool-activity record exceeds recovery size limit")
	}
	data = append(data, '\n')
	if n, err := r.journalHandle.Write(data); err != nil {
		return fmt.Errorf("append tool-activity record: %w", err)
	} else if n != len(data) {
		return fmt.Errorf("append tool-activity record: %w", io.ErrShortWrite)
	}
	if err := r.journalHandle.Sync(); err != nil {
		return fmt.Errorf("sync tool-activity record: %w", err)
	}
	if r.journalDirSyncPending {
		syncDir := r.syncJournalDir
		if syncDir == nil {
			syncDir = func() error { return privatefs.SyncDir(r.sessionDir) }
		}
		if err := syncDir(); err != nil {
			return fmt.Errorf("sync tool-activity directory: %w", err)
		}
		r.journalDirSyncPending = false
	}
	return nil
}

func (r *RecoveryManager) toolActivityPath() string {
	return filepath.Join(r.sessionDir, ToolActivityFilename)
}

// LoadMessages reads all messages from an agent's JSONL log file. If the file
// does not exist, it returns nil (no error). A truncated last record (from a
// crash mid-write) is silently skipped — all records before it are returned.
func (r *RecoveryManager) LoadMessages(agentID string) ([]message.Message, error) {
	path := r.messageLogPath(agentID)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var messages []message.Message
	if info, statErr := f.Stat(); statErr == nil {
		if count, ok := cachedMessageCount(path, info); ok {
			messages = make([]message.Message, 0, count)
		} else if info.Size() > messageCountSampleBytes {
			if estimate := estimateMessageCount(f, info.Size()); estimate > 0 {
				messages = make([]message.Message, 0, estimate)
			}
			// The probe consumed the leading block even when it could not
			// extrapolate (a single record can span it).
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
		}
	}
	reader := newMessageLogReader(f)
	droppedReplayRefs := 0
	for {
		var msg message.Message
		if err := reader.next(&msg); err != nil {
			if err != io.EOF {
				// A truncated tail (crash mid-write) or a malformed record:
				// keep the records before it.
				log.Debugf("unreadable JSONL record, stopping recovery here agent=%v err=%v", agentID, err)
			}
			break
		}
		// Binary parts stay unresolved: the message keeps ImagePath with Data
		// empty, and the payload is loaded lazily by the wire converter (via
		// the llm binary-part resolver) and the TUI renderer, which both read
		// the persisted file on demand. Eagerly reading every attachment on
		// restore made resume/session-switch latency and resident memory grow
		// with the total size of every image/PDF the session ever attached —
		// including parts a model filter would drop unused.
		//
		// Records written before data_bytes existed carry only the path, and
		// every byte/token estimate downstream reads the size from the part —
		// so a session restored from such a record would budget several MB of
		// attachments as zero. One stat per unsized part restores the estimate
		// without reading the payload.
		fillMissingBinaryPartSizes(msg.Parts)
		droppedReplayRefs += resolveReplayRefs(r.sessionDir, &msg)
		messages = append(messages, msg)
	}
	logDroppedReplayRefs(agentID, droppedReplayRefs)
	return messages, nil
}

// LoadMessagesStrict reads every committed record of an agent's JSONL log.
// Unlike LoadMessages, a malformed complete line is an error instead of the
// end of a readable prefix, and a missing log is an error. An undecodable
// unterminated last line ends the log like EOF: durable appends sync before
// reporting success, so a torn tail is never a record a caller was told is
// durable.
func (r *RecoveryManager) LoadMessagesStrict(agentID string) ([]message.Message, error) {
	path := r.messageLogPath(agentID)
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open message log %q: %w", path, err)
	}
	defer f.Close()

	var messages []message.Message
	reader := newMessageLogReader(f)
	droppedReplayRefs := 0
	for {
		var msg message.Message
		if err := reader.next(&msg); err != nil {
			if err == io.EOF || errors.Is(err, errTruncatedRecord) {
				logDroppedReplayRefs(agentID, droppedReplayRefs)
				return messages, nil
			}
			return nil, fmt.Errorf("read message log %q: %w", path, err)
		}
		fillMissingBinaryPartSizes(msg.Parts)
		droppedReplayRefs += resolveReplayRefs(r.sessionDir, &msg)
		messages = append(messages, msg)
	}
}

// fillMissingBinaryPartSizes stats the persisted file of every lazily loaded
// binary part whose recorded size is missing, so PayloadBytes reports the real
// payload for records written before the size was persisted. A stat failure
// leaves the part alone: the payload resolver reports the same missing file
// later with the context to explain it.
func fillMissingBinaryPartSizes(parts []message.ContentPart) {
	for i := range parts {
		p := &parts[i]
		if !p.IsBinary() || len(p.Data) > 0 || p.DataBytes > 0 || p.ImagePath == "" {
			continue
		}
		if info, err := os.Stat(p.ImagePath); err == nil && !info.IsDir() {
			p.DataBytes = info.Size()
		}
	}
}

// SaveSnapshot atomically writes a session snapshot to snapshot.json.
// It first writes to a temporary file, then renames it to the final path,
// ensuring the snapshot file is never in a partially-written state.
func (r *RecoveryManager) SaveSnapshot(snap *SessionSnapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	if snap == nil {
		return fmt.Errorf("snapshot is nil")
	}
	copy := *snap
	copy.Pause = snap.Pause.Clone()
	if copy.Pause != nil {
		if err := r.validateInputDeliveryCheckpointLocked(copy.Pause); err != nil {
			return err
		}
		for _, input := range copy.Pause.PendingInputs {
			if input.Stage != PendingInputStageQueued && input.Stage != PendingInputStageTranscriptStaged {
				return fmt.Errorf("invalid checkpoint input stage %q", input.Stage)
			}
		}
		pending, err := r.persistPendingInputsLocked(copy.Pause.PendingInputs, nil)
		if err != nil {
			return err
		}
		copy.Pause.PendingInputs = pending
	}
	data, err := jsonx.Marshal(&copy)
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	tmpPath := filepath.Join(r.sessionDir, fmt.Sprintf("snapshot.%d.json.tmp", time.Now().UnixNano()))
	defer os.Remove(tmpPath)
	write := r.snapshotWrite
	if write == nil {
		write = privatefs.WriteFileSynced
	}
	if err := write(r.sessionDir, tmpPath, data); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	rename := r.snapshotRename
	if rename == nil {
		rename = os.Rename
	}
	if err := rename(tmpPath, filepath.Join(r.sessionDir, "snapshot.json")); err != nil {
		return fmt.Errorf("rename snapshot: %w", err)
	}
	syncDir := r.snapshotSyncDir
	if syncDir == nil {
		syncDir = privatefs.SyncDir
	}
	if err := syncDir(r.sessionDir); err != nil {
		return fmt.Errorf("sync snapshot directory: %w", err)
	}
	return nil
}

// Recover loads the session snapshot from snapshot.json. Returns an error if
// the file does not exist or cannot be parsed.
func (r *RecoveryManager) Recover() (*SessionSnapshot, error) {
	data, err := os.ReadFile(filepath.Join(r.sessionDir, "snapshot.json"))
	if err != nil {
		return nil, err
	}

	var snap SessionSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// RewriteLog atomically replaces the JSONL file for agentID with the given
// messages. A retained pending checkpoint must keep its transcript identities
// and original input content until acknowledgement succeeds.
func (r *RecoveryManager) RewriteLog(agentID string, msgs []message.Message) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrClosed
	}
	r.mu.Unlock()
	var data bytes.Buffer
	for _, msg := range msgs {
		if msg.Kind == message.KindDirectoryInstructionProjection {
			return fmt.Errorf("request-only directory instruction projection cannot be persisted")
		}
		if err := message.ValidateDirectoryInstructions(msg); err != nil {
			return err
		}
		persisted, err := r.externalizeReplayPayloads(msg, false)
		if err != nil {
			return fmt.Errorf("rewrite log: externalize replay payloads: %w", err)
		}
		raw, err := jsonx.Marshal(persisted)
		if err != nil {
			return fmt.Errorf("rewrite log: marshal: %w", err)
		}
		data.Write(raw)
		data.WriteByte('\n')
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	if err := r.guardPendingInputRewriteLocked(agentID, msgs); err != nil {
		return err
	}
	if r.blob != nil {
		if err := r.blob.Sync(); err != nil {
			return fmt.Errorf("rewrite log: sync replay blob: %w", err)
		}
	}
	path := r.messageLogPath(agentID)
	tmpPath := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	defer os.Remove(tmpPath)
	if err := privatefs.WriteFileSynced(r.sessionDir, tmpPath, data.Bytes()); err != nil {
		return fmt.Errorf("rewrite log: write: %w", err)
	}
	if info, err := privatefs.Stat(r.sessionDir, path); err == nil {
		f, openErr := privatefs.OpenFile(r.sessionDir, tmpPath, os.O_RDWR)
		if openErr != nil {
			return fmt.Errorf("rewrite log: open metadata: %w", openErr)
		}
		modeErr := f.Chmod(info.Mode().Perm())
		syncErr := f.Sync()
		closeErr := f.Close()
		if err = errors.Join(modeErr, syncErr, closeErr); err != nil {
			return fmt.Errorf("rewrite log: preserve permissions: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("rewrite log: stat: %w", err)
	}
	if h, ok := r.handles[agentID]; ok {
		delete(r.handles, agentID)
		if err := h.file.Close(); err != nil {
			return fmt.Errorf("rewrite log: close: %w", err)
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rewrite log: rename: %w", err)
	}
	if err := privatefs.SyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("rewrite log: sync directory: %w", err)
	}
	return nil
}

// SessionInfo holds metadata for one session directory, for listing and
// display (e.g. session picker). LastModTime is the last observed activity
// time from main.jsonl or its cached usage summary; FirstUserMessage is a short
// preview of the first user message.
type SessionInfo struct {
	ID                                  string    // directory name (e.g. local wall-clock timestamp)
	Path                                string    // full path to session directory
	Title                               string    // user-defined title, when set
	MessageCount                        int       // total messages in main.jsonl
	LastModTime                         time.Time // last observed session activity
	FirstUserMessage                    string    // preview of first user message (truncated, newlines replaced)
	FirstUserMessageIsCompactionSummary bool      // true when FirstUserMessage is the synthetic compaction summary
	OriginalFirstUserMessage            string    // original first user message, preserved across compaction
	ForkedFrom                          string    // parent session ID when this session was created via fork
	Locked                              bool      // true when another live Chord process currently holds session.lock
	WorktreeName                        string    // chord-managed checkout the session last worked in; empty for the main checkout
}

// maxFirstUserMessagePreview is the max rune count for FirstUserMessage in SessionInfo.
const (
	maxFirstUserMessagePreview = 80
	recoveryMinReadBufferSize  = 4 * 1024
	recoveryMaxReadBufferSize  = 64 * 1024
	recoveryMaxJournalLineSize = 1 << 20
	// Message JSONL records have no enforced write-side size cap (only the
	// fail-closed output limit bounds them in practice), so the first-user
	// preview scan allows generously oversized lines; the scan buffer only
	// grows to the actual line length.
	recoveryMaxMessageLineScanSize = 64 << 20
)

// ListSessions scans the sessions directory and returns SessionInfo for each
// session that has a non-empty main.jsonl. Results are sorted by last observed
// activity (newest first). The main transcript mtime is the cheap baseline;
// an existing cached usage summary can move a session later when activity did
// not append to main.jsonl. excludeDir is the full path of a session directory
// to omit (e.g. current session); pass "" to include all.
func ListSessions(sessionsDir string, excludeDir string) ([]SessionInfo, error) {
	return listSessions(sessionsDir, excludeDir, true)
}

// ListSessionActivity lists identities, activity times and ownership without
// loading message previews or display metadata.
func ListSessionActivity(sessionsDir string, excludeDir string) ([]SessionInfo, error) {
	return listSessions(sessionsDir, excludeDir, false)
}

func listSessions(sessionsDir string, excludeDir string, display bool) ([]SessionInfo, error) {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var list []SessionInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// Deletion tombstones are logically deleted; no picker or listing may
		// offer them.
		if IsDeletingSessionDirName(entry.Name()) {
			continue
		}
		sessionPath := filepath.Join(sessionsDir, entry.Name())
		if excludeDir != "" && sessionPath == excludeDir {
			continue
		}
		mainPath := filepath.Join(sessionPath, identity.MainSessionLogFilename)
		info, err := os.Stat(mainPath)
		if err != nil || info.Size() == 0 {
			if queueInfo, queueErr := os.Stat(filepath.Join(sessionPath, "input-delivery.json")); queueErr != nil || queueInfo.Size() == 0 {
				continue
			}
		}
		lastModTime, ok := sessionActivityTime(sessionPath)
		if !ok {
			continue
		}
		locked, err := sessionDirLockedByLiveOwner(sessionPath)
		if err != nil {
			return nil, fmt.Errorf("check session lock for %s: %w", entry.Name(), err)
		}
		item := SessionInfo{ID: entry.Name(), Path: sessionPath, LastModTime: lastModTime, Locked: locked, MessageCount: UnknownMessageCount}
		if display {
			firstUser, firstUserIsCompactionSummary, originalFirstUser, _ := cachedSessionPreview(sessionPath)
			if originalFirstUser == "" && !firstUserIsCompactionSummary {
				originalFirstUser = firstUser
			}
			messageCount := UnknownMessageCount
			if info == nil {
				messageCount = 0
			} else if count, ok := cachedMessageCount(mainPath, info); ok {
				messageCount = count
			}

			item.FirstUserMessage = firstUser
			item.FirstUserMessageIsCompactionSummary = firstUserIsCompactionSummary
			item.OriginalFirstUserMessage = originalFirstUser
			item.MessageCount = messageCount
			if meta, err := LoadSessionMeta(sessionPath); err != nil {
				return nil, fmt.Errorf("load session meta for %s: %w", entry.Name(), err)
			} else if meta != nil {
				item.ForkedFrom = meta.ForkedFrom
				item.Title = meta.Title
				item.WorktreeName = meta.WorktreeName
			}
		}
		list = append(list, item)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if !list[i].LastModTime.Equal(list[j].LastModTime) {
			return list[i].LastModTime.After(list[j].LastModTime)
		}
		return list[i].ID > list[j].ID
	})
	return list, nil
}

// UnknownMessageCount marks SessionInfo.MessageCount as not yet computed.
// Session pickers can render this as a placeholder and fill exact counts in a
// background pass without blocking the initial list on reading every log file.
const UnknownMessageCount = -1

func cachedSessionPreview(sessionPath string) (firstUser string, firstUserIsCompactionSummary bool, originalFirstUser string, lastUpdatedAt time.Time) {
	metadata, err := analytics.LoadCachedSessionUsageMetadata(sessionPath)
	if err != nil {
		return "", false, "", time.Time{}
	}
	return metadata.FirstUserMessage, metadata.FirstUserMessageIsCompactionSummary, metadata.OriginalFirstUserMessage, metadata.LastUpdatedAt
}

// messageCountCache memoizes per-log newline counts keyed by the file's
// (size, mtime) identity, so reopening the session picker does not re-read
// every session's main.jsonl in full. Successful session deletion evicts the
// corresponding entry.
var messageCountCache sync.Map // mainPath string -> messageCountEntry

type messageCountEntry struct {
	size    int64
	modTime time.Time
	count   int
}

// messageCountSampleBytes bounds the probe that estimates the record count when
// the exact count is not cached. Restore then allocates the message slice once
// instead of regrowing it through copies of the 768-byte message struct. Early
// records run shorter than later tool output, so the extrapolation overshoots;
// the cap bounds that waste to about 12 MiB, and larger sessions keep growing
// through append.
const (
	messageCountSampleBytes = 64 * 1024
	maxEstimatedMessages    = 16 * 1024
)

// estimateMessageCount extrapolates the record count from the newline ratio in
// one leading block. The caller owns the file position and must rewind before
// decoding. Zero means "no useful estimate".
func estimateMessageCount(f *os.File, size int64) int {
	if size <= messageCountSampleBytes {
		return 0
	}
	buf := make([]byte, messageCountSampleBytes)
	n, _ := io.ReadFull(f, buf)
	if n <= 0 {
		return 0
	}
	lines := bytes.Count(buf[:n], []byte{'\n'})
	if lines == 0 {
		return 0
	}
	estimate := int(size*int64(lines)/int64(n)) + 1
	return min(estimate, maxEstimatedMessages)
}

func cachedMessageCount(mainPath string, info os.FileInfo) (int, bool) {
	if cached, ok := messageCountCache.Load(mainPath); ok {
		entry := cached.(messageCountEntry)
		if entry.size == info.Size() && entry.modTime.Equal(info.ModTime()) {
			return entry.count, true
		}
	}
	return 0, false
}

func countMessages(mainPath string, info os.FileInfo) int {
	if count, ok := cachedMessageCount(mainPath, info); ok {
		return count
	}

	f, err := os.Open(mainPath)
	if err != nil {
		return 0
	}
	defer f.Close()

	// Each message is persisted by PersistMessage as a single JSON line
	// terminated by '\n' (in-string newlines are escaped by json.Marshal), so
	// counting newline bytes yields the message count without decoding every
	// record — important when the picker lists hundreds of sessions.
	buf := make([]byte, 64*1024)
	count := 0
	for {
		n, err := f.Read(buf)
		count += bytes.Count(buf[:n], []byte{'\n'})
		if err != nil {
			break
		}
	}
	messageCountCache.Store(mainPath, messageCountEntry{size: info.Size(), modTime: info.ModTime(), count: count})
	return count
}

// CountSessionMessages returns the exact number of messages in a session's
// main log. It is separated from ListSessions so callers can fill this heavier
// display field after showing the initial session list.
func CountSessionMessages(sessionPath string) (int, error) {
	mainPath := filepath.Join(sessionPath, identity.MainSessionLogFilename)
	info, err := os.Stat(mainPath)
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 {
		return 0, nil
	}
	return countMessages(mainPath, info), nil
}

// firstUserMessageFromFile reads main.jsonl and returns a preview of the first
// user message (truncated, newlines replaced with space). Returns empty string
// on error or if no user message exists.
func firstUserMessageFromFile(mainPath string) (string, error) {
	f, err := os.Open(mainPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, recoveryMaxReadBufferSize), recoveryMaxMessageLineScanSize)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg message.Message
		// Skip malformed records (e.g. a crash-truncated tail) but keep
		// scanning: per-line Unmarshal always makes progress, unlike a shared
		// json.Decoder whose sticky error state would spin forever.
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		// Synthetic user-role messages must not become the session's original
		// user prompt when restoring metadata after compaction.
		if !message.IsUserAuthored(msg) {
			continue
		}
		s := message.UserPromptPlainText(msg)
		s = strings.ReplaceAll(s, "\r\n", " ")
		s = strings.ReplaceAll(s, "\n", " ")
		s = strings.ReplaceAll(s, "\r", " ")
		s = strings.TrimSpace(s)
		if utf8.RuneCountInString(s) > maxFirstUserMessagePreview {
			s = string([]rune(s)[:maxFirstUserMessagePreview]) + "…"
		}
		return s, nil
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan message log: %w", err)
	}
	return "", nil
}

// FirstUserMessageFromFile returns the first user message preview from main.jsonl.
func FirstUserMessageFromFile(mainPath string) (string, error) {
	return firstUserMessageFromFile(mainPath)
}

// sessionActivityTime reports the last observed activity for one session
// directory, and whether the session has a non-empty transcript at all.
//
// The main transcript's modification time is the baseline. usage-summary.json
// is written (tmp file + rename) strictly after the event it records, so its
// own modification time is an equally valid and slightly fresher signal — the
// file does not need to be read or parsed to order sessions. This is the single
// definition of "last active" shared by the session list and by --continue, so
// the picker's first row and --continue always agree.
func sessionActivityTime(sessionPath string) (time.Time, bool) {
	mainInfo, _ := os.Stat(filepath.Join(sessionPath, identity.MainSessionLogFilename))
	queueInfo, _ := os.Stat(filepath.Join(sessionPath, InputDeliveryFile))
	summaryInfo, _ := os.Stat(filepath.Join(sessionPath, analytics.SessionUsageSummaryFileName))
	return sessionActivityFromFiles(mainInfo, queueInfo, summaryInfo)
}

// RecentSessionCandidates returns the paths of every session with a non-empty
// main.jsonl, ordered by last observed activity, newest first. Equal timestamps
// break on descending directory name, matching ListSessions.
//
// excludeDir is the path of a session directory to skip (typically the current
// session). Pass "" to not exclude any directory.
//
// Ownership is deliberately not probed here: a caller that intends to open a
// session should try to acquire its lock and fall through to the next candidate,
// which is race-free where a separate "is it locked" check is not.
func RecentSessionCandidates(sessionsDir string, excludeDir string) []string {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return nil
	}
	type candidate struct {
		path     string
		id       string
		lastSeen time.Time
	}
	candidates := make([]candidate, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// Deletion tombstones are logically deleted; --continue must never
		// auto-select one.
		if IsDeletingSessionDirName(entry.Name()) {
			continue
		}
		sessionPath := filepath.Join(sessionsDir, entry.Name())
		if excludeDir != "" && sessionPath == excludeDir {
			continue
		}
		lastActive, ok := sessionActivityTime(sessionPath)
		if !ok {
			continue
		}
		candidates = append(candidates, candidate{path: sessionPath, id: entry.Name(), lastSeen: lastActive})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].lastSeen.Equal(candidates[j].lastSeen) {
			return candidates[i].lastSeen.After(candidates[j].lastSeen)
		}
		return candidates[i].id > candidates[j].id
	})
	paths := make([]string, 0, len(candidates))
	for _, c := range candidates {
		paths = append(paths, c.path)
	}
	return paths
}

// MessageLogPath returns the JSONL transcript path for the given agent.
func (r *RecoveryManager) MessageLogPath(agentID string) string {
	return r.messageLogPath(agentID)
}

// messageLogPath returns the JSONL file path for the given agent.
// "main" maps to {sessionDir}/main.jsonl; all other agents map to
// {sessionDir}/agents/{agentID}.jsonl.
func (r *RecoveryManager) messageLogPath(agentID string) string {
	if agentID == identity.MainAgentID {
		return filepath.Join(r.sessionDir, identity.MainSessionLogFilename)
	}
	return filepath.Join(r.sessionDir, "agents", agentID+".jsonl")
}

// ListSubAgentIDs scans the {sessionDir}/agents/ directory and returns all
// SubAgent instance IDs that have JSONL files. The IDs are derived from the
// file names (e.g. "builder-1.jsonl" → "builder-1").
func (r *RecoveryManager) ListSubAgentIDs() []string {
	ids, _ := r.ListSubAgentIDsChecked()
	return ids
}

// ListSubAgentIDsChecked scans the {sessionDir}/agents/ directory and returns
// every SubAgent instance ID with a JSONL log, distinguishing an empty or
// missing directory from an incomplete enumeration.
func (r *RecoveryManager) ListSubAgentIDsChecked() ([]string, error) {
	agentsDir := filepath.Join(r.sessionDir, "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list subagent message logs: %w", err)
	}
	var ids []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(name, ".jsonl")
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
