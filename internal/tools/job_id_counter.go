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
	jobIDCounterLocks sync.Map
	sessionlessJobID  uint64
)

func allocateJobID(ctx context.Context, sessionDir string) (string, error) {
	unlock, err := acquireJobIDCounter(ctx, sessionDir)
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
	return nextPersistentJobIDLocked(ctx, sessionDir)
}

func nextPersistentJobID(ctx context.Context, sessionDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	unlock, err := acquireJobIDCounter(ctx, sessionDir)
	if err != nil {
		return "", err
	}
	defer unlock()
	return nextPersistentJobIDLocked(ctx, sessionDir)
}

// EnsureJobIDCounterAtLeast advances a session's persistent job ID sequence
// without allocating the ID at the floor.
func EnsureJobIDCounterAtLeast(ctx context.Context, sessionDir string, floor uint64) error {
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return fmt.Errorf("session job id counter has no session directory")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if floor == 0 {
		return nil
	}
	unlock, err := acquireJobIDCounter(ctx, sessionDir)
	if err != nil {
		return err
	}
	defer unlock()

	counterPath := filepath.Join(sessionDir, jobIDCounterFileName)
	data, err := readJobIDCounterFile(sessionDir, counterPath)
	counterMissing := errors.Is(err, os.ErrNotExist)
	var current uint64
	switch {
	case counterMissing:
		current, err = legacyJobIDCounter(ctx, sessionDir)
		if err != nil {
			return fmt.Errorf("read session job id counter: %w", err)
		}
	case err != nil:
		return fmt.Errorf("read session job id counter: %w", err)
	default:
		current, err = parseJobIDCounter(data)
		if err != nil {
			return fmt.Errorf("read session job id counter: %w", err)
		}
	}
	if current < floor {
		current = floor
	} else if !counterMissing {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := privatefs.WriteFileAtomic(sessionDir, counterPath, []byte(strconv.FormatUint(current, 10)+"\n")); err != nil {
		return fmt.Errorf("write session job id counter: %w", err)
	}
	if err := privatefs.SyncDir(sessionDir); err != nil {
		return fmt.Errorf("sync session job id counter directory: %w", err)
	}
	return nil
}

func nextPersistentJobIDLocked(ctx context.Context, sessionDir string) (id string, err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	counterPath := filepath.Join(sessionDir, jobIDCounterFileName)
	data, err := readJobIDCounterFile(sessionDir, counterPath)
	var current uint64
	switch {
	case errors.Is(err, os.ErrNotExist):
		current, err = legacyJobIDCounter(ctx, sessionDir)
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

func acquireJobIDCounter(ctx context.Context, sessionDir string) (func(), error) {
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
	var records []taskRecord
	if err := json.NewDecoder(f).Decode(&records); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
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

func readJobIDCounterFile(root, path string) ([]byte, error) {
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
