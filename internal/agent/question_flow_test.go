package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func questionItems(headers ...string) []tools.QuestionItem {
	var items []tools.QuestionItem
	for _, h := range headers {
		items = append(items, tools.QuestionItem{Header: h, Question: "Choose an option", Options: []tools.QuestionOption{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}})
	}
	return items
}
func newQuestionTestAgent(t *testing.T) *MainAgent {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.initQuestions()
	t.Cleanup(func() { a.restoreQuestions(nil) })
	return a
}
func runQuestionCommand(t *testing.T, a *MainAgent, c *questionCommand) QuestionReceipt {
	t.Helper()
	if c.reply == nil {
		c.reply = make(chan QuestionReceipt, 1)
	}
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	if c.owner == "" {
		c.owner = identity.MainAgentID
	}
	if c.task == "" {
		c.task = identity.MainAgentID
	}
	a.handleQuestionCommand(c)
	timeout := time.After(3 * time.Second)
	for {
		select {
		case receipt := <-c.reply:
			return receipt
		case evt := <-a.eventCh:
			switch evt.Type {
			case EventQuestionCommitted:
				a.handleQuestionCommitted(evt.Payload.(*questionCommit))
			case EventQuestionCommand:
				a.handleQuestionCommand(evt.Payload.(*questionCommand))
			}
		case <-timeout:
			t.Fatal("question command failed to settle")
			return QuestionReceipt{}
		}
	}
}
func createTestQuestions(t *testing.T, a *MainAgent, items []tools.QuestionItem, wait bool) QuestionReceipt {
	t.Helper()
	r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpCreate, OperationID: makeRequestID()}, call: makeRequestID(), args: tools.QuestionArgs{Questions: items, Wait: new(wait)}})
	if !r.Accepted {
		t.Fatalf("creation rejected: %+v", r)
	}
	return r
}

// recvQuestionWaitTimeout drives a wait-timeout through its durable commit so
// the wait settles. The caller installs the wait first and keeps its reply
// channel; only commit/retry events advance the transaction, so waiting on the
// reply alone would block forever outside the agent event loop.
func recvQuestionWaitTimeout(t *testing.T, a *MainAgent, waitID string, reply <-chan QuestionReceipt) QuestionReceipt {
	t.Helper()
	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{Operation: questionOpWaitTimeout, OperationID: waitID}})
	deadline := time.After(3 * time.Second)
	for {
		select {
		case receipt := <-reply:
			return receipt
		case evt := <-a.eventCh:
			switch evt.Type {
			case EventQuestionCommitted:
				a.handleQuestionCommitted(evt.Payload.(*questionCommit))
			case EventQuestionCommitRetry:
				a.retryQuestionCommit(evt.Payload.(*questionCommit))
			}
		case <-deadline:
			t.Fatal("question wait timeout did not return")
		}
	}
}

func applyTestQuestion(t *testing.T, a *MainAgent, op QuestionOperation, at time.Time) QuestionReceipt {
	t.Helper()
	if op.Operation == QuestionOpPresented && op.Version == 0 {
		op.Version = a.questions.records[op.QuestionID].Version
	}
	if op.Operation == QuestionOpPresented && op.BindingID == "" {
		op.BindingID = a.questions.records[op.QuestionID].BindingID
	}
	if op.OperationID == "" {
		op.OperationID = makeRequestID()
	}
	return runQuestionCommand(t, a, &questionCommand{operation: op, received: at})
}
func TestQuestionRequiredUsesFixedInactivityTimeout(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	a.globalConfig.QuestionTimeout = 60
	a.globalConfig.QuestionAutoSelectTimeout = 60
	r := createTestQuestions(t, a, questionItems("Choice"), false)
	q := a.questions.records[r.Result.QuestionIDs[0]]
	if q.Timer != QuestionTimerAwaiting || !q.Deadline.IsZero() || q.Dependency != QuestionDependencyPending {
		t.Fatalf("required state: %+v", q)
	}
	if q.Duration != int64(tools.QuestionRequiredTimeout) || q.Remaining != q.Duration {
		t.Fatalf("required duration = %d/%d, want %d", q.Duration, q.Remaining, tools.QuestionRequiredTimeout)
	}
	if len(a.pendingRequiredQuestionIDs()) != 1 {
		t.Fatal("missing completion gate")
	}
}
func TestQuestionDefaultStartsAfterPresentationAndDoesNotAuthorize(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	a.globalConfig.QuestionAutoSelectTimeout = 3600
	items := questionItems("Choice")
	items[0].ResponsePolicy = tools.QuestionPolicyDefaultAllowed
	items[0].DefaultOptionID = "no"
	r := createTestQuestions(t, a, items, false)
	id := r.Result.QuestionIDs[0]
	if q := a.questions.records[id]; q.Timer != QuestionTimerAwaiting || !q.Deadline.IsZero() {
		t.Fatalf("armed before presentation: %+v", q)
	}
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
	q := a.questions.records[id]
	if q.Deadline != now.Add(time.Hour) {
		t.Fatal("incorrect presentation deadline")
	}
	receipt := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, q.Deadline)
	q = a.questions.records[id]
	if receipt.Accepted || q.Outcome != tools.QuestionOutcomeDefaulted || q.SelectedIDs[0] != "no" {
		t.Fatalf("deadline did not decide default: %+v %+v", q, receipt)
	}
	history := a.ctxMgr.Snapshot()
	last := history[len(history)-1]
	if message.IsUserAuthored(last) || last.Kind != message.KindQuestionResult {
		t.Fatal("system default impersonated user")
	}
}

