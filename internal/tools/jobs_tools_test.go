package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const jobTestOwner = "job-test-owner"

func jobTestCtx() context.Context { return WithAgentID(context.Background(), jobTestOwner) }

func runJobOutput(t *testing.T, args map[string]any) string {
	t.Helper()
	out, err := (JobOutputTool{}).Execute(jobTestCtx(), mustMarshal(t, args))
	if err != nil {
		t.Fatalf("JobOutputTool.Execute(%v): %v", args, err)
	}
	return out
}

func requireJobOutputStopPolling(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(strings.ToLower(out), "stop polling") {
		t.Fatalf("job_output = %q, want a stop-polling instruction", out)
	}
}

// requireNoJobOutputStopPolling guards the reads that are not polling: a first
// read, a read that returned output, and a blocking wait must state facts and
// the next action instead of the anti-polling instruction.
func requireNoJobOutputStopPolling(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(strings.ToLower(out), "stop polling") || strings.Contains(strings.ToLower(out), "stop waiting") {
		t.Fatalf("job_output = %q, want no stop-polling or stop-waiting instruction", out)
	}
}

// registerFakeRunningJob registers a running job with no process behind it, so
// a synctest bubble can drive its output and exit on the fake clock. Call it
// inside the bubble: its channels must belong to the bubble for waits on them
// to count as durably blocked.
func registerFakeRunningJob(id string) *job {
	j := &job{
		ID: id, AgentID: jobTestOwner, status: jobStatusRunning,
		output: newTailWriter(maxOutputBytes), done: make(chan struct{}), settled: make(chan struct{}),
	}
	globalJobRegistry.jobs[keyForJob("", j.ID)] = j
	return j
}

func TestJobOutputDescriptionOwnsWaitBehavior(t *testing.T) {
	desc := (JobOutputTool{}).Description()
	for _, want := range []string{
		"`wait` defaults to `none` (snapshot)",
		"Wait up to " + strconv.Itoa(jobOutputWaitSeconds()) + "s for new output (`output`) or completion (`exit`)",
		"only if the next step needs it within that time",
		"`output` returns once new output pauses for " + strconv.Itoa(int(jobOutputQuietWindow/time.Second)) + "s, or when the job exits",
		"timeout leaves the job running",
		"Renew `output` only if each chunk advances the next step",
		"Do not poll.",
		"Repeated empty non-blocking reads trigger a warning; calls are never rejected automatically",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("job_output description missing wait behavior %q: %q", want, desc)
		}
	}
	params := (JobOutputTool{}).Parameters()
	waitDesc := params["properties"].(map[string]any)["wait"].(map[string]any)["description"].(string)
	if !strings.Contains(waitDesc, "Optional wait mode") || !strings.Contains(waitDesc, "`none` (default)") {
		t.Fatalf("wait parameter should keep only its purpose and optional modes, got %q", waitDesc)
	}
}

func TestJobIDParametersUseSurfaceNeutralDescriptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{name: "job_output", params: (JobOutputTool{}).Parameters()},
		{name: "job_kill", params: (JobKillTool{}).Parameters()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := tc.params["properties"].(map[string]any)
			desc := props["job_id"].(map[string]any)["description"].(string)
			if !strings.Contains(desc, "background job id") {
				t.Fatalf("job_id description = %q, want surface-neutral job wording", desc)
			}
			if strings.Contains(desc, "job_list") || strings.Contains(desc, "shell") {
				t.Fatalf("job_id description = %q, must not name another tool", desc)
			}
		})
	}
}

func TestJobOutputReadsIncrementallyAndWaitTimeoutKeepsJobRunning(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(jobTestCtx(), "printf 'first'; sleep 1; printf 'second'", "incremental output", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })

	// A wait shorter than the remaining work returns running instead of an
	// error, and the job keeps its process. The runtime owns the budget, so the
	// test shrinks it.
	jobOutputWaitMs = 50
	early := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if !strings.Contains(early, "[status: running]") {
		t.Fatalf("wait that expired = %q, want running status", early)
	}
	if j, ok := globalJobRegistry.get("", id); !ok || j.isFinished() {
		t.Fatalf("job %s must survive a wait timeout", id)
	}

	// The final wait collects the rest and reports the terminal status. The
	// reads are incremental: output the early read returned is not replayed.
	jobOutputWaitMs = 5000
	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if !strings.Contains(out, "second") {
		t.Fatalf("final read = %q, want remaining output", out)
	}
	if !strings.Contains(out, "[status: completed (exit code 0)]") {
		t.Fatalf("final read = %q, want completed status", out)
	}
	if got := strings.Count(early+out, "first"); got != 1 {
		t.Fatalf("early read %q and final read %q returned the first chunk %d times, want exactly once", early, out, got)
	}
}

