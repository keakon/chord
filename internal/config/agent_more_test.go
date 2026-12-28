package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestAgentConfigIsSubAgentAndModelRefHelpers(t *testing.T) {
	tests := []struct {
		name string
		mode string
		want bool
	}{
		{name: "empty defaults main", mode: "", want: false},
		{name: "explicit subagent", mode: AgentModeSubAgent, want: true},
		{name: "snake subagent alias", mode: AgentModeSubAgentSnake, want: true},
		{name: "short subagent alias", mode: AgentModeSubAgentShort, want: true},
		{name: "case-insensitive subagent", mode: "SubAgent", want: true},
		{name: "main", mode: AgentModeMain, want: false},
		{name: "unknown mode is main", mode: "custom", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (&AgentConfig{Mode: tt.mode}).IsSubAgent(); got != tt.want {
				t.Fatalf("IsSubAgent() = %v, want %v", got, tt.want)
			}
		})
	}

	ref, variant := ParseModelRef("provider/model@fast")
	if ref != "provider/model" || variant != "fast" {
		t.Fatalf("ParseModelRef variant = (%q, %q)", ref, variant)
	}
	ref, variant = ParseModelRef("provider/model")
	if ref != "provider/model" || variant != "" {
		t.Fatalf("ParseModelRef no variant = (%q, %q)", ref, variant)
	}
	ref, variant = ParseModelRef("provider/model@variant@tail")
	if ref != "provider/model@variant" || variant != "tail" {
		t.Fatalf("ParseModelRef last @ = (%q, %q)", ref, variant)
	}
	if got := NormalizeModelRef("provider/model@fast"); got != "provider/model" {
		t.Fatalf("NormalizeModelRef() = %q, want provider/model", got)
	}
}

func TestValidateAgentMCPRejectsInheritedName(t *testing.T) {
	agents := map[string]*AgentConfig{
		"explorer": {
			Name: "explorer",
			MCP:  MCPConfig{"exa": {URL: "https://agent.example/mcp"}},
		},
	}
	err := ValidateAgentMCP(agents, MCPConfig{"exa": {URL: "https://project.example/mcp"}})
	if err == nil || !strings.Contains(err.Error(), `agent "explorer" declares MCP server "exa"`) {
		t.Fatalf("ValidateAgentMCP error = %v, want inherited-name conflict", err)
	}
}

func TestValidateAgentMCPAllowsPrivateNamesAcrossAgents(t *testing.T) {
	agents := map[string]*AgentConfig{
		"explorer": {Name: "explorer", MCP: MCPConfig{"search": {URL: "https://exa.example/mcp"}}},
		"browser":  {Name: "browser", MCP: MCPConfig{"search": {URL: "https://browser.example/mcp"}}},
	}
	if err := ValidateAgentMCP(agents, MCPConfig{"shared": {URL: "https://shared.example/mcp"}}); err != nil {
		t.Fatalf("ValidateAgentMCP: %v", err)
	}
}

func TestValidateAgentMCPRejectsManualServer(t *testing.T) {
	agents := map[string]*AgentConfig{
		"explorer": {Name: "explorer", MCP: MCPConfig{"search": {URL: "https://exa.example/mcp", Manual: true}}},
	}

	err := ValidateAgentMCP(agents, nil)
	if err == nil || !strings.Contains(err.Error(), `agent "explorer" MCP server "search" sets manual: true`) {
		t.Fatalf("ValidateAgentMCP error = %v, want unsupported manual server", err)
	}
}

func TestLoadAgentConfigsSkipsUnsupportedFilesAndMissingDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	configs, err := LoadAgentConfigs(missing)
	if err != nil {
		t.Fatalf("LoadAgentConfigs missing dir: %v", err)
	}
	if len(configs) != 0 {
		t.Fatalf("missing dir configs = %#v, want empty", configs)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "worker.yaml"), []byte(`mode: subagent
model_pools: [default]
prompt: hello
`), 0o644); err != nil {
		t.Fatalf("WriteFile worker.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatalf("WriteFile notes.txt: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o755); err != nil {
		t.Fatalf("Mkdir nested: %v", err)
	}

	configs, err = LoadAgentConfigs(dir)
	if err != nil {
		t.Fatalf("LoadAgentConfigs: %v", err)
	}
	if len(configs) != 1 {
		t.Fatalf("configs len = %d, want 1: %#v", len(configs), configs)
	}
	cfg := configs["worker"]
	if cfg == nil || cfg.Name != "worker" || cfg.SystemPrompt != "hello" {
		t.Fatalf("worker config = %#v", cfg)
	}
}

