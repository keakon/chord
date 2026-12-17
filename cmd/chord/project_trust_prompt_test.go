package main

import (
	"bufio"
	"bytes"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/trust"
)

func trustPromptFixtures(root string) *projectTrustDiscovery {
	path := filepath.Join(root, ".chord", "workflows", "sample.yaml")
	return &projectTrustDiscovery{
		Inputs: trust.InputSet{{Root: root, Files: []trust.FileHash{
			{Path: ".chord/workflows/sample.yaml", SHA256: "new"},
		}}},
		WorkflowFiles: map[string][]byte{path: []byte(`{"name":"sample","nodes":[{"id":"one","agent":"reviewer","prompt":"Inspect."}]}`)},
		Risk: &projectTrustRisk{Hazards: []projectTrustHazard{{
			Text:   "saved workflow starts subagents without per-node confirmation",
			Detail: `saved workflow "sample": 1 nodes, agents: reviewer; starts subagents without per-node confirmation`,
			Path:   path,
		}}},
	}
}

func assertProjectTrustChoiceNumbers(t *testing.T, text string, want []string) {
	t.Helper()
	var got []string
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasSuffix(fields[0], ")") {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSuffix(fields[0], ")"))
		if err == nil {
			got = append(got, strconv.Itoa(number))
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("project trust choices = %v, want %v:\n%s", got, want, text)
	}
}

func TestProjectTrustPromptListsOnlyHighRiskChanges(t *testing.T) {
	root := t.TempDir()
	discovery := trustPromptFixtures(root)
	var out bytes.Buffer
	renderProjectTrustAuthorization(&out, discovery, root)
	text := out.String()
	assertProjectTrustChoiceNumbers(t, text, []string{"1", "2", "3"})
	for _, want := range []string{
		"Project configuration changes that need your approval:",
		".chord/workflows/sample.yaml",
		"agents: reviewer",
		"1) Apply and remember",
		"2) Skip project configuration for this run",
		"3) Apply for this run only",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("prompt missing %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Inspect", "Inspect."} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("prompt contains %q:\n%s", unwanted, text)
		}
	}
	for _, tc := range []struct {
		name, input string
		want, once  bool
	}{
		{"accept and remember", "1\n", true, false},
		{"skip", "2\n", false, false},
		{"accept for this run", "3\n", true, true},
		{"empty then EOF", "\n", false, false},
		{"invalid then accept", "9\n1\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := trustPromptFixtures(root)
			var output bytes.Buffer
			terminal := &setupTerminal{out: &output, reader: bufio.NewReader(strings.NewReader(tc.input))}
			got, err := promptProjectTrustOnTerminal(terminal, fresh, root)
			if err != nil || got != tc.want || fresh.TrustOnce != tc.once {
				t.Fatalf("authorized=%v once=%v err=%v, want %v/%v", got, fresh.TrustOnce, err, tc.want, tc.once)
			}
			if tc.name == "invalid then accept" && !strings.Contains(output.String(), "Enter 1, 2, or 3.") {
				t.Fatalf("missing hint:\n%s", output.String())
			}
		})
	}
}

func TestProjectTrustPromptForTrustOnceCannotRememberAuthorization(t *testing.T) {
	root := t.TempDir()
	discovery := trustPromptFixtures(root)
	discovery.TrustOnce = true
	var output bytes.Buffer
	renderProjectTrustAuthorization(&output, discovery, root)
	assertProjectTrustChoiceNumbers(t, output.String(), []string{"1", "2"})
	if strings.Contains(output.String(), "Apply and remember") ||
		!strings.Contains(output.String(), "Apply for this run only") {
		t.Fatalf("trust-once prompt has incorrect choices:\n%s", output.String())
	}
	terminal := &setupTerminal{out: &output, reader: bufio.NewReader(strings.NewReader("3\n1\n"))}
	authorized, err := promptProjectTrustOnTerminal(terminal, discovery, root)
	if err != nil || !authorized || !discovery.TrustOnce {
		t.Fatalf("trust-once prompt result = authorized:%v once:%v err:%v", authorized, discovery.TrustOnce, err)
	}
	if !strings.Contains(output.String(), "Enter 1 or 2.") {
		t.Fatalf("trust-once prompt did not reject the remember option:\n%s", output.String())
	}
}

func TestProjectTrustPromptShowsCapabilityDetails(t *testing.T) {
	writeGlobalConfigForTrustTest(t)
	root := t.TempDir()
	writeProjectConfigForTrustTest(t, root, `mcp:
  sample:
    command: sample-server
    args: [--api-key, fixture-secret]
proxy: https://sample:fixture-password@example.invalid?token=fixture-token
`)
	discovery, err := discoverProjectTrust(root, root, false)
	if err != nil {
		t.Fatal(err)
	}
	risk, err := assessProjectTrustRisk(globalConfigPathForTrustTest(t), globalConfigDataForTrustTest(t), root, discovery)
	if err != nil {
		t.Fatal(err)
	}
	discovery.Risk = risk
	var out bytes.Buffer
	renderProjectTrustAuthorization(&out, discovery, root)
	text := out.String()
	for _, want := range []string{
		"MCP server \"sample\" starts sample-server",
		"global model proxy https://example.invalid",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("capability detail missing %q:\n%s", want, text)
		}
	}
	for _, secret := range []string{"fixture-secret", "fixture-password", "fixture-token"} {
		if strings.Contains(text, secret) {
			t.Fatalf("secret disclosed in prompt:\n%s", text)
		}
	}
}

func TestProjectTrustPromptKeepsMultipleHazardsUnderTheirFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".chord", "config.yaml")
	discovery := &projectTrustDiscovery{Risk: &projectTrustRisk{Hazards: []projectTrustHazard{
		{Text: "first reason", Detail: "MCP server \"one\" starts one-server", Path: path},
		{Text: "second reason", Detail: "hooks on_session_start runs hook-server", Path: path},
	}}}
	var out bytes.Buffer
	renderProjectTrustAuthorization(&out, discovery, root)
	text := out.String()
	if strings.Count(text, ".chord/config.yaml") != 1 ||
		!strings.Contains(text, "MCP server \"one\" starts one-server") ||
		!strings.Contains(text, "hooks on_session_start runs hook-server") {
		t.Fatalf("hazards not grouped under file:\n%s", text)
	}
}

func TestProjectTrustPromptEOFNeverAuthorizes(t *testing.T) {
	root := t.TempDir()
	discovery := trustPromptFixtures(root)
	terminal := &setupTerminal{out: io.Discard, reader: bufio.NewReader(strings.NewReader(""))}
	got, err := promptProjectTrustOnTerminal(terminal, discovery, root)
	if err != nil || got {
		t.Fatalf("EOF authorized=%v err=%v", got, err)
	}
}
