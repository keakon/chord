# 术语表

文档中反复出现的术语速查。

## MainAgent

会话内唯一的主 agent。它负责面向用户的对话，也是唯一能派出 SubAgent 的角色。当前主模式（role）显示在 TUI 状态栏，在 main 视图的输入模式和普通模式里均可用 `Tab` 循环切换。

## SubAgent

由 MainAgent（或允许层级深度内的其他 SubAgent）派出的下级 agent，专注于某个子任务。SubAgent 有自己的对话预算（context window，上下文窗口）、system prompt 和权限，完成后把摘要汇报给派出它的 agent。`Shift+Tab` 可在主 agent 与各 SubAgent 之间循环切换当前查看的 agent 视图。

## Pool（模型池）

命名、有序的 `provider/model`（或 `model@variant`）引用列表。每个 agent 引用一个或多个池。运行时默认用第一个池的第一个 ref，失败时按序 fallback。用 `/models`、`Ctrl+P` 或 `chord headless` 的 `models` 命令切换当前池。

## Variant

模型的命名参数预设，例如 `claude-opus-5@high` 选高 reasoning effort。Variant 在 `config.yaml` 的 `models.<name>.variants` 下定义，在模型池中以 `provider/model@variant` 形式引用。

## Compaction（上下文压缩）

