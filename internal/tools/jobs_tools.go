package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"
)

// JobOutputWaitMs bounds how long one job_output call may block the turn. The
// wait is owned by the runtime rather than the model: a long in-call block is
// exactly what background promotion exists to avoid, and the completion
// notification is the primary way a result reaches the model. It is a var so
// tests can shrink it instead of waiting out the real budget.
var jobOutputWaitMs = 30_000

func jobToolVisible(visible map[string]struct{}, name string) bool {
	if visible == nil {
		return true
	}
	_, ok := visible[name]
	return ok
}

// jobOutputWaitSeconds is the second-granularity wait cap shown in the tool
// description, derived from jobOutputWaitMs so the two cannot drift.
func jobOutputWaitSeconds() int { return jobOutputWaitMs / 1000 }

// jobOutputQuietWindow is how long wait:"output" keeps waiting after new output
// arrives, for the job to stop writing. Returning on the first write made a job
// that logs continuously answer every renewal within milliseconds, so the
// blocking wait degraded into polling with one model round per line; waiting
// for a pause returns one batch instead. Job exit, caller cancellation, and the
// call's wait budget still end the wait at once.
const jobOutputQuietWindow = 2 * time.Second

// JobOutputTool reads output from a background job started by shell.
type JobOutputTool struct{}

const (
	jobWaitNone   = "none"
	jobWaitOutput = "output"
	jobWaitExit   = "exit"
)

type jobOutputArgs struct {
	JobID string `json:"job_id"`
	Wait  string `json:"wait,omitempty"`
}

func (JobOutputTool) Name() string { return NameJobOutput }

func (JobOutputTool) IsReadOnly() bool { return true }

func (JobOutputTool) ConcurrencySafeReadOnly(json.RawMessage) bool { return true }

// ConcurrencyPolicy scopes a read to its job id instead of the tool name, so
// reading one job never serializes against reading another job or any other
// read-only call. Two reads of the same job may share a batch: the registry
// advances a reader's cursor and returns its window under one lock, so the
// calls claim disjoint windows instead of replaying or dropping output.
func (JobOutputTool) ConcurrencyPolicy(args json.RawMessage) ConcurrencyPolicy {
	var parsed jobOutputArgs
	if err := json.Unmarshal(unwrapToolArgs(args), &parsed); err != nil {
		return ConcurrencyPolicy{}
	}
	id := strings.TrimSpace(parsed.JobID)
	if id == "" {
		return ConcurrencyPolicy{}
	}
	return ConcurrencyPolicy{Resources: []string{"job:" + id}, Mode: ConcurrencyModeRead}
}

func (JobOutputTool) Description() string {
	return "Read a background shell job's output since your last read, followed by `[status: ...]`.\n" +
		"`wait` defaults to `none` (snapshot). Do not poll. Repeated empty non-blocking reads trigger a warning; calls are never rejected automatically.\n" +
		fmt.Sprintf("Wait up to %ds for new output (`output`) or completion (`exit`) only if the next step needs it within that time. `output` returns once new output pauses for %ds, or when the job exits. A timeout leaves the job running. Renew `output` only if each chunk advances the next step.\n", jobOutputWaitSeconds(), int(jobOutputQuietWindow/time.Second)) +
		"Completion notifications wake the idle owner and deliver the result on its next request. A session switch or agent stop can suppress them."
}

func (JobOutputTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"job_id": map[string]any{
				"type":        "string",
				"description": "The background job id to read.",
			},
			"wait": map[string]any{
				"type":        "string",
				"enum":        []string{jobWaitNone, jobWaitOutput, jobWaitExit},
				"description": "Optional wait mode: `none` (default), `output`, or `exit`. Blocking behavior and caps are described in the tool description.",
			},
		},
		"required":             []string{"job_id"},
		"additionalProperties": false,
	}
}

