# External coding-agent subagents

Only subagents may use an external coding agent. The main agent always uses Chord's internal runtime. Chord owns task records, mailboxes, permission decisions, and completion envelopes, and saves conversation and tool history alongside the external transcript.

Supported backends are Claude Code's `stream-json` mode and Google Antigravity CLI's ACP mode.

## Requirements

- Install the CLI for the backend you use and sign in, or provide supported API credentials through `backend.env`.
- Supported platforms are Linux and macOS. The process runs in the subagent's working directory; each worker's process group belongs to a dedicated supervisor process, and Chord keeps only the business pipes. Other Unix systems lack the process start token needed for crash-recovery receipts.
- The Claude Code adapter targets the `stream-json` protocol, not one pinned release; no version is checked or gated at launch.
- The Antigravity adapter starts `agy acp --stdio` and forwards configured `launch_args` and `env` overrides directly to the CLI.

## Configuration

Create a `mode: subagent` file with a `backend` block in `~/.config/chord/agents/`. Project definitions in `.chord/agents/` override global definitions with the same name.

```markdown
---
name: claude-reviewer
description: Runs a review in an external Claude Code session.
mode: subagent
backend:
  kind: claude-code
  command: claude
  launch_args:
    - --model
    - <model>
permission:
  "*": deny
  read: allow
  grep: allow
  glob: allow
  question: allow
  shell:
    "*": ask
    "git status --short --branch": allow
    "git diff --stat": allow
---

You are a review subagent. Report findings with file paths and line numbers.
```

Replace `<model>` with your model, or omit `--model`. The Markdown body and `prompt_append` are appended as system instructions through initialization, preserving Claude's default prompt. No task input is sent before initialization succeeds.

Antigravity uses the official ACP command:

```markdown
---
name: agy-reviewer
description: Runs a review in an Antigravity CLI session.
mode: subagent
backend:
  kind: antigravity
  launch_args:
    - --sandbox
  env:
    GEMINI_API_KEY: ${GEMINI_API_KEY}
permission:
  "*": deny
  read: allow
  grep: allow
  glob: allow
  shell:
    "*": ask
    "git status --short --branch": allow
---

Review the repository and report findings with file paths and line numbers.
```

Chord starts `agy acp --stdio`; set `command` to the `agy` executable, not to an arbitrary ACP server. `--agent <name>` selects an Antigravity agent and `--sandbox` enables its sandbox. Omit either option to use the CLI default. The example passes `GEMINI_API_KEY` from Chord's environment; ACP authenticates with the `gemini-api-key` method. Google Cloud Agent Platform uses the `agent-platform` method with ADC, `GOOGLE_CLOUD_PROJECT`, and `GOOGLE_CLOUD_LOCATION`.

ACP has no system-prompt field. Chord sends the agent Markdown body and `prompt_append` as a clearly marked `Agent instructions` prefix in the first user prompt, followed by the task text. These instructions have user-message priority and are not a security boundary. Resuming an ACP session does not send the prefix again.

### Backend fields

| Field | Meaning |
| --- | --- |
| `kind` | Backend adapter: `claude-code` or `antigravity`. |
| `command` | CLI executable. Defaults to `claude` or `agy` for the selected backend and resolves through `PATH`. |
| `launch_args` | Additional CLI options passed as an array without shell parsing. |
| `env` | Environment variable overrides passed to the external CLI. Values support `${VAR}` expansion from Chord's environment; expanded credentials are not persisted. |

External CLI processes inherit only `PATH`, `HOME`, temporary-directory variables, locale settings, proxy settings, and CA certificate paths. Other parent environment variables are not passed through automatically; add any needed variables explicitly under `backend.env`.

External backends cannot declare `model_pools`, `mcp`, `prompt_preset`, `variant`, `temperature`, or `max_tokens`.

### Claude Code reserved arguments

Chord owns the protocol, session identity, and permission channel:

```text
-p --output-format stream-json --verbose --input-format stream-json
[--session-id <uuid> | --resume <uuid>] --permission-prompt-tool stdio
--permission-mode default --safe-mode --restricted
--setting-sources "" --strict-mcp-config --mcp-config <empty or private SDK MCP server>
[--allowedTools mcp__chord__notify]
--tools <managed tools> --settings <managed settings JSON>
```

