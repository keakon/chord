package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestQuestionWaitProjectionTracksInstallAndCancellation(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	created := createTestQuestions(t, a, questionItems("Target"), false)
	id := created.Result.QuestionIDs[0]
	drainAgentEvents(a.Events())
	c := &questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait"}, args: tools.QuestionArgs{WaitFor: []string{id}}, owner: identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)}
	a.installQuestionWait(c)
	assertQuestionWaitProjection(t, a, []string{id})
	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{Operation: questionOpUnwait, OperationID: "wait"}})
	assertQuestionWaitProjection(t, a, nil)
	if a.questionWaiting.Load() {
		t.Fatal("cancelled wait retained the runtime waiting flag")
	}
}

func TestQuestionWaitProjectionDeduplicatesAndClearsInterruptedWaits(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	created := createTestQuestions(t, a, questionItems("Target"), false)
	id := created.Result.QuestionIDs[0]
	for _, op := range []string{"first", "second"} {
		a.installQuestionWait(&questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: op}, args: tools.QuestionArgs{WaitFor: []string{id}}, owner: identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)})
	}
	assertQuestionWaitProjection(t, a, []string{id})
	a.interruptQuestionWaits()
	assertQuestionWaitProjection(t, a, nil)
}

func assertQuestionWaitProjection(t *testing.T, a *MainAgent, want []string) {
	t.Helper()
	var last *QuestionWaitStateEvent
	for _, event := range drainAgentEvents(a.Events()) {
		if e, ok := event.(QuestionWaitStateEvent); ok {
			last = &e
		}
	}
	if last == nil || last.BindingID != a.questions.binding || !slices.Equal(last.QuestionIDs, want) {
		t.Fatalf("wait projection = %+v, want %v", last, want)
	}
}

func TestQuestionAnsweredBeforeWaitInstallationSettlesImmediately(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	created := createTestQuestions(t, a, questionItems("Target"), true)
	id := created.Result.QuestionIDs[0]
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, time.Time{})
	c := &questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: "late-wait"}, args: tools.QuestionArgs{WaitFor: []string{id}}, owner: identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)}
	a.installQuestionWait(c)
	select {
	case r := <-c.reply:
		if !r.Accepted || r.Result.Status != tools.QuestionStatusResolved || len(r.Result.Answers) != 1 || r.Result.Answers[0].Outcome != tools.QuestionOutcomeAnswered {
			t.Fatalf("late wait = %+v", r)
		}
	default:
		t.Fatal("answer before wait installation left a stuck waiter")
	}
	if len(a.questions.waits) != 0 || a.questionWaiting.Load() {
		t.Fatal("already-answered question retained a waiter")
	}
}

