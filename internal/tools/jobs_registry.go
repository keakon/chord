package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/shell"
	"github.com/keakon/chord/internal/shellanalysis"
)

const (
	// maxJobs also bounds the registry's in-memory output: each job retains at
	// most 1.5x maxOutputBytes of live bytes (see tailWriter), so the
	// pathological ceiling is roughly 750 MB when every job produces megabytes
	// of output. The tailWriter's backing capacity can sit above that 1.5x mark
	// after append growth, so peak memory is higher still.
	maxJobs = 50
	// maxRetainedFinishedJobs bounds how many terminal jobs keep their captured
	// output in memory so a later job_output can still read the final result.
	// Terminal jobs are evicted oldest-first once this many accumulate.
	maxRetainedFinishedJobs = 20
	// maxClaimedJobIDs bounds the dedup memory for results already surfaced. It
	// must outlive the job entry: eviction reclaims the output buffer, but the
	// "already delivered" answer still has to survive it or a completion
	// notification replayed after a resume would be delivered twice.
	maxClaimedJobIDs = 256
)

type jobStatus string

const (
	jobStatusRunning   jobStatus = "running"
	jobStatusStopping  jobStatus = "stopping"
	jobStatusCompleted jobStatus = "completed"
	jobStatusKilled    jobStatus = "killed"
	jobStatusFailed    jobStatus = "failed"
)

// jobStopOrigin records who requested a job's cancellation. A user-initiated
// stop is the only origin that is surfaced in the completion event so the model
// can tell "the operator stopped it" apart from a deadline or session switch.
type jobStopOrigin string

const (
	jobStopOriginUser         jobStopOrigin = "user"
	jobStopOriginParentCancel jobStopOrigin = "parent_cancel"
)

// TaskAttempt is the durable task identity a job belongs to. Cancellation and
// start-gating use it so a rehydrated runtime or a stale attempt cannot bypass
// a parent's explicit cancel. SessionDir scopes cancellation state to one
// session because adhoc task IDs are rebuilt from each session's task records.
type TaskAttempt struct {
	TaskID     string
	Attempt    uint64
	SessionDir string
}

// TaskTreeCancellation keeps job starts blocked until the caller finishes
// stopping the corresponding task runtimes.
type TaskTreeCancellation struct {
	registry *JobRegistry
	attempts []TaskAttempt
	once     sync.Once
}

func (c *TaskTreeCancellation) Release() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		if c.registry == nil {
			return
		}
		c.registry.mu.Lock()
		for _, attempt := range c.attempts {
			if refs := c.registry.cancelledTasks[attempt]; refs <= 1 {
				delete(c.registry.cancelledTasks, attempt)
			} else {
				c.registry.cancelledTasks[attempt] = refs - 1
			}
		}
		c.registry.mu.Unlock()
	})
}

type jobKey struct {
	sessionDir string
	id         string
}

func keyForJob(sessionDir, id string) jobKey {
	return jobKey{sessionDir: sessionDir, id: id}
}

func keyForJobResult(payload *JobFinishedPayload) jobKey {
	if payload == nil {
		return jobKey{}
	}
	return keyForJob(payload.SessionDir, payload.EffectiveID())
}

type jobStartRequest struct {
	Command     string
	Description string
	Workdir     string
	// TimeoutSec is the hard deadline in seconds; 0 means no hard deadline.
	TimeoutSec int
	ShellType  string
	LogDir     string
	// Detached starts the job as background-owned: no caller waits on it and
	// its completion is delivered as an asynchronous notification.
	Detached bool
	// ReadOnlyShell marks an invocation the read-only classifier proved free
	// of writes and process side effects (ShellTool.ConcurrencyPolicy). Only
	// such a command may batch with other reads, so its spawn env is hardened
	// against the bash dynamic-env vectors that could redirect a PATH-named
	// program to different code (see shellSpawnEnv).
	ReadOnlyShell bool
	// SearchKind records a standalone grep/rg search started in the foreground.
	// It is resolved from the caller's original run_in_background argument, not
	// from a later promotion, so an auto-promoted search keeps its exit-code-1
	// explanation while an explicitly detached job does not get one.
	SearchKind shellanalysis.SearchKind
}

type job struct {
	ID      string
	AgentID string
	// TaskID and TaskAttempt are the durable task identity that created the
	// job. They are immutable for the job's life and let a SubAgent wait on
	// exact jobs across park/rehydrate: AgentID names a runtime instance and
	// changes on every rehydration, so it must not decide ownership.
	TaskID           string
	TaskAttempt      uint64
	SessionDir       string
	eventSender      EventSender
	notifyCapability *notify.Capability
	notifyIssuer     notify.Issuer
	Command          string
	Description      string
	LogFile          string
	StartedAt        time.Time
	MaxRuntimeSec    int
	// searchKind is the standalone-search shape resolved at start; it is
	// immutable for the job's life and never derived from j.detached, because a
	// foreground search may be promoted after it was started.
	searchKind shellanalysis.SearchKind
	// workDir is the directory the command runs in, written once at start
	// alongside cmd.Dir. It is immutable for the job's life, so readers can
	// compare it without taking the job lock.
	workDir string

	// cmd is written once by start before the run goroutine is launched; the
	// goroutine start gives run its happens-before edge, so no extra locking
	// guards it.
	cmd       *exec.Cmd
	cancelCh  chan string
	logWriter *rotatingJobLog
	output    *tailWriter
	done      chan struct{}
	settled   chan struct{}

	// outputPipeRead is the job's own read end of the command's combined
	// stdout/stderr. The job, not cmd.Wait, owns the copy out of it (see
	// collectOutput), so a descendant that outlives the direct command keeps
	// feeding the job instead of having its output cut off.
	outputPipeRead  *os.File
	outputPipeWrite *os.File

	// groupPending is closed once the direct command has been reaped while its
	// process group still holds descendants. It is the boundary a foreground
	// caller promotes on rather than blocking the turn until they exit.
	groupPending       chan struct{}
	groupPendingClosed bool
	// groupWitness is the best-effort set of descendant pids recorded when the
	// direct command exited. Only the stop path reads it, and only to decide
	// whether the group may be signalled: a recorded pid counts while it is still
	// in the group, and the job's liveness comes from the group itself (see
	// awaitGroupDrain). Guarded by mu.
	groupWitness []int

	mu      sync.Mutex
	status  jobStatus
	detail  string
	exitErr error
	// rawExitErr is the direct command's own cmd.Wait error, kept before
	// formatRuntimeError rewrites it into model-facing text. Terminal rendering
	// (completion message, job_output) decides from this raw value instead of
	// parsing the formatted error. Guarded by mu.
	rawExitErr error
	finished   bool
	finishedAt time.Time
	detached   bool
	// notifyPending marks a finished job whose completion notification has
	// been delivered to the agent event stream but not consumed by the agent
	// yet. Until the agent acks it, consumers that gate on "no work left"
	// (headless running_jobs) must keep counting the job.
	notifyPending bool
	// outboxPending marks a detached job between the terminal transition and
	// its durable result outbox commit (or while that commit is being retried).
	// A waiting-job reconciler must not read such a job as having no result.
	outboxPending  bool
	reported       bool
	resultConsumed bool
	// stopOrigin records who cancelled the job; empty when it was not stopped.
	// It travels with the completion event so a user stop is distinguishable
	// from a deadline or a session-switch teardown.
	stopOrigin jobStopOrigin
	// retainResult makes the terminal result durable even when the cancel
	// suppresses the completion event. Parent cancel uses it to stop a
	// subtree's jobs without waking the cancelled task or losing their result.
	retainResult bool
	// stopUnsafeToForget keeps a session switch from dropping a job whose
	// process may still be running.
	stopUnsafeToForget bool
	// readers holds one cursor and anti-polling streak per reading agent. A
	// job is deliberately readable by more than its owner - job_list offers the
	// main agent's jobs and the caller's owner's jobs - and the incremental read
	// consumes what it returns, so a single shared cursor would let one reader
	// swallow another's output and drive it into the polling refusal without it
	// ever seeing a byte. Keyed by agent id; the set is bounded by the agents
	// that can reach the job.
	readers map[string]*jobReaderState
}

// jobReaderState is one reader's view of a job's output.
type jobReaderState struct {
	offset          int64
	noProgressReads int
	exitTimeouts    int
}

// JobRegistry owns every background or foreground shell execution. A job's
// lifecycle outlives the tool call that started it once it is detached, so
// turn cancellation never kills a detached job by itself.
type JobRegistry struct {
	mu   sync.RWMutex
	jobs map[jobKey]*job

	// claimed remembers ids whose result was already surfaced *and* whose job
	// entry has since been evicted (see evictFinishedLocked). While the entry
	// lives it carries its own reported flag, so only eviction needs this — and
	// without it a notification replayed after a resume is delivered twice.
	claimed      map[jobKey]struct{}
	claimedOrder []jobKey
	// cancelledTasks keeps job starts blocked while one or more task-tree stop
	// flows are cancelling the corresponding runtimes and jobs.
	cancelledTasks  map[TaskAttempt]int
	retiredSessions map[string]struct{}

	// pruneMu guards the rate-limit state of the job-log retention sweep.
	pruneMu      sync.Mutex
	lastPruneAt  time.Time
	lastPruneDir string

	// outboxMu guards the in-process retry queue for job result outbox commits
	// that failed. A failed commit keeps the completion notification pending and
	// is retried until it lands; a process exit before that point leaves the
	// result lost by design.
	outboxMu      sync.Mutex
	outboxRetries map[jobKey]*jobResultOutboxRetry
	outboxStarted bool
	outboxStop    chan struct{}
	outboxWake    chan struct{}
	outboxDone    chan struct{}

	resultLocks map[jobKey]*jobResultLock
}

type jobResultLock struct {
	mu   sync.Mutex
	refs int
}

var globalJobRegistry = &JobRegistry{jobs: make(map[jobKey]*job)}

// jobLogPruneInterval rate-limits the retention sweep. The sweep walks the
// whole log directory and stats every entry, so running it on each job start
// would make every shell call in a long session pay a growing scan; the 7-day
// retention only needs it occasionally.
const jobLogPruneInterval = 10 * time.Minute

// maybePruneJobLogs runs the retention sweep for dir at most once per interval.
// A different directory prunes immediately, so switching sessions still
// reclaims that session's stale logs without waiting out another dir's window.
func (r *JobRegistry) maybePruneJobLogs(dir string) {
	if dir == "" {
		return
	}
	now := time.Now()
	r.pruneMu.Lock()
	if r.lastPruneDir == dir && now.Sub(r.lastPruneAt) < jobLogPruneInterval {
		r.pruneMu.Unlock()
		return
	}
	r.lastPruneDir = dir
	r.lastPruneAt = now
	r.pruneMu.Unlock()
	// Kept synchronous: the rate limit above already reduces this to one
	// directory scan per interval, and running it in the background would make
	// the sweep unobservable to tests and to shutdown ordering for no measurable
	// gain on a path that is hit at most once per interval.
	pruneJobLogs(dir)
}

// commandWaitDelay bounds how long cmd.Wait keeps draining a command's I/O
// after the command's own process has exited (see cmd.WaitDelay in
// RunLocalShellCapture). Jobs do not use it: the job registry owns the command's
// output pipe itself (see collectOutput).
const commandWaitDelay = 3 * time.Second

