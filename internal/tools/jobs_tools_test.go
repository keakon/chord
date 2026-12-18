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

func TestJobOutputDescriptionOwnsWaitBehavior(t *testing.T) {
	desc := (JobOutputTool{}).Description()
	for _, want := range []string{
		"`wait` defaults to `none` (snapshot)",
		"Wait up to " + strconv.Itoa(jobOutputWaitSeconds()) + "s for new output (`output`) or completion (`exit`)",
		"only if the next step needs it within that time",
		"timeout leaves the job running",
		"Renew `output` only if each chunk advances the next step",
		"Do not poll.",
		"Repeated empty non-blocking reads trigger a warning, then rejection",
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

func TestJobOutputReadsIncrementallyAndWaitTimeoutKeepsJobRunning(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(jobTestCtx(), "printf 'first'; sleep 1; printf 'second'", "incremental output", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	restoreWait := jobOutputWaitMs
	t.Cleanup(func() { jobOutputWaitMs = restoreWait })

	// wait:output blocks for the first chunk instead of busy-polling, and the
	// runtime owns the budget, so the test shrinks it.
	jobOutputWaitMs = 5000
	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "output"})
	if !strings.Contains(out, "first") {
		t.Fatalf("wait:output read = %q, want the early output", out)
	}

	// A wait shorter than the remaining work returns running instead of an
	// error, and the job keeps its process.
	jobOutputWaitMs = 50
	out = runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if !strings.Contains(out, "[status: running]") {
		t.Fatalf("wait that expired = %q, want running status", out)
	}
	if j, ok := globalJobRegistry.get("", id); !ok || j.isFinished() {
		t.Fatalf("job %s must survive a wait timeout", id)
	}

	// The final wait collects the rest and reports the terminal status.
	jobOutputWaitMs = 5000
	out = runJobOutput(t, map[string]any{"job_id": id, "wait": "exit"})
	if !strings.Contains(out, "second") {
		t.Fatalf("final read = %q, want remaining output", out)
	}
	if !strings.Contains(out, "[status: completed (exit code 0)]") {
		t.Fatalf("final read = %q, want completed status", out)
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

func TestJobOutputTerminalOwnerReadEmitsReceiptOnce(t *testing.T) {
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
	if len(receipts) != 1 {
		t.Fatalf("receipt candidates after repeated read = %+v, want the first winning claim only", receipts)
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

		unlockResult := globalJobRegistry.lockJobResult(key)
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
		type result struct {
			output string
			err    error
		}
		readDone := make(chan result, 1)
		args := mustMarshal(t, map[string]any{"job_id": jobID, "wait": "output"})
		finishDone := make(chan struct{})
		go func() {
			globalJobRegistry.finish(j, jobStatusCompleted, "", nil)
			close(finishDone)
		}()

		waiterDeadline := time.NewTimer(time.Second)
		defer waiterDeadline.Stop()
		waiterPoll := time.NewTicker(time.Millisecond)
		defer waiterPoll.Stop()
		for {
			select {
			case <-finishDone:
				unlockResult()
				t.Fatal("finish crossed the job-result barrier before it was released")
			default:
			}
			globalJobRegistry.mu.RLock()
			lock := globalJobRegistry.resultLocks[key]
			finishWaiting := lock != nil && lock.refs >= 2
			globalJobRegistry.mu.RUnlock()
			if finishWaiting {
				break
			}
			select {
			case <-waiterPoll.C:
			case <-waiterDeadline.C:
				unlockResult()
				t.Fatal("finish did not join the job-result critical section")
			}
		}

		go func() {
			output, err := (JobOutputTool{}).Execute(readCtx, args)
			readDone <- result{output: output, err: err}
		}()

		for {
			j.mu.Lock()
			_, readerStarted := j.readers[jobTestOwner]
			j.mu.Unlock()
			if readerStarted {
				break
			}
			select {
			case <-waiterPoll.C:
			case <-waiterDeadline.C:
				unlockResult()
				t.Fatal("job_output did not enter its bounded output wait")
			}
		}

		if _, err := j.output.Write([]byte("completed output")); err != nil {
			unlockResult()
			t.Fatalf("write job output: %v", err)
		}
		for {
			select {
			case got := <-readDone:
				unlockResult()
				t.Fatalf("job_output returned before finish committed its result: output=%q err=%v", got.output, got.err)
			default:
			}
			globalJobRegistry.mu.RLock()
			lock := globalJobRegistry.resultLocks[key]
			readWaiting := lock != nil && lock.refs >= 3
			globalJobRegistry.mu.RUnlock()
			if readWaiting {
				break
			}
			select {
			case <-waiterPoll.C:
			case <-waiterDeadline.C:
				unlockResult()
				t.Fatal("job_output did not join the job-result critical section")
			}
		}
		unlockResult()

		select {
		case <-finishDone:
		case <-time.After(time.Second):
			t.Fatal("finish did not complete after releasing the outbox commit boundary")
		}
		if commit {
			select {
			case got := <-readDone:
				want := JobResultOutboxKey{SessionDir: sessionDir, TaskID: taskID, Attempt: attempt, JobID: jobID}
				if got.err != nil || !strings.Contains(got.output, "completed output") {
					t.Fatalf("job_output after durable commit = (%q, %v), want the output", got.output, got.err)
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
			case <-time.After(time.Second):
				t.Fatal("job_output did not finish after the outbox commit")
			}
			return
		}

		globalJobRegistry.stopOutboxRetrier()
		select {
		case got := <-readDone:
			if got.err == nil || !strings.Contains(got.err.Error(), "outbox") {
				t.Fatalf("job_output before durable commit error = %v, want a pending-outbox error", got.err)
			}
			if len(receipts) != 0 {
				t.Fatalf("pending result emitted receipt candidates %+v", receipts)
			}
			j.mu.Lock()
			reported, outboxPending := j.reported, j.outboxPending
			readerOffset := j.readers[jobTestOwner].offset
			j.mu.Unlock()
			if reported || !outboxPending || readerOffset != 0 {
				t.Fatalf("pending state reported=%v outboxPending=%v cursor=%d, want unclaimed, pending, and unread", reported, outboxPending, readerOffset)
			}
			if sender.count.Load() != 0 {
				t.Fatalf("completion events before durable commit = %d, want none", sender.count.Load())
			}
		case <-time.After(time.Second):
			t.Fatal("job_output did not return after the failed outbox commit")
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
		retryDone := make(chan result, 1)
		retryArgs := mustMarshal(t, map[string]any{"job_id": jobID})
		go func() {
			output, err := (JobOutputTool{}).Execute(retryCtx, retryArgs)
			retryDone <- result{output: output, err: err}
		}()
		select {
		case got := <-retryDone:
			want := JobResultOutboxKey{SessionDir: sessionDir, TaskID: taskID, Attempt: attempt, JobID: jobID}
			if got.err != nil || !strings.Contains(got.output, "completed output") {
				t.Fatalf("job_output after outbox retry = (%q, %v), want the same unread bytes", got.output, got.err)
			}
			if len(receipts) != 1 || receipts[0] != want {
				t.Fatalf("retry receipt candidates = %+v, want exact committed key %+v", receipts, want)
			}
			if ClaimJobReported(sessionDir, jobID) {
				t.Fatal("completion notification was not suppressed after the retry read claimed the committed result")
			}
		case <-time.After(time.Second):
			t.Fatal("job_output did not finish after the outbox retry")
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

func TestJobOutputWaitOutputReturnsOnNextWrite(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 0.2; printf 'later'; sleep 5", "wait for output", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "output"})
	if !strings.Contains(out, "later") {
		t.Fatalf("wait:output = %q, want the output that arrived during the wait", out)
	}
	if !strings.Contains(out, "[status: running]") {
		t.Fatalf("wait:output = %q, want output before the job exits", out)
	}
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
		if !time.Now().Equal(writtenAt) {
			t.Fatal("output readers waited for a timer instead of waking on the write")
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
	requireJobOutputStopPolling(t, out)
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
	if !strings.Contains(first, "Stop polling.") || strings.Contains(first, "No new output across") {
		t.Fatalf("first empty read = %q, want the pending notice without the polling-streak warning", first)
	}
	second := runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})
	if !strings.Contains(second, "[notice] No new output across 2 consecutive non-blocking reads.") {
		t.Fatalf("second empty read = %q, want the polling notice", second)
	}
	third, err := (JobOutputTool{}).Execute(jobTestCtx(), mustMarshal(t, map[string]any{"job_id": id, "wait": "none"}))
	if err == nil {
		t.Fatalf("third empty read = %q, want a rejection error", third)
	}
	if !strings.Contains(err.Error(), "rejected automatically") {
		t.Fatalf("third empty read error = %q, want a refusal", err)
	}
	for _, msg := range []string{second, err.Error()} {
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
	_, err := (JobOutputTool{}).Execute(jobTestCtx(), mustMarshal(t, args))
	if err == nil {
		t.Fatal("expected a refusal on the third empty read")
	}
	for _, msg := range []string{warning, err.Error()} {
		requireJobOutputStopPolling(t, msg)
		if !strings.Contains(msg, "[status: completed (exit code 0)]") || strings.Contains(msg, "pending") || strings.Contains(msg, "end the turn") {
			t.Errorf("polling a finished job must report completion without pending advice: %q", msg)
		}
	}
}

func TestJobOutputPollStreakResetsAfterNewOutput(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })
	id, err := ExecuteJobForTest(jobTestCtx(), "sleep 0.3; printf 'late'; sleep 5", "late output", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	_ = runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})
	_ = runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})

	out := runJobOutput(t, map[string]any{"job_id": id, "wait": "output"})
	if !strings.Contains(out, "late") {
		t.Fatalf("wait:output = %q, want the late output", out)
	}
	after := runJobOutput(t, map[string]any{"job_id": id, "wait": "none"})
	if strings.Contains(after, "consecutive non-blocking reads") || strings.Contains(after, "rejected automatically") {
		t.Fatalf("read after fresh output = %q, want the streak reset", after)
	}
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
	requireJobOutputStopPolling(t, ownerOut)
	for _, want := range []string{
		"Do other work or end the turn if none remains.",
		"Completion notification enabled.",
	} {
		if !strings.Contains(ownerOut, want) {
			t.Fatalf("owner job_output = %q, want %q", ownerOut, want)
		}
	}

	mainCtx := WithJobAccess(WithAgentID(context.Background(), "main-agent"), JobAccess{MainAgentID: "main-agent"})
	otherOwnerOut, err := (JobOutputTool{}).Execute(mainCtx, mustMarshal(t, map[string]any{"job_id": j.ID, "wait": "none"}))
	if err != nil {
		t.Fatalf("main agent JobOutputTool.Execute: %v", err)
	}
	requireJobOutputStopPolling(t, otherOwnerOut)
	for _, want := range []string{
		"Only the owner gets notified.",
		"Coordinate with them.",
	} {
		if !strings.Contains(otherOwnerOut, want) {
			t.Fatalf("non-owner job_output = %q, want %q", otherOwnerOut, want)
		}
	}
	if strings.Contains(otherOwnerOut, "session switch") || strings.Contains(otherOwnerOut, "Completion notification enabled") {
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
	requireJobOutputStopPolling(t, out)
	if !strings.Contains(out, "Completion notification enabled.") {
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
	requireJobOutputStopPolling(t, out)
	if strings.Contains(out, "Completion notification enabled") || strings.Contains(out, "wake an idle agent") {
		t.Fatalf("job_output promised a completion notification without an event sender: %q", out)
	}
	if !strings.Contains(out, "No completion notification.") {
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
