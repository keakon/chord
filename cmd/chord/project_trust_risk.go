package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/jsonx"
)

// projectTrustRisk classifies what the project layer actually changes relative
// to the configuration that would be in effect without it. Only changes that
// can start a process, send requests or credentials to a project-chosen
// destination, or let a role act without confirmation require an explicit
// trust decision. Guidance-only declarations (agents within the existing
// side-effect policy, commands, skills, saved workflows) and routing among the
// user's own configured providers are applied without a prompt.
//
// The assessment is recomputed on every discovery: a low-risk layer is applied
// without writing an authorization, so a later mutation that introduces a
// high-risk change is seen and gated on the next start. Likewise a change to
// the global baseline that turns a previously low-risk delta high-risk is
// caught, because the new hazard has a content key no authorization covers.
type projectTrustRisk struct {
	// Hazards are high-risk deltas found in the project layer. Non-empty means
	// an explicit trust decision is required.
	Hazards []projectTrustHazard
	// Unreadable is set when a declaration could not be parsed strictly. An
	// unreadable declaration can hide a high-risk delta, so it always forces a
	// trust decision instead of reading as low-risk.
	Unreadable bool
}

// projectTrustHazard is one high-risk delta together with the declaration
// that introduces it, so the authorization prompt can show both.
type projectTrustHazard struct {
	Text   string // stable reason for gating
	Detail string // capability-specific change shown to the user
	Path   string // absolute declaration path; empty when not attributable
	// Key binds the hazard to the exact declaration content that causes it.
	// A stored authorization approves keys, so any change to that content -
	// including one the summary in Detail would not show - asks again. An
	// empty key is never approved.
	Key string
}

func (h projectTrustHazard) display() string {
	if h.Detail != "" {
		return h.Detail
	}
	return h.Text
}

func (r *projectTrustRisk) requiresTrust() bool {
	return r == nil || r.Unreadable || len(r.Hazards) > 0
}

