package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/privatefs"
)

// JobResultMessageIDPrefix names the durable mailbox row a job result owns.
// MessageID is derived from the job ID so a replay from the outbox and a live
// delivery of the same result dedupe to one row.
const JobResultMessageIDPrefix = "job-result-"

const jobResultOutboxDirName = "job-results"

// JobResultOutboxKey is the identity of one detached job result. JobID comes
// from the persistent sequence shared by processes using the same config
// directory, so the key stays stable across restarts.
type JobResultOutboxKey struct {
	SessionDir string `json:"session_dir"`
	TaskID     string `json:"task_id,omitempty"`
	Attempt    uint64 `json:"attempt,omitempty"`
	JobID      string `json:"job_id"`
}

// JobResultOutboxEntry is one detached job's durable terminal result. It is the
// canonical background_result source: the completion event is only sent after
// this entry is durable, and restore enumerates the entries independently of
// the in-memory job registry.
type JobResultOutboxEntry struct {
	Key         JobResultOutboxKey `json:"key"`
	Payload     JobFinishedPayload `json:"payload"`
	MessageID   string             `json:"message_id"`
	CommittedAt time.Time          `json:"committed_at"`
}

// JobResultOutboxConflictError reports a durable outbox row that already exists
// for the same key with a different payload. The row is never overwritten:
// conflicting evidence stays in place and the caller keeps the result pending.
type JobResultOutboxConflictError struct {
	JobID string
	Path  string
}

func (e *JobResultOutboxConflictError) Error() string {
	return fmt.Sprintf("job result outbox conflict job_id=%s path=%s", e.JobID, e.Path)
}

// JobResultOutboxCorruptionError reports an unreadable outbox entry. Other
// valid entries are still returned by LoadJobResultOutbox.
type JobResultOutboxCorruptionError struct {
	Path string
	Err  error
}

func (e *JobResultOutboxCorruptionError) Error() string {
	return fmt.Sprintf("job result outbox entry is corrupt path=%s: %v", e.Path, e.Err)
}

func (e *JobResultOutboxCorruptionError) Unwrap() error { return e.Err }

// JobResultMessageID is the stable mailbox id of a job result.
func JobResultMessageID(jobID string) string {
	return JobResultMessageIDPrefix + strings.TrimSpace(jobID)
}

func jobResultOutboxRoot(sessionDir string) string {
	return filepath.Join(sessionDir, "subagents", jobResultOutboxDirName)
}

