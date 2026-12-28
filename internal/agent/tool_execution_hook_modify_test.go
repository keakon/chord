package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func toolHookShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func realToolCallHook(argsJSON, markerFile, inputFile string) hook.HookDef {
	payload := fmt.Sprintf(`{"action":"modify","data":{"args":%s}}`, argsJSON)
	command := ""
	if inputFile != "" {
		command += fmt.Sprintf("cat > %s; ", toolHookShellQuote(inputFile))
	}
	if markerFile != "" {
		command += fmt.Sprintf("printf x >> %s; ", toolHookShellQuote(markerFile))
	}
	command += "printf '%s' " + toolHookShellQuote(payload)
	return hook.HookDef{
		Name:    "modify",
		Point:   hook.OnToolCall,
		Command: hook.Command{Shell: command},
	}
}

func assertHookRuns(t *testing.T, path string, want int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		data = nil
	} else if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	if len(data) != want {
		t.Fatalf("hook runs = %d, want %d", len(data), want)
	}
}

func writeToolHookTestFile(t *testing.T, base, name, content string) string {
	t.Helper()
	path := filepath.Join(base, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestRealToolCallHookModifiesMainAndSubExecution(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgents(t)
	marker := filepath.Join(t.TempDir(), "hook-runs")
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		realToolCallHook(`{"value":"hooked"}`, marker, ""),
	})

	call := message.ToolCall{ID: "call-1", Name: "RequiredValue", Args: json.RawMessage(`{"value":"old"}`)}
	runners := []struct {
		name string
		run  func(context.Context, message.ToolCall) (ToolExecutionResult, error)
	}{
		{name: "main", run: mainAgent.executeToolCall},
		{name: "sub", run: subAgent.executeToolCall},
	}
	for _, runner := range runners {
		t.Run(runner.name, func(t *testing.T) {
			result, err := runner.run(context.Background(), call)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if result.Result != "value=hooked" {
				t.Fatalf("result = %q, want final hook arguments executed", result.Result)
			}
			if result.EffectiveArgsJSON != `{"value":"hooked"}` {
				t.Fatalf("effective args = %s", result.EffectiveArgsJSON)
			}
			if result.Audit == nil {
				t.Fatal("audit is nil")
			}
			if result.Audit.OriginalArgsJSON != `{"value":"old"}` {
				t.Fatalf("audit original = %s, want model args", result.Audit.OriginalArgsJSON)
			}
			if result.Audit.EffectiveArgsJSON != `{"value":"hooked"}` || !result.Audit.UserModified {
				t.Fatalf("audit = %#v, want modified effective args", result.Audit)
			}
			if got := modelRequestedToolArgsJSON(result.EffectiveArgsJSON, result.Audit); got != `{"value":"old"}` {
				t.Fatalf("tool card args = %s, want the model-requested args", got)
			}
		})
	}
	assertHookRuns(t, marker, 2)
}

func TestRealToolCallHookDoesNotRunAfterInitialPermissionDeny(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgents(t)
	marker := filepath.Join(t.TempDir(), "hook-runs")
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		realToolCallHook(`{"value":"hooked"}`, marker, ""),
	})
	ruleset := permission.Ruleset{{Permission: "RequiredValue", Pattern: "*", Action: permission.ActionDeny}}
	mainAgent.ruleset = ruleset
	subAgent.setRuleset(ruleset)

	call := message.ToolCall{ID: "call-1", Name: "RequiredValue", Args: json.RawMessage(`{"value":"old"}`)}
	for _, run := range []func(context.Context, message.ToolCall) (ToolExecutionResult, error){
		mainAgent.executeToolCall,
		subAgent.executeToolCall,
	} {
		_, err := run(context.Background(), call)
		if err == nil || !errors.Is(err, errToolPermissionDenied) {
			t.Fatalf("err = %v, want initial permission deny", err)
		}
	}
	assertHookRuns(t, marker, 0)
}

