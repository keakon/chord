package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/ratelimit"
	"github.com/keakon/chord/internal/tools"
)

type stubProvider struct {
	response *message.Response
	err      error
}

type captureMessagesProvider struct {
	messages []message.Message
	tools    []message.ToolDefinition
}

func (p *captureMessagesProvider) CompleteStream(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	messages []message.Message,
	toolDefs []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	p.messages = append([]message.Message(nil), messages...)
	p.tools = append([]message.ToolDefinition(nil), toolDefs...)
	return &message.Response{Content: "ok", StopReason: "stop"}, nil
}

func (p *captureMessagesProvider) Complete(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning llm.RequestTuning,
) (*message.Response, error) {
	return p.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, nil)
}

func (p stubProvider) CompleteStream(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.response != nil {
		return p.response, nil
	}
	return &message.Response{}, nil
}

func (p stubProvider) Complete(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
) (*message.Response, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.response != nil {
		return p.response, nil
	}
	return &message.Response{}, nil
}

func TestSetAgentConfigsPreservesExistingActiveRole(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.activeConfig = &config.AgentConfig{Name: "planner", Mode: config.AgentModeMain}

	builderCfg := &config.AgentConfig{Name: "builder", Mode: config.AgentModeMain}
	plannerCfg := &config.AgentConfig{Name: "planner", Mode: config.AgentModeMain}
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": builderCfg,
		"planner": plannerCfg,
	})

	if got := a.CurrentRole(); got != "planner" {
		t.Fatalf("CurrentRole() = %q, want planner", got)
	}
	if got := a.CurrentRoleConfig(); got != plannerCfg {
		t.Fatalf("CurrentRoleConfig() = %p, want %p", got, plannerCfg)
	}
}

func TestEnsureMainModelPolicyWaitsForConcurrentBuild(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetProviderModelRef("test/test-model")

	replacement := newTestLLMClient()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	waited := make(chan error, 1)
	prewarmDone := make(chan error, 1)
	var builds atomic.Int32

	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "test/test-model" {
			t.Fatalf("providerModel = %q, want test/test-model", providerModel)
		}
		builds.Add(1)
		started <- struct{}{}
		<-release
		return replacement, "replacement-model", 16384, nil
	})

	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	<-started

	go func() {
		waited <- a.ensureMainModelPolicy()
	}()

	select {
	case err := <-waited:
		t.Fatalf("ensureMainModelPolicy returned before in-flight build finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	if err := <-prewarmDone; err != nil {
		t.Fatalf("PrewarmModelPolicy: %v", err)
	}
	if err := <-waited; err != nil {
		t.Fatalf("ensureMainModelPolicy: %v", err)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("modelSwitchFactory called %d times, want 1", got)
	}

	a.llmMu.RLock()
	gotClient := a.llmClient
	gotRef := a.providerModelRef
	a.llmMu.RUnlock()
	if gotClient != replacement {
		t.Fatal("expected llmClient to be swapped to replacement client")
	}
	if gotRef != "test/test-model" {
		t.Fatalf("providerModelRef = %q, want test/test-model", gotRef)
	}
}

