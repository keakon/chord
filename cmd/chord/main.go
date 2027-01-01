// Package main is the CLI entry point for chord.
//
// The default command runs the TUI in local mode: the MainAgent runs in-process
// with the TUI, no IPC needed. The "headless" subcommand starts a stdio
// JSON control-plane server for bot/gateway integration (see cmd/chord/headless.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/keakon/golog/log"

	"github.com/charmbracelet/x/term"
	tea "github.com/keakon/bubbletea/v2"
	"github.com/spf13/cobra"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/modelcatalog"
	"github.com/keakon/chord/internal/ratelimit"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui"
	"github.com/keakon/chord/internal/worktree"
)

// CLI flags (bound in main; consumed by initApp).
var (
	flagAPIBase         string
	flagContinueSession bool
	flagResumeSession   string
	flagForkHistory     string
	flagWorktree        string
	flagYolo            bool
	// Project trust gate overrides. --skip-project-config ignores the
	// project layer for this run; --trust-project-config applies the current
	// project configuration for this run only and never persists an
	// authorization.
	flagSkipProjectConfig  bool
	flagTrustProjectConfig bool

	// Path policy overrides (CLI > env > config.yaml paths.* > XDG defaults).
	// These map to CHORD_* env vars so internal config/path resolvers stay centralized.
	flagConfigHome  string
	flagStateDir    string
	flagCacheDir    string
	flagSessionsDir string
	flagLogsDir     string
)

const localExitIdleWait = 500 * time.Millisecond

type runtimeStartupResult struct {
	runtime *Runtime
	err     error
}

func resolvePprofListenAddr() (string, error) {
	portRaw := strings.TrimSpace(os.Getenv("CHORD_PPROF_PORT"))
	if portRaw == "" {
		return "", nil
	}
	portRaw = strings.TrimPrefix(portRaw, ":")
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid CHORD_PPROF_PORT %q (expected 1-65535)", portRaw)
	}
	return fmt.Sprintf("127.0.0.1:%d", port), nil
}

type cliExitError struct {
	code int
	err  error
}

func (e cliExitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit code %d", e.code)
}

func (e cliExitError) Unwrap() error { return e.err }

func cliExitCode(err error) int {
	if exitErr, ok := errors.AsType[cliExitError](err); ok {
		return exitErr.code
	}
	if errors.Is(err, context.Canceled) {
		return 130
	}
	return 1
}

func shouldPrintCLIError(err error) bool {
	if err == nil {
		return false
	}
	if exitErr, ok := errors.AsType[cliExitError](err); ok && (exitErr.code == 130 || exitErr.code == 0 || exitErr.code == takeoverExitCode) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	return true
}

var (
	initAppRunner         = initApp
	rootTUIProgramFactory = defaultTUIProgramFactory
	rootRuntimeStarter    = createRuntime
)

func newRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "chord",
		Short:         "AI coding assistant with multi-agent orchestration",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			// Apply CLI path overrides as env vars so they participate in the
			// unified path policy resolution across all commands.
			if strings.TrimSpace(flagConfigHome) != "" {
				os.Setenv("CHORD_CONFIG_HOME", strings.TrimSpace(flagConfigHome))
			}
			if strings.TrimSpace(flagStateDir) != "" {
				os.Setenv("CHORD_STATE_DIR", strings.TrimSpace(flagStateDir))
			}
			if strings.TrimSpace(flagCacheDir) != "" {
				os.Setenv("CHORD_CACHE_DIR", strings.TrimSpace(flagCacheDir))
			}
			if strings.TrimSpace(flagSessionsDir) != "" {
				os.Setenv("CHORD_SESSIONS_DIR", strings.TrimSpace(flagSessionsDir))
			}
			if strings.TrimSpace(flagLogsDir) != "" {
				os.Setenv("CHORD_LOGS_DIR", strings.TrimSpace(flagLogsDir))
			}
			if strings.TrimSpace(flagAPIBase) == "" {
				flagAPIBase = strings.TrimSpace(os.Getenv("CHORD_API_BASE"))
			}
			// Install a newer refreshed catalog snapshot when one is cached.
			// A missing, stale, or unreadable cache keeps the embedded
			// snapshot: refresh is an explicit operation and the cache is
			// never required. `chord doctor config` reports what is
			// in effect and why a cache was not installed.
			if cachePath, cacheErr := config.ModelCatalogCachePath(); cacheErr == nil {
				_ = modelcatalog.InstallCachedCatalog(cachePath, config.ValidateCatalogProfiles)
			}
			return nil
		},
		RunE: runRoot,
	}
	rootCmd.SetVersionTemplate(cliVersionTemplate())

	rootCmd.PersistentFlags().StringVar(&flagAPIBase, "api-base", "",
		"API base URL override for provider requests (overrides CHORD_API_BASE)")

	// Storage path overrides (see docs/guides/session-storage.md).
	rootCmd.PersistentFlags().StringVar(&flagConfigHome, "config-home", "",
		"Config home directory (overrides CHORD_CONFIG_HOME)")
	rootCmd.PersistentFlags().StringVar(&flagStateDir, "state-dir", "",
		"State directory (overrides CHORD_STATE_DIR and config.yaml paths.state_dir)")
	rootCmd.PersistentFlags().StringVar(&flagCacheDir, "cache-dir", "",
		"Cache directory (overrides CHORD_CACHE_DIR and config.yaml paths.cache_dir)")
	rootCmd.PersistentFlags().StringVar(&flagSessionsDir, "sessions-dir", "",
		"Sessions root directory (overrides CHORD_SESSIONS_DIR and config.yaml paths.sessions_dir)")
	rootCmd.PersistentFlags().StringVar(&flagLogsDir, "logs-dir", "",
		"Logs directory (overrides CHORD_LOGS_DIR and config.yaml paths.logs_dir)")
	rootCmd.Flags().StringVar(&flagTakeoverSession, "takeover", "", "Take over a session from gateway-managed headless")
	rootCmd.Flags().DurationVar(&flagTakeoverTimeout, "takeover-timeout", 0, "Observation budget; 0 returns after admission")
	rootCmd.Flags().BoolVarP(&flagContinueSession, "continue", "c", false,
		"Continue the latest non-empty session in the current project")
	rootCmd.Flags().StringVarP(&flagResumeSession, "resume", "r", "",
		"Resume a specific session ID in the current project")
	rootCmd.Flags().StringVar(&flagForkHistory, "fork-history", "",
		forkHistoryFlagHelp)
	rootCmd.Flags().Lookup("fork-history").NoOptDefVal = "latest"
	rootCmd.Flags().BoolVar(&flagYolo, "yolo", false,
		"Start with YOLO mode on: release the main agent's in-scope confirmations and call-level permission limits; role capability boundaries still hold")
	rootCmd.Flags().StringVarP(&flagWorktree, "worktree", "w", "",
		"Create or enter a chord-managed git worktree by name (auto-named when empty); sessions are shared by every checkout of the repository")
	rootCmd.Flags().Lookup("worktree").NoOptDefVal = ""
	rootCmd.Flags().BoolVar(&flagWorktreeResetBranch, "reset-branch", false,
		"Reset an existing branch that no worktree has checked out to HEAD instead of refusing to recreate it (only with --worktree)")
	rootCmd.Flags().BoolVar(&flagSkipProjectConfig, "skip-project-config", false,
		"Ignore this directory's project-level configuration (.chord) for this run")
	rootCmd.Flags().BoolVar(&flagTrustProjectConfig, "trust-project-config", false,
		"Apply this directory's project-level configuration for this run without saving an authorization")

	rootCmd.AddCommand(newMCPCmd(), newTakeoverCmd(), newAuthCmd(), newConfigCmd(), newHeadlessCmd(), newACPCmd(), newDoctorCmd(), newCleanupCmd(), newWorktreeCmd(), newResumeCmd(), newImportCmd(), newSessionsCmd(), newExternalSupervisorCmd(), newNotifyCmd())
	return rootCmd
}

