package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/command"
	"github.com/keakon/chord/internal/skill"
)

func loadCustomCommands(ac *AppContext) {
	if ac == nil || ac.MainAgent == nil {
		return
	}
	projectLayerApplied := ac.projectLayerApplied()
	var projectCfgCommands map[string]string
	if projectLayerApplied && ac.ProjectCfg != nil {
		projectCfgCommands = ac.ProjectCfg.Commands
	}
	var globalCfgCommands map[string]string
	if ac.GlobalCfg != nil {
		globalCfgCommands = ac.GlobalCfg.Commands
	}
	projectCfgPath := filepath.Join(ac.ContentRoot, ".chord", "config.yaml")
	globalCfgPath := filepath.Join(ac.ConfigHome, "config.yaml")
	projectFiles := map[string][]byte{}
	if projectLayerApplied && ac.TrustPlan.CommandFiles != nil {
		projectFiles = ac.TrustPlan.CommandFiles
	}
	defs, warnings := command.Load(command.LoadOptions{
		ContentRoot:      ac.ContentRoot,
		ConfigHome:       ac.ConfigHome,
		ProjectCfg:       projectCfgCommands,
		ProjectCfgPath:   projectCfgPath,
		GlobalCfg:        globalCfgCommands,
		GlobalCfgPath:    globalCfgPath,
		ProjectFiles:     projectFiles,
		SkipProjectFiles: !projectLayerApplied,
	})
	for _, w := range warnings {
		log.Warnf("custom command warning=%v", w)
	}
	if len(defs) > 0 {
		ac.LoadedCommands = defs
		ac.MainAgent.SetCustomCommands(defs)
		log.Debugf("custom commands loaded count=%v", len(defs))
	}
}

func trustedSkillDirsForWorkDir(ac *AppContext, workDir string) ([]SkillDir, []string) {
	if ac == nil {
		return nil, nil
	}
	var extra []string
	if ac.Cfg != nil {
		extra = ac.Cfg.Skills.Paths
	}
	dirs := ResolveSkillDirs(SkillDirsInput{
		ContentRoot: ac.ContentRoot,
		WorkDir:     workDir,
		ConfigHome:  ac.ConfigHome,
		UserHome:    ac.UserHome,
		Extra:       extra,
	})
	if !ac.projectLayerApplied() {
		return globalScopeSkillDirs(dirs), nil
	}
	if ac.TrustPlan == nil {
		return dirs, nil
	}
	for i := range dirs {
		if dirs[i].Scope != skillDirScopeExtra {
			continue
		}
		root := skillTrustRoot(SkillDir{Root: dirs[i].Path, Scope: skillDirScopeExtra})
		for _, input := range ac.TrustPlan.Inputs {
			if input.Root == root {
				dirs[i].Root = dirs[i].Path
				break
			}
		}
	}
	allowed, blocked := filterSkillDirsByTrust(dirs, ac.TrustPlan.Inputs)
	if !ac.TrustPlan.SkillExtrasUnbound {
		return allowed, blocked
	}
	// The applied project config failed disclosure parsing and declared no
	// extractable skill extras, so project-declared extras would not be
	// covered by the input set. Config merging strips the same undecodable
	// leaves the disclosure parse rejects, so project extras cannot normally
	// reach this list; this check is a fail-closed net for that invariant
	// breaking. Extras attributable to the user's own global configuration
	// stay loaded; anything else is treated as project-controlled and
	// uncovered instead of letting the empty-Root passthrough load it like a
	// global directory.
	globalExtras := make(map[string]struct{})
	if ac.GlobalCfg != nil {
		for _, path := range ac.GlobalCfg.Skills.Paths {
			globalExtras[path] = struct{}{}
		}
	}
	kept := make([]SkillDir, 0, len(allowed))
	for _, dir := range allowed {
		if dir.Scope == skillDirScopeExtra && dir.Root == "" {
			if _, ok := globalExtras[dir.Path]; !ok {
				blocked = append(blocked, dir.Path)
				continue
			}
		}
		kept = append(kept, dir)
	}
	return kept, blocked
}

