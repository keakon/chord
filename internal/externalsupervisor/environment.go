package externalsupervisor

import (
	"slices"
	"strings"
)

// FilteredInheritedEnvironment keeps only the process environment required to
// launch and configure managed tools; backend-specific overrides are applied
// separately by their adapters.
func FilteredInheritedEnvironment(inherited []string, overrides map[string]string) []string {
	filtered := make([]string, 0, len(inherited))
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[key]; replaced || !inheritedEnvironmentKeyAllowed(key) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func inheritedEnvironmentKeyAllowed(key string) bool {
	return slices.Contains([]string{
		"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LANG", "LANGUAGE",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
	}, key) || strings.HasPrefix(key, "LC_")
}