// TestQuestionAsyncAnswerStaysADecisionNotUserProse covers the other half of the
// same contract: an answer that arrives while the asking turn is still running.
// An asynchronous question leaves no pending tool result to carry the decision
// back, so it reaches the model on a user-role row — but as a recorded decision,
// not as prose a person typed. A user-authored row feeds composer recall, runtime
// evidence and the reasoning-replay turn boundary, and a decision is none of
// those; an empty kind additionally put a second USER card in the transcript.
//
// The text has to name the question as well, because by the time the answer
// lands the call that asked it may already be out of the request.
func TestQuestionAsyncAnswerStaysADecisionNotUserProse(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Push the tag"), false).Result.QuestionIDs[0]
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, time.Time{})

	history := a.ctxMgr.Snapshot()
	last := history[len(history)-1]
	if last.Role != message.RoleUser || last.Kind != message.KindQuestionResult {
		t.Fatalf("async answer shape = role %q kind %q, want a user-role decision", last.Role, last.Kind)
	}
	if message.IsUserAuthored(last) {
		t.Fatal("a recorded decision counted as user prose")
	}
	if a.explicitUserTurnCount.Load() != 0 {
		t.Fatalf("explicit user turns = %d, want 0", a.explicitUserTurnCount.Load())
	}
	for _, want := range []string{"Push the tag", "Choose an option", "Yes", "Question ID: " + id} {
		if !strings.Contains(last.Content, want) {
			t.Fatalf("decision text = %q, want it to name %q", last.Content, want)
		}
	}
	if resultID := a.questions.records[id].ResultID; resultID == "" || !strings.Contains(last.Content, "Result ID: "+resultID) {
		t.Fatalf("decision text = %q, want its result ID %q", last.Content, resultID)
	}
	if strings.Contains(last.Content, "question_id") {
		t.Fatalf("decision text = %q, want text, not the raw answer JSON", last.Content)
	}
}

// TestQuestionWithdrawAfterDeadlineKeepsTheUsersWords covers the one withdrawal
// that does not reach the transcript through the ordinary decision path. The
// user role used to be set only while the question was unexpired, so a
// withdrawal arriving after the deadline was written to a system row — a shape
// every wire converter and the transcript renderer drop, which lost the text
// the user actually wrote.
func TestQuestionWithdrawAfterDeadlineKeepsTheUsersWords(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	a.globalConfig.QuestionTimeout = 60
	items := questionItems("Choice")
	items[0].ResponsePolicy = tools.QuestionPolicyOptional
	id := createTestQuestions(t, a, items, true).Result.QuestionIDs[0]
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, time.Now())
	deadline := a.questions.records[id].Deadline
	if deadline.IsZero() {
		t.Fatal("question was never armed; the deadline case cannot be reached")
	}

	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpWithdraw, QuestionID: id, UserText: "changed my mind"}, deadline)

	history := a.ctxMgr.Snapshot()
	last := history[len(history)-1]
	if last.Role != message.RoleUser || last.Kind != "" {
		t.Fatalf("withdrawal shape = role %q kind %q, want the user's own prose", last.Role, last.Kind)
	}
	if last.Content != "changed my mind" || !message.IsUserAuthored(last) {
		t.Fatalf("withdrawal = %q userAuthored=%v, want the user's words as a user turn", last.Content, message.IsUserAuthored(last))
	}
	if outcome := a.questions.records[id].Outcome; outcome != tools.QuestionOutcomeCancelled {
		t.Fatalf("outcome = %q, want the question cancelled", outcome)
	}
}

