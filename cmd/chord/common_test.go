package main

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tools"
)

func testOAuthJWTForCommonTest(payload string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(payload))
	return header + "." + body + ".sig"
}

func withTestStateDir(t *testing.T) {
	t.Helper()
	prevState, prevCache, prevSessions, prevLogs, prevHome :=
		flagStateDir, flagCacheDir, flagSessionsDir, flagLogsDir, flagConfigHome
	root := t.TempDir()
	state := filepath.Join(root, "state")
	cache := filepath.Join(root, "cache")
	sessions := filepath.Join(state, "sessions")
	logs := filepath.Join(root, "logs")
	home := filepath.Join(root, "config")
	for _, p := range []string{state, cache, sessions, logs, home} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	flagStateDir = state
	flagCacheDir = cache
	flagSessionsDir = sessions
	flagLogsDir = logs
	flagConfigHome = home
	t.Setenv("CHORD_STATE_DIR", state)
	t.Setenv("CHORD_CACHE_DIR", cache)
	t.Setenv("CHORD_SESSIONS_DIR", sessions)
	t.Setenv("CHORD_LOGS_DIR", logs)
	t.Setenv("CHORD_CONFIG_HOME", home)
	t.Cleanup(func() {
		flagStateDir = prevState
		flagCacheDir = prevCache
		flagSessionsDir = prevSessions
		flagLogsDir = prevLogs
		flagConfigHome = prevHome
	})
}

func chdirForTest(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
}

func TestNewLSPShutdownContextHasGracePeriodAfterParentCancellation(t *testing.T) {
	parentCtx, parentCancel := context.WithCancel(context.Background())
	parentCancel()
	if err := parentCtx.Err(); err == nil {
		t.Fatal("test setup: parent context was not cancelled")
	}

	ctx, cancel := newLSPShutdownContext()
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("newLSPShutdownContext() is already cancelled: %v", err)
	}
	if deadline, ok := ctx.Deadline(); !ok {
		t.Fatal("newLSPShutdownContext() has no deadline")
	} else if remaining := time.Until(deadline); remaining <= 0 || remaining > lspShutdownGrace {
		t.Fatalf("shutdown grace remaining = %v, want within (0, %v]", remaining, lspShutdownGrace)
	}
}

func TestPlanSessionStartupContinueUsesLatestNonEmptySession(t *testing.T) {
	sessionsDir := t.TempDir()
	writeTestSessionMain(t, sessionsDir, "100", `{"role":"user","content":"first"}`+"\n")
	writeTestSessionMain(t, sessionsDir, "200", `{"role":"user","content":"latest"}`+"\n")
	if err := os.Mkdir(filepath.Join(sessionsDir, "300"), 0o755); err != nil {
		t.Fatalf("mkdir empty session: %v", err)
	}

	plan := planStartupForTest(t, sessionsDir, sessionStartupOptions{ContinueLatest: true})
	if !plan.RestoreOnStartup {
		t.Fatal("expected restore on startup for latest session")
	}
	if got := filepath.Base(plan.SessionDir); got != "200" {
		t.Fatalf("SessionDir = %q, want %q", got, "200")
	}
	if len(plan.SkippedLockedIDs) != 0 {
		t.Fatalf("SkippedLockedIDs = %v, want none", plan.SkippedLockedIDs)
	}
}

// --continue means "carry on where I left off", not "that exact session or
// nothing": a session another live process owns cannot be opened, so the next
// candidate is used and the skip is reported.
func TestPlanSessionStartupContinueSkipsSessionOwnedByAnotherProcess(t *testing.T) {
	sessionsDir := t.TempDir()
	writeTestSessionMain(t, sessionsDir, "100", `{"role":"user","content":"first"}`+"\n")
	writeTestSessionMain(t, sessionsDir, "200", `{"role":"user","content":"locked latest"}`+"\n")
	lock, err := recovery.AcquireSessionLock(filepath.Join(sessionsDir, "200"))
	if err != nil {
		t.Fatalf("AcquireSessionLock: %v", err)
	}
	defer lock.Release()

	plan := planStartupForTest(t, sessionsDir, sessionStartupOptions{ContinueLatest: true})
	if !plan.RestoreOnStartup {
		t.Fatal("expected restore on startup for the next usable session")
	}
	if got := filepath.Base(plan.SessionDir); got != "100" {
		t.Fatalf("SessionDir = %q, want %q (200 is owned by another process)", got, "100")
	}
	if len(plan.SkippedLockedIDs) != 1 || plan.SkippedLockedIDs[0] != "200" {
		t.Fatalf("SkippedLockedIDs = %v, want [200]", plan.SkippedLockedIDs)
	}
}

