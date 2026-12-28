package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testCompactValidator() CompactContextValidator {
	return CompactContextValidator{ContinuationStateMaxTokens: 2048}
}

func validCompactArgs() string {
	return `{
		"active_objective": "land the model-driven context reset",
		"completed": ["refactored the trigger type", "wrote the tool"],
		"decisions": ["keep the tool MainAgent-only"],
		"open_issues": ["gateway event contract"],
		"next_step": "run the agent tests",
		"state_files": ["internal/agent/compaction_model_driven.go"]
	}`
}

func TestCompactContextParseValidArgs(t *testing.T) {
	args, err := testCompactValidator().ParseCompactContextArgs(json.RawMessage(validCompactArgs()))
	if err != nil {
		t.Fatalf("ParseCompactContextArgs: %v", err)
	}
	if args.ActiveObjective != "land the model-driven context reset" {
		t.Fatalf("active_objective = %q", args.ActiveObjective)
	}
	if len(args.StateFiles) != 1 || args.StateFiles[0] != "internal/agent/compaction_model_driven.go" {
		t.Fatalf("state_files = %#v", args.StateFiles)
	}
}

func TestCompactContextMissingRequired(t *testing.T) {
	v := testCompactValidator()
	for name, raw := range map[string]string{
		"missing_objective": `{"next_step": "x"}`,
		"missing_next":      `{"active_objective": "x"}`,
		"blank_objective":   `{"active_objective": "   ", "next_step": "x"}`,
		"blank_next":        `{"active_objective": "x", "next_step": ""}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
				t.Fatal("expected error for invalid required fields")
			}
		})
	}
}

func TestCompactContextTrimsFields(t *testing.T) {
	args, err := testCompactValidator().ParseCompactContextArgs(json.RawMessage(`{
		"active_objective": "  trimmed goal  ",
		"completed": ["  done item  "],
		"next_step": "  next  "
	}`))
	if err != nil {
		t.Fatalf("ParseCompactContextArgs: %v", err)
	}
	if args.ActiveObjective != "trimmed goal" {
		t.Fatalf("active_objective not trimmed: %q", args.ActiveObjective)
	}
	if len(args.Completed) != 1 || args.Completed[0] != "done item" {
		t.Fatalf("completed not trimmed: %#v", args.Completed)
	}
}

func TestCompactContextStateFilesLexicalValidation(t *testing.T) {
	// Without a ProjectRoot provider the strict subset applies: only plain
	// relative spellings that stay under the root after cleaning are accepted.
	v := testCompactValidator()
	for name, raw := range map[string]string{
		"empty":        `{"active_objective":"a","next_step":"b","state_files":[""]}`,
		"absolute":     `{"active_objective":"a","next_step":"b","state_files":["/etc/passwd"]}`,
		"dotdot":       `{"active_objective":"a","next_step":"b","state_files":["../secret.md"]}`,
		"inner_dotdot": `{"active_objective":"a","next_step":"b","state_files":["a/../../secret.md"]}`,
		"backslash":    `{"active_objective":"a","next_step":"b","state_files":["a\\b.md"]}`,
		"tilde":        `{"active_objective":"a","next_step":"b","state_files":["~/secret.md"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
				t.Fatalf("expected %q to be rejected", raw)
			}
		})
	}
}

