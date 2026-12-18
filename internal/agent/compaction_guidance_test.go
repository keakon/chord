package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// guidancePromptProvider records the last user message of every summarize
// request so tests can assert what the compaction prompt actually contained.
type guidancePromptProvider struct {
	calls    int
	prompts  []string
	response *message.Response
	received chan struct{}
}

func newGuidancePromptProvider(response *message.Response) *guidancePromptProvider {
	return &guidancePromptProvider{response: response, received: make(chan struct{}, 1)}
}

func (p *guidancePromptProvider) CompleteStream(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	messages []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	p.calls++
	if len(messages) > 0 {
		p.prompts = append(p.prompts, messages[len(messages)-1].Content)
	}
	select {
	case p.received <- struct{}{}:
	default:
	}
	return p.response, nil
}

func (p *guidancePromptProvider) InvalidateRouting(string) {}

func guidanceCompactionStubAgent(t *testing.T) (*MainAgent, *guidancePromptProvider) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("sample/compact-model")
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: "stub",
		Models: map[string]config.ModelConfig{
			"compact-model": {
				Limit: config.ModelLimit{Context: 16384, Output: 2048},
			},
		},
	}, []string{"test-key"})
	provider := newGuidancePromptProvider(&message.Response{Content: validCompactionSummaryForTest("history-1.md")})
	a.llmClient = llm.NewClient(providerCfg, provider, "compact-model", 2048, "")
	for i := range 6 {
		a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: fmt.Sprintf("work item %d: adjusted the retry budget", i)})
		a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, Content: fmt.Sprintf("reviewed item %d", i)})
	}
	return a, provider
}

func waitGuidancePrompt(t *testing.T, provider *guidancePromptProvider) string {
	t.Helper()
	select {
	case <-provider.received:
	case <-time.After(30 * time.Second):
		t.Fatal("the compaction summarizer never received a prompt")
	}
	if len(provider.prompts) == 0 {
		t.Fatal("summarizer request carried no messages")
	}
	return provider.prompts[0]
}

func TestHandleCompactCommandGuidanceDispatchStates(t *testing.T) {
	t.Parallel()

	t.Run("bare schedules", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.handleCompactCommand("")
		if !a.IsCompactionRunning() {
			t.Fatal("bare /compact must start the summarize worker")
		}
		for _, event := range drainAgentEvents(a.outputCh) {
			if _, ok := event.(ErrorEvent); ok {
				t.Fatalf("bare /compact emitted an unexpected error: %#v", event)
			}
		}
	})

	t.Run("whitespace-only guidance schedules like bare", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.handleCompactCommand("   ")
		if !a.IsCompactionRunning() {
			t.Fatal("whitespace-only guidance must be treated as no guidance and still start the worker")
		}
		for _, event := range drainAgentEvents(a.outputCh) {
			if _, ok := event.(ErrorEvent); ok {
				t.Fatalf("whitespace guidance emitted an unexpected error: %#v", event)
			}
		}
	})

	t.Run("overlong guidance rejected without scheduling", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.handleCompactCommand(strings.Repeat("a", maxCompactGuidanceRunes+1))
		if a.IsCompactionRunning() {
			t.Fatal("overlong guidance must not start a compaction")
		}
		var got *ErrorEvent
		for _, event := range drainAgentEvents(a.outputCh) {
			if err, ok := event.(ErrorEvent); ok {
				got = &err
			}
		}
		if got == nil {
			t.Fatal("overlong guidance must surface a validation error")
		}
		if !strings.Contains(got.Err.Error(), fmt.Sprint(maxCompactGuidanceRunes)) {
			t.Fatalf("validation error = %v, want the rune limit in the message", got.Err)
		}
	})

	t.Run("guided schedules", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.handleCompactCommand("emphasize the retry budget decision")
		if !a.IsCompactionRunning() {
			t.Fatal("guided /compact must start the summarize worker")
		}
	})
}