func TestQuestionInterventionPermanentlyDisablesTimer(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	a.globalConfig.QuestionTimeout = 3600
	items := questionItems("Choice")
	items[0].ResponsePolicy = tools.QuestionPolicyOptional
	r := createTestQuestions(t, a, items, false)
	id := r.Result.QuestionIDs[0]
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpInteract, OperationID: "interact", QuestionID: id}, now.Add(time.Second))
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id}, now.Add(2*time.Hour))
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now.Add(3*time.Hour))
	q := a.questions.records[id]
	if !q.pending() || q.Timer != QuestionTimerCancelled || !q.Deadline.IsZero() {
		t.Fatalf("intervention lost: %+v", q)
	}
}
func TestQuestionBatchCommitRetryReturnsOriginalIDs(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	c := &questionCommand{operation: QuestionOperation{Operation: questionOpCreate, OperationID: "attempt-1"}, call: "call-1", args: tools.QuestionArgs{Questions: questionItems("First", "Second", "Third"), Wait: new(false)}}
	first := runQuestionCommand(t, a, c)
	before := len(a.ctxMgr.Snapshot())
	retry := *c
	retry.reply = nil
	retry.operation.OperationID = "attempt-2"
	second := runQuestionCommand(t, a, &retry)
	if !second.Accepted || strings.Join(first.Result.QuestionIDs, ",") != strings.Join(second.Result.QuestionIDs, ",") || len(a.ctxMgr.Snapshot()) != before {
		t.Fatal("retry duplicated batch")
	}
	retry.args.Questions = questionItems("Different")
	retry.reply = nil
	if got := runQuestionCommand(t, a, &retry); got.Accepted {
		t.Fatal("same call accepted different arguments")
	}
}
func TestQuestionBatchRejectsBeforePublishingAnyItem(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	items := questionItems("First", "Second")
	items[1].ResponsePolicy = "invalid"
	receipt := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpCreate, OperationID: "batch"}, args: tools.QuestionArgs{Questions: items}})
	if receipt.Accepted || len(a.questions.records) != 0 || len(a.ctxMgr.Snapshot()) != 0 {
		t.Fatal("invalid batch partially committed")
	}
}
func TestQuestionSyncBatchRestoresOrderAndCancelsUnopenedItems(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	r := createTestQuestions(t, a, questionItems("First", "Second", "Third"), true)
	ids := r.Result.QuestionIDs
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: ids[0], Answers: []string{"yes"}}, time.Time{})
	if !a.questions.records[ids[1]].Visible || a.questions.records[ids[2]].Visible {
		t.Fatal("incorrect sequential progress")
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpWithdraw, QuestionID: ids[1], UserText: "Cancel the second question"}, time.Time{})
	if q := a.questions.records[ids[2]]; q.Outcome != tools.QuestionOutcomeCancelled || q.Reason != "batch_stopped" || q.Dependency != QuestionDependencyWithdrawn {
		t.Fatalf("unopened item: %+v", q)
	}
	if ids := a.pendingRequiredQuestionIDs(); len(ids) != 0 {
		t.Fatalf("cancelled batch left requirements pending: %v", ids)
	}
	saved := a.ctxMgr.Snapshot()
	a.restoreQuestions(saved)
	if a.questions.records[ids[0]].Outcome != tools.QuestionOutcomeAnswered || a.questions.records[ids[2]].Outcome != tools.QuestionOutcomeCancelled || len(a.pendingRequiredQuestionIDs()) != 0 {
		t.Fatal("batch progress lost")
	}
}

