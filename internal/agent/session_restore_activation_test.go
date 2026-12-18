package agent

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/thinkingtranslate"
	"github.com/keakon/chord/internal/tools"
)

func TestGetContextStatsIncludesCacheWriteTokens(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("test/test-model")
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 1, CacheWriteTokens: 62156})
	a.setUsageObservationModelRef("test/test-model")

	current, limit := a.GetContextStats()
	if current != 62157 {
		t.Fatalf("GetContextStats current = %d, want input + cache write tokens 62157", current)
	}
	if limit <= 0 {
		t.Fatalf("GetContextStats limit = %d, want configured limit", limit)
	}
}

func TestActivateLoadedSessionUsesLoadedStateWithoutRecomputingMerge(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	loaded := &loadedSessionState{
		SessionPath:    "/tmp/session-123",
		Messages:       []message.Message{{Role: "user", Content: "hi"}},
		TodoItems:      []tools.TodoItem{{ID: "todo-1", Status: "pending", Content: "from loaded"}},
		UsageStats:     analytics.SessionStats{InputTokens: 7, OutputTokens: 3, LLMCalls: 2},
		ContextUsage:   message.TokenUsage{InputTokens: 7, OutputTokens: 3},
		ContextReading: 29,
		ActiveRole:     "reviewer",
	}

	result := a.activateLoadedSession(loaded)
	if result.SessionPath != loaded.SessionPath || result.MessageCount != 1 || result.TodoCount != 1 {
		t.Fatalf("activateLoadedSession result = %+v, want loaded counts/path", result)
	}
	if got := a.GetTodos(); len(got) != 1 || got[0].Content != "from loaded" {
		t.Fatalf("GetTodos() = %+v, want loaded todos copied verbatim", got)
	}
	stats := a.GetUsageStats()
	if stats.LLMCalls != 2 || stats.InputTokens != 7 || stats.OutputTokens != 3 {
		t.Fatalf("GetUsageStats() = %+v, want loaded usage stats", stats)
	}
	current, _ := a.GetContextStats()
	if current != 29 {
		t.Fatalf("GetContextStats current = %d, want loaded total context tokens 29", current)
	}
}

func TestActivateLoadedSessionReopensJobAdmissionAfterReturningToSession(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	resetJobRegistryForAgentTests(t)
	sessionA := a.SessionDir()
	sessionB := t.TempDir()

	if _, err := tools.StopAllJobsForSessionSwitch(sessionA); err != nil {
		t.Fatalf("retire session A: %v", err)
	}
	a.activateLoadedSession(&loadedSessionState{SessionPath: sessionB})
	a.activateLoadedSession(&loadedSessionState{SessionPath: sessionA})

	ctx := tools.WithSessionDir(context.Background(), sessionA)
	jobID, err := tools.ExecuteJobForTest(ctx, "sleep 60", "resumed session job", nil)
	if err != nil {
		t.Fatalf("start job after returning to session A: %v", err)
	}
	if _, err := tools.StopAllJobsForSessionSwitch(sessionA); err != nil {
		t.Fatalf("stop resumed session job: %v", err)
	}
	if jobID == "" {
		t.Fatal("ExecuteJobForTest returned an empty job ID")
	}
}

func TestActivateLoadedSessionSeedsJobCounterFromSuccessfulToolResult(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	resetJobRegistryForAgentTests(t)
	sessionDir := a.SessionDir()
	t.Cleanup(func() {
		_, _ = tools.StopAllJobsForSessionSwitch(sessionDir)
	})

	for _, msg := range []message.Message{
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{
			ID:   "job-output-call",
			Name: tools.NameJobOutput,
			Args: []byte(`{"job_id":"37"}`),
		}}},
		{Role: message.RoleTool, ToolCallID: "job-output-call", ToolStatus: message.ToolStatusSuccess},
	} {
		if err := a.recoveryManager().PersistMessage("main", msg); err != nil {
			t.Fatalf("PersistMessage: %v", err)
		}
	}
	loaded, err := a.loadSessionState(sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState: %v", err)
	}
	a.activateLoadedSession(loaded)

	ctx := tools.WithSessionDir(context.Background(), sessionDir)
	jobID, err := tools.ExecuteJobForTest(ctx, "sleep 60", "resumed session job", nil)
	if err != nil {
		t.Fatalf("start job after restore: %v", err)
	}
	if jobID != "38" {
		t.Fatalf("restored session job id = %q, want 38", jobID)
	}
}

