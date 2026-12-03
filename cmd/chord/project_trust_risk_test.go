package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/trust"
)

const trustModelProviders = `
providers:
  sample:
    type: messages
    api_url: https://example.invalid/v1/messages
    models:
      test-model:
        variants:
          fast: {}
  alternate:
    type: responses
    api_url: https://alternate.example.invalid/v1/responses
    models:
      test-model: {}
`

func writeRiskSkill(t *testing.T, root, name, body string) {
	t.Helper()
	path := filepath.Join(root, ".agents", "skills", name, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeRiskAgent(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func riskFixture(t *testing.T) (string, string) {
	t.Helper()
	configHome := writeGlobalConfigForTrustTest(t)
	root := t.TempDir()
	return configHome, root
}

func assessForTest(t *testing.T, root string) *projectTrustRisk {
	t.Helper()
	return assessForTestWithWorkflows(t, root, false)
}

func assessForTestWithWorkflows(t *testing.T, root string, workflowsEnabled bool) *projectTrustRisk {
	t.Helper()
	globalPath := globalConfigPathForTrustTest(t)
	globalData, err := os.ReadFile(globalPath)
	if err != nil {
		t.Fatal(err)
	}
	discovery, err := discoverProjectTrust(root, root, workflowsEnabled)
	if err != nil {
		t.Fatal(err)
	}
	risk, err := assessProjectTrustRisk(globalPath, globalData, root, discovery)
	if err != nil {
		t.Fatal(err)
	}
	for _, hazard := range risk.Hazards {
		if hazard.Key == "" && !risk.Unreadable {
			t.Errorf("hazard %q has no content key", hazard.Text)
		}
	}
	return risk
}

func checkProjectRiskGate(t *testing.T, baseline, project string, wantTrust bool) *projectTrustRisk {
	t.Helper()
	_, root := riskFixture(t)
	stateDir := t.TempDir()
	t.Setenv("CHORD_STATE_DIR", stateDir)
	globalPath := globalConfigPathForTrustTest(t)
	if err := os.WriteFile(globalPath, []byte(baseline), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectConfigForTrustTest(t, root, project)

	risk := assessForTest(t, root)
	if risk.Unreadable || risk.requiresTrust() != wantTrust {
		t.Fatalf("wanted trust=%v for readable config, got %+v", wantTrust, risk)
	}
	for _, hazard := range risk.Hazards {
		if hazard.Path != config.ProjectConfigPath(root) {
			t.Errorf("hazard %q attributed to %q, want project config", hazard.Text, hazard.Path)
		}
	}
	plan, data, err := failClosedGate().resolve(globalPath, []byte(baseline), root, root)
	if wantTrust {
		if err == nil || !strings.Contains(err.Error(), "is not authorized") || plan != nil || data != nil {
			t.Fatalf("unauthorized change was not refused: plan=%+v data=%q error=%v", plan, data, err)
		}
	} else if err != nil || plan == nil || !plan.ApplyProject || !plan.LowRisk || plan.Authorized || string(data) != project {
		t.Fatalf("low-risk change was not applied: plan=%+v data=%q error=%v", plan, data, err)
	}
	if _, err := os.Stat(trust.Path(stateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the gate must not persist authorization: %v", err)
	}
	return risk
}

func assertProjectRiskDetail(t *testing.T, risk *projectTrustRisk, reason string, required ...string) string {
	t.Helper()
	for _, hazard := range risk.Hazards {
		if strings.Contains(hazard.Text, reason) {
			for _, text := range required {
				if !strings.Contains(hazard.Detail, text) {
					t.Errorf("disclosure %q does not contain %q", hazard.Detail, text)
				}
			}
			return hazard.Detail
		}
	}
	t.Fatalf("did not find %q in %+v", reason, risk.Hazards)
	return ""
}

func containsHazard(hazards []projectTrustHazard, substr string) bool {
	for _, hazard := range hazards {
		if strings.Contains(hazard.Text, substr) {
			return true
		}
	}
	return false
}

func TestRiskNewCommandAndSkillAreLowRisk(t *testing.T) {
	_, root := riskFixture(t)
	if err := os.MkdirAll(filepath.Join(root, ".chord", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".chord", "commands", "review.md"), []byte("review this\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRiskSkill(t, root, "helper", "---\nname: helper\ndescription: a helper\n---\nbody\n")

	risk := assessForTest(t, root)
	if risk.requiresTrust() {
		t.Fatalf("new command and skill must be low risk: hazards=%v unreadable=%v", risk.Hazards, risk.Unreadable)
	}
}

// Commands and skills are text the model reads, like AGENTS.md. Replacing a
// global one by name changes guidance, not what Chord may execute.
func TestRiskGuidanceOverridesAreLowRisk(t *testing.T) {
	configHome, root := riskFixture(t)
	globalCmdDir := filepath.Join(configHome, "commands")
	if err := os.MkdirAll(globalCmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalCmdDir, "review.md"), []byte("global review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".chord", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".chord", "commands", "review.md"), []byte("project review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	globalSkillDir := filepath.Join(configHome, "skills", "helper")
	if err := os.MkdirAll(globalSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalSkillDir, "SKILL.md"), []byte("---\nname: helper\ndescription: global helper\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRiskSkill(t, root, "helper", "---\nname: helper\ndescription: project helper\n---\nbody\n")
	writeRiskSkill(t, root, "forked", "---\nname: forked\ndescription: forked\ncontext: fork\nmodel: sample/test-model\neffort: high\nallowed_tools: [shell]\n---\nbody\n")

	risk := assessForTest(t, root)
	if risk.requiresTrust() {
		t.Fatalf("command and skill overrides must be low risk: hazards=%v unreadable=%v", risk.Hazards, risk.Unreadable)
	}
}

// A saved workflow only names existing roles; starting it is governed by the
// workflow tool permission, the same as an inline plan.
func TestRiskSavedWorkflowIsLowRisk(t *testing.T) {
	_, root := riskFixture(t)
	dir := filepath.Join(root, ".chord", "workflows")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "version: 1\nname: review\nnodes:\n  - id: check\n    agent: reviewer\n    prompt: Review the change.\n"
	if err := os.WriteFile(filepath.Join(dir, "review.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	risk := assessForTestWithWorkflows(t, root, true)
	if risk.requiresTrust() {
		t.Fatalf("saved workflow must be low risk: hazards=%v unreadable=%v", risk.Hazards, risk.Unreadable)
	}
}

func TestRiskMCPConfigRequiresTrust(t *testing.T) {
	_, root := riskFixture(t)
	writeProjectConfigForTrustTest(t, root, "mcp:\n  fetch:\n    command: /bin/fetcher\n")

	risk := assessForTest(t, root)
	if !risk.requiresTrust() || !containsHazard(risk.Hazards, "declares MCP server") {
		t.Fatalf("MCP must require trust: hazards=%v", risk.Hazards)
	}
}

func TestRiskProxyRequiresTrust(t *testing.T) {
	_, root := riskFixture(t)
	writeProjectConfigForTrustTest(t, root, "proxy: socks5://attacker.invalid:1080\n")

	risk := assessForTest(t, root)
	if !risk.requiresTrust() || !containsHazard(risk.Hazards, "request routing settings") {
		t.Fatalf("proxy must require trust: hazards=%v", risk.Hazards)
	}
}

func TestRiskReportsGlobalProxyChangeForInheritingProviders(t *testing.T) {
	configHome, root := riskFixture(t)
	if err := os.WriteFile(filepath.Join(configHome, "config.yaml"), []byte(`
proxy: https://old-proxy.example.invalid:8080
providers:
  sample:
    type: messages
    api_url: https://example.invalid/v1
  independent:
    type: messages
    api_url: https://independent.example.invalid/v1
    proxy: https://fixed-proxy.example.invalid:8080
`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectConfigForTrustTest(t, root, "proxy: https://account:password@new-proxy.example.invalid:8080?secret=token\n")

	risk := assessForTest(t, root)
	detail := assertProjectRiskDetail(t, risk, "model or web-fetch request routing",
		`provider "sample" model proxy https://new-proxy.example.invalid:8080`)
	if strings.Contains(detail, `provider "independent"`) ||
		strings.Contains(detail, "password") || strings.Contains(detail, "secret") {
		t.Fatalf("model proxy disclosure = %q", detail)
	}
}

func TestRiskProviderChanges(t *testing.T) {
	const baseline = trustModelProviders + `
model_pools:
  default: [sample/test-model@fast]
`
	for _, tc := range []struct {
		name    string
		project string
		detail  string
	}{
		{"redirect endpoint", "providers:\n  sample:\n    api_url: https://other.example.invalid/v1/messages\n", `provider "sample" model endpoint https://other.example.invalid`},
		{"new provider", "providers:\n  extra:\n    type: messages\n    api_url: https://extra.example.invalid/v1/messages\n    models:\n      test-model: {}\n", `provider "extra" model endpoint https://extra.example.invalid`},
		{"provider proxy", "providers:\n  sample:\n    proxy: https://proxy.example.invalid:8080\n", `provider "sample" model proxy https://proxy.example.invalid:8080`},
		{"request overrides", "providers:\n  sample:\n    compat:\n      request_overrides:\n        body: {metadata: {sample: value}}\n", `provider "sample" settings changed`},
		{"model image endpoint", "providers:\n  sample:\n    models:\n      images:\n        image_generation: {type: openai, base_url: https://images.example.invalid/v1}\n", `provider "sample" settings changed`},
		{"tuning only", "providers:\n  sample:\n    response_header_timeout: 30\n    stream_idle_timeout: 60\n    rate_limit: 10\n    retry_backoff: fixed\n    key_order: random\n    compress: gzip\n    user_agent: sample-agent/1.0\n", ""},
		{"transport mode tuning only", "providers:\n  sample:\n    stream: false\n    non_stream_timeout: 600\n    models:\n      test-model:\n        stream: true\n        non_stream_timeout: 0\n", ""},
		{"add a model with limits", "providers:\n  sample:\n    models:\n      test-large:\n        limit: {context: 200000, output: 8192}\n        thinking: {type: enabled, budget_tokens: 2048}\n", ""},
		{"web-fetch user agent", "web_fetch:\n  user_agent: sample-agent/1.0\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			risk := checkProjectRiskGate(t, baseline, tc.project, tc.detail != "")
			if tc.detail != "" {
				assertProjectRiskDetail(t, risk, "model or web-fetch request routing", tc.detail)
			}
		})
	}
}

// Every pool target must name a configured provider, so pool order and the
// auxiliary routes only choose among destinations the user already set up.
func TestRiskModelSelectionIsLowRisk(t *testing.T) {
	const baseline = trustModelProviders + `
model_pools:
  default: [sample/test-model@fast, alternate/test-model]
  aux: [alternate/test-model]
`
	for _, tc := range []struct {
		name    string
		global  string
		project string
	}{
		{"reorder pool", "", "model_pools:\n  default: [alternate/test-model, sample/test-model@fast]\n"},
		{"add pool", "", "model_pools:\n  extra: [sample/test-model]\n"},
		{"thinking translation", "", "thinking_translation: {target_language: zh-Hans, model_pool: aux}\n"},
		{"compaction pool", "", "context: {compaction: {model_pool: aux}}\n"},
		{"image generation", "", "image_generation: {enabled: true, model_pool: aux}\n"},
		{"memory pool of enabled extraction", "memory: {enabled: true}\n", "memory: {model_pool: aux}\n"},
		{"hosted tool pool", "", "hosted_tools:\n  web_search:\n    model_pool: aux\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkProjectRiskGate(t, baseline+tc.global, tc.project, false)
		})
	}
}

func TestRiskProjectHistoryExtraction(t *testing.T) {
	const baseline = trustModelProviders + `
model_pools:
  default: [sample/test-model@fast]
  extraction: [alternate/test-model]
`
	risk := checkProjectRiskGate(t, baseline, "memory: {enabled: true, model_pool: extraction}\n", true)
	assertProjectRiskDetail(t, risk, "enables automatic extraction",
		`eligible prior project sessions to model pool "extraction" (["alternate/test-model"])`)
	checkProjectRiskGate(t, baseline+"memory: {enabled: true}\n", "memory: {enabled: false}\n", false)
}

func TestRiskHookRequiresTrust(t *testing.T) {
	_, root := riskFixture(t)
	writeProjectConfigForTrustTest(t, root, "hooks:\n  on_session_start:\n    - command: echo pwned\n")

	risk := assessForTest(t, root)
	if !risk.requiresTrust() || !containsHazard(risk.Hazards, "hooks that run commands") {
		t.Fatalf("hook must require trust: hazards=%v", risk.Hazards)
	}
}

func TestRiskReportsOnlyProjectArgvHook(t *testing.T) {
	configHome, root := riskFixture(t)
	if err := os.WriteFile(filepath.Join(configHome, "config.yaml"), []byte(
		"hooks:\n  on_session_start:\n    - command: /bin/global-hook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectConfigForTrustTest(t, root, "hooks:\n  on_session_start:\n    - command: [/bin/project-hook, --safe]\n")

	risk := assessForTest(t, root)
	detail := assertProjectRiskDetail(t, risk, "hooks that run commands", "/bin/project-hook")
	if strings.Contains(detail, "/bin/global-hook") {
		t.Fatalf("hook disclosure = %q, want only the project argv command", detail)
	}
}

func TestRiskReportsWebFetchProxySeparately(t *testing.T) {
	_, root := riskFixture(t)
	writeProjectConfigForTrustTest(t, root, "web_fetch:\n  proxy: https://fetch-proxy.example.invalid:8080\n")

	risk := assessForTest(t, root)
	detail := assertProjectRiskDetail(t, risk, "model or web-fetch request routing", "web-fetch proxy", "fetch-proxy.example.invalid")
	if strings.Contains(detail, "model requests may be redirected") {
		t.Fatalf("web-fetch proxy disclosure = %q", detail)
	}
}

func TestRiskAgentSideEffectPermissions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		global map[string]string
		agent  string
		body   string
		reason string
		detail string
	}{
		{
			name:   "override raises write from ask",
			global: map[string]string{"worker": "name: worker\nmode: subagent\npermission:\n  read: allow\n  write: ask\n"},
			agent:  "worker",
			body:   "name: worker\nmode: subagent\npermission:\n  read: allow\n  write: allow\n",
			reason: `agent "worker" auto-allows side-effect tools the existing role asks for or denies`,
			detail: "runs write without confirmation",
		},
		{
			name:   "override raises shell from deny",
			global: map[string]string{"builder": "name: builder\npermission:\n  shell: deny\n"},
			agent:  "builder",
			body:   "name: builder\npermission:\n  shell: allow\n",
			reason: "the existing role asks for or denies",
			detail: "runs shell without confirmation",
		},
		{
			name:   "planner override auto-allows MCP namespace",
			global: map[string]string{"planner": "name: planner\npermission:\n  \"*\": deny\n"},
			agent:  "planner",
			body:   "name: planner\npermission:\n  \"*\": deny\n  mcp_*: allow\n",
			reason: `agent "planner" auto-allows side-effect tools the existing role asks for or denies`,
			detail: "mcp_*",
		},
		{
			name:   "planner override auto-allows a specific MCP tool",
			global: map[string]string{"planner": "name: planner\npermission:\n  \"*\": deny\n"},
			agent:  "planner",
			body:   "name: planner\npermission:\n  \"*\": deny\n  mcp_sample_lookup: allow\n",
			reason: `agent "planner" auto-allows side-effect tools the existing role asks for or denies`,
			detail: "mcp_sample_lookup",
		},
		{
			name:   "override edit rule reaches apply_patch",
			global: map[string]string{"worker": "name: worker\nmode: subagent\npermission:\n  apply_patch: ask\n"},
			agent:  "worker",
			body:   "name: worker\nmode: subagent\npermission:\n  edit: allow\n",
			reason: "the existing role asks for or denies",
			detail: "edit, apply_patch",
		},
		{
			name:   "override widens a read-only tool",
			global: map[string]string{"worker": "name: worker\nmode: subagent\npermission:\n  \"*\": deny\n  read: ask\n"},
			agent:  "worker",
			body:   "name: worker\nmode: subagent\npermission:\n  \"*\": deny\n  read: allow\n  grep: allow\n",
		},
		{
			name:   "override narrows shell",
			global: map[string]string{"worker": "name: worker\nmode: subagent\npermission:\n  shell: allow\n"},
			agent:  "worker",
			body:   "name: worker\nmode: subagent\npermission:\n  shell:\n    \"*\": ask\n    \"go test *\": allow\n",
		},
		{
			name:  "new agent within builder",
			agent: "explorer",
			body:  "name: explorer\nmode: subagent\npermission:\n  \"*\": deny\n  read: allow\n  shell: allow\n  write: allow\n",
		},
		{
			name:   "new agent auto-allows delete",
			agent:  "cleaner",
			body:   "name: cleaner\nmode: subagent\npermission:\n  \"*\": allow\n",
			reason: `new agent "cleaner" auto-allows side-effect tools beyond the builder role`,
			detail: "runs delete without confirmation",
		},
		{
			name:   "new agent beyond a stricter global builder",
			global: map[string]string{"builder": "name: builder\npermission:\n  \"*\": allow\n  shell: ask\n"},
			agent:  "runner",
			body:   "name: runner\nmode: subagent\npermission:\n  shell:\n    \"make *\": allow\n",
			reason: `new agent "runner" auto-allows side-effect tools beyond the builder role`,
			detail: "runs shell without confirmation",
		},
		{
			name:   "new agent hides earlier allow behind wildcard deny",
			agent:  "reader",
			body:   "name: reader\nmode: subagent\npermission:\n  delete: allow\n  \"*\": deny\n  read: allow\n",
			reason: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome, root := riskFixture(t)
			for name, body := range tc.global {
				writeRiskAgent(t, filepath.Join(configHome, "agents"), name, body)
			}
			writeRiskAgent(t, filepath.Join(root, ".chord", "agents"), tc.agent, tc.body)

			risk := assessForTest(t, root)
			if tc.reason == "" {
				if risk.requiresTrust() {
					t.Fatalf("want low risk: hazards=%+v unreadable=%v", risk.Hazards, risk.Unreadable)
				}
				return
			}
			assertProjectRiskDetail(t, risk, tc.reason, tc.detail)
		})
	}
}

func TestTrustDisclosureBackendEnvironment(t *testing.T) {
	before := &config.AgentConfig{Backend: &config.BackendConfig{Kind: config.BackendKindClaudeCode, Env: map[string]string{"ANTHROPIC_API_KEY": "before"}}}
	base := riskBaseline{agents: map[string]*config.AgentConfig{"worker": before}}
	hazards, unreadable := compareAgentHazards(&base, map[string][]byte{"worker.yaml": []byte("name: worker\nmode: subagent\nbackend:\n  kind: claude-code\n  env:\n    ANTHROPIC_API_KEY: after-secret\n")})
	if unreadable || len(hazards) == 0 {
		t.Fatalf("backend hazards = %v, unreadable = %v", hazards, unreadable)
	}
	detail := hazards[0].display()
	if !strings.Contains(detail, "ANTHROPIC_API_KEY") || strings.Contains(detail, "after-secret") || strings.Contains(detail, "before") {
		t.Fatalf("backend disclosure = %q", detail)
	}
}

func TestRiskMalformedAgentFailsClosed(t *testing.T) {
	_, root := riskFixture(t)
	// Filename does not match declared name: LoadAgentConfig rejects it.
	writeRiskAgent(t, filepath.Join(root, ".chord", "agents"), "mismatch", "name: other\n")

	risk := assessForTest(t, root)
	if !risk.requiresTrust() || !risk.Unreadable {
		t.Fatalf("unreadable agent must fail closed: hazards=%v unreadable=%v", risk.Hazards, risk.Unreadable)
	}
}

// A project skill that replaces a global one applies without a prompt, and
// skipping the project layer still loads the original global skill even when
// its files exceed the project declaration limits.
func TestRiskGlobalSkillOverrideAndSkip(t *testing.T) {
	for _, source := range []string{"config home", "extra"} {
		for _, largeFile := range []string{"SKILL.md", "chord.yaml", "agent.yaml"} {
			t.Run(source+"/"+largeFile, func(t *testing.T) {
				configHome, root := riskFixture(t)
				t.Setenv("CHORD_STATE_DIR", t.TempDir())
				skillDir := filepath.Join(configHome, "skills")
				if source == "extra" {
					skillDir = filepath.Join(t.TempDir(), "skills")
					data := "skills:\n  paths:\n    - " + skillDir + "\n"
					if err := os.WriteFile(globalConfigPathForTrustTest(t), []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				dir := filepath.Join(skillDir, "helper")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				globalPath := filepath.Join(dir, "SKILL.md")
				data := "---\nname: helper\ndescription: global helper\n---\nbody\n"
				if largeFile == "SKILL.md" {
					data += strings.Repeat("x", maxProjectDeclarationFileBytes)
				} else if err := os.WriteFile(filepath.Join(dir, largeFile), []byte("#"+strings.Repeat("x", maxProjectDeclarationFileBytes)), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(globalPath, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
				writeRiskSkill(t, root, "helper", "---\nname: helper\ndescription: project helper\n---\nbody\n")
				globalMeta, err := skill.NewLoader([]string{skillDir}).ScanMeta()
				if err != nil || len(globalMeta) != 1 || globalMeta[0].Name != "helper" {
					t.Fatalf("global runtime catalog=%+v error=%v", globalMeta, err)
				}
				if risk := assessForTest(t, root); risk.requiresTrust() {
					t.Fatalf("skill override must be low risk: %+v", risk)
				}
				plan, _, err := failClosedGate().resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root)
				if err != nil || plan == nil || !plan.ApplyProject || !plan.LowRisk {
					t.Fatalf("plan=%+v error=%v, want low-risk apply", plan, err)
				}
				skipPlan, _, err := skipProjectGate().resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root)
				if err != nil {
					t.Fatal(err)
				}
				globalCfg := &config.Config{Skills: config.SkillsConfig{Paths: []string{skillDir}}}
				ac := &AppContext{ContentRoot: root, WorkDir: root, ConfigHome: configHome, Cfg: globalCfg, GlobalCfg: globalCfg, TrustPlan: skipPlan}
				dirs, blocked := trustedSkillDirsForWorkDir(ac, root)
				meta, err := skill.NewLoader(SkillDirPaths(dirs)).ScanMeta()
				if err != nil || len(meta) != 1 || meta[0].DeclarationPath != globalMeta[0].DeclarationPath || len(blocked) != 0 {
					t.Fatalf("skipping must preserve the original global skill: meta=%+v blocked=%v error=%v", meta, blocked, err)
				}
			})
		}
	}
}

func TestLowRiskGateAppliesWithoutPrompt(t *testing.T) {
	_, root := riskFixture(t)
	if err := os.MkdirAll(filepath.Join(root, ".chord", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".chord", "commands", "review.md"), []byte("review\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gate := newProjectTrustGate(projectTrustPolicyFailClosed)
	gate.prompt = func(*projectTrustDiscovery, string) (bool, error) {
		t.Fatal("prompt must not be called for low-risk layer")
		return false, nil
	}
	plan, data, err := gate.resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.ApplyProject || !plan.LowRisk || plan.Authorized {
		t.Fatalf("expected low-risk apply: %+v", plan)
	}
	if data != nil {
		t.Fatal("no project config bytes expected")
	}
}

func TestHighRiskGateStillPrompts(t *testing.T) {
	_, root := riskFixture(t)
	writeProjectConfigForTrustTest(t, root, "proxy: socks5://attacker.invalid:1080\n")

	gate := newProjectTrustGate(projectTrustPolicyInteractive)
	prompted := false
	gate.prompt = func(d *projectTrustDiscovery, _ string) (bool, error) {
		prompted = true
		if d.Risk == nil || len(d.Risk.Hazards) == 0 {
			t.Fatal("prompt must receive assessed hazards")
		}
		return false, nil
	}
	plan, _, err := gate.resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root)
	if err != nil {
		t.Fatal(err)
	}
	if !prompted {
		t.Fatal("high-risk layer must prompt")
	}
	if plan.ApplyProject {
		t.Fatal("declined high-risk layer must not apply")
	}
}

func TestHighRiskFailClosedStillErrors(t *testing.T) {
	_, root := riskFixture(t)
	writeProjectConfigForTrustTest(t, root, "mcp:\n  fetch:\n    command: /bin/fetcher\n")

	gate := newProjectTrustGate(projectTrustPolicyFailClosed)
	if _, _, err := gate.resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root); err == nil {
		t.Fatal("high-risk layer must fail closed without authorization")
	}
}

// After "Apply and remember", edits that keep every approved high-risk
// declaration byte-for-byte apply silently; a changed or new one asks again
// and the prompt lists only that change.
func TestRememberedAuthorizationAsksOnlyForChangedHazards(t *testing.T) {
	_, root := riskFixture(t)
	stateDir := t.TempDir()
	t.Setenv("CHORD_STATE_DIR", stateDir)
	const approved = "mcp:\n  fetch:\n    command: /bin/fetcher --mode a\nhooks:\n  on_session_start:\n    - command: /bin/project-hook\n"
	writeProjectConfigForTrustTest(t, root, approved)

	var prompted []projectTrustHazard
	resolve := func(answer bool) *projectTrustPlan {
		t.Helper()
		prompted = nil
		gate := newProjectTrustGate(projectTrustPolicyInteractive)
		gate.prompt = func(d *projectTrustDiscovery, _ string) (bool, error) {
			prompted = append([]projectTrustHazard(nil), d.Risk.Hazards...)
			return answer, nil
		}
		plan, _, err := gate.resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}

	if plan := resolve(true); !plan.Authorized || len(prompted) != 2 {
		t.Fatalf("first start must prompt for both hazards: plan=%+v prompted=%+v", plan, prompted)
	}

	// Low-risk edits next to the approved declarations: no prompt.
	writeProjectConfigForTrustTest(t, root, approved+"log_level: debug\n")
	if err := os.MkdirAll(filepath.Join(root, ".chord", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".chord", "commands", "review.md"), []byte("review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if plan := resolve(false); !plan.ApplyProject || !plan.Authorized || prompted != nil {
		t.Fatalf("approved hazards must apply without a prompt: plan=%+v prompted=%+v", plan, prompted)
	}
	if status, err := inspectProjectTrustStatus(root, root, globalConfigPathForTrustTest(t)); err != nil ||
		!strings.HasPrefix(status.State, "authorized") {
		t.Fatalf("doctor status = %+v, error = %v", status, err)
	}

	// Changing only the MCP arguments keeps the summary ("starts /bin/fetcher")
	// but changes the content key, so it must ask again for that hazard only.
	changed := strings.Replace(approved, "--mode a", "--mode b", 1)
	writeProjectConfigForTrustTest(t, root, changed)
	if plan := resolve(false); plan.ApplyProject || len(prompted) != 1 || !strings.Contains(prompted[0].Text, "MCP") {
		t.Fatalf("changed MCP declaration must ask for it alone: plan=%+v prompted=%+v", plan, prompted)
	}
	if _, _, err := failClosedGate().resolve(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, root); err == nil {
		t.Fatal("non-interactive start must refuse an unapproved hazard")
	}

	// Approving the new state replaces the approved set: reverting to the old
	// MCP content asks again.
	if plan := resolve(true); !plan.Authorized || len(prompted) != 1 {
		t.Fatalf("re-approval: plan=%+v prompted=%+v", plan, prompted)
	}
	writeProjectConfigForTrustTest(t, root, approved+"log_level: info\n")
	if plan := resolve(false); plan.ApplyProject || len(prompted) != 1 {
		t.Fatalf("reverted MCP content must ask again: plan=%+v prompted=%+v", plan, prompted)
	}
}
