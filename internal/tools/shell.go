package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/shellanalysis"
)

const maxOutputBytes = 10 * 1024 * 1024 // 10 MB cap

// tailWriter is the concurrency-safe view of a TailBuffer that the job registry
// reads: the lock makes the incremental cursor reads atomic against the writes,
// and each output generation has a broadcast channel for waiters.
type tailWriter struct {
	mu    sync.Mutex
	buf   TailBuffer
	wrote chan struct{}
	// lastOutputAt is when the most recent non-empty write landed; the zero
	// value means the command has not produced output yet.
	lastOutputAt time.Time
}

func newTailWriter(maxBytes int64) *tailWriter {
	return &tailWriter{buf: *NewTailBuffer(maxBytes), wrote: make(chan struct{})}
}

func (c *tailWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	n, err := c.buf.Write(p)
	if n > 0 {
		c.lastOutputAt = time.Now()
		close(c.wrote)
		c.wrote = make(chan struct{})
	}
	c.mu.Unlock()
	return n, err
}

// lastOutputTime returns when the command last produced output, or the zero
// value if it has not yet.
func (c *tailWriter) lastOutputTime() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastOutputAt
}

// waitSignalAfter returns the current output generation and whether output
// beyond the cursor is already retained. The generation channel is closed and
// replaced after each write, so every waiter for that generation is released.
// The channel and predicate are sampled under one lock to avoid a write
// landing between the predicate check and the wait.
func (c *tailWriter) waitSignalAfter(cursor int64) (<-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wrote, c.buf.hasDataAfter(cursor)
}

// readFrom returns the output after the absolute cursor, the cursor to pass to
// the next read, and how many bytes the reader missed because they had already
// been dropped from the window.
func (c *tailWriter) readFrom(cursor int64) (string, int64, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.readFrom(cursor)
}

// tail returns up to the last maxLen bytes of retained output, how many earlier
// bytes were dropped from the window, and whether the excerpt was cut.
func (c *tailWriter) tail(maxLen int) (string, int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.tail(maxLen)
}

// raw returns the retained output with no truncation notice attached. Logic
// that classifies output — runtime-failure classification, build-failure
// sniffing — must read this rather than String: a model-facing notice is
// decoration and must never feed output-sniffing.
func (c *tailWriter) raw() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.raw()
}

func (c *tailWriter) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// ShellTool executes shell commands.
type ShellTool struct {
	shellType string // "bash", "powershell", "git-bash", or "posix"
	BaseDir   string // session working directory for relative workdir; empty keeps process cwd behavior
}

// NewShellTool creates a ShellTool with the detected shell type.
func NewShellTool(shellType string) ShellTool {
	return ShellTool{shellType: shellType}
}

type shellArgs struct {
	Command         string `json:"command"`
	Description     string `json:"description,omitempty"`
	Workdir         string `json:"workdir,omitempty"`
	TimeoutMs       *int   `json:"timeout_ms,omitzero"`
	YieldTimeMs     *int   `json:"yield_time_ms,omitzero"`
	RunInBackground bool   `json:"run_in_background,omitzero"`
}

// killGracePeriod is how long a process group gets between SIGTERM and SIGKILL.
// It is a var so tests can shorten the escalation wait without weakening the
// production grace period.
var killGracePeriod = 3 * time.Second

const (
	// ShellDefaultTimeoutMs is the hard wall-clock deadline applied when
	// timeout_ms is omitted. It must be larger than the default foreground
	// yield, otherwise a long command would be killed before it could be
	// promoted to the background.
	ShellDefaultTimeoutMs = 600_000
	ShellMaxTimeoutMs     = 600_000
	// ShellMaxBackgroundTimeoutMs caps timeout_ms for an explicitly detached
	// job. Hour-scale work stays inside Chord (session/process lifetime is the
	// real bound), while day-scale work belongs to an external runner
	// (tmux/systemd/CI) because a session switch or client exit still kills
	// jobs. Foreground commands keep ShellMaxTimeoutMs so a command that cannot
	// be auto-promoted never blocks the turn for hours.
	ShellMaxBackgroundTimeoutMs = 6 * 60 * 60 * 1000
	// ShellDefaultYieldMs is how long a command may hold the foreground before
	// it is promoted to a background job. 0 disables auto-promotion.
	ShellDefaultYieldMs = 90_000
	shellMaxYieldMs     = 600_000
)

