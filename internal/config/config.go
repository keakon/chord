package config

import (
	"gopkg.in/yaml.v3"
)

// Config is the top-level configuration for the chord agent.
type Config struct {
	InputHistory    InputHistoryConfig        `json:"input_history" yaml:"input_history,omitempty"`
	ImageGeneration ImageGenerationConfig     `json:"image_generation" yaml:"image_generation,omitempty"`
	Providers       map[string]ProviderConfig `json:"providers" yaml:"providers"`                         // LLM providers
	ModelPools      map[string][]string       `json:"model_pools,omitempty" yaml:"model_pools,omitempty"` // reusable model pool definitions
	// ModelTemplates is a pure YAML anchor namespace: entries are only
	// reachable through anchors/aliases elsewhere in the document and are never
	// interpreted directly. Declared so strict decoding accepts the key.
	ModelTemplates map[string]yaml.Node `json:"-" yaml:"model_templates,omitempty"`
	Orchestration  OrchestrationConfig  `json:"orchestration" yaml:"orchestration,omitempty"` // multi-agent runtime resource limits
	// Workflow gates the declarative workflow tool. It is global-only: a
	// project checkout must not be able to turn on expensive orchestration
	// merely by shipping a config file. Nil (unset) defaults to false.
	Workflow                  WorkflowConfig `json:"workflow,omitzero" yaml:"workflow,omitempty"`
	Context                   ContextConfig  `json:"context" yaml:"context"`                 // context compression settings
	Skills                    SkillsConfig   `json:"skills" yaml:"skills"`                   // additional skill paths
	ConfirmTimeout            int            `json:"confirm_timeout" yaml:"confirm_timeout"` // confirmation timeout in seconds (0 = infinite, default)
	ConfirmAskPolicy          *string        `json:"confirm_ask_policy,omitzero" yaml:"confirm_ask_policy,omitempty"`
	QuestionAutoSelectTimeout int            `json:"question_auto_select_timeout" yaml:"question_auto_select_timeout"`
	QuestionTimeout           int            `json:"question_timeout" yaml:"question_timeout"` // optional-question timeout in seconds (0 = wait indefinitely)
	Diff                      DiffConfig     `json:"diff" yaml:"diff"`                         // TUI diff rendering options
	// DesktopNotification, when true, enables terminal notifications in local TUI.
	// Chord auto-selects the terminal OSC protocol by environment (for example, OSC 777 vs OSC 9).
	// YAML: desktop_notification: true
	DesktopNotification *bool `json:"desktop_notification,omitzero" yaml:"desktop_notification,omitempty"`
	// DesktopNotificationForeground controls notifications while the TUI is focused.
	// Nil defaults to true. YAML: desktop_notification_foreground: true
	DesktopNotificationForeground *bool `json:"desktop_notification_foreground,omitzero" yaml:"desktop_notification_foreground,omitempty"`
	// PreventSleep requests host sleep prevention during agent work on macOS, Linux, and Windows.
	// Defaults to false; applies to TUI, headless, and ACP. Platform services and policies limit coverage. YAML: prevent_sleep: true
	PreventSleep *bool `json:"prevent_sleep,omitzero" yaml:"prevent_sleep,omitempty"`
	// ProgressReminder enables automatic progress reminders during long tool-call
	// chains. Nil (unset) defaults to false: a reminder injects a system-reminder
	// into the request and appends a durable runtime user row to the transcript,
	// so it must be opted into. YAML: progress_reminder: true
	ProgressReminder    *bool                       `json:"progress_reminder,omitzero" yaml:"progress_reminder,omitempty"`
	KeyMap              KeyMapConfig                `json:"keymap,omitempty" yaml:"keymap,omitempty"`                       // custom key bindings (snake_case action → key list)
	Commands            map[string]string           `json:"commands,omitempty" yaml:"commands,omitempty"`                   // custom slash commands: "/cmd" → text to send as message
	IMESwitchTarget     string                      `json:"ime_switch_target,omitempty" yaml:"ime_switch_target,omitempty"` // English IM key (e.g. com.apple.keylayout.ABC); switch/restore use im-select or im-select.exe by platform
	LogLevel            string                      `json:"log_level" yaml:"log_level"`                                     // log verbosity: "debug", "info" (default), "warn", "error"
	Paths               PathsConfig                 `json:"paths" yaml:"paths,omitempty"`                                   // user-level state/cache/logs path overrides
	Maintenance         MaintenanceConfig           `json:"maintenance" yaml:"maintenance,omitempty"`                       // optional cleanup/status checks
	LSP                 LSPConfig                   `json:"lsp" yaml:"lsp"`                                                 // LSP server config
	Diagnostics         DiagnosticsConfig           `json:"diagnostics" yaml:"diagnostics,omitempty"`                       // post-tool diagnostics config
	MCP                 MCPConfig                   `json:"mcp,omitempty" yaml:"mcp,omitempty"`                             // MCP server configs
	Hooks               HookConfig                  `json:"hooks" yaml:"hooks,omitempty"`                                   // lifecycle hook configs
	MaxOutputTokens     int                         `json:"max_output_tokens" yaml:"max_output_tokens"`                     // global output token cap (0 = use DefaultOutputTokenMax)
	StreamRetryRounds   int                         `json:"stream_retry_rounds" yaml:"stream_retry_rounds"`                 // hard cap on request attempts per model-pool target for public LLM streaming (0 = unlimited per target)
	Proxy               string                      `json:"proxy,omitempty" yaml:"proxy,omitempty"`                         // global proxy URL (http/https/socks5), empty = no proxy
	Memory              MemoryConfig                `json:"memory" yaml:"memory,omitempty"`                                 // project memory auto-extraction
	WebFetch            WebFetchConfig              `json:"web_fetch" yaml:"web_fetch,omitempty"`                           // WebFetch-specific options
	HostedTools         map[string]HostedToolConfig `json:"hosted_tools,omitempty" yaml:"hosted_tools,omitempty"`           // provider-side (hosted) tool catalog: local tool surface + per-family wire declarations
	Worktree            WorktreeConfig              `json:"worktree" yaml:"worktree,omitempty"`                             // git worktree integration options
	ThinkingTranslation *ThinkingTranslationConfig  `json:"thinking_translation,omitzero" yaml:"thinking_translation,omitempty"`
	// Emulation defines payloads selected by provider/model emulate keys.
	Emulation EmulationConfig `json:"emulation,omitzero" yaml:"emulation,omitempty"`
}