func TestCompactContextStateFilesRejectionGuidesRemediation(t *testing.T) {
	// Without a project root, absolute and home-relative spellings cannot be
	// checked for containment, so the rejection must tell the model what to do
	// instead (rewrite when in-project, otherwise fold the state into text).
	v := testCompactValidator()
	for name, raw := range map[string]string{
		"absolute": `{"active_objective":"a","next_step":"b","state_files":["/tmp/scratch"]}`,
		"tilde":    `{"active_objective":"a","next_step":"b","state_files":["~/scratch"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := v.ParseCompactContextArgs(json.RawMessage(raw))
			if err == nil {
				t.Fatal("expected rejection")
			}
			msg := err.Error()
			for _, want := range []string{"workspace-relative", "docs/usage.md", "completed/decisions/open_issues text"} {
				if !strings.Contains(msg, want) {
					t.Fatalf("error %q is missing remediation guidance %q", msg, want)
				}
			}
		})
	}
}

func TestCompactContextStateFilesDedupedAndNormalized(t *testing.T) {
	args, err := testCompactValidator().ParseCompactContextArgs(json.RawMessage(`{
		"active_objective":"a","next_step":"b",
		"state_files":["docs/x.md","docs//x.md","docs/x.md","other.md","docs/../notes/x.md"]
	}`))
	if err != nil {
		t.Fatalf("ParseCompactContextArgs: %v", err)
	}
	if len(args.StateFiles) != 3 || args.StateFiles[0] != "docs/x.md" || args.StateFiles[1] != "other.md" || args.StateFiles[2] != "notes/x.md" {
		t.Fatalf("state_files = %#v, want deduped [docs/x.md other.md notes/x.md]", args.StateFiles)
	}
}

// rootedCompactValidator returns a validator whose WorkDir provider serves
// root, with HOME pinned to its parent so "~" spellings expand deterministically.
func rootedCompactValidator(t *testing.T, root string) CompactContextValidator {
	t.Helper()
	t.Setenv("HOME", filepath.Dir(root))
	return CompactContextValidator{
		ContinuationStateMaxTokens: 2048,
		WorkDir:                    func() string { return root },
	}
}

func TestCompactContextStateFilesAcceptsInProjectSpellings(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "proj")
	v := rootedCompactValidator(t, root)
	abs := filepath.Join(root, "docs", "x.md")
	for name, raw := range map[string]string{
		"relative":              `{"active_objective":"a","next_step":"b","state_files":["docs/x.md"]}`,
		"dot_slash":             `{"active_objective":"a","next_step":"b","state_files":["./docs/x.md"]}`,
		"inner_dot":             `{"active_objective":"a","next_step":"b","state_files":["docs/./x.md"]}`,
		"inner_dotdot":          `{"active_objective":"a","next_step":"b","state_files":["docs/../docs/x.md"]}`,
		"absolute":              `{"active_objective":"a","next_step":"b","state_files":["` + abs + `"]}`,
		"tilde":                 `{"active_objective":"a","next_step":"b","state_files":["~/proj/docs/x.md"]}`,
		"leading_dotdot_inside": `{"active_objective":"a","next_step":"b","state_files":["sub/../../proj/docs/x.md"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			args, err := v.ParseCompactContextArgs(json.RawMessage(raw))
			if err != nil {
				t.Fatalf("expected %q to be accepted: %v", raw, err)
			}
			if len(args.StateFiles) != 1 || args.StateFiles[0] != "docs/x.md" {
				t.Fatalf("state_files = %#v, want normalized [docs/x.md]", args.StateFiles)
			}
		})
	}
}

func TestCompactContextStateFilesRejectsOutsideRootEvenWithRoot(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "proj")
	v := rootedCompactValidator(t, root)
	sibling := filepath.Join(home, "other.md")
	for name, raw := range map[string]string{
		"absolute_outside":    `{"active_objective":"a","next_step":"b","state_files":["` + sibling + `"]}`,
		"tilde_outside":       `{"active_objective":"a","next_step":"b","state_files":["~/other.md"]}`,
		"dotdot_outside":      `{"active_objective":"a","next_step":"b","state_files":["../other.md"]}`,
		"system_path":         `{"active_objective":"a","next_step":"b","state_files":["/etc/passwd"]}`,
		"tilde_home_dir":      `{"active_objective":"a","next_step":"b","state_files":["~"]}`,
		"project_root_itself": `{"active_objective":"a","next_step":"b","state_files":["` + root + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
				t.Fatalf("expected %q to be rejected", raw)
			}
		})
	}
}

func TestCompactContextStateFilesCollapsesEquivalentSpellings(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "proj")
	v := rootedCompactValidator(t, root)
	abs := filepath.Join(root, "notes", "task.md")
	args, err := v.ParseCompactContextArgs(json.RawMessage(`{
		"active_objective":"a","next_step":"b",
		"state_files":["notes/task.md","./notes/task.md","notes/../notes/task.md","` + abs + `","~/proj/notes/task.md"]
	}`))
	if err != nil {
		t.Fatalf("ParseCompactContextArgs: %v", err)
	}
	if len(args.StateFiles) != 1 || args.StateFiles[0] != "notes/task.md" {
		t.Fatalf("state_files = %#v, want single normalized [notes/task.md]", args.StateFiles)
	}
}

func TestCompactContextTokenBudgetRejectsOversized(t *testing.T) {
	v := CompactContextValidator{ContinuationStateMaxTokens: 10}
	_, err := v.ParseCompactContextArgs(json.RawMessage(`{
		"active_objective": "` + strings.Repeat("x", 200) + `",
		"next_step": "y"
	}`))
	if err == nil {
		t.Fatal("expected token budget rejection")
	}
	if !strings.Contains(err.Error(), "token budget") {
		t.Fatalf("error = %q, want token budget mention", err)
	}
}

