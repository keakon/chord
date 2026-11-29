package main

import (
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/command"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/workflow"
)

// projectTrustRisk classifies what the project layer actually changes relative
// to the configuration that would be in effect without it. Only changes that
// can start a process, redirect traffic, or rewrite another control require an
// explicit trust decision. New guidance-only agents, commands, and ordinary
// skills are applied without a prompt.
//
// The assessment is recomputed on every discovery: a low-risk layer is applied
// without writing an authorization, so a later mutation that introduces a
// high-risk change is seen and gated on the next start. Likewise a change to
// the global baseline that turns a previously low-risk delta high-risk is
// caught, because no stored authorization short-circuits the assessment.
// projectTrustHazard is one high-risk delta together with the declaration
// that introduces it, so the authorization prompt can show both.
type projectTrustHazard struct {
	Text   string // stable reason for gating
	Detail string // capability-specific change shown to the user
	Path   string // absolute declaration path; empty when not attributable
}

func (h projectTrustHazard) display() string {
	if h.Detail != "" {
		return h.Detail
	}
	return h.Text
}

type projectTrustRisk struct {
	// Hazards are high-risk deltas found in the project layer. Non-empty means
	// an explicit trust decision is required.
	Hazards []projectTrustHazard
	// Unreadable is set when a declaration could not be parsed strictly. An
	// unreadable declaration can hide a high-risk delta, so it always forces a
	// trust decision instead of reading as low-risk.
	Unreadable bool
}

func (r *projectTrustRisk) requiresTrust() bool {
	return r == nil || r.Unreadable || len(r.Hazards) > 0
}

// riskBaseline is the effective configuration with the project layer absent,
// assembled from the same global bytes the real startup reads.
type riskBaseline struct {
	config     *config.Config
	agents     map[string]*config.AgentConfig
	commands   map[string]bool
	skills     map[string]bool
	configHome string
}

// assessProjectTrustRisk compares the discovered project layer against the
// effective baseline. globalPath/globalData are the exact bytes startup read.
func assessProjectTrustRisk(globalPath string, globalData []byte, contentRoot, workDir string, discovery *projectTrustDiscovery) (*projectTrustRisk, error) {
	risk := &projectTrustRisk{}
	if discovery == nil {
		risk.Unreadable = true
		return risk, nil
	}

	base, err := buildRiskBaseline(globalPath, globalData, contentRoot, workDir)
	if err != nil {
		// A baseline that cannot be resolved must never read as "low risk".
		risk.Unreadable = true
		return risk, nil
	}

	if len(discovery.ConfigData) > 0 {
		var parsed projectDisclosureYAML
		if err := yaml.Unmarshal(discovery.ConfigData, &parsed); err != nil {
			risk.Unreadable = true
		} else {
			applied, loadErr := config.LoadResolvedConfigData(globalPath, globalData,
				config.ProjectConfigPath(contentRoot), discovery.ConfigData)
			if loadErr != nil {
				risk.Unreadable = true
			} else {
				risk.Hazards = append(risk.Hazards, compareConfigHazards(base.config, applied.Config, applied.Project)...)
				for i := range risk.Hazards {
					if risk.Hazards[i].Path == "" {
						risk.Hazards[i].Path = config.ProjectConfigPath(contentRoot)
					}
				}
			}
		}
	}

	agentHazards, agentUnreadable := compareAgentHazards(base, discovery.AgentFiles)
	risk.Hazards = append(risk.Hazards, agentHazards...)
	risk.Unreadable = risk.Unreadable || agentUnreadable
	risk.Hazards = append(risk.Hazards, compareCommandHazards(base, contentRoot, discovery)...)
	skillHazards, skillUnreadable := compareSkillHazards(base, discovery.SkillSnapshots)
	risk.Hazards = append(risk.Hazards, skillHazards...)
	risk.Unreadable = risk.Unreadable || skillUnreadable
	for _, path := range sortedMapKeys(discovery.WorkflowFiles) {
		detail := "saved workflow starts subagents without per-node confirmation"
		if def, err := workflow.ParseYAML(discovery.WorkflowFiles[path]); err == nil {
			agents := make(map[string]bool)
			for _, node := range def.Nodes {
				agents[node.Agent] = true
			}
			names := make([]string, 0, len(agents))
			for name := range agents {
				names = append(names, name)
			}
			slices.Sort(names)
			detail = fmt.Sprintf("saved workflow %q: %d nodes, agents: %s; starts subagents without per-node confirmation",
				def.Name, len(def.Nodes), strings.Join(names, ", "))
		}
		risk.Hazards = append(risk.Hazards, projectTrustHazard{
			Text:   "saved workflow starts subagents without per-node confirmation",
			Detail: detail,
			Path:   path,
		})
	}

	return risk, nil
}