func TestQuestionWaitTimeoutLeavesQuestionOpenAndSameTaskCanRetrieveLateAnswer(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	const task, waitID = "task-1", "wait-timeout"
	sub := newControllableTestSubAgent(t, a, task)
	owner := sub.instanceID
	created := runQuestionCommand(t, a, &questionCommand{
		operation: QuestionOperation{Operation: questionOpCreate, OperationID: "create-sub-question"},
		args:      tools.QuestionArgs{Questions: questionItems("Sub choice"), Wait: new(true)},
		owner:     owner, task: task, scope: a.questions.scope,
	})
	if !created.Accepted || len(created.Result.QuestionIDs) != 1 {
		t.Fatalf("question creation = %+v", created)
	}
	id := created.Result.QuestionIDs[0]
	a.newTurn("")
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: waitID},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     owner, task: task, scope: a.questions.scope,
		original: true, modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	if a.questions.waits[waitID].timer == nil || !a.questionWaiting.Load() {
		t.Fatal("model wait did not install its soft-timeout timer")
	}
	a.handleSubAgentMailboxEvent(Event{Type: EventSubAgentMailbox, SourceID: owner, Payload: &SubAgentMailboxMessage{
		MessageID: "mailbox-after-timeout", AgentID: owner, TaskID: task,
		Kind: SubAgentMailboxKindDecisionRequired, Priority: SubAgentMailboxPriorityInterrupt,
		Summary: "Please review this decision",
	}})
	a.handleSubAgentMailboxEvent(Event{Type: EventSubAgentMailbox, SourceID: owner, Payload: &SubAgentMailboxMessage{
		MessageID: "second-mailbox-after-timeout", AgentID: owner, TaskID: task,
		Kind: SubAgentMailboxKindNotice, Priority: SubAgentMailboxPriorityInterrupt,
		Summary: "The worker has another update",
	}})
	if len(a.questions.waits) != 1 || len(wait.reply) != 0 || !a.questions.records[id].pending() {
		t.Fatal("handling interrupt-priority mailboxes interrupted the installed question wait")
	}
	if len(a.subAgentInbox.urgent) != 2 || a.subAgentInbox.urgent[0].MessageID != "mailbox-after-timeout" ||
		a.subAgentInbox.urgent[1].MessageID != "second-mailbox-after-timeout" {
		t.Fatalf("mailbox event handler did not durably queue both messages: %+v", a.subAgentInbox.urgent)
	}
	timer := a.questions.waits[waitID].timer
	timer.Reset(0)
	deadline := time.After(3 * time.Second)
	for len(a.questions.waits) != 0 {
		select {
		case evt := <-a.eventCh:
			switch evt.Type {
			case EventQuestionCommand:
				a.handleQuestionCommand(evt.Payload.(*questionCommand))
			case EventQuestionCommitted:
				a.handleQuestionCommitted(evt.Payload.(*questionCommit))
			case EventQuestionCommitRetry:
				a.retryQuestionCommit(evt.Payload.(*questionCommit))
			}
		case <-deadline:
			t.Fatal("timer did not queue a timeout event")
		}
	}
	timeout := <-wait.reply
	if timeout.Result.Status != tools.QuestionStatusWaitTimedOut || len(timeout.Result.PendingIDs) != 1 || timeout.Result.PendingIDs[0] != id {
		t.Fatalf("timeout result = %+v", timeout)
	}
	q := a.questions.records[id]
	if !q.pending() || q.Dependency != QuestionDependencyPending || len(a.questions.waits) != 0 || a.questionWaiting.Load() {
		t.Fatalf("timeout changed the question or retained the wait: question=%+v waits=%d waiting=%v", q, len(a.questions.waits), a.questionWaiting.Load())
	}
	if !a.questions.waitTimedOut[id] {
		t.Fatal("wait timeout was not recorded with the durable question state")
	}
	if !a.prepareSubAgentMailboxBatchForTurnContinuation() {
		t.Fatal("mailbox was not staged for the request after wait timeout")
	}
	if len(a.pendingSubAgentMailboxes) != 2 || len(a.activeSubAgentMailboxes) != 2 {
		t.Fatalf("staged batch pending=%d active=%d, want two messages", len(a.pendingSubAgentMailboxes), len(a.activeSubAgentMailboxes))
	}
	overlays := a.buildTurnOverlayMessages()
	delivered := make(map[string]string)
	for _, overlay := range overlays {
		if overlay.Kind == message.KindSubAgentMailbox {
			delivered[overlay.Mailbox.MessageID] = overlay.Content
		}
	}
	stagedAgain := a.stageNextSubAgentMailboxBatch()
	if len(delivered) != 2 || !strings.Contains(delivered["mailbox-after-timeout"], "Please review this decision") ||
		!strings.Contains(delivered["second-mailbox-after-timeout"], "The worker has another update") || stagedAgain {
		t.Fatalf("mailbox deliveries=%v, staged again=%v", delivered, stagedAgain)
	}
	if got := countSubAgentMailboxMessages(overlays, "mailbox-after-timeout"); got != 1 {
		t.Fatalf("first mailbox appears %d times in request overlays, want once", got)
	}
	if got := countSubAgentMailboxMessages(overlays, "second-mailbox-after-timeout"); got != 1 {
		t.Fatalf("second mailbox appears %d times in request overlays, want once", got)
	}

	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, time.Time{})
	lateWait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait-again"},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     owner, task: task, scope: a.questions.scope,
		modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(lateWait)
	late := <-lateWait.reply
	if late.Result.Status != tools.QuestionStatusResolved || len(late.Result.Answers) != 1 || len(late.Result.Answers[0].Selected) != 1 || late.Result.Answers[0].Selected[0] != "Yes" {
		t.Fatalf("same-task late answer = %+v", late)
	}
	if got := questionResultsInMessages(questionRequestContext(a.snapshotQuestionRequest(), nil)); len(got) != 0 {
		t.Fatalf("SubAgent result leaked into the MainAgent request projection: %v", got)
	}
	foreignWait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: "foreign-wait"},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     "other-sub-agent", task: "other-task", scope: a.questions.scope,
		modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(foreignWait)
	select {
	case denied := <-foreignWait.reply:
		if denied.Error == "" {
			t.Fatalf("foreign task retrieved another task's answer: %+v", denied)
		}
	default:
		t.Fatal("foreign wait was neither rejected nor settled")
	}
}