// The budget must be language-independent: Chinese text is roughly 3x the
// byte density of ASCII, so a rune-based cap would admit ~3x the tokens. The
// token estimator must reject both at the same token threshold.
func TestCompactContextTokenBudgetSameForChineseAndEnglish(t *testing.T) {
	english := strings.Repeat("abcdefghij", 60) // 600 bytes -> 200 tokens bytes/3
	chinese := strings.Repeat("中文状态文本", 60)     // 6 runes * 3 bytes * 60 = 1080 bytes -> 360 tokens bytes/3
	if len(english)/3 == len(chinese)/3 {
		t.Fatal("fixture sizes must differ in bytes")
	}
	v := CompactContextValidator{ContinuationStateMaxTokens: 300}
	for name, text := range map[string]string{"english": english, "chinese": chinese} {
		raw := `{"active_objective":"` + text + `","next_step":"y"}`
		_, err := v.ParseCompactContextArgs(json.RawMessage(raw))
		if name == "english" {
			if err != nil {
				t.Fatalf("english under budget rejected: %v", err)
			}
		} else if err == nil {
			t.Fatal("chinese over budget accepted; rune-based cap would admit ~3x tokens")
		}
	}
}

func TestCompactContextTokenBudgetIncludesStateFiles(t *testing.T) {
	// state_files paths are model-authored text too; they must count against
	// the continuation-state budget so a large path list cannot slip past the
	// evidence-tier cap.
	v := CompactContextValidator{ContinuationStateMaxTokens: 30}
	raw := `{"active_objective":"a","next_step":"b","state_files":["` + strings.Repeat("p", 60) + `/x.md","` + strings.Repeat("q", 60) + `/y.md"]}`
	_, err := v.ParseCompactContextArgs(json.RawMessage(raw))
	if err == nil {
		t.Fatal("expected token budget rejection including state_files")
	}
	if !strings.Contains(err.Error(), "token budget") {
		t.Fatalf("error = %q, want token budget mention", err)
	}
}

func TestCompactContextRejectsEmptyListItems(t *testing.T) {
	v := testCompactValidator()
	for name, raw := range map[string]string{
		"completed_blank":   `{"active_objective":"a","next_step":"b","completed":["  " ]}`,
		"decisions_blank":   `{"active_objective":"a","next_step":"b","decisions":[""]}`,
		"open_issues_blank": `{"active_objective":"a","next_step":"b","open_issues":["ok",""]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
				t.Fatal("expected empty list item to be rejected")
			}
		})
	}
}

func TestCompactContextRejectsListOverMaxItems(t *testing.T) {
	v := testCompactValidator()
	items := `["a","b","c","d","e","f","g","h","i","j","k","l","m","n"]` // 14 > 12
	raw := `{"active_objective":"a","next_step":"b","completed":` + items + `}`
	if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
		t.Fatal("expected maxItems rejection for completed")
	}
	stateFiles := `["a.md","b.md","c.md","d.md","e.md","f.md","g.md","h.md","i.md","j.md","k.md","l.md","m.md","n.md","o.md","p.md","q.md"]` // 17 > 16
	raw = `{"active_objective":"a","next_step":"b","state_files":` + stateFiles + `}`
	if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
		t.Fatal("expected maxItems rejection for state_files")
	}
	twelve := `["a","b","c","d","e","f","g","h","i","j","k","l"]`
	raw = `{"active_objective":"a","next_step":"b","open_issues":` + twelve + `}`
	if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err != nil {
		t.Fatalf("open_issues must accept 12 items: %v", err)
	}
	raw = `{"active_objective":"a","next_step":"b","open_issues":` + items + `}`
	if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
		t.Fatal("expected maxItems rejection for open_issues")
	}
}

// TestCompactContextAcceptsLongItemsWithoutFieldCaps is the regression for
// the removed per-field/per-item character caps: the original failing call
// packed several dense commit summaries into a single completed item and was
// rejected at the 250-rune item cap even though the whole state sat far below
// the token budget. Any per-field shape must now pass as long as the
// aggregated budget holds.
func TestCompactContextAcceptsLongItemsWithoutFieldCaps(t *testing.T) {
	args := map[string]any{
		"active_objective": strings.Repeat("o", 1200), // ~400 estimated tokens
		"next_step":        "run the agent tests",
		"completed":        []string{strings.Repeat("c", 1500)}, // single ~500-token item
		"decisions":        []string{strings.Repeat("d", 1200)}, // ~400 estimated tokens
		"state_files":      []string{strings.Repeat("p", 300) + "/x.md"},
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (CompactContextValidator{ContinuationStateMaxTokens: 2048}).ParseCompactContextArgs(raw); err != nil {
		t.Fatalf("long fields/items within the budget must be accepted: %v", err)
	}
	// The same state must fail once the aggregate exceeds the budget, even
	// though no single item is individually oversized.
	v := CompactContextValidator{ContinuationStateMaxTokens: 500}
	_, err = v.ParseCompactContextArgs(raw)
	if err == nil {
		t.Fatal("expected token budget rejection")
	}
	if !strings.Contains(err.Error(), "token budget") {
		t.Fatalf("error = %q, want token budget mention", err)
	}
}

func TestCompactContextRejectsControlCharsInStateFiles(t *testing.T) {
	v := testCompactValidator()
	for name, path := range map[string]string{
		"newline":  "a.md\n## forged heading",
		"tab":      "a\tb.md",
		"carriage": "a\rb.md",
	} {
		t.Run(name, func(t *testing.T) {
			raw := `{"active_objective":"a","next_step":"b","state_files":["` + path + `"]}`
			if _, err := v.ParseCompactContextArgs(json.RawMessage(raw)); err == nil {
				t.Fatal("expected control-character rejection in state_files")
			}
		})
	}
}

func TestCompactContextExecuteAcceptsWithoutSideEffects(t *testing.T) {
	tool := NewCompactContextTool(testCompactValidator())
	result, err := tool.Execute(context.Background(), json.RawMessage(validCompactArgs()))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(result, "accepted") {
		t.Fatalf("result = %q, want accepted wording", result)
	}
}

func TestCompactContextExecuteRejectsInvalid(t *testing.T) {
	tool := NewCompactContextTool(testCompactValidator())
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"state_files":["/etc/passwd"]}`)); err == nil {
		t.Fatal("expected rejection for absolute state path")
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected rejection for missing required fields")
	}
}

