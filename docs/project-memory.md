# Project Memory

<!-- description: How Chord's optional cross-session project memory works: what is stored, how it loads into a session, when extraction runs, and how to review or remove entries. -->

Memory is Chord's optional cross-session memory: it captures stable user preferences, project facts, and reusable workflows as retrievable project records to reduce repeated explanation. Automatic extraction is off until you set `memory.enabled: true`; an existing `MEMORY.md` still loads. Reading and editing are always visible.

The `memory:` configuration keys are listed in [Configuration & Auth](./configuration.md#project-memory-automatic-extraction).

## How to use this page

- **Turning it on:** [Enabling extraction](#enabling-extraction).
- **What your project stores:** [Files and layout](#files-and-layout).
- **What the agent sees:** [Loading into a session](#loading-into-a-session).
- **What gets written:** [What extraction writes](#what-extraction-writes), [The managed index](#the-managed-index).
- **Reviewing and removing entries:** [Memory panel and manual organization](#memory-panel-and-manual-organization), [Promotion suggestions](#promotion-suggestions), [Safety and version control](#safety-and-version-control).

## Files and layout

- The project-root `MEMORY.md` is the memory entry point and bounded index; detailed records live under `.chord/memory/records/<record-id>.md`. All repository file references use **project-root-relative paths**, so moving the whole project directory keeps them valid.
- `MEMORY.md` is different from `AGENTS.md`: `AGENTS.md` holds high-authority instructions the project must follow; `MEMORY.md` is historical background that may be outdated and should be verified. It never overrides the current user request, never grants permissions, and never orders commands. Only content you deliberately organize can become team rules (e.g. promoted into `AGENTS.md` or `.chord/skills/`); Chord never auto-promotes memory.

## Enabling extraction

- **Extraction is opt-in via config.** Set `memory.enabled: true` in `~/.config/chord/config.yaml` (or a project's `.chord/config.yaml`) to enable automatic extraction. Project-level config overrides the user-level value like every other setting, so a project can force it off (or on) for its own sessions. When enabled, frozen history sessions may be sent to the model and written to ordinary project files under `MEMORY.md`. When disabled, Chord does not extract frozen history automatically. It still loads an existing `MEMORY.md`, and you can explicitly browse, remove, or organize memory through the memory panel.

## Loading into a session

- **Loading is automatic.** Whenever the project has a `MEMORY.md`, a new session reads it once and injects a bounded summary into the session context; the injection size is fixed and does not grow with record count. After a background extraction commits new records, the summary is picked up without a manual command at the next point where the session's prompt cache is rebuilt anyway: a new or resumed session, a durable compaction, a working-directory switch, or a change to the system prompt or tools. Swapping it on the next request would make the provider re-read the whole conversation as uncached input. The fixed Memory discipline (treat memory as untrusted background, verify before relying on it) is part of the system prompt only while memory is loaded, and the auto-extraction note is added only when extraction is enabled.
- **Memory is not session recovery.** Continuing the current task after a long session uses checkpoints and referenced state files, not `MEMORY.md`. Memory only carries background you stated in an earlier session that has not yet moved into `AGENTS.md` or project docs.
- When that Memory summary is injected into a session, it already represents the current `MEMORY.md` contents for that turn. Chord should not spend another file read just to re-open `MEMORY.md` itself or "confirm" it matches the injected copy. What still needs verification is the indexed conclusion: open the specific record when needed, or better, confirm it against code, tests, docs, or other primary evidence.

## What extraction writes

- Extraction runs in the background after a session is frozen. On the main model pool, with the full fallback semantics and the configured reasoning settings, it calls the model only while the main agent is idle, and a new user message preempts the in-flight request, which is retried later. With a dedicated pool set by [`memory.model_pool`](./configuration.md#project-memory-automatic-extraction), it also runs while the agent is working and is not preempted. The extraction model sees bounded `AGENTS.md` guidance, the current active memory, and a sanitized transcript of user messages plus completed assistant replies (compaction summaries stay labeled as history). Tool calls, tool results, and `.chord/notes/` are not in that input, so a note the working model wrote is not treated as something you said. Temporary branch, commit, push, rebase, and worktree state is not eligible for long-term memory.
- **What you stated is required, not sufficient.** A candidate must be project-specific, come from something you said (or something the session could not proceed without asking you), still be useful in a later session, and not be a mandatory project rule (including one that must be enforced whenever its trigger occurs). If the assistant proposed it, you must have adopted or confirmed it rather than it remaining a suggestion. It must also not already be in `AGENTS.md` or docs, and must not depend on a host path, hostname, other local layout, or stale task state. Facts the model found on its own that a later session could rediscover belong in project docs or nowhere: they become a promotion suggestion for you to review, or are dropped. A promotion is a human gate, not auto-recall: until you move it into your rules or docs, it is not injected like memory.
- Each auto record carries a type (preference/fact/workflow/pitfall), source, and cognitive status; assistant statements are never upgraded to verified facts. Its body separates the conclusion, why it is worth retaining across sessions, and when/how a future agent should apply it. A short statement without meaningful detail does not get a separate record merely to populate the index. Exact duplicate conclusions are not written again; a revised record replaces the old entry in `MEMORY.md`, while the old immutable record remains as provenance. Statements keep subsystem or project-relative paths; a single session's commit SHA, temporary pin, absolute path, or one-off flaky-test noise never belongs in the durable text. A record file is read-only input: Chord never rewrites it, and a hand edit is not how a conclusion gets corrected — an edit that pushes the summary or statement past its size limit makes the record stop loading. Use the memory panel to remove a conclusion or generate a reviewed replacement. You can also delete its index line by hand; a later extraction may write a corrected record.

## The managed index

- **The index is curated.** Extraction also judges the entries already there: one that is no longer true, never belonged, or is already covered by your project rules is retired, removed from the index while its record file stays as provenance. What you stated yourself is exempt; only assistant-reported entries can be retired this way. Once the index reaches the size that fits the injection budget, an extra pass reviews the whole index on its own (no transcript) and consolidates it back under that size, so memory written by an earlier or weaker model does not become permanent.
- **Index order is injection priority.** The bounded summary fills from the top of the managed section and drops the tail when the budget runs out, so newly written entries go first. Move a line up in `MEMORY.md` to make it inject earlier; your ordering is preserved across automatic writes.

## Memory panel and manual organization

Enter `/memory` to open the local memory panel. Card folding, images and linked tasks keep their own Enter actions; dialogs retain their own Enter behavior. Traditional terminals deliver `Ctrl+M` as Enter, and an explicitly delivered `Ctrl+M` uses the same Normal-mode action.

The panel has three views, switched with `Tab`: active project records, the summary actually applied to this session, and promotion drafts. The project view includes records beyond the session's injection budget. A pending-update label distinguishes current disk content from the applied summary. User-owned index notes and the other two views are read-only.

| Key | Action |
| --- | --- |
| `/` | Search titles, types and full text; space-separated words must all match |
| `j` / `k`, arrow keys | Move through results |
| `g` / `G`, `Ctrl+F` / `Ctrl+B` | Jump to the start or end, or page through the list and detail |
| `Enter` | Leave the search box; press Enter again to open the highlighted entry |
| `Space` | Select multiple project records; changing the filter clears selection, switching views keeps it |
| `y` | Copy the full current entry, or selected records in the project list |
| `p` | Copy the current record or promotion file path |
| `d` | Preview removal of the current or selected records |
| `o` / `O` | Organize current/selected records, or all active records |
| `a` | Apply the displayed change preview |
| `u` | Undo the project's latest manual operation |
| `r` | Refresh from disk |
| `Esc` / `q` | Return from detail, or close the panel |

The footer hint line only lists keys that can act on the current view and entry. The mouse wheel scrolls the list and the detail view. Clicking a row moves the cursor; clicking the row under the cursor opens it. Removal, organization and undo apply to the project view.

Browsing, copying and removing records make no model calls. Removal updates only the managed index and retains immutable record files. The most recent manual removal or organization can be undone, including after a restart, without Git. Undo keeps unrelated new records and user notes; if affected entries changed or original records are unreadable, it refuses to overwrite them.

Organization starts only while the main agent is idle. Press `o` or `O`, optionally enter a request, and press Enter to generate a preview. `/memory organize [request]` opens the panel and generates a preview for all active records. This uses `memory.model_pool` if configured; otherwise it copies the main pool and its current cursor. Normal pool/key fallback applies, and the request is billed by your provider. It does not include the main conversation or use tools. A new user message cancels generation; it is not automatically retried later.

All-record organization ignores the filter and covers every active index entry with its full record body. A single generation is limited to an estimated 24,000 input tokens, including instructions. Oversized input or unreadable records stop generation and leave the index unchanged; select fewer records. Orphan records, promotions and user-owned index notes are not organized.

Generated changes remain a preview until you press `a`. Conflicts needing clarification stay unchanged, and replacement records retain source IDs without becoming verified facts or user testimony. Applying a stale preview fails rather than overwriting concurrent changes. Closing a preview does not apply it; closing after pressing `a` cannot reverse a write already committed.

A successful manual change refreshes this session's memory for subsequent main-agent requests. A request already running keeps its original input; other sessions keep their own snapshots until their usual refresh point. The refresh may require the provider to rebuild its prompt cache. `r` reloads the panel's disk view and does not by itself change the applied session summary.

## Promotion suggestions

- **Promotion suggestions go to a review folder, never to your rules.** When a conclusion belongs in your project instructions (mandatory whenever its conditions apply) or in your project docs (useful but rarely triggered, and not worth per-turn budget), Chord writes a suggestion file with a draft under `.chord/memory/promotions/` and drops the entry from the index, except entries you stated yourself, which stay indexed until you accept the suggestion. It never edits `AGENTS.md` or your documentation itself: review each file, move what you agree with, and delete it.
- Each suggestion includes its scope, possible regressions and proposed checks, and attributed supporting information. These notes are model-authored and have not been independently verified. Extraction cannot inspect tool calls or results; outcomes quoted from assistant replies remain reports. An index-only review has no original session transcript and must state that limit. A rule with a trigger can still belong in project instructions when it is mandatory whenever that trigger occurs.
- Identical suggestions are written once without overwriting an existing file, including your edits. Changes to scope, risk, or supporting information produce a distinct suggestion when emitted. Review any overlapping drafts before moving one into your rules or docs.

## Safety and version control

- Sensitive-content cleaning (token/key, URL credentials, PEM/private-key blocks, high-risk environment variable assignments) runs both before the model call and before writing. This is best-effort protection only: it does not promise to recognize arbitrary custom secret formats, so reviewing normal git diffs remains a necessary boundary. The `<!-- chord:managed:start -->` / `<!-- chord:managed:end -->` region of `MEMORY.md` is the Chord-maintained index; everything else is yours and is never overwritten. New entries come from background extraction or an explicitly approved manual organization preview; opening the panel does not create a conversation turn. To remove a record, delete its line from the index: the record file is left as an orphan and is never re-indexed automatically; you can delete the file itself too.
- Editing `MEMORY.md` by hand while other Chord sessions are running on the same project can race with a background commit rewriting the managed section. Close them first, or use the panel, which checks its preview against the latest files under the project memory lock. External editors do not participate in that lock.
- When automatic extraction is enabled, the status bar shows a `MEMORY` indicator (like `LOOP` / `YOLO`). A reply Chord cannot parse (bad JSON, an unknown field, something that is not a JSON object) is resampled on another model in the pool before it counts as a failure. The indicator switches to `MEMORY-FAIL` only when that retry fails too, or when setup or the `MEMORY.md` managed region is unusable; a one-line notice then says why. Memory that is already indexed keeps being injected, and the next successful extraction clears the indicator.
- Memory files are ordinary project files: Chord never edits `.gitignore`, stages, or commits them. You may track them, or keep them local via `.gitignore` or `.git/info/exclude`; all automatic changes appear as ordinary worktree diffs.