// A standalone job_kill is an operator stop, not a parent cancel: the owner
// still receives the terminal result, marked UserStopped so the completion toast
// is suppressed, and the durable outbox row exists before the event.
func TestJobKillDeliversUserStoppedResult(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	sessionDir := t.TempDir()
	sender := &recordingEventSender{ch: make(chan any, 1)}
	ctx := WithSessionDir(WithEventSender(jobTestCtx(), sender), sessionDir)
	id, err := ExecuteJobForTest(ctx, "sleep 5", "kill me", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	out, err := (JobKillTool{}).Execute(WithSessionDir(jobTestCtx(), sessionDir), mustMarshal(t, map[string]any{"job_id": id, "reason": "no longer needed"}))
	if err != nil {
		t.Fatalf("JobKillTool.Execute: %v", err)
	}
	if !strings.Contains(out, "stopping") {
		t.Fatalf("kill output = %q, want stopping status", out)
	}
	select {
	case raw := <-sender.ch:
		payload, ok := raw.(*JobFinishedPayload)
		if !ok || payload == nil {
			t.Fatalf("completion payload = %T, want *JobFinishedPayload", raw)
		}
		if !payload.UserStopped || payload.RetainForOwner || payload.ParentCancelled {
			t.Fatalf("payload = %+v, want a user stop that is neither retained nor a parent cancel", payload)
		}
		if !strings.Contains(payload.Status, "killed") {
			t.Fatalf("payload status = %q, want killed", payload.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("job_kill must deliver the user-stopped result to its owner")
	}
	if !JobResultOutboxExists(sessionDir, id) {
		t.Fatal("durable result outbox row missing for a user-stopped job")
	}
}

func TestClaimJobReportedDedupsButNeverDropsUnknown(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	if !ClaimJobReported("", "job-does-not-exist") {
		t.Fatal("an unknown job id must still be delivered")
	}
	id, err := ExecuteJobForTest(jobTestCtx(), "printf done", "report once", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	if !ClaimJobReported("", id) {
		t.Fatal("the first claim of a completion must deliver")
	}
	if ClaimJobReported("", id) {
		t.Fatal("an already-reported completion must not deliver twice")
	}
}

func TestJobOutputTerminalReadMarksReported(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(jobTestCtx(), "printf done", "terminal read", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if !strings.Contains(out, "[status: completed (exit code 0)]") {
		t.Fatalf("terminal read = %q, want completed status", out)
	}
	if ClaimJobReported("", id) {
		t.Fatal("a terminal job_output read must suppress the duplicate completion notification")
	}
}

func TestJobOutputTerminalOwnerReadEmitsReceiptAfterNotificationClaim(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	sessionDir := t.TempDir()
	taskID := "task-owner"
	attempt := uint64(1)
	ownerCtx := WithTaskAttempt(WithTaskID(WithSessionDir(WithAgentID(context.Background(), jobTestOwner), sessionDir), taskID), attempt)
	id, err := ExecuteJobForTest(ownerCtx, "printf done", "receipt owner read", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	job, ok := globalJobRegistry.get(sessionDir, id)
	if !ok {
		t.Fatalf("job %s not found", id)
	}
	select {
	case <-job.settled:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not reach its settled boundary")
	}
	if !ClaimJobReported(sessionDir, id) {
		t.Fatal("completion notification must be claimable before the owner reads job_output")
	}

	var receipts []JobResultOutboxKey
	readCtx := WithJobOutputReceiptSink(WithToolCallID(ownerCtx, "call-job-output"), func(key JobResultOutboxKey) {
		receipts = append(receipts, key)
	})
	if _, err := (JobOutputTool{}).Execute(readCtx, mustMarshal(t, map[string]any{"job_id": id})); err != nil {
		t.Fatalf("JobOutputTool.Execute: %v", err)
	}
	want := JobResultOutboxKey{SessionDir: sessionDir, TaskID: taskID, Attempt: attempt, JobID: id}
	if len(receipts) != 1 || receipts[0] != want {
		t.Fatalf("receipt candidates = %+v, want one exact owner-attempt key %+v", receipts, want)
	}
	secondReadCtx := WithJobOutputReceiptSink(WithToolCallID(ownerCtx, "call-job-output-again"), func(key JobResultOutboxKey) {
		receipts = append(receipts, key)
	})
	if _, err := (JobOutputTool{}).Execute(secondReadCtx, mustMarshal(t, map[string]any{"job_id": id})); err != nil {
		t.Fatalf("second JobOutputTool.Execute: %v", err)
	}
	if len(receipts) != 2 || receipts[1] != want {
		t.Fatalf("receipt candidates after repeated read = %+v, want another exact key before confirmation", receipts)
	}
	for range receipts {
		if confirmErr := ConfirmJobOutputReceipt(want); confirmErr != nil {
			t.Fatalf("ConfirmJobOutputReceipt: %v", confirmErr)
		}
	}
	if JobResultOutboxExists(sessionDir, id) {
		t.Fatal("confirmed duplicate read receipts left the durable result outbox")
	}
}

type jobOutputResult struct {
	output string
	err    error
}

// waitForJobResultLockRefs waits until n holders or waiters share key's
// job-result lock.
func waitForJobResultLockRefs(t *testing.T, key jobKey, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		globalJobRegistry.mu.RLock()
		lock := globalJobRegistry.resultLocks[key]
		joined := lock != nil && lock.refs >= n
		globalJobRegistry.mu.RUnlock()
		if joined {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job-result lock for %v did not reach %d refs", key, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestJobOutputDoesNotClaimBeforeOutboxCommit(t *testing.T) {
	run := func(t *testing.T, commit bool) {
		t.Helper()
		resetJobRegistryOnlyForTest(t)
		sessionDir := filepath.Join(t.TempDir(), "session")
		if !commit {
			if err := os.WriteFile(sessionDir, []byte("not a directory"), 0o600); err != nil {
				t.Fatalf("WriteFile session blocker: %v", err)
			}
		}
		taskID := "task-owner"
		attempt := uint64(1)
		jobID := "job-outbox-barrier"
		sender := &outboxTestSender{}
		j := &job{
			ID:          jobID,
			AgentID:     jobTestOwner,
			TaskID:      taskID,
			TaskAttempt: attempt,
			SessionDir:  sessionDir,
			LogFile:     "job.log",
			StartedAt:   time.Now(),
			output:      newTailWriter(1024),
			done:        make(chan struct{}),
			settled:     make(chan struct{}),
			status:      jobStatusRunning,
			detached:    true,
			eventSender: sender,
		}
		key := keyForJob(sessionDir, jobID)
		globalJobRegistry.mu.Lock()
		globalJobRegistry.jobs[key] = j
		globalJobRegistry.mu.Unlock()

		ownerCtx := WithTaskAttempt(
			WithTaskID(
				WithSessionDir(WithAgentID(context.Background(), jobTestOwner), sessionDir),
				taskID,
			),
			attempt,
		)
		var receipts []JobResultOutboxKey
		readCtx := WithJobOutputReceiptSink(WithToolCallID(ownerCtx, "call-job-output-barrier"), func(receipt JobResultOutboxKey) {
			receipts = append(receipts, receipt)
		})
		if _, err := j.output.Write([]byte("completed output")); err != nil {
			t.Fatalf("write job output: %v", err)
		}
		// The owner read races the terminal transition. It blocks on the job's
		// exit while finish waits behind the held job-result lock, and finish
		// closes done only inside that lock, so the read can observe the job
		// only after finish has settled the outbox commit.
		unlockResult := sync.OnceFunc(globalJobRegistry.lockJobResult(key))
		defer unlockResult()
		args := mustMarshal(t, map[string]any{"job_id": jobID, "wait": "exit"})
		readDone := make(chan jobOutputResult, 1)
		go func() {
			output, err := (JobOutputTool{}).Execute(readCtx, args)
			readDone <- jobOutputResult{output: output, err: err}
		}()
		finishDone := make(chan struct{})
		go func() {
			globalJobRegistry.finish(j, jobStatusCompleted, "", nil)
			close(finishDone)
		}()
		waitForJobResultLockRefs(t, key, 2)
		unlockResult()
		select {
		case <-finishDone:
		case <-time.After(5 * time.Second):
			t.Fatal("finish did not complete after the job-result lock was released")
		}
		var got jobOutputResult
		select {
		case got = <-readDone:
		case <-time.After(5 * time.Second):
			t.Fatal("job_output did not return after finish settled")
		}
		output, err := got.output, got.err

		if commit {
			want := JobResultOutboxKey{SessionDir: sessionDir, TaskID: taskID, Attempt: attempt, JobID: jobID}
			if err != nil || !strings.Contains(output, "completed output") {
				t.Fatalf("job_output after durable commit = (%q, %v), want the output", output, err)
			}
			if len(receipts) != 1 || receipts[0] != want {
				t.Fatalf("receipt candidates = %+v, want exact committed key %+v", receipts, want)
			}
			if !JobResultOutboxExists(sessionDir, jobID) {
				t.Fatal("outbox disappeared before the successful tool-result receipt was persisted")
			}
			if ClaimJobReported(sessionDir, jobID) {
				t.Fatal("completion notification was not suppressed after the committed result was claimed")
			}
			if sender.count.Load() != 1 {
				t.Fatalf("completion events = %d, want one durable result event", sender.count.Load())
			}
			return
		}

		globalJobRegistry.stopOutboxRetrier()
		if err == nil || !strings.Contains(err.Error(), "outbox") {
			t.Fatalf("job_output before durable commit error = %v, want a pending-outbox error", err)
		}
		if len(receipts) != 0 {
			t.Fatalf("pending result emitted receipt candidates %+v", receipts)
		}
		j.mu.Lock()
		reported, outboxPending := j.reported, j.outboxPending
		var readerOffset int64
		if state, ok := j.readers[jobTestOwner]; ok && state != nil {
			readerOffset = state.offset
		}
		j.mu.Unlock()
		if reported || !outboxPending || readerOffset != 0 {
			t.Fatalf("pending state reported=%v outboxPending=%v cursor=%d, want unclaimed, pending, and unread", reported, outboxPending, readerOffset)
		}
		if sender.count.Load() != 0 {
			t.Fatalf("completion events before durable commit = %d, want none", sender.count.Load())
		}
		if err := os.Remove(sessionDir); err != nil {
			t.Fatalf("remove session blocker: %v", err)
		}
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			t.Fatalf("create session dir for retry: %v", err)
		}
		globalJobRegistry.retryJobResultOutboxOnce()
		if !JobResultOutboxExists(sessionDir, jobID) {
			t.Fatal("outbox retry did not commit the result")
		}
		if sender.count.Load() != 1 {
			t.Fatalf("completion events after outbox retry = %d, want one", sender.count.Load())
		}
		retryCtx := WithJobOutputReceiptSink(WithToolCallID(ownerCtx, "call-job-output-retry"), func(receipt JobResultOutboxKey) {
			receipts = append(receipts, receipt)
		})
		output, err = (JobOutputTool{}).Execute(retryCtx, mustMarshal(t, map[string]any{"job_id": jobID}))
		want := JobResultOutboxKey{SessionDir: sessionDir, TaskID: taskID, Attempt: attempt, JobID: jobID}
		if err != nil || !strings.Contains(output, "completed output") {
			t.Fatalf("job_output after outbox retry = (%q, %v), want the same unread bytes", output, err)
		}
		if len(receipts) != 1 || receipts[0] != want {
			t.Fatalf("retry receipt candidates = %+v, want exact committed key %+v", receipts, want)
		}
		if ClaimJobReported(sessionDir, jobID) {
			t.Fatal("completion notification was not suppressed after the retry read claimed the committed result")
		}
	}

	t.Run("commit succeeds", func(t *testing.T) { run(t, true) })
	t.Run("commit remains pending", func(t *testing.T) { run(t, false) })
}

func TestJobOutputMismatchedOwnerAttemptCannotClaimOrEmitReceipt(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	sessionDir := t.TempDir()
	taskID := "task-owner"
	ownerCtx := WithTaskAttempt(WithTaskID(WithSessionDir(WithAgentID(context.Background(), jobTestOwner), sessionDir), taskID), 1)
	id, err := ExecuteJobForTest(ownerCtx, "printf done", "wrong attempt read", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	job, ok := globalJobRegistry.get(sessionDir, id)
	if !ok {
		t.Fatalf("job %s not found", id)
	}
	select {
	case <-job.settled:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not reach its settled boundary")
	}

	var receipts []JobResultOutboxKey
	wrongAttempt := WithTaskAttempt(ownerCtx, 2)
	readCtx := WithJobOutputReceiptSink(WithToolCallID(wrongAttempt, "call-job-output-wrong-attempt"), func(key JobResultOutboxKey) {
		receipts = append(receipts, key)
	})
	if _, err := (JobOutputTool{}).Execute(readCtx, mustMarshal(t, map[string]any{"job_id": id})); err != nil {
		t.Fatalf("JobOutputTool.Execute: %v", err)
	}
	if len(receipts) != 0 {
		t.Fatalf("mismatched attempt emitted receipt candidates %+v", receipts)
	}
	if !ClaimJobReported(sessionDir, id) {
		t.Fatal("mismatched attempt must not suppress the owner's completion notification")
	}
}

func TestJobOutputAndKillEnforceOwnership(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 5", "owned job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	// A caller that presents no agent identity cannot reach any job.
	if _, err := (JobOutputTool{}).Execute(context.Background(), mustMarshal(t, map[string]any{"job_id": id, "wait": "none"})); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("anonymous job_output err = %v, want ownership rejection", err)
	}

	// A sibling agent that knows the id cannot read or stop another agent's job.
	sibling := WithAgentID(context.Background(), "sibling-agent")
	if _, err := (JobOutputTool{}).Execute(sibling, mustMarshal(t, map[string]any{"job_id": id, "wait": "none"})); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("sibling job_output err = %v, want ownership rejection", err)
	}
	if _, err := (JobKillTool{}).Execute(sibling, mustMarshal(t, map[string]any{"job_id": id})); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("sibling job_kill err = %v, want ownership rejection", err)
	}
	if j, ok := globalJobRegistry.get("", id); !ok || j.isFinished() {
		t.Fatal("a rejected job_kill must not stop the job")
	}

	// The main agent may operate on any job.
	mainCtx := WithJobAccess(WithAgentID(context.Background(), "main-9"), JobAccess{MainAgentID: "main-9"})
	if _, err := (JobOutputTool{}).Execute(mainCtx, mustMarshal(t, map[string]any{"job_id": id, "wait": "none"})); err != nil {
		t.Fatalf("main job_output err = %v, want access", err)
	}

	// A worker may read a job its direct owner started, the documented
	// worker-reads-owner's-job case.
	workerCtx := WithJobAccess(WithAgentID(context.Background(), "worker-1"), JobAccess{OwnerAgentID: jobTestOwner})
	if _, err := (JobOutputTool{}).Execute(workerCtx, mustMarshal(t, map[string]any{"job_id": id, "wait": "none"})); err != nil {
		t.Fatalf("owner's worker job_output err = %v, want access", err)
	}
}

func TestJobWithNoRecordedOwnerFailsClosed(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(context.Background(), "sleep 5", "unowned job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	if _, err := (JobOutputTool{}).Execute(jobTestCtx(), mustMarshal(t, map[string]any{"job_id": id, "wait": "none"})); err == nil {
		t.Fatal("a job with no recorded owner must not be readable")
	}
}

func TestJobListFiltersByOwner(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	ownerOne := WithAgentID(WithEventSender(context.Background(), &recordingEventSender{ch: make(chan any, 1)}), "owner-1")
	id1, err := ExecuteJobForTest(ownerOne, "sleep 5", "owner one job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest(owner-1): %v", err)
	}
	if _, err := ExecuteJobForTest(WithAgentID(context.Background(), "owner-2"), "sleep 5", "owner two job", nil); err != nil {
		t.Fatalf("ExecuteJobForTest(owner-2): %v", err)
	}
	out, err := (JobListTool{}).Execute(WithAgentID(context.Background(), "owner-1"), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute: %v", err)
	}
	if !strings.Contains(out, id1) || !strings.Contains(out, "owner one job") {
		t.Fatalf("job_list = %q, want owner-1's job", out)
	}
	if strings.Contains(out, "owner two job") {
		t.Fatalf("job_list leaked another owner's job: %q", out)
	}
}

func TestJobOutputWaitOutputReturnsAfterOutputGoesQuiet(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	synctest.Test(t, func(t *testing.T) {
		j := registerFakeRunningJob("job-later")
		var writtenAt time.Time
		go func() {
			time.Sleep(200 * time.Millisecond)
			writtenAt = time.Now()
			_, _ = j.output.Write([]byte("later"))
		}()
		out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "output"})
		if !strings.Contains(out, "later") {
			t.Fatalf("wait:output = %q, want the output that arrived during the wait", out)
		}
		if !strings.Contains(out, "[status: running]") {
			t.Fatalf("wait:output = %q, want output before the job exits", out)
		}
		if got := time.Since(writtenAt); got != jobOutputQuietWindow {
			t.Fatalf("wait:output returned %s after the write, want the %s quiet window", got, jobOutputQuietWindow)
		}
		// A blocking wait that returned output is not polling.
		requireNoJobOutputStopPolling(t, out)
		if !strings.Contains(out, "[notice] Job still running.") {
			t.Fatalf("wait:output = %q, want the neutral running fact", out)
		}
	})
}

// Writes that keep arriving inside the quiet window extend the wait, so a job
// that logs line by line is returned as one batch instead of one line per call.
func TestJobOutputWaitOutputMergesOutputUntilQuiet(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	synctest.Test(t, func(t *testing.T) {
		j := registerFakeRunningJob("job-chatty")
		start := time.Now()
		go func() {
			for _, step := range []struct {
				after time.Duration
				text  string
			}{
				{100 * time.Millisecond, "one\n"},
				{jobOutputQuietWindow - time.Millisecond, "two\n"},
				{jobOutputQuietWindow - time.Millisecond, "three\n"},
			} {
				time.Sleep(step.after)
				_, _ = j.output.Write([]byte(step.text))
			}
		}()
		out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "output"})
		if !strings.Contains(out, "one\ntwo\nthree\n") {
			t.Fatalf("wait:output = %q, want every write that landed inside the quiet window", out)
		}
		lastWrite := 100*time.Millisecond + 2*(jobOutputQuietWindow-time.Millisecond)
		if got := time.Since(start); got != lastWrite+jobOutputQuietWindow {
			t.Fatalf("wait:output returned after %s, want the quiet window after the last write (%s)", got, lastWrite+jobOutputQuietWindow)
		}
		requireNoJobOutputStopPolling(t, out)
	})
}