func TestTimedOutSyncQuestionAnswerSurvivesRestartAndCompaction(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Target"), true).Result.QuestionIDs[0]
	const waitID = "sync-wait-timeout"
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: waitID},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope,
		original: true, modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{
		Operation: questionOpWaitTimeout, OperationID: waitID,
	}})

	deadline := time.After(3 * time.Second)
	var timeout QuestionReceipt
	for {
		select {
		case timeout = <-wait.reply:
			goto timedOut
		case evt := <-a.eventCh:
			switch evt.Type {
			case EventQuestionCommitted:
				a.handleQuestionCommitted(evt.Payload.(*questionCommit))
			case EventQuestionCommitRetry:
				a.retryQuestionCommit(evt.Payload.(*questionCommit))
			}
		case <-deadline:
			t.Fatal("durable wait timeout did not settle")
		}
	}
timedOut:
	if !timeout.Accepted || timeout.Result.Status != tools.QuestionStatusWaitTimedOut {
		t.Fatalf("wait timeout receipt = %+v", timeout)
	}
	persisted, err := a.recoveryManager().LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatal(err)
	}
	var foundTimeout bool
	for _, msg := range persisted {
		var fact QuestionFact
		if json.Unmarshal(msg.Question, &fact) != nil || fact.Operation != questionOpWaitTimeout {
			continue
		}
		for _, update := range fact.Updates {
			if update.ID == id {
				foundTimeout = true
			}
		}
	}
	if !foundTimeout {
		t.Fatal("timeout evidence was not persisted in the transcript")
	}

	compacted := retainQuestionFacts(persisted, []message.Message{{
		Role: message.RoleUser, Content: "Summary", IsCompactionSummary: true,
	}})
	a.restoreQuestions(compacted)
	if !a.questions.waitTimedOut[id] {
		t.Fatal("compaction or restore lost the durable timeout state")
	}
	if receipt := applyTestQuestion(t, a, QuestionOperation{
		Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"},
	}, time.Time{}); !receipt.Accepted {
		t.Fatalf("late answer rejected: %+v", receipt)
	}
	history := a.ctxMgr.Snapshot()
	answer := history[len(history)-1]
	if answer.Kind != message.KindQuestionResult || !message.IsQuestionDecision(answer) || message.IsUserAuthored(answer) {
		t.Fatalf("late answer shape = role %q kind %q user-authored=%v", answer.Role, answer.Kind, message.IsUserAuthored(answer))
	}
}

func TestSyncAnswerDuringCurrentWaitDoesNotCreateDecisionCard(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Target"), true).Result.QuestionIDs[0]
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: "current-sync-wait"},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope,
		original: true, modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, time.Time{})
	if receipt := <-wait.reply; receipt.Result.Status != tools.QuestionStatusResolved {
		t.Fatalf("sync wait result = %+v", receipt)
	}
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.Kind == message.KindQuestionResult {
			t.Fatal("answer during its active synchronous wait created a duplicate decision card")
		}
	}
}