func applyRuntimeAPIBaseOverride(providerCfg config.ProviderConfig) config.ProviderConfig {
	if apiBase := strings.TrimSpace(flagAPIBase); apiBase != "" {
		providerCfg.APIURL = apiBase
	}
	return providerCfg
}

func main() {
	captureProgramResumeToken()
	applyDefaultGCPercent()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	rootCmd := newRootCmd()

	if err := rootCmd.ExecuteContext(ctx); err != nil {
		if shouldPrintCLIError(err) {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(cliExitCode(err))
	}
}

// runRoot is the main execution path for TUI mode. In local mode, the TUI
// runs in-process with the MainAgent — no IPC, no socket, no server spawn.
func runRoot(cmd *cobra.Command, _ []string) error {
	prevTrustDecision := flagWorktreeTrustDecision
	defer func() { flagWorktreeTrustDecision = prevTrustDecision }()
	if err := projectTrustFlagOverridesError(); err != nil {
		return err
	}
	if err := prepareRootTakeover(cmd); err != nil {
		return err
	}
	// --fork-history forks the session named by --resume before any plan or
	// lock logic runs, then rewrites the resume id to the fresh fork. This is
	// the root-command complement of `chord resume --fork-history` (which
	// locates the session cross-worktree); here the session must live in the
	// current project directory.
	if strings.TrimSpace(flagForkHistory) != "" {
		if strings.TrimSpace(flagResumeSession) == "" {
			return errors.New("--fork-history requires --resume <session-id>")
		}
		if flagContinueSession {
			return errors.New("--continue and --fork-history are mutually exclusive")
		}
		if cmd.Flags().Changed("worktree") {
			return errors.New("--fork-history cannot be combined with --worktree; run it from the project directory that owns the session")
		}
		target, err := forkBoundaryFromFlag(flagForkHistory)
		if err != nil {
			return err
		}
		newSID, chosen, seeded, err := forkResumeSessionByCurrentProject(flagResumeSession, target)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Forked session %s at compaction boundary history-%d into new session %s (%d messages)\n", flagResumeSession, chosen, newSID, seeded)
		flagResumeSession = newSID
	}

	plan, err := planRootStartup(cmd, flagContinueSession, flagResumeSession, flagWorktree)
	if err != nil {
		if errors.Is(err, ErrInvalidPprofPort) {
			log.Warnf("invalid CHORD_PPROF_PORT; pprof disabled error=%v", err)
		} else {
			return err
		}
	}

	if plan.RunSetupWizard {
		if err := maybeRunInitialSetupWizard(cmd); err != nil {
			return err
		}
	}

	// Content root and working directory.
	trustDecision := flagWorktreeTrustDecision
	if plan.PrepareWorktree {
		wtCtx := cmd.Context()
		if wtCtx == nil {
			wtCtx = context.Background()
		}
		info, decision, err := prepareStartupWorktree(wtCtx, plan.WorktreeName, flagWorktreeResetBranch, "local")
		if err != nil {
			return err
		}
		if decision != nil {
			trustDecision = decision
		}
		flagWorktreeStartupInfo = info
		flagWorktreeStartupMeta = worktreeMetaForInfo(info)
		flagWorktreeStartupReason = recovery.WorktreeSwitchCreate
		plan.SessionOptions.NewSessionMeta = flagWorktreeStartupMeta
	} else if plan.SessionOptions.ExpectedTransfer.TransferID != "" {
		startup, workDir, err := claimTakeoverStartup(cmd.Context(), plan.SessionOptions)
		if err != nil {
			return err
		}
		defer startup.SessionLock.Release()
		plan.SessionOptions.Plan = &startup
		if err := os.Chdir(workDir); err != nil {
			return fmt.Errorf("restore_failed: enter saved working directory: %w", err)
		}
	} else if id := strings.TrimSpace(plan.SessionOptions.ResumeID); id != "" {
		// A session remembers the checkout it was working in. Enter that
		// worktree before initApp so tools, the LSP root, and git status are
		// anchored there; an explicit --worktree stays authoritative.
		wtCtx := cmd.Context()
		if wtCtx == nil {
			wtCtx = context.Background()
		}
		startup, savedWorkDir, paused, err := claimPausedResumeStartup(wtCtx, id)
		if err != nil {
			return err
		}
		if paused {
			defer startup.SessionLock.Release()
			plan.SessionOptions.Plan = &startup
			if err := os.Chdir(savedWorkDir); err != nil {
				return fmt.Errorf("restore_failed: enter paused working directory: %w", err)
			}
		} else {
			info, decision := resumeSessionWorktree(wtCtx, id, "local")
			if decision != nil {
				trustDecision = decision
			}
			if info != nil {
				fmt.Fprintf(os.Stderr, "Resuming session %s in worktree %s (%s)\n", id, info.Name, info.Branch)
				if err := os.Chdir(info.Path); err != nil {
					return fmt.Errorf("chdir to worktree %q: %w", info.Name, err)
				}
				flagWorktreeStartupInfo = info
				flagWorktreeStartupMeta = worktreeMetaForInfo(info)
				flagWorktreeStartupReason = recovery.WorktreeSwitchResume
			}
		}
	} else if plan.SessionOptions.ContinueLatest {
		// --continue opens an existing session, so the checkout to work in is
		// the one that session recorded, not the launch directory. Resolve the
		// plan (and the session lock with it) here, then enter that checkout
		// before initApp anchors tools, git status and the LSP root at the
		// launch directory.
		wtCtx := cmd.Context()
		if wtCtx == nil {
			wtCtx = context.Background()
		}
		startup, info, decision, err := resolveContinueStartup(wtCtx, "local")
		if err != nil {
			return err
		}
		if decision != nil {
			trustDecision = decision
		}
		plan.SessionOptions.Plan = &startup
		switch {
		case startup.SessionDir == "":
			plan.SessionOptions.BindLaunchWorktree = true
		case info != nil:
			fmt.Fprintf(os.Stderr, "Continuing session %s in worktree %s (%s)\n", filepath.Base(startup.SessionDir), info.Name, info.Branch)
			if err := os.Chdir(info.Path); err != nil {
				return fmt.Errorf("chdir to worktree %q: %w", info.Name, err)
			}
			flagWorktreeStartupInfo = info
			flagWorktreeStartupMeta = worktreeMetaForInfo(info)
			flagWorktreeStartupReason = recovery.WorktreeSwitchResume
		}
	} else {
		// No chdir is needed. Use the configuration verified by initApp rather
		// than discovering and authorizing the project just to read the prefix.
		plan.SessionOptions.BindLaunchWorktree = true
	}
	plan.SessionOptions.ProjectTrustDecision = trustDecision

	// pprof: enabled only when CHORD_PPROF_PORT is set (e.g. "6060").
	// It always binds to 127.0.0.1 for local-only diagnostics.
	// The import of _ "net/http/pprof" registers handlers on http.DefaultServeMux
	// at init time but has no runtime overhead unless a server is started here.
	if plan.PprofListenAddr != "" {
		go func() {
			log.Infof("pprof listening addr=%v", plan.PprofListenAddr)
			if err := http.ListenAndServe(plan.PprofListenAddr, nil); err != nil {
				log.Warnf("pprof server exited error=%v", err)
			}
		}()
	}

	// Initialize the full application context (config, auth, LLM, agent, tools, etc.).
	ac, err := initAppRunner(true, "local", plan.SessionOptions)
	if err != nil {
		return err
	}
	var rt *Runtime
	acClosed := false
	rtClosed := false
	defer func() {
		if !rtClosed && rt != nil {
			rt.Close()
		}
		if !acClosed {
			ac.Close()
		}
	}()

	// Prepare the TUI model against the current MainAgent state before the
	// runtime consumes startup-resume pending state. This keeps the first frame's
	// loading/disabled UI accurate for --continue/--resume startup.
	runtimeStartCh := make(chan struct{})
	factory := rootTUIProgramFactory()
	factory.runtimePendingAtStart = true
	factory.runtimeStartupKickoff = func() tea.Msg {
		close(runtimeStartCh)
		return nil
	}
	programPlan, err := factory.build(ac, newProgramResumeReporter(ac))
	if err != nil {
		return err
	}
	tuiModel := programPlan.model
	cleanupTUI := tuiCleanup(&tuiModel, cmd.ErrOrStderr())
	defer cleanupTUI()
	endpoint, endpointErr := startRuntimeTakeover(ac, "tui")
	if endpointErr != nil {
		log.Warnf("session takeover unavailable error=%v", endpointErr)
	} else {
		defer endpoint.close()
	}

	if expected := plan.SessionOptions.ExpectedTransfer; expected.TransferID != "" {
		target := ac.MainAgent.InputDeliveryTarget()
		go func() {
			activation := recovery.TakeoverActivation{TakeoverCheckpointIdentity: expected, TargetRuntimeID: target.RuntimeID, TargetSessionEpoch: target.SessionEpoch}
			if err := ac.MainAgent.ConfirmSessionTakeover(ac.Ctx, activation); err != nil && ac.Ctx.Err() == nil {
				ac.MainAgent.NotifyRuntimeToast("Could not activate takeover: "+err.Error(), "warn")
			}
		}()
	}

	// Run the TUI directly against the in-process MainAgent.
	go func() {
		<-ac.Ctx.Done()
		programPlan.runner.Quit()
	}()

	runtimeResultCh := make(chan runtimeStartupResult, 1)
	go func() {
		select {
		case <-runtimeStartCh:
		case <-ac.Ctx.Done():
			runtimeResultCh <- runtimeStartupResult{err: ac.Ctx.Err()}
			return
		}
		runtime, runtimeErr := rootRuntimeStarter(ac)
		runtimeResultCh <- runtimeStartupResult{runtime: runtime, err: runtimeErr}
		programPlan.runner.Send(tui.RuntimeStartupResultMsg{Err: runtimeErr})
	}()

	_, tuiErr := programPlan.runner.Run()
	cleanupTUI()
	select {
	case result := <-runtimeResultCh:
		rt, err = result.runtime, result.err
	default:
		// The user can quit while runtime setup is still in progress. Cancel
		// its context before joining so startup work does not outlive the TUI.
		ac.Cancel()
		result := <-runtimeResultCh
		rt, err = result.runtime, result.err
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if rt == nil {
		return tuiErr
	}

	if status, ok := savedTakeoverStatus(ac); ok {
		if err := ac.MainAgent.ReleasePausedSession(status.TransferID); err != nil {
			return err
		}
		return cliExitError{code: takeoverExitCode}
	}

	// Graceful shutdown: when Done completed and the agent closed as expected,
	// avoid re-cancelling an already completed turn during local runtime teardown.
	skipCancelOnShutdown := tuiModel.ExpectedAgentCloseCompleted()
	shutdownLocalRuntime(ac, rt, localExitIdleWait, skipCancelOnShutdown)
	rtClosed = true
	acClosed = true
	if summary := ac.MainAgent.GetSessionSummary(); summary != nil && sessionDirHasMessages(ac.SessionDir) {
		printResumeHint(ac, summary.ID)
	}

	if tuiErr != nil && !errors.Is(tuiErr, context.Canceled) {
		return tuiErr
	}
	return nil
}

func shutdownLocalRuntime(ac *AppContext, rt *Runtime, waitTimeout time.Duration, skipCancel bool) {
	shutdownLocalRuntimeForTest(
		waitTimeout,
		skipCancel,
		func() bool {
			return rt != nil && rt.Agent != nil && rt.Agent.CancelCurrentTurn()
		},
		func(timeout time.Duration) bool {
			if rt == nil {
				return true
			}
			return rt.WaitIdleOrTimeout(timeout)
		},
		func() {
			if rt != nil {
				rt.Close()
			}
		},
		func() {
			if ac != nil {
				ac.Close()
			}
		},
	)
}

func shutdownLocalRuntimeForTest(
	waitTimeout time.Duration,
	skipCancel bool,
	cancelCurrentTurn func() bool,
	waitIdle func(time.Duration) bool,
	closeRuntime func(),
	closeApp func(),
) {
	if !skipCancel && cancelCurrentTurn != nil && cancelCurrentTurn() && waitIdle != nil {
		waitIdle(waitTimeout)
	}
	if closeRuntime != nil {
		closeRuntime()
	}
	if closeApp != nil {
		closeApp()
	}
}

func printResumeHint(ac *AppContext, sessionID string) {
	cmd := resumeHintCommand(ac, sessionID)
	if cmd == "" {
		return
	}
	if term.IsTerminal(os.Stderr.Fd()) && os.Getenv("NO_COLOR") == "" {
		fmt.Fprintf(os.Stderr, "\n\x1b[90mResume this session with:\x1b[0m\n\x1b[90m%s\x1b[0m\n", cmd)
		return
	}
	fmt.Fprintf(os.Stderr, "\nResume this session with:\n%s\n", cmd)
}

func resumeHintCommand(ac *AppContext, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	if wt := activeWorktreeInfo(ac); wt != nil && wt.Name != "" {
		return worktreeResumeCommand(wt.Name, sessionID)
	}
	return fmt.Sprintf("chord --resume %s", sessionID)
}

func worktreeResumeCommand(worktreeName, sessionID string) string {
	worktreeName = strings.TrimSpace(worktreeName)
	sessionID = strings.TrimSpace(sessionID)
	if worktreeName == "" || sessionID == "" {
		return ""
	}
	switch worktreeName {
	case "list", "remove", "finish":
		return fmt.Sprintf("chord --worktree %s --resume %s", worktreeName, sessionID)
	default:
		return fmt.Sprintf("chord worktree %s --resume %s", worktreeName, sessionID)
	}
}

func activeWorktreeInfo(ac *AppContext) *worktree.Info {
	if flagWorktreeStartupInfo != nil {
		return flagWorktreeStartupInfo
	}
	if ac == nil || ac.PathLocator == nil || ac.ProjectLocator == nil || strings.TrimSpace(ac.WorkDir) == "" {
		return nil
	}
	ctx := ac.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	mainRoot, err := worktree.GitMainRoot(ctx, ac.WorkDir)
	if err != nil {
		return nil
	}
	if samePath(mainRoot, ac.WorkDir) {
		return nil
	}
	repoID := worktree.ResolveRepoID(ctx, ac.WorkDir, mainRoot)
	idx, err := worktree.LoadRepoIndex(ac.PathLocator.StateDir, repoID)
	if err != nil || idx == nil {
		return nil
	}
	for i := range idx.Worktrees {
		entry := &idx.Worktrees[i]
		if samePath(entry.Path, ac.WorkDir) {
			return &worktree.Info{
				Name:     entry.Name,
				Branch:   entry.Branch,
				Path:     entry.Path,
				RepoRoot: mainRoot,
				RepoID:   repoID,
			}
		}
	}
	return nil
}

func samePath(a, b string) bool {
	a = filepath.Clean(strings.TrimSpace(a))
	b = filepath.Clean(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	return a == b
}

func sessionDirHasMessages(sessionDir string) bool {
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(sessionDir, identity.MainSessionLogFilename))
	return err == nil && info.Size() > 0
}

// getProviderFunc returns a ProviderConfig for the given provider; used to
// share provider config (and key cooldown state) across sessions.
type getProviderFunc func(provName string, cfg config.ProviderConfig, apiKeys []string) (*llm.ProviderConfig, error)

// getProviderImplFunc returns a Provider implementation for the given provider;
// callers may supply a cache-backed getter so transport runtime state (e.g.
// Responses WebSocket sticky-disable state) is shared per provider.
// For Codex this is correctness-sensitive, not just an optimization: WS
// incremental state is connection-scoped and therefore must survive client
// rebuilds within the same provider runtime.
type getProviderImplFunc func(provName string, cfg config.ProviderConfig, providerCfg *llm.ProviderConfig, modelID string) (llm.Provider, error)

// resolveModelRef parses a model reference string and returns the components
// needed to create an LLM client for that model. The reference format is
// "providerName/modelID[@variant]" (or just "modelID[@variant]"). Any inline
// @variant suffix is ignored here; callers are responsible for applying the
// variant to the constructed client.
//
// Returns:
//   - provCfg:      the ProviderConfig for LLM client construction
//   - impl:         the Provider implementation (Anthropic, OpenAI, etc.)
//   - modelID:      the resolved model ID
//   - maxTokens:    the model's max output tokens
//   - contextLimit: the model's context window limit
//   - err:          non-nil if the reference could not be resolved
func resolveModelRef(
	parentCtx context.Context,
	ref string,
	allProviders map[string]config.ProviderConfig,
	auth config.AuthConfig,
	credDecls config.CredentialDeclarations,
	globalProxy string,
	getProvider getProviderFunc,
	getProviderImpl getProviderImplFunc,
) (
	provCfg *llm.ProviderConfig,
	impl llm.Provider,
	resolvedModelID string,
	maxTokens int,
	contextLimit int,
	err error,
) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	var (
		provName    string
		providerCfg config.ProviderConfig
		mc          config.ModelConfig
	)
	if err = config.ValidateConfiguredModelRefs(allProviders, []string{ref}, ""); err != nil {
		return
	}
	provName, resolvedModelID, _, providerCfg, mc, err = config.ResolveConfiguredModelRef(allProviders, ref)
	if err != nil {
		return nil, nil, "", 0, 0, err
	}
	if mc.ImageGeneration != nil {
		return nil, nil, "", 0, 0, fmt.Errorf("model %q is image-only and cannot be used for conversation or auxiliary text calls", ref)
	}
	providerCfg = applyRuntimeAPIBaseOverride(providerCfg)

	creds := auth[provName]
	apiKeys := resolveProviderAPIKeys(provName, providerCfg, auth, credDecls)
	// Note: empty creds is allowed for local/self-hosted providers that don't require authentication.
	// The provider implementation will handle authentication as needed.
	normalizedProviderCfg, err := normalizeProviderConfig(provName, providerCfg, creds)
	if err != nil {
		return nil, nil, "", 0, 0, err
	}

	if getProvider == nil {
		provCfg = llm.NewProviderConfig(provName, normalizedProviderCfg, apiKeys)
		if tokenURL, clientID, ok, err := resolveProviderOAuthSettings(normalizedProviderCfg, creds); err != nil {
			return nil, nil, "", 0, 0, fmt.Errorf("resolve OAuth settings for provider %q: %w", provName, err)
		} else if ok {
			authConfigPath, pathErr := config.AuthPath()
			if pathErr == nil {
				authCopy := auth
				var authMu sync.Mutex
				authStatePath, statePathErr := config.AuthStatePath()
				if statePathErr != nil {
					return nil, nil, "", 0, 0, fmt.Errorf("resolve auth state path: %w", statePathErr)
				}
				effectiveProxy := llm.ResolveEffectiveProxy(normalizedProviderCfg.Proxy, globalProxy)
				oauthMap := oauthCredentialMapFast(creds)
				provCfg.SetOAuthRefresher(
					tokenURL,
					clientID,
					authConfigPath,
					authStatePath,
					&authCopy,
					&authMu,
					oauthMap,
					effectiveProxy,
				)
				startOAuthMetadataBackfill(parentCtx, provCfg, authConfigPath, &authCopy, &authMu, provName, creds)
				provCfg.StartCodexRateLimitPolling(func(ctx context.Context, key, accountID string) ([]*ratelimit.KeyRateLimitSnapshot, error) {
					fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
					defer cancel()
					// Keep the app ctx coupled so the poll dies with the process
					// scope that owned this provider, not only with Close().
					stopParent := context.AfterFunc(parentCtx, cancel)
					defer stopParent()
					return llm.FetchCodexUsageSnapshot(fetchCtx, provCfg, key, accountID)
				})
			}
		}
	} else {
		provCfg, err = getProvider(provName, normalizedProviderCfg, apiKeys)
		if err != nil {
			return nil, nil, "", 0, 0, err
		}
	}

	// Wire rate limiting if configured.
	if normalizedProviderCfg.RateLimit > 0 {
		provCfg.SetRateLimiter(normalizedProviderCfg.RateLimit)
	}

	// Reuse provider implementations when a cache-backed getter is available so
	// transport runtime state (e.g. Responses WebSocket chain + sticky-disable)
	// is preserved across clients, fallback models, and policy rebuilds.
	if getProviderImpl != nil {
		impl, err = getProviderImpl(provName, normalizedProviderCfg, provCfg, resolvedModelID)
		if err != nil {
			return nil, nil, "", 0, 0, err
		}
		return provCfg, impl, resolvedModelID, mc.Limit.Output, mc.Limit.Context, nil
	}

	effectiveProxy := llm.ResolveEffectiveProxy(normalizedProviderCfg.Proxy, globalProxy)
	impl, err = llm.NewProviderImpl(provCfg, effectiveProxy)
	if err != nil {
		return nil, nil, "", 0, 0, fmt.Errorf("create %s provider for %q: %w", normalizedProviderCfg.Type, ref, err)
	}

	return provCfg, impl, resolvedModelID, mc.Limit.Output, mc.Limit.Context, nil
}

// hookDefsFromConfig converts the grouped HookConfig from the YAML config
// into a flat list of hook.HookDef suitable for hook.NewCommandEngineFromList.
func hookDefsFromConfig(hc config.HookConfig) []hook.HookDef {
	var defs []hook.HookDef

	addEntries := func(point string, entries []config.HookEntry) {
		for i, e := range entries {
			if e.Command.IsZero() {
				continue
			}
			name := e.Name
			if name == "" {
				name = fmt.Sprintf("%s-%d", point, i)
			}
			defs = append(defs, hook.HookDef{
				Name:            name,
				Point:           point,
				Command:         hook.Command{Shell: e.Command.Shell, Args: append([]string(nil), e.Command.Args...)},
				Timeout:         e.Timeout,
				Tools:           append([]string(nil), e.Tools...),
				Paths:           append([]string(nil), e.Paths...),
				Agents:          append([]string(nil), e.Agents...),
				AgentKinds:      append([]string(nil), e.AgentKinds...),
				Models:          append([]string(nil), e.Models...),
				MinChangedFiles: e.MinChangedFiles,
				OnlyOnError:     e.OnlyOnError,
				Join:            e.Join,
				Result:          e.Result,
				ResultFormat:    e.ResultFormat,
				MaxResultLines:  e.MaxResultLines,
				MaxResultBytes:  e.MaxResultBytes,
				DebounceMS:      e.DebounceMS,
				Concurrency:     e.Concurrency,
				RetryOnFailure:  e.RetryOnFailure,
				RetryDelayMS:    e.RetryDelayMS,
				Environment:     e.Environment,
			})
		}
	}

	addEntries(hook.OnToolCall, hc.OnToolCall)
	addEntries(hook.OnToolResult, hc.OnToolResult)
	addEntries(hook.OnBeforeToolResultAppend, hc.OnBeforeToolResultAppend)
	addEntries(hook.OnBeforeLLMCall, hc.OnBeforeLLMCall)
	addEntries(hook.OnAfterLLMCall, hc.OnAfterLLMCall)
	addEntries(hook.OnBeforeCompress, hc.OnBeforeCompress)
	addEntries(hook.OnAfterCompress, hc.OnAfterCompress)
	addEntries(hook.OnSessionStart, hc.OnSessionStart)
	addEntries(hook.OnSessionEnd, hc.OnSessionEnd)
	addEntries(hook.OnIdle, hc.OnIdle)
	addEntries(hook.OnWaitConfirm, hc.OnWaitConfirm)
	addEntries(hook.OnWaitQuestion, hc.OnWaitQuestion)
	addEntries(hook.OnAgentError, hc.OnAgentError)
	addEntries(hook.OnToolBatchComplete, hc.OnToolBatchComplete)
	addEntries(hook.OnTaskStart, hc.OnTaskStart)
	addEntries(hook.OnTaskComplete, hc.OnTaskComplete)

	return defs
}