// shellTimeoutSecFromMs resolves the millisecond timeout_ms argument into the
// second-granularity hard deadline the job registry consumes; 0 means "no hard
// deadline". background selects the larger cap for an explicitly detached job;
// foreground callers keep the tighter cap so a non-promotable command cannot
// block the turn for hours.
func shellTimeoutSecFromMs(timeoutMs *int, background bool) int {
	if timeoutMs == nil {
		if background {
			// An explicitly detached job gets no default deadline. It is
			// started precisely because nobody waits for it, and its real bound
			// is the session/process lifetime; inheriting the foreground
			// deadline would SIGKILL a service or watcher ten minutes in
			// without the model ever asking for a deadline.
			return 0
		}
		return ShellDefaultTimeoutMs / 1000
	}
	if *timeoutMs <= 0 {
		return 0
	}
	maxMs := ShellMaxTimeoutMs
	if background {
		maxMs = ShellMaxBackgroundTimeoutMs
	}
	sec := (*timeoutMs + 999) / 1000
	if limit := maxMs / 1000; sec > limit {
		sec = limit
	}
	return sec
}

// resolveShellYieldMs clamps the yield_time_ms argument; 0 or negative disables
// auto-promotion.
func resolveShellYieldMs(yieldMs *int) int {
	if yieldMs == nil {
		return ShellDefaultYieldMs
	}
	if *yieldMs <= 0 {
		return 0
	}
	if *yieldMs > shellMaxYieldMs {
		return shellMaxYieldMs
	}
	return *yieldMs
}

// autoBackgroundAllowed reports whether a command may be promoted to the
// background on its own. A command is pinned to the foreground only when
// *every* one of its subcommands is a deliberate wait or a short git query:
// promotion must never reward a sleep-wait, and a `git status` gains nothing
// from a job handle. One promotable subcommand is enough to promote the whole
// command — the shell description tells the model to chain dependent work with
// `&&`, so the very common `go test ./... && git status` shape must not lose
// promotion because of its trailing query. A command that does not parse cannot
// be reasoned about as a single command, so it stays in the foreground.
func autoBackgroundAllowed(command string) bool {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return false
	}
	analysis, err := shellanalysis.Analyze(trimmed)
	if err != nil {
		return false
	}
	sawSubcommand := false
	for _, subcommand := range analysis.Subcommands {
		if len(subcommand.LiteralArgs) == 0 {
			continue
		}
		sawSubcommand = true
		if !foregroundOnlySubcommand(subcommand.LiteralArgs) {
			return true
		}
	}
	// Nothing recognizable to reason about (every word came from an expansion)
	// keeps the previous permissive behavior; a command made only of waits and
	// short git queries has nothing worth a job handle.
	return !sawSubcommand
}

// foregroundOnlySubcommand reports whether one subcommand never justifies a
// background job on its own: a deliberate sleep-wait, or a git operation that
// is a short local query rather than a long transfer or repack.
func foregroundOnlySubcommand(args []string) bool {
	switch args[0] {
	case "sleep":
		return true
	case "git":
		return !longRunningGitSubcommand(args[1:])
	default:
		return false
	}
}

// longRunningGitSubcommand reports whether a git invocation names one of the
// operations that legitimately runs for minutes — network transfers and
// repository maintenance — so it may be promoted like any other long command.
// The check scans every word rather than locating the subcommand position,
// because global options (`-c k=v`, `-C dir`, `--git-dir=...`) sit in between.
// The trade-off is that a literal payload such as `git commit -m clone` also
// matches; that only makes a sub-second command eligible for a promotion it
// will never reach, so a false positive here is harmless.
func longRunningGitSubcommand(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "clone", "fetch", "pull", "push", "submodule", "gc", "fsck", "repack", "bundle", "filter-branch":
			return true
		}
	}
	return false
}