func TestCompactContextDescriptionStatesBudget(t *testing.T) {
	// The combined estimated-token budget is the binding limit (the per-field
	// caps only prefilter), so the description must state it up front; a
	// validator without a budget must not invent one.
	tool := NewCompactContextTool(CompactContextValidator{ContinuationStateMaxTokens: 2048})
	if desc := tool.Description(); !strings.Contains(desc, "about 2048 estimated tokens") {
		t.Fatalf("description must state the combined continuation-state budget, got:\n%s", desc)
	}
	if desc := (CompactContextTool{}).Description(); strings.Contains(desc, "estimated tokens") {
		t.Fatalf("a validator without a budget must not advertise one, got:\n%s", desc)
	}
}

func TestCompactContextDescriptionTodoSyncTracksTodoWriteVisibility(t *testing.T) {
	// The checkpoint snapshots runtime todos verbatim, so a todo list that
	// drifted behind actual progress misleads the continuation. The sync
	// guidance is baked at registration time — rendered only when todo_write
	// is visible in the same surface, so the description never pushes a tool
	// the model cannot call.
	tool := NewCompactContextTool(CompactContextValidator{TodoWriteVisible: true})
	if desc := tool.Description(); !strings.Contains(desc, "todo_write") {
		t.Fatalf("description must advise syncing todos when todo_write is visible, got:\n%s", desc)
	}
	tool = NewCompactContextTool(CompactContextValidator{})
	if desc := tool.Description(); strings.Contains(desc, "todo_write") {
		t.Fatalf("description must not mention todo_write when it is not visible, got:\n%s", desc)
	}
}

func TestCompactContextToolTraits(t *testing.T) {
	tool := CompactContextTool{}
	if tool.IsReadOnly() {
		t.Fatal("compact_context rewrites session history; IsReadOnly must be false")
	}
	if tool.Name() != NameCompactContext {
		t.Fatalf("name = %q, want %q", tool.Name(), NameCompactContext)
	}
	policy := PolicyForInstance(tool, NameCompactContext, json.RawMessage(validCompactArgs()))
	if policy.Mode != ConcurrencyModeExclusive {
		t.Fatalf("concurrency mode = %q, want exclusive", policy.Mode)
	}
}

