package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/privatefs"
)

const jobIDCounterFileName = "job-id-sequence"

func allocateJobID(ctx context.Context) (string, error) {
	configDir, err := config.ConfigHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve config directory: %w", err)
	}
	return nextPersistentJobID(ctx, configDir)
}

func nextPersistentJobID(ctx context.Context, configDir string) (id string, err error) {
	counterPath := filepath.Join(configDir, jobIDCounterFileName)
	lock, err := config.LockConfigMutationContext(ctx, counterPath)
	if err != nil {
		return "", fmt.Errorf("lock job id counter: %w", err)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			id = ""
			err = errors.Join(err, fmt.Errorf("close job id counter lock: %w", closeErr))
		}
	}()

	current, err := readJobIDCounter(configDir, counterPath)
	if err != nil {
		return "", err
	}
	if current == ^uint64(0) {
		return "", fmt.Errorf("job id counter is exhausted")
	}
	id = strconv.FormatUint(current+1, 10)
	if writeErr := privatefs.WriteFileAtomic(configDir, counterPath, []byte(id+"\n")); writeErr != nil {
		return "", fmt.Errorf("write job id counter: %w", writeErr)
	}
	if syncErr := privatefs.SyncDir(configDir); syncErr != nil {
		return "", fmt.Errorf("sync job id counter directory: %w", syncErr)
	}
	return id, nil
}

func readJobIDCounter(root, path string) (uint64, error) {
	data, err := readJobIDCounterFile(root, path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read job id counter: %w", err)
	}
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