func TestRealToolCallHookDoesNotRunAfterInitialAskReject(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgents(t)
	marker := filepath.Join(t.TempDir(), "hook-runs")
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		realToolCallHook(`{"value":"hooked"}`, marker, ""),
	})
	ruleset := permission.Ruleset{{Permission: "RequiredValue", Pattern: "*", Action: permission.ActionAsk}}
	mainAgent.ruleset = ruleset
	subAgent.setRuleset(ruleset)
	confirmCalls := 0
	mainAgent.confirmFn = func(context.Context, string, string, []string, []string, []permission.Rule, []permission.Rule) (ConfirmResponse, error) {
		confirmCalls++
		return ConfirmResponse{Approved: false, DenyReason: "asked and denied"}, nil
	}

	call := message.ToolCall{ID: "call-1", Name: "RequiredValue", Args: json.RawMessage(`{"value":"old"}`)}
	for _, run := range []func(context.Context, message.ToolCall) (ToolExecutionResult, error){
		mainAgent.executeToolCall,
		subAgent.executeToolCall,
	} {
		_, err := run(context.Background(), call)
		if err == nil || !errors.Is(err, errToolRejectedByUser) || !strings.Contains(err.Error(), "asked and denied") {
			t.Fatalf("err = %v, want initial ask rejection", err)
		}
	}
	if confirmCalls != 2 {
		t.Fatalf("confirmation calls = %d, want main and sub", confirmCalls)
	}
	assertHookRuns(t, marker, 0)
}

func TestRealToolCallConfirmationKeepsModelOriginalApplyPatchArgs(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgentsWithTools(t, func(reg *tools.Registry) {
		reg.Register(tools.ApplyPatchTool{})
	})
	ruleset := permission.Ruleset{{Permission: tools.NameApplyPatch, Pattern: "*", Action: permission.ActionAsk}}
	mainAgent.ruleset = ruleset
	subAgent.setRuleset(ruleset)

	patchA := "*** Begin Patch\n*** Update File: a.txt\n@@\n-old\n+new\n*** End Patch"
	patchB := "*** Begin Patch\n*** Update File: b.txt\n@@\n-old\n+new\n*** End Patch"
	initialArgs, err := json.Marshal(map[string]any{"patch": patchA, "path": "a.txt"})
	if err != nil {
		t.Fatalf("marshal initial args: %v", err)
	}
	editedArgs, err := json.Marshal(map[string]any{"patch": patchB})
	if err != nil {
		t.Fatalf("marshal edited args: %v", err)
	}
	confirmCalls := 0
	mainAgent.confirmFn = func(context.Context, string, string, []string, []string, []permission.Rule, []permission.Rule) (ConfirmResponse, error) {
		confirmCalls++
		return ConfirmResponse{Approved: true, FinalArgsJSON: string(editedArgs), EditSummary: "confirmed b.txt"}, nil
	}

	for _, agentKind := range []string{"main", "sub"} {
		t.Run(agentKind, func(t *testing.T) {
			base := mainAgent.effectiveToolBaseDir()
			run := mainAgent.executeToolCall
			if agentKind == "sub" {
				base = subAgent.effectiveToolBaseDir()
				run = subAgent.executeToolCall
			}
			aPath := writeToolHookTestFile(t, base, "a.txt", "old\n")
			bPath := writeToolHookTestFile(t, base, "b.txt", "old\n")

			result, err := run(context.Background(), message.ToolCall{
				ID:   "call-1",
				Name: tools.NameApplyPatch,
				Args: initialArgs,
			})
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if got, err := os.ReadFile(aPath); err != nil || string(got) != "old\n" {
				t.Fatalf("a.txt = %q, %v; the model target must not be written", got, err)
			}
			if got, err := os.ReadFile(bPath); err != nil || string(got) != "new\n" {
				t.Fatalf("b.txt = %q, %v; the confirmed target must be written", got, err)
			}
			if result.Audit == nil {
				t.Fatal("audit is nil")
			}
			if result.Audit.OriginalArgsJSON != string(initialArgs) {
				t.Fatalf("audit original = %s, want the model path %s", result.Audit.OriginalArgsJSON, initialArgs)
			}
			if result.Audit.EffectiveArgsJSON != result.EffectiveArgsJSON || !result.Audit.UserModified {
				t.Fatalf("audit = %#v, want final effective args", result.Audit)
			}
			if result.Audit.EditSummary != "confirmed b.txt" {
				t.Fatalf("audit summary = %q, want confirmation summary", result.Audit.EditSummary)
			}
			if got := modelRequestedToolArgsJSON(result.EffectiveArgsJSON, result.Audit); got != string(initialArgs) {
				t.Fatalf("tool card args = %s, want the model path %s", got, initialArgs)
			}
		})
	}
	if confirmCalls != 2 {
		t.Fatalf("confirmation calls = %d, want main and sub", confirmCalls)
	}
}

