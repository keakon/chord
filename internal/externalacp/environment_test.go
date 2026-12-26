package externalacp

import (
	"os"
	"reflect"
	"testing"

	"github.com/keakon/chord/internal/identity"
)

func TestValidateEnvironment(t *testing.T) {
	for _, overrides := range []map[string]string{
		nil,
		{
			"GOOGLE_CLOUD_PROJECT":       "sample-project",
			"GOOGLE_CLOUD_QUOTA_PROJECT": "sample-quota-project",
			"GOOGLE_CLOUD_LOCATION":      "us-central1",
		},
		{"GEMINI_API_KEY": "key"},
		{"AGY_LLM_GATEWAY_URL": "https://example.invalid", "AGY_LLM_GATEWAY_API_KEY": "key"},
		{"HTTP_PROXY": "http://proxy.example.invalid", "https_proxy": "http://proxy.example.invalid"},
		{"ALL_PROXY": "socks5://proxy.example.invalid", "no_proxy": "localhost"},
		{"SSL_CERT_FILE": "/tmp/cert.pem", "SSL_CERT_DIR": "/tmp/certs"},
	} {
		if err := ValidateEnvironment(overrides); err != nil {
			t.Errorf("ValidateEnvironment(%q) error = %v", overrides, err)
		}
	}

	for _, overrides := range []map[string]string{
		{"": "key"},
		{"   ": "key"},
		{"A=B": "key"},
		{"GEMINI_API_KEY": "key\x00"},
		{"GEMINI_API_KEY\x00": "key"},
	} {
		if err := ValidateEnvironment(overrides); err == nil {
			t.Errorf("ValidateEnvironment(%q) succeeded", overrides)
		}
	}
}

func TestBuildEnvironment(t *testing.T) {
	t.Setenv("EXTERNAL_ACP_TEST_TOKEN", "expanded-token")
	inherited := []string{
		"PATH=/usr/bin",
		"HOME=/Users/example",
		"TMPDIR=/tmp",
		"LANG=en_US.UTF-8",
		"LC_ALL=en_US.UTF-8",
		"GEMINI_API_KEY=old-key",
		"OPENAI_API_KEY=unrelated-key",
		"GITHUB_TOKEN=unrelated-token",
		"HTTP_PROXY=http://old-proxy.example.invalid",
		"UNRELATED=value",
		identity.OSC7577TokenEnv + "=parent-token",
		"osc7577_token=parent-lowercase-token",
	}
	overrides := map[string]string{
		"GEMINI_API_KEY":         "${EXTERNAL_ACP_TEST_TOKEN}",
		"HTTP_PROXY":             "http://new-proxy.example.invalid",
		"AGY_LLM_GATEWAY_URL":    "https://gateway.example.invalid",
		identity.OSC7577TokenEnv: "configured-token",
		"osc7577_token":          "configured-lowercase-token",
	}

	got := BuildEnvironment(inherited, overrides)
	want := []string{
		"PATH=/usr/bin",
		"HOME=/Users/example",
		"TMPDIR=/tmp",
		"LANG=en_US.UTF-8",
		"LC_ALL=en_US.UTF-8",
		"AGY_LLM_GATEWAY_URL=https://gateway.example.invalid",
		"GEMINI_API_KEY=expanded-token",
		"HTTP_PROXY=http://new-proxy.example.invalid",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildEnvironment() = %q, want %q", got, want)
	}
	if os.Getenv("EXTERNAL_ACP_TEST_TOKEN") != "expanded-token" {
		t.Fatal("BuildEnvironment changed the parent environment")
	}
}
