package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/lsp"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/power"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

// Runtime owns local-mode wiring around a MainAgent. The AppContext still owns
// the agent lifecycle and remains responsible for shutdown via ac.Close().
type Runtime struct {
	Agent          *agent.MainAgent
	powerMgr       *power.Manager // nil if prevent_sleep not enabled
	notifyReceiver *notify.Receiver
}

func createRuntime(ac *AppContext) (*Runtime, error) {
	if ac == nil || ac.MainAgent == nil {
		return nil, fmt.Errorf("runtime requires an initialized main agent")
	}
	if ac.Registry == nil {
		return nil, fmt.Errorf("runtime requires an initialized tool registry")
	}
	notifyRuntimeID := ac.MainAgent.InputDeliveryTarget().RuntimeID
	notifyReceiver, err := notify.NewReceiver(ac.Ctx, notify.ReceiverOptions{
		RuntimeID: notifyRuntimeID,
		Handler:   ac.MainAgent.HandleScriptNotification,
	})
	if err != nil {
		return nil, err
	}
	ac.MainAgent.SetScriptNotifyIssuer(notifyReceiver, notifyRuntimeID)

	ensureRuntimeLSP(ac)

	// Publish the resource controller before installing status providers: their
	// closures read it from the TUI goroutine, so it must be complete and
	// immutable before the callbacks become visible.
	resourceCtrl := newRuntimeResourceController(ac.Ctx, ac.LSPManager, ac.MCPMgr, nil, ac.MainAgent.NotifyEnvStatusUpdated)
	resourceCtrl.restoreMCP = restoreRuntimeMCP(ac, resourceCtrl)
	ac.RuntimeResources = resourceCtrl
	configureRuntimeStateProviders(ac)

	// Wire power manager if prevent_sleep is enabled.
	var powerMgr *power.Manager
	if ac.Cfg != nil && ac.Cfg.PreventSleep != nil && *ac.Cfg.PreventSleep {
		powerMgr = power.NewManager(power.NewBackend())
		ac.MainAgent.SetActivityObserver(combineActivityObservers(
			&activityObserverAdapter{mgr: powerMgr},
			resourceCtrl,
		))
		log.Debug("prevent_sleep enabled: will request sleep prevention during agent activity")
	} else {
		ac.MainAgent.SetActivityObserver(resourceCtrl)
	}
	ac.MainAgent.SetBusyPreparationHook(resourceCtrl.EnsureReady)

	confirmTimeout := time.Duration(ac.Cfg.ConfirmTimeout) * time.Second
	startRuntimeMCP(ac)
	startRuntimeWarmups(ac)
	wireMainAgentRuntime(ac.Ctx, ac.MainAgent, ac.Registry, confirmTimeout, ac.Cfg.Context.Compaction.ModelDrivenEnabled(), ac.ACPMode)

	return &Runtime{Agent: ac.MainAgent, powerMgr: powerMgr, notifyReceiver: notifyReceiver}, nil
}