func TestWaitTimeoutIsReservedBeyondQuestionOperationQueue(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Target"), true).Result.QuestionIDs[0]
	waiters := []*questionCommand{
		{operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait-one"}, args: tools.QuestionArgs{WaitFor: []string{id}}, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)},
		{operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait-two"}, args: tools.QuestionArgs{WaitFor: []string{id}}, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)},
	}
	for _, wait := range waiters {
		a.installQuestionWait(wait)
	}
	a.questions.active = &questionCommit{command: &questionCommand{}}
	for i := range maxQuestionOperations + tools.MaxPendingQuestions {
		a.handleQuestionCommand(&questionCommand{
			uiAdmission: true,
			operation:   QuestionOperation{Operation: QuestionOpAnswer, OperationID: fmt.Sprintf("queued-%d", i), QuestionID: id, Answers: []string{"yes"}},
		})
	}
	for _, wait := range waiters {
		a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{
			Operation: questionOpWaitTimeout, OperationID: wait.operation.OperationID,
		}})
		if !a.questions.waits[wait.operation.OperationID].timeoutQueued {
			t.Fatalf("timeout for %q was rejected by the full operation queue", wait.operation.OperationID)
		}
	}
	if got, want := len(a.questions.queue), maxQuestionOperations+tools.MaxPendingQuestions+len(waiters); got != want {
		t.Fatalf("queued operations = %d, want normal queue plus %d reserved timeouts (%d)", got, len(waiters), want)
	}
}

func TestTimeoutWaitsForAnActiveAnswerCommit(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Target"), true).Result.QuestionIDs[0]
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: "answer-commit-race"},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope,
		original: true, modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)

	original := a.persist
	blocked := newPersistencePump(1)
	blocked.ch <- persistEntry{}
	a.persist = blocked
	answer := &questionCommand{
		uiAdmission: true,
		operation:   QuestionOperation{Operation: QuestionOpAnswer, OperationID: "racing-answer", QuestionID: id, Answers: []string{"yes"}},
		reply:       make(chan QuestionReceipt, 1),
	}
	a.handleQuestionCommand(answer)
	if a.questions.active == nil {
		t.Fatal("answer did not become the active durable commit")
	}
	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{
		Operation: questionOpWaitTimeout, OperationID: wait.operation.OperationID,
	}})
	if a.questions.waits[wait.operation.OperationID] == nil || !a.questions.waits[wait.operation.OperationID].timeoutQueued {
		t.Fatal("timeout did not wait for the active answer commit")
	}
	select {
	case receipt := <-wait.reply:
		t.Fatalf("wait returned before active answer committed: %+v", receipt)
	default:
	}

	<-blocked.ch
	a.persist = original
	deadline := time.After(3 * time.Second)
	for {
		select {
		case receipt := <-answer.reply:
			if !receipt.Accepted || receipt.Error != "" {
				t.Fatalf("answer receipt = %+v", receipt)
			}
			goto committed
		case evt := <-a.eventCh:
			switch evt.Type {
			case EventQuestionCommitted:
				a.handleQuestionCommitted(evt.Payload.(*questionCommit))
			case EventQuestionCommitRetry:
				a.retryQuestionCommit(evt.Payload.(*questionCommit))
			}
		case <-deadline:
			t.Fatal("active answer commit did not settle")
		}
	}
committed:
	if receipt := <-wait.reply; receipt.Result.Status != tools.QuestionStatusResolved || a.questions.waitTimedOut[id] {
		t.Fatalf("answer won timeout race incorrectly: receipt=%+v question=%+v", receipt, a.questions.records[id])
	}
	for _, msg := range a.ctxMgr.Snapshot() {
		var fact QuestionFact
		if json.Unmarshal(msg.Question, &fact) == nil && fact.Operation == questionOpWaitTimeout {
			t.Fatal("timeout was persisted after the active answer had already resolved the wait")
		}
	}
}

func TestQuestionWaitTimeoutIsIgnoredAfterAnswerSettles(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	created := createTestQuestions(t, a, questionItems("Target"), true)
	id := created.Result.QuestionIDs[0]
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: "answer-first"},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope,
		original: true, modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, time.Time{})
	answered := <-wait.reply
	if answered.Result.Status != tools.QuestionStatusResolved {
		t.Fatalf("answer result = %+v", answered)
	}
	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{Operation: questionOpWaitTimeout, OperationID: wait.operation.OperationID}})
	if len(wait.reply) != 0 || a.questions.records[id].Outcome != tools.QuestionOutcomeAnswered {
		t.Fatal("stale timer changed the answered question or replied twice")
	}
}