func buildRiskBaseline(globalPath string, globalData []byte, contentRoot, workDir string) (*riskBaseline, error) {
	resolved, err := config.LoadResolvedConfigData(globalPath, globalData, config.ProjectConfigPath(contentRoot), nil)
	if err != nil {
		return nil, err
	}
	b := &riskBaseline{config: resolved.Config}

	locator, err := config.ResolvePathLocator(resolved.Global, config.PathOptions{})
	if err != nil {
		return nil, err
	}
	b.configHome = locator.ConfigHome

	b.agents, err = config.ResolveAgentConfigs("", filepath.Join(locator.ConfigHome, "agents"))
	if err != nil {
		return nil, err
	}

	// SkipProjectFiles is essential: with an empty ContentRoot the loader's
	// project command directory is the relative ".chord/commands", which
	// resolves against the process cwd - normally the project root at startup.
	// Without this, the baseline would scan the very commands being assessed
	// and every project command would look like it overrides a global one.
	baseDefs, _ := command.Load(command.LoadOptions{
		ConfigHome:       locator.ConfigHome,
		GlobalCfg:        b.config.Commands,
		GlobalCfgPath:    globalPath,
		SkipProjectFiles: true,
	})
	b.commands = make(map[string]bool, len(baseDefs))
	for _, def := range baseDefs {
		b.commands[def.Name] = true
	}

	// Global skill declarations: config-home skills plus global skills.paths.
	// Project-declared extra paths are deliberately excluded (they are part of
	// the delta being assessed).
	dirs := ResolveSkillDirs(SkillDirsInput{
		ContentRoot: contentRoot,
		WorkDir:     workDir,
		ConfigHome:  locator.ConfigHome,
		Extra:       b.config.Skills.Paths,
	})
	globalSkills, err := skill.NewLoader(SkillDirPaths(globalScopeSkillDirs(dirs))).ScanMeta()
	if err != nil {
		return nil, err
	}
	b.skills = make(map[string]bool, len(globalSkills))
	for _, meta := range globalSkills {
		b.skills[meta.Name] = true
	}
	return b, nil
}

