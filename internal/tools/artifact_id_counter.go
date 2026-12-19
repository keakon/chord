package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/keakon/chord/internal/privatefs"
)

// artifactIDCounterFileName holds the highest artifact id issued in a session.
// It lives beside the transcript rather than under artifacts/, so clearing
// stored artifacts never lets an id be issued twice.
const artifactIDCounterFileName = "artifact-id-sequence"

// AllocateArtifactID returns the next session-unique artifact id. The counter
// is persisted before the id is returned: an id a session has already cited is
// never issued again, across restarts as well as concurrent workers.
func AllocateArtifactID(ctx context.Context, sessionDir string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return "", fmt.Errorf("session directory is unavailable")
	}
	unlock, err := acquireSessionCounter(ctx, sessionDir)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	current, err := readArtifactIDCounter(sessionDir)
	if err != nil {
		return "", err
	}
	if current == ^uint64(0) {
		return "", fmt.Errorf("artifact id counter is exhausted")
	}
	next := current + 1
	if err := writeArtifactIDCounter(sessionDir, next); err != nil {
		return "", err
	}
	return strconv.FormatUint(next, 10), nil
}

// ArtifactIDCounterHighWater returns the highest artifact id issued in a
// session. A session without a counter file reads as zero: artifact ids have
// no legacy records to migrate.
func ArtifactIDCounterHighWater(ctx context.Context, sessionDir string) (uint64, error) {
	return ensureArtifactIDCounterAtLeast(ctx, sessionDir, 0)
}

// EnsureArtifactIDCounterAtLeast advances a session's persistent artifact id
// sequence to at least floor without allocating the id at the floor.
func EnsureArtifactIDCounterAtLeast(ctx context.Context, sessionDir string, floor uint64) error {
	_, err := ensureArtifactIDCounterAtLeast(ctx, sessionDir, floor)
	return err
}

func ensureArtifactIDCounterAtLeast(ctx context.Context, sessionDir string, floor uint64) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return 0, fmt.Errorf("session artifact id counter has no session directory")
	}
	unlock, err := acquireSessionCounter(ctx, sessionDir)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	current, err := readArtifactIDCounter(sessionDir)
	if err != nil {
		return 0, err
	}
	if current >= floor {
		return current, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := writeArtifactIDCounter(sessionDir, floor); err != nil {
		return 0, err
	}
	return floor, nil
}

func readArtifactIDCounter(sessionDir string) (uint64, error) {
	counterPath := filepath.Join(sessionDir, artifactIDCounterFileName)
	data, err := readSessionCounterFile(sessionDir, counterPath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read session artifact id counter: %w", err)
	}
	current, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read session artifact id counter: %w", err)
	}
	return current, nil
}

func writeArtifactIDCounter(sessionDir string, value uint64) error {
	counterPath := filepath.Join(sessionDir, artifactIDCounterFileName)
	if err := privatefs.WriteFileAtomic(sessionDir, counterPath, []byte(strconv.FormatUint(value, 10)+"\n")); err != nil {
		return fmt.Errorf("write session artifact id counter: %w", err)
	}
	if err := privatefs.SyncDir(sessionDir); err != nil {
		return fmt.Errorf("sync session artifact id counter directory: %w", err)
	}
	return nil
}
