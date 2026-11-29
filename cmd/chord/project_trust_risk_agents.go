package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/toolname"
)

// projectRoleSideEffectTools are the tools whose automatic approval lets a
// role change the machine, run commands, or send data out without the user
// seeing the call. Other tools do not gate a project role.
var projectRoleSideEffectTools = []string{
	toolname.Shell,
	toolname.Write,
	toolname.Edit,
	toolname.ApplyPatch,
	toolname.Delete,
	toolname.NotebookEdit,
	toolname.WebFetch,
}

// projectRoleReference is the role a new project agent is compared with: the
// default main role. A new role is reachable only through delegation, a
// workflow node, or an explicit role switch, so one that auto-allows nothing
// beyond this role adds no capability.
const projectRoleReference = "builder"

// compareAgentHazards flags agents that auto-allow side-effect tools beyond
// their reference role, or introduce an MCP server or an external process.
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
	add := func(name, text, detail, kind string, material any) {
		out = append(out, projectTrustHazard{
			Text:   text,
			Detail: detail,
			Path:   paths[name],
			Key: projectTrustHazardKey(kind, struct {
				Agent    string `json:"agent"`
				Material any    `json:"material"`
			}{name, material}),
		})
	}
	for _, name := range sortedMapKeys(agents) {
		cfg := agents[name]
		if len(cfg.MCP) > 0 {
			var servers []string
			for _, server := range slices.Sorted(maps.Keys(cfg.MCP)) {
				servers = append(servers, endpointOrProgramCapability("MCP server", server, cfg.MCP[server].URL, cfg.MCP[server].Command))
			}
			add(name, fmt.Sprintf("agent %q declares MCP server(s) that start automatically", cfg.Name),
				fmt.Sprintf("agent %q starts %s", cfg.Name, strings.Join(servers, "; ")), "agent-mcp", cfg.MCP)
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
			add(name, fmt.Sprintf("agent %q adds or changes an external backend process", cfg.Name), detail, "agent-backend", cfg.Backend)
		}

		reference := baseCfg
		if !exists {
			reference = b.agents[projectRoleReference]
		}
		var referenceRules permission.Ruleset
		if reference != nil {
			referenceRules = permission.ParsePermission(&reference.Permission)
		}
		projectRules := permission.ParsePermission(&cfg.Permission)
		elevated := elevatedSideEffectTools(projectRules, referenceRules)
		if len(elevated) == 0 {
			continue
		}
		material := struct {
			Tools []string           `json:"tools"`
			Rules permission.Ruleset `json:"rules"`
		}{elevated, rulesForTools(projectRules, elevated)}
		if exists {
			add(name, fmt.Sprintf("agent %q auto-allows side-effect tools the existing role asks for or denies", cfg.Name),
				fmt.Sprintf("agent %q runs %s without confirmation", cfg.Name, strings.Join(elevated, ", ")),
				"agent-permission", material)
			continue
		}
		add(name, fmt.Sprintf("new agent %q auto-allows side-effect tools beyond the %s role", cfg.Name, projectRoleReference),
			fmt.Sprintf("agent %q runs %s without confirmation", cfg.Name, strings.Join(elevated, ", ")),
			"agent-permission", material)
	}
	return out, false
}

// elevatedSideEffectTools lists the side-effect tools for which project rules
// may approve some call automatically while the reference rules confirm or
// deny at least one call. Both checks err toward reporting the tool.
func elevatedSideEffectTools(project, reference permission.Ruleset) []string {
	var out []string
	tools := append([]string(nil), projectRoleSideEffectTools...)
	for _, rule := range project {
		if strings.HasPrefix(rule.Permission, toolname.MCPToolPrefix) && !slices.Contains(tools, rule.Permission) {
			tools = append(tools, rule.Permission)
		}
	}
	for _, tool := range tools {
		if project.MayAllow(tool) && !reference.AllowsAll(tool) {
			out = append(out, tool)
		}
	}
	return out
}

func rulesForTools(rules permission.Ruleset, tools []string) permission.Ruleset {
	var out permission.Ruleset
	for _, rule := range rules {
		if slices.ContainsFunc(tools, rule.GovernsTool) {
			out = append(out, rule)
		}
	}
	return out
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
