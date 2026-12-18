package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/session"
	"github.com/keakon/chord/internal/tools"
)

const compactionRepairPromptMarker = "Write a valid compaction summary from the original compaction input"

func newCompactionBudgetTestAgent(t *testing.T, limit config.ModelLimit, maxTokens int, provider *countingCompactionProvider) *MainAgent {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("sample/compact-model")
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type:         "stub",
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"compact-model": {Limit: limit},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "compact-model", maxTokens, "")
	return a
}

func compactionBudgetTestHead() []message.Message {
	return []message.Message{
		{Role: message.RoleUser, Content: "Please continue working on the current task."},
		{Role: message.RoleAssistant, Content: "I will inspect the current implementation and summarize next steps."},
	}
}

// truncatedCompactionSummaryForTest is a summary cut off at its tail, the shape
// an output-limited response leaves behind.
func truncatedCompactionSummaryForTest() string {
	full := validCompactionSummaryForTest("history-1.md")
	return full[:strings.Index(full, "## Todo State")]
}

func TestCompactionOutputReserveScalesWithContext(t *testing.T) {
	for _, tc := range []struct {
		contextLimit int
		want         int
	}{
		{0, compactSummaryOutputTokens},
		{8192, compactSummaryOutputMinTokens},
		{32768, 4096},
		{100000, 12500},
		{264000, compactSummaryOutputTokens},
		{1050000, compactSummaryOutputTokens},
	} {
		if got := compactionOutputReserve(tc.contextLimit); got != tc.want {
			t.Fatalf("compactionOutputReserve(%d) = %d, want %d", tc.contextLimit, got, tc.want)
		}
	}
}

func TestSummarizeCompactionHeadReservesSummaryOutputBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		limit     config.ModelLimit
		maxTokens int
		want      int
	}{
		{"large window", config.ModelLimit{Context: 264000, Output: 64000}, 64000, 16384},
		{"small window", config.ModelLimit{Context: 32768, Output: 8192}, 8192, 4096},
		{"model output limit", config.ModelLimit{Context: 264000, Output: 8192}, 8192, 8192},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &countingCompactionProvider{response: &message.Response{Content: validCompactionSummaryForTest("history-1.md"), StopReason: "stop"}}
			a := newCompactionBudgetTestAgent(t, tc.limit, tc.maxTokens, provider)
			if _, _, err := summarizeCompactionHeadForTest(a, compactionBudgetTestHead(), "history-1.md"); err != nil {
				t.Fatalf("summarizeCompactionHead: %v", err)
			}
			if provider.calls != 1 || provider.maxTokens[0] != tc.want {
				t.Fatalf("calls = %d, max tokens = %v, want one request with %d", provider.calls, provider.maxTokens, tc.want)
			}
		})
	}
}

func TestSummarizeCompactionHeadRetriesTruncatedSummaryWithLargerBudget(t *testing.T) {
	t.Parallel()
	want := validCompactionSummaryForTest("history-1.md")
	provider := &countingCompactionProvider{responses: []*message.Response{
		// Reasoning-only: the reasoning spent the whole output budget.
		{ReasoningContent: "planning the checkpoint sections", StopReason: "length"},
		{Content: want, StopReason: "stop"},
	}}
	a := newCompactionBudgetTestAgent(t, config.ModelLimit{Context: 264000, Output: 64000}, 64000, provider)

	summary, _, err := summarizeCompactionHeadForTest(a, compactionBudgetTestHead(), "history-1.md")
	if err != nil {
		t.Fatalf("summarizeCompactionHead: %v", err)
	}
	if summary != want {
		t.Fatalf("summary = %q, want the retried summary", summary)
	}
	if provider.calls != 2 {
		t.Fatalf("calls = %d, want 2", provider.calls)
	}
	if provider.maxTokens[0] != compactSummaryOutputTokens || provider.maxTokens[1] != compactSummaryOutputRetryMaxTokens {
		t.Fatalf("max tokens = %v, want [%d %d]", provider.maxTokens, compactSummaryOutputTokens, compactSummaryOutputRetryMaxTokens)
	}
	if provider.prompts[1] != provider.prompts[0] {
		t.Fatal("retry must resend the original prompt")
	}
	if strings.Contains(provider.prompts[1], compactionRepairPromptMarker) {
		t.Fatal("truncated summary must not be sent a repair prompt")
	}
}

func TestSummarizeCompactionHeadTruncatedPartialSummaryIsNotRepaired(t *testing.T) {
	t.Parallel()
	partial := &message.Response{Content: truncatedCompactionSummaryForTest(), StopReason: "length"}
	provider := &countingCompactionProvider{responses: []*message.Response{partial, partial}}
	a := newCompactionBudgetTestAgent(t, config.ModelLimit{Context: 264000, Output: 64000}, 64000, provider)

	_, _, err := summarizeCompactionHeadForTest(a, compactionBudgetTestHead(), "history-1.md")
	if !errors.Is(err, errCompactionSummaryTruncated) {
		t.Fatalf("error = %v, want truncated summary error", err)
	}
	if errors.Is(err, errInvalidCompactionSummary) {
		t.Fatalf("truncation must not be reported as a repairable validation error: %v", err)
	}
	if provider.calls != 2 || provider.maxTokens[1] <= provider.maxTokens[0] {
		t.Fatalf("calls = %d, max tokens = %v, want one retry with a larger budget", provider.calls, provider.maxTokens)
	}
	for i, prompt := range provider.prompts {
		if strings.Contains(prompt, compactionRepairPromptMarker) {
			t.Fatalf("request %d sent a repair prompt for a truncated summary", i)
		}
	}
}

