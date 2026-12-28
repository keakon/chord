package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

type streamingTodoStore struct {
	items []tools.TodoItem
}

func (s *streamingTodoStore) UpdateTodos(todos []tools.TodoItem) error {
	s.items = append([]tools.TodoItem(nil), todos...)
	return nil
}

func (s *streamingTodoStore) GetTodos() []tools.TodoItem {
	return append([]tools.TodoItem(nil), s.items...)
}

func TestSpeculativeExecutionJournalsStartedBeforeMutation(t *testing.T) {
	// The crash-recovery contract classifies orphan calls with no started
	// journal record as not_started ("safe to retry"). A speculative file
	// mutation hits disk before promote, so it must journal started exactly
	// like the normal execute() path.
	projectRoot := t.TempDir()
	targetPath := filepath.Join(projectRoot, "target.txt")
	registry := tools.NewRegistry()
	registry.Register(tools.WriteTool{BaseDir: projectRoot})
	var recs []recovery.ToolActivityRecord
	pipeline := toolExecutionPipeline{
		registry:    registry,
		toolBaseDir: projectRoot,
		appendToolActivity: func(rec recovery.ToolActivityRecord) error {
			recs = append(recs, rec)
			return nil
		},
	}

	call := message.ToolCall{ID: "write-1", Name: tools.NameWrite, Args: json.RawMessage(`{"path":"` + targetPath + `","content":"data","extra":1}`)}
	execResult, err := pipeline.executeSpeculative(t.Context(), call)
	if err != nil {
		t.Fatalf("executeSpeculative: %v", err)
	}
	if len(recs) != 1 || recs[0].CallID != "write-1" || recs[0].State != recovery.ToolActivityStateStarted {
		t.Fatalf("journal records = %#v, want one started record for write-1", recs)
	}
	if !strings.Contains(execResult.Result, "args.extra") {
		t.Fatalf("result = %q, want ignored-args note on speculative execution", execResult.Result)
	}
}

func TestSpeculativeExecutionAbortsMutationWhenJournalAppendFails(t *testing.T) {
	projectRoot := t.TempDir()
	targetPath := filepath.Join(projectRoot, "target.txt")
	registry := tools.NewRegistry()
	registry.Register(tools.WriteTool{BaseDir: projectRoot})
	pipeline := toolExecutionPipeline{
		registry:    registry,
		toolBaseDir: projectRoot,
		appendToolActivity: func(recovery.ToolActivityRecord) error {
			return errors.New("journal closed")
		},
	}

	call := message.ToolCall{ID: "write-1", Name: tools.NameWrite, Args: json.RawMessage(`{"path":"` + targetPath + `","content":"data"}`)}
	_, err := pipeline.executeSpeculative(t.Context(), call)
	if err == nil || !strings.Contains(err.Error(), "failed to record started state") {
		t.Fatalf("err = %v, want started-journal failure", err)
	}
	if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
		t.Fatalf("file exists after aborted speculative write (statErr=%v)", statErr)
	}
}