func TestPrewarmModelPolicyDiscardsStaleBuildAfterRoleSwitch(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	builderCfg := &config.AgentConfig{Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"alpha/model-one"}}}
	execCfg := &config.AgentConfig{Name: "executor", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"beta/model-two"}}}
	a.SetAgentConfigs(map[string]*config.AgentConfig{"builder": builderCfg, "executor": execCfg})
	installRolePoolClient(t, a, "alpha/model-one", []string{"alpha/model-one"})

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	a.SetModelSwitchFactory(func(providerModel string, poolRefs []string, poolVariant string) (*llm.Client, string, int, error) {
		if providerModel == "alpha/model-one" {
			started <- struct{}{}
			<-release
		}
		return newRolePoolTestClient(t, providerModel, poolRefs, poolVariant), "model", 8192, nil
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	<-started

	if err := a.SwitchRole("executor"); err != nil {
		t.Fatalf("SwitchRole: %v", err)
	}
	close(release)
	if err := <-prewarmDone; err != nil {
		t.Fatalf("PrewarmModelPolicy: %v", err)
	}

	client, _, ref, _ := a.llmSnapshot()
	if ref != "beta/model-two" {
		t.Fatalf("ProviderModelRef = %q, want beta/model-two after stale prewarm", ref)
	}
	if a.mainModelPolicyDirty.Load() {
		t.Fatal("mainModelPolicyDirty = true after executor install")
	}
	ids, _, _ := poolModelIDs(t, client)
	if len(ids) != 1 || ids[0] != "beta/model-two" {
		t.Fatalf("final model pool = %#v, want executor chain", ids)
	}
}

func TestPrewarmModelPolicyDiscardsStaleBuildAfterModelSwitch(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("alpha/model-one")
	installRolePoolClient(t, a, "alpha/model-one", []string{"alpha/model-one"})

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	a.SetModelSwitchFactory(func(providerModel string, poolRefs []string, poolVariant string) (*llm.Client, string, int, error) {
		if providerModel == "alpha/model-one" {
			started <- struct{}{}
			<-release
		}
		return newRolePoolTestClient(t, providerModel, poolRefs, poolVariant), "model", 8192, nil
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	<-started

	if err := a.SwitchModel("beta/model-two"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	close(release)
	if err := <-prewarmDone; err != nil {
		t.Fatalf("PrewarmModelPolicy: %v", err)
	}

	client, _, ref, _ := a.llmSnapshot()
	if ref != "beta/model-two" {
		t.Fatalf("ProviderModelRef = %q, want beta/model-two after stale prewarm", ref)
	}
	if a.mainModelPolicyDirty.Load() {
		t.Fatal("mainModelPolicyDirty = true after model switch")
	}
	if ids, _, _ := poolModelIDs(t, client); len(ids) != 1 || ids[0] != "beta/model-two" {
		t.Fatalf("final model pool = %#v, want beta/model-two", ids)
	}
}

func TestPrewarmModelPolicyDiscardsStaleBuildAfterSameRefSwitch(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("sample/model")
	installRolePoolClient(t, a, "sample/model", []string{"sample/model"})

	staleClient := newRolePoolTestClient(t, "sample/model", []string{"sample/model"}, "")
	switchedClient := newRolePoolTestClient(t, "sample/model", []string{"sample/model"}, "")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	var builds atomic.Int32
	a.SetModelSwitchFactory(func(providerModel string, poolRefs []string, poolVariant string) (*llm.Client, string, int, error) {
		switch builds.Add(1) {
		case 1:
			started <- struct{}{}
			<-release
			return staleClient, "stale-model", 8192, nil
		case 2:
			return switchedClient, "switched-model", 8192, nil
		default:
			return nil, "", 0, fmt.Errorf("unexpected model factory call")
		}
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prewarm did not reach the blocked factory")
	}

	if err := a.SwitchModel("sample/model"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	close(release)
	released = true
	select {
	case err := <-prewarmDone:
		if err != nil {
			t.Fatalf("PrewarmModelPolicy: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("prewarm did not finish after releasing the factory")
	}

	client, _, _, _ := a.llmSnapshot()
	if client != switchedClient {
		t.Fatal("stale prewarm replaced the client installed by the same-ref switch")
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("modelSwitchFactory called %d times, want 2", got)
	}
}

func TestPrewarmModelPolicyDiscardsStaleBuildAfterRoleABA(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	builderCfg := &config.AgentConfig{Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"alpha/model-one"}}}
	plainCfg := &config.AgentConfig{Name: "plain", Mode: config.AgentModeMain}
	a.SetAgentConfigs(map[string]*config.AgentConfig{"builder": builderCfg, "plain": plainCfg})
	installRolePoolClient(t, a, "alpha/model-one", []string{"alpha/model-one"})

	staleClient := newRolePoolTestClient(t, "alpha/model-one", []string{"alpha/model-one"}, "")
	builderClient := newRolePoolTestClient(t, "alpha/model-one", []string{"alpha/model-one"}, "")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	var builds atomic.Int32
	a.SetModelSwitchFactory(func(string, []string, string) (*llm.Client, string, int, error) {
		switch builds.Add(1) {
		case 1:
			started <- struct{}{}
			<-release
			return staleClient, "stale-model", 8192, nil
		case 2:
			return builderClient, "builder-model", 8192, nil
		default:
			return nil, "", 0, fmt.Errorf("unexpected model factory call")
		}
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prewarm did not reach the blocked factory")
	}

	if err := a.SwitchRole("plain"); err != nil {
		t.Fatalf("SwitchRole(plain): %v", err)
	}
	if err := a.SwitchRole("builder"); err != nil {
		t.Fatalf("SwitchRole(builder): %v", err)
	}
	close(release)
	released = true
	select {
	case err := <-prewarmDone:
		if err != nil {
			t.Fatalf("PrewarmModelPolicy: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("prewarm did not finish after releasing the factory")
	}

	client, _, ref, _ := a.llmSnapshot()
	if client != builderClient || ref != "alpha/model-one" {
		t.Fatalf("final model = (%p, %q), want builder client %p at alpha/model-one", client, ref, builderClient)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("modelSwitchFactory called %d times, want 2", got)
	}
}

func TestPrewarmModelPolicyRetriesStaleFactoryErrorAfterRoleSwitch(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	builderCfg := &config.AgentConfig{Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"alpha/model-one"}}}
	plainCfg := &config.AgentConfig{Name: "plain", Mode: config.AgentModeMain}
	a.SetAgentConfigs(map[string]*config.AgentConfig{"builder": builderCfg, "plain": plainCfg})
	installRolePoolClient(t, a, "alpha/model-one", []string{"alpha/model-one"})

	replacement := newRolePoolTestClient(t, "alpha/model-one", nil, "")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	var builds atomic.Int32
	a.SetModelSwitchFactory(func(string, []string, string) (*llm.Client, string, int, error) {
		switch builds.Add(1) {
		case 1:
			started <- struct{}{}
			<-release
			return nil, "", 0, fmt.Errorf("stale role factory failure")
		case 2:
			return replacement, "plain-model", 8192, nil
		default:
			return nil, "", 0, fmt.Errorf("unexpected model factory call")
		}
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prewarm did not reach the blocked factory")
	}

	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- a.ensureMainModelPolicy()
	}()
	if err := a.SwitchRole("plain"); err != nil {
		t.Fatalf("SwitchRole(plain): %v", err)
	}
	close(release)
	released = true
	select {
	case err := <-prewarmDone:
		if err != nil {
			t.Fatalf("PrewarmModelPolicy returned stale factory error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("prewarm did not finish after releasing the factory")
	}
	select {
	case err := <-waiterDone:
		if err != nil {
			t.Fatalf("concurrent ensureMainModelPolicy returned stale factory error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent ensureMainModelPolicy did not finish after prewarm")
	}

	client, _, _, _ := a.llmSnapshot()
	if client != replacement {
		t.Fatal("prewarm did not install a client built for the current role")
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("modelSwitchFactory called %d times, want 2", got)
	}
	if a.mainModelPolicyDirty.Load() {
		t.Fatal("mainModelPolicyDirty = true after current-role rebuild")
	}
}

func TestPrewarmModelPolicyPreservesServiceTierChangedDuringBuild(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("sample/model")
	installRolePoolClient(t, a, "sample/model", []string{"sample/model"})

	replacement := newRolePoolTestClient(t, "sample/model", []string{"sample/model"}, "")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	a.SetModelSwitchFactory(func(string, []string, string) (*llm.Client, string, int, error) {
		started <- struct{}{}
		<-release
		return replacement, "model", 8192, nil
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prewarm did not reach the blocked factory")
	}

	a.handleTierCommand("/tier fast", true)
	close(release)
	released = true
	select {
	case err := <-prewarmDone:
		if err != nil {
			t.Fatalf("PrewarmModelPolicy: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("prewarm did not finish after releasing the factory")
	}

	if got := a.ServiceTier(); got != config.ServiceTierFast {
		t.Fatalf("ServiceTier() = %q, want %q after prewarm", got, config.ServiceTierFast)
	}
}

func TestPreparedModelSwitchPreservesServiceTierChangedDuringBuild(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.SetProviderModelRef("sample/model")
	installRolePoolClient(t, a, "sample/model", []string{"sample/model"})

	replacement := newRolePoolTestClient(t, "sample/model", []string{"sample/model"}, "")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	a.SetModelSwitchFactory(func(string, []string, string) (*llm.Client, string, int, error) {
		started <- struct{}{}
		<-release
		return replacement, "model", 8192, nil
	})

	switchDone := make(chan error, 1)
	go func() {
		switchDone <- a.SwitchModel("sample/model")
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("model switch did not reach the blocked factory")
	}

	a.handleTierCommand("/tier fast", true)
	close(release)
	released = true
	select {
	case err := <-switchDone:
		if err != nil {
			t.Fatalf("SwitchModel: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("model switch did not finish after releasing the factory")
	}

	client, _, _, _ := a.llmSnapshot()
	if client != replacement {
		t.Fatal("model switch did not install the prepared client")
	}
	if got := a.ServiceTier(); got != config.ServiceTierFast {
		t.Fatalf("ServiceTier() = %q, want %q after model switch", got, config.ServiceTierFast)
	}
}

func TestPrewarmModelPolicyRebuildsForRoleWithoutExplicitModel(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	builderCfg := &config.AgentConfig{Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"alpha/model-one", "alpha/model-two"}}}
	plainCfg := &config.AgentConfig{Name: "plain", Mode: config.AgentModeMain}
	a.SetAgentConfigs(map[string]*config.AgentConfig{"builder": builderCfg, "plain": plainCfg})
	installRolePoolClient(t, a, "alpha/model-one", []string{"alpha/model-one", "alpha/model-two"})

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var secondPool atomic.Value
	var builds atomic.Int32
	a.SetModelSwitchFactory(func(providerModel string, poolRefs []string, poolVariant string) (*llm.Client, string, int, error) {
		call := builds.Add(1)
		if call == 1 {
			started <- struct{}{}
			<-release
		} else {
			secondPool.Store(append([]string(nil), poolRefs...))
		}
		return newRolePoolTestClient(t, providerModel, poolRefs, poolVariant), "model", 8192, nil
	})

	prewarmDone := make(chan error, 1)
	go func() {
		prewarmDone <- a.PrewarmModelPolicy()
	}()
	<-started

	if err := a.SwitchRole("plain"); err != nil {
		t.Fatalf("SwitchRole: %v", err)
	}
	close(release)
	if err := <-prewarmDone; err != nil {
		t.Fatalf("PrewarmModelPolicy: %v", err)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("factory calls = %d, want 2 (stale build retried for new role)", got)
	}
	if got, _ := secondPool.Load().([]string); len(got) != 0 {
		t.Fatalf("rebuilt role pool = %#v, want empty for role without explicit models", got)
	}
	client, _, ref, _ := a.llmSnapshot()
	if ref != "alpha/model-one" {
		t.Fatalf("ProviderModelRef = %q, want alpha/model-one", ref)
	}
	if a.mainModelPolicyDirty.Load() {
		t.Fatal("mainModelPolicyDirty = true after rebuild")
	}
	if ids, _, _ := poolModelIDs(t, client); len(ids) != 1 || ids[0] != "alpha/model-one" {
		t.Fatalf("final model pool = %#v, want single primary without old role fallbacks", ids)
	}
}

func TestCurrentRateLimitSnapshotHidesNonCodexProvider(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.globalConfig = &config.Config{Providers: map[string]config.ProviderConfig{
		"sample": {Type: config.ProviderTypeChatCompletions},
	}}
	a.SetProviderModelRef("sample/model-a")
	a.rateLimitSnaps = map[string]*ratelimit.KeyRateLimitSnapshot{
		"sample": {
			Provider:   "sample",
			CapturedAt: time.Now(),
			Primary:    &ratelimit.RateLimitWindow{UsedPct: 100},
		},
	}

	if got := a.CurrentRateLimitSnapshot(); got != nil {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want nil for non-codex provider", got)
	}
}

func TestCurrentRateLimitSnapshotDoesNotReuseProviderCacheAcrossSwitchBack(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.globalConfig = &config.Config{Providers: map[string]config.ProviderConfig{
		"sample": {Type: config.ProviderTypeResponses, Preset: config.ProviderPresetCodex},
		"other":  {Type: config.ProviderTypeChatCompletions},
	}}
	snap := &ratelimit.KeyRateLimitSnapshot{
		Provider:   "sample",
		CapturedAt: time.Now(),
		Primary:    &ratelimit.RateLimitWindow{UsedPct: 88},
	}
	a.rateLimitSnaps = map[string]*ratelimit.KeyRateLimitSnapshot{"sample": snap}

	a.SetProviderModelRef("sample/model-a")
	if got := a.CurrentRateLimitSnapshot(); got != nil {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want nil without current-key snapshot", got)
	}

	a.llmMu.Lock()
	a.providerModelRef = "other/model-b"
	a.runningModelRef = "other/model-b"
	a.llmMu.Unlock()
	if got := a.CurrentRateLimitSnapshot(); got != nil {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want nil after switching to non-codex provider", got)
	}

	a.llmMu.Lock()
	a.providerModelRef = "sample/model-c"
	a.runningModelRef = "sample/model-c"
	a.llmMu.Unlock()
	if got := a.CurrentRateLimitSnapshot(); got != nil {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want nil after switching back without current-key snapshot", got)
	}
}

func TestCurrentRateLimitSnapshotFallsBackToCurrentOAuthKeySnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.globalConfig = &config.Config{Providers: map[string]config.ProviderConfig{
		"openai": {
			Type:   config.ProviderTypeChatCompletions,
			Preset: config.ProviderPresetCodex,
			Models: map[string]config.ModelConfig{
				"gpt-5.5": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		},
	}}
	snap := &ratelimit.KeyRateLimitSnapshot{
		Provider:   "openai",
		CapturedAt: time.Now(),
		Primary:    &ratelimit.RateLimitWindow{UsedPct: 73},
	}
	providerCfg := llm.NewProviderConfig("openai", a.globalConfig.Providers["openai"], []string{"oauth-key-1", "oauth-key-2"})
	providerCfg.UpdateKeySnapshot("oauth-key-2", snap)
	providerCfg.MarkCooldown("oauth-key-1", time.Minute)
	if selected, _, err := providerCfg.SelectKeyWithContext(context.Background()); err != nil {
		t.Fatalf("SelectKeyWithContext: %v", err)
	} else if selected != "oauth-key-2" {
		t.Fatalf("selected key = %q, want oauth-key-2", selected)
	}
	a.llmClient = llm.NewClient(providerCfg, stubProvider{}, "gpt-5.5", 1024, "")
	a.SetProviderModelRef("openai/gpt-5.5")

	if got := a.CurrentRateLimitSnapshot(); got != snap {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want selected-key snapshot %#v", got, snap)
	}
}

func TestSwitchModelKeepsStoredRateLimitSnapshotsAcrossProviders(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.globalConfig = &config.Config{Providers: map[string]config.ProviderConfig{
		"sample":  {Type: config.ProviderTypeResponses, Preset: config.ProviderPresetCodex},
		"wsocket": {Type: config.ProviderTypeChatCompletions},
	}}
	snap := &ratelimit.KeyRateLimitSnapshot{
		Provider:   "sample",
		CapturedAt: time.Now(),
		Primary:    &ratelimit.RateLimitWindow{UsedPct: 100},
	}
	a.rateLimitSnaps = map[string]*ratelimit.KeyRateLimitSnapshot{"sample": snap}
	a.SetProviderModelRef("sample/model-a")

	replacement := newTestLLMClient()
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "wsocket/gpt-5.5" {
			t.Fatalf("providerModel = %q, want wsocket/gpt-5.5", providerModel)
		}
		return replacement, "gpt-5.5", 16384, nil
	})

	if err := a.SwitchModel("wsocket/gpt-5.5"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if got := a.CurrentRateLimitSnapshot(); got != nil {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want nil after switching away from codex provider", got)
	}
	if got := a.rateLimitSnaps["sample"]; got != snap {
		t.Fatalf("stored sample snapshot = %#v, want %#v", got, snap)
	}

	foundRateClear := false
	for {
		select {
		case evt := <-a.Events():
			switch e := evt.(type) {
			case RateLimitUpdatedEvent:
				if e.Snapshot == nil {
					foundRateClear = true
				}
			}
		default:
			if foundRateClear {
				t.Fatal("did not expect RateLimitUpdatedEvent with nil snapshot on model switch")
			}
			return
		}
	}
}

func TestEnsureMainModelPolicyKeepsRateLimitSnapshotWithinSameProvider(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.globalConfig = &config.Config{Providers: map[string]config.ProviderConfig{
		"oauth": {Type: config.ProviderTypeResponses, Preset: config.ProviderPresetCodex},
	}}
	a.SetProviderModelRef("oauth/model-a")
	snap := &ratelimit.KeyRateLimitSnapshot{
		Provider:   "oauth",
		CapturedAt: time.Now(),
		Primary:    &ratelimit.RateLimitWindow{UsedPct: 90},
	}
	a.rateLimitSnaps = map[string]*ratelimit.KeyRateLimitSnapshot{"oauth": snap}

	replacement := newTestLLMClient()
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "oauth/model-b" {
			t.Fatalf("providerModel = %q, want oauth/model-b", providerModel)
		}
		return replacement, "model-b", 16384, nil
	})

	if err := a.SwitchModel("oauth/model-b"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if got := a.CurrentRateLimitSnapshot(); got != nil {
		t.Fatalf("CurrentRateLimitSnapshot() = %#v, want nil without current-key snapshot", got)
	}

	for {
		select {
		case evt := <-a.Events():
			switch e := evt.(type) {
			case RateLimitUpdatedEvent:
				if e.Snapshot == nil {
					t.Fatal("did not expect nil RateLimitUpdatedEvent when provider stays the same")
				}
			}
		default:
			return
		}
	}
}

func newTestMainAgent(t *testing.T, projectRoot string) *MainAgent {
	return newTestMainAgentWithConfig(t, projectRoot, &config.Config{}, nil)
}

// newTestMainAgentWithConfig keeps the shared helper's wiring while letting a
// test exercise constructor-time config snapshots.
func newTestMainAgentWithConfig(t *testing.T, projectRoot string, globalCfg, projectCfg *config.Config) *MainAgent {
	t.Helper()
	sessionDir := filepath.Join(projectRoot, ".chord", "sessions", "test")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	a := NewMainAgent(
		context.Background(),
		newTestLLMClient(),
		ctxmgr.NewManager(8192, 0),
		tools.NewRegistry(),
		&hook.NoopEngine{},
		sessionDir,
		"test-model",
		projectRoot,
		projectRoot,
		globalCfg,
		projectCfg,
		mcp.ClientInfo{Name: "chord-test", Version: "test"},
		newAgentTestPathLocator(projectRoot),
	)
	// done is registered unconditionally in production (wireMainAgentRuntime),
	// and loop entry depends on it being registered even though it only joins
	// the tool surface while a loop runs. Mirror that here so loop-facing tests
	// see the same availability the runtime gives them.
	a.tools.Register(tools.NewDoneTool())
	a.startPersistLoop()
	if a.usageLedger == nil {
		t.Fatal("NewMainAgent should initialize usageLedger for tests")
	}
	registerTestMainAgentCleanup(t, a)
	return a
}

func TestCallLLMDropsOrphanToolResultsBeforeRequest(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{
			"model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"test-key"})
	provider := &captureMessagesProvider{}
	a.llmClient = llm.NewClient(providerCfg, provider, "model", 1024, "")
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()

	_, err := a.callLLMForRequest(context.Background(), llmRequestInput{Messages: []message.Message{
		{Role: "user", Content: "continue"},
		{Role: "tool", ToolCallID: "missing", Content: "orphan result"},
	}}, 0)
	if err != nil {
		t.Fatalf("callLLM: %v", err)
	}
	for _, msg := range provider.messages {
		if msg.Role == "tool" && msg.ToolCallID == "missing" {
			t.Fatalf("orphan tool result was sent to provider: %#v", provider.messages)
		}
	}
}

func TestSwitchModelAcceptsInlineVariant(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetProviderModelRef("sample/model-a")

	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model-b": {
				Limit: config.ModelLimit{Context: 16384, Output: 2048},
				Variants: map[string]config.ModelVariant{
					"high": {Reasoning: &config.ReasoningConfig{Effort: "high"}},
				},
			},
		},
	}, []string{"test-key"})
	client := llm.NewClient(providerCfg, stubProvider{}, "model-b", 2048, "")

	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "sample/model-b@high" {
			t.Fatalf("providerModel = %q, want sample/model-b@high", providerModel)
		}
		client.SetVariant("high")
		return client, "model-b", 16384, nil
	})

	if err := a.SwitchModel("sample/model-b@high"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if got := a.ProviderModelRef(); got != "sample/model-b@high" {
		t.Fatalf("ProviderModelRef = %q, want sample/model-b@high", got)
	}
	if got := a.RunningVariant(); got != "high" {
		t.Fatalf("RunningVariant = %q, want high", got)
	}
}

func TestSwitchModelIgnoresUndefinedInlineVariant(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetProviderModelRef("sample/model-a")

	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model-b": {
				Limit: config.ModelLimit{Context: 16384, Output: 2048},
				Variants: map[string]config.ModelVariant{
					"high": {Reasoning: &config.ReasoningConfig{Effort: "high"}},
				},
			},
		},
	}, []string{"test-key"})
	client := llm.NewClient(providerCfg, stubProvider{}, "model-b", 2048, "")

	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "sample/model-b@missing" {
			t.Fatalf("providerModel = %q, want sample/model-b@missing", providerModel)
		}
		client.SetVariant("missing")
		return client, "model-b", 16384, nil
	})

	if err := a.SwitchModel("sample/model-b@missing"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if got := a.ProviderModelRef(); got != "sample/model-b" {
		t.Fatalf("ProviderModelRef = %q, want sample/model-b", got)
	}
	if got := a.RunningVariant(); got != "" {
		t.Fatalf("RunningVariant = %q, want empty", got)
	}
	if got := a.RunningModelRef(); got != "sample/model-b" {
		t.Fatalf("RunningModelRef = %q, want sample/model-b", got)
	}
}

func TestSwitchModelPropagatesCurrentSessionIDToNewClient(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetProviderModelRef("sample/model-a")

	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model-b": {
				Limit: config.ModelLimit{Context: 16384, Output: 2048},
			},
		},
	}, []string{"test-key"})
	providerImpl := &stubProvider{}
	client := llm.NewClient(providerCfg, providerImpl, "model-b", 2048, "")

	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "sample/model-b" {
			t.Fatalf("providerModel = %q, want sample/model-b", providerModel)
		}
		return client, "model-b", 16384, nil
	})

	if err := a.SwitchModel("sample/model-b"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if got := client.SessionKey(); got != "test" {
		t.Fatalf("client sessionID = %q, want test", got)
	}
}