// TestQuestionSyncBatchReplaceReleasesCompanionDependencies pins the fix for a
// deadlock: replacing a pending question must release the requirements of the
// other unopened companions (otherwise the completion gate hangs with no dialog
// left to resolve them) and must never cancel the replacement question that
// takes over the requirement.
func TestQuestionSyncBatchReplaceReleasesCompanionDependencies(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	r := createTestQuestions(t, a, questionItems("First", "Second", "Third"), true)
	ids := r.Result.QuestionIDs
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpReplace, QuestionID: ids[0], ReplacementID: ids[1], UserText: "Update the requirement"}, time.Time{})
	if q := a.questions.records[ids[0]]; q.Outcome != tools.QuestionOutcomeSuperseded || q.Dependency != QuestionDependencyReplaced {
		t.Fatalf("replaced question: %+v", q)
	}
	if q := a.questions.records[ids[1]]; q.Outcome != "" || q.Dependency != QuestionDependencyPending || !q.Visible {
		t.Fatalf("replacement has no pending answer entry: %+v", q)
	}
	// The remaining unopened companion is cancelled and its requirement released.
	if q := a.questions.records[ids[2]]; q.Outcome != tools.QuestionOutcomeCancelled || q.Reason != "batch_stopped" || q.Dependency != QuestionDependencyWithdrawn {
		t.Fatalf("unopened companion: %+v", q)
	}
	if req := a.pendingRequiredQuestionIDs(); len(req) != 1 || req[0] != ids[1] {
		t.Fatalf("replace left the wrong requirement set: %v", req)
	}
	a.restoreQuestions(a.ctxMgr.Snapshot())
	if q := a.questions.records[ids[1]]; !q.pending() || !q.Visible {
		t.Fatalf("restored replacement has no answer entry: %+v", q)
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: ids[1], SupportsInteraction: true}, time.Now())
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: ids[1], Answers: []string{"yes"}}, time.Time{})
	if req := a.pendingRequiredQuestionIDs(); len(req) != 0 {
		t.Fatalf("replacement answer left requirements pending: %v", req)
	}
}