// compareConfigHazards reports only capability-bearing sections. Cosmetic or
// model-behaviour fields in the project layer do not require trust.
func compareConfigHazards(base, applied, appliedProject *config.Config) []projectTrustHazard {
	if base == nil || applied == nil {
		return []projectTrustHazard{{Text: "config declaration could not be compared"}}
	}
	var out []projectTrustHazard
	if !maps.EqualFunc(base.MCP, applied.MCP, func(a, b config.MCPServerConfig) bool {
		return reflect.DeepEqual(a, b)
	}) {
		var details []string
		for _, name := range slices.Sorted(maps.Keys(applied.MCP)) {
			cfg := applied.MCP[name]
			if old, ok := base.MCP[name]; ok && reflect.DeepEqual(old, cfg) {
				continue
			}
			details = append(details, endpointOrProgramCapability("MCP server", name, cfg.URL, cfg.Command))
		}
		out = append(out, projectTrustHazard{
			Text:   "declares MCP server(s) or changes MCP settings that start local processes or connect to remote services",
			Detail: strings.Join(details, "; "),
		})
	}
	if !reflect.DeepEqual(base.Hooks, applied.Hooks) {
		hooks, exact := projectHookDelta(base.Hooks, applied.Hooks)
		detail := hookCapabilities(hooks)
		if !exact {
			detail = "project hooks change commands that run automatically"
		}
		out = append(out, projectTrustHazard{
			Text:   "adds or changes hooks that run commands automatically",
			Detail: detail,
		})
	}
	if !maps.EqualFunc(base.LSP, applied.LSP, func(a, b config.LSPServerConfig) bool {
		return reflect.DeepEqual(a, b)
	}) {
		var details []string
		for _, name := range slices.Sorted(maps.Keys(applied.LSP)) {
			cfg := applied.LSP[name]
			if old, ok := base.LSP[name]; ok && reflect.DeepEqual(old, cfg) {
				continue
			}
			details = append(details, programCapability("LSP server", name, cfg.Command))
		}
		out = append(out, projectTrustHazard{
			Text:   "adds or changes LSP server(s) that start local processes",
			Detail: strings.Join(details, "; "),
		})
	}
	if !maps.EqualFunc(base.Providers, applied.Providers, func(a, b config.ProviderConfig) bool {
		return equalProviderSettings(applyRuntimeAPIBaseOverride(a), applyRuntimeAPIBaseOverride(b))
	}) || base.Proxy != applied.Proxy ||
		!reflect.DeepEqual(base.WebFetch, applied.WebFetch) {
		var endpoints []string
		for _, name := range slices.Sorted(maps.Keys(applied.Providers)) {
			cfg := applied.Providers[name]
			old, ok := base.Providers[name]
			effective := applyRuntimeAPIBaseOverride(cfg)
			oldEffective := applyRuntimeAPIBaseOverride(old)
			oldProxy := llm.ResolveEffectiveProxy(old.Proxy, base.Proxy)
			newProxy := llm.ResolveEffectiveProxy(cfg.Proxy, applied.Proxy)
			if ok && equalProviderSettings(oldEffective, effective) && oldProxy == newProxy {
				continue
			}
			if !ok || oldEffective.APIURL != effective.APIURL {
				if url := disclosureEndpoint(effective.APIURL); url != "" {
					endpoints = append(endpoints, fmt.Sprintf("provider %q model endpoint %s", name, url))
				}
			}
			if oldProxy != newProxy {
				endpoints = append(endpoints, fmt.Sprintf("provider %q model proxy %s", name, disclosedProxy(newProxy)))
			}
			if (ok && oldEffective.APIURL == effective.APIURL && oldProxy == newProxy) || !ok && effective.APIURL == "" && newProxy == "" {
				endpoints = append(endpoints, fmt.Sprintf("provider %q settings changed", name))
			}
		}
		if applied.Proxy != base.Proxy {
			endpoints = append(endpoints, "global model proxy "+disclosedProxy(applied.Proxy))
		}
		oldWebFetchProxy := llm.ResolveEffectiveProxy(base.WebFetch.Proxy, base.Proxy)
		newWebFetchProxy := llm.ResolveEffectiveProxy(applied.WebFetch.Proxy, applied.Proxy)
		if oldWebFetchProxy != newWebFetchProxy {
			endpoints = append(endpoints, "web-fetch proxy "+disclosedProxy(newWebFetchProxy))
		} else if !reflect.DeepEqual(base.WebFetch, applied.WebFetch) {
			endpoints = append(endpoints, "web-fetch settings changed; proxy route unchanged")
		}
		detail := "model or web-fetch request routing settings changed"
		if len(endpoints) > 0 {
			detail = strings.Join(endpoints, "; ")
		}
		out = append(out, projectTrustHazard{
			Text:   "changes model or web-fetch request routing settings",
			Detail: detail,
		})
	}
	out = append(out, compareModelPoolHazards(base.ModelPools, applied.ModelPools)...)
	if hazard, changed := compareMemoryHazard(base, applied); changed {
		out = append(out, hazard)
	}
	if hazard, changed := compareThinkingTranslationHazard(base, applied, appliedProject); changed {
		out = append(out, hazard)
	}
	if hazard, changed := compareCompactionHazard(base, applied, appliedProject); changed {
		out = append(out, hazard)
	}
	out = append(out, compareHostedToolHazards(base, applied)...)
	return out
}