func (JobOutputTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a jobOutputArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	id := strings.TrimSpace(a.JobID)
	if id == "" {
		return "", fmt.Errorf("job_id is required")
	}
	wait := strings.ToLower(strings.TrimSpace(a.Wait))
	if wait == "" {
		wait = jobWaitNone
	}
	switch wait {
	case jobWaitNone, jobWaitOutput, jobWaitExit:
	default:
		return "", fmt.Errorf("wait must be one of %q, %q, or %q", jobWaitNone, jobWaitOutput, jobWaitExit)
	}
	j, ok := globalJobRegistry.get(SessionDirFromContext(ctx), id)
	if !ok {
		return "", fmt.Errorf("job %s not found", id)
	}
	if !j.accessibleFrom(ctx) {
		return "", fmt.Errorf("job %s is not accessible to this agent", id)
	}
	// Cursor and anti-polling streak are per reading agent: accessibleFrom
	// admits the main agent and the caller's owner besides the job's own owner,
	// and the incremental read consumes what it returns.
	reader := strings.TrimSpace(AgentIDFromContext(ctx))
	blocked := false
	waitAborted := false
	waitOutcome := jobWaitNotStarted
	waitStartedAt := time.Time{}
	if wait == jobWaitExit {
		if !j.isFinished() {
			blocked = true
			waitStartedAt = time.Now()
			waitOutcome = waitForJob(ctx, j)
		}
	} else if wait == jobWaitOutput && !j.isFinished() {
		signal, unread := j.outputWaitState(reader)
		if !unread {
			blocked = true
			waitAborted = waitForOutput(ctx, j, signal)
		}
	}
	ownerAttempt := globalJobRegistry.jobOutputOwnerAttemptMatches(ctx, j)
	if ownerAttempt {
		unlockResult := globalJobRegistry.lockJobResult(keyForJob(j.SessionDir, j.ID))
		defer unlockResult()
		j.mu.Lock()
		outboxPending := j.outboxPending
		j.mu.Unlock()
		if outboxPending {
			return "", fmt.Errorf("job %s result is not available until its durable outbox commit completes", j.ID)
		}
	}
	chunk, dropped := j.readIncremental(reader)
	producedOutput := chunk != "" || dropped > 0
	noNewBytes := !producedOutput
	if blocked {
		// Only a wait that actually blocked counts as a renewal. A wait:"exit"
		// on an already-finished job returns immediately and the caller is
		// still polling: treating it as a renewal disabled the anti-polling
		// streak for the most common finished-job read.
		noNewBytes = false
	}
	streak := j.noteReadOutcome(reader, noNewBytes)
	// The notice and status line must agree even if the job finishes mid-read.
	j.mu.Lock()
	state := j.stateLocked()
	j.mu.Unlock()
	status, notice := j.statusLineWithSearchNotice()
	active := state.Active()
	if ownerAttempt && !active && !waitAborted && waitOutcome != jobWaitTimeout && waitOutcome != jobWaitCancelled {
		// The owner has seen the terminal result, so its completion
		// notification would be a duplicate. Claim it through the same one-shot
		// state machine the event uses; if the event claimed it first the
		// explicit read still returns the content the caller asked for.
		//
		// Only the exact job owner attempt may claim. Access extends to the main
		// agent and to the caller's owner, so other readers must not consume an
		// owner's notification or a result from another task attempt.
		key, canReceipt, eligible := globalJobRegistry.claimJobOutputLocked(ctx, j)
		if canReceipt && eligible {
			if sink := jobOutputReceiptSinkFromContext(ctx); sink != nil && ToolCallIDFromContext(ctx) != "" {
				sink(key)
			}
		}
	}
	exitTimeouts := j.noteExitWaitOutcome(reader, waitOutcome == jobWaitTimeout, producedOutput || !active)
	var note string
	if streak >= jobOutputPollWarnStreak {
		note = "[notice] " + jobOutputPollNotice(streak, active)
	} else if active {
		note = jobOutputPendingNotice(state, reader, waitOutcome, exitTimeouts, time.Since(waitStartedAt))
	}
	return renderJobOutput(j.LogFile, chunk, dropped, note, status, notice), nil
}

type jobWaitOutcome uint8

const (
	jobWaitNotStarted jobWaitOutcome = iota
	jobWaitFinished
	jobWaitTimeout
	jobWaitCancelled
)