// jobGroupPollInterval is how often a drain wait re-probes the process group. It
// is a var so tests can shorten the cadence instead of sleeping out the
// production value.
var jobGroupPollInterval = time.Second

// jobOutputDrainGrace bounds how long a job waits for its output copy to finish
// before releasing the pipe. An ordinary job sees its EOF as soon as the last
// writer exits; only a process that escaped the job's process group can still
// hold it. It is a var so tests can shrink the backstop.
var jobOutputDrainGrace = time.Second

// jobGroupMembers lists the members of a process group other than its leader.
// It backs both the drain's one-off witness sample and the stop path's
// attribution check, which re-reads the members to prove that a recorded pid
// still belongs to the group. It is a var so a test can model a process table
// that cannot be read, which no stub ps on PATH could reproduce for a group
// that is really still alive.
var jobGroupMembers = processGroupMembers

func (r *JobRegistry) start(ctx context.Context, req jobStartRequest) (*job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	chordBin, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve Chord executable for Shell job: %w", err)
	}
	chordBin, err = filepath.Abs(chordBin)
	if err != nil {
		return nil, fmt.Errorf("resolve absolute Chord executable for Shell job: %w", err)
	}
	taskID := strings.TrimSpace(TaskIDFromContext(ctx))
	taskAttempt := TaskAttemptFromContext(ctx)
	// The session directory the job belongs to scopes cancellation state and
	// travels with the completion event so a job that finishes across a session
	// switch is not delivered into the new session's transcript. It is resolved
	// before the cancellation check below: the same
	// task ID and attempt can belong to a different, replaced session.
	jobSessionDir := SessionDirFromContext(ctx)
	if jobSessionDir == "" && req.LogDir != "" {
		jobSessionDir = filepath.Dir(req.LogDir)
	}
	// Keep file I/O outside r.mu so a lock wait cannot block job_output or
	// job_list. A cancelled or rejected start can leave a gap in the sequence.
	id, err := allocateJobID(ctx, jobSessionDir)
	if err != nil {
		return nil, fmt.Errorf("allocate background job id: %w", err)
	}
	// Migrate and validate the session ID floor before pruning any legacy logs;
	// a failed migration must not destroy the records needed to retry it.
	r.maybePruneJobLogs(req.LogDir)
	var (
		logWriter *rotatingJobLog
		logPath   string
	)
	if req.LogDir != "" {
		logPath = jobLogFilePath(req.LogDir, id)
		sessionDir := filepath.Dir(req.LogDir)
		writer, err := openRotatingJobLog(sessionDir, logPath)
		if err != nil {
			return nil, fmt.Errorf("creating log file: %w", err)
		}
		logWriter = writer
	}
	r.mu.Lock()
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		if logWriter != nil {
			_ = logWriter.Close()
			_ = os.Remove(logPath)
		}
		return nil, err
	}
	if _, retired := r.retiredSessions[jobSessionDir]; retired {
		r.mu.Unlock()
		if logWriter != nil {
			_ = logWriter.Close()
			_ = os.Remove(logPath)
		}
		return nil, fmt.Errorf("session is switching; refusing to start a background job")
	}
	if taskID != "" && taskAttempt != 0 {
		if r.cancelledTasks[TaskAttempt{TaskID: taskID, Attempt: taskAttempt, SessionDir: jobSessionDir}] > 0 {
			r.mu.Unlock()
			if logWriter != nil {
				_ = logWriter.Close()
				_ = os.Remove(logPath)
			}
			return nil, fmt.Errorf("task %s attempt %d was cancelled; refusing to start a background job", taskID, taskAttempt)
		}
	}
	r.evictFinishedLocked()
	if len(r.jobs) >= maxJobs {
		r.mu.Unlock()
		if logWriter != nil {
			_ = logWriter.Close()
			_ = os.Remove(logPath)
		}
		return nil, fmt.Errorf("maximum number of background jobs (%d) reached; wait for or kill a job first", maxJobs)
	}
	j := &job{
		ID:           id,
		AgentID:      AgentIDFromContext(ctx),
		TaskID:       taskID,
		TaskAttempt:  taskAttempt,
		SessionDir:   jobSessionDir,
		eventSender:  EventSenderFromContext(ctx),
		Command:      req.Command,
		Description:  req.Description,
		LogFile:      logPath,
		StartedAt:    time.Now(),
		status:       jobStatusRunning,
		detached:     req.Detached,
		searchKind:   req.SearchKind,
		workDir:      req.Workdir,
		cancelCh:     make(chan string, 1),
		done:         make(chan struct{}),
		settled:      make(chan struct{}),
		groupPending: make(chan struct{}),
		logWriter:    logWriter,
	}
	j.MaxRuntimeSec = req.TimeoutSec
	st := shell.ParseShellType(req.ShellType)
	binary, args := shell.GetShellCommand(st, req.Command)
	cmd := exec.Command(binary, args...)
	configureCommandProcessGroup(cmd)
	if req.Workdir != "" {
		cmd.Dir = req.Workdir
	}
	outputBuf := newTailWriter(maxOutputBytes)
	j.output = outputBuf
	// The job owns the command's combined output pipe instead of handing the
	// writers to cmd.Wait: a descendant that outlives the direct command keeps
	// feeding the job's window and diagnostic log, where cmd.WaitDelay would
	// have cut the copy off three seconds after the direct process exited.
	pipeRead, pipeWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		r.mu.Unlock()
		if logWriter != nil {
			_ = logWriter.Close()
			_ = os.Remove(logPath)
		}
		return nil, fmt.Errorf("creating command output pipe: %w", pipeErr)
	}
	j.outputPipeRead = pipeRead
	j.outputPipeWrite = pipeWrite
	cmd.Stdout = pipeWrite
	cmd.Stderr = pipeWrite
	// Jobs are intentionally non-interactive. Leaving Stdin nil makes Go
	// connect the child process to the null device instead of the TUI stdin.
	cmd.Env = shellSpawnEnv(req.ReadOnlyShell)
	cmd.Env = appendEnvOverride(cmd.Env, notify.BinaryEnv, notify.BinaryEnv+"="+chordBin)
	if issuer := NotifyIssuerFromContext(ctx); issuer != nil {
		ownerID := strings.TrimSpace(taskID)
		if ownerID == "" {
			ownerID = identity.MainAgentID
		}
		sessionEpoch, hasEpoch := SessionEpochFromContext(ctx)
		var capability notify.Capability
		issueErr := errors.New("tool context carries no session epoch")
		if hasEpoch {
			capability, issueErr = issuer.Issue(notify.CapabilityBinding{
				RuntimeID:    RuntimeIDFromContext(ctx),
				SessionDir:   jobSessionDir,
				SessionEpoch: sessionEpoch,
				OwnerID:      ownerID,
				TaskID:       taskID,
				Attempt:      taskAttempt,
				SourceJob:    id,
			})
		}
		if issueErr != nil {
			j.closeOutputPipes()
			r.mu.Unlock()
			if logWriter != nil {
				_ = logWriter.Close()
				_ = os.Remove(logPath)
			}
			return nil, fmt.Errorf("issue script notification capability: %w", issueErr)
		}
		j.notifyCapability = &capability
		j.notifyIssuer = issuer
		cmd.Env = appendEnvOverride(cmd.Env, notify.EndpointEnv, notify.EndpointEnv+"="+capability.Endpoint)
		cmd.Env = appendEnvOverride(cmd.Env, notify.TokenEnv, notify.TokenEnv+"="+capability.Token)
	} else {
		// Without an issuer this runtime cannot receive notifications; an
		// inherited endpoint and token would point the job at another runtime.
		cmd.Env = removeEnvKeys(cmd.Env, notify.EndpointEnv, notify.TokenEnv)
	}
	j.cmd = cmd
	r.jobs[keyForJob(jobSessionDir, id)] = j
	r.mu.Unlock()

	go r.run(j)
	log.Debugf("job started id=%v command=%v max_runtime_sec=%v detached=%v agent_id=%v", id, req.Command, j.MaxRuntimeSec, req.Detached, j.AgentID)
	return j, nil
}

func (r *JobRegistry) run(j *job) {
	cmd := j.cmd
	read := j.outputPipeRead
	if err := cmd.Start(); err != nil {
		j.closeOutputPipes()
		r.finish(j, jobStatusFailed, "failed to start", fmt.Errorf("starting command: %w", err))
		return
	}
	// Only the command and its descendants may hold the write end now: keeping
	// our own copy open would hide the EOF that ends the output copy.
	_ = j.outputPipeWrite.Close()
	j.outputPipeWrite = nil

	collectorDone := make(chan struct{})
	go func() {
		defer close(collectorDone)
		j.collectOutput(read)
	}()

	waitCh := waitForCommand(cmd)
	var deadline <-chan time.Time
	var timer *time.Timer
	if j.MaxRuntimeSec > 0 {
		timer = time.NewTimer(time.Duration(j.MaxRuntimeSec) * time.Second)
		deadline = timer.C
	}
	status, detail, err := r.awaitJob(j, waitCh, deadline)
	if timer != nil {
		timer.Stop()
	}
	// Give the copy its EOF first; closing the read end is only the backstop for
	// a writer that escaped the job's process group.
	stopOutputCollector(read, collectorDone)
	if status == jobStatusFailed {
		// The model-facing failure text is composed from the retained window:
		// the non-interactive diagnostics, the build-failure guidance and the
		// "Relevant output" snippet all read it. It is composed again here,
		// after the copy drained, because the composition at the exit signal
		// can read a window the reaped process has already filled without the
		// copy having caught up with it.
		if rawErr, finished := waitCh.result(); finished && rawErr != nil {
			err = j.formatRuntimeError(rawErr)
		}
	}
	r.finish(j, status, detail, err)
}

// awaitJob drives the job's two-phase lifecycle. Phase one ends when the direct
// command is reaped; phase two ends when its process group is drained. A cancel
// or the deadline may arrive in either phase and tears the whole group down
// through one shared stop protocol.
func (r *JobRegistry) awaitJob(j *job, waitCh *commandWait, deadline <-chan time.Time) (jobStatus, string, error) {
	select {
	case reason := <-j.cancelCh:
		return r.stopJob(j, waitCh, reason, false)
	case <-deadline:
		return r.stopJob(j, waitCh, jobTimeoutReason(j), true)
	case <-waitCh.done:
	}
	exitErr, _ := waitCh.result()
	if !tracksProcessGroups {
		return exitOutcome(j, exitErr, false)
	}
	pgid := j.commandProcessGroupID()
	if alive, _ := processGroupAlive(pgid); !alive {
		return exitOutcome(j, exitErr, false)
	}
	// The direct command is gone but descendants that inherited its process
	// group are not: they keep this job running and keep it killable. Publishing
	// this boundary is what lets a foreground caller promote the job instead of
	// blocking the turn until they exit on their own.
	j.publishGroupPending()
	return r.awaitGroupDrain(j, waitCh, deadline, exitErr, pgid)
}