func wireMainAgentRuntime(ctx context.Context, mainAgent *agent.MainAgent, reg *tools.Registry, confirmTimeout time.Duration, modelDrivenCompaction, acpMode bool) {
	mainAgent.SetConfirmFunc(func(ctx context.Context, toolName, args string, needsApproval, alreadyAllowed []string, needsApprovalRules, alreadyAllowedRules []permission.Rule) (agent.ConfirmResponse, error) {
		resp, err := mainAgent.AwaitConfirmWithRuleContext(ctx, toolName, args, confirmTimeout, needsApproval, alreadyAllowed, needsApprovalRules, alreadyAllowedRules)
		if err != nil {
			return agent.ConfirmResponse{}, err
		}
		return resp, nil
	})

	if !acpMode {
		reg.Register(tools.NewQuestionTool(mainAgent.ExecuteQuestion))
	}

	reg.Register(tools.NewDoneTool())
	// Record the capability on the agent exactly when the tool registration
	// decision is made: modelDrivenCompactionEnabled gates the Long-session
	// context-management system-prompt block, the compact_context visibility
	// checks, and the context-pressure overlays, so the flag must mirror the
	// registration decision made here.
	mainAgent.SetModelDrivenCompactionEnabled(modelDrivenCompaction)
	if modelDrivenCompaction {
		reg.Register(tools.NewCompactContextTool(tools.CompactContextValidator{
			// The continuation-state budget is the same number the agent's own
			// event-loop validation applies (agent.CompactContinuationStateMaxTokens);
			// estimation is inherited from the agent's calibrated estimator at
			// validation time and falls back to the conservative bytes/3
			// default here. WorkDir anchors state_files spellings the same
			// way the file tools' BaseDir does, so the model-facing display
			// paths and the accepted entries agree.
			ContinuationStateMaxTokens: agent.CompactContinuationStateMaxTokens,
			WorkDir:                    mainAgent.WorkDir,
			// Baked at registration so the description (hashed into the
			// frozen tool surface) stays stable within the session; the
			// todo-sync guidance only names todo_write when the model can
			// actually call it.
			TodoWriteVisible: mainAgent.MainToolVisible(tools.NameTodoWrite),
			EstimateTokens: func(text string) int {
				return mainAgent.EstimateTokensForText(text)
			},
		}))
	}

	go mainAgent.Run(ctx)
}

func (rt *Runtime) Close() {
	if rt == nil {
		return
	}
	if rt.notifyReceiver != nil {
		if err := rt.notifyReceiver.Close(); err != nil {
			log.Warnf("script notification runtime cleanup failed: %v", err)
		}
		rt.notifyReceiver = nil
	}
	if rt.powerMgr != nil {
		if err := rt.powerMgr.Close(); err != nil {
			log.Warnf("prevent_sleep runtime cleanup failed: %v", err)
		}
	}
	if rt.Agent != nil {
		rt.Agent.SetBusyPreparationHook(nil)
	}
	if rt.Agent != nil {
		rt.Agent.ClearPendingInteractions()
	}
}