// waitForJob blocks until the job finishes, the runtime wait budget expires,
// or the caller cancels. The return value lets job_output distinguish a
// bounded wait from a caller cancellation without guessing from elapsed time.
func waitForJob(ctx context.Context, j *job) jobWaitOutcome {
	timer := time.NewTimer(time.Duration(jobOutputWaitMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-j.done:
		return jobWaitFinished
	case <-timer.C:
		if j.isFinished() {
			return jobWaitFinished
		}
		return jobWaitTimeout
	case <-ctx.Done():
		if j.isFinished() {
			return jobWaitFinished
		}
		// Cancellation must still report what the job produced.
		return jobWaitCancelled
	}
}

// waitForOutput blocks until this reader's next output generation, then keeps
// waiting until the output has been quiet for jobOutputQuietWindow. The wait
// budget runs from the start of the wait, not from the first write; job exit,
// caller cancellation, or the budget end the wait at once, quiet or not. A
// write is not a terminal result, so it deliberately does not produce an exit
// wait outcome. It reports whether the budget or a cancellation cut the wait
// short while the job was still running.
func waitForOutput(ctx context.Context, j *job, signal <-chan struct{}) bool {
	budget := time.NewTimer(time.Duration(jobOutputWaitMs) * time.Millisecond)
	defer budget.Stop()
	select {
	case <-j.done:
		return false
	case <-budget.C:
		return !j.isFinished()
	case <-ctx.Done():
		return !j.isFinished()
	case <-signal:
	}
	// Re-arming from the last write time rather than waking on every write
	// keeps a chatty job to one wakeup per window instead of one per write.
	quiet := time.NewTimer(jobOutputQuietWindow)
	defer quiet.Stop()
	for {
		select {
		case <-j.done:
			return false
		case <-budget.C:
			return !j.isFinished()
		case <-ctx.Done():
			return !j.isFinished()
		case <-quiet.C:
		}
		remaining := jobOutputQuietWindow - time.Since(j.output.lastOutputTime())
		if remaining <= 0 {
			return false
		}
		quiet.Reset(remaining)
	}
}

const (
	jobOutputContinueAction = "Do other work or end the turn if none remains."
	// jobOutputAwaitNotification is the next action for the owner of a job
	// whose completion is delivered: ending the turn idles the main agent until
	// the result wakes it, and parks a SubAgent in waiting_job until then.
	jobOutputAwaitNotification = "Completion notification enabled: if nothing else depends on it now, end the turn; the result will be delivered."
)

// jobOutputPendingNotice states the facts of a read that left the job active
// and the next action. It never tells the caller to stop polling: a blocking
// wait or a read that returned output is not polling, and the anti-polling
// streak owns that warning.
func jobOutputPendingNotice(state JobState, reader string, outcome jobWaitOutcome, exitTimeouts int, waited time.Duration) string {
	lead := fmt.Sprintf("Job still %s.", state.Status)
	switch outcome {
	case jobWaitTimeout:
		lead = fmt.Sprintf("wait: exit timed out after %s (%s).", formatWaitDuration(waited), jobQuietPhrase(state, time.Now()))
		if exitTimeouts >= 2 {
			lead += fmt.Sprintf(" %d consecutive timeouts.", exitTimeouts)
		}
	case jobWaitCancelled:
		lead = fmt.Sprintf("wait: exit was cancelled by the caller after %s (%s).", formatWaitDuration(waited), jobQuietPhrase(state, time.Now()))
	}
	owner := reader == strings.TrimSpace(state.AgentID)
	next := jobOutputContinueAction + " No completion notification."
	switch {
	case owner && state.NotifiesOnFinish:
		next = jobOutputAwaitNotification
	case state.NotifiesOnFinish:
		next = jobOutputContinueAction + " Only the owner gets notified. Coordinate with them."
	case !owner:
		next += " Coordinate with the owner."
	}
	return "[notice] " + lead + " " + next
}

func formatWaitDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return FormatElapsed(d)
}

// jobOutputPollWarnStreak is how many consecutive non-blocking reads with no
// new output earn a "stop polling" notice. The notice is advisory: the tool
// still returns the requested snapshot, because rejecting an already-issued
// tool call does not recover the model round that issued it. A blocking wait
// resets the streak, so repeated wait:output / wait:exit renewals are never
// mistaken for polling.
const jobOutputPollWarnStreak = 2

func jobOutputPollNotice(streak int, active bool) string {
	msg := fmt.Sprintf("No new output across %d consecutive non-blocking reads. Stop polling.", streak)
	if active {
		msg += " " + jobOutputContinueAction
	}
	return msg
}