func (ShellTool) Name() string { return NameShell }

// ConcurrencyPolicy keeps every invocation on the one process resource —
// shells share cwd, environment, and process state — while letting only a
// provably read-only command be scheduled as a read. A mutating
// command stays exclusive and aborts its batch siblings on error; a read-only
// command batches with other reads instead of acting as a serialization
// boundary.
func (t ShellTool) ConcurrencyPolicy(args json.RawMessage) ConcurrencyPolicy {
	if shellReadOnlyArgsVerdict(args, t.shellType).ReadOnly {
		return ConcurrencyPolicy{Resources: []string{"process:shell"}, Mode: ConcurrencyModeRead}
	}
	return ConcurrencyPolicy{
		Resources:            []string{"process:shell"},
		Mode:                 ConcurrencyModeExclusive,
		AbortSiblingsOnError: true,
	}
}

// ConcurrencySafeReadOnly admits provably read-only shell
// commands so they can batch alongside other read-only
// tools. Detached calls are excluded: starting a job is a process side effect,
// not a read. Everything else falls back to the exclusive ConcurrencyPolicy.
func (t ShellTool) ConcurrencySafeReadOnly(args json.RawMessage) bool {
	return shellReadOnlyArgsVerdict(args, t.shellType).ReadOnly
}

func (t ShellTool) Description() string {
	return shellToolDescription(nil, t.shellType)
}

func (t ShellTool) DescriptionForTools(visible map[string]struct{}) string {
	return shellToolDescription(visible, t.shellType)
}

// shellToolDescription renders the shell description for a tool surface.
// Discovery routing (glob/grep/read order) lives in the shared Tool Selection
// prompt block that main and sub agents both receive; this text keeps only the
// generic rule against simulating a visible built-in tool in shell, plus the
// deletion routing that depends on which deletion-capable tools are visible.
func shellToolDescription(visible map[string]struct{}, shellType string) string {
	var shellDesc string
	switch shellType {
	case "powershell":
		shellDesc = "Execute a shell command via PowerShell."
	case "git-bash":
		shellDesc = "Execute a shell command via Git Shell."
	case "posix":
		shellDesc = "Execute a shell command (POSIX sh; avoid bash-specific syntax like [[ ]])."
	default:
		shellDesc = "Execute a shell command via bash."
	}
	parts := []string{shellDesc}
	parts = append(parts,
		"This tool is non-interactive: stdin is not provided, Unix commands run without a controlling TTY. Do not run interactive commands (login wizards, editors, TUIs, password prompts); obvious interactive commands are rejected before execution.",
		"Use shell mainly for tests, builds, git, and other system commands.",
	)
	parts = append(parts, "Long results are saved with a bounded preview. Read or search that saved output for another view instead of rerunning the command.")
	if shellSupportsTextFilters(shellType) {
		parts = append(parts, "Run checks without piping away their output through tail or grep. A pipeline reports the shell pipeline status, not necessarily the check's exit code.")
	}
	parts = append(parts,
		"When one visible built-in tool can do the job directly, use it instead of simulating it in shell.",
		"For native filesystem operations with no dedicated built-in tool, shell is appropriate when one direct command is clearly simpler and more atomic, such as move/rename, copy, mkdir, or archive/unarchive.",
	)
	if line := shellFileDeletionHint(visible); line != "" {
		parts = append(parts, line)
	}
	parts = append(parts,
		shellBackgroundJobDescription(visible),
		fmt.Sprintf("Long one-shot commands (builds, test suites) are promoted to a background job after the yield budget (default %s), or when the command exits while its process group still runs, and keep running; you will be notified when they finish. Do not sleep-wait or busy-poll: first do any independent work that does not need the result, and end your turn to wait for the notification only when none remains.", durationLabel(ShellDefaultYieldMs)),
		"Dependent commands must run in order: chain them in one call with `&&` or `;`, or wait for the previous result. A background job runs concurrently with other tool calls, so never start a command that depends on a job's output before that job finishes.",
		"Set timeout_ms or yield_time_ms only when you need a deadline or foreground budget other than the defaults their parameters describe.",
	)
	return strings.Join(parts, "\n")
}