func TestSpeculativeExecutionHiddenSiblingStillExecutesWithNudge(t *testing.T) {
	projectRoot := t.TempDir()
	targetPath := filepath.Join(projectRoot, "target.txt")
	if err := os.WriteFile(targetPath, []byte("old line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	registry.Register(tools.ApplyPatchTool{BaseDir: projectRoot})
	registry.Register(tools.EditTool{BaseDir: projectRoot})
	pipeline := toolExecutionPipeline{
		registry:    registry,
		toolBaseDir: projectRoot,
		visibleToolNames: func() map[string]struct{} {
			return map[string]struct{}{tools.NameEdit: {}}
		},
	}

	call := message.ToolCall{ID: "patch-1", Name: tools.NameApplyPatch, Args: json.RawMessage(`{"patch":"*** Begin Patch\n*** Update File: ` + targetPath + `\n@@\n-old line\n+new line\n*** End Patch"}`)}
	execResult, err := pipeline.executeSpeculative(t.Context(), call)
	if err != nil {
		t.Fatalf("executeSpeculative hidden patch: %v", err)
	}
	got, readErr := os.ReadFile(targetPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "new line\n" {
		t.Fatalf("file after speculative hidden patch = %q; want new line", got)
	}
	if !strings.Contains(execResult.Result, `"apply_patch" is hidden`) {
		t.Fatalf("result = %q; want redirect nudge", execResult.Result)
	}
}

func TestStreamingToolExecutorPromotesCompletedResult(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	exec := NewStreamingToolExecutor(7, ctx, nil, func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
		calls.Add(1)
		return ToolExecutionResult{EffectiveArgsJSON: `{"path":"README.md"}`, Result: "ok"}, nil
	})
	call := message.ToolCall{ID: "call-1", Name: "read", Args: json.RawMessage(`{"path":"README.md"}`)}
	if !exec.Start(call) {
		t.Fatal("Start returned false")
	}
	payload, ok, drift := exec.Promote(call)
	if drift {
		t.Fatal("Promote reported drift")
	}
	if !ok || payload == nil {
		t.Fatal("Promote did not return cached payload")
	}
	if calls.Load() != 1 {
		t.Fatalf("execute calls = %d, want 1", calls.Load())
	}
	if payload.Result != "ok" || payload.TurnID != 7 {
		t.Fatalf("payload = %#v", payload)
	}
}

func TestStreamingToolExecutorPromotesSanitizedArguments(t *testing.T) {
	exec := NewStreamingToolExecutor(7, t.Context(), nil, func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
		return ToolExecutionResult{
			EffectiveArgsJSON: `{"path":"README.md"}`,
			Audit: &message.ToolArgsAudit{
				OriginalArgsJSON:  `{"path":"README.md","format":"json"}`,
				EffectiveArgsJSON: `{"path":"README.md"}`,
				IgnoredArgs: []message.IgnoredToolArg{{
					Path:      "args.format",
					ValueJSON: `"json"`,
					Reason:    message.IgnoredToolArgReasonUnrecognized,
				}},
			},
			Result: "ok",
		}, nil
	})
	call := message.ToolCall{ID: "call-sanitized", Name: tools.NameRead, Args: json.RawMessage(`{"path":"README.md","format":"json"}`)}
	if !exec.Start(call) {
		t.Fatal("Start returned false")
	}
	payload, ok, drift := exec.Promote(call)
	if drift || !ok || payload == nil {
		t.Fatalf("Promote = payload:%#v ok:%t drift:%t", payload, ok, drift)
	}
	if payload.ArgsJSON != `{"path":"README.md"}` {
		t.Fatalf("ArgsJSON = %q, want sanitized arguments", payload.ArgsJSON)
	}
	if payload.Audit == nil || len(payload.Audit.IgnoredArgs) != 1 {
		t.Fatalf("Audit = %#v, want ignored argument metadata", payload.Audit)
	}
}

func TestStreamingToolExecutorArgsDriftInvalidates(t *testing.T) {
	ctx := t.Context()
	exec := NewStreamingToolExecutor(7, ctx, nil, func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
		return ToolExecutionResult{EffectiveArgsJSON: `{"path":"a"}`, Result: "a"}, nil
	})
	if !exec.Start(message.ToolCall{ID: "call-1", Name: "read", Args: json.RawMessage(`{"path":"a"}`)}) {
		t.Fatal("Start returned false")
	}
	payload, ok, drift := exec.Promote(message.ToolCall{ID: "call-1", Name: "read", Args: json.RawMessage(`{"path":"b"}`)})
	if !drift {
		t.Fatal("Promote did not report drift")
	}
	if ok || payload != nil {
		t.Fatalf("payload=%#v ok=%v, want no cached result", payload, ok)
	}
}

func TestSpeculativeConflictKeysNormalizesToolName(t *testing.T) {
	expectedPath, err := filepath.Abs("demo.txt")
	if err != nil {
		t.Fatal(err)
	}
	keys := speculativeConflictKeys(message.ToolCall{
		Name: " write ",
		Args: json.RawMessage(`{"path":"demo.txt","content":"x"}`),
	}, "")
	if len(keys) != 1 || keys[0] != "file:"+expectedPath {
		t.Fatalf("speculativeConflictKeys() = %v, want [file:%s]", keys, expectedPath)
	}
}