// The quiet window never stretches a call past its wait budget, and job exit or
// caller cancellation ends it at once.
func TestJobOutputWaitOutputQuietWindowYieldsToBudgetExitAndCancel(t *testing.T) {
	t.Run("budget", func(t *testing.T) {
		resetJobRegistryOnlyForTest(t)
		synctest.Test(t, func(t *testing.T) {
			j := registerFakeRunningJob("job-endless")
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				ticker := time.NewTicker(jobOutputQuietWindow / 4)
				defer ticker.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ticker.C:
						_, _ = j.output.Write([]byte("tick\n"))
					}
				}
			}()
			start := time.Now()
			out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "output"})
			budget := time.Duration(jobOutputWaitMs) * time.Millisecond
			if got := time.Since(start); got != budget {
				t.Fatalf("wait:output on a job that never pauses returned after %s, want the %s budget", got, budget)
			}
			if !strings.Contains(out, "tick") || !strings.Contains(out, "[status: running]") {
				t.Fatalf("wait:output = %q, want the streamed output and a running job", out)
			}
			requireNoJobOutputStopPolling(t, out)
		})
	})
	t.Run("exit", func(t *testing.T) {
		resetJobRegistryOnlyForTest(t)
		synctest.Test(t, func(t *testing.T) {
			j := registerFakeRunningJob("job-exits")
			go func() {
				time.Sleep(100 * time.Millisecond)
				_, _ = j.output.Write([]byte("last words"))
				time.Sleep(500 * time.Millisecond)
				j.mu.Lock()
				j.status, j.finished, j.detail = jobStatusCompleted, true, "exit code 0"
				j.mu.Unlock()
				close(j.done)
			}()
			start := time.Now()
			out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "output"})
			if got := time.Since(start); got != 600*time.Millisecond {
				t.Fatalf("wait:output returned %s after start, want the job exit at 600ms", got)
			}
			if !strings.Contains(out, "last words") || !strings.Contains(out, "[status: completed (exit code 0)]") {
				t.Fatalf("wait:output = %q, want the final output and the terminal status", out)
			}
		})
	})
	t.Run("cancel", func(t *testing.T) {
		resetJobRegistryOnlyForTest(t)
		synctest.Test(t, func(t *testing.T) {
			j := registerFakeRunningJob("job-cancelled-wait")
			ctx, cancel := context.WithCancel(jobTestCtx())
			defer cancel()
			go func() {
				time.Sleep(100 * time.Millisecond)
				_, _ = j.output.Write([]byte("partial"))
				time.Sleep(500 * time.Millisecond)
				cancel()
			}()
			start := time.Now()
			out, err := (JobOutputTool{}).Execute(ctx, mustMarshal(t, map[string]any{"job_id": j.ID, "wait": "output"}))
			if err != nil {
				t.Fatalf("JobOutputTool.Execute: %v", err)
			}
			if got := time.Since(start); got != 600*time.Millisecond {
				t.Fatalf("wait:output returned %s after start, want the cancellation at 600ms", got)
			}
			if !strings.Contains(out, "partial") || !strings.Contains(out, "[status: running]") {
				t.Fatalf("cancelled wait:output = %q, want what the job produced and a running job", out)
			}
		})
	})
}