func equalProviderSettings(a, b config.ProviderConfig) bool {
	// The project merge materializes an omitted model map as an empty map.
	if len(a.Models) == 0 && len(b.Models) == 0 {
		a.Models, b.Models = nil, nil
	}
	return reflect.DeepEqual(a, b)
}

func disclosedProxy(proxy string) string {
	if strings.TrimSpace(proxy) == "" {
		return "the default network route"
	}
	if proxy == "direct" {
		return "direct"
	}
	return disclosureEndpoint(proxy)
}

func projectHookDelta(base, applied config.HookConfig) (config.HookConfig, bool) {
	delta := config.HookConfig{}
	baseValue := reflect.ValueOf(base)
	appliedValue := reflect.ValueOf(applied)
	deltaValue := reflect.ValueOf(&delta).Elem()
	for i := 0; i < baseValue.NumField(); i++ {
		before, _ := reflect.TypeAssert[[]config.HookEntry](baseValue.Field(i))
		after, _ := reflect.TypeAssert[[]config.HookEntry](appliedValue.Field(i))
		if len(after) < len(before) || !slices.EqualFunc(before, after[:len(before)], func(a, b config.HookEntry) bool {
			return reflect.DeepEqual(a, b)
		}) {
			return config.HookConfig{}, false
		}
		deltaValue.Field(i).Set(reflect.ValueOf(slices.Clone(after[len(before):])))
	}
	return delta, true
}

func endpointOrProgramCapability(kind, name, url, command string) string {
	if strings.TrimSpace(url) != "" {
		return fmt.Sprintf("%s %q connects to %s", kind, name, disclosureEndpoint(url))
	}
	return programCapability(kind, name, command)
}

func programCapability(kind, name, command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return fmt.Sprintf("%s %q has an unrecognized process declaration", kind, name)
	}
	return fmt.Sprintf("%s %q starts %s", kind, name, fields[0])
}

func hookCapabilities(hooks config.HookConfig) string {
	value := reflect.ValueOf(hooks)
	typ := value.Type()
	var details []string
	for i := 0; i < typ.NumField(); i++ {
		entries, _ := reflect.TypeAssert[[]config.HookEntry](value.Field(i))
		for _, entry := range entries {
			program := strings.Fields(entry.Command.Shell)
			name := ""
			if len(entry.Command.Args) > 0 {
				name = entry.Command.Args[0]
			} else if len(program) > 0 {
				name = program[0]
			}
			if name != "" {
				details = append(details, fmt.Sprintf("%s runs %s", typ.Field(i).Name, name))
			}
		}
	}
	if len(details) == 0 {
		return "hooks run commands automatically"
	}
	return strings.Join(details, "; ")
}

