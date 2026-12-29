package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/externalacp"
	"github.com/keakon/chord/internal/externalclaude"
	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestACPCompletedUnbrokeredToolMarksOutcomeUnknown(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	w := newTestExternalRuntime(t, a, "task-acp-unbrokered")
	w.sessionEpoch = a.currentRecoveryOwnership().epoch
	w.workDir = t.TempDir()
	w.ctxMgr = ctxmgr.NewManager(0, 0)
	w.toolNames = make(map[string]string)
	w.toolBindings = map[string]*externalToolBinding{"call-1": {}}
	w.acpToolCalls = map[string]acpToolCall{
		"call-1": {
			ExternalName: "write_file",
			ChordName:    tools.NameWrite,
			RawInput:     json.RawMessage(`{"Path":"README.md","Content":"Text","Overwrite":true}`),
			Args:         json.RawMessage(`{"path":"README.md","content":"Text"}`),
		},
	}

	status := acp.ToolCallStatusCompleted
	name := "write_file"
	update := &acp.SessionToolCallUpdate{
		ToolCallId: "call-1",
		Name:       &name,
		Status:     &status,
		Content: []acp.ToolCallContent{{
			Content: &acp.ToolCallContentContent{Content: acp.TextBlock("contents")},
		}},
	}
	if err := w.handleACPToolCallUpdate(update); err == nil {
		t.Fatal("unbrokered completed tool update succeeded")
	}
	if w.getResultError() == nil {
		t.Fatal("unbrokered completed tool update did not fail the task")
	}
	for _, msg := range w.messageSnapshot() {
		if msg.Role == message.RoleTool && msg.ToolCallID == "call-1" {
			if msg.ToolRecoveryState != message.ToolRecoveryStateOutcomeUnknown {
				t.Fatalf("tool recovery state = %q, want outcome_unknown", msg.ToolRecoveryState)
			}
			if msg.ToolStatus != message.ToolStatusError {
				t.Fatalf("tool status = %q, want error", msg.ToolStatus)
			}
			return
		}
	}
	t.Fatal("unbrokered completed tool update was not persisted")
}

func TestACPUnbrokeredTerminalMismatchesMarkOutcomeUnknown(t *testing.T) {
	tests := []struct {
		name     string
		status   acp.ToolCallStatus
		toolName string
		rawInput any
	}{
		{name: "completed changed name", status: acp.ToolCallStatusCompleted, toolName: "write_file"},
		{name: "failed changed input", status: acp.ToolCallStatusFailed, toolName: "read_file", rawInput: map[string]any{"Path": "other.txt"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			w := newTestExternalRuntime(t, a, "task-acp-"+strings.ReplaceAll(test.name, " ", "-"))
			w.sessionEpoch = a.currentRecoveryOwnership().epoch
			w.workDir = t.TempDir()
			w.ctxMgr = ctxmgr.NewManager(0, 0)
			w.toolNames = make(map[string]string)
			w.toolBindings = map[string]*externalToolBinding{"call-1": {}}
			w.acpToolCalls = map[string]acpToolCall{
				"call-1": {
					ExternalName: "read_file",
					ChordName:    tools.NameRead,
					RawInput:     json.RawMessage(`{"Path":"README.md"}`),
					Args:         json.RawMessage(`{"path":"README.md"}`),
				},
			}
			status := test.status
			name := test.toolName
			input := test.rawInput
			if input == nil {
				input = map[string]any{"Path": "README.md"}
			}
			if err := w.handleACPToolCallUpdate(&acp.SessionToolCallUpdate{
				ToolCallId: "call-1",
				Name:       &name,
				RawInput:   input,
				Status:     &status,
			}); err == nil {
				t.Fatal("unbrokered terminal update succeeded")
			}
			if w.getResultError() == nil {
				t.Fatal("unbrokered terminal update did not fail the task")
			}
			for _, msg := range w.messageSnapshot() {
				if msg.Role == message.RoleTool && msg.ToolCallID == "call-1" {
					if msg.ToolRecoveryState != message.ToolRecoveryStateOutcomeUnknown {
						t.Fatalf("tool recovery state = %q, want outcome_unknown", msg.ToolRecoveryState)
					}
					return
				}
			}
			t.Fatal("unbrokered terminal update was not persisted")
		})
	}
}

func TestACPUnbrokeredReadLikeToolSettlesFromObservation(t *testing.T) {
	tests := []struct {
		name    string
		status  acp.ToolCallStatus
		content []acp.ToolCallContent
	}{
		{name: "completed", status: acp.ToolCallStatusCompleted, content: []acp.ToolCallContent{{
			Content: &acp.ToolCallContentContent{Content: acp.TextBlock("contents")},
		}}},
		{name: "failed", status: acp.ToolCallStatusFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, w := newACPTestWorker(t, `"*": allow`)
			name := "read_file"
			if err := w.handleACPToolCall(&acp.SessionUpdateToolCall{
				ToolCallId: "call-1",
				Name:       &name,
				RawInput:   map[string]any{"Path": "README.md"},
				Status:     acp.ToolCallStatusPending,
			}); err != nil {
				t.Fatalf("pending tool notification: %v", err)
			}
			status := test.status
			if err := w.handleACPToolCallUpdate(&acp.SessionToolCallUpdate{
				ToolCallId: "call-1",
				Name:       &name,
				RawInput:   map[string]any{"Path": "README.md"},
				Status:     &status,
				Content:    test.content,
			}); err != nil {
				t.Fatalf("observed read-like update: %v", err)
			}
			if w.getResultError() != nil {
				t.Fatal("observed read-like update failed the task")
			}
			wantStatus := message.ToolStatusSuccess
			if test.status == acp.ToolCallStatusFailed {
				wantStatus = message.ToolStatusError
			}
			for _, msg := range w.messageSnapshot() {
				if msg.Role != message.RoleTool || msg.ToolCallID != "call-1" {
					continue
				}
				if msg.ToolStatus != wantStatus {
					t.Fatalf("tool status = %q, want %q", msg.ToolStatus, wantStatus)
				}
				if test.status == acp.ToolCallStatusFailed && msg.ToolRecoveryState != message.ToolRecoveryStateOutcomeUnknown {
					t.Fatalf("tool recovery state = %q, want outcome_unknown", msg.ToolRecoveryState)
				}
				return
			}
			t.Fatal("observed read-like update was not persisted")
		})
	}
}

func TestACPUnmappedToolUpdateSettlesWithoutFailingTask(t *testing.T) {
	tests := []struct {
		name       string
		status     acp.ToolCallStatus
		content    []acp.ToolCallContent
		wantCard   bool
		wantStatus string
	}{
		{name: "in progress", status: acp.ToolCallStatusInProgress},
		{name: "completed", status: acp.ToolCallStatusCompleted, wantCard: true, wantStatus: message.ToolStatusSuccess,
			content: []acp.ToolCallContent{{Content: &acp.ToolCallContentContent{Content: acp.TextBlock("contents")}}}},
		{name: "failed", status: acp.ToolCallStatusFailed, wantCard: true, wantStatus: message.ToolStatusError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, w := newACPTestWorker(t, `"*": allow`)
			name := "grep_search"
			if err := w.handleACPToolCall(&acp.SessionUpdateToolCall{
				ToolCallId: "call-1",
				Name:       &name,
				RawInput:   map[string]any{"Query": "TODO"},
				Status:     acp.ToolCallStatusPending,
			}); err != nil {
				t.Fatalf("pending tool notification: %v", err)
			}
			status := test.status
			if err := w.handleACPToolCallUpdate(&acp.SessionToolCallUpdate{
				ToolCallId: "call-1",
				Name:       &name,
				RawInput:   map[string]any{"Query": "TODO"},
				Status:     &status,
				Content:    test.content,
			}); err != nil {
				t.Fatalf("unmapped tool update: %v", err)
			}
			if w.getResultError() != nil {
				t.Fatal("unmapped tool update failed the task")
			}
			found := false
			for _, msg := range w.messageSnapshot() {
				if msg.Role != message.RoleTool || msg.ToolCallID != "call-1" {
					continue
				}
				found = true
				if msg.ToolStatus != test.wantStatus {
					t.Fatalf("tool status = %q, want %q", msg.ToolStatus, test.wantStatus)
				}
				if test.status == acp.ToolCallStatusFailed && msg.ToolRecoveryState != message.ToolRecoveryStateOutcomeUnknown {
					t.Fatalf("tool recovery state = %q, want outcome_unknown", msg.ToolRecoveryState)
				}
			}
			if found != test.wantCard {
				t.Fatalf("tool card persisted = %v, want %v", found, test.wantCard)
			}
		})
	}
}

