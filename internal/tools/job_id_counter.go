package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/privatefs"
)

const jobIDCounterFileName = "job-id-sequence"

var (
	jobIDCounterLocks          sync.Map
	jobIDCounterMigrationMu    sync.Mutex
	jobIDCounterMigrationError = make(map[string]jobIDCounterMigrationFailure)
	sessionlessJobID           uint64
)

type jobIDCounterMigrationFailure struct {
	floor uint64
	err   error
}

func allocateJobID(ctx context.Context, sessionDir string) (string, error) {
	sessionDir = strings.TrimSpace(sessionDir)
	unlock, err := acquireSessionCounter(ctx, sessionDir)
	if err != nil {
		return "", err
	}
	defer unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if sessionDir == "" {
		if sessionlessJobID == ^uint64(0) {
			return "", fmt.Errorf("job id counter is exhausted")
		}
		sessionlessJobID++
		return strconv.FormatUint(sessionlessJobID, 10), nil
	}
	if err := ensureJobIDCounterReadyForAllocationLocked(ctx, sessionDir); err != nil {
		return "", err
	}
	return nextPersistentJobIDLocked(ctx, sessionDir)
}

// EnsureJobIDCounterAtLeast advances a session's persistent job ID sequence
// without allocating the ID at the floor.
func EnsureJobIDCounterAtLeast(ctx context.Context, sessionDir string, floor uint64) error {
	_, err := ensureJobIDCounterAtLeast(ctx, sessionDir, floor, privatefs.SyncDir)
	return err
}

// JobIDCounterHighWater returns the highest trusted sequence value persisted
// for a session, migrating legacy structured records when necessary.
func JobIDCounterHighWater(ctx context.Context, sessionDir string) (uint64, error) {
	return ensureJobIDCounterAtLeast(ctx, sessionDir, 0, privatefs.SyncDir)
}

func ensureJobIDCounterAtLeast(ctx context.Context, sessionDir string, floor uint64, syncDir func(string) error) (uint64, error) {
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return 0, fmt.Errorf("session job id counter has no session directory")
	}
	if err := ctx.Err(); err != nil {
		recordJobIDCounterMigrationFailure(sessionDir, floor, err)
		return 0, err
	}
	unlock, err := acquireSessionCounter(ctx, sessionDir)
	if err != nil {
		recordJobIDCounterMigrationFailure(sessionDir, floor, err)
		return 0, err
	}
	defer unlock()

	forceLegacyScan := false
	if previous, ok := loadJobIDCounterMigrationFailure(sessionDir); ok {
		if previous.floor > floor {
			floor = previous.floor
		}
		forceLegacyScan = true
	}
	current, err := ensureJobIDCounterAtLeastLocked(ctx, sessionDir, floor, forceLegacyScan, syncDir)
	if err != nil {
		recordJobIDCounterMigrationFailure(sessionDir, floor, err)
		return 0, err
	}
	clearJobIDCounterMigrationFailure(sessionDir)
	return current, nil
}