将早期对话压缩为摘要的运行时过程，让长会话在接近模型上下文窗口上限时仍能继续。自动压缩表示 Chord 会在请求过大前自动触发；也可以手动执行 `/compact`。详见 [上下文管理：上下文压缩](./context-management_CN.md#上下文压缩compaction)。

## Reduction（上下文剪裁）

每次 LLM 请求前执行的轻量级确定性剪裁。根据工具输出的年龄和大小启发式规则，从当前 prompt 中剪裁过时的内容，不会修改磁盘上的会话历史。与上下文压缩不同，上下文剪裁不调用 LLM，对用户完全透明。详见 [上下文管理：上下文剪裁](./context-management_CN.md#上下文剪裁reduction)。

## Service tier

可通过 `/tier standard|fast|ultrafast|slow` 切换的请求档位，用来向当前 provider/model 请求对应的延迟 / 成本模式。除 `standard` 外，Chord 会把任何显式选择的 tier 写入端点的 service-tier 字段。OpenAI 会在 Responses 和 Chat Completions 上把 `fast` 发送为 `fast`、`slow` 发送为 `flex`、`ultrafast` 发送为 `ultrafast`；原生 Google Gemini 会把 `fast` 发送为 `priority`、`slow` 发送为 `flex`，Gemini 兼容网关则原样收到 tier；Anthropic Messages 请求把 tier 原样写入 `speed` 字段，`fast` 还会附加 fast-mode beta header。`standard` 不发送 service-tier 提示。provider 可能接受或拒绝它不支持的值，Chord 会把 provider 返回的错误呈现出来。OpenAI 的 [Ultrafast 指南](https://developers.openai.com/api/docs/guides/ultrafast-mode)说明了 Responses 请求中的 `service_tier: "ultrafast"` 用法。只有当模型或 provider 在 `supported_service_tiers` 中声明 `ultrafast` 时，它才会出现在补全和循环选择器中；用户仍可手动设置，且它不属于任何 preset 默认值。这个档位只是请求提示，不保证一定生效；provider 仍可能在负载或模型限制下回退。费用按当前 provider/model 对所请求档位的配置价格计算；如果 provider 对不同档位单独收费，可用 `cost.service_tier_multipliers` 建模档位价格倍率，包括可选的 `ultrafast` 倍率。未知档位使用基础价格，不套用 tier 倍率。

## Loop mode

Chord 自主连续执行任务的模式。loop 模式下 agent 会持续处理任务、工具和结果，直到通过 `done` 工具申请退出。loop 模式不改变上下文处理方式：请求级剪裁和上下文压缩都保持启用，以便长会话在上下文额度用尽后继续推进。

## Thinking

部分模型在最终回答前执行的扩展推理 / 思考阶段。Chord 通过模型配置里的 `thinking.type`、`thinking.effort`、`thinking.budget`、`thinking.level` 控制不同 provider 的 thinking 行为；`thinking_translation` 可在 TUI 中附加 thinking 卡片译文。

## Turn（用户轮次）

一次完整的用户到 agent 交互：你发送消息，Chord 处理，模型回复文本和 / 或工具调用，工具执行，模型可能继续回复，最终 agent 回到 idle。上下文剪裁保留了 `*_age_turns` 这一历史配置名，但实际按 main-model request batch 计龄；同一 assistant 响应中的并行工具共享一个 batch。

## Session

持久化会话记录，默认保存在 `<state-dir>/sessions/<project-key>/` 下。它包含消息历史、turn 元数据和上下文压缩归档，并会跨重启保留。会话按项目归属——git 仓库则是该仓库的所有 checkout 共用。

## OAuth

Codex preset provider 使用的认证流程。Chord 将稳定 OAuth 字段保存在 `auth.yaml`，将额度快照、reset 时间等频繁变化的运行时状态保存在 `auth.state.json`。使用 `chord auth` 登录；无桌面 / SSH 环境可用 `chord auth codex --device-code`。

## Key rotation

控制何时重新选择 provider credential / API key 的策略。`on_failure` 表示固定当前 key，失败或冷却时才切换；`per_request` 表示每次请求前重新选择，适合多个独立 key 做负载均衡。它不会切换模型。

## Key order

控制在可用 key 中如何选择的策略。`sequential` 按稳定顺序 / 最久未使用优先；`random` 随机选择；`smart` 仅适用于 Codex，会结合额度快照、soft cooldown 和 reset 时间选择 OAuth 账号。

## Context window（上下文窗口）

模型一次请求最多能处理的 token 数。对大多数模型，实用规则就是：「输入 + 请求输出」必须放进这个窗口。配置中对应 `limit.context`。

## 模型限制（`limit.*`）

每个模型允许的 token 数，告诉 Chord 各 provider 分别提供多少空间：

- `limit.context`：总请求窗口。
- `limit.input`：单独的输入上限，只有 provider 明确公布时才需要写。
- `limit.output`：模型的最大输出能力。

## 分离限制（split limits）

provider 文档里有时会用这个词表示「一个模型公布了不止一种限制」，通常是总上下文窗口外，另外还有单独的输入上限。一些 GPT 模型属于这种情况。如果 provider 文档同时列出这两个数字，就同时配置 `limit.context` 和 `limit.input`，这样 Chord 才能在输入过大前完成压缩。

## 请求输出上限（`max_output_tokens`）

Chord 每次请求时主动要求的最大输出量。它和模型的 `limit.output` 不是一回事。运行时会取适用限制中的最小值：`max_output_tokens`、模型的 `limit.output`，以及 `limit.context` 中剩余的空间。

## Oversize recovery（超限恢复）

provider 因请求过大而拒绝后，Chord 采用的恢复重试流程。Chord 会根据已配置的输入预算压缩或剪裁对话，并在可以安全重试时再次发送请求。

## Worktree

Chord 管理的 git worktree（默认位于 `<state-dir>/worktrees/<repo-id>/<slug>`，也可以由 `worktree.root` 指定别处），与所属仓库共用 sessions、权限与项目内容。可通过 `chord --worktree <name>` 或 `chord worktree <name>` 创建或进入；已有 worktree 通过 `chord worktree list / remove / finish` 管理。适合在同一仓库上并行跑多个 Chord 任务而不互相干扰。详见 [目录与路径：Worktree](./paths_CN.md#worktree)。

## Skill

一段可复用的「专长」模块，由 Markdown 正文和 YAML frontmatter 组成（`SKILL.md`），按需加载。模型在相关时调用 `skill` 工具加载，Chord 不会把所有 skill 都预灌到每次 prompt。从 `.chord/skills/`、`.agents/skills/`、`~/.config/chord/skills/`、`~/.agents/skills/`（与其他 coding agent 共享）以及 `skills.paths` 配置的额外目录发现。详见 [扩展与定制：Skills](./customization_CN.md#skills)。

## Hook

在 Chord 生命周期明确节点运行的外部命令（工具调用前、LLM 调用后、idle 时等）。Hook 从 stdin 拿到 JSON envelope，被注入 `CHORD_HOOK_*` 环境变量；按触发点类别可以 block / modify / observe。详见 [Hooks](./hooks_CN.md)。

## MCP（Model Context Protocol）

将外部工具/数据源暴露给 AI agent 的协议。Chord 中 MCP 服务器在 `config.yaml` 的 `mcp:` 下配置；每个服务器以 `mcp_<服务器>_<工具>` 前缀注册工具，可用 `allowed_tools` 只注册有用子集，避免无用 schema 发给模型。

## Headless

无 TUI 的 Chord。`chord headless` 提供 stdio JSONL 控制面，适合 bot / gateway / 自动化集成。[chord-gateway](https://github.com/keakon/chord-gateway) 将它包装为聊天平台接入。详见 [Headless](./headless_CN.md)。

## 推测执行（Speculative execution / early tool execution）

Chord 可能在模型响应仍在流式传输时提前运行少量安全的只读工具，以缩短等待时间。文件变更工具不会以这种方式运行。该行为自动生效，无需配置。

## Project key

Chord 从项目根路径计算出的稳定、清洗后标识（如 `~/projects/chord` 的 key 为 `HOME-projects-chord`），sessions 与 exports 以它为命名空间，git 仓库的每个 checkout 都解析到同一个 key；运行时缓存则按 checkout 区分。两个不同路径清洗后冲突时，Chord 追加 8 字符指纹消歧。详见 [目录与路径：`<project-key>`](./paths_CN.md#project-key-是什么)。

## Permission action（权限决策）

权限规则对工具调用的判定结果，三选一：

- `allow`：自动执行
- `ask`：暂停，需要用户确认
- `deny`：直接拒绝

权限是 agent 级配置：全局默认写在 `~/.config/chord/agents/<role>.yaml`，项目覆盖写在 `.chord/agents/<role>.yaml`。属于产品层面的风险控制，**不是** OS 级安全沙箱。详见 [权限与安全](./permissions-and-safety_CN.md)。

## Local TUI / Local mode

「Local TUI」和「local mode」均指默认 `chord` 启动方式：MainAgent 在进程内运行，驱动终端 UI。没有 IPC、没有 socket、没有独立服务。与之相对的是 `chord headless`：运行时不带 TUI，专供外层控制面调用。

## Diagnostics bundle（诊断包）

`Ctrl+G` 导出的快照，含最近日志、运行时状态、TUI 调试信息，以及当前 session 最近的轻量 LLM 请求 trace。完整 raw request / SSE dump 仍需 `log_level: debug`。报 bug 时附上。详见 [常见问题排查：何时检查日志](./troubleshooting_CN.md#何时检查日志)。

## Insert / Normal 模式

Vim 风格的两种 TUI 模式。**Insert** 是输入态，用于打字；**Normal** 用于导航、搜索、折叠、滚动和元操作。`Esc` 离开 Insert；`i`（或任意未绑定的可见字符）回到 Insert。详见 [快捷键](./keybindings_CN.md)。

## 自定义 slash 命令

用户定义的 `/name [args]` 命令，输入框中输入后展开为固定文本（或 `$ARGUMENTS` 模板），作为用户消息发给模型。在 `config.yaml` 的 `commands:` 下定义，或放到 `commands/` 目录。详见 [扩展与定制：自定义 slash 命令](./customization_CN.md#自定义-slash-commands)。

## 相关

- [快速开始](./quickstart_CN.md)
- [使用指南](./usage_CN.md)
- [配置与认证](./configuration_CN.md)