// One write must wake every concurrent waiter: the generation channel is
// closed and replaced per write instead of a single-slot token, so two readers
// that sampled the same quiet generation are both released by the output.
func TestJobOutputWaitOutputWakesAllReaders(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	synctest.Test(t, func(t *testing.T) {
		j := &job{
			ID: "job-broadcast", AgentID: jobTestOwner, status: jobStatusRunning,
			output: newTailWriter(maxOutputBytes), done: make(chan struct{}), settled: make(chan struct{}),
		}
		globalJobRegistry.jobs[keyForJob("", j.ID)] = j
		id := j.ID
		mainCtx := WithJobAccess(WithAgentID(context.Background(), "main-9"), JobAccess{MainAgentID: "main-9"})
		read := func(ctx context.Context) string {
			t.Helper()
			out, err := (JobOutputTool{}).Execute(ctx, mustMarshal(t, map[string]any{"job_id": id, "wait": "output"}))
			if err != nil {
				t.Errorf("JobOutputTool.Execute: %v", err)
				return err.Error()
			}
			return out
		}
		results := make([]string, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			results[0] = read(jobTestCtx())
		}()
		go func() {
			defer wg.Done()
			results[1] = read(mainCtx)
		}()
		// Both readers must be parked on the same empty output generation before
		// the write, independent of scheduler speed or process startup.
		synctest.Wait()
		for i, out := range results {
			if out != "" {
				t.Fatalf("reader %d returned before output: %q", i, out)
			}
		}
		writtenAt := time.Now()
		if _, err := j.output.Write([]byte("shared")); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		// Both readers woke on the write and then waited out the same quiet
		// window, not the much longer wait budget.
		if got := time.Since(writtenAt); got != jobOutputQuietWindow {
			t.Fatalf("output readers returned %s after the write, want the %s quiet window", got, jobOutputQuietWindow)
		}
		for i, out := range results {
			if !strings.Contains(out, "shared") {
				t.Fatalf("reader %d reached %q, want the write to have woken it", i, out)
			}
		}
	})
}