func TestCompactArgRoutingAndPredicate(t *testing.T) {
	t.Parallel()

	if !IsTUILocalOnlySlashCommand("/compact") {
		t.Fatal("bare /compact must stay a local-only slash command")
	}
	if !IsTUILocalOnlySlashCommand("/compact focus on the retry budget") {
		t.Fatal("/compact with guidance must route to the main agent like bare /compact")
	}
	if IsTUILocalOnlySlashCommand("/compactfoo") {
		t.Fatal("/compactfoo is not a /compact command")
	}

	a := manualIntentAgent(t)
	if !a.tryHandleSlashCommand("/compact keep the OAuth flow section") {
		t.Fatal("the idle dispatcher must consume /compact with guidance")
	}
	if !a.IsCompactionRunning() {
		t.Fatal("the routed /compact guidance must start the summarize worker")
	}
	if a.tryHandleSlashCommand("/compactfoo") {
		t.Fatal("/compactfoo must fall through as a normal message, not a /compact command")
	}
}

func TestHandleCompactCommandBusyOverlongGuidanceKeepsTurn(t *testing.T) {
	t.Parallel()
	a := manualIntentAgent(t)
	a.newTurn("")
	if !a.executeLocalOnlySlashCommand("/compact "+strings.Repeat("a", maxCompactGuidanceRunes+1), nil, true) {
		t.Fatal("executeLocalOnlySlashCommand must consume /compact even when the guidance is rejected")
	}
	if a.IsCompactionRunning() {
		t.Fatal("overlong guidance must not start a compaction")
	}
	if a.turn == nil {
		t.Fatal("a busy validation failure must not settle the active turn")
	}
	found := false
	for _, event := range drainAgentEvents(a.outputCh) {
		if _, ok := event.(ErrorEvent); ok {
			found = true
		}
	}
	if !found {
		t.Fatal("the busy validation failure must surface an error event")
	}
}

func TestCompactGuidanceReachesSummarizePrompt(t *testing.T) {
	t.Parallel()

	t.Run("guided prompt carries the focus guidance", func(t *testing.T) {
		t.Parallel()
		a, provider := guidanceCompactionStubAgent(t)
		a.handleCompactCommand("emphasize the retry budget decision")

		prompt := waitGuidancePrompt(t, provider)
		if provider.calls != 1 {
			t.Fatalf("summarizer calls = %d, want 1", provider.calls)
		}
		if !strings.Contains(prompt, "User focus guidance") || !strings.Contains(prompt, "emphasize the retry budget decision") {
			t.Fatalf("summarize prompt lost the user focus guidance:\n%s", prompt)
		}
	})

	t.Run("bare prompt has no guidance section", func(t *testing.T) {
		t.Parallel()
		a, provider := guidanceCompactionStubAgent(t)
		a.handleCompactCommand("")

		prompt := waitGuidancePrompt(t, provider)
		if strings.Contains(prompt, "User focus guidance") {
			t.Fatalf("bare /compact must not inject a focus guidance section:\n%s", prompt)
		}
	})

	t.Run("whitespace-only guidance behaves like bare", func(t *testing.T) {
		t.Parallel()
		a, provider := guidanceCompactionStubAgent(t)
		a.handleCompactCommand("   ")

		prompt := waitGuidancePrompt(t, provider)
		if strings.Contains(prompt, "User focus guidance") {
			t.Fatalf("whitespace-only guidance must not inject a focus guidance section:\n%s", prompt)
		}
	})
}

func TestManualIntentCarriesGuidance(t *testing.T) {
	t.Parallel()

	t.Run("notice text extends only with guidance", func(t *testing.T) {
		t.Parallel()
		if got := manualCompactionNoticeTextFor(""); got != manualCompactionNoticeText {
			t.Fatal("empty guidance must keep the notice text byte-identical")
		}
		guided := manualCompactionNoticeTextFor("focus on the retry budget")
		if !strings.Contains(guided, manualCompactionNoticeText) || !strings.Contains(guided, "focus on the retry budget") {
			t.Fatalf("guided notice must extend the bare text with the guidance:\n%s", guided)
		}
	})

	t.Run("gate stages the guidance", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.newTurn("")
		a.handleCompactCommand("focus on the retry budget")
		if !a.manualNoticeActive() {
			t.Fatal("premise: the guided busy /compact armed the intent")
		}
		a.handleManualCompactionIntentAtGate()
		if a.pendingCompactionManual == "" {
			t.Fatal("the gate must stage the manual imperative for the armed worker")
		}
		if !strings.Contains(a.pendingCompactionManual, "focus on the retry budget") {
			t.Fatalf("staged notice lost the guidance:\n%s", a.pendingCompactionManual)
		}
	})

	t.Run("re-armed intent keeps its original guidance", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.armManualCompactionIntent(1, "first guidance")
		a.armManualCompactionIntent(2, "second guidance")
		if got := a.manualCompactGuidanceText(); got != "first guidance" {
			t.Fatalf("armed guidance = %q, want the original intent's %q", got, "first guidance")
		}
	})

	t.Run("clear drops the guidance", func(t *testing.T) {
		t.Parallel()
		a := manualIntentAgent(t)
		a.armManualCompactionIntent(1, "focus on the retry budget")
		a.clearManualCompactionIntent()
		if got := a.manualCompactGuidanceText(); got != "" {
			t.Fatalf("cleared intent still carries guidance %q", got)
		}
	})
}