func shellBackgroundJobDescription(visible map[string]struct{}) string {
	line := "This tool also runs background jobs. Set run_in_background:true for services or work you do not need to wait for; the call returns a job id immediately."
	var controls []string
	if jobToolVisible(visible, NameJobOutput) {
		controls = append(controls, "`job_output` to read its output")
	}
	if jobToolVisible(visible, NameJobList) {
		controls = append(controls, "`job_list` to list jobs")
	}
	if jobToolVisible(visible, NameJobKill) {
		controls = append(controls, "`job_kill` to stop a job")
	}
	if len(controls) > 0 {
		line += " Available controls: " + strings.Join(controls, ", ") + "."
	}
	return line
}

// durationLabel renders a whole-second millisecond budget as a compact human
// duration ("90s", "10m", "6h"), so the prose descriptions and the constants
// they advertise cannot drift apart.
func durationLabel(ms int) string {
	switch {
	case ms >= 3_600_000 && ms%3_600_000 == 0:
		return fmt.Sprintf("%dh", ms/3_600_000)
	case ms >= 60_000 && ms%60_000 == 0:
		return fmt.Sprintf("%dm", ms/60_000)
	default:
		return fmt.Sprintf("%ds", ms/1000)
	}
}

// shellFileDeletionHint routes explicit file deletions to whichever dedicated
// deletion-capable tool is on the current surface. With no visibility
// information (static descriptions) the delete tool is assumed present; with a
// known surface that has neither delete nor apply_patch, no hint is emitted and
// the generic "do not default to rm" guidance stands alone.
func shellFileDeletionHint(visible map[string]struct{}) string {
	const suffix = "; use shell removal only when shell semantics are actually required, such as directory trees or batch cleanup."
	if visible == nil {
		return "For explicit file deletions, prefer `delete`" + suffix
	}
	if _, ok := visible[NameDelete]; ok {
		return "For explicit file deletions, prefer `delete`" + suffix
	}
	if _, ok := visible[NameApplyPatch]; ok {
		return "For explicit file deletions, prefer `apply_patch` with `*** Delete File:`" + suffix
	}
	return ""
}

func (ShellTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "The shell command to execute.",
			},
			"description": map[string]any{
				"type":        "string",
				"description": "Brief description of what this command does (5-10 words). When provided, generate description before command.",
			},
			"workdir": map[string]any{
				"type":        "string",
				"description": "Working directory the command runs in. Omit it to run in the current Working directory — do not prefix the command with `cd`; set workdir only when the command must run somewhere else. Relative paths resolve from it, except `~` for the current user's home directory.",
			},
			"timeout_ms": map[string]any{
				"type": "integer", "minimum": 0,
				"description": fmt.Sprintf("Optional hard deadline in milliseconds. A foreground command defaults to %d (%s); a job started with run_in_background:true has no deadline unless you set one. Capped at %d for a foreground command and at %d (%s) when run_in_background is true; 0 means no deadline, which suits long-running services — a foreground command that cannot be promoted to a job still keeps the default deadline.",
					ShellDefaultTimeoutMs, durationLabel(ShellDefaultTimeoutMs), ShellMaxTimeoutMs, ShellMaxBackgroundTimeoutMs, durationLabel(ShellMaxBackgroundTimeoutMs)),
			},
			"yield_time_ms": map[string]any{
				"type": "integer", "minimum": 0,
				"description": fmt.Sprintf("Optional foreground budget in milliseconds before the command continues as a background job (max %d, default %d). 0 keeps the command in the foreground until it finishes or hits timeout_ms — use it when this turn needs the result and the command fits the foreground deadline; cancelling the turn kills the command. One case still promotes the call: a command that exits while its process group still runs returns a job handle instead of blocking the turn on those descendants.", shellMaxYieldMs, ShellDefaultYieldMs),
			},
			"run_in_background": map[string]any{
				"type":        "boolean",
				"description": "Set true to start the command as a background job and return its job id without waiting.",
			},
		},
		"required":             []string{"command"},
		"additionalProperties": false,
	}
}