func TestStreamingToolExecutorArgsDriftWaitsForCompletedRollback(t *testing.T) {
	ctx := t.Context()
	completed := make(chan struct{})
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	exec := NewStreamingToolExecutor(7, ctx, func(AgentEvent) {}, func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
		return ToolExecutionResult{
			EffectiveArgsJSON: `{"path":"a"}`,
			Result:            "a",
			speculativeHooks: &speculativeToolHooks{rollback: func() error {
				close(rollbackStarted)
				<-releaseRollback
				return nil
			}},
		}, nil
	})
	exec.SetTraceCallbacks(nil, func(_, _ string, _ time.Time) { close(completed) }, nil)
	if !exec.Start(message.ToolCall{ID: "call-1", Name: tools.NameApplyPatch, Args: json.RawMessage(`{"patch":"*** Begin Patch\n*** Update File: demo.txt\n@@\n-before\n+after\n*** End Patch"}`)}) {
		t.Fatal("Start returned false")
	}
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("speculative execution did not complete")
	}

	promoteReturned := make(chan struct{})
	var payload *ToolResultPayload
	var ok, drift bool
	go func() {
		payload, ok, drift = exec.Promote(message.ToolCall{ID: "call-1", Name: tools.NameApplyPatch, Args: json.RawMessage(`{"patch":"*** Begin Patch\n*** Update File: demo.txt\n@@\n-before\n+final\n*** End Patch"}`)})
		close(promoteReturned)
	}()

	select {
	case <-rollbackStarted:
	case <-time.After(time.Second):
		t.Fatal("rollback did not start")
	}
	select {
	case <-promoteReturned:
		t.Fatal("Promote returned before completed speculative rollback finished")
	default:
	}
	close(releaseRollback)
	select {
	case <-promoteReturned:
	case <-time.After(time.Second):
		t.Fatal("Promote did not return after rollback finished")
	}
	if !drift {
		t.Fatal("Promote did not report drift")
	}
	if ok || payload != nil {
		t.Fatalf("payload=%#v ok=%v, want no cached result", payload, ok)
	}
}

func TestStreamingToolExecutorDiscardSuppressesVisibleResult(t *testing.T) {
	ctx := t.Context()
	release := make(chan struct{})
	events := make(chan AgentEvent, 4)
	exec := NewStreamingToolExecutor(7, ctx, func(evt AgentEvent) { events <- evt }, func(context.Context, message.ToolCall) (ToolExecutionResult, error) {
		<-release
		return ToolExecutionResult{EffectiveArgsJSON: `{"path":"README.md"}`, Result: "ok"}, nil
	})
	call := message.ToolCall{ID: "call-1", Name: "read", Args: json.RawMessage(`{"path":"README.md"}`)}
	if !exec.Start(call) {
		t.Fatal("Start returned false")
	}
	discarded := exec.DiscardAll("filtered")
	if len(discarded) != 1 {
		t.Fatalf("discarded len = %d, want 1", len(discarded))
	}
	close(release)
	// Wait for the discarded background execution to finish instead of
	// guessing a fixed window: the entry stays tracked until runEntry
	// completes its rollback, so polling its removal observes completion.
	deadline := time.Now().Add(2 * time.Second)
	for {
		exec.mu.Lock()
		_, tracked := exec.entries[call.ID]
		exec.mu.Unlock()
		if !tracked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for discarded speculative execution to finish")
		}
		time.Sleep(time.Millisecond)
	}
	for {
		select {
		case evt := <-events:
			if _, ok := evt.(ToolResultEvent); ok {
				t.Fatalf("unexpected ToolResultEvent after discard: %#v", evt)
			}
		default:
			return
		}
	}
}