func TestQuestionCancelWakesWaitAndResolvesDependency(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	created := createTestQuestions(t, a, questionItems("First", "Second"), false)
	ids := created.Result.QuestionIDs
	wait := &questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait"}, args: tools.QuestionArgs{WaitFor: ids}, owner: identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)}
	a.installQuestionWait(wait)
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpWithdraw, QuestionID: ids[0], UserText: "Cancel the first question"}, time.Time{})
	select {
	case receipt := <-wait.reply:
		if receipt.Result.Status != tools.QuestionStatusResolved {
			t.Fatal("wrong wait status")
		}
	default:
		t.Fatal("cancel did not wake waiter")
	}
	// Cancelling withdraws the requirement, so only the second one stays open.
	if len(a.pendingRequiredQuestionIDs()) != 1 {
		t.Fatalf("cancel left the wrong requirement count: %d", len(a.pendingRequiredQuestionIDs()))
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: ids[1], Answers: []string{"no"}}, time.Time{})
	if len(a.pendingRequiredQuestionIDs()) != 0 {
		t.Fatal("answer left an impossible completion gate")
	}
	if q := a.questions.records[ids[0]]; q.Outcome != tools.QuestionOutcomeCancelled || q.Dependency != QuestionDependencyWithdrawn {
		t.Fatalf("cancel did not mark the question withdrawn: %+v", q)
	}
}
func TestQuestionOutsideWaitSetInterruptsWithoutClosingQuestions(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	r := createTestQuestions(t, a, questionItems("First", "Second"), false)
	ids := r.Result.QuestionIDs
	c := &questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait"}, args: tools.QuestionArgs{WaitFor: ids[:1]}, task: identity.MainAgentID, scope: a.questions.scope, reply: make(chan QuestionReceipt, 1)}
	a.installQuestionWait(c)
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: ids[1], Answers: []string{"yes"}}, time.Time{})
	select {
	case reply := <-c.reply:
		if reply.Result.Status != tools.QuestionStatusWaitInterrupted {
			t.Fatal("did not interrupt")
		}
	default:
		t.Fatal("missing wake")
	}
	if !a.questions.records[ids[0]].pending() {
		t.Fatal("interruption closed unanswered question")
	}
}
func TestQuestionWaitTimeoutReturnsCompletedAnswersAndPendingIDs(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	ids := createTestQuestions(t, a, questionItems("First", "Second"), true).Result.QuestionIDs
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: ids[0], Answers: []string{"yes"}}, time.Time{})
	wantAnswer := a.questions.records[ids[0]].answer()

	waitID := "wait-partial-timeout"
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: waitID},
		args:      tools.QuestionArgs{WaitFor: ids},
		owner:     identity.MainAgentID,
		task:      identity.MainAgentID,
		scope:     a.questions.scope,
		original:  true,
		modelWait: true,
		reply:     make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	if _, ok := a.questions.waits[waitID]; !ok {
		t.Fatal("wait with one pending question should remain installed")
	}

	receipt := recvQuestionWaitTimeout(t, a, waitID, wait.reply)
	if !receipt.Accepted || receipt.Result.Status != tools.QuestionStatusWaitTimedOut {
		t.Fatalf("timeout receipt = %+v", receipt)
	}
	if len(receipt.Result.Answers) != 1 || !reflect.DeepEqual(receipt.Result.Answers[0], wantAnswer) {
		t.Fatalf("timeout answers = %+v, want completed answer %+v", receipt.Result.Answers, wantAnswer)
	}
	if len(receipt.Result.PendingIDs) != 1 || receipt.Result.PendingIDs[0] != ids[1] {
		t.Fatalf("timeout pending IDs = %v, want [%s]", receipt.Result.PendingIDs, ids[1])
	}
}
func TestQuestionWaitTimeoutAllowsConfiguredPoliciesToResolveLater(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy, wantOutcome string
		wantSelectedID            string
	}{
		{name: "default_allowed", policy: tools.QuestionPolicyDefaultAllowed, wantOutcome: tools.QuestionOutcomeDefaulted, wantSelectedID: "no"},
		{name: "optional", policy: tools.QuestionPolicyOptional, wantOutcome: tools.QuestionOutcomeNoResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newQuestionTestAgent(t)
			a.globalConfig.QuestionAutoSelectTimeout = 3600
			a.globalConfig.QuestionTimeout = 3600
			item := questionItems("Choice")[0]
			item.ResponsePolicy = tc.policy
			if tc.policy == tools.QuestionPolicyDefaultAllowed {
				item.DefaultOptionID = tc.wantSelectedID
			}
			id := createTestQuestions(t, a, []tools.QuestionItem{item}, false).Result.QuestionIDs[0]
			now := time.Now()
			applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)

			waitID := "wait-policy-" + tc.name
			wait := &questionCommand{
				operation: QuestionOperation{Operation: questionOpWait, OperationID: waitID},
				args:      tools.QuestionArgs{WaitFor: []string{id}},
				owner:     identity.MainAgentID,
				task:      identity.MainAgentID,
				scope:     a.questions.scope,
				modelWait: true,
				reply:     make(chan QuestionReceipt, 1),
			}
			a.installQuestionWait(wait)
			receipt := recvQuestionWaitTimeout(t, a, waitID, wait.reply)
			if receipt.Result.Status != tools.QuestionStatusWaitTimedOut ||
				len(receipt.Result.Answers) != 0 ||
				len(receipt.Result.PendingIDs) != 1 || receipt.Result.PendingIDs[0] != id {
				t.Fatalf("timeout result = %+v, want this unresolved question only in pending_ids", receipt.Result)
			}
			if !a.questions.records[id].pending() {
				t.Fatal("wait timeout resolved the question")
			}

			q := a.questions.records[id]
			applyTestQuestion(t, a, QuestionOperation{
				Operation: questionOpExpire, QuestionID: id, Version: q.Version,
			}, q.Deadline)
			q = a.questions.records[id]
			if q.Outcome != tc.wantOutcome || q.pending() {
				t.Fatalf("timer outcome = %+v, want terminal %q", q, tc.wantOutcome)
			}
			if tc.wantSelectedID != "" && (len(q.SelectedIDs) != 1 || q.SelectedIDs[0] != tc.wantSelectedID) {
				t.Fatalf("default selection = %v, want [%s]", q.SelectedIDs, tc.wantSelectedID)
			}
		})
	}
}
func TestQuestionHistoryRevisionWithNewPendingQuestion(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	old := createTestQuestions(t, a, questionItems("First"), false).Result.QuestionIDs[0]
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: old, Answers: []string{"yes"}}, time.Time{})
	next := createTestQuestions(t, a, questionItems("Second"), false).Result.QuestionIDs[0]
	receipt := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpRevise, QuestionID: old, Answers: []string{"yes"}}, time.Time{})
	if !receipt.Accepted || !a.questions.records[next].pending() || a.questions.records[old].Outcome != tools.QuestionOutcomeAnswered || a.questions.records[old].Dependency != QuestionDependencyReceived {
		t.Fatal("historical reply routed to new question or changed terminal")
	}
}
func TestQuestionRecoveryPreservesInterventionAndResultConsumption(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	r := createTestQuestions(t, a, questionItems("Choice"), false)
	id := r.Result.QuestionIDs[0]
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpInteract, QuestionID: id}, time.Time{})
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, QuestionID: id, Answers: []string{"yes"}}, time.Time{})
	msgs := a.ctxMgr.Snapshot()
	resultID := a.questions.records[id].ResultID
	assistant := message.Message{Role: message.RoleAssistant, Content: "Decision received", RequestBatch: 1}
	a.attachQuestionConsumption(&assistant, []string{resultID})
	msgs = append(msgs, assistant)
	a.restoreQuestions(msgs)
	if a.questions.records[id].Outcome != tools.QuestionOutcomeAnswered || a.questions.unconsumed[resultID] {
		t.Fatal("restore reopened terminal or lost consumption")
	}
}
func TestQuestionPersistenceFailurePublishesNoSuccess(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	a.recoveryManager().Close()
	receipt := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpCreate, OperationID: "create"}, args: tools.QuestionArgs{Questions: questionItems("Choice"), Wait: new(false)}})
	if receipt.Accepted || !a.questions.failed || len(a.questions.records) != 0 {
		t.Fatal("failed commit reported success")
	}
}
func TestQuestionCommitVisibleOnlyAfterPersistence(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	a.persist.admission <- struct{}{}
	receipt := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpCreate, OperationID: "create"}, args: tools.QuestionArgs{Questions: questionItems("Choice"), Wait: new(false)}})
	<-a.persist.admission
	if receipt.Accepted || len(a.questions.records) != 0 {
		t.Fatal("queue congestion published a question")
	}
}
func TestQuestionValidateSelectionsAndCustomText(t *testing.T) {
	item := questionItems("Choice")[0]
	if _, _, err := validateQuestionAnswer(item, []string{"Yes"}, false); err == nil {
		t.Fatal("accepted display label as identity")
	}
	text, ids, err := validateQuestionAnswer(item, []string{"yes"}, true)
	if err != nil || len(ids) != 0 || text[0] != "yes" {
		t.Fatal("custom text misinterpreted as option")
	}
}
func TestQuestionFactsExcludedFromModelAndPreservedByCompaction(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	createTestQuestions(t, a, questionItems("Choice"), false)
	msgs := a.ctxMgr.Snapshot()
	if len(filterQuestionStateMessages(msgs)) != 0 {
		t.Fatal("local metadata leaked into model")
	}
	retained := retainQuestionFacts(msgs, []message.Message{{Role: message.RoleUser, Content: "Summary"}})
	a.restoreQuestions(retained)
	if len(a.questions.records) != 1 {
		t.Fatal("compaction discarded pending question")
	}
	var fact QuestionFact
	if json.Unmarshal(retained[1].Question, &fact) != nil || len(fact.Updates) != 1 {
		t.Fatal("missing durable fact")
	}
}