func TestACPUnbrokeredMutatingToolFailureFailsTask(t *testing.T) {
	_, w := newACPTestWorker(t, `"*": allow`)
	name := "write_file"
	if err := w.handleACPToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "call-1",
		Name:       &name,
		RawInput:   map[string]any{"Path": "README.md", "Content": "Text", "Overwrite": true},
		Status:     acp.ToolCallStatusPending,
	}); err != nil {
		t.Fatalf("pending tool notification: %v", err)
	}
	status := acp.ToolCallStatusFailed
	if err := w.handleACPToolCallUpdate(&acp.SessionToolCallUpdate{
		ToolCallId: "call-1",
		Name:       &name,
		RawInput:   map[string]any{"Path": "README.md", "Content": "Text", "Overwrite": true},
		Status:     &status,
	}); err == nil {
		t.Fatal("unbrokered mutating tool failure succeeded")
	}
	if w.getResultError() == nil {
		t.Fatal("unbrokered mutating tool failure did not fail the task")
	}
}

func TestMapAntigravityToolFailsClosed(t *testing.T) {
	tests := []struct {
		name         string
		input        any
		wantChord    string
		wantArgs     map[string]any
		wantRejected bool
	}{
		{name: "unknown tool", input: map[string]any{}, wantRejected: true},
		{name: "mcp tool", input: map[string]any{}, wantRejected: true},
		{name: "unknown field", input: map[string]any{"Path": "README.md", "Future": true}, wantRejected: true},
		{name: "command", input: map[string]any{"CommandLine": "git status"}, wantChord: tools.NameShell},
		{name: "daemon command", input: map[string]any{"CommandLine": "git status", "IsDaemon": true}, wantRejected: true},
		{name: "sandbox bypass", input: map[string]any{"CommandLine": "git status", "BypassSandbox": true}, wantRejected: true},
		{name: "async notification", input: map[string]any{"CommandLine": "git status", "NotificationTimeoutSeconds": 3}, wantRejected: true},
		{name: "read", input: map[string]any{"Path": "README.md"}, wantChord: tools.NameRead,
			wantArgs: map[string]any{"path": "README.md"}},
		{name: "read start line", input: map[string]any{"Path": "README.md", "StartLine": 1}, wantChord: tools.NameRead,
			wantArgs: map[string]any{"path": "README.md", "offset": 1}},
		{name: "read line range", input: map[string]any{"Path": "README.md", "StartLine": 3, "EndLine": 7}, wantChord: tools.NameRead,
			wantArgs: map[string]any{"path": "README.md", "offset": 3, "limit": 5}},
		{name: "read end line only", input: map[string]any{"Path": "README.md", "EndLine": 4}, wantChord: tools.NameRead,
			wantArgs: map[string]any{"path": "README.md", "offset": 1, "limit": 4}},
		{name: "read byte offset resume", input: map[string]any{"Path": "README.md", "StartLine": 1, "EndLine": 1600, "ByteOffset": 98304}, wantChord: tools.NameRead,
			wantArgs: map[string]any{"path": "README.md", "offset": 1, "limit": 1600}},
		{name: "read inverted range", input: map[string]any{"Path": "README.md", "StartLine": 7, "EndLine": 3}, wantChord: tools.NameRead,
			wantArgs: map[string]any{"path": "README.md", "offset": 7}},
		{name: "read bad start line type", input: map[string]any{"Path": "README.md", "StartLine": "3"}, wantRejected: true},
		{name: "write", input: map[string]any{"Path": "README.md", "Content": "Text", "Overwrite": true}, wantChord: tools.NameWrite},
		{name: "write without overwrite", input: map[string]any{"Path": "README.md", "Content": "Text"}, wantRejected: true},
		{name: "write without overwriting", input: map[string]any{"Path": "README.md", "Content": "Text", "Overwrite": false}, wantRejected: true},
		{name: "append", input: map[string]any{"Path": "README.md", "Content": "Text", "Overwrite": true, "Append": true}, wantRejected: true},
		{name: "edit", input: map[string]any{"Path": "README.md", "Target": "old", "Replacement": "new"}, wantChord: tools.NameEdit},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			name := test.name
			switch test.name {
			case "unknown tool":
				name = "future_tool"
			case "mcp tool":
				name = "call_mcp_tool"
			case "unknown field", "read", "read start line", "read line range", "read end line only",
				"read byte offset resume", "read inverted range", "read bad start line type":
				name = "read_file"
			case "command", "daemon command", "sandbox bypass", "async notification":
				name = "run_command"
			case "write", "write without overwrite", "write without overwriting", "append":
				name = "write_file"
			case "edit":
				name = "edit_file"
			}
			chordName, mapped, _, err := mapAntigravityTool(name, test.input)
			if test.wantRejected {
				if err == nil {
					t.Fatal("mapping succeeded, want fail-closed rejection")
				}
				return
			}
			if err != nil {
				t.Fatalf("mapping failed: %v", err)
			}
			if chordName != test.wantChord {
				t.Fatalf("mapped Chord tool = %q, want %q", chordName, test.wantChord)
			}
			if test.wantArgs == nil {
				return
			}
			want, err := json.Marshal(test.wantArgs)
			if err != nil {
				t.Fatalf("marshal wantArgs: %v", err)
			}
			if string(mapped) != string(want) {
				t.Fatalf("mapped args = %s, want %s", mapped, want)
			}
		})
	}
}

func TestMapAntigravityToolRejectsNullFieldsButPreservesEmptyStrings(t *testing.T) {
	for _, test := range []struct {
		name     string
		tool     string
		raw      string
		wantErr  bool
		wantArgs string
	}{
		{"empty write content", "write_file", `{"Path":"sample.txt","Content":"","Overwrite":true}`, false, `{"content":"","path":"sample.txt"}`},
		{"null write content", "write_file", `{"Path":"sample.txt","Content":null,"Overwrite":true}`, true, ""},
		{"empty edit fields", "edit_file", `{"Path":"sample.txt","Target":"","Replacement":""}`, false, `{"new_string":"","old_string":"","path":"sample.txt"}`},
		{"null edit target", "edit_file", `{"Path":"sample.txt","Target":null,"Replacement":""}`, true, ""},
		{"null edit replacement", "edit_file", `{"Path":"sample.txt","Target":"","Replacement":null}`, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, mapped, _, err := mapAntigravityTool(test.tool, json.RawMessage(test.raw))
			if (err != nil) != test.wantErr {
				t.Fatalf("mapping error = %v, wantErr=%v", err, test.wantErr)
			}
			if err == nil && string(mapped) != test.wantArgs {
				t.Fatalf("mapped args = %s, want %s", mapped, test.wantArgs)
			}
		})
	}
}