func TestSummarizeCompactionHeadTruncatedWithoutRoomFailsFast(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		resp *message.Response
	}{
		{"partial summary", &message.Response{Content: truncatedCompactionSummaryForTest(), StopReason: "length"}},
		// Text that happens to validate is still cut short.
		{"valid text at the limit", &message.Response{Content: validCompactionSummaryForTest("history-1.md"), StopReason: "max_tokens"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &countingCompactionProvider{responses: []*message.Response{tc.resp, tc.resp}}
			// The model's output limit already bounds the first request, so a
			// larger cap cannot change the retry.
			a := newCompactionBudgetTestAgent(t, config.ModelLimit{Context: 264000, Output: 8192}, 8192, provider)

			_, _, err := summarizeCompactionHeadForTest(a, compactionBudgetTestHead(), "history-1.md")
			if !errors.Is(err, errCompactionSummaryTruncated) {
				t.Fatalf("error = %v, want truncated summary error", err)
			}
			if provider.calls != 1 {
				t.Fatalf("calls = %d, want 1", provider.calls)
			}
		})
	}
}

func TestSummarizeCompactionHeadRepairFailureReportsBothErrors(t *testing.T) {
	t.Parallel()
	provider := &countingCompactionProvider{responses: []*message.Response{
		{Content: "too short", StopReason: "stop"},
		{Content: truncatedCompactionSummaryForTest(), StopReason: "stop"},
	}}
	a := newCompactionBudgetTestAgent(t, config.ModelLimit{Context: 16384, Output: 2048}, 2048, provider)

	_, _, err := summarizeCompactionHeadForTest(a, compactionBudgetTestHead(), "history-1.md")
	if !errors.Is(err, errInvalidCompactionSummary) {
		t.Fatalf("error = %v, want invalid summary error", err)
	}
	if provider.calls != 2 || !strings.Contains(provider.prompts[1], compactionRepairPromptMarker) {
		t.Fatalf("calls = %d, want the original request and one repair", provider.calls)
	}
	for _, want := range []string{"compaction summary too short", "repair attempt failed", "missing required sections"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q is missing %q", err, want)
		}
	}
}

// The usage calibration ratio divides reported prompt tokens by the full
// history bytes, encrypted reasoning included, so a reasoning-heavy session
// pins it at the 0.05 floor. The summary transcript carries no reasoning, and
// trimming it on that ratio would size the budget far above what the bytes/3
// admission gate accepts.
func TestFitCompactionInputTrimsWhenCalibrationIsFloored(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.ctxMgr.Append(message.Message{
		Role: message.RoleAssistant,
		ResponsesOutput: []message.ResponsesOutputItem{
			{Type: "reasoning", ID: "rs-1", EncryptedContent: strings.Repeat("opaque", 200000)},
		},
	})
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 100})
	if ratio := a.ctxMgr.CalibratedRatio(); ratio > 0.051 {
		t.Fatalf("calibrated ratio = %v, want the 0.05 floor", ratio)
	}

	head := make([]message.Message, 0, 120)
	for i := range 40 {
		callID := fmt.Sprintf("floored-read-%d", i)
		head = append(head,
			message.Message{Role: message.RoleUser, Content: fmt.Sprintf("inspect area %d", i)},
			message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameRead, Args: json.RawMessage(`{"path":"internal/agent/compaction.go"}`)}}},
			message.Message{Role: message.RoleTool, ToolCallID: callID, Content: strings.Repeat("output line from a wide read\n", 50)},
		)
	}
	const contextLimit = 16384
	reserve := compactionOutputReserve(contextLimit)
	allowedInput := contextLimit - reserve - max(contextLimit/compactPreflightBufferRatio, compactPreflightBufferMin)
	untrimmed := &compactionInput{Transcript: session.ExportToMarkdown(session.Export(head, nil, nil))}
	if estimate := compactionPromptTokenEstimate(untrimmed, "history-1.md", nil, nil, nil, nil); estimate <= allowedInput*5/4 {
		t.Fatalf("fixture estimate = %d, want well above the admitted %d", estimate, allowedInput)
	}

	got, inputs, err := a.fitCompactionInputToContextLimit(head, untrimmed, contextLimit, "history-1.md", nil, nil, nil, nil, reserve)
	if err != nil {
		t.Fatalf("fit: %v", err)
	}
	if got.OmittedMessages == 0 {
		t.Fatal("fit must omit the oldest messages")
	}
	if estimate := compactionPromptTokenEstimate(got, "history-1.md", inputs.KeyFiles, inputs.Todos, inputs.SubAgents, inputs.BackgroundObjects); estimate > allowedInput {
		t.Fatalf("fitted prompt = %d tokens, want ≤ %d", estimate, allowedInput)
	}

	built, err := a.buildCompactionInputWithOptions(head, contextLimit, nil, nil, compactionAnchors{})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if built.OmittedMessages == 0 {
		t.Fatal("the initial build must trim on the same accounting")
	}
	if estimate := compactionPromptTokenEstimate(built, "history-1.md", nil, nil, nil, nil); estimate > allowedInput {
		t.Fatalf("built prompt = %d tokens, want ≤ %d", estimate, allowedInput)
	}
}