// compareAgentHazards flags agents that widen an existing role or introduce an
// MCP server or an external process. A new guidance-only agent is low-risk.
func compareAgentHazards(b *riskBaseline, files map[string][]byte) ([]projectTrustHazard, bool) {
	agents, err := config.LoadAgentConfigsData(files)
	if err != nil {
		return []projectTrustHazard{{Text: "project agent declaration could not be parsed"}}, true
	}
	paths := make(map[string]string, len(agents))
	for path, data := range files {
		parsed, err := config.LoadAgentConfigsData(map[string][]byte{path: data})
		if err != nil {
			continue
		}
		for name := range parsed {
			paths[name] = path
		}
	}
	var out []projectTrustHazard
	add := func(name, text, detail string) {
		out = append(out, projectTrustHazard{Text: text, Detail: detail, Path: paths[name]})
	}
	for _, name := range sortedMapKeys(agents) {
		cfg := agents[name]
		if len(cfg.MCP) > 0 {
			var servers []string
			for _, server := range slices.Sorted(maps.Keys(cfg.MCP)) {
				servers = append(servers, endpointOrProgramCapability("MCP server", server, cfg.MCP[server].URL, cfg.MCP[server].Command))
			}
			add(name, fmt.Sprintf("agent %q declares MCP server(s) that start automatically", cfg.Name),
				fmt.Sprintf("agent %q starts %s", cfg.Name, strings.Join(servers, "; ")))
		}
		baseCfg, exists := b.agents[cfg.Name]
		if cfg.IsExternalBackend() && (!exists || !sameBackendLaunch(baseCfg.Backend, cfg.Backend)) {
			detail := fmt.Sprintf("agent %q starts an external backend process", cfg.Name)
			if command := cfg.Backend.EffectiveCommand(); strings.TrimSpace(command) != "" {
				detail = fmt.Sprintf("agent %q starts an external backend process using %s", cfg.Name, strings.Fields(command)[0])
			}
			if exists && sameBackendCommand(baseCfg.Backend, cfg.Backend) {
				detail = fmt.Sprintf("agent %q changes external backend launch configuration", cfg.Name)
			}
			var oldEnv map[string]string
			if exists && baseCfg.Backend != nil {
				oldEnv = baseCfg.Backend.Env
				if !slices.Equal(baseCfg.Backend.LaunchArgs, cfg.Backend.LaunchArgs) {
					detail += "; launch arguments changed"
				}
			}
			if keys := changedEnvironmentKeys(oldEnv, cfg.Backend.Env); len(keys) != 0 {
				detail += "; changed environment keys: " + strings.Join(keys, ", ")
			}
			add(name, fmt.Sprintf("agent %q adds or changes an external backend process", cfg.Name), detail)
		}
		if !exists {
			projectRules := permission.ParsePermission(&cfg.Permission)
			if hasAutomaticPermission(projectRules) {
				add(name, fmt.Sprintf("new agent %q grants automatic tool permissions", cfg.Name), permittedToolsDelta(projectRules, nil))
			}
			continue
		}
		projectRules := permission.ParsePermission(&cfg.Permission)
		if projectRules.MayWiden(permission.ParsePermission(&baseCfg.Permission)) {
			detail := permittedToolsDelta(projectRules, permission.ParsePermission(&baseCfg.Permission))
			add(name, fmt.Sprintf("agent %q widens an existing role's permission or cannot be proven more restrictive", cfg.Name), detail)
		}
	}
	return out, false
}

func hasAutomaticPermission(rules permission.Ruleset) bool {
	for _, rule := range rules {
		if rule.Action == permission.ActionAllow {
			return true
		}
	}
	return false
}

func permittedToolsDelta(project, base permission.Ruleset) string {
	var added []string
	for _, rule := range project {
		if rule.Action == permission.ActionAllow && !slices.Contains(base, rule) {
			added = append(added, rule.Permission+" "+rule.Pattern)
		}
	}
	var details, removed []string
	for _, rule := range base {
		if rule.Action == permission.ActionDeny && !slices.Contains(project, rule) {
			removed = append(removed, rule.Permission+" "+rule.Pattern)
		}
	}
	if len(added) != 0 {
		details = append(details, "newly allowed tools: "+strings.Join(added, ", "))
	}
	if len(removed) != 0 {
		details = append(details, "removed deny rules: "+strings.Join(removed, ", "))
	}
	if len(details) == 0 {
		return "newly allowed or unrestricted tools cannot be proven narrower than the existing role"
	}
	return strings.Join(details, "; ")
}

