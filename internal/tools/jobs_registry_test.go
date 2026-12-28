package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/shellanalysis"
)

type recordingNotifyIssuer struct {
	mu       sync.Mutex
	issued   []notify.CapabilityBinding
	revoked  []notify.Capability
	issueErr error
}

func (i *recordingNotifyIssuer) Issue(binding notify.CapabilityBinding) (notify.Capability, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.issueErr != nil {
		return notify.Capability{}, i.issueErr
	}
	i.issued = append(i.issued, binding)
	return notify.Capability{Endpoint: "127.0.0.1:43210", Token: "test-token", Binding: binding}, nil
}

func (i *recordingNotifyIssuer) Revoke(capability notify.Capability) {
	i.mu.Lock()
	i.revoked = append(i.revoked, capability)
	i.mu.Unlock()
}

func TestJobRegistryInjectsAndRevokesNotificationCapability(t *testing.T) {
	issuer := &recordingNotifyIssuer{}
	sessionDir := t.TempDir()
	t.Setenv(notify.EndpointEnv, "outer-endpoint")
	t.Setenv(notify.TokenEnv, "outer-token")
	t.Setenv(notify.BinaryEnv, "outer-chord")
	ctx := WithNotifyIssuer(
		WithRuntimeID(
			WithSessionEpoch(
				WithTaskAttempt(
					WithTaskID(
						WithAgentID(WithSessionDir(context.Background(), sessionDir), "owner-1"),
						"task-1",
					),
					2,
				),
				7,
			),
			"runtime-1",
		),
		issuer,
	)
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	j, err := registry.start(ctx, jobStartRequest{
		Command: `printf '%s\n' "$CHORD_NOTIFY_ENDPOINT" "$CHORD_NOTIFY_TOKEN" "$CHORD_BIN"`,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-j.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish before timeout")
	}
	chordBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	chordBin, err = filepath.Abs(chordBin)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if got, want := j.output.String(), "127.0.0.1:43210\ntest-token\n"+chordBin+"\n"; got != want {
		t.Fatalf("job environment output = %q, want %q", got, want)
	}
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	if len(issuer.issued) != 1 {
		t.Fatalf("issued capabilities = %d, want 1", len(issuer.issued))
	}
	wantBinding := notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: 7,
		OwnerID: "task-1", TaskID: "task-1", Attempt: 2, SourceJob: j.ID,
	}
	if issuer.issued[0] != wantBinding {
		t.Fatalf("issued binding = %+v, want %+v", issuer.issued[0], wantBinding)
	}
	if len(issuer.revoked) != 1 || issuer.revoked[0].Token != "test-token" {
		t.Fatalf("revoked capabilities = %+v, want one test-token capability", issuer.revoked)
	}
}

func TestJobRegistryMainNotificationCapabilityUsesMainIdentity(t *testing.T) {
	issuer := &recordingNotifyIssuer{}
	sessionDir := t.TempDir()
	ctx := WithNotifyIssuer(
		WithRuntimeID(
			WithSessionEpoch(
				WithAgentID(WithSessionDir(context.Background(), sessionDir), identity.MainAgentID),
				9,
			),
			"runtime-1",
		),
		issuer,
	)
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	j, err := registry.start(ctx, jobStartRequest{Command: "true"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-j.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish before timeout")
	}
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	want := notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: 9,
		OwnerID: identity.MainAgentID, SourceJob: j.ID,
	}
	if len(issuer.issued) != 1 || issuer.issued[0] != want {
		t.Fatalf("issued capability bindings = %+v, want one %+v", issuer.issued, want)
	}
}

func TestJobRegistryCapabilityIssueFailureDoesNotStartJob(t *testing.T) {
	issuer := &recordingNotifyIssuer{issueErr: errors.New("issue failed")}
	sessionDir := t.TempDir()
	ctx := WithNotifyIssuer(WithSessionDir(context.Background(), sessionDir), issuer)
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	if _, err := registry.start(ctx, jobStartRequest{Command: "touch should-not-run"}); err == nil {
		t.Fatal("start error = nil, want notification capability issue failure")
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "should-not-run")); !os.IsNotExist(err) {
		t.Fatalf("shell command ran after capability issue failed: %v", err)
	}
	if len(registry.jobs) != 0 {
		t.Fatalf("registry jobs = %d, want 0", len(registry.jobs))
	}
}

func TestScriptNotifyShellChildHelper(t *testing.T) {
	if os.Getenv("CHORD_NOTIFY_TEST_CHILD") != "1" {
		return
	}
	if err := notify.SendFromEnv(t.Context(), notify.Request{
		EventID: "shell-event-1",
		Kind:    notify.KindNotice,
		Summary: "Shell checkpoint",
	}); err != nil {
		t.Fatalf("SendFromEnv: %v", err)
	}
}