func TestACPRequestPermissionRejectsNullWriteContentBeforeAuthorization(t *testing.T) {
	_, w := newACPTestWorker(t, `{"*": allow}`)
	name := "write_file"
	response, err := (&externalACPClient{worker: w}).RequestPermission(context.Background(), acp.RequestPermissionRequest{
		SessionId: acp.SessionId(w.currentSessionID()),
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "call-null-content",
			Name:       &name,
			RawInput:   json.RawMessage(`{"Path":"sample.txt","Content":null,"Overwrite":true}`),
		},
		Options: []acp.PermissionOption{
			{OptionId: "allow-once", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: "reject-once", Kind: acp.PermissionOptionKindRejectOnce},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if selected := response.Outcome.Selected; selected == nil || selected.OptionId != "reject-once" {
		t.Fatalf("permission decision = %+v, want reject-once", selected)
	}
	if w.toolBindings["call-null-content"].started {
		t.Fatal("null content reached the Chord tool")
	}
}

func TestExternalACPAuthMethod(t *testing.T) {
	apiKey := []acp.AuthMethod{{Agent: &acp.AuthMethodAgent{Id: "gemini-api-key"}}}
	agentPlatform := []acp.AuthMethod{{Agent: &acp.AuthMethodAgent{Id: "agent-platform"}}}
	oauthPersonal := []acp.AuthMethod{{Agent: &acp.AuthMethodAgent{Id: "oauth-personal"}}}
	tests := []struct {
		name       string
		methods    []acp.AuthMethod
		env        []string
		wantMethod acp.AuthMethodId
		wantUse    bool
		wantErr    bool
	}{
		{name: "cached CLI auth", methods: apiKey},
		{name: "subscription login", methods: oauthPersonal, wantMethod: "oauth-personal", wantUse: true},
		{name: "API key preferred over subscription", methods: append(apiKey, oauthPersonal...), env: []string{"GEMINI_API_KEY=sample-key"}, wantMethod: "gemini-api-key", wantUse: true},
		{name: "API key", methods: apiKey, env: []string{"GEMINI_API_KEY=sample-key"}, wantMethod: "gemini-api-key", wantUse: true},
		{name: "Agent Platform", methods: agentPlatform, env: []string{"GOOGLE_CLOUD_PROJECT=sample-project", "GOOGLE_CLOUD_LOCATION=us-central1"}, wantMethod: "agent-platform", wantUse: true},
		{name: "unadvertised", env: []string{"GEMINI_API_KEY=sample-key"}, wantErr: true},
		{name: "two complete routes", methods: apiKey, env: []string{"GEMINI_API_KEY=sample-key", "GOOGLE_CLOUD_PROJECT=sample-project", "GOOGLE_CLOUD_LOCATION=us-central1"}, wantErr: true},
		{name: "API key and partial ADC", methods: apiKey, env: []string{"GEMINI_API_KEY=sample-key", "GOOGLE_CLOUD_PROJECT=sample-project"}, wantErr: true},
		{name: "project only", methods: agentPlatform, env: []string{"GOOGLE_CLOUD_PROJECT=sample-project"}, wantErr: true},
		{name: "location only", methods: agentPlatform, env: []string{"GOOGLE_CLOUD_LOCATION=us-central1"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			method, use, err := externalACPAuthMethod(test.methods, test.env)
			if (err != nil) != test.wantErr {
				t.Fatalf("externalACPAuthMethod error = %v, wantErr %v", err, test.wantErr)
			}
			if err != nil {
				return
			}
			if method != test.wantMethod || use != test.wantUse {
				t.Fatalf("externalACPAuthMethod = (%q, %v), want (%q, %v)", method, use, test.wantMethod, test.wantUse)
			}
		})
	}
}

func TestExternalACPDiagnosticRedactionUsesExpandedEnvironment(t *testing.T) {
	const secret = "sample-review-secret"
	t.Setenv("CHORD_TEST_EXPANDED_SECRET", secret)
	env := externalacp.BuildEnvironment(os.Environ(), map[string]string{
		"GEMINI_API_KEY": "${CHORD_TEST_EXPANDED_SECRET}",
	})

	got := externalclaude.RedactDiagnosticEnvironment("stderr echoed "+secret, env)
	if strings.Contains(got, secret) || !strings.Contains(got, "[redacted]") {
		t.Fatalf("redacted stderr = %q, want expanded secret hidden", got)
	}
}

func newACPTestWorker(t *testing.T, permissionYAML string) (*MainAgent, *externalWorker) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	configureExternalTestRuntime(t, a, "agy", permissionYAML)
	def := a.agentConfigs["external-worker"]
	def.Backend.Kind = config.BackendKindAntigravity
	w := newTestExternalRuntime(t, a, "task-acp-permission")
	w.agentDef = def
	w.agentDefName = def.Name
	w.backend = *def.Backend
	w.ruleset = a.buildSubAgentRuleset(def)
	w.ctx = context.Background()
	w.sessionEpoch = a.currentRecoveryOwnership().epoch
	w.workDir = t.TempDir()
	w.ctxMgr = ctxmgr.NewManager(0, 0)
	w.toolNames = make(map[string]string)
	w.toolSeen = make(map[string]bool)
	w.toolBindings = make(map[string]*externalToolBinding)
	w.acpToolCalls = make(map[string]acpToolCall)
	w.sessionMu.Lock()
	w.sessionID = "opaque ACP session"
	w.sessionEstablished = true
	w.acpResumeSupported = true
	w.sessionMu.Unlock()
	record := w.buildTaskRecord(a.taskRecordByTaskID(w.taskID), "", 0, time.Now())
	a.setTaskRecords(map[string]*DurableTaskRecord{w.taskID: record})
	return a, w
}

func requestACPReadPermission(ctx context.Context, w *externalWorker) (acp.RequestPermissionResponse, error) {
	return requestACPTestPermission(ctx, w, "read_file")
}

func requestACPTestPermission(ctx context.Context, w *externalWorker, name string) (acp.RequestPermissionResponse, error) {
	return (&externalACPClient{worker: w}).RequestPermission(ctx, acp.RequestPermissionRequest{
		SessionId: acp.SessionId(w.currentSessionID()),
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "call-1",
			Name:       &name,
			RawInput:   map[string]any{"Path": "README.md"},
		},
		Options: []acp.PermissionOption{
			{OptionId: "allow-once", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: "reject-once", Kind: acp.PermissionOptionKindRejectOnce},
		},
	})
}

func TestACPRequestPermissionUsesWorkerRules(t *testing.T) {
	for _, test := range []struct {
		name          string
		rules         string
		wantOption    string
		wantStarted   bool
		wantResultErr bool
	}{
		{name: "allow", rules: `"*": allow`, wantOption: "allow-once", wantStarted: true},
		{name: "deny", rules: `"*": deny`, wantOption: "reject-once"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, w := newACPTestWorker(t, test.rules)
			response, err := requestACPReadPermission(context.Background(), w)
			if err != nil {
				t.Fatalf("RequestPermission: %v", err)
			}
			if response.Outcome.Selected == nil || string(response.Outcome.Selected.OptionId) != test.wantOption {
				t.Fatalf("permission outcome = %+v, want selected %q", response.Outcome, test.wantOption)
			}
			if w.toolBindings["call-1"].started != test.wantStarted {
				t.Fatalf("tool started = %v, want %v", w.toolBindings["call-1"].started, test.wantStarted)
			}
			if (w.getResultError() != nil) != test.wantResultErr {
				t.Fatalf("task result error = %v, wantError %v", w.getResultError(), test.wantResultErr)
			}
			if !test.wantStarted {
				history := w.messageSnapshot()
				if len(history) != 2 || history[1].Role != message.RoleTool ||
					history[1].ToolRecoveryState != message.ToolRecoveryStateNotStarted {
					t.Fatalf("denied permission history = %+v", history)
				}
			}
		})
	}
}

func TestACPDeniedToolCallsAcceptMatchingFailureUpdates(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
		announce bool
	}{
		{name: "role denies", toolName: "read_file"},
		{name: "unsupported permission request", toolName: "unknown_tool"},
		{name: "unsupported permission request after pending notification", toolName: "unknown_tool", announce: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, w := newACPTestWorker(t, `"*": deny`)
			input := map[string]any{"Path": "README.md"}
			if test.announce {
				if err := w.handleACPToolCall(&acp.SessionUpdateToolCall{
					ToolCallId: "call-1",
					Name:       &test.toolName,
					RawInput:   input,
					Status:     acp.ToolCallStatusPending,
				}); err != nil {
					t.Fatalf("pending tool notification: %v", err)
				}
			}
			response, err := requestACPTestPermission(context.Background(), w, test.toolName)
			if err != nil || response.Outcome.Selected == nil || response.Outcome.Selected.OptionId != "reject-once" {
				t.Fatalf("permission response = %+v, error = %v; want reject-once", response.Outcome, err)
			}
			status := acp.ToolCallStatusFailed
			if err := w.handleACPToolCallUpdate(&acp.SessionToolCallUpdate{
				ToolCallId: "call-1",
				Name:       &test.toolName,
				RawInput:   input,
				Status:     &status,
			}); err != nil {
				t.Fatalf("matching terminal update: %v", err)
			}
			if err := w.handleACPToolCall(&acp.SessionUpdateToolCall{
				ToolCallId: "call-1",
				Name:       &test.toolName,
				RawInput:   input,
				Status:     status,
			}); err != nil {
				t.Fatalf("matching terminal call: %v", err)
			}
			if err := w.getResultError(); err != nil {
				t.Fatalf("result error after matching terminal update = %v, want nil", err)
			}

			history := w.messageSnapshot()
			if len(history) != 2 || len(history[0].ToolCalls) != 1 ||
				history[0].ToolCalls[0].ID != "call-1" ||
				history[1].Role != message.RoleTool || history[1].ToolCallID != "call-1" ||
				history[1].ToolRecoveryState != message.ToolRecoveryStateNotStarted {
				t.Fatalf("settled tool history = %+v, want one call and one not-started result", history)
			}
		})
	}
}