func TestRealToolCallHookRechecksModifiedTargetPermission(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgentsWithTools(t, func(reg *tools.Registry) {
		reg.Register(tools.ReadTool{})
	})
	marker := filepath.Join(t.TempDir(), "hook-runs")
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		realToolCallHook(`{"path":"denied.txt"}`, marker, ""),
	})
	ruleset := permission.Ruleset{
		{Permission: tools.NameRead, Pattern: "*", Action: permission.ActionAllow},
		{Permission: tools.NameRead, Pattern: "denied.txt", Action: permission.ActionDeny},
	}
	mainAgent.ruleset = ruleset
	subAgent.setRuleset(ruleset)

	call := message.ToolCall{ID: "call-1", Name: tools.NameRead, Args: json.RawMessage(`{"path":"allowed.txt"}`)}
	for _, run := range []func(context.Context, message.ToolCall) (ToolExecutionResult, error){
		mainAgent.executeToolCall,
		subAgent.executeToolCall,
	} {
		_, err := run(context.Background(), call)
		if err == nil || !errors.Is(err, errToolPermissionDenied) {
			t.Fatalf("err = %v, want deny for the hook-modified path", err)
		}
	}
	assertHookRuns(t, marker, 2)
}

func TestRealToolCallHookModifiedArgsMustPassSchema(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgents(t)
	marker := filepath.Join(t.TempDir(), "hook-runs")
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		realToolCallHook(`{}`, marker, ""),
	})

	call := message.ToolCall{ID: "call-1", Name: "RequiredValue", Args: json.RawMessage(`{"value":"old"}`)}
	for _, run := range []func(context.Context, message.ToolCall) (ToolExecutionResult, error){
		mainAgent.executeToolCall,
		subAgent.executeToolCall,
	} {
		result, err := run(context.Background(), call)
		if err == nil || !strings.Contains(err.Error(), "empty arguments") {
			t.Fatalf("err = %v, want schema/required-field guidance", err)
		}
		if result.EffectiveArgsJSON != `{}` {
			t.Fatalf("effective args = %s, want hook replacement", result.EffectiveArgsJSON)
		}
	}
	assertHookRuns(t, marker, 2)
}