// With per-field caps gone, one dense field can eat the whole budget on its
// own. The rejection must say which one, or the model shortens the state
// blindly and usually trims the fields that were never the problem.
func TestCompactContextTokenBudgetNamesLargestFields(t *testing.T) {
	v := CompactContextValidator{ContinuationStateMaxTokens: 60}
	raw := `{
		"active_objective": "a",
		"next_step": "b",
		"completed": ["` + strings.Repeat("c", 900) + `"],
		"decisions": ["` + strings.Repeat("d", 300) + `"]
	}`
	_, err := v.ParseCompactContextArgs(json.RawMessage(raw))
	if err == nil {
		t.Fatal("expected token budget rejection")
	}
	msg := err.Error()
	// bytes/3 default estimator: completed ~300 tokens, decisions ~100.
	for _, want := range []string{"largest: completed≈300", "decisions≈100"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error = %q, want substring %q", msg, want)
		}
	}
	// Only the top two are named; the tiny fields must not pad the message.
	if strings.Contains(msg, "active_objective≈") {
		t.Fatalf("error = %q, want only the two largest fields named", msg)
	}
}

func TestCompactContextDescriptionExplainsPressureAwareSafeStops(t *testing.T) {
	description := NewCompactContextTool(testCompactValidator()).Description()
	for _, want := range []string{
		"costed state transition",
		"safe stop",
		"the notice sets the stopping point",
		"checkpoint even if the current work is unfinished",
		"task is complete and only the final response remains",
		"A checkpoint never completes the task or replaces the final response",
		"deliver the question to the user and wait",
		"A terminal TODO state alone is not a reason to checkpoint",
		"Without context pressure, finish a remaining commit, handoff, or final response directly",
		"under pressure, preserve a safe continuation even near completion",
	} {
		if !strings.Contains(description, want) {
			t.Fatalf("description must mention %q, got:\n%s", want, description)
		}
	}
}

func TestCompactContextDescriptionRetainsCallConstraintsWithoutDelegation(t *testing.T) {
	tool := NewCompactContextTool(CompactContextValidator{
		ContinuationStateMaxTokens: 2048,
		TodoWriteVisible:           true,
	})
	description := tool.Description()
	for _, want := range []string{
		"about 2048 estimated tokens",
		"Call it alone",
		"sync drifted entries with todo_write",
		"a later model-driven [Context Summary] checkpoint confirms the reset was applied",
		"applied regardless of estimated token savings",
	} {
		if !strings.Contains(description, want) {
			t.Errorf("missing call constraint %q", want)
		}
	}
	if strings.Contains(description, "skip") {
		t.Fatal("main description must not describe checkpoint skips that no longer exist")
	}
	if strings.Contains(strings.ToLower(description), NameDelegate) {
		t.Fatal("compaction tool must not route to a possibly unavailable delegate")
	}
	required := tool.Parameters()["required"].([]string)
	if !slices.Equal(required, []string{"active_objective", "next_step"}) {
		t.Fatalf("required = %v, want only the minimum continuation state", required)
	}
}

// The minimal example demonstrates the required fields and their shape; verify
// that the description and schema agree on the checkpoint's required inputs.
func TestCompactContextDescriptionMinimalCheckpointExample(t *testing.T) {
	const example = `{"active_objective":"Verify parsing","next_step":"Run parser tests"}`
	const want = "A minimal checkpoint can be " + example + ". All other fields are optional."
	for name, validator := range map[string]CompactContextValidator{
		"main":   {ContinuationStateMaxTokens: 2048},
		"worker": {WorkerSurface: true, ContinuationStateMaxTokens: 2048},
	} {
		t.Run(name, func(t *testing.T) {
			tool := NewCompactContextTool(validator)
			description := tool.Description()
			if !strings.Contains(description, want) {
				t.Fatalf("description must state %q, got:\n%s", want, description)
			}
			if got := strings.Count(description, `{"active_objective"`); got != 1 {
				t.Fatalf("description must offer exactly one example, got %d:\n%s", got, description)
			}

			var minimal map[string]any
			if err := json.Unmarshal([]byte(example), &minimal); err != nil {
				t.Fatalf("the example must be valid JSON: %v", err)
			}
			if len(minimal) != 2 || minimal["active_objective"] != "Verify parsing" || minimal["next_step"] != "Run parser tests" {
				t.Fatalf("example = %#v, want only the two required non-empty string fields", minimal)
			}

			parameters := tool.Parameters()
			required, _ := parameters["required"].([]string)
			if !slices.Equal(required, []string{"active_objective", "next_step"}) {
				t.Fatalf("required = %v, want exactly the two example fields", required)
			}
			properties, _ := parameters["properties"].(map[string]any)
			if len(properties) <= len(required) {
				t.Fatalf("properties = %d, want additional optional fields", len(properties))
			}
			for field := range properties {
				if field != "active_objective" && field != "next_step" && slices.Contains(required, field) {
					t.Fatalf("property %q must stay optional", field)
				}
			}

			// The advertised example must be a valid call, and accepting it
			// must not claim that a reset already happened.
			raw := json.RawMessage(example)
			if err := ValidateToolArgs(tool, raw); err != nil {
				t.Fatalf("ValidateToolArgs = %v, want the advertised example to pass schema validation", err)
			}
			result, err := tool.Execute(context.Background(), raw)
			if err != nil {
				t.Fatalf("Execute = %v, want the minimal checkpoint accepted", err)
			}
			if !strings.Contains(result, "Context checkpoint request accepted") || !strings.Contains(result, "No reset has occurred yet") {
				t.Fatalf("result = %q, want accepted-without-reset wording", result)
			}
		})
	}
}

