package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"

	"github.com/bmatcuk/doublestar/v4"
)

const (
	OnToolCall               = "on_tool_call"
	OnToolResult             = "on_tool_result"
	OnBeforeToolResultAppend = "on_before_tool_result_append"
	OnBeforeLLMCall          = "on_before_llm_call"
	OnAfterLLMCall           = "on_after_llm_call"
	OnBeforeCompress         = "on_before_compress"
	OnAfterCompress          = "on_after_compress"
	OnSessionStart           = "on_session_start"
	OnSessionEnd             = "on_session_end"
	OnIdle                   = "on_idle"
	OnWaitConfirm            = "on_wait_confirm"
	OnWaitQuestion           = "on_wait_question"
	OnAgentError             = "on_agent_error"
	OnToolBatchComplete      = "on_tool_batch_complete"
	OnTaskStart              = "on_task_start"
	OnTaskComplete           = "on_task_complete"
)

const (
	DataKeyCallID   = "call_id"
	DataKeyToolName = "tool_name"
	// DataKeyDisplayResult and DataKeyContextResult are the result texts an
	// on_before_tool_result_append modify may replace.
	DataKeyDisplayResult = "display_result"
	DataKeyContextResult = "context_result"
)

const (
	DefaultTimeout = 30

	DefaultMaxResultLines = 50
	DefaultMaxResultBytes = 4096
	MaxHookOutputBytes    = 10 * 1024 * 1024
)

const (
	ActionContinue = "continue"
	ActionBlock    = "block"
	ActionModify   = "modify"
)

const (
	JoinBackground    = "background"
	JoinBeforeNextLLM = "before_next_llm"
)

const (
	ResultIgnore          = "ignore"
	ResultNotifyOnly      = "notify_only"
	ResultAppendOnFailure = "append_on_failure"
	ResultAlwaysAppend    = "always_append"
)

const (
	ResultFormatSummary = "summary"
	ResultFormatTail    = "tail"
	ResultFormatFull    = "full"
)

const (
	AutomationStatusSuccess = "success"
	AutomationStatusFailed  = "failed"
)

const (
	statusExecuted = "executed"
	statusSkipped  = "skipped"
	statusFailed   = "failed"
	statusTimedOut = "timed_out"
)

type category string

const (
	categorySync       category = "sync"
	categoryObserver   category = "observer"
	categoryAutomation category = "automation"
)

// Command specifies how a hook should be executed.
// Exactly one of Shell or Args should be set.
type Command struct {
	Shell string
	Args  []string
}

func (c Command) IsZero() bool {
	return c.Shell == "" && len(c.Args) == 0
}

func (c Command) mode() string {
	if len(c.Args) > 0 {
		return "argv"
	}
	return "shell"
}

// HookDef defines one hook entry after config parsing.
type HookDef struct {
	Name            string
	Point           string
	Command         Command
	Timeout         int
	Tools           []string
	Paths           []string
	Agents          []string
	AgentKinds      []string
	Models          []string
	MinChangedFiles int
	OnlyOnError     bool
	Join            string
	Result          string
	ResultFormat    string
	MaxResultLines  int
	MaxResultBytes  int
	DebounceMS      int
	Concurrency     string
	RetryOnFailure  int
	RetryDelayMS    int
	Environment     map[string]string
}

// Envelope is the canonical hook payload format.
type Envelope struct {
	Point         string    `json:"point"`
	Timestamp     time.Time `json:"timestamp"`
	SessionID     string    `json:"session_id"`
	TurnID        uint64    `json:"turn_id,omitzero"`
	AgentID       string    `json:"agent_id"`
	AgentKind     string    `json:"agent_kind"`
	ProjectRoot   string    `json:"project_root,omitempty"`
	SelectedModel string    `json:"selected_model,omitempty"`
	RunningModel  string    `json:"running_model,omitempty"`
	Data          any       `json:"data,omitzero"`
	// DeriveToolPaths rebuilds the path/paths filter fields after an
	// on_tool_call hook replaces data.args. It stays in-process only.
	DeriveToolPaths func(json.RawMessage) []string `json:"-"`
}

// Result is the outcome of a synchronous interceptor hook.
type Result struct {
	Action  string `json:"action"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitzero"`
}