// awaitGroupDrain waits for the process group of an already-reaped command to
// empty out. The group's membership is the job's liveness signal: every member
// inherited the group from the command, so the job stays active while the group
// answers at all. The member listing taken here is the witness a later stop
// checks before signalling, not liveness evidence — a descendant forked after
// this sample is not in it.
func (r *JobRegistry) awaitGroupDrain(j *job, waitCh *commandWait, deadline <-chan time.Time, exitErr error, pgid int) (jobStatus, string, error) {
	if members := jobGroupMembers(pgid); len(members) > 0 {
		j.setGroupWitness(members)
	} else {
		log.Warnf("job %s process group pgid=%d has no member witness; a stop will not signal it", j.ID, pgid)
	}
	ticker := time.NewTicker(jobGroupPollInterval)
	defer ticker.Stop()
	probeReported := false
	for {
		alive, known := processGroupAlive(pgid)
		if !alive {
			return exitOutcome(j, exitErr, true)
		}
		if !known && !probeReported {
			probeReported = true
			log.Warnf("job %s process group probe inconclusive pgid=%d; treating the group as still running", j.ID, pgid)
		}
		select {
		case reason := <-j.cancelCh:
			return r.stopJob(j, waitCh, reason, false)
		case <-deadline:
			return r.stopJob(j, waitCh, jobTimeoutReason(j), true)
		case <-ticker.C:
		}
	}
}

// stopJob terminates the job's process group after a cancel or the deadline and
// renders the terminal state. A stop that was not needed — the command finished
// on its own before the request landed — keeps the command's real exit status
// instead of overwriting it with a kill that lost the race.
func (r *JobRegistry) stopJob(j *job, waitCh *commandWait, reason string, timeout bool) (jobStatus, string, error) {
	// When the command had already exited, its own exit status is a fact the
	// terminal state has to carry: the stop then targeted only the descendants it
	// left behind, and the notice must not read as if the command itself was
	// killed. When the stop killed the command itself, that status is not a
	// user-facing fact and no note is added.
	stop := stopJobProcessGroup(j, waitCh)
	if stop.sessionCleanupUnsafe {
		j.mu.Lock()
		j.stopUnsafeToForget = true
		j.mu.Unlock()
	}
	if stop.outcome == jobGroupStopUnneeded {
		exitErr, _ := waitCh.result()
		return exitOutcome(j, exitErr, false)
	}
	notes := make([]string, 0, 2)
	if stop.leaderReapedBefore {
		exitErr, _ := waitCh.result()
		notes = append(notes, "the command had already exited with "+exitDetailText(exitErr))
	}
	if stop.outcome == jobGroupStopUnconfirmed {
		notes = append(notes, stopUnconfirmedNote(tracksProcessGroups))
	}
	detail := strings.Join(append([]string{reason}, notes...), "; ")
	err := fmt.Errorf("command %s", detail)
	if timeout && !stop.leaderReapedBefore {
		// A timeout otherwise invites an unchanged, equally slow re-run: the
		// model cannot see the deadline it hit, so steer the next step. The
		// guidance does not fit a stop that only had to clean up descendants.
		err = fmt.Errorf("%w\n%s", err, shellTimeoutGuidance)
	}
	return jobStatusKilled, detail, err
}

// jobGroupStop is how one process-group teardown ended.
type jobGroupStop struct {
	outcome jobGroupStopOutcome
	// leaderReapedBefore marks a stop that arrived after the direct command had
	// already been reaped, so it only had descendants to stop.
	leaderReapedBefore bool
	// sessionCleanupUnsafe means the process state is not settled enough to
	// forget this job when switching sessions.
	sessionCleanupUnsafe bool
}

type jobGroupStopOutcome uint8

const (
	// jobGroupStopUnneeded: the group was already gone when the stop was
	// considered, so the command's own result stands.
	jobGroupStopUnneeded jobGroupStopOutcome = iota
	// jobGroupStopDrained: a signal was sent and the group was confirmed empty.
	jobGroupStopDrained
	// jobGroupStopUnconfirmed: the group still answered at the end of the grace
	// budget, could not be attributed to this job at all, or the platform has no
	// process groups to confirm. Callers must disclose that instead of reporting
	// a clean stop.
	jobGroupStopUnconfirmed
)

// stopUnconfirmedNote renders an unconfirmed stop in the terms of the platform
// that produced it: where process groups are tracked, the group itself could
// not be confirmed exited; where they are not, only the direct process could be
// stopped and the descendants it left behind cannot be observed at all.
func stopUnconfirmedNote(tracksGroups bool) string {
	if tracksGroups {
		return "the process group could not be confirmed exited"
	}
	return "this platform does not track process groups, so the command's descendants could not be stopped"
}

// stopJobProcessGroup sends SIGTERM to the job's process group, escalates to
// SIGKILL after killGracePeriod and waits for both the direct command and the
// group to settle. The group's own state decides when that wait is over: a
// reaped direct command says nothing about the descendants it left behind, and
// an ignored SIGTERM has to escalate.
func stopJobProcessGroup(j *job, waitCh *commandWait) jobGroupStop {
	leaderReaped := waitCh.isDone()
	if !tracksProcessGroups {
		// Without a process-group primitive only the direct process can be
		// signalled, and the command's descendants are not tracked at all: their
		// fate is unobservable, so a stop that had to kill the direct process
		// reports unconfirmed instead of claiming a clean teardown.
		if leaderReaped {
			return jobGroupStop{outcome: jobGroupStopUnneeded, leaderReapedBefore: true}
		}
		_ = forceTerminateCommandProcessGroup(j.cmd)
		if !waitForCommandExit(waitCh, killGracePeriod) {
			log.Warnf("job %s direct process did not exit within %s of the stop; its descendants are untracked on this platform", j.ID, killGracePeriod)
			return jobGroupStop{outcome: jobGroupStopUnconfirmed, sessionCleanupUnsafe: true}
		}
		return jobGroupStop{outcome: jobGroupStopUnconfirmed}
	}

	pgid := j.commandProcessGroupID()
	members := stopWitness(j, leaderReaped)
	stop := jobGroupStop{leaderReapedBefore: leaderReaped}
	if alive, _ := processGroupAlive(pgid); !alive {
		stop.outcome = jobGroupStopUnneeded
		return stop
	}
	if leaderReaped && len(members) == 0 {
		// No witness was ever recorded for this group (the member scan came
		// back empty), so a live group number cannot be attributed to this job:
		// it may have been recycled into an unrelated group, and signalling it
		// would hit a stranger. Report the stop as unconfirmed instead.
		log.Warnf("job %s not signalling process group pgid=%d: no descendant witness was recorded", j.ID, pgid)
		stop.outcome = jobGroupStopUnconfirmed
		stop.sessionCleanupUnsafe = true
		return stop
	}
	if groupAttributionLost(pgid, leaderReaped, members) {
		// No recorded member is still in this group, so the live group number
		// may have been recycled into an unrelated one: a signal there would hit
		// a stranger.
		log.Warnf("job %s not signalling process group pgid=%d: no recorded member is still in the group", j.ID, pgid)
		stop.outcome = jobGroupStopUnconfirmed
		stop.sessionCleanupUnsafe = true
		return stop
	}
	if err := terminateCommandProcessGroup(j.cmd); err != nil && processGroupAlreadyGone(err) {
		// The group vanished between the probe and the signal.
		stop.outcome = jobGroupStopDrained
		return stop
	}
	if waitForGroupSettle(waitCh, pgid, killGracePeriod) {
		stop.outcome = jobGroupStopDrained
		return stop
	}
	if groupAttributionLost(pgid, leaderReaped, members) {
		log.Warnf("job %s not escalating to SIGKILL for pgid=%d: no recorded member is still in the group", j.ID, pgid)
		stop.outcome = jobGroupStopUnconfirmed
		stop.sessionCleanupUnsafe = true
		return stop
	}
	_ = forceTerminateCommandProcessGroup(j.cmd)
	if waitForGroupSettle(waitCh, pgid, killGracePeriod) {
		stop.outcome = jobGroupStopDrained
		return stop
	}
	stop.outcome = jobGroupStopUnconfirmed
	stop.sessionCleanupUnsafe = true
	return stop
}

// stopWitness returns the descendant witness a stop checks against. It is only
// meaningful once the direct command has been reaped; while the command still
// runs the group is by definition this job's, so no witness is used and the
// signals are sent unconditionally. Only the witness recorded while the group
// was still known to be this job's counts: sampling the process table at stop
// time would take whatever now answers to a recycled group number as this job's
// identity, and signal a stranger's group.
func stopWitness(j *job, leaderReaped bool) []int {
	if !leaderReaped {
		return nil
	}
	return j.recordedWitness()
}

// waitForGroupSettle waits up to budget for the process group to empty after a
// signal and reports whether it drained. The direct command must be reaped as
// well: a command that left its group (setsid) would otherwise be reported
// stopped while it still runs.
func waitForGroupSettle(waitCh *commandWait, pgid int, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for {
		if alive, _ := processGroupAlive(pgid); !alive {
			return waitForCommandExit(waitCh, time.Until(deadline))
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		time.Sleep(min(jobGroupPollInterval, remaining))
	}
}

// waitForCommandExit waits up to budget for the direct command to be reaped.
func waitForCommandExit(waitCh *commandWait, budget time.Duration) bool {
	if waitCh.isDone() {
		return true
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-waitCh.done:
		return true
	case <-timer.C:
		return false
	}
}

// groupAttributionLost reports whether the live group pgid can no longer be
// attributed to this job. It is only answerable once the direct command has been
// reaped: while the command still runs the group is by definition this job's.
// An empty witness is not proof either — it means the member list could not be
// collected — so the caller keeps the conservative reading.
//
// A recorded member ties the group to this job only while it is still in that
// group: a process that leaves on purpose (setsid, setpgid) is outside the job
// again, and its pid staying alive says nothing about who owns the group number
// now. The member list is therefore re-read here instead of trusting liveness.
// Once no recorded member is still in the group, the group may have been
// recycled, or it may hold a descendant that was forked after the witness was
// recorded, and nothing available here tells the two apart. The answer is
// therefore used to withhold signals, never to end the job: the job stays active
// while the group answers at all (see awaitGroupDrain), and a stop with no
// attributable member reports itself unconfirmed instead of signalling a group
// number that may have been recycled.
func groupAttributionLost(pgid int, leaderReaped bool, members []int) bool {
	if !leaderReaped || len(members) == 0 {
		return false
	}
	current := jobGroupMembers(pgid)
	for _, pid := range members {
		if slices.Contains(current, pid) {
			return false
		}
	}
	return true
}

// exitOutcome renders the terminal state of a job whose own command decided the
// result. groupDrained marks that descendants outlived the command, so the
// status says the group drained instead of implying anything about how those
// descendants exited.
func exitOutcome(j *job, rawErr error, groupDrained bool) (jobStatus, string, error) {
	if rawErr == nil {
		return jobStatusCompleted, exitDetailLine("exit code 0", groupDrained), nil
	}
	j.mu.Lock()
	j.rawExitErr = rawErr
	j.mu.Unlock()
	return jobStatusFailed, exitDetailLine(shortExitDetail(rawErr), groupDrained), j.formatRuntimeError(rawErr)
}

func exitDetailLine(detail string, groupDrained bool) string {
	if groupDrained {
		return detail + "; the process group drained"
	}
	return detail
}

func exitDetailText(err error) string {
	if err == nil {
		return "exit code 0"
	}
	return shortExitDetail(err)
}

func jobTimeoutReason(j *job) string {
	return fmt.Sprintf("timed out after %ds", j.MaxRuntimeSec)
}

// commandProcessGroupID returns the process group the command runs in. The
// command leads its own session (Setsid), so the group id is its pid.
func (j *job) commandProcessGroupID() int {
	if j.cmd == nil || j.cmd.Process == nil {
		return 0
	}
	return j.cmd.Process.Pid
}

// publishGroupPending closes the phase boundary exactly once, when the direct
// command has been reaped while its process group still holds descendants.
func (j *job) publishGroupPending() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.groupPendingClosed {
		return
	}
	j.groupPendingClosed = true
	close(j.groupPending)
}

