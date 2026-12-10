package agent

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/privatefs"
)

// stagedCompactionPublishOutcome classifies how far the staged-atomic publish
// protocol got. The three values are the only states the caller may act on:
// abort normally, accept the published transcript, or stop the session because
// the on-disk state is unknown.
type stagedCompactionPublishOutcome int

const (
	// stagedCompactionAborted means main.jsonl is provably the complete old
	// transcript again, so the apply may report an ordinary failure.
	stagedCompactionAborted stagedCompactionPublishOutcome = iota
	// stagedCompactionPublished means main.jsonl is durably the complete new
	// transcript.
	stagedCompactionPublished
	// stagedCompactionUncertain means the publication may or may not have
	// landed. The prepared transaction stays the evidence and the session must
	// stop issuing work against the stale in-memory history.
	stagedCompactionUncertain
)

// errCompactionTranscriptUncertain marks a compaction rewrite whose published
// state could not be proven. It must never be treated as an ordinary apply
// failure: the prepared transaction, the backup and the staging file are the
// evidence a restore replays, so the generic abort path must leave them alone
// and the session must stop writing to the uncertain transcript.
var errCompactionTranscriptUncertain = errors.New("compaction transcript publication outcome is unknown")

// compactionBytesFingerprint hashes a raw byte stream (file contents included).
func compactionBytesFingerprint(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// compactionJSONLRecordPrefix returns the first count complete JSONL records of
// a transcript: every record ends with a newline, and the returned bytes are
// exactly those record bytes. ok is false when the file does not hold that many
// complete records (for example a torn tail).
func compactionJSONLRecordPrefix(data []byte, count int) ([]byte, bool) {
	if count <= 0 {
		return nil, false
	}
	offset := 0
	for range count {
		idx := bytes.IndexByte(data[offset:], '\n')
		if idx < 0 {
			return nil, false
		}
		offset += idx + 1
	}
	return data[:offset], true
}

// stagedCompactionPublisher performs the staged-atomic-v1 publish sequence for
// one compaction index: write and sync the complete new transcript to the
// staging file, move the old transcript to the backup, then rename the staging
// file into place and sync the session directory.
//
// The operations are fields so failure injection can cover each step (short
// staging write, staging file sync, both renames and the directory syncs)
// without replacing global functions.
type stagedCompactionPublisher struct {
	sessionDir string
	index      int

	writeFile func(root, path string, data []byte) error
	rename    func(oldPath, newPath string) error
	syncDir   func(dir string) error
	remove    func(path string) error
}

// The three publish operations are package variables so failure injection can
// cover each step (staging write and file sync, both renames, both directory
// syncs) at the seams the compaction apply actually uses. Production wiring
// always points at the real implementations.
var (
	stagedCompactionWriteFile = writeStagedCompactionTranscript
	stagedCompactionRename    = os.Rename
	stagedCompactionSyncDir   = privatefs.SyncDir
)

func newStagedCompactionPublisher(sessionDir string, index int) *stagedCompactionPublisher {
	return &stagedCompactionPublisher{
		sessionDir: sessionDir,
		index:      index,
		writeFile:  stagedCompactionWriteFile,
		rename:     stagedCompactionRename,
		syncDir:    stagedCompactionSyncDir,
		remove:     os.Remove,
	}
}

// writeStagedCompactionTranscript writes the complete staged transcript in one
// pass and syncs it. A short write is an error: the stage must never be renamed
// into place unless every record byte landed.
func writeStagedCompactionTranscript(root, path string, data []byte) (err error) {
	f, err := privatefs.OpenFile(root, path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}()
	n, err := f.Write(data)
	if err != nil {
		return fmt.Errorf("write staged transcript: %w", err)
	}
	if n != len(data) {
		return fmt.Errorf("write staged transcript: %w", io.ErrShortWrite)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync staged transcript: %w", err)
	}
	return nil
}

// publish stages every record and publishes them. originalFingerprint is the
// whole pre-rewrite main.jsonl hash; originalPresent reports whether that file
// existed (an empty file is present and hashed as zero bytes).
func (p *stagedCompactionPublisher) publish(records [][]byte, originalFingerprint string, originalPresent bool) (stagedCompactionPublishOutcome, error) {
	if p == nil {
		return stagedCompactionAborted, fmt.Errorf("staged compaction publisher is nil")
	}
	if len(records) == 0 {
		return stagedCompactionAborted, fmt.Errorf("staged compaction transcript has no records")
	}
	stagePath := compactionStagePath(p.sessionDir, p.index)
	mainPath := filepath.Join(p.sessionDir, identity.MainSessionLogFilename)
	backupPath := compactionBackupPath(p.sessionDir, p.index)

	if err := p.writeFile(p.sessionDir, stagePath, bytes.Join(records, nil)); err != nil {
		// main.jsonl has not been touched, so the rewrite is still abortable.
		p.removeStaging(stagePath)
		return stagedCompactionAborted, fmt.Errorf("stage compaction transcript: %w", err)
	}

	if originalPresent {
		if err := p.rename(mainPath, backupPath); err != nil {
			p.removeStaging(stagePath)
			return stagedCompactionAborted, fmt.Errorf("move transcript to compaction backup: %w", err)
		}
		if err := p.syncDir(p.sessionDir); err != nil {
			return p.restoreBackupAfterFailure(fmt.Errorf("sync session directory after transcript backup: %w", err), originalFingerprint)
		}
	}

	if err := p.rename(stagePath, mainPath); err != nil {
		if !originalPresent {
			// The pre-rewrite state had no transcript at all, so removing the
			// unrenamed staging file restores exactly that state.
			p.removeStaging(stagePath)
			return stagedCompactionAborted, fmt.Errorf("publish compaction transcript: %w", err)
		}
		return p.restoreBackupAfterFailure(fmt.Errorf("publish compaction transcript: %w", err), originalFingerprint)
	}
	if err := p.syncDir(p.sessionDir); err != nil {
		// The rename may or may not survive the crash, and both candidates are
		// complete transcripts. Only a restore can decide, so this is not
		// reportable as an ordinary abort.
		return stagedCompactionUncertain, fmt.Errorf("sync session directory after transcript publication: %w", err)
	}
	return stagedCompactionPublished, nil
}

// restoreBackupAfterFailure puts the verified complete old transcript back at
// main.jsonl and reports an ordinary abort only when that restore is durable.
// A backup whose bytes do not match the recorded fingerprint is never renamed
// into place, and a failed restore leaves the transaction evidence untouched.
func (p *stagedCompactionPublisher) restoreBackupAfterFailure(cause error, originalFingerprint string) (stagedCompactionPublishOutcome, error) {
	backupPath := compactionBackupPath(p.sessionDir, p.index)
	backup, err := os.ReadFile(backupPath)
	if err != nil {
		return stagedCompactionUncertain, fmt.Errorf("%w: read compaction backup: %v", cause, err)
	}
	if got := compactionBytesFingerprint(backup); got != originalFingerprint {
		return stagedCompactionUncertain, fmt.Errorf("%w: compaction backup fingerprint %s does not match the recorded original %s", cause, got, originalFingerprint)
	}
	mainPath := filepath.Join(p.sessionDir, identity.MainSessionLogFilename)
	if err := p.rename(backupPath, mainPath); err != nil {
		return stagedCompactionUncertain, fmt.Errorf("%w: restore transcript from compaction backup: %v", cause, err)
	}
	if err := p.syncDir(p.sessionDir); err != nil {
		return stagedCompactionUncertain, fmt.Errorf("%w: sync session directory after restoring the transcript: %v", cause, err)
	}
	p.removeStaging(compactionStagePath(p.sessionDir, p.index))
	return stagedCompactionAborted, cause
}

func (p *stagedCompactionPublisher) removeStaging(path string) {
	if err := p.remove(path); err != nil && !os.IsNotExist(err) {
		log.Warnf("failed to remove compaction staging file path=%v error=%v", path, err)
	}
}

// transcriptUncertainState records that a compaction rewrite could not prove
// whether main.jsonl holds the old or the new transcript. While set, the
// in-memory history may disagree with disk, so the session admits no new model
// work and persists no message appends until a restore replays the prepared
// transaction.
type transcriptUncertainState struct {
	mu  sync.RWMutex
	err error
}

// mark sets the state and reports whether this call made the transition. The
// first error is kept: it names the operation whose durability could not be
// proven.
func (s *transcriptUncertainState) mark(err error) bool {
	if s == nil || err == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false
	}
	s.err = err
	return true
}

func (s *transcriptUncertainState) get() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.err
}

func (s *transcriptUncertainState) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = nil
}

// transcriptPublicationUncertain returns the blocking error while the live
// session's transcript publication is unresolved.
func (a *MainAgent) transcriptPublicationUncertain() error {
	if a == nil {
		return nil
	}
	return a.transcriptUncertain.get()
}

// markTranscriptionUncertain records an unknown published state, ends the
// active turn and emits the user-facing failure once. After this the session
// only accepts local commands until a restore or a session switch.
func (a *MainAgent) markTranscriptionUncertain(err error) {
	if a == nil || err == nil {
		return
	}
	if !a.transcriptUncertain.mark(err) {
		return
	}
	log.Errorf("compaction transcript publication is unresolved; blocking session work error=%v", err)
	message := "Session transcript state is unknown after a failed context compaction. " +
		"No further work will run in this session; restart Chord to recover the transcript. (" + err.Error() + ")"
	a.emitToTUI(ErrorEvent{Err: fmt.Errorf("%s", message)})
	a.emitToTUI(ToastEvent{Message: message, Level: "error"})
}