Additional `launch_args` (such as `--model`, `--effort`, `--max-turns`, `--max-budget-usd`, `--include-partial-messages`, `--replay-user-messages`, or `--disallowedTools` / `--disallowed-tools`) are appended after Chord's reserved flags and passed through to the CLI. User `--disallowedTools` / `--disallowed-tools` entries are merged with role-derived prohibitions and cannot remove them. User-configured `backend.env` entries are passed through as overrides.

For Antigravity, Chord starts `agy acp --stdio` followed by any user `launch_args` (such as `--agent <name>`, `--sandbox`, or `--disable-telemetry`), and passes `backend.env` overrides to the CLI. Chord does not validate whether third-party CLI flags or environment variables are accepted by the target CLI.

Google's [Antigravity FAQ](https://antigravity.google/docs/faq/) and [Additional Terms](https://antigravity.google/terms/) permit running the unmodified CLI through supported ACP or headless interfaces as a tool or subagent. The CLI handles its own authentication; Chord does not extract or forward its OAuth credentials.

Choose one explicit ACP credential route at a time. Setting both `GEMINI_API_KEY` and the complete Agent Platform pair (`GOOGLE_CLOUD_PROJECT` plus `GOOGLE_CLOUD_LOCATION`) is rejected as ambiguous. With neither route set, ACP uses authentication managed by the CLI.

When the worker role keeps `notify` enabled, Chord registers one private SDK MCP server named `chord` and exposes `mcp__chord__notify`; `--allowedTools mcp__chord__notify` preapproves exactly that tool. Claude Code sends the MCP JSON-RPC requests over the existing stream-json control channel, so Chord serves them in-process: there is no child MCP process, socket, or port. Safe mode still loads SDK MCP servers declared through `--mcp-config`; it skips user and project MCP servers and the other customizations. `--bare` is not used because it disables OAuth and keychain authentication. A call becomes a report-only notice in the owner mailbox. `kind: notice` is non-blocking; `kind: decision` raises delivery priority and shows a warning toast, but the worker keeps running. The final task result still belongs in the worker's closing answer. If the role disables `notify`, both the server and the allow rule are omitted. No other MCP server is loaded.

## Permissions

### Claude Code

Every `can_use_tool` request is translated into Chord's tool names and arguments, then evaluated against the worker role's ruleset:

- `allow`: Chord answers without a prompt.
- `deny`: Chord denies execution and saves a terminal tool record.
- `ask`: a confirmation is bound to the subagent. Timeout, cancellation, or persistence failure does not approve execution. A request left unanswered for five minutes is denied. Edited arguments require a new external tool request.

Path rules apply to file tools, including NotebookEdit's `notebook_path`. Nest the path pattern under the tool name; a top-level key is always matched against the tool name, not its arguments. For example:

```yaml
permission:
  "*": deny
  NotebookEdit:
    "notes/*.ipynb": allow
```

This allows NotebookEdit only for notebooks under `notes/`, matching the same paths as an Edit rule. A `question` rule that resolves to `ask` is treated as `allow`: the question UI itself is the confirmation.

The managed set contains Read, Edit, Write, NotebookEdit, Bash, Glob, Grep, WebFetch, WebSearch, TodoWrite, Agent, AskUserQuestion, and ExitPlanMode. Claude's `Task` spelling is accepted as an alias for `Agent`. The private `mcp__chord__notify` tool maps to Chord's `notify` card and is the only tool preapproved through `--allowedTools`; its handler refuses a call after the worker starts settling. Other unmapped tools require an explicit role rule using their original name; wildcard `allow` does not allow them. `AskUserQuestion` uses Chord's question UI, answers up to four questions per call, and returns the answers to Claude. `ExitPlanMode` asks the user only when the role ruleset resolves it to allow or ask, and it does not switch Chord's main role; a rule that denies it, or an allowlist with no rule naming it, hides the tool instead. In `default` permission mode Claude may reject it as unavailable before any host authorization.