func TestActivateLoadedSessionReportsFilteredTodoCount(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	loaded := &loadedSessionState{
		SessionPath: "/tmp/session-stale-todos",
		Messages: []message.Message{{Role: "user", IsCompactionSummary: true, Content: `[Context Summary]
## Todo State
- Active/relevant to latest request:
  - Latest Done rejected reason: new task
- Completed/background:
  - (none classified)
- Stale/superseded:
  - [in_progress] old: old task

## SubAgent State
- none`}},
		TodoItems: []tools.TodoItem{{ID: "old", Status: "in_progress", Content: "old task"}},
	}

	result := a.activateLoadedSession(loaded)
	if result.TodoCount != 0 {
		t.Fatalf("TodoCount = %d, want filtered restored count 0", result.TodoCount)
	}
	if got := a.GetTodos(); len(got) != 0 {
		t.Fatalf("GetTodos() = %+v, want stale todos dropped", got)
	}
}

func TestActivateLoadedSessionDoesNotReplayThinkingTranslationsAcrossSessions(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.globalConfig = &config.Config{ThinkingTranslation: &config.ThinkingTranslationConfig{TargetLanguage: "zh-Hans"}}
	loaded := &loadedSessionState{
		SessionPath: "/tmp/session-789",
		Messages: []message.Message{
			{Role: "user", Content: "请用中文"},
			{Role: "assistant", ThinkingBlocks: []message.ThinkingBlock{{Thinking: "Hello reasoning"}}, Content: "done"},
		},
	}

	_ = a.activateLoadedSession(loaded)

	for _, evt := range drainAgentEvents(a.Events()) {
		if _, ok := evt.(ThinkingTranslatedEvent); ok {
			t.Fatal("did not expect ThinkingTranslatedEvent replay during restore without cross-session cache")
		}
	}
}

func TestThinkingTranslationServiceUsesProjectConfigOverride(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.globalConfig = &config.Config{
		ThinkingTranslation: &config.ThinkingTranslationConfig{TargetLanguage: "ja", ModelPool: "global-pool"},
		ModelPools:          map[string][]string{"global-pool": {"openai/global"}},
	}
	a.projectConfig = &config.Config{
		ThinkingTranslation: &config.ThinkingTranslationConfig{TargetLanguage: "zh-Hans", ModelPool: "project-pool"},
		ModelPools:          map[string][]string{"project-pool": {"openai/project"}},
	}
	a.modelSwitchFactory = func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		return newAuxModelPoolTestClient("openai", strings.TrimPrefix(providerModel, "openai/")), providerModel, 8192, nil
	}

	cfg := config.EffectiveThinkingTranslation(a.globalConfig, a.projectConfig)
	if cfg == nil {
		t.Fatal("EffectiveThinkingTranslation() = nil, want project override")
	}
	if cfg.TargetLanguage != "zh-Hans" || cfg.ModelPool != "project-pool" {
		t.Fatalf("EffectiveThinkingTranslation() = %+v, want project override", cfg)
	}
	if svc := a.thinkingTranslationService(); svc == nil {
		t.Fatal("thinkingTranslationService() = nil, want initialized service")
	} else {
		if svc.TargetLang != "zh-Hans" {
			t.Fatalf("svc.TargetLang = %q, want %q", svc.TargetLang, "zh-Hans")
		}
		if svc.ModelPool != "project-pool" {
			t.Fatalf("svc.ModelPool = %q, want %q", svc.ModelPool, "project-pool")
		}
	}
}