// WorkflowConfig controls the opt-in declarative workflow tool.
type WorkflowConfig struct {
	Enabled *bool `json:"enabled,omitzero" yaml:"enabled,omitempty"`
}

func (c WorkflowConfig) EnabledOrDefault() bool {
	return c.Enabled != nil && *c.Enabled
}

// WebFetchConfig controls WebFetch runtime behavior.
type WebFetchConfig struct {
	// UserAgent overrides the default browser-like User-Agent. Nil = inherit builtin default;
	// non-nil empty string explicitly resets to builtin default when merging project config.
	UserAgent *string `json:"user_agent,omitzero" yaml:"user_agent,omitempty"`
	// Proxy specifies the proxy URL for WebFetch requests. Nil = use global proxy;
	// non-nil empty string = "direct" (explicitly disable proxy); non-empty = use that proxy.
	// Supported schemes: http, https, socks5.
	Proxy *string `json:"proxy,omitzero" yaml:"proxy,omitempty"`
}

// MemoryConfig controls automatic project memory extraction. Reading an
// existing MEMORY.md is always automatic and does not require this setting;
// the key only gates whether Chord sends frozen history sessions to the model
// to grow memory records. Project .chord/config.yaml can override the
// user-level value like other config.
type MemoryConfig struct {
	// Enabled enables automatic extraction for this machine + project.
	// Nil means unset (defaults to false).
	Enabled *bool `json:"enabled,omitzero" yaml:"enabled,omitempty"`
	// ModelPool is the name of the model pool to use for extraction requests.
	// When set, extraction uses this dedicated pool instead of the main model
	// pool, which avoids inheriting aggressive reasoning settings (e.g. effort:max)
	// that can cause output truncation. The pool must be defined in model_pools.
	// When unset, extraction uses the main model pool, preserving each model's
	// configured reasoning settings.
	ModelPool string `json:"model_pool,omitempty" yaml:"model_pool,omitempty"`
}

type MaintenanceConfig struct {
	SizeCheckOnStartup bool  `json:"size_check_on_startup" yaml:"size_check_on_startup"`
	WarnStateBytes     int64 `json:"warn_state_bytes" yaml:"warn_state_bytes"`
	WarnCacheBytes     int64 `json:"warn_cache_bytes" yaml:"warn_cache_bytes"`
	// Cleanup configures the startup sweep that removes expired sessions and
	// LLM dump files. Only the global config is honored: the sweep deletes
	// across all projects of the state dir, so a project config must not be
	// able to turn it on.
	Cleanup MaintenanceCleanupConfig `json:"cleanup,omitzero" yaml:"cleanup,omitempty"`
}