// AutomationResult is the stdout contract for automation hooks.
type AutomationResult struct {
	Status        string `json:"status,omitempty"`
	Summary       string `json:"summary,omitempty"`
	Body          string `json:"body,omitempty"`
	Severity      string `json:"severity,omitempty"`
	AppendContext bool   `json:"append_context,omitzero"`
	Notify        bool   `json:"notify,omitzero"`
}

// AutomationJobResult is one completed joinable automation hook run.
type AutomationJobResult struct {
	Hook   HookDef
	Result AutomationResult
}

// Manager is the hook runtime interface used by agents.
type Manager interface {
	Fire(ctx context.Context, env Envelope) (*Result, error)
	FireBackground(ctx context.Context, env Envelope)
	RunAutomation(ctx context.Context, env Envelope) ([]AutomationJobResult, error)
	// HasSyncHooks reports whether any hook is configured for the point. It
	// lets agents keep fast paths (speculative execution, inline no-op hook
	// calls) whenever no user hook would run there anyway.
	HasSyncHooks(point string) bool
}

// NoopEngine is used when no hooks are configured.
type NoopEngine struct{}

func (e *NoopEngine) Fire(_ context.Context, _ Envelope) (*Result, error) {
	return &Result{Action: ActionContinue}, nil
}

func (e *NoopEngine) FireBackground(_ context.Context, _ Envelope) {}

func (e *NoopEngine) HasSyncHooks(_ string) bool { return false }

func (e *NoopEngine) RunAutomation(_ context.Context, _ Envelope) ([]AutomationJobResult, error) {
	return nil, nil
}

// CommandEngine executes shell-based hooks.
type CommandEngine struct {
	hooks map[string][]HookDef
}

func NewCommandEngineFromList(defs []HookDef) *CommandEngine {
	hooks := make(map[string][]HookDef)
	for _, d := range defs {
		if d.Command.IsZero() {
			continue
		}
		if d.Name == "" {
			d.Name = d.Point
		}
		hooks[d.Point] = append(hooks[d.Point], d)
	}
	return &CommandEngine{hooks: hooks}
}

func (e *CommandEngine) Fire(ctx context.Context, env Envelope) (*Result, error) {
	hooks := e.hooks[env.Point]
	if len(hooks) == 0 {
		return &Result{Action: ActionContinue}, nil
	}

	switch pointCategory(env.Point) {
	case categoryAutomation:
		_, err := e.RunAutomation(ctx, env)
		return &Result{Action: ActionContinue}, err
	case categoryObserver:
		e.fireObserver(ctx, env, hooks)
		return &Result{Action: ActionContinue}, nil
	default:
		return e.fireSync(ctx, env, hooks)
	}
}

func (e *CommandEngine) HasSyncHooks(point string) bool {
	return len(e.hooks[point]) > 0
}

func (e *CommandEngine) FireBackground(ctx context.Context, env Envelope) {
	// No hook is configured for this point: skip the goroutine entirely so
	// high-frequency background events cost nothing for users who only hooked
	// other points.
	if len(e.hooks[env.Point]) == 0 {
		return
	}
	go func() {
		if _, err := e.Fire(ctx, env); err != nil {
			log.Warnf("background hook execution failed point=%v error=%v", env.Point, err)
		}
	}()
}

func (e *CommandEngine) RunAutomation(ctx context.Context, env Envelope) ([]AutomationJobResult, error) {
	hooks := e.hooks[env.Point]
	if len(hooks) == 0 {
		return nil, nil
	}

	results := make([]AutomationJobResult, 0, len(hooks))
	var input hookInput
	inputReady := false
	for _, h := range hooks {
		if ok, reason := shouldRunHook(h, env); !ok {
			logHook(h, env, statusSkipped, "", 0, reason, nil)
			continue
		}
		if !inputReady {
			input = marshalHookInput(env)
			inputReady = true
		}

		if normalizeJoin(h.Join) == JoinBackground {
			hookDef, hookInput := h, input
			go func() {
				if _, err := e.runAutomationHook(ctx, env, hookDef, hookInput); err != nil {
					log.Warnf("background automation hook failed point=%v hook_name=%v error=%v", env.Point, hookDef.Name, err)
				}
			}()
			continue
		}

		result, err := e.runAutomationHook(ctx, env, h, input)
		if err != nil {
			return results, err
		}
		results = append(results, result)
	}

	return results, nil
}

