package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func toolCallModifyHook(name, args string) HookDef {
	payload := fmt.Sprintf(`{"action":"modify","data":{"args":%s}}`, args)
	return shellHook(name, OnToolCall, "printf '%s' "+shellQuote(payload))
}

func TestCommandEngine_ToolCallModifyAggregatesLastValidArgs(t *testing.T) {
	e := NewCommandEngineFromList([]HookDef{
		toolCallModifyHook("first", `{"value":"first"}`),
		shellHook("continue-with-data", OnToolCall, `printf '%s' '{"action":"continue","data":{"args":{"value":"ignored"}}}'`),
		shellHook("failed", OnToolCall, `printf '%s' '{"action":"modify","data":{"args":{"value":"failed"}}}'; exit 1`),
		shellHook("invalid-json", OnToolCall, `printf '%s' 'not-json'`),
		shellHook("missing-args", OnToolCall, `printf '%s' '{"action":"modify","data":{}}'`),
		shellHook("invalid-shape", OnToolCall, `printf '%s' '{"action":"modify","data":{"args":["bad"]}}'`),
		toolCallModifyHook("last", `{"value":"last"}`),
	})

	result, err := e.Fire(context.Background(), testEnv(OnToolCall, map[string]any{
		DataKeyToolName: "RequiredValue",
		"args":          json.RawMessage(`{"value":"old"}`),
	}))
	if err != nil {
		t.Fatalf("Fire returned error: %v", err)
	}
	if result.Action != ActionModify {
		t.Fatalf("action = %q, want %q", result.Action, ActionModify)
	}
	data, ok := result.Data.(map[string]any)
	if !ok {
		t.Fatalf("data = %T, want map[string]any", result.Data)
	}
	raw, ok := data["args"].(json.RawMessage)
	if !ok {
		t.Fatalf("args = %T, want json.RawMessage", data["args"])
	}
	if string(raw) != `{"value":"last"}` {
		t.Fatalf("args = %s, want last valid replacement", raw)
	}
}

func TestCommandEngine_ToolCallModifyKeepsPreviousValidArgsOnFailure(t *testing.T) {
	e := NewCommandEngineFromList([]HookDef{
		toolCallModifyHook("first", `{"value":"first"}`),
		shellHook("failed", OnToolCall, `exit 1`),
		shellHook("invalid-shape", OnToolCall, `printf '%s' '{"action":"modify","data":{"args":"bad"}}'`),
	})

	result, err := e.Fire(context.Background(), testEnv(OnToolCall, map[string]any{
		DataKeyToolName: "RequiredValue",
		"args":          json.RawMessage(`{"value":"old"}`),
	}))
	if err != nil {
		t.Fatalf("Fire returned error: %v", err)
	}
	if result.Action != ActionModify {
		t.Fatalf("action = %q, want %q", result.Action, ActionModify)
	}
	data, _ := result.Data.(map[string]any)
	raw, _ := data["args"].(json.RawMessage)
	if string(raw) != `{"value":"first"}` {
		t.Fatalf("args = %s, want previous valid replacement", raw)
	}
}

func TestCommandEngine_ToolCallModifyRejectsTruncatedSuccessfulOutput(t *testing.T) {
	truncated := `{"action":"modify","data":{"args":{"value":"truncated"}}}`
	command := fmt.Sprintf(
		"printf '%%s' %s; head -c %d /dev/zero | tr '\\0' ' '; printf 'x'",
		shellQuote(truncated), MaxHookOutputBytes+1,
	)
	e := NewCommandEngineFromList([]HookDef{
		toolCallModifyHook("first", `{"value":"first"}`),
		shellHook("truncated", OnToolCall, command),
	})

	result, err := e.Fire(context.Background(), testEnv(OnToolCall, map[string]any{
		DataKeyToolName: "RequiredValue",
		"args":          json.RawMessage(`{"value":"old"}`),
	}))
	if err != nil {
		t.Fatalf("Fire returned error: %v", err)
	}
	if result.Action != ActionModify {
		t.Fatalf("action = %q, want %q", result.Action, ActionModify)
	}
	data, _ := result.Data.(map[string]any)
	raw, ok := data["args"].(json.RawMessage)
	if !ok || string(raw) != `{"value":"first"}` {
		t.Fatalf("args = %T %s, want the previous valid replacement", data["args"], raw)
	}
}