func TestPlanSessionStartupContinueCreatesNewSessionWhenAllAreOwned(t *testing.T) {
	sessionsDir := t.TempDir()
	writeTestSessionMain(t, sessionsDir, "100", `{"role":"user","content":"only"}`+"\n")
	lock, err := recovery.AcquireSessionLock(filepath.Join(sessionsDir, "100"))
	if err != nil {
		t.Fatalf("AcquireSessionLock: %v", err)
	}
	defer lock.Release()

	plan := planStartupForTest(t, sessionsDir, sessionStartupOptions{ContinueLatest: true})
	if plan.RestoreOnStartup {
		t.Fatal("did not expect restore when every session is owned elsewhere")
	}
	if got := filepath.Base(plan.SessionDir); got == "100" {
		t.Fatal("planned the session owned by another process")
	}
	if len(plan.SkippedLockedIDs) != 1 || plan.SkippedLockedIDs[0] != "100" {
		t.Fatalf("SkippedLockedIDs = %v, want [100]", plan.SkippedLockedIDs)
	}
}

func TestPlanSessionStartupContinueFallsBackToNewSession(t *testing.T) {
	sessionsDir := t.TempDir()

	plan := planStartupForTest(t, sessionsDir, sessionStartupOptions{ContinueLatest: true})
	if plan.RestoreOnStartup {
		t.Fatal("did not expect restore when no previous session exists")
	}
	if plan.SessionDir == "" {
		t.Fatal("expected a new session directory")
	}
	if info, err := os.Stat(plan.SessionDir); err != nil || !info.IsDir() {
		t.Fatalf("session directory was not created: %v", err)
	}
}

func TestPlanSessionStartupResumeRequiresExistingMessages(t *testing.T) {
	sessionsDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(sessionsDir, "123"), 0o755); err != nil {
		t.Fatalf("mkdir session: %v", err)
	}

	_, err := planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ResumeID: "123"})
	if err == nil {
		t.Fatal("expected error for empty resume session")
	}
}

// --resume names one session, so substituting another would not honor the
// request: a session owned elsewhere is an error that says what to do next.
func TestPlanSessionStartupResumeFailsWhenSessionOwnedByAnotherProcess(t *testing.T) {
	sessionsDir := t.TempDir()
	writeTestSessionMain(t, sessionsDir, "100", `{"role":"user","content":"busy"}`+"\n")
	lock, err := recovery.AcquireSessionLock(filepath.Join(sessionsDir, "100"))
	if err != nil {
		t.Fatalf("AcquireSessionLock: %v", err)
	}
	defer lock.Release()

	_, err = planSessionStartup(sessionsDir, t.TempDir(), sessionStartupOptions{ResumeID: "100"})
	if err == nil {
		t.Fatal("expected an error for a session open in another process")
	}
	if _, ok := errors.AsType[*recovery.SessionLockedError](err); !ok {
		t.Fatalf("error = %v, want a SessionLockedError", err)
	}
	if !strings.Contains(err.Error(), "--continue") {
		t.Fatalf("error = %v, want a suggested next step", err)
	}
}

// planStartupForTest plans a startup and releases the session lock the plan
// acquired, so the temp sessions directory can be cleaned up.
func planStartupForTest(t *testing.T, sessionsDir string, opts sessionStartupOptions) sessionStartupPlan {
	t.Helper()
	plan, err := planSessionStartup(sessionsDir, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("planSessionStartup: %v", err)
	}
	if plan.SessionLock == nil {
		t.Fatal("plan did not acquire a session lock")
	}
	t.Cleanup(func() {
		if err := plan.SessionLock.Release(); err != nil {
			t.Errorf("release session lock: %v", err)
		}
	})
	return plan
}