func TestLoadAgentConfigRejectsUnsupportedExtensionAndInlineModels(t *testing.T) {
	dir := t.TempDir()
	unsupported := filepath.Join(dir, "worker.txt")
	if err := os.WriteFile(unsupported, []byte("name: worker"), 0o644); err != nil {
		t.Fatalf("WriteFile unsupported: %v", err)
	}
	if _, err := LoadAgentConfig(unsupported); err == nil || !strings.Contains(err.Error(), "unsupported file extension") {
		t.Fatalf("LoadAgentConfig unsupported err = %v, want unsupported extension", err)
	}

	missingModels := filepath.Join(dir, "worker.yaml")
	if err := os.WriteFile(missingModels, []byte("name: worker\nmode: subagent\n"), 0o644); err != nil {
		t.Fatalf("WriteFile missingModels: %v", err)
	}
	cfg, err := LoadAgentConfig(missingModels)
	if err != nil {
		t.Fatalf("LoadAgentConfig without model_pools: %v", err)
	}
	if cfg.Name != "worker" || len(cfg.ModelPools) != 0 {
		t.Fatalf("agent without model_pools should load for default resolution, got %#v", cfg)
	}

	bothFields := filepath.Join(dir, "both.yaml")
	if err := os.WriteFile(bothFields, []byte("name: both\nmodels:\n  default:\n    - sample/model\nmodel_pools: [default]\n"), 0o644); err != nil {
		t.Fatalf("WriteFile bothFields: %v", err)
	}
	if _, err := LoadAgentConfig(bothFields); err == nil || !strings.Contains(err.Error(), "inline models are not supported") {
		t.Fatalf("LoadAgentConfig both fields err = %v, want mutually exclusive", err)
	}

	emptyPoolRef := filepath.Join(dir, "empty_pool.yaml")
	if err := os.WriteFile(emptyPoolRef, []byte("name: empty_pool\nmodel_pools: [\"\"]\n"), 0o644); err != nil {
		t.Fatalf("WriteFile emptyPoolRef: %v", err)
	}
	if _, err := LoadAgentConfig(emptyPoolRef); err == nil || !strings.Contains(err.Error(), "model_pools entry must not be empty") {
		t.Fatalf("LoadAgentConfig empty pool ref err = %v, want empty pool ref error", err)
	}
}

func TestLoadAgentConfigRejectsNameFilenameMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "builder2.yaml")
	if err := os.WriteFile(path, []byte("name: builder\nmodel_pools: [default]\n"), 0o644); err != nil {
		t.Fatalf("WriteFile builder2.yaml: %v", err)
	}

	_, err := LoadAgentConfig(path)
	if err == nil {
		t.Fatal("LoadAgentConfig() error = nil, want name/filename mismatch")
	}
	if !strings.Contains(err.Error(), `declared name "builder" does not match filename`) {
		t.Fatalf("LoadAgentConfig() error = %q, want name/filename mismatch", err)
	}
}

func TestLoadAgentConfigsRejectsDuplicateNamesInSameDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, filename := range []string{"builder.yaml", "builder.yml"} {
		path := filepath.Join(dir, filename)
		if err := os.WriteFile(path, []byte("name: builder\nmodel_pools: [default]\n"), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", filename, err)
		}
	}

	_, err := LoadAgentConfigs(dir)
	if err == nil {
		t.Fatal("LoadAgentConfigs() error = nil, want duplicate agent name")
	}
	if !strings.Contains(err.Error(), `duplicate agent name "builder"`) ||
		!strings.Contains(err.Error(), "builder.yaml") ||
		!strings.Contains(err.Error(), "builder.yml") {
		t.Fatalf("LoadAgentConfigs() error = %q, want both duplicate paths", err)
	}
}

