package config

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/modelcatalog"
)

func TestThinkingToolcallCompatConfig_Defaults(t *testing.T) {
	var cfg ThinkingToolcallCompatConfig
	if cfg.EnabledValue() {
		t.Fatal("expected EnabledValue default false")
	}
}

func TestReasoningContinuityCompatConfig_Defaults(t *testing.T) {
	var cfg ReasoningContinuityCompatConfig
	if cfg.EffectiveMode() != "" {
		t.Fatalf("expected EffectiveMode default empty, got %q", cfg.EffectiveMode())
	}
}

func TestConfigYAML_ModelCompatThinkingToolcall(t *testing.T) {
	const raw = `
providers:
  openai-main:
    type: "chat-completions"
    models:
      moonshotai/kimi-k2.5:
        limit:
          context: 200000
          output: 16384
        compat:
          thinking_toolcall:
            enabled: true
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	provider, ok := cfg.Providers["openai-main"]
	if !ok {
		t.Fatal("provider openai-main not found")
	}
	model, ok := provider.Models["moonshotai/kimi-k2.5"]
	if !ok {
		t.Fatal("model moonshotai/kimi-k2.5 not found")
	}
	if model.Compat == nil || model.Compat.ThinkingToolcall == nil {
		t.Fatal("expected compat.thinking_toolcall to be present")
	}
	tc := model.Compat.ThinkingToolcall
	if !tc.EnabledValue() {
		t.Fatal("expected compat.thinking_toolcall.enabled=true")
	}
}

func TestConfigYAML_ProviderCompatThinkingToolcall(t *testing.T) {
	const raw = `
providers:
  openai-main:
    type: "chat-completions"
    compat:
      thinking_toolcall:
        enabled: true
    models:
      moonshotai/kimi-k2.5:
        limit:
          context: 200000
          output: 16384
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	provider, ok := cfg.Providers["openai-main"]
	if !ok {
		t.Fatal("provider openai-main not found")
	}
	if provider.Compat == nil || provider.Compat.ThinkingToolcall == nil {
		t.Fatal("expected provider compat.thinking_toolcall to be present")
	}
	if !provider.Compat.ThinkingToolcall.EnabledValue() {
		t.Fatal("expected provider compat.thinking_toolcall.enabled=true")
	}
}

func TestConfigYAML_ModelCompatReasoningContinuity(t *testing.T) {
	const raw = `
providers:
  glm-main:
    type: "chat-completions"
    models:
      glm-5.2:
        limit:
          context: 1000000
          output: 64000
        compat:
          request_overrides:
            rename_body_fields:
              max_completion_tokens: "max_tokens"
            body:
              thinking:
                type: "enabled"
                clear_thinking: false
            headers:
              anthropic-beta: null
          reasoning_continuity:
            mode: "openai_visible"
            reasoning_replay: "all"
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	model := cfg.Providers["glm-main"].Models["glm-5.2"]
	if model.Compat == nil || model.Compat.ReasoningContinuity == nil {
		t.Fatal("expected compat.reasoning_continuity to be present")
	}
	if got := model.Compat.ReasoningContinuity.EffectiveMode(); got != "openai_visible" {
		t.Fatalf("EffectiveMode = %q, want openai_visible", got)
	}
	if got := model.Compat.ReasoningContinuity.ReasoningReplayValue(); got != "all" {
		t.Fatalf("ReasoningReplayValue() = %q, want all", got)
	}
	if got := model.Compat.RequestOverrides.RenameBodyFields["max_completion_tokens"]; got == nil || *got != "max_tokens" {
		t.Fatalf("rename max_completion_tokens = %#v, want max_tokens", got)
	}
	thinking, ok := model.Compat.RequestOverrides.Body["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("thinking override = %#v, want object", model.Compat.RequestOverrides.Body["thinking"])
	}
	if got := thinking["type"]; got != "enabled" {
		t.Fatalf("thinking.type = %#v, want enabled", got)
	}
	if got := thinking["clear_thinking"]; got != false {
		t.Fatalf("thinking.clear_thinking = %#v, want false", got)
	}
	if got, ok := model.Compat.RequestOverrides.Headers["anthropic-beta"]; !ok || got != nil {
		t.Fatalf("anthropic-beta override = %#v, %v, want explicit null", got, ok)
	}
}

func TestConfigYAML_AnthropicUnsignedReasoningContinuity(t *testing.T) {
	const raw = `
providers:
  deepseek-messages:
    type: messages
    models:
      deepseek-v4-pro:
        limit:
          context: 1000000
          output: 64000
        thinking:
          type: adaptive
        compat:
          reasoning_continuity:
            mode: anthropic_unsigned
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}
	model := cfg.Providers["deepseek-messages"].Models["deepseek-v4-pro"]
	if model.Compat == nil || model.Compat.ReasoningContinuity == nil {
		t.Fatal("expected compat.reasoning_continuity")
	}
	if got := model.Compat.ReasoningContinuity.EffectiveMode(); got != "anthropic_unsigned" {
		t.Fatalf("EffectiveMode = %q, want anthropic_unsigned", got)
	}
}