// The description gives generic retry guidance; validation errors identify the
// specific problem that needs to be fixed.
func TestCompactContextDescriptionKeepsRejectionGuidanceGeneric(t *testing.T) {
	description := NewCompactContextTool(testCompactValidator()).Description()
	for _, want := range []string{
		"re-submitting the same values cannot succeed",
		"If the arguments are rejected, fix the reported problem and retry",
	} {
		if !strings.Contains(description, want) {
			t.Fatalf("description must state %q, got:\n%s", want, description)
		}
	}
}

// Small recovery states and roles without write tools may omit state files;
// long-task details should be saved in the task notes before the checkpoint
// references them.
func TestCompactContextStatesWhenStateFilesMayBeEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool CompactContextTool
	}{
		{name: "main", tool: NewCompactContextTool(testCompactValidator())},
		{name: "worker", tool: NewCompactContextTool(CompactContextValidator{WorkerSurface: true})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			description := tc.tool.Description()
			for _, want := range []string{
				"For a long task with reusable findings, update the task notes before checkpointing and include their path in state_files.",
				"When recovery state is genuinely small or file writing is unavailable",
			} {
				if !strings.Contains(description, want) {
					t.Fatalf("description must mention %q, got:\n%s", want, description)
				}
			}
			for _, gone := range []string{
				"bring the task-notes file described",
				"keep those details in the notes instead of duplicating them in the handoff",
				"required environment variables and arguments",
				"Distinguish passed, failed, skipped and environment-blocked checks",
				"failed approaches with retry conditions",
				"Put an index",
			} {
				if strings.Contains(description, gone) {
					t.Fatalf("description must not repeat task-notes content %q, got:\n%s", gone, description)
				}
			}
		})
	}
	tool := NewCompactContextTool(testCompactValidator())
	if _, ok := tool.Parameters()["properties"].(map[string]any); !ok {
		t.Fatal("Parameters() must expose a properties object")
	}
	properties, _ := tool.Parameters()["properties"].(map[string]any)
	stateFiles, ok := properties["state_files"].(map[string]any)
	if !ok {
		t.Fatal("Parameters() must declare state_files")
	}
	schema, _ := stateFiles["description"].(string)
	for _, want := range []string{"Leave empty when structured arguments carry the state", "never reads them and never verifies that they exist", "current read permission allows it", "a referenced file must be written before the checkpoint is submitted"} {
		if !strings.Contains(schema, want) {
			t.Fatalf("state_files schema must mention %q, got:\n%s", want, schema)
		}
	}
}

// A budget rejection must name the externalization route alongside the
// shortening one. Without it the only compliant action visible to the model is
// a shorter retry, which drops the facts the checkpoint existed to preserve.
//
// The rejection and the description must also agree on that route: state_files
// references existing files and the checkpoint call cannot create one, so the
// rejection names the write-first order, and the description's ban on
// inventing files is scoped to filling the field rather than forbidding the
// file the rejection asks for.
func TestCompactContextTokenBudgetRejectionNamesStateFilesRoute(t *testing.T) {
	v := CompactContextValidator{ContinuationStateMaxTokens: 60}
	longObjective := strings.Repeat("o", 300) // ~100 estimated tokens with the bytes/3 estimator
	raw := `{
		"active_objective": "` + longObjective + `",
		"next_step": "b"
	}`
	_, err := v.ParseCompactContextArgs(json.RawMessage(raw))
	if err == nil {
		t.Fatal("expected token budget rejection")
	}
	msg := err.Error()
	for _, want := range []string{
		"token budget",
		"shorten",
		"state_files",
		"write it to a file inside the workspace",
		"the file must exist before the checkpoint is submitted",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error = %q, want substring %q", msg, want)
		}
	}
}