func testQuestionTool() *tools.QuestionTool {
	return tools.NewQuestionTool(func(context.Context, tools.QuestionArgs) (tools.QuestionResult, error) {
		return tools.QuestionResult{}, nil
	})
}

func TestQuestionParkFiresWaitHookOnlyOnEntry(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	hooks := &synchronizedTaskHookRecorder{}
	a.hookEngine = hooks
	created := createTestQuestions(t, a, questionItems("Choice"), false)
	answer := QuestionOperation{Operation: QuestionOpAnswer, QuestionID: created.Result.QuestionIDs[0], Answers: []string{"no"}}
	if receipt := applyTestQuestion(t, a, answer, time.Now()); !receipt.Accepted {
		t.Fatalf("answer rejected: %+v", receipt)
	}
	if a.parkForRequiredQuestions() || len(hooks.snapshot(hook.OnWaitQuestion)) != 0 {
		t.Fatal("an answered question triggered a wait")
	}

	createTestQuestions(t, a, questionItems("Next choice"), false)
	for i := range 2 {
		if !a.parkForRequiredQuestions() {
			t.Fatalf("park %d did not report the required question", i+1)
		}
		if got := len(hooks.snapshot(hook.OnWaitQuestion)); got != 1 {
			t.Fatalf("on_wait_question envelopes after park %d = %d, want 1", i+1, got)
		}
	}
}