func TestSwitchModelRefreshesMainEditApplyPatchToolDefinitions(t *testing.T) {
	tests := []struct {
		name            string
		initialModel    string
		initialWantTool string
		targetRef       string
		targetModel     string
		targetWantTool  string
	}{
		{
			name:            "gpt to claude",
			initialModel:    "gpt-5.5",
			initialWantTool: tools.NameApplyPatch,
			targetRef:       "sample/claude-sonnet-4",
			targetModel:     "claude-sonnet-4",
			targetWantTool:  tools.NameEdit,
		},
		{
			name:            "claude to gpt",
			initialModel:    "claude-sonnet-4",
			initialWantTool: tools.NameEdit,
			targetRef:       "sample/gpt-5.5",
			targetModel:     "gpt-5.5",
			targetWantTool:  tools.NameApplyPatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projectRoot := t.TempDir()
			a := newTestMainAgent(t, projectRoot)
			a.markAgentsMDReady()
			a.MarkSkillsReady()
			a.markMCPReady()
			a.tools.Register(tools.ApplyPatchTool{})
			a.tools.Register(tools.EditTool{})
			a.ruleset = permission.Ruleset{
				{Permission: tools.NameApplyPatch, Pattern: "*", Action: permission.ActionAllow},
				{Permission: tools.NameEdit, Pattern: "*", Action: permission.ActionAllow},
			}
			a.llmMu.Lock()
			a.modelName = tt.initialModel
			a.llmMu.Unlock()
			// The tool surface is resolved from the client-bound primary model
			// (compat + inference); mirror production by binding a client whose
			// primary model matches the initial model.
			a.llmClient = llm.NewClient(
				llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions}, []string{"test-key"}),
				stubProvider{}, tt.initialModel, 2048, "",
			)

			if err := a.ensureSessionBuilt(context.Background()); err != nil {
				t.Fatalf("initial ensureSessionBuilt: %v", err)
			}
			assertOnlyEditApplyPatchTool(t, a.mainLLMToolDefinitions(), tt.initialWantTool)

			providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions}, []string{"test-key"})
			client := llm.NewClient(providerCfg, stubProvider{}, tt.targetModel, 2048, "")
			a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
				if providerModel != tt.targetRef {
					t.Fatalf("providerModel = %q, want %s", providerModel, tt.targetRef)
				}
				return client, tt.targetModel, 16384, nil
			})

			if err := a.SwitchModel(tt.targetRef); err != nil {
				t.Fatalf("SwitchModel: %v", err)
			}
			if !a.surfaceDirty.Load() {
				t.Fatal("model switch should mark tool surface dirty")
			}
			assertOnlyEditApplyPatchTool(t, a.mainLLMToolDefinitions(), tt.targetWantTool)
			if err := a.ensureSessionBuilt(context.Background()); err != nil {
				t.Fatalf("ensureSessionBuilt after switch: %v", err)
			}
			assertOnlyEditApplyPatchTool(t, a.mainLLMToolDefinitions(), tt.targetWantTool)
		})
	}
}