func writeTestSessionMain(t *testing.T, sessionsDir, sessionID, content string) {
	t.Helper()
	sessionDir := filepath.Join(sessionsDir, sessionID)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "main.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatalf("write main.jsonl: %v", err)
	}
}

func TestParseRoleModelRefAppliesDefaultVariantWhenInlineVariantMissing(t *testing.T) {
	t.Parallel()
	baseRef, variant := parseRoleModelRef("openai/gpt-5", "high")
	if baseRef != "openai/gpt-5" {
		t.Fatalf("baseRef = %q, want openai/gpt-5", baseRef)
	}
	if variant != "high" {
		t.Fatalf("variant = %q, want high", variant)
	}
}

func TestParseRoleModelRefKeepsInlineVariantOverDefault(t *testing.T) {
	t.Parallel()
	baseRef, variant := parseRoleModelRef("openai/gpt-5@low", "high")
	if baseRef != "openai/gpt-5" {
		t.Fatalf("baseRef = %q, want openai/gpt-5", baseRef)
	}
	if variant != "low" {
		t.Fatalf("variant = %q, want low", variant)
	}
}

func TestResolveModelRefStripsInlineVariant(t *testing.T) {
	providers := map[string]config.ProviderConfig{
		"test": {
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {
					Limit: config.ModelLimit{Context: 8192, Output: 1024},
					Variants: map[string]config.ModelVariant{
						"high": {},
					},
				},
			},
		},
	}

	provCfg, _, modelID, maxTokens, ctxLimit, err := resolveModelRef(
		context.Background(),
		"test/test-model@high", providers, nil, nil, "", nil, nil,
	)
	if err != nil {
		t.Fatalf("resolveModelRef: %v", err)
	}
	if got := provCfg.Name(); got != "test" {
		t.Fatalf("provider name = %q, want test", got)
	}
	if modelID != "test-model" {
		t.Fatalf("modelID = %q, want test-model", modelID)
	}
	if maxTokens != 1024 || ctxLimit != 8192 {
		t.Fatalf("limits = (%d, %d), want (1024, 8192)", maxTokens, ctxLimit)
	}
}

func TestResolveModelRefAppliesAPIBaseOverride(t *testing.T) {
	prev := flagAPIBase
	flagAPIBase = "https://override.example.invalid/v1/responses"
	t.Cleanup(func() { flagAPIBase = prev })

	providers := map[string]config.ProviderConfig{
		"test": {
			Type:   config.ProviderTypeResponses,
			APIURL: "https://config.example.invalid/v1/responses",
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		},
	}
	auth := config.AuthConfig{"test": {{APIKey: "test-key"}}}
	cache := &providerCache{
		m:     make(map[string]*llm.ProviderConfig),
		impls: make(map[string]llm.Provider),
		auth:  auth,
		cfg:   &config.Config{},
	}

	provCfg, _, _, _, _, err := resolveModelRef(
		context.Background(),
		"test/test-model", providers, auth, nil, "", cache.getOrCreate, cache.getOrCreateImpl,
	)
	if err != nil {
		t.Fatalf("resolveModelRef: %v", err)
	}
	if got := provCfg.APIURL(); got != flagAPIBase {
		t.Fatalf("provider APIURL = %q, want override %q", got, flagAPIBase)
	}
}

func TestResolveModelRefReusesCachedProviderImpl(t *testing.T) {
	providers := map[string]config.ProviderConfig{
		"test": {
			Type:   config.ProviderTypeResponses,
			APIURL: "https://example.com/v1/responses",
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		},
	}
	cache := &providerCache{
		m:     make(map[string]*llm.ProviderConfig),
		impls: make(map[string]llm.Provider),
		auth:  config.AuthConfig{"test": {{APIKey: "k1"}}},
		cfg:   &config.Config{},
	}
	provCfg1, impl1, _, _, _, err := resolveModelRef(
		context.Background(),
		"test/test-model", providers, cache.auth, nil, "", cache.getOrCreate, cache.getOrCreateImpl,
	)
	if err != nil {
		t.Fatalf("resolveModelRef first: %v", err)
	}
	provCfg2, impl2, _, _, _, err := resolveModelRef(
		context.Background(),
		"test/test-model", providers, cache.auth, nil, "", cache.getOrCreate, cache.getOrCreateImpl,
	)
	if err != nil {
		t.Fatalf("resolveModelRef second: %v", err)
	}
	if provCfg1 != provCfg2 {
		t.Fatal("expected ProviderConfig to be reused")
	}
	if impl1 != impl2 {
		t.Fatal("expected Provider implementation to be reused")
	}
}