func TestManualCompactionNoticeMatchesCheckpointNotesContract(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		"Do not create a task-notes file solely for this manual checkpoint.",
		"If you rely on an existing task-notes file that is stale, update it before listing it in state_files.",
		"When recovery state is genuinely small or file writing is unavailable, carry it inline in structured arguments and leave state_files empty.",
	} {
		if !strings.Contains(manualCompactionNoticeText, want) {
			t.Errorf("manual /compact notice must mention %q, got:\n%s", want, manualCompactionNoticeText)
		}
	}

	tool := tools.NewCompactContextTool(tools.CompactContextValidator{})
	description := tool.Description()
	if want := "For a long task with reusable findings, update the task notes before checkpointing and include their path in state_files."; !strings.Contains(description, want) {
		t.Errorf("compact_context description must retain its task-notes guidance %q, got:\n%s", want, description)
	}
	if want := "When recovery state is genuinely small or file writing is unavailable, carry it fully in structured arguments and leave state_files empty."; !strings.Contains(description, want) {
		t.Errorf("compact_context description must retain inline recovery guidance %q, got:\n%s", want, description)
	}

	properties, ok := tool.Parameters()["properties"].(map[string]any)
	if !ok {
		t.Fatal("compact_context parameters must expose properties")
	}
	stateFiles, ok := properties["state_files"].(map[string]any)
	if !ok {
		t.Fatal("compact_context parameters must expose state_files")
	}
	stateFilesDescription, ok := stateFiles["description"].(string)
	if !ok {
		t.Fatal("state_files description must be a string")
	}
	if want := "Refresh the files you rely on before referencing their contents."; !strings.Contains(stateFilesDescription, want) {
		t.Errorf("state_files description must require refreshing relied-on files %q, got:\n%s", want, stateFilesDescription)
	}
}

func TestCompactionArchiveMetaRecordsGuidance(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	head := []message.Message{
		{Role: message.RoleUser, Content: "inspect the retry loop"},
		{Role: message.RoleAssistant, Content: "adjusted the budget"},
	}

	meta := a.captureCompactionArchiveMeta()
	meta.userGuidance = "emphasize the retry budget"
	absPath, _, _, err := a.exportCompactionHistory(head, head, 1, nil, meta)
	if err != nil {
		t.Fatalf("exportCompactionHistory: %v", err)
	}
	stored, err := readCompactionHistoryMeta(compactionHistoryMetaPath(absPath))
	if err != nil {
		t.Fatalf("readCompactionHistoryMeta: %v", err)
	}
	if stored.UserGuidance != "emphasize the retry budget" {
		t.Fatalf("archive metadata guidance = %q, want the /compact guidance", stored.UserGuidance)
	}

	plainPath, _, _, err := a.exportCompactionHistory(head, head, 2, nil, a.captureCompactionArchiveMeta())
	if err != nil {
		t.Fatalf("exportCompactionHistory without guidance: %v", err)
	}
	plain, err := readCompactionHistoryMeta(compactionHistoryMetaPath(plainPath))
	if err != nil {
		t.Fatalf("readCompactionHistoryMeta plain: %v", err)
	}
	if plain.UserGuidance != "" {
		t.Fatalf("plain archive metadata guidance = %q, want empty", plain.UserGuidance)
	}
	data, err := os.ReadFile(compactionHistoryMetaPath(plainPath))
	if err != nil {
		t.Fatalf("read plain meta file: %v", err)
	}
	if strings.Contains(string(data), "user_guidance") {
		t.Fatalf("plain archive metadata must omit the guidance key:\n%s", data)
	}
}
