package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/privatefs"
)

type jobOutputReceiptSinkKey struct{}

// WithJobOutputReceiptSink returns a context that accepts a candidate when an
// owner successfully claims a terminal job_output result.
func WithJobOutputReceiptSink(ctx context.Context, sink func(JobResultOutboxKey)) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, jobOutputReceiptSinkKey{}, sink)
}

func jobOutputReceiptSinkFromContext(ctx context.Context) func(JobResultOutboxKey) {
	sink, _ := ctx.Value(jobOutputReceiptSinkKey{}).(func(JobResultOutboxKey))
	return sink
}

// ConfirmJobOutputReceipt closes the writer and notification paths for a job
// whose successful tool-result row is already durable, then retries outbox
// cleanup. A cleanup error never restores the job's send rights.
func ConfirmJobOutputReceipt(key JobResultOutboxKey) error {
	key.SessionDir = strings.TrimSpace(key.SessionDir)
	key.TaskID = strings.TrimSpace(key.TaskID)
	key.JobID = strings.TrimSpace(key.JobID)
	if key.SessionDir == "" || key.JobID == "" {
		return fmt.Errorf("job output receipt key is incomplete")
	}
	if (key.TaskID == "" && key.Attempt != 0) || (key.TaskID != "" && key.Attempt == 0) {
		return fmt.Errorf("job output receipt task attempt identity is invalid")
	}
	return globalJobRegistry.confirmJobOutputReceipt(key)
}

func (r *JobRegistry) confirmJobOutputReceipt(key JobResultOutboxKey) error {
	registryKey := keyForJob(key.SessionDir, key.JobID)
	job, found := r.get(key.SessionDir, key.JobID)
	unlockResult := r.lockJobResult(registryKey)
	defer unlockResult()

	if found && (strings.TrimSpace(job.SessionDir) != key.SessionDir ||
		strings.TrimSpace(job.TaskID) != key.TaskID || job.TaskAttempt != key.Attempt ||
		strings.TrimSpace(job.ID) != key.JobID) {
		return fmt.Errorf("job output receipt identity conflicts with live job job_id=%s", key.JobID)
	}
	if found {
		job.mu.Lock()
		job.resultConsumed = true
		job.reported = true
		job.outboxPending = false
		job.notifyPending = false
		job.mu.Unlock()
	}
	r.outboxMu.Lock()
	delete(r.outboxRetries, registryKey)
	r.outboxMu.Unlock()

	path, err := jobResultOutboxPath(key.SessionDir, key.JobID)
	if err != nil {
		return err
	}
	entry, err := readJobResultOutboxFile(key.SessionDir, path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read job result outbox for receipt job_id=%s: %w", key.JobID, err)
	}
	if entry.Key != key || entry.Payload.EffectiveID() != key.JobID ||
		strings.TrimSpace(entry.Payload.SessionDir) != key.SessionDir ||
		strings.TrimSpace(entry.Payload.TaskID) != key.TaskID ||
		entry.Payload.TaskAttempt != key.Attempt ||
		entry.MessageID != JobResultMessageID(key.JobID) {
		return fmt.Errorf("job output receipt conflicts with durable outbox identity job_id=%s path=%s", key.JobID, path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove consumed job result outbox job_id=%s: %w", key.JobID, err)
	}
	if err := privatefs.SyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync consumed job result outbox directory job_id=%s: %w", key.JobID, err)
	}
	return nil
}