func TestACPRequestPermissionCancellationDoesNotAuthorize(t *testing.T) {
	_, w := newACPTestWorker(t, `"*": ask`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	response, err := requestACPReadPermission(ctx, w)
	if err != nil {
		t.Fatalf("RequestPermission: %v", err)
	}
	if response.Outcome.Cancelled == nil {
		t.Fatalf("cancelled permission outcome = %+v", response.Outcome)
	}
	if w.toolBindings["call-1"].started || w.getResultError() != nil {
		t.Fatalf("cancelled permission authorized or failed the task: started=%v err=%v", w.toolBindings["call-1"].started, w.getResultError())
	}
	history := w.messageSnapshot()
	if len(history) != 2 || history[1].ToolRecoveryState != message.ToolRecoveryStateNotStarted {
		t.Fatalf("cancelled permission history = %+v", history)
	}
}

func TestACPRequestPermissionPersistenceFailureFailsClosed(t *testing.T) {
	for _, stage := range []string{"intent", "started"} {
		t.Run(stage, func(t *testing.T) {
			a, w := newACPTestWorker(t, `"*": allow`)
			blocked := filepath.Join(a.currentRecoveryOwnership().dir, "agents", w.instanceID+".jsonl")
			if stage == "started" {
				blocked = filepath.Join(a.currentRecoveryOwnership().dir, recovery.ToolActivityFilename)
			}
			if err := os.MkdirAll(blocked, 0o755); err != nil {
				t.Fatal(err)
			}
			response, err := requestACPReadPermission(context.Background(), w)
			if err != nil {
				t.Fatalf("RequestPermission: %v", err)
			}
			if response.Outcome.Selected == nil || response.Outcome.Selected.OptionId != "reject-once" {
				t.Fatalf("persistence failure outcome = %+v, want reject", response.Outcome)
			}
			if binding := w.toolBindings["call-1"]; binding != nil && binding.started {
				t.Fatal("persistence failure authorized tool execution")
			}
			if stage == "intent" && len(w.messageSnapshot()) != 0 {
				t.Fatal("failed intent left a tool call in the live transcript")
			}
			if w.PersistenceHealth().State == PersistenceHealthy || w.getResultError() == nil {
				t.Fatal("persistence failure was not surfaced")
			}
		})
	}
}

func TestExternalACPInitialPromptMatchesCanonicalHistory(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureExternalTestRuntime(t, a, "agy", `"*": allow`)
	def := a.agentConfigs["external-worker"]
	def.Backend.Kind = config.BackendKindAntigravity
	def.SystemPrompt = "Review the requested changes."
	def.PromptAppend = "Report concise findings."
	w, err := a.newExternalWorker(externalWorkerConfig{
		agentDef:   def,
		instanceID: "external-1",
		taskID:     "task-acp-prompt",
		ctx:        context.Background(),
		cancel:     func() {},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.injectInitialInput("Inspect the callers.")
	want := "Agent instructions:\nReview the requested changes.\n\nReport concise findings.\n\nInspect the callers."
	if got := w.inputs[0].Content; got != want {
		t.Fatalf("persisted initial input = %q, want %q", got, want)
	}
	if got := w.acpUserPrompt(w.inputs[0].Content, false); got != w.inputs[0].Content {
		t.Fatalf("restored prompt was prefixed again: %q", got)
	}
	if strings.Count(w.inputs[0].Content, "Agent instructions:") != 1 {
		t.Fatalf("initial prompt contains duplicate instructions marker: %q", w.inputs[0].Content)
	}
}

func TestExternalACPInstructionHistoryFailureLeavesInputUnmodified(t *testing.T) {
	a, w := newACPTestWorker(t, `"*": allow`)
	w.agentDef.SystemPrompt = "Review the requested changes."
	input := externalTaskInput{
		ID: "input-acp-history-failure", Content: "Inspect the callers.", State: message.ToolRecoveryStateNotStarted,
	}
	w.inputs = []externalTaskInput{input}
	if err := w.persistExternalMessage(message.Message{
		Role: message.RoleUser, Content: input.Content, InputID: input.ID,
	}); err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(a.currentRecoveryOwnership().dir, "agents", w.instanceID+".jsonl")
	if err := os.Remove(historyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(historyPath, 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := w.includeACPInstructionsForNewSession(input)
	if err == nil {
		t.Fatal("instruction injection succeeded without readable durable history")
	}
	if w.inputs[0].Content != input.Content || w.inputs[0].InstructionsIncluded {
		t.Fatalf("input changed despite failed history update: %+v", w.inputs[0])
	}
}

func TestExternalACPMetadataUpdatesDoNotTearDownWorker(t *testing.T) {
	updates := []struct {
		name   string
		update acp.SessionUpdate
	}{
		{name: "plan", update: acp.SessionUpdate{Plan: &acp.SessionUpdatePlan{}}},
		{name: "current mode", update: acp.SessionUpdate{CurrentModeUpdate: &acp.SessionCurrentModeUpdate{}}},
		{name: "usage", update: acp.SessionUpdate{UsageUpdate: &acp.SessionUsageUpdate{}}},
		{name: "available commands", update: acp.SessionUpdate{AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{}}},
		{name: "session info", update: acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{}}},
	}
	for _, test := range updates {
		t.Run(test.name, func(t *testing.T) {
			_, w := newACPTestWorker(t, `"*": allow`)
			client := &externalACPClient{worker: w}
			if err := client.SessionUpdate(context.Background(), acp.SessionNotification{
				SessionId: acp.SessionId(w.currentSessionID()),
				Update:    test.update,
			}); err != nil {
				t.Fatalf("metadata update rejected: %v", err)
			}
			if w.closing.Load() || w.getResultError() != nil {
				t.Fatalf("metadata update changed worker state: closing=%v error=%v", w.closing.Load(), w.getResultError())
			}
		})
	}
}

func TestExternalACPEffectfulSessionUpdateStillFailsClosed(t *testing.T) {
	_, w := newACPTestWorker(t, `"*": allow`)
	w.cancel = func() {}
	client := &externalACPClient{worker: w}
	err := client.SessionUpdate(context.Background(), acp.SessionNotification{
		SessionId: acp.SessionId(w.currentSessionID()),
		Update:    acp.SessionUpdate{ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{}},
	})
	if err == nil || w.getResultError() == nil {
		t.Fatalf("effectful config update was not rejected: err=%v resultErr=%v", err, w.getResultError())
	}
}

func TestExternalACPUnknownSessionUpdateFailsClosed(t *testing.T) {
	_, w := newACPTestWorker(t, `"*": allow`)
	w.cancel = func() {}
	client := &externalACPClient{worker: w}
	err := client.SessionUpdate(context.Background(), acp.SessionNotification{
		SessionId: acp.SessionId(w.currentSessionID()),
		Update:    acp.SessionUpdate{},
	})
	if err == nil || w.getResultError() == nil {
		t.Fatalf("unknown session update was not rejected: err=%v resultErr=%v", err, w.getResultError())
	}
}

const (
	externalACPTestModeEnv      = "CHORD_EXTERNAL_ACP_TEST_MODE"
	externalACPTestTraceEnv     = "CHORD_EXTERNAL_ACP_TEST_TRACE"
	externalACPTestSessionIDEnv = "CHORD_EXTERNAL_ACP_TEST_SESSION_ID"
	externalACPTestGateEnv      = "CHORD_EXTERNAL_ACP_TEST_GATE"
	externalACPTestRegistryEnv  = "CHORD_EXTERNAL_ACP_TEST_REGISTRY"
)

type externalACPTestTraceEntry struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// fakeExternalACP is one test's fake ACP agent. Its wrapper script sources a
// per-test settings file on every launch, so each test configures its own fake
// without touching the process environment and can run in parallel.
type fakeExternalACP struct {
	t            *testing.T
	command      string
	tracePath    string
	gatePath     string
	settingsPath string
	settings     map[string]string
}

func writeFakeExternalACP(t *testing.T) *fakeExternalACP {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fake := &fakeExternalACP{
		t:            t,
		command:      filepath.Join(root, "fake-acp"),
		tracePath:    filepath.Join(root, "trace.jsonl"),
		gatePath:     filepath.Join(root, "release-prompt"),
		settingsPath: filepath.Join(root, "settings.sh"),
	}
	fake.settings = map[string]string{
		externalACPTestTraceEnv: fake.tracePath,
		externalACPTestGateEnv:  fake.gatePath,
	}
	fake.writeSettings()
	script := "#!/bin/sh\n. " + externalACPShellQuote(fake.settingsPath) + "\nexec " +
		externalACPShellQuote(binary) + " -test.run='^TestExternalACPFakeAgentProcess$'\n"
	if err := os.WriteFile(fake.command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake.tracePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return fake
}

// set changes one setting for every later launch of the fake agent.
func (f *fakeExternalACP) set(key, value string) {
	f.t.Helper()
	f.settings[key] = value
	f.writeSettings()
}

// writeSettings replaces the settings file atomically, so a launch never reads
// a partial file.
func (f *fakeExternalACP) writeSettings() {
	f.t.Helper()
	var b strings.Builder
	for _, key := range slices.Sorted(maps.Keys(f.settings)) {
		fmt.Fprintf(&b, "export %s=%s\n", key, externalACPShellQuote(f.settings[key]))
	}
	tmp := f.settingsPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(tmp, f.settingsPath); err != nil {
		f.t.Fatal(err)
	}
}

// clearHostCredentials makes the worker's authentication choice independent of
// credentials in the host environment, which the worker would otherwise
// inherit.
func (f *fakeExternalACP) clearHostCredentials(def *config.AgentConfig) {
	def.Backend.Env = map[string]string{
		"GEMINI_API_KEY":        "",
		"GOOGLE_CLOUD_PROJECT":  "",
		"GOOGLE_CLOUD_LOCATION": "",
	}
}

func externalACPShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func TestExternalACPFakeAgentProcess(t *testing.T) {
	mode := os.Getenv(externalACPTestModeEnv)
	if mode == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	promptCount := 0
	var pendingPromptID json.RawMessage
	var pendingSessionID string
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		traceMethod := request.Method
		traceParams := request.Params
		if (mode == "wire-tools" || mode == "wire-denied-tool") && request.Method == "" && string(request.ID) == "901" {
			traceMethod = "permission-response"
			traceParams = request.Result
		}
		if err := appendExternalACPTrace(os.Getenv(externalACPTestTraceEnv), externalACPTestTraceEntry{
			Method: traceMethod,
			Params: traceParams,
		}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if traceMethod == "permission-response" {
			wantOption := "allow-once"
			if mode == "wire-denied-tool" {
				wantOption = "reject-once"
			}
			var response struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			if err := json.Unmarshal(request.Result, &response); err != nil ||
				response.Outcome.Outcome != "selected" || response.Outcome.OptionID != wantOption {
				fmt.Fprintf(os.Stderr, "unexpected permission response: %s\n", request.Result)
				os.Exit(2)
			}
			writeExternalACPMessage(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": pendingSessionID,
					"update": map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "wire-call",
						"name":          "read_file",
						"rawInput":      map[string]any{"Path": "README.md"},
						"status":        "completed",
						"content": []any{map[string]any{
							"type":    "content",
							"content": map[string]any{"type": "text", "text": "wire tool result"},
						}},
					},
				},
			})
			writeExternalACPMessage(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": pendingSessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": `{"summary":"Done."}`},
						"messageId":     "fake-message",
					},
				},
			})
			writeExternalACPResponse(pendingPromptID, map[string]any{"stopReason": "end_turn"})
			continue
		}
		switch request.Method {
		case "initialize":
			sessionCapabilities := map[string]any{"close": map[string]any{}}
			if mode != "no-resume" && mode != "no-resume-gate" && mode != "resume-missing" {
				sessionCapabilities["resume"] = map[string]any{}
			}
			writeExternalACPResponse(request.ID, map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"sessionCapabilities": sessionCapabilities,
				},
			})
		case "session/new":
			if mode == "new-error" {
				writeExternalACPError(request.ID, "fake session creation failure")
				continue
			}
			if mode == "registry-error" {
				path := os.Getenv(externalACPTestRegistryEnv)
				if path == "" {
					fmt.Fprintln(os.Stderr, "test task registry path is empty")
					os.Exit(2)
				}
				if err := os.Remove(path); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(2)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(2)
				}
			}
			sessionID := os.Getenv(externalACPTestSessionIDEnv)
			if sessionID == "" {
				sessionID = fmt.Sprintf("fake-session-%d", os.Getpid())
			}
			writeExternalACPResponse(request.ID, map[string]any{"sessionId": sessionID})
		case "session/resume":
			if mode == "resume-error" {
				writeExternalACPError(request.ID, "fake session resume failure")
				continue
			}
			writeExternalACPResponse(request.ID, map[string]any{})
		case "session/prompt":
			promptCount++
			var params struct {
				SessionID string `json:"sessionId"`
			}
			if err := json.Unmarshal(request.Params, &params); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			if mode == "prompt-error" {
				writeExternalACPError(request.ID, "fake prompt failure")
				continue
			}
			if (mode == "prompt-gate" || mode == "no-resume-gate") && promptCount == 1 &&
				!waitForExternalACPTestGate(os.Getenv(externalACPTestGateEnv)) {
				fmt.Fprintln(os.Stderr, "timed out waiting for test to release prompt")
				os.Exit(2)
			}
			if mode == "wire-unmapped-tool" {
				writeExternalACPMessage(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": params.SessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "wire-call",
							"name":          "unknown_tool",
							"rawInput":      map[string]any{"Path": "README.md"},
							"status":        "completed",
							"title":         "Read README",
							"kind":          "read",
						},
					},
				})
			}
			if mode == "wire-tools" || mode == "wire-denied-tool" {
				pendingPromptID = request.ID
				pendingSessionID = params.SessionID
				writeExternalACPMessage(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": params.SessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "wire-call",
							"name":          "read_file",
							"rawInput":      map[string]any{"Path": "README.md"},
							"status":        "in_progress",
							"title":         "Read README",
							"kind":          "read",
						},
					},
				})
				writeExternalACPMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      901,
					"method":  "session/request_permission",
					"params": map[string]any{
						"sessionId": params.SessionID,
						"toolCall": map[string]any{
							"toolCallId": "wire-call",
							"name":       "read_file",
							"rawInput":   map[string]any{"Path": "README.md"},
						},
						"options": []any{
							map[string]any{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
							map[string]any{"optionId": "reject-once", "name": "Reject once", "kind": "reject_once"},
						},
					},
				})
				continue
			}
			writeExternalACPMessage(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": params.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": `{"summary":"Done."}`},
						"messageId":     "fake-message",
					},
				},
			})
			writeExternalACPResponse(request.ID, map[string]any{"stopReason": "end_turn"})
		case "session/close":
			writeExternalACPResponse(request.ID, map[string]any{})
			os.Exit(0)
		default:
			if len(request.ID) != 0 && string(request.ID) != "null" {
				writeExternalACPResponse(request.ID, map[string]any{})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func waitForExternalACPTestGate(path string) bool {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		select {
		case <-timer.C:
			return false
		case <-ticker.C:
		}
	}
}

