# Configuration & Auth

<!-- description: Where Chord reads configuration from, how global and project settings merge, and how to set up credentials, model pools, and agents. -->

Connect your models once, then reuse pools, fallback, and project overrides. Chord separates behavior configuration and credentials:

- `~/.config/chord/config.yaml`: providers, models, extensions, defaults
- `~/.config/chord/auth.yaml`: API keys / OAuth credentials
- `.chord/config.yaml`: project-level overrides
- `~/.config/chord/agents/` and `.chord/agents/`: agent role definitions

## How to use this page

You do not need to read this page from top to bottom:

- **First setup:** start with [Quickstart](./quickstart.md), pick a channel in [Choosing models](./model-choice.md) if you have not already, then add a model with [`chord config add`](./cli.md#chord-config-add).
- **Credentials and OAuth:** jump to [`auth.yaml`](#authyaml) or [OAuth](#oauth).
- **Routing and reliability:** use [Model pools](#model-pools-selecting-providermodel), [Provider timeouts](#provider-timeouts), and [LLM retries](#llm-retries).
- **Long sessions:** use [Context management](./context-management.md).
- **Exact field names:** use the [Configuration cheatsheet](#configuration-cheatsheet).

## Configuration layers

A practical precedence model is:

1. Built-in defaults
2. Global config
3. Project config
4. Agent-level config

This lets you keep personal defaults, project-specific behavior, and per-agent
capabilities separate.

Project configuration is read from `.chord/config.yaml` in the startup directory; Chord does not search parent directories. Set only the fields you want to override and leave the rest inherited. Merge rules:

- omitted project fields stay truly unset instead of silently shadowing global defaults;
- unrecognized keys, wrongly typed values, and out-of-range settings in any config file are logged to `chord.log` and treated as not configured while the rest of the file still applies; in a project config an invalid leaf falls back to the inherited global value. Malformed YAML (a syntax error) prevents startup; run `chord doctor config` for the full problem list;
- settings that load as written but likely do not work as intended, such as a thinking block a Chat Completions gateway never receives, are logged to `chord.log` as warnings and listed by `chord doctor config` without counting as problems;
- global-only keys such as `paths.*` and `maintenance.*` (also `model_templates` and `diagnostics`) are not merged from project config; `model_templates` anchors still work inside each file (see [Reusing protocol templates with YAML anchors](#reusing-protocol-templates-with-yaml-anchors));
- most scalar and object values override the global value at the same key;
- `model_pools` merge by pool name, with same-name project pools overriding the global definition;
- `mcp` merges by server name, with each same-name project server replacing the entire global server definition rather than inheriting individual connection or permission fields;
- append-style extension points keep global entries and add project entries: currently `skills.paths` and per-trigger hook arrays under `hooks.*` append rather than replace.

If global `config.yaml` is missing, the first `chord` run starts a one-time setup wizard that writes `config.yaml` and, when needed, `auth.yaml`; see [Quickstart](./quickstart.md#2-first-run). Prefer to write both files yourself? Everything below is the full field reference.

## Find the source of a model setting

When a valid edit seems to have no effect, run `chord doctor config --model sample/model-1 --field reasoning.effort` from the project directory. Add `--json` for a structured report. The paired flags accept exactly `reasoning.effort`, `thinking.type`, `limit.context`, `limit.input`, or `limit.output`; use a base `provider/model`, without `@variant`.

The command reads the current disk configuration and explains declarations, overrides, actual catalog assignments and derived context limits, with an edit location. It excludes CLI/role/session overrides and final request values. An explicit `limit.input: 0` has a declaration but no independent runtime input cap; an omitted input limit may still receive a positive catalog value. The output limit is a static model limit, not request `max_tokens`.

For shared YAML aliases/merges, add an override under the target model rather than changing the shared anchor. If an ancestor is `null`, replace it with a mapping before setting the nested field. Some `null` declarations may have only partial source evidence. The full configuration is always checked: unrelated errors still cause exit 2 even when the queried value is resolved. See [CLI reference](cli.md#chord-doctor-config) for output states and examples.

## Minimal provider config

### OpenRouter

```yaml
providers:
  openrouter:
    type: chat-completions
    api_url: https://openrouter.ai/api/v1/chat/completions
    models:
      openai/gpt-5.5:
        limit:
          context: 400000
          input: 272000
          output: 128000
        modalities:
          input: [text, image, pdf]
```

### BigModel Chat Completions (Coding Plan)

Chord's `api_url` is the complete request URL. For the BigModel Coding Plan
OpenAI-compatible endpoint, append `/chat/completions` to the Coding Plan base.

```yaml
providers:
  bigmodel:
    type: chat-completions
    api_url: https://open.bigmodel.cn/api/coding/paas/v4/chat/completions
    models:
      glm-5.3: &bigmodel-glm-5-3
        catalog: false
        limit:
          context: 1000000
          output: 128000
        variants:
          low:
            reasoning:
              effort: low
          high:
            reasoning:
              effort: high
          max:
            reasoning:
              effort: max
        compat:
          request_overrides:
            rename_body_fields:
              max_completion_tokens: max_tokens
            body:
              thinking:
                type: enabled
                clear_thinking: false
          reasoning_continuity:
            mode: openai_visible

      glm-5.3-flash:
        <<: *bigmodel-glm-5-3
        modalities:
          input: [text, image, pdf]
```

`glm-5.3` is the text-only flagship; `glm-5.3-flash` takes the same text
parameters and settings and adds image/PDF input, so pick the model ID your
workload needs.

### OpenAI Responses

Model limits, modalities, and reasoning variants for managed presets come
from the built-in catalog — see [Model configuration](./model-configs.md).

```yaml
providers:
  openai:
    type: responses
    api_url: https://api.openai.com/v1/responses
    models:
      gpt-6.3-astra:
        catalog: false
        limit:
          context: 1050000
          input: 922000
          output: 128000
        reasoning:
          summary: auto
        variants:
          low:
            reasoning:
              effort: low
          medium:
            reasoning:
              effort: medium
          high:
            reasoning:
              effort: high
          xhigh:
            reasoning:
              effort: xhigh
          max:
            reasoning:
              effort: max
        modalities:
          input: [text, image, audio, pdf]

model_pools:
  default:
    - openai/gpt-6.3-astra@xhigh
```

Pair this provider with an API key in `~/.config/chord/auth.yaml`:

```yaml
openai:
  - "$OPENAI_API_KEY"
```

- Chord sends the system prompt as the first `input` item — a developer message whose id is derived from the session and the text, so retries and resumed sessions rebuild the same cached prefix — instead of a top-level `instructions` field. GPT-6.2 and later models do not prompt-cache the top-level field, so this keeps the system prompt out of every step's uncached input.
- `gpt-5.6-terra` and `gpt-5.6-luna` are wired the same way; keep the `models` key and the `model_pools` ref on the same model ID.
- This snippet targets the **official OpenAI API**. GPT-6.3 Astra has a
  `1050000` context window, a separate `922000` input cap, and `128000` output
  capacity. Chord uses the declared input cap instead of deriving a larger
  budget from the context window. The 272K boundary is a pricing threshold,
  not an input cap.
- The catalog's GPT-5.6 / 6 / 6.1 Codex bindings use a `1050000` total window
  and `128000` output capacity, without a separate input cap. GPT-6.2 adds a
  `922000` input cap. Chord derives input budgets without a declared cap in the
  same way (see [OpenAI Codex preset](#openai-codex-preset) below).
- GPT-6.3 Astra supports API reasoning efforts `low`, `medium`, `high`,
  `xhigh`, and `max`; select a configured variant with a ref such as
  `openai/gpt-6.3-astra@xhigh`.
- When reasoning is active, Responses defaults `reasoning.summary` to `auto`;
  set it to `none` to opt out explicitly.
- `preset: codex` providers can also use `max` when the selected model/backend supports it. Whether a given effort level is accepted is model/provider-specific.

GPT-6.3 Astra's limits and reasoning efforts were checked against its
[OpenAI API model documentation](https://developers.openai.com/api/docs/models/gpt-6.3-astra).
The Codex bindings below were checked against the current Codex model catalog.
Actual relay allocations may be smaller and should follow the gateway's
published model catalog.

Read model limits in this order:

1. `limit.context` is the total window. For most models, input + requested output just needs to fit inside this number.
2. `limit.input` is only needed when the provider also lists a separate input cap. If you omit it, Chord derives the usable input budget as `limit.context` minus the effective planned output budget (`min(max_output_tokens, limit.output)` when both are positive). A declared `limit.input` is always used as-is; do not store `context - output` as an independent input limit.
3. `limit.output` is the model's own output capacity. Chord's default requested output cap (`max_output_tokens`) is `64000`, so Chord plans `min(64000, limit.output)` before the available-context clamp. Set `max_output_tokens` explicitly to choose a different global cap. If a model's real output capacity is below `64000` and `limit.output` is omitted, backends that validate the requested `max_tokens` server-side will reject those requests. Declare `limit.output` for such models, or lower the global `max_output_tokens`.

`parallel_tool_calls` defaults to `true` for Responses and Chat Completions providers. Set it to `false` on a provider, model, or variant only when the backend or workflow requires serial tool calls. Provider-level `user_agent` is also available for gateways that require a specific client identifier.

Provider auth headers are inferred separately from `type`, but can be overridden with `auth_scheme` when a compatible endpoint expects a different credential header:

- `type: messages` → default `auth_scheme: anthropic-api-key` (`x-api-key`)
- `type: responses` → default `auth_scheme: bearer` (`Authorization: Bearer`)
- `type: chat-completions` → default `auth_scheme: bearer`

For an Azure OpenAI Responses endpoint, configure a plain `type: responses` provider with `auth_scheme: api-key` and `store: true`, and remove the Codex identity headers with `compat.request_overrides.headers` set to `null` (see below).

Supported `auth_scheme` values are:

- `anthropic-api-key`
- `bearer`
- `api-key`

Use an explicit override only when the endpoint's auth requirements differ from Chord's transport default. For example, a provider may expose an Anthropic-compatible `/messages` path but require `Authorization: Bearer` instead of `x-api-key`. In that case, keep the same `type` and set only `auth_scheme: bearer`.

For Anthropic's gated 1M context beta, Chord opts in only when the model declares a window of at least 1M tokens (`limit.input` when set, otherwise `limit.context`). Models with smaller declared windows do not receive the beta header. The provider may apply different access requirements and pricing above 200K tokens.

`store` controls whether a Responses backend retains requests and responses server-side. It defaults to `false`. Enable it only when the backend explicitly requires server-side retention and you accept the data-retention trade-off. Do not enable it for `preset: codex`; the official Codex OAuth endpoint rejects `store: true`.

### OpenAI Codex preset

Use catalog-backed pool references to inherit verified model limits:

```yaml
providers:
  codex:
    preset: codex
model_pools:
  default:
    - codex/gpt-6.2-sol
    - codex/gpt-6.2-astra
```

These bindings inherit a `1050000` context window, a `922000` input cap, and
`128000` output capacity. Chord plans `922000` input tokens because a published
input cap takes priority over the `986000` derived from the default `64000`
output budget. The
[chord-models](https://github.com/keakon/chord-models) repository publishes each
model's facts with their sources and pricing scope.

`preset: codex` can use OpenAI / ChatGPT OAuth credentials from `auth.yaml`. OAuth entries are mappings:

```yaml
codex:
  - refresh: rfr_...
    access: eyJ...
    expires: 1774009702606
    account_id: acc_...              # optional; only workspace/account tokens always have this
    account_user_id: u_...__acc_...  # optional; parsed/backfilled in the background when missing
    email: user@example.com          # optional
```

`account_id` is not present for every ChatGPT account. Personal Plus/Pro access tokens may carry only `user_id` and no `chatgpt_account_id`; Chord still uses those credentials as ordinary OAuth bearer tokens and omits the `ChatGPT-Account-ID` header. Features that require a workspace/account id, such as Codex usage / rate-limit polling, skip those credentials until an account id is provided or parsed later.

For large account pools, Chord does not synchronously parse every OAuth JWT at startup and does not block provider initialization when one access token lacks `account_id`. Startup reads only metadata already present in `auth.yaml`; missing `account_user_id`, `account_id`, `email`, and `expires` are parsed and backfilled in the background after the provider is available. When manually converting Codex / sub2api / other login exports, keep any available `account_id`, `account_user_id`, and `email`, but they are not startup requirements.

### Azure OpenAI Responses

Configure an Azure OpenAI Responses endpoint as a plain `type: responses` provider with `auth_scheme: api-key` and `store: true`. Omit the Codex streaming identity headers with `compat.request_overrides.headers` set to `null`:

```yaml
providers:
  azure:
    type: responses
    api_url: https://YOUR-RESOURCE.openai.azure.com/openai/v1/responses
    auth_scheme: api-key
    store: true
    trust_http_400: true
    retry_after_max_s: 86400
    compat:
      request_overrides:
        headers:
          OpenAI-Beta: null
          originator: null
    models:
      gpt-5.5:
        limit:
          context: 400000
          input: 272000
          output: 128000
```

Azure's v1 Responses endpoint can use `/openai/v1/responses` directly; add `api-version` only when you need to pin or opt into a specific version such as `preview`. Store the Azure API key under the same provider name in `auth.yaml`:

```yaml
azure:
  - $AZURE_OPENAI_API_KEY
```

### Google Gemini

```yaml
providers:
  gemini:
    api_url: https://generativelanguage.googleapis.com/v1beta/
    models:
      gemini-3.8-flash:
        limit:
          context: 1048576
          output: 65536
        modalities:
          input: [text, image, pdf]
```

For Gemini, set `api_url` to the native API version root, such as `https://generativelanguage.googleapis.com/v1beta/`, shared by chat and image models. Chord detects `type: generate-content` from `/v1beta`, `/v1alpha`, or Google's official `/v1` root; proxies using `/v1` need an explicit type. Do not append `models`, a model name or an operation. Chord appends `/models/{model}:streamGenerateContent?alt=sse` for chat and `/models/{model}:generateContent` for images. The model map key, such as `gemini-3.8-flash`, is the model ID sent to Gemini.

Gemini 4 Argon supports `low`, `medium` and `high` thinking levels, but not `minimal`. Define them in `variants` and select one with a model reference such as `gemini/gemini-4-argon@high`; omit the variant to use the endpoint default. Do not set both `thinking.budget` and `thinking.level`. Input, thinking, and output share a 1,048,576-token window, while the official `gemini` binding caps `limit.output` at 65,536 for current streaming requests. Enable `compat.generate_content.automatic_continuation: true` for continuation across requests, and configure both the total output budget and model output limit. See [Gemini 4 Argon](./model-configs.md#gemini-4-argon) for setup commands and the catalog tag.

Gemini thinking options use the same unified `thinking` object as other providers (no separate `gemini_thinking` key):

- `thinking.budget` → `generationConfig.thinkingConfig.thinkingBudget`
  - Gemini: ✅ used
  - Anthropic: ⚠️ only when `thinking.type: enabled` (mapped to Anthropic budget mode)
  - OpenAI: ❌ ignored
- `thinking.include_thoughts` → `generationConfig.thinkingConfig.includeThoughts`
  - Gemini: ✅ used
  - Anthropic / OpenAI: ❌ ignored
- `thinking.level` → `generationConfig.thinkingConfig.thinkingLevel` (`minimal|low|medium|high`, Gemini 3+; not all models support `minimal`)
  - Gemini (3+): ✅ used
  - Gemini 2.x / Anthropic / OpenAI: ❌ ignored

Example:

```yaml
providers:
  gemini:
    api_url: https://generativelanguage.googleapis.com/v1beta/
    models:
      gemini-2.5-flash:
        limit:
          context: 1048576
          output: 65536
        modalities:
          input: [text, image, pdf]
        thinking:
          budget: -1
          include_thoughts: true
      gemini-3.1-pro-preview:
        catalog: false
        limit:
          context: 1048576
          output: 65536
        modalities:
          input: [text, image, pdf]
        variants:
          low:
            thinking:
              level: low
          medium:
            thinking:
              level: medium
          high:
            thinking:
              level: high
```

If `type` is omitted, Chord auto-detects it from provider config:

- `preset: codex` → `responses`
- `api_url` path ending in `/responses` → `responses`
- `api_url` path ending in `/chat/completions` → `chat-completions`
- `api_url` path ending in `/messages` → `messages`
- `api_url` path ending in `/v1beta` or `/v1alpha`, or Google's official `/v1` root → `generate-content`

If none of these rules match, set `type` explicitly.

## Built-in model catalog

Chord ships a versioned catalog of coding model facts, documented API connections, and managed endpoint contracts (`openai`, `anthropic`, `gemini`, and `codex`). It is read-only and fully offline: nothing in it probes the network, and it never overrides what you write.

Start with one command:

```bash
chord config add
```

Without arguments it lists the managed presets and your configured providers,
then the wire models each preset is verified to serve, and continues into the
guided setup. `chord config add openai/gpt-6.2-sol` adds a known catalog ID
directly. `add` can create your first config and uses the documented API URL,
wire model ID and API key environment variable. It prints which variable to
export; API secrets are never copied from the catalog. Existing providers keep
their endpoint and credentials. OAuth models also require the printed
`chord auth <provider>` login command.

`add` writes the resolved model settings into `config.yaml` with
`catalog: false`. Limits, modalities, behavior, variants and catalog field-send
rules are saved explicitly, while existing values remain authoritative.
Catalog refreshes do not change these saved settings. Add endpoint-specific
prices in `cost`; the command preserves any existing cost settings.

Documented connections are setup recipes. They do not imply a successful live
request or contribute endpoint-specific reasoning variants or send rules.
Models requiring a workspace-specific or self-hosted URL need an explicit
`--url`. For a custom wire name, use `--catalog <vendor/model>` to borrow facts.
The [chord-models](https://github.com/keakon/chord-models) repository carries
complete evidence, release dates, pricing scope and refreshed discovery
candidates; candidates never supply runtime defaults. `chord config
refresh-catalog` explicitly fetches a tagged update, and ordinary adding stays
offline.

A managed preset stands for a verified endpoint contract. When a provider uses one, Chord fills `type`, `api_url`, and `auth_scheme` only where you left them empty — an explicit value of yours always wins, and a value that contradicts the contract (for example an `auth_scheme` the preset does not use, or a `token_url` on a preset that is not OAuth) is a config error. To point a provider at a different endpoint, remove the `preset` and configure the endpoint explicitly.

Handwritten configurations can use runtime catalog filling. For providers with
a managed preset, models without `catalog: false` receive facts you did not declare:

- `limit.context`, `limit.input`, `limit.output`, and reasoning `variants` are filled only when no config layer declared them. A block you cleared with an explicit null stays cleared.
- A model referenced from a `model_pools` entry but never defined is created from the catalog, so pool references to catalog models work without hand-copied limits.
- Matching is exact within the provider preset. A custom wire name can explicitly bind a stable catalog model with `catalog: openai/gpt-6.2-sol`; `catalog: false` disables all catalog filling for that model.

Only facts the catalog actually verified are filled; unknown facts (such as pricing) stay absent instead of being guessed. Facts carry their verification sources and check dates.

A custom endpoint without a preset can explicitly set `catalog: openai/gpt-6.2-sol` to inherit limits, input modalities and compaction hints. When the protocol matches, it also inherits the catalog's model behavior, `compat`, named variants and Responses field-send rules; the provider retains its URL, credentials and transport settings. Supported reasoning levels do not automatically create `@variant` names: a catalog binding or explicit configuration must define them. See [What a catalog recipe contains](./model-configs.md#what-a-catalog-recipe-contains). Unknown catalog IDs are errors. Structural errors in the selected model or pool block startup or switching; problems in unselected secondary pools appear in the startup notice and `chord doctor config`.

On a managed preset, an explicit `compat.responses.send_*` override still wins over the catalog's field-emission rules. When the binding verified the endpoint never accepts that field, `chord doctor config` reports it as an error — the override is still sent and requests on that model will fail — instead of silently dropping your value.

### Credentials

A provider that declared no credential source in `auth.yaml` falls back to its preset's default environment variable (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`). A declaration that exists but resolves to nothing usable — an unset `$VAR`, an explicit empty list, an empty key — still counts as declared and never engages the fallback, so explicitly configured accounts keep their existing selection semantics.

### Inspecting the catalog

The verified catalog data lives in the public
[chord-models](https://github.com/keakon/chord-models) repository: endpoint
contracts, model facts with their sources and check dates, and reasoning
variants. `chord config add` without arguments browses the managed presets and
their bound wire models; `chord doctor config` prints which snapshot is in
effect. Both work offline against the embedded snapshot.

## Appended thinking translation

If your model outputs English thinking / reasoning and you want an appended translation (for example, Chinese) in the TUI, you can enable `thinking_translation`:

```yaml
model_pools:
  translation:
    - openai/gpt-5.4-mini

thinking_translation:
  target_language: zh-Hans
  model_pool: translation
  max_chars: 1000
```

Notes:

- Only **thinking / reasoning** output is translated, never the assistant final answer. The translation is appended under the corresponding thinking card with a neutral `Translated · <target_language>` header, rendered through the same Markdown / code-highlighting pipeline, and never written back into model context.
- `target_language` and `model_pool` are both required; if either is missing, the feature is disabled. `model_pool` must point to a top-level `model_pools` entry: prefer a separate low-cost translation pool. The pool can contain multiple `provider/model[@variant]` refs; translation runs a **single fallback round** across them in order, moving to the next candidate on failure (including network/5xx/timeout) or when a result is empty, clearly truncated, or in the wrong language.
- `max_chars` (default `1000`) limits the thinking preview sent for translation; only the leading `max_chars` runes are translated, and text past that prefix will not appear in the translated card. Set a smaller value such as `500` for lower latency/cost, or a larger one for more complete translations.
- A temporary failure only skips that one thinking block; it does not block later thinking translations or the main response. Per-provider transport timeouts (one-minute-class by default) still apply, so a stalled model or key can fail over while the rest of the pool gets a chance to run.
- Translations are persisted in the session directory (`thinking_translations.json`) and restored when the session is resumed. A given thinking block is translated at most once: changing `thinking_translation.target_language` later does not re-translate already-stored blocks.

More detailed fields are described in the config reference below.

## auth.yaml

Provider keys must match the provider name in `config.yaml`:

The first-run wizard can create this file for you. It supports either literal API keys or `$ENV_VAR` placeholders.

```yaml
anthropic:
  - "$ANTHROPIC_API_KEY"

openai:
  - "$OPENAI_API_KEY"
```

You can list multiple keys for rotation or backup.

For `preset: codex` OAuth providers, Chord keeps frequently changing runtime status (quota snapshots, reset times, last warm-up timestamps, shared OAuth status cache) in `auth.state.json`, not in `auth.yaml`.

That split is intentional:

- `auth.yaml` remains the user-edited source of truth for credentials and stable OAuth fields such as `refresh`, `access`, `expires`, `account_id`, and `email`; empty OAuth fields are omitted when Chord rewrites the file, and OAuth `status` does not belong in `auth.yaml`;
- `auth.state.json` is machine-managed shared runtime state. Normal entries are keyed directly by `account_user_id` below each provider so quota / reset updates and account states such as `expired`, `deactivated`, and `invalidated` do not constantly rewrite `auth.yaml` while the user may also be editing it. Refresh-only credentials whose account is not known yet can temporarily use a `refresh_sha256:<digest>` state entry until the first successful refresh backfills `account_user_id`. State entries without a matching `auth.yaml` OAuth credential, and unrecognized legacy state-key formats, are removed by `chord auth state clean`.

For OAuth credentials with `access`, the access token must carry parseable account and user/account-user claims. If `auth.yaml` already has `account_id`, the token's account ID must match; otherwise the access token is rejected as a mismatched credential. Chord can also keep a refresh-only OAuth entry (`refresh` without `access`) and refresh it on first use; after a successful refresh, Chord extracts `account_id` and switches runtime state to the `account_user_id` key.

If refresh fails unrecoverably before the account is known, Chord records the invalid state under `refresh_sha256:<digest>` so `chord auth state clean` can remove the unusable credential later. An OAuth entry with neither `access` nor `refresh` is unusable.

`expires` is the access-token expiry timestamp in Unix milliseconds. When `access` contains a JWT `exp` claim, Chord uses that value as the most accurate expiry metadata and can cache the resulting expiry in `auth.state.json` without storing the access token there. A missing or locally expired `expires` value does not by itself mark an OAuth slot `expired` or unhealthy. Chord still tries the existing access token first, and only after an authentication failure will it refresh the credential or mark it expired if recovery is impossible.

Typical `auth.state.json` content looks like:

```json
{
  "openai": {
    "user-1__acc-1": {
      "account_user_id": "user-1__acc-1",
      "account_id": "acc-1",
      "email": "user@example.com",
      "expires": 1774009702606,
      "status": "expired",
      "updated_at": 1774009702606,
      "last_warmup_at": 1774009702606,
      "codex_primary_used_pct": 12.5,
      "codex_primary_window_minutes": 60,
      "codex_primary_reset_at": 1774013302000,
      "codex_secondary_used_pct": 40,
      "codex_secondary_window_minutes": 10080,
      "codex_secondary_reset_at": 1774600000000
    }
  }
}
```

The `status` field is authoritative only in `auth.state.json`. Chord writes `expired` when an access token can no longer be used and the credential cannot be refreshed (including missing, invalid, expired, or reused refresh tokens), `deactivated` when the service reports a disabled/banned account, and `invalidated` when the account must be re-authenticated. Any non-empty status makes that OAuth slot unselectable until it is cleaned up or replaced.

These cached Codex quota/reset fields are restart-stable scheduling and display hints, not hard blocks by themselves:

- they help startup / first-pick ordering choose accounts that are more likely to still have quota;
- they let key switches immediately show the last cached snapshot before a fresh warm-up completes;
- they do **not** by themselves make the account absolutely unselectable;
- real hard blocking still comes from confirmed request failures and runtime cooldown state.

## Environment variables in auth.yaml

Provider credentials in `auth.yaml` support environment-variable expansion for scalar API-key values:

```yaml
anthropic:
  - "$ANTHROPIC_API_KEY"

openai:
  - "${OPENAI_API_KEY}"
```

Expansion is applied when the scalar starts with `$`. Unset variables expand to an empty string and are filtered out, unless the YAML value is a literal empty string. This expansion applies to `auth.yaml` credentials, not generally to every field in `config.yaml`.

If you intentionally need an empty API key, write a literal empty string:

```yaml
local-provider:
  - ""
```

Do not rely on an unset environment variable for this case. An unset `$ENV_VAR` is treated as a missing credential and is filtered out.

## Provider key selection

When a provider has multiple API keys / OAuth accounts, Chord uses two settings: `key_rotation` controls when Chord reselects a key, and `key_order` controls how Chord chooses among selectable keys.

- `key_rotation: on_failure` (default): keep using the current key until it fails, cools down, or becomes unusable.
- `key_rotation: per_request`: reselect a key before every request; useful for load balancing across independent keys.
- `key_order: sequential` (default for non-Codex providers): choose in stable key order, generally preferring the least-recently-used selectable key.
- `key_order: random`: choose randomly among selectable keys.
- `key_order: smart`: Codex providers only. Prefer healthy OAuth accounts with better quota headroom and reset timing.

`key_rotation` only rotates credentials / API keys. It does not rotate models; model selection still follows the model pool sticky cursor and fallback logic.

Loop mode still follows the configured `key_rotation` / `key_order`. For Codex long-running loops, keep the default `key_rotation: on_failure` if you prefer stable transport/cache continuity; explicitly use `per_request` only when you want to distribute quota across multiple accounts.

## OAuth

Only providers with `preset: codex` are treated as OAuth providers.

For Codex providers, prefer configuring only `preset: codex` plus model settings. Do not manually override preset-managed fields such as `api_url`, `token_url`, `client_id`, `type`, `store`, `responses_websocket`, or `supported_service_tiers` unless you are deliberately testing transport internals. The preset selects the official OAuth transport, Responses endpoint, WebSocket/cache defaults, quota polling, smart key ordering, and service-tier capability.

It does not define a separate HTTP request body or force a Codex User-Agent: non-Codex `type: responses` providers use the same Responses wire shape described above, and all providers default to `User-Agent: chord/<version>`. Use `supported_service_tiers` when you need an explicit tier matrix.

Codex OAuth account selection is controlled by `key_rotation` / `key_order` in [Provider key selection](#provider-key-selection). Codex defaults to `key_order: smart`, which considers quota snapshots, soft cooldown, and reset timing when choosing an account.

`smart` ranks selectable Codex OAuth accounts by preferring:

- accounts whose cached snapshot has no tracked window at `100%` used; a `100%` window is tried last but is not a hard block by itself;
- accounts with remaining quota in the shorter primary window (for example the 5h window), choosing the nearer primary reset first so soon-expiring quota is used before it is wasted;
- then accounts with remaining quota in the longer secondary window (for example the 1w window), again preferring the nearer secondary reset;
- then higher remaining headroom when the comparable windows reset at the same time;
- still falling back to unknown / stale candidates when no better option exists.

When a Codex client becomes active, Chord may also background-probe additional OAuth slots to refresh cached headroom snapshots. That warm-up is best-effort, low-concurrency, cancels when the active client is replaced, and only refreshes cached quota state; authentication failures from usage probes do not mark OAuth credentials unusable.

Warm-up priority is also state-aware:

- OAuth slots that have never been warmed up in shared state are probed first;
- older cached entries are refreshed before recently refreshed ones;
- after warm-up or polling returns a newer snapshot, Chord writes it to `auth.state.json` and other processes adopt it lazily when they next read key-selection or rate-limit state.

```bash
# auto-select a configured codex provider
chord auth

# explicitly choose a provider
chord auth codex

# headless / SSH environments
chord auth codex --device-code
```

## Model pools (selecting provider/model)

Chord selects the active model via **named model pools**. Each pool entry should be a full `provider/model[@variant]` reference so the provider endpoint, auth, protocol, and variant tuning are unambiguous.

Pool definitions live in `config.yaml` (global or project-level). Agent configs
may reference pool names to restrict access; they cannot define inline pools.

### Define model pools in config.yaml

```yaml
# ~/.config/chord/config.yaml or .chord/config.yaml
model_pools:
  thinking:
    - anthropic/claude-opus-5
    - openai/gpt-5.5
  non-thinking:
    - anthropic/claude-sonnet-4
```

Project-level `.chord/config.yaml` `model_pools` are merged into the global config
(same-name pools override).

### Reference pools from agents (optional)

Agents do not need to set `model_pools`. If omitted, the agent can use every
pool defined in merged `config.yaml` `model_pools`, sorted by pool name. Add
`model_pools: [...]` only when you want to restrict that agent to a subset or
customize its fallback order.

```yaml
# ~/.config/chord/agents/builder.yaml or .chord/agents/builder.yaml
name: builder
mode: main
model_pools: [thinking, non-thinking]
```

```yaml
# .chord/agents/reviewer.yaml
name: reviewer
mode: subagent
model_pools: [thinking]
```

When no pool has been explicitly selected, Chord falls back to the agent's first
allowed pool: the first entry in `model_pools: [...]` when configured, otherwise
the alphabetically first top-level pool. For SubAgent roles, `/models --agent`
sets the default for new tasks.

At runtime, use `/models` to switch the pool for the **current view**. In the main
view this still means the current main role, with the existing per-project
persistence across restarts and switching semantics. In a normal SubAgent view it changes only that durable task's pool and
does not wait for the main request or other SubAgents.

The task uses the new pool's full fallback chain on its next LLM request, even if
the currently selected `provider/model` exists in both pools; in-flight requests
keep using their starting snapshot. The choice can be changed while the task is
parked and survives restore. A workflow-pinned pool cannot be overridden, and
external-backend or settled tasks cannot be switched. `/models --agent <name>
<pool>` sets the default pool for new tasks of that SubAgent role; existing tasks
keep their own selections.

User messages submitted while the main agent is busy remain queued until a safe
request boundary. Boundaries include a normal request start, the first attempt of a
retry round after key cooling or backoff, and the attempt against the next fallback
model. Messages queued by that point are committed to the conversation and included in
that request. Chord never
rewrites a provider request that is already in flight and never inserts messages while
rotating keys within one round; messages arriving after an attempt starts wait for the
next boundary.

On a clean shutdown, messages still queued for the next request are written to
conversation history, so a resumed session includes them in your next request instead
of dropping them. Messages left by an unclean exit stay in the durable queue and appear
as restored pending input.

## Reusing protocol templates with YAML anchors

`model_templates` is a YAML anchor namespace local to each file. Chord accepts
the top-level container without interpreting its entries, then reads the
expanded model entries under `providers`. The global and project files do not
share anchors: a project config can define and use its own `model_templates`
anchors, but cannot reference an anchor from the global config, and the key
itself is not merged.

Merge keys (`<<:`) copy the referenced mapping into the current entry **at the
key level**, and the current entry wins on conflict:

- Scalar fields (`reasoning.effort`, a `compaction` fraction) simply replace
  the inherited value.
- Nested objects are replaced **as a whole**, not merged field by field:
  overriding with `limit: {context: 1050000}` on a template that already
  declared `limit: {context: 1000000, output: 128000}` silently drops the
  inherited `output`. Write the complete block for anything you override
  (`limit`, `cost`, `compaction`, `variants` entries, `modalities`, ...).
- The same rule holds along a chain (`gpt-5.6-luna: &gpt-5-6-luna {<<: *gpt-5-6-base}`):
  the deepest entry wins per whole key.
- You cannot *unset* a field an ancestor template declares: override it with
  a concrete value, or stop referencing that template. `compaction.threshold: 0`
  and `compaction.reminder: -1` are the documented exceptions that disable
  those two behaviors explicitly.

This page covers protocol and field semantics. For how model facts reach
your config and how to connect a model, see
[Model configuration](./model-configs.md).

```yaml
model_templates:
  chat-thinking: &chat-thinking
    limit:
      context: 200000
      output: 64000
    compat:
      # DeepSeek and GLM Chat APIs document max_tokens, not the OpenAI
      # reasoning-model default max_completion_tokens.
      request_overrides:
        rename_body_fields:
          max_completion_tokens: max_tokens
        body:
          # Gateways for the model families listed in "Thinking behind a Chat
          # Completions gateway" (model-configs.md) get this object written
          # automatically; the override covers other backends — and any extra
          # field of the same object, such as GLM's clear_thinking.
          thinking:
            type: enabled
      # Replays native reasoning_content and accepts portable visible
      # reasoning from other wire families without injecting request fields.
      reasoning_continuity:
        mode: openai_visible

  responses-thinking: &responses-thinking
    limit:
      context: 200000
      output: 64000
    reasoning:
      summary: auto

  messages-thinking: &messages-thinking
    limit:
      context: 200000
      output: 64000
    thinking:
      type: adaptive
    compat:
      # Compatible endpoints should not receive Anthropic beta headers unless
      # their own documentation opts into them.
      request_overrides:
        headers:
          anthropic-beta: null

providers:
  chat:
    type: chat-completions
    api_url: https://example.com/v1/chat/completions
    models:
      chat-model: *chat-thinking

  responses:
    type: responses
    api_url: https://example.com/v1/responses
    models:
      responses-model: *responses-thinking

  messages:
    type: messages
    api_url: https://example.com/v1/messages
    models:
      messages-model: *messages-thinking
```

Model field semantics:

- `limit.context`: total request window when the provider publishes one. If it
  is omitted and both `limit.input` and `limit.output` are positive, Chord
  derives it as `input + output`; an explicit `context` always takes priority.
- `limit.input`: independent input cap when published. A declared value is
  authoritative and used as-is, even when it is not additive with
  `limit.output` inside the window. If omitted, Chord derives the prompt
  budget as `limit.context` minus the effective planned output budget
  (`max_output_tokens`, default `64000`, capped by a positive `limit.output`).
  This also works when a model's output capacity equals its total context.
  For example, a 1M window with a requested 64K output budget leaves 936K
  for input. This calculation never changes an explicit `limit.input`.
  The reserve is a local planning budget, not a guarantee of server enforcement:
  Responses omits `max_output_tokens` unless
  `compat.responses.send_max_output_tokens: true` enables the field.
- `limit.output`: model output capacity. Chord computes a request output budget
  from `max_output_tokens` and remaining total-context space. The server only
  receives that cap on transports that emit the output-limit field.
- `reasoning.effort`: reasoning depth. Chord keeps no local whitelist: whatever
  level the provider supports reaches the upstream unchanged, and the Responses
  wire also normalizes whitespace and casing before sending.
  - Chat Completions sends top-level `reasoning_effort`.
  - Responses sends `reasoning.effort` and optional `reasoning.summary`.
- `reasoning.effort_map`: maps the canonical effort value to the wire value the
  provider actually accepts, for example `{high: max}` when a gateway exposes
  `max` for Chord's `high`. The mapping applies to the final resolved effort,
  so variant-level maps replace the model-level map for that variant.
- `reasoning.summary`: Responses reasoning summary request. Supported Chord
  values are `auto`, `concise`, `detailed`, and `none`. When reasoning is
  active, omission defaults to `auto` so cross-provider replay retains portable
  summary text; use `none` to opt out explicitly.
- `thinking`: Messages-compatible extended thinking. `type: adaptive` combines
  with `thinking.effort`, which Chord sends as `output_config.effort`.
- `text.verbosity`: optional OpenAI-compatible visible-text verbosity hint.
- `variants`: named model parameter overrides selected with refs such as
  `provider/model@high`.
- `cost`: optional USD-per-million-token estimates. It can include input/output,
  cache prices, service-tier multipliers, and long-context input tiers.
- `modalities.input`: supported input kinds: `text`, `image`, and `pdf`.
- `supported_service_tiers`: accepted non-standard tiers such as `fast`,
  `ultrafast`, or `slow`; price multipliers are configured separately under
  `cost`. `ultrafast` is opt-in only and is never a preset default.

Compatibility fields:

- `compat.request_overrides.body`: recursively merges arbitrary JSON into the
  final protocol request. A `null` value deletes that field. For Responses,
  Chord's system prompt remains the developer input item; a non-null explicit
  `body.instructions` override adds the top-level field rather than replacing
  that prompt.
- `compat.request_overrides.rename_body_fields`: renames a final request field
  while preserving Chord's dynamically computed value. Use this for differences
  such as `max_completion_tokens: max_tokens`.
- `compat.request_overrides.headers`: sets arbitrary request headers. A `null`
  value removes a Chord default header, for example `anthropic-beta: null` on a
  compatible Messages endpoint.
- `compat.reasoning_continuity.mode`:
  - `none`: no provider-specific visible reasoning replay.
  - `openai_visible`: replays unchanged assistant `reasoning_content` during
    Chat Completions tool loops and accepts portable visible reasoning from other wire families as `reasoning_content`. It does not inject request fields; configure those with `request_overrides.body`. On the first attempt Chord still optimistically replays chat-native reasoning to any Chat Completions target, even across providers, so documented in-provider upgrades such as Kimi K2.6/K2.7 to K3 and same-model provider fallback both keep continuity.

    If a target rejects that request, Chord degrades the target for the rest of the session while keeping completed tool calls and paired results structured until strict compatibility requires text facts. On `openai_visible` Responses targets whose thinking mode requires replayed function-call turns to carry reasoning, Chord replays the native plaintext `reasoning_text` when available.

    For turns that lost their native reasoning (for example after a cross-provider model switch), a backend rejection escalates the replay to plain-text historical tool records, so the continuation no longer needs the missing reasoning. For third-party OpenAI-compatible gateways, Chord keeps the configured endpoint and does not redirect to DeepSeek's official `/beta` endpoint.

    A reasoning-only output truncation may receive one bounded request-only reasoning replay on that same endpoint; if the gateway rejects it, Chord falls back to the ordinary recovery prompt.
  - `anthropic_unsigned`: opt-in for Messages-compatible models such as
    DeepSeek/GLM endpoints that return visible `thinking` blocks without Claude
    signatures. Unsigned thinking is replayed natively only to the same
    provider/model on the first attempt. For compatible targets, portable
    visible reasoning from other wire families is converted into unsigned
    `thinking` blocks instead of being injected into assistant text.
  - Responses, signed Claude Messages, and Gemini otherwise use their
    protocol-native continuity mechanisms automatically. Chord captures opaque encrypted/signature state and replays it only where the target wire and provenance permit. Across incompatible protocols, portable visible reasoning is converted only when the target has a structured carrier (`openai_visible` or `anthropic_unsigned`); otherwise it is dropped. Opaque state is never fabricated, and reasoning is never injected into ordinary assistant content.

    Completed tool facts are converted to the target protocol's structured representation whenever possible and textified only if a target rejects that shape. The achieved degradation level is remembered per target.
- `compat.reasoning_continuity.reasoning_replay`: selects how much reasoning Chord replays from completed turns (everything before the last user message). DeepSeek Chat/Messages always preserve the complete reasoning history; for other targets the default `current_turn` strips completed-turn reasoning, `all` replays it unchanged, and `none` also strips the current turn.

  Completed turns are stripped by default to keep the request small. Anthropic filters prior-turn thinking blocks server-side and bills only the blocks the model actually sees, so omitting them costs nothing there; targets that replay history verbatim charge for every retained token, which is why the contracts listed below opt into `all`. The policy covers every reasoning payload — plaintext `reasoning_content`, unsigned `thinking` blocks, and provider-bound native thinking (signed Claude blocks, Responses reasoning items, Gemini thought signatures) — while the tool trajectory, including call/result pairing, always survives the strip.

  Set `all` when the target's contract requires the complete assistant history (Kimi K3 and `keep: all` models, Qwen `preserve_thinking`, GLM `clear_thinking: false`, Xiaomi MiMo; DeepSeek Chat/Messages already keep it without this setting); historical reasoning is then replayed unchanged and billed on every request. Set `none` only for an endpoint you verified accepts a request without the current turn's reasoning. Current-turn reasoning — everything after the last user message, including its tool loop — is otherwise replayed unchanged.

  Anthropic also binds each thinking block to the conversation prefix that produced it: when a history rewrite invalidates that binding and the API rejects the replay with an invalid-signature error, Chord retries once with the thinking blocks dropped and keeps the turn's text and completed tool facts.

  Request-scoped turn overlays (per-turn `<system-reminder>` hints) are not counted as user turns, so an overlay appended at the tail cannot shift the completed-turn boundary past the current turn and strip the reasoning the backend consumes in this turn's tool chain.
- `compat.forced_tool_choice.suppress_in_thinking`: downgrades loop-forced
  `tool_choice: required` to the backend default while reasoning/thinking is
  active. Enable it only for OpenAI-compatible endpoints that reject forced
  tool choice in thinking mode; ordinary tool availability and automatic tool
  choice still work.
- `compat.forced_tool_choice.auto_only`: downgrades any non-auto `tool_choice`
  to the backend default unconditionally. Enable it for backends that only
  support `tool_choice: "auto"` and reject `required`, `none`, or named
  choices with a 400; automatic tool choice still works. Chat Completions,
  Messages, and Gemini omit the field; Responses still sends an explicit
  `tool_choice: "auto"` unless `compat.responses.send_tool_choice` is false.
- `compat.thinking_toolcall`: enables a provider-specific parser for gateways
  that encode tool calls inside visible reasoning text. Leave disabled unless
  the gateway requires that format.

Provider-level `compat` values are defaults. A model-level `compat` block can
override them for one model.

Request overrides apply to HTTP transports after Chord has constructed the
protocol request. Configuring them on a Responses provider disables its
WebSocket transport for that request so the final JSON patch can be honored.

## Project-level config

If a project needs local defaults, create this file at the project root:

```text
.chord/config.yaml
```

Common uses include:

- Project-specific LSP / MCP / Hooks / Skills settings

Permission rules are not a `config.yaml` key; project permissions live in `.chord/agents/<role>.yaml`. See [Agent config](#agent-config).

### Trust gate for project configuration

Chord only asks for confirmation when the project layer changes something
that can start a process, send requests or credentials to a destination the
project chooses, or let a role act without confirmation. At discovery it
compares the project declarations against the configuration that would be in
effect without them (global config plus built-in and global roles). A layer
with no such high-risk change is applied silently. Commands, skills, saved
workflows, and agents that stay within the existing side-effect policy are
guidance you can still invoke or decline at use time, and choosing among the
providers you already configured is model selection, so neither needs a
blanket approval.

The changes that require confirmation are:

- MCP servers, hooks, and LSP servers. They start local processes or connect
  to remote services.
- A provider the project adds, or a change to where an existing provider
  sends requests and what it sends: its endpoint, OAuth settings, preset,
  request overrides, compatibility settings, emulation, model-level image or
  native-tool endpoints, and similar fields. Timeouts, retries, rate limits,
  key rotation, compression, the User-Agent, and model limits, thinking, or
  cost metadata do not need confirmation, and neither does adding a model
  that only sets those fields.
- The global model proxy, a provider proxy, or the web-fetch proxy.
- Enabling automatic memory extraction. Chord may then send eligible prior
  project sessions to `memory.model_pool` or, when no dedicated pool is set,
  to the current main agent model pool.
- Changing `worktree.root`. It controls where new checkouts are created and
  also contributes a container to path-permission matching.
- Changes to what an enabled hosted tool sends or how it runs: its provider
  declaration, request options such as headers, execution settings, or native
  request mapping. The prompt names the tool, affected targets, and kind of
  change without showing the raw declaration or header values.
- An agent whose rules can run `shell`, `write`, `edit`, `apply_patch`,
  `delete`, `NotebookEdit`, or `web_fetch` without confirmation where the
  role it is compared with still asks or denies. A project agent that
  replaces an existing role is compared with that role. A new agent is
  compared with the `builder` role, including your global override of it.
  Widening other tools, or turning a deny into an ask, does not need
  confirmation, because Chord still asks before each such call.
- An agent that declares its own MCP servers, adds an external backend, or
  changes its `command`, `launch_args`, or `env`. These declarations start a
  local process when that role is delegated, regardless of its tool
  permission rules.

Pool order, pools used by context compaction, thinking translation, image
generation, memory, or hosted tools, and the pool a role uses do not need
confirmation. Every pool target must name a configured provider, and a
provider the project adds or redirects is gated on its own.

A declaration that cannot be parsed is treated as high-risk rather than
being assumed safe. When confirmation is needed, the prompt lists only the
high-risk change under its source file, with the capability it adds: the
program an MCP server, hook, or LSP server starts, the endpoint it contacts,
or the tools a role runs without confirmation. Unrelated declarations are not
shown.
**Apply for this run only** loads the layer without saving an authorization,
the same as `--trust-project-config`. Skipping starts
Chord with global settings; project agents, commands, skills, and settings
do not load.
Configuration, agent definitions, and command templates are applied from
the same captured bytes used for assessment and disclosure. Edits after
discovery cannot substitute different content into the current launch.
If project declarations change during worktree setup after a one-time
approval, Chord asks again using the new assessment. The new approval is
also for the current run only. If Chord cannot assess the changed
declarations, it skips the project layer.

Project declaration reads are limited to 1 MiB per file and 16 MiB in total,
including skill bodies and sidecars. Exceeding either limit stops discovery
and fails startup with the file path. Split oversized declarations or remove
unused ones, or use `--skip-project-config` to start with global settings.
These limits do not change how user-owned global skills are loaded.

**Apply and remember** records what was approved for the project: the
declaration files and the exact content of each high-risk change. After the
files change, Chord applies them without asking as long as every high-risk
change is still the one you approved. A new high-risk change, or any edit to
an approved one, asks again and lists only those changes. Approving again
replaces the earlier approval, so restoring content you approved before also
asks again. A low-risk layer is applied
without a stored authorization and is re-assessed on every start, so a later
edit that introduces a high-risk change, or a global-baseline change that
promotes the delta, is still gated. Restarting inside a linked worktree or
subdirectory reuses an authorization only while the same files are in
effect; new skill directories there stay out of the catalog until
authorized.

Non-interactive entries (`chord headless`, ACP, `chord mcp login`, and the
provider login and refresh flows under `chord auth`) refuse to apply an
unauthorized high-risk project layer and exit with instructions. Pass
`--skip-project-config` to ignore the project layer for one run, or
`--trust-project-config` to apply the current files without saving an
authorization.

Authorizations are stored in `project-trust.json` under your state directory
(`~/.local/state/chord/project-trust.json` by default, or under
`$CHORD_STATE_DIR` when set). `chord doctor config` shows the authorization
status, the discovered sources, the fingerprint, and the store path; a layer
applied without confirmation is reported as applied (low-risk, no
confirmation required). `chord doctor config --revoke-project-trust` drops the recorded authorization
for the current project. The gate covers what the configuration declares, not everything a
repository contains: executed scripts, dependencies, and ordinary source
code are not part of the authorization, and `AGENTS.md` instructions and
project memory stay guidance-only.

## Provider request compression

Provider-level `compress` selects the encoding for upstream request
bodies: `gzip`, `zstd` or `off`. Leaving it unset takes the provider preset's
own choice — `preset: codex` sends `zstd` request bodies the way the Codex
client does, every other preset sends them uncompressed. It is different from
context management (compaction / reduction): it only changes HTTP request
transfer encoding and does not summarize or remove conversation history.

```yaml
providers:
  openai:
    compress: gzip
  codex:
    preset: codex        # zstd request bodies by default
  codex-proxy:
    preset: codex
    compress: off        # this proxy rejects compressed bodies
```

`compress: off` is the only way to opt a preset-defaulted provider out: an
omitted `compress` means "use the preset default".

Chord compresses the request body only if compression reduces the payload
size; otherwise it sends the request uncompressed. Compression failures are
logged and the request is sent uncompressed too. The response direction is
unaffected: Chord still advertises only `gzip` responses and decodes them
itself.

> **Note:** Outside the Codex preset, set `compress` only when your provider or gateway is known to accept compressed request bodies: `api.anthropic.com` accepts `gzip` (not `zstd`), most OpenAI-compatible gateways accept neither.

Provider/model requests identify the client with `User-Agent: chord/<version>` by default. Set provider-level `user_agent` only when a provider or gateway requires a specific value:

```yaml
providers:
  gateway:
    user_agent: RequiredGatewayClient/1.0
```

This setting also applies to Responses HTTP requests, Codex OAuth requests, Codex usage polling, and Responses WebSocket handshakes for that provider. WebFetch uses its own `web_fetch.user_agent`.

To send a Codex-style User-Agent, set the captured Codex value explicitly and keep it updated when the Codex client version or terminal changes:

```yaml
providers:
  codex:
    preset: codex
    user_agent: "codex-tui/0.139.0 (Mac OS 15.3.2; arm64) ghostty/1.3.1 (codex-tui; 0.139.0)"
```

Chord can build that header itself — see [Client emulation](#client-emulation).

## Client emulation

Chord can present as another CLI client on the wire. The top-level `emulation`
block defines what each client's identity is made of, and the `emulate` key on
a provider — or on a single model — selects the client to present as. Nothing
emulates until something references a client by name: endpoints that keep
receiving Chord's own request face keep it byte for byte, so only the providers
pointed at a client-expecting relay change.

```yaml
emulation:
  codex:
    version: 0.50.0

providers:
  relay:
    type: responses
    emulate: codex
    api_url: https://example.invalid/v1
```

The `emulate` value names a client defined under `emulation` (`codex` or
`claude`). A model-level `emulate` overrides the provider value for that model,
and an empty one inherits it. A selector that cannot work — an unknown client
name, a client whose wire protocol the provider does not speak, or a payload
that is missing or incomplete — is reported as a config error, and the provider
or model keeps Chord's own identity.

Emulation does not change request-body compression: an omitted `compress`
keeps following the provider preset (see
[Provider request compression](#provider-request-compression)). Only
`preset: codex` sends zstd by default; a provider that only emulates the Codex
client stays uncompressed unless `compress` says otherwise, because a relay
selected for the emulation does not necessarily accept compressed bodies.

### Codex client

`emulation.codex` needs one field, `version`: the Codex client version to
imitate. Codex reports its version nowhere else on the wire, so there is no
default to assume. The emulation rides on the transport `preset: codex`
selects, and only a `type: responses` provider acts on it. Such a provider
sends:

- `tool_choice` and `parallel_tool_calls` in every body, including requests that
  declare no tools (summarization, compaction);
- `User-Agent: codex-tui/<version> (<OS> <os version>; <arch>) <terminal> (codex-tui; <version>)`,
  built from the machine Chord runs on: the macOS product version, or the Linux
  distribution and release from `/etc/os-release`, the CPU architecture, and the
  terminal — `TERM_PROGRAM`, then the per-terminal markers that survive a
  multiplexer, then `TERM`;
- `originator: codex-tui`, the client name the Codex TUI reports — providers
  without the selector keep sending `originator: codex_cli_rs`.

### Claude Code client

`emulation.claude` needs three fields, and none has a built-in default: the
values are user-supplied, so updating Chord can never silently change the wire
identity a relay has already seen.

```yaml
emulation:
  claude:
    version: 2.1.311
    sdk_version: 0.128.0
    runtime_version: v26.12.1
```

With a provider or model set to `emulate: claude`, a `type: messages` provider
adds on top of its own request:

- `User-Agent: claude-cli/<version> (external, cli)`;
- the Stainless headers the official SDK sends (`X-Stainless-Lang`,
  `X-Stainless-Runtime`, `X-Stainless-OS`, `X-Stainless-Arch`,
  `X-Stainless-Package-Version`, `X-Stainless-Runtime-Version`,
  `X-Stainless-Retry-Count`, `X-Stainless-Timeout`), with the OS and
  architecture taken from the machine Chord runs on and the timeout reporting
  the provider's stream cap (600 seconds when none is set);
- `X-Claude-Code-Session-Id`, a UUID derived from the local session: it stays
  the same across restarts, resumes and compactions, stays distinct per
  SubAgent, and survives a fallback to another endpoint;
- `metadata.user_id` upgraded to the client's JSON shape, pairing a
  machine-level `device_id` (persisted as `claude_device_id` under the config
  home) with the same derived session UUID.

The emulation is additive: the request body keeps Chord's layout, and the
identity rides in request headers and `metadata.user_id`.

To fill the three version fields, copy what the client itself reports:

```console
claude -v
ANTHROPIC_LOG=debug ANTHROPIC_BASE_URL=http://127.0.0.1/ ANTHROPIC_AUTH_TOKEN=1 claude -p "hi" 2>&1 | grep -m2 -iE 'stainless-(package|runtime)-version'
```

An explicit provider `user_agent` still wins over a generated one.

## Provider retry delays

Provider-level retry settings control each target's generated delay before its
next retry attempt. During a request, each target counts its own consecutive
failures and tracks its own next ready time; configured backoff follows that
target's failures rather than the pool-wide round number. The first round of a
request starts at the current sticky model-pool cursor and walks the pool
entries and their eligible keys in configured order, circularly, without
sleeping between fallback targets. A later round starts at the target after
the one invoked last and skips targets that are not ready yet. An attempt that
succeeds ends the request and that target becomes the sticky cursor, so the
next request starts there with that provider's settings. The wait before the
next round uses the earliest eligible target retry time. An unconfigured target
honors a valid `Retry-After` bounded by `retry_after_max_s`, while an
explicitly configured target uses its configured retry pacing instead.

Retry advice in Responses stream errors and WebSocket error frames follows
the same cap as HTTP headers. Retryable stream errors and HTTP 5xx responses
with valid advice cool the failed key; healthy keys and fallback models remain
eligible. Advice does not make a terminal error retryable. In WebSocket errors,
a valid `Retry-After` takes precedence over `resets_in_seconds`.

Model-pool retry classification follows the scope of the failure:

- A user cancellation, session switch, shutdown, unknown external outcome, or
  another non-replayable operation stops the request. Chord does not replay it
  against another model.
- A request-shape or permission failure that is independent of the target
  model stops the pool. Examples include malformed message/tool history,
  missing required fields, and a confirmed tenant or account denial.
- A target-specific incompatibility skips that target and tries the next
  eligible pool entry. Examples include a real `model_not_found`, unsupported
  tool/reasoning capability, an insufficient context window, or a protocol
  contract that only that target rejects.
- Temporary upstream failures try other eligible targets immediately.
  This includes HTTP 429, 500, 502, 503, 504, 529, provider capacity
  exhaustion, and connection failures. After the pool is exhausted, each
  target's own retry or cooling deadline determines the next round.
- A 401/403/429 caused by one credential is handled at key scope first. Chord
  rotates keys on that target; when no key can proceed, it advances to other
  targets. An account-wide revocation, deactivation, or quota reset remains
  authoritative and is not fixed by retrying the same account.

The HTTP status is authoritative for server failures unless the response
contains an explicit client-contract refusal or a clear request-shape signal.
A compatible gateway may return `invalid_request_error` or `model_not_found`
in the body of a 5xx capacity response; Chord still treats that capacity
failure as temporary and keeps the fallback path eligible. A client-error
status such as 400 or 422 is classified by its request and target signals
instead.

Within one round, the same key on the same target fails at most once. An
ordinary retryable failure moves to another key of the current provider that
has not failed in this round, then to the next target. `key_order` still
chooses among the keys that remain, so `sequential`, `random`, and `smart`
keep their preference. A determinate parameter, model-compatibility, or
request-shape error skips the rest of that target's keys, and the request
continues with other targets or ends under the rules above.

Cooling, backpressured, and unavailable entries are skipped when the walk
reaches them. With entries A, B, and C in default order and two keys on B, the
first round from A runs `A → B1 → B2 → C`, and the next round starts at A when
every target can still be retried. With C cooling and A ready, the walk goes
from B2 past C to A. With A and C both cooling and B ready, the next round
starts at B1. A key that already failed in this round stays excluded until the
next round even if its cooldown ends. A target that only cooled is tried when
it is ready and the walk reaches it.

```yaml
providers:
  gateway:
    retry_backoff: exponential
    retry_delay_ms: 500
```

- `retry_backoff: exponential` is the default. It starts at `retry_delay_ms`
  (default `1000`) for a target's first consecutive failure and doubles with
  each further failure of that target, capped at 60 seconds.
  If you omit both retry settings, Chord randomizes each target's wait between
  half and all of that failure's delay to spread out requests after an outage.
- `retry_backoff: fixed` uses `retry_delay_ms` for every retry attempt of each
  target.
- `retry_backoff: none` turns off configured retry backoff. An ordinary 429
  still marks the failed key as recovering without a timed cooldown,
  including when it carries `Retry-After`, so healthy keys and fallback
  targets stay preferred. A target whose server failure produces no usable
  reply retries immediately only while no other non-exhausted target remains
  in the pool, such as in a single-model pool or after siblings reach terminal
  failures or spend their attempt budgets. While an eligible sibling remains, including one
  waiting on its own backoff or cooldown, the zero-delay target uses the
  built-in failure ladder based on its own consecutive failures: waits start
  at 1 second, double per failure with jitter, and cap at 20 seconds. Retry
  rounds remain unlimited unless `stream_retry_rounds` sets a per-target
  attempt budget. Requests that never reach the server (DNS resolution, dial,
  TLS verification) always use this ladder independently of this setting,
  including in a single-model pool. The final wait is the longer of the ladder
  and the configured backoff, so under `exponential` it keeps growing past 20
  seconds up to that mode's 60-second cap.
- `retry_delay_ms` accepts `0` through `60000`; `0` / omitted means 1000ms.
  Invalid modes, negative values, and values above the cap are reported as
  configuration problems and fall back to the default; they do not block startup.

A retry round that pauses before its next attempt shows that wait in the status
bar as a countdown to the attempt (`↺ round 12 · retry in 45s`). A round with no
delay re-probes immediately and keeps showing how long the retry has been
running, since it has no wait to count down.

For an ordinary 429, a confirmed quota reset window wins. Otherwise, explicit
`exponential`/`fixed`/`none` retry pacing overrides `Retry-After`; when no retry
pacing is configured, a valid hint is bounded by `retry_after_max_s`. A
hint-less 429 uses configured retry pacing or the one-second exponential
default. Invalid or deactivated credentials, and cooldowns already established
by other hard states, are never shortened or cleared.

When no retry pacing is configured, the default `retry_after_max_s` is one
hour for every provider except `preset: codex`, which defaults to one day. It can be set
per provider from 1 second to 1 day. In a model pool, a target with an earlier
retry time can be tried before another target's cooldown expires.

This 429 pacing applies before and after visible streaming output alike: a 429 that interrupts a visible stream cools the key down and rotates to the next one.

When every key of every pool entry is cooling down, Chord waits instead of
sending a request, and how long it sleeps depends on the pool. With a single
model configured there is nothing else to try, so it waits for the earliest key
recovery instant — a confirmed quota reset instant the provider defines, or a
`Retry-After` hint already capped by `retry_after_max_s`. Nothing re-probes the
pool during that stretch, so a credential added mid-wait is picked up once the
wait ends. With fallback models configured it re-checks the pool at least once a
minute, because a sibling model, a newly added credential, or a refreshed
rate-limit snapshot can free up a request long before the longest cooldown ends.
Either way the status bar counts down to the point a request can actually go
out, not to the next internal re-check. The shortest cooldown in the pool always
decides: a model that is ready again is never held back by a longer cooldown on
another one, and a pool that is re-checked every minute picks a recovered key up
as soon as it is ready.

When a key goes into cooldown, the API failure behind it is recorded in the
error panel (`Ctrl+E`) by the wait that shows the cooling or by the next
foreground request (an agent turn or a context compaction), whichever comes
first. This includes failures from background work such as memory extraction
or thinking translation. A credential the provider permanently invalidated (an
expired refresh token, an invalidated or deactivated account) is announced by
the next foreground request. Each failure is recorded once: a failure already
reported as a retry error by the attempt that caused it is not repeated.

Codex OAuth follows the same rules: every Codex 429 is an ordinary 429. A
retry hint (`Retry-After` or WebSocket `resets_in_seconds`) is honored when no
retry pacing is explicitly configured; explicit settings override it. A
usage-limit 429 carrying neither a hint nor an exhausted quota snapshot uses
the ordinary defaults above, not the one-minute cooldown of the `codex` preset,
which still covers non-429 usage-limit errors.
When a Codex rate-limit snapshot shows an exhausted window with a future
reset, Chord treats that as confirmed quota exhaustion and keeps the provider
reset authoritative.

Project-level `.chord/config.yaml` can override these fields for one provider.

## Request streaming mode

Model requests stream by default. Set `stream: false` on a provider to use complete HTTP JSON responses for its ordinary model calls, or set it on an individual model to override the provider value. A model-level setting wins over the provider setting, and an unset model inherits it. Fallback targets use their own effective setting.

```yaml
providers:
  sample:
    stream: false
    models:
      test-model:
        stream: true
```

The setting applies to chat-completions, Messages, Responses, and Gemini Generate Content requests. Request body overrides cannot change or rename the selected transport mode. Hosted-tool and server-native tool requests keep their existing streaming behavior. Responses requests configured as non-streaming use HTTP JSON instead of WebSocket; Gemini automatic continuation cannot be combined with non-streaming mode and returns an error. A provider endpoint that does not support the selected JSON response mode fails explicitly rather than silently switching back to streaming.

## Responses WebSocket transport

Codex OAuth providers (`preset: codex` signed in with ChatGPT) send streaming Responses requests over a WebSocket by default. Every other Responses provider stays on HTTP unless it opts in:

```yaml
providers:
  sample:
    api_url: "https://example.invalid/v1/responses"
    responses_websocket: true
    models:
      test-model: {}
```

Chord connects to the same URL with `http`/`https` changed to `ws`/`wss` and announces OpenAI's Responses WebSocket mode with `OpenAI-Beta: responses_websockets=2026-02-06`. Enable it only for an endpoint that documents support for that mode. A gateway serving the mode exclusively rejects HTTP requests on `/v1/responses` with a transport error, which is what this setting resolves.

With WebSocket enabled, Codex OAuth and API-key connections to `https://api.openai.com` use `previous_response_id` by default. Other API-key endpoints send full input unless you set `compat.responses.websocket_incremental: true`. Enable it only if the gateway retains responses on the connection and honors `previous_response_id`; a gateway that silently ignores the field cannot reconstruct the conversation from the new items alone. Set it to `false` to always send full input.

Incremental requests send only new items when the current input extends the previous request and its output, and the other request parameters still match. Request trimming stays enabled. If it changes the prefix, Chord sends the full trimmed input without `previous_response_id`. A rejected previous response ID prompts one full-input attempt on a new connection. If the endpoint explicitly reports that it does not support the field, Chord uses full input for that endpoint and model for the rest of the provider's lifetime in the process.

`compat.responses.websocket_prewarm` controls whether a new incremental connection sends a `generate: false` request before the first real request. It defaults to `true` for Codex OAuth and `false` for API-key providers. Set it to `true` only if the endpoint honors `generate: false`; it has no effect when incremental input is disabled. Both compatibility settings can be set on the provider or overridden on individual models.

If a disconnect, timeout, or unexplained server error leaves the warmup result unknown, Chord opens a new connection and sends the real request with full input, skipping the warmup. This uses the request's single recovery attempt; cancelling the request stops recovery.

Chord keeps the connection between turns and opens a new one if it detects an idle disconnect before sending. If the server explicitly rejects a request because the connection expired, Chord tries once on a new connection with full input. A disconnect or timeout after transmission of the real request starts can leave the outcome unknown; Chord reports the failure instead of resending the same request or switching it to HTTP.

When the endpoint does not offer the upgrade (for example `404`), or the request exceeds the message size advertised in the handshake, Chord can send it over HTTP without first submitting a WebSocket request. Handshake errors such as `400`, `401`, and `403` do not trigger an HTTP retry.

Non-streaming requests, requests with `compat.request_overrides.*`, and hosted-tool or server-native tool requests always use HTTP.

## Provider timeouts

Provider-level timeout settings are optional and use seconds. Unset or `0` keeps the built-in defaults.

```yaml
providers:
  codex:
    response_header_timeout: 180
    stream_idle_timeout: 90
    stream_total_timeout: 1800
    websocket_handshake_timeout: 45
    non_stream_timeout: 600
    models:
      test-model:
        non_stream_timeout: 900
```

- `non_stream_timeout`: maximum time for one non-streaming HTTP attempt, including connection, upload, response headers, and reading the complete response body. Retries and fallback targets get separate deadlines. The model value overrides the provider value; an unset provider setting defaults to 10 minutes. Explicit `0` selects that default, and negative values are ignored with a configuration diagnostic. A positive `response_header_timeout` remains an independent cap for receiving headers; when it is `0` or unset, non-streaming requests do not inherit the streaming header timeout default. Responses larger than 64 MiB after decompression are rejected.
- `response_header_timeout`: time from starting an HTTP request until its response headers arrive, including connection setup and upload. Unset or `0` uses 25 seconds for streaming HTTP and adds no header deadline for non-streaming HTTP. Some gateways send headers only when generation finishes; a short explicit value can cut off a long non-streaming response before `non_stream_timeout`.
- `stream_idle_timeout`: maximum idle time between streamed model data. When set, it overrides both the normal SSE idle timeout and slow-phase idle timeout for that provider, and it also applies to Responses WebSocket reads.
- `stream_total_timeout`: wall-clock cap in seconds for one stream, counted from when the response body starts. When set, it also applies to Responses WebSocket reads. `0` / omitted keeps the default of no cap: a stream that keeps producing data is slow, not broken, and is bounded by `stream_idle_timeout` alone. Set it to bound the one shape the idle timeout cannot catch: a stream that drips data often enough to reset the idle timer but never finishes. The read fails with a timeout error so the normal key/model retry path handles it.
- `websocket_handshake_timeout`: Responses WebSocket handshake timeout for providers using that transport: `preset: codex`, or a provider that enables `responses_websocket`.

These settings are provider-scoped, so project-level `.chord/config.yaml` can override them for one provider without changing other providers. They do not change fixed low-level connection defaults such as dial or TLS handshake timeouts.

## Output token cap

Use `max_output_tokens` to set a global cap on requested output tokens. It defaults to `64000`. The effective request limit is still clamped by each model's `limit.output` and available total context (`limit.context` when known), so Chord computes the smallest applicable output budget. The server receives that cap only when the transport emits the output-limit field.

Responses providers keep the stable Responses wire shape and do not send a
`max_output_tokens` field on the HTTP or WebSocket request by default. For a
compatible non-Codex gateway that needs an explicit server-side output cap, set
`compat.responses.send_max_output_tokens: true`; the other Responses field
toggles are available under the same provider-level object. The global value
still affects Chord-side budgeting and compatibility checks when it is omitted
from the wire request.

`limit.input` is separate: use it only for models whose providers publish an extra input cap beyond the total context window. On transports that send the output cap, lowering `max_output_tokens` can reduce cost and long-response failure risk. It also increases the derived input budget when no independent `limit.input` is declared. It never increases a provider's explicit input allowance or replaces `limit.input`.

```yaml
max_output_tokens: 64000
```

## LLM retries

Chord retries temporary service failures and unclassified provider errors
with backoff. If local configuration or request construction fails, or the
provider explicitly rejects a parameter, Chord skips that route for the rest
of the request. It can still try other models in the pool and retry those
that encountered temporary failures.

Leave `stream_retry_rounds` unset or set it to `0` to keep retrying through
outages. A positive value limits how many request attempts each model-pool
target can make during one request, including its first attempt. A visit
skipped because its keys are cooling or its own retry deadline has not arrived
consumes no budget; trying multiple keys for the target in one visit counts
once. After one target reaches its limit, other targets can keep retrying until
they succeed, cancel, reach a terminal failure, or exhaust their own budgets.

Provider HTTP 400 handling is intentionally conservative:

- `preset: codex` and providers with `trust_http_400: true` treat 400 as a terminal invalid-request error. Other providers, including the `openai`, `anthropic`, and `gemini` presets, default to `trust_http_400: false`.
- Non-official compatible gateways may return 400 for transient gateway states
  such as concurrency limits or upstream capacity. Those non request-shaped 400s
  can cool the current key, rotate to the next key, and continue after all keys
  are cooling.
- Structured `code`, `type`, or `param` fields that identify a request-shape
  error remain terminal for the affected route.

Even with HTTP 5xx, a specific error such as `invalid_argument` or
`missing_required_parameter` stops key rotation and further attempts on
that route. A generic `invalid_request_error` alone still allows retries.

## Local TUI options

These options affect the local TUI. They can be set in the global config and
can also be overridden by project-level `.chord/config.yaml` when appropriate.

```yaml
desktop_notification: true
desktop_notification_foreground: true
ime_switch_target: com.apple.keylayout.ABC
prevent_sleep: true
```

- `desktop_notification`: enables terminal notifications in local TUI mode,
  regardless of whether the terminal is focused. Each notification pairs the terminal notification escape sequence (auto-selected by terminal, OSC 9 or OSC 777) with a terminal bell (BEL), so it can be heard even where the terminal hides notification banners while focused.

  Chord notifies when the agent actually ran and then stopped (a completed, cancelled, or loop-finished turn, or all SubAgents finishing) and for permission confirmations and questions, Handoff, loop decisions, and notify-protocol corrections waiting for input; user-initiated navigation that settles into idle (session / model-pool / MCP switches, idle slash commands) stays silent. Whether the bell is audible depends on terminal setup; see [Platforms](platforms.md).
- `desktop_notification_foreground`: controls whether notifications (both the
  escape sequence and the bell) are sent while the TUI is focused. Defaults to
  `true`; set it to `false` to notify only when the terminal is unfocused.
- `ime_switch_target`: uses `im-select` (`im-select.exe` on Windows) to switch
  to the specified input method when entering Normal mode, and restore the
  previous input method when returning to Insert mode. This is useful when you
  want command keys to use an English keyboard layout.
- `prevent_sleep`: requests sleep prevention on the host running agent work in TUI, headless, and ACP; releases it after all agents are idle for one second. Defaults to `false`, and the setup wizard defaults to No. Supports macOS, Linux (local logind/GNOME services), and Windows, subject to service availability and device policy. It does not keep the display on or control remote client/WSL host power. See [platform support](platforms.md#prevent_sleep) for coverage and limits.

## Progress reminders

Automatic `PROGRESS REMINDER` prompts are **off by default**. Enable them in
`config.yaml` (global or project level):

```yaml
progress_reminder: true
```

When enabled, five minutes of active work and ten complete tool-call rounds
without assistant text make Chord ask the main agent to report what is known,
what is unresolved, and what comes next. Time spent waiting for your confirmation
or an answer does not count toward the interval. The reminder enters the next
request as a `<system-reminder>` and is persisted as a durable runtime user row,
which drives the folded card and the `progress_notice` headless event. A single
text-free chain receives at most one reminder; assistant text restarts the
interval. The five-minute interval and ten-round threshold are built-in.

This setting gates generation only: sessions saved while it was enabled still
restore their existing cards after it is turned off. The `progress_notice`
subscription stays available to headless clients, but no event is sent unless
the setting is on. Changing the value requires restarting Chord.

## Keymap

You can override default keybindings under the `keymap` block (actions use lower snake_case; see [Keybindings](./keybindings.md) for the full action list).

For example, to customize the shortcut for submitting an after-completion task (defaults to `alt+enter`):

```yaml
keymap:
  insert_submit_after_completion: [alt+enter]
```

Use an empty list `[]` to disable the shortcut. This action is MainAgent-only and leaves ordinary Enter send or newline bindings unchanged.

## WebFetch

`web_fetch` uses a built-in browser-like `User-Agent` by default. You can override it in config when a site needs a different header:

```yaml
web_fetch:
  user_agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36
```

This setting works in both global config and project-level `.chord/config.yaml`; project config overrides the global value.

You can also configure a proxy for WebFetch requests:

```yaml
web_fetch:
  proxy: socks5://127.0.0.1:1080  # http, https, socks5 supported
```

- `proxy` omitted (default): inherits the global `proxy` setting
- `proxy: ""` (empty string): explicitly disables proxy ("direct" mode)
- `proxy: "http://..."`, `"https://..."`, `"socks5://..."`: uses specified proxy

With SOCKS5, WebFetch also consults the proxy environment variables. For shared deployments, check [which proxy handles the destination and how to verify egress](./permissions-and-safety.md#webfetch-network-egress).

`web_fetch` intentionally remains a lightweight static HTTP reader. It does not run a local browser; JS-heavy pages may be marked as `Content-Quality: suspect-shell` when the returned HTML looks like an application shell rather than readable content.

## WebSearch

`web_search` searches through the provider's hosted search tool and returns a summary with numbered sources. It is off by default: enable it for an Anthropic Messages or OpenAI Responses provider (or one model) whose endpoint supports hosted search.

```yaml
providers:
  anthropic:
    type: messages
    compat:
      hosted_tools: [web_search]
```

On an OpenAI Responses provider, enable it the same way on the `responses` wire type:

```yaml
providers:
  openai:
    type: responses
    compat:
      hosted_tools: [web_search]
```

`compat.hosted_tools` lists the hosted tools a provider's models may serve; an omitted model field inherits the provider list, an explicit `hosted_tools: []` disables all hosted tools for that model, and a non-empty list replaces the provider list. `web_search` is a built-in entry, declared as `web_search_20250305` on Anthropic Messages and `web_search` on OpenAI Responses.

The tool joins the model's tool list while its routing source contains an enabled target that can carry the declaration. Without `model_pool`, that source is the calling agent's active model pool; with a named `model_pool`, it is the configured pool for the hosted request. Otherwise Chord withholds the tool. With the hosted bridge, each call sends a separate request carrying only the query and declares the hosted search tool there, so the main conversation request never declares it and its history stays free of provider-specific blocks. Chord returns the native results as an ordinary tool result; `allowed_domains` and `blocked_domains` travel as request parameters rather than query text.

OpenAI's search restrictions depend on the model and the sub-request's reasoning settings: `gpt-5` with `reasoning.effort: minimal` does not support web search, while `gpt-5.4` with `reasoning.effort: none` may produce lower-quality results. See [OpenAI's web search guide](https://developers.openai.com/api/docs/guides/tools-web-search) for per-model support.

Chord's Responses search sub-request omits the model's configured `reasoning.effort`, so it uses the server's default reasoning settings. `request_overrides` can inject a `reasoning` parameter into that sub-request; the restrictions above apply to the settings actually sent.

The sub-request bills as tokens on the model that serves it. Providers may charge a per-search fee on top; Chord's cost accounting counts tokens only.

See [Model configuration](./model-configs.md) for how a model gets connected and kept current.

## Hosted tools

The top-level `hosted_tools` section defines provider-side (hosted) tools. Each entry becomes a local tool whose calls run one sub-request declaring the hosted tool, so a tool the provider executes server-side — web search, code execution, file search — needs configuration instead of code. A local tool appears while some provider or model enables it through `compat.hosted_tools` and the target's wire type has a declaration in the entry; otherwise Chord withholds it.

Execution happens on the endpoint that serves each sub-request, so availability follows the channel rather than the model alone: a relay can serve the same models without carrying their hosted tools, and some hosted tools may be available only through the provider's official channels. A declaration the endpoint rejects or silently drops fails the call as described for `compat.hosted_tools`.

```yaml
hosted_tools:
  code_execution:
    description: Run Python code in the provider's sandbox and report its output.
    parameters:
      type: object
      properties:
        code:
          type: string
          description: Python source to run.
      required: [code]
    prompt: "Run this code and report the result:\n{code}"
    read_only: true
    timeout_s: 300
    model_pool: tools
    declarations:
      messages:
        tool: {type: code_execution_20250825, name: code_execution}
        force: {type: tool, name: code_execution}
```

| Field | Default | Description |
|-------|---------|-------------|
| `description` | *(empty)* | Local tool description shown to the model. |
| `parameters` | object schema without arguments | JSON Schema of the local tool's arguments. |
| `prompt` | arguments as JSON | Sub-request instruction; `{arg}` is replaced with the matching argument value. |
| `read_only` | `false` | Marks the tool read-only for scheduling; the role permission rules still decide access. |
| `concurrency_safe` | `false` | Allows the call to run alongside other concurrent-safe read-only tools in one batch. |
| `retry_safe` | `false` | Allow retries when execution outcome is unknown; enable only when repeated execution is safe. Built-in `web_search` defaults to `true`. |
| `image_paths` | *(empty)* | Dot-separated object paths to base64 images in each call result, such as `[output.image]`. Images become tool result attachments; array traversal is unsupported. |
| `timeout_s` | `120` | Whole-call budget in seconds, covering every sub-request attempt. |
| `declarations.<type>` | | Wire declaration for one provider type: `messages` or `responses`. |
| `declarations.<type>.tool` | *(required)* | Wire JSON with a non-empty `type`, inserted into that family's `tools` array. Other fields follow the provider's schema. |
| `declarations.<type>.force` | *(omitted)* | Raw `tool_choice` value that forces the call. Omitted, the tool is still declared and the prompt asks for it, but a model that answers without calling it fails the call. |
| `declarations.<type>.include` | *(omitted)* | `include` selectors, for example `[web_search_call.action.sources]` on Responses. |
| `declarations.<type>.headers` | *(omitted)* | Declaration-specific HTTP headers, applied after provider headers and request overrides. Beta headers can be replaced; authentication, transport, and session headers are protected. |
| `model_pool` | *(empty)* | Named `model_pools` entry that serves this tool's sub-requests instead of the caller's own pool. Empty follows the caller: the main agent uses the main pool and a subagent uses its own. The pool must exist at startup and the calling agent must include it in its own `model_pools`; `compat.hosted_tools` still decides which entries in the pool can serve the tool. To pin a single model, create a pool containing just it — pool entries accept `provider/model@variant`. |

Inside a declaration, `{"$arg": "<name>"}` is replaced with the local argument of that name; a missing or empty argument drops the key, and an object that loses all its keys is dropped too. The built-in `web_search` entry uses this to pass `allowed_domains` and `blocked_domains` as declaration parameters.

An entry that only exists in your configuration starts with conservative traits: not read-only, not concurrency-safe, and no automatic replay of operations with unknown outcomes. Built-in entries (currently `web_search`) are merged field by field, so a declaration can be retargeted to another tool version without restating the local tool surface.

Names must not collide with registered tools, reserved built-in names, or the `mcp_` prefix. Startup validates the merged catalog: each entry needs an object parameter schema, a non-negative timeout, and at least one `messages` or `responses` declaration with a non-empty tool `type`. Headers must have valid names and values, and cannot replace authentication, transport, or session headers. Provider-specific declaration fields remain subject to the endpoint's validation. The built-in `web_search` entry supports field-level overrides.

The first sub-request walks capable targets of the tool's routing source. Unset `model_pool` follows the calling agent: the main agent walks its active model-pool cursor and a subagent walks its own pool. Each hosted tool remembers its successful target per routing source — shared across agents for a named `model_pool`, isolated per caller otherwise — and later calls start there while the pool contents stay the same; a pool rebuild or a caller pool switch starts fresh, and targets removed from the pool or no longer capable are not reused. If no target in the routing source can carry the tool, the call fails explicitly and never falls back to the main conversation's model. For Messages `pause_turn`, Chord retains the complete ordered native content and sandbox container and continues on the same target, with at most four continuations under the original `timeout_s` budget. Token usage for all attempts belongs to the calling Agent and turn. An explicit `tool_choice` rejection gets one retry on the same target without forcing the call.

A named `model_pool` that is missing or empty prevents startup. Chord skips model entries that cannot be loaded and writes the reason to the logs. If none of the routing pool's usable models supports the tool's protocol and enables it through `compat.hosted_tools`, or the calling agent is not authorized to use the named pool, Chord hides the tool and logs the reason once for that routing source. Check the pool definition, the agent's `model_pools`, and the targets' `compat.hosted_tools` when a tool is missing.

With the default `retry_safe: false`, a possibly executed operation whose outcome is unknown (connection interruption, stream error, or exhausted continuation limit) stops automatic key/model replay. A clear rejection before execution may still try another target. Set `retry_safe: true` only when repeating the operation is safe.

Hosted requests share `orchestration.max_active_llm_requests`, `provider_max_active_requests`, and `model_max_active_requests` with other Agent requests. You can also limit hosted bridge concurrency, requests per rolling 60 seconds, and additional retries by provider configuration name:

```yaml
orchestration:
  provider_max_active_hosted_requests:
    openai: 2
  provider_hosted_requests_per_minute:
    openai: 10
  provider_hosted_retries_per_minute:
    openai: 3
```

Each dispatched request consumes request quota, including failures, key rotation, declaration retries, and protocol continuations. The retry budget counts repeated attempts at a target, including another key, a declaration retry, or an additional round. A fallback target's first attempt and a normal protocol continuation do not consume retry budget. Concurrency exhaustion queues requests. Request-rate exhaustion tries other targets before waiting for the window to recover. Exhausted retry budget stops extra attempts at that target while preserving first attempts at fallback targets.

These three limits are disabled by default and shared across agents, tools, and models using the same provider configuration in this process. They cover hosted bridge sub-requests only, excluding ordinary chat and native search within a main request. Separate processes or provider configurations do not coordinate a shared account's quota. Leave headroom for other requests when choosing account-based limits.

For `retry_safe: true` tools, including the built-in `web_search`, Chord traverses the available pool before retrying transient rate limits, upstream unavailability, or transport failures, with at most three pool rounds. Each target retains key rotation; generated backoff includes slight jitter and `Retry-After` respects the provider's wait cap. Cooling targets do not block other ready targets in the same round. Each round can try multiple keys; queueing and waits count toward `timeout_s`, with request slots released during waits. Exhausted account quota, authentication failures, rejected declarations, and missing hosted calls do not trigger additional rounds; other targets may still be tried.

After two missing execution receipts for the same tool, route pool, and target, Chord cools that combination for 30 seconds, then admits only one probe. A completed hosted call restores it; an ordinary chat answer cannot establish recovery. This temporary state does not change `compat.hosted_tools` declarations.

Responses remote MCP errors fail the call. Requests requiring provider-side approval stop and direct you to the local MCP integration for interactive approval; the bridge never automatically approves them. Native message citations, file references, and unknown output fields are retained. Full native output and truncated call payloads are saved as session artifacts with readable references in the tool result. Provider files currently retain `container_id`, `file_id`, and filename references; Chord does not automatically download these files. Configure `image_paths` to attach base64 image data actually returned by the provider.

The bridge currently supports `messages` and `responses` sub-requests. Main conversation history uses ordinary tool results. Hosted declarations for Gemini and Chat Completions require separate protocol adapters. Explicit native main-request search is described below.

## Native search in the main request

Native search is opt-in and uses separate request-level preauthorization. Chord
never enables it automatically from a model name, a catalog entry, an empty tool
pool, or `compat.hosted_tools`. The model chooses queries within the static scope
you authorize; this differs from approving each ordinary `web_search` call.

```yaml
providers:
  openai:
    type: responses
    api_url: https://api.openai.com/v1/responses
    compat:
      hosted_tools: [web_search]  # keep the hosted bridge available
    models:
      YOUR_MODEL_ID:
        native_web_search:
          contract: openai.responses.web_search
          api_url: https://api.openai.com/v1/responses
          preauthorized: true
          allowed_domains: [openai.com]
          max_uses: 2
```

For Anthropic Messages, use `type: messages`, both URLs
`https://api.anthropic.com/v1/messages`, and contract
`anthropic.messages.web_search_20250305`. Use a model and account that support the
specified tool contract. The URL must exactly match the effective request URL;
API overrides do not inherit authorization. Codex OAuth and request overrides
are not supported by this route.

The active role must allow `web_search` for all arguments. An `ask` rule, any
matching argument-specific permission rule, a tool-call/result hook, a custom
hosted definition, or an explicit hosted `model_pool` keeps the ordinary hosted
bridge. Bridge approval covers the outer call; it does not approve every query
that the auxiliary model may generate. For per-query control, leave native
preauthorization disabled.

YOLO does not change native authorization; Chord still checks the configured role
rules. Requests that require a tool call, such as loop or worker completion
requests, retain ordinary tool declarations and use the hosted bridge for search.

`allowed_domains` and `blocked_domains` are mutually exclusive lists of up to
100 bare domains. They are sent as provider constraints, not prompt suggestions.
`max_uses` is 1–8 (default 8) **per wire request**, including each continuation;
it is not a session spending cap. Messages may continue on the same target up
to four times under the turn's cancellation context. A provider approval request
stops execution; Chord never automatically approves it.

Before sending, Chord saves the request authorization in the session's
`native-requests` directory. Missing or failed result persistence, cancellation after sending,
and interrupted streams stop automatic retries and fallback. A request without
a confirmed result means **outcome unknown**, including possible execution and
charges. Inspect the saved receipts and the provider's usage records before
starting a new session; deleting receipts is not a recovery procedure. On resume,
unconfirmed records produce durable tool cards. Disabling native search or
changing permissions cannot bypass them. Chord can complete the acknowledgement
when a completed receipt is already in session history. Native
history retains provider blocks and currently requires the same model, protocol
and endpoint. Start a new session to use an incompatible target.

A request that was never sent, or was explicitly rejected before execution, does
not lock the session as outcome unknown once its failure record is saved. Correct
the configuration and continue. HTTP status alone does not prove that execution
never started. If native history contains a client tool call without its paired
result, Chord stops before sending and asks you to start a new session.

Token usage records each actual request, including failed attempts and
continuations. Tool executions are counted separately; unknown tool fees are
not reported as zero. Search summaries are labeled separately from provider
results and sources. Answers show provider citations as clickable links. JSON
exports preserve native receipts; Markdown exports and compaction transcripts
include search inputs, sources, errors, and unknown outcomes without embedding
opaque replay data.

## Project memory (automatic extraction)

The top-level `memory` section controls automatic cross-session memory extraction. Reading an existing project `MEMORY.md` is always automatic and needs no config; this key only decides whether Chord sends frozen history sessions to the model to grow memory records and writes project files. What gets stored, how the summary loads, and how to review or remove entries: [Project Memory](./project-memory.md).

```yaml
memory:
  enabled: true
  model_pool: memory-extract
```

| Field | Default | Description |
|-------|---------|-------------|
| `enabled` | `false` | Enable automatic memory extraction for this machine + project. When on, frozen sessions may be sent to the model and auto-written into `MEMORY.md` / `.chord/memory/records/` as ordinary project files. When off (or unset), automatic extraction does not send frozen history or write records. An existing `MEMORY.md` still loads, and explicit management through `/memory` remains available. |
| `model_pool` | *(unset)* | Name of a `model_pools` entry used for extraction requests instead of the main model pool. Use it to choose extraction models and reasoning settings independently of the main conversation. When unset, extraction uses the main model pool. Both paths preserve each model's configured reasoning settings; an omitted effort is not overridden and retains the provider default. A configured pool must be defined in `model_pools`; otherwise extraction stops with a setup failure naming the missing pool. |

### Precedence

- May appear in the global config and in project `.chord/config.yaml`; project values override the user-level value like every other setting.
- Because a project can enable extraction for itself, opening a project with `memory.enabled: true` may start uploading that project's history sessions to the model. When enabled, the status bar shows a `MEMORY` indicator so the state is visible; a stalled extraction turns it into `MEMORY-FAIL` and adds a one-line notice with the reason.
- The value is read at startup; changing the config file requires a restart of the running process.

## Declarative workflows

Declarative workflows are off by default. Set the following in your **global** config (`config.yaml`); a project's `.chord/config.yaml` cannot enable them:

```yaml
workflow:
  enabled: true
```

Once enabled, the `workflow` tool is available to the main agent when at least one `mode: subagent` agent can be delegated. Ask for a workflow explicitly: for a single task, use `delegate` instead. A workflow plan declares `version: 1`, a name, optional inputs, limits, and nodes with `id`, `agent` (an existing SubAgent name), `prompt`, optional `depends_on`, `input` mappings, and `result_schema`. Input mappings use JSON Pointers such as `/files` to project workflow inputs or upstream structured results into each node's input. Chord validates the graph before starting any worker: unknown agents, cycles, bad schema, or limits above the runtime ceiling are rejected.

Each node becomes an ordinary SubAgent task with a durable workflow attempt key. Node results are checked against `result_schema` before dependents start; failed nodes skip their descendants while independent branches continue. The tool returns a `run_id` immediately. Runs are stored in session state, and `workflow` with `action: "status"` can query them by ID even after they finish. Chord's existing task and mailbox paths carry progress and completion; the workflow adds no separate worker state and grants no extra permissions.

`workflow` with `action: "cancel"` follows both the `workflow` and `cancel` permission rules. A deny blocks the call; an ask requires confirmation under the usual permission policy. After an accepted cancellation, the run may show `cancelling`. It becomes `cancelled` once the outstanding tasks and their descendants have settled and any external worker has been confirmed to exit.

`depends_on` controls when a node can start. Use `input` to pass the results it needs. For example, add these fields to a node that summarizes the `inspect` node's findings:

```yaml
depends_on: [inspect]
input:
  findings: {from: inspect, path: /findings}
```

Create or edit the YAML with `write`, `edit`, `apply_patch`, or your editor. Use `.chord/workflows/<name>.yaml` for the current project or `<config-home>/workflows/<name>.yaml` for a global workflow. Saving the file does not start a run or require a `workflow` tool call. The next time you type `/workflow`, new names appear in the menu. Project definitions added or modified after Chord started are marked pending review; restart Chord before running them.

Type `/workflow` in the main TUI to list saved definitions. Type part of a name to filter the list, or use the arrow keys to highlight a workflow. Enter runs the highlighted workflow; Tab fills in its name without running it. If both scopes contain `review`, select `project:review` or `global:review`. Chord asks for declared inputs before starting. For a one-time run, ask the main agent to run a workflow without saving it. The agent calls `workflow` with `action: "start"` and an inline `plan` instead of a saved `workflow_name`.

The welcome view shows finished and total nodes for active runs. Finished nodes include failed, skipped, and cancelled nodes, and a `for_each` group counts as a node even though it has no worker of its own. Open `/status` and look under `WORKFLOWS` for each node's state and dependencies. A pending node lists the upstream nodes it is still waiting for. Chord shows a notification when a run ends. The sidebar shows a workflow reminder only when a node needs to resume. Use `Shift+Tab` to focus the interrupted worker and press Enter with an empty input to continue it. Chord reuses that task and does not rerun completed nodes.

If the interrupted worker's role definition has changed, the task cannot resume. Restore the role definition it started with, or start a new workflow run to use the changed role.

To run a failed, partially failed, or cancelled run again after fixing the cause, press `r` in `/status` and choose the run, or ask the main agent to rerun it, for example "rerun workflow run wf-…". The list shows the newest runs of the current session first; once a run has been rerun, the list offers its rerun instead. The agent calls `workflow` with `action: "rerun"` and that `run_id`. The rerun is a new run with its own `run_id`; the earlier run's record does not change. It uses the definition and inputs the earlier run started with, even if the saved YAML has been edited since. Agents are resolved again, so a fixed role takes effect. A node keeps its earlier result without starting a worker when its input, the model pool it uses, and its agent definition are all unchanged; for a node without `model_pool`, the pool compared is the role's pool when the rerun starts. `for_each` elements are matched one by one. Every other node runs again. That includes nodes downstream of a node whose new result differs, and every node of an agent whose definition changed. A rerun can repeat side effects that a failed worker already caused. `status` marks reused nodes with `reused_from`, and `/status` shows them as `(reused)`. A run that is still running or cancelling, a run that succeeded, and a run that already has an unfinished rerun cannot be rerun. To change the inputs or the workflow itself, start a new run.

A finished workflow node does not accept follow-up messages: its run has already consumed that result. Rerun the run instead.

Headless clients can subscribe to `workflow_run_changed` for progress and completion, or read `workflow_runs` from the `status` response for the current session.

The [module review example](examples/workflows/module-review.yaml) uses one `reviewer` with two configured pools, `fast` and `deep`. A node's `model_pool` applies only to that task. Omit it to use the role's pool at the time the run starts; the node keeps that pool even if the role's pool changes during the run. External backends do not accept this override.

`for_each: {from: discover, path: /modules}` starts a task for each array element and passes the element as `item`. Add `when: {from: $item, path: /needs_review}` to start workers only for items whose field is `true`. Declare upstream nodes in `depends_on`. The group returns successful results under `/items` in input order; an empty group returns `{"items":[]}` and a failed item fails the group. The whole array, including filtered items, must fit `max_nodes` before any worker in the group starts.

## Multi-agent orchestration resource limits

The top-level `orchestration` section bounds process-local resources used by MainAgent/SubAgent workflows. It does not grant tool permissions or change per-agent delegation limits such as `delegation.max_children`; it limits how many admitted runtimes and LLM requests can run at once, how much SubAgent input can queue, and how much mailbox data remains in memory.

Most users should keep the built-in defaults. Configure these limits when a provider has a strict concurrency quota, the host has limited memory, or orchestration metrics show sustained queueing or rejection.

```yaml
orchestration:
  max_live_runtimes: 10
  max_borrowed_runtimes: 1
  max_bypass_runtimes: 4
  max_active_llm_requests: 10
  provider_max_active_requests:
    openai: 6
    anthropic: 4
  provider_max_active_hosted_requests:
    openai: 2
  provider_hosted_requests_per_minute:
    openai: 10
  provider_hosted_retries_per_minute:
    openai: 3
  model_max_active_requests:
    openai/gpt-5.5: 3
  subagent_queue_messages: 256
  subagent_queue_bytes: 4194304       # 4 MiB
  mailbox_memory_messages: 512
  mailbox_memory_bytes: 8388608       # 8 MiB
  waiting_owner_expiry_turns: 5
  waiting_owner_min_wait_sec: 300      # 5 minutes
  waiting_owner_max_wait_sec: 3600     # 1 hour
```

| Field | Default | Description |
|-------|---------|-------------|
| `max_live_runtimes` | `10` | Maximum normally admitted Agent runtimes. When the limit is reached, further normal runtime acquisition fails immediately with a capacity error instead of waiting for a slot. Wake reactivation may use the separately bounded borrowed or bypass pools when ordinary capacity is exhausted. |
| `max_borrowed_runtimes` | `1` | Additional temporary runtime admissions used to wake orchestration work that must make progress, such as a parent resuming after a child event. Borrowing is bounded separately from normal runtime slots. |
| `max_bypass_runtimes` | `4` | Maximum wake reactivations that may bypass both the normal and borrowed runtime pools when neither can make progress. When it is exhausted, the wake is refused and the durable message remains queued. |
| `max_active_llm_requests` | `10` | Process-wide maximum concurrent LLM requests across orchestrated agents. Eligible requests wait when the limit is full. |
| `provider_max_active_requests` | none | Optional concurrent-request limits keyed by provider name, for example `openai`. A request must satisfy this limit and the process-wide limit. |
| `provider_max_active_hosted_requests` | none | Concurrent hosted bridge sub-requests per provider, also subject to general concurrency limits. |
| `provider_hosted_requests_per_minute` | none | Hosted bridge sub-requests dispatched per provider in a rolling 60-second window, including failures and continuations. |
| `provider_hosted_retries_per_minute` | none | Additional hosted retries dispatched per provider in a rolling 60-second window; excludes first fallback attempts and normal protocol continuations. |
| `model_max_active_requests` | none | Optional concurrent-request limits keyed by `provider/model`. Inline variants such as `@high` are ignored for matching, so `openai/gpt-5.5` covers all variants of that model. |
| `subagent_queue_messages` | `256` | Maximum pending input messages for each SubAgent. A new enqueue is rejected when either this count or the byte limit is reached; existing queued messages are preserved. |
| `subagent_queue_bytes` | `4194304` | Maximum estimated bytes of pending input for each SubAgent. This is an in-memory admission bound, not a disk spool. |
| `mailbox_memory_messages` | `512` | Maximum SubAgent mailbox messages retained in memory across the MainAgent inbox and owner-specific mailboxes. |
| `mailbox_memory_bytes` | `8388608` | Maximum estimated bytes retained by those in-memory mailboxes. Durable non-progress messages that exceed the memory budget are referenced through the on-disk mailbox spool; progress updates may be coalesced or omitted from memory. |
| `waiting_owner_expiry_turns` | `5` | User-turn budget for a SubAgent parked while waiting for its owner. The turn budget expires only after `waiting_owner_min_wait_sec` has also elapsed; `waiting_owner_max_wait_sec` still expires the wait unconditionally. |
| `waiting_owner_min_wait_sec` | `300` | Minimum wall-clock wait, in seconds, before the turn budget can expire a `waiting_owner` task. |
| `waiting_owner_max_wait_sec` | `3600` | Maximum wall-clock wait, in seconds, after which a `waiting_owner` task expires regardless of user-turn activity. The effective value is never below `waiting_owner_min_wait_sec`; when both clocks are set explicitly and this maximum is below the minimum, loading fails instead of clamping. |

### Precedence and value rules

- These settings may appear in the global config and in project `.chord/config.yaml`. Positive project scalar values override the corresponding global values.
- `provider_max_active_requests` and `model_max_active_requests` are merged by key. A project entry replaces the same global key while preserving unrelated global entries.
- Scalar values that are zero or negative do not mean "unlimited": they retain the inherited or built-in default.
- Only positive provider/model map limits are enforced. Keep map keys explicit and use positive integers; do not rely on zero as a general unlimited-mode switch.
- The three hosted limit maps also merge by key and enforce only positive values. Set a provider entry to `0` in project configuration to remove that inherited hosted limit; other concurrency limits still apply.
- Limits are process-local. They do not coordinate quotas across multiple Chord processes.

### Tuning guidance

- To comply with an API quota, set the provider or model limit first; keep `max_active_llm_requests` as the overall safety ceiling.
- Keep `max_bypass_runtimes` small and positive. It exists only to let wake reactivations make progress when normal and borrowed capacity are exhausted; it is not ordinary throughput capacity.
- On a memory-constrained host, reduce mailbox byte/message limits gradually. Overflow uses durable storage, so lower limits trade memory for additional disk I/O.
- Reduce SubAgent queue limits only when producers can handle enqueue rejection. These queues do not spill to disk, and overly small limits can interrupt parent/child coordination.
- Keep `max_borrowed_runtimes` small but positive. Borrowed slots exist to break orchestration progress stalls, not to increase ordinary throughput.
- A `waiting_owner` task expires when its turn budget and minimum wait are both satisfied, or when the maximum wait is reached. Only a task with an unanswered request expires, and not while its owner is waiting for your answer to a `user_required` question; a worker whose reply was recorded with `wake: false`, or that went back to waiting after a reply, waits until its owner acts. Increase the turn budget or minimum wait when owners need more time to respond; increase the maximum only when parked tasks should remain recoverable for longer.
- SubAgents use the same `context.compaction.threshold` and model-level `compaction.threshold` as the main agent, including catalog recommendations. Lower thresholds compact earlier; higher thresholds retain more context. Setting the effective threshold to `0` disables automatic compaction for both agent types. When automatic compaction is enabled, both can recover from provider context-length errors; with threshold `0`, the main agent stops oversized requests and suggests `/compact`, and SubAgents return the provider error. SubAgents keep same-model usage estimates for display and use a lightweight checkpoint; pressure reminders and threshold compaction require provider-reported usage, as for the main agent.
- Increasing concurrency is not automatically faster: provider throttling, model latency, local memory pressure, and workspace lease contention can reduce effective throughput. Change limits using observed queue/rejection metrics and end-to-end latency rather than CPU count alone.

## Image generation

`image_generation` enables a dedicated image pool with `enabled`, `model_pool` and `timeout_seconds`. Mark image models with `image_generation: {}`. Chord can infer the type from the API URL and a known model ID, or you can set `type` explicitly. Models inherit the provider's full `/images/generations` endpoint, image resource root, Gemini version root or full `:generateContent` endpoint for the configured model; set `base_url` only when the image API uses a different address. Unrecognized provider `api_url` addresses fail configuration validation rather than selecting an official default. An explicit `base_url` overrides the image resource root; Images APIs append `/generations` or `/edits` to that root. Conversation models can declare `native_image_generation` to prefer an authorized server tool. See [Image generation and editing](image-generation.md) for configuration and saved originals.

## MCP

Chord supports MCP protocol `2025-06-18`. The server must negotiate that version; HTTP requests after initialization include the negotiated `MCP-Protocol-Version` header.

MCP servers connect in two ways: Chord launches a local command and exchanges JSON-RPC over stdio, or it connects to a remote HTTP endpoint.

### Local command (stdio)

```yaml
mcp:
  chrome-devtools:
    command: "npx"
    args: ["-y", "chrome-devtools-mcp@latest"]
```

`command` is the executable to launch, `args` are its arguments, and optional `env` entries are appended to the inherited environment. Chord starts the process and talks to it over stdin/stdout using newline-delimited JSON-RPC.

### HTTP server

MCP servers can expose many tools. Use `allowed_tools` to expose only selected remote tool names and avoid sending unused tool schemas to the model:

```yaml
mcp:
  search:
    url: https://mcp.exa.ai/mcp
    allowed_tools:
      - web_search_exa
      - web_fetch_exa
```

The server name (`search` above) is user-defined. With this example, Chord registers only `mcp_search_web_search_exa` and `mcp_search_web_fetch_exa`. Filtered tools are not registered and do not enter the LLM tool surface.

### HTTP request headers

For remote MCP servers that require authentication, use `headers` to send extra headers with every request. A service like Exa requires an `x-api-key`:

```yaml
mcp:
  exa:
    url: https://mcp.exa.ai/mcp
    headers:
      x-api-key: "$EXA_API_KEY"
```

A header value starting with `$` is expanded from the environment (here `EXA_API_KEY`), so secrets do not have to be written into the config file; a `$` value that expands to an empty string is a configuration error, since it would authenticate with a blank credential. Header names must be valid HTTP header names, and values must not contain CR or LF.

`headers` applies only to remote (`url`) servers; stdio servers do not carry HTTP requests, and configuring `headers` for one is rejected. Protocol-managed headers (`Content-Type`, `Accept`, `Mcp-Session-Id`) are set by Chord and are not affected by `headers`.

### Manual (on-demand) MCP servers

By default, configured MCP servers auto-start and become part of the default LLM tool context. For an MCP server you do not need in every conversation, set `manual: true`: it stays disabled at startup, Chord normally does not connect to it, and its tool descriptions are not added to the default context, reducing context overhead. Enable it manually only when you need it:

```yaml
mcp:
  exa:
    url: https://mcp.exa.ai/mcp
    manual: true
```

- When `manual: true`, the server starts in a disabled (gray) state and does not connect until you enable it.
- Only servers configured with `manual: true` can be changed at runtime with `/mcp`. Auto-start servers are read-only in the MCP selector and are not affected by `/mcp enable|disable`.
- Enable/disable at runtime with `/mcp` (menu in TUI) or with explicit commands:
  - `/mcp enable <server>`
  - `/mcp disable <server>`
  - `/mcp status`
- Runtime `/mcp enable|disable` changes are allowed while a turn is running. The current in-flight request keeps the tool surface it started with; the next LLM request (including automatic retry/recovery requests) applies the new execution state.
- By default, that next request rebuilds the top-level MCP tool surface and may miss the existing prompt cache. Models that explicitly enable `compat.chat_completions.mcp_system_tools_message`, `compat.responses.mcp_additional_tools`, or `compat.anthropic.mcp_inline_tools` instead receive request-only tool declarations at a fixed conversation anchor. Later requests replay each declaration at the same position; disabling a server blocks execution but keeps its existing declaration, preserving the prefix. Every boundary that rewrites the conversation prefix or changes the selected model — durable compaction, session resume, fork, and model switch — resets the declaration anchors: the rebuilt surface carries every currently enabled manual MCP tool in the top-level tools array (the prompt cache is cold there anyway), and enablements after the boundary resume dynamic declarations. A tool whose earlier calls are still in the history but that has no declaration in the current run also makes the request fall back to top-level tools, so its declaration never lands after its own calls; this covers a server that was disabled at the boundary and re-enabled afterwards. The re-baseline itself is silent; a later `/mcp enable|disable` warns about the prompt cache again only when it rewrites the top-level surface and a request has already installed it.
- The enabled/disabled intent for manual servers is saved with the session: `/mcp enable` persists it, `/mcp disable` clears it, and resuming the session (including after restart) reconnects the manual servers that were enabled when it was last active. A connection failure keeps the intent, so the server stays "enabled (unavailable)" and can be retried instead of silently returning to disabled.
- Dynamic declarations wait until an active provider-native tool continuation or assistant prefill finishes. At retry and fallback boundaries, Chord refreshes both the conversation input and the currently enabled tools before sending the next request.

### Tool-call timeout

Each server can bound how long a single tool call waits for a result. Set `timeout_ms` to a per-server deadline in milliseconds:

```yaml
mcp:
  browser:
    command: /usr/local/bin/browser-mcp
    timeout_ms: 300000
```

Without it, HTTP servers keep the 120-second transport default and stdio servers wait without a limit. The deadline stops the wait, not the server's work: a call that times out settles as an unknown outcome (the server may still finish later or have applied side effects), and the result tells the model to verify external state before retrying. `chord doctor mcp` shows each server's effective timeout and where it comes from. Values must be between 1 and 86400000 (24 hours).

### Concurrent tool execution

Calls a model issues in one response are scheduled concurrently when their declared resources do not conflict. This includes MCP calls to the same server, edits to different files, and multiple `apply_patch` or `delete` calls whose targets do not overlap; calls that touch the same file or shared resource keep their model-response order. The regular tool-execution limit still bounds how many calls are in flight at once. If a concurrent call fails, the model receives the individual result and can decide whether to retry it, inspect the affected state first, or continue with the other results.

### Startup consistency

Auto-start MCP servers still connect asynchronously after the TUI starts, but **the first LLM request waits** until each auto-start server has either connected successfully or reached a terminal failure state. This avoids tool-surface inconsistency between the agent and the model.

### Lazy startup for stdio servers

Set `startup: deferred` on a stdio MCP server so Chord may skip spawning it when it restores the server, keeping its tools available from the in-process cached catalog until the first tool call wakes the connection:

```yaml
mcp:
  heavy:
    command: /usr/local/bin/heavy-mcp
    startup: deferred
```

`startup: deferred` only takes effect on restore paths — after an idle unload or on a session switch — and only when the in-process cached tool catalog is still valid: it must have been captured within the last 30 minutes for exactly the same `command`, `args`, `env`, and `allowed_tools`. While the server is dormant, its cached tools stay registered and callable; the first tool call connects the server (with the usual connect budget) and then runs, and concurrent first calls share one connection. If the server's real catalog changed while it was dormant, the surfaced schemas are refreshed after the wake and stale calls fail with a catalog-changed error the model can recover from. A cache that is missing, expired, or captured for different configuration falls back to an immediate connection.

Cold starts and first connections always connect immediately: a fresh process has no cached catalog, so `startup: deferred` never delays the very first connection of a server. `startup: deferred` applies only to stdio servers; a `url` server configured with it starts eagerly, and `chord doctor mcp` reports each server's effective startup mode.

This field is independent of `deferred: true`, which connects normally and only delays schema exposure until `tool_search`.

### Load MCP definitions on demand

Set `deferred: true` on an MCP server to connect normally but expose its individual
tool schemas only after the model calls `tool_search`:

```yaml
mcp:
  records:
    url: https://example.invalid/mcp
    deferred: true
```

`tool_search` is exposed only when the current agent has at least one available,
permission-visible deferred tool. It stays hidden when there are no MCP tools,
all tools are eager, or all deferred tools are disabled, disconnected, or denied.

`tool_search` accepts a natural-language `query` or exact `tool_names`, loads at
most five definitions, and reports loaded, not found, permission denied,
disabled, unavailable, or budget exceeded. It never executes the discovered
tools. `manual: true` still requires `/mcp enable`; discovery does not connect or
enable servers. A never-connected server has no known tool schemas to search.

Each Agent derives its loaded set from its own saved discovery results. Requests
use current schemas while preserving historical snapshots. Loaded tools are not
automatically evicted because of context size, model-pool changes, or later loads.
Context pressure uses the existing model-pool fallback and compaction mechanisms.
Load a definition again by name if compaction removes its discovery record.
Disabling tools or revoking permissions still takes effect, and execution still
checks permissions.

Each discovery returns at most five definitions, 4,096 estimated schema tokens,
and 12,000 schema bytes. Candidates exceeding these fixed result limits return
`budget_exceeded` without affecting already loaded tools or model requests.

Deferred servers use ordinary function calling with top-level definitions on
all protocols. This mode does not use Claude `tool_reference`, OpenAI native
tool search, or dynamic MCP declaration anchors; definition changes may break
prefix-cache reuse.

## Agent config

Built-in roles include `builder` and `planner`. Both are main-mode and deny
`delegate` by default. To enable delegation, define at least one `mode: subagent`
role and set the main role's `delegate` permission to `allow` or `ask`. Rules can
apply to all subagents or specific role names. You can also add custom agents or
override built-ins. Agent files can live in:

- `~/.config/chord/agents/`
- `.chord/agents/`

Supported file formats:

- `.md`: YAML frontmatter plus a Markdown body. The body becomes the system prompt.
- `.yaml` / `.yml`: plain YAML. Use `prompt` or `system_prompt` for the system prompt.

A `mode: subagent` role can also run on an external coding-agent process; see [External coding-agent subagents](./external-agents.md).

Markdown agent example:

```markdown
---
name: backend-coder
description: Backend developer
mode: subagent
permission:
  write: ask
  edit: ask
---

You are an agent focused on backend development.
```

Equivalent YAML agent example:

```yaml
name: backend-coder
description: Backend developer
mode: subagent
permission:
  write: ask
  edit: ask
prompt: |
  You are an agent focused on backend development.
```

Common fields include:

- `name`: agent name. If omitted, Chord uses the filename without extension. If specified, it must match the filename without extension (for example, `builder.yaml` must declare `name: builder`). A single directory cannot contain duplicate agent names, including duplicates across `.md`, `.yaml`, and `.yml`. Project-level agents may still override same-named global agents by design.
- `description`: short description shown to the main agent when delegation is available. Put routing intent here; Chord does not keep a separate annotation layer for preferred tasks or write mode. Whether a role may write files or run commands is decided by its `permission` rules.
- `mode`: `main` for a MainAgent role, or `subagent` for a SubAgent. Empty and unknown values behave as `main`; `sub_agent` and `sub` are accepted as SubAgent aliases. The `delegate` tool is registered only when at least one `subagent` role is visible to the delegating role, so a configuration with no subagent definitions has no delegation surface at all: that is the usual reason `delegate` appears to be missing.
- `model_pools`: optional ordered list of pool names this agent can use. Pool definitions live in `config.yaml` top-level `model_pools`; when omitted, the agent can use all top-level pools sorted by name.
  Inline variants such as `openai/gpt-5.5@high` are specified in the pool definitions.
- `variant`: default variant when a model ref does not include `@variant`.
- `permission`: per-tool permission policy for this agent. Permissions live directly in agent config files; when the confirmation popup remembers a rule, `project` updates the current project's `.chord/agents/<role>.yaml`, and `global` updates the user config directory's `agents/<role>.yaml` (default: `~/.config/chord/agents/<role>.yaml`). Some orchestration tools have special semantics (`delegate` patterns match `agent_type` and also gate delegated-work controls such as `cancel`; `handoff` and `done` treat `allow` and `ask` as workflow-available states with Chord's own confirmation gates). See [Permissions & Safety](./permissions-and-safety.md#special-permission-semantics) before relying on fine-grained control-tool rules.
- `mcp`: additional auto-start MCP servers scoped to this agent. Agent MCP is additive: a server name already present in the effective global/project `mcp` config is a startup error. Agent-scoped servers cannot use `manual: true` because runtime MCP controls manage the top-level server surface; configure a manual server at the project/global level instead. Remove an agent entry to inherit a top-level server, rename it for a separate private server, or override the top-level server in `.chord/config.yaml` for the whole project. Different agents may reuse the same private server name without sharing the connection unless they are instances of the same agent definition.
- `delegation`: delegation limits for this agent definition. Values above the ceiling or negative values are configuration errors:
  - `max_children`: how many direct, still-active child tasks this agent may have at once. Defaults to `10`; the ceiling is `64`.
  - `max_depth`: how deep nested delegation may go. It is evaluated **per worker, against the worker's own definition**: a SubAgent's ability to delegate further is checked against its own `delegation.max_depth` and its current depth, never against its parent's or the root role's setting, so a root role with `max_depth: 1` cannot stop a child definition that declares `max_depth: 8` from nesting deeper. Defaults to `1` (a first-level SubAgent cannot delegate further until its own definition raises the value); the ceiling is `8`.
  - `child_join`: whether children a SubAgent delegates stay tied to the owner's task. Defaults to `true`: the owner cannot complete while joined children are still running, so its completion is deferred until they finish or are explicitly stopped, and a cancelled or failed owner cancels its joined children with it. With `false`, the owner may finish early and its still-running children detach and continue under the main agent instead of being cancelled. Only nested delegation is affected: children delegated by the main agent never join, because the main agent is not itself a task.
- `prompt` / `system_prompt`: system prompt for plain YAML files. Setting either one **replaces** any built-in prompt block the role would otherwise get.
- `prompt_preset`: selects a built-in role prompt block by capability instead of by role name. Accepted values are `planning` and `none`. `planning` injects the built-in planning block (plan-document naming and format, the direct-answer-versus-plan decision, handoff ordering, and plan quality rules); it also suppresses the bug-triage block, which would otherwise duplicate the planning workflow's own investigation outline. `none` suppresses any built-in block. When the field is omitted, the role gets no built-in block whatever it is called: the role name never selects one, so a custom role named `planner` has to declare `prompt_preset: planning` to keep the planning block. Unknown values are a configuration error.
- `prompt_append`: text appended after the effective role prompt: after the preset block, or after `prompt` / `system_prompt` when the role replaces it. Use this to add project conventions without taking over maintenance of the whole block, which also keeps the preset's tool-aware wording (it adapts to the tools the role can actually see).

A custom planning role that reuses the built-in block:

```yaml
name: architect
description: Architecture planning role
mode: main
prompt_preset: planning
prompt_append: |
  Reference the relevant ADR number in every plan document.
permission:
  "*": deny
  read: allow
  grep: allow
  glob: allow
  write:
    .chord/plans/*: allow
  handoff: allow
```

Example:

```yaml
name: builder
mode: main
model_pools: [default]
permission:
  "*": deny
  read: allow
  view_image: allow
  grep: allow
  glob: allow
  web_fetch:
    "localhost:8000": ask
  shell: allow
  edit: ask
  write: ask
```

In an allowlist like this, the leading `"*": deny` covers every tool you did not
list, so anything the role needs must be named. Two exceptions are worth
knowing, because they would otherwise look like the feature is broken:

- `compact_context` and `done` are **not** covered by the wildcard. The switch
  that makes each reachable (`context.compaction.model_driven` for the former,
  starting a loop for the latter) is itself the authorization, so this role can
  run model-driven compaction and loop mode without listing them. Name a tool
  explicitly (`done: deny`) when you do want to withhold it. See
  [Permissions & Safety](./permissions-and-safety.md).
- Everything else is covered normally. `todo_write` and `question` are ordinary
  tools here: leaving them out means the model tracks no TODO list and asks the
  user in plain assistant text instead of a structured prompt. Both degrade
  cleanly, so add them only if you want those channels.

## Context management

Long-session context handling covers **context compaction** (LLM-generated
summaries that rewrite session history) and **context reduction** (request-time
trimming of stale tool output). Both are configured under the top-level
`context:` key and documented on their own page:
[Context management](./context-management.md).

## Post-tool diagnostics

After `edit`, `apply_patch`, or `write` modifies a file, Chord can append language diagnostics to the tool result so the model sees compile or lint problems immediately. This is controlled by the `diagnostics` config and is enabled by default for Python (an LSP semantic backend with a Ruff quick fallback). Set `diagnostics.enabled: false` to skip the whole pipeline.

Native file tools also send `workspace/didChangeWatchedFiles` events to matching LSP servers before syncing the `textDocument`: `write` sends Created for new files, `write` on existing files plus `edit` / `apply_patch` send Changed, and successful `delete` sends Deleted. This helps Pyright, TypeScript, gopls, rust-analyzer, and similar servers refresh their project graph promptly, reducing transient unresolved-import/module diagnostics after new files are created.

Diagnostics are still returned immediately in file-tool results so the model can attribute problems to the current edit; files created or removed by `shell` commands or external programs are not yet reported through a full filesystem watcher.

For Python, two backends are used:

- `diagnostics.python.semantic_backend`: the primary LSP server (default `pyright`). Its `server` field must match a server key under `lsp` so the language server is actually configured.
- `diagnostics.python.quick_backend`: a one-shot fallback (default `ruff check`) used for large files, or when the semantic backend is unavailable.

`diagnostics.python.large_file.{line_threshold, byte_threshold, strategy}` decides when a file is large enough to use the quick backend instead of the semantic one; `run_semantic_when_quick_unavailable: true` forces the semantic backend even on large files when the quick backend is missing. Ruff quick diagnostics do not update the LSP sidebar: their findings appear only in `edit`, `apply_patch`, or `write` results. Results add nothing when there are no findings or no checker could run; the reason for a missing or failing checker is logged in `chord.log`.

Recommended Python skeleton:

```yaml
lsp:
  pyright:
    command: pyright-langserver
    args: ["--stdio"]
    file_types: [".py", ".pyi"]

diagnostics:
  python:
    semantic_backend:
      server: pyright
    quick_backend:
      type: command
      command: ruff
```

`diagnostics.python.output.{max_near_diagnostics, max_outside_diagnostics, max_total_diagnostics, near_range_before_lines, near_range_after_lines}` shapes how much appended diagnostics text is shown, prioritizing errors and warnings before info and hints. See the [Configuration cheatsheet](#configuration-cheatsheet) for the full field list.

### Waiting for diagnostics on other languages

For every other file type a configured language server covers, Chord waits briefly for that server's diagnostics after each write and appends them to the tool result. How long it waits depends on whether the server is already running:

- A running server gets `diagnostics.lsp.wait_timeout_ms` (default `3000`).
- A write that starts a server, or reaches one within 8 seconds of startup, has a total foreground budget of about 2.5 seconds for connection, synchronization and diagnostics. Synchronization that is still in progress finishes in the background. `wait_timeout_ms` caps the diagnostics portion of that budget; it does not shorten connection or synchronization time.

For the edited file, the tool result shows only diagnostics confirmed for this edit. If only some servers produce a result, Chord shows their diagnostics and marks the result incomplete. A timeout without a confirmed result does not verify the edit.

After the wait or background synchronization completes, Chord keeps a 15-second follow-up window for the written version. Diagnostics within that window can reach the next request, provided the same server has not since synchronized another file and the file still matches that version. Servers that omit document versions, including TypeScript, cannot supply these follow-ups; TypeScript results use a short settling period during the initial wait. Clean versioned follow-ups also update the file's saved review counts.

`diagnostics.lsp.wait_timeout_ms` is a global-only key: it is read from the global config and ignored in project config. It accepts any positive value; `0` is rejected, so a write that should effectively not wait configures a small value such as `100`–`500`.

Cold workspace starts get cheaper when the server has less to load. For gopls, this config suits large checkouts:

```yaml
lsp:
  gopls:
    command: gopls
    args: ["-remote=auto", "-remote.listen.timeout=5m"]  # reuse one daemon across sessions
    env:
      GOGC: "50"                                       # collect at 1.5x the live heap instead of 2x
    file_types: [".go"]
    options:
      gopls:
        directoryFilters: ["-**/node_modules", "-vendor", "-**/testdata"]  # skip trees without Go code
```

All of these are gopls features documented upstream; Chord only forwards them. `-remote=auto` runs gopls as a daemon so later sessions can reuse a warm process; it does not shrink the first workspace load. `directoryFilters` does, by keeping directories out of the analysis (vendor is exempted by gopls itself, so excluding it is safe). A daemon is shared only when its binary build ID, socket directory, and user name match. Chord gives gopls a stable socket directory by default (`<state_dir>/run`, created on demand; override it with `lsp.gopls.env.XDG_RUNTIME_DIR`) — see [LSP configuration](customization.md#lsp) for how to choose `memoryLimit`, why `GOGC` pulls down the cold-start peak, and how the socket directory is resolved.

On a desktop system, leave `memoryLimit` unset by default. Add it only when measurements show sustained memory pressure and a clear process-level resource budget justifies the extra GC work; it is a soft target for one gopls process, not a hard cap or an aggregate limit.

To check how many daemons exist and how much memory they hold, count `gopls serve` processes rather than the small `-remote=auto` forwarders:

```sh
ps -Ao pid,rss,command | grep '[g]opls serve'
```

Diagnostics appended to the tool result cover the edited files' own problems, plus cached problems from *other* files in the same directory as an edited file (Go packages are compiled per directory, and workspace diagnostics cover every file in a diagnosed package). Each other-file diagnostic is attached only once per session: the same problem is not repeated in later tool results until that diagnostic disappears from the server's published set, after which a reappearing problem is reported again.

Later edits do not repeat it either: a problem the model already has costs context to restate, so a surviving diagnostic stays suppressed and only changes are reported. A problem that was fixed (by another agent, a file copy, or a `git checkout` restore) stops being reported instead of being served from cache: the cached diagnostics are withheld as soon as the file no longer matches what they were computed from, and they are dropped once the server publishes without them.

Resuming a session keeps the suppression instead of restarting it: diagnostics already rendered in the restored transcript are recovered from it, so `--continue` does not re-announce problems that are already visible earlier in the same conversation.

Diagnostics for a file that changed on disk since the server last published them (for example, fixed by another editor or process) are skipped until Chord synchronizes the file and receives fresh diagnostics, because the cached result may no longer reflect its current content.

## Provider/model diagnostics

```bash
# smoke-test all providers with representative models
chord doctor models

# test one provider's representative model
chord doctor models --provider openai

# test an exact model or variant
chord doctor models --model openai/gpt-5.5@high
chord doctor models --provider openai --model gpt-5.5@high

# audit each entry in a model pool independently
chord doctor models --pool thinking
```

Use this command as an auth, endpoint, transport, model, and variant tuning smoke test. It uses the same merged global + project config view as normal runtime startup, so project-level provider/proxy/model overrides are included. Pool diagnostics request each pool entry independently rather than following the normal fallback chain.

## Maintenance

```yaml
maintenance:
  size_check_on_startup: false
  warn_state_bytes: 10737418240
  warn_cache_bytes: 5368709120
  cleanup:
    sessions:
      enabled: false
      retain_days: 30
    llm_dumps:
      enabled: false
      retain_days: 1
      max_files: 0
```

`size_check_on_startup` reports state/cache sizes in the log at startup and warns against `warn_state_bytes` / `warn_cache_bytes`. It never deletes anything.

`cleanup` runs a background sweep at startup when a policy is enabled:

- `sessions` removes session directories whose last activity (the same signal the session picker and `--continue` use) is older than `retain_days`. Session directories are the only local copy of a conversation, so this policy is off by default.
- `llm_dumps` removes completed `.json` dump files under a session's `dumps/llm/` older than `retain_days`. Temporary files and empty directories are kept. Dumps only exist when `log_level` is `debug` and are debug artifacts. Locked sessions (open in another process, including the one running the sweep) are skipped by both policies.
- `retain_days` defaults to 30 for sessions and 1 for dumps when omitted; it must be between 1 and 36500.
- `max_files` caps how many dump files one session's `dumps/llm/` directory keeps: after each dump write, the oldest files beyond the cap are removed. Unset or 0 means unlimited. It is enforced while writing dumps, so it also applies when `enabled` is false, and only the global config is honored.
- Only the global config is honored: the sweep covers every project under the configured sessions root, so project configs cannot enable it.

Unknown keys, wrong types, and out-of-range values in a policy disable that policy with a warning. Unknown keys at the `cleanup` level disable both policies. YAML aliases and merges follow the same validation. Sessions whose activity files cannot be checked are skipped. Deletions are logged. Preview candidates with `chord cleanup sessions|dumps --older-than <duration>`; manual cleanup defaults to a dry run.

## Configuration cheatsheet

The full top-level keys of `config.yaml` (both global `~/.config/chord/config.yaml` and project-level `.chord/config.yaml`). All keys are optional unless noted.

| Key                     | Type                  | Default                          | Scope                    | Summary                                                                                                                  |
| ----------------------- | --------------------- | -------------------------------- | ------------------------ | ------------------------------------------------------------------------------------------------------------------------ |
| `providers`             | `map[name]Provider`   | —                                | global / project         | Per-provider config (`type`, `api_url`, `preset`, `emulate`, `key_rotation`, `key_order`, `models`, `compress`). See [Minimal provider config](#minimal-provider-config). |
| `emulation`             | object                | disabled                         | global / project         | Per-client wire-identity payloads (`codex`, `claude`). Selecting a client is a separate provider/model-level `emulate` key. See [Client emulation](#client-emulation). |
| `model_templates`       | `map[name]YAML`       | empty                            | global                   | YAML-anchor namespace only; entries are reusable through aliases and are not runtime model definitions. |
| `model_pools`           | `map[name][]ref`      | —                                | global / project         | Reusable named pools of full `provider/model[@variant]` refs. See [Model pools](#model-pools-selecting-providermodel). |
| `thinking_translation`  | object                | disabled (`max_chars: 1000`)     | global / project         | Optional appended translation preview for thinking / reasoning cards. Requires `target_language` and `model_pool`; failures only skip the affected thinking block. |
| `context`               | object                | see below                        | global / project         | `compaction` and `reduction` settings. See [Context compaction](./context-management.md#context-compaction) and [Context reduction](./context-management.md#context-reduction). |
| `diagnostics`           | object                | enabled (Python LSP + Ruff fallback) | global              | Post-tool diagnostics appended to `edit`, `apply_patch`, or `write` results. `diagnostics.python.semantic_backend` is the primary LSP server (default `pyright`); `diagnostics.python.quick_backend` is a one-shot fallback (default `ruff check`). `diagnostics.python.large_file.{line_threshold, byte_threshold, strategy}` controls when large files use the quick backend, and `run_semantic_when_quick_unavailable: true` forces semantic diagnostics when the quick backend is missing. `diagnostics.python.output.{max_near_diagnostics, max_outside_diagnostics, max_total_diagnostics, near_range_before_lines, near_range_after_lines}` shapes the appended diagnostics text. `diagnostics.lsp.wait_timeout_ms` (default `3000`) bounds the diagnostics wait on a running language server for non-Python files; a cold start uses one shorter fixed total budget, and whatever the wait misses follows with the next request. Diagnostics are shown by severity priority (errors/warnings first, then info/hints if slots remain). Set `diagnostics.enabled: false` to skip the whole pipeline. |
| `skills`                | object                | empty                            | global / project         | `paths: [...]` — additional skill directories beyond the defaults.                                                       |
| `confirm_timeout`       | int (seconds)         | `0` (no timeout)                 | global / project         | Timeout for confirmation waits; `0` means wait forever.                                                                  |
| `confirm_ask_policy` | string | `wait` | global / project | `wait` requests approval; `deny` immediately refuses eligible permission asks. See [Unattended permission handling](#unattended-permission-handling). |
| `question_timeout` | int (seconds) | `0` (no timeout) | global / project | Closes only optional questions as `no_response` after an answer entry is available. Interaction permanently cancels the timer. Required questions use a five-minute timeout; reported activity resets it, while clients that cannot report activity use a fixed deadline from presentation. This setting does not affect required questions. |
| `question_auto_select_timeout` | int (seconds) | `0` (disabled) | global / project | Enables adoption of an explicit single-choice default on default-allowed questions; `60` means one minute. Starts after presentation and stops permanently on interaction. A default is not user authorization. |
| `diff`                  | object                | `{inline_max_columns: 200}`      | global / project         | TUI diff rendering. `inline_max_columns` caps one-line inline diff width.                                                |
| `desktop_notification`  | bool                  | `false`                          | global / project         | Enable local-TUI terminal notifications; Chord auto-selects OSC 9 or OSC 777 by terminal and pairs each notification with a terminal bell (BEL). (Unsupported terminals ignore the sequence; see [Platforms](./platforms.md#desktop_notification-terminal-notifications).) |
| `desktop_notification_foreground` | bool | `true` | global / project | Send local-TUI terminal notifications (escape sequence and bell) while the terminal is focused. Set to `false` for background-only notifications. |
| `progress_reminder`     | bool                  | `false`                          | global / project         | Opt-in `PROGRESS REMINDER` prompts during long tool-call chains. See [Progress reminders](#progress-reminders). |
| `prevent_sleep`         | bool                  | `false`                          | global / project         | Request host sleep prevention during agent work on macOS/Linux/Windows; platform limits apply.                                         |
| `keymap`                | `map[action][]key`    | see [Keybindings](./keybindings.md#action-name-reference) | global / project | Override key bindings. Action names use lower snake_case.                                                                |
| `commands`              | `map[/cmd]text`       | empty                            | global / project         | Custom slash commands; `"/cmd"` → text inserted as a user message. See [Customization: Custom slash commands](./customization.md#custom-slash-commands). |
| `ime_switch_target`     | string                | empty                            | global / project         | IM identifier passed to `im-select` / `im-select.exe` when entering Normal mode. Linux/macOS/Windows.                    |
| `log_level`             | string                | `info`                           | global / project         | `debug` / `info` / `warn` / `error`. `debug` is verbose.                                                                |
| `paths`                 | object                | XDG defaults                     | global only              | `state_dir`, `cache_dir`, `sessions_dir`, `logs_dir`. CLI flags and `CHORD_*` env vars override.                         |
| `maintenance`           | object                | disabled                         | global only              | `size_check_on_startup`, `warn_state_bytes`, `warn_cache_bytes`, `cleanup` (startup retention sweep; see [Maintenance](#maintenance)). |
| `lsp`                   | `map[name]Server`     | empty                            | global / project         | Per-language-server config. See [Customization: LSP](./customization.md#lsp).                                          |
| `mcp`                   | `map[name]MCP`        | empty                            | global / project / agent | Per-MCP-server config. See [MCP](#mcp).                                                                                  |
| `hooks`                 | object                | empty                            | global / project / agent | Hooks per trigger point. See [Hooks](./hooks.md).                                                                        |
| `max_output_tokens`     | int                   | `64000`                          | global / project         | Global cap on requested output tokens. Effective limit is also clamped by each model's `limit.output`; reasoning requests also respect it. |
| `stream_retry_rounds`   | int                   | `0` (retry until success/cancel) | global / project         | Hard cap on request attempts per model-pool target for public LLM streaming requests. `0` leaves each target unlimited until success, cancellation, or terminal failure. |
| `proxy`                 | string                | empty (use env / direct)         | global / project         | Global proxy URL: `http://...` / `https://...` / `socks5://...`, or `direct` to ignore proxy environment variables entirely. When unset, standard `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` apply. Per-target overrides: provider `proxy` field and `web_fetch.proxy`. See [Network proxy](./environment.md#network-proxy). |
| `web_fetch`             | object                | empty                            | global / project         | `user_agent`, `proxy` (inherits global when omitted; empty string = direct). See [WebFetch](#webfetch).                       |
| `worktree`              | object                | empty                            | global / project         | `branch_prefix` names worktree branches; `root` sets where checkouts are created (a relative value resolves against the repository root; the default stays outside it under the state dir). See [Worktrees](./usage.md#worktrees). |
| `image_generation`      | object                | disabled                         | global / project         | Image model pool for `generate_image`. See [Image generation](#image-generation). |
| `hosted_tools`          | object                | empty                            | global / project         | Provider-hosted tools such as web search and their routing. See [Hosted tools](#hosted-tools). |
| `orchestration`         | object                | built-in limits                  | global / project         | Concurrency and runtime limits for delegated work. See [Multi-agent orchestration resource limits](#multi-agent-orchestration-resource-limits). |
| `memory`                | object                | disabled                         | global / project         | Automatic project memory extraction. See [Project memory](#project-memory-automatic-extraction). |
| `workflow`              | object                | disabled                         | global                   | Declarative workflows. See [Declarative workflows](#declarative-workflows). |
| `input_history`         | object                | 10,000 entries / 32 MiB          | global                   | Limits for the saved input history. See [Input history](#input-history). |

### Unattended permission handling

Set `confirm_ask_policy: deny` to refuse permission asks immediately in TUI, ACP, and headless sessions. The main agent and Chord SubAgents receive a tool error identifying a policy decision and can continue with another approach. No approval prompt opens for the refused call. Headless clients can subscribe to `tool_ask_policy_denied`.

The policy covers ordinary tools and `delegate`, `handoff`, and `cancel`. Explicit `compact_context` asks, `done` and loop intervention confirmations, questions, and external-worker permission requests retain their own interaction behavior. A session can still wait at those points. Configure an eligible tool as `allow` when it must run unattended.

`wait` is the default; an empty value also selects `wait`. A valid project-level value overrides the user-level setting. Invalid project values produce a configuration diagnostic and keep the inherited setting. `confirm_timeout` controls how long an interactive confirmation waits; `deny` skips that wait for eligible asks. YOLO permission handling takes precedence, so an ask already allowed by YOLO is not refused by this policy.

### Provider field reference

Chord automatically supplies a session identity to OpenAI-family providers for cache and routing affinity. When an identity is available, Chat Completions / Responses HTTP requests include `X-Session-Id` and `session-id`; Responses requests also send `prompt_cache_key` when the endpoint accepts it (see `compat.responses.send_prompt_cache_key`). Codex / ChatGPT requests use `session-id`, `thread-id`, and `x-client-request-id`, with the same identity as the body's `prompt_cache_key` when sent. Stable identities help preserve cache affinity; actual hits still depend on the model, request prefix, and server cache state.

Chord manages the identity per client. The main agent uses the Chord session ID; each SubAgent uses `<session>:sub:<instanceID>`. Restoring the same instance preserves its identity; reactivating a task with a new instance creates a new identity. WebSocket connections reopen when the identity changes so they cannot retain another session's headers.

Anthropic prompt caching is driven by `cache_control` blocks, and Chord also sends JSON-formatted `metadata.user_id` automatically with a stable anonymous `device_id` plus a stable routing `session_id` derived from local/provider identity. These Anthropic metadata fields are not user-configurable.

In `explicit` mode (the default for Anthropic models), Chord places up to four `cache_control` breakpoints by priority: the last system block, the frozen reduced-prefix boundary (when incremental reduction has frozen a stable prefix), the newest durable message, and the last assistant message, so long agent loops reuse the frozen historical surface instead of re-writing the moving tail each turn.

The newest breakpoint deliberately skips request-scoped overlays (runtime hints appended after the conversation tail), because those bytes are gone on the next request and a cache entry written past them could never be read back.

For Anthropic models, `prompt_cache.ttl` accepts `5m` (the default when
omitted) and `1h`, and applies to every breakpoint Chord places in both `auto`
and `explicit` mode:

```yaml
providers:
  anthropic:
    models:
      claude-sonnet-4-5:
        prompt_cache:
          ttl: 1h
```

Gemini does not have a simple per-request session-id cache key in Chord's
`generateContent` transport; its cache signals come from provider-specific
cached-content APIs/usage fields, not from a Chord session id header.

| Field          | Type   | Description                                                                                                                                              |
| -------------- | ------ | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `type`         | string | `messages` / `chat-completions` / `responses` / `generate-content`. Auto-detected from `api_url` or `preset` when omitted.                              |
| `api_url`      | string | Endpoint URL. Chord detects provider type from the URL path, ignoring query strings and fragments. For Gemini, the native API version root (such as `/v1beta/`); Chord appends `/models/{model}:streamGenerateContent?alt=sse`. For Azure Responses, `?api-version=...` is optional and can be used to pin a specific API version. |
| `preset`       | string | `openai`, `anthropic`, `gemini`, or `codex` (OpenAI Codex / ChatGPT OAuth), each selecting its official endpoint contract. Azure OpenAI Responses uses a plain `type: responses` provider with `auth_scheme: api-key`, `store: true`, and `compat.request_overrides.headers` set to `null` for the Codex identity headers. |
| `trust_http_400` | bool   | Treat HTTP 400 as a terminal request error. `preset: codex` defaults to `true`; every other provider defaults to `false`, because aggregating/proxy gateways often wrap upstream overload as 400. |
| `retry_after_max_s` | int    | Longest `Retry-After` wait honored, in seconds (1-86400), when retry pacing is not explicitly configured. `preset: codex` defaults to `86400`; every other provider defaults to `3600`. |
| `key_rotation` | string | `on_failure` (default) / `per_request`. Controls when a credential / API key is reselected.                                                            |
| `key_order`    | string | `sequential` (non-Codex default) / `random` / `smart` (Codex only). Controls how Chord chooses among selectable keys.                                   |
| `retry_backoff`| string | `exponential` (default) / `fixed` / `none`. Controls each target's generated retry delay and, when explicitly set, overrides `Retry-After` for that provider's retryable target. Confirmed quota resets and hard credential states still win. Each target's configured exponential backoff follows its own consecutive failures. Under `none`, a target with no usable reply from a server error retries immediately only when no other non-exhausted target remains in the pool; while an eligible sibling exists, including one waiting on its own backoff or cooldown, it uses the built-in failure ladder — 1s doubling per consecutive failure with jitter, capped at 20s — so one target cannot starve siblings. Requests that never reach the server (DNS resolution, dial, TLS verification) always use that ladder regardless of this setting; the final wait is the longer of the ladder and the configured backoff. |
| `retry_delay_ms`| int   | Base/fixed per-target retry and ordinary-429 delay in milliseconds, from `0` through `60000`; `0` / omitted defaults to 1000ms. Setting the field—including explicit `0`—is an override even when `retry_backoff` is omitted. Ignored for `none`. Out-of-range values are logged and fall back to the default instead of failing startup. |
| `compress`     | string | Upstream request body compression encoding: `off`, `gzip` or `zstd`; unset = the preset default — `preset: codex` sends `zstd`, other presets send the body uncompressed. Applies only when compression shrinks the payload. Boolean values are invalid: they are ignored and reported by `chord doctor config`. |
| `proxy`        | string | Three-state — omitted (default) inherits the global `proxy`; `""` (empty string) forces direct connections and bypasses proxy environment variables; `http://...` / `https://...` / `socks5://...` uses that proxy. See [Network proxy](./environment.md#network-proxy). |
| `response_header_timeout` | int | Seconds from starting an HTTP request until response headers arrive, including connection setup and upload. `0` / omitted uses 25 seconds for streaming requests and no header deadline for non-streaming ones; a positive value applies to both. See [Timeouts](#provider-timeouts). |
| `stream_idle_timeout` | int | Stream idle timeout in seconds for this provider. `0` / omitted uses built-in SSE/WebSocket idle defaults. |
| `stream_total_timeout` | int | Wall-clock cap in seconds for one stream, including Responses WebSocket reads. `0` / omitted applies no cap — a stream that keeps producing data is never cut off by elapsed time alone. |
| `websocket_handshake_timeout` | int | Responses WebSocket handshake timeout in seconds. `0` / omitted uses the built-in default. |
| `responses_websocket` | bool | Send streaming Responses requests over a WebSocket. On by default for `preset: codex`; any other provider uses it only when set to `true`. See [Responses WebSocket transport](#responses-websocket-transport). |
| `supported_service_tiers` | list | Provider-level default accepted non-standard tiers for its models, e.g. `[fast, slow]` or `[fast, ultrafast]`. Model entries can override it. |
| `parallel_tool_calls` | bool | `true` — Provider-level default for Responses / Chat Completions tool parallelism; model and variant values override it. |
| `compat.responses.*` | object | protocol defaults — Provider-level optional Responses fields: `send_store`, `send_reasoning_include`, `send_tool_choice`, `send_prompt_cache_key`, `send_prompt_cache_options`, `send_prompt_cache_breakpoint`, `send_max_output_tokens`, and `mcp_additional_tools`. |
| `compat.responses.send_prompt_cache_options` | bool | `false` — Allow the top-level `prompt_cache_options` policy field when `send_prompt_cache_breakpoint` is enabled. Chord sends it only for requests that need explicit mode; implicit requests omit it because implicit is the API default. Enable it together with the breakpoint switch to use explicit caching. Leave it `false` for a gateway that accepts markers but rejects the top-level field. |
| `compat.responses.send_prompt_cache_breakpoint` | bool | `false` — Mark eligible input content blocks with `prompt_cache_breakpoint` on GPT-5.6 and later Responses models. Enable it only for endpoints known to support explicit cache breakpoints; the default matches Codex and sends no explicit cache fields. Disabling it also omits `prompt_cache_options`, which only selects the breakpoint policy. |
| `compat.responses.mcp_additional_tools` | bool | `false` — Mount runtime manual-MCP schemas as fixed-anchor `input[type="additional_tools"]` items instead of changing top-level `tools`. Enable only for Responses endpoints/models known to accept this item. The mount follows the currently selected target; when a fallback pool member without this capability serves the request, Chord inlines the declarations into that request's top-level `tools` array. |
| `compat.hosted_tools` | list | *(empty)* — Hosted tool names this provider's models may serve. With the hosted bridge, each call runs as a separate request that declares the tool's per-type wire declaration and returns the provider's result as an ordinary tool result. Explicit main-request search requires the separate native preauthorization described above. Enable only on endpoints known to support the declaration: one that rejects it fails the call with the endpoint's error, and one that silently ignores it fails with a message pointing back at this list. The catalog shape is documented under [Hosted tools](#hosted-tools). |
| `compat.apply_patch.enabled` | bool | Three-state — when omitted, Chord infers from the model name. `true` keeps `apply_patch` (hiding `edit`, `write`, and `delete`); `false` falls back to `edit` with `write`/`delete` visible. gpt-5-and-later family names (`gpt-5`, `gpt-5-mini`, `gpt-5-nano`, `gpt-5-codex`, any `gpt-5.*` name, later majors like `gpt-6.2-astra`) and `codex-auto-review` default to `true`; `gpt-oss-*`, gpt-3.5, gpt-4/4o, the o-series, and non-OpenAI models default to `false`. |
| `compat.apply_patch.freeform` | bool | Three-state — when omitted, Chord infers from the model name and the wire type. `true` emits `apply_patch` as a freeform custom tool (`type: "custom"` with a grammar); `false` emits a JSON function tool. gpt-5-and-later family names and `codex-auto-review` on Responses endpoints default to `true`; all non-Responses wires default to `false` (they have no custom tool type). Hosts that accept Responses but reject custom tools have no built-in exception: set `false` there, or `true` only for gateways that actually accept custom tools. |
| `compat.chat_completions.send_stream_options` | bool | `true` — Omit `stream_options.include_usage` for gateways that reject it; streaming token usage then remains unavailable. |
| `compat.chat_completions.infer_finish_reason` | bool | `false` — Derive a normal `stop` / `tool_calls` completion for compatible gateways that end the stream without emitting `finish_reason`; otherwise those streams are treated as interrupted. |
| `compat.chat_completions.requires_tool_result_name` | bool | `false` — Emit the paired tool name on tool result messages for gateways that require `name` alongside `tool_call_id`. |
| `compat.chat_completions.requires_assistant_after_tool_result` | bool | `false` — Insert a synthetic assistant message between a tool result and the next user message for gateways that reject a user message directly after tool results. |
| `compat.chat_completions.mcp_system_tools_message` | bool | `false` — Mount runtime manual-MCP schemas as fixed-anchor `role: system` messages with a `tools` field and no `content`, instead of changing top-level `tools`. Enable only for models known to accept the Kimi-compatible dynamic-tool shape. The mount follows the currently selected target; when a fallback pool member without this capability serves the request, Chord inlines the declarations into that request's top-level `tools` array. |
| `compat.anthropic.mcp_inline_tools` | bool | `false` — Mount runtime manual-MCP schemas as fixed-anchor mid-conversation `role: system` messages whose content blocks carry `tool_addition` definitions by value (Anthropic `inline-tools` beta), instead of changing top-level `tools`. Enable only for endpoints verified to accept mid-conversation system messages — the official Anthropic Messages API and gateways proven to forward them; most third-party Anthropic-compatible gateways reject or ignore them. Requests carrying declarations send the `anthropic-beta: inline-tools-2026-09-15` header, and pool members that do not accept the shape receive the declarations folded into their top-level `tools` array. |
| `compat.chat_completions.keep_reasoning_effort` | bool | `false` — Keep `reasoning_effort` and reasoning request overrides active when a current-turn assistant tool-call message replays without `reasoning_content`. Chord otherwise reads the missing content as a backend that cannot replay reasoning and strips those controls for the rest of the turn; enable it for endpoints that accept reasoning controls without a reasoning-content replay contract, such as Grok on the Chat Completions wire. It only keeps the request-side controls in place; it does not supply reasoning content to backends whose contract validates the replayed history (DeepSeek when a request carries tools, Kimi K3, Qwen `preserve_thinking`). |
| `compat.generate_content.automatic_continuation` | bool | Native `generate-content` only. Off by default; model > provider > catalog. Explicit `false` disables inherited continuation. |
| `compat.generate_content.single_request_output_limit` | int | Positive token count. Caps the single-request budget when continuation is off; does not cap the entire chain when on. Inherits independently from the switch; unset adds no cap. |
| `compat.chat_completions.native_thinking` | string | Selects the request shape Chord uses for a model's thinking settings when the endpoint is a Chat Completions gateway that translates the call into the model's native API. Without a value, only a DeepSeek route selects the `thinking:{type}` shape: a model ID that [names a DeepSeek API model](./reasoning.md#deepseek-thinking-and-history-replay), or any model under `compat.reasoning_continuity.contract: deepseek` (`contract: none` drops the name shortcut). Every other model needs an explicit value. Values: `gemini` (`extra_body.google.thinking_config`), `gemini-3` (the same shape with Gemini 3/4 signature repair), `anthropic` (`thinking:{type,budget_tokens}`), `thinking` (the native `thinking:{type}` object used by DeepSeek, GLM, Kimi K2.x, and Doubao), and `qwen` (`enable_thinking`); family names such as `claude`, `deepseek`, `glm`, `kimi`, and `doubao` are accepted as aliases. `off` (alias `none`) disables the conversion for endpoints that reject unknown body fields. A model that configures no thinking block never sends the field, except on a DeepSeek route: its reasoning contract enables thinking by default, while explicit `thinking.type: disabled` or `reasoning.effort: none` disables it and omits effort (see `compat.reasoning_continuity.contract`). The selector is also the only signal that a gateway model is Gemini or Claude: without it Chord does not write Gemini thought signatures back, and Gemini 3/4 rejects the request that follows each tool call (HTTP 400), so pin `gemini-3` on every Gemini 3/4 model behind a gateway. `chord doctor config` warns about such models. An explicit selector governs this request shape only and always wins over the DeepSeek default; the reasoning contract stays in force, and `off` does not disable it. See [Thinking behind a Chat Completions gateway](./model-configs.md#thinking-behind-a-chat-completions-gateway). |
| `compat.usage.input_includes_cache_read` | bool | Protocol default — Override whether the provider's top-level input count already contains cache-read tokens. Defaults: Messages `false`; Chat Completions / Responses / Generate Content `true`. |
| `compat.usage.input_includes_cache_write` | bool | Protocol default — Override whether the provider's top-level input count already contains cache-write/cache-creation tokens. Defaults: Chat Completions / Responses `true`; Messages / Generate Content `false`. |
| `models`       | map    | Map of model id → [model config](#model-field-reference).                                                                                               |

### Model field reference

| Field             | Type   | Description                                                                                                            |
| ----------------- | ------ | ---------------------------------------------------------------------------------------------------------------------- |
| `catalog` | string / false | Bind a catalog model ID explicitly; omission matches the exact model name within its preset, and `false` disables catalog filling for the model. |
| `limit.context`   | int    | Total request window in tokens when known. If `limit.input` is omitted, Chord subtracts the effective planned output budget (`max_output_tokens`, capped by `limit.output` when positive) to derive the input budget. |
| `limit.input`     | int    | Separate input cap when a provider publishes one. Chord uses it to compact or retry before the prompt is too large.               |
| `limit.output`    | int    | Maximum output tokens; runtime is also clamped by `max_output_tokens`.                                                             |
| `compaction`      | object | Per-model compaction overrides: `compaction.threshold` (auto-compaction usage ratio; `0` disables for this model) and `compaction.reminder` (pressure-reminder line; derived from `threshold` when absent, `-1` disables the reminder only). Unset fields inherit the global `context.compaction.*`. Out-of-range values are rejected with a warning and inherit the global value. Derivation and tuning guidance: [Context compaction](./context-management.md#context-compaction). |
| `reasoning`       | object | OpenAI reasoning options. `reasoning.effort` passes through without a local whitelist, so any provider-supported level (e.g. GLM `max` / `minimal` / `none`) reaches the upstream unchanged; Responses normalizes whitespace and casing before sending (unset = omit and use provider/model default). For Responses, `reasoning.summary` supports `auto` / `concise` / `detailed` / `none`; when reasoning is active, unset defaults to `auto`, while `none` opts out explicitly. |
| `text.verbosity`  | string | Optional OpenAI text verbosity hint where supported; leave unset to use the provider/model default unless you intentionally want `low` / `medium` / `high`. |
| `thinking`        | object | Extended-thinking options. Messages: `type: adaptive` carries no token budget and pairs with `thinking.effort`, which Chord sends as `output_config.effort`; Claude `type: enabled` requires `thinking.budget`; DeepSeek instead accepts `type: enabled` with `thinking.effort` and no budget; `display` applies only to `enabled` / `adaptive`. Gemini: `thinking.level` / `thinking.budget` / `thinking.include_thoughts` map into the generation request (see [Google Gemini](#google-gemini)). |
| `compat.reasoning_continuity.mode` | string | Optional continuity override. Use `openai_visible` for Chat Completions models that require unchanged assistant `reasoning_content` and can accept portable visible reasoning from other wires; it also enables the missing-`reasoning_text` fallback for Responses targets with that continuity contract. Use `anthropic_unsigned` only for verified Messages-compatible models that replay or accept visible unsigned `thinking`; use `none` to opt out of a provider-level default. DeepSeek Chat/Messages targets ignore this field, including `none`: their reasoning contract fixes the mode (`openai_visible` on Chat, `anthropic_unsigned` on Messages). |
| `compat.reasoning_continuity.contract` | string | Declares an endpoint-specific request contract, overriding what the model name implies. `deepseek` selects the DeepSeek tool-history passback rules and request tuning on the Chat Completions and Messages wires (on Chat Completions also the `thinking:{type}` shape while `native_thinking` is unset), which an alias whose model ID does not identify the backend needs; `gemini-3` enables missing thought-signature repair on the native Gemini endpoint (behind a Chat Completions gateway, `native_thinking: gemini-3` does this instead); `none` opts a route out of whatever its model name implies, including that shape, for example a third-party route whose model ID names a DeepSeek API model but serves another backend, on the Chat Completions and Messages wires alike. A model ID that [names a DeepSeek API model](./reasoning.md#deepseek-thinking-and-history-replay) selects `deepseek` on its own, and on the native Gemini endpoint a model ID whose final component starts with `gemini-3` or `gemini-4` selects `gemini-3`; other endpoints keep the generic continuity behavior. An unknown value is rejected by the config loader. |
| `compat.reasoning_continuity.reasoning_replay` | string | How much reasoning from completed turns is replayed. DeepSeek Chat/Messages always replay the complete history regardless of this window. `current_turn` (default) keeps only reasoning after the last user message; `all` replays completed turns unchanged for backends whose contract requires the full assistant history (Kimi K3 / `keep: all`, Qwen `preserve_thinking`, GLM `clear_thinking: false`, Xiaomi MiMo); `none` strips reasoning everywhere including the current turn, for endpoints verified to accept that. |
| `compat.forced_tool_choice.suppress_in_thinking` | bool | Downgrade loop-forced `tool_choice: required` to the backend default while reasoning/thinking is active, for OpenAI-compatible endpoints that reject forced tool choice in thinking mode. |
| `compat.forced_tool_choice.auto_only` | bool | Downgrade any non-auto `tool_choice` to the backend default unconditionally, for backends that only support `tool_choice: "auto"`. Chat Completions / Messages / Gemini omit the field; Responses still sends `"auto"` unless `compat.responses.send_tool_choice` is false. |
| `compat.request_overrides.body` | object | Recursive JSON patch applied after Chord constructs the protocol request. `null` deletes a field. |
| `compat.request_overrides.rename_body_fields` | map | Renames final JSON fields while preserving Chord's computed values. A `null` target deletes the source field. |
| `compat.request_overrides.headers` | map | Sets final request headers. A `null` value removes that header. |
| `compat.chat_completions.mcp_system_tools_message` | bool | Model-level override for the provider default described above. |
| `compat.chat_completions.keep_reasoning_effort` | bool | Model-level override for the provider default described above. |
| `compat.generate_content.automatic_continuation` | bool | Native `generate-content` only. Off by default; model > provider > catalog. Explicit `false` disables inherited continuation. |
| `compat.generate_content.single_request_output_limit` | int | Positive token count. Caps the single-request budget when continuation is off; does not cap the entire chain when on. Inherits independently from the switch; unset adds no cap. |
| `compat.chat_completions.native_thinking` | string | Model-level override for the provider default described above. |
| `compat.responses.mcp_additional_tools` | bool | Model-level override for the provider default described above. |
| `compat.anthropic.mcp_inline_tools` | bool | Model-level override for the provider default described above. |
| `compat.hosted_tools` | list | Model-level list that replaces the provider default described above. |
| `compat.apply_patch.enabled` | bool | Model-level override for the provider default described above. |
| `compat.apply_patch.freeform` | bool | Model-level override for the provider default described above. |
| `variants`        | map    | Named parameter presets. Reference with `provider/model@variant`.                                                      |
| `modalities.input`| array  | Subset of `text` / `image` / `pdf`. Defaults to `[text]`; declare `image` / `pdf` explicitly when supported.          |
| `supported_service_tiers` | list | Provider-level default or model-level override for accepted non-standard tiers, e.g. `[fast, slow]`, `[fast, ultrafast]`, or `[ultrafast]`. `ultrafast` is opt-in only and never a preset default. Omit to use preset defaults. |

Service tiers and prompt caching are provider-specific. OpenAI supports priority/flex-style tiering. Its [Ultrafast guide](https://developers.openai.com/api/docs/guides/ultrafast-mode) documents `service_tier: "ultrafast"` on Responses requests. Chord sends any explicitly selected tier other than `standard` in the endpoint's service-tier field. OpenAI sends `fast` as `fast`, `slow` as `flex`, and `ultrafast` as `ultrafast` on both Responses and Chat Completions; native Google Gemini sends `fast` as `priority` and `slow` as `flex`, while a Gemini-compatible gateway receives the tier unchanged; Anthropic Messages requests carry the tier unchanged in `speed`, and `fast` also adds the fast-mode beta header. `standard` sends no service-tier hint. The provider may accept or reject a value it does not support, and Chord surfaces its error. Chord supports `prompt_cache_key` / `prompt_cache_retention`; Anthropic supports `cache_control` with 5m and 1h TTLs; Gemini uses its own routing / thinking / cached-content mechanisms when available. Of the OpenAI cache fields, Chord sends `prompt_cache_key` when the endpoint accepts it (see `compat.responses.send_prompt_cache_key`) and does not currently send `prompt_cache_retention`. Chord does not send explicit cache fields by default. On GPT-5.6 and later Responses models, enable `compat.responses.send_prompt_cache_breakpoint` (and optionally `send_prompt_cache_options` for explicit mode) to place explicit cache breakpoints; implicit requests omit the top-level policy field.

For a compatible gateway whose usage fields differ from its declared protocol, set the usage semantics explicitly. For example, a Responses-compatible gateway that reports uncached input separately from both cache buckets needs:

```yaml
compat:
  usage:
    input_includes_cache_read: false
    input_includes_cache_write: false
```

A Messages-compatible gateway that reports inclusive usage (`input_tokens` is
the full input including cache hits, and `cache_read_input_tokens` is only the
hit subset) needs the opposite override. Otherwise, Chord counts the cache
reads twice and understates the cache-hit rate:

```yaml
compat:
  usage:
    input_includes_cache_read: true
```

OpenAI reasoning items can also be returned as `reasoning.encrypted_content` when you need stateless continuation. Treat that field as opaque continuation data: it is not meant to be rendered directly in the UI. When a readable summary is available, that is the user-facing form to show.

## Input history

`input_history` is **user-level only**; project configuration ignores the entire block.

```yaml
input_history:
  enabled: true
  max_entries: 10000
  max_bytes: 33554432
```

`max_entries` accepts 1–100,000; `max_bytes` accepts 1–268,435,456 bytes. Explicit zero is invalid. The defaults retain at most 10,000 entries and 32 MiB across all projects in `input-history.jsonl` under the [state directory](./paths.md). When either limit is exceeded, older entries are removed in a batch to approximately 90% of both limits. The newest valid entry can exceed that lower watermark. A single record cannot exceed 4 MiB of JSON, or `max_bytes`; oversized inputs still send normally but are not saved.

`enabled: false` stops new persistent records and their process-local fallback copies. Existing records can still be searched or cleared, and the composer's current-process up/down navigation still works. Restart all running instances after changing retention limits: each writer uses its startup configuration, so an instance with a smaller limit can remove entries written by another instance. Saved records contain original text and paste content, project/session identifiers, and attachment counts; attachment data and paths are not saved. Use `/history clear` to remove history independently of sessions.

## Related

- [Quickstart](./quickstart.md)
- [CLI](./cli.md)
- [Keybindings](./keybindings.md)
- [Paths](./paths.md)
- [Environment variables](./environment.md)
- [Permissions & Safety](./permissions-and-safety.md)
- [Customization](./customization.md)
- [Hooks](./hooks.md)
- [Troubleshooting](./troubleshooting.md)