// MaintenanceRetainConfig is one retention policy of the startup sweep.
type MaintenanceRetainConfig struct {
	// Enabled turns the policy on. Defaults to false: session directories are
	// the only local copy of a conversation, so deletion is opt-in.
	Enabled bool `json:"enabled,omitzero" yaml:"enabled,omitempty"`
	// RetainDays keeps entries from the last N days. Omitted fields inherit the
	// policy default. Explicit values outside [1, MaxMaintenanceRetainDays]
	// disable the policy instead of guessing.
	RetainDays int `json:"retain_days,omitzero" yaml:"retain_days,omitempty"`
}

// MaintenanceDumpConfig is the LLM dump retention policy: the age-based
// startup sweep plus a per-directory file-count cap.
type MaintenanceDumpConfig struct {
	// Enabled turns the age-based sweep on. Defaults to false.
	Enabled bool `json:"enabled,omitzero" yaml:"enabled,omitempty"`
	// RetainDays keeps dumps from the last N days, within [1,
	// MaxMaintenanceRetainDays]; outside that range the whole policy is
	// disabled instead of guessing.
	RetainDays int `json:"retain_days,omitzero" yaml:"retain_days,omitempty"`
	// MaxFiles caps how many dump files one session's dump directory keeps.
	// Unset or 0 means unlimited. Unlike the sweep, the cap is enforced on
	// every dump write in the running process, so a retry storm cannot fill
	// the disk between startups. Only the global config is honored, matching
	// the sweep's global-only rule.
	MaxFiles int `json:"max_files,omitzero" yaml:"max_files,omitempty"`
}

// MaintenanceCleanupConfig groups the retention policies. Explicit errors
// inside the section (unknown keys, wrong types) disable the affected policy
// and warn rather than falling back to defaults and deleting.
type MaintenanceCleanupConfig struct {
	Sessions MaintenanceRetainConfig `json:"sessions,omitzero" yaml:"sessions,omitempty"`
	LLMDumps MaintenanceDumpConfig   `json:"llm_dumps,omitzero" yaml:"llm_dumps,omitempty"`
}

const (
	// DefaultSessionsRetainDays keeps sessions for 30 days when enabled
	// without an explicit retain_days.
	DefaultSessionsRetainDays = 30
	// DefaultLLMDumpsRetainDays keeps LLM dumps for 1 day when enabled without
	// an explicit retain_days; dumps are debug artifacts.
	DefaultLLMDumpsRetainDays = 1
	// MaxMaintenanceRetainDays bounds retain_days: time.Duration overflows at
	// ~106752 days, and a negative duration would read as "no age limit" and
	// delete everything. 100 years is far past any real retention intent.
	MaxMaintenanceRetainDays = 36500
)

// SkillsConfig configures additional skill directories.
type SkillsConfig struct {
	Paths []string `json:"paths" yaml:"paths"` // additional skill directory paths
}

// DiffConfig controls TUI diff rendering behavior.
type DiffConfig struct {
	InlineMaxColumns int `json:"inline_max_columns,omitzero" yaml:"inline_max_columns,omitempty"` // hard cutoff for one-line inline diff; <=0 uses default 200
}

// DefaultConfig returns a Config with hardcoded defaults.
func DefaultConfig() *Config {
	return &Config{
		Context: ContextConfig{
			Reduction: ContextReductionConfig{
				ConfirmAgeTurns:         2,
				ErrorAgeTurns:           3,
				HighRiskProtectAgeTurns: 4,
				DiffProtectAgeTurns:     12,
				ShellSuccessAgeTurns:    2,
				ShellSuccessBytes:       3000,
				ShellReadOnlyAgeTurns:   3,
				ReadLikeAgeTurns:        2,
				ReadLikeOutputBytes:     3000,
				StaleAgeTurns:           3,
				StaleOutputBytes:        1500,
				WrapUpGraceRequests:     1,
				MinToolResultsPrune:     6,
				MinIncrementalTokens:    2048,
				mode:                    contextReductionEnabled,
			},
			Compaction: CompactionConfig{
				Threshold:   DefaultContextCompactUsage,
				Profile:     CompactionProfileAuto,
				ModelDriven: new(true),
			},
		},
		Diagnostics: DefaultDiagnosticsConfig(),
		Maintenance: MaintenanceConfig{
			SizeCheckOnStartup: false,
			WarnStateBytes:     10 * 1024 * 1024 * 1024,
			WarnCacheBytes:     5 * 1024 * 1024 * 1024,
			Cleanup: MaintenanceCleanupConfig{
				Sessions: MaintenanceRetainConfig{RetainDays: DefaultSessionsRetainDays},
				LLMDumps: MaintenanceDumpConfig{RetainDays: DefaultLLMDumpsRetainDays},
			},
		},
	}
}
