package tools

import (
	"context"
	"encoding/json"
	"errors"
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

// jobOutputWaitSeconds is the second-granularity wait cap shown in the tool
// description, derived from jobOutputWaitMs so the two cannot drift.
func jobOutputWaitSeconds() int { return jobOutputWaitMs / 1000 }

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
	return "Read output from a background job started by shell (including a command that exceeded the foreground budget).\n" +
		"Returns the output produced since the previous read (or since the job started), then a final `[status: ...]` line.\n" +
		fmt.Sprintf("`wait` selects whether the call blocks: `none` (default) returns whatever is available now, `output` waits until the job writes more output, and `exit` waits until it reaches a terminal state. Every wait is capped at %ds by the runtime; an `exit` wait that expires or is cancelled reports that fact in a `[notice]` while the job keeps running and the status line remains `[status: running]`.\n", jobOutputWaitSeconds()) +
		"Use `wait: none` only for a needed snapshot, not to poll.\n" +
		jobOutputWaitGuidance + "\n" +
		"Repeated non-blocking reads that find no new output are flagged as polling and then rejected."
}

func (JobOutputTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"job_id": map[string]any{
				"type":        "string",
				"description": "The job id returned by shell or job_list.",
			},
			"wait": map[string]any{
				"type":        "string",
				"enum":        []string{jobWaitNone, jobWaitOutput, jobWaitExit},
				"description": fmt.Sprintf("Whether to block: `none` (default) returns immediately, `output` waits for the next output, `exit` waits for the job to finish. Each wait is capped at %ds by the runtime.", jobOutputWaitSeconds()),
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
	j, ok := globalJobRegistry.get(id)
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
			waitForOutput(ctx, j, signal)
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
	if streak >= jobOutputPollRefuseStreak {
		// Returning this as a tool error (not a successful result) makes the
		// refusal visible as an error terminal state instead of a card that
		// looks like an ordinary successful read.
		return "", errors.New(jobOutputPollRefusal(j, streak))
	}
	if j.isFinished() && reader == strings.TrimSpace(j.AgentID) {
		// The owner has seen the terminal result, so its completion
		// notification would be a duplicate. Claim it through the same one-shot
		// state machine the event uses; if the event claimed it first the
		// explicit read still returns the content the caller asked for.
		//
		// Only the owner may claim: the notification is delivered to the owner,
		// and access extends to the main agent and to the caller's owner, so a
		// non-owner read would otherwise consume a notification the owner never
		// receives — leaving it waiting on a job it was promised a wake for.
		globalJobRegistry.claimReported(j.ID)
	}
	exitTimeouts := j.noteExitWaitOutcome(reader, waitOutcome == jobWaitTimeout, producedOutput || j.isFinished())
	note := jobWaitNotice(j, waitOutcome, exitTimeouts, time.Since(waitStartedAt))
	if streak >= jobOutputPollWarnStreak {
		note = jobOutputPollNotice(streak)
	}
	if note == "" && !j.isFinished() {
		note = jobOutputPendingNotice(j, reader)
	}
	return renderJobOutput(j, chunk, dropped, note), nil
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

// waitForOutput retains the existing output-wake semantics. A write is not a
// terminal result, so it deliberately does not produce an exit wait outcome.
func waitForOutput(ctx context.Context, j *job, signal <-chan struct{}) {
	timer := time.NewTimer(time.Duration(jobOutputWaitMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-j.done:
	case <-signal:
	case <-timer.C:
	case <-ctx.Done():
		// Cancellation must still report what the job produced.
	}
}

func jobWaitNotice(j *job, outcome jobWaitOutcome, exitTimeouts int, waited time.Duration) string {
	if j == nil || (outcome != jobWaitTimeout && outcome != jobWaitCancelled) || j.isFinished() {
		return ""
	}
	state := j.state()
	quiet := jobQuietPhrase(state, time.Now())
	if outcome == jobWaitCancelled {
		return fmt.Sprintf("[notice] wait: exit was cancelled by the caller after %s; job %s is still running; %s. %s", formatWaitDuration(waited), j.ID, quiet, jobOutputWaitGuidance)
	}
	lead := "Waiting again only repeats this check."
	if exitTimeouts >= 2 {
		lead = fmt.Sprintf("%d consecutive timeouts; stop waiting.", exitTimeouts)
	}
	return fmt.Sprintf("[notice] wait: exit timed out after %s; job %s is still running; %s. %s %s", formatWaitDuration(waited), j.ID, quiet, lead, jobOutputWaitGuidance)
}

const jobOutputPendingStopPolling = "STOP polling. Do not call `job_output` again unless the next action requires new output or the terminal result."

func jobOutputPendingNotice(j *job, reader string) string {
	if reader == strings.TrimSpace(j.AgentID) {
		if j.state().NotifiesOnFinish {
			return "[notice] job is still running; " + jobOutputPendingStopPolling + " A completion notification is enabled; if the job is not stopped before it finishes, it will arrive at your next request and wake an idle agent, but notification is not guaranteed across session switches; continue independent work or end the turn if none remains."
		}
		return "[notice] job is still running; " + jobOutputPendingStopPolling + " A completion notification is not currently enabled for this job."
	}
	return "[notice] job is still running; " + jobOutputPendingStopPolling + " Reading another agent's job does not subscribe you to its completion notification; coordinate with its owner."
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
// new output earn a "stop polling" notice, and jobOutputPollRefuseStreak is
// where the call is refused outright. A blocking wait resets the streak, so
// repeated wait:output / wait:exit renewals are never mistaken for polling.
const (
	jobOutputPollWarnStreak   = 2
	jobOutputPollRefuseStreak = 3
)

// Shared so the description and anti-polling replies cannot give conflicting wait advice.
const jobOutputWaitGuidance = "Use `wait: output` when the next step needs an output chunk expected within the wait cap; the job may keep running. " +
	"Use `wait: exit` when the next step needs a terminal result expected within the cap. " +
	"Renew `wait: output` only while new chunks advance the next step; progress logs alone do not justify renewals when only the final result matters. " +
	"For your own jobs, if completion notifications remain enabled until the job finishes, the notification arrives at your next request and wakes an idle agent; it is not guaranteed across session switches, and a session switch or agent stop can suppress it. Do other work instead of waiting again; if nothing is left, end the turn with a one-line note that the result is pending. " +
	"Reading another agent's job does not subscribe you to its completion notification; coordinate with its owner instead."

func jobOutputPollNotice(streak int) string {
	return fmt.Sprintf("[notice] no new output across %d consecutive non-blocking reads; stop polling. %s", streak, jobOutputWaitGuidance)
}

func jobOutputPollRefusal(j *job, streak int) string {
	return fmt.Sprintf("Tool call rejected automatically: job %s produced no new output across %d consecutive non-blocking job_output reads. Stop polling. %s\n[status: %s]", j.ID, streak, jobOutputWaitGuidance, j.statusText())
}

// renderJobOutput formats one model-facing read: the cleaned chunk, the
// dropped-bytes notice, an optional anti-polling note, then the status line.
func renderJobOutput(j *job, chunk string, dropped int64, note string) string {
	chunk = cleanJobOutputText(chunk)
	var sb strings.Builder
	if chunk != "" {
		sb.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			sb.WriteString("\n")
		}
	}
	if dropped > 0 {
		if j.LogFile != "" {
			fmt.Fprintf(&sb, "(skipped %d bytes of earlier output; recent log: %s)\n", dropped, j.LogFile)
		} else {
			fmt.Fprintf(&sb, "(skipped %d bytes of earlier output)\n", dropped)
		}
	}
	if note != "" {
		sb.WriteString(note)
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "[status: %s]", j.statusText())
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
	return "List the background jobs you can read or stop (id, status, elapsed, quiet duration, label): the main agent sees every job; a delegated worker sees its own jobs plus those of the main agent and of its direct owner. Use it to see what is still running before deciding to wait, to do other work, or to end your turn. Only active jobs are listed by default; set include_finished:true to also list the retained terminal ones. A job row with a deadline shows how much of it is left."
}

type jobListArgs struct {
	IncludeFinished bool `json:"include_finished,omitzero"`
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
	var a jobListArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(unwrapToolArgs(raw), &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
	}
	states := SnapshotJobs()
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
			return fmt.Sprintf("no active background jobs (%d recently finished hidden; pass include_finished:true to list them)", hiddenFinished), nil
		}
		return "no background jobs", nil
	}
	return sb.String(), nil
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
				"description": "The job id returned by shell or job_list.",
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
	j, ok := globalJobRegistry.get(id)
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