func TestStreamingTodoWritePromoteCommitsAfterPreview(t *testing.T) {
	store := &streamingTodoStore{}
	registry := tools.NewRegistry()
	registry.Register(tools.NewTodoWriteTool(store))
	pipeline := toolExecutionPipeline{registry: registry}
	call := message.ToolCall{ID: "todo-1", Name: tools.NameTodoWrite, Args: json.RawMessage(`{"todos":[{"id":"1","content":"Plan","status":"pending"}]}`)}
	exec := NewStreamingToolExecutor(7, t.Context(), nil, pipeline.executeSpeculative)

	if !exec.Start(call) {
		t.Fatal("Start returned false")
	}
	payload, ok, drift := exec.Promote(call)
	if drift {
		t.Fatal("Promote reported drift")
	}
	if !ok || payload == nil {
		t.Fatal("Promote did not return cached payload")
	}
	if len(store.GetTodos()) != 0 {
		t.Fatalf("speculative preview committed before promote hook: %+v", store.GetTodos())
	}
	if payload.Error != nil {
		t.Fatalf("payload error before commit: %v", payload.Error)
	}
	if payload.speculativeHooks == nil || payload.speculativeHooks.commit == nil {
		t.Fatal("missing TodoWrite commit hook")
	}
	if err := payload.speculativeHooks.commit(); err != nil {
		t.Fatal(err)
	}
	todos := store.GetTodos()
	if len(todos) != 1 || todos[0].Content != "Plan" {
		t.Fatalf("todos after commit = %+v", todos)
	}
}

type cancellingTodoStore struct {
	*MainAgent
	updates int
}

func (s *cancellingTodoStore) UpdateTodos(items []tools.TodoItem) error {
	s.updates++
	err := s.MainAgent.UpdateTodos(items)
	if s.updates == 1 {
		// A user cancel can reach eventCh after the update, before the loop
		// queues the promoted result. Later events cannot overtake that result.
		s.CancelCurrentTurn()
	}
	return err
}

func TestStreamingTodoWriteCancelDuringPromotion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.installRecoveryManager(recovery.NewRecoveryManager(a.sessionDir))
	a.started.Store(true)
	a.ruleset = nil
	store := &cancellingTodoStore{MainAgent: a}
	a.tools.Register(tools.NewTodoWriteTool(store))
	a.newTurn("")
	turn := a.turn
	call := message.ToolCall{ID: "todo", Name: tools.NameTodoWrite, Args: []byte(`{"todos":[{"id":"1","content":"Plan","status":"pending"}]}`)}
	if !turn.streamingToolExec.Start(call) {
		t.Fatal("preview did not start")
	}
	waitForStreamingToolDone(t, turn.streamingToolExec, call.ID)
	calls := []message.ToolCall{call}
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: calls})
	a.promoteStreamingToolBatch(turn, toolExecutionBatch{Calls: calls})
	for _, want := range []string{EventTurnCancelled, EventToolResult} {
		evt, ok := a.popQueuedEvent()
		if !ok || evt.Type != want {
			t.Fatalf("next event = %q, want %q", evt.Type, want)
		}
		a.dispatch(evt)
	}
	if results := toolMessagesForCall(t, a.ctxMgr.Snapshot(), call.ID); len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess {
		t.Fatalf("terminal results = %#v, want one success", results)
	}
	updates := 0
	for _, event := range drainAgentEvents(a.outputCh) {
		if _, ok := event.(TodosUpdatedEvent); ok {
			updates++
		}
	}
	journal, err := os.ReadFile(filepath.Join(a.sessionDir, recovery.ToolActivityFilename))
	if err != nil {
		t.Fatal(err)
	}
	if started := strings.Count(string(journal), "\n"); started != 1 || store.updates != 1 || updates != 1 {
		t.Fatalf("started records = %d, store writes = %d, update events = %d, want one each", started, store.updates, updates)
	}
}