func (ShellTool) IsReadOnly() bool { return false }

func (t ShellTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := decodeInstructionArgs[shellArgs](raw)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Command) == "" {
		return "", fmt.Errorf("command is required")
	}
	if a.TimeoutMs != nil && *a.TimeoutMs < 0 {
		return "", fmt.Errorf("timeout_ms must not be negative")
	}
	if a.YieldTimeMs != nil && *a.YieldTimeMs < 0 {
		return "", fmt.Errorf("yield_time_ms must not be negative")
	}
	if a.Description != "" {
		log.Debugf("shell tool description=%v command=%v", a.Description, a.Command)
	}

	if finding := shellanalysis.DetectInteractive(a.Command); finding != nil {
		return "", finding.Error()
	}

	resolvedWorkdir, err := resolveCommandWorkdir(a.Workdir, t.BaseDir)
	if err != nil {
		return "", err
	}
	var logDir string
	if sessionDir := SessionDirFromContext(ctx); sessionDir != "" {
		logDir = sessionJobLogsDir(sessionDir)
	}
	// A foreground command must always be bounded by one of the two mechanisms
	// below: a hard deadline, or a yield budget that hands it to a background
	// job. With neither, the wait after start would block the turn until the
	// process exits. Both are resolved before the job starts so the deadline can
	// be decided with the yield budget in hand.
	promotable := false
	if !a.RunInBackground {
		promotable = autoBackgroundAllowed(a.Command)
	}
	// Resolve the search shape from the caller's original intent: a foreground
	// search that is later promoted still gets its exit-code-1 explanation,
	// while an explicitly detached job never does.
	searchKind := shellanalysis.SearchNone
	if !a.RunInBackground {
		searchKind = shellanalysis.ClassifyStandaloneSearch(a.Command, t.shellType)
	}
	yieldBudget := time.Duration(0)
	if yieldMs := resolveShellYieldMs(a.YieldTimeMs); yieldMs > 0 && promotable {
		yieldBudget = time.Duration(yieldMs) * time.Millisecond
	}
	timeoutSec := shellTimeoutSecFromMs(a.TimeoutMs, a.RunInBackground)
	if timeoutSec > 0 && time.Duration(timeoutSec)*time.Second <= yieldBudget {
		// The explicit deadline is tighter than the yield window, so promotion
		// would race the deadline and only ever hand back an about-to-die job.
		yieldBudget = 0
	}
	if !a.RunInBackground && timeoutSec <= 0 && yieldBudget <= 0 {
		// timeout_ms: 0 asks for "no deadline", which only an explicitly
		// detached job may have. A foreground command reaches here when it
		// cannot be promoted (no yield timer would ever hand it off) or when
		// promotion was switched off with yield_time_ms: 0, so it keeps the default
		// cap rather than blocking the turn until the process exits.
		timeoutSec = ShellDefaultTimeoutMs / 1000
	}
	job, err := globalJobRegistry.start(ctx, jobStartRequest{
		Command:     a.Command,
		Description: strings.TrimSpace(a.Description),
		Workdir:     resolvedWorkdir,
		TimeoutSec:  timeoutSec,
		ShellType:   t.shellType,
		LogDir:      logDir,
		Detached:    a.RunInBackground,
		SearchKind:  searchKind,
		// The verdict must come from the same args the scheduler classified:
		// stripping is the env-side half of the read-only concurrency grant.
		ReadOnlyShell: shellReadOnlyArgsVerdict(raw, t.shellType).ReadOnly,
	})
	if err != nil {
		return "", err
	}
	started := time.Now()
	if a.RunInBackground {
		return backgroundJobHandle(job, "started in the background", VisibleToolNamesFromContext(ctx)), nil
	}

	if yieldBudget > 0 {
		timer := time.NewTimer(yieldBudget)
		defer timer.Stop()
		// The group boundary is sampled with the select so a command that exits
		// while descendants keep its process group alive promotes the job
		// instead of blocking the turn until they exit on their own.
		groupPending := job.groupPendingSignal()
		select {
		case <-job.done:
			return t.foregroundResult(job, started)
		case <-ctx.Done():
			return t.cancelOrForegroundResult(job, started)
		case <-groupPending:
			if !job.detach() {
				<-job.done
				return t.foregroundResult(job, started)
			}
			return backgroundJobHandle(job, groupPendingReason, VisibleToolNamesFromContext(ctx)), nil
		case <-timer.C:
			if !job.detach() {
				<-job.done
				return t.foregroundResult(job, started)
			}
			return backgroundJobHandle(job, fmt.Sprintf("exceeded the %ds foreground budget", int(yieldBudget/time.Second)), VisibleToolNamesFromContext(ctx)), nil
		}
	}
	// Promotion does not depend on the yield budget: an explicit yield_time_ms: 0
	// (or a command that cannot be promoted) must still not block the turn on
	// descendants the command left behind, so the same group boundary promotes
	// the job here too.
	groupPending := job.groupPendingSignal()
	select {
	case <-job.done:
		return t.foregroundResult(job, started)
	case <-ctx.Done():
		return t.cancelOrForegroundResult(job, started)
	case <-groupPending:
		if !job.detach() {
			<-job.done
			return t.foregroundResult(job, started)
		}
		return backgroundJobHandle(job, groupPendingReason, VisibleToolNamesFromContext(ctx)), nil
	}
}

