# Context Management

<!-- description: How Chord keeps long sessions inside the model's context window: request trimming, durable compaction, and the model-driven checkpoint. -->

**Context compaction** shortens saved session history with a model-driven
checkpoint or an automatic summary. **Context reduction** trims stale tool
output from each request.

Both are configured under the top-level `context:` key in `config.yaml`. For
the surrounding configuration model (files, layers, providers), see
[Configuration & Auth](./configuration.md).

Start with the defaults for most sessions. For everyday use, remember:

- Reduction changes the current model request, not the saved conversation.
- Compaction replaces subsequent context with a summary and archives the original in `history-N.md`. A summary is not the full source; consult the archive when details matter.
- Use `/compact` to shorten context manually. Tune the thresholds below if compaction happens too often or requests exceed the context limit.

## How to use this page

- **Understanding an input or cache observation:** [Explain the latest request](#explain-the-latest-request).
- **Choosing a layer:** [Quick comparison](#quick-comparison).
- **Durable summaries and checkpoints:** [Context compaction](#context-compaction).
- **Request-level trimming:** [Context reduction](#context-reduction).

## Quick comparison

| Aspect | Context compaction | Context reduction |
|--------|-----------|-----------|
| What it does | Archives old messages and replaces them with a checkpoint | Applies deterministic rules to trim stale tool output from the current request |
| Writes to disk | ✅ Rewrites session files | ❌ Conversation unchanged (best-effort archive of dropped payloads) |
| Uses an LLM | Model-driven checkpoints use the active model's structured arguments. Summary generation uses a configurable model pool. | ❌ (heuristic rules only) |
| When it fires | Model requests a checkpoint / usage threshold is reached before the next main-model request / manual `/compact` / error recovery | Before every LLM request |
| Typical latency | Summary generation takes seconds to tens of seconds | Milliseconds (in-memory rule matching) |
| User visibility | TUI shows "Compacting context..." progress | Silent; inspect the latest request with `/context` |
| Loop mode | Enabled; compaction still runs so long sessions can continue | Enabled; loop mode does not change reduction, see [Loop mode](#loop-mode) |

Reduction slows context growth by trimming stale tool output before every
request. Compaction shortens the history that later requests build on. Most
users can keep the default reduction settings.

Before handing history to the summarize model, compaction applies the reduction
rules to it to keep that call affordable, and it follows your configured
reduction settings: a session that raised its retention thresholds also gets a
durable summary built from the larger retained input. The `history-N.md` archive
is unaffected and always holds the full, untrimmed original.

Compaction summaries are based on user requests, visible replies, and execution records; independent thinking is excluded from the summary input. Analysis and decision rationale already written in assistant replies remain included. Summaries may omit details; consult the history archive when you need to verify them.

Automatic compaction uses only input usage reported by the provider. A response without usage can leave the last reading visible or show a byte-calibrated estimate from that model's most recent usage, marked `≈`; estimates never trigger threshold compaction. After actual usage reaches the threshold, compaction normally starts before the next model request, not merely because a response ended. When a provider reports a context-length error, Chord tries other available models in the pool and starts oversize-recovery compaction only if recovery is still needed (see [Manual compaction and oversize recovery](#manual-compaction-and-oversize-recovery)). With `threshold: 0`, Chord stops and reports the error instead. Compaction already in progress can finish and apply its result safely. If the turn has already ended by then, the agent stays idle; only input queued during the compaction starts the next turn.

## Context compaction

By default, the main model can call `compact_context` to save a checkpoint after
recording the state needed to resume, even before reaching the compaction
threshold. When usage reaches the threshold, Chord can fall back to automatic
compaction. That path calls an LLM to summarize the conversation, including its
goals, progress, decisions and file evidence. Both paths archive old messages
and save the compacted session to disk.

**Minimal config** (enable automatic compaction):

```yaml
context:
  compaction:
    threshold: 0.8
```

Summary generation uses the current agent's model pool by default. To use a dedicated pool, set `model_pool` to a pool you have already defined and prefer a model with a sufficiently large context window.

### Retained recent messages

The compacted summary is called a checkpoint. It preserves goals, key progress, and session constraints, with an index of history archives. Read the corresponding `history-N.md` when you need the original wording.

- Continuation compaction tries to preserve recent complete turns, up to the latest six, within about 5% of the context window (at most about 16K tokens). If a turn is too large, it keeps a safe suffix without splitting tool calls from their results. An explicit `archival` profile does not keep this raw tail; model-driven checkpoints keep a smaller tool-observation window instead (next bullet).
- The checkpoint also retains recent archived user messages verbatim within `retain_recent_tokens`, whose default budget is 4096 estimated tokens; a retained message that exactly repeats the current request is rendered once. The section introduces the quotes as historical context, not new instructions: `## Current User Request` stays authoritative, and a quote can contain more text than a truncated request excerpt. Retained user messages are carried into the next checkpoint as well when the same session compacts again, so pinned instructions follow the conversation instead of surviving a single reset. Interrupted replies or relevant assistant text preceding model-driven compaction can be retained for the exchange that produced the checkpoint.
- A model-driven checkpoint keeps a bounded recent tool-observation window while the continuation still has visible work: queued user input, open todos, running SubAgents, unfinished background jobs, or recent pressure evidence. The window is the newest one or two complete tool batches, up to about 2048 estimated tokens; successful results keep their bodies, a batch too large to fit keeps only its call arguments plus an elision marker, and older batches stay in the archive. Failed tool batches are re-attached regardless of active work, within their own bound, so the continuation can act on a failure it still has to fix.
- Session constraints carry forward. When capacity is exceeded, the earliest and most recent entries take priority. Superseded constraints are marked when newer instructions replace them.
- Your answers to questions carry forward as user decisions, listed apart from session constraints. A later answer to a question with the same header replaces the earlier one. A decision keeps your typed answer, or the selected options with their descriptions, in full; only the question text is shortened. At most 12 decisions totaling 16 KiB are kept. When they do not fit, older decisions are left out whole, never cut short, and the checkpoint notes that omitted decisions grant no authorization. A single-choice or typed answer always fits within the limit; only a multi-choice answer whose option descriptions together exceed it can be left out on its own. System defaults and questions closed without an answer, cancelled or superseded are not recorded as decisions.
- The model can select explicit user requirements through `compact_context.constraints`. Chord verifies each selection against user instructions since the latest checkpoint and carries the complete matching instruction, including its conditions, in message order. A selection that matches no user instruction may instead name part of a question you answered since the latest checkpoint; it is carried as that user decision. The original request and active anchors carry automatically. Entries that cannot be matched to a live user instruction, answered question or active anchor, match ambiguously, or select an instruction longer than 240 Unicode characters are not carried and are listed in the accepted tool result. The request can still be rejected when it exceeds the tool's argument limits or total token budget. Keep longer requirements in project instructions or task notes. Verified constraints share the existing bounded window; this does not resolve arbitrary semantic contradictions.
- A summary cannot override your latest message or completion rejection. Current task state, files on disk, and verifiable tool results take precedence over conflicting summary text. Key files used to restore context are read from disk again.

Verbatim retention is bounded, and summaries can miss details. Put important requirements in project instructions or files, and consult archives when exact history matters.

**Configuration fields**:

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `threshold` | float | `0.8` | Context usage ratio that triggers automatic compaction. Range `0`–`1`, e.g. `0.8` means trigger when usage reaches 80% of the usable fixed compaction budget. Set to `0` to disable automatic compaction. Values outside `0`–`1` (negative, above `1`, or NaN/±Inf) are rejected with a warning and fall back to the built-in default. |
| `model_pool` | string | clone current agent pool | Name of a dedicated model pool for compaction. Prefer a large context window over raw cost: the summarize input is trimmed to fit the compaction model's own window, dropping the **earliest** archived messages first, so a small-window model can leave the summary blind to how the session started. A fast, cheap model with a large window is the ideal choice. |
| `reserved` | int | `0` | Fixed token headroom added on top of the proportional headroom left by `threshold`, for tokenizer drift, tool schema overhead, and compaction/recovery safety. Usually omit it (leave it at `0`); a non-zero value is subtracted from the fixed compaction budget before applying `threshold`. |
| `profile` | string | `auto` | Compaction strategy. Usually unnecessary. |
| `reminder` | float | `0` (derived) | Context-pressure reminder line as a usage ratio. `0` (the default) derives the line as `min(0.60, threshold × 0.90)`; a fraction in `(0,1]` sets it explicitly; `-1` disables the pressure reminder while keeping automatic compaction on (per model as well). A reminder below the threshold fires when usage reaches it (`min(reminder, threshold)` — whichever line comes first); one at or above the threshold does not fire separately, because usage only reaches it on requests that already crossed the threshold, which carry the upper-threshold notice instead. `threshold: 0` disables both. Any other value (negative, above `1`, or NaN/±Inf) is rejected with a warning and falls back to the derived default. |
| `model_driven` | bool | `true` | Give the model `compact_context` to request an early checkpoint. Requests with insufficient savings are skipped. Pressure notices follow `threshold` and `reminder`. Set `model_driven: false` for runtime-managed compaction at the configured threshold, with the tool and its pressure notices disabled. |
| `retain_recent_tokens` | int | `4096` (built-in) | Estimated-token budget for the newest real user messages kept verbatim inside every compaction checkpoint (see [Retained recent messages](#retained-recent-messages)); `0` or omitted uses the built-in default. There is no disable value: `0` is not "off", so set a small positive value to shrink the retained window. Only the message text counts toward the budget, and messages carried from the previous checkpoint consume the same budget. Set it higher to keep more of the latest turns across a compaction (at most the four newest user messages), or lower to reclaim more context; the retained section never replaces the summary — it pins the newest instruction boundary verbatim (an exact repeat of the current request is rendered once). |

Per-model overrides live on the model definition (`ModelConfig.compaction`,
with `threshold` and `reminder` subfields), so `model_templates` can share them
through `<<:`. There is no `context.compaction.models` map.

Main agents and SubAgents share the effective compaction threshold: explicit
model settings take precedence over explicit global settings, catalog
recommendations and the built-in default. SubAgents resolve the threshold and
budgets from the current model-pool cursor before each request. Both agent
types use provider-reported usage for threshold compaction and pressure
notices; local estimates are display-only. A threshold of `0` disables
automatic compaction. When enabled, SubAgents and the main agent recover from
real provider context-length errors; when disabled, the request stops and the
error is reported. `reminder` drives pressure reminders for both agent types
when `model_driven` is enabled. The
Haiku 5.5 profile recommends `threshold: 0.10` and `reminder: 0.08`: compaction
near 87K tokens and main-agent reminders near 70K for small tasks and subtasks.
This is not a hard billing cap that guarantees prompts below 100K.

`threshold` and `reminder` (global or per-model) set the usage-driven
compaction threshold and context-pressure reminder line for all sessions.
The TUI context usage display (sidebar Context value/gauge and the status-bar
percentage pill) uses the same two lines for its colors: green below the
reminder, orange/yellow from the reminder up to the threshold, red at the
threshold. The request-side reminder and warning overlays, by contrast, are
only injected while `model_driven` is enabled (see below).

When you view a built-in SubAgent's transcript after its runtime is released,
the sidebar shows its last saved context reading with `≈`, without a
percentage or gauge. If no reading was saved, the sidebar shows `0`.

The context size behind threshold decisions comes only from provider-reported
usage for the active model. A successful response without usage may be shown
using a byte-scaled estimate based on that model's latest actual usage; a real
request timeout may use the same estimate. The estimate is display-only and
does not trigger threshold compaction or pressure notices. If the active model
has no usage sample, Chord keeps the prior reading without estimating from a
different model; an empty session with no reading shows an exact `0`. After a
model switch, the previous model's reading remains visible with `≈` until the
new model reports usage. Restored readings are also display-only and marked
`≈`. A real provider context-length error is handled separately: automatic
compaction recovers and retries when enabled; with `threshold: 0`, Chord stops
and reports the error.

With model-driven compaction enabled, Chord can also remind the main agent at
a candidate stage boundary: a newly delivered task-completion report or a
terminal todo list. When the latest reading is below the reminder line but
estimated growth since that reading reaches it, the next request can carry a
one-time checkpoint reminder. This estimate does not trigger automatic
compaction or change the displayed usage. It respects disabled reminders,
existing pressure notices, and checkpoint retry limits. The agent must still
verify what remains; when the whole request is done and only the final reply
remains, it replies directly.

Set the global lines under `context.compaction` and tune per model on the model
definition itself (`ModelConfig.compaction`). Model templates make this
reusable: define a template that carries both `limit` and `compaction`, then
reference it from every provider that serves that model.

```yaml
context:
  compaction:
    threshold: 0.65          # global automatic-compaction line (fallback)

model_templates:
  luna-cost-first: &luna-cost-first
    limit: {context: 1050000, output: 128000}   # full API window: no `input`
    compaction: {threshold: 0.25, reminder: 0.2}   # stay under the 272K long-context pricing tier

providers:
  openai:
    models:
      gpt-5.6-luna: *luna-cost-first
      gpt-5.6-sol:
        limit: {context: 1050000, output: 128000}
        compaction: {threshold: 0.55}   # quality-first
```

A model without a `compaction` block inherits the global
`context.compaction.threshold` / `reminder`. A model-level `threshold: 0`
disables automatic compaction (and reminders) for that model only, and a
model-level `reminder: -1` disables the pressure reminder while automatic
compaction stays on.

When the automatic-compaction threshold is crossed, Chord starts the
usage-driven compaction right away: it runs asynchronously in the background
and applies at the next continuation barrier, so the request that crosses the
line keeps running in parallel with it. A provider context-length rejection
follows the model-pool recovery rules under [Manual compaction and oversize
recovery](#manual-compaction-and-oversize-recovery).

While model-driven compaction is enabled (`compact_context` visible), the first crossing in a compaction window instead defers the start across two main-model requests: the first request after the crossing and one more run before the summary-based compaction takes over, giving the model room to wrap up the phase and request a model-driven checkpoint or externalize state. The deferral assumes the model had an early warning: when usage jumps past the threshold without the pressure reminder ever being delivered in the window (including when the reminder is disabled or its line sits at or above the threshold), the crossing counts as abrupt and compaction starts immediately with a single warning. A SubAgent grants the same two-request grace only after delivering the approaching notice in that window; an abrupt crossing warns and starts deterministic compaction immediately. Its deterministic compaction is synchronous, so the deferral skips pre-request compaction while the grace lasts.

Pressure notifications have two thresholds: the reminder line and the automatic-compaction line. Each threshold adds one persistent notice, retained in the conversation and displayed as a card. Grace and compaction startup share the upper-threshold notice; later requests reuse the history without adding reminders or countdowns. One request never stacks two pressure notices: the highest applicable level is injected (manual `/compact` instruction, then the threshold warning, then the grace countdown, then the reminder), while notices already delivered keep replaying from the conversation until their own invalidation.

Request reduction only permits reconsidering a notice when it changes the prefix before that notice. Chord then re-derives the notice levels from the current usage reading; changes after a notice leave it in place. When switching or falling back to a different model, Chord withdraws notices based on the previous model's reading and does not issue a reminder or `COMPACT WARNING` from that reading. Pressure remains unknown until the new model reports actual usage; Chord then evaluates notices against that usage and the new model's thresholds. A missing usage field in the new model's first response leaves pressure unknown. A restored session follows its separate display-only handling below. Estimates do not select pressure notices or trigger automatic compaction.

The grace is skipped or cut short once usage reaches 95% of the usable input budget (a single batch that pulled in large tool output cannot ride the grace into a provider oversize rejection) and ends as soon as a model-driven request settles without applying (skip / failure / cancel) after the crossing: the model already took its shot, so the safety net takes over on the next gate. A request that settled while usage was still below the threshold does not spend the grace. The grace is spent once per window; any durable apply, session switch, restore, or model change starts a fresh window.

The request-side reminder and warning overlays only fire while model-driven compaction is enabled; with it off, automatic compaction is fully runtime-owned, and the session keeps running until the compaction applies at the barrier. The reminder only applies while the session keeps issuing main requests; if the turn ends right at the crossing, the usage-driven compaction runs through the normal end-of-turn path instead.

Switching or falling back to a different model applies the new thresholds and resets the grace window. Usage observed under the previous model cannot arm automatic compaction; Chord waits for actual usage from the new model. If its first response omits usage, pressure remains unknown. Later missing-usage responses can use the existing estimate only after that same model has reported trusted usage. Requests continue normally; a provider rejection for length forces compaction before retrying.

### Model-driven context checkpoint

With `context.compaction.model_driven` enabled (the default), the main agent gains the `compact_context` tool, and SubAgents gain a worker variant of it (see [SubAgent context checkpoints](#subagent-context-checkpoints)). Registration is part of enabling the feature, so wildcard-only permission rules (such as an allowlist's `"*": deny` plus a few explicitly allowed tools) never hide the tool or block its calls; only a non-global tool rule whose pattern matches `compact_context` still applies (`deny` removes the tool and reports a one-time diagnostic, `ask` keeps it behind confirmation, and `allow` matches the default).

Narrow patterns such as `compact_*` count as matching rules. A role whose allowlist grants no file-writing tools can still checkpoint its state in the structured arguments.

The model calls it alone (no sibling tool calls in the same response) when replacing the current history is cheaper than carrying it forward and the facts needed later are fully externalized: written into files named in `state_files`, or fully expressed in the structured `active_objective` / `completed` / `decisions` / `open_issues` / `next_step` arguments. `completed` is model-authored: it should list only outcomes the model verified and how it checked them, but Chord does not independently validate those claims. The todo list is snapshotted automatically and needs no restatement.

For long tasks, the main agent keeps reusable details in task notes (see [System prompt guidance](#system-prompt-guidance)), updates them before checkpointing, and registers them in `state_files`. The structured arguments stay a concise handoff: objective, model-reported completed work, current blockers, the next action, and the relevant notes section to read. Small recovery states and roles without file-writing permission can use structured arguments alone, leaving `state_files` empty. Without context pressure, the agent finishes a remaining commit, handoff or final response directly instead of checkpointing solely for closure; under context pressure it still preserves a safe continuation state, even near completion. This is a costed state transition, not a routine progress save. The runtime validates the request, waits for the tool batch to close, then:

1. snapshots the conversation and archives the head (no summarization model
   call; the checkpoint is deterministic),
2. refuses the reset when the projected savings are below a conservative
   low-gain gate (the 2048-token floor always applies; the 10%-of-prepared-surface
   part is waived when the checkpoint registers a state file together with
   open issues to resume from; model-reported completed items alone do not waive
   it), or when fewer than three
   main-model requests have passed since the last applied checkpoint,
3. applies the checkpoint atomically, preserves anything appended after the
   snapshot as a live tail, and continues the same turn on the compacted
   context.

A checkpoint also carries two bounded sections generated by the runtime. `## Checkpoint Worklog` records observed file changes, shell tool outcomes with their status, and commit records from the archived conversation since the previous checkpoint. It preserves changes from partially failed tools and does not treat a requested edit or an unstarted command as completed work. `## Repository State` records the branch, HEAD, and working-tree state observed when the checkpoint was built. Both are historical snapshots: newer tool results and current runtime state take precedence. The structured fields and notes preserve semantic progress, verification details, decisions, open questions, and next steps; notes do not need a separate update just to mirror a commit, todo status, or a completion banner.

A checkpoint does not complete the task or replace its final response. A
terminal TODO list is only a stage boundary: when just the final response
remains, the agent delivers it without requesting a checkpoint. Questions and
confirmation use the normal waiting mechanism. New user input and background
results received during the reset are processed by the continuation.

An identical request is skipped when its runtime state is unchanged and no
new work or input follows the last checkpoint. Checkpoint retries and context
reminders do not count as progress. New inputs and work make the request
eligible for evaluation again; the interval and savings gates still apply.

The newest failed tool batches of the current turn are re-attached as real records directly behind the checkpoint card, so a rejected call (for example a `compact_context` request the runtime declined) keeps its error card, and a fork of that generation still replays it, instead of surviving only as the card's excerpt. Older failures stay in the archive and the checkpoint's evidence pack.

Only the failures keep their text: a successful result that merely shares the batch is replaced by a `[result elided by checkpoint: N bytes]` marker, and its attachments are not carried back into the new context; its full output is in the archive. In the transcript the marker reads as a note that the checkpoint archived the result; a restored `edit` card falls back to the requested replacement when its applied diff was elided, and the changed file stays in the sidebar.

#### When to request a checkpoint

The stopping point is pressure-aware rather than tied to a completed phase:

- With comfortable context, request a checkpoint only when the expected
  reduction in future context cost exceeds the checkpoint and re-read costs. A
  completed phase is a useful boundary, not a requirement.
- With a context-pressure reminder, finish the smallest in-flight unit of
  work, externalize the minimum recovery state, and hand off as soon as
  possible; request the checkpoint even if the current work is unfinished.
  Keep working on the remaining task first only if it can be
  completed immediately. Do not describe unfinished work as completed.
- When a compaction-imminent or threshold notice says the context is ending
  soon, stop all in-flight work and hand off immediately; finish the current
  step first only if it can be completed immediately. Record the active
  objective, completed work, concrete next step, and open issues. Do not start
  another tool call, file write, sibling task, or other operation; a call
  already dispatched may settle first.

#### Interaction with automatic compaction

The main model can submit `compact_context` while usage-driven compaction is running or waiting to apply. If the latest usage reading is at least 95% of the usable input budget, Chord skips the competing checkpoint and lets the automatic compaction continue.

Below 95%, a request that passes the initial policy checks can take over from usage-driven compaction and proceeds to the usual savings checks. A checkpoint requested before automatic compaction starts also follows the usual checks.

#### Skips and context reminders

A skip is a normal policy result: retrying the same request immediately is cooled down briefly and does not change the outcome. The model should wait or move on.

The two pressure notices described above ask the model to preserve the state needed to continue, but with different urgency: the reminder line asks it to finish the smallest in-flight unit of work and hand off as soon as possible; the compaction line asks it to stop all in-flight work and hand off immediately. Both let it finish the current step first only when that step can be completed immediately. Both skip the checkpoint only when every part of the latest user request is done and only the final response remains; a long conclusion is written to a notes file before it is sent, so a later compaction cannot drop it. Recovery state can live in structured checkpoint arguments or files the role is allowed to write; creating a file is not required.

Notices are runtime messages wrapped in `<system-reminder>`, distinct from user input. Their persistent messages also drive the visible cards, including after session restore. A withdrawn notice is omitted from subsequent requests immediately; its historical message and card are removed together at an idle boundary, after active requests and compaction have settled.

#### System prompt guidance

While model-driven compaction is enabled, the main agent's system prompt also carries a short passive `Long-session context management` section. The `<system-reminder>`-trust statement is not part of that section: it is a standing block in every main agent's system prompt, stating that `<system-reminder>`-wrapped messages are harness-injected runtime state (never user-written) that carries no user instructions and grants no permissions.

The model-driven section tells the main agent how to keep task notes on long tasks and how to resume after a reset. After a reset the agent starts from the checkpoint and injected file content, reads the current handoff of the registered task notes first unless it was already injected, and other sections only when the next action needs missing or changed details from them, before repeating searches or experiments, and reads archived history only for exact details unavailable there. Checkpoint timing, preparation, state-file and budget rules stay in the `compact_context` tool description. SubAgents receive a condensed variant of this section when the worker-variant tool is registered on them.

Task notes put an index and a short current handoff (completed work, remaining work, blockers, next action) ahead of reusable details: key code locations, verified conclusions with their evidence and conditions, successful commands with working directory, required environment variables and arguments, reusable script and log paths, failed approaches with retry conditions, and unresolved questions. They distinguish passed, failed, skipped and environment-blocked checks, and facts from assumptions; large results are linked rather than copied. The handoff stays within about 40 lines and the whole file within about 32 KiB, one fact per line in short sentences; past that, resolved details move to a dated archive file in the same directory with a link instead of further appends. Notes are updated at milestones rather than after every finding or tool call: after finishing a unit of work (a commit, a module, or a batch of findings), before a checkpoint, and before a handoff. Related findings go into one edit, new entries are appended at the end of the matching section instead of rewriting the middle of long lines, and the short handoff status is replaced rather than appended to. Before handing off, pausing or finishing, the agent refreshes existing notes only when material state changed and writing is permitted, and does not create notes just for closure. A note that depends on a tool result waits for that result, and a check still running is marked pending; before handoff, stale pending items are reconciled with results already received instead of rerunning unchanged checks. Notes are recovery aids, not proof: current code and verification results take precedence.

Automatically loaded file snapshots retain their conversation positions while unchanged. When a file changes, Chord retains earlier snapshots and appends the newer version only if the current provider/model has already observed cache hits; otherwise it keeps only the latest snapshot. A fallback model is judged by its own observed cache hits. Retained versions share a bounded budget; a new checkpoint, session restore, unavailable file, or permission change can rebuild this view. Session restore reads current files rather than relying on this request cache.

The guidance is advisory, not a mandatory workflow: under context pressure it outranks open-ended exploration and optional work, but it never overrides a newer user request or Done rejection, a cancellation, permission or security rules, or tool dependency ordering.

#### What carries across checkpoints

Compaction is recursive: the next automatic summary is written over a history that already begins with a checkpoint. The session anchors (original request, standing constraints, user decisions) are carried forward verbatim. A usage-driven summary receives the previous checkpoint's body as a protected input section and appends it as a `## Previous Checkpoint` section, so that content never depends on the summarizer happening to restate it.

The carry is bounded, not a full verbatim copy: natural-language content is kept only up to a fixed budget and truncated beyond it, while the machine-readable typed block (when the prior body carries one) is exempt from that budget and re-appended whole.

A model-driven checkpoint instead carries only machine state across generations: completed work, decisions and open problems travel as a structured typed block (`## Typed Checkpoint State`) that the next model-driven checkpoint merges with the model's fresh submission.

Fresh items win; each list is capped, and anything that does not fit is disclosed and stays recoverable in the archived history files. The previous natural-language body is not re-appended, and each round re-states the objective and progress it considers current.

Open problems merge incrementally by default, like the other carried lists: an issue the fresh submission does not restate stays current. When the submission declares its issue list complete (`open_issues_complete=true`), its issues become this checkpoint's current blockers, and an earlier issue it does not restate moves to a historical bucket that renders separately inside `## Open Problems`, under a label saying it is not a current blocker. The entry stays recoverable — an unrestated risk is never read as resolved — but it no longer reads like a freshly confirmed problem, so a stale entry cannot send the continuation back over work that was already finished. Both sets share the same size budget, and entries dropped beyond it are disclosed.

Decisions split the same way without any declaration: a decision the fresh submission does not restate renders under `## Key Decisions` behind a label saying it is a carried agent decision, not a user constraint, and yields to the session anchors and user decisions. The entry stays until it is retired.

#### Checkpoint arguments

Only `active_objective` and `next_step` are required; the other fields are `completed`, `decisions`, `open_issues`, `open_issues_complete`, `retired_items`, `state_files` and `constraints`. Submit new completed work and changed decisions rather than copying the previous checkpoint. Chord carries bounded completed work, decisions and open issues across checkpoints; omission does not delete an entry. To resolve an issue or supersede a conclusion, include its checkpoint text in `retired_items` and put any replacement in the normal fields. Set `open_issues_complete=true` only when `open_issues` is a complete current snapshot; otherwise omitted open issues remain current. Entries match their exact carried text after trimming surrounding whitespace. Case and internal whitespace remain significant, including in identifiers, paths and string literals. Retirement affects model-authored memory only, never user instructions or runtime state. Limits the agent set for itself, such as an authorization scope, a run-once limit or a resource threshold, are decisions rather than user constraints; when you relax one, the agent should retire the old entry.

Older entries beyond the bounds remain in the archive; keep extensive recovery details in a state file when needed. Observed facts — file changes, shell outcomes, the todo list and verbatim excerpts of corrections, constraints, recent diffs and failures — are recorded by Chord itself in the checkpoint's runtime sections, so the model does not restate or cite them.

The original request, standing constraints and answered questions carry automatically as session anchors. `constraints` only selects a new standing instruction you typed since the latest checkpoint: the model quotes it, and Chord carries the complete matching instruction if it comes from your message and is at most 240 characters. A quote may also name an answered question (its header, question, chosen option or that option's description); the answer is carried as a user decision together with the chosen option's description. A quote that matches nothing, matches several instructions, or is too long is not carried; the checkpoint is still accepted and its result lists the dropped entries.

`state_files` are references to current external state. Chord never reads, injects, or existence-checks them while building the checkpoint, so the tool cannot bypass read permissions or be used as an existence probe. After reset, an accepted `state_files` path is revalidated against the resolved project root before bounded loading; a symlink whose target is outside the project is rejected.

Entries are normally workspace-relative paths such as `docs/usage.md`; absolute, `~`-prefixed, `./`- or `../`-prefixed spellings are also accepted when they lexically resolve inside the project root, and are normalized to workspace-relative form before the checkpoint is built. A path outside the project root, such as notes in a temporary worktree, is rejected with the project root in the error; write the notes under the project root instead. Each entry stays a model-declared reference: a stale or missing path is surfaced only when the file is actually read (the read tool reports the missing file), rather than by a silent checkpoint-time probe.

The checkpoint's `Current User Request` always comes from your real messages, never from the model's arguments. A success result only means the request was accepted; a later model-driven `[Context Summary]` checkpoint confirms the reset applied. If the request is skipped or fails, the session uses the current context until another compaction applies. The usage-driven fallback remains available.

#### Observability

The TUI status bar labels a model-requested checkpoint
distinctly from a usage-driven compaction ("model checkpoint") and briefly
shows the skip/failure reason, and `/stats` includes a "Context Compaction"
section that counts lifecycle events per stage and trigger (for example
`applied/model_driven`, `skipped/model_driven`) so you can gauge how often the
model requests resets and how many are accepted.

### SubAgent context checkpoints

SubAgents get the same model-driven checkpoint capability as a worker variant
while `model_driven` is enabled and the role's permission rules do not deny
`compact_context`. The variant is
task-scoped: it drops the cross-generation carry fields (`retired_items`,
`open_issues_complete`) and `constraints`, and its description speaks of the delegated task and
the final report instead of the user request and final response. A non-empty
value for a dropped field is rejected outright. Sending the worker variant
changes only that SubAgent's tool surface; the main agent's frozen prompt
prefix and prompt cache are untouched.

A worker checkpoint is built from the model's structured arguments plus the
same runtime facts the deterministic checkpoint records (task, owner, latest
owner instruction, touched files, recent failures, open blocker) and the
skills-carry line, then archived and applied synchronously on the worker's own
event loop when the tool batch closes — no background worker, no barrier. The
target size follows the checkpoint's own estimate plus a small retained tail,
never a fixed ratio; a projected saving below the low-gain gate skips the
reset, except that a checkpoint naming a state file together with open issues
keeps a small reset eligible — the 2048-token floor still applies. The skip
reason reaches the model as a one-shot request notice plus
a toast. A second checkpoint does not merge the previous checkpoint's
model-authored fields: each round re-states the objective, progress and
decisions it considers current, and everything earlier stays recoverable in
the archived history files.

Pressure notices work the same way as on the main agent: the reminder line
and the threshold line each deliver one persistent notice per compaction
window. A crossing after the reminder was delivered grants the same
two-request grace, cut short by the 95%-of-request-budget ceiling or an
answered `compact_context` call; an abrupt crossing warns and starts
deterministic compaction immediately. Each notice is stored as a durable
context notice and shown as a card attributed to the emitting SubAgent. The
headless `context_notice` event carries the same worker ID in
`target_agent_id`. Threshold compaction and pressure notices use provider-
reported usage; local estimates are display-only. Proactive, oversize-recovery, and model-driven
compaction all end the window, remove old notice rows, and rebuild the
worker's view. With `model_driven` disabled or the tool denied, SubAgent
compaction stays fully runtime-owned.

### How the threshold is calculated

Chord uses a **fixed compaction budget** as the baseline. A documented independent `limit.input` takes priority. Otherwise, when the model's `limit.output` is positive and smaller than `limit.context`, the baseline is `limit.context - limit.output`. If output capacity is unknown or spans the entire window, the baseline is the total window. This is a local recommendation baseline, not an additional provider input limit. Changing `max_output_tokens` does not change it.

The effective trigger is `(fixed compaction budget - reserved) × threshold`. The TUI `Context` percentage and pressure reminders use the same baseline after subtracting `reserved`. For a `1050000` window and `128000` maximum output, the fixed baseline is `922000`; a threshold of `0.28` starts compaction at `258160` tokens when `reserved` is zero.

Request sizing is separate from the compaction budget. Without an independent input cap, Chord reserves the planned request output (`max_output_tokens`, default `64000`, bounded by the model's output capacity). When the estimated input approaches the window limit, Chord tries to leave 1024 tokens for response text, with an explicit Anthropic thinking budget counted separately. The effective output limit or the most recent measured available space caps this when smaller. It is only a planning allowance, not a guarantee, and does not trigger threshold compaction. Context-length recovery and the grace safety ceiling use this request budget. Responses normally omits `max_output_tokens`, so this planning reserve does not assert a server-enforced output limit.

For providers that report prompt-cache writes separately, Chord counts the current prompt-side usage as `input_tokens + cache_write_tokens` so newly cached prompt segments are included in the displayed context burden.

Provider usage is the authority for this automatic trigger. Chord does not use local token estimates from request-level reduction to clear an already-triggered automatic compaction request, because those estimates can diverge from provider accounting for multimodal inputs, tool schemas, and gateway-specific framing.

There is one fallback for missing usage: after Chord receives a trusted non-zero `input_tokens` sample, it records the context-contributing message byte size for that sample, including content plus replayed tool-call arguments, thinking blocks, and reasoning text.

If a later response omits usage, Chord scales the active model's latest actual usage by the ratio between the recorded and current context-contributing message bytes. It freezes the result for display and marks it `≈`; the estimate does not trigger automatic compaction or pressure notices. Without a sample for that model, the reading stays unchanged, and an empty session remains at exact `0`. The frozen value does not grow with later appends; another response or an applied compaction replaces it. Estimates are not used for billing or as exact context-window measurements.

Switching models keeps the previous reading visible with `≈`, but never uses it as the new model's sample or to trigger pressure notices or automatic compaction. Once the new model reports usage, a later response without usage can be estimated from that model's own latest sample. A missing reading is not replaced with a cross-model estimate. Restoring a session also keeps its saved reading for display only, marked `≈`; it cannot trigger pressure notices or automatic compaction. Real provider context-length errors use the separate oversize-recovery path when automatic compaction is enabled.

**Additional fixed headroom example (only when needed)**:

Usually, setting `threshold` is sufficient. With `input: 272000` and
`threshold: 0.8`, omitting `reserved` triggers compaction at
`272000 × 0.8 = 217600` tokens, already leaving `54400` tokens (20%) of
proportional headroom.

Set a non-zero `reserved` only when you need additional fixed headroom, such
as with a very high threshold, unreliable provider usage, or an unusually
large tool schema:

```yaml
context:
  compaction:
    threshold: 0.8
    reserved: 16000
```

The usable budget is then `256000`, and automatic compaction triggers when
context reaches `256000 × 0.8 = 204800` tokens, `12800` tokens earlier than
with `threshold: 0.8` alone. The TUI `Context` percentage also uses `256000` as
its denominator. If you are unsure whether you need additional fixed
headroom, keep the default value of `0`.

Note: a non-zero `reserved` cannot be reset from a project config. Chord uses
the first positive `reserved` across the project and global layers, so a
project-level `reserved: 0` falls back to the global value; lower the global
setting instead.

### Manual compaction and oversize recovery

Beyond automatic triggering, you can manually compact at any time with the
`/compact` command in the TUI. Manual compaction uses the same background
worker as automatic compaction: it can be started while the agent is already
working, shows progress in the background compaction status slot, and applies
at the next safe continuation/idle barrier rather than interrupting the active
turn immediately.

`/compact` accepts an optional focus guidance argument: `/compact <guidance>`
steers what the summary emphasizes (for example, `/compact keep the OAuth
flow decisions`). Guidance is capped at 500 characters; longer input is
rejected rather than truncated, and whitespace-only counts as no guidance. It
is an emphasis hint for the background summary and the model-driven
checkpoint — it never changes the checkpoint's required structure — and it is
recorded in the archive metadata so the compaction history browser can show
where each archive's focus came from.

While `context.compaction.model_driven` is enabled and the agent is busy, a
`/compact` also asks the model to checkpoint on its own: a persistent
instruction (shown as a "COMPACT REQUESTED" card) rides every request until a
checkpoint applies, telling the model to call `compact_context` alone and
immediately. Whichever side finishes first wins: if the model submits a
checkpoint before the background summary is ready, its checkpoint replaces the
runtime result; if the background summary applies first, the model's later
`compact_context` call is judged against the new window as usual. If the
model's attempt settles without applying (skipped by the low-gain or interval
gates, failed, or cancelled), the runtime restarts the background compaction
without asking the model again. The manual instruction outranks the
usage-driven notices: while it is active, threshold warnings, grace
countdowns, and pressure reminders are not injected anew (already-delivered
ones keep replaying). The pending request is runtime memory: after a crash or
restore, an unfinished `/compact` is not resumed, and a leftover notice is
withdrawn at the next idle boundary.

If one candidate model explicitly rejects a request as exceeding the context window, Chord tries the remaining available pool candidates first. With automatic compaction enabled, Chord starts oversize-recovery compaction and retries after it applies when every attempted candidate rejected the request for context length and no candidate is left for a retry. It also starts recovery after bounded retry rounds when the same request keeps receiving explicit context-length rejections while other candidates repeatedly fail or explicitly run out of quota. A candidate in temporary cooldown or backoff first gets a real retry before recovery starts. An ordinary HTTP 400 does not count as a context-length rejection. With `threshold: 0`, automatic compaction stays off, and Chord stops the turn and reports a clear error instead of retrying the oversized prompt.

### Split input/output limits

When a provider publishes both a total context window and a separate input cap,
use all three fields when you know them:

```yaml
providers:
  openai:
    models:
      gpt-5.5:
        limit:
          context: 400000
          input: 272000
          output: 128000
```

This matters because reducing `output` does not increase a provider's hard
input allowance. Keeping automatic compaction enabled is recommended when your
selected models have smaller input budgets or split input/output limits.

## Context reduction

Before each LLM request, Chord applies deterministic rules to inspect tool
results and trim large, stale output. **This only affects the current request
prompt; it never rewrites the conversation stored on disk.** Decisions use tool
type, actual main-model request batches, size, and local validity state. When a
session lacks persisted batch metadata, age falls back to an estimate from the
greater of the later assistant-response and user-message counts. Context usage affects durable
compaction only and cannot change the reduction surface.

**New recovery addresses are added only when archiving succeeds.** For a payload of 1500 bytes or more that has no existing recovery route, reduction tries to write the full output to the session's `reduced-artifacts/` directory first. On success, the new address is included in the summary or marker: ordinary summaries append a `Full output saved to <path>` reference, while one-shot outputs such as `job_output`, `delegate`, `notify`, and `question` use an archive marker that embeds the address directly. If the archive directory is unavailable or the write fails, reduction still applies the lossy summary without that new address. Payloads that already carry their own recovery route are not archived again. Archives are content-addressed: identical payloads share one file, so repeated copies of the same output do not each cost a write.

Such payloads keep their existing recovery route because an extra copy would buy nothing: a superseded read points at the newer copy, a read invalidated by an edit or a patch can be re-read for the parts that did not change while the replaced text stays in the edit's own arguments, diagnostics keep their structured body, and a confirmation has no payload.

A read invalidated by a whole-file write, a delete or a change made outside the editing tools is archived instead: re-reading returns the new content, so the version that was actually observed exists nowhere else.

### First-use tool-output budget

Before an ordinary tool result enters the conversation, Chord applies a separate
inline safety budget. A result that fits within the default 50 KiB budget is
returned verbatim on first use. A long line or more than 2,000 lines alone does
not force the model to reopen an otherwise small result; those limits only shape
the preview of an output that already exceeds the byte budget.

When a result exceeds the byte budget, Chord saves the complete output under the
session's `tool-outputs/` directory and returns a bounded preview with a stable
reference. The model should search or read only the omitted range it actually
needs. This execution-time safeguard is separate from context reduction: the
latter may summarize old results in a later request, while the former determines
whether the first result is inline and recoverable.

Reduction is enabled by default and usually needs no per-field tuning. Either
form keeps the built-in defaults:

```yaml
context:
  reduction: true
```

```yaml
context:
  reduction: {}
```

`context.reduction: false` disables request-level reduction entirely (durable
Compaction still applies); `true` / `{}`, or omitting `context.reduction`,
keeps the default request-level reduction behavior.

Configuration layers use the usual more-specific-wins rule. In particular, a
project-level `true` or mapping explicitly re-enables reduction after a global
`false`; omitting the project value inherits the global setting.

The full set of fields and their defaults:

```yaml
context:
  reduction:
    confirm_age_turns: 2
    error_age_turns: 3
    high_risk_protect_age_turns: 4
    diff_protect_age_turns: 12
    shell_success_age_turns: 2
    shell_success_bytes: 3000
    shell_read_only_age_turns: 3
    read_like_age_turns: 2
    read_like_output_bytes: 3000
    stale_age_turns: 3
    stale_output_bytes: 1500
    wrap_up_grace_requests: 1
    min_tool_results_prune: 6
    min_incremental_saved_tokens: 2048
```

Unset or non-positive threshold fields use these defaults. Project-level
`.chord/config.yaml` can override global config field by field.

> **Most users do not need to configure this section.** The built-in defaults
> are conservative and work well for common scenarios. In empirical local-session
> analysis, reduction produced meaningful savings without systematically
> breaking prompt-cache reuse; the tuning table below shows how to bias further
> in either direction.

### Default behavior

- Chord runs lightweight request-level reduction before each main-model request; normal prompt-cache warmup does not protect otherwise reducible tool output.
- When `todo_write` marks every TODO as completed or cancelled, Chord treats the next main-model request as a wrap-up request. The default `wrap_up_grace_requests: 1` avoids low-value prompt-surface churn only when the same model is active, no user input is queued, and estimated savings are below `min_incremental_saved_tokens`. When an already-reduced stable prefix exists, the wrap-up request reuses that reduced prefix instead of restoring old tool output to its full form. New user input, a model switch, or substantial savings restore normal reduction.
- Reduced messages freeze and are reused byte-for-byte. Unreduced non-read results store their next request-batch review frontier, so only new, due, repeated, or invalidated items are reclassified. Due frontiers cannot be bypassed by small-tail reuse. Reads keep path/range-aware read/edit validity analysis; a still-current read stays full until a later mutation or covering read marks it `truncated=stale` / `truncated=superseded`. A read that sits inside the already-sent prefix is reduced through the same cache amortization gate as other prefix reductions, so its marker can be deferred until a cold cache or a justified flush.
- Stable surfaces analyze only the new tail and due frontier. History shape, tool schema, model, Reduction policy, session, or incompatible message changes invalidate the surface.
- Context pressure does not alter Reduction; usage thresholds belong to durable Compaction.
- Recent high-risk tool outputs are protected by request-batch age. Failures, stack traces, permission/security output, and active-work evidence use `high_risk_protect_age_turns: 4`; diff/patch evidence uses the dedicated `diff_protect_age_turns: 12` so long reviews retain the exact change until there has been time to form findings. Parallel tool calls and results from one assistant response share one batch and do not age one another.
- Successful shell output is treated as low risk once it is old enough and larger than `shell_success_bytes`. Chord keeps a compact summary with output size, line count, salient success lines when present, and a tail excerpt fallback; the shell command itself remains available from the associated tool call. Recent failures, stack traces, diffs, and warning-heavy build logs are routed through high-risk or structured-log handling before this success-output summary path; older outputs may later be summarized when they are no longer protected by the recent high-risk window.
- After a successful shell invocation that is not on the static read-only allowlist, Chord rechecks durable hashes for previously read files in the affected stable/recovered prefix. A confirmed replacement, deletion, or hash change marks the old read `truncated=stale`; unreadable paths or legacy reads without a durable hash are not guessed stale.
- Large old tool results are age/byte-pruned, but Chord preserves structured hints before falling back to generic omission: `read` keeps path/range metadata, `grep` / `glob` keep query scope plus a byte-bounded location list with explicit omissions, JSON output keeps top-level shape/counts, successful shell output keeps size/salient-line context, diff/patch output keeps files, hunks, change counts and bounded representative lines, and build/test logs keep key failure or warning lines. Older errors, diagnostics, and confirmations are reduced to compact fixed markers or summaries.
- Reduction diagnostics keep the aggregate `reread_after_reduction` counter and also distinguish same-revision re-reads from changed-revision refreshes when both reads carry durable hashes.
- Re-fetch evidence feeds back into retention: when the model re-issues a call identical to one whose output was reduced earlier (a re-read, re-search, or read-only shell re-run), the newest output of that input becomes exempt from reduction for the rest of the session and the skip is recorded as `recalled_input_protect`. Older duplicates still collapse to repeated markers, a read known to be stale keeps its stale marker, and re-running a mutating command (such as a test) earns no exemption: that seeks fresh state, not lost content. The exemption set is in-memory session state; it is dropped with the reduction caches on restore or model switch and rebuilds from live evidence.

### Loop mode

Loop mode does not change how reduction works: requests made in loop mode go
through the same request-level reduction and stable-prefix reuse as any other
request. Switching loop mode itself does not add, remove, or rewrite stable
system-prompt text. Changing the system prompt on a loop toggle would invalidate
prompt-cache reuse even when the underlying task context did not otherwise
change.

On models that explicitly support Chord's request-only dynamic tool mounts (`compat.chat_completions.mcp_system_tools_message`, `compat.responses.mcp_additional_tools`, or `compat.anthropic.mcp_inline_tools`), enabling `/loop on` during an in-flight request may late-mount the `done` tool on the next loop request when the current frozen top-level tool surface does not already include it. Later requests replay the declaration at the same conversation position without rewriting the frozen top-level tool definitions, preserving the prompt-cache prefix. Leaving loop mode blocks `done` execution while retaining its declaration in that prefix.

If the frozen tool surface already contains `done`, Chord does not inject a duplicate. On models that do not support these request-only dynamic tool mounts, if enabling loop mode requires a tool-surface change, the next request may still lose prompt-cache reuse because the top-level tool definitions changed.

### Reduction categories

Tool results are classified by output type and age.
Specialized summaries are tried before the generic stale-output fallback, so old
large outputs can keep high-value structure without changing durable session
history.

| Category | Typical examples | Age threshold | Size threshold | Rationale |
|----------|-----------------|---------------|----------------|-----------|
| Confirm / permission | Tool permission confirmations, user authorizations | `confirm_age_turns` (default 2) | — | Permission decisions become stale quickly |
| Errors | Failed tool results | `error_age_turns` (default 3) | — | Failure reasons may still be relevant, kept a bit longer |
| Shell success / logs | Successful commands, build/test/lint logs | `shell_success_age_turns` (default 2 — a result is already age 1 at the first request that can react to it, so the model always sees a fresh success in full exactly once); commands on the shell tool's read-only allowlist (`cat`, `ls`, `git log`, ...) use `shell_read_only_age_turns` (default 3) | `shell_success_bytes` (default 3000) | Successful output is usually reproducible; read-only commands are content fetches — the shell analogue of a read without validity tracking — so they get a longer window (identical re-calls arrive with a median gap of ~3 request batches in session data); summaries keep size, line count, salient success lines when present, and a tail fallback; the command remains available from the associated tool call; large logs keep key failures/warnings when summarized |
| Diff / Patch | `git diff`, unified/combined diffs, ApplyPatch text | `diff_protect_age_turns` (fully kept for 12 rounds by default) | summarized only past the Shell/read-like byte thresholds | Keeps files, hunks, change counts, and bounded representative lines; source identifiers like `error`/`failed` do not misclassify it as a build log |
| Read-like | `read`, file content previews | none for reads — an invalidated/superseded read skips the age gate and the protection branches (stale content is misleading at any age); other read-like output waits for `read_like_age_turns` (default 2) | `read_like_output_bytes` (default 3000) | A read overlapped by a later local edit/apply_patch (or followed by a whole-file/unknown-range mutation) is trimmed and marked `truncated=stale`; one covered by a later read of the same range is marked `truncated=superseded`. A read that is still the current view of its content is never trimmed, regardless of age or size — trimming it would force a re-read or, worse, an answer guessed from a summary. Because the marker replaces bytes an earlier request already sent, the rewrite passes through the same cache amortization gate as other prefix reductions: while the saved tokens cannot pay for re-billing the tail, the full read stays in place and the marker is deferred until a cold cache or a justified flush |
| Search-like | `grep`, `glob` | `read_like_age_turns` (default 2) | `read_like_output_bytes` (default 3000) | Hit lists are reproducible, but the `path:line` list is what a multi-site task acts on — summaries keep the full location list (every matched file with its line numbers) within a byte budget, snippets only for the leading files, and an explicit omission tail beyond the budget |
| JSON / structured output | JSON from `shell` or structured tools | JSON documents wait for `stale_age_turns` (default 3) — the key/item skeleton is the lossiest summary and values are typically consumed over several requests; NDJSON log streams (e.g. `go test -json`) use the surrounding category's age | category-specific size gate | Large structured blobs keep top-level object keys or array counts before generic omission |
| Skill instructions | `skill` loads | `stale_age_turns` (default 3 main-model request batches) | `stale_output_bytes` (default 1500) | Request-level reduction keeps the latest complete successful body of each skill for the current real user turn. The age, size, and `min_tool_results_prune` gates apply only to ordinary older copies. A new real user message or compaction checkpoint ends the protection, but Chord's own notices do not. A repeated call can still collapse to a repeated-output marker. A summary keeps the `<path>` / `<root>` anchors and the body's headings, and the full text remains readable at the archived address when the write succeeds |
| Other stale results | Tool output not covered above | `stale_age_turns` (default 3) | `stale_output_bytes` (default 1500) | Catch-all fallback; most conservative to avoid losing hard-to-reconstruct data |

Image parts in local tool results become eligible for eviction at `stale_age_turns`, independently of the text rules above. Cache amortization can defer eviction of images in an already-sent prefix. Evicted images are replaced in the prepared request by a short marker with the saved path and `view_image` recall route when both are available; otherwise it states that the image cannot be re-loaded. This step leaves tool-result text unchanged, though the text rules can still reduce it separately. Saved history, PDFs, user-uploaded images, and images replayed through native tool history are unaffected by this rule.

How to read the age and size parameters:

- The unit of `*_age_turns` is an actual main-model request batch. Chord allocates a batch immediately before provider
  dispatch, so failed requests leave age gaps. Parallel tool calls and results
  from one assistant response share one batch and count as one round. When a
  session lacks persisted batch metadata, the age falls back to an estimate
  from the greater of the later assistant-response and user-message counts.
- `*_bytes` is the **minimum output size in bytes** for that category to be
  eligible for trimming. Smaller outputs stay intact; short output doesn't
  need reduction.
- A `read` output that is still current (its displayed range has not been
  overlapped by a later edit/apply_patch, its file has not been replaced or deleted, and no later read covers the same range) is **never trimmed**, regardless of age, size, or how many other reads share the context. Such an output is the model's only current view of that content; trimming it forces either a redundant re-read (extra rounds, broken prompt cache) or an answer guessed from a summary.

  Capacity pressure is durable Compaction's job, not reduction's: every read result is already bounded by the read tool's own per-call output budget, so retained reads grow the prompt linearly and Compaction archives them once the threshold is reached. Successful `edit` and `apply_patch` calls already retain their applied delta in the tool-call arguments; their results therefore keep only the application summary and diagnostics instead of echoing the changed text. Legacy sessions or mutations without a reliable changed range conservatively invalidate all reads of that file.
- `min_tool_results_prune` (default 6) is a **safety gate** for the generic
  stale-output fallback: once a result is old enough and large enough for that
  catch-all path, Chord still waits until the conversation has at least this
  many tool-result messages before applying the generic stale trim. Category-
  specific paths such as shell-success, read-like, search-like, JSON, and
  build/log summaries still follow their own age/size rules. This setting does
  not control request-batch age.
- `wrap_up_grace_requests` (default 1) protects the next main-model request
  after `todo_write` reports all TODOs completed/cancelled. It is counted in
  LLM requests, not user turns. The grace is skipped when the model changed.
- Recent high-risk outputs are protected regardless of the thresholds above:
  while fewer than `high_risk_protect_age_turns` request batches have passed,
  results that look like diffs,
  failed assertions, stack traces, or permission/security errors are kept intact
  even when they would otherwise be eligible for trimming. Parallel results in
  the same batch do not increase this age.

### Tuning guidance

Keep the defaults when prompt-cache stability matters and your sessions commonly
reuse the same active files across several turns. If your main problem is
hitting context limits quickly in tool-heavy sessions, lower the byte
thresholds, for example `read_like_output_bytes: 2500`. A cost-first setup can
also lower the high-risk protection window:

```yaml
context:
  reduction:
    high_risk_protect_age_turns: 1
```

| If you see this... | Try this... |
|--------------------|-------------|
| Prompt-cache reuse is good but medium reads/logs still change the request prefix too often | Raise `read_like_output_bytes` and `shell_success_bytes` further |
| Short conversations with many tool results hitting limits | Lower `min_tool_results_prune` (e.g. `4`) |
| Permission confirmations dominating the prompt | Lower `confirm_age_turns` (e.g. `1`) |
| Build/test logs are important context to keep | Raise `shell_success_bytes` further (e.g. `16000`) |
| File contents often need to be revisited | Nothing to tune: still-valid reads are always retained until invalidated or superseded |
| Final answers after TODO completion cost more because the prompt cache was disturbed | Keep `wrap_up_grace_requests: 1`; use `2` only if your workflow usually needs one extra verification request after TODO completion |
| All tool output is important, nothing should be dropped | Raise all `*_age_turns` and `*_bytes` globally |

## Related

- [Configuration & Auth](./configuration.md): configuration files, layers, and the full schema cheatsheet
- [Usage: `/compact`](./usage.md#local-slash-commands)
- [Performance](./performance.md)
- [Troubleshooting](./troubleshooting.md)

## Explain the latest request

Enter `/context` in the TUI to inspect the latest dispatched request for the focused main task or worker. It is a local command: it does not send a message, invoke a model, or consume attached files. The three pages show:

- **Composition:** the estimated system prompt, tool definitions, environment instructions, conversation, tool results, runtime reminders, and attachments, with their main sources. Per-category percentages refer only to the estimated portion; the headline figures also carry their share of the context window.
- **Reduction:** the request's before/after estimates using one frozen calibration, with protection and stable-input reuse reasons. This is request-level trimming, not durable compaction. Workers without this trimming step show it as unavailable. Reduction estimates are also unavailable for opaque native replay or when collection limits are reached.
- **Cache:** local system/tool/message-prefix changes alongside cache reads or writes reported by the service. Several changes can appear together, even when the service also reports cache reads.

Use `Tab` / `Shift+Tab` or `1` / `2` / `3` to change pages; arrow keys, `j` / `k`, `PgUp` / `PgDn`, `g` / `G`, and the mouse wheel scroll. `Esc` or `q` returns to the composer. The panel refreshes only while open. `/status` remains the runtime overview.

The panel always describes **one request**. The sidebar is the other half of the picture and answers a different question: its `Context` row is the last reported prompt size, and its `Cache R` / `Cache W` rows accumulate every call the task has made. A cumulative cache total can therefore be far larger than one request's input, and a percentage next to it describes that running total rather than the context window. When a session has recorded usage, the panel says so in a scope note so the two surfaces are not read as the same measurement. Percentages of the window divide by the same usable input budget the sidebar gauge uses, and are omitted for a parked or settled task, which has no live window to divide by; such a target gets no suggestions for the same reason.

The Composition and Cache pages also list suggestions: findings about this request's input, each with the concrete action behind it. The finding that the context is nearly full leads the list and reads the service-reported figure when the response carried one, falling back to the local estimate; the remaining findings are ordered by severity and then by how much they could save. They share the snapshot's limits, so they never claim a cause it cannot support.

Composition estimates describe **provider_input**: normalized local input after tool selection, before the protocol adapter. Text uses UTF-8 byte length divided by three, rounded up per fragment. Images, PDFs, opaque native replay, and encrypted reasoning are marked as unestimated; they are not counted as zero-cost input. Protocol wrapping and server-side processing can change the actual input. A partial scan is labeled explicitly. Because this estimate is local, it can differ from the service-reported input shown for the same request; both appear on the Composition page.

Each transport attempt has its own input and response usage. Retries and native continuations replace the displayed attempt rather than accumulating their usage onto one input. A failed response can report partial usage. After a history rewrite or model change, the last observation is marked historical; restored sessions start with no observation. Connections without local diagnostics show an unavailable message.

A matching local prefix does not guarantee a cache hit. Zero or missing cache fields mean that no confirmed cache read was reported, not that caching is unsupported or that a particular change caused a miss. A first request can still report a cache read. The panel does not infer cache expiry, money saved, exact hit rates, or causes of billing changes. WebSocket deltas and server-side context reuse do not mean that earlier history stops occupying context.

The diagnostics bundle (`Ctrl+G` by default) includes `context.json` for the focused task. Exporting from the `/context` panel uses the request snapshot currently displayed. Names are anonymized, and the JSON excludes session/task identifiers, credentials, URLs, arguments, message bodies, attachments, and internal fingerprints. This describes the context JSON; the bundle's other files retain their existing diagnostic content and redaction rules.
