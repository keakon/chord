// Package replayblob stores Responses encrypted reasoning payloads outside the
// transcript so long-lived sessions keep only compact references in memory.
package replayblob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/privatefs"
)

// Filename is the session-local append-only file holding encrypted replay
// payloads. References store this relative name so a session directory remains
// movable.
const Filename = "responses-content.blob"

var (
	fileLocksMu sync.Mutex
	fileLocks   = make(map[string]*sync.Mutex)
)

func lockForPath(path string) *sync.Mutex {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	fileLocksMu.Lock()
	defer fileLocksMu.Unlock()
	mu := fileLocks[abs]
	if mu == nil {
		mu = &sync.Mutex{}
		fileLocks[abs] = mu
	}
	return mu
}

// Store appends immutable payload extents to one session's sidecar blob.
type Store struct {
	sessionDir     string
	path           string
	mu             *sync.Mutex
	file           *os.File
	closed         bool
	dirSyncPending bool
	// syncPending marks bytes appended since the last flush, so a transcript
	// rewrite with nothing new in the sidecar skips its fsync.
	syncPending bool
}

// NewStore returns a store rooted at sessionDir. The file is opened lazily on
// the first append so sessions without encrypted replay data never create it.
func NewStore(sessionDir string) *Store {
	path := Path(sessionDir)
	return &Store{
		sessionDir: sessionDir,
		path:       path,
		mu:         lockForPath(path),
	}
}

// Path returns the absolute sidecar path for sessionDir.
func Path(sessionDir string) string {
	return filepath.Join(sessionDir, Filename)
}

// Close closes the append handle. It does not delete the blob.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// Sync flushes previously appended bytes. It is a no-op when nothing was
// appended since the last flush.
func (s *Store) Sync() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("replay blob store is closed")
	}
	if s.file == nil || (!s.syncPending && !s.dirSyncPending) {
		return nil
	}
	return s.syncLocked()
}

func (s *Store) syncLocked() error {
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("sync replay blob: %w", err)
	}
	s.syncPending = false
	if s.dirSyncPending {
		if err := privatefs.SyncDir(s.sessionDir); err != nil {
			return fmt.Errorf("sync replay blob directory: %w", err)
		}
		s.dirSyncPending = false
	}
	return nil
}