// cancelOrForegroundResult resolves the race between the caller's cancellation
// and the command completing on its own. Both select cases can be ready at
// once, so the requested stop is not the outcome: after the job settles, its
// final terminal state decides. A job that kept running is reported as
// cancelled; one that had already exited keeps its real exit status instead of
// being overwritten by a stop that lost the race.
func (t ShellTool) cancelOrForegroundResult(j *job, started time.Time) (string, error) {
	j.requestCancel("cancelled", false, false)
	<-j.done
	if j.isKilled() {
		return t.cancelledResult(j)
	}
	return t.foregroundResult(j, started)
}

func (t ShellTool) foregroundResult(j *job, started time.Time) (string, error) {
	// Cleaned on the way out like a job_output read: the same command promoted
	// to a job comes back stripped, so a foreground result must not be the only
	// path that can hand raw escape sequences and redrawn progress to the model.
	output := cleanJobOutputText(j.outputString())
	// A deadline kill is reported through j.exitErr ("timed out after Ns"), and
	// its wall-clock span includes the process-group teardown grace period, so a
	// duration note here would contradict the error the model already sees.
	if !j.isKilled() {
		elapsed := time.Since(started)
		output = appendShellDurationNote(output, elapsed)
		output = appendShellCostNote(output, j.Command, elapsed)
		output = appendShellOutputFilterNote(output, j.Command, t.shellType, elapsed)
	}
	// j.exitErr is published by finish() under j.mu after close(j.done); the
	// foreground path observes it through that happens-before, but reading it
	// here under the lock keeps the dependency explicit and robust if that sync
	// ever changes.
	j.mu.Lock()
	err := j.exitErr
	j.mu.Unlock()
	return output, err
}

func (t ShellTool) cancelledResult(j *job) (string, error) {
	output := cleanJobOutputText(j.outputString())
	return output, fmt.Errorf("command cancelled after output:\n%s", truncateForError(output, 500))
}

// groupPendingReason explains a promotion that happened because the command
// itself exited while descendants in its process group kept running.
const groupPendingReason = "the command exited but its process group is still running"