// groupPendingSignal returns the boundary channel a foreground caller waits on
// to promote the job. It is never nil: a boundary already published shows up as
// an already-closed channel.
func (j *job) groupPendingSignal() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.groupPending
}

func (j *job) setGroupWitness(members []int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.groupWitness = members
}

func (j *job) recordedWitness() []int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.groupWitness
}

// collectOutput copies the command's combined stdout/stderr into the job's
// retained window and diagnostic log until every writer closes the pipe. run
// owns this goroutine rather than cmd.Wait, so descendants that outlive the
// command keep feeding the job.
func (j *job) collectOutput(read *os.File) {
	defer read.Close()
	writers := make([]io.Writer, 0, 2)
	if j.logWriter != nil {
		writers = append(writers, j.logWriter)
	}
	writers = append(writers, j.output)
	_, _ = io.Copy(io.MultiWriter(writers...), read)
}

// stopOutputCollector waits for the output copy to finish on its own EOF, then
// releases the read end so a writer that escaped the job's process group
// (setsid) cannot wedge the job on a pipe it still holds.
func stopOutputCollector(read *os.File, done <-chan struct{}) {
	select {
	case <-done:
		return
	case <-time.After(jobOutputDrainGrace):
	}
	_ = read.Close()
	select {
	case <-done:
	case <-time.After(jobOutputDrainGrace):
		log.Warnf("job output collector did not stop after its pipe was closed")
	}
}

// closeOutputPipes releases the job's pipe ends. Only the failed-start path
// needs it: once the command runs, run hands the read end to the collector and
// closes the parent's write end.
func (j *job) closeOutputPipes() {
	if j.outputPipeRead != nil {
		_ = j.outputPipeRead.Close()
		j.outputPipeRead = nil
	}
	if j.outputPipeWrite != nil {
		_ = j.outputPipeWrite.Close()
		j.outputPipeWrite = nil
	}
}

// finish records the terminal state, wakes any waiter, and delivers the
// completion notification when the job completed while detached. Detaching and
// finishing share j.mu, so a job cannot both complete as foreground and notify.
// A detached job's notification stays pending (see JobState.PendingWake) until
// the consuming agent acks it with AckJobFinishedNotification.
func (r *JobRegistry) finish(j *job, status jobStatus, detail string, exitErr error) {
	unlockResult := r.lockJobResult(keyForJob(j.SessionDir, j.ID))
	j.mu.Lock()
	if j.finished {
		j.mu.Unlock()
		unlockResult()
		return
	}
	defer j.finishSettlement()
	if j.notifyIssuer != nil && j.notifyCapability != nil {
		j.notifyIssuer.Revoke(*j.notifyCapability)
		j.notifyCapability = nil
	}
	j.finished = true
	j.finishedAt = time.Now()
	j.status = status
	j.detail = detail
	j.exitErr = exitErr
	notify := j.detached
	retain := j.retainResult
	// A retained parent-cancel result still travels through the completion
	// event path: the handler persists it as a mailbox row without waking the
	// cancelled task. The flags keep a suppressed notification distinct from
	// a lost result.
	deliver := notify || retain
	j.notifyPending = deliver && j.eventSender != nil
	j.outboxPending = deliver
	// A recorded user stop only counts when the kill actually took effect: a
	// process that exited on its own between the stop request and the cancel
	// being consumed finishes as completed, and must neither be reported to the
	// model as a user stop nor lose its completion toast.
	userStopped := j.stopOrigin == jobStopOriginUser && status == jobStatusKilled
	parentCancelled := j.stopOrigin == jobStopOriginParentCancel
	consumed := j.resultConsumed
	j.mu.Unlock()
	sender := j.eventSender
	if deliver && sender == nil {
		// A detached or retained job that finished without a sender would
		// silently lose its result, and the model would wait forever on a
		// notification that can never arrive. Log it so the missing wiring is
		// diagnosable. Emit it before closing done: a caller that joins on done
		// must be guaranteed the run goroutine has no more log writes to make.
		log.Warnf("job finished with no event sender id=%v agent_id=%v status=%v retain=%v", j.ID, j.AgentID, status, retain)
	}
	close(j.done)
	if j.logWriter != nil {
		_ = j.logWriter.Close()
	}
	if !deliver || consumed {
		j.mu.Lock()
		j.outboxPending = false
		j.notifyPending = false
		j.mu.Unlock()
		unlockResult()
		return
	}
	statusText := j.statusText()
	payload := &JobFinishedPayload{
		BackgroundID:    j.ID,
		AgentID:         j.AgentID,
		TaskID:          j.TaskID,
		TaskAttempt:     j.TaskAttempt,
		SessionDir:      j.SessionDir,
		Status:          statusText,
		Message:         j.completionMessage(status, statusText),
		UserStopped:     userStopped,
		RetainForOwner:  retain,
		ParentCancelled: parentCancelled,
	}
	// The durable outbox row is committed before the agent can claim or ack the
	// completion: a crash after this point leaves the full payload recoverable,
	// and a failed commit keeps the notification pending instead of losing it.
	if err := r.commitJobResultOutbox(payload); err != nil {
		r.deferJobResultOutbox(payload, sender, err)
		unlockResult()
		return
	}
	j.mu.Lock()
	j.outboxPending = false
	j.mu.Unlock()
	unlockResult()
	if sender != nil {
		sender.SendAgentEvent(EventBackgroundObjectFinished, j.AgentID, payload)
	}
}

type jobResultOutboxRetry struct {
	payload *JobFinishedPayload
	sender  EventSender
	delay   time.Duration
	halted  bool
}

var errJobSessionSwitchNotSettled = errors.New("session jobs did not reach a safe settled state before the switch")

const (
	jobResultOutboxRetryInitialDelay = 100 * time.Millisecond
	jobResultOutboxRetryMaxDelay     = 30 * time.Second
)

// commitJobResultOutbox follows the user-approved storage policy: a detached
// job whose session directory is known must have a durable result row before
// its completion event exists. A sessionless test or legacy job keeps the
// in-memory event path because there is no durable owner to restore into.
func (r *JobRegistry) commitJobResultOutbox(payload *JobFinishedPayload) error {
	if payload == nil || strings.TrimSpace(payload.SessionDir) == "" {
		return nil
	}
	_, err := WriteJobResultOutbox(payload)
	return err
}

func (r *JobRegistry) deferJobResultOutbox(payload *JobFinishedPayload, sender EventSender, err error) {
	if payload == nil {
		return
	}
	jobID := payload.EffectiveID()
	log.Warnf("job result outbox commit failed; keeping completion pending job_id=%v task_id=%v attempt=%v error=%v", jobID, payload.TaskID, payload.TaskAttempt, err)
	if jobID == "" {
		return
	}
	r.outboxMu.Lock()
	if r.outboxRetries == nil {
		r.outboxRetries = make(map[jobKey]*jobResultOutboxRetry)
	}
	key := keyForJobResult(payload)
	if _, ok := r.outboxRetries[key]; !ok {
		r.outboxRetries[key] = &jobResultOutboxRetry{payload: payload, sender: sender, delay: jobResultOutboxRetryInitialDelay}
	}
	r.startOutboxRetrierLocked()
	wake := r.outboxWake
	r.outboxMu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (r *JobRegistry) startOutboxRetrierLocked() {
	if r.outboxStarted {
		return
	}
	r.outboxStarted = true
	r.outboxStop = make(chan struct{})
	r.outboxWake = make(chan struct{}, 1)
	r.outboxDone = make(chan struct{})
	go r.retryJobResultOutboxLoop(r.outboxStop, r.outboxWake, r.outboxDone)
}

// retryJobResultOutboxLoop retries failed commits for the life of the process.
// It never drops an entry on a storage error; a same-key payload conflict is
// halted (fail closed) but still keeps the completion pending.
func (r *JobRegistry) retryJobResultOutboxLoop(stop <-chan struct{}, wake <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		delay, any := r.nextJobResultOutboxDelay()
		if !any {
			delay = time.Hour
		}
		timer.Reset(delay)
		select {
		case <-stop:
			return
		case <-wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
			r.retryJobResultOutboxOnce()
		}
	}
}

func (r *JobRegistry) nextJobResultOutboxDelay() (time.Duration, bool) {
	r.outboxMu.Lock()
	defer r.outboxMu.Unlock()
	var delay time.Duration
	any := false
	for _, entry := range r.outboxRetries {
		if entry == nil || entry.halted {
			continue
		}
		any = true
		if delay == 0 || entry.delay < delay {
			delay = entry.delay
		}
	}
	return delay, any
}

func (r *JobRegistry) retryJobResultOutboxOnce() {
	r.outboxMu.Lock()
	entries := make(map[jobKey]*jobResultOutboxRetry, len(r.outboxRetries))
	maps.Copy(entries, r.outboxRetries)
	r.outboxMu.Unlock()
	for key, entry := range entries {
		if entry == nil || entry.payload == nil || entry.halted {
			continue
		}
		unlockResult := r.lockJobResult(key)
		r.outboxMu.Lock()
		current := r.outboxRetries[key]
		r.outboxMu.Unlock()
		if current != entry {
			unlockResult()
			continue
		}
		if j, ok := r.get(key.sessionDir, key.id); ok {
			j.mu.Lock()
			consumed := j.resultConsumed
			j.mu.Unlock()
			if consumed {
				r.outboxMu.Lock()
				delete(r.outboxRetries, key)
				r.outboxMu.Unlock()
				unlockResult()
				continue
			}
		}
		if _, err := WriteJobResultOutbox(entry.payload); err != nil {
			log.Warnf("job result outbox commit still failing; keeping completion pending job_id=%v error=%v", key.id, err)
			_, conflict := errors.AsType[*JobResultOutboxConflictError](err)
			r.outboxMu.Lock()
			if current := r.outboxRetries[key]; current != nil {
				if conflict {
					current.halted = true
				} else {
					current.delay = min(current.delay*2, jobResultOutboxRetryMaxDelay)
				}
			}
			r.outboxMu.Unlock()
			unlockResult()
			continue
		}
		if j, ok := r.get(key.sessionDir, key.id); ok {
			j.mu.Lock()
			j.outboxPending = false
			j.mu.Unlock()
		}
		r.outboxMu.Lock()
		delete(r.outboxRetries, key)
		r.outboxMu.Unlock()
		unlockResult()
		if entry.sender != nil {
			entry.sender.SendAgentEvent(EventBackgroundObjectFinished, entry.payload.AgentID, entry.payload)
		}
	}
}

func (r *JobRegistry) stopOutboxRetrier() {
	r.outboxMu.Lock()
	if !r.outboxStarted {
		r.outboxMu.Unlock()
		return
	}
	stop, done := r.outboxStop, r.outboxDone
	r.outboxStarted = false
	r.outboxStop, r.outboxWake, r.outboxDone = nil, nil, nil
	r.outboxMu.Unlock()
	close(stop)
	<-done
}