func TestLazyMainModelPolicyRefreshesEditApplyPatchToolsBeforeRequest(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	a.tools.Register(tools.ApplyPatchTool{})
	a.tools.Register(tools.EditTool{})
	a.ruleset = permission.Ruleset{
		{Permission: tools.NameApplyPatch, Pattern: "*", Action: permission.ActionAllow},
		{Permission: tools.NameEdit, Pattern: "*", Action: permission.ActionAllow},
	}
	a.llmMu.Lock()
	a.modelName = "gpt-5.5"
	a.providerModelRef = "sample/gpt-5.5"
	a.runningModelRef = "sample/gpt-5.5"
	a.llmMu.Unlock()
	// The tool surface resolves from the client-bound primary model; bind a
	// gpt-5.5 client so inference matches the modelName set above.
	a.llmClient = llm.NewClient(
		llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions}, []string{"test-key"}),
		stubProvider{}, "gpt-5.5", 2048, "",
	)

	if err := a.ensureSessionBuilt(context.Background()); err != nil {
		t.Fatalf("initial ensureSessionBuilt: %v", err)
	}
	if !hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameApplyPatch) || hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameEdit) {
		t.Fatalf("initial tool definitions = %v, want patch only", toolDefinitionNames(a.mainLLMToolDefinitions()))
	}

	provider := &captureMessagesProvider{}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions}, []string{"test-key"})
	client := llm.NewClient(providerCfg, provider, "claude-sonnet-4", 2048, "")
	a.SetProviderModelRef("sample/claude-sonnet-4")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "sample/claude-sonnet-4" {
			t.Fatalf("providerModel = %q, want sample/claude-sonnet-4", providerModel)
		}
		return client, "claude-sonnet-4", 16384, nil
	})

	if _, err := a.callLLMForRequest(context.Background(), llmRequestInput{Messages: []message.Message{{Role: message.RoleUser, Content: "hi"}}}, 0); err != nil {
		t.Fatalf("callLLM: %v", err)
	}
	if hasToolDefinition(provider.tools, tools.NameApplyPatch) || !hasToolDefinition(provider.tools, tools.NameEdit) {
		t.Fatalf("request tool definitions = %v, want edit only", toolDefinitionNames(provider.tools))
	}
}