func TestConfigYAML_ProviderCompatReasoningContinuity(t *testing.T) {
	const raw = `
providers:
  glm-main:
    type: "chat-completions"
    compat:
      reasoning_continuity:
        mode: "openai_visible"
    models:
      glm-5.2:
        limit:
          context: 1000000
          output: 64000
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	provider := cfg.Providers["glm-main"]
	if provider.Compat == nil || provider.Compat.ReasoningContinuity == nil {
		t.Fatal("expected provider compat.reasoning_continuity to be present")
	}
	if got := provider.Compat.ReasoningContinuity.EffectiveMode(); got != "openai_visible" {
		t.Fatalf("EffectiveMode = %q, want openai_visible", got)
	}
}

func TestConfigYAML_ModelCompatForcedToolChoice(t *testing.T) {
	const raw = `
providers:
  sample:
    type: responses
    models:
      test-model:
        limit:
          context: 1000000
          output: 64000
        reasoning:
          effort: high
        compat:
          forced_tool_choice:
            suppress_in_thinking: true
            auto_only: true
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}
	model := cfg.Providers["sample"].Models["test-model"]
	if model.Compat == nil || model.Compat.ForcedToolChoice == nil {
		t.Fatal("expected compat.forced_tool_choice to be present")
	}
	if got := model.Compat.ForcedToolChoice.SuppressInThinking; got == nil || !*got {
		t.Fatalf("suppress_in_thinking = %#v, want true", got)
	}
	if got := model.Compat.ForcedToolChoice.AutoOnly; got == nil || !*got {
		t.Fatalf("auto_only = %#v, want true", got)
	}
}

func TestConfigYAML_ModelReasoningEffortMap(t *testing.T) {
	const raw = `
providers:
  sample:
    type: chat-completions
    models:
      test-model:
        reasoning:
          effort: high
          effort_map:
            high: max
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}
	model := cfg.Providers["sample"].Models["test-model"]
	if model.Reasoning == nil || model.Reasoning.Effort != "high" || model.Reasoning.EffortMap["high"] != "max" {
		t.Fatalf("reasoning effort map not parsed: %+v", model.Reasoning)
	}
}

func TestConfigYAML_ProviderUserAgent(t *testing.T) {
	const raw = `
providers:
  openai-main:
    type: "chat-completions"
    user_agent: "ProviderUA/1.0"
    models:
      gpt-5:
        limit:
          context: 400000
          output: 128000
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	provider := cfg.Providers["openai-main"]
	if provider.UserAgent != "ProviderUA/1.0" {
		t.Fatalf("unexpected user_agent: %q", provider.UserAgent)
	}
}

func TestConfigYAML_ModelTextVerbosity(t *testing.T) {
	const raw = `
providers:
  openai-main:
    type: "chat-completions"
    models:
      gpt-5.5:
        limit:
          context: 400000
          output: 128000
        reasoning:
          effort: "xhigh"
        text:
          verbosity: "medium"
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	model := cfg.Providers["openai-main"].Models["gpt-5.5"]
	if model.EffectiveTextVerbosity() != "medium" {
		t.Fatalf("expected text.verbosity to win, got %q", model.EffectiveTextVerbosity())
	}
}

func TestConfigYAML_ModelParallelToolCalls(t *testing.T) {
	const raw = `
providers:
  openai-main:
    type: "chat-completions"
    models:
      gpt-5.5:
        limit:
          context: 400000
          output: 128000
        parallel_tool_calls: false
        variants:
          explicit:
            parallel_tool_calls: true
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	model := cfg.Providers["openai-main"].Models["gpt-5.5"]
	if model.ParallelToolCalls == nil || *model.ParallelToolCalls {
		t.Fatalf("expected model parallel_tool_calls=false, got %#v", model.ParallelToolCalls)
	}
	variant, ok := model.Variants["explicit"]
	if !ok {
		t.Fatal("variant explicit not found")
	}
	if variant.ParallelToolCalls == nil || !*variant.ParallelToolCalls {
		t.Fatalf("expected variant parallel_tool_calls=true, got %#v", variant.ParallelToolCalls)
	}
}