func TestJobOutputWaitOutputIsBoundedOnAQuietJob(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })
	jobOutputWaitMs = 50
	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 5", "quiet job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	start := time.Now()
	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "output"})
	if !strings.Contains(out, "[status: running]") {
		t.Fatalf("quiet wait:output = %q, want the job still running", out)
	}
	requireNoJobOutputStopPolling(t, out)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("quiet wait:output blocked for %s, want it bounded by the runtime budget", elapsed)
	}
}

func TestJobOutputRejectsUnknownWait(t *testing.T) {
	if _, err := (JobOutputTool{}).Execute(context.Background(), mustMarshal(t, map[string]any{"job_id": "job-1", "wait": "forever"})); err == nil {
		t.Fatal("an unknown wait value must be rejected")
	}
}

func TestJobOutputEscalatesRepeatedNonBlockingEmptyReads(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })
	jobOutputWaitMs = 50

	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 5", "quiet job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	first := runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})
	if !strings.Contains(first, "[notice] Job still running.") || strings.Contains(first, "No new output across") {
		t.Fatalf("first empty read = %q, want the pending notice without the polling-streak warning", first)
	}
	requireNoJobOutputStopPolling(t, first)
	second := runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})
	if !strings.Contains(second, "[notice] No new output across 2 consecutive non-blocking reads.") {
		t.Fatalf("second empty read = %q, want the polling notice", second)
	}
	third := runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})
	if strings.Contains(third, "rejected automatically") {
		t.Fatalf("third empty read = %q, want an advisory result, not a refusal", third)
	}
	for _, msg := range []string{second, third} {
		requireJobOutputStopPolling(t, msg)
		if !strings.Contains(msg, "Do other work or end the turn if none remains.") || !strings.Contains(msg, "[status: running]") {
			t.Fatalf("missing next action or job status: %q", msg)
		}
		if strings.Contains(msg, "wait:") || strings.Contains(msg, "session switch") || strings.Contains(msg, "owner") {
			t.Fatalf("unexpected wait or notification guidance: %q", msg)
		}
	}

	// A blocking wait is a renewal, not polling: it clears the streak.
	after := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if strings.Contains(after, "rejected automatically") {
		t.Fatalf("wait:exit after refusals = %q, want a normal read", after)
	}
}