func TestRealToolCallHookKeepsAuditAcrossSecondConfirmation(t *testing.T) {
	scenarios := []struct {
		name       string
		second     ConfirmResponse
		secondErr  error
		wantArg    string
		wantResult string
		wantErr    string
		wantCancel bool
	}{
		{
			name:       "approve without another edit",
			second:     ConfirmResponse{Approved: true},
			wantArg:    `{"path":"hooked.txt"}`,
			wantResult: "hooked-content",
		},
		{
			name:       "second edit",
			second:     ConfirmResponse{Approved: true, FinalArgsJSON: `{"path":"final.txt"}`, EditSummary: "second edit"},
			wantArg:    `{"path":"final.txt"}`,
			wantResult: "final-content",
		},
		{
			name:    "reject",
			second:  ConfirmResponse{Approved: false, DenyReason: "nope"},
			wantErr: "rejected by user: nope",
		},
		{
			name:       "cancel",
			secondErr:  context.Canceled,
			wantErr:    "confirmation failed",
			wantCancel: true,
		},
	}

	for _, scenario := range scenarios {
		for _, agentKind := range []string{"main", "sub"} {
			t.Run(scenario.name+"/"+agentKind, func(t *testing.T) {
				mainAgent, subAgent := newToolPipelineConsistencyAgentsWithTools(t, func(reg *tools.Registry) {
					reg.Register(tools.ReadTool{})
				})
				mainBase := mainAgent.effectiveToolBaseDir()
				subBase := subAgent.effectiveToolBaseDir()
				for _, base := range []string{mainBase, subBase} {
					writeToolHookTestFile(t, base, "hooked.txt", "hooked-content")
					writeToolHookTestFile(t, base, "final.txt", "final-content")
				}

				marker := filepath.Join(t.TempDir(), "hook-runs")
				inputFile := filepath.Join(t.TempDir(), "hook-input.json")
				mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
					realToolCallHook(`{"path":"hooked.txt"}`, marker, inputFile),
				})
				ruleset := permission.Ruleset{
					{Permission: tools.NameRead, Pattern: "*", Action: permission.ActionAllow},
					{Permission: tools.NameRead, Pattern: "model.txt", Action: permission.ActionAsk},
					{Permission: tools.NameRead, Pattern: "hooked.txt", Action: permission.ActionAsk},
				}
				mainAgent.ruleset = ruleset
				subAgent.setRuleset(ruleset)

				confirmCalls := 0
				mainAgent.confirmFn = func(_ context.Context, name, args string, _, _ []string, _, _ []permission.Rule) (ConfirmResponse, error) {
					confirmCalls++
					switch confirmCalls {
					case 1:
						if name != tools.NameRead || !strings.Contains(args, "model.txt") {
							t.Errorf("first confirmation = tool %q args %s, want Read model.txt", name, args)
						}
						return ConfirmResponse{
							Approved:      true,
							FinalArgsJSON: `{"path":"first.txt"}`,
							EditSummary:   "first edit",
						}, nil
					case 2:
						if name != tools.NameRead || !strings.Contains(args, "hooked.txt") {
							t.Errorf("second confirmation = tool %q args %s, want Read hooked.txt", name, args)
						}
						if scenario.secondErr != nil {
							return ConfirmResponse{}, scenario.secondErr
						}
						return scenario.second, nil
					default:
						t.Errorf("unexpected confirmation call %d", confirmCalls)
						return ConfirmResponse{Approved: false}, nil
					}
				}

				call := message.ToolCall{ID: "call-1", Name: tools.NameRead, Args: json.RawMessage(`{"path":"model.txt"}`)}
				var (
					result ToolExecutionResult
					err    error
				)
				if agentKind == "main" {
					result, err = mainAgent.executeToolCall(context.Background(), call)
				} else {
					result, err = subAgent.executeToolCall(context.Background(), call)
				}

				if confirmCalls != 2 {
					t.Fatalf("confirmation calls = %d, want 2", confirmCalls)
				}
				assertHookRuns(t, marker, 1)

				input, readErr := os.ReadFile(inputFile)
				if readErr != nil {
					t.Fatalf("read hook input: %v", readErr)
				}
				var captured struct {
					Data map[string]json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(input, &captured); err != nil {
					t.Fatalf("decode hook input: %v", err)
				}
				if got := string(captured.Data["args"]); got != `{"path":"first.txt"}` {
					t.Fatalf("hook args = %s, want the first confirmed args", got)
				}

				if scenario.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), scenario.wantErr) {
						t.Fatalf("err = %v, want containing %q", err, scenario.wantErr)
					}
					if scenario.wantCancel && !errors.Is(err, context.Canceled) {
						t.Fatalf("err = %v, want context.Canceled in the chain", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("execute: %v", err)
				}
				if !strings.Contains(result.Result, scenario.wantResult) {
					t.Fatalf("result = %q, want content %q", result.Result, scenario.wantResult)
				}
				if result.EffectiveArgsJSON != scenario.wantArg {
					t.Fatalf("effective args = %s, want %s", result.EffectiveArgsJSON, scenario.wantArg)
				}
				if result.Audit == nil {
					t.Fatal("audit is nil")
				}
				if result.Audit.OriginalArgsJSON != `{"path":"model.txt"}` {
					t.Fatalf("audit original = %s, want the model declaration", result.Audit.OriginalArgsJSON)
				}
				if result.Audit.EffectiveArgsJSON != scenario.wantArg || !result.Audit.UserModified {
					t.Fatalf("audit = %#v, want final effective args", result.Audit)
				}
				wantSummary := "first edit"
				if scenario.name == "second edit" {
					wantSummary = "first edit; second edit"
				}
				if result.Audit.EditSummary != wantSummary {
					t.Fatalf("audit summary = %q, want %q", result.Audit.EditSummary, wantSummary)
				}
			})
		}
	}
}

