# 配置与认证

<!-- description: Chord 从哪些文件读配置、全局与项目设置如何合并，以及凭据、模型池和 agent 的定义方式。 -->

一次接好模型，再用模型池、自动切换和项目覆盖去复用。Chord 将行为配置与凭据配置分开管理。

- `~/.config/chord/config.yaml`：provider、模型、扩展能力等行为配置（权限规则写在 agent 文件里）
- `~/.config/chord/auth.yaml`：API key 或 OAuth 凭据
- `.chord/config.yaml`：项目级覆盖配置
- `~/.config/chord/agents/` / `.chord/agents/`：角色配置

## 如何使用本页

无需从头到尾阅读本页：

- **首次配置**：先看[快速开始](./quickstart_CN.md)，还没选定渠道时先看[按工作选模型](./model-choice_CN.md)，再用 [`chord config add`](./cli_CN.md#chord-config-add) 添加模型。
- **凭据与 OAuth**：直接查看 [`auth.yaml`](#authyaml) 或 [OAuth 登录](#oauth-登录)。
- **路由与稳定性**：查看[模型池](#模型池)、[服务商超时](#provider-超时)和[LLM 重试](#llm-重试)。
- **长会话**：查看[上下文管理](./context-management_CN.md)。
- **准确字段名**：查看[配置字段速查表](#配置字段速查表)。

## 配置层级

优先级从低到高：

1. 内置默认
2. 全局配置
3. 项目配置
4. Agent 级配置

兼顾用户习惯、项目差异和不同 Agent 的能力特化。

项目配置读取启动目录下的 `.chord/config.yaml`，不会向父目录查找。只填写需要覆盖的字段，其余沿用全局设置。合并规则如下：

- 项目里没写的字段会保持真正的未设置状态，不会意外遮蔽全局默认值；
- 任何配置文件里无法识别的键、类型不对的值、或超出范围的取值，都会记录到 `chord.log` 并按未配置处理，文件其余部分照常生效；项目配置里的非法字段回退到被覆盖的全局值。YAML 语法错误（文件无法解析）会阻止启动，可用 `chord doctor config` 查看完整问题列表；
- 能按原样加载、但多半达不到预期效果的设置（比如 Chat Completions 网关收不到的 thinking 块）会以警告记录到 `chord.log`，`chord doctor config` 也会列出，但不算作问题；
- `paths.*`、`maintenance.*`（以及 `model_templates`、`diagnostics`）这类仅全局生效的字段不会从项目配置合并；`model_templates` 的 anchor 只在各自文件内有效（见[用 YAML anchor 复用协议模板](#用-yaml-anchor-复用协议模板)）；
- 大多数标量值和对象值会按同一路径直接覆盖全局值；
- `model_pools` 按 pool 名称合并：项目里同名 pool 会覆盖全局定义；
- `mcp` 按 server 名称合并：项目里的同名 server 会完整替换全局定义，不会逐字段继承旧的连接、凭据或工具权限；
- 追加型扩展点会保留全局条目并附加项目条目：当前包括 `skills.paths` 和 `hooks.*` 下各触发点的 hook 列表，它们是 append，不是 replace。

全局 `config.yaml` 缺失时，首次运行 `chord` 会启动一次性的初始化向导，写入 `config.yaml`，必要时再写入 `auth.yaml`，具体交互见[快速开始](./quickstart_CN.md#2-第一次运行)。想自己写这两个文件也没问题，本页以下内容就是完整的字段参考。

## 查明模型配置值的来源

配置合法但修改似乎没有生效时，在项目目录运行 `chord doctor config --model sample/model-1 --field reasoning.effort`；需要结构化报告时加 `--json`。两个 flag 必须成对传入，字段仅支持 `reasoning.effort`、`thinking.type`、`limit.context`、`limit.input`、`limit.output`，模型使用不带 `@variant` 的基础 `provider/model` 引用。

命令只读当前磁盘配置，展示声明、覆盖关系、实际采用的目录值、context 推导来源及修改位置，不包含 CLI、角色、会话覆盖和最终请求值。显式 `limit.input: 0` 有声明来源，但表示没有独立的运行时输入上限；没有填写 input 时，目录仍可能提供正值。输出限制是模型的静态上限，不等于请求的 `max_tokens`。

值来自共享 YAML alias/merge 时，建议在目标模型下单独覆盖，避免修改共享 anchor；父级为 `null` 时，需先将它改为映射再设置子字段；部分 `null` 声明的来源只能部分追踪。命令始终检查完整配置，其他配置有错时，即使目标值已解析也会退出 2。输出状态和示例见 [CLI 参考](cli_CN.md#chord-doctor-config)。

## 最小 provider 配置

### ModelScope

```yaml
providers:
  modelscope:
    type: chat-completions
    api_url: https://api-inference.modelscope.cn/v1/chat/completions
    models:
      Qwen/Qwen3.5-397B-A17B:
        limit:
          context: 262144
          input: 262144
          output: 65536
        modalities:
          input: [text, image]
```

### BigModel Chat Completions（Coding Plan）

Chord 的 `api_url` 是完整请求 URL。BigModel Coding Plan 的 OpenAI-compatible endpoint 需要在 Coding Plan base 后追加 `/chat/completions`。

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

`glm-5.3` 是纯文本旗舰；`glm-5.3-flash` 的文本参数与设置完全相同，另加图像 / PDF 输入，按工作负载需要的模型 ID 选用即可。

### OpenAI Responses

托管 preset 的模型限额、模态与 reasoning 档位由内置目录供给，见[模型配置](./model-configs_CN.md)。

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

还需要在 `~/.config/chord/auth.yaml` 中为这个 provider 配置 API key：

```yaml
openai:
  - "$OPENAI_API_KEY"
```

- Chord 把系统提示作为 `input` 的首项发送 —— 一条 developer 消息，id 由会话与指令文本推导，重试和 resume 重建出同一段可缓存前缀 —— 不使用顶层 `instructions` 字段。GPT-6.2 及之后的模型不缓存顶层字段，这样系统提示不会在每一步都按未缓存输入重复计费。
- `gpt-5.6-terra` 和 `gpt-5.6-luna` 的配法相同；`models` 的 key 与 `model_pools` 的 ref 要用同一个模型 ID。
- 这份片段面向**官方 OpenAI API**。GPT-6.3 Astra 的上下文窗口为
  `1050000`，独立输入上限为 `922000`，最大输出为 `128000`。Chord
  使用显式输入上限，不会按上下文窗口推导出更大的输入预算。272K 是
  计价阈值，不是输入上限。
- 目录中的 GPT-5.6 / 6 / 6.1 Codex 绑定使用 `1050000` 总窗口和 `128000` 最大输出，
  不另设独立输入上限；GPT-6.2 另有 `922000` 输入上限。未声明输入上限时，Chord 同样按输出预算推导可用输入
  （见下方 [OpenAI Codex preset](#openai-codex-preset)）。
- GPT-6.3 Astra 支持的 API reasoning effort 为 `low`、`medium`、`high`、
  `xhigh` 和 `max`；可用 `openai/gpt-6.3-astra@xhigh` 这样的 ref 选择已配置 variant。
- Responses 在启用 reasoning 时默认使用 `reasoning.summary: auto`；如需明确关闭，请配置为 `none`。
- `preset: codex` provider 也可以使用 `max`；是否接受该 effort 由具体模型 / 后端决定。

GPT-6.3 Astra 的模型限制和 reasoning 档位已根据其
[OpenAI API 模型文档](https://developers.openai.com/api/docs/models/gpt-6.3-astra)核对。
下方 Codex 绑定则根据当前 Codex 模型目录核对。中转的实际配额可能更小，应以上游公布的模型目录为准。

按这个顺序理解模型限制：

1. `limit.context` 是总窗口。对大多数模型，只要「输入 + 请求输出」放得进这个数字即可。
2. `limit.input` 只在 provider 还单独列出输入上限时才需要。如果省略，Chord 按 `limit.context` 减去客户端计划输出预算推导输入预算（正数 `limit.output` 会约束 `max_output_tokens`，后者默认 `64000`）。显式声明的 `limit.input` 始终按原值使用，不要把 `context - output` 的结果填成独立输入上限。
3. `limit.output` 是模型的最大输出能力。Chord 默认 `max_output_tokens` 为 `64000`，因此在按可用上下文继续收缩前，实际请求上限为 `min(64000, limit.output)`。如需不同的全局上限，请显式设置 `max_output_tokens`。若某模型实际输出能力低于 `64000` 且未配置 `limit.output`，在服务端校验 `max_tokens` 的后端会直接拒绝这类请求，请为该模型声明 `limit.output`，或调低全局 `max_output_tokens`。

Responses 和 Chat Completions 服务商的 `parallel_tool_calls` 默认都是 `true`。只有后端或工作流要求串行工具调用时，才在服务商、模型或变体上设为 `false`。部分网关要求特定客户端标识时，还可以配置服务商级 `user_agent`。

Provider 的认证头会与 `type` 分开推断；如果某个兼容 endpoint 要求不同的凭据 header，也可以用 `auth_scheme` 手动覆盖：

- `type: messages` → 默认 `auth_scheme: anthropic-api-key`（发送 `x-api-key`）
- `type: responses` → 默认 `auth_scheme: bearer`（发送 `Authorization: Bearer`）
- `type: chat-completions` → 默认 `auth_scheme: bearer`

Azure OpenAI Responses endpoint 用普通 `type: responses` provider 配置：`auth_scheme: api-key`、`store: true`，并用 `compat.request_overrides.headers` 置 `null` 移除 Codex 身份 header（见下文）。

支持的 `auth_scheme` 取值有：

- `anthropic-api-key`
- `bearer`
- `api-key`

只有当 endpoint 的认证要求和 Chord 默认传输策略不一致时，才需要显式覆盖。例如，有些 `/messages` 兼容接口虽然走 Anthropic 风格的请求体，却要求 `Authorization: Bearer`，而不是 `x-api-key`。这时保留原有 `type`，只设置 `auth_scheme: bearer` 即可。

对于 Anthropic 受限开放的 1M 上下文能力，Chord 只会在模型声明至少 1M token 窗口时启用：优先读取 `limit.input`，否则读取 `limit.context`。窗口较小的模型不会收到相应 beta header。超过 200K token 时，服务商可能采用不同的权限要求和计价方式。

`store` 控制 Responses 后端是否在服务端保留请求和响应。默认值都是 `false`。只有后端明确要求服务端留存、且你接受相应数据保留影响时才启用。不要为 `preset: codex` 开启；官方 Codex OAuth 端点会拒绝 `store: true`。

### OpenAI Codex preset

用模型池引用继承目录中的模型限额：

```yaml
providers:
  codex:
    preset: codex
model_pools:
  default:
    - codex/gpt-6.2-sol
    - codex/gpt-6.2-astra
```

这些绑定继承 `1050000` 总窗口、`922000` 的独立输入上限和 `128000` 最大输出。Chord 规划的输入预算为 `922000`：已公布的输入上限优先于用默认 `64000` 输出预算推算出的 `986000`。模型事实、来源与价格适用范围发布在 [chord-models](https://github.com/keakon/chord-models) 仓库。

`preset: codex` 可使用 `auth.yaml` 中的 OpenAI / ChatGPT OAuth 凭据。OAuth 条目通常是 mapping：

```yaml
codex:
  - refresh: rfr_...
    access: eyJ...
    expires: 1774009702606
    account_id: acc_...      # 可选；workspace/account 账号才一定有
    account_user_id: u_...__acc_... # 可选；缺失时后台解析/补齐
    email: user@example.com  # 可选
```

`account_id` 不是所有 ChatGPT 账号都有。个人 Plus/Pro 账号的 access token 可能只包含 `user_id`，不包含 `chatgpt_account_id`；这类账号仍会作为普通 OAuth access token 使用，请求时不会发送 `ChatGPT-Account-ID` header。依赖 workspace/account id 的增强能力（例如 Codex usage / rate limit polling）会跳过这些账号，直到后台解析或配置中提供了 account id。

为支持大量账号池，Chord 启动时不会同步解析每个 OAuth JWT，也不会因为某个 access token 缺 `account_id` 阻塞 provider 初始化。启动路径只读取 `auth.yaml` 中已经显式写出的 metadata；缺失的 `account_user_id`、`account_id`、`email`、`expires` 会在 provider 建立后后台解析并尽量回填。若手动转换 Codex / sub2api / 其他登录结果，建议保留能拿到的 `account_id`、`account_user_id` 和 `email`，但它们不是启动必填项。

### Azure OpenAI Responses

Azure OpenAI Responses endpoint 用普通 `type: responses` provider 配置：`auth_scheme: api-key`、`store: true`。要省略 Codex 流式身份 header，可在 `compat.request_overrides.headers` 中将对应值置为 `null`：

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

Azure v1 Responses endpoint 可以直接使用 `/openai/v1/responses`；只有需要固定或启用特定版本（例如 `preview`）时，才在 `api_url` 中添加 `api-version`。Azure API key 写在 `auth.yaml` 的同名 provider 下：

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

Gemini 的 `api_url` 配置为原生 API 版本根，如 `https://generativelanguage.googleapis.com/v1beta/`，供对话和生图共用。Chord 从 `/v1beta`、`/v1alpha` 或 Google 官方 `/v1` 地址识别 `type: generate-content`，可省略 `type`；代理使用 `/v1` 时需显式设置类型。不要附加 `models`、模型名或操作名，Chord 会为对话追加 `/models/{model}:streamGenerateContent?alt=sse`，为生图追加 `/models/{model}:generateContent`。`models` 下的 key（如 `gemini-3.8-flash`）即为发送给 Gemini 的模型 ID。

Gemini 4 Argon 支持 `low`、`medium` 和 `high` 思考档位，不支持 `minimal`。将档位定义在 `variants` 中，通过 `gemini/gemini-4-argon@high` 等模型引用选择；不带变体时使用端点默认值。不要同时设置 `thinking.budget` 和 `thinking.level`。它的输入、思考和输出共享 1,048,576 token 窗口，官方 `gemini` 绑定将当前流式请求的 `limit.output` 限制为 65,536。启用 `compat.generate_content.automatic_continuation: true` 后可跨请求续传；需要同时设置总输出预算和模型输出上限。接入命令与目录 tag 见[Gemini 4 Argon](./model-configs_CN.md#gemini-4-argon)。

Gemini 的 thinking 参数与其他 provider 一样统一放在 `thinking` 下（不使用 `gemini_thinking` 之类的专有键）：

- `thinking.budget` → `generationConfig.thinkingConfig.thinkingBudget`
  - Gemini：✅ 使用
  - Anthropic：⚠️ 仅在 `thinking.type: enabled` 时用于预算模式
  - OpenAI：❌ 忽略
- `thinking.include_thoughts` → `generationConfig.thinkingConfig.includeThoughts`
  - Gemini：✅ 使用
  - Anthropic / OpenAI：❌ 忽略
- `thinking.level` → `generationConfig.thinkingConfig.thinkingLevel`（`minimal|low|medium|high`，Gemini 3+；并非所有模型都支持 `minimal`）
  - Gemini 3+：✅ 使用
  - Gemini 2.x / Anthropic / OpenAI：❌ 忽略

示例：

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

省略 `type` 时，Chord 按以下规则自动推断：

- `preset: codex` → `responses`
- `api_url` 的 path 以 `/responses` 结尾 → `responses`
- `api_url` 的 path 以 `/chat/completions` 结尾 → `chat-completions`
- `api_url` 的 path 以 `/messages` 结尾 → `messages`
- `api_url` 的 path 以 `/v1beta`、`/v1alpha` 结尾，或 Google 官方 `/v1` 根地址 → `generate-content`

不匹配以上规则时，需显式设置 `type`。

## 内置模型目录

Chord 内置一份版本化目录，收录编程模型事实、官方 API 接入信息，以及托管 preset（`openai`、`anthropic`、`gemini`、`codex`）的端点契约。目录随二进制分发，只读且完全离线：不会访问网络，也永远不会覆盖你写下的内容。

先运行一条命令：

```bash
chord config add
```

不带参数时，先列出托管 preset 和这些 preset 下已配置的 provider，再列出该 preset 已验证服务的 wire 模型，随后进入常规引导。已知目录 ID 可直接执行 `chord config add openai/gpt-6.2-sol`。`add` 可以直接创建首次配置，按官方文档填写 API 地址、请求模型名和密钥环境变量，并提示你设置哪个变量。目录不会保存或复制 API 密钥。已有 provider 会继续使用原地址和凭据。OAuth 模型还需执行提示中的 `chord auth <provider>` 登录。

`add` 会把解析后的模型参数写入 `config.yaml`，并设置 `catalog: false`。限额、模态、模型行为、命名变体和目录中的字段发送规则均显式保存，已有配置值仍然优先。后续刷新目录不会改变这些参数。端点价格需在 `cost` 中填写；命令会保留已有费用配置。

官方接入信息只用于生成配置，不表示已完成真实请求验证，也不提供端点专用的推理档位或字段发送规则。需要业务空间地址、自部署地址的模型仍需显式传入 `--url`；自定义请求模型名可用 `--catalog <vendor/model>` 借用事实。完整来源、发布日期、价格适用范围和刷新得到的候选发布在 [chord-models](https://github.com/keakon/chord-models) 仓库；候选不会填充运行默认值。获取目录更新请执行 `chord config refresh-catalog`，普通添加操作都可离线完成。

托管 preset 代表一份已核验的端点契约。provider 使用托管 preset 时，Chord 只在字段留空处填充 `type`、`api_url` 和 `auth_scheme`——你显式写的值始终优先；与契约冲突的取值（例如 preset 不使用的 `auth_scheme`，或非 OAuth preset 上的 `token_url`）会被判为配置错误。如果要把 provider 指向其他端点，删除 `preset` 并显式配置端点即可。

手写配置可以在运行时使用目录补齐。`provider` 使用托管 `preset` 时，未设置 `catalog: false` 的模型会获得尚未声明的事实：

- `limit.context`、`limit.input`、`limit.output` 和 reasoning `variants` 只在所有配置层都未声明时填充。用显式 null 清空的块保持清空，不会被目录重新填上。
- 被 `model_pools` 引用但从未定义的模型会按目录整体创建，引用目录里的模型无需手工抄写限额。
- 默认只按 preset 下的精确 wire model ID 匹配；自定义 wire 名称可在模型下用 `catalog: openai/gpt-6.2-sol` 显式绑定稳定目录 ID，`catalog: false` 则关闭该模型的全部目录填充。

目录只填充实际核验过的事实；未知事实（例如价格）保持缺席，不做猜测。事实条目附带核验来源与核验日期。

无 `preset` 的自定义端点也可显式写 `catalog: openai/gpt-6.2-sol`，继承目录中的限额、输入模态和上下文压缩建议。协议匹配时，还会继承目录已有的模型行为、`compat`、命名变体和 Responses 字段发送规则；地址、凭据和传输设置仍由 `provider` 配置决定。模型支持的推理档位不会自动变成 `@variant`，命名变体必须由目录绑定或显式配置定义，见[目录配方包含什么](./model-configs_CN.md#目录配方包含什么)。不存在的目录 ID 会报错。当前模型使用的结构错误会阻止启动或切换；未选中的次要池问题会进入启动提示，可用 `chord doctor config` 查询。

在托管 preset 上，显式的 `compat.responses.send_*` 覆盖仍按来源矩阵生效；但若绑定已核验该端点从不接受该字段，`chord doctor config` 会将其报为错误——覆盖仍会发送、该模型的请求会失败——而不是静默丢弃你的取值。

### 凭据

在 `auth.yaml` 中完全没有声明凭据来源的 provider，会回退到其 preset 的默认环境变量（`OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`GEMINI_API_KEY`）。已有声明但当前不可用的来源——未设置的 `$VAR`、显式空列表、空字符串——仍视为已声明，不会触发回退；已显式配置的账号保持既有选择语义。

### 查看目录

目录数据发布在公开的 [chord-models](https://github.com/keakon/chord-models) 仓库：端点契约、带来源与核验日期的模型事实，以及 reasoning 档位。不带参数的 `chord config add` 可以浏览托管 preset 及其已验证的 wire 模型；`chord doctor config` 会给出当前生效的是哪份快照。两者都离线使用内嵌快照。

## Thinking 附加翻译

如果你的模型会输出英文 thinking / reasoning，而你希望在界面中附加中文译文，可启用 `thinking_translation`：

```yaml
model_pools:
  translation:
    - openai/gpt-5.4-mini

thinking_translation:
  target_language: zh-Hans
  model_pool: translation
  max_chars: 1000
```

要点：

- 只翻译 **thinking / reasoning**，不翻译 assistant 正文。译文附加在对应 thinking 卡片下方，使用中性的 `Translated · <target_language>` 分隔标题，保留 Markdown / 代码高亮，不会写回模型上下文。
- `target_language` 和 `model_pool` 都是必填，缺失任一项时该能力不会启用。`model_pool` 必须指向一个顶层 `model_pools` 条目，建议单独配置低成本翻译池。该池可包含多个 `provider/model[@variant]` ref；翻译会按顺序执行**单轮 fallback**：候选失败（含网络/5xx/超时）、返回为空、明显截断或不是目标语言时，都会切到下一个候选。
- `max_chars`（默认 `1000`）限制送去翻译的 thinking 预览长度，只翻译开头 `max_chars` 个字符，超出部分不会出现在翻译卡片中。追求更低延迟/成本可设为 `500`，希望译文更完整可调大。
- 某个 thinking block 临时失败只会跳过该 block，不会阻塞后续 thinking 翻译，也不会影响主回答。provider 底层传输超时（默认一分钟级别）仍然生效，卡住的模型 / key 可以失败切换，同时模型池仍有机会完整运行。
- 译文持久化到会话目录的 `thinking_translations.json`，恢复同一 session 时直接复用。同一个 thinking block 最多翻译一次：之后修改 `thinking_translation.target_language` 也不会重新翻译已存在的块。

更完整的字段说明见下文配置参考。

## auth.yaml

`auth.yaml` 的 key 名需与 `config.yaml` 中的 provider 名称对应：

首次向导可以帮你创建这个文件。它既支持字面 API key，也支持 `$ENV_VAR` 占位符。

```yaml
anthropic:
  - "$ANTHROPIC_API_KEY"

openai:
  - "$OPENAI_API_KEY"
```

可配置多个 key 作为轮换或备用。

对于 `preset: codex` 的 OAuth provider，Chord 把高频变化的运行时状态（额度快照、重置时间、最近 warm-up 时间、共享 OAuth 状态缓存）写入 `auth.state.json`，避免频繁改写 `auth.yaml`。

这样拆分是有意为之：

- `auth.yaml` 仍是用户可编辑的凭据与稳定 OAuth 字段来源，例如 `refresh`、`access`、`expires`、`account_id`、`email`；Chord 重写文件时会省略空 OAuth 字段，OAuth `status` 不属于 `auth.yaml`；
- `auth.state.json` 是机器维护的共享运行时状态。普通条目在每个 provider 下直接以 `account_user_id` 为 key；quota / reset 更新，以及 `expired`、`deactivated`、`invalidated` 这类账号状态，不会在用户可能同时编辑 `auth.yaml` 时频繁改写该文件。尚不知道账号的 refresh-only 凭据可临时使用 `refresh_sha256:<digest>` state 条目，直到首次成功 refresh 后回填 `account_user_id`。`chord auth state clean` 会移除没有对应 `auth.yaml` OAuth 凭据的孤儿状态，以及无法识别的旧 state key 格式。

对带 `access` 的 OAuth 凭据来说，access token 必须能解析出 account 与 user/account-user claim。如果 `auth.yaml` 已有 `account_id`，token 中的账号 ID 必须一致；否则该 access token 会被视为账号不匹配而拒绝。Chord 也支持只包含 `refresh`、没有 `access` 的 OAuth 条目，并会在首次使用时刷新；成功刷新后会解析 `account_id` 并把运行时状态切换到 `account_user_id` key。如果在账号未知前 refresh 发生不可恢复失败，Chord 会在 `refresh_sha256:<digest>` 下记录无效状态，之后由用户执行 `chord auth state clean` 清理该不可用凭据。既没有 `access` 也没有 `refresh` 的 OAuth 条目不可用。

`expires` 是 access token 的 Unix 毫秒过期时间。如果 `access` 是带 `exp` claim 的 JWT，Chord 会优先使用该值作为更准确的过期元数据，并可将得到的过期时间缓存到 `auth.state.json`，但不会在 state 文件里保存 access token。缺失或本地已过期的 `expires` 不会单独把 OAuth slot 标记为 `expired` 或不健康。Chord 仍会先尝试已有的 access token，只有在认证失败后，才会在可恢复时刷新凭据，或者在无法恢复时标记为 expired。

典型的 `auth.state.json` 内容如下：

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

`status` 字段只在 `auth.state.json` 中权威生效。access token 已不可用且凭据无法刷新时，Chord 会写入 `expired`（包括 refresh token 缺失、无效、过期或已被复用），服务端报告账号停用 / 封禁时写入 `deactivated`，账号需要重新认证时写入 `invalidated`。任意非空状态都会让该 OAuth slot 不再被选择，直到清理或替换凭据。

这些 Codex 缓存字段是跨重启保留的调度与展示提示，不是硬封禁：

- 会帮助启动后 / 首次选号时优先选择更可能仍有额度的账号；
- 会让切 key 时先显示上次缓存的额度快照，再等待新 warm-up 覆盖；
- **不会**仅凭字段本身就让账号绝对不可选；
- 真正的硬封禁仍来自已确认的请求失败和运行时 cooldown 状态。

## auth.yaml 中的环境变量

`auth.yaml` 的标量 API key 值支持环境变量展开：

```yaml
anthropic:
  - "$ANTHROPIC_API_KEY"

openai:
  - "${OPENAI_API_KEY}"
```

标量字符串以 `$` 开头时触发展开。未设置的环境变量会展开为空字符串并被过滤，除非 YAML 值本身就是字面空字符串。该展开仅适用于 `auth.yaml` 凭据，`config.yaml` 的字段不会自动展开。

确实需要空 API key 时，请显式写字面空字符串：

```yaml
local-provider:
  - ""
```

不要依赖未设置的环境变量来表示空 key：未设置的 `$ENV_VAR` 会被视为缺失凭据而过滤掉。

## Provider key 选择

Chord 支持多个 API key / OAuth 账号时的两层选择策略：`key_rotation` 决定何时重新选 key，`key_order` 决定在候选 key 中如何选择。

- `key_rotation: on_failure`（默认）：尽量固定使用当前 key，只有失败、冷却或不可用时才切换。
- `key_rotation: per_request`：每次请求前都重新选择 key，适合多个独立 key 做负载均衡。
- `key_order: sequential`（默认的非 Codex 行为）：按可用 key 的稳定顺序选择，通常接近「最久未使用优先」。
- `key_order: random`：在可用 key 中随机挑选。
- `key_order: smart`：仅 Codex provider 支持。会优先健康、额度更充足、reset 更近的 OAuth 账号。

`key_rotation` 只轮换 credential / API key，不会轮换模型；模型选择仍由 model pool 的 sticky cursor 和 fallback 逻辑控制。

在 loop 模式下，Chord 仍尊重用户显式配置的 `key_rotation` / `key_order`。如果希望 Codex 长任务保持 transport / cache 连续性，建议保留默认 `key_rotation: on_failure`；如果希望多账号分摊额度，则可显式启用 `per_request`。

## OAuth 登录

当前仅配置了 `preset: codex` 的 provider 支持 OAuth。

对 Codex provider，建议只写 `preset: codex` 和模型配置，不要手动覆盖 `api_url`、`token_url`、`client_id`、`type`、`store`、`responses_websocket` 或 `supported_service_tiers` 等由 preset 管理的字段。Codex preset 会自动选择官方 OAuth transport、Responses endpoint、WebSocket / cache 默认值、额度轮询、smart key 排序和 service-tier 能力。它不定义另一套 HTTP 请求体，也不会强制伪装成 Codex User-Agent；非 Codex 的 `type: responses` provider 也使用上面那套 Responses 请求形态，所有 provider 默认仍发送 `User-Agent: chord/<version>`。需要显式 tier 矩阵时使用 `supported_service_tiers`。

Codex OAuth 账号的选择由 [Provider key 选择](#provider-key-选择) 中的 `key_rotation` / `key_order` 控制。Codex 默认使用 `key_order: smart`，会结合额度快照、soft cooldown 和 reset 时间选择更合适的账号。

`smart` 会在可选 Codex OAuth 账号之间优先：

- 缓存快照中没有任何受跟踪窗口达到 `100%` 使用率的账号；`100%` 窗口只会被放到最后尝试，不会仅凭快照硬封禁；
- 短窗口（例如 5h primary window）仍有剩余额度的账号，并优先选择 primary reset 更近的账号，以免快过期额度被浪费；
- 然后考虑长窗口（例如 1w secondary window）仍有剩余额度的账号，同样优先选择 secondary reset 更近的账号；
- 可比较窗口的 reset 时间相同时，再选择剩余额度更高的账号；
- 如果没有更优信息，仍会回退尝试未知或缓存较旧的账号。

当 Codex client 变为活跃状态后，Chord 还可能在后台探测其他 OAuth slot，以刷新缓存的 headroom 快照。这个 warm-up 是 best-effort、低并发的，会在活跃 client 被替换时取消，并且只刷新缓存额度状态；usage probe 的认证失败不会把 OAuth 凭据标记为不可用。

warm-up 本身也会参考共享状态优先级：

- 从未在共享状态里 warm-up 过的账号优先；
- 缓存较旧的账号优先于最近刚刷新的账号；
- warm-up 或轮询拿到更新后的快照后，会写回 `auth.state.json`，其他进程会在下次读取选 key 或额度状态时按需吸收这些更新。

```bash
# 自动选择已配置的 codex provider
chord auth

# 显式指定 provider
chord auth codex

# 无桌面环境 / SSH
chord auth codex --device-code
```

## 模型池

Chord 通过命名模型池选择当前使用的模型。每个池条目建议写成完整的 `provider/model[@variant]`，这样 provider endpoint、认证、协议以及 variant tuning 都是明确的。

模型池在 `config.yaml`（全局或项目级）中定义；agent 配置可以引用池名来限制可用池，但不允许在 agent 中内联定义池。

### 在 config.yaml 中定义 model_pools

```yaml
# ~/.config/chord/config.yaml 或 .chord/config.yaml
model_pools:
  thinking:
    - anthropic/claude-opus-5
    - openai/gpt-5.5
  non-thinking:
    - anthropic/claude-sonnet-4
```

项目级 `.chord/config.yaml` 的 `model_pools` 会合并到全局配置中（同名覆盖）。

### 在 agent 中引用池名（可选）

Agent 可以不设置 `model_pools`。省略时，该 agent 可使用合并后的
`config.yaml` 顶层 `model_pools` 中的所有池，并按池名的字母顺序排序。只有在需要限制该 agent 可用池，或自定义 fallback 顺序时，才需要设置 `model_pools: [...]`。

```yaml
# ~/.config/chord/agents/builder.yaml 或 .chord/agents/builder.yaml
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

未显式选择模型池时，Chord 会回退到该 agent 的第一个可用池：配置了 `model_pools: [...]` 时取列表中的第一个，否则使用按字母顺序排序后的第一个顶层池。`/models --agent` 可为 SubAgent 角色设置后续新任务的默认池。

运行时通过 `/models` 切换当前视图对象的池。main 视图仍作用于当前主角色，按项目持久化并在重启后保留，切换语义也保持不变。聚焦普通 SubAgent 时，只修改该持久任务的池，不会等待主请求或其他 SubAgent。

该任务的下次 LLM 请求会使用新池的完整 fallback 链，即使当前选中的 `provider/model` 同时存在于两个池中；已发起的请求仍使用开始时的快照。任务停放期间也可切换，恢复后仍保留选择。工作流固定的模型池不可覆盖；外部后端和已结算任务不可切换。`/models --agent <name> <pool>` 为该 SubAgent 角色的后续新任务设置默认池，已有任务保留各自选择。

`MainAgent` 忙碌时收到的用户消息会排队，等到安全的请求边界再处理。请求边界包括普通请求起始、`key` 冷却或退避结束后的重试轮首次尝试，以及转向下一个备用模型的尝试。Chord 会先把此时已经排队的消息写入对话，再随这次请求一并发送。已经发出的服务商请求不会被改写；同一轮内轮换 `key` 时不会插入消息；尝试开始后才到达的消息继续等待下一个请求边界。

正常退出时，仍排在下一次请求队列里的消息会写入对话历史；恢复会话后，它们会随你的下一次请求发送，而不是丢失。异常退出留下的消息仍保存在持久队列里，恢复后显示为待处理输入。

## 用 YAML anchor 复用协议模板

`model_templates` 是专用于 YAML 锚点的顶层容器，不参与运行配置解析；可以在其中使用 YAML
anchor 和 merge key。Chord 会忽略容器本身，只读取 `providers` 下展开后的
模型配置。anchor 只在各自文件内有效：全局与项目文件不共享 anchor，项目配置可以在同一文件内定义并使用自己的
`model_templates` anchor，但引用不了全局配置里的 anchor，顶层键本身也不参与合并。

merge key（`<<:`）把被引用映射**按键级别**复制进当前条目，冲突时当前条目
胜出：

- 标量字段（`reasoning.effort`、`compaction` 比例）直接替换继承值。
- 嵌套对象是**整块替换**，不是逐字段合并：在已声明
  `limit: {context: 1000000, output: 128000}` 的模板上覆盖
  `limit: {context: 1050000}`，会悄悄丢掉继承的 `output`。凡是覆盖嵌套
  对象（`limit`、`cost`、`compaction`、`variants` 条目、`modalities`……）
  都要写全整块。
- 链式继承同理（`gpt-5.6-luna: &gpt-5-6-luna {<<: *gpt-5-6-base}`）：
  越深层的条目按整个 key 胜出。
- 无法「撤销」祖先模板声明的字段：要么用具体值覆盖，要么不再引用该模板。
  `compaction.threshold: 0` 与 `compaction.reminder: -1` 是例外，用来显式
  关闭这两个行为。

本页只介绍协议和字段语义。当前模型限制、价格以及 GPT / Claude / Gemini /
模型怎么接入、配置怎么保持不过期，见[模型配置](./model-configs_CN.md)。

```yaml
model_templates:
  chat-thinking: &chat-thinking
    limit:
      context: 200000
      output: 64000
    compat:
      # DeepSeek 与 GLM Chat API 使用 max_tokens，而不是 OpenAI reasoning
      # 模型默认使用的 max_completion_tokens。
      request_overrides:
        rename_body_fields:
          max_completion_tokens: max_tokens
        body:
          # 「Chat Completions 网关背后的 thinking」（model-configs_CN.md）里列出的
          # 模型家族会自动写入这个对象；这里的 override 覆盖其他后端，也用于补充
          # 同一对象里的家族特有字段（如 GLM 的 clear_thinking）。
          thinking:
            type: enabled
      # 回放原生 reasoning_content，并把其他 wire family 的可移植可见
      # reasoning 映射为 reasoning_content，同时不注入请求字段。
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
      # 除非兼容接口自己的文档明确要求，否则不要发送 Anthropic beta header。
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

模型字段语义：

- `limit.context`：provider 公布的总请求窗口。如果省略该字段且同时配置了
  正数的 `limit.input` 和 `limit.output`，Chord 会按 `input + output` 推导；
  显式配置的 `context` 始终优先。
- `limit.input`：provider 单独公布的输入上限。显式声明的值始终按原值使用，
  即使与 `limit.output` 在窗口内不满足加和关系（`input + output` 超过
  `context`）也不收敛。省略时，Chord 按 `limit.context` 减去客户端计划
  输出预算（`max_output_tokens`，默认 `64000`，受正数 `limit.output`
  约束）推导输入预算。即使模型的最大输出等于整个上下文窗口，也不会
  占满输入预算。例如 1M 总窗口预留 64K 请求输出后，输入预算为 936K。
  此计算不会改变显式 `limit.input`。该预留量是本地规划预算，不代表服务端
  强制执行的输出上限：Responses 默认不发送 `max_output_tokens`，只有
  `compat.responses.send_max_output_tokens: true` 才会发送该字段。
- `limit.output`：模型输出能力上限。Chord 根据全局 `max_output_tokens`
  和总窗口剩余空间计算输出预算；只有发送输出限制字段的协议才会将该上限传给服务端。
- `reasoning.effort`：推理深度。Chord 不做本地白名单校验，provider 支持的
  取值原样到达上游；Responses 线路发送前还会额外规范化空格和大小写。
  - Chat Completions 发送顶层 `reasoning_effort`。
  - Responses 发送 `reasoning.effort` 和可选的 `reasoning.summary`。
- `reasoning.effort_map`：把规范 effort 值映射成 provider 实际接受的 wire
  值，例如网关用 `max` 表达 Chord 的 `high` 时配置 `{high: max}`。映射作用
  于最终解析后的 effort；variant 级别的 map 会替换该 variant 的模型级 map。
- `reasoning.summary`：Responses 推理摘要请求。Chord 支持 `auto`、
  `concise`、`detailed`、`none`；启用 reasoning 时，省略该字段会默认使用
  `auto`，以便跨 provider 回放时保留可移植的摘要文本；配置 `none` 可明确退出。
- `thinking`：Messages 兼容的扩展思考配置。`type: adaptive` 可与
  `thinking.effort` 组合，Chord 会将 effort 发送为 `output_config.effort`。
- `text.verbosity`：可选的 OpenAI 兼容可见文本详细程度提示。
- `variants`：命名模型参数覆盖，可用 `provider/model@high` 选择。
- `cost`：可选的每百万 token 美元成本估算，可包含输入 / 输出、缓存价格、
  service tier 倍数和长上下文价格阶梯。
- `modalities.input`：支持的输入类型：`text`、`image`、`pdf`。
- `supported_service_tiers`：支持的非 standard tier，例如 `fast`、`ultrafast`、`slow`；
  价格倍数需要在 `cost` 中单独配置。`ultrafast` 只能显式启用，不属于任何 preset 默认值。

兼容字段：

- `compat.request_overrides.body`：递归合并任意 JSON 到最终协议请求中。
  值为 `null` 时删除对应字段。对于 Responses，Chord 的系统提示仍作为
  developer input 项；非 `null` 的显式 `body.instructions` 覆盖会额外添加顶层
  字段，而不是替换该提示。
- `compat.request_overrides.rename_body_fields`：重命名最终请求字段，同时保留
  Chord 动态计算的值，例如 `max_completion_tokens: max_tokens`。
- `compat.request_overrides.headers`：设置任意请求 header。值为 `null` 时
  删除 Chord 默认 header，例如兼容 Messages endpoint 使用
  `anthropic-beta: null`。
- `compat.reasoning_continuity.mode`：
  - `none`：不回放 provider 专属的可见 reasoning。
  - `openai_visible`：在 Chat Completions 工具循环中原样回放 assistant 的
    `reasoning_content`，并把其他 wire family 的可移植可见 reasoning 转成 `reasoning_content`。它不注入请求字段；字段差异由 `request_overrides.body` 配置。首次尝试时，Chord 仍会把 chat 原生 reasoning 乐观回放给任何 Chat Completions 目标（包括跨 provider），因此 Kimi K2.6/K2.7→K3 这类官方支持的同 provider 升级和同模型跨 provider fallback 都能保留连续性。

    目标拒绝该请求后，Chord 会对该 target 降级，但在严格级别之前仍尽量保留结构化工具事实。在 `openai_visible` 的 Responses 目标上，如果 thinking 模式要求回放的函数调用回合携带 reasoning，Chord 会先回放可用的原生明文 `reasoning_text`；跨 provider 切换模型导致原生 reasoning 丢失时，后端拒绝后 Chord 会把对应工具轨迹降级为文本历史记录，续跑不再依赖缺失的 reasoning。对第三方 OpenAI 兼容网关，Chord 始终使用配置中的 endpoint，不会重定向到 DeepSeek 官方 `/beta` endpoint。reasoning-only 输出截断时，Chord 可能在同一 endpoint 上执行有上限的 request-only reasoning 回放；网关拒绝后会退回普通恢复提示。
  - `anthropic_unsigned`：仅用于已验证的 Messages 兼容模型，例如返回无
    Claude signature 的可见 `thinking` 的 DeepSeek/GLM endpoint。无签名
    thinking 首次只对同 provider/model 原生回放；对兼容 target，其他
    wire family 的可移植可见 reasoning 会转成无签名 `thinking` block，
    而不会注入 assistant 正文。
  - Responses、Claude 签名 Messages 和 Gemini 其余情况使用协议原生连续性
    机制。Chord 只在 wire 和 provenance 允许时回放加密/签名 opaque 状态；
    跨不兼容协议时，只有存在结构化目标载体（`openai_visible` 或
    `anthropic_unsigned`）的可见 reasoning 才会被转换；否则直接丢弃。
    Chord 不会伪造 opaque 状态，也不会把 reasoning 注入普通 assistant
    正文。已完成工具事实会尽量转换为目标协议的结构化表示，只有目标拒绝
    该形状时才文本化。达到的降级级别按 target 记忆。
- `compat.reasoning_continuity.reasoning_replay`：控制 Chord 从已完成轮次（最后一条 user 消息之前）回放多少 reasoning。DeepSeek Chat/Messages 固定保留完整思考历史；其他目标默认 `current_turn` 剥离已完成轮次，`all` 原样回放，`none` 连当前轮一起剥离。

  默认剥离是为了控制请求体积。Anthropic 会在服务端过滤历史轮的 thinking 块，只为模型实际看到的块计费，省掉它们不花冤枉钱；原样回放历史的端点会为保留的每个 token 计费，所以下面那些契约要显式选 `all`。这条策略覆盖所有 reasoning 载荷——明文 `reasoning_content`、无签名 `thinking` block，以及 provider 绑定的原生思考（Claude 签名块、Responses reasoning items、Gemini thought 签名）——工具轨迹（调用与结果的配对）始终保留。

  目标契约要求完整 assistant 历史时设置 `all`（Kimi K3 及 `keep: all` 系列、Qwen `preserve_thinking`、GLM `clear_thinking: false`、小米 MiMo；DeepSeek Chat/Messages 不设也会保留），历史 reasoning 会原样回放并在每次请求中计费。`none` 只在确认过端点能接受「没有当前轮 reasoning」的请求时才设置。当前轮的 reasoning（最后一条 user 消息之后，含工具循环）在其余情况下都原样回传。

  Anthropic 还会把每个 thinking block 绑定到生成它的对话前缀：当历史改写使该绑定失效、API 以 invalid-signature 拒绝回放时，Chord 会丢弃 thinking block 重试一次，并保留该轮正文和已完成的工具事实。请求级 turn overlay（每轮注入的 `<system-reminder>` 提示）不算作用户消息边界，因此追加在对话尾部的 overlay 不会把「已完成轮次」的边界推到当前轮之后，也就不会剥离当前工具链中后端真正消费的 reasoning。
- `compat.forced_tool_choice.suppress_in_thinking`：reasoning/thinking 启用
  时，把 loop 强制的 `tool_choice: required` 降级为后端默认选择。只有
  OpenAI 兼容端点明确拒绝 thinking 模式下的 forced tool choice 时才开启；
  普通工具可用性和自动工具选择不受影响。
- `compat.forced_tool_choice.auto_only`：无条件把任何非 `auto` 的 `tool_choice`
  降级为后端默认选择。适用于只支持 `tool_choice: "auto"`、对 `required`/
  `none`/指定工具名返回 400 的后端；自动工具选择不受影响。Chat Completions、
  Messages、Gemini 会省略该字段；Responses 仍会显式发送 `tool_choice: "auto"`，
  除非把 `compat.responses.send_tool_choice` 设为 false。
- `compat.thinking_toolcall`：为把工具调用编码进可见 reasoning 文本的网关
  启用专用解析器。只有网关明确要求时才开启。

Provider 级 `compat` 是默认值；模型级 `compat` 可以覆盖单个模型。

请求 override 会在 Chord 构造完协议请求后应用于 HTTP 传输。如果 Responses
provider 配置了 override，该请求会停用 WebSocket 传输并改走
HTTP，确保最终 JSON patch 生效。

## 项目级配置

项目需要特定默认值时，在项目根目录创建：

```text
.chord/config.yaml
```

常见用途：配置该项目的 LSP / MCP / Hooks / Skills。权限规则不是 `config.yaml` 的字段，项目级权限写在 `.chord/agents/<role>.yaml`，见 [Agent 配置](#agent-配置)。

### 项目配置信任门禁

只有当项目层的改动可能启动进程、把请求或凭据发往项目指定的目的地，或让角色不经确认就执行操作时，Chord 才会要求确认。发现阶段会把项目声明与「不应用项目层时生效的配置」比较，基线是全局配置加上内置和全局角色。没有这类高危改动的项目层会静默生效：命令、skill、保存的 workflow，以及不超出现有副作用策略的代理都属于参考性内容，你仍可在使用时选择调用或拒绝；在你已配置的 provider 之间选择模型属于模型选择。这两类都无需提前批准。

需要确认的改动包括：

- MCP server、hooks、LSP server。它们会启动本地进程或连接远程服务；
- 项目新增的 provider，或改变已有 provider 的请求去向与发送内容：端点、OAuth 设置、preset、请求覆盖、兼容设置、客户端模拟、模型级图像或原生工具端点等字段。超时、重试、限流、key 轮转、压缩、User-Agent，以及模型的上下文限制、思考参数和费用元数据不需要确认；新增只设置这些字段的模型也不需要；
- 全局模型代理、provider 代理或 web_fetch 代理；
- 启用自动记忆抽取。之后 Chord 可能把符合条件的项目历史会话发送到 `memory.model_pool` 指定的池；未指定专用池时，会使用主代理当前的模型池；
- 改变 `worktree.root`。它决定新 checkout 的创建位置，也会作为容器参与路径权限匹配；
- 改变已启用托管工具的发送内容或执行方式：provider 声明、请求头等请求选项、执行设置或原生请求映射。确认提示会列出工具、受影响的目标以及变化类别，不展示原始声明或请求头值；
- 代理规则可以不经确认运行 `shell`、`write`、`edit`、`apply_patch`、`delete`、`NotebookEdit` 或 `web_fetch`，而对照角色对这些工具仍要求确认或拒绝。替换已有角色的项目代理与被替换的角色对照；新增代理与 `builder` 角色对照（包括你在全局对它的覆盖）。放宽其他工具，或把 deny 改成 ask，不需要确认，因为这些调用每次仍会先询问你；
- 代理自带 MCP server、新增外部 backend，或改变其 `command`、`launch_args`、`env`；委派该角色时会启动本地进程，角色的工具权限规则不约束这个进程本身。

池内目标及其顺序、上下文压缩、思考翻译、图像生成、记忆或托管工具所用的池，以及角色使用的池，都不需要确认。池内每个目标都必须指向已配置的 provider，而项目新增或改向的 provider 会单独被拦下确认。

无法解析的声明按高危处理，不会当成安全内容放行。需要确认时，提示只把高危改动按来源文件分组列出，并写明它带来的能力：MCP、hook 或 LSP 启动的程序、连接的端点，或角色不经确认即可运行的工具；无关声明不展示。选择“仅本次应用”会在不保存授权的情况下加载项目层，效果等同于 `--trust-project-config`。选择跳过，Chord 仍会按全局设置启动，但不加载项目的代理、命令、技能和设置。配置、代理定义和命令模板使用与评估、披露相同的捕获字节；发现之后的编辑不能把不同内容替换进当前启动。

仅本次授权后，如果项目声明在 worktree 设置期间发生变化，Chord 会展示重新评估的结果并再次确认。这次授权仍只对当前运行有效。如果无法评估变更，Chord 会跳过项目层。

项目声明读取上限为单文件 1 MiB、总量 16 MiB，包含技能正文和侧车文件。超过任一上限会立即停止发现并报错终止启动，错误附带文件路径。可拆分过大的声明、移除不用的声明，或用 `--skip-project-config` 按全局设置启动。这些上限不改变用户自有全局技能的加载方式。

授权会把当次批准的内容记录下来，以 `project-trust.json` 保存在 state 目录中（默认 `~/.local/state/chord/project-trust.json`，设置 `CHORD_STATE_DIR` 时为 `$CHORD_STATE_DIR/project-trust.json`）。选择「应用并记住」后，记录会保存这批声明文件以及每项高危改动的具体内容。之后文件发生变化时，只要每项高危改动仍与你批准的内容一致，Chord 就直接应用；出现新的高危改动，或已批准的改动被修改，才会再次询问，且只列出这些改动。再次批准会替换之前的批准，因此恢复成以前批准过的内容也会再次询问。低风险项目层不写授权记录，每次启动都会重新评估；因此后续引入高危改动，或全局基线的变化使同一 delta 升级为高危，仍会被拦下确认。在 linked worktree 或子目录里启动时，只有同一批文件仍然生效才复用授权；那里新出现的 skill 目录未经授权不会进入 skill 清单。

非交互入口（`chord headless`、ACP、`chord mcp login`，以及 `chord auth` 的 provider 登录与刷新流程）遇到未授权的高危项目层会拒绝应用并退出，同时给出处理说明。加 `--skip-project-config` 可以让这一次运行忽略项目层，加 `--trust-project-config` 可以在不保存授权的情况下应用当前文件。

`chord doctor config` 会显示授权状态、发现的来源和指纹；未经确认即应用的项目层会显示为「已应用（低风险，无需确认）」。`chord doctor config --revoke-project-trust` 撤销当前项目已记录的授权。门禁覆盖的是配置声明的内容，而不是仓库里的所有东西：会被执行的脚本、依赖和普通源码不在授权范围内，`AGENTS.md` 的目录指令和项目记忆也只作参考、不参与门禁。

## Provider 请求压缩

Provider 级别的 `compress` 选择上游 HTTP 请求体的压缩编码：`gzip`、`zstd` 或 `off`。不配置时按 provider preset 自己的选择走——`preset: codex` 像 Codex 客户端一样发送 `zstd` 压缩的请求体，其他 preset 按原文发送。它和上下文管理（compaction / reduction）是两回事：只影响请求传输编码，不会总结或移除对话历史。

```yaml
providers:
  openai:
    compress: gzip
  codex:
    preset: codex        # 默认发送 zstd 压缩请求体
  codex-proxy:
    preset: codex
    compress: off        # 这个代理不接受压缩请求体
```

`compress: off` 是把 preset 默认压缩关掉的唯一写法：省略 `compress` 表示“用 preset 默认值”。

Chord 仅在压缩能减小体积时才发送压缩请求体，否则按原文发送；压缩失败同样回退为原文并记日志。响应方向不受影响：仍然只声明并自己解压 gzip 响应。

> **Note:** 除 Codex preset 外，只在确定 provider 或网关接受压缩请求体时才设置 `compress`；`api.anthropic.com` 收 `gzip`（不收 `zstd`），多数 OpenAI-compatible 网关两者都不接受。

Provider / 模型请求默认用 `User-Agent: chord/<version>` 标识客户端。只有某个 provider 或网关要求特定值，才配置 provider 级 `user_agent`：

```yaml
providers:
  gateway:
    user_agent: RequiredGatewayClient/1.0
```

该配置也会影响对应 provider 的 Responses HTTP 请求、Codex OAuth 请求、Codex 用量轮询，以及 Responses WebSocket 握手。WebFetch 使用独立的 `web_fetch.user_agent`。

需要发送 Codex 风格 User-Agent 时，显式写入你抓到的 Codex 值，并在 Codex 客户端版本或终端环境变化后同步更新：

```yaml
providers:
  codex:
    preset: codex
    user_agent: "codex-tui/0.139.0 (Mac OS 15.3.2; arm64) ghostty/1.3.1 (codex-tui; 0.139.0)"
```

Chord 也能自己拼出这个头部，见 [客户端模拟](#客户端模拟)。

## 客户端模拟

Chord 可以在 wire 上以另一个 CLI 客户端的身份出现。顶层 `emulation` block 定义每个客户端的身份由什么组成，provider —— 或单个 model —— 上的 `emulate` 键选择要扮演的客户端。没有任何引用指向某个客户端之前，什么都不会模拟：继续收到 Chord 原始请求面的端点字节不变，只有指向客户端校验型中转的 provider 才会变化。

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

`emulate` 的值是 `emulation` 下定义的客户端名（`codex` 或 `claude`）。model 级的 `emulate` 覆盖 provider 级的值，留空则继承。无法生效的选择器 —— 未知的客户端名、客户端 wire 协议与 provider 不匹配、payload 缺失或不完整 —— 会作为配置错误上报，对应的 provider 或 model 保持 Chord 自己的身份。

模拟不改变请求体压缩：省略 `compress` 时仍按 provider preset 的默认走（见 [Provider 请求压缩](#provider-请求压缩)）。只有 `preset: codex` 默认发送 zstd；仅设置 `emulate: codex` 的 provider 保持不压缩，需要时显式配 `compress` —— 为模拟选的中转不一定接受压缩请求体。

### Codex 客户端

`emulation.codex` 只需要一个字段 `version`：要模拟的 Codex 客户端版本。Codex 不在 wire 的其他位置报告版本，Chord 也不会替你猜一个。模拟叠加在 `preset: codex` 已选好的传输之上，只有 `type: responses` 的 provider 生效。这样的 provider 会发送：

- `tool_choice` 与 `parallel_tool_calls`，包括没有声明任何工具的请求（摘要、压缩）；
- `User-Agent: codex-tui/<version> (<OS> <os version>; <arch>) <terminal> (codex-tui; <version>)`，按 Chord 所在机器生成：macOS 的产品版本号，或 Linux 从 `/etc/os-release` 读到的发行版与版本，CPU 架构，以及终端 —— 先 `TERM_PROGRAM`，再是能穿透复用器的终端标记，最后才 `TERM`；
- `originator: codex-tui`，Codex TUI 在 wire 上报告的客户端名 —— 未选择客户端的 provider 仍发送 `originator: codex_cli_rs`。

### Claude Code 客户端

`emulation.claude` 需要三个字段，都没有内置默认值：取值由用户填写，这样更新 Chord 永远不会静默改写 relay 已经见过的 wire 身份。

```yaml
emulation:
  claude:
    version: 2.1.311
    sdk_version: 0.128.0
    runtime_version: v26.12.1
```

provider 或 model 设为 `emulate: claude` 后，`type: messages` 的 provider 会在自己的请求之上叠加：

- `User-Agent: claude-cli/<version> (external, cli)`；
- 官方 SDK 自带的 Stainless 请求头（`X-Stainless-Lang`、`X-Stainless-Runtime`、`X-Stainless-OS`、`X-Stainless-Arch`、`X-Stainless-Package-Version`、`X-Stainless-Runtime-Version`、`X-Stainless-Retry-Count`、`X-Stainless-Timeout`），其中 OS 和架构取自 Chord 所在机器，timeout 报告 provider 的流式总超时（未配置时为 600 秒）；
- `X-Claude-Code-Session-Id`，由本地会话确定性派生的 UUID：重启、resume 和上下文压缩之后不变，SubAgent 各自独立，fallback 到另一个端点也保持同一身份；
- `metadata.user_id` 升级为客户端的 JSON 形状：机器级 `device_id`（持久化在配置目录的 `claude_device_id`）配同一个派生会话 UUID。

模拟是纯叠加：请求体保持 Chord 自己的形状，身份只体现在请求头和 `metadata.user_id`。

三个版本字段的取值抄客户端自己报告的：

```console
claude -v
ANTHROPIC_LOG=debug ANTHROPIC_BASE_URL=http://127.0.0.1/ ANTHROPIC_AUTH_TOKEN=1 claude -p "hi" 2>&1 | grep -m2 -iE 'stainless-(package|runtime)-version'
```

provider 显式配了 `user_agent`，它仍优先于生成的头部。

## Provider 重试延迟

Provider 级重试配置控制每个目标下一次重试尝试前由 Chord 生成的等待。一次请求内，每个目标分别累计自己的连续失败次数并维护自己的下次可用时间；配置退避按该目标自身的失败次数递增，不受模型池全局轮次影响。请求的第一轮从当前 sticky 模型池游标开始，按池内配置顺序环形遍历候选及其可用 key，切换 fallback target 时不会单独等待。后续轮次从上一轮最后实际调用的目标之后开始，并跳过尚未就绪的目标。一次尝试成功后本次请求即结束，该目标成为后续请求的 sticky 游标，后续请求从它开始并使用它的 provider 配置。下一轮前的等待取池内最早可重试目标的时间。未配置重试节奏的目标遵循合法的 `Retry-After`，并受 `retry_after_max_s` 限制，显式配置的目标使用自己的重试节奏。

Responses 流式错误和 WebSocket 错误帧中的重试提示，与 HTTP 响应头使用相同的等待上限。可重试的流式错误或 HTTP 5xx 带有合法提示时，Chord 会冷却失败的 key，其他健康 key 和备用模型仍可继续使用。提示不会把终止性错误变成可重试错误。WebSocket 错误中，合法的 `Retry-After` 优先于 `resets_in_seconds`。

模型池的重试范围按失败影响面判断：

- 用户取消、会话切换、关闭进程、外部操作结果未知，或其它不可安全重放的操作会直接结束请求，不会换模型重放。
- 与目标模型无关且已确认的请求格式或权限错误会结束整个模型池，例如损坏的消息/工具历史、缺少必填字段，以及租户或账号明确拒权。
- 只影响当前目标的兼容性错误会跳过当前目标并尝试池中的下一个目标，例如真实的 `model_not_found`、不支持当前工具或思考能力、上下文窗口不足，或只有该目标拒绝的协议契约。
- 临时上游错误会立即尝试其它可用目标，包括 HTTP 429、500、502、503、504、529、provider 容量耗尽和连接失败。整个模型池都失败后，下一轮按每个目标自己的重试或冷却截止时间决定。
- 由单个凭据引起的 401/403/429 先在当前目标内轮换 key；没有 key 可以继续后再切换其它目标。账号级撤销、停用或已确认的配额重置不会通过重复尝试同一账号解决。

服务端错误通常以 HTTP 状态为准，但明确的客户端契约拒绝或请求结构错误例外。兼容网关可能在 5xx 容量错误的响应体中写入 `invalid_request_error` 或 `model_not_found`；Chord 仍将这种容量错误视为临时服务端错误，并保持 fallback 路径可用。400 或 422 等客户端错误则结合请求信号和目标特有信号分类。

同一轮内，同一目标上的同一 key 最多失败一次。普通可重试失败先换用当前 provider 中本轮尚未失败的另一个 key，当前目标没有这样的 key 时再转向下一个目标。`key_order` 仍在剩余 key 之间决定选择，`sequential`、`random` 和 `smart` 的偏好都照常生效。确定性的参数、模型兼容或请求结构错误会跳过当前目标的剩余 key，然后继续其它目标，或按上文的规则结束请求。

冷却、背压和不可用目标会在遍历到它时跳过。以默认顺序的 A、B、C 三个条目和 B 上的两个 key 为例，从 A 开始的首轮依次经过 `A → B1 → B2 → C`，全部目标都还能重试时下一轮从 A 开始。C 在冷却而 A 就绪时，B2 之后跳过 C 轮到 A。A 和 C 都在冷却且 B 就绪时，下一轮从 B1 开始。本轮已失败的 key 即使冷却结束也要等到下一轮，仅因冷却被跳过的目标则在就绪且遍历到它时再试。

```yaml
providers:
  gateway:
    retry_backoff: exponential
    retry_delay_ms: 500
```

- `retry_backoff: exponential` 是默认策略，从目标首次连续失败的 `retry_delay_ms`（默认 `1000`）开始，该目标此后每多失败一次就翻倍，最多等待 60 秒。两项都省略时，Chord 在每次退避时长的 50% 到 100% 之间随机选取该目标的等待时间，避免请求集中重发；
- `retry_backoff: fixed` 每个目标的每次重试尝试都固定等待 `retry_delay_ms`；
- `retry_backoff: none` 关闭所配置的重试退避。普通 429 仍不给失败 key 设置定时冷却，包括携带 `Retry-After` 的响应；key 只会标为 recovering，让健康 key 和 fallback target 保持优先。目标因服务器错误没有产生可用回复时，仅在模型池中不再有其它未耗尽目标时才立即重试，例如单模型池，或兄弟目标遇到终态失败或耗尽自己的尝试预算之后。只要仍有可用兄弟目标（包括正在等待自身退避或冷却的目标），零间隔目标就按自身的连续失败次数使用内置失败梯子：等待从 1s 起步，每次失败翻倍并加入抖动，自身封顶 20s。默认轮次没有上限，除非 `stream_retry_rounds` 设置每个目标的尝试预算。从未到达服务器的请求（DNS 解析、连接建立、TLS 验证）始终按同一梯子节奏探测，不受该设置影响，单模型池也不例外；最终等待取梯子与所配置退避中较大者，`exponential` 下会超过 20s、直到该模式的 60s 上限；
- `retry_delay_ms` 可取 `0` 到 `60000`；`0` / 省略表示 1000ms。策略拼错、负数或超过上限会作为配置问题报告并回落到默认值，不阻止启动。

带停顿的重试轮会把这段等待以倒计时显示在状态栏，指向下一次尝试的时刻（`↺ round 12 · retry in 45s`）。没有停顿、立刻重新探测的重试轮没有可倒数的等待，继续显示已经重试了多久。

普通 429 的 key 冷却遵循以下规则：已确认的配额重置窗口最优先；未配置重试节奏时，合法的 `Retry-After` 受 `retry_after_max_s` 限制并作为冷却时长；显式配置了 `exponential` / `fixed` / `none` 时，则使用对应配置；没有提示且没有显式配置时使用 1 秒起步指数退避。失效或停用凭据，以及其它硬状态已经建立的冷却，永远不会被缩短或清除。这套 429 节奏在可见流式输出前后一致：打断可见输出流的 429 会冷却该 key 并轮换到下一个。

未显式配置重试节奏时，`retry_after_max_s` 默认 1 小时，只有 `preset: codex` 默认 1 天；每个 provider 都可将其设为 1 秒到 1 天。模型池中某个目标更早可重试时，不会被其它目标更长的冷却拖住。

所有模型的所有 key 都在冷却时，Chord 会等待而不是发请求，等多久取决于模型池的形态。只配了一个模型时没有别的可试，就一直等到最早的 key 恢复时刻——可能是 Provider 自己定义的已确认配额重置时刻，也可能是已被 `retry_after_max_s` 限过的 `Retry-After` 提示。这段等待期间不会重新探测模型池，因此等待中途新增的凭据要等这次等待结束才会被用上。配了 fallback 模型时，至少每分钟重新检查一次模型池：兄弟模型、新加的凭据或刷新后的限流快照，都可能让请求比最长那个冷却结束得更早。两种情况下状态栏倒计时都指向「真正能发出请求」的时刻，而不是下一次内部检查。池里最短的冷却始终说话：已经恢复的模型不会被另一个模型更长的冷却拖住；每分钟重新检查的那种模型池会立刻用上它。

某个 key 进入冷却后，导致冷却的那次 API 失败会记入错误面板（`Ctrl+E`）：由显示冷却等待的那次请求记录，或由下一个前台请求（agent 的一轮对话或一次上下文压缩）记录，先到先记。记忆抽取、思考翻译等后台工作造成的失败也包括在内。被 Provider 永久判废的凭据（刷新令牌过期、账号失效或停用）会在下一个前台请求上提示。每条失败只记一次：已经由触发它的那次尝试作为重试错误上报过的失败不会重复记录。

Codex OAuth 遵循同样的规则：Codex 的所有 429 都算普通 429。未显式配置重试节奏时，重试提示（`Retry-After` 或 WebSocket 的 `resets_in_seconds`）生效并受上限约束；显式配置时使用对应节奏。既没有提示、也没有已耗尽额度快照的 usage-limit 429 使用上文的普通默认值，而不是 `codex` preset 的 1 分钟冷却（后者仍用于非 429 的 usage-limit 错误）。若 Codex 额度快照显示某个窗口已耗尽，并带有未来重置时间，Chord 会确认额度耗尽，仍以服务端重置时间为准。

项目级 `.chord/config.yaml` 可以单独覆盖某个 provider 的这些字段。

## 请求流式模式

模型请求默认使用流式传输。可在 provider 上设置 `stream: false`，让其普通模型调用改用完整 HTTP JSON 响应；也可在单个模型上设置该字段，覆盖 provider 值。模型级设置优先，省略时继承 provider。切换 fallback target 时，会按目标模型的有效设置选择请求模式。

```yaml
providers:
  sample:
    stream: false
    models:
      test-model:
        stream: true
```

该设置适用于 chat-completions、Messages、Responses 和 Gemini Generate Content 请求。请求体 override 不能更改或重命名已选定的传输模式。hosted tool 和服务端原生工具请求保持现有流式行为。Responses 非流式请求使用 HTTP JSON，不走 WebSocket；Gemini 自动续传不能与非流式模式同时使用，组合时会报错。端点不支持所选 JSON 响应模式时会明确失败，不会静默切回流式。

## Responses WebSocket 传输

Codex OAuth provider（`preset: codex` 且使用 ChatGPT 登录）默认通过 WebSocket 发送流式 Responses 请求。其他 Responses provider 默认走 HTTP，需要显式开启：

```yaml
providers:
  sample:
    api_url: "https://example.invalid/v1/responses"
    responses_websocket: true
    models:
      test-model: {}
```

Chord 会把同一 URL 的 `http`/`https` 换成 `ws`/`wss` 建立连接，并通过 `OpenAI-Beta: responses_websockets=2026-02-06` 声明使用 OpenAI 的 Responses WebSocket 模式。只对明确支持该模式的端点开启。只提供该模式的网关会用传输错误拒绝 `/v1/responses` 上的 HTTP 请求，这个开关就是用来解决这种情况的。

启用 WebSocket 后，Codex OAuth 和使用 API key 直连 `https://api.openai.com` 时默认用 `previous_response_id` 续链。其他 API-key 端点默认发送完整输入；确认网关会在连接内保留响应并处理 `previous_response_id` 后，可设置 `compat.responses.websocket_incremental: true`。如果网关静默忽略这个字段，仅凭新条目无法还原对话。将此项设为 `false` 可始终发送完整输入。

当前输入延续上次的请求和输出，且其他请求参数仍匹配时，Chord 只发送新增条目。请求级剪裁照常运行；如果剪裁改写了前缀，Chord 会省略 `previous_response_id`，发送剪裁后的完整输入。服务端明确拒绝上一个响应 ID 时，Chord 会在新连接上尝试一次完整输入。如果端点明确表示不支持 `previous_response_id`，该 provider 会在本次运行中对相同端点和模型改用完整输入。

`compat.responses.websocket_prewarm` 控制是否在新建的增量连接上先发送一次 `generate: false`。Codex OAuth 默认开启，API-key provider 默认关闭。请只对确认会处理 `generate: false` 的端点开启；关闭增量时此项无效。这两个兼容设置都可以写在 provider 下，也可以由单个模型覆盖。

如果断连、超时或无明确拒绝信号的服务端错误导致预热结果未知，Chord 会重新建连，跳过预热并发送真实请求的完整输入。这会用掉本次请求唯一一次恢复机会；取消请求会停止恢复。

Chord 会跨回合保留连接，在发送前发现空闲连接已断开时重新建连。如果服务端明确因连接到期拒绝请求，Chord 会在新连接上尝试一次完整输入。真实请求开始发送后发生断流或超时时，请求结果可能未知；Chord 会报告失败，不会原样重发或改走 HTTP。

端点不提供升级（例如返回 `404`），或请求超过握手声明的消息大小上限时，Chord 可以在未提交 WebSocket 请求的情况下改走 HTTP。握手返回 `400`、`401`、`403` 等错误时不会改走 HTTP 重试。

非流式请求、配置了 `compat.request_overrides.*` 的请求，以及 hosted tool 和服务端原生工具请求始终使用 HTTP。

## Provider 超时

Provider 级超时配置都是可选项，单位为秒。省略或设为 `0` 会保持内置默认行为。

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

- `non_stream_timeout`：单次非流式 HTTP 请求的最长耗时，包括连接、上传、响应头和完整响应体读取。每次 retry 或 fallback 都使用独立期限。模型值覆盖 provider 值；provider 未设置时默认 10 分钟。显式 `0` 使用该默认值；负值会被忽略并产生配置诊断。正数 `response_header_timeout` 仍独立限制响应头等待；设为 `0` 或省略时，非流式请求不继承流式 header timeout 默认值。解压后超过 64 MiB 的响应会被拒绝。
- `response_header_timeout`：从发起 HTTP 请求到收到响应头的时限，包括建连和上传。省略或设为 `0` 时，流式 HTTP 默认等 25 秒，非流式 HTTP 不额外限制。有些网关在生成结束时才发响应头；显式设置较短的值，可能让非流式长请求在 `non_stream_timeout` 之前就超时。
- `stream_idle_timeout`：流式模型数据的最大空闲等待时间。设置后会覆盖该 provider 的普通 SSE idle timeout 和慢阶段 idle timeout，也会用于 Responses WebSocket 读等待。
- `stream_total_timeout`：单条流的墙钟上限，单位秒，从响应体开始读取时计时。设置后也用于 Responses WebSocket 读等待。`0` / 省略表示不设上限（默认）：持续产出数据的流只是慢、并非故障，只由 `stream_idle_timeout` 约束。设置它可以覆盖 idle 超时兜不住的那种形态：持续以足够频率滴数据从而不断重置 idle 计时器、但永不结束的流。超时后读取以超时错误结束，走正常的 key/model 重试路径。
- `websocket_handshake_timeout`：Responses WebSocket 握手超时，适用于使用该 transport 的 provider：`preset: codex`，或开启了 `responses_websocket` 的 provider。

这些配置按 provider 生效，因此项目级 `.chord/config.yaml` 可以只覆盖某一个 provider 的超时，不影响其他 provider。它们不会改变底层固定连接默认值，例如 TCP dial 或 TLS handshake timeout。

## 输出 token 上限

`max_output_tokens` 设置全局输出 token 请求上限，默认值为 `64000`。实际请求上限仍受各模型 `limit.output` 和可用总上下文（已知时为 `limit.context`）限制，Chord 按适用限制中的最小值规划输出预算；只有发送输出限制字段的协议才会将该上限传给服务端。

Responses provider 默认保持稳定的 Responses 请求形态，HTTP 和 WebSocket 请求都不会发送 `max_output_tokens` 字段。对于需要显式服务端输出上限的兼容网关，可以在 provider 下设置 `compat.responses.send_max_output_tokens: true`；其余 Responses 字段开关也位于同一对象下。全局值在不发送到 wire 时仍会影响 Chord 侧预算和兼容性检查。

`limit.input` 是另一回事：只有当模型除了总上下文窗口外，还额外存在输入上限时才需要配置。对于发送输出限制字段的协议，降低 `max_output_tokens` 有助于控制成本、降低超长输出失败风险。未声明独立 `limit.input` 时，降低该值也会增加推导的输入预算，但不会提升 provider 明确公布的输入上限，也不能替代 `limit.input`。

```yaml
max_output_tokens: 64000
```

## LLM 重试

服务暂时不可用或 provider 返回未分类错误时，Chord 会退避重试。如果本地配置有误、请求构造失败，或服务端明确拒绝了请求参数，Chord 会在本次请求中跳过这条路由。模型池中的其他模型仍可接手，遇到临时故障的模型也能继续重试。

要让任务在服务恢复后自动继续，请省略 `stream_retry_rounds` 或设为 `0`。正整数限制一次请求内模型池中每个目标最多可以发出多少次请求尝试，第一次尝试也计入。因 key 冷却或尚未到达该目标自己的重试时间而被跳过的遍历不消耗预算；一次遍历中尝试该目标的多个 key 只计一次。某个目标达到上限后，其它目标仍可继续重试，直到成功、取消、遇到终态失败或各自耗尽预算。

Provider HTTP 400 的处理是有意保守的：

- `preset: codex`，以及显式设置了 `trust_http_400: true` 的 provider，会把 400 视为终态 invalid-request 错误；其他 provider（包括 `openai`、`anthropic`、`gemini` preset）默认 `trust_http_400: false`；
- 非官方兼容网关有时会把并发限制、上游容量不足等临时状态映射成 400。这类非请求形态的 400 会冷却当前 key、轮换到下一个 key，并在所有 key 都冷却时等待后继续；
- `code`、`type` 或 `param` 字段明确指出请求格式错误时，仍会终止对应路由。

即使返回 HTTP 5xx，只要错误码明确指出参数有误（如 `invalid_argument` 或 `missing_required_parameter`），Chord 就不会为该路由换 key 或在后续轮次重试。网关只返回通用的 `invalid_request_error` 时，Chord 仍会重试。

## 本地 TUI 选项

以下选项影响本地 TUI，可写在全局配置中，也可由项目级 `.chord/config.yaml` 覆盖。

```yaml
desktop_notification: true
desktop_notification_foreground: true
ime_switch_target: com.apple.keylayout.ABC
prevent_sleep: true
```

- `desktop_notification`：启用本地 TUI 的终端通知。每次通知都会同时发出通知转义序列（按终端自动选择 OSC 9 或 OSC 777）和一声终端铃声（BEL）。终端聚焦时多数终端会隐藏通知横幅，铃声保证此时也能听到提示。Chord 只在 agent 真正运行过然后停下（回合完成、被取消、loop 结束，或所有 SubAgent 都完成）以及权限、Question、Handoff、loop 决策、notify 协议纠正等待用户输入时通知；会话 / model pool / MCP 切换、空闲型斜杠命令这类用户主动操作导致回到空闲时保持静默。铃声是否出声取决于终端配置，各终端的开启方式见[平台说明](platforms_CN.md)。
- `desktop_notification_foreground`：控制 TUI 聚焦时是否发送通知（转义序列和铃声一起），默认值为 `true`；设为 `false` 后仅在终端失焦时通知。
- `ime_switch_target`：进入 Normal 模式时通过 `im-select`（Windows 为 `im-select.exe`）切换到指定输入法，回到 Insert 模式时恢复。常用于让快捷键在英文键盘布局下工作。
- `prevent_sleep`：Agent 工作期间申请阻止运行主机休眠，所有 Agent 空闲一秒后释放；TUI、headless、ACP 均适用。默认 `false`，首次运行向导默认 No。支持 macOS、Linux（依赖本地 logind/GNOME 服务）和 Windows，实际覆盖受服务可用性和设备策略限制，不请求保持显示器点亮，也不控制远程客户端或 WSL 宿主机电源。详见[平台说明](platforms_CN.md#prevent_sleep)。

## 进度提醒

自动生成的 `PROGRESS REMINDER`（进度提醒）**默认关闭**。需要时在 `config.yaml`（全局或项目级）显式开启：

```yaml
progress_reminder: true
```

开启后，主代理连续 5 分钟的有效工作、累计 10 个完整工具调用轮次且没有正文输出时，Chord 会提醒它简述已知结论、未解决问题和下一步。等待确认或回答问题的时间不计入间隔。提醒以 `<system-reminder>` 注入下一次请求，并写成一条持久的运行时 user 消息，折叠卡片和 headless 的 `progress_notice` 事件都由这条消息驱动；同一段无正文的工具链最多提醒一次，模型输出正文后重新计时。5 分钟与 10 轮是内置阈值，不可配置。

该开关只控制生成：开启期间保存的会话，关闭后仍会恢复已有的提醒卡片。headless 客户端仍可订阅 `progress_notice`，但开关关闭时不会推送事件。修改配置后需要重启 Chord 生效。

## 快捷键映射（keymap）

可通过 `keymap` 块覆盖默认键位绑定（Action 名采用 lower snake_case，完整列表见[快捷键速查与自定义](./keybindings_CN.md)）。

例如自定义“完成后执行”的提交快捷键（默认使用 `alt+enter`）：

```yaml
keymap:
  insert_submit_after_completion: [alt+enter]
```

设为空列表 `[]` 可禁用该快捷键。该操作仅支持 MainAgent，不影响普通的 Enter 发送或换行操作。

## WebFetch

`web_fetch` 默认使用类似浏览器的 `User-Agent`。某些站点需要不同请求头时，可在配置中覆盖：

```yaml
web_fetch:
  user_agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36
```

该配置同时支持全局和项目级，项目级优先。

也可为 WebFetch 请求单独配置代理：

```yaml
web_fetch:
  proxy: socks5://127.0.0.1:1080  # 支持 http, https, socks5
```

- 省略 `proxy`（默认）：继承全局 `proxy` 配置
- `proxy: ""`（空字符串）： 显式直连（不走代理）
- `proxy: "http://..."`、`"https://..."`、`"socks5://..."`：使用指定代理

使用 SOCKS5 时，WebFetch 仍会读取代理环境变量。共享部署请核对[哪一层代理负责最终目标以及如何验收网络出口](./permissions-and-safety_CN.md#webfetch-网络出口)。

`web_fetch` 保持轻量级静态 HTTP 读取，不运行本地浏览器。对 JS-heavy 页面，若返回的 HTML 只有应用空壳而非可读正文，结果会标记为 `Content-Quality: suspect-shell`。

## WebSearch

`web_search` 通过 provider 的 hosted 搜索工具检索，返回摘要和编号来源。它默认关闭，需要对端支持 hosted 搜索的 Anthropic Messages 或 OpenAI Responses provider（也可以只开单个模型）显式启用：

```yaml
providers:
  anthropic:
    type: messages
    compat:
      hosted_tools: [web_search]
```

OpenAI Responses provider 同样在 `responses` 类型上开启：

```yaml
providers:
  openai:
    type: responses
    compat:
      hosted_tools: [web_search]
```

`compat.hosted_tools` 列出该 provider 的模型可以提供的 hosted 工具；模型未配置该字段时继承 provider 列表；显式 `hosted_tools: []` 关闭该模型的全部 hosted 工具，非空列表替换 provider 列表。`web_search` 是内置条目，在 Anthropic Messages 上声明为 `web_search_20250305`，在 OpenAI Responses 上声明为 `web_search`。

只有工具的路由源里存在已启用、能承载该声明的目标时，工具才会出现在模型的工具列表里。未设置 `model_pool` 时，路由源是调用 agent 当前的模型池；设置具名 `model_pool` 后，路由源是该 hosted 请求指定的模型池。否则 Chord 会隐藏工具。使用 hosted 桥时，每次调用另发一条只带 query 的请求，在那里声明 hosted 搜索工具；Chord 把返回的原生结果作为普通工具结果返回，主对话请求从不声明该工具，历史里也不会出现 provider 专属块。`allowed_domains` 和 `blocked_domains` 按请求参数下发，不会拼进 query 文本。

OpenAI 的搜索限制取决于型号和子请求的推理设置：`gpt-5` 在 `reasoning.effort: minimal` 下不支持网络搜索，`gpt-5.4` 在 `reasoning.effort: none` 下可能降低结果质量。各型号支持范围以 [OpenAI 的 web search 指南](https://developers.openai.com/api/docs/guides/tools-web-search)为准。

Chord 的 Responses 搜索子请求不发送模型配置中的 `reasoning.effort`，默认使用服务端的推理设置。`request_overrides` 可以向该子请求注入 `reasoning` 参数；上述限制应按实际发送的参数判断。

子请求按服务它的模型计入 token；provider 可能另收按次检索费，Chord 的费用统计只算 token。

模型的接入与保鲜方式见[模型配置](./model-configs_CN.md)。

## Hosted tools

顶层 `hosted_tools` 定义 provider 侧执行的 hosted 工具。每个条目会变成一个本地工具，调用时另发一条请求声明该 hosted 工具，服务端执行的能力（网络检索、代码执行、文件检索等）只需配置，不必写代码。某个 provider 或模型通过 `compat.hosted_tools` 启用，且目标的 provider 类型（`messages` / `responses`）在条目里有声明时，这个本地工具才会出现。

hosted 工具在真正服务子请求的端点上执行，可用性跟着渠道走而不只是模型：同一个中转可以服务相同的模型却不承载其 hosted 工具，部分 hosted 工具可能只有 provider 官方渠道才有。被端点拒绝或静默忽略的声明，会按 `compat.hosted_tools` 的说明以对应失败收口。

```yaml
hosted_tools:
  code_execution:
    description: 在 provider 沙箱里运行 Python 代码并返回输出。
    parameters:
      type: object
      properties:
        code:
          type: string
          description: 要运行的 Python 源码。
      required: [code]
    prompt: "运行这段代码并报告结果：\n{code}"
    read_only: true
    timeout_s: 300
    model_pool: tools
    declarations:
      messages:
        tool: {type: code_execution_20250825, name: code_execution}
        force: {type: tool, name: code_execution}
```

| 字段 | 默认值 | 说明 |
|------|--------|------|
| `description` | 空 | 展示给模型的本地工具描述。 |
| `parameters` | 无参数的对象 schema | 本地工具参数的 JSON Schema。 |
| `prompt` | 参数的 JSON | 子请求指令模板，`{arg}` 会替成对应参数值；不写则把参数序列化成 JSON。 |
| `read_only` | `false` | 把本地工具标记为只读，供调度判断使用；权限仍由角色的 permission 规则决定。 |
| `concurrency_safe` | `false` | 允许与其他并发安全的只读工具放进同一批并行执行。 |
| `retry_safe` | `false` | 允许结果未知时重试；只在重复执行安全时开启。内置 `web_search` 默认开启。 |
| `image_paths` | （空） | 每个调用结果中 base64 图片字段的点分路径，如 `[output.image]`；图片会成为工具结果附件。只遍历对象字段，不遍历数组。 |
| `timeout_s` | `120` | 单次调用的总预算（秒），覆盖里面每一次子请求。 |
| `declarations.<type>` | | 按 provider 类型的 wire 声明：`messages` 或 `responses`。 |
| `declarations.<type>.tool` | （必填） | 包含非空 `type` 的 wire JSON，放入该 family 的 `tools` 数组；其他字段遵循 provider 的 schema。 |
| `declarations.<type>.force` | （省略） | 强制调用的原始 `tool_choice` 值。省略时仍会声明该工具并在 prompt 里要求调用，但模型不调用就算失败。 |
| `declarations.<type>.include` | （省略） | `include` 选择器，例如 Responses 的 `[web_search_call.action.sources]`。 |
| `declarations.<type>.headers` | （省略） | 工具声明需要的额外 HTTP 头，在 provider 默认头和请求覆盖配置之后应用。可以替换 beta 头；认证、传输和会话头受保护。 |
| `model_pool` | （空） | 指向顶层 `model_pools` 条目的名称，该工具的子请求改由这个池执行，不再跟随调用方。留空时跟随调用方：主 agent 用主池，子 agent 用自己的池。池必须在启动时已定义，调用 agent 自己的 `model_pools` 也必须包含它；池内哪些条目能执行该工具仍由 `compat.hosted_tools` 决定。想钉死单个模型，建一个只含它的池即可——池条目支持 `provider/model@variant`。 |

声明里的 `{"$arg": "<name>"}` 会替成同名本地参数；参数缺失或为空时删掉该键，对象的键全被删光时连对象一起删。内置 `web_search` 条目就用它把 `allowed_domains`、`blocked_domains` 作为声明参数下发。

只写在自己配置里的条目从保守 trait 起步：非只读、非并发安全、禁止自动重放结果未知的操作。内置条目（目前是 `web_search`）按字段合并，改写声明就能换工具版本，不必重述本地工具面。

工具名不能与现有工具重名，也不能使用内置工具保留名或 `mcp_` 前缀。启动时校验合并后的配置：每个条目需要 object 参数 schema、非负超时，以及至少一个带非空工具 `type` 的 `messages` 或 `responses` 声明。header 名和值必须合法，不能覆盖认证、传输或会话头；provider 专用字段仍由端点校验。已有 `web_search` 条目可以按字段覆盖。

首次子请求遍历该工具路由源中支持该工具的目标。未设置 `model_pool` 时跟随调用方：主 agent 按其当前模型池游标遍历，子 agent 遍历自己的池。每个 hosted 工具按路由源记住成功目标——具名 `model_pool` 在各 agent 之间共享，未设置时按调用方隔离——后续调用优先从那里开始，池内容不变时一直有效；池重建或调用方切换模型池后会重新选择，模型池中已移除或不再支持该工具的目标不会复用。路由源中没有任何目标能执行该工具时，调用显式失败，不会回退到主对话的模型。Messages 返回 `pause_turn` 时，Chord 保留本次完整、有序的原生内容和沙箱容器标识，在同一个目标上最多续跑 4 次；总耗时仍受 `timeout_s` 限制。所有尝试和续跑的 token 用量归属发起调用的 Agent 与轮次。对明确拒绝 `tool_choice` 的请求，会在同一目标上重试一次不强制调用的声明。

具名 `model_pool` 不存在或为空时，Chord 会报错并停止启动。模型条目加载失败时，Chord 会跳过该条目并将原因写入日志。路由源中没有能承载且已启用该工具的模型，或调用 agent 无权使用具名池时，Chord 会隐藏工具，并按路由源记录一次原因。工具没有出现在可用列表中时，检查池定义、agent 的 `model_pools` 和目标的 `compat.hosted_tools`。

默认 `retry_safe: false`。请求可能已执行而结果未知（如连接中断、流错误或续跑上限耗尽）时，Chord 停止自动换 key 或模型重放；明确的请求前拒绝仍可尝试其他目标。只有确认重复执行安全时才设置 `retry_safe: true`。

hosted 子请求与其他 Agent 请求共用 `orchestration.max_active_llm_requests`、`provider_max_active_requests` 和 `model_max_active_requests` 并发限制。还可按 provider 配置名单独设置 hosted 桥的并发数、滚动 60 秒请求数和额外重试数：

```yaml
orchestration:
  provider_max_active_hosted_requests:
    openai: 2
  provider_hosted_requests_per_minute:
    openai: 10
  provider_hosted_retries_per_minute:
    openai: 3
```

请求额度在实际派发时扣除，失败请求也计数；key 轮转、声明重试和协议续跑都受请求数限制。额外重试预算只计同一目标的重复尝试，包括换 key、声明重试和额外轮次；首次尝试备用目标、正常协议续跑不占重试预算。达到并发上限时排队，达到分钟请求上限时先尝试其他目标，再等待窗口恢复；重试预算耗尽后停止该目标的额外尝试，保留备用目标的首次机会。

这三项限制默认不启用；同一进程内，各 Agent、工具和模型按 provider 配置名共用额度。它们仅覆盖 hosted 桥子请求，不统计主对话或主请求内的原生搜索，也不协调多个进程或多个 provider 配置共用的账户。按账户额度设置时，需要为其他请求留出余量。

对 `retry_safe: true` 的工具（包括内置 `web_search`），Chord 先遍历可用模型池，再对瞬态限流、上游不可用和传输失败开启下一轮，整池最多 3 轮。每个目标保留已有 key 轮转；退避加入小幅随机抖动，`Retry-After` 遵守 provider 的等待上限。冷却中的目标不阻塞本轮其他可用目标。每轮可能尝试多个 key；排队和等待都计入 `timeout_s` 总预算，等待期间释放请求槽。账户额度耗尽、授权失败、声明被拒绝、未观察到 hosted 调用时，不会开启额外轮次，仍可尝试其他目标。

同一工具、路由池和目标累计两次未观察到执行回执后，Chord 暂停使用该组合 30 秒，到期只放行一个探测请求。真正完成 hosted 调用后恢复；普通聊天回答不能证明工具已恢复。该状态不修改 `compat.hosted_tools` 能力声明。

Responses 的远程 MCP 错误会作为失败返回；需要 provider 侧审批的请求会停止并提示使用本地 MCP 集成完成交互审批。此桥不会自动批准远程操作。原生消息中的引用信息、文件引用与未知输出字段会保留，完整原生输出及被截断的调用结果会保存为会话产物，工具结果提供读取引用。provider 生成的文件目前保留 `container_id` / `file_id` / 文件名，Chord 不会自动下载这些文件；配置 `image_paths` 可将实际返回的 base64 图片附到工具结果。

当前支持 `messages` 和 `responses` 的子请求桥。主会话沿用普通工具结果历史；Gemini、Chat Completions 的 hosted 声明需要各自的协议适配。显式开启主请求原生搜索的配置见下文。

## 主请求原生搜索

原生搜索需要独立的请求级预授权，默认关闭。模型名称、能力目录、未设置工具池或
`compat.hosted_tools` 都不会自动开启原生搜索。开启后，模型在你授权的静态范围内
自主选择查询；它与逐次批准普通 `web_search` 调用的语义不同。

```yaml
providers:
  openai:
    type: responses
    api_url: https://api.openai.com/v1/responses
    compat:
      hosted_tools: [web_search]  # 保留 hosted 桥的可用性
    models:
      YOUR_MODEL_ID:
        native_web_search:
          contract: openai.responses.web_search
          api_url: https://api.openai.com/v1/responses
          preauthorized: true
          allowed_domains: [openai.com]
          max_uses: 2
```

使用 Anthropic Messages 时，将 `type` 改为 `messages`，两处 URL 都改为
`https://api.anthropic.com/v1/messages`，契约改为
`anthropic.messages.web_search_20250305`。型号和账号必须支持所选工具契约。
授权 URL 必须与实际请求 URL 完全一致；改写 API 地址不会继承授权。此路径不支持
Codex OAuth 和请求覆盖配置。

当前角色必须对 `web_search` 的全部参数设置 `allow`。存在 `ask`、匹配该工具的
参数规则、工具调用或结果 hook、自定义 hosted 定义，或显式 hosted `model_pool`
时，继续使用普通 hosted 桥。桥的确认只覆盖外层调用，不能逐次审批辅助模型自行
生成的查询。需要逐次控制参数时，不要开启原生预授权。

YOLO 不改变原生搜索授权，仍按角色配置核验。要求强制调用工具的请求
（如 loop 或 worker 的收口请求）保留普通工具声明，通过 hosted 桥执行搜索。

`allowed_domains` 与 `blocked_domains` 互斥，分别最多 100 个裸域名，直接作为
厂商约束发送，不会降级成提示词建议。`max_uses` 为 1–8，默认 8，限制的是
**每次实际请求**，包括每次续跑，并非会话消费上限。Messages 最多在同一目标上
续跑 4 次，共用当前 turn 的取消上下文。厂商要求审批时停止，不会自动批准。

发送前，Chord 将请求授权写入会话的 `native-requests` 目录。结果未确认、结果
落盘失败、发送后取消或断流后，都不会自动重试或切换模型。没有确认结果表示
**结果未知**，仍可能已执行并计费。请先核对保存的请求、结果与厂商用量记录，再
决定是否新建会话；删除记录不是恢复办法。恢复时，未确认记录会形成持久工具卡，
关闭原生搜索或修改权限也不能绕过它。已完成的回执进入会话历史后，Chord 可以
补齐确认记录。原生历史保留厂商协议块，目前要求继续
使用相同型号、协议和端点；切换到不兼容目标需要新建会话。

请求确定未发送，或厂商明确在执行前拒绝请求，且失败记录已保存时，不会将会话
锁定为结果未知，可以纠正配置后继续。仅凭 HTTP 状态码不足以判断未执行。
原生历史中的普通工具调用若缺少配对结果，Chord 会在发送前停止并提示新建会话。

Token 用量按每次实际请求记录，包含失败尝试与续跑；工具执行次数单独统计，未知
工具费用不按零处理。搜索输出区分模型摘要、厂商结果和来源；回答中的厂商引用显示为可点击链接。
JSON 导出保留原生回执；Markdown 导出和上下文压缩的历史记录包含搜索参数、
来源、错误及结果未知状态，不嵌入不透明的协议回放数据。

## 项目记忆（自动抽取）

顶层 `memory` 配置控制自动跨会话记忆抽取。读取项目中已有的 `MEMORY.md` 始终自动进行，不需要任何配置；这个键只决定 Chord 是否把冻结的历史会话发送给模型以生成记忆记录，并写入项目文件。记录了什么、摘要如何加载、如何审阅和删除条目见[项目记忆](./project-memory_CN.md)。

```yaml
memory:
  enabled: true
  model_pool: memory-extract
```

| 字段 | 默认值 | 说明 |
|------|--------|------|
| `enabled` | `false` | 为本机 + 当前项目开启自动记忆抽取。开启后，冻结的会话可能被发送给模型，并自动写入 `MEMORY.md` / `.chord/memory/records/`，这些都是普通项目文件。关闭或未设置时，不会自动发送冻结历史或抽取记录；已有的 `MEMORY.md` 仍会加载，用户仍可通过 `/memory` 主动管理记忆。 |
| `model_pool` | *（未设置）* | 用于抽取请求的 `model_pools` 条目名，替代主模型池。可独立选择记忆抽取的模型和推理设置。未设置时，抽取使用主模型池。两种方式都遵循对应模型的推理配置；未配置 effort 时不额外覆盖，沿用服务商默认行为。配置的池必须已在 `model_pools` 中定义，否则抽取会以指明缺失池名的 setup 失败停止。 |

### 优先级

- 可写在全局配置，也可写在项目 `.chord/config.yaml`；项目值按与其他配置一致的规则覆盖用户级值。
- 因为项目可以为自己开启抽取，打开一个 `memory.enabled: true` 的项目可能开始把该项目的历史会话上传给模型。开启时状态栏会显示 `MEMORY` 标识，便于看到当前状态；抽取停摆时标识变成 `MEMORY-FAIL`，并用一行提示说明原因。
- 该值在启动时读取；修改配置文件需要重启正在运行的进程。

## 声明式工作流

声明式工作流默认关闭。请在**全局**配置（`config.yaml`）中开启；项目的 `.chord/config.yaml` 不能开启它：

```yaml
workflow:
  enabled: true
```

开启后，只要存在可委派的 `mode: subagent` Agent，主 Agent 就能使用 `workflow` 工具。仅在你明确要求工作流时才使用它：单个任务请用 `delegate`。工作流计划需要声明 `version: 1`、名称、可选输入、limits 和节点；节点包含 `id`、`agent`（已有的 SubAgent 名称）、`prompt`、可选 `depends_on`、`input` 映射和 `result_schema`。输入映射使用 JSON Pointer（如 `/files`），把工作流输入或上游结构化结果投影到节点输入。启动任何 worker 前 Chord 会校验图：未知 Agent、循环、非法 schema 或超出运行时上限的 limits 都会被拒绝。

每个节点会成为带持久工作流 attempt key 的普通 SubAgent 任务。依赖节点启动前会按 `result_schema` 校验节点结果；失败节点会跳过其后代，独立分支继续执行。工具立即返回 `run_id`。运行记录保存在会话状态中；运行结束后，`workflow` 仍可用 `action: "status"` 按 ID 查询。进度和完成仍走既有 task/mailbox 路径；工作流不新增第二份 worker 状态，也不扩大权限。

调用 `workflow` 的 `action: "cancel"` 时，同时检查 `workflow` 和 `cancel` 权限。任一规则为 `deny` 就会拒绝；`ask` 按普通权限策略要求确认。接受取消后，运行可能显示 `cancelling`。未结束的任务及其子任务都完成结算，且外部进程已确认退出后，运行才会显示 `cancelled`。

`depends_on` 决定节点何时可以启动。要把上游结果传给节点，请用 `input` 显式映射。例如，给汇总节点加上以下字段，即可收到 `inspect` 节点输出的 `findings`：

```yaml
depends_on: [inspect]
input:
  findings: {from: inspect, path: /findings}
```

创建时可以说「把这个工作流保存到当前项目，命名为 `review`，不要运行」。用 `write`、`edit`、`apply_patch` 或自己的编辑器写 YAML 即可，无需调用 `workflow` 工具，保存也不会启动任务。项目定义放在 `.chord/workflows/<名称>.yaml`，全局定义放在 Chord 配置目录下的 `workflows/<名称>.yaml`。再次输入 `/workflow` 就能看到新名称。Chord 启动后新增或修改的项目定义会标为 `pending review`（待审阅），运行前需要重启 Chord。

在主对话输入 `/workflow` 即可列出已保存的工作流。继续输入名称可过滤，用方向键选择，按 Enter 运行高亮项；Tab 只填入名称。项目与全局都有 `review` 时，用 `project:review` 或 `global:review` 指定来源。有输入参数时，填完才启动。临时工作流不用写文件，直接在对话里说「运行一次临时工作流，审查当前分支未推送的提交并汇总发现，不要保存」即可。主 agent 会调用 `workflow`，使用 `action: "start"` 和内联 `plan`，不传 `workflow_name`。

欢迎页显示活跃运行中已结束的节点数和总数。已结束包含失败、跳过和取消的节点；`for_each` 收集组没有自己的 worker，也计为一个节点。打开 `/status`，在 `WORKFLOWS` 区查看各节点的状态和依赖。尚未满足依赖的节点会列出仍在等待的上游。运行结束时会弹出提示。只有节点需要恢复时，侧栏才会显示工作流提醒。用 `Shift+Tab` 切到中断的子 Agent，输入框留空按 Enter 即可继续原任务，已完成的节点不会重跑。

如果中断任务的角色定义已变更，任务无法续跑。恢复它开始时使用的角色定义，或用变更后的角色开始一次新的工作流运行。

运行失败、部分失败或被取消后，修好原因可以在 `/status` 中按 `r` 选择要重跑的运行，也可以让主 agent 重跑，例如说「重跑工作流运行 wf-…」。列表按时间倒序显示当前会话的运行；某次运行重跑过后，列表改为提供那次重跑。主 agent 会调用 `workflow`，传 `action: "rerun"` 和该 `run_id`。重跑是一次新运行，有自己的 `run_id`，原运行的记录不变。它使用原运行启动时的定义和输入，即使已保存的 YAML 之后改过。Agent 会重新解析，所以修好的角色定义会生效。节点的输入、所用模型池和 Agent 定义都没变时，沿用原结果，不启动 worker；未设置 `model_pool` 的节点，比对的是重跑开始时角色的选池。`for_each` 的元素逐个比对。其余节点重新执行，包括上游新结果有变化的下游节点，以及定义有改动的 Agent 的所有节点。重跑可能重复失败 worker 已产生的副作用。`status` 用 `reused_from` 标出沿用的节点，`/status` 显示为 `(reused)`。仍在运行或取消中的运行、已成功的运行，以及已有未结束重跑的运行，都不能重跑。要换输入或修改工作流本身，请开始一次新运行。

已结束的工作流节点不接受追加消息：它的结果已被运行使用。需要重做时请重跑整个运行。

Headless 客户端可以订阅 `workflow_run_changed` 接收进度和完成事件，也可以从 `status` 响应的 `workflow_runs` 读取当前会话的工作流状态。

[按模块审查的工作流示例](examples/workflows/module-review.yaml)使用同一个 `reviewer`，要求它有 `fast` 和 `deep` 两个模型池。节点的 `model_pool` 只对本次任务生效，不改变角色的 `/models` 设置；省略时沿用运行开始时角色的选池，运行期间角色改选池也不影响该节点。外部 backend 不支持这个覆盖。

`for_each: {from: discover, path: /modules}` 为数组里的每一项创建一个任务，任务的结构化输入包含 `item`。用 `when: {from: $item, path: /needs_review}` 只派发字段为 `true` 的项。上游节点仍须列在 `depends_on` 中。组完成后，下游可从 `/items` 读取按输入顺序排列的成功结果；空数组产生 `{"items":[]}`，任一项失败则该组失败。展开前按整个数组检查 `max_nodes`，被条件过滤的项也计入上限。

## 多 Agent 编排资源限制

顶层 `orchestration` 配置用于限制单个 Chord 进程内 MainAgent/SubAgent 工作流占用的资源。它不授予工具权限，也不改变 `delegation.max_children` 等单个 Agent 委派限制；它控制已准入 runtime 和 LLM 请求的并发量、SubAgent 输入队列容量，以及 mailbox 在内存中的保留量。

大多数用户应保留内置默认值。只有当 provider 有严格并发配额、运行主机内存有限，或编排指标显示持续排队/拒绝时，才建议调整。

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
  waiting_owner_min_wait_sec: 300      # 5 分钟
  waiting_owner_max_wait_sec: 3600     # 1 小时
```

| 字段 | 默认值 | 说明 |
|------|--------|------|
| `max_live_runtimes` | `10` | 正常准入的 Agent runtime 最大数量。达到上限后，后续普通 runtime 获取会立即失败并返回容量错误，不会等待槽位释放。唤醒重激活在普通容量耗尽时，还可以使用单独设限的 borrowed pool 或 bypass pool。 |
| `max_borrowed_runtimes` | `1` | 为必须继续推进的编排工作临时增加的 runtime 准入量，例如子 Agent 事件到达后恢复父 Agent。借用额度与正常 runtime 槽位分开设限。 |
| `max_bypass_runtimes` | `4` | 正常 runtime 池和 borrowed pool 都耗尽时，唤醒重激活可以使用的最大 bypass 数量；达到上限后，唤醒会被拒绝，持久化消息留在队列中等待后续处理。 |
| `max_active_llm_requests` | `10` | 进程内所有编排 Agent 的 LLM 请求总并发上限。达到上限后，符合条件的请求等待。 |
| `provider_max_active_requests` | 无 | 可选的 provider 级请求并发上限，key 如 `openai`。请求必须同时满足该限制和进程总限制。 |
| `provider_max_active_hosted_requests` | 无 | 每个 provider 的 hosted 桥子请求并发上限，同时受通用并发限制约束。 |
| `provider_hosted_requests_per_minute` | 无 | 每个 provider 在滚动 60 秒内最多派发的 hosted 桥子请求数，失败和续跑也计数。 |
| `provider_hosted_retries_per_minute` | 无 | 每个 provider 在滚动 60 秒内最多派发的额外 hosted 重试数；首次尝试备用目标和正常协议续跑不计入。 |
| `model_max_active_requests` | 无 | 可选的 `provider/model` 级请求并发上限。匹配时忽略 `@high` 等 inline variant，因此 `openai/gpt-5.5` 覆盖该模型的所有 variant。 |
| `subagent_queue_messages` | `256` | 每个 SubAgent 的待处理输入消息上限。消息数或字节数任一达到上限时，新的入队会被拒绝，已排队消息不会被丢弃。 |
| `subagent_queue_bytes` | `4194304` | 每个 SubAgent 待处理输入的估算字节数上限。这是内存准入限制，不会溢写到磁盘 spool。 |
| `mailbox_memory_messages` | `512` | MainAgent inbox 和按 owner 分类的 mailbox 在内存中保留的 SubAgent 消息总数上限。 |
| `mailbox_memory_bytes` | `8388608` | 上述内存 mailbox 的估算总字节数上限。超过内存预算的持久化非 progress 消息会通过磁盘 mailbox spool 引用；progress 更新可能在内存中合并或省略。 |
| `waiting_owner_expiry_turns` | `5` | SubAgent 停在 `waiting_owner`、等待 owner 回复时允许经过的用户回合数。只有同时满足 `waiting_owner_min_wait_sec` 后，这条回合数限制才会让任务过期；`waiting_owner_max_wait_sec` 仍会无条件结束等待。 |
| `waiting_owner_min_wait_sec` | `300` | 回合数限制可以让 `waiting_owner` 任务过期前必须经过的最短墙钟时间，单位为秒。 |
| `waiting_owner_max_wait_sec` | `3600` | `waiting_owner` 任务最多等待的墙钟时间，单位为秒。达到后不论用户回合数如何都会过期；实际值不会小于 `waiting_owner_min_wait_sec`。若两者都显式配置且该最大值小于最小值，配置加载会直接失败，而不是静默钳制。 |

### 优先级和值规则

- 这些设置既可写在全局配置，也可写在项目 `.chord/config.yaml` 中。项目配置中的正数标量会覆盖对应的全局值。
- `provider_max_active_requests` 和 `model_max_active_requests` 按 key 合并：项目配置替换同名全局条目，同时保留其他全局条目。
- 标量为零或负数不表示「无限制」，而是保留继承值或内置默认值。
- provider/model map 中只有正数限制会生效。建议使用明确的 key 和正整数，不要把零当作通用的「无限制」开关。
- 三个 hosted 限制 map 同样按 key 合并，只有正数生效；项目中将某个 provider 条目设为 `0` 可取消继承的对应 hosted 限制，其他并发限制仍然生效。
- 所有限制只在单个进程内生效，不会协调多个 Chord 进程之间的配额。

### 调优建议

- 为满足 API 配额，优先设置 provider 或 model 限制，并将 `max_active_llm_requests` 保留为整体安全上限。
- `max_bypass_runtimes` 应保持较小的正数。它只用于普通槽位和 borrowed 容量都耗尽时，让唤醒重激活继续推进，不是普通吞吐量配额。
- 在内存有限的主机上，逐步降低 mailbox 消息数/字节数限制。overflow 使用持久化存储，因此更低的内存限制会以更多磁盘 I/O 为代价。
- 只有消息生产方能够处理入队拒绝，才降低 SubAgent 队列限制。这些队列不会溢写到磁盘，限制过小可能中断父子 Agent 协作。
- `max_borrowed_runtimes` 应保持较小的正数。借用槽位用于解除编排推进停滞，不用于提高普通吞吐量。
- `waiting_owner` 任务会在「回合数限制与最短等待时间都满足」或「达到最长等待时间」时过期。只有存在未答请求的任务才会过期，且其 owner 正在等你回答 `user_required` 问题时不会过期；回复以 `wake: false` 记录的 worker，或收到回复后回到等待的 worker，会一直等到 owner 处理。owner 需要更多时间回复时，可提高回合数限制或最短等待时间；只有希望任务更久保持可恢复状态时，才提高最长等待时间。
- 子代理与主代理统一使用 `context.compaction.threshold` 和模型定义中的 `compaction.threshold`，也会采用目录建议。阈值越低，压缩越早；阈值越高，保留的上下文越多。有效阈值为 `0` 时，主代理和子代理都关闭自动压缩。自动压缩开启时，两类代理都会在服务商返回上下文超限后尝试恢复；阈值为 `0` 时，主代理停止请求并提示使用 `/compact`，子代理则返回服务商错误。子代理保留同模型 usage 估算供界面显示，并使用轻量 checkpoint；与主代理一样，压力提醒和阈值压缩只依据服务商实际回报的 usage。
- 提高并发不一定更快：provider 限流、模型延迟、本地内存压力和 workspace lease 竞争都可能降低实际吞吐。应依据排队/拒绝指标和端到端延迟调参，而不是只看 CPU 数量。

## 图片生成

`image_generation` 通过 `enabled`、`model_pool` 和 `timeout_seconds` 启用独立图片模型池。图片模型用 `image_generation: {}` 标记；可由 API 地址和已知模型名推断类型，也可显式设置 `type`。默认复用 provider 的 `/images/generations` 完整生图地址、图片资源根、Gemini 版本根或匹配型号的 `:generateContent` 完整地址，仅在图片接口使用不同地址时设置 `base_url`。无法识别的 provider `api_url` 会报配置错误，不会改用官方默认地址。显式 `base_url` 用于指定图片资源根，Images API 会在其后追加 `/generations` 或 `/edits`。对话模型的 `native_image_generation` 声明服务端工具，获准时优先使用。配置与保存原图的说明见[图片生成与编辑](image-generation_CN.md)。

## MCP

Chord 支持 MCP 协议 `2025-06-18`，服务端需要协商到这一版本。初始化后的 HTTP 请求会带上协商得到的 `MCP-Protocol-Version` 请求头。

MCP server 有两种接入方式：本地命令（stdio）或远程 HTTP 地址（url）。

### 本地命令（stdio）

```yaml
mcp:
  chrome-devtools:
    command: "npx"
    args: ["-y", "chrome-devtools-mcp@latest"]
```

`command` 是要启动的可执行文件，`args` 是传给它的参数，`env` 可追加环境变量（可选）。Chord 启动该进程后，通过 stdin/stdout 用换行分隔的 JSON-RPC 通信。

### HTTP server

MCP server 可能暴露大量工具。通过 `allowed_tools` 只允许部分远端工具进入 Chord，避免把不必要的 tool schema 发送给模型：

```yaml
mcp:
  search:
    url: https://mcp.exa.ai/mcp
    allowed_tools:
      - web_search_exa
      - web_fetch_exa
```

被过滤的工具不会注册，也不会进入 LLM 工具列表。上例中 `search` 是用户自定义的 MCP server 名；Chord 只会注册 `mcp_search_web_search_exa` 和 `mcp_search_web_fetch_exa`。

### HTTP 请求头

对需要认证的远端 MCP server，可用 `headers` 指定随每个请求发送的额外请求头。像 Exa 这样的服务要求 `x-api-key`：

```yaml
mcp:
  exa:
    url: https://mcp.exa.ai/mcp
    headers:
      x-api-key: "$EXA_API_KEY"
```

以 `$` 开头的 header 值会从环境变量展开（此处即 `EXA_API_KEY`），避免把密钥写进配置文件；`$` 值展开后为空字符串属于配置错误，那等于用空凭据认证。header 名必须是合法的 HTTP header 名，值中不能包含 CR 或 LF。`headers` 只对远程（`url`）server 生效；stdio server 不发起 HTTP 请求，为它配置 `headers` 会被拒绝。协议管理的请求头（`Content-Type`、`Accept`、`Mcp-Session-Id`）由 Chord 覆盖，不会受 `headers` 影响。

### 手动（按需）启用 MCP

默认情况下，已配置的 MCP server 会自动启动，并成为默认 LLM 工具上下文的一部分。对于不是每轮对话都需要的 MCP，可设置 `manual: true`：启动时保持禁用，平时不连接该 server，也不把它的工具描述加入默认上下文，从而降低上下文开销；需要用到时再手动启用。

```yaml
mcp:
  exa:
    url: https://mcp.exa.ai/mcp
    manual: true
```

- `manual: true` 时，启动后该 server 处于禁用（灰色）状态，不会主动连接。
- 只有配置了 `manual: true` 的 server 才能在运行时通过 `/mcp` 修改状态。自动启动的 server 在 MCP 选择器中是只读的，也不会受 `/mcp enable|disable` 影响。
- 运行时可用 `/mcp`（TUI 菜单）或带参数命令启用/禁用：
  - `/mcp enable <server>`
  - `/mcp disable <server>`
  - `/mcp status`
- Agent 运行中也可以执行 `/mcp enable|disable`。当前在途的请求继续使用启动时的工具表面；下一次 LLM 请求（包括自动重试 / 恢复请求）才会应用新的执行状态。
- 默认情况下，下一次请求会重建顶层 MCP 工具表面，因此已有提示词缓存可能无法命中。模型显式开启 `compat.chat_completions.mcp_system_tools_message`、`compat.responses.mcp_additional_tools` 或 `compat.anthropic.mcp_inline_tools` 后，Chord 会把工具声明挂在固定的对话位置，并在后续请求里原位回放。禁用 server 只会拦截执行，不删除已经发出的声明，因此前缀保持稳定。所有改写对话前缀或更换选中模型的边界——上下文压缩、会话恢复、fork、切换模型——都会重置声明锚点：重建后的工具表面把当前已启用的全部 manual MCP 工具放进顶层 `tools` 数组（此时提示词缓存本来就是冷的），边界之后的新启用继续走动态声明。某个工具在历史里已有调用、但当前运行里还没声明过时，请求同样会退回顶层工具，免得它的声明落到自己的调用之后；在边界时被禁用、之后又重新启用的 server 就属于这种情况。重建本身不发提示；之后改写顶层表面的 `/mcp enable|disable` 要等新工具表面被某个请求装载过一次，才会提示缓存可能未命中。
- manual server 的启用 / 禁用意图会随会话保存：`/mcp enable` 写入该意图，`/mcp disable` 清除它；之后 resume 该会话（包括重启后 resume）时会重新连接上次处于启用状态的 manual server。连接失败不会清除意图，server 会保持「enabled (unavailable)」状态，方便之后重试，而不是悄悄退回禁用。
- 服务端原生工具仍在续跑，或模型仍在续写预填的 assistant 消息时，动态声明会等到续跑结束再挂载。重试或切换备用模型前，Chord 会同时刷新对话输入与当前启用的工具集合。

### 工具调用超时

每个 server 可以限制单次工具调用等待结果的最长时间。设置 `timeout_ms`（毫秒）：

```yaml
mcp:
  browser:
    command: /usr/local/bin/browser-mcp
    timeout_ms: 300000
```

不设置时，HTTP server 沿用 120 秒的传输默认值，stdio server 则无限等待。超时只是停止等待，不会取消 server 已经开始的工作：超时的调用按「结果未知」收口（server 可能稍后完成或已产生副作用），结果会提示模型先核实外部状态再重试。`chord doctor mcp` 会显示每个 server 的生效超时及其来源。取值范围是 1 到 86400000（24 小时）。

### 工具并发执行

模型在同一个响应里发起的调用，只要声明的资源没有冲突，就会并发调度。这包括指向同一 server 的 MCP 调用、针对不同文件的编辑，以及目标不重叠的多个 `apply_patch` 或 `delete` 调用；涉及同一文件或同一共享资源的调用仍保持模型响应中的顺序。在途调用数仍受常规工具执行上限约束。并发调用失败时，模型会收到每个调用各自的结果，可以据此决定重试、先检查受影响状态，或继续处理其它结果。

### 启动一致性

自动启动的 MCP server 仍会在 TUI 启动后异步连接，但 **第一次 LLM 请求会等待**：每个自动启动的 server 要么连接成功，要么明确失败后才会继续发起请求，以避免工具描述不一致。

### stdio server 懒启动

在 stdio MCP server 上设置 `startup: deferred` 后，Chord 恢复该 server 时可以不立即拉起进程，而是凭进程内缓存的工具目录保持工具可用，等第一次工具调用再唤醒连接：

```yaml
mcp:
  heavy:
    command: /usr/local/bin/heavy-mcp
    startup: deferred
```

`startup: deferred` 只在恢复路径生效——idle unload 之后的恢复、会话切换恢复——且要求进程内缓存的工具目录仍然有效：缓存必须是最近 30 分钟内、针对完全相同的 `command`、`args`、`env` 和 `allowed_tools` 捕获的。server 处于休眠状态时，缓存目录里的工具保持注册且可调用；第一次工具调用会连接该 server（沿用常规连接限时）然后执行，并发的首次调用共享同一次连接。如果休眠期间 server 的真实目录发生了变化，唤醒后工具表面会刷新，旧 schema 的调用收到 catalog-changed 错误，模型可以据此自行恢复。缓存缺失、过期、或对应配置已变化时，回退为立即连接。

冷启动与首次连接始终立即连接：新进程没有任何缓存目录，`startup: deferred` 不会推迟 server 的第一次连接。该字段只对 stdio server 有意义；`url` server 配置了它也按立即连接处理，`chord doctor mcp` 会显示每个 server 的生效启动模式。

此字段与 `deferred: true` 互相独立：后者照常连接，只是把 schema 暴露推迟到 `tool_search`。

### 按需加载 MCP 工具定义

在 MCP server 上设置 `deferred: true`，服务器照常连接，具体工具定义等模型调用
`tool_search` 后才加入请求：

```yaml
mcp:
  records:
    url: https://example.invalid/mcp
    deferred: true
```

只有当前 Agent 至少有一个可用且权限可见的延迟加载工具时，才会显示
`tool_search`。未启用 MCP、工具全部直接加载，或候选工具全部禁用、断连、
被权限拒绝时，不向模型提供搜索工具。

`tool_search` 接受自然语言 `query` 或准确的 `tool_names`，每次最多加载 5 个
定义，返回已加载、未找到、权限不可见、已禁用、不可用或预算不足等状态，不会执行
发现的工具。`manual: true` 仍需先 `/mcp enable`；发现不会连接或启用服务器。
从未连接过的服务器没有可检索的真实工具定义。

每个 Agent 根据自己的持久发现结果恢复已加载集合。请求使用当前 schema，同时保留
历史定义快照。已加载工具不会因为窗口大小、模型池变化或后续加载而被自动淘汰；
上下文不足时沿用模型池切换与上下文压缩机制。压缩移除发现记录后，可按名称重新加载。
工具禁用或权限撤销仍会生效，后续执行仍经过权限检查。

单次发现最多返回 5 个定义、4,096 个估算 schema token 和 12,000 字节；超过固定
返回上限的候选返回 `budget_exceeded`，不影响已经加载的工具或模型请求。

此模式在各协议上使用普通函数调用和顶层工具定义，不使用 Claude 的
`tool_reference`、OpenAI 原生工具搜索或动态 MCP 声明锚点；定义变化可能影响
前缀缓存复用。

## Agent 配置

内置角色包括 `builder`、`planner`。两者都为 `main` 模式，默认禁用 `delegate`。启用委派需定义至少一个 `mode: subagent` 角色，并在主角色的 `permission` 中将 `delegate` 设为 `allow` 或 `ask`；该权限也可按子角色名称设置规则。可新增自定义 agent 或覆盖内置 agent。Agent 文件可放在：

- `~/.config/chord/agents/`
- `.chord/agents/`

支持的文件格式：

- `.md`：YAML frontmatter 加 Markdown 正文，正文作为 system prompt。
- `.yaml` / `.yml`：普通 YAML 文档，通过 `prompt` 或 `system_prompt` 配置 system prompt。

`mode: subagent` 的角色也可以交给外部 coding agent 进程执行，见[外部 coding agent 子 Agent](./external-agents_CN.md)。

Markdown agent 示例：

```markdown
---
name: backend-coder
description: Backend developer
mode: subagent
permission:
  write: ask
  edit: ask
---

你是一个专注于后端开发的 Agent。
```

等价的 YAML agent 示例：

```yaml
name: backend-coder
description: Backend developer
mode: subagent
permission:
  write: ask
  edit: ask
prompt: |
  你是一个专注于后端开发的 Agent。
```

常用字段：

- `name`：agent 名称。省略时使用不带扩展名的文件名；显式填写时，必须与不带扩展名的文件名一致（例如 `builder.yaml` 必须声明 `name: builder`）。同一目录内不能存在重名 agent，包括 `.md`、`.yaml`、`.yml` 之间的重名；项目级 agent 仍可按既有设计覆盖同名的全局 agent。
- `description`：简短描述，在可委派给该 agent 时展示给 main agent。选人意图写在这里，Chord 没有单独的 preferred tasks / write mode 标注。角色能不能写文件、能不能运行命令，由它的 `permission` 规则决定。
- `mode`：`main` 表示 MainAgent 角色，`subagent` 表示 SubAgent。为空或其他值时按 `main` 处理；`sub_agent` 和 `sub` 也可作为 SubAgent 别名。只有委派角色能看到至少一个 `subagent` 角色，`delegate` 工具才会注册；因此没有任何 subagent 定义的配置根本不存在委派面，这通常就是 `delegate` 看起来消失的原因。
- `model_pools`：可选的有序池名列表，用于限制该 agent 可使用的池。池定义位于 `config.yaml` 顶层 `model_pools`；省略时，该 agent 可使用所有顶层池并按池名排序。`openai/gpt-5.5@high` 这类 inline variant 写在池定义中。
- `variant`：model ref 未写 `@variant` 时的默认 variant。
- `permission`：该 agent 的逐工具权限策略。权限直接保存在 agent 配置文件中；确认弹窗里选择「记住规则」时，`project` 会更新当前项目的 `.chord/agents/<role>.yaml`，`global` 会更新用户配置目录的 `agents/<role>.yaml`（默认 `~/.config/chord/agents/<role>.yaml`），不会写入单独的 permissions 文件夹。部分编排工具有特殊语义（`delegate` 的 pattern 会匹配 `agent_type`，并联动控制委派工作相关能力，如 `cancel`；`handoff` 和 `done` 的 `allow` / `ask` 都表示工作流可用，并由 Chord 自己的确认 gate 控制关键节点）。依赖精细控制工具规则前，请先阅读[权限与安全](./permissions-and-safety_CN.md#特殊权限语义)。
- `mcp`：作用域限定在该 agent 的增量、自动启动 MCP 配置。Agent MCP 不能与最终生效的全局/项目 `mcp` server 重名，否则启动时报错；也不能设置 `manual: true`，因为运行时 MCP 控制只管理顶层 server，如需手动启停请改在项目/全局配置中声明。要继承顶层 server，请删除 agent 中的重复项；要使用独立私有 server，请改名；要为整个项目替换顶层 server，请在 `.chord/config.yaml` 中覆盖。不同 agent 可以使用相同的私有 server 名称而互不共享连接，同一 agent 定义的多个实例则会复用连接。
- `delegation`：本 agent 定义的委派限制；超过上限或使用负数会导致配置报错：
  - `max_children`：该 agent 同一时刻可拥有的直接活跃子任务数上限。默认 `10`，上限 `64`。
  - `max_depth`：嵌套委派可达到的深度。它按**被委派 worker 自己的定义**生效：一个 SubAgent 能否再往下委派，看的是它自己声明的 `delegation.max_depth` 和当前所处深度，而不是父角色或根角色的设置；根角色把 `max_depth` 设为 `1`，挡不住一个声明 `max_depth: 8` 的子角色继续嵌套。默认 `1`（第一层 SubAgent 要往下委派，必须由它自己的定义提高该值），上限 `8`。
  - `child_join`：SubAgent 委派出的子任务是否并入它自己的任务生命周期（默认 `true`）。开启时，owner 不能在有已加入的子任务仍在运行时完成：`complete` 会被延迟，直到这些子任务结束或被显式停止；owner 若被取消或失败，也会连带取消已加入的子任务。关闭时，owner 可以提前收工，仍在运行中的子任务会与它解绑并转由 main agent 继续托管，而不是被连带取消。该选项只影响嵌套委派：main agent 直接委派出的子任务从不并入，因为 main 本身不是任务。
- `prompt` / `system_prompt`：纯 YAML agent 文件中的 system prompt。设置其中任一个会**整块替换**该角色本来会获得的内置 prompt 块。
- `prompt_preset`：按能力而非角色名选择内置角色 prompt 块，可选值为 `planning` 和 `none`。`planning` 会注入内置规划块（计划文档命名与格式、直接回答与产出计划的判断、handoff 时序、计划质量要求），同时抑制 bug triage 块，后者与规划工作流自带的调查提纲重复。`none` 表示不注入任何内置块。省略该字段时，无论角色叫什么都不获得内置块，角色名不参与选择，因此自定义的 `planner` 角色需要显式声明 `prompt_preset: planning` 才能保留规划块。填写未知值会导致配置报错。
- `prompt_append`：追加在最终生效的角色 prompt 之后，即 preset 块之后，或角色用 `prompt` / `system_prompt` 替换了基础块时追加在其后。用它可以在不接管整块维护责任的前提下补充项目约定，同时保留 preset 中随角色可见工具自适应的措辞。

复用内置规划块的自定义角色：

```yaml
name: architect
description: 架构规划角色
mode: main
prompt_preset: planning
prompt_append: |
  每份计划文档都要引用对应的 ADR 编号。
permission:
  "*": deny
  read: allow
  grep: allow
  glob: allow
  write:
    .chord/plans/*: allow
  handoff: allow
```

示例：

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

在这样的 allowlist 里，开头的 `"*": deny` 覆盖了所有你没列出的工具，因此角色需要什么就必须写什么。有两个例外值得知道，否则容易被误认为功能坏了：

- `compact_context` 和 `done` **不受**该通配规则约束。让它们各自变得可用的那个开关（前者是 `context.compaction.model_driven`，后者是开启 loop）本身就是授权，因此这个角色不必列出它们也能使用模型驱动压缩和 loop 模式。确实想收回某个工具时，指名写出来即可（例如 `done: deny`）。详见[权限与安全](./permissions-and-safety_CN.md)。
- 其余工具都按常规规则处理。`todo_write` 和 `question` 在这里就是普通工具：不列出它们，意味着模型不再维护 TODO 列表，并改用纯文本向用户提问而不是结构化弹窗。两者都会平滑降级，按需添加即可。

## 上下文管理

长会话的上下文处理涵盖**上下文压缩（Compaction）**（调用 LLM 生成摘要并改写会话历史）和**上下文剪裁（Reduction）**（请求前剪裁过时工具输出），两者都通过顶层 `context:` 配置，详见独立页面：[上下文管理](./context-management_CN.md)。

## 工具后诊断

`edit`、`apply_patch` 或 `write` 修改文件后，Chord 可以把语言诊断追加到工具结果里，让模型立刻看到编译或 lint 问题。这由 `diagnostics` 配置控制，默认对 Python 启用（LSP 语义后端 + Ruff quick 回退）。设 `diagnostics.enabled: false` 可整体关闭这条流水线。

Chord 的原生文件工具会在同步 `textDocument` 前向匹配的 LSP 服务发送 `workspace/didChangeWatchedFiles` 文件事件：`write` 新建文件发送 Created，覆盖已有文件和 `edit` / `apply_patch` 发送 Changed，`delete` 成功删除文件发送 Deleted。这让 Pyright、TypeScript、gopls、rust-analyzer 等服务更容易及时刷新项目图，减少「新建模块已存在但 import 仍报 unresolved」的暂态误报。诊断仍会在文件工具结果中即时返回，便于模型判断问题是否由本次改动引入；但通过 `shell` 或外部程序创建/删除的文件目前不会由 Chord 的原生文件工具自动上报为文件系统 watcher 事件。

Python 使用两个后端：

- `diagnostics.python.semantic_backend`：主 LSP 服务（默认 `pyright`）。其 `server` 字段必须与 `lsp` 下的某个 server key 一致，语言服务器才真正配置生效。
- `diagnostics.python.quick_backend`：一次性回退命令（默认 `ruff check`），用于大文件，或语义后端不可用时。

`diagnostics.python.large_file.{line_threshold, byte_threshold, strategy}` 决定文件多大时改用 quick backend 而非语义后端；`run_semantic_when_quick_unavailable: true` 会在 quick backend 缺失时，对大文件也强制跑语义后端。Ruff quick diagnostics 不更新 LSP 侧边栏，其诊断发现只出现在 `edit`、`apply_patch` 或 `write` 结果中。没有诊断发现或没有检查器可运行时，结果不追加内容；检查器缺失或执行失败的原因记录在 `chord.log` 中。

推荐 Python 配置骨架：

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

`diagnostics.python.output.{max_near_diagnostics, max_outside_diagnostics, max_total_diagnostics, near_range_before_lines, near_range_after_lines}` 控制追加诊断文本的长度，并按错误/警告优先于 info/hint 的顺序展示。完整字段表见[配置字段速查表](#配置字段速查表)。

### 其他语言的诊断等待

Python 之外的文件类型，只要配置了对应的语言服务，Chord 都会在写入后等待该服务的诊断并追加到工具结果里。等多久取决于服务是否已在运行：

- 服务已在运行：等 `diagnostics.lsp.wait_timeout_ms`（默认 `3000`）。
- 这次写入需要启动服务，或服务启动尚未满 8 秒：连接、同步和诊断等待共用约 2.5 秒前台预算。到点后仍在进行的同步会在后台完成。`wait_timeout_ms` 只限制其中的诊断等待，不缩短连接和同步时间。

工具结果中，被编辑的文件只显示本次已确认的诊断。只有部分服务确认时，Chord 会显示这些服务的诊断，并注明结果不完整。超时时若没有已确认的结果，则本次编辑仍未验证。

等待结束或后台同步完成后，Chord 会为被写版本保留 15 秒补送窗口。窗口内的诊断可随下一次请求送达，前提是同一服务之后没有同步其他文件，且文件仍匹配该版本。TypeScript 等不提供文档版本的服务无法补送这类结果；Chord 会在首次等待时为 TypeScript 保留短暂的稳定窗口。补送的带版本结果即使没有问题，也会更新文件已保存的审查计数。

`diagnostics.lsp.wait_timeout_ms` 只接受全局配置，Chord 会忽略项目配置中的同名键。值必须为正数；想基本不等诊断，可配 `100`–`500`。

冷启动的负担可以靠减少服务要加载的内容来降低。对 gopls，大仓库可以这么配：

```yaml
lsp:
  gopls:
    command: gopls
    args: ["-remote=auto", "-remote.listen.timeout=5m"]  # 跨会话复用一个 daemon
    env:
      GOGC: "50"                                       # 存活堆涨到 1.5 倍即 GC，而非默认的 2 倍
    file_types: [".go"]
    options:
      gopls:
        directoryFilters: ["-**/node_modules", "-vendor", "-**/testdata"]  # 跳过不含 Go 代码的目录
```

这些都是 gopls 的上游功能，Chord 只负责透传。`-remote=auto` 让 gopls 以 daemon 方式常驻，后续会话可复用热进程；它不会缩短首次 workspace 加载。`directoryFilters` 才能缩短它——把目录排除出分析范围（vendor 由 gopls 自己豁免，排除它是安全的）。daemon 只有在二进制 build ID、socket 目录和用户名都相同时才共享。Chord 默认给 gopls 一个固定的 socket 目录（`<state_dir>/run`，按需创建；可用 `lsp.gopls.env.XDG_RUNTIME_DIR` 覆盖）——如何选 `memoryLimit`、为什么 `GOGC` 能压低冷启动峰值、socket 目录的解析规则，见 [LSP 配置](customization_CN.md#lsp)。

桌面环境默认不配置 `memoryLimit`。只有测量显示存在持续内存压力，且明确的进程级资源预算足以支持额外 GC 开销时才添加它；它只是单个 gopls 进程的软目标，不是硬上限，也不是所有进程的总量限制。

要查看 daemon 数量及内存占用，应数 `gopls serve` 进程，而不是那些轻量的 `-remote=auto` 转发进程：

```sh
ps -Ao pid,rss,command | grep '[g]opls serve'
```

工具结果里追加的诊断包含编辑文件自身的问题，以及与任一编辑文件同目录的其他文件缓存问题（Go 按目录编译包，workspace 诊断会覆盖被诊断包里的所有文件）。同一个其他文件诊断每个会话只附加一次：该诊断从服务器发布集合中消失后，问题再次出现才会重新报告。

后续编辑也不会重复：已经告知过模型的问题再复述一遍只是浪费上下文，因此仍然存在的诊断保持抑制，只报告发生变化的部分。而被修复掉的问题（被其他 agent 改好、被复制覆盖、或被 `git checkout` 还原）不会继续从缓存里报出来：文件一旦与诊断计算时的内容不再一致，缓存诊断就先被扣下；等服务器发布的集合里不再包含它，就彻底丢弃。

恢复会话时抑制状态不会被清空，而是从恢复的对话记录里还原已渲染过的诊断，因此 `--continue` 不会重复播报同一段对话中已经可见的问题。

文件自服务器上次发布诊断以来已在磁盘上变化（比如被其他编辑器或进程修好）时，Chord 会先跳过其缓存诊断；等 Chord 同步该文件并收到 fresh diagnostics 后才重新采用，避免把过期结果当成当前问题。

## Provider/model 诊断

```bash
# 用代表模型冒烟测试所有 provider
chord doctor models

# 测试单个 provider 的代表模型
chord doctor models --provider openai

# 测试精确模型或 variant
chord doctor models --model openai/gpt-5.5@high
chord doctor models --provider openai --model gpt-5.5@high

# 独立审计模型池中的每个条目
chord doctor models --pool thinking
```

该命令适合做认证、endpoint、transport、模型存在性以及 variant tuning 的冒烟测试。它读取的配置视图与正常运行时一致：会先加载全局配置，再叠加项目级 provider / proxy / model 覆盖。Pool 诊断会逐项独立请求，不走正常 fallback 链。

## 维护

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

`size_check_on_startup` 在启动时把 state/cache 体积写进日志，超过 `warn_state_bytes` / `warn_cache_bytes` 时告警，不做任何删除。

`cleanup` 在有策略启用时于启动阶段后台执行一次清理：

- `sessions` 删除最近活动时间早于 `retain_days` 的会话目录。活动时间与会话列表、`--continue` 使用同一个口径。会话目录是对话的唯一本地副本，所以该策略默认关闭。
- `llm_dumps` 删除会话 `dumps/llm/` 下早于 `retain_days`、已写完的 `.json` 转储文件，保留临时文件和空目录。转储只在 `log_level` 为 `debug` 时产生，属于调试产物。两条策略都会跳过正在使用的会话，包括执行清理的进程自己打开的会话。
- `retain_days` 省略时 sessions 用 30、llm_dumps 用 1；取值范围 1 到 36500。
- `max_files` 限制单个会话 `dumps/llm/` 目录最多保留多少个转储文件：每次写入转储后，超出上限的最旧文件会被删掉。省略或为 0 表示不限制。它在写入转储时生效，因此 `enabled` 为 false 时同样生效，并且只接受全局配置。
- 只接受全局配置：清理覆盖配置的会话根目录下全部项目，项目配置不能开启它。

策略内出现未知键、类型错误或越界值时，Chord 禁用该策略并告警；`cleanup` 层出现未知键时，两条策略都会禁用。YAML 别名和合并也遵守这些校验。无法检查活动文件的会话会跳过，删除动作写入日志。用 `chord cleanup sessions|dumps --older-than <duration>` 预览候选；手动清理默认只预览。

## 配置字段速查表

下面是 `config.yaml` 的全部顶层 key（同时适用于全局 `~/.config/chord/config.yaml` 和项目级 `.chord/config.yaml`）。除特别注明外，所有 key 均可选。

| Key                     | 类型                  | 默认值                          | 适用层级                 | 简述                                                                                                                  |
| ----------------------- | --------------------- | ------------------------------- | ------------------------ | --------------------------------------------------------------------------------------------------------------------- |
| `providers`             | `map[name]Provider`   | —                               | global / project         | 各 provider 的配置（`type`、`api_url`、`preset`、`emulate`、`key_rotation`、`key_order`、`models`、`compress`）。见 [最小 provider 配置](#最小-provider-配置)。 |
| `emulation`             | object                | 关闭                            | global / project         | 按客户端定义 wire 身份 payload（`codex`、`claude`）。启用由 provider/model 级的 `emulate` 键单独选择。见 [客户端模拟](#客户端模拟)。 |
| `model_templates`       | `map[name]YAML`       | 空                              | global                   | 仅用于 YAML anchor 命名空间；条目可通过 alias 复用，不会直接作为运行时模型定义。 |
| `model_pools`           | `map[name][]ref`      | —                               | global / project         | 可复用的命名模型池，元素为完整 `provider/model[@variant]` ref。见 [模型池](#模型池)。           |
| `thinking_translation`  | object                | 关闭（`max_chars: 1000`）        | global / project         | 可选的 thinking / reasoning 卡片附加翻译预览。需要 `target_language` 和 `model_pool`；失败只跳过受影响的 thinking block。 |
| `context`               | object                | 见下文                          | global / project         | `compaction`（上下文压缩）和 `reduction`（上下文剪裁）两项配置。见[上下文管理](./context-management_CN.md)。 |
| `diagnostics`           | object                | 启用（Python LSP + Ruff 回退）  | global                   | `edit`、`apply_patch` 或 `write` 完成后追加的诊断信息。`diagnostics.python.semantic_backend` 是主 LSP 服务（默认 `pyright`）；`diagnostics.python.quick_backend` 是一次性回退命令（默认 `ruff check`）。`diagnostics.python.large_file.{line_threshold, byte_threshold, strategy}` 决定大文件何时走 quick backend；`run_semantic_when_quick_unavailable: true` 在 quick backend 不可用时仍强制跑语义诊断。`diagnostics.python.output.{max_near_diagnostics, max_outside_diagnostics, max_total_diagnostics, near_range_before_lines, near_range_after_lines}` 控制追加文本的长度和剪裁窗口。`diagnostics.lsp.wait_timeout_ms`（默认 `3000`）限制非 Python 文件在已运行语言服务上的诊断等待；冷启动用更短的固定总预算，没等到的诊断随下一次请求补送。诊断按严重级别优先展示（错误/警告优先，仍有名额时再显示 info/hint）。设 `diagnostics.enabled: false` 可整体关闭。 |
| `skills`                | object                | 空                              | global / project         | `paths: [...]` —— 在默认目录外追加 skill 目录。                                                                     |
| `confirm_timeout`       | int（秒）             | `0`（不超时）                   | global / project         | 确认等待的超时；`0` 表示永远等。                                                                                      |
| `confirm_ask_policy` | string | `wait` | 全局 / 项目 | `wait` 请求批准；`deny` 立即拒绝适用工具的权限确认。见[无人值守权限处理](#无人值守权限处理)。 |
| `question_timeout` | int（秒） | `0`（无限等待） | 全局 / 项目 | 仅 optional 问题获得入口后无回答关闭为 `no_response`；介入后永久停用。必要确认使用五分钟期限；已上报活动会重置计时，无法上报活动的客户端从展示时固定计时。此设置不影响必要确认。 |
| `question_auto_select_timeout` | int（秒） | `0`（关闭） | 全局 / 项目 | 对明确允许默认方案的单选题启用自动采用；`60` 为一分钟。获得入口后开始，介入后永久停用。默认决策不表示用户授权。 |
| `diff`                  | object                | `{inline_max_columns: 200}`     | global / project         | TUI diff 渲染。`inline_max_columns` 限制单行 inline diff 宽度。                                                    |
| `desktop_notification`  | bool                  | `false`                         | global / project         | 启用本地 TUI 终端通知；Chord 按终端自动选择 OSC 9 或 OSC 777，并在每次通知时附一声终端铃声（BEL）（不支持的终端通常会忽略该序列；见[平台说明](./platforms_CN.md#desktop_notification终端通知)）。 |
| `desktop_notification_foreground` | bool | `true` | global / project | TUI 聚焦时是否发送本地终端通知（转义序列和铃声一起）；设为 `false` 后仅在终端失焦时通知。 |
| `progress_reminder`     | bool                  | `false`                         | global / project         | 长工具链里按需开启 `PROGRESS REMINDER` 进度提醒，默认关闭。见[进度提醒](#进度提醒)。 |
| `prevent_sleep`         | bool                  | `false`                         | global / project         | Agent 工作期间申请阻止 macOS/Linux/Windows 主机休眠，受平台条件限制。                                              |
| `keymap`                | `map[action][]key`    | 见 [快捷键：Action 名速查](./keybindings_CN.md#action-名速查) | global / project | 覆盖键位绑定。Action 名采用 lower snake_case。                                                                       |
| `commands`              | `map[/cmd]text`       | 空                              | global / project         | 自定义 slash 命令；`"/cmd"` → 作为用户消息发送的文本。见 [扩展与定制：自定义 slash 命令](./customization_CN.md#自定义-slash-commands)。 |
| `ime_switch_target`     | string                | 空                              | global / project         | 进 Normal 模式时传给 `im-select` / `im-select.exe` 的 IM 标识。                           |
| `log_level`             | string                | `info`                          | global / project         | `debug` / `info` / `warn` / `error`。`debug` 输出较多。                                                              |
| `paths`                 | object                | XDG 默认值                      | 仅 global                | `state_dir`、`cache_dir`、`sessions_dir`、`logs_dir`。会被 CLI flag 与 `CHORD_*` 环境变量覆盖。                       |
| `maintenance`           | object                | 关闭                            | 仅 global                | `size_check_on_startup`、`warn_state_bytes`、`warn_cache_bytes`、`cleanup`（启动期保留期清理，见「维护」）。 |
| `lsp`                   | `map[name]Server`     | 空                              | global / project         | 各 language server 的配置。见 [扩展与定制：LSP](./customization_CN.md#lsp)。                                      |
| `mcp`                   | `map[name]MCP`        | 空                              | global / project / agent | 各 MCP 服务器的配置。见 [MCP](#mcp)。                                                                              |
| `hooks`                 | object                | 空                              | global / project / agent | 按触发点分组的 hooks。见 [Hooks](./hooks_CN.md)。                                                                    |
| `max_output_tokens`     | int                   | `64000`                        | global / project         | 全局输出 token 上限。实际请求还会受各模型 `limit.output` 限制；reasoning 请求同样遵守该上限。                      |
| `stream_retry_rounds`   | int                   | `0`（重试直到成功/取消）       | global / project         | 公开 LLM 流式请求中每个模型池目标的请求尝试硬上限。`0` 表示每个目标一直重试，直到成功、取消或终态失败。              |
| `proxy`                 | string                | 空（用环境变量或直连）          | global / project         | 全局代理 URL：`http://...` / `https://...` / `socks5://...`，或 `direct` 表示完全无视代理环境变量。未配置时，标准 `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` 生效。可按目标单独覆盖：provider 的 `proxy` 字段和 `web_fetch.proxy`。见 [网络代理](./environment_CN.md#网络代理)。 |
| `web_fetch`             | object                | 空                              | global / project         | `user_agent`、`proxy`（省略时继承全局；空字符串 = 显式直连）。见 [WebFetch](#webfetch)。                                |
| `worktree`              | object                | 空                              | global / project         | `branch_prefix` 决定 worktree 分支名前缀，`root` 决定 checkout 建在哪里（相对路径以仓库根为基准；默认仍在仓库之外的 state 目录下）。见 [Worktree 用法](./usage_CN.md#worktree)。 |
| `image_generation`      | object                | 关闭                            | global / project         | `generate_image` 使用的图片模型池，见[图片生成](#图片生成)。 |
| `hosted_tools`          | object                | 空                              | global / project         | 服务端托管工具（如网页搜索）及其路由，见 [Hosted tools](#hosted-tools)。 |
| `orchestration`         | object                | 内置上限                        | global / project         | 委派工作的并发与运行时上限，见[多 Agent 编排资源限制](#多-agent-编排资源限制)。 |
| `memory`                | object                | 关闭                            | global / project         | 项目记忆自动抽取，见[项目记忆](#项目记忆自动抽取)。 |
| `workflow`              | object                | 关闭                            | global                   | 声明式工作流，见[声明式工作流](#声明式工作流)。 |
| `input_history`         | object                | 10,000 条 / 32 MiB              | global                   | 已保存输入历史的上限，见[输入历史](#输入历史)。 |

### 无人值守权限处理

设置 `confirm_ask_policy: deny` 后，TUI、ACP 和 headless 会话会立即拒绝适用工具的权限确认。主代理和 Chord 子代理收到说明策略决定的工具错误后，可以换用其他方式继续任务。被拒绝的调用不会弹出确认。headless 客户端可订阅 `tool_ask_policy_denied` 事件。

策略覆盖普通工具及 `delegate`、`handoff`、`cancel`。`compact_context` 的显式确认、`done` 与循环干预确认、问题、外部工作进程的权限请求仍按各自规则处理，会话仍可能在这些位置等待。需要无人值守执行的适用工具应配置为 `allow`。

默认值为 `wait`，空值也选择 `wait`。有效的项目级配置覆盖用户级配置；无效项目值会产生配置诊断，并保留继承值。`confirm_timeout` 控制交互确认等待多久，`deny` 则跳过适用权限确认的等待。YOLO 权限处理优先，已经由 YOLO 放行的确认不会被此策略拒绝。

### Provider 字段参考

Chord 会自动向 OpenAI 系 provider 传递会话标识，用于缓存和路由亲和性。有会话标识时，Chat Completions / Responses HTTP 请求包含 `X-Session-Id` 和 `session-id` 请求头；Responses 请求在端点接受时还会发送 `prompt_cache_key`（见 `compat.responses.send_prompt_cache_key`）。Codex / ChatGPT 通道使用 `session-id`、`thread-id` 和 `x-client-request-id`，这些请求头与已发送的 `prompt_cache_key` 使用相同身份。稳定标识有助于保持缓存亲和性，实际命中仍取决于模型、请求前缀和服务端缓存状态。

Chord 为每个 client 管理独立身份。主代理使用 Chord 会话 ID，子代理使用 `<session>:sub:<instanceID>`；恢复同一实例时身份不变，任务重新激活并创建新实例时会获得新身份。身份变化时 WebSocket 会重新建连，避免沿用其他会话的请求头。

Anthropic prompt caching 由 `cache_control` block 驱动；Chord 还会自动发送 JSON 格式的 `metadata.user_id`，其中包含稳定匿名的 `device_id`，以及由本地 / provider 身份派生出的稳定路由 `session_id`。这些 Anthropic metadata 字段不能手动配置。在 `explicit` 模式（Anthropic 模型默认）下，Chord 按优先级放置最多 4 个 `cache_control` 断点：最后一个 system block、冻结的已剪裁前缀边界（当渐进式剪裁已冻结稳定前缀时）、最新的持久化消息、最后一条 assistant 消息，使长 agent loop 能复用冻结的历史前缀，而不是每轮重新写入移动的尾部。最新断点会刻意跳过 request-scoped overlay（追加在对话尾部的运行时提示），因为这些内容在下一次请求中就不存在了，写在它们之后的缓存条目永远不可能被读回。

对于 Anthropic 模型，`prompt_cache.ttl` 接受 `5m`（省略时的默认值）和 `1h`，且在 `auto` 与 `explicit` 两种模式下都会应用到 Chord 放置的每一个断点：

```yaml
providers:
  anthropic:
    models:
      claude-sonnet-4-5:
        prompt_cache:
          ttl: 1h
```

Gemini 在 Chord 当前的 `generateContent` transport 中没有简单的逐请求 session-id cache key；它的缓存信号来自 provider 专用 cached-content API / usage 字段，而不是 Chord session id header。

| 字段          | 类型   | 说明                                                                                                                                                |
| ------------- | ------ | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| `type`        | string | `messages` / `chat-completions` / `responses` / `generate-content`。省略时按 `api_url` 或 `preset` 自动推断。                                       |
| `api_url`     | string | 接口地址。Chord 根据 URL path 自动识别 provider type，忽略 query string 和 fragment。Gemini 用原生 API 版本根（如 `/v1beta/`），Chord 自动附加 `/models/{model}:streamGenerateContent?alt=sse`。Azure Responses 的 `?api-version=...` 是可选项，可用于固定特定 API 版本。 |
| `preset`      | string | 可选 `openai`、`anthropic`、`gemini` 或 `codex`（OpenAI Codex / ChatGPT OAuth），分别选择对应的官方端点契约。Azure OpenAI Responses 使用普通 `type: responses` provider，配合 `auth_scheme: api-key`、`store: true`，并在 `compat.request_overrides.headers` 中将 Codex 身份 header 置为 `null`。 |
| `trust_http_400`| bool   | 是否把 HTTP 400 视为终止性请求错误。`preset: codex` 默认 `true`；其他 provider 默认 `false`，因为聚合/代理网关常把上游过载包装成 400。 |
| `retry_after_max_s`| int    | 未显式配置重试节奏时，`Retry-After` 的最长等待秒数（1-86400）。`preset: codex` 默认 `86400`；其他 provider 默认 `3600`。 |
| `key_rotation`| string | `on_failure`（默认）/ `per_request`。控制何时重新选择 credential / API key。                                                                    |
| `key_order`   | string | `sequential`（非 Codex 默认）/ `random` / `smart`（仅 Codex）。控制在候选 key 中如何选择。                                               |
| `retry_backoff`| string | `exponential`（默认）/ `fixed` / `none`。控制每个目标由 Chord 生成的重试等待；显式设置后会覆盖该 provider 可重试目标收到的 `Retry-After`。已确认的配额重置与凭据硬状态仍然优先。每个目标配置的指数退避按它自己的连续失败次数递增。`none` 下，目标因服务器错误没有产生可用回复时，仅在模型池中不再有其它未耗尽目标时才立即重试；只要仍有可用兄弟目标（包括正在等待自身退避或冷却的目标），就按自身连续失败次数使用内置失败梯子——1s 起每次失败翻倍并加入抖动、封顶 20s——避免单个目标拖住其它模型。从未到达服务器的请求（DNS 解析、连接建立、TLS 验证）在任何设置下都使用该梯子；最终等待取梯子与所配置退避中较大者。 |
| `retry_delay_ms`| int   | 每个目标的重试退避和普通 429 冷却的基准值或固定值，单位毫秒，可取 `0` 到 `60000`；`0` / 省略默认 1000ms。即使省略 `retry_backoff`，只要写出该字段（包括显式 `0`）就算覆盖。`none` 模式下忽略。超出范围的值会记录日志并回退默认值，不会中断启动。 |
| `compress`    | string | 上游请求体的压缩编码：`off`、`gzip` 或 `zstd`；不设即用 preset 默认值——`preset: codex` 发送 `zstd`，其他 preset 按原文发送。只在压缩能缩小体积时生效。布尔值无效：会被忽略并由 `chord doctor config` 报告。 |
| `proxy`       | string | 三态 — 省略（默认）继承全局 `proxy`；`""`（空字符串）强制直连并绕过代理环境变量；`http://...` / `https://...` / `socks5://...` 使用指定代理。见 [网络代理](./environment_CN.md#网络代理)。 |
| `response_header_timeout` | int | 从发起 HTTP 请求到收到响应头的秒数，包括建连与上传。`0` / 省略时流式请求等 25 秒，非流式请求不限；正数对两者都生效。 |
| `stream_idle_timeout` | int | 该 provider 的流式空闲超时，单位秒。`0` / 省略表示使用内置 SSE/WebSocket idle 默认值。 |
| `stream_total_timeout` | int | 单条流的墙钟上限，单位秒，也包括 Responses WebSocket 读等待。`0` / 省略表示不设上限——持续产出数据的流不会仅因耗时被截断。 |
| `websocket_handshake_timeout` | int | Responses WebSocket 握手超时，单位秒。`0` / 省略表示使用内置默认值。 |
| `responses_websocket` | bool | 通过 WebSocket 发送流式 Responses 请求。`preset: codex` 默认开启；其他 provider 仅在设为 `true` 时启用。见 [Responses WebSocket 传输](#responses-websocket-传输)。 |
| `supported_service_tiers` | 列表 | provider 级默认可接受的非 standard tier，例如 `[fast, slow]` 或 `[fast, ultrafast]`；模型条目可覆盖。 |
| `parallel_tool_calls` | bool | `true` — provider 级 Responses / Chat Completions 工具并行默认值；模型和变体配置会覆盖它。 |
| `compat.responses.*` | object | 协议默认值 — provider 级 Responses 可选字段开关：`send_store`、`send_reasoning_include`、`send_tool_choice`、`send_prompt_cache_key`、`send_prompt_cache_options`、`send_prompt_cache_breakpoint`、`send_max_output_tokens`、`mcp_additional_tools`。 |
| `compat.responses.send_prompt_cache_options` | bool | `false` — 在开启 `send_prompt_cache_breakpoint` 时允许顶层 `prompt_cache_options` 策略字段。Chord 只在需要 explicit 模式的请求中发送它；implicit 请求会省略，因为 implicit 就是 API 默认值。要与断点开关一起开启才能使用显式缓存。对接受标记但拒绝顶层字段的网关保持 `false`。 |
| `compat.responses.send_prompt_cache_breakpoint` | bool | `false` — 给 GPT-5.6 及之后 Responses 模型的合格输入内容块打 `prompt_cache_breakpoint` 标记。只为确认支持显式缓存断点的端点开启；默认与 Codex 一致，不发送任何显式缓存字段。关闭时也会省略只用于选择断点策略的 `prompt_cache_options`。 |
| `compat.responses.mcp_additional_tools` | bool | `false` — 把运行时 manual MCP schema 挂成固定位置的 `input[type="additional_tools"]` item，不改写顶层 `tools`。只为已确认接受该 item 的 Responses endpoint / 模型开启。挂载形态跟随当前选中的目标；请求最终落到不接受该 item 的池成员时，Chord 会把声明并入该请求的顶层 `tools` 数组。 |
| `compat.hosted_tools` | list | （空）— 允许该 provider 的模型提供的 hosted 工具名列表。使用 hosted 桥时，每次调用另发一条请求，在那里按 provider 类型声明工具，Chord 把 provider 返回的结果作为普通工具结果返回。主请求内的搜索需要上文所述的独立原生预授权。只为确认支持该声明的端点启用：端点拒绝声明时调用会带着端点返回的原因失败，端点静默忽略时错误会提示检查这个列表。条目形状见 [Hosted tools](#hosted-tools)。 |
| `compat.apply_patch.enabled` | bool | 三态 — 省略时按模型名推断。`true` 保留 `apply_patch`（同时隐藏 `edit`、`write`、`delete`）；`false` 退回 `edit`，`write`/`delete` 重新可见。gpt-5 及之后家族（`gpt-5`、`gpt-5-mini`、`gpt-5-nano`、`gpt-5-codex`、任意 `gpt-5.*` 名称，以及 `gpt-6.2-astra` 等更高的主版本）和 `codex-auto-review` 默认 `true`；`gpt-oss-*`、gpt-3.5、gpt-4/4o、o 系列及非 OpenAI 模型默认 `false`。 |
| `compat.apply_patch.freeform` | bool | 三态 — 省略时按模型名和 wire 类型推断。`true` 把 `apply_patch` 作为 freeform custom tool 发送（`type: "custom"`，随请求带上 grammar）；`false` 按 JSON function tool 发送。gpt-5 及之后家族名称和 `codex-auto-review` 在 Responses 端点上默认 `true`；非 Responses wire 一律默认 `false`（没有 custom tool 类型）。接受 Responses 但拒绝 custom tool 的主机没有内置例外：请在那里设置 `false`；只有确实支持 custom tool 的网关才设 `true`。 |
| `compat.chat_completions.send_stream_options` | bool | `true` — 对拒绝 `stream_options` 的网关设为 `false`；此时流式 token usage 不再可用。 |
| `compat.chat_completions.infer_finish_reason` | bool | `false` — 对结束流时不发 `finish_reason` 的兼容网关，自动推断为正常的 `stop` / `tool_calls` 完成；不开启时这类流会被当成中断处理。 |
| `compat.chat_completions.requires_tool_result_name` | bool | `false` — 对要求 tool result 消息同时携带 `name` 和 `tool_call_id` 的网关，回填配对的工具名。 |
| `compat.chat_completions.requires_assistant_after_tool_result` | bool | `false` — 对不接受 tool result 后直接跟 user 消息的网关，在中间插入一条合成 assistant 消息。 |
| `compat.chat_completions.mcp_system_tools_message` | bool | `false` — 把运行时 manual MCP schema 挂成固定位置的 `role: system` 消息，消息只带 `tools`、不带 `content`，不改写顶层 `tools`。只为已确认接受 Kimi 兼容动态工具形态的模型开启。挂载形态跟随当前选中的目标；请求最终落到不接受该形态的池成员时，Chord 会把声明并入该请求的顶层 `tools` 数组。 |
| `compat.anthropic.mcp_inline_tools` | bool | `false` — 把运行时 manual MCP schema 挂成对话中段固定位置的 `role: system` 消息，内容块按值携带 `tool_addition` 工具定义（Anthropic `inline-tools` beta），不改写顶层 `tools`。只为已验证接受对话中段 system 消息的端点开启——官方 Anthropic Messages API，以及确认会透传的网关；多数第三方 Anthropic 兼容网关会拒绝或忽略这类消息。请求携带声明时 Chord 会发送 `anthropic-beta: inline-tools-2026-09-15` 头；不接受该形态的池成员收到的请求会把声明并入其顶层 `tools` 数组。 |
| `compat.chat_completions.keep_reasoning_effort` | bool | `false` — 本轮回放的 assistant tool-call 消息没有 `reasoning_content` 时，仍保留 `reasoning_effort` 与 reasoning 请求覆盖项。默认行为下 Chord 会把缺少 reasoning content 判定为该后端无法回放 reasoning，在本回合后续请求中剥离这些控制项；对接受 reasoning 控制、但没有 reasoning 回放契约的后端（例如走 Chat Completions 线路的 Grok）开启。它只保留请求侧控制项，不会为校验回放历史的后端（带 tools 的 DeepSeek、Kimi K3、Qwen `preserve_thinking`）补上 reasoning content。 |
| `compat.generate_content.automatic_continuation` | bool | 仅用于原生 `generate-content`；默认关闭，模型 > provider > 目录，显式 `false` 关闭继承的续传。 |
| `compat.generate_content.single_request_output_limit` | int | 正整数，单位为 token；未启用原生续传时额外限制单请求输出预算，启用后不限制整链预算。与开关分别继承，未设置不添加上限。 |
| `compat.chat_completions.native_thinking` | string | 端点是把 chat/completions 转成模型原生 API 的网关时，用哪个请求形状把该模型的 thinking 配置交上去。不配时只有 DeepSeek 路由会自动选到 `thinking:{type}` 形状：模型 ID 是 [DeepSeek API 模型名](./reasoning_CN.md#deepseek-的思考与历史回放)，或者配了 `compat.reasoning_continuity.contract: deepseek` 的模型（`contract: none` 会取消按名字的自动识别）。其他模型必须显式配置选择器。可选值：`gemini`（`extra_body.google.thinking_config`）、`gemini-3`（同一形状并启用 Gemini 3/4 缺失签名修复）、`anthropic`（`thinking:{type,budget_tokens}`）、`thinking`（DeepSeek、GLM、Kimi K2.x、Doubao 使用的原生 `thinking:{type}` 对象）、`qwen`（`enable_thinking`）；`claude`、`deepseek`、`glm`、`kimi`、`doubao` 等家族名作为等价别名。`off`（别名 `none`）用于拒绝未知请求体字段的端点，关闭转换。没有配置 thinking 块的模型不会发送该字段，DeepSeek 路由例外：它默认开启 thinking；显式配置 `thinking.type: disabled` 或 `reasoning.effort: none` 会关闭思考，不再发送 effort（见 `compat.reasoning_continuity.contract`）。网关后面的模型是不是 Gemini 或 Claude，Chord 也只看这个选择器：没配时不会把 Gemini 的 thought signature 写回请求，Gemini 3/4 会拒绝每次工具调用之后的请求（HTTP 400），所以网关后面的每个 Gemini 3/4 模型都要配 `gemini-3`。`chord doctor config` 会对这类模型给出警告。显式配置的选择器只管请求形状，并且总是优先于 DeepSeek 的默认形状；推理契约照常生效，`off` 也不会关掉它。见[Chat Completions 网关背后的 thinking](./model-configs_CN.md#chat-completions-网关背后的-thinking)。 |
| `compat.usage.input_includes_cache_read` | bool | 协议默认值 — 覆盖 provider 顶层 input 是否已包含 cache read。默认：Messages 为 `false`；Chat Completions / Responses / Generate Content 为 `true`。 |
| `compat.usage.input_includes_cache_write` | bool | 协议默认值 — 覆盖 provider 顶层 input 是否已包含 cache write/cache creation。默认：Chat Completions / Responses 为 `true`；Messages / Generate Content 为 `false`。 |
| `models`      | map    | model id → [模型配置](#模型字段参考)。                                                                                                              |

### 模型字段参考

| 字段              | 类型   | 说明                                                                                                              |
| ----------------- | ------ | ----------------------------------------------------------------------------------------------------------------- |
| `catalog` | string / false | 显式绑定目录模型 ID；省略时只在所属 preset 下按模型名精确匹配，`false` 关闭该模型的目录填充。 |
| `limit.context`   | int    | 已知时表示总请求窗口上限；未配置 `limit.input` 时，Chord 按总窗口减去客户端计划输出预算推导输入预算（`max_output_tokens` 受正数 `limit.output` 约束）。                                       |
| `limit.input`     | int    | provider 单独公布输入上限时填写。Chord 用它判断何时在 prompt 过大前压缩或恢复重试。                |
| `limit.output`    | int    | 输出 token 上限；运行时还会受 `max_output_tokens` 限制。                                                          |
| `compaction`      | object | 该模型的自定义压缩参数：`compaction.threshold`（自动压缩使用率阈值；`0` 对该模型禁用）与 `compaction.reminder`（压力提醒线；缺省时按 `threshold` 派生，`-1` 只关闭提醒）。未设字段继承全局 `context.compaction.*`。越界值会被拒绝并回退继承全局值。推导方式与调参建议见[上下文压缩](./context-management_CN.md#上下文压缩compaction)。 |
| `reasoning`       | object | OpenAI reasoning 选项。`reasoning.effort` 不做本地白名单校验，provider 支持的任意取值（如 GLM 的 `max` / `minimal` / `none`）都原样到达上游；Responses 线路发送前会额外规范化空格和大小写（留空 = 不发送，使用 provider/model 默认）。Responses 的 `reasoning.summary` 支持 `auto` / `concise` / `detailed` / `none`；启用 reasoning 时留空默认使用 `auto`，配置 `none` 可明确关闭。 |
| `text.verbosity`  | string | 可选的 OpenAI 文本详细程度提示，支持的模型生效；除非明确要覆盖为 `low` / `medium` / `high`，否则建议留空使用 provider/model 默认值。 |
| `thinking`        | object | 扩展思考选项。Messages：`type: adaptive` 不携带 token 预算，与 `thinking.effort` 搭配，Chord 会把它发送为 `output_config.effort`；Claude 的 `type: enabled` 必须配置 `thinking.budget`；DeepSeek 则使用 `type: enabled` 与 `thinking.effort`，不需要预算；`display` 仅对 `enabled` / `adaptive` 生效。Gemini：`thinking.level` / `thinking.budget` / `thinking.include_thoughts` 会映射进生成请求（见 [Google Gemini](#google-gemini)）。 |
| `compat.reasoning_continuity.mode` | string | 可选的连续性覆盖项。Chat Completions 模型需要原样回放 assistant `reasoning_content`，并接收其他 wire 的可移植可见 reasoning 时使用 `openai_visible`；Responses 目标采用同类连续性契约时，这个模式也会启用缺失 `reasoning_text` 的兜底。只有已验证的 Messages 兼容模型需要回放或接收可见无签名 `thinking` 时才使用 `anthropic_unsigned`；模型级 `none` 可关闭 provider 级默认值。DeepSeek Chat/Messages 目标会忽略此字段（包括 `none`）：其 reasoning 契约固定了模式（Chat 为 `openai_visible`，Messages 为 `anthropic_unsigned`）。 |
| `compat.reasoning_continuity.contract` | string | 声明端点专用请求契约，覆盖按模型名推断的结果。`deepseek` 在 Chat Completions 与 Messages 线路上启用 DeepSeek 工具历史回传规则和请求调优（Chat Completions 上没配 `native_thinking` 时还会选用 `thinking:{type}` 形状），模型 ID 无法标识后端的别名需要它；`gemini-3` 在 Gemini 原生端点上启用缺失 thought signature 的修复（Chat Completions 网关改用 `native_thinking: gemini-3`）；`none` 让路由退出按模型名推断出的契约（包括这个形状），比如模型 ID 是 DeepSeek API 模型名、后端却不是 DeepSeek 的第三方路由，Chat Completions 与 Messages 线路都适用。模型 ID 是 [DeepSeek API 模型名](./reasoning_CN.md#deepseek-的思考与历史回放)时会自动选到 `deepseek`；Gemini 原生端点上模型 ID 最后一段以 `gemini-3` 或 `gemini-4` 开头时会自动选到 `gemini-3`；其他端点留空即沿用通用连续性逻辑。未知取值会被配置加载器拒绝。 |
| `compat.reasoning_continuity.reasoning_replay` | string | 已完成轮次的 reasoning 回放多少。DeepSeek Chat/Messages 固定完整回放，不受此窗口限制。`current_turn`（默认）只保留最后一条 user 消息之后的 reasoning；`all` 原样回放已完成轮次，用于契约要求完整 assistant 历史的后端（Kimi K3 / `keep: all`、Qwen `preserve_thinking`、GLM `clear_thinking: false`、小米 MiMo）；`none` 连当前轮一起剥离，只用于确认过能接受的端点。 |
| `compat.forced_tool_choice.suppress_in_thinking` | bool | reasoning/thinking 启用时，把 loop 强制的 `tool_choice: required` 降级为后端默认选择。适用于拒绝 thinking 模式下 forced tool choice 的 OpenAI 兼容端点。 |
| `compat.forced_tool_choice.auto_only` | bool | 无条件把任何非 `auto` 的 `tool_choice` 降级为后端默认选择。适用于只支持 `tool_choice: "auto"` 的后端。Chat Completions / Messages / Gemini 省略该字段；Responses 仍发 `"auto"`，除非 `compat.responses.send_tool_choice` 为 false。 |
| `compat.request_overrides.body` | object | Chord 构造完协议请求后应用的递归 JSON patch。`null` 删除字段。 |
| `compat.request_overrides.rename_body_fields` | map | 重命名最终 JSON 字段，同时保留 Chord 动态计算的值。目标值为 `null` 时删除源字段。 |
| `compat.request_overrides.headers` | map | 设置最终请求 header。值为 `null` 时删除该 header。 |
| `compat.chat_completions.mcp_system_tools_message` | bool | 模型级覆盖项；provider 默认值见上表。 |
| `compat.chat_completions.keep_reasoning_effort` | bool | 模型级覆盖项；provider 默认值见上表。 |
| `compat.generate_content.automatic_continuation` | bool | 仅用于原生 `generate-content`；默认关闭，模型 > provider > 目录，显式 `false` 关闭继承的续传。 |
| `compat.generate_content.single_request_output_limit` | int | 正整数，单位为 token；未启用原生续传时额外限制单请求输出预算，启用后不限制整链预算。与开关分别继承，未设置不添加上限。 |
| `compat.chat_completions.native_thinking` | string | 模型级覆盖项；provider 默认值见上表。 |
| `compat.responses.mcp_additional_tools` | bool | 模型级覆盖项；provider 默认值见上表。 |
| `compat.anthropic.mcp_inline_tools` | bool | 模型级覆盖项；provider 默认值见上表。 |
| `compat.hosted_tools` | list | 模型级列表，替换上表描述的 provider 默认值。 |
| `compat.apply_patch.enabled` | bool | 模型级覆盖项；provider 默认值见上表。 |
| `compat.apply_patch.freeform` | bool | 模型级覆盖项；provider 默认值见上表。 |
| `variants`        | map    | 命名参数预设。引用方式：`provider/model@variant`。                                                                |
| `modalities.input`| array  | `text` / `image` / `pdf` 的子集。默认仅 `[text]`；支持时需显式声明 `image` / `pdf`。                              |
| `supported_service_tiers` | 列表 | provider-level 默认值或 model-level 覆盖值，用于声明可接收的非 standard tier，例如 `[fast, slow]`、`[fast, ultrafast]` 或 `[ultrafast]`。`ultrafast` 只能显式启用，不属于 preset 默认值；省略时使用 preset 默认值。 |

服务层和 prompt cache 是 provider-specific 的。OpenAI 支持 priority/flex 风格的 tiering；其 [Ultrafast 指南](https://developers.openai.com/api/docs/guides/ultrafast-mode)说明如何在 Responses 请求中设置 `service_tier: "ultrafast"`。除 `standard` 外，Chord 会把任何显式选择的 tier 写入端点的 service-tier 字段。OpenAI 会在 Responses 和 Chat Completions 上把 `fast` 发送为 `fast`、`slow` 发送为 `flex`、`ultrafast` 发送为 `ultrafast`；原生 Google Gemini 会把 `fast` 发送为 `priority`、`slow` 发送为 `flex`，Gemini 兼容网关则原样收到 tier；Anthropic Messages 请求把 tier 原样写入 `speed` 字段，`fast` 还会附加 fast-mode beta header。`standard` 不发送 service-tier 提示。provider 可能接受或拒绝它不支持的值，Chord 会把 provider 返回的错误呈现出来。Chord 支持 `prompt_cache_key` / `prompt_cache_retention`；Anthropic 支持 `cache_control`，并提供 5 分钟和 1 小时 TTL；Gemini 则使用它自己的路由 / thinking / cached-content 机制。其中 OpenAI 的缓存字段里，Chord 会在端点接受时发送 `prompt_cache_key`（见 `compat.responses.send_prompt_cache_key`），目前不发送 `prompt_cache_retention`。Chord 默认不发送显式缓存字段。在 GPT-5.6 及之后的 Responses 模型上，开启 `compat.responses.send_prompt_cache_breakpoint`（需要 explicit 模式时再开启 `send_prompt_cache_options`）才会设置显式缓存断点；implicit 请求会省略顶层策略字段。

若兼容网关的 usage 字段与它声明的协议不同，应显式配置语义。例如某个 Responses 兼容网关把普通 input、cache read、cache write 三个桶分开返回：

```yaml
compat:
  usage:
    input_includes_cache_read: false
    input_includes_cache_write: false
```

反过来，若某个 Messages 兼容网关按包含式语义上报（`input_tokens` 是包含缓存命中的总输入，`cache_read_input_tokens` 只是其中的命中子集），就需要设成 `true`，否则 Chord 会把 cache read 重复计一次，导致缓存命中率被低估：

```yaml
compat:
  usage:
    input_includes_cache_read: true
```

OpenAI 的 reasoning item 还可能通过 `reasoning.encrypted_content` 返回，用于无状态续传。这个字段是加密后的续传载荷，不适合直接在 UI 里展示；如果有可读摘要，应优先展示摘要而不是 encrypted payload。

## 输入历史

`input_history` **仅支持用户级配置**；项目配置会忽略整个配置块。

```yaml
input_history:
  enabled: true
  max_entries: 10000
  max_bytes: 33554432
```

`max_entries` 范围为 1～100,000，`max_bytes` 范围为 1～268,435,456 字节，显式设置为 0 无效。默认在 [state 目录](./paths_CN.md)下的 `input-history.jsonl` 中为全部项目合计保留最多 10,000 条、32 MiB。超过任一上限时，批量删除较旧记录至两个上限的约 90%；最新一条合法记录允许超过该低水位。单条 JSON 不能超过 4 MiB 或 `max_bytes`；过长输入仍正常发送，但不保存到历史。

`enabled: false` 停止新增持久记录及其本进程临时副本，仍允许搜索和清空已有记录，输入框原有的上下键导航也仍可使用。修改保留量后请重启所有实例：每个写入进程使用启动时的配置，较小的上限可能删除其他实例写入的记录。历史保存原文、粘贴内容、项目及会话标识和附件数量，不保存附件数据或路径。可用 `/history clear` 独立于会话清空历史。

## 相关文档

- [快速开始](./quickstart_CN.md)
- [CLI](./cli_CN.md)
- [快捷键](./keybindings_CN.md)
- [目录与路径](./paths_CN.md)
- [环境变量](./environment_CN.md)
- [权限与安全](./permissions-and-safety_CN.md)
- [扩展与定制](./customization_CN.md)
- [Hooks](./hooks_CN.md)
- [常见问题排查](./troubleshooting_CN.md)
