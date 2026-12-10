package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestQuestionAsyncFlowContinuesThenParksWithoutPolling(t *testing.T) {
	t.Parallel()
	testQuestionAsyncAnswer(t, false)
}

func TestQuestionAsyncAnswerDuringRequestResumesBeforeCompletion(t *testing.T) {
	t.Parallel()
	testQuestionAsyncAnswer(t, true)
}

func testQuestionAsyncAnswer(t *testing.T, inFlight bool) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	// The asynchronous question is created without a wait, so on_wait_question
	// has to come from the later park rather than from question creation.
	var hooks *synchronizedTaskHookRecorder
	if !inFlight {
		hooks = &synchronizedTaskHookRecorder{}
		a.hookEngine = hooks
	}
	args, _ := json.Marshal(tools.QuestionArgs{Questions: questionItems("Choice"), Wait: new(false)})
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{
		{resp: &message.Response{ToolCalls: []message.ToolCall{{ID: "question-1", Name: tools.NameQuestion, Args: args}}, StopReason: "tool_calls"}},
		{resp: &message.Response{Content: "Independent work finished", StopReason: "stop"}, holdAfterStreams: inFlight},
		{resp: &message.Response{Content: "Decision applied", StopReason: "stop"}},
	}}
	if inFlight {
		provider.streamedCh = make(chan struct{})
		provider.releaseCh = make(chan struct{})
	}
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
		<-runDone
	}()
	a.SendUserMessage("Do independent work and request one decision")
	deadline := time.After(10 * time.Second)
	id := ""
	parked := false
	independent := false
	started := false
	streamed := provider.streamedCh
	for id == "" || (inFlight && !started) || (!inFlight && (!parked || !independent)) {
		select {
		case <-streamed:
			started = true
			streamed = nil
		case event := <-a.Events():
			switch e := event.(type) {
			case QuestionStateEvent:
				if e.Question.Outcome == "" {
					id = e.Question.ID
				}
			case AssistantMessageEvent:
				if e.Text == "Independent work finished" {
					independent = true
				}
			case AgentActivityEvent:
				if e.Type == ActivityWaitingInput {
					parked = true
				}
			}
		case <-deadline:
			t.Fatal("independent work did not finish before waiting")
		}
	}
	requests, _ := provider.snapshot()
	if len(requests) != 2 {
		t.Fatalf("requests before answer=%d, want 2", len(requests))
	}
	if !inFlight {
		waits := hooks.snapshot(hook.OnWaitQuestion)
		if len(waits) != 1 {
			t.Fatalf("on_wait_question envelopes after park=%d, want 1", len(waits))
		}
		env := waits[0]
		if env.AgentID != a.instanceID || env.AgentKind != "main" {
			t.Fatalf("park envelope emitter = (%q, %q), want the main agent (%q, main)", env.AgentID, env.AgentKind, a.instanceID)
		}
		if turnID := a.lastIdleTurnID.Load(); env.TurnID == 0 || env.TurnID != turnID {
			t.Fatalf("park envelope turn_id=%d, want the asking turn %d", env.TurnID, turnID)
		}
		data, ok := env.Data.(map[string]any)
		if !ok {
			t.Fatalf("park envelope data = %T, want map[string]any", env.Data)
		}
		if data[hook.DataKeyToolName] != tools.NameQuestion || data["agent_id"] != identity.MainAgentID || data["task_id"] != identity.MainAgentID {
			t.Fatalf("park payload identity = %#v, want tool %q for the main task", data, tools.NameQuestion)
		}
		questions, ok := data["questions"].([]map[string]any)
		if !ok || len(questions) != 1 {
			t.Fatalf("park payload questions = %#v, want the one required question", data["questions"])
		}
		question := questions[0]
		if question["question_id"] != id || question["header"] != "Choice" || question["question"] != "Choose an option" || question["multiple"] != false {
			t.Fatalf("park payload question = %#v, want the created question", question)
		}
		options, _ := question["options"].([]string)
		if len(options) != 2 || options[0] != "Yes" || options[1] != "No" {
			t.Fatalf("park payload options = %#v, want the created options", question["options"])
		}
		if !a.parkForRequiredQuestions() {
			t.Fatal("repeat park did not report the required question")
		}
		if repeated := hooks.snapshot(hook.OnWaitQuestion); len(repeated) != 1 {
			t.Fatalf("on_wait_question envelopes after repeat park=%d, want 1", len(repeated))
		}
	}
	receipt, err := a.ApplyQuestionOperation(ctx, QuestionOperation{Operation: QuestionOpAnswer, OperationID: "answer-1", QuestionID: id, Answers: []string{"no"}})
	if err != nil || !receipt.Accepted {
		t.Fatalf("answer: %+v %v", receipt, err)
	}
	if inFlight {
		close(provider.releaseCh)
	}
	finished := false
	idle := false
	for !finished || (!inFlight && !idle) {
		select {
		case event := <-a.Events():
			switch e := event.(type) {
			case AssistantMessageEvent:
				if e.Text == "Decision applied" {
					finished = true
				}
			case AgentActivityEvent:
				if finished && e.AgentID == identity.MainAgentID && e.Type == ActivityIdle {
					idle = true
				}
			}
		case <-deadline:
			t.Fatal("answer did not resume task")
		}
	}
	if !inFlight {
		if a.parkForRequiredQuestions() {
			t.Fatal("parked again without a required question")
		}
		if remaining := hooks.snapshot(hook.OnWaitQuestion); len(remaining) != 1 {
			t.Fatalf("on_wait_question envelopes after the question was decided=%d, want 1", len(remaining))
		}
	}
	requests, _ = provider.snapshot()
	if len(requests) != 3 {
		t.Fatalf("requests after answer=%d, want 3", len(requests))
	}
	seen := false
	for _, m := range requests[2] {
		if len(m.Question) > 0 {
			var fact QuestionFact
			if json.Unmarshal(m.Question, &fact) == nil && fact.Result != nil && fact.Result.QuestionID == id {
				seen = true
			}
		}
	}
	if !seen {
		t.Fatal("resumed request missed durable answer")
	}
}