func ensureJobIDCounterAtLeastLocked(ctx context.Context, sessionDir string, floor uint64, forceLegacyScan bool, syncDir func(string) error) (uint64, error) {
	counterPath := filepath.Join(sessionDir, jobIDCounterFileName)
	data, err := readSessionCounterFile(sessionDir, counterPath)
	counterMissing := errors.Is(err, os.ErrNotExist)
	var current uint64
	switch {
	case counterMissing:
	case err != nil:
		return 0, fmt.Errorf("read session job id counter: %w", err)
	default:
		current, err = parseJobIDCounter(data)
		if err != nil {
			return 0, fmt.Errorf("read session job id counter: %w", err)
		}
	}
	stored := current
	if counterMissing || forceLegacyScan {
		legacyFloor, err := legacyJobIDCounter(ctx, sessionDir)
		if err != nil {
			return 0, fmt.Errorf("read session job id counter: %w", err)
		}
		if legacyFloor > current {
			current = legacyFloor
		}
	}
	if current < floor {
		current = floor
	}
	if current == 0 {
		return current, nil
	}
	if !counterMissing && current == stored {
		if forceLegacyScan {
			// A previous migration may have replaced the counter before its directory sync failed.
			if err := syncDir(sessionDir); err != nil {
				return 0, fmt.Errorf("sync session job id counter directory: %w", err)
			}
		}
		return current, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := privatefs.WriteFileAtomic(sessionDir, counterPath, []byte(strconv.FormatUint(current, 10)+"\n")); err != nil {
		return 0, fmt.Errorf("write session job id counter: %w", err)
	}
	if err := syncDir(sessionDir); err != nil {
		return 0, fmt.Errorf("sync session job id counter directory: %w", err)
	}
	return current, nil
}

func ensureJobIDCounterReadyForAllocationLocked(ctx context.Context, sessionDir string) error {
	floor := uint64(0)
	forceLegacyScan := false
	previous, blocked := loadJobIDCounterMigrationFailure(sessionDir)
	if blocked {
		floor = previous.floor
		forceLegacyScan = true
	}
	if _, err := ensureJobIDCounterAtLeastLocked(ctx, sessionDir, floor, forceLegacyScan, privatefs.SyncDir); err != nil {
		recordJobIDCounterMigrationFailure(sessionDir, floor, err)
		return fmt.Errorf("migrate session job id sequence before allocation: %w", err)
	}
	if blocked {
		recordJobIDCounterMigrationFailure(sessionDir, floor, previous.err)
		return fmt.Errorf("session job id sequence is blocked until a clean session restore confirms migration: %w", previous.err)
	}
	return nil
}

func loadJobIDCounterMigrationFailure(sessionDir string) (jobIDCounterMigrationFailure, bool) {
	jobIDCounterMigrationMu.Lock()
	defer jobIDCounterMigrationMu.Unlock()
	failure, ok := jobIDCounterMigrationError[sessionDir]
	return failure, ok
}

func recordJobIDCounterMigrationFailure(sessionDir string, floor uint64, err error) {
	if sessionDir == "" {
		return
	}
	jobIDCounterMigrationMu.Lock()
	defer jobIDCounterMigrationMu.Unlock()
	if previous, ok := jobIDCounterMigrationError[sessionDir]; ok && previous.floor > floor {
		floor = previous.floor
	}
	jobIDCounterMigrationError[sessionDir] = jobIDCounterMigrationFailure{floor: floor, err: err}
}

func clearJobIDCounterMigrationFailure(sessionDir string) {
	jobIDCounterMigrationMu.Lock()
	delete(jobIDCounterMigrationError, sessionDir)
	jobIDCounterMigrationMu.Unlock()
}

func nextPersistentJobIDLocked(ctx context.Context, sessionDir string) (id string, err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	counterPath := filepath.Join(sessionDir, jobIDCounterFileName)
	data, err := readSessionCounterFile(sessionDir, counterPath)
	var current uint64
	switch {
	case errors.Is(err, os.ErrNotExist):
		current, err = legacyJobIDCounter(ctx, sessionDir)
		if err != nil {
			return "", fmt.Errorf("read legacy session job ids: %w", err)
		}
	case err != nil:
		return "", fmt.Errorf("read session job id counter: %w", err)
	default:
		current, err = parseJobIDCounter(data)
		if err != nil {
			return "", fmt.Errorf("read session job id counter: %w", err)
		}
	}
	if current == ^uint64(0) {
		return "", fmt.Errorf("job id counter is exhausted")
	}
	id = strconv.FormatUint(current+1, 10)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if writeErr := privatefs.WriteFileAtomic(sessionDir, counterPath, []byte(id+"\n")); writeErr != nil {
		return "", fmt.Errorf("write session job id counter: %w", writeErr)
	}
	if syncErr := privatefs.SyncDir(sessionDir); syncErr != nil {
		return "", fmt.Errorf("sync session job id counter directory: %w", syncErr)
	}
	return id, nil
}

func acquireSessionCounter(ctx context.Context, sessionDir string) (func(), error) {
	value, _ := jobIDCounterLocks.LoadOrStore(sessionDir, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-lock
			return nil, err
		}
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func legacyJobIDCounter(ctx context.Context, sessionDir string) (uint64, error) {
	var highest uint64
	for _, root := range []string{sessionJobLogsDir(sessionDir), jobResultOutboxRoot(sessionDir)} {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read legacy session job ids: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if root == sessionJobLogsDir(sessionDir) {
				name = strings.TrimSuffix(name, ".log.1")
				name = strings.TrimSuffix(name, ".log")
				name, _, _ = strings.Cut(name, "-")
			} else {
				name = strings.TrimSuffix(name, filepath.Ext(name))
			}
			if value, err := strconv.ParseUint(name, 10, 64); err == nil && value > highest {
				highest = value
			}
		}
	}
	subagentsDir := filepath.Join(sessionDir, "subagents")
	if err := scanLegacyTaskIDs(filepath.Join(subagentsDir, "tasks.json"), false, &highest); err != nil {
		return 0, err
	}
	for _, path := range []string{
		filepath.Join(subagentsDir, "mailbox.jsonl"),
		filepath.Join(subagentsDir, "tasks.archive.jsonl"),
	} {
		if err := scanLegacyTaskIDs(path, true, &highest); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return highest, nil
}

func scanLegacyTaskIDs(path string, jsonLines bool, highest *uint64) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open legacy session job records: %w", err)
	}
	defer f.Close()
	type taskRecord struct {
		PendingJobIDs []string `json:"pending_job_ids"`
	}
	type record struct {
		MessageID string      `json:"message_id"`
		Task      *taskRecord `json:"task"`
	}
	observe := func(id string) {
		if value, err := strconv.ParseUint(id, 10, 64); err == nil && value > *highest {
			*highest = value
		}
	}
	if jsonLines {
		dec := json.NewDecoder(f)
		for {
			var item record
			if err := dec.Decode(&item); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return fmt.Errorf("decode legacy session job records: %w", err)
			}
			if id, ok := strings.CutPrefix(item.MessageID, JobResultMessageIDPrefix); ok {
				observe(id)
			}
			if item.Task != nil {
				for _, id := range item.Task.PendingJobIDs {
					observe(id)
				}
			}
		}
	}
	dec := json.NewDecoder(f)
	var records []taskRecord
	if err := dec.Decode(&records); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("decode legacy session task records: empty tasks.json")
		}
		return fmt.Errorf("decode legacy session task records: %w", err)
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("decode legacy session task records: trailing JSON value")
		}
		return fmt.Errorf("decode legacy session task records: %w", err)
	}
	for _, item := range records {
		for _, id := range item.PendingJobIDs {
			observe(id)
		}
	}
	return nil
}

func parseJobIDCounter(data []byte) (uint64, error) {
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse job id counter %q: %w", data, err)
	}
	if value == 0 {
		return 0, fmt.Errorf("parse job id counter: value must be positive")
	}
	return value, nil
}

func readSessionCounterFile(root, path string) ([]byte, error) {
	f, err := privatefs.OpenFile(root, path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(f)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	return data, nil
}