func TestJobOutputPollingFinishedJobDoesNotSuggestWaiting(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	j := &job{
		ID: "job-finished", AgentID: jobTestOwner, status: jobStatusCompleted,
		finished: true, detail: "exit code 0", output: newTailWriter(maxOutputBytes),
	}
	globalJobRegistry.jobs[keyForJob("", j.ID)] = j
	args := map[string]any{"job_id": j.ID, "wait": jobWaitExit}
	_ = runJobOutput(t, args)
	warning := runJobOutput(t, args)
	third := runJobOutput(t, args)
	for _, msg := range []string{warning, third} {
		requireJobOutputStopPolling(t, msg)
		if !strings.Contains(msg, "[status: completed (exit code 0)]") || strings.Contains(msg, "pending") || strings.Contains(msg, "end the turn") {
			t.Errorf("polling a finished job must report completion without pending advice: %q", msg)
		}
	}
}

func TestJobOutputPollStreakResetsAfterNewOutput(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	synctest.Test(t, func(t *testing.T) {
		j := registerFakeRunningJob("job-late")
		go func() {
			time.Sleep(300 * time.Millisecond)
			_, _ = j.output.Write([]byte("late"))
		}()

		_ = runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "none"})
		warned := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "none"})
		// The streak threshold is the one place a read is told to stop polling.
		if !strings.Contains(warned, "[notice] No new output across 2 consecutive non-blocking reads.") {
			t.Fatalf("second empty read = %q, want the polling-streak warning", warned)
		}
		requireJobOutputStopPolling(t, warned)

		out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "output"})
		if !strings.Contains(out, "late") {
			t.Fatalf("wait:output = %q, want the late output", out)
		}
		requireNoJobOutputStopPolling(t, out)
		after := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "none"})
		if strings.Contains(after, "consecutive non-blocking reads") || strings.Contains(after, "rejected automatically") {
			t.Fatalf("read after fresh output = %q, want the streak reset", after)
		}
		requireNoJobOutputStopPolling(t, after)
	})
}

func TestJobOutputPendingNoticeReflectsJobOwner(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	j := &job{
		ID: "job-pending", AgentID: jobTestOwner, status: jobStatusRunning,
		detached: true, eventSender: &recordingEventSender{ch: make(chan any, 1)},
		output: newTailWriter(maxOutputBytes), done: make(chan struct{}), settled: make(chan struct{}),
	}
	globalJobRegistry.jobs[keyForJob("", j.ID)] = j

	ownerOut, err := (JobOutputTool{}).Execute(jobTestCtx(), mustMarshal(t, map[string]any{"job_id": j.ID, "wait": "none"}))
	if err != nil {
		t.Fatalf("owner JobOutputTool.Execute: %v", err)
	}
	requireNoJobOutputStopPolling(t, ownerOut)
	if want := "[notice] Job still running. Completion notification enabled: if nothing else depends on it now, end the turn; the result will be delivered."; !strings.Contains(ownerOut, want) {
		t.Fatalf("owner job_output = %q, want %q", ownerOut, want)
	}

	mainCtx := WithJobAccess(WithAgentID(context.Background(), "main-agent"), JobAccess{MainAgentID: "main-agent"})
	otherOwnerOut, err := (JobOutputTool{}).Execute(mainCtx, mustMarshal(t, map[string]any{"job_id": j.ID, "wait": "none"}))
	if err != nil {
		t.Fatalf("main agent JobOutputTool.Execute: %v", err)
	}
	requireNoJobOutputStopPolling(t, otherOwnerOut)
	for _, want := range []string{
		"Do other work or end the turn if none remains.",
		"Only the owner gets notified.",
		"Coordinate with them.",
	} {
		if !strings.Contains(otherOwnerOut, want) {
			t.Fatalf("non-owner job_output = %q, want %q", otherOwnerOut, want)
		}
	}
	if strings.Contains(otherOwnerOut, "session switch") || strings.Contains(otherOwnerOut, "Completion notification enabled") || strings.Contains(otherOwnerOut, "the result will be delivered") {
		t.Fatalf("non-owner job_output = %q, must not promise an owner notification", otherOwnerOut)
	}
}