func (e *CommandEngine) fireSync(ctx context.Context, env Envelope, hooks []HookDef) (*Result, error) {
	if env.Point == OnToolCall {
		return e.fireToolCallSync(ctx, env, hooks)
	}
	modified := false
	data := env.Data
	var input hookInput
	inputReady := false

	for _, h := range hooks {
		env.Data = data
		if ok, reason := shouldRunHook(h, env); !ok {
			logHook(h, env, statusSkipped, "", 0, reason, nil)
			continue
		}
		if !inputReady {
			input = marshalHookInput(env)
			inputReady = true
		}

		output, duration, timedOut, err := executeHookWithInput(ctx, h, env, input)
		if err != nil {
			status := statusFailed
			if timedOut {
				status = statusTimedOut
			}
			logHook(h, env, status, "", duration, "", err)
			continue
		}

		result, parseErr := parseSyncResult(output)
		if parseErr != nil {
			logHook(h, env, statusFailed, "", duration, "", parseErr)
			continue
		}
		logHook(h, env, statusExecuted, result.Action, duration, "", nil)

		switch result.Action {
		case ActionBlock:
			return result, nil
		case ActionModify:
			next, ok := applySyncModifyData(env.Point, data, result.Data)
			if ok {
				data = next
				modified = true
				inputReady = false
			}
		case "", ActionContinue:
		default:
			log.Warnf("unknown hook action, treating as continue point=%v hook_name=%v action=%v", env.Point, h.Name, result.Action)
		}
	}

	// Consumers apply replacement data only for ActionModify, so a chain with
	// at least one effective modify must report it as such.
	if modified {
		return &Result{Action: ActionModify, Data: data}, nil
	}
	return &Result{Action: ActionContinue}, nil
}

// applySyncModifyData folds one hook's modify data into the payload the rest
// of the chain sees. For on_before_tool_result_append only the result texts are
// replaceable; runtime-owned fields such as tool_name stay intact so later
// hooks keep matching their filters.
func applySyncModifyData(point string, current any, replacement any) (any, bool) {
	if replacement == nil {
		return current, false
	}
	if point != OnBeforeToolResultAppend {
		return replacement, true
	}
	patch, ok := replacement.(map[string]any)
	if !ok {
		return current, false
	}
	base, _ := current.(map[string]any)
	next := make(map[string]any, len(base)+2)
	maps.Copy(next, base)
	changed := false
	for _, key := range []string{DataKeyDisplayResult, DataKeyContextResult} {
		if v, ok := patch[key].(string); ok {
			next[key] = v
			changed = true
		}
	}
	if !changed {
		return current, false
	}
	return next, true
}

// fireToolCallSync runs on_tool_call hooks as an argument rewriting chain.
// Every valid modify replaces the pending arguments and rebuilds the payload
// seen by later hooks; the final result carries only the last valid
// replacement. A block stops the chain immediately.
func (e *CommandEngine) fireToolCallSync(ctx context.Context, env Envelope, hooks []HookDef) (*Result, error) {
	data, _ := env.Data.(map[string]any)
	toolName, _ := data[DataKeyToolName].(string)
	var (
		modified   bool
		args       json.RawMessage
		dataDirty  bool
		input      hookInput
		inputReady bool
	)

	for _, h := range hooks {
		if dataDirty {
			env.Data = rebuildToolCallHookData(toolName, args, env.DeriveToolPaths)
			dataDirty = false
		}
		if ok, reason := shouldRunHook(h, env); !ok {
			logHook(h, env, statusSkipped, "", 0, reason, nil)
			continue
		}
		if !inputReady {
			input = marshalHookInput(env)
			inputReady = true
		}

		output, duration, timedOut, err := executeHookWithInput(ctx, h, env, input)
		if err != nil {
			status := statusFailed
			if timedOut {
				status = statusTimedOut
			}
			logHook(h, env, status, "", duration, "", err)
			continue
		}

		result, parseErr := parseToolCallSyncResult(output)
		if parseErr != nil {
			logHook(h, env, statusFailed, "", duration, "", parseErr)
			continue
		}
		logHook(h, env, statusExecuted, result.Action, duration, "", nil)

		switch result.Action {
		case ActionBlock:
			return &Result{Action: ActionBlock, Message: result.Message}, nil
		case ActionModify:
			modified = true
			args = append(json.RawMessage(nil), result.Args...)
			dataDirty = true
			inputReady = false
		case "", ActionContinue:
		default:
			log.Warnf("unknown hook action, treating as continue point=%v hook_name=%v action=%v", env.Point, h.Name, result.Action)
		}
	}

	if modified {
		return &Result{Action: ActionModify, Data: map[string]any{"args": args}}, nil
	}
	return &Result{Action: ActionContinue}, nil
}