func TestTestProvidersWiresOAuthMetadataForCodexPreset(t *testing.T) {
	creds := []config.ProviderCredential{{OAuth: &config.OAuthCredential{
		Access:    testOAuthJWTForCommonTest(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acc-test","chatgpt_user_id":"user-test"}}`),
		Refresh:   "refresh-token",
		Expires:   32503680000000,
		AccountID: "acc-test",
	}}}
	normalizedCfg := config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		Preset: config.ProviderPresetCodex,
		APIURL: config.OpenAICodexResponsesURL,
		Models: map[string]config.ModelConfig{"gpt-5.5-mini": {}},
	}
	apiKeys := config.ExtractAPIKeys(creds)
	if len(apiKeys) != 1 {
		t.Fatalf("ExtractAPIKeys len=%d, want 1", len(apiKeys))
	}
	providerConfig := llm.NewProviderConfig("codex", normalizedCfg, []string{apiKeys[0]})
	if !providerConfig.IsCodexOAuthTransport() {
		t.Fatal("expected preset codex provider to use codex transport")
	}
	tokenURL, clientID, ok, err := resolveProviderOAuthSettings(normalizedCfg, creds)
	if err != nil {
		t.Fatalf("resolveProviderOAuthSettings: %v", err)
	}
	if !ok {
		t.Fatal("expected codex preset OAuth settings to be enabled")
	}
	auth := config.AuthConfig{"codex": creds}
	var authMu sync.Mutex
	oauthMap, _, err := oauthCredentialMap(creds)
	if err != nil {
		t.Fatalf("oauthCredentialMap: %v", err)
	}
	if _, found := oauthMap[apiKeys[0]]; !found {
		t.Fatal("expected oauthCredentialMap to contain OAuth access token")
	}
	providerConfig.SetOAuthRefresher(tokenURL, clientID, "", "", &auth, &authMu, oauthMap, "")
	if providerConfig.EffectiveProxyURL() != "" {
		t.Fatalf("unexpected effective proxy URL = %q", providerConfig.EffectiveProxyURL())
	}
}

func TestApplyInitialMCPPromptStateSyncConfiguredInjectsPrompt(t *testing.T) {
	ac := newTestAppContext(t)
	block := mcp.RenderServersPromptBlock([]mcp.ServerTools{{Name: "filesystem", Tools: []string{"mcp_filesystem_read"}}})

	applyInitialMCPPromptState(ac, false, true, block)

	if got := ac.CtxMgr.SystemPrompt().Content; !strings.Contains(got, block) {
		t.Fatalf("system prompt missing MCP block:\n%s", got)
	}
}

func TestApplyInitialMCPPromptStateAsyncConfiguredDefersPromptInjection(t *testing.T) {
	ac := newTestAppContext(t)
	ac.MCPTargets = testMCPTargets([]mcp.ServerConfig{{Name: "filesystem"}})
	block := mcp.RenderServersPromptBlock([]mcp.ServerTools{{Name: "filesystem", Tools: []string{"mcp_filesystem_read"}}})

	applyInitialMCPPromptState(ac, true, true, block)

	if got := ac.CtxMgr.SystemPrompt().Content; strings.Contains(got, block) {
		t.Fatalf("system prompt unexpectedly contained MCP block:\n%s", got)
	}
}

func TestRuntimeMCPControlAggregatesValidationErrors(t *testing.T) {
	ac := newTestAppContext(t)
	ac.MCPTargets = testMCPTargets([]mcp.ServerConfig{
		{Name: "manual-empty", Manual: true},
		{Name: "auto-empty"},
	})
	ac.MCPMgr = mcp.NewPendingManagerWithClientInfo(ac.MCPTargets, mcp.ClientInfo{Name: "chord-test", Version: "test"}, nil)

	_, err := controlRuntimeMCP(context.Background(), ac, agent.MCPControlRequest{
		Action:  agent.MCPControlEnable,
		Servers: []string{"missing", "auto-empty", "manual-empty"},
	})
	if err == nil {
		t.Fatal("expected aggregated MCP control error")
	}
	msg := err.Error()
	for _, want := range []string{
		`unknown MCP server "missing"`,
		`MCP server "auto-empty" is not manual`,
		`enable MCP "manual-empty": must specify either command or url`,
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("aggregated error %q missing %q", msg, want)
		}
	}
}