func assertOnlyEditApplyPatchTool(t *testing.T, defs []message.ToolDefinition, want string) {
	t.Helper()
	hasPatch := hasToolDefinition(defs, tools.NameApplyPatch)
	hasEdit := hasToolDefinition(defs, tools.NameEdit)
	switch want {
	case tools.NameApplyPatch:
		if !hasPatch || hasEdit {
			t.Fatalf("tool definitions = %v, want patch only", toolDefinitionNames(defs))
		}
	case tools.NameEdit:
		if hasPatch || !hasEdit {
			t.Fatalf("tool definitions = %v, want edit only", toolDefinitionNames(defs))
		}
	default:
		t.Fatalf("unsupported wanted edit tool %q", want)
	}
}

func TestSwitchRoleAppliesMainRoleModelImmediately(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {
			Name:   "builder",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"default": {"build/one", "build/two"}},
		},
		"executor": {
			Name:   "executor",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"default": {"exec/one", "exec/two"}},
		},
	})
	a.SetProviderModelRef("build/one")
	a.llmMu.Lock()
	a.runningModelRef = "build/one"
	a.llmMu.Unlock()

	buildClient := newRoleSwitchClient(t, "build", "one", 8192, "build-key")
	execClient := newRoleSwitchClient(t, "exec", "one", 16384, "exec-key")
	var seen []string
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		seen = append(seen, providerModel)
		switch providerModel {
		case "exec/one":
			return execClient, "one", 16384, nil
		case "build/one":
			return buildClient, "one", 8192, nil
		default:
			t.Fatalf("unexpected providerModel %q", providerModel)
			return nil, "", 0, nil
		}
	})

	if err := a.switchRole("executor"); err != nil {
		t.Fatalf("switchRole: %v", err)
	}
	if got := a.ProviderModelRef(); got != "exec/one" {
		t.Fatalf("ProviderModelRef = %q, want exec/one", got)
	}
	if got := a.RunningModelRef(); got != "exec/one" {
		t.Fatalf("RunningModelRef = %q, want exec/one", got)
	}
	if got := a.CurrentRoleModelRefs(); len(got) != 2 || got[0] != "exec/one" || got[1] != "exec/two" {
		t.Fatalf("CurrentRoleModelRefs = %#v, want exec models", got)
	}
	if a.mainModelPolicyDirty.Load() {
		t.Fatal("mainModelPolicyDirty = true, want false after immediate role model apply")
	}
	if len(seen) != 1 || seen[0] != "exec/one" {
		t.Fatalf("modelSwitchFactory calls = %#v, want [exec/one]", seen)
	}
	if confirmed, total := a.KeyStats(); confirmed != 1 || total != 1 {
		t.Fatalf("KeyStats = %d/%d, want 1/1 for executor provider", confirmed, total)
	}

	foundRunning := false
	for {
		select {
		case evt := <-a.Events():
			switch e := evt.(type) {
			case RunningModelChangedEvent:
				if e.ProviderModelRef == "exec/one" && e.RunningModelRef == "exec/one" {
					foundRunning = true
				}
			}
		default:
			if !foundRunning {
				t.Fatal("missing RunningModelChangedEvent for role model apply")
			}
			return
		}
	}
}

func TestSetCurrentModelPoolRebuildsClientWhenSelectedVariantNotInNewPool(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	cfg := &config.AgentConfig{
		Name:    "builder",
		Mode:    config.AgentModeMain,
		Variant: "high",
		Models: map[string][]string{
			"default": {"provider-x/model-x"},
			"alt":     {"provider-x/model-x@balanced"},
		},
	}
	a.SetAgentConfigs(map[string]*config.AgentConfig{"builder": cfg})
	policy := NewRuntimeModelPoolPolicy()
	policy.SetCurrentModelPool("default")
	a.SetModelPoolPolicy(policy, "")
	a.SetProviderModelRef("provider-x/model-x@high")

	providerCfg := llm.NewProviderConfig("provider-x", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model-x": {
				Limit: config.ModelLimit{Context: 8192, Output: 1024},
				Variants: map[string]config.ModelVariant{
					"balanced": {Reasoning: &config.ReasoningConfig{Effort: "medium"}},
				},
			},
		},
	}, []string{"key-x"})
	client := llm.NewClient(providerCfg, stubProvider{}, "model-x", 1024, "")
	var factoryCalls []string
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		factoryCalls = append(factoryCalls, providerModel)
		if providerModel != "provider-x/model-x@balanced" {
			t.Fatalf("providerModel = %q, want provider-x/model-x@balanced", providerModel)
		}
		client.SetVariant("balanced")
		return client, "model-x", 8192, nil
	})

	if err := a.setCurrentModelPool("alt"); err != nil {
		t.Fatalf("setCurrentModelPool: %v", err)
	}
	if len(factoryCalls) != 1 {
		t.Fatalf("factory calls = %d, want 1", len(factoryCalls))
	}
	if got := a.ProviderModelRef(); got != "provider-x/model-x@balanced" {
		t.Fatalf("ProviderModelRef = %q, want provider-x/model-x@balanced", got)
	}
	if got := a.RunningVariant(); got != "balanced" {
		t.Fatalf("RunningVariant = %q, want balanced", got)
	}
}