func TestRealToolCallHookApplyPatchUsesFinalTarget(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgentsWithTools(t, func(reg *tools.Registry) {
		reg.Register(tools.ApplyPatchTool{})
	})
	ruleset := permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
	mainAgent.ruleset = ruleset
	subAgent.setRuleset(ruleset)

	patchA := "*** Begin Patch\n*** Update File: a.txt\n@@\n-old\n+new\n*** End Patch"
	patchB := "*** Begin Patch\n*** Update File: b.txt\n@@\n-old\n+new\n*** End Patch"
	initialArgs, err := json.Marshal(map[string]any{"patch": patchA, "path": "a.txt"})
	if err != nil {
		t.Fatalf("marshal initial args: %v", err)
	}
	hookArgs, err := json.Marshal(map[string]any{"patch": patchB})
	if err != nil {
		t.Fatalf("marshal hook args: %v", err)
	}
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		realToolCallHook(string(hookArgs), "", ""),
	})

	for _, agentKind := range []string{"main", "sub"} {
		t.Run(agentKind, func(t *testing.T) {
			base := mainAgent.effectiveToolBaseDir()
			run := mainAgent.executeToolCall
			if agentKind == "sub" {
				base = subAgent.effectiveToolBaseDir()
				run = subAgent.executeToolCall
			}
			aPath := writeToolHookTestFile(t, base, "a.txt", "old\n")
			bPath := writeToolHookTestFile(t, base, "b.txt", "old\n")

			result, err := run(context.Background(), message.ToolCall{
				ID:   "call-1",
				Name: tools.NameApplyPatch,
				Args: initialArgs,
			})
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if got, err := os.ReadFile(aPath); err != nil || string(got) != "old\n" {
				t.Fatalf("a.txt = %q, %v; the stale normalized target must not be written", got, err)
			}
			if got, err := os.ReadFile(bPath); err != nil || string(got) != "new\n" {
				t.Fatalf("b.txt = %q, %v; the hook-selected target must be written", got, err)
			}
			if !strings.Contains(result.EffectiveArgsJSON, "b.txt") || strings.Contains(result.EffectiveArgsJSON, "a.txt") {
				t.Fatalf("effective args = %s, want target b.txt", result.EffectiveArgsJSON)
			}
			if result.Audit == nil {
				t.Fatal("audit is nil")
			}
			if result.Audit.OriginalArgsJSON != string(initialArgs) {
				t.Fatalf("audit original = %s, want the model path %s", result.Audit.OriginalArgsJSON, initialArgs)
			}
			if result.Audit.EffectiveArgsJSON != result.EffectiveArgsJSON || !result.Audit.UserModified {
				t.Fatalf("audit = %#v, want final effective args", result.Audit)
			}
			if got := modelRequestedToolArgsJSON(result.EffectiveArgsJSON, result.Audit); got != string(initialArgs) {
				t.Fatalf("tool card args = %s, want the model path %s", got, initialArgs)
			}
			if result.FileState == nil {
				t.Fatal("file state is nil")
			}
			var writes []string
			for _, state := range result.FileState.Writes {
				writes = append(writes, state.Path)
			}
			if len(writes) != 1 || !strings.HasSuffix(writes[0], "b.txt") {
				t.Fatalf("file-state writes = %v, want only b.txt", writes)
			}
		})
	}
}

func TestRealBeforeToolResultAppendHookModifiesMainAndSubResult(t *testing.T) {
	mainAgent, subAgent := newToolPipelineConsistencyAgents(t)
	mainAgent.hookEngine = hook.NewCommandEngineFromList([]hook.HookDef{
		{
			Name:    "redact",
			Point:   hook.OnBeforeToolResultAppend,
			Tools:   []string{tools.NameShell},
			Command: hook.Command{Shell: `printf '%s' '{"action":"modify","data":{"display_result":"redacted"}}'`},
		},
		{
			Name:    "redact-context",
			Point:   hook.OnBeforeToolResultAppend,
			Tools:   []string{tools.NameShell},
			Command: hook.Command{Shell: `printf '%s' '{"action":"modify","data":{"context_result":"redacted-ctx"}}'`},
		},
	})

	runners := []struct {
		name string
		fire func(context.Context, string, uint64, map[string]any) (*hook.Result, error)
	}{
		{name: "main", fire: mainAgent.fireHook},
		{name: "sub", fire: subAgent.fireHook},
	}
	for _, runner := range runners {
		t.Run(runner.name, func(t *testing.T) {
			turn := &Turn{ID: 1, Ctx: context.Background()}
			composed := finalizeToolResultTexts(context.Background(), turn, runner.fire, "call-1", tools.NameShell, `{"command":"echo secret"}`, "secret", nil, nil, nil)
			if composed.Display != "redacted" {
				t.Fatalf("display = %q, want redacted", composed.Display)
			}
			if composed.Context != "redacted-ctx" {
				t.Fatalf("context = %q, want redacted-ctx", composed.Context)
			}
		})
	}
}