func appendExternalACPTrace(path string, entry externalACPTestTraceEntry) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewEncoder(file).Encode(entry)
}

func writeExternalACPResponse(id json.RawMessage, result any) {
	writeExternalACPMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeExternalACPError(id json.RawMessage, text string) {
	writeExternalACPMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32000, "message": text},
	})
}

func writeExternalACPMessage(value any) {
	if err := json.NewEncoder(os.Stdout).Encode(value); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func readExternalACPTrace(t *testing.T, path string) []externalACPTestTraceEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries []externalACPTestTraceEntry
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var entry externalACPTestTraceEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	return entries
}

func externalACPMethodEntries(entries []externalACPTestTraceEntry, method string) []externalACPTestTraceEntry {
	var matching []externalACPTestTraceEntry
	for _, entry := range entries {
		if entry.Method == method {
			matching = append(matching, entry)
		}
	}
	return matching
}

func waitForExternalACPMethodCount(t *testing.T, tracePath, method string, count int) []externalACPTestTraceEntry {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		entries := readExternalACPTrace(t, tracePath)
		if len(externalACPMethodEntries(entries, method)) >= count {
			return entries
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for ACP method %q count %d; trace=%+v", method, count, entries)
		case <-ticker.C:
		}
	}
}

func externalACPPromptRequests(t *testing.T, entries []externalACPTestTraceEntry) ([]string, []string) {
	t.Helper()
	var sessionIDs, prompts []string
	for _, entry := range externalACPMethodEntries(entries, "session/prompt") {
		var request struct {
			SessionID string `json:"sessionId"`
			Prompt    []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		if err := json.Unmarshal(entry.Params, &request); err != nil {
			t.Fatal(err)
		}
		if len(request.Prompt) != 1 {
			t.Fatalf("ACP prompt blocks = %d, want 1", len(request.Prompt))
		}
		sessionIDs = append(sessionIDs, request.SessionID)
		prompts = append(prompts, request.Prompt[0].Text)
	}
	return sessionIDs, prompts
}

func prepareExternalACPTestAgent(t *testing.T, mode string) (*MainAgent, *fakeExternalACP, string) {
	t.Helper()
	fake := writeFakeExternalACP(t)
	fake.set(externalACPTestModeEnv, mode)
	a := newTestMainAgent(t, t.TempDir())
	configureExternalTestRuntime(t, a, fake.command, `"*": allow`)
	def := a.agentConfigs["external-worker"]
	def.Backend.Kind = config.BackendKindAntigravity
	fake.clearHostCredentials(def)
	def.SystemPrompt = "Review the requested changes."
	def.PromptAppend = "Report concise findings."
	return a, fake, fake.tracePath
}

const externalACPTestResultSchema = `{"properties":{"summary":{"type":"string"}},"required":["summary"],"type":"object"}`

func externalACPTestResultContractBlock() string {
	return strings.Join([]string{
		"### Result contract",
		"",
		"Your final answer must be a single JSON object and nothing else (no prose, no Markdown code fence) satisfying this JSON Schema:",
		"",
		"```json",
		externalACPTestResultSchema,
		"```",
		"",
		"The host validates your final result against this contract before accepting the task; a final answer that is not a JSON object satisfying it fails the task.",
	}, "\n")
}

func createExternalACPTestTask(t *testing.T, a *MainAgent, text string, resultSchema ...json.RawMessage) tools.TaskHandle {
	t.Helper()
	request := tools.SubAgentRequest{
		AgentType:   "external-worker",
		Description: text,
	}
	if len(resultSchema) > 0 {
		request.ResultSchema = resultSchema[0]
	}
	handle, err := a.CreateSubAgent(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	return handle
}

func assertExternalACPHistory(t *testing.T, a *MainAgent, record *DurableTaskRecord, expected ...string) {
	t.Helper()
	history, err := loadTaskHistoryMessages(a.recoveryManager(), record, nil)
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int, len(expected))
	for _, msg := range history {
		if msg.Role == message.RoleUser {
			counts[msg.Content]++
		}
	}
	for _, content := range expected {
		if counts[content] != 1 {
			t.Fatalf("durable user history count for %q = %d, want 1; history=%+v", content, counts[content], history)
		}
	}
}

func TestExternalACPNoResumeRejectsFollowup(t *testing.T) {
	t.Parallel()
	a, _, tracePath := prepareExternalACPTestAgent(t, "no-resume")
	initialText := "Inspect the callers."
	handle := createExternalACPTestTask(t, a, initialText, json.RawMessage(externalACPTestResultSchema))
	first := driveExternalTask(t, a, handle.TaskID)
	if first.State != string(SubAgentStateCompleted) || first.ExternalSession == nil ||
		first.ExternalSession.ResumeSupported || !first.ExternalSession.ProcessEnded {
		t.Fatalf("initial task state = %+v", first)
	}
	nextText := "Check the tests."
	if _, err := a.sendMessageToSubAgentNow("", "", handle.TaskID, nextText, string(SubAgentMailboxKindDecisionRequired)); !errors.Is(err, errExternalACPNoResumeFollowup) {
		t.Fatalf("no-resume follow-up error = %v", err)
	}
	record := a.taskRecordByTaskID(handle.TaskID)
	if record == nil || record.State != string(SubAgentStateCompleted) || record.ExternalSession == nil ||
		len(record.ExternalSession.Inputs) != 0 {
		t.Fatalf("task after rejected follow-up = %+v, want no pending or replayable inputs", record)
	}

	entries := readExternalACPTrace(t, tracePath)
	newRequests := externalACPMethodEntries(entries, "session/new")
	prompts := externalACPMethodEntries(entries, "session/prompt")
	if len(newRequests) != 1 || len(externalACPMethodEntries(entries, "session/resume")) != 0 || len(prompts) != 1 {
		t.Fatalf("ACP session lifecycle methods: new=%d resume=%d prompts=%d", len(newRequests), len(externalACPMethodEntries(entries, "session/resume")), len(prompts))
	}
	sessionIDs, wirePrompts := externalACPPromptRequests(t, entries)
	wantInitial := "Agent instructions:\nReview the requested changes.\n\nReport concise findings.\n\n" +
		externalACPTestResultContractBlock() + "\n\n" + initialText
	if len(sessionIDs) != 1 || len(wirePrompts) != 1 || wirePrompts[0] != wantInitial {
		t.Fatalf("wire sessions/prompts = %q / %q, want one session and prompt %q", sessionIDs, wirePrompts, wantInitial)
	}
	if sessionIDs[0] != first.ExternalSession.SessionID {
		t.Fatalf("prompt session id = %q, want %q", sessionIDs[0], first.ExternalSession.SessionID)
	}
	assertExternalACPHistory(t, a, record, wantInitial)
}

func TestExternalACPNoResumeRejectsDeferredInputWithoutPersisting(t *testing.T) {
	_, w := newACPTestWorker(t, `"*": allow`)
	w.sessionMu.Lock()
	w.acpResumeSupported = false
	w.sessionMu.Unlock()
	w.promptMu.Lock()
	w.inputClosed = true
	beforeInputSeq := w.inputSeq
	beforeInputCount := len(w.inputs)
	beforeQueueCount := len(w.promptQueue)
	w.promptMu.Unlock()
	beforeHistoryCount := len(w.messageSnapshot())

	if _, err := w.enqueueExternalInput("Late follow-up.", nil); !errors.Is(err, errExternalACPNoResumeFollowup) {
		t.Fatalf("deferred no-resume input error = %v", err)
	}
	w.promptMu.Lock()
	inputSeq := w.inputSeq
	inputCount := len(w.inputs)
	queueCount := len(w.promptQueue)
	w.promptMu.Unlock()
	if inputSeq != beforeInputSeq || inputCount != beforeInputCount || queueCount != beforeQueueCount {
		t.Fatalf("rejected input changed worker state: inputSeq=%d inputs=%d queue=%d",
			inputSeq, inputCount, queueCount)
	}
	if got := len(w.messageSnapshot()); got != beforeHistoryCount {
		t.Fatalf("persisted history count = %d, want unchanged %d", got, beforeHistoryCount)
	}
}

func TestExternalACPNoResumeAllowsActiveSessionInput(t *testing.T) {
	t.Parallel()
	a, fake, tracePath := prepareExternalACPTestAgent(t, "no-resume-gate")
	handle := createExternalACPTestTask(t, a, "Inspect the callers.")
	waitForExternalACPMethodCount(t, tracePath, "session/prompt", 1)
	nextText := "Check the tests."
	if _, err := a.sendMessageToSubAgentNow("", "", handle.TaskID, nextText, string(SubAgentMailboxKindDecisionRequired)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake.gatePath, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := driveExternalTask(t, a, handle.TaskID)
	if record.State != string(SubAgentStateCompleted) || record.ExternalSession == nil ||
		record.ExternalSession.ResumeSupported || !record.ExternalSession.ProcessEnded {
		t.Fatalf("ACP task = %+v", record)
	}
	entries := readExternalACPTrace(t, tracePath)
	if sessions := len(externalACPMethodEntries(entries, "session/new")); sessions != 1 ||
		len(externalACPMethodEntries(entries, "session/resume")) != 0 {
		t.Fatalf("ACP session lifecycle methods: new=%d resume=%d",
			sessions, len(externalACPMethodEntries(entries, "session/resume")))
	}
	sessionIDs, prompts := externalACPPromptRequests(t, entries)
	wantInitial := "Agent instructions:\nReview the requested changes.\n\nReport concise findings.\n\nInspect the callers."
	if len(prompts) != 2 || prompts[0] != wantInitial || prompts[1] != nextText {
		t.Fatalf("wire prompts = %q, want [%q %q]", prompts, wantInitial, nextText)
	}
	if sessionIDs[0] != sessionIDs[1] || sessionIDs[0] != record.ExternalSession.SessionID {
		t.Fatalf("prompt session ids = %q, task session = %q", sessionIDs, record.ExternalSession.SessionID)
	}
	assertExternalACPHistory(t, a, record, wantInitial, nextText)
}

func TestExternalACPSessionPersistenceFailureDoesNotSendPrompt(t *testing.T) {
	t.Parallel()
	a, fake, tracePath := prepareExternalACPTestAgent(t, "registry-error")
	fake.set(externalACPTestRegistryEnv, durableTaskRegistryPath(a.sessionDir))
	handle := createExternalACPTestTask(t, a, "Inspect the callers.")
	first := driveExternalTask(t, a, handle.TaskID)
	if first.State != string(SubAgentStateFailed) || first.ExternalSession == nil {
		t.Fatalf("task with ACP session persistence failure = %+v", first)
	}
	entries := readExternalACPTrace(t, tracePath)
	if sessions := len(externalACPMethodEntries(entries, "session/new")); sessions != 1 {
		t.Fatalf("ACP session/new count = %d, want one initial session", sessions)
	}
	if prompts := len(externalACPMethodEntries(entries, "session/prompt")); prompts != 0 {
		t.Fatalf("ACP prompt count = %d, want no prompt after session persistence failure", prompts)
	}
}

func TestExternalACPResumePreservesOpaqueSessionIDAndDoesNotRepeatInstructions(t *testing.T) {
	t.Parallel()
	a, fake, tracePath := prepareExternalACPTestAgent(t, "resume")
	opaqueID := " \topaque ACP session  "
	fake.set(externalACPTestSessionIDEnv, opaqueID)
	initialText := "Inspect the callers."
	handle := createExternalACPTestTask(t, a, initialText, json.RawMessage(externalACPTestResultSchema))
	first := driveExternalTask(t, a, handle.TaskID)
	if first.ExternalSession == nil || first.ExternalSession.SessionID != opaqueID ||
		!first.ExternalSession.ResumeSupported || !first.ExternalSession.ProcessEnded {
		t.Fatalf("initial ACP binding = %+v, want exact session id %q", first.ExternalSession, opaqueID)
	}
	nextText := "Check the tests."
	if _, err := a.sendMessageToSubAgentNow("", "", handle.TaskID, nextText, string(SubAgentMailboxKindDecisionRequired)); err != nil {
		t.Fatal(err)
	}
	second := driveExternalTask(t, a, handle.TaskID)
	if second.State != string(SubAgentStateCompleted) || second.ExternalSession == nil ||
		second.ExternalSession.SessionID != opaqueID || !second.ExternalSession.ProcessEnded {
		t.Fatalf("resumed ACP binding = %+v, want exact session id %q", second.ExternalSession, opaqueID)
	}

	entries := readExternalACPTrace(t, tracePath)
	newRequests := externalACPMethodEntries(entries, "session/new")
	resumeRequests := externalACPMethodEntries(entries, "session/resume")
	if len(newRequests) != 1 || len(resumeRequests) != 1 {
		t.Fatalf("ACP session lifecycle methods: new=%d resume=%d", len(newRequests), len(resumeRequests))
	}
	var resumeRequest struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(resumeRequests[0].Params, &resumeRequest); err != nil {
		t.Fatal(err)
	}
	if resumeRequest.SessionID != opaqueID {
		t.Fatalf("resume request session id = %q, want exact %q", resumeRequest.SessionID, opaqueID)
	}
	sessionIDs, prompts := externalACPPromptRequests(t, entries)
	wantInitial := "Agent instructions:\nReview the requested changes.\n\nReport concise findings.\n\n" + externalACPTestResultContractBlock() + "\n\n" + initialText
	if len(prompts) != 2 || prompts[0] != wantInitial || prompts[1] != nextText {
		t.Fatalf("wire prompts = %q, want [%q %q]", prompts, wantInitial, nextText)
	}
	if sessionIDs[0] != opaqueID || sessionIDs[1] != opaqueID {
		t.Fatalf("prompt session ids = %q, want exact %q", sessionIDs, opaqueID)
	}
	assertExternalACPHistory(t, a, second, wantInitial, nextText)
}

func TestExternalACPStartupAndPromptErrorsProveProcessCleanup(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		mode       string
		wantMethod string
		wantPrompt int
	}{
		{name: "session creation", mode: "new-error", wantMethod: "session/new"},
		{name: "prompt", mode: "prompt-error", wantMethod: "session/prompt", wantPrompt: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			a, _, tracePath := prepareExternalACPTestAgent(t, test.mode)
			handle := createExternalACPTestTask(t, a, "Inspect the callers.")
			record := driveExternalTask(t, a, handle.TaskID)
			if record.State != string(SubAgentStateFailed) || record.ExternalSession == nil || !record.ExternalSession.ProcessEnded {
				t.Fatalf("failed ACP task = %+v", record)
			}
			entries := readExternalACPTrace(t, tracePath)
			if len(externalACPMethodEntries(entries, test.wantMethod)) != 1 {
				t.Fatalf("ACP method %q was not called exactly once: %+v", test.wantMethod, entries)
			}
			if got := len(externalACPMethodEntries(entries, "session/prompt")); got != test.wantPrompt {
				t.Fatalf("prompt count = %d, want %d", got, test.wantPrompt)
			}
		})
	}
}