func jobResultOutboxPath(sessionDir, jobID string) (string, error) {
	sessionDir = strings.TrimSpace(sessionDir)
	jobID = strings.TrimSpace(jobID)
	if sessionDir == "" {
		return "", fmt.Errorf("job result outbox has no session directory")
	}
	if jobID == "" {
		return "", fmt.Errorf("job result outbox has no job id")
	}
	if jobID == "." || jobID == ".." || strings.ContainsAny(jobID, `/\`) {
		return "", fmt.Errorf("job result outbox id %q is not a file name", jobID)
	}
	return filepath.Join(jobResultOutboxRoot(sessionDir), jobID+".json"), nil
}

// WriteJobResultOutbox durably records payload before any completion event is
// sent. A same-key row with identical content is idempotent success; a
// same-key row with different content fails closed and is left untouched.
func WriteJobResultOutbox(payload *JobFinishedPayload) (JobResultOutboxEntry, error) {
	if payload == nil {
		return JobResultOutboxEntry{}, fmt.Errorf("job result outbox payload is nil")
	}
	key := JobResultOutboxKey{
		SessionDir: strings.TrimSpace(payload.SessionDir),
		TaskID:     strings.TrimSpace(payload.TaskID),
		Attempt:    payload.TaskAttempt,
		JobID:      strings.TrimSpace(payload.EffectiveID()),
	}
	path, err := jobResultOutboxPath(key.SessionDir, key.JobID)
	if err != nil {
		return JobResultOutboxEntry{}, err
	}
	entry := JobResultOutboxEntry{
		Key:         key,
		Payload:     *payload,
		MessageID:   JobResultMessageID(key.JobID),
		CommittedAt: time.Now(),
	}
	data, err := jsonx.Marshal(entry)
	if err != nil {
		return JobResultOutboxEntry{}, fmt.Errorf("encode job result outbox: %w", err)
	}
	existing, readErr := readJobResultOutboxFile(key.SessionDir, path)
	switch {
	case readErr == nil:
		if existing.Key == entry.Key && jobFinishedPayloadsEqual(existing.Payload, entry.Payload) {
			return existing, nil
		}
		return JobResultOutboxEntry{}, &JobResultOutboxConflictError{JobID: key.JobID, Path: path}
	case !os.IsNotExist(readErr):
		return JobResultOutboxEntry{}, readErr
	}
	if err := privatefs.WriteFileAtomic(key.SessionDir, path, data); err != nil {
		return JobResultOutboxEntry{}, fmt.Errorf("write job result outbox: %w", err)
	}
	if err := privatefs.SyncDir(filepath.Dir(path)); err != nil {
		return JobResultOutboxEntry{}, fmt.Errorf("sync job result outbox directory: %w", err)
	}
	return entry, nil
}

func readJobResultOutboxFile(sessionDir, path string) (JobResultOutboxEntry, error) {
	f, err := privatefs.OpenFile(sessionDir, path, os.O_RDONLY)
	if err != nil {
		return JobResultOutboxEntry{}, err
	}
	data, readErr := io.ReadAll(f)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return JobResultOutboxEntry{}, errors.Join(readErr, closeErr)
	}
	var entry JobResultOutboxEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return JobResultOutboxEntry{}, &JobResultOutboxCorruptionError{Path: path, Err: err}
	}
	return entry, nil
}

// LoadJobResultOutbox returns the durable detached-job results of a session.
// Corrupt entries are skipped and reported through the returned error; valid
// entries are always returned so one bad file cannot hide the rest.
func LoadJobResultOutbox(sessionDir string) ([]JobResultOutboxEntry, error) {
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return nil, nil
	}
	root := jobResultOutboxRoot(sessionDir)
	dir, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read job result outbox: %w", err)
	}
	entries := make([]JobResultOutboxEntry, 0, len(dir))
	var errs []error
	seen := make(map[JobResultOutboxKey]JobResultOutboxEntry, len(dir))
	for _, file := range dir {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(root, file.Name())
		entry, readErr := readJobResultOutboxFile(sessionDir, path)
		if readErr != nil {
			errs = append(errs, readErr)
			continue
		}
		jobID := strings.TrimSuffix(file.Name(), ".json")
		if entry.Key.JobID != jobID || entry.Key.SessionDir != sessionDir || entry.MessageID != JobResultMessageID(jobID) {
			errs = append(errs, &JobResultOutboxCorruptionError{
				Path: path,
				Err:  fmt.Errorf("outbox key does not match file name"),
			})
			continue
		}
		if previous, ok := seen[entry.Key]; ok {
			if !jobFinishedPayloadsEqual(previous.Payload, entry.Payload) {
				errs = append(errs, &JobResultOutboxConflictError{JobID: jobID, Path: path})
			}
			continue
		}
		seen[entry.Key] = entry
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].CommittedAt.Equal(entries[j].CommittedAt) {
			return entries[i].Key.JobID < entries[j].Key.JobID
		}
		return entries[i].CommittedAt.Before(entries[j].CommittedAt)
	})
	return entries, errors.Join(errs...)
}

// JobResultOutboxExists reports whether a durable result row already exists
// for one job. It lets the waiting-job reconciler keep a terminal job pending
// until its result is either delivered or restored, instead of waking on the
// job registry's active set alone.
func JobResultOutboxExists(sessionDir, jobID string) bool {
	path, err := jobResultOutboxPath(sessionDir, jobID)
	if err != nil {
		return false
	}
	if _, err := privatefs.Stat(sessionDir, path); err != nil {
		return false
	}
	return true
}

// MarkJobResultConsumed removes an outbox entry after the mailbox row it backs
// was durably consumed (the recipient transcript already contains the result).
// Callers must not remove it on Claim/Ack alone: the row is the durable
// evidence a crash before that boundary needs.
func MarkJobResultConsumed(sessionDir, jobID string) error {
	path, err := jobResultOutboxPath(sessionDir, jobID)
	if err != nil {
		return err
	}
	if _, err := privatefs.Stat(sessionDir, path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat job result outbox: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove job result outbox: %w", err)
	}
	if err := privatefs.SyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync job result outbox directory: %w", err)
	}
	return nil
}

func jobFinishedPayloadsEqual(a, b JobFinishedPayload) bool {
	return a.BackgroundID == b.BackgroundID &&
		a.AgentID == b.AgentID &&
		a.TaskID == b.TaskID &&
		a.TaskAttempt == b.TaskAttempt &&
		a.SessionDir == b.SessionDir &&
		a.Status == b.Status &&
		a.Message == b.Message &&
		a.UserStopped == b.UserStopped &&
		a.RetainForOwner == b.RetainForOwner &&
		a.ParentCancelled == b.ParentCancelled
}