func (rt *Runtime) WaitIdleOrTimeout(timeout time.Duration) bool {
	if rt == nil || rt.Agent == nil {
		return true
	}

	// A GlobalIdleEvent buffered before this call (for example the startup
	// quiescence event) is stale by the time it is read: it describes an earlier
	// quiescence, not the work the caller is waiting on. The live global-idle
	// state decides, so a leftover event cannot make the wait return early while
	// a turn is still running.
	if rt.Agent.IsGlobalIdle() {
		return true
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case evt, ok := <-rt.Agent.Events():
			if !ok {
				return true
			}
			if _, ok := evt.(agent.GlobalIdleEvent); ok && rt.Agent.IsGlobalIdle() {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

func ensureRuntimeLSP(ac *AppContext) {
	if ac == nil || ac.Cfg == nil || len(ac.Cfg.LSP) == 0 || ac.LSPManager != nil {
		return
	}

	ac.LSPManager = lsp.NewManager(ac.Cfg, ac.WorkDir, nil, ac.PathLocator)
	ac.Registry.Register(tools.ReadTool{LSP: ac.LSPManager, BaseDir: ac.WorkDir})
	ac.Registry.Register(tools.WriteTool{LSP: ac.LSPManager, BaseDir: ac.WorkDir})
	ac.Registry.Register(tools.ApplyPatchTool{LSP: ac.LSPManager, BaseDir: ac.WorkDir})
	ac.Registry.Register(tools.EditTool{LSP: ac.LSPManager, BaseDir: ac.WorkDir})
	ac.Registry.Register(tools.DeleteTool{LSP: ac.LSPManager, BaseDir: ac.WorkDir})
}

// rebindLSPForWorkDir changes the default LSP directory after a worktree switch.
// Existing clients and diagnostics remain associated with their own roots.
func (ac *AppContext) rebindLSPForWorkDir(workDir string) error {
	if ac == nil || ac.LSPManager == nil {
		return nil
	}
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		return nil
	}
	ctx := ac.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := ac.LSPManager.RebindToProjectRoot(stopCtx, workDir); err != nil {
		return err
	}
	if ac.MainAgent != nil {
		ac.MainAgent.NotifyEnvStatusUpdated()
	}
	return nil
}

func configureRuntimeStateProviders(ac *AppContext) {
	if ac == nil || ac.MainAgent == nil {
		return
	}

	configureRuntimeMCPAuth(ac)

	// Capture the providers' dependencies before publishing the closures. The
	// TUI invokes these callbacks from its render goroutine while runtime
	// wiring is still running, so the closures must not read fields that can
	// still be assigned later.
	lspMgr := ac.LSPManager
	mcpMgr := ac.MCPMgr
	mcpCatalog := ac.MCPCatalog
	if mcpMgr != nil && mcpCatalog == nil {
		mcpCatalog = mcp.NewCatalog(mcpMgr)
		ac.MCPCatalog = mcpCatalog
	}
	runtimeCtrl := ac.RuntimeResources

	ac.MainAgent.SetLSPStatusFunc(
		func() []agent.LSPServerDisplay { return lspServerDisplayList(lspMgr, runtimeCtrl) },
	)
	if lspMgr != nil {
		ac.MainAgent.SetLSPFollowupSource(lspFollowupSource{mgr: lspMgr})
	}
	ac.MainAgent.SetLSPSessionFuncs(
		func() {
			if lspMgr == nil {
				return
			}
			lspMgr.ResetTouched()
			lspMgr.ResetReviews()
			lspMgr.ResetReportedDiagnostics()
			ac.MainAgent.NotifyEnvStatusUpdated()
		},
		func(msgs []message.Message) {
			if lspMgr == nil {
				return
			}
			lspMgr.RestoreReportedDiagnostics(lsp.RebuildReportedDiagnosticsFromMessages(msgs, ac.WorkDir))
			lspMgr.RebuildTouchedPaths(agent.RebuildTouchedPathsFromMessages(msgs, ac.WorkDir))
			lspMgr.RebuildReviewSnapshots(lsp.RebuildReviewSnapshotsFromMessages(msgs))
			ac.MainAgent.NotifyEnvStatusUpdated()
		},
	)
	ac.MainAgent.SetMCPStatusFunc(func() []agent.MCPServerDisplay {
		return mcpServerDisplayList(mcpMgr, mcpCatalog, runtimeCtrl)
	})
	ac.MainAgent.SetMCPKnownToolNamesFunc(func(serverName string) []string {
		if mcpMgr == nil {
			return nil
		}
		return mcpMgr.KnownRegisteredToolNames(serverName)
	})
	ac.MainAgent.SetMCPControlFunc(func(ctx context.Context, req agent.MCPControlRequest) (agent.MCPControlResult, error) {
		return controlRuntimeMCP(ctx, ac, req)
	})
}

func controlRuntimeMCP(ctx context.Context, ac *AppContext, req agent.MCPControlRequest) (agent.MCPControlResult, error) {
	// Ensure MCP startup wiring has run before manual control operations.
	startRuntimeMCP(ac)
	if ac.MCPMgr == nil {
		return agent.MCPControlResult{}, fmt.Errorf("MCP is not configured")
	}
	if ctx == nil {
		ctx = ac.Ctx
	}
	// MCP connections and the catalog are process-wide, while desired
	// enablement is session-scoped. Serialize controls with startup, restore,
	// and idle reload so a stale control cannot leave the active session with
	// the previous session's connections.
	if err := ac.acquireMCPRuntime(ctx); err != nil {
		return agent.MCPControlResult{}, err
	}
	defer ac.releaseMCPRuntime()
	if ac.MCPCatalog == nil {
		ac.MCPCatalog = mcp.NewCatalog(ac.MCPMgr)
	}

	activeSessionDir := ""
	if ac.MainAgent != nil {
		activeSessionDir = ac.MainAgent.SessionDir()
	}
	intentSessionDir := strings.TrimSpace(req.SessionDir)
	if intentSessionDir == "" {
		intentSessionDir = activeSessionDir
	}
	staleSession := strings.TrimSpace(req.SessionDir) != "" && intentSessionDir != strings.TrimSpace(activeSessionDir)

	configsByName := make(map[string]mcp.Target, len(ac.MCPTargets))
	for _, cfg := range ac.MCPTargets {
		configsByName[cfg.Config.Name] = cfg
	}
	var targets []string
	if len(req.Servers) == 0 {
		for _, cfg := range ac.MCPTargets {
			if cfg.Config.Manual {
				targets = append(targets, cfg.Config.Name)
			}
		}
	} else {
		targets = append([]string(nil), req.Servers...)
	}

	var errs []error
	// Only manual MCP servers can be controlled via /mcp.
	for _, name := range targets {
		cfg, ok := configsByName[name]
		if !ok {
			errs = append(errs, fmt.Errorf("unknown MCP server %q", name))
			continue
		}
		if !cfg.Config.Manual {
			errs = append(errs, fmt.Errorf("MCP server %q is not manual; only manual MCP servers can be enabled/disabled", name))
		}
	}

	manualByName := make(map[string]struct{}, len(configsByName))
	for name, cfg := range configsByName {
		if cfg.Config.Manual {
			manualByName[name] = struct{}{}
		}
	}
	intentNames, intentErr := mcpIntentAfterControl(intentSessionDir, req.Action, targets, manualByName)
	if req.Action != agent.MCPControlEnable && req.Action != agent.MCPControlDisable {
		errs = append(errs, fmt.Errorf("unknown MCP action %q", req.Action))
	}
	if intentErr != nil && staleSession {
		return agent.MCPControlResult{}, fmt.Errorf("load MCP session intent: %w", intentErr)
	}
	if staleSession {
		if intentErr == nil {
			if err := persistMCPEnabledIntent(intentSessionDir, intentNames); err != nil {
				return agent.MCPControlResult{}, fmt.Errorf("persist MCP enable intent: %w", err)
			}
		}
		// The control belongs to a session that is no longer active. Its done
		// event is fenced by the agent readiness generation; do not connect or
		// disconnect anything in the current session's shared runtime.
		return agent.MCPControlResult{}, errors.Join(errs...)
	}

	var enabledOK, disabledOK []string
	switch req.Action {
	case agent.MCPControlEnable:
		for _, name := range targets {
			cfg, ok := configsByName[name]
			if !ok || !cfg.Config.Manual {
				// already captured above
				continue
			}
			// Record intent before connecting. A failed first connection remains
			// enabled-but-unavailable and can be retried without losing the user's
			// explicit choice. Already connected servers are not reconnected.
			ac.MCPCatalog.SetDesiredEnabled(name, true)
			if ac.MCPMgr.Client(name) == nil {
				if err := ac.MCPMgr.ConnectOne(ctx, cfg); err != nil {
					errs = append(errs, fmt.Errorf("enable MCP %q: %w", name, err))
					continue
				}
			}
			enabledOK = append(enabledOK, name)
		}
	case agent.MCPControlDisable:
		for _, name := range targets {
			cfg, ok := configsByName[name]
			if !ok || !cfg.Config.Manual {
				continue
			}
			ac.MCPMgr.RetireConnection(name, mcp.RetireDisabled)
			ac.MCPCatalog.SetDesiredEnabled(name, false)
			disabledOK = append(disabledOK, name)
		}
	default:
		// already captured above
	}

	persistedNames := ac.MCPCatalog.EnabledServerNames()
	if intentErr == nil {
		persistedNames = intentNames
	}
	if err := persistMCPEnabledIntent(intentSessionDir, persistedNames); err != nil {
		errs = append(errs, fmt.Errorf("MCP enable intent applied but not persisted: %w", err))
	}
	// A session switch may happen while ConnectOne/Disconnect is in flight.
	// The switch's restore waits on this gate, so reconcile here before
	// releasing it; the later restore remains harmless.
	if ac.MainAgent != nil {
		if currentSessionDir := ac.MainAgent.SessionDir(); currentSessionDir != intentSessionDir {
			if err := restoreMCPIntentForSession(ctx, ac, currentSessionDir); err != nil {
				log.Warnf("MCP control crossed a session switch; active intent restore failed error=%v", err)
			}
		}
	}

	mcpTools, toolErr := ac.MCPCatalog.DiscoverAllTools(ctx)
	if toolErr != nil {
		errs = append(errs, toolErr)
	}
	block := mcp.ConnectedServersPromptBlock(ctx, ac.MCPMgr)
	return agent.MCPControlResult{Tools: mcpTools, PromptBlock: block, Enabled: enabledOK, Disabled: disabledOK}, errors.Join(errs...)
}

func mcpIntentAfterControl(sessionDir string, action agent.MCPControlAction, targets []string, manualByName map[string]struct{}) ([]string, error) {
	meta, err := recovery.LoadSessionMeta(sessionDir)
	if err != nil {
		return nil, err
	}
	var names []string
	if meta != nil {
		names = append(names, meta.MCPEnabledServers...)
	}
	intent := make(map[string]struct{}, len(names)+len(targets))
	for _, name := range recovery.NormalizeMCPEnabledServers(names) {
		if _, ok := manualByName[name]; ok {
			intent[name] = struct{}{}
		}
	}
	for _, name := range targets {
		if _, ok := manualByName[name]; !ok {
			continue
		}
		switch action {
		case agent.MCPControlEnable:
			intent[name] = struct{}{}
		case agent.MCPControlDisable:
			delete(intent, name)
		}
	}
	result := make([]string, 0, len(intent))
	for name := range intent {
		result = append(result, name)
	}
	return recovery.NormalizeMCPEnabledServers(result), nil
}

// persistMCPEnabledIntent writes the current manual-MCP enabled intent into the
// metadata of the session that issued the control request. The directory is
// captured on the agent event loop at dispatch time, so an in-flight control
// cannot race a session switch into writing the old session's intent into the
// new session's metadata. Desired-enabled servers remain persisted when a
// connection attempt fails so a later restore can retry them.
func persistMCPEnabledIntent(sessionDir string, names []string) error {
	if strings.TrimSpace(sessionDir) == "" {
		return fmt.Errorf("session directory unavailable")
	}
	return recovery.SetMCPEnabledServers(sessionDir, names)
}

// restoreMCPIntent reconciles connections with the active session's persisted
// manual-MCP enabled intent. It never clears a desired-enabled server on
// connect failure: enabled means "should try", not "connected".
func restoreMCPIntent(ctx context.Context, ac *AppContext) error {
	if ac == nil {
		return nil
	}
	sessionDir := ac.SessionDir
	if ac.MainAgent != nil {
		sessionDir = ac.MainAgent.SessionDir()
	}
	return restoreMCPIntentForSession(ctx, ac, sessionDir)
}

func restoreMCPIntentForSession(ctx context.Context, ac *AppContext, sessionDir string) error {
	if ac == nil || ac.MCPMgr == nil || ac.MCPCatalog == nil {
		return nil
	}
	var persisted []string
	if sessionDir != "" {
		meta, err := recovery.LoadSessionMeta(sessionDir)
		if err != nil {
			return fmt.Errorf("load MCP session intent: %w", err)
		}
		if meta != nil {
			persisted = meta.MCPEnabledServers
		}
	}
	manualBy := make(map[string]mcp.Target, len(ac.MCPTargets))
	for _, cfg := range ac.MCPTargets {
		if cfg.Config.Manual {
			manualBy[cfg.Config.Name] = cfg
		}
	}
	want := make(map[string]struct{}, len(persisted))
	for _, name := range persisted {
		if _, ok := manualBy[name]; !ok {
			log.Debugf("MCP enabled server %q not present in config; ignoring restored intent", name)
			continue
		}
		want[name] = struct{}{}
	}

	// Disconnect manual servers that are currently connected but no longer wanted.
	for _, cfg := range ac.MCPTargets {
		if !cfg.Config.Manual {
			continue
		}
		if _, ok := want[cfg.Config.Name]; ok {
			continue
		}
		ac.MCPCatalog.SetDesiredEnabled(cfg.Config.Name, false)
		ac.MCPMgr.RetireConnection(cfg.Config.Name, mcp.RetireDisabled)
	}

	// Connect wanted manual servers that are not connected yet, in stable order.
	wantedNames := make([]string, 0, len(want))
	for name := range want {
		wantedNames = append(wantedNames, name)
	}
	sort.Strings(wantedNames)
	for _, name := range wantedNames {
		ac.MCPCatalog.SetDesiredEnabled(name, true)
		if ac.MCPMgr.Client(name) != nil {
			continue
		}
		// Restored intent reconnects through the deferred entry point so a
		// startup: deferred stdio server resumes dormant on its cached catalog;
		// the explicit /mcp enable action still connects immediately.
		if err := ac.MCPMgr.ConnectOneDeferred(ctx, manualBy[name]); err != nil {
			log.Warnf("MCP enabled server %q connect failed error=%v", name, err)
			// Keep desired intent; the endpoint stays pending/unavailable for retry.
		}
	}
	return nil
}

func loadSynchronousMCPState(ctx context.Context, ac *AppContext) (agent.MCPControlResult, error) {
	if err := restoreMCPIntent(ctx, ac); err != nil {
		return agent.MCPControlResult{}, err
	}
	return loadMCPState(ctx, ac.MCPCatalog, ac.MCPMgr)
}

// restoreMCPSessionIntentAsync reconciles MCP connections with the target
// session's persisted manual intent after a runtime session switch (/resume,
// /new, fork). It runs behind the agent's MCP readiness barrier so the first
// request of the new session cannot race catalog preparation.
func restoreMCPSessionIntentAsync(ac *AppContext) {
	if ac == nil || ac.MainAgent == nil || ac.MCPMgr == nil {
		return
	}
	if ac.MCPCatalog == nil {
		ac.MCPCatalog = mcp.NewCatalog(ac.MCPMgr)
	}
	sessionDir := ac.MainAgent.SessionDir()
	readyGeneration, restoreGeneration, restoreCtx := beginMCPRestore(ac)
	ac.MainAgent.NotifyEnvStatusUpdated()
	go runMCPRestoreFlow(ac, sessionDir, readyGeneration, restoreGeneration, restoreCtx, false)
}

// runMCPRestoreFlow is the shared body of the startup and session-switch
// restore goroutines: barrier-fenced intent restore, an optional initial
// ConnectAll, then discovery delivery for readyGeneration. Stale generations
// hand the current barrier an empty surface instead of leaving it blocked.
func runMCPRestoreFlow(ac *AppContext, sessionDir string, readyGeneration agent.MCPReadyGeneration, restoreGeneration uint64, restoreCtx context.Context, connectAll bool) {
	defer finishMCPRestore(ac, restoreGeneration)
	if err := ac.acquireMCPRuntime(restoreCtx); err != nil {
		ac.MainAgent.SetRuntimeMCPDiscoveryForGeneration(readyGeneration, nil, "")
		return
	}
	defer ac.releaseMCPRuntime()
	if ac.mcpRestoreGen.Load() != restoreGeneration {
		ac.MainAgent.SetRuntimeMCPDiscoveryForGeneration(readyGeneration, nil, "")
		return
	}
	if connectAll {
		// Restore connection pass. Deferred-startup stdio servers resume dormant
		// on their cached catalog; a fresh process has no cache, so a cold start
		// still connects everything eagerly here.
		ac.MCPMgr.ConnectAllDeferred(restoreCtx, ac.MCPTargets)
	}
	if !connectAll {
		for _, target := range ac.MCPTargets {
			if !target.Config.Manual && ac.MCPMgr.Client(target.Config.Name) == nil {
				_ = ac.MCPMgr.ConnectOneDeferred(restoreCtx, target)
			}
		}
	}
	if err := restoreMCPIntentForSession(restoreCtx, ac, sessionDir); err != nil {
		log.Warnf("MCP intent restore failed error=%v", err)
	}
	if ac.mcpRestoreGen.Load() != restoreGeneration {
		ac.MainAgent.SetRuntimeMCPDiscoveryForGeneration(readyGeneration, nil, "")
		return
	}
	result, err := loadMCPState(restoreCtx, ac.MCPCatalog, ac.MCPMgr)
	if err != nil {
		log.Warnf("MCP tool discovery failed error=%v", err)
	}
	ac.MainAgent.SetRuntimeMCPDiscoveryForGeneration(readyGeneration, result.Tools, result.PromptBlock)
	ac.MainAgent.NotifyEnvStatusUpdated()
}

// beginMCPRestore takes the readiness-barrier generation and the restore
// generation as one pair under the restore state lock, so two concurrent
// entry points cannot interleave the two counters in opposite orders and
// deliver an empty surface against the surviving barrier.
func beginMCPRestore(ac *AppContext) (agent.MCPReadyGeneration, uint64, context.Context) {
	if ac.MCPMgr != nil {
		ac.MCPMgr.InvalidateCandidates()
	}
	parent := ac.Ctx
	if parent == nil {
		parent = context.Background()
	}
	ac.mcpRestoreStateMu.Lock()
	defer ac.mcpRestoreStateMu.Unlock()
	readyGeneration := ac.MainAgent.ResetMCPReady()
	generation := ac.mcpRestoreGen.Add(1)
	if ac.mcpRestoreCancel != nil {
		ac.mcpRestoreCancel()
	}
	ctx, cancel := context.WithCancel(parent)
	ac.mcpRestoreCancel = cancel
	return readyGeneration, generation, ctx
}

func finishMCPRestore(ac *AppContext, generation uint64) {
	ac.mcpRestoreStateMu.Lock()
	defer ac.mcpRestoreStateMu.Unlock()
	if ac.mcpRestoreGen.Load() == generation {
		if ac.mcpRestoreCancel != nil {
			ac.mcpRestoreCancel()
		}
		ac.mcpRestoreCancel = nil
	}
}

func startRuntimeMCP(ac *AppContext) {
	if ac == nil || ac.MainAgent == nil || ac.Registry == nil || ac.MCPMgr == nil || len(ac.MCPTargets) == 0 {
		return
	}
	ac.mcpStartOnce.Do(func() {
		ac.mcpRuntimeStarted.Store(true)
		if ac.MCPCatalog == nil {
			ac.MCPCatalog = mcp.NewCatalog(ac.MCPMgr)
		}
		// Register sentinels from configuration before connecting so SubAgents
		// never race the main runtime to initialize the same server.
		var mainServerNames []string
		for _, cfg := range ac.MCPTargets {
			mainServerNames = append(mainServerNames, cfg.Config.Name)
		}
		ac.MainAgent.RegisterMainMCPServers(mainServerNames)

		// Block initial requests until MCP has either connected or failed.
		readyGeneration, restoreGeneration, restoreCtx := beginMCPRestore(ac)
		sessionDir := ac.MainAgent.SessionDir()
		ac.MainAgent.NotifyEnvStatusUpdated()

		go runMCPRestoreFlow(ac, sessionDir, readyGeneration, restoreGeneration, restoreCtx, true)
	})
}

func startRuntimeWarmups(ac *AppContext) {
	if ac == nil || ac.MainAgent == nil {
		return
	}
	go func() {
		if err := ac.MainAgent.PrewarmModelPolicy(); err != nil {
			log.Warnf("main-agent model policy prewarm failed error=%v", err)
		}
	}()
	ac.MainAgent.InvalidateDirectoryInstructions()
}