func TestQuestionWaitFiresWaitQuestionHook(t *testing.T) {
	a := newQuestionTestAgent(t)
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	created := createTestQuestions(t, a, questionItems("Deploy"), false)
	turnID := a.currentTurnID()

	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: makeRequestID()}, args: tools.QuestionArgs{WaitFor: created.Result.QuestionIDs}, owner: identity.MainAgentID, task: identity.MainAgentID, turn: turnID, ctx: context.Background(), reply: make(chan QuestionReceipt, 1)})

	var waits []hook.Envelope
	for _, env := range hooks.envelopes {
		if env.Point == hook.OnWaitQuestion {
			waits = append(waits, env)
		}
	}
	if len(waits) != 1 {
		t.Fatalf("on_wait_question envelopes = %d, want 1", len(waits))
	}
	data, ok := waits[0].Data.(map[string]any)
	if !ok || waits[0].TurnID != turnID {
		t.Fatalf("envelope = %#v, want map data and turn %d", waits[0], turnID)
	}
	questions, ok := data["questions"].([]map[string]any)
	if !ok || len(questions) != 1 || questions[0]["header"] != "Deploy" || questions[0]["question_id"] != created.Result.QuestionIDs[0] {
		t.Fatalf("questions = %#v", data["questions"])
	}
	if options, _ := questions[0]["options"].([]string); len(options) != 2 || options[0] != "Yes" {
		t.Fatalf("options = %#v", questions[0]["options"])
	}
}

func TestQuestionWaitWithoutLiveSubAgentEmitsNoHook(t *testing.T) {
	a := newQuestionTestAgent(t)
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	created := createTestQuestions(t, a, questionItems("Deploy"), false)

	a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{Operation: questionOpWait, OperationID: makeRequestID()}, args: tools.QuestionArgs{WaitFor: created.Result.QuestionIDs}, owner: "worker-gone", task: identity.MainAgentID, turn: a.currentTurnID(), ctx: context.Background(), reply: make(chan QuestionReceipt, 1)})

	for _, env := range hooks.envelopes {
		if env.Point == hook.OnWaitQuestion {
			t.Fatalf("a missing SubAgent was relabelled as the MainAgent emitter: %#v", env)
		}
	}
}

// filteringBackgroundHookManager records background envelopes and runs the
// configured CommandEngine synchronously in the firing call. Tests can then
// observe the exact envelope and which filter-selected hooks actually ran
// without polling for a background goroutine.
type filteringBackgroundHookManager struct {
	mu        sync.Mutex
	envelopes []hook.Envelope
	engine    *hook.CommandEngine
	waits     chan hook.Envelope
}

func (m *filteringBackgroundHookManager) Fire(context.Context, hook.Envelope) (*hook.Result, error) {
	return &hook.Result{Action: hook.ActionContinue}, nil
}

func (m *filteringBackgroundHookManager) FireBackground(ctx context.Context, env hook.Envelope) {
	m.mu.Lock()
	m.envelopes = append(m.envelopes, env)
	m.mu.Unlock()
	_, _ = m.engine.Fire(ctx, env)
	if env.Point == hook.OnWaitQuestion {
		select {
		case m.waits <- env:
		default:
		}
	}
}

func (m *filteringBackgroundHookManager) RunAutomation(context.Context, hook.Envelope) ([]hook.AutomationJobResult, error) {
	return nil, nil
}

func (*filteringBackgroundHookManager) HasSyncHooks(string) bool { return false }

func (m *filteringBackgroundHookManager) snapshot(point string) []hook.Envelope {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []hook.Envelope
	for _, env := range m.envelopes {
		if env.Point == point {
			out = append(out, env)
		}
	}
	return out
}