// detach converts a still-running foreground job into a background one and
// reports whether the caller should hand back a job handle. It returns false
// when the job already finished, in which case the caller must render the
// terminal result instead.
func (j *job) detach() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.finished {
		return false
	}
	j.detached = true
	return true
}

// beginStop is the shared core of requestCancel and stopByUser: it marks a
// live job as stopping and delivers the cancel reason without waiting. origin
// records who asked for the stop; empty leaves the recorded origin untouched.
// setDetached overwrites j.detached in the same critical section when
// non-nil, so the canceller goroutine can never observe a half-applied stop.
func (j *job) beginStop(reason string, origin jobStopOrigin, setDetached *bool, retain bool) bool {
	j.mu.Lock()
	if j.finished {
		j.mu.Unlock()
		return false
	}
	if j.status == jobStatusRunning {
		j.status = jobStatusStopping
	}
	if origin != "" {
		j.stopOrigin = origin
	}
	if setDetached != nil {
		j.detached = *setDetached
	}
	if retain {
		j.retainResult = true
	}
	j.mu.Unlock()
	select {
	case j.cancelCh <- reason:
	default:
	}
	return true
}

// requestCancel signals cancellation without waiting. notify controls whether
// the eventual terminal state is delivered as an asynchronous notification:
// a session switch or an agent stop cancels jobs whose completion would be
// delivered into a transcript that is going away, so those suppress the wakeup.
//
// It assigns j.detached outright rather than only clearing it, so a cancel that
// suppresses the notification also cancels an earlier promotion's promise to
// notify. That is deliberate last-writer-wins: the terminal state is delivered
// as a foreground result or not at all, never twice, and never to a session
// that no longer owns the job. An operator-initiated job_kill uses stopByUser
// instead: it keeps the result and reports the user stop.
func (j *job) requestCancel(reason string, notify, retain bool) bool {
	origin := jobStopOrigin("")
	if retain {
		origin = jobStopOriginParentCancel
	}
	return j.beginStop(reason, origin, &notify, retain)
}

// stopByUser is the operator-initiated stop. Unlike requestCancel it never
// touches j.detached: only an already-detached job needs an asynchronous
// completion notification, while a job still owned by a waiting foreground
// shell call is reported to the model through that tool result. Setting the
// user stop origin lets finish() mark the completion event so the agent can
// suppress the redundant toast while still delivering the result.
func (j *job) stopByUser(reason string) bool {
	return j.beginStop(reason, jobStopOriginUser, nil, false)
}

// finishedTime reports when a terminal job finished. The finished flag and the
// timestamp come from one critical section, so eviction ordering never mixes a
// finished flag from one instant with a zero timestamp from another.
// evictableFinishedTime reports when a job finished, for jobs eviction may
// drop. A finished job whose completion notification is still pending is not
// evictable: it keeps headless running_jobs above zero until the agent
// acknowledges the notification.
func (j *job) evictableFinishedTime() (time.Time, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.finished || j.notifyPending || j.outboxPending {
		return time.Time{}, false
	}
	return j.finishedAt, true
}

func (j *job) isFinished() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.finished
}

func (j *job) unsafeToForgetAfterStop() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stopUnsafeToForget
}

func (j *job) settlementComplete() bool {
	if j.settled == nil {
		return j.isFinished()
	}
	select {
	case <-j.settled:
		return true
	default:
		return false
	}
}

func (j *job) finishSettlement() {
	if j.settled != nil {
		close(j.settled)
	}
}

// isKilled reports whether the job's terminal state is a kill (deadline or
// explicit cancellation), so callers can skip notes that would contradict the
// kill error without reading the mutex-guarded status directly.
func (j *job) isKilled() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status == jobStatusKilled
}

// statusText is the model-facing terminal status of the job.
func (j *job) statusText() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.statusTextLocked()
}

// statusTextLocked renders the status line; callers must hold j.mu.
func (j *job) statusTextLocked() string {
	switch j.status {
	case jobStatusCompleted:
		// The detail is the exit fact plus whether descendants were still
		// draining when the command itself exited: "exit code 0" alone is the
		// ordinary case, and the drained marker is the one fact the model cannot
		// infer from the code.
		return "completed (" + j.detail + ")"
	case jobStatusFailed:
		if j.detail != "" {
			return "failed (" + j.detail + ")"
		}
		return "failed"
	case jobStatusKilled:
		if j.detail != "" {
			return "killed (" + j.detail + ")"
		}
		return "killed"
	default:
		return string(j.status)
	}
}

// statusLineWithSearchNotice returns the job_output status line and, for a
// failed standalone grep/rg that produced no output, the shared explanation.
// Both come from one locked snapshot: reading them under separate locks would
// let the job finish in between and print "failed (exit code 1)" without the
// notice. The output window is read only after the snapshot has proven the job
// terminal, when its collector has already stopped writing.
func (j *job) statusLineWithSearchNotice() (string, string) {
	j.mu.Lock()
	statusText := j.statusTextLocked()
	kind, rawExitErr := j.searchKind, j.rawExitErr
	failed := j.finished && j.status == jobStatusFailed
	j.mu.Unlock()
	if !failed {
		return statusText, ""
	}
	if _, ok := searchNoMatchCandidate(kind, rawExitErr); !ok {
		return statusText, ""
	}
	return statusText, searchNoMatchNotice(kind, rawExitErr, j.rawOutput())
}

func (j *job) state() JobState {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stateLocked()
}

// stateLocked snapshots the job while j.mu is held. completionMessage builds
// on it instead of hand-rolling its own JobState so new fields cannot drift.
func (j *job) stateLocked() JobState {
	lastOutputAt := time.Time{}
	if j.output != nil {
		// Keep the lock order consistent with displayPeek and the incremental
		// reader: job state first, then the output buffer.
		lastOutputAt = j.output.lastOutputTime()
	}
	return JobState{
		ID:            j.ID,
		AgentID:       j.AgentID,
		TaskID:        j.TaskID,
		TaskAttempt:   j.TaskAttempt,
		Description:   j.Description,
		Command:       j.Command,
		StartedAt:     j.StartedAt,
		MaxRuntimeSec: j.MaxRuntimeSec,
		Status:        string(j.status),
		FinishedAt:    j.finishedAt,
		LastOutputAt:  lastOutputAt,
		SessionDir:    j.SessionDir,
		// finish delivers a completion notification exactly when the job is
		// detached at that moment, and it can only reach an agent through the
		// sender captured at start. NotificationPending covers the window after
		// that delivery, until the agent consumes the event.
		NotifiesOnFinish:    !j.finished && j.detached && j.eventSender != nil,
		NotificationPending: j.notifyPending,
		ResultPending:       j.outboxPending,
		Reported:            j.reported,
	}
}

func (j *job) formatRuntimeError(err error) error {
	if err == nil {
		return nil
	}
	output := j.rawOutput()
	if ClassifyNonInteractiveRuntimeFailure(j.Command, err, output) != nil {
		return FormatNonInteractiveRuntimeError(NameShell, j.Command, err, output)
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return shellExitErrorForCommand(j.Command, exitErr, output, j.searchKind)
	}
	return fmt.Errorf("command error: %w", err)
}

// searchExitNotice returns the shared exit-code-1 explanation for a failed
// standalone grep/rg that produced no output. It reads the raw exit error
// recorded before formatting, so the decision never depends on the
// model-facing error text.
func (j *job) searchExitNotice() string {
	j.mu.Lock()
	kind, rawExitErr, status, finished := j.searchKind, j.rawExitErr, j.status, j.finished
	j.mu.Unlock()
	if !finished || status != jobStatusFailed {
		return ""
	}
	// Check the cheap exit facts before reading the output window: an ordinary
	// failed job must not copy a retained window of up to 10MB just to learn
	// there is nothing to explain.
	if _, ok := searchNoMatchCandidate(kind, rawExitErr); !ok {
		return ""
	}
	return searchNoMatchNotice(kind, rawExitErr, j.rawOutput())
}

func (j *job) outputString() string {
	if j == nil || j.output == nil {
		return ""
	}
	return j.output.String()
}

// rawOutput returns the retained window exactly as the process wrote it.
// Classification and error formatting must read this rather than outputString:
// the truncation notice in outputString is model-facing decoration and must
// never be matched against by build-failure or runtime-failure sniffing.
func (j *job) rawOutput() string {
	if j == nil || j.output == nil {
		return ""
	}
	return j.output.raw()
}

func (j *job) completionMessage(status jobStatus, statusText string) string {
	if j == nil {
		return ""
	}
	j.mu.Lock()
	state := j.stateLocked()
	j.mu.Unlock()
	elapsed := state.Elapsed(state.FinishedAt)
	quiet := jobQuietFieldValue(state, state.FinishedAt)
	log.Debugf("job finished id=%v status=%v elapsed=%v quiet=%v has_output=%v", j.ID, status, FormatElapsed(elapsed), FormatElapsed(state.QuietDuration(state.FinishedAt)), state.HasOutput())
	msg := fmt.Sprintf("[Background job %s finished]\n\nStatus: %s\nElapsed: %s\nQuiet: %s", j.ID, statusText, FormatElapsed(elapsed), quiet)
	if purpose := strings.TrimSpace(j.Description); purpose != "" {
		msg += "\nPurpose: " + purpose
	}
	if command := summarizeJobCommand(j.Command); command != "" {
		msg += "\nCommand: " + command
	}
	if snippet := j.relevantOutputForCompletion(); snippet != "" {
		msg += "\n\nRelevant output:\n" + snippet
	}
	if status == jobStatusFailed {
		if notice := j.searchExitNotice(); notice != "" {
			msg += "\n\n" + notice
		}
	}
	// A successful completion is informational: the model wakes with the result
	// already in hand, so pointing it at another tool only invites a redundant
	// call. A failure or kill keeps the pointer so the model can inspect the
	// diagnostic output before deciding what to do.
	if status != jobStatusCompleted {
		msg += fmt.Sprintf("\n\nRead its output with job_output(%s).", j.ID)
	}
	return msg
}

// summarizeJobCommand renders a command for a completion notification: the
// first line, length-capped so a heredoc or long pipeline cannot dominate the
// message the model wakes up to.
func summarizeJobCommand(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	if idx := strings.IndexByte(command, '\n'); idx >= 0 {
		command = strings.TrimSpace(command[:idx])
	}
	return truncateForError(command, 200)
}

// relevantOutputForCompletion renders the end of a job's output for the
// completion notification: failures and summaries land at the tail, while the
// head is usually setup noise the model has already seen.
func (j *job) relevantOutputForCompletion() string {
	if j == nil || j.output == nil {
		return ""
	}
	const maxLen = 500
	snippet, dropped, truncated := j.output.tail(maxLen)
	snippet = strings.TrimSpace(cleanJobOutputText(snippet))
	if snippet == "" {
		return ""
	}
	var prefix string
	if dropped > 0 {
		prefix += fmt.Sprintf("(earlier output dropped from the buffer: %d bytes)\n", dropped)
	}
	if truncated {
		prefix += fmt.Sprintf("...(showing the last %d bytes)\n", maxLen)
	}
	return prefix + snippet
}