A tool the role ruleset disables is passed to the CLI through `--disallowedTools`, so it never appears in Claude's own tool list; the calls that remain are still gated one by one. That decision follows the normal rule matching order: Chord hides a tool when the last rule matching its name is a wildcard deny, so a deny rule carrying a specific path pattern does not hide it. A wildcard `deny` fallback therefore belongs before the specific rules that re-enable tools, as in the example above.

Claude can also reject a tool on its own side before requesting host authorization — some tools are unavailable in the CLI's own managed mode. Chord does not bypass these restrictions.

Chord disables project and user customization, hooks, user/project/plugin MCP servers, plugins, sandbox auto-approval, and Claude Code's auto memory; the only MCP server in the process is Chord's private notify bridge. Apart from that in-process notify bridge, authorization depends on the CLI requesting `can_use_tool` before execution. Detecting an unauthorized result afterward cannot prove that no side effect occurred. The command and administrator policy remain trusted boundaries; role permissions are not an operating-system sandbox. Shell rules use last-match precedence: `git *` is not read-only, and `go test` executes repository code.

### Antigravity ACP

Chord evaluates Antigravity's ACP permission requests against the worker role. `run_command`, `read_file`, `write_file`, and `edit_file` map to Chord's `shell`, `read`, `write`, and `edit` permission rules. Unknown tool names and requests with unsupported argument semantics are denied.

Antigravity can also approve or deny a tool call under its own CLI policy without sending Chord a permission request. Chord cannot intercept those calls; configure the Antigravity agent and sandbox accordingly. Chord role permissions do not replace Antigravity's policy or an operating-system sandbox.

If Antigravity reports execution that Chord cannot verify, the task fails and the call is marked as an unknown outcome. Check the external state before retrying.

## Quota and credentials

| Route | Do | Do not |
| --- | --- | --- |
| CLI login (`claude auth login`) | Keep the normal HOME and login credentials. | Override login with an empty API key or change HOME. |
| API key | Set an `ANTHROPIC_API_KEY` for the intended Console organization. | Store plaintext keys in agent files or use Chord options to select a quota. |
| Antigravity CLI login | Use the CLI's normal sign-in. ACP uses the credentials managed by the unmodified CLI. | Extract or forward OAuth credentials outside the CLI. |
| Gemini API key | Set `GEMINI_API_KEY`; ACP uses the `gemini-api-key` authentication method. | Store plaintext keys in agent files or configure a custom model endpoint. |
| Google Cloud Agent Platform | Configure ADC and set `GOOGLE_CLOUD_PROJECT` and `GOOGLE_CLOUD_LOCATION`; ACP uses the `agent-platform` method. | Use Chord to combine account entitlements. |

Credential eligibility, quota, and billing follow the account's current policy. Chord does not provide quota or guarantee that credential routes can be combined. Check authentication and usage in the CLI and account console.

## Recipes

Read-only review:

```yaml
backend:
  launch_args:
    - --disallowedTools
    - Edit,Write
permission:
  "*": deny
  read: allow
  grep: allow
  shell:
    "*": ask
    "git status --short --branch": allow
    "git diff --stat": allow
```

Bounded batch runs:

```yaml
backend:
  launch_args:
    - --max-turns
    - "30"
    - --max-budget-usd
    - "5"
```

## Differences from native subagents