func TestSetCurrentModelPoolRebuildsClientWhenSelectedModelExistsInNewPool(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	cfg := &config.AgentConfig{
		Name: "builder",
		Mode: config.AgentModeMain,
		Models: map[string][]string{
			"single": {"provider-x/model-x"},
			"multi":  {"provider-x/model-x", "provider-y/model-y", "provider-z/model-z"},
		},
	}
	a.SetAgentConfigs(map[string]*config.AgentConfig{"builder": cfg})
	policy := NewRuntimeModelPoolPolicy()
	policy.SetCurrentModelPool("single")
	a.SetModelPoolPolicy(policy, "")

	providers := map[string]*llm.ProviderConfig{
		"provider-x": llm.NewProviderConfig("provider-x", config.ProviderConfig{
			Type: config.ProviderTypeChatCompletions,
			Models: map[string]config.ModelConfig{
				"model-x": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"key-x"}),
		"provider-y": llm.NewProviderConfig("provider-y", config.ProviderConfig{
			Type: config.ProviderTypeChatCompletions,
			Models: map[string]config.ModelConfig{
				"model-y": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"key-y"}),
		"provider-z": llm.NewProviderConfig("provider-z", config.ProviderConfig{
			Type: config.ProviderTypeChatCompletions,
			Models: map[string]config.ModelConfig{
				"model-z": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"key-z"}),
	}
	providers["provider-x"].MarkCooldown("key-x", time.Minute)
	impls := map[string]llm.Provider{
		"provider-x": stubProvider{err: &llm.APIError{StatusCode: 429, Message: "rate limited"}},
		"provider-y": stubProvider{response: &message.Response{Content: "from fallback", StopReason: "stop"}},
		"provider-z": stubProvider{response: &message.Response{Content: "unused", StopReason: "stop"}},
	}

	var factoryCalls []string
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		factoryCalls = append(factoryCalls, providerModel)
		roleModels := a.CurrentRoleModelRefs()
		pool := make([]llm.FallbackModel, 0, len(roleModels))
		selectedIdx := -1
		for _, ref := range roleModels {
			baseRef, variant := config.ParseModelRef(ref)
			providerName, modelID, ok := strings.Cut(baseRef, "/")
			if !ok {
				t.Fatalf("invalid test model ref %q", ref)
			}
			prov := providers[providerName]
			if prov == nil {
				t.Fatalf("missing test provider %q", providerName)
			}
			entry := llm.FallbackModel{
				ProviderConfig: prov,
				ProviderImpl:   impls[providerName],
				ModelID:        modelID,
				MaxTokens:      1024,
				ContextLimit:   8192,
				Variant:        variant,
			}
			if config.NormalizeModelRef(ref) == config.NormalizeModelRef(providerModel) && selectedIdx < 0 {
				selectedIdx = len(pool)
			}
			pool = append(pool, entry)
		}
		if selectedIdx < 0 {
			selectedIdx = 0
		}
		selected := pool[selectedIdx]
		client := llm.NewClient(selected.ProviderConfig, selected.ProviderImpl, selected.ModelID, selected.MaxTokens, "")
		client.SetModelPool(pool, selectedIdx)
		return client, selected.ModelID, selected.ContextLimit, nil
	})

	if err := a.ApplyInitialModel("provider-x/model-x"); err != nil {
		t.Fatalf("ApplyInitialModel: %v", err)
	}
	if got := len(factoryCalls); got != 1 {
		t.Fatalf("factory calls after initial model = %d, want 1", got)
	}

	if err := a.setCurrentModelPool("multi"); err != nil {
		t.Fatalf("setCurrentModelPool: %v", err)
	}
	if got := len(factoryCalls); got != 2 {
		t.Fatalf("factory calls after pool switch = %d, want 2", got)
	}
	if got := factoryCalls[1]; got != "provider-x/model-x" {
		t.Fatalf("pool switch rebuilt selected model %q, want provider-x/model-x", got)
	}
	if got := a.llmClient.ContextLimitForModelRef("provider-y/model-y"); got != 8192 {
		t.Fatalf("rebuilt client missing fallback model context limit = %d, want 8192", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := a.llmClient.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hello"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream after pool switch: %v", err)
	}
	if resp == nil || resp.Content != "from fallback" {
		t.Fatalf("CompleteStream response = %#v, want fallback response", resp)
	}
	if st := a.llmClient.LastCallStatus(); st.RunningModelRef != "provider-y/model-y" {
		t.Fatalf("RunningModelRef = %q, want provider-y/model-y", st.RunningModelRef)
	}
}

func TestAvailableRolesSortsCustomMainRolesDeterministically(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain},
		"planner":  {Name: "planner", Mode: config.AgentModeMain},
		"zeta":     {Name: "zeta", Mode: config.AgentModeMain},
		"alpha":    {Name: "alpha", Mode: config.AgentModeMain},
		"reviewer": {Name: "reviewer", Mode: config.AgentModeMain},
		"worker":   {Name: "worker", Mode: "subagent", Models: map[string][]string{"default": {"worker/one"}}},
	})

	got := a.AvailableRoles()
	want := []string{"builder", "alpha", "planner", "reviewer", "zeta"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("AvailableRoles = %#v, want %#v", got, want)
	}
}

func TestSwitchRoleAppliesRoleModelWithoutToast(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"build/one"}}},
		"executor": {Name: "executor", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"exec/one"}}},
	})
	a.SetProviderModelRef("build/one")

	execClient := newRoleSwitchClient(t, "exec", "one", 16384, "exec-key")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/one" {
			t.Fatalf("providerModel = %q, want exec/one", providerModel)
		}
		return execClient, "one", 16384, nil
	})

	a.SwitchRole("executor")

	seenRunning := false
	for {
		select {
		case evt := <-a.Events():
			switch e := evt.(type) {
			case RunningModelChangedEvent:
				if e.ProviderModelRef == "exec/one" && e.RunningModelRef == "exec/one" {
					seenRunning = true
				}
			case ToastEvent:
				t.Fatalf("unexpected toast during role switch: %#v", e)
			}
		default:
			if !seenRunning {
				t.Fatal("missing RunningModelChangedEvent for SwitchRole")
			}
			if got := a.ProviderModelRef(); got != "exec/one" {
				t.Fatalf("ProviderModelRef = %q, want exec/one", got)
			}
			return
		}
	}
}

func TestSwitchRoleRefreshesPermissionDependentToolSurface(t *testing.T) {
	a := newReadyTestMainAgent(t)
	a.tools.Register(tools.ReadTool{})
	a.tools.Register(tools.GrepTool{})
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain, Permission: parsePermissionNode(t, "read: allow\ngrep: deny\n")},
		"reviewer": {Name: "reviewer", Mode: config.AgentModeMain, Permission: parsePermissionNode(t, "read: deny\ngrep: allow\n")},
	})
	if ruleset := a.effectiveRuleset(); !ruleset.IsDisabled(tools.NameGrep) || ruleset.IsDisabled(tools.NameRead) {
		t.Fatalf("builder ruleset = %#v, want read allowed and grep denied", ruleset)
	}
	if err := a.ensureSessionBuilt(context.Background()); err != nil {
		t.Fatalf("initial ensureSessionBuilt: %v", err)
	}
	if !hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameRead) || hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameGrep) {
		t.Fatalf("initial tool definitions = %v, want read only", toolDefinitionNames(a.mainLLMToolDefinitions()))
	}

	if err := a.switchRole("reviewer"); err != nil {
		t.Fatalf("switchRole: %v", err)
	}
	if a.sessionBuilt.Load() || !a.surfaceDirty.Load() {
		t.Fatalf("role switch surface state: sessionBuilt=%v surfaceDirty=%v", a.sessionBuilt.Load(), a.surfaceDirty.Load())
	}
	if err := a.ensureSessionBuilt(context.Background()); err != nil {
		t.Fatalf("ensureSessionBuilt after role switch: %v", err)
	}
	if hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameRead) || !hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameGrep) {
		t.Fatalf("reviewer tool definitions = %v, want grep only", toolDefinitionNames(a.mainLLMToolDefinitions()))
	}
}