// The runtime captures branch/HEAD/working-tree state, but not whether verified
// changes were pushed, reviewed, or merged. The checkpoint's completed field is
// the semantic home for that workflow state; the schema must say so without
// inviting the model to infer it from a clean tree.
func TestCompactContextCompletedParamPreservesVerifiedWorkflowState(t *testing.T) {
	properties := NewCompactContextTool(testCompactValidator()).Parameters()["properties"].(map[string]any)
	desc := properties["completed"].(map[string]any)["description"].(string)
	for _, want := range []string{
		"committed",
		"pushed",
		"opened for review",
		"merged",
		"do not infer it from a clean tree",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("completed description missing %q: %q", want, desc)
		}
	}
}

func TestCompactContextWorkerSchemaDropsMainAgentOnlyProperties(t *testing.T) {
	worker := NewCompactContextTool(CompactContextValidator{WorkerSurface: true, ContinuationStateMaxTokens: 2048})
	properties := worker.Parameters()["properties"].(map[string]any)
	for _, name := range compactContextWorkerRemovedProperties {
		if _, ok := properties[name]; ok {
			t.Errorf("worker schema must not declare %q", name)
		}
	}
	for _, name := range []string{"active_objective", "completed", "decisions", "open_issues", "next_step", "state_files"} {
		if _, ok := properties[name]; !ok {
			t.Errorf("worker schema must keep %q", name)
		}
	}
	for name, want := range map[string][]string{
		"active_objective": {"delegated task", "owner has changed the task"},
		"completed":        {"delegated task", "committed"},
		"next_step":        {"subordinate to the delegated task"},
	} {
		desc, _ := properties[name].(map[string]any)["description"].(string)
		for _, text := range want {
			if !strings.Contains(desc, text) {
				t.Errorf("worker %s description must mention %q, got %q", name, text, desc)
			}
		}
	}
	stateFiles, _ := properties["state_files"].(map[string]any)
	desc, _ := stateFiles["description"].(string)
	if !strings.Contains(desc, "read them before relying on their contents") {
		t.Errorf("worker state_files description must ask the model to read the paths, got: %q", desc)
	}
	if strings.Contains(strings.ToLower(desc), "inject") {
		t.Errorf("worker state_files description must not promise automatic content injection, got: %q", desc)
	}
	mainProperties := NewCompactContextTool(testCompactValidator()).Parameters()["properties"].(map[string]any)
	for _, name := range compactContextWorkerRemovedProperties {
		if _, ok := mainProperties[name]; !ok {
			t.Errorf("main schema must keep %q", name)
		}
	}
}

// The checkpoint is a handoff, so the schema offers only handoff fields. The
// evidence, claim, stage and planned-file fields were removed: none of them
// carried state the runtime did not already record, and every one was a
// source of rejections on the compaction critical path.
func TestCompactContextSchemaOffersOnlyHandoffFields(t *testing.T) {
	properties := NewCompactContextTool(testCompactValidator()).Parameters()["properties"].(map[string]any)
	got := make([]string, 0, len(properties))
	for name := range properties {
		got = append(got, name)
	}
	slices.Sort(got)
	want := []string{"active_objective", "completed", "constraints", "decisions", "next_step", "open_issues", "open_issues_complete", "retired_items", "state_files"}
	if !slices.Equal(got, want) {
		t.Fatalf("schema properties = %v, want %v", got, want)
	}
	desc := properties["constraints"].(map[string]any)["description"].(string)
	for _, text := range []string{"answered questions", "carry automatically", "is not carried, and the accepted result lists it"} {
		if !strings.Contains(desc, text) {
			t.Errorf("constraints description must mention %q, got %q", text, desc)
		}
	}
}

func TestCompactContextStateFileOutsideRootNamesTheRoot(t *testing.T) {
	root := t.TempDir()
	v := CompactContextValidator{WorkDir: func() string { return root }}
	_, err := v.ParseCompactContextArgs(json.RawMessage(`{"active_objective":"a","next_step":"b","state_files":["/elsewhere/.chord/notes/x.md"]}`))
	if err == nil {
		t.Fatal("expected an out-of-root rejection")
	}
	for _, want := range []string{"the project root is " + root, "write the notes inside the project root"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q must contain %q", err, want)
		}
	}
}

