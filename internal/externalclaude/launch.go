package externalclaude

import (
	"fmt"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
)

var managedTools = []string{
	"Read", "Edit", "Write", "NotebookEdit", "Bash", "Glob", "Grep",
	"WebFetch", "WebSearch", "TodoWrite", "Agent", "AskUserQuestion", "ExitPlanMode",
}

// NormalizeToolName maps Claude Code's Task alias onto the Agent tool. The
// catalogue and control requests can use either spelling for the same tool.
func NormalizeToolName(name string) string {
	if name == "Task" {
		return "Agent"
	}
	return name
}

func ManagedTool(name string) bool {
	name = NormalizeToolName(name)
	return slices.Contains(managedTools, name) || name == MCPNotifyToolName
}

func ManagedToolNames() []string { return slices.Clone(managedTools) }

type launchArguments struct {
	args       []string
	disallowed []string
}

// ValidateLaunchArgs checks that launch arguments are non-empty strings without
// NUL bytes; user-configured flags are passed through to the CLI.
func ValidateLaunchArgs(args []string) error {
	for i, arg := range args {
		if arg == "" {
			return fmt.Errorf("launch argument %d is empty", i)
		}
		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("launch argument %d contains NUL", i)
		}
	}
	return nil
}

func parseLaunchArgs(args []string) (launchArguments, error) {
	if err := ValidateLaunchArgs(args); err != nil {
		return launchArguments{}, err
	}
	var parsed launchArguments
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if name == "--disallowedTools" || name == "--disallowed-tools" {
			if !inline {
				if i+1 == len(args) {
					return parsed, fmt.Errorf("launch option %s requires a value", name)
				}
				i++
				value = args[i]
			}
			parsed.disallowed = append(parsed.disallowed, strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' })...)
			continue
		}
		parsed.args = append(parsed.args, args[i])
	}
	return parsed, nil
}

func managedSettings() string {
	settings := struct {
		Permissions struct {
			Ask []string `json:"ask"`
		} `json:"permissions"`
		Sandbox struct {
			Enabled   bool `json:"enabled"`
			AutoAllow bool `json:"autoAllowBashIfSandboxed"`
		} `json:"sandbox"`
		DisableAllHooks bool `json:"disableAllHooks"`
	}{DisableAllHooks: true}
	settings.Permissions.Ask = managedTools
	data, _ := jsonx.Marshal(settings)
	return string(data)
}

// ValidateEnvironment checks that configured environment keys and values
// contain no empty keys, '=', or NUL bytes.
func ValidateEnvironment(env map[string]string) error {
	for key, value := range env {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("environment override key must not be empty")
		}
		if strings.ContainsAny(key, "=\x00") {
			return fmt.Errorf("environment override %q contains '=' or NUL", key)
		}
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("environment override %s contains NUL", key)
		}
	}
	return nil
}

func processEnvironment(inherited []string, overrides map[string]string) []string {
	env := externalsupervisor.FilteredInheritedEnvironment(inherited, overrides)
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	env = append(env, "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1")
	// Auto memory would let the CLI write project notes to its own files and
	// read them back in later sessions, invisible to Chord's task records and
	// permission decisions.
	env = append(env, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1")
	return identity.FilterOSC7577TokenEnvironment(env)
}