func TestSwitchRoleEmitsRoleChangedEvent(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"build/one"}}},
		"executor": {Name: "executor", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"exec/one"}}},
	})
	a.SetProviderModelRef("build/one")

	execClient := newRoleSwitchClient(t, "exec", "one", 16384, "exec-key")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/one" {
			t.Fatalf("providerModel = %q, want exec/one", providerModel)
		}
		return execClient, "one", 16384, nil
	})

	a.SwitchRole("executor")

	seenRoleChanged := false
	for {
		select {
		case evt := <-a.Events():
			switch e := evt.(type) {
			case RoleChangedEvent:
				if e.Role == "executor" {
					seenRoleChanged = true
				}
			}
		default:
			if !seenRoleChanged {
				t.Fatal("missing RoleChangedEvent for SwitchRole")
			}
			if got := a.CurrentRole(); got != "executor" {
				t.Fatalf("CurrentRole = %q, want executor", got)
			}
			return
		}
	}
}

func TestSwitchRoleModelApplyFailureLeavesRoleUntouched(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"build/one"}}},
		"executor": {Name: "executor", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"exec/one"}}},
	})
	a.SetProviderModelRef("build/one")
	a.llmMu.Lock()
	a.runningModelRef = "build/one"
	a.llmMu.Unlock()

	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		return nil, "", 0, fmt.Errorf("model %q unavailable", providerModel)
	})

	err := a.SwitchRole("executor")
	if err == nil || !strings.Contains(err.Error(), `apply role "executor" model "exec/one"`) {
		t.Fatalf("SwitchRole error = %v, want apply role executor model exec/one failure", err)
	}
	if got := a.CurrentRole(); got != "builder" {
		t.Fatalf("CurrentRole = %q, want builder (unchanged after failed role model apply)", got)
	}
	if got := a.ProviderModelRef(); got != "build/one" {
		t.Fatalf("ProviderModelRef = %q, want build/one", got)
	}
	if got := a.RunningModelRef(); got != "build/one" {
		t.Fatalf("RunningModelRef = %q, want build/one", got)
	}
	for _, evt := range drainAgentEvents(a.outputCh) {
		switch evt.(type) {
		case RoleChangedEvent:
			t.Fatal("RoleChangedEvent emitted for a failed role model apply")
		case RunningModelChangedEvent:
			t.Fatal("RunningModelChangedEvent emitted for a failed role model apply")
		}
	}
}

func TestSwitchRoleRejectsUnknownRoleWithoutEvent(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"build/one"}}},
		"executor": {Name: "executor", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"exec/one"}}},
	})

	err := a.SwitchRole("ghost")
	if err == nil || !strings.Contains(err.Error(), `unknown role "ghost"`) {
		t.Fatalf("SwitchRole error = %v, want unknown role", err)
	}
	if got := a.CurrentRole(); got != "builder" {
		t.Fatalf("CurrentRole = %q, want builder (unchanged)", got)
	}
	for _, evt := range drainAgentEvents(a.outputCh) {
		if _, ok := evt.(RoleChangedEvent); ok {
			t.Fatal("RoleChangedEvent emitted for a failed SwitchRole")
		}
	}
}

func TestSwitchRoleRejectsSubAgentOnlyRoleWithoutEvent(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {Name: "builder", Mode: config.AgentModeMain},
		"worker":  {Name: "worker", Mode: "subagent"},
	})

	err := a.SwitchRole("worker")
	if err == nil || !strings.Contains(err.Error(), `role "worker" is not available`) {
		t.Fatalf("SwitchRole error = %v, want role not available", err)
	}
	if got := a.CurrentRole(); got != "builder" {
		t.Fatalf("CurrentRole = %q, want builder (unchanged)", got)
	}
	for _, evt := range drainAgentEvents(a.outputCh) {
		if _, ok := evt.(RoleChangedEvent); ok {
			t.Fatal("RoleChangedEvent emitted for a failed SwitchRole")
		}
	}
}

func TestSwitchRoleUsesAgentVariantForMainRoleModel(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"build/one"}}},
		"executor": {
			Name:    "executor",
			Mode:    config.AgentModeMain,
			Models:  map[string][]string{"default": {"exec/one"}},
			Variant: "high",
		},
	})

	execClient := newRoleSwitchClient(t, "exec", "one", 16384, "exec-key")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/one@high" {
			t.Fatalf("providerModel = %q, want exec/one@high", providerModel)
		}
		execClient.SetVariant("high")
		return execClient, "one", 16384, nil
	})

	if err := a.switchRole("executor"); err != nil {
		t.Fatalf("switchRole: %v", err)
	}
	if got := a.ProviderModelRef(); got != "exec/one@high" {
		t.Fatalf("ProviderModelRef = %q, want exec/one@high", got)
	}
	if got := a.RunningVariant(); got != "high" {
		t.Fatalf("RunningVariant = %q, want high", got)
	}
}

func TestSwitchRoleWithNoModelsLeavesSelectedModelUntouchedAndDefersPolicy(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder":  {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"build/one"}}},
		"reviewer": {Name: "reviewer", Mode: config.AgentModeMain},
	})
	a.SetProviderModelRef("build/one")
	a.llmMu.Lock()
	a.runningModelRef = "build/one"
	a.llmMu.Unlock()

	called := false
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		called = true
		return newRoleSwitchClient(t, "build", "one", 8192, "build-key"), "one", 8192, nil
	})

	if err := a.switchRole("reviewer"); err != nil {
		t.Fatalf("switchRole: %v", err)
	}
	if called {
		t.Fatal("modelSwitchFactory called for role without explicit models")
	}
	if got := a.ProviderModelRef(); got != "build/one" {
		t.Fatalf("ProviderModelRef = %q, want build/one", got)
	}
	if !a.mainModelPolicyDirty.Load() {
		t.Fatal("mainModelPolicyDirty = false, want true when role has no explicit models")
	}
}

func TestRunningModelRefAndKeyStatsFollowFocusedSubAgent(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.SetProviderModelRef("mainp/mainm")
	// Match production: SetProviderModelRef does not rewrite an already-set runningModelRef from NewMainAgent.
	a.llmMu.Lock()
	a.runningModelRef = "mainp/mainm"
	a.llmMu.Unlock()

	subProv := llm.NewProviderConfig("subp", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"subm": {Limit: config.ModelLimit{Context: 100, Output: 10}},
		},
	}, []string{"k1", "k2", "k3"})
	subClient := llm.NewClient(subProv, stubProvider{}, "subm", 10, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sub := &SubAgent{
		instanceID: "sub-1",
		llmClient:  subClient,
		parent:     a,
		parentCtx:  context.Background(),
		cancel:     cancel,
		recovery:   a.recoveryManager(),
		ctxMgr:     ctxmgr.NewManager(100, 0),
		turn: &Turn{
			ID:              1,
			Ctx:             ctx,
			Cancel:          cancel,
			PendingToolMeta: make(map[string]PendingToolCall),
		},
	}
	a.subs.mu.Lock()
	a.subs.subAgents["sub-1"] = sub
	a.subs.mu.Unlock()
	a.focusedAgent.Store(sub)

	if got := a.RunningModelRef(); got != "subp/subm" {
		t.Fatalf("RunningModelRef = %q, want subp/subm", got)
	}
	avail, tot := a.KeyStats()
	if tot != 3 || avail != 3 {
		t.Fatalf("KeyStats = %d/%d, want 3/3", avail, tot)
	}

	a.focusedAgent.Store(nil)
	if got := a.RunningModelRef(); got != "mainp/mainm" {
		t.Fatalf("after unfocus RunningModelRef = %q, want mainp/mainm", got)
	}
	if got := a.ProviderModelRef(); got != "mainp/mainm" {
		t.Fatalf("ProviderModelRef = %q, want mainp/mainm (still main)", got)
	}
}