// rebuildToolCallHookData starts from runtime-owned fields only. Anything a
// hook returned besides data.args (metadata, stale path/paths) is discarded,
// and paths are derived lazily from the replacement arguments.
func rebuildToolCallHookData(toolName string, args json.RawMessage, derivePaths func(json.RawMessage) []string) map[string]any {
	data := map[string]any{
		DataKeyToolName: toolName,
		"args":          append(json.RawMessage(nil), args...),
	}
	if derivePaths != nil {
		if paths := derivePaths(args); len(paths) > 0 {
			data["paths"] = append([]string(nil), paths...)
			data["path"] = paths[0]
		}
	}
	return data
}

func (e *CommandEngine) fireObserver(ctx context.Context, env Envelope, hooks []HookDef) {
	var input hookInput
	inputReady := false
	for _, h := range hooks {
		if ok, reason := shouldRunHook(h, env); !ok {
			logHook(h, env, statusSkipped, "", 0, reason, nil)
			continue
		}
		if !inputReady {
			input = marshalHookInput(env)
			inputReady = true
		}

		output, duration, timedOut, err := executeHookWithInput(ctx, h, env, input)
		if err != nil {
			status := statusFailed
			if timedOut {
				status = statusTimedOut
			}
			logHook(h, env, status, "", duration, "", err)
			continue
		}

		trimmed := strings.TrimSpace(string(output))
		logHook(h, env, statusExecuted, trimmed, duration, "", nil)
	}
}

func (e *CommandEngine) runAutomationHook(ctx context.Context, env Envelope, h HookDef, input hookInput) (AutomationJobResult, error) {
	retries := h.RetryOnFailure
	for attempt := 0; ; attempt++ {
		output, duration, timedOut, err := executeHookWithInput(ctx, h, env, input)
		if err != nil {
			status := statusFailed
			if timedOut {
				status = statusTimedOut
			}
			logHook(h, env, status, "", duration, "", err)
			if attempt >= retries {
				return AutomationJobResult{}, err
			}
			delay := time.Duration(h.RetryDelayMS) * time.Millisecond
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return AutomationJobResult{}, ctx.Err()
				}
			}
			continue
		}

		result, parseErr := parseAutomationResult(output)
		if parseErr != nil {
			logHook(h, env, statusFailed, "", duration, "", parseErr)
			return AutomationJobResult{}, parseErr
		}
		logHook(h, env, statusExecuted, result.Status, duration, "", nil)
		return AutomationJobResult{Hook: normalizeHookDefaults(h), Result: result}, nil
	}
}

func pointCategory(point string) category {
	switch point {
	case OnToolCall, OnBeforeLLMCall, OnBeforeToolResultAppend:
		return categorySync
	case OnToolBatchComplete:
		return categoryAutomation
	default:
		return categoryObserver
	}
}

func parseSyncResult(output []byte) (*Result, error) {
	output = bytes.TrimSpace(output)
	if len(output) == 0 {
		return &Result{Action: ActionContinue}, nil
	}

	var result Result
	if err := json.Unmarshal(output, &result); err != nil {
		return nil, fmt.Errorf("parse hook sync result: %w", err)
	}
	if result.Action == "" {
		result.Action = ActionContinue
	}
	return &result, nil
}