func TestJobRegistryShellCanSendNotificationWithIssuedCapability(t *testing.T) {
	received := make(chan notify.Request, 1)
	receiver, err := notify.NewReceiver(t.Context(), notify.ReceiverOptions{
		RuntimeID: "runtime-1",
		Handler: func(_ context.Context, _ notify.CapabilityBinding, request notify.Request) (notify.DeliveryResult, error) {
			received <- request
			return notify.DeliveryResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	oldValue, hadValue := os.LookupEnv("CHORD_NOTIFY_TEST_CHILD")
	if err := os.Setenv("CHORD_NOTIFY_TEST_CHILD", "1"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if hadValue {
			_ = os.Setenv("CHORD_NOTIFY_TEST_CHILD", oldValue)
		} else {
			_ = os.Unsetenv("CHORD_NOTIFY_TEST_CHILD")
		}
	}()
	sessionDir := t.TempDir()
	ctx := WithNotifyIssuer(
		WithRuntimeID(WithSessionEpoch(WithAgentID(WithSessionDir(context.Background(), sessionDir), "owner-1"), 4), "runtime-1"),
		receiver,
	)
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	j, err := registry.start(ctx, jobStartRequest{
		Command: fmt.Sprintf("%q -test.run=%q", os.Args[0], "^TestScriptNotifyShellChildHelper$"),
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shell job did not finish before timeout")
	}
	select {
	case request := <-received:
		if request.EventID != "shell-event-1" || request.Summary != "Shell checkpoint" {
			t.Fatalf("received request = %+v", request)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shell child did not send a notification before timeout")
	}
	if j.status != jobStatusCompleted {
		t.Fatalf("Shell job status = %q, want completed", j.status)
	}
}

func TestMaybePruneJobLogsRateLimitsSweep(t *testing.T) {
	r := &JobRegistry{jobs: make(map[jobKey]*job)}
	seedStale := func(dir, name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
		old := time.Now().Add(-2 * jobLogRetention)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("age %s: %v", path, err)
		}
		return path
	}

	dir := t.TempDir()
	first := seedStale(dir, "job-first.log")
	r.maybePruneJobLogs(dir)
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("first sweep left %s (err=%v)", first, err)
	}

	// A second sweep inside the interval must not rescan, so a stale file that
	// appears afterwards survives until the interval elapses.
	second := seedStale(dir, "job-second.log")
	r.maybePruneJobLogs(dir)
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("rate-limited sweep removed %s: %v", second, err)
	}

	// A different directory prunes immediately instead of waiting out the
	// interval that belongs to another session's log dir.
	otherDir := t.TempDir()
	other := seedStale(otherDir, "job-other.log")
	r.maybePruneJobLogs(otherDir)
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("sweep for a new dir left %s (err=%v)", other, err)
	}
}

func TestJobStartBlocksBeforePruningWhenJobIDMigrationIsUntrusted(t *testing.T) {
	sessionDir := t.TempDir()
	mailboxPath := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	if err := os.MkdirAll(filepath.Dir(mailboxPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mailboxPath, []byte("{\"message_id\":\"job-result-91\"}\nnot-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureJobIDCounterAtLeast(t.Context(), sessionDir, 0); err == nil {
		t.Fatal("EnsureJobIDCounterAtLeast = nil, want corrupt legacy mailbox error")
	}

	logDir := sessionJobLogsDir(sessionDir)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleLog := filepath.Join(logDir, "12.log")
	if err := os.WriteFile(staleLog, []byte("keep until floor migration is trustworthy"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * jobLogRetention)
	if err := os.Chtimes(staleLog, old, old); err != nil {
		t.Fatal(err)
	}

	r := &JobRegistry{jobs: make(map[jobKey]*job)}
	ctx := WithSessionDir(context.Background(), sessionDir)
	if _, err := r.start(ctx, jobStartRequest{
		Command: "printf started",
		LogDir:  logDir,
	}); err == nil {
		t.Fatal("JobRegistry.start = nil, want untrusted job ID migration error")
	}
	if _, err := os.Stat(staleLog); err != nil {
		t.Fatalf("stale job log was removed before migration became trustworthy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, jobIDCounterFileName)); !os.IsNotExist(err) {
		t.Fatalf("job ID counter exists after failed start: %v", err)
	}
	if len(r.jobs) != 0 {
		t.Fatalf("started jobs = %d, want none", len(r.jobs))
	}
}

// A failed disk write must not cost the model its output: io.MultiWriter stops
// at the first error, so an error from the log sink would otherwise drop the
// bytes from the in-memory window and kill the child process mid-run.
func TestJobLogWriteFailureKeepsTeedMemoryCopy(t *testing.T) {
	sessionDir := t.TempDir()
	writer, err := openRotatingJobLog(sessionDir, filepath.Join(sessionDir, "job-1.log"))
	if err != nil {
		t.Fatalf("openRotatingJobLog: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close log: %v", err)
	}
	mem := newTailWriter(maxOutputBytes)
	tee := io.MultiWriter(writer, mem)
	if _, err := tee.Write([]byte("kept")); err != nil {
		t.Fatalf("tee write = %v, want the log failure swallowed", err)
	}
	if got := mem.String(); got != "kept" {
		t.Fatalf("memory copy = %q, want %q", got, "kept")
	}
}

// The dedup answer has to outlive the job entry: eviction reclaims the output
// buffer, and an evicted-but-already-surfaced job must not be delivered again
// when its notification is replayed.
func TestClaimReportedSurvivesEviction(t *testing.T) {
	r := &JobRegistry{jobs: make(map[jobKey]*job)}
	r.jobs[keyForJob("", "job-1")] = &job{ID: "job-1", finished: true}
	if !r.claimReported("", "job-1") {
		t.Fatal("first claim = false, want true")
	}
	// Push the retained count past the cap so the real eviction path runs;
	// job-1 has the oldest finish time, so it is the one dropped.
	for i := range maxRetainedFinishedJobs + 1 {
		id := fmt.Sprintf("old-%d", i)
		r.jobs[keyForJob("", id)] = &job{ID: id, finished: true, finishedAt: time.Unix(int64(i), 0)}
	}
	r.mu.Lock()
	r.evictFinishedLocked()
	r.mu.Unlock()
	if _, ok := r.jobs[keyForJob("", "job-1")]; ok {
		t.Fatal("job-1 survived eviction; the test did not exercise the path")
	}
	if r.claimReported("", "job-1") {
		t.Fatal("claim after eviction = true, want false: the result was already surfaced")
	}
	// An id the registry never owned is still delivered: it cannot know the
	// result reached the model and must not silently drop a replay.
	if !r.claimReported("", "job-unknown") {
		t.Fatal("unknown id claim = false, want true")
	}
}

// A finished job whose completion notification has not been acknowledged
// still counts toward headless running_jobs, so eviction must keep it even
// when it is the oldest finished job.
func TestEvictionKeepsJobsWithPendingNotification(t *testing.T) {
	r := &JobRegistry{jobs: make(map[jobKey]*job)}
	r.jobs[keyForJob("", "job-pending")] = &job{ID: "job-pending", finished: true, notifyPending: true}
	for i := range maxRetainedFinishedJobs + 1 {
		id := fmt.Sprintf("old-%d", i)
		r.jobs[keyForJob("", id)] = &job{ID: id, finished: true, finishedAt: time.Unix(int64(i), 0)}
	}
	r.mu.Lock()
	r.evictFinishedLocked()
	r.mu.Unlock()
	if _, ok := r.jobs[keyForJob("", "job-pending")]; !ok {
		t.Fatal("eviction dropped a job whose completion notification is still pending")
	}
	if _, ok := r.jobs[keyForJob("", "old-0")]; ok {
		t.Fatal("old-0 survived eviction; the test did not exercise the path")
	}
}

func TestCompletionMessageOmitsFollowUpForSuccessfulJob(t *testing.T) {
	j := &job{
		ID:          "job-7",
		Description: "Run the full test suite",
		Command:     "go test ./...",
		output:      newTailWriter(maxOutputBytes),
	}
	if _, err := j.output.Write([]byte("ok\n")); err != nil {
		t.Fatalf("write output: %v", err)
	}

	msg := j.completionMessage(jobStatusCompleted, "completed (exit code 0)")
	for _, want := range []string{
		"[Background job job-7 finished]",
		"Status: completed (exit code 0)",
		"Purpose: Run the full test suite",
		"Command: go test ./...",
		"Relevant output:\nok",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("completion message missing %q:\n%s", want, msg)
		}
	}
	// A successful completion is informational: pointing the model at
	// job_output only invites a redundant read.
	if strings.Contains(msg, "job_output(") {
		t.Fatalf("successful completion must not ask for another read:\n%s", msg)
	}
}

func TestCompletionMessageCarriesElapsedAndQuietDurations(t *testing.T) {
	started := time.Unix(1_700_000_000, 0)
	j := &job{
		ID:          "job-timed",
		Command:     "make build",
		Description: "build it",
		StartedAt:   started,
		output:      newTailWriter(maxOutputBytes),
		finishedAt:  started.Add(95 * time.Second),
		status:      jobStatusCompleted,
	}
	if _, err := j.output.Write([]byte("ok\n")); err != nil {
		t.Fatalf("write output: %v", err)
	}
	j.output.lastOutputAt = started.Add(90 * time.Second)

	msg := j.completionMessage(jobStatusCompleted, "completed (exit code 0)")
	for _, want := range []string{
		"Status: completed (exit code 0)",
		"Elapsed: 1m35s",
		"Quiet: 5s",
		"Purpose: build it",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("timed completion message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "no output") {
		t.Fatalf("a job with output must not claim it had none:\n%s", msg)
	}
}

// A job that never printed anything was not "quiet" after output, so the
// labeled field says which it is instead of leaving the number to imply it —
// and it uses the same words job_list uses for the same fact.
func TestCompletionMessageReportsNoOutputYetWithoutClaimingStuck(t *testing.T) {
	started := time.Unix(1_700_000_000, 0)
	j := &job{
		ID:         "job-silent",
		Command:    "make build",
		StartedAt:  started,
		output:     newTailWriter(maxOutputBytes),
		finishedAt: started.Add(2 * time.Minute),
		status:     jobStatusCompleted,
	}
	msg := j.completionMessage(jobStatusCompleted, "completed (exit code 0)")
	for _, want := range []string{"Elapsed: 2m00s", "Quiet: no output 2m00s"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("silent completion message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "stuck") || strings.Contains(msg, "dead") {
		t.Fatalf("a completion message must not diagnose the runner:\n%s", msg)
	}
}

func TestJobStateQuietDurationUsesFinishedAtAndStartFallback(t *testing.T) {
	started := time.Unix(1_700_000_000, 0)
	finished := started.Add(4 * time.Minute)

	withOutput := JobState{
		Status:       string(jobStatusCompleted),
		StartedAt:    started,
		FinishedAt:   finished,
		LastOutputAt: started.Add(3 * time.Minute),
	}
	if got := withOutput.QuietDuration(finished.Add(time.Hour)); got != time.Minute {
		t.Fatalf("terminal quiet duration = %v, want it frozen at FinishedAt", got)
	}
	if !withOutput.HasOutput() {
		t.Fatal("a job with LastOutputAt must report output")
	}

	silent := JobState{Status: string(jobStatusRunning), StartedAt: started}
	if got := silent.QuietDuration(started.Add(90 * time.Second)); got != 90*time.Second {
		t.Fatalf("silent running quiet duration = %v, want the start-to-now span", got)
	}
	if silent.HasOutput() {
		t.Fatal("a job with no LastOutputAt must report no output")
	}
	if !silent.QuietWarning(started.Add(quietWarnAfter)) {
		t.Fatal("a running job at the warn threshold must report a quiet warning")
	}
	if (JobState{Status: string(jobStatusCompleted), StartedAt: started, FinishedAt: finished}).QuietWarning(finished) {
		t.Fatal("a terminal job must never raise a live quiet warning")
	}
}

// The renderings of one measurement must stay siblings: a labeled field, the
// compact row label, and a sentence all quote the same words, so no surface can
// drift into its own spelling of "this job has not printed yet".
func TestJobQuietWordingComesFromOneSource(t *testing.T) {
	started := time.Unix(1_700_000_000, 0)
	quiet := JobState{Status: string(jobStatusRunning), StartedAt: started, LastOutputAt: started.Add(30 * time.Second)}
	silent := JobState{Status: string(jobStatusRunning), StartedAt: started}
	now := started.Add(90 * time.Second)

	if got := jobQuietFieldValue(quiet, now); got != "1m00s" {
		t.Fatalf("quiet field value = %q, want the bare duration", got)
	}
	if got := JobQuietLabel(quiet, now); got != "quiet 1m00s" {
		t.Fatalf("quiet label = %q, want the measurement named for a one-line row", got)
	}
	if got := jobQuietPhrase(quiet, now); got != "quiet 1m00s" {
		t.Fatalf("quiet phrase = %q, want the measurement named in prose", got)
	}
	if got := jobQuietFieldValue(silent, now); got != "no output 1m30s" {
		t.Fatalf("silent field value = %q, want the no-output marker", got)
	}
	if got := JobQuietLabel(silent, now); got != "no output 1m30s" {
		t.Fatalf("silent label = %q, want the same words as the labeled field", got)
	}
	if got := jobQuietPhrase(silent, now); got != "no output 1m30s" {
		t.Fatalf("silent phrase = %q, want the same words as the labeled field", got)
	}
	// Past the observation threshold the prose adds what the number cannot say;
	// only a running job reaches it, so a terminal field never carries it.
	phrase := jobQuietPhrase(silent, started.Add(quietWarnAfter))
	if !strings.HasSuffix(phrase, "no output "+FormatElapsed(quietWarnAfter)+"; the runner may still be working") {
		t.Fatalf("quiet phrase at the warn threshold = %q, want the observation appended", phrase)
	}
}

func TestJobListShowsQuietDurationNextToElapsed(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	started := time.Now().Add(-12 * time.Minute)
	j := &job{
		ID:          "job-quiet",
		AgentID:     jobTestOwner,
		Description: "npm run watch",
		Command:     "npm run watch",
		StartedAt:   started,
		output:      newTailWriter(maxOutputBytes),
		status:      jobStatusRunning,
		cancelCh:    make(chan string, 1),
		done:        make(chan struct{}),
	}
	globalJobRegistry.mu.Lock()
	globalJobRegistry.jobs[keyForJob("", j.ID)] = j
	globalJobRegistry.mu.Unlock()

	out, err := (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute: %v", err)
	}
	for _, want := range []string{"job-quiet", "running", "no output 12m00s", "the runner may still be working", "npm run watch"} {
		if !strings.Contains(out, want) {
			t.Fatalf("job_list missing %q:\n%s", want, out)
		}
	}
	// The registry's shutdown wait follows done; this fake job has no runner to
	// close it, and cleanup would otherwise sit out the stop grace window.
	close(j.done)
}

func TestJobListEscapesLabelLineBreaks(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	started := time.Now().Add(-2 * time.Second)
	jobs := []*job{
		{ID: "90", AgentID: jobTestOwner, Description: "description\n99  running  1s  continuation", Command: "printf description", StartedAt: started, output: newTailWriter(maxOutputBytes), status: jobStatusRunning, cancelCh: make(chan string, 1), done: make(chan struct{})},
		{ID: "91", AgentID: jobTestOwner, Command: "printf command\r\n99  running  1s  continuation", StartedAt: started.Add(time.Second), output: newTailWriter(maxOutputBytes), status: jobStatusRunning, cancelCh: make(chan string, 1), done: make(chan struct{})},
	}
	globalJobRegistry.mu.Lock()
	for _, j := range jobs {
		globalJobRegistry.jobs[keyForJob("", j.ID)] = j
	}
	globalJobRegistry.mu.Unlock()
	t.Cleanup(func() {
		for _, j := range jobs {
			close(j.done)
		}
	})

	out, err := (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute: %v", err)
	}
	if strings.Count(out, "\n") != 1 || strings.Contains(out, "\r") {
		t.Fatalf("job_list did not keep labels on one physical line: %q", out)
	}
	for _, want := range []string{`description\n99  running  1s  continuation`, `printf command\r\n99  running  1s  continuation`, "90  running", "91  running"} {
		if !strings.Contains(out, want) {
			t.Fatalf("job_list output missing %q: %q", want, out)
		}
	}
}

func TestJobOutputWaitExitTimesOutWithNoticeWhileJobKeepsRunning(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })
	jobOutputWaitMs = 60

	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 5", "timed out wait", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	for _, want := range []string{
		"[status: running]",
		"[notice] wait: exit timed out after",
		"no output 0s",
		"Do other work or end the turn if none remains. No completion notification.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("wait:exit timeout result missing %q:\n%s", want, out)
		}
	}
	requireNoJobOutputStopPolling(t, out)
	if strings.Count(out, "timed out") != 1 || strings.Contains(out, "owner") || strings.Contains(out, "session switch") {
		t.Fatalf("unexpected guidance for a timeout without notifications:\n%s", out)
	}
	// New fact lines must stay `[notice] `-prefixed meta lines; otherwise the
	// folded-card summary would count them as fresh output.
	for line := range strings.SplitSeq(strings.TrimRight(out, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "[status: ") || strings.HasPrefix(trimmed, "[notice] ") {
			continue
		}
		t.Fatalf("wait:exit result carried a non-meta line %q:\n%s", trimmed, out)
	}
}

func TestJobOutputConsecutiveExitTimeoutsEscalate(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })
	jobOutputWaitMs = 30

	ctx := WithEventSender(jobTestCtx(), &recordingEventSender{ch: make(chan any, 1)})
	id, err := ExecuteJobForTest(ctx, "sleep 5", "repeated timeouts", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	first := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if strings.Contains(first, "consecutive timeouts") {
		t.Fatalf("first timeout must not escalate:\n%s", first)
	}
	for _, count := range []string{"2", "3", "4"} {
		out := runJobOutput(t, map[string]any{"job_id": id, "wait": jobWaitExit})
		for _, want := range []string{
			"[notice] wait: exit timed out after",
			// The count stays visible, and the next action is the executable
			// one: the owner's completion is delivered, so it can end the turn.
			count + " consecutive timeouts. Completion notification enabled: if nothing else depends on it now, end the turn; the result will be delivered.",
			"[status: running]",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("timeout %s missing %q:\n%s", count, want, out)
			}
		}
		requireNoJobOutputStopPolling(t, out)
		if strings.Count(out, "wait:") != 1 || strings.Contains(out, "owner") || strings.Contains(out, "session switch") {
			t.Fatalf("repeated timeout contains unrelated guidance:\n%s", out)
		}
	}
}

