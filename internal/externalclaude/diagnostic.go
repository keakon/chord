package externalclaude

import (
	"os"
	"strings"
)

// RedactDiagnostic removes authentication values from inherited and configured
// environment entries before CLI diagnostics cross into the host log.
func RedactDiagnostic(line string, overrides map[string]string) string {
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		line = redactDiagnosticValue(line, key, value)
	}
	for key, value := range overrides {
		line = redactDiagnosticValue(line, key, value)
	}
	return line
}

func RedactDiagnosticEnvironment(line string, environment []string) string {
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			line = redactDiagnosticValue(line, key, value)
		}
	}
	return line
}

func redactDiagnosticValue(line, key, value string) string {
	if sensitiveEnvironmentKey(key) && value != "" {
		return strings.ReplaceAll(line, value, "[redacted]")
	}
	return line
}

func sensitiveEnvironmentKey(key string) bool {
	return strings.Contains(key, "TOKEN") || strings.Contains(key, "KEY") || strings.Contains(key, "SECRET") ||
		strings.Contains(key, "PASSWORD") || strings.HasSuffix(key, "_PROXY") || strings.HasSuffix(key, "_proxy")
}