func newTestLLMClient() *llm.Client {
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{
			"test-model": {
				Limit: config.ModelLimit{
					Context: 8192,
					Output:  1024,
				},
				SupportedServiceTiers: []config.ServiceTier{config.ServiceTierFast, config.ServiceTierSlow},
			},
		},
	}, []string{"test-key"})
	// An unscripted provider cannot recover by retrying an empty response.
	return llm.NewClient(providerCfg, stubProvider{err: &llm.APIError{StatusCode: 404}}, "test-model", 1024, "")
}

// newChatCompletionsTestClient builds a client on the openai-chat wire family.
// Tests use it when they need a model pool that can resume a reply from a
// trailing assistant turn, which the default Anthropic-family test client
// deliberately cannot.
func newChatCompletionsTestClient() *llm.Client {
	providerCfg := llm.NewProviderConfig("test-cc", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {
				Limit: config.ModelLimit{
					Context: 8192,
					Output:  1024,
				},
			},
		},
	}, []string{"test-key"})
	return llm.NewClient(providerCfg, stubProvider{}, "test-model", 1024, "")
}

func newRoleSwitchClient(t *testing.T, providerName, modelID string, contextLimit int, keys ...string) *llm.Client {
	t.Helper()
	if len(keys) == 0 {
		keys = []string{"test-key"}
	}
	providerCfg := llm.NewProviderConfig(providerName, config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			modelID: {
				Limit: config.ModelLimit{Context: contextLimit, Output: 1024},
				Variants: map[string]config.ModelVariant{
					"high": {Reasoning: &config.ReasoningConfig{Effort: "high"}},
				},
			},
		},
	}, keys)
	return llm.NewClient(providerCfg, stubProvider{}, modelID, 1024, "")
}

func TestMainPromptIncludesOrchestrationRulesWithDelegate(t *testing.T) {
	projectRoot := t.TempDir()

	a := newTestMainAgent(t, projectRoot)
	a.tools.Register(tools.NewTodoWriteTool(nil))
	a.tools.Register(tools.NewDelegateTool(taskCreatorStub{agents: []tools.AgentInfo{{Name: "coder", Description: "Coder role"}}}))
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {Name: "builder", Mode: config.AgentModeMain, Description: "Builder role"},
		"coder":   {Name: "coder", Mode: "subagent", Description: "Coder role"},
	})
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"test-key"})
		client := llm.NewClient(providerCfg, stubProvider{response: &message.Response{Content: "ok", StopReason: "stop"}}, "test-model", 1024, "")
		return client, "test-model", 8192, nil
	})

	a.refreshSystemPrompt()
	got := a.ctxMgr.SystemPrompt().Content

	// Verify orchestration rules for parallel dispatch and non-takeover
	for _, want := range []string{
		"dispatch tasks whose likely edits do not overlap before starting your own independent work",
		"Dispatch tasks in parallel only when their work is independent",
		"Continue independent work that cannot conflict with it",
		"do not take over implementation just because a SubAgent is briefly quiet",
		"has not written files yet, or has not produced immediate visible output",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("execution prompt with Delegate should include orchestration rule %q in %q", want, got)
		}
	}
}

func TestMainPromptIncludesOrchestrationRulesWithoutTodoWrite(t *testing.T) {
	projectRoot := t.TempDir()

	a := newTestMainAgent(t, projectRoot)
	a.tools.Register(tools.NewDelegateTool(taskCreatorStub{agents: []tools.AgentInfo{{Name: "coder", Description: "Coder role"}}}))
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {
			Name:        "builder",
			Mode:        config.AgentModeMain,
			Description: "Builder role",
			Permission:  parsePermissionNode(t, "\"*\": deny\ndelegate: allow\n"),
		},
		"coder": {Name: "coder", Mode: "subagent", Description: "Coder role"},
	})
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"test-key"})
		client := llm.NewClient(providerCfg, stubProvider{response: &message.Response{Content: "ok", StopReason: "stop"}}, "test-model", 1024, "")
		return client, "test-model", 8192, nil
	})

	a.refreshSystemPrompt()
	got := a.ctxMgr.SystemPrompt().Content

	// Without TodoWrite, the prompt should still include orchestration rules
	for _, want := range []string{
		"dispatch tasks whose likely edits do not overlap before starting your own independent work",
		"Dispatch tasks in parallel only when their work is independent",
		"Continue independent work that cannot conflict with it",
		"do not take over implementation just because a SubAgent is briefly quiet",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("execution prompt without TodoWrite should include orchestration rule %q in %q", want, got)
		}
	}
}

func TestLoopAssessmentWaitsForActiveSubAgentSignals(t *testing.T) {
	projectRoot := t.TempDir()

	a := newTestMainAgent(t, projectRoot)
	a.tools.Register(tools.NewTodoWriteTool(nil))
	a.tools.Register(tools.NewDelegateTool(taskCreatorStub{agents: []tools.AgentInfo{{Name: "coder", Description: "Coder role"}}}))
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {Name: "builder", Mode: config.AgentModeMain, Description: "Builder role"},
		"coder":   {Name: "coder", Mode: "subagent", Description: "Coder role"},
	})
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"test-key"})
		client := llm.NewClient(providerCfg, stubProvider{response: &message.Response{Content: "ok", StopReason: "stop"}}, "test-model", 1024, "")
		return client, "test-model", 8192, nil
	})

	// Simulate a delegated worker still running (no Complete/Escalate/error/blocked signal yet).
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sub := &SubAgent{
		instanceID: "worker-1",
		parent:     a,
		parentCtx:  ctx,
		cancel:     cancel,
		inputCh:    make(chan pendingUserMessage, 1),
		recovery:   a.recoveryManager(),
		ctxMgr:     ctxmgr.NewManager(100, 0),
	}
	a.subs.mu.Lock()
	a.subs.subAgents[sub.instanceID] = sub
	a.subs.mu.Unlock()

	a.EnableLoopMode("continue the current task")
	a.loopState.markProgress()
	assessment := a.nextLoopAssessmentFromAssistant(message.Message{
		Role:       "assistant",
		Content:    "delegated implementation is done",
		StopReason: "stop",
	})
	if assessment == nil {
		t.Fatal("assessment = nil, want continue assessment while subagent is still active")
	}
	if assessment.Action != LoopAssessmentActionContinue {
		t.Fatalf("assessment.Action = %q, want %q while worker active", assessment.Action, LoopAssessmentActionContinue)
	}
	if !strings.Contains(assessment.Message, "active subagents must finish before completion") {
		t.Fatalf("assessment.Message = %q, want active-subagent completion guard", assessment.Message)
	}
	hasSubagentGuard := slices.Contains(assessment.Reasons, "subagents_active")
	if !hasSubagentGuard {
		t.Fatalf("assessment.Reasons = %v, want subagents_active", assessment.Reasons)
	}

	// Once the worker is no longer active, the assistant still needs to end the
	// round normally; runtime completion is handled through the actual Done tool result path.
	a.subs.mu.Lock()
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.mu.Unlock()

	a.loopState.markProgress()
	a.loopState.markProgress()
	assessment = a.nextLoopAssessmentFromAssistant(message.Message{
		Role:       "assistant",
		Content:    "all delegated work finished",
		StopReason: "stop",
	})
	if assessment == nil {
		t.Fatal("assessment = nil, want continue assessment after worker finishes")
	}
	if assessment.Action != LoopAssessmentActionContinue {
		t.Fatalf("assessment.Action = %q, want %q after worker completion", assessment.Action, LoopAssessmentActionContinue)
	}
	if !strings.Contains(assessment.Message, "done") {
		t.Fatalf("assessment.Message = %q, want missing-done guidance after worker completion", assessment.Message)
	}
}