func TestStreamingTodoWriteCancelBeforePromotion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.tools.Register(tools.NewTodoWriteTool(a))
	a.newTurn("")
	turn := a.turn
	call := message.ToolCall{ID: "todo", Name: tools.NameTodoWrite, Args: []byte(`{"todos":[{"id":"1","content":"Plan","status":"pending"}]}`)}
	if !turn.streamingToolExec.Start(call) {
		t.Fatal("preview did not start")
	}
	waitForStreamingToolDone(t, turn.streamingToolExec, call.ID)
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{call}})
	turn.recordPendingToolCall(PendingToolCall{CallID: call.ID, Name: call.Name, ArgsJSON: string(call.Args)})
	if len(a.GetTodos()) != 0 || !a.CancelCurrentTurn() {
		t.Fatal("expected an uncommitted preview in an active turn")
	}
	evt, ok := a.popQueuedEvent()
	if !ok || evt.Type != EventTurnCancelled {
		t.Fatalf("next event = %q, want cancellation", evt.Type)
	}
	a.dispatch(evt)
	if items := a.GetTodos(); len(items) != 1 || items[0].Content != "Plan" {
		t.Fatalf("drained preview did not commit: %#v", items)
	}
	if results := toolMessagesForCall(t, a.ctxMgr.Snapshot(), call.ID); len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess {
		t.Fatalf("terminal results = %#v, want one success", results)
	}
}

func TestStreamingTodoWriteCommitFailureIsFinal(t *testing.T) {
	a := &MainAgent{}
	call := message.ToolCall{ID: "todo", Name: tools.NameTodoWrite}
	failure := errors.New("store unavailable")
	attempts := 0
	hooks := &speculativeToolHooks{commit: func() error {
		attempts++
		return failure
	}}
	for range 2 {
		payload := &ToolResultPayload{speculativeHooks: hooks}
		if err := a.commitPromotedToolSideEffects(call, payload); !errors.Is(err, failure) {
			t.Fatalf("commit error = %v, want %v", err, failure)
		}
	}
	if attempts != 1 {
		t.Fatalf("commit attempts = %d, want 1", attempts)
	}
}

func TestStreamingTodoWriteArgsDriftDoesNotCommitPreview(t *testing.T) {
	store := &streamingTodoStore{}
	registry := tools.NewRegistry()
	registry.Register(tools.NewTodoWriteTool(store))
	pipeline := toolExecutionPipeline{registry: registry}
	exec := NewStreamingToolExecutor(7, t.Context(), nil, pipeline.executeSpeculative)
	started := message.ToolCall{ID: "todo-1", Name: tools.NameTodoWrite, Args: json.RawMessage(`{"todos":[{"id":"1","content":"Old","status":"pending"}]}`)}
	finalized := message.ToolCall{ID: "todo-1", Name: tools.NameTodoWrite, Args: json.RawMessage(`{"todos":[{"id":"1","content":"New","status":"pending"}]}`)}

	if !exec.Start(started) {
		t.Fatal("Start returned false")
	}
	payload, ok, drift := exec.Promote(finalized)
	if !drift {
		t.Fatal("Promote did not report drift")
	}
	if ok || payload != nil {
		t.Fatalf("payload=%#v ok=%v, want no cached result", payload, ok)
	}
	if len(store.GetTodos()) != 0 {
		t.Fatalf("drifted speculative TodoWrite should not commit, got %+v", store.GetTodos())
	}
}

func TestStreamingTodoWriteDiscardDoesNotCommitPreview(t *testing.T) {
	store := &streamingTodoStore{}
	registry := tools.NewRegistry()
	registry.Register(tools.NewTodoWriteTool(store))
	pipeline := toolExecutionPipeline{registry: registry}
	exec := NewStreamingToolExecutor(7, t.Context(), nil, pipeline.executeSpeculative)
	call := message.ToolCall{ID: "todo-1", Name: tools.NameTodoWrite, Args: json.RawMessage(`{"todos":[{"id":"1","content":"Plan","status":"pending"}]}`)}

	if !exec.Start(call) {
		t.Fatal("Start returned false")
	}
	exec.DiscardAll("rollback")
	if len(store.GetTodos()) != 0 {
		t.Fatalf("discarded speculative TodoWrite should not commit, got %+v", store.GetTodos())
	}
}