func TestNewAuxModelPoolClientFallsBackAcrossRefs(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	calls := make([]string, 0, 2)
	a.modelSwitchFactory = func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		calls = append(calls, providerModel)
		switch providerModel {
		case "bad/ref":
			return nil, "", 0, fmt.Errorf("boom")
		case "good/ref":
			return newAuxModelPoolTestClient("good", "ref"), providerModel, 8192, nil
		default:
			return nil, "", 0, fmt.Errorf("unexpected ref %q", providerModel)
		}
	}

	client, err := a.newAuxModelPoolClient([]string{"bad/ref", "good/ref"}, 0, 2048, 0)
	if err != nil {
		t.Fatalf("newAuxModelPoolClient() error = %v, want nil", err)
	}
	if client == nil {
		t.Fatal("newAuxModelPoolClient() returned nil client")
	}
	if !reflect.DeepEqual(calls, []string{"bad/ref", "good/ref"}) {
		t.Fatalf("modelSwitchFactory calls = %v, want ordered fallback", calls)
	}
	if got := client.OutputTokenMax(); got != 2048 {
		t.Fatalf("client.OutputTokenMax() = %d, want 2048", got)
	}
}

func TestNewAuxModelPoolClientReportsAllErrorsWhenAllRefsFail(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.modelSwitchFactory = func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		return nil, "", 0, fmt.Errorf("failed %s", providerModel)
	}

	_, err := a.newAuxModelPoolClient([]string{"first/ref", "second/ref"}, 0, 0, 0)
	if err == nil {
		t.Fatal("newAuxModelPoolClient() error = nil, want aggregated construction errors")
	}
	if got := err.Error(); !strings.Contains(got, "first/ref: failed first/ref") || !strings.Contains(got, "second/ref: failed second/ref") {
		t.Fatalf("newAuxModelPoolClient() error = %q, want both refs and reasons", got)
	}
}

func TestActivateLoadedSessionKeepsRepairedEmptyHistoryCleared(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	loaded := &loadedSessionState{
		SessionPath:    "/tmp/session-456",
		Messages:       []message.Message{{Role: "tool", ToolCallID: "ghost", Content: "orphan"}},
		ContextReading: 29,
	}

	result := a.activateLoadedSession(loaded)
	if result.MessageCount != 0 {
		t.Fatalf("activateLoadedSession result.MessageCount = %d, want 0 after orphan repair", result.MessageCount)
	}
	if got := len(a.GetMessages()); got != 0 {
		t.Fatalf("len(GetMessages()) = %d, want 0 after orphan repair", got)
	}
	current, _ := a.GetContextStats()
	if current != 0 {
		t.Fatalf("GetContextStats current = %d, want 0 after orphan repair", current)
	}
	if got := a.ctxMgr.LastTotalContextTokens(); got != 0 {
		t.Fatalf("LastTotalContextTokens() = %d, want 0 after orphan repair", got)
	}
}

