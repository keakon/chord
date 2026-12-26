package externalacp

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/identity"
)

// ValidateEnvironment checks that configured environment keys and values
// contain no empty keys, '=', or NUL bytes.
func ValidateEnvironment(overrides map[string]string) error {
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("environment override key must not be empty")
		}
		if strings.ContainsAny(key, "=\x00") {
			return fmt.Errorf("environment override %q contains '=' or NUL", key)
		}
		if strings.ContainsRune(overrides[key], 0) {
			return fmt.Errorf("environment override %s contains NUL", key)
		}
	}
	return nil
}

// BuildEnvironment applies user-configured overrides to the minimal inherited
// environment. Override values use the same expansion rules as os.ExpandEnv.
func BuildEnvironment(inherited []string, overrides map[string]string) []string {
	usable := make(map[string]string, len(overrides))
	for key, value := range overrides {
		if strings.TrimSpace(key) != "" && !strings.ContainsAny(key, "=\x00") && !strings.ContainsRune(value, 0) {
			usable[key] = os.ExpandEnv(value)
		}
	}

	result := externalsupervisor.FilteredInheritedEnvironment(inherited, usable)

	keys := make([]string, 0, len(usable))
	for key := range usable {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		result = append(result, key+"="+usable[key])
	}
	return identity.FilterOSC7577TokenEnvironment(result)
}
