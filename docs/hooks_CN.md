# Hooks

<!-- description: 在 Chord 生命周期节点（工具调用前、LLM 返回后、agent 空闲等）运行你自己的命令。 -->

Hooks 让你在 Chord 生命周期的明确节点运行外部命令：工具即将执行、LLM 调用返回、Agent 进入 idle 等。常见用途包括通知、审计、自动化门禁以及批量操作后的检查。

本页是完整参考。更高层的用法建议见 [扩展与定制](./customization_CN.md)。

## Hook 是怎么跑起来的

某个注册的触发点命中时，Chord 会：

1. **启动配置好的命令**（`shell` 行 或 `argv` 列表二选一）。
2. **从 stdin 发送 JSON envelope**（见 [Envelope](#envelope)）。
3. **设置一组 `CHORD_HOOK_*` 环境变量**（见 [环境变量](#环境变量)）。
4. **把工作目录设为会话的工作目录**——即会话当前所在的 checkout；会话在 worktree 中时就是该 worktree。
5. **读 hook 的 stdout**，按触发点的类别解析为 sync result、automation result 或纯文本（见下文）。
6. **施加超时**（默认 30 秒，可按 hook 配置）。

stdout 不是合法 JSON 时记录为解析失败；非零退出码记录为执行失败。Hook 失败**永远不会**让 Chord 崩溃。sync hook 失败、超时或输出非法 JSON 时动作会照常继续，必须生效的限制请用[权限规则](./permissions-and-safety_CN.md)。

## Hook 类别

16 个触发点按类别分为三类，决定 hook 能返回什么：

| 类别            | 触发点                                                                          | 行为                                                                                                                |
| --------------- | ------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| **sync（同步）** | `on_tool_call`、`on_before_llm_call`、`on_before_tool_result_append`            | 同步拦截。stdout 输出 `{"action": "continue\|block\|modify", "message": "...", "data": {...}}`。`block` 终止动作；`modify` 用 `data` 替换下游载荷。 |
| **automation**  | `on_tool_batch_complete`                                                        | 异步任务。stdout 输出 `{"status": "...", "summary": "...", "body": "...", "severity": "...", "append_context": bool, "notify": bool}`。结果可选地拼回上下文。 |
| **observer**    | 其余 12 个（`on_idle`、`on_session_start`、`on_after_llm_call`、`on_task_start` 等） | stdout 仅写入日志，无法 block 或 modify。纯副作用。                                                                 |

## 触发点

| 触发点                            | 类别        | 触发时机                                                                              | 常见 `data` 字段                                            |
| --------------------------------- | ----------- | ------------------------------------------------------------------------------------- | ----------------------------------------------------------- |
| `on_session_start`                | observer    | 创建或恢复一个会话                                                                    | `{}` |
| `on_session_end`                  | observer    | 会话正常关闭                                                                          | `{}` |
| `on_before_llm_call`              | sync        | 即将给模型发请求                                                                      | `model`、`message_count` |
| `on_after_llm_call`               | observer    | 模型响应（含重试）完成后                                                              | `model`、`input_tokens`、`output_tokens`、`tool_calls`（数量） |
| `on_tool_call`                    | sync        | 工具实际执行前                                                                        | `tool_name`、`args`、`path` / `paths`（文件类工具） |
| `on_tool_result`                  | observer    | 工具返回后                                                                            | `tool_name`、`args`、`result`、`diff`、`error`（失败时） |
| `on_before_tool_result_append`    | sync        | 工具结果即将被追加到上下文（最后一个改/脱敏机会）                                     | `tool_name`、`args`、`raw_result`、`display_result`、`context_result`、`error` |
| `on_tool_batch_complete`          | automation  | 一轮中多个工具批量完成时（典型场景：编辑批量）                                        | `changed_files`、`tool_calls`                               |
| `on_before_compress`              | observer    | 上下文压缩开始前                                                                      | `message_count`、`context_tokens`、`target_tokens`、`manual` |
| `on_after_compress`               | observer    | 上下文压缩完成后                                                      | `message_count`、`context_tokens`、`manual`、`model`、`history_path`、`backup_path` |
| `on_idle`                         | observer    | Agent 切到 idle（一轮结束，等待用户输入）                                             | `{}` |
| `on_wait_confirm`                 | observer    | 工具需要用户确认（permission 为 `ask`）                                               | `tool_name`、`args_json`、`timeout_ms`、`needs_approval` |
| `on_wait_question`                | observer    | Agent 开始等待问题的回答 | `tool_name`、`agent_id`、`task_id`、`questions`（每项含 `question_id`、`header`、`question`、`options`、`multiple`） |
| `on_agent_error`                  | observer    | Agent 报错（LLM 错、工具失败等）                                                      | `message`、`error_kind`、`source_agent_id` |
| `on_task_start`                   | observer    | 委派任务的 attempt 即将启动（新准入，或恢复时重开一个已结算任务为新 attempt）          | `task_id`、`attempt`、`agent_def_name`、`state`             |
| `on_task_complete`                | observer    | 任务 attempt 落到终态（`completed` / `failed` / `cancelled`）                         | `task_id`、`outcome`、`summary`、`changed_files`            |

`data` 内部具体字段会随版本演进。为了保证平稳集成：没用到的字段当作不透明对待，只依赖你真正需要的 key。

`project_root` 是**会话的工作目录**——即会话当前所在的 checkout；会话在 worktree 中时就是该 worktree，不一定是仓库的主工作区。需要 checkout 根时，在 hook 里跑 `git rev-parse --show-toplevel`。

## 任务生命周期事件

每次委派任务尝试中，Chord 对以下两类事件各最多派发一次：

| 触发点              | 触发时机                                                                                              |
| ------------------- | ----------------------------------------------------------------------------------------------------- |
| `on_task_start`     | 任务 attempt 准入注册时触发：新委派准入成功，或恢复时把已结算任务重开为新 attempt。同一 attempt 的恢复/续跑不触发。 |
| `on_task_complete`  | 任务 attempt 落到终态（`completed`、`failed` 或 `cancelled`），且在运行中首次成功落盘时派发（包括在线补写，不做重放）。 |

投递是尽力而为（best effort）：事件在后台 goroutine 上运行 hook，受 hook 自身超时约束，没有重试或重放；不保证进程关闭时送达，也不保证事件命令的执行顺序。某个触发点未配置 hook 时不启动外部命令。

任务在准入时绑定所属会话与 **owner**。Envelope 标识的是该任务的 owner（委派任务的 agent，而不是 worker 本身）：`agent_id`/`agent_kind` 是主 agent 或委派的 SubAgent；`selected_model`/`running_model` 来自 owner（owner 离线时采用该 owner 的持久记录，无法获取时留空）；`turn_id` 是事件发生时 owner 的当前 turn（事件发生在 turn 之外时缺省，例如对搁置任务的过期扫描）。worker 的任务身份在 payload 中。

`on_task_start` 的 `data`：

| 字段             | 类型   | 含义                                                                    |
| ---------------- | ------ | ----------------------------------------------------------------------- |
| `task_id`        | string | 任务标识                                                                 |
| `attempt`        | number | 正在启动的 attempt（新委派为 1）                                          |
| `agent_def_name` | string | 任务运行的 agent 类型                                                     |
| `task_desc`      | string | 委派描述，截断到 2048 字节                                                |
| `depth`          | number | 委派深度（直接委派为 1）                                                  |
| `owner_agent_id` | string | owner agent ID（主 agent 持有时为空）                                     |
| `owner_task_id`  | string | owner 的任务 ID（主 agent 持有时为空）                                    |
| `state`          | string | 注册时的任务状态。首次注册外部任务或重新打开内部任务时，可以是 `idle`。 |
| `external`       | bool   | 任务是否运行在外部 coding-agent 后端上                                    |

`on_task_complete` 的 `data`：

| 字段                                | 类型        | 含义                                                                        |
| ----------------------------------- | ----------- | --------------------------------------------------------------------------- |
| `task_id`                           | string      | 任务标识                                                                     |
| `attempt`                           | number      | 结算的 attempt                                                               |
| `agent_def_name`                    | string      | 任务运行的 agent 类型                                                        |
| `task_desc`                         | string      | 委派描述，截断到 2048 字节                                                   |
| `depth`                             | number      | 委派深度                                                                     |
| `owner_agent_id` / `owner_task_id`  | string      | owner 身份（主 agent 持有时为空）                                            |
| `outcome`                           | string      | 终态结果：`completed`、`failed` 或 `cancelled`                                |
| `summary`                           | string      | 结算摘要，截断到 2048 字节                                                   |
| `changed_files`                     | list        | runtime 观测到的改动文件，`{"path": ...}` 项（与 `actual_files_changed` 一致） |
| `reported_files_changed`            | string list | worker 自述的文件列表，最多前 50 条                                          |
| `actual_files_changed`              | string list | runtime 观测的文件列表，最多前 50 条                                         |
| `reported_files_changed_truncated` / `actual_files_changed_truncated` | bool | 超过 50 条被截断时为 `true`                         |
| `file_attribution_incomplete`       | bool        | runtime 无法把每个观测到的改动归因到本任务                                   |
| `external`                          | bool        | 任务运行在外部 coding-agent 后端上                                           |

这些触发点的过滤器行为：

- `agents`、`agent_kinds`、`models` 匹配 envelope，即任务的 **owner**，而不是 worker。
- `paths` 与 `min_changed_files` 作用于 `changed_files`——runtime 观测值，不是 worker 自述。`on_task_start` 不带文件，所以这两个过滤器永远不匹配它。
- `only_on_error` 永远不匹配：任务 payload 不含 `error` 字段。

## Envelope

每次 hook 都从 stdin 收到这份 JSON：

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

## 环境变量

除了 stdin，Chord exec 之前会注入下列变量（值为空时不设置）：

| 变量                              | 来源                                                              |
| --------------------------------- | ----------------------------------------------------------------- |
| `CHORD_HOOK_POINT`                | Envelope `point`                                                  |
| `CHORD_HOOK_SESSION_ID`           | Envelope `session_id`                                             |
| `CHORD_HOOK_TURN_ID`              | Envelope `turn_id`                                                |
| `CHORD_HOOK_AGENT_ID`             | Envelope `agent_id`                                               |
| `CHORD_HOOK_AGENT_KIND`           | Envelope `agent_kind`                                             |
| `CHORD_HOOK_PROJECT_ROOT`         | Envelope `project_root`                                           |
| `CHORD_HOOK_SELECTED_MODEL`       | Envelope `selected_model`                                         |
| `CHORD_HOOK_RUNNING_MODEL`        | Envelope `running_model`                                          |
| `CHORD_HOOK_TOOL_NAME`            | 便捷字段：从 `data.tool_name` 提取                                |
| `CHORD_HOOK_TIMEOUT_MS`           | 便捷字段：从 `data.timeout_ms` 提取                               |
| `CHORD_HOOK_ERROR_KIND`           | 便捷字段：从 `data.error_kind` 提取                               |

你在 hook 配置里 `environment:` 下写的所有键值也会原样注入。

## stdout 协议

### Sync hook

```json
{
  "action": "continue",
  "message": "可选的人类可读注释",
  "data": null
}
```

- `continue`（stdout 为空时的默认）：让动作继续。
- `block`：终止动作；`message` 显示给用户。
- `modify`：替换下游数据。同一触发点的多个 hook 按配置顺序执行，后面的 hook 看到的是此前修改后的数据。
  - `on_tool_call`：以 `{"args": {...}}` 返回完整的新参数，`data` 中其他字段会被忽略。工具按最终参数执行，且最终参数会重新经过权限规则，因此改写后仍可能被拒绝或需要确认。后续 hook 的 `tools` / `paths` 过滤按新参数匹配。
  - `on_before_tool_result_append`：返回字符串字段 `display_result` 和/或 `context_result`，`data` 中其他字段会被忽略。
  - `on_before_llm_call` 不支持 `modify`。
- `on_before_tool_result_append` 的 `block` 只对 `present` 生效，其他工具会忽略。

### Automation hook（`on_tool_batch_complete`）

```json
{
  "status": "success",
  "summary": "linted 12 files, 0 issues",
  "body": "详情...",
  "severity": "info",
  "append_context": false,
  "notify": false
}
```

- `status`：`success` 或 `failed`。
- `severity`：`info`、`warning`、`error`。默认 `info`；`status == failed` 时默认 `error`。
- `append_context: true` 让 Chord 把结果拼进下一次 LLM 调用。
- `notify: true` 把 summary 抛给用户。

### Observer hook

stdout 以纯字符串形式写入日志，没有 schema：想 print 什么就 print 什么，方便排错就行。

## HookDef 字段

```yaml
hooks:
  on_tool_call:
    - name: audit-shell
      command: ["./scripts/audit-shell.sh"]   # 或写成 shell 字符串：command: "./scripts/audit-shell.sh"
      timeout: 10                             # 秒，默认 30
      tools: ["shell"]                         # glob 匹配 tool 名
      paths: ["src/**/*.go"]                  # glob 匹配相关路径
      agents: ["main", "reviewer-*"]          # glob 匹配 agent 实例 ID
      agent_kinds: ["main", "sub"]            # 精确匹配
      models: ["anthropic/*"]                 # glob 匹配 selected/running model
      min_changed_files: 0                    # 至少 N 个文件改动才跑
      only_on_error: false                    # 仅 payload 含错误时跑
      join: background                        # 仅 automation：background | before_next_llm
      result: notify_only                     # 仅 automation：ignore | notify_only | append_on_failure | always_append
      result_format: summary                  # 仅 automation：summary | tail | full
      max_result_lines: 50                    # 仅 automation
      max_result_bytes: 4096                  # 仅 automation
      debounce_ms: 0
      concurrency: ""                         # 串行化 key
      retry_on_failure: 0
      retry_delay_ms: 0
      environment:
        AUDIT_LEVEL: strict                   # 原样注入
```

所有 filter 是 AND 关系：每个非空 filter 都满足时才跑。

## 示例

### 1. idle 时通知（observer）

```yaml
hooks:
  on_idle:
    - name: notify-idle
      command:
        - osascript
        - -e
        - 'display notification "Chord is idle" with title "Chord"'
```

副作用即通知，stdout 被丢弃。
只有主 agent、所有 SubAgent 以及自动续跑队列都进入空闲后，才会触发 `on_idle`。

### 2. 拒绝危险 shell 命令（sync）

```yaml
hooks:
  on_tool_call:
    - name: deny-rm-rf
      tools: ["shell"]
      command: |
        # 从 stdin 读 envelope，按需 block
        jq -e '.data.args.command | test("^rm -rf|^sudo")' >/dev/null \
          && echo '{"action":"block","message":"已拒绝危险命令"}' \
          || echo '{"action":"continue"}'
```

`jq` 从 stdin 读 envelope；命中正则就输出 `block`，Chord 终止该工具调用。

### 3. 编辑批量后跑 lint（automation）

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

lint 失败时把截断后的 tail 拼进下一次 LLM 上下文，让模型据此调整。

### 4. 脱敏工具输出里的 API key（sync, modify）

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

### 5. 任务完成后转发给 CI（observer）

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

运行期间每个首次成功落盘的结算 attempt 都会触发 webhook（不保证进程关闭时送达）。需要收窄范围时用过滤器：`agent_kinds: ["main"]` 只保留主 agent 持有的任务，`agents: ["reviewer-*"]` 按实例 ID 匹配某个委派角色。

## 调试 hook

每次 hook 运行都会以 `hook execution [...]` 记录触发点、hook 名、状态、action 和耗时；成功执行记为 debug 级别，失败和超时记为 warning。设置 `CHORD_HOOK_DEBUG=1` 还会记录被过滤条件跳过的 hook。详见 [环境变量](./environment_CN.md#开发与调试)。

Hook 行为反常时：

1. 在 `chord.log` 里搜索带 `status failed` 或 `status timed_out` 的 `hook execution` 行。
2. 拿同样的 envelope 从 stdin 喂给命令手动复现。
3. 检查 stdout 是不是合法 JSON（`echo "$out" | jq .`）。

## 相关

- [扩展与定制](./customization_CN.md)：更高层的食谱
- [配置与认证](./configuration_CN.md)：完整 `config.yaml` schema
- [环境变量](./environment_CN.md)：`CHORD_HOOK_DEBUG`
- [权限与安全](./permissions-and-safety_CN.md)：什么时候用 hook、什么时候用 permission 规则