func TestThinkingTranslationIgnoresCanceledTurnContext(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	svc, err := thinkingtranslate.NewService()
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.TargetLang = "zh-Hans"
	svc.ModelPool = "translation"
	var calls atomic.Int32
	svc.SetTranslator(agentTestChunkTranslator{translate: func(ctx context.Context, targetLang, chunk string) (string, error) {
		if targetLang != "zh-Hans" {
			t.Fatalf("targetLang = %q, want zh-Hans", targetLang)
		}
		calls.Add(1)
		return "翻译:" + chunk, nil
	}})
	a.thinkingTranslateSvc = svc

	turnCtx, cancel := context.WithCancel(context.Background())
	cancel()
	a.turn = &Turn{Ctx: turnCtx, Cancel: cancel}
	a.ctxMgr.Append(message.Message{Role: "user", Content: "请用中文回复。"})
	a.ctxMgr.Append(message.Message{
		Role: "assistant",
		ThinkingBlocks: []message.ThinkingBlock{
			{Thinking: "First thinking block."},
			{Thinking: "Second thinking block."},
		},
	})

	a.maybeTranslateLatestThinkingAfterIdle(1)
	a.outputWg.Wait()

	if calls.Load() != 2 {
		t.Fatalf("translator calls = %d, want 2", calls.Load())
	}
	gotEvents := 0
	for _, evt := range drainAgentEvents(a.Events()) {
		if translated, ok := evt.(ThinkingTranslatedEvent); ok {
			gotEvents++
			if translated.TargetLang != "zh-Hans" {
				t.Fatalf("translated.TargetLang = %q, want zh-Hans", translated.TargetLang)
			}
		}
	}
	if gotEvents != 2 {
		t.Fatalf("ThinkingTranslatedEvent count = %d, want 2", gotEvents)
	}
}

type agentTestChunkTranslator struct {
	translate func(ctx context.Context, targetLang, chunk string) (string, error)
}

func (s agentTestChunkTranslator) TranslateChunk(ctx context.Context, targetLang, chunk string) (string, error) {
	return s.translate(ctx, targetLang, chunk)
}

// Persist and reload the display reading through the real snapshot path. The
// restored manager must never promote any saved reading to trigger authority.
func TestSessionSnapshotRestoresContextReadingWithoutPressure(t *testing.T) {
	t.Parallel()
	for _, kind := range []ctxmgr.ContextUsageState{ctxmgr.ContextUsageObserved, ctxmgr.ContextUsageEstimated, ctxmgr.ContextUsageStale, ctxmgr.ContextUsageRestored, ctxmgr.ContextUsageUnknown} {
		t.Run(string(kind), func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.ctxMgr.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: "sample"}})
			a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 900000})
			switch kind {
			case ctxmgr.ContextUsageEstimated:
				a.ctxMgr.NoteMissingUsage()
			case ctxmgr.ContextUsageStale:
				a.ctxMgr.InvalidateSizeObservation()
			case ctxmgr.ContextUsageRestored:
				a.ctxMgr.RestoreContextReading(900000)
			case ctxmgr.ContextUsageUnknown:
				a.ctxMgr.ClearLastTokenUsage()
			}
			want := a.ctxMgr.EffectiveContextTokens()
			if kind != ctxmgr.ContextUsageUnknown && want == 0 {
				t.Fatal("expected nonzero source reading")
			}
			dir := t.TempDir()
			rm := recovery.NewRecoveryManager(dir)
			defer rm.Close()
			if err := rm.SaveSnapshot(a.buildRecoverySnapshot()); err != nil {
				t.Fatal(err)
			}
			loaded := &loadedSessionState{SessionPath: dir, Messages: a.ctxMgr.Snapshot()}
			a.applySessionSnapshot(loaded, dir, rm, nil)
			a.activateLoadedSession(loaded)
			a.applyModelCompactionConfig()
			if got, _ := a.GetContextStats(); got != want {
				t.Fatalf("reading=%d want=%d", got, want)
			}
			state := ctxmgr.ContextUsageRestored
			if want == 0 {
				state = ctxmgr.ContextUsageUnknown
			}
			if got := a.GetContextUsageState(); got != state {
				t.Fatalf("state=%v want=%v", got, state)
			}
			if d := a.ctxMgr.AutoCompactDecision(); d.ShouldCompact || d.EffectiveInputTokens != 0 {
				t.Fatalf("restored trigger=%+v", d)
			}
			a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 100})
			a.setUsageObservationModelRef(a.runningModelRef)
			if a.GetContextUsageState() != ctxmgr.ContextUsageObserved {
				t.Fatal("new response did not replace stale state")
			}
			if a.ctxMgr.AutoCompactDecision().ShouldCompact {
				t.Fatal("restored display reading was used to estimate missing usage")
			}
		})
	}
}
