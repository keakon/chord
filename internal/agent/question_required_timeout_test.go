package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestQuestionRequiredTimesOutAfterInactivity(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
	q := a.questions.records[id]
	if q.Timer != QuestionTimerArmed || q.Deadline != now.Add(tools.QuestionRequiredTimeout) {
		t.Fatalf("required timer = %+v, want armed deadline %v", q, now.Add(tools.QuestionRequiredTimeout))
	}
	receipt := applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: q.Version}, q.Deadline)
	if !receipt.Accepted || receipt.Status != tools.QuestionOutcomeNoResponse {
		t.Fatalf("expiry receipt = %+v", receipt)
	}
	q = a.questions.records[id]
	if q.Outcome != tools.QuestionOutcomeNoResponse || q.Reason != QuestionReasonInactivityTimeout || q.Dependency != QuestionDependencyTimedOut || q.Timer != QuestionTimerDisabled || !q.Deadline.IsZero() {
		t.Fatalf("timed-out required question = %+v", q)
	}
	if got := a.pendingRequiredQuestionIDs(); len(got) != 0 {
		t.Fatalf("pending required = %v, want none", got)
	}
	if a.questionCompletionPending.Load() == 0 {
		t.Fatal("unconsumed timeout result bypassed the completion gate")
	}
	if a.parkForRequiredQuestions() {
		t.Fatal("timed-out required question parked instead of reporting the missing decision")
	}
	msgs := a.ctxMgr.Snapshot()
	last := msgs[len(msgs)-1]
	if last.Role != message.RoleUser || last.Kind != message.KindQuestionResult {
		t.Fatalf("timeout message = %+v, want user question-result", last)
	}
	for _, want := range []string{"question timeout", "user may be away or still preparing an answer", "not user consent or authorization"} {
		if !strings.Contains(last.Content, want) {
			t.Fatalf("timeout message = %q, want %q", last.Content, want)
		}
	}
	resultID := q.ResultID
	if r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpComplete, OperationID: "complete-unconsumed"}}); r.Accepted {
		t.Fatal("complete_task accepted an unconsumed timeout result")
	}
	if _, err := a.executeToolCall(context.Background(), message.ToolCall{Name: tools.NameDone}); !errors.Is(err, errRequiredQuestionDecisions) {
		t.Fatalf("Done with an unconsumed timeout result = %v", err)
	}
	a.consumeQuestionResults([]string{resultID})
	if a.questionCompletionPending.Load() != 0 {
		t.Fatalf("completion gate after consuming timeout result = %d, want 0", a.questionCompletionPending.Load())
	}
	projected := questionRequestContext(a.snapshotQuestionRequest(), nil)
	found := false
	for _, msg := range projected {
		if strings.Contains(msg.Content, `"dependency":"timed_out"`) && strings.Contains(msg.Content, `"outcome":"no_response"`) && strings.Contains(msg.Content, `"reason":"inactivity_timeout"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("timed-out required question vanished from request projection: %+v", projected)
	}
	if r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpComplete, OperationID: "complete"}}); !r.Accepted {
		t.Fatalf("complete_task after consuming timeout result = %+v", r)
	}
	if _, err := a.executeToolCall(context.Background(), message.ToolCall{Name: tools.NameDone}); errors.Is(err, errRequiredQuestionDecisions) {
		t.Fatalf("Done after consuming timeout result = %v", err)
	}
}

func TestQuestionRequiredInteractionResetsInactivityDeadline(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
	before := a.questions.records[id]
	interacted := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpInteract, OperationID: "interact-1", QuestionID: id}, now.Add(4*time.Minute))
	if !interacted.Accepted || interacted.Version != before.Version+1 {
		t.Fatalf("interaction receipt = %+v, want version %d", interacted, before.Version+1)
	}
	q := a.questions.records[id]
	if q.Timer != QuestionTimerArmed || q.Deadline != now.Add(9*time.Minute) || q.Remaining != int64(tools.QuestionRequiredTimeout) {
		t.Fatalf("interaction did not reset the required timer: %+v", q)
	}
	// The old expiry belongs to the previous version and must not close the question.
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: before.Version}, before.Deadline)
	if got := a.questions.records[id]; !got.pending() {
		t.Fatalf("stale expiry closed the question: %+v", got)
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpInteract, OperationID: "interact-2", QuestionID: id}, now.Add(8*time.Minute))
	q = a.questions.records[id]
	if q.Deadline != now.Add(13*time.Minute) {
		t.Fatalf("second interaction deadline = %v, want %v", q.Deadline, now.Add(13*time.Minute))
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: q.Version}, q.Deadline)
	if got := a.questions.records[id]; got.Outcome != tools.QuestionOutcomeNoResponse || got.Dependency != QuestionDependencyTimedOut {
		t.Fatalf("interaction-extended question = %+v", got)
	}
}

func TestQuestionRequiredWithoutInteractionSupportUsesFixedDeadlineAndAcceptsLateResult(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: false}, now)
	q := a.questions.records[id]
	if q.Timer != QuestionTimerArmed || q.Deadline != now.Add(tools.QuestionRequiredTimeout) ||
		!q.pending() || q.Dependency != QuestionDependencyPending {
		t.Fatalf("non-interactive required question = %+v", q)
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: q.Version}, q.Deadline)
	q = a.questions.records[id]
	if q.Outcome != tools.QuestionOutcomeNoResponse || q.Dependency != QuestionDependencyTimedOut {
		t.Fatalf("non-interactive required question after fixed deadline = %+v", q)
	}
	late := applyTestQuestion(t, a, QuestionOperation{
		Operation:   QuestionOpRevise,
		OperationID: "late-answer",
		QuestionID:  id,
		Answers:     []string{"yes"},
	}, q.Deadline.Add(time.Second))
	if !late.Accepted {
		t.Fatalf("late answer receipt = %+v", late)
	}
	messages := a.ctxMgr.Snapshot()
	latest := messages[len(messages)-1]
	var fact QuestionFact
	if json.Unmarshal(latest.Question, &fact) != nil || fact.Result == nil || fact.Result.Outcome != tools.QuestionOutcomeAnswered ||
		latest.Kind != message.KindQuestionResult ||
		!strings.Contains(latest.Content, "User supplied an answer after the required question timeout: Choice") ||
		!strings.Contains(latest.Content, "Selected: Yes") {
		t.Fatalf("late answer message = %+v, want ordinary Question Result", latest)
	}
}

func TestQuestionRequiredRestoreRearmsLegacyPendingTimer(t *testing.T) {
	t.Parallel()
	for _, timer := range []string{QuestionTimerDisabled, QuestionTimerCancelled} {
		t.Run(timer, func(t *testing.T) {
			a := newQuestionTestAgent(t)
			q := QuestionSnapshot{
				ID:         "legacy-required",
				TaskID:     identity.MainAgentID,
				ScopeID:    "legacy-scope",
				Item:       tools.QuestionItem{Header: "Choice", Question: "Choose an option", ResponsePolicy: tools.QuestionPolicyUserRequired},
				Version:    1,
				Visible:    true,
				Timer:      timer,
				Dependency: QuestionDependencyPending,
			}
			payload, err := json.Marshal(QuestionFact{
				Operation:     questionOpCreate,
				TransactionID: "legacy-create",
				ScopeID:       q.ScopeID,
				Updates:       []QuestionSnapshot{q},
			})
			if err != nil {
				t.Fatal(err)
			}
			a.restoreQuestions([]message.Message{{Role: message.RoleSystem, Kind: message.KindQuestionState, Question: payload}})
			got := a.questions.records[q.ID]
			if !got.pending() || got.Timer != QuestionTimerAwaiting || !got.Deadline.IsZero() ||
				got.Duration != int64(tools.QuestionRequiredTimeout) || got.Remaining != int64(tools.QuestionRequiredTimeout) {
				t.Fatalf("restored required question = %+v, want a fresh presentation-gated timeout", got)
			}
		})
	}
}

func TestQuestionRequiredNonInteractivePresentationRespectsPauseAndElapsedDeadline(t *testing.T) {
	t.Parallel()

	t.Run("presentation while paused waits for resume", func(t *testing.T) {
		a := newQuestionTestAgent(t)
		id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
		now := time.Now()
		if receipt := applyTestQuestion(t, a, QuestionOperation{Operation: questionOpPause, OperationID: "pause-before-present"}, now); !receipt.Accepted {
			t.Fatalf("pause receipt = %+v", receipt)
		}
		applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: false}, now.Add(time.Minute))
		q := a.questions.records[id]
		if q.Timer != QuestionTimerAwaiting || !q.Deadline.IsZero() || !a.questions.paused {
			t.Fatalf("presentation while paused = %+v, paused=%v", q, a.questions.paused)
		}
		applyTestQuestion(t, a, QuestionOperation{Operation: questionOpResume, OperationID: "resume-before-present"}, now.Add(2*time.Minute))
		receipt := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: false}, now.Add(2*time.Minute+time.Second))
		q = a.questions.records[id]
		if q.Timer != QuestionTimerArmed || q.Deadline != now.Add(7*time.Minute+time.Second) || !receipt.Accepted {
			t.Fatalf("presentation after resume = %+v, receipt=%+v", q, receipt)
		}
	})

	t.Run("expired remainder is not replaced by a fresh timeout", func(t *testing.T) {
		a := newQuestionTestAgent(t)
		id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
		now := time.Now()
		applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
		deadline := a.questions.records[id].Deadline
		applyTestQuestion(t, a, QuestionOperation{Operation: questionOpPause, OperationID: "pause-at-deadline"}, deadline)
		if q := a.questions.records[id]; q.Timer != QuestionTimerSuspended || q.Remaining != 0 {
			t.Fatalf("question paused at deadline = %+v", q)
		}
		applyTestQuestion(t, a, QuestionOperation{Operation: questionOpResume, OperationID: "resume-after-deadline"}, deadline.Add(30*time.Second))
		receipt := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: false}, deadline.Add(31*time.Second))
		q := a.questions.records[id]
		if q.Outcome != tools.QuestionOutcomeNoResponse || q.Dependency != QuestionDependencyTimedOut ||
			q.Timer != QuestionTimerDisabled || receipt.Status != tools.QuestionOutcomeNoResponse {
			t.Fatalf("expired paused question = %+v, receipt=%+v", q, receipt)
		}
	})
}

func TestQuestionRequiredTimeoutStopsSyncBatchCompanions(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	created := createTestQuestions(t, a, questionItems("First", "Second", "Third"), true)
	ids := created.Result.QuestionIDs
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: ids[0], SupportsInteraction: true}, now)
	q := a.questions.records[ids[0]]
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: ids[0], Version: q.Version}, q.Deadline)
	if got := a.questions.records[ids[0]]; got.Outcome != tools.QuestionOutcomeNoResponse || got.Dependency != QuestionDependencyTimedOut {
		t.Fatalf("first question = %+v", got)
	}
	for _, id := range ids[1:] {
		next := a.questions.records[id]
		if next.Outcome != tools.QuestionOutcomeCancelled || next.Reason != "batch_stopped" || next.Dependency != QuestionDependencyWithdrawn || next.Visible {
			t.Fatalf("companion %s = %+v, want cancelled and withdrawn", id, next)
		}
	}
	if got := a.pendingRequiredQuestionIDs(); len(got) != 0 {
		t.Fatalf("pending required after timeout = %v, want none", got)
	}
	if a.questionCompletionPending.Load() == 0 {
		t.Fatal("unconsumed timeout result bypassed the completion gate")
	}
	if r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpComplete, OperationID: "complete"}}); r.Accepted {
		t.Fatal("complete_task accepted an unconsumed timeout result")
	}
	revised := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpRevise, OperationID: "revise", QuestionID: ids[0], Answers: []string{"yes"}}, now.Add(time.Minute))
	if !revised.Accepted {
		t.Fatalf("late revise = %+v", revised)
	}
	if got := a.questions.records[ids[0]]; got.Dependency != QuestionDependencyReceived || got.Outcome != tools.QuestionOutcomeNoResponse {
		t.Fatalf("revised question = %+v, want received dependency and preserved original outcome", got)
	}
	var resultIDs []string
	for _, fact := range a.questions.transactions {
		if fact.Result != nil && fact.Result.QuestionID == ids[0] {
			resultIDs = append(resultIDs, fact.Result.ResultID)
		}
	}
	a.consumeQuestionResults(resultIDs)
	if a.questionCompletionPending.Load() != 0 {
		t.Fatalf("completion gate after late answer = %d, want 0", a.questionCompletionPending.Load())
	}
	if r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpComplete, OperationID: "complete-after-answer"}}); !r.Accepted {
		t.Fatalf("complete_task after late answer = %+v", r)
	}
}

func TestQuestionRequiredTimeoutWithdrawAndCancelTaskReleaseDependency(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{QuestionOpWithdraw, QuestionOpCancelTask} {
		a := newQuestionTestAgent(t)
		id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
		now := time.Now()
		applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
		q := a.questions.records[id]
		applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: q.Version}, q.Deadline)
		op := QuestionOperation{Operation: operation, OperationID: "dispose", UserText: "cancel this requirement"}
		if operation == QuestionOpWithdraw {
			op.QuestionID = id
		}
		if r := applyTestQuestion(t, a, op, now.Add(time.Minute)); !r.Accepted {
			t.Fatalf("%s receipt = %+v", operation, r)
		}
		got := a.questions.records[id]
		if got.Dependency != QuestionDependencyWithdrawn || got.Outcome != tools.QuestionOutcomeNoResponse {
			t.Fatalf("%s question = %+v", operation, got)
		}
		if len(a.pendingRequiredQuestionIDs()) != 0 {
			t.Fatalf("%s left unresolved required questions", operation)
		}
	}
}

func TestQuestionRequiredTimeoutSettlesActiveWaitWithoutAnswer(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: "wait-required"},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope,
		reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
	q := a.questions.records[id]
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: q.Version}, q.Deadline)
	select {
	case receipt := <-wait.reply:
		if !receipt.Accepted || receipt.Result.Status != tools.QuestionStatusResolved || len(receipt.Result.PendingIDs) != 0 || len(receipt.Result.Answers) != 1 || receipt.Result.Answers[0].Outcome != tools.QuestionOutcomeNoResponse || receipt.Result.Answers[0].Reason != QuestionReasonInactivityTimeout {
			t.Fatalf("wait result after timeout = %+v", receipt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("active wait did not settle on required timeout")
	}
}

func TestQuestionRequiredTimeoutWakesParkedAgentWithoutCompletingTask(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	args, _ := json.Marshal(tools.QuestionArgs{Questions: questionItems("Choice"), Wait: new(false)})
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{
		{resp: &message.Response{ToolCalls: []message.ToolCall{{ID: "question-1", Name: tools.NameQuestion, Args: args}}, StopReason: "tool_calls"}},
		{resp: &message.Response{Content: "Independent work finished", StopReason: "stop"}},
		{resp: &message.Response{Content: "Required decision timed out; I will wait for the user.", StopReason: "stop"}},
	}}
	cfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions, Models: map[string]config.ModelConfig{"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}}}}, []string{"test-key"})
	a.swapLLMClientWithRef(llm.NewClient(cfg, provider, "test-model", 4096, ""), "test-model", 128000, "sample/test-model")
	a.tools.Register(tools.NewQuestionTool(a.ExecuteQuestion))
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := a.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("agent did not exit after shutdown")
		}
	}()
	a.SendUserMessage("Do independent work and request one decision")
	deadline := time.After(10 * time.Second)
	id := ""
	version := uint64(0)
	bindingID := ""
	parked := 0
	independent := false
	timedOut := false
	finished := false
	for !finished {
		select {
		case event := <-a.Events():
			switch e := event.(type) {
			case QuestionStateEvent:
				if e.Question.Outcome == "" {
					id = e.Question.ID
					version = e.Question.Version
					bindingID = e.Question.BindingID
				}
				if e.Question.Outcome == tools.QuestionOutcomeNoResponse && e.Question.Dependency == QuestionDependencyTimedOut {
					timedOut = true
				}
			case AssistantMessageEvent:
				if e.Text == "Independent work finished" {
					independent = true
				}
				if e.Text == "Required decision timed out; I will wait for the user." {
					finished = true
				}
			case AgentActivityEvent:
				if e.Type == ActivityWaitingInput {
					parked++
					if parked == 1 && independent && id != "" {
						receipt, err := a.ApplyQuestionOperation(ctx, QuestionOperation{Operation: QuestionOpPresented, OperationID: "presented", QuestionID: id, Version: version, BindingID: bindingID, SupportsInteraction: true})
						if err != nil || !receipt.Accepted {
							t.Fatalf("present: %+v %v", receipt, err)
						}
						a.sendEvent(Event{Type: EventQuestionCommand, Payload: &questionCommand{operation: QuestionOperation{Operation: questionOpExpire, OperationID: "expire", QuestionID: id, Version: receipt.Version}, received: time.Now().Add(tools.QuestionRequiredTimeout + time.Second), ctx: ctx}})
					}
				}
			}
		case <-deadline:
			t.Fatalf("timeout did not wake parked agent: parked=%d independent=%v timedOut=%v finished=%v", parked, independent, timedOut, finished)
		}
	}
	if !timedOut {
		t.Fatal("required question was not marked timed out")
	}
	if parked != 1 {
		t.Fatalf("parked count = %d, want 1 after the timeout result was consumed", parked)
	}
	requests, _ := provider.snapshot()
	if len(requests) != 3 {
		t.Fatalf("provider requests = %d, want 3", len(requests))
	}
	seen := false
	for _, m := range requests[2] {
		if len(m.Question) > 0 {
			var fact QuestionFact
			if json.Unmarshal(m.Question, &fact) == nil && fact.Result != nil && fact.Result.QuestionID == id && fact.Result.Outcome == tools.QuestionOutcomeNoResponse {
				seen = true
			}
		}
	}
	if !seen {
		t.Fatal("resumed request missed the durable timeout result")
	}
}

func TestQuestionRequiredWaitTimeoutLeavesInactivityTimerArmed(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	id := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: id, SupportsInteraction: true}, now)
	waitID := "wait-required-soft"
	wait := &questionCommand{
		operation: QuestionOperation{Operation: questionOpWait, OperationID: waitID},
		args:      tools.QuestionArgs{WaitFor: []string{id}},
		owner:     identity.MainAgentID, task: identity.MainAgentID, scope: a.questions.scope,
		modelWait: true, reply: make(chan QuestionReceipt, 1),
	}
	a.installQuestionWait(wait)
	receipt := recvQuestionWaitTimeout(t, a, waitID, wait.reply)
	if receipt.Result.Status != tools.QuestionStatusWaitTimedOut || len(receipt.Result.PendingIDs) != 1 || receipt.Result.PendingIDs[0] != id {
		t.Fatalf("soft wait timeout = %+v, want the required question still pending", receipt.Result)
	}
	q := a.questions.records[id]
	if !q.pending() || q.Timer != QuestionTimerArmed || q.Deadline != now.Add(tools.QuestionRequiredTimeout) || q.Dependency != QuestionDependencyPending {
		t.Fatalf("wait timeout disturbed the required timer: %+v", q)
	}
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: id, Version: q.Version}, q.Deadline)
	if got := a.questions.records[id]; got.Outcome != tools.QuestionOutcomeNoResponse || got.Dependency != QuestionDependencyTimedOut {
		t.Fatalf("required question after soft wait timeout = %+v", got)
	}
	if len(a.questions.waits) != 0 {
		t.Fatalf("wait remained installed after soft timeout: %d", len(a.questions.waits))
	}
}

func TestQuestionRequiredReaskKeepsTimedOutHistory(t *testing.T) {
	t.Parallel()
	a := newQuestionTestAgent(t)
	first := createTestQuestions(t, a, questionItems("Choice"), false).Result.QuestionIDs[0]
	now := time.Now()
	applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpPresented, QuestionID: first, SupportsInteraction: true}, now)
	q := a.questions.records[first]
	applyTestQuestion(t, a, QuestionOperation{Operation: questionOpExpire, QuestionID: first, Version: q.Version}, q.Deadline)
	old := a.questions.records[first]
	a.consumeQuestionResults([]string{old.ResultID})
	if a.questionCompletionPending.Load() != 0 {
		t.Fatalf("completion gate after consuming timeout = %d, want 0", a.questionCompletionPending.Load())
	}
	second := createTestQuestions(t, a, questionItems("Choice again"), false).Result.QuestionIDs[0]
	old = a.questions.records[first]
	if old.Dependency != QuestionDependencyTimedOut || old.ReplacedBy != "" || old.Outcome != tools.QuestionOutcomeNoResponse {
		t.Fatalf("re-asked question = %+v, want timed_out history preserved", old)
	}
	if got := a.questions.records[second]; got.Dependency != QuestionDependencyPending || got.Outcome != "" {
		t.Fatalf("re-ask = %+v, want pending", got)
	}
	if got := a.pendingRequiredQuestionIDs(); len(got) != 1 || got[0] != second {
		t.Fatalf("pending required after re-ask = %v, want [%s]", got, second)
	}
	if a.questionCompletionPending.Load() == 0 {
		t.Fatal("re-asked required question bypassed the completion gate")
	}
	if r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpComplete, OperationID: "complete-before-reask-answer"}}); r.Accepted {
		t.Fatal("complete_task accepted the re-asked question before its answer")
	}
	answer := applyTestQuestion(t, a, QuestionOperation{Operation: QuestionOpAnswer, OperationID: "answer-reask", QuestionID: second, Answers: []string{"yes"}}, now.Add(time.Minute))
	if !answer.Accepted {
		t.Fatalf("answer re-ask = %+v", answer)
	}
	if len(a.pendingRequiredQuestionIDs()) != 0 {
		t.Fatalf("pending required after answer = %v", a.pendingRequiredQuestionIDs())
	}
	resultIDs := []string{}
	for _, fact := range a.questions.transactions {
		if fact.Result != nil && fact.Result.QuestionID == second {
			resultIDs = append(resultIDs, fact.Result.ResultID)
		}
	}
	a.consumeQuestionResults(resultIDs)
	if r := runQuestionCommand(t, a, &questionCommand{operation: QuestionOperation{Operation: questionOpComplete, OperationID: "complete-after-reask-answer"}}); !r.Accepted {
		t.Fatalf("complete_task after re-ask answer = %+v", r)
	}
}

func TestQuestionRequiredLateRevisionWakesIdleAgentAfterTaskCompleted(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	args, _ := json.Marshal(tools.QuestionArgs{Questions: questionItems("Choice"), Wait: new(false)})
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{
		{resp: &message.Response{ToolCalls: []message.ToolCall{{ID: "question-1", Name: tools.NameQuestion, Args: args}}, StopReason: "tool_calls"}},
		{resp: &message.Response{Content: "Independent work finished", StopReason: "stop"}},
		{resp: &message.Response{Content: "Required decision timed out", StopReason: "stop"}},
		{resp: &message.Response{Content: "Late decision applied", StopReason: "stop"}},
	}}
	cfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions, Models: map[string]config.ModelConfig{"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}}}}, []string{"test-key"})
	a.swapLLMClientWithRef(llm.NewClient(cfg, provider, "test-model", 4096, ""), "test-model", 128000, "sample/test-model")
	a.tools.Register(tools.NewQuestionTool(a.ExecuteQuestion))
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := a.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("agent did not exit after shutdown")
		}
	}()
	a.SendUserMessage("Do independent work and request one decision")
	deadline := time.After(10 * time.Second)
	id := ""
	version := uint64(0)
	bindingID := ""
	parked := 0
	independent := false
	timedOutReply := false
	revised := false
	finished := false
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !finished {
		select {
		case <-poll.C:
			// Revise only after the timeout reply let the task close its
			// question scope, which is the state a late dialog answer meets.
			if timedOutReply && !revised && questionScopeCompleted(a) {
				revised = true
				receipt, err := a.ApplyQuestionOperation(ctx, QuestionOperation{Operation: QuestionOpRevise, OperationID: "late-answer", QuestionID: id, Answers: []string{"yes"}})
				if err != nil || !receipt.Accepted {
					t.Fatalf("late revision: %+v %v", receipt, err)
				}
			}
		case event := <-a.Events():
			switch e := event.(type) {
			case QuestionStateEvent:
				if e.Question.Outcome == "" {
					id = e.Question.ID
					version = e.Question.Version
					bindingID = e.Question.BindingID
				}
			case AssistantMessageEvent:
				switch e.Text {
				case "Independent work finished":
					independent = true
				case "Required decision timed out":
					timedOutReply = true
				case "Late decision applied":
					finished = true
				}
			case AgentActivityEvent:
				if e.Type == ActivityWaitingInput {
					parked++
					if parked == 1 && independent && id != "" {
						receipt, err := a.ApplyQuestionOperation(ctx, QuestionOperation{Operation: QuestionOpPresented, OperationID: "presented", QuestionID: id, Version: version, BindingID: bindingID, SupportsInteraction: true})
						if err != nil || !receipt.Accepted {
							t.Fatalf("present: %+v %v", receipt, err)
						}
						a.sendEvent(Event{Type: EventQuestionCommand, Payload: &questionCommand{operation: QuestionOperation{Operation: questionOpExpire, OperationID: "expire", QuestionID: id, Version: receipt.Version}, received: time.Now().Add(tools.QuestionRequiredTimeout + time.Second), ctx: ctx}})
					}
				}
			}
		case <-deadline:
			t.Fatalf("late revision did not wake the idle agent: parked=%d independent=%v timedOutReply=%v revised=%v", parked, independent, timedOutReply, revised)
		}
	}
	requests, _ := provider.snapshot()
	if len(requests) != 4 {
		t.Fatalf("provider requests = %d, want 4", len(requests))
	}
	seen := false
	for _, m := range requests[3] {
		var fact QuestionFact
		if len(m.Question) > 0 && json.Unmarshal(m.Question, &fact) == nil && fact.Operation == QuestionOpRevise &&
			fact.Result != nil && fact.Result.QuestionID == id && fact.Result.Outcome == tools.QuestionOutcomeAnswered {
			seen = true
		}
	}
	if !seen {
		t.Fatal("woken request missed the late revision")
	}
}

func questionScopeCompleted(a *MainAgent) bool {
	for _, m := range a.ctxMgr.Snapshot() {
		var fact QuestionFact
		if len(m.Question) > 0 && json.Unmarshal(m.Question, &fact) == nil && fact.Operation == questionOpComplete && fact.ClosedScopeID != "" {
			return true
		}
	}
	return false
}