// Append writes all payloads contiguously and returns their immutable
// references. durable makes the bytes and any newly created directory entry
// durable before returning; callers that publish references in a durable
// transcript record must pass true.
func (s *Store) Append(payloads []string, durable bool) ([]message.ReplayBlobRef, error) {
	if s == nil {
		return nil, errors.New("replay blob store is nil")
	}
	if len(payloads) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("replay blob store is closed")
	}
	if s.file == nil {
		existed := true
		if _, err := privatefs.Stat(s.sessionDir, s.path); err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("stat replay blob: %w", err)
			}
			existed = false
		}
		f, err := privatefs.OpenFile(s.sessionDir, s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
		if err != nil {
			return nil, fmt.Errorf("open replay blob: %w", err)
		}
		s.file = f
		if !existed {
			s.dirSyncPending = true
		}
	}
	info, err := s.file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat replay blob handle: %w", err)
	}
	offset := info.Size()
	total := 0
	for _, payload := range payloads {
		total += len(payload)
	}
	buf := make([]byte, 0, total)
	refs := make([]message.ReplayBlobRef, len(payloads))
	for i, payload := range payloads {
		digest := sha256.Sum256([]byte(payload))
		refs[i] = message.ReplayBlobRef{
			File:   Filename,
			Offset: offset + int64(len(buf)),
			Length: len(payload),
			SHA256: hex.EncodeToString(digest[:]),
			Path:   s.path,
		}
		buf = append(buf, payload...)
	}
	if len(buf) > 0 {
		s.syncPending = true
		n, err := s.file.Write(buf)
		if err != nil {
			return nil, fmt.Errorf("append replay blob: %w", err)
		}
		if n != len(buf) {
			return nil, fmt.Errorf("append replay blob: %w", errShortWrite(n, len(buf)))
		}
	}
	if durable {
		if err := s.syncLocked(); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

func errShortWrite(wrote, want int) error {
	return fmt.Errorf("short write: wrote %d of %d bytes", wrote, want)
}

// ResolvePath fills ref.Path from sessionDir and validates the relative file
// name and extent bounds against the current blob file.
func ResolvePath(sessionDir string, ref *message.ReplayBlobRef) error {
	if ref == nil {
		return nil
	}
	if strings.TrimSpace(ref.File) == "" {
		ref.File = Filename
	}
	if filepath.Base(ref.File) != ref.File || ref.File == "." || ref.File == ".." {
		return fmt.Errorf("invalid replay blob file %q", ref.File)
	}
	if ref.Offset < 0 || ref.Length < 0 {
		return fmt.Errorf("invalid replay blob extent offset=%d length=%d", ref.Offset, ref.Length)
	}
	path := filepath.Join(sessionDir, ref.File)
	info, err := privatefs.Stat(sessionDir, path)
	if err != nil {
		return fmt.Errorf("stat replay blob %q: %w", ref.File, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("replay blob %q is not a regular file", ref.File)
	}
	end := ref.Offset + int64(ref.Length)
	if end < ref.Offset || end > info.Size() {
		return fmt.Errorf("replay blob extent out of range file=%q offset=%d length=%d size=%d", ref.File, ref.Offset, ref.Length, info.Size())
	}
	ref.Path = path
	return nil
}

// Reader materializes replay payloads while opening each sidecar once. The
// zero value is ready to use; Close releases the opened files. A Reader is not
// safe for concurrent use.
type Reader struct {
	files map[string]*os.File
}

// Materialize returns the logical encrypted payload for item, reading and
// verifying the sidecar extent when the item carries a reference. Missing,
// out-of-range, or digest-mismatched data is an error; each caller decides
// whether that drops the payload or fails its operation.
func (r *Reader) Materialize(item message.ResponsesOutputItem) (string, error) {
	if item.EncryptedContent != "" {
		return item.EncryptedContent, nil
	}
	ref := item.EncryptedContentRef
	if ref == nil {
		return "", nil
	}
	if ref.Path == "" {
		return "", fmt.Errorf("replay blob reference has no resolved path file=%q offset=%d length=%d", ref.File, ref.Offset, ref.Length)
	}
	if ref.Offset < 0 || ref.Length < 0 {
		return "", fmt.Errorf("invalid replay blob extent offset=%d length=%d", ref.Offset, ref.Length)
	}
	f, err := r.open(ref.Path)
	if err != nil {
		return "", err
	}
	if ref.Length == 0 {
		return "", nil
	}
	buf := make([]byte, ref.Length)
	n, err := f.ReadAt(buf, ref.Offset)
	if err != nil && n != len(buf) {
		return "", fmt.Errorf("read replay blob %q offset=%d length=%d: %w", ref.Path, ref.Offset, ref.Length, err)
	}
	if n != len(buf) {
		return "", fmt.Errorf("short read replay blob %q offset=%d length=%d: got %d", ref.Path, ref.Offset, ref.Length, n)
	}
	if ref.SHA256 != "" {
		digest := sha256.Sum256(buf)
		if got := hex.EncodeToString(digest[:]); !strings.EqualFold(got, ref.SHA256) {
			return "", fmt.Errorf("replay blob digest mismatch %q offset=%d length=%d", ref.Path, ref.Offset, ref.Length)
		}
	}
	return string(buf), nil
}

func (r *Reader) open(path string) (*os.File, error) {
	if f := r.files[path]; f != nil {
		return f, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open replay blob %q: %w", path, err)
	}
	if r.files == nil {
		r.files = make(map[string]*os.File, 1)
	}
	r.files[path] = f
	return f, nil
}

// Close closes every file the reader opened.
func (r *Reader) Close() {
	for path, f := range r.files {
		_ = f.Close()
		delete(r.files, path)
	}
}