// readerStateLocked returns the reader's cursor and streak, creating it on
// first read. Callers must hold j.mu.
func (j *job) readerStateLocked(reader string) *jobReaderState {
	if j.readers == nil {
		j.readers = make(map[string]*jobReaderState, 2)
	}
	state, ok := j.readers[reader]
	if !ok {
		state = &jobReaderState{}
		j.readers[reader] = state
	}
	return state
}

// readIncremental returns output produced since this reader's previous read,
// and how many bytes it missed because they had already fallen out of the
// window. The cursor read and commit share one critical section: job_output
// advertises itself as concurrency-safe, so two batched reads by the same
// reader must each claim a disjoint window instead of replaying or dropping
// one. Readers do not consume from each other: each has its own cursor.
func (j *job) readIncremental(reader string) (string, int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	state := j.readerStateLocked(reader)
	chunk, next, dropped := j.output.readFrom(state.offset)
	state.offset = next
	return chunk, dropped
}

// noteReadOutcome increments this reader's consecutive no-new-output streak and
// returns it. Callers pass false for a read that produced bytes, and for
// blocking waits (output/exit), which are legitimate renewals rather than
// polling. The streak is per reader, so one agent's polling cannot refuse
// another's first read.
func (j *job) noteReadOutcome(reader string, noNewBytes bool) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	state := j.readerStateLocked(reader)
	if noNewBytes {
		state.noProgressReads++
	} else {
		state.noProgressReads = 0
	}
	return state.noProgressReads
}

// noteExitWaitOutcome tracks one reader's consecutive timed-out exit waits. A
// read that produced output, or a wait that ended, breaks the streak because
// the wait had something new to return; reads without progress keep it.
func (j *job) noteExitWaitOutcome(reader string, timedOut, progressed bool) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	state := j.readerStateLocked(reader)
	if progressed {
		state.exitTimeouts = 0
		return 0
	}
	if timedOut {
		state.exitTimeouts++
	}
	return state.exitTimeouts
}

// outputWaitState returns the current output generation and whether this reader
// already has unread bytes. The cursor and notification generation are sampled
// as one wait predicate, so a write cannot slip between the check and select.
func (j *job) outputWaitState(reader string) (<-chan struct{}, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	cursor := j.readerStateLocked(reader).offset
	return j.output.waitSignalAfter(cursor)
}

func shortExitDetail(err error) string {
	if err == nil {
		return ""
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if name := exitSignalName(exitErr); name != "" {
			return "signal: " + name
		}
		return fmt.Sprintf("exit code %d", exitErr.ExitCode())
	}
	return err.Error()
}

// commandWait publishes the direct command's exit. Because the job owns the
// command's output pipe, cmd.Wait returns as soon as the process is reaped:
// finished and done mean "the command itself exited" — never "its output ended"
// and never "its process group drained".
type commandWait struct {
	mu       sync.Mutex
	done     chan struct{}
	err      error
	finished bool
}

func waitForCommand(cmd *exec.Cmd) *commandWait {
	waitCh := &commandWait{done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		waitCh.mu.Lock()
		waitCh.err = err
		waitCh.finished = true
		close(waitCh.done)
		waitCh.mu.Unlock()
	}()
	return waitCh
}

func (w *commandWait) result() (error, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err, w.finished
}

// isDone reports whether the direct command has been reaped.
func (w *commandWait) isDone() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.finished
}

// cancelAll signals every id in one pass, then waits for them under a single
// shared deadline. Waiting per job would multiply the SIGTERM→SIGKILL grace
// period by the number of stuck jobs, blocking session switch and shutdown for
// tens of seconds.
func (r *JobRegistry) cancelAll(ids []jobKey, reason string, retain bool) {
	targets := make([]*job, 0, len(ids))
	for _, key := range ids {
		if j, ok := r.get(key.sessionDir, key.id); ok && j.requestCancel(reason, false, retain) {
			targets = append(targets, j)
		}
	}
	if len(targets) == 0 {
		return
	}
	deadline := time.NewTimer(2*killGracePeriod + time.Second)
	defer deadline.Stop()
	for _, j := range targets {
		select {
		case <-j.done:
		case <-deadline.C:
			return
		}
	}
}

func (r *JobRegistry) get(sessionDir, id string) (*job, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	j, ok := r.jobs[keyForJob(sessionDir, id)]
	return j, ok
}

func (r *JobRegistry) lockJobResult(key jobKey) func() {
	r.mu.Lock()
	if r.resultLocks == nil {
		r.resultLocks = make(map[jobKey]*jobResultLock)
	}
	lock := r.resultLocks[key]
	if lock == nil {
		lock = &jobResultLock{}
		r.resultLocks[key] = lock
	}
	lock.refs++
	r.mu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		r.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(r.resultLocks, key)
		}
		r.mu.Unlock()
	}
}

// accessibleFrom reports whether the caller identified by ctx may read or stop
// this job.
func (j *job) accessibleFrom(ctx context.Context) bool {
	if j == nil {
		return false
	}
	return jobOwnerAccessibleFrom(ctx, j.AgentID)
}

// jobOwnerAccessibleFrom reports whether the caller identified by ctx may reach
// a job owned by owner. Identity is required on both sides: a caller with no
// agent id or a job with no recorded owner is denied rather than treated as
// public. Besides its own jobs, a caller may reach the main agent's jobs and
// jobs started by its direct owner (a worker reading a job its owner launched).
// Job ownership is immutable after start, so reading it here needs no lock.
//
// It is the single source of truth for job visibility: job_output and job_kill
// gate one id with it, and job_list filters its snapshot with it, so the list
// can neither reveal a job the caller cannot act on nor hide one it can.
func jobOwnerAccessibleFrom(ctx context.Context, owner string) bool {
	caller := strings.TrimSpace(AgentIDFromContext(ctx))
	owner = strings.TrimSpace(owner)
	if caller == "" || owner == "" {
		return false
	}
	if caller == owner {
		return true
	}
	access := JobAccessFromContext(ctx)
	if access.MainAgentID != "" && (caller == access.MainAgentID || owner == access.MainAgentID) {
		return true
	}
	return access.OwnerAgentID != "" && owner == access.OwnerAgentID
}

