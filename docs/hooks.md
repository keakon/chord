# Hooks

<!-- description: Run external commands at Chord lifecycle events such as before a tool call, after an LLM response, or when an agent goes idle. -->

Hooks let you run external commands at well-defined points in Chord's lifecycle: when a tool is about to run, when an LLM call returns, when an agent goes idle, etc. They are useful for notifications, auditing, automation gates, and post-batch checks.

This page is the complete reference. For higher-level usage advice, see [Customization](./customization.md).

## How a hook runs

When a registered point fires, Chord:

1. **Spawns the configured command** (either a `shell` line or an `argv` list).
2. **Sends a JSON envelope on stdin** (see [Envelope](#envelope)).
3. **Sets a small set of `CHORD_HOOK_*` environment variables** (see [Env vars](#environment-variables)).
4. **Sets the working directory to the session's working directory** — the checkout the session is running in, which is the worktree when the session is working in one.
5. **Reads the hook's stdout** as either a sync result, an automation result, or ignored output (depending on the point's category).
6. **Enforces a timeout** (default 30 seconds; configurable per hook).

Hook stdout that is not valid JSON is treated as a parse failure and the hook is logged as `failed`. Hooks that exit non-zero are logged as `failed`. Failures **never crash** Chord. A sync hook that fails, times out, or prints invalid JSON lets the action continue, so use [permission rules](./permissions-and-safety.md) for limits that must hold.

## Hook categories

Chord groups the 16 trigger points into three categories that decide what the hook can return:

| Category       | Points                                                                       | Behavior                                                                                              |
| -------------- | ---------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------- |
| **sync**       | `on_tool_call`, `on_before_llm_call`, `on_before_tool_result_append`         | Synchronous interceptor. Stdout JSON `{"action": "continue\|block\|modify", "message": "...", "data": {...}}`. `block` aborts the action; `modify` replaces the data flowing downstream. |
| **automation** | `on_tool_batch_complete`                                                     | Async background task. Stdout JSON `{"status": "...", "summary": "...", "body": "...", "severity": "...", "append_context": bool, "notify": bool}`. Result can be joined into the next context, optionally. |
| **observer**   | All other points (`on_idle`, `on_session_start`, `on_after_llm_call`, `on_task_start`, ...)   | Stdout is logged as a plain string, but cannot block or modify. Pure side-effect.                      |

## Trigger points

| Point                            | Category    | When it fires                                                                                       | Common `data` fields                                                |
| -------------------------------- | ----------- | --------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------- |
| `on_session_start`               | observer    | A session is created or resumed                                                                     | `{}` |
| `on_session_end`                 | observer    | A session is closed cleanly                                                                         | `{}` |
| `on_before_llm_call`             | sync        | Just before a request is sent to the model                                                          | `model`, `message_count` |
| `on_after_llm_call`              | observer    | After a model response (and any retries) completes                                                  | `model`, `input_tokens`, `output_tokens`, `tool_calls` (count) |
| `on_tool_call`                   | sync        | Before a tool actually runs                                                                         | `tool_name`, `args`, `path` / `paths` (file tools) |
| `on_tool_result`                 | observer    | After a tool returns                                                                                | `tool_name`, `args`, `result`, `diff`, `error` (on failure) |
| `on_before_tool_result_append`   | sync        | Before a tool result is appended to context (last chance to redact / replace)                        | `tool_name`, `args`, `raw_result`, `display_result`, `context_result`, `error` |
| `on_tool_batch_complete`         | automation  | After a batch of tools in a turn completes (typical for editing batches)                             | `changed_files`, `tool_calls`                                       |
| `on_before_compress`             | observer    | Before context compaction runs                                                                      | `message_count`, `context_tokens`, `target_tokens`, `manual` |
| `on_after_compress`              | observer    | After context compaction finishes                                                                   | `message_count`, `context_tokens`, `manual`, `model`, `history_path`, `backup_path` |
| `on_idle`                        | observer    | Agent transitions to idle (turn finished, awaiting input)                                            | `{}` |
| `on_wait_confirm`                | observer    | A tool needs user confirmation (permission `ask`)                                                   | `tool_name`, `args_json`, `timeout_ms`, `needs_approval` |
| `on_wait_question`               | observer    | An agent starts waiting for answers to its questions | `tool_name`, `agent_id`, `task_id`, `questions` (each with `question_id`, `header`, `question`, `options`, `multiple`) |
| `on_agent_error`                 | observer    | An agent reports an error (LLM error, tool failure, etc.)                                           | `message`, `error_kind`, `source_agent_id` |
| `on_task_start`                  | observer    | A delegated task attempt starts (fresh admission, or a resume that reopens a settled task as a new attempt) | `task_id`, `attempt`, `agent_def_name`, `state`                     |
| `on_task_complete`               | observer    | A task attempt settles into a terminal outcome (`completed` / `failed` / `cancelled`)                | `task_id`, `outcome`, `summary`, `changed_files`                    |

The exact `data` fields can evolve. To stay future-proof, treat unknown fields as opaque and rely on the keys you actually need.

`project_root` is the session's working directory — the checkout the session runs in, which is the worktree when the session is working in one. It is not necessarily the repository's main checkout; use `git rev-parse --show-toplevel` inside the hook if you need the checkout root.

## Task lifecycle events

Chord emits each of these observer events at most once per task attempt:

| Point              | When it fires                                                                                                                                      |
| ------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `on_task_start`    | A task attempt is registered at admission: a fresh delegation is admitted, or a resume reopens a settled task as a new attempt. Resuming the same attempt never fires. |
| `on_task_complete` | A task attempt settles into a terminal outcome (`completed`, `failed` or `cancelled`) and the settlement is durably recorded for the first time during an active run (including online catch-up writes; never replayed). |

Delivery is best effort: each event runs the hook on a background goroutine bounded by the hook's own timeout, and nothing is retried or replayed. Delivery on process shutdown and command execution order across events are not guaranteed. When no hook is configured for a point, no external command is started.

The task binds its session and **owner** at admission. The envelope identifies that owner (the agent the work was delegated from, not the worker): `agent_id`/`agent_kind` are the main agent or the delegating SubAgent, `selected_model`/`running_model` come from the owner (falling back to the owner's persisted record when the owner is offline, or left empty if unavailable), and `turn_id` is the owner's turn at event time (unset when the event happens outside a turn, e.g. an expiry sweep of a parked task). The worker's identity lives in the payload.

`on_task_start` `data`:

| Field            | Type   | Meaning                                                                |
| ---------------- | ------ | ---------------------------------------------------------------------- |
| `task_id`        | string | Task identity                                                          |
| `attempt`        | number | The attempt that is starting (1 for a fresh delegation)                 |
| `agent_def_name` | string | Configured agent type the task runs as                                  |
| `task_desc`      | string | Delegation description, truncated at 2048 bytes                         |
| `depth`          | number | Delegation depth (1 = delegated directly by the main agent)             |
| `owner_agent_id` | string | Owner agent ID (empty when the main agent owns the task)                |
| `owner_task_id`  | string | Owner's task ID (empty when the main agent owns the task)               |
| `state`          | string | Task state at registration. It can be `idle`, for example on the first registration of an external task or when an internal task reopens. |
| `external`       | bool   | The task runs on an external coding-agent backend                       |

`on_task_complete` `data`:

| Field                               | Type        | Meaning                                                                            |
| ----------------------------------- | ----------- | ---------------------------------------------------------------------------------- |
| `task_id`                           | string      | Task identity                                                                       |
| `attempt`                           | number      | The attempt that settled                                                            |
| `agent_def_name`                    | string      | Configured agent type the task ran as                                               |
| `task_desc`                         | string      | Delegation description, truncated at 2048 bytes                                     |
| `depth`                             | number      | Delegation depth                                                                    |
| `owner_agent_id` / `owner_task_id`  | string      | Owner identity (empty when the main agent owns the task)                            |
| `outcome`                           | string      | Terminal outcome: `completed`, `failed` or `cancelled`                              |
| `summary`                           | string      | Settlement summary, truncated at 2048 bytes                                         |
| `changed_files`                     | list        | Runtime-observed changed files as `{"path": ...}` items (mirrors `actual_files_changed`) |
| `reported_files_changed`            | string list | The worker's self-reported files, first 50 entries                                  |
| `actual_files_changed`              | string list | The runtime-observed files, first 50 entries                                        |
| `reported_files_changed_truncated` / `actual_files_changed_truncated` | bool | `true` when the 50-entry cap dropped entries        |
| `file_attribution_incomplete`       | bool        | The runtime could not attribute every observed change to this task                  |
| `external`                          | bool        | The task ran on an external coding-agent backend                                    |

Filter behavior for these points:

- `agents`, `agent_kinds` and `models` match the envelope, i.e. the task's **owner**, not the worker.
- `paths` and `min_changed_files` operate on `changed_files` — the runtime observation, not the worker's self-report. `on_task_start` carries no files, so those filters never match it.
- `only_on_error` never matches: task payloads carry no `error` field.

## Envelope

Every hook receives this JSON document on stdin:

```json
{
  "point": "on_tool_call",
  "timestamp": "2026-05-08T12:00:00.000Z",
  "session_id": "20260508120000000",
  "turn_id": 7,
  "agent_id": "main",
  "agent_kind": "main",
  "project_root": "/path/to/project",
  "selected_model": "anthropic/claude-opus-5",
  "running_model": "anthropic/claude-opus-5",
  "data": {
    "tool_name": "shell",
    "args": { "command": "git status" }
  }
}
```

## Environment variables

In addition to stdin, Chord sets the following variables before exec'ing the hook command (empty values are not set):

| Variable                          | Source                          |
| --------------------------------- | ------------------------------- |
| `CHORD_HOOK_POINT`                | Envelope `point`                |
| `CHORD_HOOK_SESSION_ID`           | Envelope `session_id`           |
| `CHORD_HOOK_TURN_ID`              | Envelope `turn_id`              |
| `CHORD_HOOK_AGENT_ID`             | Envelope `agent_id`             |
| `CHORD_HOOK_AGENT_KIND`           | Envelope `agent_kind`           |
| `CHORD_HOOK_PROJECT_ROOT`         | Envelope `project_root`         |
| `CHORD_HOOK_SELECTED_MODEL`       | Envelope `selected_model`       |
| `CHORD_HOOK_RUNNING_MODEL`        | Envelope `running_model`        |
| `CHORD_HOOK_TOOL_NAME`            | Convenience: extracted from `data.tool_name` if present |
| `CHORD_HOOK_TIMEOUT_MS`           | Convenience: extracted from `data.timeout_ms` if present |
| `CHORD_HOOK_ERROR_KIND`           | Convenience: extracted from `data.error_kind` if present |

Anything you put under the hook's `environment:` map is also passed through verbatim.

## Stdout contracts

### Sync hooks

```json
{
  "action": "continue",
  "message": "optional human-readable note",
  "data": null
}
```

- `continue` (default if stdout is empty): let the action proceed.
- `block`: abort the action; `message` is shown to the user.
- `modify`: replace downstream data. Hooks at the same point run in configuration order, and each later hook sees the data as modified so far.
  - `on_tool_call`: return the complete new arguments as `{"args": {...}}`; other `data` fields are ignored. The tool runs with the final arguments, and they go through permission rules again, so a rewrite can still be denied or need confirmation. Later hooks match `tools` / `paths` filters against the new arguments.
  - `on_before_tool_result_append`: return `display_result` and/or `context_result` strings; other `data` fields are ignored.
  - `on_before_llm_call` does not support `modify`.
- `block` on `on_before_tool_result_append` only takes effect for `present`; for other tools it is ignored.

### Automation hooks (`on_tool_batch_complete`)

```json
{
  "status": "success",
  "summary": "linted 12 files, 0 issues",
  "body": "details...",
  "severity": "info",
  "append_context": false,
  "notify": false
}
```

- `status`: `success` or `failed`.
- `severity`: `info`, `warning`, `error`. Defaults to `info`, or `error` when `status == failed`.
- `append_context: true` requests Chord to feed the result into the next LLM call.
- `notify: true` surfaces the summary to the user.

### Observer hooks

Stdout is recorded in logs as a plain string. There is no schema: feel free to print whatever helps you debug.

## HookDef fields

```yaml
hooks:
  on_tool_call:
    - name: audit-shell
      command: ["./scripts/audit-shell.sh"]   # or a shell string: command: "./scripts/audit-shell.sh"
      timeout: 10                             # seconds; default 30
      tools: ["shell"]                         # glob match on tool name
      paths: ["src/**/*.go"]                  # glob match on relevant paths
      agents: ["main", "reviewer-*"]          # glob match on agent instance ID
      agent_kinds: ["main", "sub"]            # exact match
      models: ["anthropic/*"]                 # glob match on selected/running model
      min_changed_files: 0                    # only run if at least N files changed
      only_on_error: false                    # only run when there is an error in payload
      join: background                        # automation only: background | before_next_llm
      result: notify_only                     # automation only: ignore | notify_only | append_on_failure | always_append
      result_format: summary                  # automation only: summary | tail | full
      max_result_lines: 50                    # automation only
      max_result_bytes: 4096                  # automation only
      debounce_ms: 0
      concurrency: ""                         # serialize key
      retry_on_failure: 0
      retry_delay_ms: 0
      environment:
        AUDIT_LEVEL: strict                   # injected verbatim
```

Filters are AND-ed: a hook runs only if every populated filter matches.

## Examples

### 1. Notify on idle (observer)

```yaml
hooks:
  on_idle:
    - name: notify-idle
      command:
        - osascript
        - -e
        - 'display notification "Chord is idle" with title "Chord"'
```

The hook ignores stdout; the side effect is the notification.
`on_idle` runs only after the main agent, every SubAgent, and all automatic continuation queues are idle.

### 2. Block destructive shell commands (sync)

```yaml
hooks:
  on_tool_call:
    - name: deny-rm-rf
      tools: ["shell"]
      command: |
        # Read envelope, check the command, optionally block
        jq -e '.data.args.command | test("^rm -rf|^sudo")' >/dev/null \
          && echo '{"action":"block","message":"Destructive command blocked"}' \
          || echo '{"action":"continue"}'
```

`jq` reads the envelope from stdin; if the regex matches, the hook prints `{"action":"block",…}` and Chord aborts the call.

### 3. Run lint after edit batches (automation)

```yaml
hooks:
  on_tool_batch_complete:
    - name: golangci-lint
      tools: ["edit", "write", "delete"]
      paths: ["**/*.go"]
      min_changed_files: 1
      command: |
        status=success
        append_context=false
        out=$(golangci-lint run ./... 2>&1) || { status=failed; append_context=true; }
        cat <<JSON
        {
          "status": "$status",
          "summary": "golangci-lint",
          "body": $(jq -Rs . <<<"$out"),
          "append_context": $append_context
        }
        JSON
      result: append_on_failure
      result_format: tail
      max_result_lines: 80
      join: before_next_llm
```

When the lint fails, the truncated tail is appended to the next LLM context so the model can react.

### 4. Strip API keys from tool output (sync, modify)

```yaml
hooks:
  on_before_tool_result_append:
    - name: redact-keys
      tools: ["shell", "web_fetch", "read"]
      command: |
        jq '.data
          | {display_result, context_result}
          | map_values(gsub("sk-[A-Za-z0-9_-]{20,}"; "sk-REDACTED"))
          | {action: "modify", data: .}'
```

### 5. Forward task completions to CI (observer)

```yaml
hooks:
  on_task_complete:
    - name: ci-on-task-complete
      command: |
        envelope=$(cat)
        jq -n \
          --arg id "$(jq -r '.data.task_id' <<<"$envelope")" \
          --arg outcome "$(jq -r '.data.outcome' <<<"$envelope")" \
          --arg summary "$(jq -r '.data.summary' <<<"$envelope")" \
          '{task_id: $id, outcome: $outcome, summary: $summary}' \
          | curl -sS -X POST -H 'Content-Type: application/json' -d @- \
              "$TASK_WEBHOOK_URL"
      environment:
        TASK_WEBHOOK_URL: https://ci.example.invalid/hooks/chord
```

Every settled attempt persisted during an active run triggers the webhook (delivery on process shutdown is not guaranteed). Narrow it with filters if needed: `agent_kinds: ["main"]` keeps only tasks owned by the main agent, or `agents: ["reviewer-*"]` matches owner instance IDs for a delegating role.

## Debugging hooks

Each hook run is logged as `hook execution [...]` with the point, hook name, status, action, and duration; executed runs are logged at debug level, failures and timeouts as warnings. Set `CHORD_HOOK_DEBUG=1` to also log hooks skipped by their filters. See [Environment variables](./environment.md#development-and-debugging).

When a hook misbehaves:

1. Search `chord.log` for `hook execution` lines with `status failed` or `status timed_out`.
2. Run the command manually with the same envelope on stdin to reproduce.
3. Verify the JSON output is valid (`echo "$out" | jq .`).

## Related

- [Customization](./customization.md): higher-level recipes
- [Configuration & Auth](./configuration.md): full `config.yaml` schema
- [Environment variables](./environment.md): `CHORD_HOOK_DEBUG`
- [Permissions & Safety](./permissions-and-safety.md): when to use hooks vs permission rules