func TestCompactContextWorkerDescriptionIsTaskScoped(t *testing.T) {
	description := NewCompactContextTool(CompactContextValidator{WorkerSurface: true, ContinuationStateMaxTokens: 2048}).Description()
	for _, want := range []string{
		"delegated task",
		"the final report",
		"Call it alone",
		"the notice sets the stopping point",
		"about 2048 estimated tokens",
		"report to the owner and wait",
		"For a long task with reusable findings, update the task notes before checkpointing and include their path in state_files.",
		"Every accepted request is applied regardless of estimated token savings",
	} {
		if !strings.Contains(description, want) {
			t.Errorf("worker description must mention %q, got:\n%s", want, description)
		}
	}
	for _, banned := range []string{"todo_write", "the final response", "may be injected", "Long-session", "required environment variables and arguments", "Distinguish passed, failed, skipped and environment-blocked checks", "failed approaches with retry conditions", "Put an index"} {
		if strings.Contains(description, banned) {
			t.Errorf("worker description must not carry the MainAgent-only concept %q", banned)
		}
	}
	for _, mainAgentOnly := range []string{"final response", "planned_state_files"} {
		if strings.Contains(description, mainAgentOnly) {
			t.Errorf("worker description must not include main-agent-only guidance %q:\n%s", mainAgentOnly, description)
		}
	}
}

func TestCompactContextWorkerStrictArgumentsRejectsRemovedFields(t *testing.T) {
	worker := NewCompactContextTool(CompactContextValidator{WorkerSurface: true})
	if !worker.StrictArguments() {
		t.Fatal("worker compact_context must reject values removed by its schema")
	}
	for _, name := range compactContextWorkerRemovedProperties {
		t.Run(name, func(t *testing.T) {
			raw := json.RawMessage(`{"active_objective":"a","next_step":"b","` + name + `":true}`)
			_, ignored, _, err := SanitizeUnknownArgsWithDiagnostics(worker, raw)
			if err == nil {
				t.Fatalf("worker schema field %q must be rejected before execution", name)
			}
			if !strings.Contains(err.Error(), "compact_context rejects unsupported, duplicate or null parameters") ||
				!strings.Contains(err.Error(), "args."+name) {
				t.Fatalf("error = %q, want worker rejection naming args.%s", err, name)
			}
			if len(ignored) != 1 || ignored[0].Path != "args."+name {
				t.Fatalf("ignored = %#v, want only args.%s", ignored, name)
			}
		})
	}
	for _, tc := range []struct {
		name string
		raw  string
		path string
	}{
		{
			name: "duplicate",
			raw:  `{"active_objective":"old","active_objective":"new","next_step":"b"}`,
			path: "args.active_objective",
		},
		{
			name: "null",
			raw:  `{"active_objective":"a","next_step":"b","completed":null}`,
			path: "args.completed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ignored, _, err := SanitizeUnknownArgsWithDiagnostics(worker, json.RawMessage(tc.raw))
			if err == nil {
				t.Fatal("worker compact_context must reject ignored argument values")
			}
			if !strings.Contains(err.Error(), tc.path) || len(ignored) != 1 || ignored[0].Path != tc.path {
				t.Fatalf("ignored=%#v err=%v, want rejection naming %s", ignored, err, tc.path)
			}
		})
	}
}

func TestCompactContextWorkerParserAcceptsCoreFields(t *testing.T) {
	validator := CompactContextValidator{WorkerSurface: true, ContinuationStateMaxTokens: 2048}
	raw := `{
		"active_objective": "finish the delegated refactor",
		"completed": ["moved the parser"],
		"decisions": ["keep one shared parser"],
		"open_issues": ["flaky retry test"],
		"state_files": ["notes/20261030-refactor.md"],
		"next_step": "run the package tests"
	}`
	args, err := validator.ParseCompactContextArgs(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("worker core fields must be accepted: %v", err)
	}
	if len(args.StateFiles) != 1 || args.StateFiles[0] != "notes/20261030-refactor.md" {
		t.Fatalf("state_files must round-trip, got %v", args.StateFiles)
	}
}

func TestCompactContextDescribesAgentGatesAsDecisions(t *testing.T) {
	main := NewCompactContextTool(testCompactValidator()).Parameters()["properties"].(map[string]any)
	for _, name := range []string{"decisions", "retired_items"} {
		desc, _ := main[name].(map[string]any)["description"].(string)
		if !strings.Contains(desc, compactContextAgentGateDecisions) || !strings.Contains(desc, "retired_items") && name == "decisions" {
			t.Errorf("main %s description must classify agent gates as retirable decisions, got %q", name, desc)
		}
	}
	worker := NewCompactContextTool(CompactContextValidator{WorkerSurface: true, ContinuationStateMaxTokens: 2048}).Parameters()["properties"].(map[string]any)
	desc, _ := worker["decisions"].(map[string]any)["description"].(string)
	if !strings.Contains(desc, compactContextAgentGateDecisions) || strings.Contains(desc, "retired_items") {
		t.Errorf("worker decisions description must keep the gate rule without naming retired_items, got %q", desc)
	}
}