// backgroundJobHandle is the model-facing text returned when a command is still
// running — either past the foreground budget or after its own exit left
// descendants in its process group. It names the job, tells the model not to
// wait or poll, and warns that the job now runs concurrently.
func backgroundJobHandle(j *job, reason string, visible map[string]struct{}) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[background job %s] %s\n", j.ID, reason)
	fmt.Fprintf(&sb, "status: %s\n", j.statusText())
	if j.LogFile != "" {
		fmt.Fprintf(&sb, "log_file: %s\n", j.LogFile)
	}
	if j.MaxRuntimeSec > 0 {
		// A detached job only carries a deadline when the caller asked for one,
		// so the model must be told: a silent SIGKILL mid-run is otherwise
		// indistinguishable from a crash.
		fmt.Fprintf(&sb, "deadline: %ds from start, then it is killed\n", j.MaxRuntimeSec)
	}
	sb.WriteString("The command keeps running and its output will not be lost. You will be notified when it finishes; do not sleep-wait or busy-poll. If this worker is released (parked) before it finishes, the completion is reported to the main transcript instead.\n")
	sb.WriteString("It may run concurrently with other tool calls: do not start a command that depends on its output before it completes.\n")
	sb.WriteString("Do independent work that does not need this result first; end your turn only when none remains.")
	if jobToolVisible(visible, NameJobOutput) {
		fmt.Fprintf(&sb, " Read incremental output with job_output(%s).", j.ID)
	}
	return sb.String()
}

// shellDurationNoteMin is the minimum elapsed time before a completed command's
// output gets a wall-clock duration note. The model cannot observe how long a
// command took, so without feedback it cannot weigh cheap checks against
// expensive ones when choosing verification scope; sub-second commands are
// left unannotated to keep short outputs clean.
const shellDurationNoteMin = time.Second

// appendShellDurationNote appends the elapsed wall-clock time to command output
// so the model can factor real cost into deciding what to run next. The note is
// rounded to whole seconds: a tenth of a second says nothing about cost, and
// the TUI parses this same text back to label the card when a restored
// transcript carries no recorded duration.
func appendShellDurationNote(output string, elapsed time.Duration) string {
	if elapsed < shellDurationNoteMin {
		return output
	}
	return output + fmt.Sprintf("\n(command took %ds)", int(elapsed.Round(time.Second)/time.Second))
}

// shellCostNoteMin is the elapsed time above which a successful verification
// command gets an explicit cost note. Together with the failure-path guidance,
// this is the feedback loop that lets the model weigh a full re-run against a
// narrower check before spending the time again.
const shellCostNoteMin = 60 * time.Second

// shellTimeoutGuidance is appended to a deadline kill. Without it a timeout
// invites the same command unchanged, which would hit the same deadline again;
// promotion means a long but legitimate command belongs in a background job.
const shellTimeoutGuidance = "Do not re-run the same command unchanged: narrow it to the relevant subset, raise timeout_ms, or start it with run_in_background: true so it keeps running while you do other work."

func appendShellCostNote(output, command string, elapsed time.Duration) string {
	if elapsed < shellCostNoteMin || !isTestOrVerificationCommand(command) {
		return output
	}
	return output + fmt.Sprintf("\n(cost: this verification ran %.0fs — narrow it next time (single package, -run filter), or delegate long checks so you can keep working)", elapsed.Seconds())
}

// exitSignalName returns the signal that terminated a command, or "" when the
// error is not a signal-terminated exit, so the job status detail and the shell
// error agree on the wording.
func exitSignalName(err error) string {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return ""
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return ""
	}
	return status.Signal().String()
}

func shellExitErrorForCommand(command string, exitErr *exec.ExitError, output string, searchKind shellanalysis.SearchKind) error {
	if exitErr == nil {
		return fmt.Errorf("command failed")
	}
	if name := exitSignalName(exitErr); name != "" {
		return fmt.Errorf("signal: %s", name)
	}
	msg := fmt.Sprintf("exit code %d", exitErr.ExitCode())
	if isTestOrVerificationCommand(command) {
		if testOutputShowsBuildFailure(output) {
			msg += ". The build failed before tests could run. Fix compilation first and confirm with a build-only check (for example go build ./... / go vet, cargo check, or tsc --noEmit) — it surfaces the same errors in seconds. Do not re-run the test suite until the build passes, then start with the affected package instead of the full suite"
		} else {
			msg += ". Test or verification command failed. Inspect the first relevant failure; before rerunning a broad test, prefer a focused reproduction for the affected package/test. Do not repeat the same failing command unchanged unless there is a clear reason to expect a different result"
		}
	}
	if hint := searchNoMatchNotice(searchKind, exitErr, output); hint != "" {
		msg += ". " + hint
	}
	return fmt.Errorf("%s", msg)
}