// renderJobOutput formats one model-facing read: the cleaned chunk, the
// dropped-bytes notice, an optional anti-polling note, then the status line.
func renderJobOutput(logFile, chunk string, dropped int64, note, status, notice string) string {
	chunk = cleanJobOutputText(chunk)
	var sb strings.Builder
	if chunk != "" {
		sb.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			sb.WriteString("\n")
		}
	}
	if dropped > 0 {
		if logFile != "" {
			fmt.Fprintf(&sb, "(skipped %d bytes of earlier output; recent log: %s)\n", dropped, logFile)
		} else {
			fmt.Fprintf(&sb, "(skipped %d bytes of earlier output)\n", dropped)
		}
	}
	if note != "" {
		sb.WriteString(note)
		sb.WriteString("\n")
	}
	if notice != "" {
		sb.WriteString(notice)
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "[status: %s]", status)
	return sb.String()
}

// JobListTool lists the background jobs the caller may act on.
type JobListTool struct{}

func (JobListTool) Name() string { return NameJobList }

func (JobListTool) IsReadOnly() bool { return true }

func (JobListTool) ConcurrencySafeReadOnly(json.RawMessage) bool { return true }

// ConcurrencyPolicy declares the listing as the read it is: it inspects the
// registry, touches no job's read cursor, and must not serialize a turn.
func (JobListTool) ConcurrencyPolicy(json.RawMessage) ConcurrencyPolicy {
	return ConcurrencyPolicy{Resources: []string{"tool:job_list"}, Mode: ConcurrencyModeRead}
}

func (JobListTool) Description() string {
	return (JobListTool{}).DescriptionForTools(nil)
}

func (JobListTool) DescriptionForTools(visible map[string]struct{}) string {
	desc := "Show a snapshot of the background shell jobs you can read or stop (id, status, elapsed, quiet duration, label): the main agent sees every job; a delegated worker sees its own jobs plus those of the main agent and of its direct owner. Do not use it to poll or wait for delegated tasks: subagent results are delivered through the mailbox automatically."
	if jobToolVisible(visible, NameJobOutput) {
		desc += " For a known shell job, use job_output to read its output or wait for it."
	}
	return desc + " Only active jobs are listed by default; set include_finished:true to also list the retained terminal ones. A job row with a deadline shows how much of it is left."
}

type jobListArgs struct {
	IncludeFinished bool `json:"include_finished,omitzero"`
}

// The two empty renderings are job_list's domain sentinels: Execute returns
// exactly one of them when there is no job row to show, and the efficiency
// adapter matches them without parsing rows or consulting the registry again.
const (
	jobListNoJobsResult   = "no background jobs"
	jobListNoActivePrefix = "no active background jobs ("
	jobListNoActiveSuffix = "recently finished hidden; pass include_finished:true to list them)"
)

func parseJobListArgs(raw json.RawMessage) (jobListArgs, error) {
	var a jobListArgs
	if len(raw) == 0 {
		return a, nil
	}
	if err := json.Unmarshal(unwrapToolArgs(raw), &a); err != nil {
		return a, fmt.Errorf("invalid arguments: %w", err)
	}
	return a, nil
}

// JobListShowsNoActiveJobs reports whether a successful job_list call used the
// default view and found no active jobs. Invalid arguments,
// include_finished:true, active job rows, and unrecognized output are false.
func JobListShowsNoActiveJobs(raw json.RawMessage, result string) bool {
	a, err := parseJobListArgs(raw)
	if err != nil || a.IncludeFinished {
		return false
	}
	return result == jobListNoJobsResult ||
		strings.HasPrefix(result, jobListNoActivePrefix) && strings.HasSuffix(result, jobListNoActiveSuffix)
}

func (JobListTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"include_finished": map[string]any{
				"type":        "boolean",
				"description": "Set true to also list terminal jobs that are still retained. The default view lists only jobs that are running or stopping, which is what a long session accumulates: retained finished jobs are capped but never useful for deciding what to wait on.",
			},
		},
		"additionalProperties": false,
	}
}

