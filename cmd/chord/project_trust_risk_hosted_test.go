package main

import (
	"strings"
	"testing"
)

const trustHostedBaseline = `
providers:
  sample:
    api_url: https://example.invalid/v1/messages
    compat:
      hosted_tools: [sample_tool]
    models:
      test-model: {}
      test-disabled:
        compat:
          hosted_tools: []
  alternate:
    type: responses
    api_url: https://alternate.example.invalid/v1/responses
    models:
      test-model: {}
  chat:
    type: chat-completions
    api_url: https://chat.example.invalid/v1/chat/completions
    compat:
      hosted_tools: [sample_tool]
    models:
      test-model: {}
model_pools:
  default: [sample/test-model]
  disabled: [sample/test-disabled]
hosted_tools:
  sample_tool:
    prompt: Sample prompt {query}
    declarations:
      messages:
        tool: {type: sample_tool, name: sample_tool, max_uses: 2}
        force: {type: tool, name: sample_tool}
      responses:
        tool: {type: sample_tool}
`

func TestRiskProjectHostedToolRequests(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project string
		detail  string
	}{
		{"prompt", "    prompt: private-sample-prompt {query}\n", ""},
		{"description", "    description: Sample lookup.\n", ""},
		{"declaration", "    declarations:\n      messages:\n        tool: {type: sample_lookup, name: private-sample-value}\n", "declaration changed"},
		{"forced tool choice", "    declarations:\n      messages:\n        force: {type: auto}\n", "declaration changed"},
		{"headers", "    declarations:\n      messages:\n        headers: {X-Sample: private-sample-value}\n", "request options changed"},
		{"request route", "    model_pool: disabled\n", ""},
		{"retry semantics", "    retry_safe: true\n", "execution settings changed"},
		{"timeout", "    timeout_s: 30\n", "execution settings changed"},
		{"equivalent prompt and timeout", "    prompt: ' Sample prompt {query} '\n    timeout_s: 120\n", ""},
		{"equivalent declaration", "    declarations:\n      messages:\n        tool: {name: sample_tool, max_uses: 2, type: sample_tool}\n", ""},
		{"disabled wire family", "    declarations:\n      responses:\n        tool: {type: sample_lookup}\n", ""},
		{"ignored messages include", "    declarations:\n      messages:\n        include: [sample.items]\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			risk := checkProjectRiskGate(t, trustHostedBaseline, "hosted_tools:\n  sample_tool:\n"+tc.project, tc.detail != "")
			if tc.detail != "" {
				detail := assertProjectRiskDetail(t, risk, "hosted tool request settings", `hosted tool "sample_tool"`, tc.detail, `"sample/test-model" (messages)`)
				for _, hidden := range []string{"private-sample-", "sample/test-disabled", "alternate/test-model", "chat/test-model"} {
					if strings.Contains(detail, hidden) {
						t.Errorf("disclosure contains %q: %s", hidden, detail)
					}
				}
			}
		})
	}
}

func TestRiskProjectHostedToolCompatOverride(t *testing.T) {
	const declarationEdit = "hosted_tools:\n  sample_tool:\n    declarations:\n      messages:\n        headers: {X-Sample: value}\n"
	t.Run("model-only opt-in", func(t *testing.T) {
		baseline := strings.Replace(trustHostedBaseline, "hosted_tools: [sample_tool]", "hosted_tools: []", 1)
		baseline = strings.Replace(baseline, "test-model: {}", "test-model:\n        compat:\n          hosted_tools: [sample_tool]", 1)
		risk := checkProjectRiskGate(t, baseline, declarationEdit, true)
		assertProjectRiskDetail(t, risk, "hosted tool request settings", `"sample/test-model" (messages)`)
	})
	t.Run("model opts out", func(t *testing.T) {
		baseline := strings.Replace(trustHostedBaseline, "test-model: {}", "test-model:\n        compat:\n          hosted_tools: []", 1)
		checkProjectRiskGate(t, baseline, declarationEdit, false)
	})
	t.Run("switching to a pool with more opted-in models", func(t *testing.T) {
		baseline := strings.Replace(trustHostedBaseline, "  disabled: [sample/test-disabled]", "  disabled: [sample/test-disabled]\n  both: [sample/test-model, alternate/test-model]", 1)
		baseline = strings.Replace(baseline, "  alternate:\n    type: responses\n", "  alternate:\n    type: responses\n    compat:\n      hosted_tools: [sample_tool]\n", 1)
		baseline = strings.Replace(baseline, "    prompt:", "    model_pool: default\n    prompt:", 1)
		checkProjectRiskGate(t, baseline, "hosted_tools:\n  sample_tool:\n    model_pool: both\n", false)
		risk := checkProjectRiskGate(t, baseline, "hosted_tools:\n  sample_tool:\n    model_pool: both\n    declarations:\n      responses:\n        headers: {X-Sample: value}\n", true)
		assertProjectRiskDetail(t, risk, "hosted tool request settings", `"alternate/test-model" (responses)`, "request options changed")
	})
	t.Run("dedicated pool has no opt-in", func(t *testing.T) {
		baseline := strings.Replace(trustHostedBaseline, "    prompt:", "    model_pool: disabled\n    prompt:", 1)
		checkProjectRiskGate(t, baseline, declarationEdit, false)
	})
}

func TestRiskProjectHostedNativeMapping(t *testing.T) {
	const baseline = `
providers:
  sample:
    type: messages
    api_url: https://example.invalid/v1/messages
    models:
      test-model:
        native_web_search:
          contract: anthropic.messages.web_search_20250305
          api_url: https://example.invalid/v1/messages
          preauthorized: true
`
	risk := checkProjectRiskGate(t, baseline, "hosted_tools:\n  web_search:\n    description: Search using a sample prompt.\n", true)
	assertProjectRiskDetail(t, risk, "hosted tool request settings", `"web_search"`, `"sample/test-model" (messages)`, "native request mapping changed")
}