func TestJobKillKeepsDetachedNotificationPromise(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	sender := &recordingEventSender{ch: make(chan any, 1)}
	j := &job{
		ID: "job-killed-pending", AgentID: jobTestOwner, status: jobStatusRunning,
		detached: true, eventSender: sender,
		cancelCh: make(chan string, 1), output: newTailWriter(maxOutputBytes),
		done:    make(chan struct{}),
		settled: make(chan struct{}),
	}
	globalJobRegistry.jobs[keyForJob("", j.ID)] = j

	if _, err := (JobKillTool{}).Execute(jobTestCtx(), mustMarshal(t, map[string]any{"job_id": j.ID})); err != nil {
		t.Fatalf("JobKillTool.Execute: %v", err)
	}
	if state := j.state(); !state.NotifiesOnFinish {
		t.Fatalf("job_kill must keep the user-stopped result deliverable: %+v", state)
	}
	out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "none"})
	requireNoJobOutputStopPolling(t, out)
	if !strings.Contains(out, "[notice] Job still stopping. Completion notification enabled: ") {
		t.Fatalf("job_output = %q, want the enabled-notification guidance for a stopped detached job", out)
	}

	globalJobRegistry.finish(j, jobStatusKilled, "no longer needed", nil)
	select {
	case raw := <-sender.ch:
		payload, ok := raw.(*JobFinishedPayload)
		if !ok || payload == nil || !payload.UserStopped {
			t.Fatalf("job_kill completion payload = %T %#v, want a user-stopped result", raw, payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("job_kill completion was not delivered")
	}
}

func TestJobOutputPendingNoticeDoesNotPromiseWithoutEventSender(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	j := &job{
		ID: "job-no-sender", AgentID: jobTestOwner, status: jobStatusRunning,
		detached: true, output: newTailWriter(maxOutputBytes), done: make(chan struct{}), settled: make(chan struct{}),
	}
	globalJobRegistry.jobs[keyForJob("", j.ID)] = j

	out := runJobOutput(t, map[string]any{"job_id": j.ID, "wait": "none"})
	requireNoJobOutputStopPolling(t, out)
	if strings.Contains(out, "Completion notification enabled") || strings.Contains(out, "end the turn; the result will be delivered") {
		t.Fatalf("job_output promised a completion notification without an event sender: %q", out)
	}
	if !strings.Contains(out, "Do other work or end the turn if none remains. No completion notification.") {
		t.Fatalf("job_output = %q, want notification-disabled guidance", out)
	}

	mainCtx := WithJobAccess(WithAgentID(context.Background(), "main-agent"), JobAccess{MainAgentID: "main-agent"})
	other, err := (JobOutputTool{}).Execute(mainCtx, mustMarshal(t, map[string]any{"job_id": j.ID}))
	if err != nil || !strings.Contains(other, "No completion notification. Coordinate with the owner.") {
		t.Fatalf("non-owner read without notifications = %q, %v", other, err)
	}
}

func TestJobOutputDescriptionLimitsCompletionNotificationsToOwner(t *testing.T) {
	desc := JobOutputTool{}.Description()
	for _, want := range []string{
		"wake the idle owner",
		"deliver the result on its next request",
		"session switch or agent stop can suppress",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("description missing %q in %q", want, desc)
		}
	}
}

// The list shows exactly the jobs the caller may act on: it filters by the same
// predicate job_output and job_kill enforce per id, so a job readable by id is
// also listed, and a caller with no agent id sees nothing rather than every
// agent's jobs.
func TestJobListShowsExactlyAccessibleJobs(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	ownerCtx := WithAgentID(WithEventSender(context.Background(), &recordingEventSender{ch: make(chan any, 1)}), jobTestOwner)
	ownerJob, err := ExecuteJobForTest(ownerCtx, "sleep 5", "owner job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest(owner): %v", err)
	}
	siblingJob, err := ExecuteJobForTest(WithAgentID(context.Background(), "sibling-1"), "sleep 5", "sibling job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest(sibling): %v", err)
	}

	// The main agent may read any job, so job_list must list any job.
	mainCtx := WithJobAccess(WithAgentID(context.Background(), "main-9"), JobAccess{MainAgentID: "main-9"})
	out, err := (JobListTool{}).Execute(mainCtx, nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute(main): %v", err)
	}
	for _, want := range []string{ownerJob, siblingJob} {
		if !strings.Contains(out, want) {
			t.Fatalf("job_list(main) = %q, want %s", out, want)
		}
	}

	// A worker may read a job its direct owner started, so it must be listed.
	workerCtx := WithJobAccess(WithAgentID(context.Background(), "worker-1"), JobAccess{OwnerAgentID: jobTestOwner})
	out, err = (JobListTool{}).Execute(workerCtx, nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute(worker): %v", err)
	}
	if !strings.Contains(out, ownerJob) {
		t.Fatalf("job_list(worker) = %q, want the owner's job", out)
	}
	if strings.Contains(out, siblingJob) {
		t.Fatalf("job_list(worker) leaked a sibling's job: %q", out)
	}

	// A caller with no agent id reaches no job by id, so it must not be shown
	// every agent's jobs either.
	out, err = (JobListTool{}).Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute(anonymous): %v", err)
	}
	if out != "no background jobs" {
		t.Fatalf("job_list(anonymous) = %q, want no jobs", out)
	}
}

func TestJobListHidesFinishedJobsUnlessRequested(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	// The no-jobs sentinel is what the TUI summary line counts on.
	out, err := (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute: %v", err)
	}
	if out != "no background jobs" {
		t.Fatalf("job_list = %q, want the no-jobs sentinel", out)
	}

	id, err := ExecuteJobForTest(jobTestCtx(), "printf done", "finished job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	if out := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"}); !strings.Contains(out, "completed") {
		t.Fatalf("wait:exit = %q, want the job to have finished", out)
	}

	out, err = (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute: %v", err)
	}
	if strings.Contains(out, id) {
		t.Fatalf("default job_list = %q, want the terminal job hidden", out)
	}
	for _, want := range []string{"no active background jobs", "recently finished hidden", "include_finished"} {
		if !strings.Contains(out, want) {
			t.Fatalf("default job_list = %q, want %q", out, want)
		}
	}

	out, err = (JobListTool{}).Execute(jobTestCtx(), mustMarshal(t, map[string]any{"include_finished": true}))
	if err != nil {
		t.Fatalf("JobListTool.Execute(include_finished): %v", err)
	}
	for _, want := range []string{id, "completed", "finished job"} {
		if !strings.Contains(out, want) {
			t.Fatalf("include_finished job_list = %q, want %q", out, want)
		}
	}
}

func TestJobListDescriptionPointsPollingToMailboxAndJobOutput(t *testing.T) {
	desc := (JobListTool{}).Description()
	for _, want := range []string{
		"snapshot of the background shell jobs",
		"the main agent sees every job; a delegated worker sees its own jobs plus those of the main agent and of its direct owner",
		"Do not use it to poll or wait for delegated tasks: subagent results are delivered through the mailbox automatically",
		"For a known shell job, use job_output",
		"Only active jobs are listed by default",
		"include_finished:true",
		"deadline",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("job_list description missing %q: %q", want, desc)
		}
	}
}