func TestExitWaitStreakIsPerReaderAndResetsOnProgress(t *testing.T) {
	j := &job{ID: "job-streak"}
	if got := j.noteExitWaitOutcome("main", true, false); got != 1 {
		t.Fatalf("first timeout streak = %d, want 1", got)
	}
	if got := j.noteExitWaitOutcome("main", true, false); got != 2 {
		t.Fatalf("second timeout streak = %d, want 2", got)
	}
	if got := j.noteExitWaitOutcome("main", false, false); got != 2 {
		t.Fatalf("read without progress streak = %d, want 2", got)
	}
	if got := j.noteExitWaitOutcome("main", false, true); got != 0 {
		t.Fatalf("progress must reset the streak, got %d", got)
	}
	if got := j.noteExitWaitOutcome("worker", true, false); got != 1 {
		t.Fatalf("another reader starts its own streak, got %d", got)
	}
}

func TestJobOutputWaitExitContextCancellationIsNotReportedAsTimeout(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })
	jobOutputWaitMs = 10_000

	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 5", "cancelled wait", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	ctx, cancel := context.WithCancel(jobTestCtx())
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := (JobOutputTool{}).Execute(ctx, mustMarshal(t, map[string]any{"job_id": id, "wait": "exit"}))
		done <- result{out: out, err: err}
	}()
	// Let the call reach its blocked wait before cancelling it; the tool itself
	// only attempts the wait while the job is still running.
	time.Sleep(200 * time.Millisecond)
	cancel()
	got := <-done
	if got.err != nil {
		t.Fatalf("JobOutputTool.Execute with a cancelled wait: %v", got.err)
	}
	out := got.out
	if !strings.Contains(out, "was cancelled by the caller") {
		t.Fatalf("cancelled wait result missing the cancellation fact:\n%s", out)
	}
	if strings.Contains(out, "timed out") {
		t.Fatalf("cancellation must not be reported as a wait timeout:\n%s", out)
	}
	if !strings.Contains(out, "[status: running]") {
		t.Fatalf("cancelled wait must still report the running job:\n%s", out)
	}
}