func TestBuiltinAndResolvedAgentConfigs(t *testing.T) {
	builtins := BuiltinAgentConfigs()
	if len(builtins) != 1 || builtins["builder"] == nil || builtins["planner"] != nil {
		t.Fatalf("BuiltinAgentConfigs() = %#v, want only builder", builtins)
	}
	if builtins["builder"].Mode != AgentModeMain {
		t.Fatalf("builtin builder mode = %q", builtins["builder"].Mode)
	}
	if builtins["builder"].Permission.Kind != yaml.MappingNode {
		t.Fatalf("builtin permissions should be mapping nodes")
	}

	globalDir := t.TempDir()
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(globalDir, "reviewer.yaml"), []byte(`name: reviewer
mode: subagent
model_pools: [base]
prompt: global prompt
`), 0o644); err != nil {
		t.Fatalf("WriteFile global reviewer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "reviewer.yaml"), []byte(`name: reviewer
mode: subagent
model_pools: [fast, base]
prompt: project prompt
`), 0o644); err != nil {
		t.Fatalf("WriteFile project reviewer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "planner.yaml"), []byte(`name: planner
mode: main
prompt: custom planner prompt
`), 0o644); err != nil {
		t.Fatalf("WriteFile custom planner: %v", err)
	}

	resolved, err := ResolveAgentConfigs(projectDir, globalDir)
	if err != nil {
		t.Fatalf("ResolveAgentConfigs: %v", err)
	}
	if resolved["builder"] == nil || resolved["planner"] == nil || resolved["planner"].SystemPrompt != "custom planner prompt" {
		t.Fatalf("resolved builtins and custom planner = %#v", resolved)
	}
	reviewer := resolved["reviewer"]
	if reviewer == nil || len(reviewer.ModelPools) != 2 || reviewer.ModelPools[0] != "fast" || reviewer.ModelPools[1] != "base" || reviewer.SystemPrompt != "project prompt" {
		t.Fatalf("reviewer config = %#v, want project override", reviewer)
	}
	if len(reviewer.poolOrder) != 2 || reviewer.poolOrder[0] != "fast" || reviewer.poolOrder[1] != "base" {
		t.Fatalf("reviewer poolOrder = %#v, want %v", reviewer.poolOrder, []string{"fast", "base"})
	}
}

func TestHookCommandYAMLBranches(t *testing.T) {
	var shell HookCommand
	if err := yaml.Unmarshal([]byte("echo hello"), &shell); err != nil {
		t.Fatalf("unmarshal scalar: %v", err)
	}
	if shell.Shell != "echo hello" || len(shell.Args) != 0 || shell.IsZero() {
		t.Fatalf("scalar HookCommand = %#v", shell)
	}
	marshaled, err := shell.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML scalar: %v", err)
	}
	if marshaled != "echo hello" {
		t.Fatalf("MarshalYAML scalar = %#v", marshaled)
	}

	var args HookCommand
	if err := yaml.Unmarshal([]byte("[go, test, ./...]"), &args); err != nil {
		t.Fatalf("unmarshal sequence: %v", err)
	}
	if args.Shell != "" || len(args.Args) != 3 || args.Args[0] != "go" || args.IsZero() {
		t.Fatalf("sequence HookCommand = %#v", args)
	}
	marshaled, err = args.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML sequence: %v", err)
	}
	gotArgs, ok := marshaled.([]string)
	if !ok || len(gotArgs) != 3 || gotArgs[2] != "./..." {
		t.Fatalf("MarshalYAML sequence = %#v", marshaled)
	}

	var invalid HookCommand
	err = yaml.Unmarshal([]byte("{bad: value}"), &invalid)
	// The message must stay locatable ("line N:") or the project-config
	// sanitizer cannot isolate the bad value and aborts startup instead.
	if err == nil || !strings.Contains(err.Error(), "line 1: cannot unmarshal !!map into hook command (string or string array)") {
		t.Fatalf("unmarshal mapping err = %v, want located hook command error", err)
	}
	if !(HookCommand{}).IsZero() {
		t.Fatal("zero HookCommand should be zero")
	}
}

func TestResolveAgentModelPools(t *testing.T) {
	globalPools := map[string][]string{
		"base":   {"provider/base-model"},
		"fast":   {"provider/fast-model"},
		"strong": {"provider/strong-model"},
	}

	t.Run("defaults to all global pools sorted by name", func(t *testing.T) {
		agents := map[string]*AgentConfig{
			"worker": {Name: "worker"},
		}
		if err := ResolveAgentModelPools(agents, globalPools); err != nil {
			t.Fatalf("ResolveAgentModelPools: %v", err)
		}
		cfg := agents["worker"]
		if got := cfg.PoolNames(); !reflect.DeepEqual(got, []string{"base", "fast", "strong"}) {
			t.Fatalf("default PoolNames = %v, want sorted all pools", got)
		}
		if len(cfg.ModelPools) != 0 {
			t.Fatalf("ModelPools should be cleared after default resolution, got %v", cfg.ModelPools)
		}
		if len(cfg.Models) != len(globalPools) {
			t.Fatalf("Models len = %d, want %d", len(cfg.Models), len(globalPools))
		}
	})

	t.Run("resolves references into Models", func(t *testing.T) {
		agents := map[string]*AgentConfig{
			"worker": {
				Name:       "worker",
				ModelPools: []string{"base", "fast"},
			},
		}
		if err := ResolveAgentModelPools(agents, globalPools); err != nil {
			t.Fatalf("ResolveAgentModelPools: %v", err)
		}
		cfg := agents["worker"]
		if len(cfg.ModelPools) != 0 {
			t.Fatalf("ModelPools should be cleared after resolution, got %v", cfg.ModelPools)
		}
		if len(cfg.Models) != 2 {
			t.Fatalf("Models len = %d, want 2", len(cfg.Models))
		}
		if len(cfg.Models["base"]) != 1 || cfg.Models["base"][0] != "provider/base-model" {
			t.Fatalf("base pool = %v", cfg.Models["base"])
		}
		if len(cfg.Models["fast"]) != 1 || cfg.Models["fast"][0] != "provider/fast-model" {
			t.Fatalf("fast pool = %v", cfg.Models["fast"])
		}
	})

	t.Run("skips agents with inline Models", func(t *testing.T) {
		agents := map[string]*AgentConfig{
			"worker": {
				Name: "worker",
				Models: map[string][]string{
					"default": {"provider/model"},
				},
			},
		}
		if err := ResolveAgentModelPools(agents, globalPools); err != nil {
			t.Fatalf("ResolveAgentModelPools: %v", err)
		}
		if len(agents["worker"].Models["default"]) != 1 || agents["worker"].Models["default"][0] != "provider/model" {
			t.Fatalf("inline Models should be preserved, got %v", agents["worker"].Models)
		}
	})

	t.Run("error on undefined pool reference", func(t *testing.T) {
		agents := map[string]*AgentConfig{
			"worker": {
				Name:       "worker",
				ModelPools: []string{"nonexistent"},
			},
		}
		if err := ResolveAgentModelPools(agents, globalPools); err == nil || !strings.Contains(err.Error(), "not defined in config model_pools") {
			t.Fatalf("undefined pool err = %v, want not defined error", err)
		}
	})

	t.Run("error on empty global pool", func(t *testing.T) {
		poolsWithEmpty := map[string][]string{
			"empty": {},
		}
		agents := map[string]*AgentConfig{
			"worker": {
				Name:       "worker",
				ModelPools: []string{"empty"},
			},
		}
		if err := ResolveAgentModelPools(agents, poolsWithEmpty); err == nil || !strings.Contains(err.Error(), "which is empty") {
			t.Fatalf("empty pool err = %v, want empty error", err)
		}
	})

	t.Run("error on invalid model ref in global pool", func(t *testing.T) {
		poolsWithBadRef := map[string][]string{
			"bad": {"no-slash"},
		}
		agents := map[string]*AgentConfig{
			"worker": {
				Name:       "worker",
				ModelPools: []string{"bad"},
			},
		}
		if err := ResolveAgentModelPools(agents, poolsWithBadRef); err == nil || !strings.Contains(err.Error(), "must contain '/'") {
			t.Fatalf("bad ref err = %v, want must contain / error", err)
		}
	})

	t.Run("error with empty global pools", func(t *testing.T) {
		agents := map[string]*AgentConfig{
			"worker": {
				Name:       "worker",
				ModelPools: []string{"base"},
			},
		}
		if err := ResolveAgentModelPools(agents, nil); err == nil || !strings.Contains(err.Error(), "not defined in config model_pools") {
			t.Fatalf("ResolveAgentModelPools with nil global err = %v, want undefined pool error", err)
		}
	})

	t.Run("error on empty top-level pool name", func(t *testing.T) {
		poolsWithEmptyName := map[string][]string{
			"":     {"provider/model"},
			"base": {"provider/base-model"},
		}
		agents := map[string]*AgentConfig{
			"worker": {
				Name:       "worker",
				ModelPools: []string{"base"},
			},
		}
		if err := ResolveAgentModelPools(agents, poolsWithEmptyName); err == nil || !strings.Contains(err.Error(), "pool name must not be empty") {
			t.Fatalf("ResolveAgentModelPools with empty top-level pool name err = %v, want empty pool name error", err)
		}
	})
}

func TestValidateResolvedAgentModelPoolsRequiresNonEmptyPool(t *testing.T) {
	agents := map[string]*AgentConfig{
		"worker": {
			Name:   "worker",
			Models: map[string][]string{"empty": {}},
		},
	}
	if err := ValidateResolvedAgentModelPools(agents); err == nil || !strings.Contains(err.Error(), "must define at least one non-empty model pool") {
		t.Fatalf("ValidateResolvedAgentModelPools err = %v, want non-empty pool error", err)
	}
}