// hazardKeys returns the sorted, de-duplicated content keys of every hazard.
func (r *projectTrustRisk) hazardKeys() []string {
	if r == nil {
		return nil
	}
	keys := make([]string, 0, len(r.Hazards))
	for _, hazard := range r.Hazards {
		if hazard.Key != "" {
			keys = append(keys, hazard.Key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// pendingHazards returns the hazards whose content keys are not in approved.
func (r *projectTrustRisk) pendingHazards(approved []string) []projectTrustHazard {
	if r == nil {
		return nil
	}
	var pending []projectTrustHazard
	for _, hazard := range r.Hazards {
		if hazard.Key == "" || !slices.Contains(approved, hazard.Key) {
			pending = append(pending, hazard)
		}
	}
	return pending
}

// projectTrustHazardKeyDomain separates hazard content keys from other sha256
// uses; changing it invalidates every stored hazard approval.
const projectTrustHazardKeyDomain = "chord/project-trust-hazard/v1"

// projectTrustHazardKey digests the kind of hazard and the exact declaration
// content behind it. It returns "" when the content cannot be encoded, which
// keeps that hazard permanently pending instead of approving it by accident.
func projectTrustHazardKey(kind string, material any) string {
	data, err := jsonx.Marshal(material)
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(projectTrustHazardKeyDomain))
	h.Write([]byte{0})
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// riskBaseline is the effective configuration with the project layer absent,
// assembled from the same global bytes the real startup reads.
type riskBaseline struct {
	config *config.Config
	agents map[string]*config.AgentConfig
}

// assessProjectTrustRisk compares the discovered project layer against the
// effective baseline. globalPath/globalData are the exact bytes startup read.
func assessProjectTrustRisk(globalPath string, globalData []byte, contentRoot string, discovery *projectTrustDiscovery) (*projectTrustRisk, error) {
	risk := &projectTrustRisk{}
	if discovery == nil {
		risk.Unreadable = true
		return risk, nil
	}

	base, err := buildRiskBaseline(globalPath, globalData, contentRoot)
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
				risk.Hazards = append(risk.Hazards, compareConfigHazards(base.config, applied.Config)...)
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
	return risk, nil
}

func buildRiskBaseline(globalPath string, globalData []byte, contentRoot string) (*riskBaseline, error) {
	resolved, err := config.LoadResolvedConfigData(globalPath, globalData, config.ProjectConfigPath(contentRoot), nil)
	if err != nil {
		return nil, err
	}
	locator, err := config.ResolvePathLocator(resolved.Global, config.PathOptions{})
	if err != nil {
		return nil, err
	}
	agents, err := config.ResolveAgentConfigs("", filepath.Join(locator.ConfigHome, "agents"))
	if err != nil {
		return nil, err
	}
	return &riskBaseline{config: resolved.Config, agents: agents}, nil
}

// compareConfigHazards reports only capability-bearing sections. Cosmetic,
// tuning, and model-selection fields in the project layer do not require
// trust: every pool target must name a configured provider, and a provider the
// project adds or redirects is gated on its own.
func compareConfigHazards(base, applied *config.Config) []projectTrustHazard {
	if base == nil || applied == nil {
		return []projectTrustHazard{{Text: "config declaration could not be compared"}}
	}
	var out []projectTrustHazard
	if changed := changedEntries(base.MCP, applied.MCP); len(changed) > 0 {
		var details []string
		for _, name := range slices.Sorted(maps.Keys(changed)) {
			cfg := changed[name]
			details = append(details, endpointOrProgramCapability("MCP server", name, cfg.URL, cfg.Command))
		}
		out = append(out, projectTrustHazard{
			Text:   "declares MCP server(s) or changes MCP settings that start local processes or connect to remote services",
			Detail: strings.Join(details, "; "),
			Key:    projectTrustHazardKey("mcp", changed),
		})
	}
	if !reflect.DeepEqual(base.Hooks, applied.Hooks) {
		hooks, exact := projectHookDelta(base.Hooks, applied.Hooks)
		detail := hookCapabilities(hooks)
		material := hooks
		if !exact {
			detail = "project hooks change commands that run automatically"
			material = applied.Hooks
		}
		out = append(out, projectTrustHazard{
			Text:   "adds or changes hooks that run commands automatically",
			Detail: detail,
			Key:    projectTrustHazardKey("hooks", material),
		})
	}
	if changed := changedEntries(base.LSP, applied.LSP); len(changed) > 0 {
		var details []string
		for _, name := range slices.Sorted(maps.Keys(changed)) {
			details = append(details, programCapability("LSP server", name, changed[name].Command))
		}
		out = append(out, projectTrustHazard{
			Text:   "adds or changes LSP server(s) that start local processes",
			Detail: strings.Join(details, "; "),
			Key:    projectTrustHazardKey("lsp", changed),
		})
	}
	if hazard, changed := compareRequestRoutingHazard(base, applied); changed {
		out = append(out, hazard)
	}
	if hazard, changed := compareMemoryHazard(base, applied); changed {
		out = append(out, hazard)
	}
	if hazard, changed := compareWorktreeRootHazard(base, applied); changed {
		out = append(out, hazard)
	}
	out = append(out, compareHostedToolHazards(base, applied)...)
	return out
}

// changedEntries returns the applied entries that are new or differ from base.
func changedEntries[V any](base, applied map[string]V) map[string]V {
	changed := make(map[string]V)
	for name, cfg := range applied {
		if old, ok := base[name]; ok && reflect.DeepEqual(old, cfg) {
			continue
		}
		changed[name] = cfg
	}
	return changed
}

// compareMemoryHazard gates only turning automatic extraction on: it starts
// background requests over prior project sessions. Which configured pool
// serves them is model selection and needs no approval.
func compareMemoryHazard(base, applied *config.Config) (projectTrustHazard, bool) {
	enabled := func(cfg *config.Config) bool { return cfg.Memory.Enabled != nil && *cfg.Memory.Enabled }
	if !enabled(applied) || enabled(base) {
		return projectTrustHazard{}, false
	}
	return projectTrustHazard{
		Text:   "enables automatic extraction from project session history",
		Detail: "automatic memory extraction may send eligible prior project sessions to " + memoryPoolRoute(applied, strings.TrimSpace(applied.Memory.ModelPool)),
		Key:    projectTrustHazardKey("memory-extraction", true),
	}, true
}

func memoryPoolRoute(cfg *config.Config, name string) string {
	if name == "" {
		return "the current main agent model pool"
	}
	refs, ok := cfg.ModelPools[name]
	if !ok {
		return fmt.Sprintf("model pool %q (not defined)", name)
	}
	return fmt.Sprintf("model pool %q (%q)", name, refs)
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