func TestCompletionMessagePointsAtOutputAfterFailure(t *testing.T) {
	j := &job{
		ID:      "job-8",
		Command: "echo hi",
		output:  newTailWriter(maxOutputBytes),
	}
	msg := j.completionMessage(jobStatusFailed, "exit code 1")
	if strings.Contains(msg, "Purpose:") {
		t.Fatalf("completion message should omit purpose when description is empty:\n%s", msg)
	}
	if !strings.Contains(msg, "Command: echo hi") {
		t.Fatalf("completion message missing command:\n%s", msg)
	}
	if !strings.Contains(msg, "job_output(job-8)") {
		t.Fatalf("failed completion must point at job_output:\n%s", msg)
	}
}

// searchFailureJob builds a job for the shared exit-code-1 notice tests with
// the given search kind, raw cmd.Wait exit code, merged raw output, and state.
func searchFailureJob(t *testing.T, kind shellanalysis.SearchKind, code int, output string, status jobStatus) *job {
	t.Helper()
	j := &job{
		ID:         "job-search",
		Command:    "grep -r needle .",
		searchKind: kind,
		status:     status,
		detail:     "exit code 1",
		finished:   status != jobStatusRunning,
		output:     newTailWriter(maxOutputBytes),
		rawExitErr: exitErrorWithCode(t, code),
	}
	if output != "" {
		if _, err := j.output.Write([]byte(output)); err != nil {
			t.Fatalf("write output: %v", err)
		}
	}
	return j
}