// searchNoMatchNotice renders the shared exit-code-1 explanation for a
// standalone grep/rg that printed nothing. It is used by the foreground error,
// the background completion notification, and the terminal job_output text, so
// all three surfaces speak with one voice. The decision reads the raw
// *exec.ExitError and the raw merged output; it never parses model-facing error
// text. A signal, any other exit code, or any output at all yields no notice.
func searchNoMatchNotice(searchKind shellanalysis.SearchKind, rawExitErr error, output string) string {
	tool, ok := searchNoMatchCandidate(searchKind, rawExitErr)
	if !ok || output != "" {
		return ""
	}
	return "This standalone " + tool + " command exited with code 1 and produced no output; this may mean no lines were selected. Check the pattern and paths (and whether -v was used)."
}

// searchNoMatchCandidate reports whether the search kind and raw exit error can
// produce the notice, without touching the output window. Callers check it
// before reading rawOutput so an ordinary failure never copies the retained
// window (up to 10MB) just to discover there is nothing to explain.
func searchNoMatchCandidate(searchKind shellanalysis.SearchKind, rawExitErr error) (string, bool) {
	tool := ""
	switch searchKind {
	case shellanalysis.SearchGrep:
		tool = "grep"
	case shellanalysis.SearchRipgrep:
		tool = "rg"
	default:
		return "", false
	}
	exitErr, ok := errors.AsType[*exec.ExitError](rawExitErr)
	if !ok || exitSignalName(exitErr) != "" || exitErr.ExitCode() != 1 {
		return "", false
	}
	return tool, true
}

// testOutputShowsBuildFailure reports whether a failed test command died in
// its compile/build phase rather than in test execution. In that case any
// time the runner spent on other packages was wasted, and the cheapest next
// step is a build-only check, so the error guidance steers there explicitly.
func testOutputShowsBuildFailure(output string) bool {
	if output == "" {
		return false
	}
	for _, marker := range []string{
		"[build failed]",           // go test
		"[setup failed]",           // go test
		"error: could not compile", // cargo test
		"error: linking with",      // cargo test
		"Compilation failed",       // various runners
		"compilation terminated",   // gcc/clang via make test
		"SyntaxError: ",            // node/python test entry
		"error TS",                 // tsc diagnostics in test pipelines
		"CompileError",             // ruby/elixir
	} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

func isTestOrVerificationCommand(command string) bool {
	analysis, err := shellanalysis.Analyze(command)
	if err != nil {
		return false
	}
	for _, subcommand := range analysis.Subcommands {
		if isTestOrVerificationArgs(subcommand.LiteralArgs) {
			return true
		}
	}
	return false
}

func isTestOrVerificationArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	command := strings.ToLower(args[0])
	arg := func(index int) string {
		if index >= len(args) {
			return ""
		}
		return strings.ToLower(args[index])
	}
	switch command {
	case "go":
		return arg(1) == "test" || arg(1) == "vet" || arg(1) == "build"
	case "cargo":
		return arg(1) == "test" || arg(1) == "check" || arg(1) == "build"
	case "npm", "pnpm", "yarn":
		return arg(1) == "test"
	case "pytest":
		return true
	case "python", "python3":
		return arg(1) == "-m" && arg(2) == "pytest"
	case "mvn":
		return arg(1) == "test"
	case "gradle", "./gradlew", "gradlew":
		return arg(1) == "test"
	case "make":
		return arg(1) == "test" || arg(1) == "check"
	default:
		return false
	}
}

// truncateForError trims output for inclusion in error messages.
func truncateForError(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "...(truncated)"
}