func TestExternalACPWirePermissionRequestSettlesToolSuccessfully(t *testing.T) {
	t.Parallel()
	a, _, tracePath := prepareExternalACPTestAgent(t, "wire-tools")
	handle := createExternalACPTestTask(t, a, "Read README.", json.RawMessage(externalACPTestResultSchema))
	record := driveExternalTask(t, a, handle.TaskID)
	if record.State != string(SubAgentStateCompleted) {
		t.Fatalf("ACP task state = %q, want completed", record.State)
	}

	entries := readExternalACPTrace(t, tracePath)
	responses := externalACPMethodEntries(entries, "permission-response")
	if len(responses) != 1 {
		t.Fatalf("permission response count = %d, want 1; trace=%+v", len(responses), entries)
	}
	var response struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(responses[0].Params, &response); err != nil {
		t.Fatal(err)
	}
	if response.Outcome.Outcome != "selected" || response.Outcome.OptionID != "allow-once" {
		t.Fatalf("wire permission response = %+v, want allow-once", response.Outcome)
	}

	history, err := loadTaskHistoryMessages(a.recoveryManager(), record, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range history {
		if msg.Role == message.RoleTool && msg.ToolCallID == "wire-call" {
			if msg.ToolStatus != message.ToolStatusSuccess || msg.Content != "wire tool result" {
				t.Fatalf("durable tool result = %+v, want successful wire tool result", msg)
			}
			return
		}
	}
	t.Fatal("successful ACP wire tool result was not persisted")
}

func TestExternalACPWireUnverifiedExecutionFailsTask(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		mode          string
		wantReason    string
		permissionRPC int
	}{
		{mode: "wire-denied-tool", wantReason: "after Chord denied it", permissionRPC: 1},
	} {
		t.Run(test.mode, func(t *testing.T) {
			t.Parallel()
			a, fake, tracePath := prepareExternalACPTestAgent(t, test.mode)
			if test.permissionRPC != 0 {
				configureExternalTestRuntime(t, a, fake.command, `"*": deny`)
				def := a.agentConfigs["external-worker"]
				def.Backend.Kind = config.BackendKindAntigravity
				fake.clearHostCredentials(def)
			}
			handle := createExternalACPTestTask(t, a, "Read README.")
			record := driveExternalTask(t, a, handle.TaskID)
			if record.State != string(SubAgentStateFailed) || !record.SettlementDurable ||
				!strings.Contains(record.LastSummary, test.wantReason) {
				t.Fatalf("ACP task = %+v, want durable failure containing %q", record, test.wantReason)
			}
			if responses := externalACPMethodEntries(readExternalACPTrace(t, tracePath), "permission-response"); len(responses) != test.permissionRPC {
				t.Fatalf("permission response count = %d, want %d", len(responses), test.permissionRPC)
			}
			history, err := a.recoveryManager().LoadMessages(record.LatestInstanceID)
			if err != nil {
				t.Fatal(err)
			}
			calls, results := 0, 0
			for _, msg := range history {
				for _, call := range msg.ToolCalls {
					if call.ID == "wire-call" {
						calls++
					}
				}
				if msg.Role != message.RoleTool || msg.ToolCallID != "wire-call" {
					continue
				}
				results++
				if msg.ToolStatus != message.ToolStatusError || msg.ToolRecoveryState != message.ToolRecoveryStateOutcomeUnknown ||
					!strings.Contains(msg.Content, "Verify external state before retrying") {
					t.Fatalf("durable tool result = %+v, want unknown outcome", msg)
				}
			}
			if calls != 1 || results != 1 {
				t.Fatalf("transcript has %d calls and %d results; want one of each", calls, results)
			}
			var lastResult ToolResultEvent
			for _, event := range drainAgentEvents(a.outputCh) {
				if result, ok := event.(ToolResultEvent); ok && result.CallID == "wire-call" {
					lastResult = result
				}
			}
			if lastResult.Status != message.ToolStatusError || lastResult.RecoveryState != message.ToolRecoveryStateOutcomeUnknown {
				t.Fatalf("last tool result event = %+v, want unknown outcome", lastResult)
			}
		})
	}
}