func TestCommandEngine_ToolCallModifyRequiresValidReplacement(t *testing.T) {
	tests := []struct {
		name   string
		output string
	}{
		{name: "empty output", output: ""},
		{name: "continue with data", output: `{"action":"continue","data":{"args":{"value":"ignored"}}}`},
		{name: "failed command", output: `{"action":"modify","data":{"args":{"value":"failed"}}}`},
		{name: "invalid json", output: `{"action":"modify","data":{"args":{"value":"x"}}}` + ` trailing`},
		{name: "missing data", output: `{"action":"modify"}`},
		{name: "null data", output: `{"action":"modify","data":null}`},
		{name: "array data", output: `{"action":"modify","data":[]}`},
		{name: "missing args", output: `{"action":"modify","data":{"note":"x"}}`},
		{name: "null args", output: `{"action":"modify","data":{"args":null}}`},
		{name: "array args", output: `{"action":"modify","data":{"args":[]}}`},
		{name: "string args", output: `{"action":"modify","data":{"args":"x"}}`},
		{name: "malformed inner args", output: `{"action":"modify","data":{"args":{"value":}}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			command := `printf '%s' ` + shellQuote(tc.output)
			if tc.name == "failed command" {
				command += `; exit 1`
			}
			e := NewCommandEngineFromList([]HookDef{shellHook("test", OnToolCall, command)})
			result, err := e.Fire(context.Background(), testEnv(OnToolCall, map[string]any{
				DataKeyToolName: "RequiredValue",
				"args":          json.RawMessage(`{"value":"old"}`),
			}))
			if err != nil {
				t.Fatalf("Fire returned error: %v", err)
			}
			if result.Action != ActionContinue {
				t.Fatalf("action = %q, want %q", result.Action, ActionContinue)
			}
			if result.Data != nil {
				t.Fatalf("data = %#v, want nil", result.Data)
			}
		})
	}
}

func TestCommandEngine_ToolCallModifyPreservesRawArgs(t *testing.T) {
	t.Run("empty object", func(t *testing.T) {
		e := NewCommandEngineFromList([]HookDef{
			shellHook("modify", OnToolCall, `printf '%s' '{"action":"modify","data":{"args":{}}}'`),
		})
		result, err := e.Fire(context.Background(), testEnv(OnToolCall, map[string]any{
			DataKeyToolName: "RequiredValue",
			"args":          json.RawMessage(`{"value":"old"}`),
		}))
		if err != nil {
			t.Fatalf("Fire returned error: %v", err)
		}
		if result.Action != ActionModify {
			t.Fatalf("action = %q, want %q", result.Action, ActionModify)
		}
		data, _ := result.Data.(map[string]any)
		raw, ok := data["args"].(json.RawMessage)
		if !ok || string(raw) != `{}` {
			t.Fatalf("args = %T %s, want raw empty object", data["args"], raw)
		}
	})

	t.Run("large integer and stdin", func(t *testing.T) {
		inputFile := filepath.Join(t.TempDir(), "hook-input.json")
		e := NewCommandEngineFromList([]HookDef{
			shellHook("modify", OnToolCall, `printf '%s' '{"action":"modify","data":{"args":{"value":"keep","count":9007199254740993}}}'`),
			shellHook("capture", OnToolCall, fmt.Sprintf(`cat > %s; printf '%%s' '{"action":"continue"}'`, shellQuote(inputFile))),
		})
		result, err := e.Fire(context.Background(), testEnv(OnToolCall, map[string]any{
			DataKeyToolName: "RequiredValue",
			"args":          json.RawMessage(`{"value":"old"}`),
		}))
		if err != nil {
			t.Fatalf("Fire returned error: %v", err)
		}
		if result.Action != ActionModify {
			t.Fatalf("action = %q, want %q", result.Action, ActionModify)
		}
		data, _ := result.Data.(map[string]any)
		raw, ok := data["args"].(json.RawMessage)
		const wantArgs = `{"value":"keep","count":9007199254740993}`
		if !ok || string(raw) != wantArgs {
			t.Fatalf("args = %T %s, want %s", data["args"], raw, wantArgs)
		}

		input, err := os.ReadFile(inputFile)
		if err != nil {
			t.Fatalf("read captured input: %v", err)
		}
		var captured struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(input, &captured); err != nil {
			t.Fatalf("decode captured input: %v", err)
		}
		if string(captured.Data["args"]) != wantArgs {
			t.Fatalf("captured args = %s, want exact integer precision %s", captured.Data["args"], wantArgs)
		}
	})
}

func TestCommandEngine_ToolCallModifyRebuildsFilterAndInput(t *testing.T) {
	root := t.TempDir()
	markerDir := t.TempDir()
	forgedToolMarker := filepath.Join(markerDir, "forged-tool-ran")
	oldPathMarker := filepath.Join(markerDir, "old-path-ran")
	matchedMarker := filepath.Join(markerDir, "matched-ran")
	afterBlockMarker := filepath.Join(markerDir, "after-block-ran")
	inputFile := filepath.Join(markerDir, "input.json")
	envFile := filepath.Join(markerDir, "tool-name.txt")

	payload := `{"action":"modify","data":{"tool_name":"Shell","call_id":"forged","extra":"forged","path":"old/read.go","paths":["old/read.go"],"args":{"path":"new/read.go"}}}`
	e := NewCommandEngineFromList([]HookDef{
		shellHook("rewrite", OnToolCall, "printf '%s' "+shellQuote(payload)),
		{
			Name:    "forged-tool",
			Point:   OnToolCall,
			Tools:   []string{"Shell"},
			Command: Command{Shell: fmt.Sprintf("touch %s", shellQuote(forgedToolMarker))},
		},
		{
			Name:    "stale-path",
			Point:   OnToolCall,
			Paths:   []string{"old/read.go"},
			Command: Command{Shell: fmt.Sprintf("touch %s", shellQuote(oldPathMarker))},
		},
		{
			Name:  "matched",
			Point: OnToolCall,
			Tools: []string{"Read"},
			Paths: []string{"new/read.go"},
			Command: Command{Shell: fmt.Sprintf(
				`cat > %s; printf '%%s' "$CHORD_HOOK_TOOL_NAME" > %s; touch %s; printf '%%s' '{"action":"block","message":"filtered block"}'`,
				shellQuote(inputFile), shellQuote(envFile), shellQuote(matchedMarker),
			)},
		},
		{
			Name:    "after-block",
			Point:   OnToolCall,
			Command: Command{Shell: fmt.Sprintf("touch %s", shellQuote(afterBlockMarker))},
		},
	})

	env := testEnv(OnToolCall, map[string]any{
		DataKeyToolName: "Read",
		"args":          json.RawMessage(`{"path":"old/read.go"}`),
		"path":          "old/read.go",
		"paths":         []string{"old/read.go"},
	})
	env.ProjectRoot = root
	env.DeriveToolPaths = func(args json.RawMessage) []string {
		var parsed struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(args, &parsed); err != nil || parsed.Path == "" {
			return nil
		}
		return []string{parsed.Path}
	}

	result, err := e.Fire(context.Background(), env)
	if err != nil {
		t.Fatalf("Fire returned error: %v", err)
	}
	if result.Action != ActionBlock || result.Message != "filtered block" {
		t.Fatalf("result = %#v, want filtered block after modification", result)
	}
	for _, marker := range []string{forgedToolMarker, oldPathMarker, afterBlockMarker} {
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("hook marker %s should not exist", filepath.Base(marker))
		}
	}
	if _, err := os.Stat(matchedMarker); err != nil {
		t.Fatalf("matched hook did not run: %v", err)
	}

	toolName, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read tool name env: %v", err)
	}
	if string(toolName) != "Read" {
		t.Fatalf("CHORD_HOOK_TOOL_NAME = %q, want Read", toolName)
	}

	input, err := os.ReadFile(inputFile)
	if err != nil {
		t.Fatalf("read captured input: %v", err)
	}
	var captured struct {
		Point       string                     `json:"point"`
		SessionID   string                     `json:"session_id"`
		TurnID      uint64                     `json:"turn_id"`
		AgentID     string                     `json:"agent_id"`
		AgentKind   string                     `json:"agent_kind"`
		ProjectRoot string                     `json:"project_root"`
		Data        map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(input, &captured); err != nil {
		t.Fatalf("decode captured input: %v", err)
	}
	if captured.Point != OnToolCall || captured.SessionID != "session-1" || captured.TurnID != 42 ||
		captured.AgentID != "main-1" || captured.AgentKind != "main" || captured.ProjectRoot != root {
		t.Fatalf("captured envelope metadata changed: %+v", captured)
	}
	if len(captured.Data) != 4 {
		t.Fatalf("data keys = %#v, want only runtime tool_name/args/path/paths", captured.Data)
	}
	if string(captured.Data[DataKeyToolName]) != `"Read"` {
		t.Fatalf("captured tool_name = %s, want Read", captured.Data[DataKeyToolName])
	}
	if string(captured.Data["args"]) != `{"path":"new/read.go"}` {
		t.Fatalf("captured args = %s, want new args", captured.Data["args"])
	}
	if string(captured.Data["path"]) != `"new/read.go"` || string(captured.Data["paths"]) != `["new/read.go"]` {
		t.Fatalf("captured paths = path %s paths %s, want new/read.go", captured.Data["path"], captured.Data["paths"])
	}
}

func TestCommandEngine_ToolCallModifyRebuildsPathsAndDropsRemovedPaths(t *testing.T) {
	tests := []struct {
		name      string
		newArgs   string
		wantData  map[string]string
		wantCall  int
		pathCheck func(t *testing.T, data map[string]json.RawMessage)
	}{
		{
			name:    "path changes",
			newArgs: `{"path":"new/read.go"}`,
			wantData: map[string]string{
				"path":  `"new/read.go"`,
				"paths": `["new/read.go"]`,
			},
			wantCall: 1,
		},
		{
			name:     "path removed",
			newArgs:  `{}`,
			wantData: map[string]string{},
			wantCall: 1,
			pathCheck: func(t *testing.T, data map[string]json.RawMessage) {
				if _, ok := data["path"]; ok {
					t.Fatalf("removed path still present: %s", data["path"])
				}
				if _, ok := data["paths"]; ok {
					t.Fatalf("removed paths still present: %s", data["paths"])
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inputFile := filepath.Join(t.TempDir(), "input.json")
			derivedCalls := 0
			e := NewCommandEngineFromList([]HookDef{
				toolCallModifyHook("modify", tc.newArgs),
				shellHook("capture", OnToolCall, fmt.Sprintf(`cat > %s; printf '%%s' '{"action":"continue"}'`, shellQuote(inputFile))),
			})
			env := testEnv(OnToolCall, map[string]any{
				DataKeyToolName: "Read",
				"args":          json.RawMessage(`{"path":"old/read.go"}`),
				"path":          "old/read.go",
				"paths":         []string{"old/read.go"},
			})
			env.DeriveToolPaths = func(args json.RawMessage) []string {
				derivedCalls++
				var parsed struct {
					Path string `json:"path"`
				}
				if err := json.Unmarshal(args, &parsed); err != nil || parsed.Path == "" {
					return nil
				}
				return []string{parsed.Path}
			}

			result, err := e.Fire(context.Background(), env)
			if err != nil {
				t.Fatalf("Fire returned error: %v", err)
			}
			if result.Action != ActionModify {
				t.Fatalf("action = %q, want %q", result.Action, ActionModify)
			}
			if derivedCalls != tc.wantCall {
				t.Fatalf("DeriveToolPaths calls = %d, want %d", derivedCalls, tc.wantCall)
			}

			input, err := os.ReadFile(inputFile)
			if err != nil {
				t.Fatalf("read captured input: %v", err)
			}
			var captured struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(input, &captured); err != nil {
				t.Fatalf("decode captured input: %v", err)
			}
			if strings.Contains(string(input), "old/read.go") {
				t.Fatalf("stale old path leaked into later hook input: %s", input)
			}
			if got := string(captured.Data["args"]); got != tc.newArgs {
				t.Fatalf("captured args = %s, want %s", got, tc.newArgs)
			}
			for key, want := range tc.wantData {
				if got := string(captured.Data[key]); got != want {
					t.Fatalf("captured %s = %s, want %s", key, got, want)
				}
			}
			if tc.pathCheck != nil {
				tc.pathCheck(t, captured.Data)
			}
		})
	}
}

func TestCommandEngine_ToolCallModifyDerivationIsLazy(t *testing.T) {
	derivedCalls := 0
	e := NewCommandEngineFromList([]HookDef{
		toolCallModifyHook("modify", `{"path":"new/read.go"}`),
	})
	env := testEnv(OnToolCall, map[string]any{
		DataKeyToolName: "Read",
		"args":          json.RawMessage(`{"path":"old/read.go"}`),
	})
	env.DeriveToolPaths = func(json.RawMessage) []string {
		derivedCalls++
		return []string{"derived/read.go"}
	}

	result, err := e.Fire(context.Background(), env)
	if err != nil {
		t.Fatalf("Fire returned error: %v", err)
	}
	if result.Action != ActionModify {
		t.Fatalf("action = %q, want %q", result.Action, ActionModify)
	}
	if derivedCalls != 0 {
		t.Fatalf("DeriveToolPaths calls = %d, want 0 when no later hook exists", derivedCalls)
	}
	data, _ := result.Data.(map[string]any)
	if len(data) != 1 {
		t.Fatalf("final result data = %#v, want only args", data)
	}
}

func TestCommandEngine_ToolCallModifyChainRunsEachHookOnceInOrder(t *testing.T) {
	dir := t.TempDir()
	sequenceFile := filepath.Join(dir, "sequence.txt")
	inputFile := filepath.Join(dir, "input.json")
	appendSequence := func(n string, extra string) string {
		cmd := fmt.Sprintf(`printf '%s,' >> %s; %s`, n, shellQuote(sequenceFile), extra)
		return cmd
	}
	derivedCalls := 0
	e := NewCommandEngineFromList([]HookDef{
		shellHook("one", OnToolCall, appendSequence("1",
			`printf '%s' '{"action":"modify","data":{"args":{"path":"first/read.go"}}}'`)),
		shellHook("two", OnToolCall, appendSequence("2",
			`printf '%s' '{"action":"continue","data":{"args":{"path":"ignored/read.go"}}}'`)),
		shellHook("three", OnToolCall, appendSequence("3",
			`printf '%s' '{"action":"modify","data":{"args":{"path":"second/read.go"}}}'`)),
		shellHook("four", OnToolCall, appendSequence("4",
			fmt.Sprintf(`cat > %s; printf '%%s' '{"action":"continue"}'`, shellQuote(inputFile)))),
	})
	env := testEnv(OnToolCall, map[string]any{
		DataKeyToolName: "Read",
		"args":          json.RawMessage(`{"path":"old/read.go"}`),
	})
	env.DeriveToolPaths = func(args json.RawMessage) []string {
		derivedCalls++
		var parsed struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(args, &parsed); err != nil || parsed.Path == "" {
			return nil
		}
		return []string{parsed.Path}
	}

	result, err := e.Fire(context.Background(), env)
	if err != nil {
		t.Fatalf("Fire returned error: %v", err)
	}
	if result.Action != ActionModify {
		t.Fatalf("action = %q, want %q", result.Action, ActionModify)
	}
	if derivedCalls != 2 {
		t.Fatalf("DeriveToolPaths calls = %d, want one per replacement before later hooks", derivedCalls)
	}
	sequence, err := os.ReadFile(sequenceFile)
	if err != nil {
		t.Fatalf("read sequence: %v", err)
	}
	if string(sequence) != "1,2,3,4," {
		t.Fatalf("sequence = %q, want each hook once in config order", sequence)
	}
	input, err := os.ReadFile(inputFile)
	if err != nil {
		t.Fatalf("read captured input: %v", err)
	}
	var captured struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(input, &captured); err != nil {
		t.Fatalf("decode captured input: %v", err)
	}
	if string(captured.Data["args"]) != `{"path":"second/read.go"}` {
		t.Fatalf("captured args = %s, want second replacement", captured.Data["args"])
	}
	if string(captured.Data["path"]) != `"second/read.go"` {
		t.Fatalf("captured path = %s, want derived second/read.go", captured.Data["path"])
	}
}