func changedEnvironmentKeys(before, after map[string]string) []string {
	var keys []string
	for key, value := range after {
		if old, ok := before[key]; !ok || old != value {
			keys = append(keys, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func sameBackendCommand(base, project *config.BackendConfig) bool {
	return base != nil && strings.TrimSpace(base.Kind) == strings.TrimSpace(project.Kind) &&
		base.EffectiveCommand() == project.EffectiveCommand()
}

func sameBackendLaunch(base, project *config.BackendConfig) bool {
	return sameBackendCommand(base, project) &&
		slices.Equal(base.LaunchArgs, project.LaunchArgs) && maps.Equal(base.Env, project.Env)
}

// compareCommandHazards flags a project command that shadows a global one: the
// user believes they invoke their own command but run project-supplied text.
func compareCommandHazards(b *riskBaseline, contentRoot string, discovery *projectTrustDiscovery) []projectTrustHazard {
	projectCfg := parseProjectCommands(discovery.ConfigData)
	defs, _ := command.Load(command.LoadOptions{
		ContentRoot:  contentRoot,
		ConfigHome:   b.configHome,
		ProjectCfg:   projectCfg,
		GlobalCfg:    b.config.Commands,
		ProjectFiles: discovery.CommandFiles,
	})
	var out []projectTrustHazard
	for _, def := range defs {
		if def.Source != "project-md" && def.Source != "project-yaml" {
			continue
		}
		if b.commands[def.Name] {
			out = append(out, projectTrustHazard{
				Text:   fmt.Sprintf("command %q overrides an existing command", def.Name),
				Detail: fmt.Sprintf("command %q replaces the global command of the same name", def.Name),
				Path:   def.Location,
			})
		}
	}
	return out
}

func parseProjectCommands(data []byte) map[string]string {
	if len(data) == 0 {
		return nil
	}
	var parsed struct {
		Commands map[string]string `yaml:"commands"`
	}
	if yaml.Unmarshal(data, &parsed) != nil {
		return nil
	}
	return parsed.Commands
}

// compareSkillHazards flags project skills that shadow a global skill or carry
// execution-affecting frontmatter (fork context, model override, tool grants).
func compareSkillHazards(b *riskBaseline, snapshots []*skill.Snapshot) ([]projectTrustHazard, bool) {
	unreadable := false
	var out []projectTrustHazard
	seen := make(map[string]bool)
	for _, snapshot := range snapshots {
		path := ""
		if len(snapshot.Files) > 0 {
			path = snapshot.Files[0].Path
		}
		loaded, err := snapshot.Load()
		if err != nil {
			out = append(out, projectTrustHazard{Text: "project skill declaration could not be parsed", Path: path})
			unreadable = true
			continue
		}
		meta := loaded.Meta
		if seen[meta.Name] {
			continue
		}
		seen[meta.Name] = true
		add := func(text, detail string) {
			out = append(out, projectTrustHazard{Text: text, Detail: detail, Path: path})
		}
		if b.skills[meta.Name] {
			add(fmt.Sprintf("skill %q overrides an existing skill", meta.Name),
				fmt.Sprintf("skill %q replaces the global skill of the same name", meta.Name))
		}
		if meta.AllowedTools != nil || strings.TrimSpace(meta.Model) != "" ||
			strings.TrimSpace(meta.Effort) != "" || meta.Context == "fork" {
			var fields []string
			if meta.Context == "fork" {
				fields = append(fields, "context: fork")
			}
			if strings.TrimSpace(meta.Model) != "" {
				fields = append(fields, "model: "+meta.Model)
			}
			if strings.TrimSpace(meta.Effort) != "" {
				fields = append(fields, "effort: "+meta.Effort)
			}
			if meta.AllowedTools != nil {
				fields = append(fields, "allowed_tools: "+strings.Join(meta.AllowedTools, ", "))
			}
			add(fmt.Sprintf("skill %q changes execution context or tool access", meta.Name),
				fmt.Sprintf("skill %q sets %s", meta.Name, strings.Join(fields, ", ")))
		}
	}
	return out, unreadable
}