func TestThinkingConfigBudgetWithoutTypeStaysUnset(t *testing.T) {
	mc := ModelConfig{Thinking: &ThinkingConfig{Budget: 1024}}
	if got := mc.EffectiveThinkingType(); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestThinkingConfigAdaptiveWithEffort(t *testing.T) {
	mc := ModelConfig{Thinking: &ThinkingConfig{Type: "adaptive", Effort: "medium"}}
	if got := mc.EffectiveThinkingType(); got != "adaptive" {
		t.Fatalf("got %q, want adaptive", got)
	}
	if got := mc.EffectiveThinkingEffort(); got != "medium" {
		t.Fatalf("got %q, want medium", got)
	}
}

func TestThinkingConfigDisplayOmitted(t *testing.T) {
	mc := ModelConfig{Thinking: &ThinkingConfig{Type: "enabled", Budget: 512, Display: "omitted"}}
	if got := mc.EffectiveThinkingDisplay(); got != "omitted" {
		t.Fatalf("got %q, want omitted", got)
	}
}

func TestPromptCacheModeAuto(t *testing.T) {
	mc := ModelConfig{PromptCache: &PromptCacheConfig{Mode: "auto"}}
	if got := mc.EffectivePromptCacheMode(); got != "auto" {
		t.Fatalf("got %q, want auto", got)
	}
}

func TestPromptCacheModeDefault(t *testing.T) {
	if got := (ModelConfig{}).EffectivePromptCacheMode(); got != "explicit" {
		t.Fatalf("got %q, want explicit", got)
	}
}

func TestVariantEffortOnly(t *testing.T) {
	v := ModelVariant{Thinking: &ThinkingConfig{Effort: "high"}}
	if got := v.EffectiveThinkingType(); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
	if v.Thinking.Effort != "high" {
		t.Fatalf("effort = %q, want high", v.Thinking.Effort)
	}
}

func TestVariantBudgetWithoutTypeStaysUnset(t *testing.T) {
	v := ModelVariant{Thinking: &ThinkingConfig{Budget: 2048}}
	if got := v.EffectiveThinkingType(); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestConfigYAML_ProviderParallelToolCallsAndWireCompat(t *testing.T) {
	const raw = `
providers:
  gateway:
    type: "chat-completions"
    parallel_tool_calls: false
    compat:
      responses:
        send_store: false
        send_tool_choice: false
        send_prompt_cache_key: false
        send_prompt_cache_options: false
        send_prompt_cache_breakpoint: false
        send_reasoning_include: false
        send_max_output_tokens: true
        mcp_additional_tools: true
        websocket_prewarm: false
        websocket_incremental: false
      chat_completions:
        send_stream_options: false
        infer_finish_reason: true
        requires_tool_result_name: true
        requires_assistant_after_tool_result: true
        mcp_system_tools_message: true
        native_thinking: gemini-3
      usage:
        input_includes_cache_read: false
        input_includes_cache_write: false
    models:
      gpt-5.5:
        limit: {context: 400000, output: 128000}
        compat:
          responses:
            mcp_additional_tools: false
            websocket_incremental: true
          chat_completions:
            mcp_system_tools_message: false
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}
	prov := cfg.Providers["gateway"]
	if prov.ParallelToolCalls == nil || *prov.ParallelToolCalls {
		t.Fatalf("provider parallel_tool_calls = %#v, want false", prov.ParallelToolCalls)
	}
	if prov.Compat == nil || prov.Compat.Responses == nil || prov.Compat.ChatCompletions == nil {
		t.Fatalf("compat not parsed: %#v", prov.Compat)
	}
	if prov.Compat.Usage == nil || prov.Compat.Usage.InputIncludesCacheRead == nil || *prov.Compat.Usage.InputIncludesCacheRead || prov.Compat.Usage.InputIncludesCacheWrite == nil || *prov.Compat.Usage.InputIncludesCacheWrite {
		t.Fatalf("usage compat = %#v, want both input cache flags false", prov.Compat.Usage)
	}
	r := prov.Compat.Responses
	if r.SendStore == nil || *r.SendStore {
		t.Fatalf("send_store = %#v, want false", r.SendStore)
	}
	if r.SendToolChoice == nil || *r.SendToolChoice {
		t.Fatalf("send_tool_choice = %#v, want false", r.SendToolChoice)
	}
	if r.SendPromptCacheKey == nil || *r.SendPromptCacheKey {
		t.Fatalf("send_prompt_cache_key = %#v, want false", r.SendPromptCacheKey)
	}
	if r.SendPromptCacheOptions == nil || *r.SendPromptCacheOptions {
		t.Fatalf("send_prompt_cache_options = %#v, want false", r.SendPromptCacheOptions)
	}
	if r.SendPromptCacheBreakpoint == nil || *r.SendPromptCacheBreakpoint {
		t.Fatalf("send_prompt_cache_breakpoint = %#v, want false", r.SendPromptCacheBreakpoint)
	}
	if r.SendReasoningInclude == nil || *r.SendReasoningInclude {
		t.Fatalf("send_reasoning_include = %#v, want false", r.SendReasoningInclude)
	}
	if r.SendMaxOutputTokens == nil || !*r.SendMaxOutputTokens {
		t.Fatalf("send_max_output_tokens = %#v, want true", r.SendMaxOutputTokens)
	}
	if r.MCPAdditionalTools == nil || !*r.MCPAdditionalTools {
		t.Fatalf("mcp_additional_tools = %#v, want true", r.MCPAdditionalTools)
	}
	cc := prov.Compat.ChatCompletions
	if cc.SendStreamOptions == nil || *cc.SendStreamOptions {
		t.Fatalf("send_stream_options = %#v, want false", cc.SendStreamOptions)
	}
	if cc.InferFinishReason == nil || !*cc.InferFinishReason {
		t.Fatalf("infer_finish_reason = %#v, want true", cc.InferFinishReason)
	}
	if cc.RequiresToolResultName == nil || !*cc.RequiresToolResultName {
		t.Fatalf("requires_tool_result_name = %#v, want true", cc.RequiresToolResultName)
	}
	if cc.RequiresAssistantAfterToolResult == nil || !*cc.RequiresAssistantAfterToolResult {
		t.Fatalf("requires_assistant_after_tool_result = %#v, want true", cc.RequiresAssistantAfterToolResult)
	}
	if cc.MCPSystemToolsMessage == nil || !*cc.MCPSystemToolsMessage {
		t.Fatalf("mcp_system_tools_message = %#v, want true", cc.MCPSystemToolsMessage)
	}
	if cc.NativeThinking != "gemini-3" {
		t.Fatalf("native_thinking = %q, want gemini-3", cc.NativeThinking)
	}
	model := prov.Models["gpt-5.5"]
	if model.Compat == nil || model.Compat.Responses == nil || model.Compat.Responses.MCPAdditionalTools == nil || *model.Compat.Responses.MCPAdditionalTools {
		t.Fatalf("model responses compat = %#v, want explicit false", model.Compat)
	}
	if model.Compat.ChatCompletions == nil || model.Compat.ChatCompletions.MCPSystemToolsMessage == nil || *model.Compat.ChatCompletions.MCPSystemToolsMessage {
		t.Fatalf("model chat compat = %#v, want explicit false", model.Compat)
	}
	merged, sources := ResolveResponsesCompat("", "gpt-5.5", model, prov.Compat)
	if merged.WebsocketPrewarm == nil || *merged.WebsocketPrewarm || sources["websocket_prewarm"] != "provider" {
		t.Fatalf("websocket_prewarm = %v from %q, want false from provider", merged.WebsocketPrewarm, sources["websocket_prewarm"])
	}
	if merged.WebsocketIncremental == nil || !*merged.WebsocketIncremental || sources["websocket_incremental"] != "model" {
		t.Fatalf("websocket_incremental = %v from %q, want true from model", merged.WebsocketIncremental, sources["websocket_incremental"])
	}
}

func TestConfigYAML_HostedTools(t *testing.T) {
	const raw = `
hosted_tools:
  code_execution:
    description: "Run code in a sandbox."
    parameters:
      type: object
      properties:
        code:
          type: string
    prompt: "Run this code: {code}"
    read_only: false
    concurrency_safe: true
    timeout_s: 300
    declarations:
      messages:
        tool:
          type: code_execution_20250825
          name: code_execution
        force:
          type: tool
          name: code_execution
        headers:
          anthropic-beta: "code-execution-2025-08-25"
      responses:
        tool:
          type: code_interpreter
          container:
            type: auto
        force: "required"
        include:
          - file_search_call.results
providers:
  gateway:
    type: "messages"
    compat:
      hosted_tools: [code_execution, web_search]
    models:
      provider/model-1:
        compat:
          hosted_tools: [code_execution]
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}
	tool, ok := cfg.HostedTools["code_execution"]
	if !ok {
		t.Fatal("hosted_tools.code_execution not found")
	}
	if tool.Description != "Run code in a sandbox." || tool.Prompt == "" || tool.TimeoutSeconds != 300 {
		t.Fatalf("hosted tool surface = %#v", tool)
	}
	if tool.ReadOnly == nil || *tool.ReadOnly || tool.ConcurrencySafe == nil || !*tool.ConcurrencySafe {
		t.Fatalf("hosted tool traits = %#v, want explicit read_only false and concurrency_safe true", tool)
	}
	if props, ok := tool.Parameters["properties"].(map[string]any); !ok || props["code"] == nil {
		t.Fatalf("parameters = %#v, want the code property", tool.Parameters)
	}
	messages := tool.Declarations[ProviderTypeMessages]
	if messages.Tool["type"] != "code_execution_20250825" || messages.Tool["name"] != "code_execution" {
		t.Fatalf("messages declaration tool = %#v", messages.Tool)
	}
	force, ok := messages.Force.(map[string]any)
	if !ok || force["name"] != "code_execution" {
		t.Fatalf("messages force = %#v", messages.Force)
	}
	if messages.Headers["anthropic-beta"] != "code-execution-2025-08-25" {
		t.Fatalf("messages headers = %#v", messages.Headers)
	}
	responses := tool.Declarations[ProviderTypeResponses]
	if responses.Force != "required" {
		t.Fatalf("responses force = %#v, want required", responses.Force)
	}
	if len(responses.Include) != 1 || responses.Include[0] != "file_search_call.results" {
		t.Fatalf("responses include = %#v", responses.Include)
	}

	prov, ok := cfg.Providers["gateway"]
	if !ok {
		t.Fatal("provider gateway not found")
	}
	if prov.Compat == nil || !slices.Equal(*prov.Compat.HostedTools, []string{"code_execution", "web_search"}) {
		t.Fatalf("provider hosted_tools = %#v", prov.Compat)
	}
	model := prov.Models["provider/model-1"]
	if model.Compat == nil || !slices.Equal(*model.Compat.HostedTools, []string{"code_execution"}) {
		t.Fatalf("model hosted_tools = %#v", model.Compat)
	}
}

func TestConfigYAMLHostedToolsExplicitEmpty(t *testing.T) {
	var cfg Config
	raw := []byte("providers:\n  sample:\n    compat:\n      hosted_tools: [web_search]\n    models:\n      disabled:\n        compat:\n          hosted_tools: []\n")
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	prov := cfg.Providers["sample"]
	gate := prov.Models["disabled"].Compat.HostedTools
	if gate == nil || len(*gate) != 0 {
		t.Fatalf("gate = %#v", gate)
	}
	encoded, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var restored Config
	if err := yaml.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	gate = restored.Providers["sample"].Models["disabled"].Compat.HostedTools
	if gate == nil || len(*gate) != 0 {
		t.Fatal("round trip lost explicit disable")
	}
}

func TestMergeProjectConfigHostedToolsExplicitEmpty(t *testing.T) {
	base := &Config{Providers: map[string]ProviderConfig{"sample": {Compat: &ProviderCompatConfig{HostedTools: new([]string{"web_search"})}}}}
	merged, err := mergeConfigOverrideData(base, []byte("providers:\n  sample:\n    compat:\n      hosted_tools: []\n"), "config.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	gate := merged.Providers["sample"].Compat.HostedTools
	if gate == nil || len(*gate) != 0 {
		t.Fatalf("merged gate = %#v", gate)
	}
	if len(*base.Providers["sample"].Compat.HostedTools) != 1 {
		t.Fatal("merge mutated base")
	}
}

func TestConfigYAML_AnthropicCompatMCPInlineTools(t *testing.T) {
	const raw = `
providers:
  anthropic-main:
    type: "messages"
    compat:
      anthropic:
        mcp_inline_tools: true
    models:
      claude-sonnet:
        compat:
          anthropic:
            mcp_inline_tools: false
`

	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}

	provider, ok := cfg.Providers["anthropic-main"]
	if !ok {
		t.Fatal("provider anthropic-main not found")
	}
	if provider.Compat == nil || provider.Compat.Anthropic == nil || provider.Compat.Anthropic.MCPInlineTools == nil || !*provider.Compat.Anthropic.MCPInlineTools {
		t.Fatal("expected providers.anthropic-main.compat.anthropic.mcp_inline_tools=true")
	}
	model, ok := provider.Models["claude-sonnet"]
	if !ok {
		t.Fatal("model claude-sonnet not found")
	}
	if model.Compat == nil || model.Compat.Anthropic == nil || model.Compat.Anthropic.MCPInlineTools == nil || *model.Compat.Anthropic.MCPInlineTools {
		t.Fatal("expected the model-level explicit false to survive parsing")
	}
}

// Catalog compat materializes into the model below explicit provider settings.
// The inline-tools switch follows that chain: a catalog claim applies only
// where neither the provider nor the model sets the leaf.
func TestPrepareCatalogCompatDefaultsAnthropicInlineToolsPriority(t *testing.T) {
	catalog := func() *ModelConfig {
		return &ModelConfig{Compat: &ModelCompatConfig{
			Anthropic: &AnthropicCompatConfig{MCPInlineTools: new(true)},
		}}
	}

	t.Run("catalog claim materializes without overrides", func(t *testing.T) {
		defaults := catalog()
		if err := prepareCatalogCompatDefaults(defaults, nil, nil); err != nil {
			t.Fatalf("prepareCatalogCompatDefaults: %v", err)
		}
		if defaults.Compat == nil || defaults.Compat.Anthropic == nil || defaults.Compat.Anthropic.MCPInlineTools == nil || !*defaults.Compat.Anthropic.MCPInlineTools {
			t.Fatalf("catalog claim lost: %#v", defaults.Compat)
		}
	})

	t.Run("explicit provider false wins over the catalog", func(t *testing.T) {
		defaults := catalog()
		provider := &ProviderCompatConfig{Anthropic: &AnthropicCompatConfig{MCPInlineTools: new(false)}}
		if err := prepareCatalogCompatDefaults(defaults, provider, nil); err != nil {
			t.Fatalf("prepareCatalogCompatDefaults: %v", err)
		}
		if defaults.Compat != nil && defaults.Compat.Anthropic != nil && defaults.Compat.Anthropic.MCPInlineTools != nil {
			t.Fatalf("catalog leaf survived a provider-level setting: %#v", defaults.Compat.Anthropic)
		}
	})

	t.Run("explicit model false wins over the catalog", func(t *testing.T) {
		defaults := catalog()
		model := &ModelCompatConfig{Anthropic: &AnthropicCompatConfig{MCPInlineTools: new(false)}}
		if err := prepareCatalogCompatDefaults(defaults, nil, model); err != nil {
			t.Fatalf("prepareCatalogCompatDefaults: %v", err)
		}
		if defaults.Compat == nil || defaults.Compat.Anthropic == nil || defaults.Compat.Anthropic.MCPInlineTools == nil || *defaults.Compat.Anthropic.MCPInlineTools {
			t.Fatalf("model-level false did not win: %#v", defaults.Compat)
		}
	})
}

func TestStripCatalogBorrowedInlineTools(t *testing.T) {
	t.Run("strips the borrowed claim and drops the empty map", func(t *testing.T) {
		profile := &modelcatalog.ConfigProfile{Compat: map[string]any{
			"anthropic": map[string]any{"mcp_inline_tools": true},
		}}
		stripCatalogBorrowedInlineTools(profile)
		if _, ok := profile.Compat["anthropic"]; ok {
			t.Fatalf("empty anthropic compat map kept: %#v", profile.Compat)
		}
	})

	t.Run("keeps other anthropic leaves", func(t *testing.T) {
		profile := &modelcatalog.ConfigProfile{Compat: map[string]any{
			"anthropic": map[string]any{"mcp_inline_tools": true, "other_leaf": "kept"},
		}}
		stripCatalogBorrowedInlineTools(profile)
		anthropic := profile.Compat["anthropic"].(map[string]any)
		if _, ok := anthropic["mcp_inline_tools"]; ok {
			t.Fatalf("borrowed claim kept: %#v", anthropic)
		}
		if anthropic["other_leaf"] != "kept" {
			t.Fatalf("unrelated leaf dropped: %#v", anthropic)
		}
	})

	t.Run("leaves other compat sections alone", func(t *testing.T) {
		profile := &modelcatalog.ConfigProfile{Compat: map[string]any{
			"responses": map[string]any{"send_prompt_cache_breakpoint": true},
		}}
		stripCatalogBorrowedInlineTools(profile)
		if profile.Compat["responses"] == nil {
			t.Fatalf("unrelated compat section dropped: %#v", profile.Compat)
		}
	})
}