// globalScopeSkillDirs keeps only the directories that are not
// project-controlled: the config-home skills directory and the configured
// extra paths.
func globalScopeSkillDirs(dirs []SkillDir) []SkillDir {
	out := make([]SkillDir, 0, len(dirs))
	for _, dir := range dirs {
		if dir.Scope == skillDirScopeGlobal || dir.Scope == skillDirScopeExtra {
			out = append(out, dir)
		}
	}
	return out
}

// WorkDirSkillChain walks from projectRoot to cwd, collecting
// .agents/skills directories at each intermediate level.
// Deeper directories (closer to cwd) come first for priority.
// The projectRoot level is excluded (already added separately).
func WorkDirSkillChain(projectRoot, cwd string) []string {
	projectRoot = filepath.Clean(projectRoot)
	cwd = filepath.Clean(cwd)
	// Make cwd relative to projectRoot if it's under it.
	rel, err := filepath.Rel(projectRoot, cwd)
	if err != nil {
		return nil
	}
	if rel == "." || rel == "" || strings.HasPrefix(rel, "..") {
		return nil
	}
	// Walk intermediate path segments from deepest to shallowest.
	parts := strings.Split(rel, string(filepath.Separator))
	var result []string
	for i := len(parts); i >= 1; i-- {
		subdir := filepath.Join(append([]string{projectRoot}, parts[:i]...)...)
		result = append(result, filepath.Join(subdir, ".agents", "skills"))
	}
	return result
}

func startAsyncSkillLoad(ac *AppContext) {
	if ac == nil || ac.MainAgent == nil || ac.Cfg == nil {
		return
	}
	ac.skillsLoadOnce.Do(func() {
		refreshSkillsForWorkDir(ac, ac.WorkDir)
	})
}

// refreshSkillsForWorkDir scans the launch directory or a newly selected checkout.
// The trust gate stays closed across switches: when the project layer
// applies — under a stored authorization or a one-shot trust alike — only
// directories whose declaration files were part of the startup-discovered
// input set are scanned; a new checkout's skill directories are skipped and
// reported instead of silently widening what this run trusts.
func refreshSkillsForWorkDir(ac *AppContext, workDir string) {
	if ac == nil || ac.MainAgent == nil || ac.Cfg == nil {
		return
	}
	ac.skillsRefreshMu.Lock()
	ac.skillsRefreshGen++
	gen := ac.skillsRefreshGen
	ac.skillsRefreshMu.Unlock()

	go func() {
		// Checking source coverage walks the same directories as ScanMeta.
		// Keep both walks off the startup and worktree-switch paths.
		dirs, blocked := trustedSkillDirsForWorkDir(ac, workDir)
		loaded, err := skill.NewLoader(SkillDirPaths(dirs)).ScanMeta()
		ac.installScannedSkills(gen, loaded, blocked, err)
	}()
}

func notifyBlockedSkillDirs(ac *AppContext, blocked []string) {
	if len(blocked) == 0 {
		return
	}
	for _, dir := range blocked {
		log.Warnf("skill directory not covered by the project inputs trusted at startup; skipped path=%v", dir)
	}
	if ac == nil || ac.MainAgent == nil {
		return
	}
	coverage := "the project configuration trusted at startup"
	if ac.TrustPlan != nil && ac.TrustPlan.Authorized {
		coverage = "the project authorization"
	}
	message := fmt.Sprintf("%d skill director%s not covered by %s were skipped",
		len(blocked), pluralEnding(len(blocked), "y", "ies"), coverage)
	ac.MainAgent.NotifyRuntimeToast(message, "warn")
}

func pluralEnding(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

func (ac *AppContext) installScannedSkills(gen uint64, loadedSkills []*skill.Meta, blocked []string, skillErr error) {
	ac.skillsRefreshMu.Lock()
	defer ac.skillsRefreshMu.Unlock()
	if ac.skillsRefreshGen != gen || ac.Ctx.Err() != nil {
		return
	}
	notifyBlockedSkillDirs(ac, blocked)
	if skillErr != nil {
		log.Warnf("skill loading failed error=%v", skillErr)
		ac.MainAgent.MarkSkillsReady()
		return
	}
	ac.MainAgent.SetSkills(loadedSkills)
	if len(loadedSkills) > 0 {
		log.Debugf("skills discovered count=%v", len(loadedSkills))
	}
}