func (JobListTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := parseJobListArgs(raw)
	if err != nil {
		return "", err
	}
	states := SnapshotJobsForSession(SessionDirFromContext(ctx))
	now := time.Now()
	var sb strings.Builder
	shown := 0
	hiddenFinished := 0
	for _, state := range states {
		// The list must show exactly the jobs the caller may act on: it filters
		// by the same predicate job_output and job_kill enforce per id, so the
		// model never sees a job it cannot read and never misses one it can. An
		// unowned job or a caller with no agent id is denied rather than shown.
		if !jobOwnerAccessibleFrom(ctx, state.AgentID) {
			continue
		}
		if !state.Active() && !a.IncludeFinished {
			hiddenFinished++
			continue
		}
		if shown > 0 {
			sb.WriteString("\n")
		}
		shown++
		elapsed := state.Elapsed(now)
		label := state.Description
		if label == "" {
			label = state.Command
		}
		label = escapeJobListLineBreaks(label)
		quiet := jobQuietPhrase(state, now)
		fmt.Fprintf(&sb, "%s  %s  %s  %s  %s", state.ID, state.Status, FormatElapsed(elapsed), quiet, label)
		if state.Active() {
			if fact := jobDeadlineFact(state, now); fact != "" {
				sb.WriteString("  ")
				sb.WriteString(fact)
			}
		}
		log.Debugf("job listed id=%v status=%v elapsed=%v quiet=%v has_deadline=%v", state.ID, state.Status, FormatElapsed(elapsed), quiet, state.MaxRuntimeSec > 0)
	}
	if shown == 0 {
		if hiddenFinished > 0 {
			return fmt.Sprintf("%s%d %s", jobListNoActivePrefix, hiddenFinished, jobListNoActiveSuffix), nil
		}
		return jobListNoJobsResult, nil
	}
	return sb.String(), nil
}

func escapeJobListLineBreaks(value string) string {
	if !strings.ContainsAny(value, "\r\n") {
		return value
	}
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r", `\r`), "\n", `\n`)
}

// jobDeadlineFact renders how much of a job's deadline is left, so a job about
// to be killed by its own deadline cannot be mistaken for one that just started.
// overdue means the deadline already passed and the job is still being torn
// down.
func jobDeadlineFact(state JobState, now time.Time) string {
	deadline := state.DeadlineAt()
	if deadline.IsZero() {
		return ""
	}
	if remaining := deadline.Sub(now); remaining > 0 {
		return "deadline: " + FormatElapsed(remaining) + " left"
	}
	return "deadline: overdue"
}

// JobKillTool stops a background job started by shell.
type JobKillTool struct{}

type jobKillArgs struct {
	JobID  string `json:"job_id"`
	Reason string `json:"reason,omitempty"`
}

func (JobKillTool) Name() string { return NameJobKill }

func (JobKillTool) IsReadOnly() bool { return false }

func (JobKillTool) Description() string {
	return "Stop a background job. Sends SIGTERM, then SIGKILL after a grace period. Use it for jobs that no longer matter or are clearly stuck; the job's result is still delivered to its owner at the next request, and an owner waiting on the job is woken with the stopped result."
}

func (JobKillTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"job_id": map[string]any{
				"type":        "string",
				"description": "The background job id to stop.",
			},
			"reason": map[string]any{
				"type":        "string",
				"description": "Why the job is being stopped (optional; recorded on the job status).",
			},
		},
		"required":             []string{"job_id"},
		"additionalProperties": false,
	}
}

func (JobKillTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a jobKillArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	id := strings.TrimSpace(a.JobID)
	if id == "" {
		return "", fmt.Errorf("job_id is required")
	}
	reason := strings.TrimSpace(a.Reason)
	if reason == "" {
		reason = "cancelled by job_kill"
	}
	j, ok := globalJobRegistry.get(SessionDirFromContext(ctx), id)
	if !ok {
		return "", fmt.Errorf("job %s not found", id)
	}
	if !j.accessibleFrom(ctx) {
		return "", fmt.Errorf("job %s is not accessible to this agent", id)
	}
	if j.isFinished() {
		return fmt.Sprintf("job %s already finished\n[status: %s]", id, j.statusText()), nil
	}
	if !j.stopByUser(reason) {
		return fmt.Sprintf("job %s already finished\n[status: %s]", id, j.statusText()), nil
	}
	return fmt.Sprintf("job %s stopping (%s)\n[status: stopping]", id, reason), nil
}