func TestExternalACPWireUnmappedToolSettlesFromObservation(t *testing.T) {
	t.Parallel()
	a, _, tracePath := prepareExternalACPTestAgent(t, "wire-unmapped-tool")
	handle := createExternalACPTestTask(t, a, "Read README.")
	record := driveExternalTask(t, a, handle.TaskID)
	if record.State != string(SubAgentStateCompleted) || !record.SettlementDurable {
		t.Fatalf("ACP task = %+v, want durable completion", record)
	}
	if responses := externalACPMethodEntries(readExternalACPTrace(t, tracePath), "permission-response"); len(responses) != 0 {
		t.Fatalf("permission response count = %d, want 0", len(responses))
	}
	history, err := a.recoveryManager().LoadMessages(record.LatestInstanceID)
	if err != nil {
		t.Fatal(err)
	}
	calls, results := 0, 0
	for _, msg := range history {
		for _, call := range msg.ToolCalls {
			if call.ID == "wire-call" {
				calls++
			}
		}
		if msg.Role != message.RoleTool || msg.ToolCallID != "wire-call" {
			continue
		}
		results++
		if msg.ToolStatus != message.ToolStatusError || msg.ToolRecoveryState != message.ToolRecoveryStateOutcomeUnknown ||
			!strings.Contains(msg.Content, `unsupported external ACP tool "unknown_tool"`) {
			t.Fatalf("durable tool result = %+v, want unknown outcome with mapping reason", msg)
		}
	}
	if calls != 1 || results != 1 {
		t.Fatalf("transcript has %d calls and %d results; want one of each", calls, results)
	}
	var lastResult ToolResultEvent
	for _, event := range drainAgentEvents(a.outputCh) {
		if result, ok := event.(ToolResultEvent); ok && result.CallID == "wire-call" {
			lastResult = result
		}
	}
	if lastResult.Status != message.ToolStatusError || lastResult.RecoveryState != message.ToolRecoveryStateOutcomeUnknown {
		t.Fatalf("last tool result event = %+v, want unknown outcome", lastResult)
	}
}