// claimReported atomically marks a job reported and reports whether this call
// was the one that claimed it. An unknown id is claimed only when the registry
// has no record of the result reaching the model: a job whose entry was evicted
// *after* it was surfaced is still recorded as delivered, so eviction cannot
// resurrect a notification, while an id the registry never owned (a replayed
// notification for a job from an earlier process) is still delivered rather
// than silently dropped. The lookup, the reported flag, and the eviction sweep
// all share r.mu -> j.mu ordering so a claim and an eviction cannot interleave.
func (r *JobRegistry) claimReported(sessionDir, id string) bool {
	key := keyForJob(sessionDir, id)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, retired := r.retiredSessions[sessionDir]; retired {
		return false
	}
	j, ok := r.jobs[key]
	if !ok {
		_, dup := r.claimed[key]
		return !dup
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.reported || j.resultConsumed {
		return false
	}
	j.reported = true
	return true
}

func (r *JobRegistry) jobOutputOwnerAttemptMatches(ctx context.Context, j *job) bool {
	if j == nil {
		return false
	}
	sessionDir := strings.TrimSpace(SessionDirFromContext(ctx))
	taskID := strings.TrimSpace(TaskIDFromContext(ctx))
	attempt := TaskAttemptFromContext(ctx)
	agentID := strings.TrimSpace(AgentIDFromContext(ctx))
	if sessionDir != strings.TrimSpace(j.SessionDir) || taskID != strings.TrimSpace(j.TaskID) ||
		attempt != j.TaskAttempt || agentID == "" || agentID != strings.TrimSpace(j.AgentID) {
		return false
	}
	if sessionDir != "" && !((taskID == "" && attempt == 0) || (taskID != "" && attempt > 0)) {
		return false
	}
	return true
}

// claimJobOutputLocked requires the job-result lock from lockJobResult.
func (r *JobRegistry) claimJobOutputLocked(ctx context.Context, j *job) (JobResultOutboxKey, bool, bool) {
	if !r.jobOutputOwnerAttemptMatches(ctx, j) {
		return JobResultOutboxKey{}, false, false
	}
	sessionDir := strings.TrimSpace(SessionDirFromContext(ctx))
	registryKey := keyForJob(j.SessionDir, j.ID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, retired := r.retiredSessions[sessionDir]; retired || r.jobs[registryKey] != j {
		return JobResultOutboxKey{}, false, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.finished || j.resultConsumed || j.outboxPending {
		return JobResultOutboxKey{}, false, false
	}
	j.reported = true
	key := JobResultOutboxKey{
		SessionDir: strings.TrimSpace(j.SessionDir),
		TaskID:     strings.TrimSpace(j.TaskID),
		Attempt:    j.TaskAttempt,
		JobID:      strings.TrimSpace(j.ID),
	}
	eligible := key.SessionDir != "" && key.JobID != "" &&
		((key.TaskID == "" && key.Attempt == 0) || (key.TaskID != "" && key.Attempt > 0))
	return key, true, eligible
}

// isReported reports whether the terminal result was already surfaced.
func (j *job) isReported() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.reported
}

// noteClaimedLocked remembers an evicted job as already delivered. The caller
// must hold r.mu. Only eviction needs this: while the job entry is alive it
// carries its own reported flag.
func (r *JobRegistry) noteClaimedLocked(key jobKey) {
	if r.claimed == nil {
		r.claimed = make(map[jobKey]struct{})
	}
	if _, ok := r.claimed[key]; ok {
		return
	}
	r.claimed[key] = struct{}{}
	r.claimedOrder = append(r.claimedOrder, key)
	// Bounded FIFO: the oldest record is the least likely to be replayed, and
	// losing it only risks one duplicate for a job finished long ago.
	if len(r.claimedOrder) > maxClaimedJobIDs {
		delete(r.claimed, r.claimedOrder[0])
		r.claimedOrder = append(r.claimedOrder[:0], r.claimedOrder[1:]...)
	}
}

// ClaimJobReported reports whether a job completion notification still needs to
// be delivered, atomically claiming it when so. It is false only when the
// terminal result was already surfaced (a terminal job_output read, or a
// foreground result), or the session has completed switching away.
func ClaimJobReported(sessionDir, id string) bool {
	return globalJobRegistry.claimReported(sessionDir, id)
}

// AckJobFinishedNotification records that the agent consumed (or deliberately
// discarded) a finished job's completion notification. The pending flag keeps
// headless running_jobs above zero from finish until this point, so an idle
// published while the completion event is still queued cannot read as final.
func AckJobFinishedNotification(sessionDir, id string) {
	globalJobRegistry.ackNotification(sessionDir, strings.TrimSpace(id))
}

func (r *JobRegistry) ackNotification(sessionDir, id string) {
	if id == "" {
		return
	}
	j, ok := r.get(sessionDir, id)
	if !ok {
		return
	}
	j.mu.Lock()
	j.notifyPending = false
	j.mu.Unlock()
}

// StopJobByUser stops a running job on the operator's behalf and reports
// whether a live job was found. It is the interface-facing stop entry point:
// a detached job still delivers an asynchronous completion notification marked
// UserStopped, while a foreground job is told through its waiting shell result.
func StopJobByUser(sessionDir, id, reason string) bool {
	j, ok := globalJobRegistry.get(sessionDir, id)
	if !ok {
		return false
	}
	return j.stopByUser(reason)
}

type JobState struct {
	ID      string
	AgentID string
	// TaskID and TaskAttempt identify the durable task attempt that created
	// the job. Attempt is zero for jobs started outside a SubAgent task (main).
	TaskID        string
	TaskAttempt   uint64
	Description   string
	Command       string
	StartedAt     time.Time
	MaxRuntimeSec int
	Status        string
	FinishedAt    time.Time
	LastOutputAt  time.Time
	// SessionDir is the session directory the job was started from, or "" when
	// the start context carried none. It is immutable for the job's life, so
	// callers can attribute a job to a session without holding the job lock.
	SessionDir string
	// NotifiesOnFinish reports whether the unfinished job will deliver a
	// completion notification that wakes its owning agent when it ends: a job
	// started in or promoted to the background, including one the operator is
	// stopping. It is false for a finished job, for a foreground job whose
	// waiting shell call reports the outcome, and for a job cancelled without a
	// notification (session switch, agent stop), which ends silently.
	NotifiesOnFinish bool
	// NotificationPending reports that a detached job has finished and its
	// completion notification has not been consumed by the agent yet: the
	// event is queued or being handled, so the result is not delivered.
	NotificationPending bool
	// ResultPending reports that a detached job has finished but its durable
	// result outbox entry is still being committed or retried. A waiting-job
	// reconciler must keep the wait while this is true.
	ResultPending bool
	// Reported reports that the terminal result was already claimed for
	// delivery: the completion handler is past its wait handshake, or a
	// foreground read surfaced it. A wait registered after that claim must not
	// keep waiting for a notification that was already consumed.
	Reported bool
}

// Active reports whether the job is still running or being stopped, i.e. part
// of the live view job_list shows by default.
func (s JobState) Active() bool {
	switch jobStatus(s.Status) {
	case jobStatusRunning, jobStatusStopping:
		return true
	default:
		return false
	}
}

// PendingWake reports whether the job still owes the owning agent a completion
// notification: a live job whose end will notify, or a finished job whose
// notification the agent has not consumed yet.
func (s JobState) PendingWake() bool {
	return s.NotificationPending || (s.Active() && s.NotifiesOnFinish)
}

// DeadlineAt returns the wall-clock deadline of a job that carries one, or the
// zero time when it has none. It says nothing about whether the job already
// finished; callers that only care about live jobs check Active first.
func (s JobState) DeadlineAt() time.Time {
	if s.MaxRuntimeSec <= 0 || s.StartedAt.IsZero() {
		return time.Time{}
	}
	return s.StartedAt.Add(time.Duration(s.MaxRuntimeSec) * time.Second)
}

// Elapsed returns the job's terminal duration, or its live duration when it is
// still running. StartedAt is the baseline in both cases.
func (s JobState) Elapsed(now time.Time) time.Duration {
	if s.StartedAt.IsZero() {
		return 0
	}
	end := s.FinishedAt
	if end.IsZero() {
		end = now
	}
	return max(end.Sub(s.StartedAt), 0)
}

// QuietDuration returns how long the job has gone without output at now. A
// job that has not produced output yet measures from its start, so callers can
// show a useful quiet duration without inventing a last-output timestamp.
func (s JobState) QuietDuration(now time.Time) time.Duration {
	since := s.LastOutputAt
	if since.IsZero() {
		since = s.StartedAt
	}
	if since.IsZero() {
		return 0
	}
	end := s.FinishedAt
	if end.IsZero() {
		end = now
	}
	return max(end.Sub(since), 0)
}

// HasOutput reports whether the job has produced any output.
func (s JobState) HasOutput() bool { return !s.LastOutputAt.IsZero() }

// QuietWarning reports whether the running job has crossed the fixed
// observation threshold. It is intentionally a display/observation signal,
// not a claim that the runner is stuck.
func (s JobState) QuietWarning(now time.Time) bool {
	return s.Status == string(jobStatusRunning) && s.QuietDuration(now) >= quietWarnAfter
}

// quietWarnAfter is the duration after which a running job's quiet period is
// worth calling out in observation surfaces. It does not create a notification
// or change the job lifecycle.
const quietWarnAfter = 5 * time.Minute

// jobQuietFieldValue renders the value of the model-facing quiet field, the
// way a labeled line reads it: "Quiet: 5s". The metric's name already sits in
// the label, so repeating it in the value would be noise — only the case that
// the number alone cannot carry gets words.
func jobQuietFieldValue(state JobState, now time.Time) string {
	if !state.HasOutput() {
		return "no output " + FormatElapsed(state.QuietDuration(now))
	}
	return FormatElapsed(state.QuietDuration(now))
}

// JobQuietLabel renders how long a job has been silent as the compact label a
// one-line surface shows: "quiet 5s", or "no output 5s" before the job has
// printed anything. A job that has not printed yet was never quiet after
// output, so the two cases read differently rather than one implying the other.
//
// jobQuietPhrase builds the sentence form on top of it, so both spell the same
// measurement instead of one surface drifting away from the other.
func JobQuietLabel(state JobState, now time.Time) string {
	if state.HasOutput() {
		return "quiet " + jobQuietFieldValue(state, now)
	}
	return jobQuietFieldValue(state, now)
}

// JobQuietLabelPrefixWidth is the widest prefix JobQuietLabel can put before the
// duration. A one-line surface clamps the rendered label to this width plus its
// own elapsed clamp, so the wording and the column it renders into cannot drift
// apart silently.
const JobQuietLabelPrefixWidth = len("no output ")

// jobQuietPhrase renders JobQuietLabel as wording a sentence can quote: the
// completion message's siblings aside, job_list and a wait notice both
// describe this one measurement. Past quietWarnAfter the phrase carries the
// observation that the runner may still be working — a long silence is
// evidence, not proof it hung, and only a running job can reach it.
func jobQuietPhrase(state JobState, now time.Time) string {
	phrase := JobQuietLabel(state, now)
	if state.QuietWarning(now) {
		phrase += "; the runner may still be working"
	}
	return phrase
}

func (r *JobRegistry) snapshotStates() []JobState {
	r.mu.RLock()
	jobs := make([]*job, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.RUnlock()
	states := make([]JobState, 0, len(jobs))
	for _, j := range jobs {
		states = append(states, j.state())
	}
	slices.SortFunc(states, func(a, b JobState) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return states
}

func (r *JobRegistry) snapshotStatesForSession(sessionDir string) []JobState {
	states := r.snapshotStates()
	filtered := states[:0]
	for _, state := range states {
		if state.SessionDir == sessionDir {
			filtered = append(filtered, state)
		}
	}
	return filtered
}

func SnapshotJobsForSession(sessionDir string) []JobState {
	return globalJobRegistry.snapshotStatesForSession(sessionDir)
}

// JobStateByID returns the current state of one session's job. ok is false for
// an id the registry never knew or has already evicted; a terminal job that is
// still retained stays visible.
func JobStateByID(sessionDir, id string) (JobState, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return JobState{}, false
	}
	j, ok := globalJobRegistry.get(sessionDir, id)
	if !ok {
		return JobState{}, false
	}
	return j.state(), true
}

// ActiveJobIDsForTask returns the sorted IDs of jobs that are still running or
// stopping and belong to exactly this durable task attempt. Terminal jobs and
// notification-pending jobs are excluded: a completion notification that has
// not been consumed is not an active obligation. The identity match is exact —
// a job of another task, another attempt, another session, or the main agent
// never qualifies. sessionDir must name the job's own session: adhoc task IDs
// are rebuilt per session, so the same task ID and attempt in a replaced
// session is a different identity. An empty sessionDir matches only jobs that
// were started without one, never every session.
func ActiveJobIDsForTask(taskID string, attempt uint64, sessionDir string) []string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || attempt == 0 {
		return nil
	}
	var ids []string
	for _, state := range globalJobRegistry.snapshotStates() {
		if !state.Active() || state.TaskID != taskID || state.TaskAttempt != attempt || state.SessionDir != sessionDir {
			continue
		}
		ids = append(ids, state.ID)
	}
	slices.Sort(ids)
	return ids
}

// PendingResultJobIDsForTask returns the sorted IDs of terminal jobs belonging
// to exactly this durable task attempt in sessionDir whose result is still owed
// to the agent: the completion notification is queued or being handled, or its
// durable result outbox commit is still pending. A job whose result was already
// claimed does
// not qualify, so a worker that stopped at plain text is not deferred behind a
// result nobody is waiting for.
func PendingResultJobIDsForTask(taskID string, attempt uint64, sessionDir string) []string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || attempt == 0 {
		return nil
	}
	var ids []string
	for _, state := range globalJobRegistry.snapshotStates() {
		if state.Active() || !(state.NotificationPending || state.ResultPending) {
			continue
		}
		if state.TaskID != taskID || state.TaskAttempt != attempt || state.SessionDir != sessionDir {
			continue
		}
		ids = append(ids, state.ID)
	}
	slices.Sort(ids)
	return ids
}

// PendingWakeJobs counts the jobs of the session in sessionDir that still owe
// their agent a completion notification (see JobState.PendingWake). Jobs
// attributed to another session are excluded; jobs without a session
// directory are counted because completion delivery also accepts them. An
// empty sessionDir counts every pending job.
func PendingWakeJobs(sessionDir string) int {
	n := 0
	for _, state := range globalJobRegistry.snapshotStates() {
		if !state.PendingWake() {
			continue
		}
		if sessionDir != "" && state.SessionDir != "" && state.SessionDir != sessionDir {
			continue
		}
		n++
	}
	return n
}

// JobDisplayPeek is a read-only projection of one job for the interface. It
// carries no cursor and no reader state, so rendering it can never consume
// output or advance an agent's job_output position.
type JobDisplayPeek struct {
	ID           string
	Label        string
	Command      string
	Owner        string
	Status       string
	StartedAt    time.Time
	LastOutputAt time.Time
	LogFile      string
	Tail         string
	DroppedBytes int64
	Truncated    bool
}

// PeekJobForDisplay returns a non-consuming view of one job's state and tail
// output for the operator interface, or false for an unknown id. Unlike
// job_output it neither advances a reader cursor nor claims the completion
// notification, and it cleans the tail the same way the model-facing reads do,
// since the interface cannot reach cleanJobOutputText.
func PeekJobForDisplay(sessionDir, id string, maxTailBytes int) (JobDisplayPeek, bool) {
	j, ok := globalJobRegistry.get(sessionDir, id)
	if !ok {
		return JobDisplayPeek{}, false
	}
	return j.displayPeek(maxTailBytes), true
}

func (j *job) displayPeek(maxTailBytes int) JobDisplayPeek {
	j.mu.Lock()
	defer j.mu.Unlock()
	peek := JobDisplayPeek{
		ID:        j.ID,
		Label:     j.Description,
		Command:   j.Command,
		Owner:     j.AgentID,
		Status:    string(j.status),
		StartedAt: j.StartedAt,
		LogFile:   j.LogFile,
	}
	if peek.Label == "" {
		peek.Label = j.Command
	}
	if j.output != nil {
		snippet, dropped, truncated := j.output.tail(maxTailBytes)
		peek.Tail = cleanJobOutputText(snippet)
		peek.DroppedBytes = dropped
		peek.Truncated = truncated
		peek.LastOutputAt = j.output.lastOutputTime()
	}
	return peek
}

// StopAllJobsForAgent is only for session teardown and Chord exit. SubAgent
// lifecycle close must not stop its jobs; an explicit parent cancel goes
// through StopAllJobsForTaskTree instead.
func StopAllJobsForAgent(agentID string, reason string) int {
	return globalJobRegistry.stopForAgent(agentID, reason)
}

func StopAllJobsForSessionSwitch(sessionDir string) (int, error) {
	return globalJobRegistry.stopAllForSession(sessionDir, "terminated on session switch")
}

func StopAllJobsForShutdown() int {
	return globalJobRegistry.stopAll("terminated on client exit")
}

func (r *JobRegistry) stopForAgent(agentID string, reason string) int {
	r.mu.Lock()
	ids := make([]jobKey, 0)
	for key, j := range r.jobs {
		if j.AgentID == agentID && !j.isFinished() {
			ids = append(ids, key)
		}
	}
	r.mu.Unlock()
	r.cancelAll(ids, reason, false)
	return len(ids)
}

func (r *JobRegistry) stopAll(reason string) int {
	r.mu.Lock()
	ids := make([]jobKey, 0, len(r.jobs))
	for key, j := range r.jobs {
		if !j.isFinished() {
			ids = append(ids, key)
		}
	}
	r.mu.Unlock()
	r.cancelAll(ids, reason, false)
	return len(ids)
}

func (r *JobRegistry) stopAllForSession(sessionDir, reason string) (int, error) {
	sessionDir = strings.TrimSpace(sessionDir)

	r.mu.Lock()
	if r.retiredSessions == nil {
		r.retiredSessions = make(map[string]struct{})
	}
	_, wasRetired := r.retiredSessions[sessionDir]
	r.retiredSessions[sessionDir] = struct{}{}
	ids := make([]jobKey, 0)
	jobs := make([]*job, 0)
	for key, j := range r.jobs {
		if key.sessionDir != sessionDir {
			continue
		}
		if !j.isFinished() {
			ids = append(ids, key)
		}
		if !j.settlementComplete() {
			jobs = append(jobs, j)
		}
	}
	r.mu.Unlock()

	if len(jobs) > 0 || r.hasSessionOutboxRetry(sessionDir) {
		deadline := time.NewTimer(2*killGracePeriod + jobOutputDrainGrace + jobGroupPollInterval + 2*time.Second)
		defer deadline.Stop()
		r.cancelAll(ids, reason, false)
		for _, j := range jobs {
			select {
			case <-deadline.C:
				r.mu.Lock()
				log.Errorf("session switch could not settle job before the deadline; keeping session registry intact job_id=%v session_dir=%v", j.ID, sessionDir)
				if !wasRetired {
					r.resumeSessionLocked(sessionDir)
				}
				r.mu.Unlock()
				return len(ids), fmt.Errorf("%w: job_id=%s", errJobSessionSwitchNotSettled, j.ID)
			case <-j.settled:
			}
		}
		for {
			r.outboxMu.Lock()
			pendingRetry := false
			for key := range r.outboxRetries {
				if key.sessionDir == sessionDir {
					pendingRetry = true
					break
				}
			}
			r.outboxMu.Unlock()
			if !pendingRetry {
				break
			}
			select {
			case <-deadline.C:
				r.mu.Lock()
				if !wasRetired {
					r.resumeSessionLocked(sessionDir)
				}
				r.mu.Unlock()
				return len(ids), fmt.Errorf("%w: job result outbox is still pending", errJobSessionSwitchNotSettled)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	r.mu.Lock()
	for key, j := range r.jobs {
		if key.sessionDir == sessionDir && (!j.isFinished() || !j.settlementComplete() || j.unsafeToForgetAfterStop()) {
			log.Errorf("session switch found an unsettled job after stop; keeping session registry intact job_id=%v session_dir=%v", j.ID, sessionDir)
			if !wasRetired {
				r.resumeSessionLocked(sessionDir)
			}
			r.mu.Unlock()
			return len(ids), fmt.Errorf("%w: job_id=%s", errJobSessionSwitchNotSettled, j.ID)
		}
	}
	r.clearSessionLocked(sessionDir)
	r.mu.Unlock()
	r.clearSessionOutboxRetries(sessionDir)
	return len(ids), nil
}

func (r *JobRegistry) clearSessionLocked(sessionDir string) {
	for key := range r.jobs {
		if key.sessionDir == sessionDir {
			delete(r.jobs, key)
		}
	}
	for key := range r.claimed {
		if key.sessionDir == sessionDir {
			delete(r.claimed, key)
		}
	}
	if len(r.claimedOrder) > 0 {
		filtered := r.claimedOrder[:0]
		for _, key := range r.claimedOrder {
			if key.sessionDir != sessionDir {
				filtered = append(filtered, key)
			}
		}
		r.claimedOrder = filtered
	}
	for attempt := range r.cancelledTasks {
		if attempt.SessionDir == sessionDir {
			delete(r.cancelledTasks, attempt)
		}
	}
}

func (r *JobRegistry) resumeSessionLocked(sessionDir string) {
	delete(r.retiredSessions, sessionDir)
}

func ResumeJobSession(sessionDir string) {
	globalJobRegistry.mu.Lock()
	globalJobRegistry.resumeSessionLocked(strings.TrimSpace(sessionDir))
	globalJobRegistry.mu.Unlock()
}

func (r *JobRegistry) clearSessionOutboxRetries(sessionDir string) {
	r.outboxMu.Lock()
	defer r.outboxMu.Unlock()
	for key := range r.outboxRetries {
		if key.sessionDir == sessionDir {
			delete(r.outboxRetries, key)
		}
	}
}

func (r *JobRegistry) hasSessionOutboxRetry(sessionDir string) bool {
	r.outboxMu.Lock()
	defer r.outboxMu.Unlock()
	for key := range r.outboxRetries {
		if key.sessionDir == sessionDir {
			return true
		}
	}
	return false
}

// StopAllJobsForTaskTree registers every supplied task attempt before it scans
// the live jobs, so a job starting concurrently cannot slip past the stop.
// The returned cancellation must be released after those task runtimes have
// stopped accepting work. The job scan matches by TaskID across attempts
// within the attempt's session: a terminal task attempt may leave an orphan
// job from an older attempt that still needs to die, while a replaced session
// reusing the same adhoc task ID keeps its own jobs.
func StopAllJobsForTaskTree(tasks []TaskAttempt, reason string, retain bool) (int, *TaskTreeCancellation) {
	return globalJobRegistry.stopForTaskTree(tasks, reason, retain)
}

func (r *JobRegistry) stopForTaskTree(tasks []TaskAttempt, reason string, retain bool) (int, *TaskTreeCancellation) {
	sessions := make(map[string]map[string]struct{}, len(tasks))
	cancelled := make(map[TaskAttempt]struct{}, len(tasks))
	r.mu.Lock()
	for _, task := range tasks {
		taskID := strings.TrimSpace(task.TaskID)
		if taskID == "" || task.Attempt == 0 {
			continue
		}
		task.TaskID = taskID
		task.SessionDir = strings.TrimSpace(task.SessionDir)
		cancelled[task] = struct{}{}
		set := sessions[taskID]
		if set == nil {
			set = make(map[string]struct{}, 1)
			sessions[taskID] = set
		}
		set[task.SessionDir] = struct{}{}
	}
	if len(sessions) == 0 {
		r.mu.Unlock()
		return 0, nil
	}
	ids := make([]jobKey, 0)
	for key, j := range r.jobs {
		set, ok := sessions[j.TaskID]
		if !ok || j.isFinished() {
			continue
		}
		if _, sameSession := set[j.SessionDir]; !sameSession {
			continue
		}
		ids = append(ids, key)
		// The job may belong to an older attempt than the record that named
		// the task. Register its exact attempt too, or a concurrent start from
		// a stale runtime could slip in after this scan.
		if j.TaskAttempt != 0 {
			cancelled[TaskAttempt{TaskID: j.TaskID, Attempt: j.TaskAttempt, SessionDir: j.SessionDir}] = struct{}{}
		}
	}
	if len(cancelled) > 0 && r.cancelledTasks == nil {
		r.cancelledTasks = make(map[TaskAttempt]int, len(cancelled))
	}
	attempts := make([]TaskAttempt, 0, len(cancelled))
	for attempt := range cancelled {
		r.cancelledTasks[attempt]++
		attempts = append(attempts, attempt)
	}
	r.mu.Unlock()
	r.cancelAll(ids, reason, retain)
	return len(ids), &TaskTreeCancellation{registry: r, attempts: attempts}
}

// evictFinishedLocked drops the oldest terminal jobs once their retained count
// exceeds the cap. The caller must hold r.mu.
func (r *JobRegistry) evictFinishedLocked() {
	type finishedJob struct {
		j          *job
		finishedAt time.Time
	}
	finished := make([]finishedJob, 0)
	for _, j := range r.jobs {
		if at, ok := j.evictableFinishedTime(); ok {
			finished = append(finished, finishedJob{j: j, finishedAt: at})
		}
	}
	if len(finished) <= maxRetainedFinishedJobs {
		return
	}
	slices.SortFunc(finished, func(a, b finishedJob) int { return a.finishedAt.Compare(b.finishedAt) })
	for _, c := range finished[:len(finished)-maxRetainedFinishedJobs] {
		// Eviction reclaims the output buffer but must not reclaim the knowledge
		// that the result already reached the model, or a notification replayed
		// after a resume would be delivered a second time.
		if c.j.isReported() {
			r.noteClaimedLocked(keyForJob(c.j.SessionDir, c.j.ID))
		}
		delete(r.jobs, keyForJob(c.j.SessionDir, c.j.ID))
	}
}

// ExecuteJobForTest starts a detached bash job for cross-package tests.
func ExecuteJobForTest(ctx context.Context, command, description string, timeoutSec *int) (string, error) {
	timeout := 0
	if timeoutSec != nil && *timeoutSec > 0 {
		timeout = *timeoutSec
	}
	j, err := globalJobRegistry.start(ctx, jobStartRequest{
		Command:     command,
		Description: description,
		TimeoutSec:  timeout,
		Detached:    true,
	})
	if err != nil {
		return "", err
	}
	return j.ID, nil
}

// UseShortJobTimingsForTest shortens the shell kill grace and the job
// process-group poll cadence for the whole test binary. The production values
// (3s and 1s) are calibrated for interactive runs; tests that do not assert on
// those durations would otherwise wait them out for every job they settle.
// jobOutputDrainGrace keeps its production value: it only elapses when a writer
// escaped the job's process group, and shrinking it would let a collector
// delayed under -race load lose the tail of an ordinary job's output. Call it
// before any job or shell command starts, for example from TestMain.
func UseShortJobTimingsForTest() {
	killGracePeriod = 100 * time.Millisecond
	jobGroupPollInterval = 20 * time.Millisecond
}

func ResetJobRegistryForTest() func() {
	old := globalJobRegistry
	old.stopOutboxRetrier()
	globalJobRegistry = &JobRegistry{jobs: make(map[jobKey]*job)}
	current := globalJobRegistry
	return func() {
		current.stopOutboxRetrier()
		globalJobRegistry = old
	}
}