- The external model call does not use Chord model pools or key rotation and does not produce Chord usage statistics. While you view the worker, the info panel shows a BACKEND section naming the backend kind (for example, `claude-code`) in place of MODEL, and hides USAGE, TIME, SKILLS, LSP, and MCP — the last two describe Chord's own integrations, while the external CLI manages its own — and the status bar omits its model, tier, and usage pills; `/models` reports that model pools do not apply to external agents. The sidebar marks the worker's name with an `[external]` suffix and shows the usage the CLI reports — cumulative tokens and, when the CLI prices the login, a cost — under the name; the count spans follow-up attempts and survives session restore. While the worker runs, the status bar follows its real phase (preparing, waiting for the first token, streaming, executing a tool) instead of timing the message you sent.
- Chord sends `interrupt`, closes input, and gives the CLI a short grace period to flush its transcript and exit before terminating the process group. Existing changes are not rolled back; tools without a receipt show an unknown outcome.
- If process-group cleanup cannot be proven within the stop budget, the task fails and releases its runtime slot, but resume remains refused. Runtime limits count Chord's admitted workers, not possible residual processes.
- Every external worker is backed by a dedicated supervisor process that owns its process group. If Chord is forcibly killed, the supervisor sees the lifecycle channel close and tears that group down, leaving a lifecycle receipt named after the run under `external-supervisor/` in the state directory. The supervisor writes a receipt for every run that reaches the launch step, including runs Chord settled itself: reading the exit report does not prove Chord persisted it. A run that ended before that step leaves no receipt — either the supervisor never received a start request, or a shutdown signal arrived in the launch window — and a missing receipt keeps resume refused. Receipts older than 30 days are pruned. If Chord and the supervisor are killed together nothing guarantees cleanup, so the receipt may be missing or may describe a run that never proved cleanup. Resume does not clean up orphaned processes; it only accepts the receipt of the exact run the task last launched.
- Quitting Chord while an external worker is still running waits only briefly for the stop sequence; the supervisor finishes the teardown after Chord exits. Unsettled tasks appear as interrupted at the next startup; already recorded terminal outcomes are preserved.
- Pause is not supported. Stop and restart the task instead.
- Cancelling a worker appends an expanded `AGENT CANCELLED` card to its transcript. The card survives session restore, records the actor and reason, and stays out of requests to the external CLI.
- Switching sessions, starting plan execution, or taking over a paused session stops live external workers first and waits for them to settle; the old task is recorded as cancelled and is not resumed automatically in the new session.
- Only one input runs at a time. Incoming messages are durably queued; when the backend supports resume, messages received after sealing run in a new attempt on the same task after the old process exits and settles. Targeted messages to completed or failed tasks resume the existing session when supported. Cancelled tasks must be delegated again: nothing revives them automatically, and inputs that had not started at cancellation are dropped, with the cancellation notice reporting how many were not run. A follow-up that is only queued for the next attempt reports `Message queued for the next attempt` instead of leaving the input marked in flight, and a rejected follow-up shows the error and clears that state. External tasks also reject context-only appends. A follow-up sent while the session is paused is refused; resume the session before sending it.
- If Antigravity ACP does not advertise session resume, messages sent while the current session is active can continue in that session. After it ends, follow-ups are rejected; delegate a new task instead. A new task does not inherit the previous remote conversation or tool results, which remain in the original task's history.
- Hooks, skills, and compaction do not apply to the external process. Result contracts do. For Claude Code, Chord includes a declared `result_schema` in the initialization instructions. For Antigravity ACP, Chord includes it in the `Agent instructions` prefix of the first user prompt for each new session; a resumed session does not receive the prefix again. In both backends, the final answer must be a single JSON object satisfying the schema. An answer that is not a JSON object, or that misses what the schema requires, fails the task with the violations named.
- Deleting a Chord session does not delete the external session transcript under your home directory; Chord lists the pinned session ids it leaves behind.
- External subagents accept text input only, not images or PDFs.
- Resume requires an existing external session, proven old-process termination, no input with an unknown outcome, and unchanged command, arguments, environment keys, role instructions, and a working directory that still exists with the same binding. Credentials are resolved again from the current environment. After a crash, the task persists the supervisor run id before each launch; resume reads the receipt named after that exact run and accepts it only when it records proven process-group cleanup. A missing, malformed, version-mismatched, or unproven receipt keeps resume refused.
- Chord's workspace lease serializes writes only for tools Chord executes itself. Tools of an external backend run inside the CLI process, so writes from an external worker and any other writer are not serialized against each other; give overlapping work separate checkouts.
- Chord uses the closing `result` text as the completion report, falling back to the last non-blank, complete assistant message for the current input. If neither supplies text, the task fails and the owner receives a failure notification. Partial streaming text alone does not qualify as a report.
- Completion reports the checkout path, branch, and base commit, plus a diff stat against that base when the checkout was clean at startup. If the checkout was already dirty or Chord could not inspect it, the report explains why and withholds the diff stat instead of claiming a clean baseline. Chord does not track which files the external agent changed: the checkout is shared and other processes may write it too, so inspect the diff against the reported base commit instead.