// A promoted standalone search fails after the tool call already returned a
// job handle, so the completion notification is the only place the model can
// learn that exit code 1 may just mean no lines were selected.
func TestCompletionMessageExplainsEmptyStandaloneSearchFailure(t *testing.T) {
	const notice = "may mean no lines were selected"
	j := searchFailureJob(t, shellanalysis.SearchGrep, 1, "", jobStatusFailed)
	msg := j.completionMessage(jobStatusFailed, "failed (exit code 1)")
	if !strings.Contains(msg, notice) {
		t.Fatalf("completion message missing the no-match explanation:\n%s", msg)
	}
	if !strings.Contains(msg, "Status: failed (exit code 1)") {
		t.Fatalf("completion message lost its status line:\n%s", msg)
	}
	if !strings.Contains(msg, "job_output(job-search)") {
		t.Fatalf("failed completion must still point at job_output:\n%s", msg)
	}
	for _, tc := range []struct {
		name string
		job  *job
	}{
		{name: "non-empty output", job: searchFailureJob(t, shellanalysis.SearchGrep, 1, "0\n", jobStatusFailed)},
		{name: "other exit code", job: searchFailureJob(t, shellanalysis.SearchGrep, 2, "", jobStatusFailed)},
		{name: "not a search", job: searchFailureJob(t, shellanalysis.SearchNone, 1, "", jobStatusFailed)},
		{name: "not terminal", job: searchFailureJob(t, shellanalysis.SearchGrep, 1, "", jobStatusRunning)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.job.completionMessage(jobStatusFailed, "failed"); strings.Contains(got, notice) {
				t.Fatalf("completion message must stay plain:\n%s", got)
			}
		})
	}
}

// job_output ends a failed search with the same explanation and still keeps the
// command output untouched and the status line last.
func TestRenderJobOutputExplainsEmptyStandaloneSearchFailure(t *testing.T) {
	const notice = "may mean no lines were selected"
	j := searchFailureJob(t, shellanalysis.SearchRipgrep, 1, "", jobStatusFailed)
	statusText, noticeText := j.statusLineWithSearchNotice()
	got := renderJobOutput("", "", 0, "", statusText, noticeText)
	if !strings.Contains(got, notice) {
		t.Fatalf("terminal job_output missing the no-match explanation: %q", got)
	}
	if !strings.HasSuffix(got, "[status: failed (exit code 1)]") {
		t.Fatalf("terminal job_output must keep the status line last: %q", got)
	}
	for _, tc := range []struct {
		name string
		job  *job
	}{
		{name: "non-empty output", job: searchFailureJob(t, shellanalysis.SearchRipgrep, 1, "0\n", jobStatusFailed)},
		{name: "other exit code", job: searchFailureJob(t, shellanalysis.SearchRipgrep, 2, "", jobStatusFailed)},
		{name: "not terminal", job: searchFailureJob(t, shellanalysis.SearchRipgrep, 1, "", jobStatusRunning)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statusText, noticeText := tc.job.statusLineWithSearchNotice()
			if got := renderJobOutput("", "", 0, "", statusText, noticeText); strings.Contains(got, notice) {
				t.Fatalf("terminal job_output must stay plain: %q", got)
			}
		})
	}
}

// The status line and the notice come from one snapshot, so a job that
// finishes while job_output is rendering can never print a failed status
// without the explanation that belongs to it.
func TestRenderJobOutputKeepsStatusAndSearchNoticeConsistent(t *testing.T) {
	const notice = "may mean no lines were selected"
	j := searchFailureJob(t, shellanalysis.SearchGrep, 1, "", jobStatusRunning)
	if statusText, got := j.statusLineWithSearchNotice(); statusText != "running" || got != "" {
		t.Fatalf("running snapshot = (%q, %q), want (running, no notice)", statusText, got)
	}
	statusText, noticeText := j.statusLineWithSearchNotice()
	if got := renderJobOutput("", "", 0, "", statusText, noticeText); strings.Contains(got, notice) || !strings.HasSuffix(got, "[status: running]") {
		t.Fatalf("running job_output = %q, want a plain running status", got)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			statusText, noticeText := j.statusLineWithSearchNotice()
			got := renderJobOutput("", "", 0, "", statusText, noticeText)
			if strings.Contains(got, "[status: failed") && !strings.Contains(got, notice) {
				t.Errorf("failed status rendered without the notice: %q", got)
			}
			if strings.Contains(got, notice) && !strings.Contains(got, "[status: failed") {
				t.Errorf("notice rendered without a failed status: %q", got)
			}
		}
	}()
	j.mu.Lock()
	j.finished = true
	j.status = jobStatusFailed
	j.mu.Unlock()
	<-done
	statusText, noticeText = j.statusLineWithSearchNotice()
	if statusText != "failed (exit code 1)" || !strings.Contains(noticeText, notice) {
		t.Fatalf("finished snapshot = (%q, %q), want the failed status with the notice", statusText, noticeText)
	}
}

