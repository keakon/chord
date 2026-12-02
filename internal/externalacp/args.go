package externalacp

import (
	"fmt"
	"strings"
)

const (
	acpCommand = "acp"
	stdioFlag  = "--stdio"
)

// ValidateLaunchArgs validates that launch arguments are non-empty strings
// without NUL bytes; Chord passes user-configured flags through to the CLI.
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

// BuildArgs returns the ACP stdio command arguments followed by user-configured
// launch options.
func BuildArgs(args []string) ([]string, error) {
	if err := ValidateLaunchArgs(args); err != nil {
		return nil, err
	}
	result := make([]string, 0, 2+len(args))
	result = append(result, acpCommand, stdioFlag)
	result = append(result, args...)
	return result, nil
}
