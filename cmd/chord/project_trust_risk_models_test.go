package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/trust"
)

const trustModelProviders = `
providers:
  sample:
    type: messages
    api_url: https://example.invalid/v1/messages
    models:
      test-model:
        variants:
          fast: {}
  alternate:
    type: responses
    api_url: https://alternate.example.invalid/v1/responses
    models:
      test-model: {}
`

func TestRiskProjectModelPoolRouting(t *testing.T) {
	const baseline = trustModelProviders + `
model_pools:
  default: [sample/test-model@fast, alternate/test-model]
`
	for _, tc := range []struct {
		name    string
		project string
		detail  string
	}{
		{"replace target", "model_pools:\n  default: [alternate/test-model]\n", `model pool "default" target order: ["sample/test-model@fast" "alternate/test-model"] -> ["alternate/test-model"]`},
		{"reorder fallbacks", "model_pools:\n  default: [alternate/test-model, sample/test-model@fast]\n", `-> ["alternate/test-model" "sample/test-model@fast"]`},
		{"change variant", "model_pools:\n  default: [sample/test-model, alternate/test-model]\n", `-> ["sample/test-model" "alternate/test-model"]`},
		{"add a pool", "model_pools:\n  a-first: [alternate/test-model]\n", `model pool "a-first" target order: not defined -> ["alternate/test-model"]`},
		{"remove pools", "model_pools: null\n", `model pool "default" target order: ["sample/test-model@fast" "alternate/test-model"] -> not defined`},
		{"different saved selection match", "model_pools:\n  default: [sample/test-model@fast, 'alternate/ test-model']\n", `-> ["sample/test-model@fast" "alternate/ test-model"]`},
		{"equivalent refs", "model_pools:\n  default: ['sample/test-model@fast', 'alternate/test-model']\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			risk := checkProjectRiskGate(t, baseline, tc.project, tc.detail != "")
			if tc.detail != "" {
				assertProjectRiskDetail(t, risk, "model pool routing", tc.detail)
			}
		})
	}
}

func TestRiskProjectHistoryExtraction(t *testing.T) {
	const baseline = trustModelProviders + `
model_pools:
  default: [sample/test-model@fast]
  extraction: [alternate/test-model]
`
	for _, tc := range []struct {
		name    string
		memory  string
		project string
		reason  string
		detail  string
	}{
		{"enable on main pool", "", "memory: {enabled: true}\n", "enables automatic extraction", "eligible prior project sessions to the current main agent model pool"},
		{"enable on inherited pool", "memory: {enabled: false, model_pool: extraction}\n", "memory: {enabled: true}\n", "enables automatic extraction", `eligible prior project sessions to model pool "extraction" (["alternate/test-model"])`},
		{"change pool for enabled extraction", "memory: {enabled: true, model_pool: extraction}\n", "memory: {model_pool: default}\n", "changes automatic extraction routing", `model pool "default" (["sample/test-model@fast"]) (previously model pool "extraction" (["alternate/test-model"]))`},
		{"redirect dedicated pool", "memory: {enabled: true, model_pool: extraction}\n", "model_pools: {extraction: [sample/test-model@fast]}\n", "changes automatic extraction routing", `model pool "extraction" (["sample/test-model@fast"])`},
		{"disable extraction", "memory: {enabled: true, model_pool: extraction}\n", "memory: {enabled: false, model_pool: default}\n", "", ""},
		{"change dormant pool", "memory: {enabled: false}\n", "memory: {model_pool: extraction}\n", "", ""},
		{"equivalent memory settings", "memory: {enabled: true, model_pool: extraction}\n", "memory: {enabled: true, model_pool: ' extraction '}\n", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			risk := checkProjectRiskGate(t, baseline+tc.memory, tc.project, tc.reason != "")
			if tc.reason != "" {
				assertProjectRiskDetail(t, risk, tc.reason, tc.detail)
			}
		})
	}
}

func checkProjectRiskGate(t *testing.T, baseline, project string, wantTrust bool) *projectTrustRisk {
	t.Helper()
	_, root := riskFixture(t)
	stateDir := t.TempDir()
	t.Setenv("CHORD_STATE_DIR", stateDir)
	globalPath := globalConfigPathForTrustTest(t)
	if err := os.WriteFile(globalPath, []byte(baseline), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectConfigForTrustTest(t, root, project)

	risk := assessForTest(t, root)
	if risk.Unreadable || risk.requiresTrust() != wantTrust {
		t.Fatalf("wanted trust=%v for readable config, got %+v", wantTrust, risk)
	}
	for _, hazard := range risk.Hazards {
		if hazard.Path != config.ProjectConfigPath(root) {
			t.Errorf("hazard %q attributed to %q, want project config", hazard.Text, hazard.Path)
		}
	}
	plan, data, err := failClosedGate().resolve(globalPath, []byte(baseline), root, root)
	if wantTrust {
		if err == nil || !strings.Contains(err.Error(), "is not authorized") || plan != nil || data != nil {
			t.Fatalf("unauthorized change was not refused: plan=%+v data=%q error=%v", plan, data, err)
		}
	} else if err != nil || plan == nil || !plan.ApplyProject || !plan.LowRisk || plan.Authorized || string(data) != project {
		t.Fatalf("low-risk change was not applied: plan=%+v data=%q error=%v", plan, data, err)
	}
	if _, err := os.Stat(trust.Path(stateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the gate must not persist authorization: %v", err)
	}
	return risk
}

func assertProjectRiskDetail(t *testing.T, risk *projectTrustRisk, reason string, required ...string) string {
	t.Helper()
	for _, hazard := range risk.Hazards {
		if strings.Contains(hazard.Text, reason) {
			for _, text := range required {
				if !strings.Contains(hazard.Detail, text) {
					t.Errorf("disclosure %q does not contain %q", hazard.Detail, text)
				}
			}
			return hazard.Detail
		}
	}
	t.Fatalf("did not find %q in %+v", reason, risk.Hazards)
	return ""
}