func TestRelevantOutputForCompletionKeepsTheTail(t *testing.T) {
	j := &job{ID: "job-9", output: newTailWriter(maxOutputBytes)}
	if _, err := j.output.Write([]byte(strings.Repeat("x", 900) + "FATAL: boom")); err != nil {
		t.Fatalf("write output: %v", err)
	}
	snippet := j.relevantOutputForCompletion()
	if !strings.Contains(snippet, "FATAL: boom") {
		t.Fatalf("snippet must keep the tail, got %q", snippet)
	}
	if !strings.HasPrefix(snippet, "...(showing the last") {
		t.Fatalf("oversized snippet must be marked as a tail excerpt, got %q", snippet)
	}
}

// Two batched reads by the same agent must split the window between them, not
// replay or drop it.
func TestReadIncrementalConcurrentClaimsDeliverEachByteOnce(t *testing.T) {
	j := &job{ID: "job-concurrent", output: newTailWriter(1 << 16)}
	const payload = "0123456789"
	if _, err := j.output.Write([]byte(payload)); err != nil {
		t.Fatalf("write output: %v", err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var got strings.Builder
	for range 2 {
		wg.Go(func() {
			chunk, _ := j.readIncremental("agent-1")
			mu.Lock()
			got.WriteString(chunk)
			mu.Unlock()
		})
	}
	wg.Wait()
	if got.String() != payload {
		t.Fatalf("concurrent claims = %q, want each byte exactly once", got.String())
	}
}

func TestSummarizeJobCommandKeepsFirstLineAndTruncates(t *testing.T) {
	if got := summarizeJobCommand("echo first\necho second"); got != "echo first" {
		t.Fatalf("summarizeJobCommand = %q, want only the first line", got)
	}
	got := summarizeJobCommand(strings.Repeat("x", 300))
	if len(got) <= 200 || !strings.HasSuffix(got, "...(truncated)") {
		t.Fatalf("summarizeJobCommand(long) = %q, want a truncated first line", got)
	}
}

// A cancel that suppresses the notification also clears an earlier promotion's
// detached flag: the terminal state is delivered as a foreground result or not
// at all, never twice, and never into a session that no longer owns the job.
// This pins the last-writer-wins contract between detach and requestCancel that
// a session switch and an agent stop rely on.
func TestRequestCancelClearsPromotedDetach(t *testing.T) {
	j := &job{status: jobStatusRunning, cancelCh: make(chan string, 1)}
	if !j.detach() {
		t.Fatal("detach on a running job must report true")
	}
	if !j.detached {
		t.Fatal("detach must mark the job background-owned")
	}
	if !j.requestCancel("terminated on session switch", false, false) {
		t.Fatal("requestCancel on a running job must report true")
	}
	if j.detached {
		t.Fatal("a notification-suppressing cancel must clear the promoted detached flag")
	}
	if j.status != jobStatusStopping {
		t.Fatalf("status = %q, want %q", j.status, jobStatusStopping)
	}
	if j.isKilled() {
		// isKilled reports the terminal status, which a pending cancel has not
		// set: the job is still stopping, not killed.
		t.Fatal("a pending cancel must not report a terminal kill")
	}
}

// NotifiesOnFinish is the live half of PendingWake, which headless running_jobs
// counts, so it must say exactly whether finish will deliver a completion
// notification: a detached job and an operator stop of one do, a foreground job
// and a notification-suppressing cancel (session switch, agent stop) do not,
// and a finished job has nothing left to deliver.
func TestJobStateNotifiesOnFinishTracksCompletionDelivery(t *testing.T) {
	sender := &recordingEventSender{ch: make(chan any, 1)}
	newJob := func(detached bool) *job {
		return &job{status: jobStatusRunning, detached: detached, eventSender: sender, cancelCh: make(chan string, 1), done: make(chan struct{}), settled: make(chan struct{})}
	}

	if newJob(false).state().NotifiesOnFinish {
		t.Fatal("a foreground job reports through its shell call, not a notification")
	}
	if !newJob(true).state().NotifiesOnFinish {
		t.Fatal("a detached job must report that its end delivers a notification")
	}
	noSender := newJob(true)
	noSender.eventSender = nil
	if noSender.state().NotifiesOnFinish {
		t.Fatal("a detached job without an event sender cannot deliver a notification")
	}

	userStopped := newJob(true)
	if !userStopped.stopByUser("stopped by user") {
		t.Fatal("stopByUser on a running job must report true")
	}
	if state := userStopped.state(); state.Status != string(jobStatusStopping) || !state.NotifiesOnFinish {
		t.Fatalf("operator stop of a detached job = %+v, want stopping and still notifying", state)
	}

	killed := newJob(true)
	if !killed.requestCancel("terminated on session switch", false, false) {
		t.Fatal("requestCancel on a running job must report true")
	}
	if state := killed.state(); state.Status != string(jobStatusStopping) || state.NotifiesOnFinish {
		t.Fatalf("job_kill of a detached job = %+v, want stopping without a notification", state)
	}

	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	finished := newJob(true)
	finished.ID = "job-tracks-delivery"
	registry.jobs[keyForJob("", finished.ID)] = finished
	registry.finish(finished, jobStatusCompleted, "exit code 0", nil)
	<-sender.ch
	if state := finished.state(); state.NotifiesOnFinish || !state.NotificationPending || !state.PendingWake() {
		t.Fatalf("finished job = %+v, want a delivered-but-unconsumed notification counted as pending", state)
	}
	registry.ackNotification("", finished.ID)
	if state := finished.state(); state.NotificationPending || state.PendingWake() {
		t.Fatalf("finished job after ack = %+v, want no pending wake", state)
	}
}

// headless running_jobs must stay above zero while a finished job's completion
// notification sits unprocessed in the agent queue: an idle published in that
// window would otherwise look final and let an integration stop consuming
// events before the JOB RESULT arrives.
func TestJobStatePendingWakeSurvivesUntilAgentAcks(t *testing.T) {
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	entered := make(chan struct{})
	release := make(chan struct{})
	j := &job{
		ID:          "job-pending-wake",
		status:      jobStatusRunning,
		detached:    true,
		eventSender: &blockingEventSender{entered: entered, release: release},
		cancelCh:    make(chan string, 1),
		done:        make(chan struct{}),
		settled:     make(chan struct{}),
	}
	registry.jobs[keyForJob("", j.ID)] = j
	if !j.state().PendingWake() {
		t.Fatal("a live detached job must count as a pending wake")
	}
	finished := make(chan struct{})
	go func() {
		registry.finish(j, jobStatusCompleted, "exit code 0", nil)
		close(finished)
	}()
	<-entered
	if state := j.state(); state.Active() || !state.NotificationPending || !state.PendingWake() {
		t.Fatalf("job mid-delivery = %+v, want finished with a pending notification", state)
	}
	close(release)
	<-finished
	if state := j.state(); !state.NotificationPending || !state.PendingWake() {
		t.Fatalf("job after delivery = %+v, want pending until the agent acks", state)
	}
	registry.ackNotification("", j.ID)
	if state := j.state(); state.NotificationPending || state.PendingWake() {
		t.Fatalf("job after ack = %+v, want no pending wake", state)
	}
}

func TestStopAllForSessionWaitsForCompletionDelivery(t *testing.T) {
	sessionDir := t.TempDir()
	registry := &JobRegistry{
		jobs:           make(map[jobKey]*job),
		claimed:        make(map[jobKey]struct{}),
		cancelledTasks: make(map[TaskAttempt]int),
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	j := &job{
		ID:          "1",
		SessionDir:  sessionDir,
		status:      jobStatusCompleted,
		detached:    true,
		eventSender: &blockingEventSender{entered: entered, release: release},
		done:        make(chan struct{}),
		settled:     make(chan struct{}),
	}
	registry.jobs[keyForJob(sessionDir, j.ID)] = j
	finishDone := make(chan struct{})
	go func() {
		registry.finish(j, jobStatusCompleted, "exit code 0", nil)
		close(finishDone)
	}()
	<-entered

	switchDone := make(chan error, 1)
	go func() {
		_, err := registry.stopAllForSession(sessionDir, "session switch")
		switchDone <- err
	}()
	select {
	case err := <-switchDone:
		t.Fatalf("session switch returned before completion delivery finished: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(release)
	select {
	case <-finishDone:
	case <-time.After(time.Second):
		t.Fatal("job completion delivery did not finish")
	}
	select {
	case err := <-switchDone:
		if err != nil {
			t.Fatalf("stopAllForSession: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("session switch did not finish after completion delivery")
	}
	if len(registry.jobs) != 0 {
		t.Fatalf("jobs after session switch = %v, want empty", registry.jobs)
	}
}

type blockingEventSender struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingEventSender) SendAgentEvent(string, string, any) {
	close(s.entered)
	<-s.release
}

// A job is readable by more than its owner, so one reader must not consume
// another's output or advance another's anti-polling streak. Before readers had
// their own cursors, a single main-agent read left the owner with an empty
// window and a streak that refused its next calls outright.
func TestReadersDoNotConsumeEachOthersOutputOrStreak(t *testing.T) {
	j := &job{ID: "job-two-readers", output: newTailWriter(1 << 16)}
	if _, err := j.output.Write([]byte("first batch\n")); err != nil {
		t.Fatalf("write output: %v", err)
	}

	if chunk, _ := j.readIncremental("main"); chunk != "first batch\n" {
		t.Fatalf("main read %q, want the full output", chunk)
	}
	if chunk, _ := j.readIncremental("owner"); chunk != "first batch\n" {
		t.Fatalf("owner read %q, want the same output main already read", chunk)
	}

	// Each reader advances independently from here.
	if _, err := j.output.Write([]byte("second batch\n")); err != nil {
		t.Fatalf("write output: %v", err)
	}
	if chunk, _ := j.readIncremental("owner"); chunk != "second batch\n" {
		t.Fatalf("owner read %q, want only the new output", chunk)
	}
	if chunk, _ := j.readIncremental("owner"); chunk != "" {
		t.Fatalf("owner re-read %q, want nothing left", chunk)
	}
	if chunk, _ := j.readIncremental("main"); chunk != "second batch\n" {
		t.Fatalf("main read %q, want the new output the owner already consumed", chunk)
	}

	// Streaks are per reader: main reaching the advisory threshold leaves the
	// owner's first read at streak 1.
	for i := 1; i <= jobOutputPollWarnStreak; i++ {
		if got := j.noteReadOutcome("main", true); got != i {
			t.Fatalf("main streak = %d, want %d", got, i)
		}
	}
	if got := j.noteReadOutcome("owner", true); got != 1 {
		t.Fatalf("owner streak = %d, want 1 — main's polling must not affect the owner", got)
	}
	if got := j.noteReadOutcome("main", false); got != 0 {
		t.Fatalf("main streak after new bytes = %d, want 0", got)
	}
}

// outputWaitState answers per reader, so a wait:output call does not return
// immediately just because some other agent has not caught up.
func TestHasUnreadOutputIsPerReader(t *testing.T) {
	j := &job{ID: "job-unread", output: newTailWriter(1 << 16)}
	if _, err := j.output.Write([]byte("data")); err != nil {
		t.Fatalf("write output: %v", err)
	}
	if _, unread := j.outputWaitState("owner"); !unread {
		t.Fatal("owner has unread output, want true")
	}
	if _, _ = j.readIncremental("owner"); func() bool {
		_, unread := j.outputWaitState("owner")
		return unread
	}() {
		t.Fatal("owner consumed its window, want false")
	}
	if _, unread := j.outputWaitState("main"); !unread {
		t.Fatal("main has not read yet, want true")
	}
}

// A stop that could not be confirmed has to say why in the terms of the
// platform that produced it: telling a caller where process groups are not
// tracked that the group failed to exit would describe a wait that could never
// happen there.
func TestStopUnconfirmedNoteNamesThePlatformLimitation(t *testing.T) {
	if note := stopUnconfirmedNote(true); !strings.Contains(note, "process group") {
		t.Fatalf("group-platform note = %q, want the process group named as the unconfirmed part", note)
	}
	note := stopUnconfirmedNote(false)
	if !strings.Contains(note, "platform") || !strings.Contains(note, "descendants") {
		t.Fatalf("platform-without-groups note = %q, want the platform limitation and the descendants it left unstopped", note)
	}
	if strings.Contains(note, "process group could not be confirmed exited") {
		t.Fatalf("platform-without-groups note = %q, must not claim a group wait failed", note)
	}
}

// Every reader waiting on the same output generation must wake from one write.
// The channel is closed, rather than receiving one shared token, so a main
// agent and its owner cannot leave one another parked until the wait timeout.
func TestOutputWaitStateBroadcastsToAllReaders(t *testing.T) {
	j := &job{ID: "job-broadcast", output: newTailWriter(1 << 16)}
	ownerSignal, ownerUnread := j.outputWaitState("owner")
	mainSignal, mainUnread := j.outputWaitState("main")
	if ownerUnread || mainUnread {
		t.Fatalf("empty output reported unread: owner=%v main=%v", ownerUnread, mainUnread)
	}
	if ownerSignal != mainSignal {
		t.Fatal("readers waiting on one output generation must share its signal")
	}

	if _, err := j.output.Write([]byte("new output")); err != nil {
		t.Fatalf("write output: %v", err)
	}
	for name, signal := range map[string]<-chan struct{}{
		"owner": ownerSignal,
		"main":  mainSignal,
	} {
		select {
		case <-signal:
		default:
			t.Fatalf("%s reader was not woken by the output write", name)
		}
	}
}

func TestStopAllForSessionClearsOnlyThatSession(t *testing.T) {
	sessionA := t.TempDir()
	sessionB := t.TempDir()
	keyA := keyForJob(sessionA, "1")
	keyB := keyForJob(sessionB, "1")
	attemptA := TaskAttempt{TaskID: "task", Attempt: 1, SessionDir: sessionA}
	attemptB := TaskAttempt{TaskID: "task", Attempt: 1, SessionDir: sessionB}
	jobA := &job{ID: "1", SessionDir: sessionA, finished: true, reported: true, notifyPending: true}
	jobB := &job{ID: "1", SessionDir: sessionB, finished: true, notifyPending: true}
	r := &JobRegistry{
		jobs:           map[jobKey]*job{keyA: jobA, keyB: jobB},
		claimed:        map[jobKey]struct{}{keyA: {}, keyB: {}},
		claimedOrder:   []jobKey{keyA, keyB},
		cancelledTasks: map[TaskAttempt]int{attemptA: 1, attemptB: 1},
	}

	if count, err := r.stopAllForSession(sessionA, "session switch"); err != nil || count != 0 {
		t.Fatalf("stopAllForSession() = %d, %v; want 0, nil", count, err)
	}
	if _, ok := r.jobs[keyA]; ok {
		t.Fatal("old session job remained in registry")
	}
	if _, ok := r.claimed[keyA]; ok {
		t.Fatal("old session claim remained in registry")
	}
	if _, ok := r.cancelledTasks[attemptA]; ok {
		t.Fatal("old session task cancellation remained in registry")
	}
	if len(r.claimedOrder) != 1 || r.claimedOrder[0] != keyB {
		t.Fatalf("claimed order after clearing session A = %v, want only session B", r.claimedOrder)
	}
	if _, ok := r.jobs[keyB]; !ok {
		t.Fatal("clearing session A removed session B job")
	}
	if _, ok := r.cancelledTasks[attemptB]; !ok {
		t.Fatal("clearing session A removed session B task cancellation")
	}

	ctx := WithSessionDir(context.Background(), sessionA)
	if _, err := r.start(ctx, jobStartRequest{Command: "true"}); err == nil || !strings.Contains(err.Error(), "session is switching") {
		t.Fatalf("start in retired session = %v, want a session-switch rejection", err)
	}
	if len(r.jobs) != 1 {
		t.Fatalf("job registry after rejected late start = %d entries, want only session B", len(r.jobs))
	}
	r.mu.Lock()
	r.resumeSessionLocked(sessionA)
	r.mu.Unlock()
	if _, retired := r.retiredSessions[sessionA]; retired {
		t.Fatal("resuming a session retained its retired marker")
	}

	r.ackNotification(sessionA, "1")
	if !r.claimReported(sessionA, "1") {
		t.Fatal("unknown session-A completion should remain claimable without affecting session B")
	}
	if _, ok := r.claimed[keyA]; ok {
		t.Fatal("late old-session completion recreated a claim after cleanup")
	}
	if jobB.isReported() {
		t.Fatal("late old-session completion claimed the same-number job in session B")
	}
	jobB.mu.Lock()
	pending := jobB.notifyPending
	jobB.mu.Unlock()
	if !pending {
		t.Fatal("late old-session acknowledgement cleared session B notification")
	}
}

func TestStopAllForSessionRetainsJobWhenProcessMayStillRun(t *testing.T) {
	sessionDir := t.TempDir()
	settled := make(chan struct{})
	close(settled)
	j := &job{
		ID:                 "7",
		SessionDir:         sessionDir,
		status:             jobStatusKilled,
		finished:           true,
		stopUnsafeToForget: true,
		settled:            settled,
	}
	key := keyForJob(sessionDir, j.ID)
	r := &JobRegistry{jobs: map[jobKey]*job{key: j}}

	if _, err := r.stopAllForSession(sessionDir, "session switch"); !errors.Is(err, errJobSessionSwitchNotSettled) {
		t.Fatalf("stopAllForSession error = %v, want unsafe-stop failure", err)
	}
	if r.jobs[key] != j {
		t.Fatal("session switch removed a job whose process may still be running")
	}
	if _, retired := r.retiredSessions[sessionDir]; retired {
		t.Fatal("failed session switch left job admission paused")
	}
}

func TestJobRegistryWithoutIssuerDropsInheritedNotificationCapability(t *testing.T) {
	t.Setenv(notify.EndpointEnv, "127.0.0.1:1")
	t.Setenv(notify.TokenEnv, "outer-token")
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	j, err := registry.start(WithSessionDir(context.Background(), t.TempDir()), jobStartRequest{
		Command: `printf '[%s][%s]\n' "${CHORD_NOTIFY_ENDPOINT-unset}" "${CHORD_NOTIFY_TOKEN-unset}"`,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-j.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish before timeout")
	}
	if got := j.output.String(); got != "[unset][unset]\n" {
		t.Fatalf("job environment output = %q, want no inherited notification capability", got)
	}
}

func TestJobRegistryCapabilityIssueRequiresSessionEpoch(t *testing.T) {
	issuer := &recordingNotifyIssuer{}
	ctx := WithNotifyIssuer(WithRuntimeID(WithSessionDir(context.Background(), t.TempDir()), "runtime-1"), issuer)
	registry := &JobRegistry{jobs: make(map[jobKey]*job)}
	if _, err := registry.start(ctx, jobStartRequest{Command: "true"}); err == nil || !strings.Contains(err.Error(), "session epoch") {
		t.Fatalf("start error = %v, want a missing session epoch to fail the job", err)
	}
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	if len(issuer.issued) != 0 {
		t.Fatalf("issued capabilities = %+v, want none", issuer.issued)
	}
	if len(registry.jobs) != 0 {
		t.Fatalf("registry jobs = %d, want the job not started", len(registry.jobs))
	}
}