func TestExternalACPStartErrorRetainsProcessCleanupProof(t *testing.T) {
	for _, test := range []struct {
		name        string
		err         error
		wantProcess bool
	}{
		{name: "before spawn", err: errors.New("fake argument error"), wantProcess: true},
		{name: "cleanup proven", err: fmt.Errorf("fake bind error: %w", &externalsupervisor.StartError{
			Err: errors.New("fake bind error"), CleanupProven: true,
		}), wantProcess: true},
		{name: "cleanup unknown", err: fmt.Errorf("fake bind error: %w", &externalsupervisor.StartError{
			Err: errors.New("fake bind error"), CleanupProven: false,
		}), wantProcess: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, _, _ := prepareExternalACPTestAgent(t, "resume")
			previousStart := startExternalACPSession
			startExternalACPSession = func(externalacp.Config) (*externalacp.Session, error) {
				return nil, test.err
			}
			defer func() { startExternalACPSession = previousStart }()

			handle := createExternalACPTestTask(t, a, "Inspect the callers.")
			record := driveExternalTask(t, a, handle.TaskID)
			if record.State != string(SubAgentStateFailed) || record.ExternalSession == nil {
				t.Fatalf("failed ACP task = %+v", record)
			}
			if record.ExternalSession.ProcessEnded != test.wantProcess {
				t.Fatalf("ProcessEnded = %v, want %v", record.ExternalSession.ProcessEnded, test.wantProcess)
			}
		})
	}
}

func TestExternalACPResumeFailureDoesNotCreateAnotherSessionOrPrompt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		mode       string
		wantResume int
	}{
		{name: "resume capability removed", mode: "resume-missing"},
		{name: "resume rejected", mode: "resume-error", wantResume: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			a, fake, tracePath := prepareExternalACPTestAgent(t, "resume")
			handle := createExternalACPTestTask(t, a, "Inspect the callers.")
			first := driveExternalTask(t, a, handle.TaskID)
			if first.State != string(SubAgentStateCompleted) || first.ExternalSession == nil ||
				!first.ExternalSession.ResumeSupported || !first.ExternalSession.ProcessEnded {
				t.Fatalf("initial ACP task = %+v", first)
			}
			fake.set(externalACPTestModeEnv, test.mode)
			if _, err := a.sendMessageToSubAgentNow("", "", handle.TaskID, "Check the tests.", string(SubAgentMailboxKindDecisionRequired)); err != nil {
				t.Fatal(err)
			}
			second := driveExternalTask(t, a, handle.TaskID)
			if second.State != string(SubAgentStateFailed) || second.ExternalSession == nil || !second.ExternalSession.ProcessEnded {
				t.Fatalf("failed resume task = %+v", second)
			}
			entries := readExternalACPTrace(t, tracePath)
			if len(externalACPMethodEntries(entries, "session/new")) != 1 ||
				len(externalACPMethodEntries(entries, "session/resume")) != test.wantResume ||
				len(externalACPMethodEntries(entries, "session/prompt")) != 1 {
				t.Fatalf("failed resume replayed or created a session: %+v", entries)
			}
		})
	}
}