func TestSubAgentQuestionWaitFiresSubAgentHookEnvelope(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	markers := t.TempDir()
	subMarker := filepath.Join(markers, "sub-wait")
	mainMarker := filepath.Join(markers, "main-wait")
	engine := hook.NewCommandEngineFromList([]hook.HookDef{
		{
			Name:       "sub-wait",
			Point:      hook.OnWaitQuestion,
			Agents:     []string{"worker-1"},
			AgentKinds: []string{"sub"},
			Models:     []string{"test-model"},
			Command:    hook.Command{Shell: "touch " + subMarker},
		},
		{
			Name:       "main-wait",
			Point:      hook.OnWaitQuestion,
			Agents:     []string{identity.MainAgentID},
			AgentKinds: []string{"main"},
			Command:    hook.Command{Shell: "touch " + mainMarker},
		},
	})
	hooks := &filteringBackgroundHookManager{engine: engine, waits: make(chan hook.Envelope, 4)}
	a.hookEngine = hooks
	sub := newControllableTestSubAgent(t, a, "task-question-wait")

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := a.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		<-runDone
	}()

	// The default wait (no wait:false) makes the SubAgent create and then block
	// on the question, which is the path that installs an explicit wait.
	qctx := tools.WithTaskID(tools.WithAgentID(tools.WithTurnID(context.Background(), 5), sub.instanceID), sub.taskID)
	type questionOutcome struct {
		result tools.QuestionResult
		err    error
	}
	outcomeCh := make(chan questionOutcome, 1)
	go func() {
		result, err := a.ExecuteQuestion(qctx, tools.QuestionArgs{Questions: questionItems("Sub choice")})
		outcomeCh <- questionOutcome{result: result, err: err}
	}()

	var env hook.Envelope
	select {
	case env = <-hooks.waits:
	case <-time.After(3 * time.Second):
		t.Fatal("SubAgent wait did not fire on_wait_question")
	}

	if _, err := os.Stat(subMarker); err != nil {
		t.Fatalf("the SubAgent-filtered hook did not run: %v", err)
	}
	if _, err := os.Stat(mainMarker); !os.IsNotExist(err) {
		t.Fatalf("the MainAgent-only hook ran for a SubAgent wait: %v", err)
	}
	if env.AgentID != sub.instanceID || env.AgentKind != "sub" || env.TurnID != 5 {
		t.Fatalf("envelope emitter = (%q, %q, turn %d), want the SubAgent (%q, sub, turn 5)", env.AgentID, env.AgentKind, env.TurnID, sub.instanceID)
	}
	if env.SelectedModel != "test-model" || env.RunningModel != "test-model" {
		t.Fatalf("envelope models = (%q, %q), want the SubAgent model test-model", env.SelectedModel, env.RunningModel)
	}
	data, ok := env.Data.(map[string]any)
	if !ok {
		t.Fatalf("envelope data = %T, want map[string]any", env.Data)
	}
	if data[hook.DataKeyToolName] != tools.NameQuestion || data["agent_id"] != sub.instanceID || data["task_id"] != sub.taskID {
		t.Fatalf("payload identity = %#v, want tool %q for %q on task %q", data, tools.NameQuestion, sub.instanceID, sub.taskID)
	}
	questions, ok := data["questions"].([]map[string]any)
	if !ok || len(questions) != 1 {
		t.Fatalf("payload questions = %#v, want the one asked question", data["questions"])
	}
	question := questions[0]
	if question["header"] != "Sub choice" || question["question"] != "Choose an option" || question["multiple"] != false {
		t.Fatalf("payload question = %#v, want the asked question", question)
	}
	if options, _ := question["options"].([]string); len(options) != 2 || options[0] != "Yes" || options[1] != "No" {
		t.Fatalf("payload options = %#v, want the asked options", question["options"])
	}
	id, _ := question["question_id"].(string)
	if id == "" {
		t.Fatalf("payload question_id = %#v, want the asked question ID", question["question_id"])
	}
	if got := len(hooks.snapshot(hook.OnWaitQuestion)); got != 1 {
		t.Fatalf("on_wait_question envelopes = %d, want 1", got)
	}

	receipt, err := a.ApplyQuestionOperation(context.Background(), QuestionOperation{Operation: QuestionOpAnswer, OperationID: "answer-sub", QuestionID: id, Answers: []string{"yes"}})
	if err != nil || !receipt.Accepted {
		t.Fatalf("answer: %+v %v", receipt, err)
	}
	select {
	case outcome := <-outcomeCh:
		if outcome.err != nil {
			t.Fatalf("SubAgent wait returned an error: %v", outcome.err)
		}
		if outcome.result.Status != tools.QuestionStatusResolved || len(outcome.result.Answers) != 1 ||
			outcome.result.Answers[0].QuestionID != id || outcome.result.Answers[0].Outcome != tools.QuestionOutcomeAnswered {
			t.Fatalf("SubAgent wait result = %#v, want the answered question resolved", outcome.result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SubAgent wait did not resolve after the answer")
	}
}