type rawToolCallHookResult struct {
	Action  string          `json:"action"`
	Message string          `json:"message,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type toolCallHookResult struct {
	Action  string
	Message string
	Args    json.RawMessage
}

func parseToolCallSyncResult(output []byte) (*toolCallHookResult, error) {
	output = bytes.TrimSpace(output)
	if len(output) == 0 {
		return &toolCallHookResult{Action: ActionContinue}, nil
	}

	var raw rawToolCallHookResult
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, fmt.Errorf("parse hook sync result: %w", err)
	}
	action := raw.Action
	if action == "" {
		action = ActionContinue
	}
	result := &toolCallHookResult{Action: action, Message: raw.Message}
	if action != ActionModify {
		return result, nil
	}
	args, err := parseToolCallModifyArgs(raw.Data)
	if err != nil {
		return nil, err
	}
	result.Args = args
	return result, nil
}

func parseToolCallModifyArgs(data json.RawMessage) (json.RawMessage, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return nil, fmt.Errorf("hook %s result data.args must be a JSON object", ActionModify)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("parse hook %s data: %w", ActionModify, err)
	}
	rawArgs, ok := payload["args"]
	if !ok {
		return nil, fmt.Errorf("hook %s result missing data.args object", ActionModify)
	}
	args := bytes.TrimSpace(rawArgs)
	if len(args) == 0 || args[0] != '{' {
		return nil, fmt.Errorf("hook %s result data.args must be a JSON object", ActionModify)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(args, &object); err != nil {
		return nil, fmt.Errorf("parse hook %s data.args: %w", ActionModify, err)
	}
	return append(json.RawMessage(nil), args...), nil
}

func parseAutomationResult(output []byte) (AutomationResult, error) {
	output = bytes.TrimSpace(output)
	if len(output) == 0 {
		return AutomationResult{
			Status:   AutomationStatusSuccess,
			Severity: "info",
		}, nil
	}

	var result AutomationResult
	if err := json.Unmarshal(output, &result); err != nil {
		return AutomationResult{}, fmt.Errorf("parse automation hook result: %w", err)
	}
	if result.Status == "" {
		result.Status = AutomationStatusSuccess
	}
	if result.Severity == "" {
		if result.Status == AutomationStatusFailed {
			result.Severity = "error"
		} else {
			result.Severity = "info"
		}
	}
	return result, nil
}

func normalizeHookDefaults(h HookDef) HookDef {
	if h.Name == "" {
		h.Name = h.Point
	}
	if h.Join == "" {
		h.Join = JoinBackground
	}
	if h.ResultFormat == "" {
		h.ResultFormat = ResultFormatSummary
	}
	if h.MaxResultLines <= 0 {
		h.MaxResultLines = DefaultMaxResultLines
	}
	if h.MaxResultBytes <= 0 {
		h.MaxResultBytes = DefaultMaxResultBytes
	}
	return h
}

func normalizeJoin(join string) string {
	if join == JoinBeforeNextLLM {
		return JoinBeforeNextLLM
	}
	return JoinBackground
}

type hookOutputBuffer struct {
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func (b *hookOutputBuffer) Write(p []byte) (int, error) {
	if b == nil {
		return len(p), nil
	}
	remaining := b.maxBytes - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *hookOutputBuffer) Bytes() []byte {
	if b == nil {
		return nil
	}
	return b.buf.Bytes()
}

func (b *hookOutputBuffer) String() string {
	if b == nil {
		return ""
	}
	return b.buf.String()
}

func (b *hookOutputBuffer) Truncated() bool {
	return b != nil && b.truncated
}

// hookInput is a marshaled envelope shared by the hooks of one event. The
// envelope is identical for every hook at that point, so re-marshaling it per
// hook (and per automation retry) only burns CPU.
type hookInput struct {
	json []byte
	err  error
}

func marshalHookInput(env Envelope) hookInput {
	data, err := jsonx.Marshal(env)
	return hookInput{json: data, err: err}
}

func executeHookWithInput(ctx context.Context, h HookDef, env Envelope, input hookInput) ([]byte, time.Duration, bool, error) {
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	hookCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	cmd, err := buildCommand(hookCtx, h.Command)
	if err != nil {
		return nil, 0, false, err
	}
	if env.ProjectRoot != "" {
		cmd.Dir = env.ProjectRoot
	}
	cmd.Env = identity.FilterOSC7577TokenEnvironment(append(os.Environ(), buildHookEnv(env, h)...))

	if input.err != nil {
		return nil, 0, false, fmt.Errorf("marshal hook envelope: %w", input.err)
	}
	cmd.Stdin = bytes.NewReader(input.json)

	stdout := &hookOutputBuffer{maxBytes: MaxHookOutputBytes}
	stderr := &hookOutputBuffer{maxBytes: MaxHookOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	runErr := cmd.Run()
	duration := time.Since(start)
	timedOut := errors.Is(hookCtx.Err(), context.DeadlineExceeded)
	if runErr != nil {
		stderrText := strings.TrimSpace(stderr.String())
		if stderr.Truncated() {
			stderrText += fmt.Sprintf("\n[stderr truncated at %d bytes]", MaxHookOutputBytes)
		}
		if stdout.Truncated() {
			stderrText += fmt.Sprintf("\n[stdout truncated at %d bytes]", MaxHookOutputBytes)
		}
		return stdout.Bytes(), duration, timedOut, fmt.Errorf("hook %q failed: %w (stderr: %s)",
			h.Name, runErr, stderrText)
	}
	if env.Point == OnToolCall && stdout.Truncated() {
		return stdout.Bytes(), duration, false, fmt.Errorf("hook %q stdout truncated at %d bytes", h.Name, MaxHookOutputBytes)
	}
	return stdout.Bytes(), duration, false, nil
}

func buildCommand(ctx context.Context, cmdSpec Command) (*exec.Cmd, error) {
	if len(cmdSpec.Args) > 0 {
		return exec.CommandContext(ctx, cmdSpec.Args[0], cmdSpec.Args[1:]...), nil
	}
	if cmdSpec.Shell != "" {
		return exec.CommandContext(ctx, "sh", "-c", cmdSpec.Shell), nil
	}
	return nil, fmt.Errorf("hook command is empty")
}

func buildHookEnv(env Envelope, h HookDef) []string {
	var vars []string
	add := func(key, value string) {
		if value == "" {
			return
		}
		vars = append(vars, key+"="+value)
	}

	add("CHORD_HOOK_POINT", env.Point)
	add("CHORD_HOOK_SESSION_ID", env.SessionID)
	if env.TurnID > 0 {
		add("CHORD_HOOK_TURN_ID", strconv.FormatUint(env.TurnID, 10))
	}
	add("CHORD_HOOK_AGENT_ID", env.AgentID)
	add("CHORD_HOOK_AGENT_KIND", env.AgentKind)
	add("CHORD_HOOK_PROJECT_ROOT", env.ProjectRoot)
	add("CHORD_HOOK_SELECTED_MODEL", env.SelectedModel)
	add("CHORD_HOOK_RUNNING_MODEL", env.RunningModel)

	data, _ := env.Data.(map[string]any)
	if toolName, _ := data[DataKeyToolName].(string); toolName != "" {
		add("CHORD_HOOK_TOOL_NAME", toolName)
	}
	if timeoutMS, ok := intValue(data["timeout_ms"]); ok {
		add("CHORD_HOOK_TIMEOUT_MS", strconv.Itoa(timeoutMS))
	}
	if errorKind, _ := data["error_kind"].(string); errorKind != "" {
		add("CHORD_HOOK_ERROR_KIND", errorKind)
	}

	for key, value := range h.Environment {
		add(key, value)
	}
	return vars
}

func shouldRunHook(h HookDef, env Envelope) (bool, string) {
	h = normalizeHookDefaults(h)
	if len(h.Tools) > 0 && !matchesToolFilter(h.Tools, env) {
		return false, "tool_filter"
	}
	if len(h.Paths) > 0 && !matchesPathFilter(h.Paths, env) {
		return false, "path_filter"
	}
	if len(h.Agents) > 0 && !matchesStringPatterns(h.Agents, env.AgentID) {
		return false, "agent_filter"
	}
	if len(h.AgentKinds) > 0 && !containsString(h.AgentKinds, env.AgentKind) {
		return false, "agent_filter"
	}
	if len(h.Models) > 0 && !matchesModelFilter(h.Models, env) {
		return false, "model_filter"
	}
	if h.MinChangedFiles > 0 && changedFileCount(env) < h.MinChangedFiles {
		return false, "path_filter"
	}
	if h.OnlyOnError && !hasError(env) {
		return false, "only_on_error"
	}
	return true, ""
}

func matchesToolFilter(filters []string, env Envelope) bool {
	data, _ := env.Data.(map[string]any)
	if toolName, _ := data[DataKeyToolName].(string); toolName != "" {
		return containsString(filters, toolName)
	}

	for _, tc := range toolCallsFromData(data) {
		if containsString(filters, tc.ToolName) {
			return true
		}
	}
	return false
}

func matchesPathFilter(filters []string, env Envelope) bool {
	data, _ := env.Data.(map[string]any)
	var candidates []string
	appendCandidate := func(path string) {
		if path == "" {
			return
		}
		candidates = append(candidates, normalizePath(path))
		// Tool payloads may carry resolved absolute paths (FileState-derived);
		// also offer the project-relative form so root-relative glob filters
		// like "src/**/*.go" keep matching.
		if rel := projectRelativePath(env.ProjectRoot, path); rel != "" {
			candidates = append(candidates, rel)
		}
	}

	if path, _ := data["path"].(string); path != "" {
		appendCandidate(path)
	}
	for _, path := range pathsFromData(data) {
		appendCandidate(path)
	}
	for _, changed := range changedFilesFromData(data) {
		appendCandidate(changed.Path)
	}

	for _, candidate := range candidates {
		for _, pattern := range filters {
			matched, err := doublestar.Match(pattern, candidate)
			if err == nil && matched {
				return true
			}
		}
	}
	return false
}

func matchesModelFilter(filters []string, env Envelope) bool {
	for _, filter := range filters {
		matchedSelected, _ := doublestar.Match(filter, env.SelectedModel)
		matchedRunning, _ := doublestar.Match(filter, env.RunningModel)
		if matchedSelected || matchedRunning {
			return true
		}
	}
	return false
}

func matchesStringPatterns(patterns []string, value string) bool {
	for _, pattern := range patterns {
		matched, err := doublestar.Match(pattern, value)
		if err == nil && matched {
			return true
		}
	}
	return false
}

func changedFileCount(env Envelope) int {
	data, _ := env.Data.(map[string]any)
	return len(changedFilesFromData(data))
}

func hasError(env Envelope) bool {
	data, _ := env.Data.(map[string]any)
	if errText, _ := data["error"].(string); strings.TrimSpace(errText) != "" {
		return true
	}
	for _, tc := range toolCallsFromData(data) {
		if strings.TrimSpace(tc.Error) != "" {
			return true
		}
	}
	return false
}

type toolCallFilterItem struct {
	ToolName string
	Error    string
}

type changedFileFilterItem struct {
	Path string
}

func toolCallsFromData(data map[string]any) []toolCallFilterItem {
	raw, ok := data["tool_calls"].([]any)
	if !ok {
		return nil
	}

	items := make([]toolCallFilterItem, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m[DataKeyToolName].(string)
		errText, _ := m["error"].(string)
		items = append(items, toolCallFilterItem{ToolName: name, Error: errText})
	}
	return items
}

func changedFilesFromData(data map[string]any) []changedFileFilterItem {
	raw, ok := data["changed_files"].([]any)
	if !ok {
		return nil
	}

	items := make([]changedFileFilterItem, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		path, _ := m["path"].(string)
		items = append(items, changedFileFilterItem{Path: path})
	}
	return items
}

func pathsFromData(data map[string]any) []string {
	switch raw := data["paths"].(type) {
	case []string:
		out := make([]string, 0, len(raw))
		for _, path := range raw {
			path = strings.TrimSpace(path)
			if path == "" {
				continue
			}
			out = append(out, path)
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			path, _ := item.(string)
			path = strings.TrimSpace(path)
			if path == "" {
				continue
			}
			out = append(out, path)
		}
		return out
	default:
		return nil
	}
}

func normalizePath(path string) string {
	return filepath.ToSlash(path)
}

// projectRelativePath returns the project-relative slash form of an absolute
// path under root, or "" when the path is relative, outside root, or root is
// unknown.
func projectRelativePath(root, path string) string {
	if root == "" || !filepath.IsAbs(path) {
		return ""
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	return rel
}

func containsString(list []string, target string) bool {
	return slices.Contains(list, target)
}

func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func logHook(h HookDef, env Envelope, status string, action string, duration time.Duration, skippedReason string, err error) {
	attrs := []any{
		"point", env.Point,
		"hook_name", h.Name,
		"command_mode", h.Command.mode(),
		"duration_ms", duration.Milliseconds(),
		"action", action,
		"status", status,
		"skipped_reason", skippedReason,
		"agent_id", env.AgentID,
		"turn_id", env.TurnID,
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}

	switch status {
	case statusFailed, statusTimedOut:
		log.Warnf("hook execution %v", attrs)
	case statusSkipped:
		if hookDebugEnabled() {
			log.Debugf("hook execution %v", attrs)
		}
	default:
		log.Debugf("hook execution %v", attrs)
	}
}

func hookDebugEnabled() bool {
	return os.Getenv("CHORD_HOOK_DEBUG") == "1"
}