func TestInitAppFailsOnMalformedProjectConfig(t *testing.T) {
	withTestStateDir(t)
	configHome := t.TempDir()
	projectRoot := t.TempDir()
	t.Setenv("CHORD_CONFIG_HOME", configHome)
	if err := os.WriteFile(filepath.Join(configHome, "config.yaml"), []byte(""), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(projectRoot, ".chord"), 0o755); err != nil {
		t.Fatalf("mkdir project .chord: %v", err)
	}
	// Malformed YAML cannot be partially decoded: startup must fail instead of
	// silently applying only the global config.
	if err := os.WriteFile(filepath.Join(projectRoot, ".chord", "config.yaml"), []byte("hooks: [\n"), 0o644); err != nil {
		t.Fatalf("write malformed project config: %v", err)
	}
	chdirForTest(t, projectRoot)

	if _, err := planInitAppStartup(projectRoot, projectRoot, trustOnceGate()); err == nil {
		t.Fatal("planInitAppStartup should fail for malformed project config")
	} else if !strings.Contains(err.Error(), "parse config") {
		t.Fatalf("err = %v, want a config parse error", err)
	}
}

// The tolerant loader logs and ignores config problems; startup must also
// collect them so the MainAgent can surface a one-time toast pointing at
// `chord doctor config`.
func TestCollectStartupConfigIssuesReportsIgnoredProblems(t *testing.T) {
	withTestStateDir(t)
	if err := os.WriteFile(filepath.Join(flagConfigHome, "config.yaml"), []byte("bogus_top_level: true\nmax_output_tokens: abc\n"), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	projectRoot := t.TempDir()
	chdirForTest(t, projectRoot)

	plan, err := planInitAppStartup(projectRoot, projectRoot, trustOnceGate())
	if err != nil {
		t.Fatalf("planInitAppStartup: %v", err)
	}
	issues := startupConfigIssues(plan)
	joined := strings.Join(issues, "\n")
	if !strings.Contains(joined, "bogus_top_level") || !strings.Contains(joined, "cannot unmarshal") {
		t.Fatalf("issues = %q, want unknown-key and wrong-type reports", joined)
	}
}

func TestCollectStartupConfigIssuesSkipsMissingProjectFile(t *testing.T) {
	withTestStateDir(t)
	if err := os.WriteFile(filepath.Join(flagConfigHome, "config.yaml"), []byte("providers:\n  sample:\n    type: responses\n"), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	projectRoot := t.TempDir()
	chdirForTest(t, projectRoot)

	plan, err := planInitAppStartup(projectRoot, projectRoot, trustOnceGate())
	if err != nil {
		t.Fatalf("planInitAppStartup: %v", err)
	}
	if issues := startupConfigIssues(plan); len(issues) != 0 {
		t.Fatalf("issues = %v, want none for a valid config and no project file", issues)
	}
}

func TestSkillLoadDirsIncludesAgentsSkillsByDefault(t *testing.T) {
	projectRoot := t.TempDir()
	chordHome := t.TempDir()
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  chordHome,
		Cfg:         &config.Config{},
		TrustPlan:   authorizedProjectTrustPlan(),
	}

	dirs, _ := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	got := SkillDirPaths(dirs)
	want := []string{
		filepath.Join(projectRoot, ".chord", "skills"),
		filepath.Join(projectRoot, ".agents", "skills"),
		filepath.Join(chordHome, "skills"),
	}
	if len(got) != len(want) {
		t.Fatalf("len(skillLoadDirs) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("skillLoadDirs()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSkillLoadDirsIncludeUserAgentsSkills(t *testing.T) {
	projectRoot := t.TempDir()
	chordHome := t.TempDir()
	userHome := t.TempDir()
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  chordHome,
		UserHome:    userHome,
		Cfg:         &config.Config{},
		TrustPlan:   authorizedProjectTrustPlan(),
	}

	dirs, _ := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	got := SkillDirPaths(dirs)
	want := []string{
		filepath.Join(projectRoot, ".chord", "skills"),
		filepath.Join(projectRoot, ".agents", "skills"),
		filepath.Join(chordHome, "skills"),
		filepath.Join(userHome, ".agents", "skills"),
	}
	if len(got) != len(want) {
		t.Fatalf("len(skillLoadDirs) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("skillLoadDirs()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	userDir := dirs[3]
	if userDir.Origin != skillDirOriginAgents || userDir.Scope != skillDirScopeGlobal || userDir.Root != "" {
		t.Fatalf("user .agents dir = %+v, want origin=%s scope=%s empty root", userDir, skillDirOriginAgents, skillDirScopeGlobal)
	}
	// A user-owned directory must not be held back by the project trust gate.
	allowed, blocked := filterSkillDirsByTrust([]SkillDir{userDir}, nil)
	if len(allowed) != 1 || len(blocked) != 0 {
		t.Fatalf("user .agents dir under trust gate: allowed=%v blocked=%v", allowed, blocked)
	}
	if got := globalScopeSkillDirs(dirs); len(got) != 2 || got[0].Path != filepath.Join(chordHome, "skills") || got[1].Path != filepath.Join(userHome, ".agents", "skills") {
		t.Fatalf("startup (project layer absent) dirs = %v, want config home and user .agents", got)
	}
}

func TestSkillLoadDirsOmitUserAgentsSkillsWithoutHome(t *testing.T) {
	projectRoot := t.TempDir()
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  t.TempDir(),
		Cfg:         &config.Config{},
		TrustPlan:   authorizedProjectTrustPlan(),
	}

	dirs, _ := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	got := SkillDirPaths(dirs)
	want := []string{
		filepath.Join(projectRoot, ".chord", "skills"),
		filepath.Join(projectRoot, ".agents", "skills"),
		filepath.Join(ac.ConfigHome, "skills"),
	}
	if len(got) != len(want) {
		t.Fatalf("len(skillLoadDirs) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("skillLoadDirs()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestInitialSkillLoadDirsExcludeUncoveredProjectDeclarations(t *testing.T) {
	projectRoot := t.TempDir()
	alpha := filepath.Join(projectRoot, ".chord", "skills", "alpha", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(alpha), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alpha, []byte("---\nname: alpha\ndescription: alpha helper\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	discovery, err := discoverProjectTrust(projectRoot, projectRoot, false)
	if err != nil {
		t.Fatalf("discover trusted project inputs: %v", err)
	}
	beta := filepath.Join(projectRoot, ".chord", "skills", "beta", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(beta), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(beta, []byte("---\nname: beta\ndescription: beta helper\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  t.TempDir(),
		Cfg:         &config.Config{},
		TrustPlan:   &projectTrustPlan{ApplyProject: true, Authorized: true, Inputs: discovery.Inputs},
	}

	dirs, _ := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	for _, dir := range dirs {
		if dir.Path == filepath.Join(projectRoot, ".chord", "skills") {
			t.Fatalf("initial skill scan includes directory with an uncovered declaration: %v", dir)
		}
	}
}

func TestSkillLoadDirsAppendsConfiguredPathsAfterDefaults(t *testing.T) {
	projectRoot := t.TempDir()
	chordHome := t.TempDir()
	globalExtra := filepath.Join(t.TempDir(), "global-extra")
	projectExtra := filepath.Join(t.TempDir(), "project-extra")
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  chordHome,
		Cfg: &config.Config{Skills: config.SkillsConfig{
			Paths: []string{globalExtra, projectExtra},
		}},
		TrustPlan: authorizedProjectTrustPlan(),
	}

	dirs, _ := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	got := SkillDirPaths(dirs)
	want := []string{
		filepath.Join(projectRoot, ".chord", "skills"),
		filepath.Join(projectRoot, ".agents", "skills"),
		filepath.Join(chordHome, "skills"),
		globalExtra,
		projectExtra,
	}
	if len(got) != len(want) {
		t.Fatalf("len(skillLoadDirs) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("skillLoadDirs()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestWorkDirSkillChainDeepestFirst(t *testing.T) {
	projectRoot := t.TempDir()
	workDir := filepath.Join(projectRoot, "pkg", "service", "handler")
	got := WorkDirSkillChain(projectRoot, workDir)
	want := []string{
		filepath.Join(projectRoot, "pkg", "service", "handler", ".agents", "skills"),
		filepath.Join(projectRoot, "pkg", "service", ".agents", "skills"),
		filepath.Join(projectRoot, "pkg", ".agents", "skills"),
	}
	if len(got) != len(want) {
		t.Fatalf("len(WorkDirSkillChain) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("WorkDirSkillChain()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSkillLoadDirsForWorkDirInsertsChainBeforeHome(t *testing.T) {
	projectRoot := t.TempDir()
	chordHome := t.TempDir()
	workDir := filepath.Join(projectRoot, "pkg", "service")
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  chordHome,
		Cfg:         &config.Config{},
		TrustPlan:   authorizedProjectTrustPlan(),
	}
	dirs, _ := trustedSkillDirsForWorkDir(ac, workDir)
	got := SkillDirPaths(dirs)
	want := []string{
		filepath.Join(projectRoot, ".chord", "skills"),
		filepath.Join(projectRoot, ".agents", "skills"),
		filepath.Join(projectRoot, "pkg", "service", ".agents", "skills"),
		filepath.Join(projectRoot, "pkg", ".agents", "skills"),
		filepath.Join(chordHome, "skills"),
	}
	if len(got) != len(want) {
		t.Fatalf("len(skillLoadDirsForWorkDir) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("skillLoadDirsForWorkDir()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSkillLoadDirsPrefersCheckoutOverContentRoot(t *testing.T) {
	contentRoot := t.TempDir()
	checkout := t.TempDir()
	// A linked worktree root carries a .git file rather than a directory.
	if err := os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(checkout, "pkg")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ac := &AppContext{
		ContentRoot: contentRoot,
		WorkDir:     workDir,
		ConfigHome:  t.TempDir(),
		Cfg:         &config.Config{},
		TrustPlan:   authorizedProjectTrustPlan(),
	}

	// The checkout's own skill dirs come first, then its .agents/skills chain
	// down to workDir, then the content root as the fallback for gitignored
	// project skills the checkout does not contain.
	dirs, _ := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	got := SkillDirPaths(dirs)
	want := []string{
		filepath.Join(checkout, ".chord", "skills"),
		filepath.Join(checkout, ".agents", "skills"),
		filepath.Join(checkout, "pkg", ".agents", "skills"),
		filepath.Join(contentRoot, ".chord", "skills"),
		filepath.Join(contentRoot, ".agents", "skills"),
		filepath.Join(ac.ConfigHome, "skills"),
	}
	if len(got) != len(want) {
		t.Fatalf("len(skillLoadDirs) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("skillLoadDirs()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

type noopProvider struct{}

func (noopProvider) CompleteStream(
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
	return &message.Response{}, nil
}

func (noopProvider) Complete(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
) (*message.Response, error) {
	return &message.Response{}, nil
}

func newTestAppContext(t *testing.T) *AppContext {
	t.Helper()
	projectRoot := t.TempDir()
	sessionDir := filepath.Join(projectRoot, ".chord", "sessions", "test")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}

	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{
			"test-model": {
				Limit: config.ModelLimit{
					Context: 8192,
					Output:  1024,
				},
			},
		},
	}, []string{"test-key"})
	ctxMgr := ctxmgr.NewManager(8192, 0)
	mainAgent := agent.NewMainAgent(
		context.Background(),
		llm.NewClient(providerCfg, noopProvider{}, "test-model", 1024, ""),
		ctxMgr,
		tools.NewRegistry(),
		&hook.NoopEngine{},
		sessionDir,
		"test-model",
		projectRoot,
		projectRoot,
		&config.Config{},
		nil,
		mcp.ClientInfo{Name: "chord-test", Version: "test"},
	)

	// The agent persists into sessionDir from background goroutines (usage
	// ledger, walltime segments settled when a confirm/question resolves).
	// Drain them before t.TempDir() removal runs, or cleanup races a write.
	t.Cleanup(func() {
		if err := mainAgent.Shutdown(5 * time.Second); err != nil {
			t.Logf("shutdown test main agent: %v", err)
		}
	})

	return &AppContext{
		Ctx:         context.Background(),
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		SessionDir:  sessionDir,
		CtxMgr:      ctxMgr,
		MainAgent:   mainAgent,
	}
}

// A worktree switch reloads project skills in the background. When a second
// switch starts a newer scan before the first finishes, the older result must
// not republish the catalog of the checkout the session already left.
func TestSupersededSkillScanDoesNotRepublish(t *testing.T) {
	ac := newTestAppContext(t)

	ac.skillsRefreshGen = 2
	ac.installScannedSkills(2, []*skill.Meta{{Name: "current-skill"}}, nil, nil)
	ac.installScannedSkills(1, []*skill.Meta{{Name: "stale-skill"}}, []string{"old"}, nil)

	ctx, cancel := context.WithCancel(t.Context())
	ac.Ctx = ctx
	cancel()
	ac.installScannedSkills(2, []*skill.Meta{{Name: "cancelled-skill"}}, []string{"cancelled"}, nil)
	select {
	case event := <-ac.MainAgent.Events():
		t.Fatalf("unexpected event from a discarded scan: %v", event)
	default:
	}

	ids := make([]string, 0, 1)
	for _, meta := range ac.MainAgent.CallableSkills() {
		ids = append(ids, meta.Name)
	}
	if len(ids) != 1 || ids[0] != "current-skill" {
		t.Fatalf("skills after a superseded scan = %v, want [current-skill]", ids)
	}
}

func TestStartupDiagnosticsUseLoadedSnapshot(t *testing.T) {
	withTestStateDir(t)
	path := filepath.Join(flagConfigHome, "config.yaml")
	data := `providers:
  sample:
    type: responses
    models:
      model-1: {}
model_pools:
  default: [sample/model-1]
  secondary: [sample/missing]
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	plan, err := planInitAppStartup(root, root, trustOnceGate())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	issues := startupConfigIssues(plan)
	if len(issues) != 1 || !strings.Contains(issues[0], "sample/missing") {
		t.Fatalf("issues = %v, want secondary pool diagnostic from snapshot", issues)
	}
}

func TestSkillDirsBlockUnboundProjectExtras(t *testing.T) {
	projectRoot := t.TempDir()
	chordHome := t.TempDir()
	extraDir := filepath.Join(projectRoot, "vendor", "skills")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  chordHome,
		Cfg:         &config.Config{Skills: config.SkillsConfig{Paths: []string{extraDir}}},
		TrustPlan:   &projectTrustPlan{ApplyProject: true, SkillExtrasUnbound: true},
	}

	dirs, blocked := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	for _, dir := range dirs {
		if dir.Path == extraDir {
			t.Fatalf("unbound project extra must be blocked, got dirs %+v", dirs)
		}
	}
	found := false
	for _, path := range blocked {
		if path == extraDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("blocked list must contain %q, got %v", extraDir, blocked)
	}
}

func TestSkillDirsKeepGlobalExtrasWhenProjectExtrasUnbound(t *testing.T) {
	projectRoot := t.TempDir()
	chordHome := t.TempDir()
	extraDir := filepath.Join(chordHome, "my-skills")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The extra path is declared by the user's own global config, so it stays
	// attributable to the user even when the project layer applied with its
	// skill extras unbound; only unattributable extras are blocked.
	ac := &AppContext{
		ContentRoot: projectRoot,
		WorkDir:     projectRoot,
		ConfigHome:  chordHome,
		Cfg:         &config.Config{Skills: config.SkillsConfig{Paths: []string{extraDir}}},
		GlobalCfg:   &config.Config{Skills: config.SkillsConfig{Paths: []string{extraDir}}},
		TrustPlan:   &projectTrustPlan{ApplyProject: true, SkillExtrasUnbound: true},
	}

	dirs, blocked := trustedSkillDirsForWorkDir(ac, ac.WorkDir)
	for _, dir := range dirs {
		if dir.Path == extraDir {
			return
		}
	}
	t.Fatalf("global extra must stay loaded, got dirs %+v blocked %v", dirs, blocked)
}
