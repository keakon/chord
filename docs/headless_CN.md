# Headless mode

`chord headless` 是 Chord 的轻量控制面入口，适合 bot、gateway、自动化脚本接入。

## 它是什么

- 无 TUI
- 通过 stdio 交互
- 输入是 JSON 命令（每行一条）
- 输出是 JSON envelope（每行一条）

适合做外层集成，但**不**自带浏览器前端、多租户隔离、完整权限托管。

> **协议稳定性：** Chord 还在 1.0 之前，headless 协议在版本之间可能变化。请把未知的 envelope 字段和事件类型当作不透明数据处理，固定集成所测试过的 Chord 版本，并在升级前查看[变更记录](https://github.com/keakon/chord/blob/main/CHANGELOG_CN.md)。

## 启动

```bash
chord headless
# 或
go run ./cmd/chord/ headless
```

CLI flag：`-d/--session-dir`、`-c/--continue`、`-r/--resume`、`-w/--worktree`。详见 [CLI：`chord headless`](./cli_CN.md#chord-headless)。

## 协议格式

- **stdin**：每行一条 JSON 命令
- **stdout**：每行一条 JSON envelope。其他诊断输出走 stderr，**不要**把 stderr 当协议解析。

编码后的 JSONL envelope 上限为 16 MiB。stdin 单行命令上限为 1 MiB；超出
时会收到带 `code: "stdin_line_too_long"` 的可恢复 `error` envelope。请让
单条命令和结果保持在这些上限内，确保进程和网关能按行解析协议。
输出 envelope 超限、无法编码或无法写入时，Chord 会取消当前工作，并以非零退出码退出。
请在 Chord 日志中查看传输错误；失败的输出不会转换成 `error` envelope 发出。

每个出站 envelope 的结构：

```json
{ "type": "<event-type>", "payload": { ... } }
```

携带状态的 envelope（事件循环推送、命令路径上的 `role_change` / `handoff_cancelled` 公告、以及 `status_response` 快照）会多带一个单调递增的 `seq`（`{ "type": "<event-type>", "seq": 12, "payload": { ... } }`）。推送按 `seq` 顺序发出，但 `status_response` 快照是在命令路径上拷贝再发出的，所以它可能比之后更新的推送晚到。任何改了缓存状态的突变都会递增 `seq`，即使网关没订阅对应的推送、或者这次突变根本没有推送（`send` 自动关掉待决 confirm，或显式回复 `confirm` / `question` / `handoff`），因此之后的 `status_response` 一定比突变前拷的那份新。把 `status_response` 合并进缓存状态的集成方，必须丢掉 `seq` 比已见 `seq` 更小的快照。每条 `status_response` 都带非零的 `seq`，包括首次推送前的快照。版本号只在当前进程内有效；新进程发出 `ready` 时，清空已记录的最大版本号。

你收到的第一行一定是 `{"type": "ready", ...}`；在它之前不要发送其他命令。

## 先跑通一次交互

配置好模型后，在终端启动 `chord headless`，然后依次操作：

1. 等待 stdout 输出 `ready`，确认控制面已就绪。
2. 在 stdin 输入 `{"type":"status"}` 并回车，确认收到 `status_response`。
3. 输入 `{"type":"send","content":"Explain this project without changing files."}` 并回车，发送一个只读任务。
4. 查看返回事件。遇到确认、问题或交接请求时，按下方对应命令回复；不要把“正在等你回答”误判为任务卡住。

实际集成中，保持进程 stdin 打开，逐行读取 stdout，并单独收集 stderr。无需先实现事件过滤：未发送 `subscribe` 时会收到所有可订阅事件。

## 网关管理的会话接管

在 macOS 和 Linux 上，管理会话生命周期的网关使用以下参数启动受管进程：

```bash
chord headless --gateway-managed --gateway-instance <binding-instance-id> -d <workspace>
```

恢复移交目标时，加上 `--resume <session-id> --gateway-transfer-id <transfer-id> --gateway-checkpoint-id <checkpoint-id>`。Chord 会取得会话锁，校验完整检查点和目标绑定，然后恢复到 `ready_paused`。普通 headless 和 ACP 不开放接管入口。

受管进程的 `ready` 与 `status_response` 包含 `runtime_id`、`session_epoch` 和 canonical `workspace`；`session_switched` 也提供当前会话的这些身份。workspace 标识仓库，与进程实际执行目录分开，linked worktree 也使用主仓库身份。暂停恢复后的 `ready` 还带 `state: "ready_paused"`、`transfer_id`、`checkpoint_id` 和 `binding_instance_id`。确认前目标保持暂停并拒绝新输入。

用源端的释放状态核对 `ready`，持久保存会话和路由绑定，再发送 `session_transfer_confirm`。其中移交身份取自源端释放状态，`target_runtime_id` 和 `target_session_epoch` 分别取自目标 `ready` 的 `runtime_id` 和 `session_epoch`：

```json
{"type":"session_transfer_confirm","transfer_id":"transfer-1","session_id":"session-1","source_runtime_id":"runtime-1","source_session_epoch":1,"workspace":"/workspace","target_kind":"gateway","target_instance_id":"binding-1","checkpoint_id":"checkpoint-1","target_runtime_id":"runtime-2","target_session_epoch":2}
```

Chord 持久保存激活状态后才接续中断的工作，并发出 `session_transfer_confirmed`，其 payload 携带相同身份。收到身份匹配且没有 `error` 的回执后，才开放目标路由接收输入。确认失败或回执丢失时继续阻断路由，沿用同一绑定重试确认；如目标进程已重启，移交和检查点 ID 不变，目标 runtime 身份以新 `ready` 为准。重复确认不会让已激活目标重复执行。

`ready` 与 `status_response` 的 `paused_inputs` 包含 `paused`、`pending_input_count` 和 `inputs`。每项包含 `input_id`、`owner_task_id`、单行 `preview` 和 `attachment_count`；最多返回前 8 项，预览最多 160 个 Unicode 字符。附件路径和内容不会出现在摘要中。`paused_inputs: null` 表示无法提供有效摘要，不能当作空队列。

源端通过不受 `subscribe` 过滤的事件报告交接：

| 事件 | 集成方动作 |
| --- | --- |
| `session_transfer_preparing` | 持久阻断当前绑定的新消息与自动重启，等待此前已写入的 `send` 回执，再回复技术 ACK |
| `session_transfer_status` | 按 `state` 展示等待、保存中或保存失败，以及阻塞项 |
| `session_transfer_saved` | 保存完成；继续等待锁释放 |
| `session_transfer_released` | 源端已释放会话锁，随后以退出码 `20` 退出；不要按崩溃自动重启 |

事件使用移交身份关联，不依赖普通状态快照的 `seq`。技术 ACK 按 stdin 顺序发送，身份字段从 `session_transfer_preparing.payload` 原样复制：

```json
{"type":"session_transfer_prepared","transfer_id":"transfer-1","session_id":"session-1","source_runtime_id":"runtime-1","source_session_epoch":1,"binding_instance_id":"binding-1","accepted":true}
```

拒绝时使用 `accepted: false`，并带 `error_code` 和 `message`。技术 ACK 等待上限为 5 秒。重新开放路由前，用原移交 ID 查询并核对同一源端和绑定身份，确认状态为 `prepare_failed`。`preflight` 拒绝表示 start 尚未接纳；回执丢失或结果不明时继续保持绑定阻断。等待超时不停止源端工作，也不释放锁。目标端通过 `chord takeover preflight/start/status/retry-save --json` 协调交接；用户入口与恢复动作见[会话使用说明](./usage_CN.md)。

## 命令

向 stdin 发送以下命令。未知命令会收到 `error` envelope。

### `subscribe`

选择你想接收的推送事件类型。**如果从未发送 `subscribe`，Chord 默认会转发所有可订阅事件。** 一旦发送 `subscribe`，默认行为就会被替换成显式 allowlist。

```json
{"type": "subscribe", "events": ["activity", "assistant_message", "idle", "done_completion"]}
```

响应：

```json
{"type": "subscribe_response", "payload": {"events": ["activity", "assistant_message", "idle", "done_completion"]}}
```

可订阅事件类型：`activity`、`assistant_message`、`idle`、`confirm_request`、`confirm_resolved`、`tool_ask_policy_denied`、`question_request`、`question_updated`、`question_resolved`、`notification`、`handoff_request`、`handoff_cancelled`、`role_change`、`error`、`agent_started`、`agent_notify`、`agent_done`、`info`、`toast`、`done_completion`、`local_shell_result`、`assistant_rollback`、`todos`、`compaction_status`、`session_switched`、`workdir_changed`、`background_result`、`context_notice`、`lsp_followup`、`progress_notice`、`image_result`。

待处理输入的变化还可通过 `input_queue_changed` 订阅，见[持久输入队列](#持久输入队列)。

### `status`

请求当前后端状态快照。

```json
{"type": "status"}
```

响应：

```json
{
  "type": "status_response",
  "seq": 1,
  "payload": {
    "session_id": "20260508120000000",
    "busy": false,
    "phase": "",
    "phase_detail": "",
    "pending_confirm": null,
    "pending_questions": [],
    "questions": [],
    "question_binding_id": "question-binding",
    "questions_next_after_id": "",
    "pending_handoff": null,
    "workdir": {
      "path": "/workspace/project",
      "worktree_id": "",
      "generation": 0
    },
    "last_error": "",
    "last_outcome": "completed",
    "current_role": "builder",
    "updated_at": "2026-05-08T12:00:00Z",
    "running_jobs": 0
  }
}
```

`pending_questions` 包含所有可见的待答题目。`questions` 包含这些待答题目、按 ID 查询的已关闭题目，以及按创建顺序从新到旧排列的一页历史。每页历史最多 32 条，编码后的快照合计不超过 2 MiB。读取下一页时发送 `{"type":"status","binding_id":"<question_binding_id>","questions_after_id":"<questions_next_after_id>"}`；`questions_next_after_id` 为空表示结束。绑定变化后重新分页；每页反映查询时的已提交状态，并非冻结的历史导出。

客户端补齐已知待答题目的状态时，应在 `question_ids` 中携带它们的 ID，每次最多 32 个。即使这些题目不在当前历史页，也会返回其记录；不存在的 ID 会被略过。按 ID 查询的已关闭记录另有 6 MiB 上限，超出时返回 `error`，应减少 ID 数量后重试。按题目 ID 和版本合并记录，不要因某题未出现在历史页中就推断它已经结束。

`session_id` 跟的是当前实际会话，不是启动时的快照。进程不重启、直接换会话时（执行 handoff plan、`/resume <id>`、`/new`），Chord 会更新这个跟踪值，并用一条显式的 `session_switched` 推送告诉订阅方；仅凭缓存值变化不能视为网关已看到新会话。会话没换的恢复（启动回放、持久压缩重写）只刷新时间戳，不推送。即使没订阅 `session_switched`，跟踪值照样会更新，所以 `status_response` 永远报实际运行的那个会话。

`workdir` 是 agent 当前实际使用的 checkout。`path` 是生效的工作目录；主仓库或非 Chord 管理目录的 `worktree_id` 为空；每次 binding 变化都会递增 `generation`。会话中切换 worktree 时，`status_response` 会更新；订阅了 `workdir_changed` 的客户端还会收到推送，应该用 generation 丢弃过期快照。

`running_jobs` 统计当前会话中仍欠 agent 一条完成通知的后台 shell 任务：仍在运行、结束时会通知 agent 的任务（包括操作员正在停止的任务），以及已经结束、但 agent 还没处理其完成通知的任务。完成通知会唤醒 agent；这轮工作结束后，新的 `idle` 会携带最新计数。服务或监听任务可能长期运行，非零计数不保证多久以后收到事件。停止时不发完成通知的任务（模型调用 `job_kill`、SubAgent 被停止、切换会话）从发起停止起就不再计入；工具触发的停止会在当前工作再次进入 `idle` 时体现，会话切换则通过 `session_switched` 通知。归属于其他会话的任务不计入。`idle` 和 `status_response` 使用同一计数口径。

### `send`

向 agent 发送用户消息。slash 命令的行为与 TUI 一致；裸 `/models` 会被当作 `/models status`，因为 headless 没有 TUI overlay。

下例使用默认的下一次请求策略。要通过 `delivery_policy: "after_completion"` 排队执行独立任务，须补充[持久输入队列](#持久输入队列)中的字段，并按该节处理操作回执。

```json
{"type": "send", "request_id": "input-1", "content": "请总结一下项目结构。"}
```

普通 `send` 保留待答问题与必要决策，只中断当前等待，让 agent 处理新要求。权限确认仍会自动拒绝；Handoff 仍会关闭并推送 `handoff_cancelled`。问题通过指定 ID 的 `answer` 或取消（撤回、替代）操作处理。

可选的 `request_id` 关联一条 `input_result` 消费回执。回执始终发送，不受 `subscribe` 过滤；不带 ID 的输入没有关联回执。

```json
{"type":"input_result","seq":12,"payload":{"request_id":"input-1","status":"started","turn_id":3}}
```

| status | 含义 |
| --- | --- |
| `handled` | 已在本地处理命令；具体结果由命令本身的响应或通知说明 |
| `queued` | 输入已进入待处理队列，将在后续请求边界消费 |
| `started` | 输入已创建回合并提交用户消息，即将准备模型请求 |
| `rejected` | 空输入、仅支持 TUI 的命令、进程关闭或取消导致此次输入未开始工作；`message` 说明原因 |
| `unknown` | 无法确认输入是否已保存；重发前先核对队列状态和会话历史 |

每条输入只有一次消费回执，不代表模型成功、任务完成或跨断线持久投递。`queued` 不会再收到第二条 `started` 回执；请订阅 `activity` 并结合全局 `idle` 跟踪实际工作。`handled`、`queued` 和 `rejected` 不会清掉已有回合的忙碌状态。断线后的未确认输入属于结果未知，先检查会话再决定是否重发，避免重复副作用。处理新输入时，Chord 先入队，再关闭阻塞中的交互，不等待消费完成。

### `models`

查看或切换模型池。

```json
{"type": "models", "request_id": "models-1", "action": "status"}
```

```json
{"type": "models", "request_id": "models-2", "action": "set_current_model_pool", "pool": "thinking"}
```

响应：

```json
{
  "type": "models_response",
  "payload": {
    "request_id": "models-2",
    "ok": true,
    "status": "Model pool: thinking\n..."
  }
}
```

`request_id` 可选，提供后 Chord 会在回执中回显。每条命令应使用唯一 ID，避免迟到回执被误认为后续请求的结果。`status` 是与 `/models status` 一致的纯文本快照。

### `role`

查询或切换当前主角色：与在 TUI 中切换角色等价。`list` 返回当前角色与有序的主模式角色列表（builder 恒第一、planner 若配置则第二、自定义角色按字母序）；`set` 切换角色并保留会话上下文，与 TUI 循环一致。

```json
{"type": "role", "action": "list"}
```

```json
{"type": "role", "action": "set", "role": "planner"}
```

响应：

```json
{
  "type": "role_response",
  "payload": {
    "ok": true,
    "role": "planner",
    "roles": [
      {"name": "builder", "current": false},
      {"name": "planner", "current": true}
    ]
  }
}
```

`list` 把当前角色放在 `role`，完整列表放在 `roles`，其中 `current: true` 的那一项就是当前角色。`set` 切换到指定角色并返回切换后的状态，切换立即生效，即使还有回合在跑也一样。有 `handoff_request` 待决时 `set` 会被拒绝（`resolve the pending handoff before switching role`），切到已是当前的角色（`already the active role: <name>`）、未知角色名、只作为 SubAgent 定义存在的角色同样会被拒绝。失败响应带 `ok: false` 和面向人的 `message`，原样展示给用户即可。订阅了 `role_change` 时，切换成功还会收到一条 `role_change` 推送；当前角色也会出现在 `status_response` 的 `current_role` 里。注意：`role_change` 事件与 `role_response` 由不同路径写出、先后顺序不定，客户端应以 `role_response` 为准。

### `confirm`

处理一个待决的 `confirm_request`。使用请求里的 `request_id`。

```json
{
  "type": "confirm",
  "request_id": "r-…",
  "action": "allow",
  "final_args_json": "{\"path\":\"...\"}",
  "edit_summary": "",
  "deny_reason": "",
  "rule_tool": "delete",
  "rule_pattern": ".chord/notes/*",
  "rule_scope": "session"
}
```

`action` 为 `allow` 表示批准，其他值（如 `deny`）都按拒绝处理。可选的 `rule_pattern` + `rule_scope`（`session` / `project` / `user_global`）会在这次答复的同时安装一条权限规则；可选的 `rule_tool` 指定规则所属的工具，缺省为本次确认的工具。拦截来自 write/delete 规则时（例如 apply_patch 移动源路径触发 delete ask），需要用 `rule_tool` 指定实际被拦截的工具。`confirm_request` 会在 `needs_approval_rule_items` 和 `already_allowed_rule_items` 里带上匹配到的 `{tool, pattern}`，客户端把对应项的 tool 传给 `rule_tool` 即可。想一次安装多条建议时，改用 `rule_items` 替代单条 `rule_pattern`/`rule_tool`；每项可带 `tool`（缺省为本次确认的工具），`pattern` 必填。所有规则字段都省略时表示一次性决策。`session` 只在当前会话内生效；`project` 写入当前项目的 `.chord/agents/<role>.yaml`；`user_global` 写入用户配置目录的 `agents/<role>.yaml`（默认 `~/.config/chord/agents/<role>.yaml`）。

Chord 收到带 request ID 的规则意图后，会在尝试写入规则后发送 `confirm_rule_intent_result`。该 envelope 始终发送，不受订阅过滤，内容包含 `request_id` 和 `results`；每条结果包含 `tool`、`pattern`，保存失败时还带 `error`。此回执单独报告规则保存结果，不改变确认决定；规则写入失败不会撤销已批准的调用。

只要 headless 会话和事件流仍处于活动状态，每条送达客户端的 `confirm_request` 都会进入终态，并以 `confirm_resolved` 事件推送：`approved` / `denied` 是客户端作答的回执；`timeout` 表示到期后无人作答、已自动拒绝；`cancelled` 表示等待提前结束。收到该事件就收起提示，不要再回答——对已终结的请求发 `confirm`，运行时只会忽略。服务端关闭时可能在终态事件发送前停止事件投递；事件流或会话关闭后，客户端应清除本地未决确认。

设置 [`confirm_ask_policy: deny`](./configuration_CN.md#无人值守权限处理) 后，适用工具的权限确认会直接拒绝，不打开确认请求。订阅 `tool_ask_policy_denied` 可收到已完成的决定，字段为 `call_id`、`tool_name`、`agent_id`、`policy`（`deny`）、`reason`。该事件没有配套的 `confirm_request` 或 `confirm_resolved`，无需回答；其他待确认请求仍可正常操作。

### `question`

通过稳定 ID 操作题目。选择使用 `option_ids` 中的 ID，自定义文字用 `custom: true`：

```json
{"type":"question","action":"answer","operation_id":"answer-1","request_id":"q-1","answers":["brief"]}
```

`question_receipt` 无需订阅，返回 `operation_id`、`request_id`、`accepted`、`status`、`version`、`error`。只有 `accepted: true` 表示可靠接受；超时或断连表示结果未知，重试同一操作必须复用 ID 与参数。

| action | 用途 |
| --- | --- |
| `presented` | 确认回答入口与默认提示可用；必须带当前 `version`、`binding_id` 和 `supports_interaction`。不能检测用户开始操作的答题端传 `false`；必要确认题从展示时开始固定五分钟期限，因为后续操作无法续期。答题端收到成功回执后再开放入口。 |
| `interact` | 记录用户活动，不提交答案：必要确认题会重置五分钟无活动计时；允许默认方案题与 optional 题会永久取消计时。 |
| `answer` | 回答 pending 题。不回答时必须用 `withdraw_requirement` 取消；不存在 "declined" 状态。 |
| `revise` | 为历史题追加修正，保留原终态与任务归属；即使有其它新题也可使用。超时后的迟到回答用此操作提交，回答会作为普通 Question Result 交给模型，原来的 `no_response` 终态仍保留在历史中。 |
| `withdraw_requirement` / `replace_requirement` | 带 `user_text` 明确撤回要求 / 用同任务的 `replacement_id` 替代，不能由模型默默解除门禁。 |
| `cancel_task` / `new_task` | 用 `user_text` 明确取消当前任务 / 创建独立任务范围。 |

`user_required` 在回答入口可用后连续五分钟没有用户活动时，以终态 `no_response` 关闭；可上报活动的客户端会在用户操作后重置计时。传入 `supports_interaction: false` 的客户端无法报告活动，因此必要确认题从展示时固定计时五分钟。模型会收到超时原因，但这不构成同意或授权。迟到回答可用 `revise` 提交，作为普通 Question Result 交给模型，同时保留原 `no_response` 历史。`default_allowed` 仅显式有效单选默认项可采用；`optional` 按 `question_timeout` 可到期无回答关闭。客户端不能提交系统终态。Core 控制期限，客户端本地倒计时不决定成功。`defaulted` 不表示用户授权。暂停 Core 与客户端断连语义不同：只有前者暂停已启用计时。

`status_response.pending_questions` 是当前开放题目数组，`questions` 包含历史题；每题有 `task_id`、`request_scope_id`、`version`、策略、默认项、计时和终态 `reason`。同 ID 只接受更高版本，切会话后重新建立投影。历史修正的 `question_updated.revision_result` 含独立 `result_id` 与新答案，原 `reason` 保持不变。

### `handoff`

处理一个待决的 `handoff_request`。批准会用选定 agent 执行已保存的 plan；拒绝会把拒绝原因追加到对话上下文，并让 planner 基于该上下文继续。

```json
{"type": "handoff", "request_id": "handoff-…", "action": "accept", "agent": "builder", "pool": "thinking"}
```

```json
{"type": "handoff", "request_id": "handoff-…", "action": "deny", "deny_reason": "请先补充发布步骤。"}
```

`action` 可用 `accept` / `allow`（或空 action）表示批准，`deny` / `reject` 表示带原因拒绝；`cancel` 关闭待决 handoff，不执行 plan，也不追加拒绝消息。`agent` 默认使用请求里的默认 agent；可选的 `pool` 会在执行前切换该 agent 的模型池。

待决 handoff 依附于发起它的回合与会话。只要 Chord 在没有 client 决策的情况下丢弃它，即会话切换、更新的回合开始，或 `send` 新消息时自动关闭（见 [`send`](#send)），都会向订阅了 `handoff_cancelled` 的客户端推送该事件；随后 `status_response.pending_handoff` 为 `null`，集成方据此停止等待，而不是继续展示一个 agent 早已放弃的审批提示。

### `local_shell`

从 headless client 侧执行本地 shell 命令，并收到一个 `local_shell_result` 事件。该命令主要用于 gateway 暴露 `!` 风格本地命令的场景。

```json
{"type": "local_shell", "command": "git status --short"}
```

也可以用 `content` 字段作为后备命令内容。输出会合并 stdout 和 stderr，并带有输出上限和超时。

> 安全说明：`local_shell` 会在 `chord headless` 进程环境中执行 `bash -c`。它是直接的本地命令执行协议能力，不是模型工具请求，也不能替代沙箱。任何向用户暴露该能力的 gateway 都必须自行实现认证、授权、审计、命令过滤和租户隔离。

### `cancel`

取消当前 turn（等价于在 TUI 里按两次 `Esc`）。

```json
{"type": "cancel"}
```

## 持久输入队列

主 Agent 的 `send` 支持 `delivery_policy: "next_request"`（默认，注入下一次模型请求）和 `"after_completion"`（作为独立任务，等待当前工作正常收口后执行）。后续任务在同一会话中逐项执行。ACP prompt 使用下一次请求策略。

### 读取队列状态

`ready`（包括 `ready_paused` 状态）、`session_switched` 和 `status_response` 可携带 `input_queue` 队列投影。订阅 `input_queue_changed` 获取更新。投影缺失或为 null 时，队列状态尚不明确；`inputs: []` 表示已确认队列为空。

投影字段的用法：

| 字段 | 客户端用法 |
| --- | --- |
| `runtime_id`、`session_id`、`session_epoch`、`owner_task_id`、`work_dir_generation` | 将这五个字段完整复制到命令的 `target` 对象。owner 必须为 `main`；切换会话或工作目录后重新取得目标。 |
| `view_version`、`view_version_cas` | 先核对运行实例与会话身份，再比较版本并保留最新视图。`view_version_cas: true` 表示支持 `expected_view_version` 校验。 |
| `queue_revision`、每项输入的 `revision` | 清空队列或修改条目时携带对应修订号。存储错误变化可能只推进 `view_version`，不改变 `queue_revision`。 |
| `inputs`、`works` | 最多 128 项输入摘要及工作结果。每项预览最多 160 个 Unicode 字符；附件仅返回数量，不含路径和二进制数据。 |
| `restored_held`、`blocked` | 用于展示输入等待的原因。恢复的输入保持等待，直到用户继续或发送新输入。 |

后续项的 `wait_work_id` 指向 `works` 中它正在等待的工作；该工作成功收口后的第一个空闲时刻，后续项才会开始。失败、取消或结果未知都会让后续任务继续等待；用户发送新任务并成功收口后，队列继续推进。

### 发送后续任务

取得队列状态后，发送带唯一 `operation_id` 和当前 `target` 的命令。下面的示例身份与版本须替换成投影中的实际值；通过 stdin 发送时，每条 JSON 占一行：

```json
{"type":"send","operation_id":"queue-1","request_id":"request-1","target":{"runtime_id":"runtime-1","session_id":"session-1","session_epoch":1,"owner_task_id":"main","work_dir_generation":1},"expected_view_version":7,"content":"Check the documentation","delivery_policy":"after_completion"}
```

网关管理的进程还须携带与 `--gateway-instance` 一致的 `binding_id`。带上当前非零的 `expected_view_version`，可确保操作只应用到正在展示的视图；版本过期时返回 `conflict`，操作不会执行。

### 查看或修改条目

发送 `type: "input_queue"`，指定 `action`、唯一 `operation_id`、同样完整的 `target`，并在需要绑定时带上 `binding_id`。`expected_view_version` 的用法同上。例如：

```json
{"type":"input_queue","action":"update","operation_id":"queue-2","target":{"runtime_id":"runtime-1","session_id":"session-1","session_epoch":1,"owner_task_id":"main","work_dir_generation":1},"expected_view_version":8,"input_id":"input-1","expected_revision":1,"delivery_policy":"next_request"}
```

| 操作 | 额外必需字段 | 说明 |
| --- | --- | --- |
| `get` | `input_id` | 获取该项的完整文本与附件数量 |
| `update` | `input_id`、`expected_revision` | 更新正文（可选 `content`）或投递策略（可选 `delivery_policy`） |
| `delete` | `input_id`、`expected_revision` | 从队列中删除该项 |
| `hold_edit` | `input_id`、`expected_revision` | 暂停该项消费并锁定编辑状态 |
| `release_edit` | `input_id`、`expected_revision` | 解除锁定恢复排队 |
| `clear` | `expected_queue_revision` | 清空所有未开始的完成后执行项 |

省略 `content` 会保留正文和附件；提供该字段会替换正文，空文本替换会被拒绝。含附件输入的正文须在本地 TUI 编辑。持有或编辑条目时，它仍留在队列中；已经开始的输入不能编辑或删除。

### 处理回执

完成后执行的发送和 `input_queue` 命令都通过 `input_queue_result` 返回操作结果，以 `operation_id` 关联，不受事件订阅过滤。结果包含目标身份及当前可用的条目、队列修订号：

| `result` | 客户端动作 |
| --- | --- |
| `committed` | 操作成功。发送操作表示输入已持久入队，执行进度通过队列更新跟踪。 |
| `rejected` | 展示 `reason`，修正请求后再提交。 |
| `conflict` | 刷新队列与修订号，再判断是否重复操作。 |
| `unknown` | 先核对队列状态和会话历史，再决定是否重试；操作可能已经保存。 |

发送时提供 `request_id`，还会在 Agent 处理该输入后收到 `input_result`（此投递路径使用 `queued`、`rejected` 或 `unknown`）。入口校验失败可能只返回 `input_queue_result`，因此应以操作回执结束本次等待。`queued` 只回执一次，后续不会再发送第二条 `started`。连接在回执到达前断开时，也应先核对队列和历史再重发。

## 图片交付

订阅 `image_result` 可接收 `generate_image` 的完成结果。结果包含 `call_id`、`agent_id`、`status`，以及 `result` 中的简洁图片摘要。成功结果后会发送每张原图的 `image_artifact` 数据分块。原图无法读取时，会再发送一条具有相同 `call_id` 和 `agent_id` 的 `image_result`，其中包含 `delivery_error`；此时可能已经收到部分数据块。摘要中的成功 `status` 表示工具执行成功，只有全部图片收到末块且哈希匹配后，才表示原图传输完成。传输失败不会再次调用生图服务。

每块包含 `reference`、`call_id`、`request_id`、`agent_id`、`mime_type`、`width`、`height`、`size_bytes`、字节偏移 `offset`、末块标记 `last` 和 base64 `data`。逐块解码并按字节偏移拼接，收到 `last: true` 后核对摘要中的原图 SHA-256。每块原始数据最多 384 KiB，JSON 帧小于 600 KiB。传输内容是原图。

获取当前会话中已保存的原图：

```json
{"type":"image_artifact","request_id":"download-1","content":"artifact:images/sha256-<digest>.png"}
```

响应使用相同分块格式，并回传 `request_id`。只接受当前会话中的生成图片引用，拒绝任意磁盘路径和其他会话的文件。若会话 artifact 不可用或原图无法读取，`error` payload 也会回传 `request_id`，供客户端结束对应请求。该命令不会调用生图服务。Gateway 订阅图片结果后，需要拼接数据并通过对应聊天平台的文件或图片 API 转发。

## 事件

你会在 stdout 收到这些事件。下表覆盖了默认发出的响应类事件，以及可订阅的推送事件。对未知字段请保持宽容，把它们当作未来扩展字段，不要因为新字段而让客户端崩掉。

### 总是会发出（不需要订阅）

| 类型                 | 何时出现                                     | 主要 payload 字段 |
| -------------------- | -------------------------------------------- | ----------------- |
| `ready`              | 服务启动完成，可以接受命令                   | `session_id`，以及可选 worktree 信息：`name`、`branch`、`path`、`repo_root` |
| `question_receipt` | 问题操作的可靠接纳回执 | `operation_id`、`request_id`、`accepted`、`status`、`version`、`error` |
| `input_result` | 带 `request_id` 的 `send` 的消费回执 | `request_id`、`status`、可选 `turn_id` / `message` |
| `confirm_rule_intent_result` | 确认附带规则的保存结果 | `request_id`、`results[]`（含 `tool`、`pattern` 和可选 `error`） |
| `subscribe_response` | 响应 `subscribe`                             | `events` |
| `status_response`    | 响应 `status`                                | 见 [`status`](#status) |
| `models_response`    | 响应 `models`                                | `ok`、`message`、`status`、可选 `request_id` |
| `role_response`      | 响应 `role`                                  | `ok`、`message`、`role`、`roles[]`（元素含 `name`、`current`） |
| `error`              | 命令解析或执行错误                           | `message`，可选 `code`（例如 `stdin_line_too_long`）；`image_artifact` 失败时还可包含 `request_id` |

### 可订阅推送事件

| 类型                 | 何时出现                                     | 主要 payload 字段 |
| -------------------- | -------------------------------------------- | ----------------- |
| `workdir_changed` | 当前工作目录发生变化 | `path`、`worktree_id`、`generation` |
| `image_result` | 图片工具结果或原图交付错误 | `call_id`、`agent_id`、`status`、`result`、`delivery_error`；随后的 `image_artifact` 数据块见[图片交付](#图片交付)。 |
| `activity`           | Agent 进入新阶段                             | `agent_id`、`type`（如 `preparing`、`connecting`、`streaming`、`compacting`） 、`detail` |
| `assistant_message`  | 一条完整 assistant 消息可供消费              | `agent_id`、`task_id`、`agent_type`、`parent_agent_id`、`text`、`tool_calls`；main agent 的委托字段为空 |
| `idle`               | 主 agent 与所有 SubAgent 均已全局静默，可再次接收输入 | `last_outcome`（`completed` / `cancelled` / `error`）、`suppress_user_notification`（除非 agent 在上一次 idle 事件后运行过，否则为 `true`）、`running_jobs`（与 `status_response` 同口径；大于 0 时，每个计入的 job 结束后 agent 都会再跑一轮，随后再发一条 `idle`，等待工作结束的集成方应继续读取事件） |
| `done_completion`   | Done 工具完成并给出最终报告。只在 loop 运行期间产生——`done` 仅在此时挂载；`mode` 字段恒为 `normal` | `call_id`、`report`、`reason`、`status`、`agent_id`、`mode` |
| `confirm_request`    | 某个工具需要显式确认                         | `request_id`、`agent_id`、`tool_name`、`args_json`、`needs_approval`、`already_allowed`、`needs_approval_rules`、`already_allowed_rules`、`needs_approval_rule_items`、`already_allowed_rule_items`、`timeout_ms` |
| `confirm_resolved`   | 确认进入终态，`request_id` 不再可操作，应直接关闭而不是再回答；`approved` / `denied` 是客户端作答回执，`timeout` 是到期自动拒绝，`cancelled` 是提前结束 | `request_id`、`agent_id`、`tool_name`、`outcome`（`approved` / `denied` / `timeout` / `cancelled`） |
| `tool_ask_policy_denied` | 权限确认已按配置拒绝，未打开交互确认 | `call_id`、`tool_name`、`agent_id`、`policy`（`deny`）、`reason` |
| `question_request` | 题目可供回答 | `request_id`、`binding_id`、`task_id`、`request_scope_id`、`version`、`header`、`question`、`options`、`option_ids`、`option_details`、`multiple`、`response_policy`、`default_option_id`、`timer`、`duration_seconds`，可选 `deadline` |
| `question_updated` | 计时、介入、要求处置或历史补答发生变化 | 完整题目快照；历史补答附带含独立 `result_id` 的 `revision_result` |
| `question_resolved` | 题目进入终态 | 完整快照；`reason` 为 `answered`、`defaulted`、`no_response`、`superseded`、`cancelled` 或 `error` |
| `notification`       | agent 需要用户注意，但等待点不是标准 modal 请求 | `reason`、`message` |
| `handoff_request`    | planner 已保存 handoff plan，需要 client 批准或拒绝执行 | `request_id`、`plan_path`、`plan_text`、`plan_error`、`agents[]`，元素包含 `{name, default, model_pools, current_model_pool}`；没有合法目标时 `agents` 为空列表 |
| `handoff_cancelled`  | 待决 handoff 在 client 决策前被丢弃——更新的回合、会话切换或 `send` 自动关闭接管了它 | `request_id`、`reason`（`superseded`） |
| `role_change`        | 当前主角色已切换（经 TUI 或 `role set` 命令） | `role` |
| `local_shell_result` | `local_shell` 命令的执行结果                 | `command`、`output`、`failed`、`error` |
| `agent_started`      | 某个委托的 SubAgent runtime 开始运行（包括 parked task 的按需 rehydrate） | `agent_id`、`previous_agent_id`（rehydrate 时存在）、`task_id`、`agent_type`、`description`、`parent_agent_id`、`parent_task_id` |
| `agent_notify`       | 某个 agent 向 owner 或指定委派工作流发送非阻塞更新 | `agent_id`、`task_id`、`agent_type`、`parent_agent_id`、`parent_task_id`、`target_agent_id`、`target_task_id`、`kind`、`subtype`、`message` |
| `agent_done`         | 某个 SubAgent 完成任务                       | `agent_id`、`task_id`、`agent_type`、`parent_agent_id`、`parent_task_id`、`summary`、`message` |
| `assistant_rollback` | 丢弃尚未提交的流式 assistant 输出            | `agent_id`、`reason` |
| `info`               | 运行时信息消息                               | `agent_id`、`message` |
| `toast`              | TUI 中的瞬时通知；headless 可以忽略          | `agent_id`、`message`、`level`（`info` / `warn` / `error`） |
| `todos`              | 替换当前 todo 列表                           | `todos[]`，元素结构为 `{id, content, status, active_form}`；启用 `todo_write` 时，多个独立且正在处理的工作流可以同时为 `in_progress`，但必须使用唯一的 `active_form`。 |
| `compaction_status`  | 压缩生命周期事件：`started` 与终态（`succeeded`、`skipped`、`failed`、`cancelled`） | `status`、`trigger`（`manual`、`usage_driven`、`length_recovery`、`oversize_driven`、`model_driven`）、`reason`、`plan_id`（有界压缩计划标识，用于把终态与产生它的具体计划关联）。进度类遥测不转发。 |
| `session_switched`   | 当前会话换了，但进程没重启（执行 handoff plan、`/resume <id>`、`/new`） | `session_id`（换完之后的新会话） |
| `background_result`  | 后台任务结束后的持久结果；JOB RESULT 卡片唯一的推送通道——它通常在回合 `idle` 之后才落盘，后面不会再有 `assistant_message` 总结它 | `session_id`（Chord 发出该事件时活动会话）、`target_agent_id`、`message_index`、`content` |
| `context_notice`     | 持久的上下文压力提醒，headless 没有别的通道能收到它 | `session_id`（Chord 发出该事件时活动会话）、`target_agent_id`（发出该提醒的 SubAgent；主会话为 `main`）、`level`、`message`、`message_index` |
| `lsp_followup`       | 持久的 LSP 晚到诊断：最近写过的文件在工具结果返回之后，语言服务器又报出的诊断（例如 gopls 的 analyzer 结果），有新的 error 或 warning 时才发出；模型会在下一次请求里收到同样的文字，可能发生在后续回合 | `session_id`（Chord 发出该事件时活动会话）、`message`、`message_index` |
| `progress_notice`    | 持久的进度提醒，请主代理在长工具链中汇报进展；仅在配置 `progress_reminder: true` 时推送；代理的实际汇报通过 `assistant_message` 发送 | `session_id`、`message`、`message_index` |
| `error`              | 运行时错误                                   | `agent_id`、`message`，可选 `code` |

如果 stdin 上的单行输入超过协议行长度限制，Chord 会输出带 `code: "stdin_line_too_long"` 的 `error` envelope，并继续读取后续行。集成方应在存在 `code` 时用它做错误分类，把 `message` 作为面向人的诊断信息。

静默重试不会推送。TUI 只记在错误面板里的那次重试不会产生 `error` envelope，也不会动 `last_error` / `last_outcome`（`status_response` 与 `idle` 里看到的）：中途重试一次、最后恢复成功的回合，`idle` 里看到的仍然是 `completed`。真正失败时总会跟一条非静默错误，集成方只管看那一条。

纯工具调用轮次（包括 SubAgent 调用 `Complete`）的 `assistant_message.text` 可能为空。Chord 会记 warning 便于观测；gateway 集成应跳过空消息，从 `agent_done` 读取 SubAgent 完成汇报。

`agent_done.message` 包含面向上级代理的完整完成报告，其中可包含检查汇报、剩余限制和文件归属警告。文件列表用 `reported_files_changed` 和 `actual_files_changed` 区分自报与观测。读取完整报告用 `message`，展示简短完成标签用 `summary`。详见[完成汇报](./tools_CN.md#完成汇报)。

进入静止状态的 SubAgent 可能释放 live runtime，但 task 与 transcript 会持久保留。后续获授权的定向通知可用新的 `agent_id` rehydrate 该任务；集成方应使用稳定的 `task_id` 路由，并根据 `agent_started.previous_agent_id` 替换 runtime 级标签。

`idle` 是全局静默信号，不是单次请求完成信号。只要任一 agent 仍在运行、内部事件或需要处理的 mailbox 消息仍在排队、Handoff 决策还没完成，或某个 SubAgent 还有等待下一请求消费的输入，Chord 就不会发出 `idle`。目标 busy 时，排队消息会在下一个请求边界处理；可恢复但未运行的目标会先被唤醒。发往主 inbox 的 progress / notice 快照是可处理的工作，不是纯信息：主代理空闲时，Chord 会把待投递的更新合并成一批、按到达顺序投递，在发出全局 idle 之前先唤醒主代理投递完这批，每来一批都会多一次主回合与 LLM 请求，idle 也要等这批投递收尾才发出。`suppress_user_notification` 不改变 idle 状态收口，只告诉面向用户的集成：当这次静默之前并没有真实的 agent 工作（例如启动、会话 / model pool / MCP 切换或其它用户主动导航）时，不要发出通用完成提醒。除非 agent 在上一次 idle 事件之后确实运行过（主回合、loop 执行或活跃的 SubAgent 工作），否则该字段为 `true`。`notification` 则用于 runtime 明确等待用户输入的提醒；当前 `reason="user_input_required"` 覆盖权限、Question、Handoff、loop 决策和 notify 协议纠正。权限、Question 和 Handoff 各自的请求已经以卡片或聊天文本形式发过提示，集成方可以在该请求仍待处理时丢掉重复的提醒；loop 决策和 notify 纠正没有其它提示通道。

## 通过 `send` 兼容 slash 命令

为方便接入只有单一文本输入的聊天表面，headless 也支持通过 `send` 发送这些 slash 命令：

- `/models status`、`/models <pool>`、`/models --agent <name> <pool>`
- `/role status`、`/role <name>`：查询或切换当前主角色（与 `role` 协议命令同一操作）
- `/help`、`/stats`、`/compact`、`/loop on`、`/loop off`（仅当当前主 Agent 角色可使用 `done` 工具时）

裸 `/models` 会被当作 `/models status`，裸 `/role` 会被当作 `/role status`。`/new` 和 `/resume <id>` 在 headless 里可用，会在进程内换会话（并推送 `session_switched`）。裸 `/resume` 仍然需要 TUI 的选择器，`/export` 这类命令也是；这些会返回 `error` envelope，说明「X 仅在本地 TUI 模式可用」。

## 最小 Python 客户端示例

```python
import json
import subprocess

proc = subprocess.Popen(
    ["chord", "headless", "-d", "/path/to/project"],
    stdin=subprocess.PIPE,
    stdout=subprocess.PIPE,
    stderr=subprocess.DEVNULL,
    bufsize=1,
    text=True,
)

def send(cmd: dict) -> None:
    proc.stdin.write(json.dumps(cmd) + "\n")
    proc.stdin.flush()

events = (json.loads(line) for line in proc.stdout)

# 第一行一定是 ready，收到后再订阅并发送消息。
assert next(events)["type"] == "ready"
send({"type": "subscribe",
      "events": ["activity", "assistant_message", "idle", "done_completion"]})
send({"type": "send", "content": "Summarize the project structure."})

# 打印事件，直到 agent 回答完，且 idle 显示没有仍欠 agent 完成通知的 job。
answered = False
for ev in events:
    print("<-", ev["type"], ev.get("payload"))
    answered = answered or ev["type"] == "assistant_message"
    if (
        answered
        and ev["type"] == "idle"
        and ev["payload"].get("running_jobs", 0) == 0
    ):
        break

proc.stdin.close()
proc.wait()
```

生产环境中还需要处理 `confirm_request`（通过 `confirm` 回答）、`question_request`（通过 `question` 回答）和 `handoff_request`（通过 `handoff` 回答）；权限与交接审批需要答复；问题允许先继续独立工作。

## chord-gateway：推荐的 headless 消费方式

如果你想把 Chord 接到聊天表面（飞书、微信等）或搭建多用户 gateway，通常**不需要**自己从零实现 headless 协议。配套项目 [keakon/chord-gateway](https://github.com/keakon/chord-gateway) 已经对其做了封装，并补上了协议刻意留给外层处理的部分：

- 进程生命周期：按 session 拉起 / 重启 `chord headless`，并回收空闲进程。
- 多租户隔离：按用户隔离工作目录、审计日志、限流。
- 聊天平台适配：飞书 / 微信 webhook、消息分段、图片转发。
- 权限交互：把 `confirm_request` / `question_request` 渲染成聊天回复，再映射回 `confirm` / `question` 命令。
- 基于以上 wire format 的重连辅助。

本页描述的是更底层的协议契约，适合那些需要 `chord-gateway` 之外能力的集成方。如果你的目标是「让人能在手机上和 Chord 对话」，优先从 chord-gateway 开始；只有在你有明确理由时，再直接下沉到 headless 协议。

## 适合的用法

- 让外层 gateway 管理进程生命周期。
- 让外层系统决定哪些事件展示给最终用户。
- 在外层实现工作目录、权限、审计、多租户边界控制。
- 在工具执行环境和出口代理上实施网络策略。按 [WebFetch 部署验收清单](./permissions-and-safety_CN.md#部署验收清单)分别验证 URL 权限和网络出口。

## 它不替代什么

`chord headless` 不是：

- 浏览器应用
- 多租户安全边界
- 完整权限沙箱

更高层的部署方式，见 [chord-gateway](https://github.com/keakon/chord-gateway)。

## 相关

- [使用指南](./usage_CN.md)
- [CLI：chord headless](./cli_CN.md#chord-headless)
- [权限与安全](./permissions-and-safety_CN.md)
- [常见问题排查](./troubleshooting_CN.md)