func TestJobListDescriptionMentionsOutputOnlyWhenVisible(t *testing.T) {
	static := (JobListTool{}).DescriptionForTools(nil)
	if !strings.Contains(static, "job_output") {
		t.Fatalf("static job_list description = %q, want output guidance", static)
	}

	withoutOutput := (JobListTool{}).DescriptionForTools(map[string]struct{}{NameJobList: {}})
	if strings.Contains(withoutOutput, "job_output") {
		t.Fatalf("job_list description = %q, must not mention hidden job_output", withoutOutput)
	}

	withOutput := (JobListTool{}).DescriptionForTools(map[string]struct{}{NameJobList: {}, NameJobOutput: {}})
	if !strings.Contains(withOutput, "job_output") {
		t.Fatalf("job_list description = %q, want visible output guidance", withOutput)
	}
}

func TestJobListShowsNoActiveJobsPredicate(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	noJobs, err := (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute(no jobs): %v", err)
	}
	if !JobListShowsNoActiveJobs(nil, noJobs) {
		t.Fatalf("no-jobs sentinel not recognized: %q", noJobs)
	}

	id, err := ExecuteJobForTest(jobTestCtx(), "printf done", "finished job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	if out := runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"}); !strings.Contains(out, "completed") {
		t.Fatalf("wait:exit = %q, want the job to have finished", out)
	}
	hidden, err := (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute(hidden): %v", err)
	}
	if !strings.Contains(hidden, "no active background jobs") || !JobListShowsNoActiveJobs(nil, hidden) {
		t.Fatalf("hidden-finished sentinel not recognized: %q", hidden)
	}

	defaultArgs := mustMarshal(t, map[string]any{"include_finished": false})
	trueArgs := mustMarshal(t, map[string]any{"include_finished": true})
	withFinished, err := (JobListTool{}).Execute(jobTestCtx(), trueArgs)
	if err != nil {
		t.Fatalf("JobListTool.Execute(include_finished): %v", err)
	}
	for _, tc := range []struct {
		name   string
		args   json.RawMessage
		result string
		want   bool
	}{
		{"no jobs", nil, noJobs, true},
		{"finished hidden", nil, hidden, true},
		{"explicit default view", defaultArgs, noJobs, true},
		{"wrapped default view", mustMarshal(t, string(defaultArgs)), noJobs, true},
		{"include_finished with no jobs", trueArgs, noJobs, false},
		{"include_finished listing", trueArgs, withFinished, false},
		{"wrapped include_finished", mustMarshal(t, string(trueArgs)), noJobs, false},
		{"job row", nil, "35  running  1s  quiet  sample command", false},
		{"unrecognized output", nil, "unrecognized result", false},
		{"invalid arguments", []byte("{"), noJobs, false},
	} {
		if got := JobListShowsNoActiveJobs(tc.args, tc.result); got != tc.want {
			t.Fatalf("%s: JobListShowsNoActiveJobs(%s, %q) = %v, want %v", tc.name, tc.args, tc.result, got, tc.want)
		}
	}
}

func TestJobListShowsRemainingDeadlineOnlyForActiveJobsWithOne(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	bounded, err := ExecuteJobForTest(jobTestCtx(), "sleep 30", "bounded job", new(600))
	if err != nil {
		t.Fatalf("ExecuteJobForTest(bounded): %v", err)
	}
	unbounded, err := ExecuteJobForTest(jobTestCtx(), "sleep 30", "unbounded job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest(unbounded): %v", err)
	}

	out, err := (JobListTool{}).Execute(jobTestCtx(), nil)
	if err != nil {
		t.Fatalf("JobListTool.Execute: %v", err)
	}
	boundedRow := jobListRow(t, out, bounded)
	if !strings.Contains(boundedRow, "deadline: ") || !strings.Contains(boundedRow, " left") {
		t.Fatalf("bounded row = %q, want the remaining deadline", boundedRow)
	}
	if row := jobListRow(t, out, unbounded); strings.Contains(row, "deadline") {
		t.Fatalf("unbounded row = %q, want no deadline fact", row)
	}
}

func TestJobDeadlineFactAndActiveWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	live := JobState{Status: string(jobStatusRunning), StartedAt: now.Add(-time.Minute), MaxRuntimeSec: 300}
	if got := jobDeadlineFact(live, now); got != "deadline: 4m00s left" {
		t.Fatalf("jobDeadlineFact(live) = %q, want the remaining window", got)
	}
	overdue := JobState{Status: string(jobStatusStopping), StartedAt: now.Add(-10 * time.Minute), MaxRuntimeSec: 300}
	if got := jobDeadlineFact(overdue, now); got != "deadline: overdue" {
		t.Fatalf("jobDeadlineFact(overdue) = %q, want the overdue marker", got)
	}
	if got := jobDeadlineFact(JobState{Status: string(jobStatusRunning), StartedAt: now}, now); got != "" {
		t.Fatalf("jobDeadlineFact(no deadline) = %q, want no fact", got)
	}
	if deadline := live.DeadlineAt(); !deadline.Equal(now.Add(4 * time.Minute)) {
		t.Fatalf("DeadlineAt = %v, want the start plus the runtime cap", deadline)
	}
	if !live.Active() || !overdue.Active() {
		t.Fatal("a running or stopping job must count as active")
	}
	if (JobState{Status: string(jobStatusCompleted)}).Active() {
		t.Fatal("a terminal job must not count as active")
	}
}

// jobListRow returns the single line listing id.
func jobListRow(t *testing.T, out, id string) string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, id+" ") {
			return line
		}
	}
	t.Fatalf("job_list = %q, want a row for %s", out, id)
	return ""
}

func TestDetachedJobNotifiesAfterOwnerContextCancellation(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	sender := &recordingEventSender{ch: make(chan any, 1)}
	ctx, cancel := context.WithCancel(WithEventSender(jobTestCtx(), sender))
	if _, err := ExecuteJobForTest(ctx, "sleep 0.1; printf done", "context cancellation", nil); err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	cancel()
	select {
	case payload := <-sender.ch:
		finished, ok := payload.(*JobFinishedPayload)
		if !ok {
			t.Fatalf("payload type = %T, want *JobFinishedPayload", payload)
		}
		if finished.Status != "completed (exit code 0)" {
			t.Fatalf("finished status = %q, want completed status", finished.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for completion after owner context cancellation")
	}
}
