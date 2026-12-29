# CLI 参考

查找启动、登录、会话、清理和 worktree 管理命令，以及各命令的选项与示例。

首次使用建议先看 [快速开始](./quickstart_CN.md)。

## 用法摘要

```text
chord [全局 flag] [命令] [命令 flag] [参数]
```

不带任何命令时，`chord` 在当前目录启动本地 TUI。

## 命令一览

| 命令                              | 用途                                                              |
| --------------------------------- | ----------------------------------------------------------------- |
| `chord`                           | 启动本地 TUI                                                      |
| `chord auth [provider]`           | 用 `preset: codex` provider 登录 OAuth                            |
| `chord config add [<provider>/<model>]` | 浏览已验证目录，或添加已知模型引用，并追加到模型池 |
| `chord config advise`             | 查看并处理模型目录给出的配置建议                                    |
| `chord config refresh-catalog`       | 从上游数据仓库拉取最新 tag 的目录快照                             |
| `chord takeover <action>` | 查询、发起移交或重试保存，支持有界 JSON 输出 |
| `chord headless`                  | 无 TUI 启动，stdio JSON 控制面                                    |
| `chord acp`                       | 为 ACP 客户端提供 stdio 版 Agent Client Protocol 服务             |
| `chord doctor config`             | 校验全局 / 项目配置文件与模型池引用                               |
| `chord doctor models`             | 诊断已配置的 provider/model 调用链                                |
| `chord doctor skills`             | 诊断 skill 的发现、加载与可见性                                    |
| `chord doctor agents`             | 诊断 agent 定义与外部后端命令                                      |
| `chord doctor mcp [server]`       | 离线检查 MCP 配置与已保存凭据；加 `--connect` 测试连接             |
| `chord mcp list \| login \| logout` | 列出 MCP server 与凭据状态，或登录 / 退出 OAuth MCP server，见 [MCP 登录](./usage_CN.md#mcp-登录与连接诊断) |
| `chord cleanup status`            | 查看路径定位器管理的 state/cache/logs 体积                        |
| `chord cleanup <kind>`            | 清理 `sessions` / `dumps` / `cache` / `logs` / `project`（默认 dry-run）    |
| `chord worktree list`             | 列出当前仓库下 chord 管理的 worktree                              |
| `chord worktree remove <name>`    | 移除 chord 管理的 worktree                                        |
| `chord worktree finish <name>`    | 先将目标分支合入真实 worktree，再把结果 squash 回去并删除 worktree |
| `chord resume <session-id>`       | 按 session id 恢复，自动定位到对应的 worktree                     |
| `chord import <source> [file]`    | 把外部 agent 会话导入 Chord；可识别工具会在参数能标准化时转换为结构化 Chord 工具卡 |
| `chord sessions list`           | 只读列出最近会话及占用状态 |
| `chord sessions project <id>`     | 把已落盘会话投影成每 turn 一行的 JSONL 事实（只读）               |
| `chord notify`                    | 从 Shell job 向启动它的 Agent 报告状态事件，见 [Shell job 通知](./usage_CN.md#shell-job-通知) |
| `chord completion <shell>`        | 为 `bash`、`fish`、`powershell` 或 `zsh` 生成 shell completion 脚本 |
| `chord help [command]`            | 显示命令帮助                                                      |

## 全局 flag

下列 flag 所有命令都接受，与环境变量、`config.yaml` 协同生效（优先级：CLI flag > 环境变量 > 配置文件）。

| Flag             | 说明                                                                                                | 环境变量              | 默认值                                                                       |
| ---------------- | --------------------------------------------------------------------------------------------------- | --------------------- | ---------------------------------------------------------------------------- |
| `--api-base`     | 本次运行的 provider 基础 URL 覆盖；设置后优先于各 provider 的 `api_url` | `CHORD_API_BASE`      | 空                                                                           |
| `--config-home`  | 配置主目录，包含 `config.yaml`、`auth.yaml`、`agents/`、`skills/`、`commands/`                      | `CHORD_CONFIG_HOME`   | 已设 `$XDG_CONFIG_HOME` 时取 `$XDG_CONFIG_HOME/chord`，否则 `~/.config/chord` |
| `--state-dir`    | 持久运行时状态（sessions、exports、logs、project registry、worktree metadata）                      | `CHORD_STATE_DIR`     | 已设 `$XDG_STATE_HOME` 时取 `$XDG_STATE_HOME/chord`，否则 `~/.local/state/chord` |
| `--cache-dir`    | 可重建缓存（runtime caches、临时产物）                                                              | `CHORD_CACHE_DIR`     | 已设 `$XDG_CACHE_HOME` 时取 `$XDG_CACHE_HOME/chord`，否则 `~/.cache/chord`  |
| `--sessions-dir` | 仅覆盖 sessions 根目录                                                                              | `CHORD_SESSIONS_DIR`  | `<state-dir>/sessions`                                                       |
| `--logs-dir`     | 仅覆盖 logs 目录                                                                                    | `CHORD_LOGS_DIR`      | `<state-dir>/logs`                                                           |
| `-h`, `--help`   | 显示当前命令帮助                                                                                    | —                     | false                                                                        |
| `-v`, `--version`| 打印构建与运行时版本信息后退出                                                                      | —                     | false                                                                        |

完整目录布局见 [目录与路径](./paths_CN.md)。完整环境变量列表见 [环境变量](./environment_CN.md)。

`-v/--version` 只在 root 命令上可用。各子命令都支持 `-h/--help`，并接受上表中的路径 / API 覆盖类全局 flag。

## `chord`（默认：TUI）

在当前目录启动本地 TUI。该目录会成为 session working directory：相对文件路径、省略的 `shell` workdir，以及省略的 `grep` / `glob` 搜索根都会从这里解析。当 `--worktree` 或 `chord resume` 切换到 Chord 管理的 worktree 时，该 worktree 路径会成为 session working directory；文件工具本身不需要理解 git worktree。Chord 会在第一条用户消息前（以及上下文压缩后）注入这个目录，让模型看到与工具一致的路径基准。面向用户的工具卡片可以为了可读性显示相对该目录的路径，但原始 tool-call 参数和 session 导出会保留模型实际传入的路径，便于审计。

首次启动时，如果全局 `config.yaml` 缺失且 Chord 能取得控制 TTY，就会先启动一次性的初始化向导，再进入 TUI；它问什么、写哪些文件、没有控制 TTY 时怎么处理，见[快速开始](./quickstart_CN.md#2-第一次运行)。`help`、`version` 和非 root 子命令都不会触发这个向导。

### Flag

| Flag                         | 说明                                                                                                                                                        |
| ---------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `-c`, `--continue`           | 恢复本项目最近一个非空、且未被其它进程占用的会话                                                                                                            |
| `-r`, `--resume <id>`        | 恢复当前目录所属仓库里指定 session id 的会话。会话记录过 chord 管理 worktree 时，会先切回该 worktree                                                     |
| `--takeover <id>` | 接管同一工作区中网关管理的会话，自动接续因交接中断的工作 |
| `--takeover-timeout <duration>` | 接管等待预算；省略时持续等待，`0` 仅等待接纳 |
| `--fork-history[=N]`         | 先把 `--resume` 指定的会话在某次压缩边界上 fork 出来，再恢复这个 fork：省略 N 表示最近一次已应用边界，或传 `history-N` 序号（如 `=2`）。只能与 `--resume` 一起用，且该会话必须属于当前仓库。源会话即使正被其它进程打开也可以 fork（见下文[恢复会话](#恢复会话)） |
| `--yolo`                     | 启动时启用 YOLO 模式：解除主 agent 已获授范围内的确认与调用级权限限制；角色能力边界保持不变                                                       |
| `-w`, `--worktree [name]`    | 创建或进入 chord 管理的 git worktree（不传名字时自动命名）；同一仓库的所有 checkout 共享会话。与 `--continue` / `--resume` 配合时，以该 worktree 为工作目录继续仓库里最近的会话 |
| `--reset-branch`             | 仅与 `--worktree` 搭配：把没有任何 worktree 检出的遗留分支重置到当前 HEAD，而不是拒绝复用该名字                                                              |
| `--skip-project-config`      | 本次运行忽略当前目录的项目配置（`.chord/`），见[项目配置信任门禁](./configuration_CN.md#项目配置信任门禁) |
| `--trust-project-config`     | 本次运行直接应用当前目录的项目配置，不保存授权 |

`--continue` 与 `--resume` 互斥；`--fork-history` 只能与 `--resume` 搭配，不能与 `--continue` 或 `--worktree` 组合。

`--continue` 取当前进程能够打开的、最近有活动的非空会话。Chord 按 `main.jsonl` 与已有 `usage-summary.json` 两个修改时间中较新的那个排序，不会扫描完整会话，也不会额外维护项目级索引。复制或恢复会话文件可能改动文件时间；没有更新这两个文件的活动，也不会改变排序。

已被另一个运行中的 Chord 进程占用的会话会被跳过，改用下一个候选；跳过时会给出一条一次性提示（TUI 里是 toast，headless 的 ready envelope 里有 `skipped_locked_sessions` 字段，日志里也会记录），不会静默切换。如果所有会话都被占用，Chord 会新建一个。`--resume <id>` 指定的是某一个具体会话，因此该会话已被占用时会报错，而不会替换成别的会话。

### 恢复会话

两条入口走的是同一条恢复管线，区别只在如何定位会话：

- `chord --resume <id>`（别名 `-r`）恢复当前目录所属仓库里的会话。它可以与 `--continue` / `--worktree` 组合，也是脚本与 headless 使用的形态。
- `chord resume <id>` 用显式命令做同一套定位：先打印切到了哪个 checkout，再在该目录启动 TUI。

这几条入口都会切回会话记录的 chord 管理 worktree，`--continue` 也一样：它先挑出会话，再进入那个会话记录的 checkout。因此在主工作区也能继续 worktree 里的会话，换到同一仓库的其它 checkout 也一样。如果那个 worktree 已经不在了，Chord 会给出提示、在会话里记录这次回退：`chord resume <id>` 改在仓库的主工作区继续，`--resume` 与 `--continue` 则在启动 chord 的 checkout 里继续，落在 worktree 里就把它记下来。

一句话选择：这几条入口能定位的会话相同，按调用习惯挑即可——默认命令上的 flag，或独立的 `chord resume <id>` 命令。

### 示例

```bash
# 直接启动
chord

# 恢复最近一个会话
chord --continue

# 恢复指定 session
chord --resume 20260428064910975

# 创建/进入 chord 管理的 worktree
chord --worktree feat-auth

# 进入 worktree 并恢复其内最近会话
chord --worktree feat-auth --continue
```

## `chord auth [provider]`

在基础配置完成后再用它登录。该命令用于 `preset: codex` 的 OAuth provider，并把凭据存入 `~/.config/chord/auth.yaml`。Chord 还会把机器维护的共享 OAuth 运行时状态保存在 `~/.config/chord/auth.state.json`，这样额度 / reset 缓存不会频繁改写 `auth.yaml`。不带 provider 名时，Chord 自动选择唯一的 codex provider；多个时会让你选。首次向导也可以在初始化过程中直接完成这条 Codex OAuth 登录链路；`chord auth codex` 仍然适合后续重新登录或补登录。

如果浏览器显示 `Invalid authorization response.`，而终端仍在等待，请打开终端里本次登录的链接。Chord 最多等待 5 分钟。你可以在浏览器中拒绝授权，或在终端按 Ctrl+C 结束本次登录。

正常模型请求过程中，如果 OAuth 返回 HTTP 401/403 `token_invalidated`、token revoked、refresh token 过期或账号停用等错误，Chord 会把它视为永久凭据故障。匹配的 OAuth 运行时状态会被标记为已过期、已停用或已失效（优先使用账号 / 用户元数据，其次回退到 refresh token 哈希），该凭据会从可选 key 池中移除，并刷新 TUI 侧边栏的 `Keys` 计数。错误面板的重试记录会显示 OAuth 邮箱 / 账号，以及打码后的 `key=...` 标识（展示少量前缀和后缀，便于人工区分）。需要恢复账号时重新运行 `chord auth` 登录；需要移除不可用残留时运行 `chord auth state clean`。

### Flag

| Flag             | 说明                                                                                                                                                                 |
| ---------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--device-code`  | 改用 device-code 流程（在 provider 网页粘贴一次性 code），而非本地浏览器回调。适用于 SSH / 无桌面 / WSL 等无法本地打开浏览器的环境                              |

### 示例

```bash
# 自动选择
chord auth

# 显式指定 provider 名
chord auth codex

# Headless / SSH 环境
chord auth codex --device-code
```

### `chord auth refresh <provider>`

刷新某个 `preset: codex` provider 下所有带 refresh token 的 OAuth 凭据。命令会逐条输出 refreshed、failed 或 skipped；API key 和没有 refresh token 的 OAuth 条目会被跳过。任一刷新失败时，命令会继续处理剩余凭据，并在结束后返回错误。

刷新成功后会更新 `auth.yaml`，并同步 `~/.config/chord/auth.state.json` 中匹配的运行时条目，同时保留 quota/reset 提示。

```bash
chord auth refresh codex
```

### `chord auth state list`

列出 `~/.config/chord/auth.state.json` 中已过期、已停用或已失效的 OAuth 运行时状态条目。该命令不会列出 `auth.yaml` 中已不存在对应 OAuth 凭据的孤儿 state；如需同时清理无效和孤儿 state，请使用 `chord auth state clean`。

```bash
chord auth state list
```

### `chord auth state clean`

清理 `~/.config/chord/auth.state.json` 中已失效的 OAuth 运行时状态条目、`auth.yaml` 中已不存在对应 OAuth 凭据的孤儿状态，并同步清理 `~/.config/chord/auth.yaml` 中匹配的过期 / 已停用 / 已失效 OAuth 凭据。

典型用途：

- 清理过期 / 已停用 / 已失效账号残留的共享缓存状态和匹配凭据；
- 在轮换或下线账号后让 `auth.state.json` 与 `auth.yaml` 保持同步；
- 移除已被 Chord 标记为过期、已停用或已失效的不可用 OAuth 凭据。

```bash
chord auth state clean
```

## `chord takeover preflight | start | status | retry-save`

使用 `--session <id>`、`--transfer-id <id>` 指定会话和移交；`-d/--session-dir <workspace>` 指定项目目录，`--json` 输出一条不超过 64 KiB 的 JSON 状态。`preflight` 与 `start` 还要求 `--target-kind tui|gateway` 和 `--target-instance <id>`。`start` 可用 `--timeout <duration>` 限制观察时间。`status --blocker-offset <offset>` 读取后续阻塞项，页起点使用上一页的 `next_offset`。

`preflight` 检查目标配置和源端点，不开始移交，也不冻结源端。成功的 JSON 回执包含 canonical `workspace`、源 runtime 和 session epoch，以及目标身份。linked worktree 使用主仓库的 canonical workspace 身份；通过 `-d` 传入 worktree 目录，保留实际执行目录。

`--takeover` 不能与 `--resume`、`--continue`、`--fork-history` 或 `--worktree` 组合。等待超时后源端仍继续交接；保存失败沿用原移交 ID 重试。只支持同一操作系统用户、同一工作区内的 TUI 与网关受管 headless 双向交接，限 macOS、Linux。行为及恢复动作见[使用说明](./usage_CN.md)。

## `chord headless`

无 TUI 启动 Chord。stdin 接收 JSON 命令，stdout 输出 JSON envelope。完整协议见 [Headless](./headless_CN.md)。

### Flag

| Flag                         | 说明                                                            |
| ---------------------------- | --------------------------------------------------------------- |
| `-d`, `--session-dir <dir>`  | headless 会话目标项目目录（默认当前目录）                       |
| `-c`, `--continue`           | 恢复目标目录下最近一个会话                                      |
| `-r`, `--resume <id>`        | 恢复目标目录下指定 session id 的会话                            |
| `-w`, `--worktree [name]`    | 启动前创建或进入 chord 管理的 worktree                          |
| `--reset-branch`             | 仅与 `--worktree` 搭配：把遗留分支重置到当前 HEAD               |
| `--skip-project-config`      | 本次运行忽略当前目录的项目配置（`.chord/`），见[项目配置信任门禁](./configuration_CN.md#项目配置信任门禁) |
| `--trust-project-config`     | 本次运行直接应用当前目录的项目配置，不保存授权 |
| `--gateway-managed` | 为管理会话生命周期的网关开放接管入口 |
| `--gateway-instance <id>` | 受管绑定的实例身份，须与受管参数一起使用 |
| `--gateway-transfer-id <id>` | 配合 `--resume` 校验移交并等待网关确认 |
| `--gateway-checkpoint-id <id>` | 预期的检查点 ID，须与 `--gateway-transfer-id` 一并指定 |

### 示例

```bash
chord headless
chord headless -d /path/to/repo --continue
chord headless -d /path/to/repo --worktree feat-auth
```

## `chord acp`

通过 stdio 提供 Agent Client Protocol，让 Zed 这类 ACP 客户端把 Chord 当成自己的 agent 调用。stdout 只跑 JSON-RPC，Chord 的日志和误写到 stdio 的内容都进[日志目录](./paths_CN.md)，每个进程一个文件（前端是 `chord-acp-mux-<pid>.log`，每个会话是 `chord-acp-<会话 id>.log`）。

工作目录由客户端在 `session/new` 里给出，模型、权限、MCP server 与会话存储都来自 Chord 自己的配置。一个进程服务客户端开出的所有会话，每个会话一个子进程。

### Flag

| Flag             | 说明                                        |
| ---------------- | ------------------------------------------- |
| `--max-sessions` | 同时服务的 ACP 会话数上限（默认 `8`）       |

### 示例

```bash
# 由 ACP 客户端拉起；手工运行需要自己在 stdin 上发 JSON-RPC
chord acp
```

客户端配置、客户端能看到什么、以及当前限制见 [ACP Agent 模式](./acp_CN.md)。

## `chord config advise`

查看当前生效模型目录中已核验 `config_profile` 与用户显式配置之间的差异。它只提供确定性的配置建议，不会自动切换模型，也不声称某个设置适合所有任务。目录自动填充的默认值不会触发建议，只有用户明确写入且与 profile 不同的值才会出现。

不带参数时列出模型、YAML 路径、当前值、推荐值和目录来源；脚本可加 `--json`。指定 `<provider>/<model> <field>` 后，可以接受单条建议：

```bash
# 查看当前建议
chord config advise

# 输出机器可读结果
chord config advise --json

# 删除安全的直接覆盖，后续跟随目录值
chord config advise openai/gpt-6.2-sol reasoning.summary \
  --accept follow-catalog

# 把推荐标量固定写入 config.yaml
chord config advise openai/gpt-6.2-sol reasoning.summary --accept pin

# 保留当前值，只抑制这一次目录/数值组合
chord config advise openai/gpt-6.2-sol reasoning.summary --keep-current

# 接受全部生效建议
chord config advise --accept pin

# 保留全部当前值
chord config advise --keep-current
```

`follow-catalog` 只适用于直接声明的叶子：仅当删除该叶子不会改变同一配置块中的其他显式叶子时才会提供。值通过 YAML 别名或合并键继承时，改用 `--accept pin` 写入显式覆盖，按以下顺序尝试三级写入位置：声明处的标量（仅当对其他绑定安全时）、模型自身映射下的覆盖（该模型的所有绑定都会继承）、展开所选 provider 的 `models` 条目（只有当前绑定改变）。每一级都会解析并校验候选配置：必须消解所选建议，且不得新增建议或改变无关建议；找不到安全写入位置时，命令改为给出需要手工执行的修改。不带模型与字段时，这些参数作用于全部生效建议：`--accept pin` 全部接受，`--accept follow-catalog` 仅在全部都是可移除的直接叶子时可用，`--keep-current` 一次保留全部。批量执行会逐条应用并校验；第一条无法处理的建议会中止命令并报错，已完成的修改保留，重新执行会继续处理剩余部分。同一处声明（同一层、同一文件与行）被多个绑定继承时，列表只显示一条并列出这些绑定；编辑该声明会影响全部绑定，对其中任意一条执行 `--keep-current` 会同时认可全部。`--json` 仍按绑定逐条输出。命令会锁定目标配置、重新加载建议、解析候选配置；只有候选解析成功才替换文件。写盘会重新编码整份文档，因此条目之间的空行不会保留（注释与键顺序不变）。`--keep-current` 按 provider、模型、字段、目录 ID/版本、当前值和推荐值生成指纹；其中任一事实变化后，建议会重新出现。

## `chord config add`

向 `config.yaml` 写入显式模型参数并追加到模型池，以模型目录为已验证事实来源。命令会写入 `catalog: false`，保存后的模型不再依赖运行时目录补齐。命令默认离线；写入之前会对候选配置执行完整解析，只有解析无错误时才会替换文件。

模型的解析方式：

- **请求模型名已绑定 `provider` 的 `preset`**（例如 `preset: openai` 下的 `gpt-6.2-sol`）：保存解析后的模型参数，包括上下文、模态、推理档位与字段发送规则，并写入池引用。
- **自定义端点**：传 `--catalog <id>`，用自己的请求模型名复制目录配方。限额、模态和上下文压缩建议可以复制；协议相同时，还会复制模型行为、`compat`、推理变体和字段发送规则。地址、凭据和请求体压缩保持用户自己的设置。请求体压缩默认跟随 `provider` 的 `preset`：`preset: codex` 发送 `zstd`，其他 `preset` 按原文发送；用 `provider` 的 `compress: gzip` / `compress: zstd` / `compress: off` 覆盖这个选择。
- **未命中**：列出最接近的已验证模型及其目录 ID。交互终端中可按数字键立即选择目录模型，无需回车；按 `m` 可输入完整目录 ID，按 Esc 或 `0` 取消；模型的请求名称保持不变。非交互模式还会列出刷新得到的候选条目（标注 provider 作用域与来源），然后返回错误，不会自动采纳。

不带参数运行时先进入目录浏览：列出托管 preset 以及这些 preset 下已配置的 provider，选定后再列出该 preset 已验证服务的 wire 模型，随后继续常规引导。非交互终端下必须显式传入 `<provider>/<model>`。

在交互终端中运行时，命令会引导你选择目录模型、填写尚未配置的 provider 地址和密钥环境变量。选择后可从已有模型池中选择或创建新池，并配置推理档位和请求体压缩，最后展示解析后的限额与待写入设置，确认后才保存。编号菜单和 `y/n` 确认均直接响应按键；回车可接受显示的默认值。菜单中按 Esc、`q` 或 `0`，文本输入中输入 `q` / `cancel`，或拒绝保存，都可取消。地址、环境变量名和新池名称等文本输入需要回车；输入结束也会取消，配置和凭据文件保持原样。已有 provider 的地址和凭据会沿用；接受压缩默认值会保留已有设置，改变压缩选项会影响该 provider 下的全部模型。

预览期间，若其他命令改变了所选 provider 的接入地址或协议，保存会停止，需要重新运行命令确认当前配置。配置与凭据分别保存；若配置已保存而凭据写入失败，错误提示会说明已保存的文件，以及需要在 `auth.yaml` 中补充的环境变量引用。

脚本使用 `--no-interactive` 跳过引导与确认。stdin 或 stdout 被重定向时同样不会询问；此时必须显式传入 `<provider>/<model>`，否则命令报错。

既有池条目保持原顺序，新引用只追加。未涉及的 YAML 锚点和别名会保留。编辑共享值时，命令会生成独立配置，保持其他引用的有效值不变；`<<` 合并同样支持。

已有显式模型参数会保留，包括 `cost` 和用 `null` 清空的配置块。重复添加或刷新目录都不会覆盖已保存的值；调整参数需编辑 `config.yaml`。未知参数和端点价格需自行补齐。

思考与推理档位保存在 `variants` 中，不会自动设置基础 `reasoning.effort`、`thinking.effort` 或 `thinking.level`。命令优先使用端点已验证的变体列表；没有该列表时，只在协议一致的情况下转换模型文档列出的档位。已有显式选择会保留。通过 `--variant high` 或以 `@high` 结尾的模型引用选择档位；未选择时使用端点默认值。

### Flags

| Flag                | 描述                                                                 |
| ------------------- | -------------------------------------------------------------------- |
| `--url <u>`         | provider 尚不存在时的 API URL（路径必须以已知协议后缀结尾）           |
| `--catalog <id>`    | 要借用事实的目录模型 ID（自定义端点）                                |
| `--pool <name>`     | 追加引用的模型池（默认 `default`）                                   |
| `--api-key-env <v>` | provider 尚无凭据时，向 `auth.yaml` 写入 `$VAR` 凭据                 |
| `--variant <name>` | 池引用使用模型已定义的推理档位（写入 `@variant`）                     |
| `--compress <mode>` | provider 请求体压缩：`off`、`gzip` 或 `zstd`；省略则保留已有设置。未设置 `compress` 时按 preset 默认（`preset: codex` 用 `zstd`）       |
| `--no-interactive` | 关闭引导和保存确认，供脚本调用                                       |
| `--keep-current`    | 确认本模型的新鲜度提示，不做任何更改                                 |
| `--refresh-catalog` | 先从上游仓库拉取最新 tag 的目录快照（联网）；失败时以当前生效的目录继续 |

### 示例

```bash
# 浏览已验证的 provider 与模型，然后继续常规引导
chord config add

# 保存官方模型的显式参数和池引用
chord config add openai/gpt-6.2-sol

# 引导添加网关模型：选择目录条目，再填写接入信息
chord config add mygw/gpt-6.2-sol

# 脚本中通过完整参数添加网关模型
# 在自己的网关上以自定义 wire 名使用目录模型
chord config add mygw/claude-gw --url https://gateway.example.com/v1/messages \
  --catalog anthropic/claude-opus-5-5 --no-interactive

# 同一步骤为新 provider 写入凭据
chord config add mygw2/m1 --url https://gateway.example.com/v1/chat/completions \
  --catalog openai/gpt-6.2-sol --api-key-env MYGW_API_KEY

# 决定保留当前借用后，静默对应的新鲜度提示
chord config add mygw2/gpt-6.2-sol-gw --keep-current
```

## `chord config refresh-catalog`

从上游模型目录仓库（[chord-models](https://github.com/keakon/chord-models)）拉取最新版本 tag 到本地缓存。刷新快照按目录版本整体取代内置目录——绝不按条目合并——并在下一次 chord 命令启动时生效。刷新是显式联网操作：绝不在后台运行，任何失败都会保留原缓存和内置目录。`--repo <url>` 可换镜像源。用 `chord doctor config` 查看当前生效的快照。

刷新后的数据用于后续 `config add` 操作，以及仍在运行时引用目录的模型。保存为 `catalog: false` 的模型保留原有显式参数。

## `chord doctor config`

检查全局与项目 `config.yaml` 里的未知字段、类型不对的值、YAML 语法错误，以及不合理的配置值（比如非法的 `retry_backoff`、负数 diagnostics 阈值）。命令会一次性列出所有问题，而不是遇到第一个就停。

命令还会加载运行时将要使用的有效配置（项目层叠加在全局层之上），报告无法解析的模型池引用——引用了不存在的 provider 或 model，或使用了模型未定义的 `@variant`。解析类问题归属到各自的文件；这类有效配置问题以 `problem:` 行输出（`--json` 里是 `errors` 字段）。报告还会给出当前生效的目录快照（`--json` 里是 `catalog` 字段）：版本、上游仓库与 tag、来自内嵌快照还是刷新缓存，以及缓存存在但未生效的原因。报告中还会列出 advisory：加载完全按原文生效、但实际行为可能不符合预期的设置，其中包括很可能已被更新的已验证模型取代的目录引用，以及显式模型设置与已核验 profile 不一致的配置，每条都附有接受建议或保留现状的命令。advisory 不会改变退出状态。

Chord 的配置加载器遇到这些问题只会写日志并照常启动，把出错的值当作未配置处理。这个命令把它们显式列出来，方便你在不翻日志的情况下校验配置文件。

### Flag

| Flag      | 说明                          |
| --------- | ----------------------------- |
| `--json`  | 输出机器可读的 JSON 报告      |
| `--model <provider/model>` | 要解释的基础模型，须同时指定 `--field` |
| `--field <field>` | 一个受支持的字段，须同时指定 `--model` |

全局配置始终会检查；当前工作目录下的项目配置（`.chord/config.yaml`）存在时也会检查。只要有问题，命令就以状态码 2 退出，方便脚本和 CI 使用。

报告还会列出警告：配置能按原样加载，但效果多半不符合预期，比如 Chat Completions 网关上的模型开了 thinking，却没配 `compat.chat_completions.native_thinking` 选择器。继承的 `TMPDIR`、`TMP`、`TEMP` 或 `GOTMPDIR` 若指向测试用的内存盘，也会以同样方式告警；托管测试 runner 自身除外。警告以 `warning:` 行输出（`--json` 里是 `warnings` 字段），不影响退出码。

### 示例

```bash
# 校验全局 + 项目配置
chord doctor config

# 脚本用的机器可读报告
chord doctor config --json
```

### 查明模型配置为什么没有生效

同时指定模型和字段，即可查看磁盘配置当前解析出的值：

```bash
chord doctor config --model sample/model-1 --field reasoning.effort
chord doctor config --model sample/model-1 --field limit.input --json
```

支持的字段固定为 `reasoning.effort`、`thinking.type`、`limit.context`、`limit.input`、`limit.output`，名称必须精确匹配。`--model` 与 `--field` 必须同时显式传入且非空。模型使用基础 `provider/model` 引用，不支持 `@variant`、通配符或一次查询多个字段。

结果会显示解析值、全局与项目配置的声明和覆盖关系、实际采用的目录值或 context 推导来源、相关诊断以及建议修改的位置。显式空字符串、`0`、未设置、整块清空和来源未知会分别标明。值来自共享 YAML alias/merge 时，建议在目标模型下添加显式覆盖，避免影响共享同一 anchor 的其他模型；父级为 `null` 时，低层声明已被遮蔽，修改建议会指向该父级，提示先改为映射。部分 `null` 声明的来源只能部分追踪，显示的值仍以实际解析结果为准。

这是只读的磁盘视图，不包含 CLI、角色、会话覆盖、运行中的模型池选择或最终 API 请求，也不会调用 provider 或刷新目录。`limit.input<=0` 表示没有独立输入上限，运行时会结合上下文窗口和计划输出预算计算；`limit.output` 是模型的静态输出上限，不等于请求中的 `max_tokens`。

查询仍会检查完整配置：即使目标字段可以解释，其他配置有问题时仍退出 2；仅来源证据不完整、字段未设置或被清空不会导致失败。`--json` 在原报告上增加 `query`，包含查询状态、`view: "disk"`、实际解析路径、`project_exists`，以及 `result` 或结构化 `error`。通过 flag 解析后，参数错误、模型不存在和加载失败也会输出 JSON 报告。

## `chord doctor models`

对已配置的模型调用链执行轻量诊断，使用与正常 LLM 请求相同的 provider transport 路径。命令会加载 `config.yaml` / `auth.yaml`，把每个目标解析成 canonical `provider/model[@variant]`，应用 model 默认 tuning 和 variant tuning，并报告成功/失败、延迟、文本 chunk 数、可用时的 token usage，以及 Responses provider 的最终 transport（`http` 或 `websocket`）。它使用的配置视图与正常运行时一致：会先加载全局配置，再叠加项目级配置。

用 `response model`（`--json` 中为 `reported_model`）对照配置的模型名。该字段取自本次结果所用响应中最后一个非空的模型标识或版本；没有可用值时省略。网关可能原样返回请求中的模型名，因此这个值不能独立验证实际运行的模型。

默认情况下，Chord 会为每个 provider 测试一个代表模型。代表模型选择是稳定的：优先取所有 `model_pools` 中最先引用该 provider 的模型；若没有任何池引用该 provider，则取该 provider 下按名称排序的第一个 model。每个诊断目标默认只发起 1 次请求；只有在明确想重试瞬时故障时才使用 `--retry`。如果某个 provider 配置了多个 credential，诊断会刻意只使用第一个 credential，避免后续 key 掩盖该 credential 的失败。

### Flag

| Flag                   | 说明                                                                                                  |
| ---------------------- | ----------------------------------------------------------------------------------------------------- |
| `--provider <name>`    | 只测试指定 provider 的代表模型；也可为裸 `--model` 值提供 provider                                    |
| `--model <ref>`        | 测试单个模型。使用 `provider/model[@variant]`；只有同时传 `--provider` 时才允许 `model[@variant]`      |
| `--pool <name>`        | 按顺序独立测试指定 `model_pools` 中的每个模型 ref                                                     |
| `--all-models`         | 测试 `--provider` 下配置的全部模型（必须与 `--provider` 一起使用）                                    |
| `--all-pools`          | 测试所有已配置 model pool                                                                             |
| `--timeout <duration>` | 可选的单个目标探测时限，包含重试和等待，例如 `5m`。模型自身更短的超时仍然生效。 |
| `--retry <count>`      | 每个目标最多请求次数（默认 `1`；400/401/403 等客户端/鉴权错误不会重试）                               |
| `--fail-fast`          | 第一次请求失败或配置错误后停止                                                                        |
| `--json`               | 输出机器可读 JSON 报告                                                                                |

`--model`、`--pool` 与 `--all-pools` 互斥。Pool 检查不会走 fallback：每个池条目都会单独请求，避免后续模型成功掩盖某个不可用的 fallback 目标。

省略 `--timeout` 时，每次探测沿用目标的 [provider 和模型超时配置](./configuration_CN.md#provider-超时)。未设置 `stream_total_timeout` 时，持续输出的流没有总时限。CI 或批量巡检如需限制每个目标的等待时间，可显式传 `--timeout`。

### 示例

```bash
# 用代表模型冒烟测试所有已配置 provider
chord doctor models

# 测试某个 provider 的代表模型
chord doctor models --provider openai

# 测试精确模型或 variant
chord doctor models --model openai/gpt-5.5
chord doctor models --model openai/gpt-5.5@high
chord doctor models --provider openai --model gpt-5.5@high

# 审计单个模型池或全部模型池
chord doctor models --pool thinking
chord doctor models --all-pools --json

# 测试某 provider 下配置的全部模型
chord doctor models --provider openai --all-models --fail-fast
```

## `chord doctor skills`

解释配好的 skill 为什么到不了模型，以及真到了模型会收到什么。它复用运行时的发现顺序和解析器，只是把无效文件和被遮蔽的同名文件也各留一行，而不是静默跳过。它还会按运行时 glob 的真实遍历面审计目录：目录不可读或符号链接悬空时，会作为扫描问题（`scan_issues`）列出，而不是让它们看起来像空目录。每行有四个独立维度：`integrity`（运行时会不会保留该文件）、`load`（正文能不能读出来）、`visibility`（所选角色的 ruleset 是否隐藏它）、`resources`（已声明 `resources` 条目的健康状况），同名被更高优先目录占位时另有 `shadowed` 标记。能加载、能读出，不代表模型会选用它。

报告还会说明本次运行所用的配置：内容根、checkout 根、工作目录、所选角色及其配置来源，以及按运行时优先级排列的技能目录。`--agent` 选择用哪个角色的权限基线，默认是 `builder`。角色不存在时直接以退出码 `2` 失败，而不是给出一份回答了别的问题的报告。

基线就是所选角色自身的权限规则：不含会话权限覆盖、不含 YOLO，对 worker 也不含父 agent 的规则，所以 worker 的行描述的是角色自身基线，而不是 worker 运行时的实际权限。跑在外部 backend 上的角色根本不用 Chord 本地技能目录，它们的行报告 `not_applicable`，不给可见性结论。

每行还报告模型实际会收到什么：

- `invocation`：基线下按名加载该 skill 的 `allow` / `ask` / `deny`。可见不等于不用确认。
- `startup`：`Available Skills` 块里是保留了描述（`listed`）、缩短描述（`listed_truncated`）、只有名字（`name_only`）还是没有（`not_listed`），并给出原因。
- `model_invocation`：模型能否自行加载（`allowed`），还是只能由显式 `/skill` 加载（`manual_only`）。
- `paths`：`none`、`conditional`（等待路径匹配）或 `invalid`（附模式错误）。模式非法不会取消按名加载资格。
- `description`：原始描述与启动列表实际写入内容的大小，分别按字节和 Unicode 码点计数。渲染大小包含 JSON 引号和转义；未输出描述时为零，基线不可用或不适用时为 `null`。`truncated` 表示列表是否写入了缩短的描述，无法判断时为 `null`。
- `sizes`：分别统计 `SKILL.md` 源文件（含 frontmatter）、解析正文（去掉 frontmatter、CRLF 归一）和空参数下的渲染结果。渲染结果由展开后的正文和包裹组成；`envelope_bytes` 包含资源警告、补上的换行和闭合标签，`warning_bytes` 是其中的警告大小。渲染大小在截断前计量；`over_inline_budget` 标记结果超过模型工具结果 50 KiB 的内联预算。
- `sidecar`：提供有效 metadata 的 sidecar 文件（如果有）。

报告还会给出启动目录块总量、体积最大的技能，以及最多五条有证据的待检查项。`startup.description_budget_bytes` 是描述列表的 8 KiB 预算，包含标题和省略提示；附加名称列表不占这份预算，因此 `startup.total_bytes` 可以超过它。这些阈值只用于排序：文件很大或被截断都不会改变退出码。

退出码沿用 `doctor` 家族：有 skill 的 integrity 或 load 失败时返回 `1`，检查本身跑不起来时返回 `2`。扫描出问题（目录不可读、悬空符号链接、扫描路径不是目录）同样返回 `2`，并作为 `scan_issues` 列在报告里，而不是中断报告。`--agent` 指定的角色不存在时同样返回 `2`。被拒绝、被遮蔽、资源问题、一共没配 skill 都不影响退出码。

### Flag

| 参数              | 说明                                               |
| ----------------- | -------------------------------------------------- |
| `--json`          | 输出机器可读的 JSON 报告                           |
| `--strict`        | ruleset 不可用或某项检查没跑成时也返回 `1`         |
| `--agent <name>`  | 报告采用哪个角色的权限基线（默认 `builder`）        |

### 示例

```bash
# 诊断 skill 的发现、加载与可见性
chord doctor skills

# 机器可读报告，或对未检查到的行也判失败
chord doctor skills --json
chord doctor skills --strict

# 诊断另一个已配置角色的基线
chord doctor skills --agent reviewer
```

## `chord doctor agents`

检查 agent 定义能否加载、外部后端命令能否解析。带 `backend` 块的定义跑在外部 coding-agent CLI 上，命令缺失会让该角色的每次委派都失败；报告列出每个定义的 mode 与 backend，并显示解析到的命令路径。launch 参数和环境变量校验在定义加载时就会强制执行，这类错误会以加载失败的形式出现在报告里。

退出码沿用 `doctor` 家族：外部后端命令不在 `PATH` 时返回 `1`，定义加载失败或检查本身跑不起来时返回 `2`。不带 backend 的定义不影响退出码。

### Flag

| 参数     | 说明                     |
| -------- | ------------------------ |
| `--json` | 输出机器可读的 JSON 报告 |

### 示例

```bash
# 列出 agent 定义并验证外部后端命令
chord doctor agents

# 机器可读报告
chord doctor agents --json
```

## `chord cleanup`

检查或清理路径定位器管理的 state、cache、logs 目录。

### `chord cleanup status`

打印 state、cache、logs 三类目录的体积，以及会话数和项目数。只读。

```bash
chord cleanup status
```

输出示例：

```text
state_dir: /Users/me/.local/state/chord (29.6 GB)
cache_dir: /Users/me/.cache/chord (847 B)
logs_dir: /Users/me/.local/state/chord/logs (263.5 MB)
sessions: 42 across 7 projects
```

### `chord cleanup sessions | dumps | cache | logs | project`

清理指定类别的数据。**默认是 dry-run**：加 `--yes` 才真正删除。

| Flag                          | 说明                                                                                  |
| ----------------------------- | ------------------------------------------------------------------------------------- |
| `--older-than <duration>`     | 仅清理早于该时长的条目（Go duration 语法，如 `720h` 表示 30 天）                    |
| `--yes`                       | 真正删除；不加此 flag 时仅预览将被删除的内容                                        |

| 类别        | 清理内容                                                                                                                   |
| ----------- | -------------------------------------------------------------------------------------------------------------------------- |
| `sessions`  | `<state-dir>/sessions/<project-key>/` 下早于截止时间的会话目录，以及残留的删除 tombstone。会话年龄与会话列表、`--continue` 使用同一个最近活动口径；项目目录一律保留 |
| `dumps`     | 各会话 `dumps/llm/` 下超龄、已写完的 `.json` LLM 转储文件；保留临时文件和空目录，跳过被其他进程打开的会话 |
| `cache`     | `<cache-dir>/runtime/` 下的可重建缓存                                                                                     |
| `logs`      | `<state-dir>/logs/` 下的轮转日志                                                                                          |
| `project`   | 孤立的项目元数据（项目目录已不存在的注册项）                                                                               |

### 示例

```bash
# 预览将被清理的内容
chord cleanup sessions --older-than 720h

# 真正清理 30 天前的会话
chord cleanup sessions --older-than 720h --yes

# 清空可重建缓存（下次启动会自动重建）
chord cleanup cache --yes
```

输出示例：

```text
would remove /Users/me/.local/state/chord/sessions/project-a/202605120001 (263.5 MB)
would remove 1 sessions, total 263.5 MB
dry-run: pass --yes to delete
```

最后一行汇总本次将要删除的条目与总大小。加 `--yes` 后同样输出这些行，只是 `would remove` 变为 `removed`，末尾不再有 `dry-run` 提示。

```text
removed /Users/me/.local/state/chord/sessions/project-a/202605120001 (263.5 MB)
removed 1 sessions, total 263.5 MB
```

## `chord worktree`

管理 chord 管理的 git worktree。可使用 `chord worktree <name>`（或 `chord --worktree <name>`）创建或进入一个 worktree 并在其中启动会话；本命令的子命令用于 `list`、`remove`、`finish` 等管理操作。

这组命令要求 `PATH` 里有 `git`。找不到 git 时，`chord worktree <name>`、`--worktree` 以及 `list`、`remove`、`finish` 都会拒绝执行，并直接说明缺的是 git 二进制，而不是报成仓库错误。

Worktree 默认落地在 `<state-dir>/worktrees/<repo-id>/<slug>`（仓库之外）；也可以用 `worktree.root` 改位置，相对路径以主仓库根为基准，例如 `root: .chord/worktrees` 会落在 `<repo>/.chord/worktrees/<slug>`。这个目录在仓库内时，Chord 会在其中保存一个内容为 `*` 的 `.gitignore`，让这些 checkout 不出现在主工作区的未跟踪文件里。该文件只负责 `git status` 整洁，删掉它不会削弱任何保护。其他工具不知道这层跳过：仓库内的 checkout 是磁盘上的第二份树，索引或扫描类工具也可能扫到它（见 [Worktree 用法](./usage_CN.md#worktree)）。

同一仓库的所有 checkout 共享会话：历史存在仓库自己的 store 里，因此 worktree 里开的会话在主工作区能看到、能继续，反之亦然；runtime cache 仍按 checkout 分开，exports 跟着会话走。会话会记录自己当时所在的 checkout，继续该会话时会先切回去（见下文[恢复会话](#恢复会话)）。删除 worktree 不会删这份历史。

worktree 只包含被 git 追踪的文件。被 gitignore 的内容——本地 `AGENTS.md`、`.chord/config.yaml`、agents、skills、plans——不会复制过去；在 worktree 里运行的会话会从主工作区读取它们，所以项目指令、技能、子代理与记忆的表现和主工作区一致。checkout 自带 `AGENTS.md` 或项目技能时以它为准。想让新 worktree 拿到哪些被忽略的文件，就在仓库根放一个 `.worktreeinclude`（gitignore 语法；文件不存在或没有任何 pattern 时默认 `.env*`）。这些文件在创建时复制过去，已被跟踪的文件绝不会被覆盖。复制只在创建那一刻发生，之后主工作区再改也不会同步；而默认复制 `.env*` 意味着本地凭据可能落进每个 checkout。

权限规则、hook、agent 配置与 worktree 创建配置在会话启动时从主工作区解析；恢复到记录在别的 checkout 的会话不会重新解析它们。规则对每个 checkout 的效力见 [Worktree 用法](./usage_CN.md#worktree)。

### `chord worktree list`

列出当前仓库下 chord 管理的所有 worktree。

### `chord worktree remove <name>`

删除 worktree 目录、它的 runtime cache 与归属元数据。**保留分支与仓库的会话历史**。删除前会检查是否还有 Chord 会话、子代理或后台 job 占着这个 checkout；Chord 看不到其他工具，所以不要删除正在使用中的 worktree。

| Flag                | 说明                                                                                            |
| ------------------- | ----------------------------------------------------------------------------------------------- |
| `--force`           | worktree 有未提交修改也强删；强删分支                                                           |
| `--delete-branch`   | 同时删除 worktree 分支。不加 `--force` 时仅在分支已合并的前提下删除                       |

### `chord worktree finish <name>`

先把目标分支合并进真实 worktree 分支，再将完成后的 worktree 状态以单个 squash commit 合回该目标分支，随后 fast-forward 该目标分支，并删除 worktree 与分支。

| Flag                     | 说明                                                                                                                               |
| ------------------------ | ---------------------------------------------------------------------------------------------------------------------------------- |
| `--onto <分支>`          | 要先合入 worktree、再 squash 回去的目标分支（默认主 worktree 当前分支）                                                           |
| `--check`                | 在临时 worktree 中预检「目标分支能否干净合入 worktree」；真正执行 finish 时若出现冲突，真实 worktree 可能停留在 merge 状态，等待你解决                                             |
| `-m, --message <message>` | 覆盖自动生成的 squash commit message，手动指定最终 finish commit 的说明                                                           |

如果把目标分支合并进 worktree 时会冲突，`finish` 会打印冲突详情，保持目标分支不变，并把真实 worktree 保留在这次 merge 中，供你解决后重跑。

如果 worktree 内已经有进行中的 rebase 或 merge，`finish` 会直接退出，避免叠加新的合并流程。

只想提前判断会不会冲突、又不想改动真实 worktree / 分支 / 目标分支时，用 `--check`。真正执行 `finish` 则不是无副作用操作：如果目标分支合入 worktree 时发生冲突，Chord 会把真实 worktree 保留在该 merge 状态，等你解决后再重跑 `finish`。

真跑 `finish` 还会移动目标分支：它会在主 checkout 里把目标分支快进到 squash 结果。主 checkout 正检出该分支时，它的工作树会被更新；主 checkout 在别的分支上时，`finish` 会临时切到目标分支、快进后再切回来。`finish` 执行期间不要在主 checkout 里跑会话或工具。

想手动控制最终 squash commit 的说明时，用 `-m/--message` 覆盖自动生成的 message。

真正执行 `finish` 且需要生成 squash commit 时，还要求本地 git commit identity 可用（`user.name` / `user.email`，或 `GIT_AUTHOR_*` / `GIT_COMMITTER_*`）。`--check` 只做到 merge 预检，因此不依赖 commit identity。

### 示例

```bash
chord worktree list
chord worktree remove feat-old --delete-branch
chord worktree finish feat-auth --onto main
chord worktree finish feat-auth --onto main -m "feat(auth): finalize auth flow"
```

## `chord resume <session-id>`

按 session id 恢复会话。与 `chord --resume` 不同，此命令能自动定位该 session 所属的 chord 管理 worktree 并切换过去，即便当前 cwd 不在那个 worktree 内也可以。何时用哪个入口见上文[恢复会话](#恢复会话)。它接受与默认命令相同的单次项目信任覆盖参数 `--skip-project-config` 和 `--trust-project-config`。

```bash
chord resume 20260428064910975
```

### 在某次压缩边界上 fork 会话

带 `--fork-history` 时，不再恢复原会话，而是把该会话在某次压缩边界上的历史复制成一个**全新会话**再恢复它。原会话不会被改动，也不需要先关闭：fork 只读该会话的归档文件、另写一个新的会话目录，所以源会话即使正被另一个 Chord 进程占用也可以 fork（普通 resume 在这种情况下会报错）。

```bash
chord resume 20260428064910975 --fork-history      # fork 最近一次已应用的边界
chord resume 20260428064910975 --fork-history=2    # fork 第 2 次已应用的边界
```

- 压缩边界就是会话中途应用过的 `[Context Summary]` checkpoint：每次压缩都会把压缩前的完整会话备份为 `main.pre-compress-N.jsonl`，并配套写入 `history-N.status.json`，只有应用全部完成才标记为 applied。fork 到已应用的边界 N 会还原那一代会话的真实状态：fork 的 `main.jsonl` 逐条取自 `main.pre-compress-N.jsonl`，正文记录原样复制，包括它开头的 checkpoint 摘要卡，那是当时真实看到的状态的一部分（fork 第 2 次边界时，第 1 次的摘要卡就在顶部）。更早的 `history-1..N-1.md` 压缩归档会一并复制过来，checkpoint 里的历史地图因此仍然有效：模型可以按需读取归档，查边界之前被压缩掉的内容。边界自身的 `history-N.md` 不会复制：被 fork 的 `pre-compress-N` 正文仍原样带着那些消息，复制它只会让内容重复。更早的内容通过归档查看，而不是拼回会话正文。
- 消息正文（用户输入、助手回复、工具调用与结果、diff）原样保留：内容里的会话号、路径、命令是当时的历史事实，不做改写。图片/PDF 附件会复制进新会话并改写引用路径。转录引用的会话产物（`artifacts/`、`images/`）若源会话当前内容仍匹配记录的 SHA-256 与大小，也会复制进新会话；已被覆盖或缺失的版本不复制，按原引用读取时会不可用。
- fork 出的新会话从零开始：usage/token 统计与运行状态不复制。`session-meta.json` 记录 `forked_from`，并沿用源会话的 worktree 归属与手动启用的 MCP server。
- 新会话 id 会打印出来，随后自动恢复进入 TUI。会话至少要有一次已应用的压缩；请求超出可用范围的边界会报错，并列出合法的 `history-N` 取值。

**不复制的内容：** fork 只带主会话正文、压缩归档、Responses 回放 sidecar（`responses-content.blob`），以及当前内容仍匹配记录摘要的引用产物，其余一律不复制。子代理的独立会话记录、委托任务（task）状态、mailbox、后台任务，以及源会话 `subagents/`、`artifacts/`、`snapshot.json` 下未被转录引用或已被覆盖的运行期状态：这些状态属于正在运行的源会话，无法在历史时间点如实重建，usage 统计同样绑定源会话。影响：浏览历史不受影响；但如果在 fork 里继续干活，fork 之前的委托任务只保留为可见的消息卡片，无法再查询或恢复执行，依赖那些子代理/任务的线也接不下去。fork 内部新发起的子代理与任务一切正常。

## `chord import <source> [file]`

将外部 agent 会话导入为 Chord 可恢复的会话。当前支持的 source：`opencode`、`codex`、`claude`。

Claude Code 导入会尽力重建**非 sidechain 的主会话**，而不是盲目导入最新的原始叶子节点。compact 边界会用于重建，但不会渲染为可见 transcript 消息。sidechain/sub-agent 条目默认会从主导入 session 中排除；检测到时，CLI 输出会报告跳过数量，`import-report.json` 会记录 Claude 专属诊断信息，并在存在 sidechain agent ID 时一并记录。

OpenCode 导入会把源会话已应用的压缩映射过去，而不是原样重放：配对摘要成为 Chord 的上下文摘要 checkpoint，站在压缩保留的**最旧一条消息**之前；这些近期消息作为历史留在其后；源侧早已折叠掉的早期消息则由该 checkpoint 替换——即源模型当时看到的形态。只有最新一次可用的压缩会塑造导入结果，因为每次压缩都会把它之前的压缩一并归并。导出文件没有记录压缩保留了哪些消息时，改为保留完整历史，并在导入报告中说明该回退，此时 checkpoint 站在压缩标记所在的位置。压缩已完成却没有摘要文本时同样跳过，除非被替换的早期消息里还留有可作锚点的原始请求——此时 checkpoint 只携带该请求，导入报告会说明摘要文本缺失。CLI 输出与 `import-report.json` 会记录映射了多少个 checkpoint、替换了多少条消息、跳过了多少个标记。

Codex 导入的 `--id` 按会话记录（rollout）文件名里的线程 ID 匹配，选择文件名时间戳最新的一份；同秒平局按记录 ID 排序。这遵循 Codex 的文件名回退规则。Chord 不读取 Codex 会话数据库，因此选中的文件可能与 `codex resume` 打开的不同。记录页引用 `history_base` 时，被引用的基页也会按序拼接到选中页之前，并按源侧声明的继承边界截断。引用链无法完整读取时导入失败，包括基页缺失或为 `.jsonl.zst` 压缩格式的情况；压缩记录暂不支持导入。`import-report.json` 会记录拼接页数与来自基页的记录数。

可识别的导入工具会在参数能标准化时转换成最接近的当前 Chord 工具卡（结构化的工具调用与对应结果），包括把文件修改显示为 `edit`、`apply_patch`、`write` 或 `delete`。没有可用映射的记录不会改写成其他形式：它保留源工具的名字和参数，作为真实的工具调用与结果成对出现在轨迹里，因为这是源会话里确实发生过的动作。只有残缺到无法命名或配对的记录（缺少名称或 call id、参数无法编码）才会降级为可读文本，而不是原始 JSON。转换后的导入工具不会恢复 Chord FileTracker snapshot；如果编辑导入会话涉及的文件前需要最新文件上下文或 stale-change 风险提示，请重新 `read`。

同一来源会话可以多次导入，例如分别用不同模型继续执行。每次导入默认创建独立的 Chord 会话；要替换已有会话，使用 `--sid <id> --force`。

### Flag

| Flag                      | 说明                                                                                                                |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| `--project <path>`        | 写入哪个项目（默认当前目录）                                                                                        |
| `--sid <id>`              | 指定 Chord session id（默认自动生成）                                                                               |
| `--id <session-id>`       | 按 source 端 session id 查找（仅支持 `codex` 与 `claude`）                                                        |
| `--root <path>`           | 配合 `--id` 使用的根目录（codex 默认 `~/.codex/sessions`，claude 默认 `~/.claude/projects`）                        |
| `--reasoning <mode>`      | 推理导入策略：`off`、`visible`、`strict`（默认 `strict`）                                                           |
| `--dry-run`               | 仅解析与报告，不写入会话                                                                                            |
| `--json`                  | 输出机器可读 JSON 摘要                                                                                              |
| `--force`                 | 允许覆盖已存在的 `--sid`                                                                                            |

### 示例

```bash
# OpenCode export
opencode export <sessionID> > export.json
chord import opencode export.json
chord resume <sid>

# Codex 直接传文件
chord import codex ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl

# Codex 按 session id
chord import codex --id <session-id>

# Claude Code 直接传文件
chord import claude ~/.claude/projects/**/<sessionId>.jsonl

# Claude Code 按 session id
chord import claude --id <session-id>
```

完整的工具/推理策略、转换告警、provider 安全 wire view 见 [使用指南：导入外部会话](./usage_CN.md#导入外部会话)。

## 会话列表

运行 `chord sessions list --json --limit 10 -d /path/to/project` 可在不启动 Agent 的情况下列出最近会话。Chord 负责解析配置的会话目录及仓库共享关系，包括关联的 worktree；`--state-dir` 和 `--sessions-dir` 正常生效。JSON 包含 `schema_version: 1`、规范化的 `workspace`，以及带有 `id`、`last_active`（RFC 3339）和 `locked` 的 `sessions` 数组。结果按最近活动时间排序，时间相同时按 ID 降序排列。默认返回 10 项，范围为 1–1000。没有结果时返回空数组，查询失败则以非零状态退出；不输出消息正文或凭据。

## `chord sessions project [<session-id>]`

把已落盘会话投影成每 turn 一行的 JSONL 事实：turn 边界、工具结果（含 digest）、工具归因的文件变更、压缩边界。只读：不写会话目录，源会话正被别的进程占用也能跑。它不读取也不依赖 `responses-content.blob`，Responses 回放数据缺失或损坏不会影响投影结果。复盘会话、给完成报告取证、或把结构化事实喂给其他工具时用它，不用再裸 grep 原始 transcript。

turn 成因只给降级结论：你的消息开的 turn 报 `user_message`，其余报 `inferred`（压缩 checkpoint、后台结果这类合成开头）或 `unknown`（开头根本没有 user 消息）。用户 continue 和后台唤醒在落盘历史里长得一样，投影不会硬猜区分。

每行带 `turn_index`、`trigger`、限长的 `user_text` / `assistant_final_text`（超长截断并标 `truncated: true`，同时给指回源消息的 `ref`）、`tool_calls`（名称、终态、恢复状态、耗时、限长 args、结果 digest，以及 `session_id + message_index + tool_call_id` 形式的 `ref`）、`file_changes`（路径、操作、增删行数、`exact | partial | unknown` 归因），以及 `compaction_boundary` 与消息下标区间。压缩摘要是边界标记、不是事实：它打开的 turn 没有 user 正文。恢复时被打断的工具结果保留落盘终态，但会标 `result_unknown`——先看这个标记再谈成功失败。会话删除或压缩轮换后 ref 可能失效，digest 可以用来发现这种过期。`file_changes` 为空只表示「没有记录」，不等于「没有变化」：没有文件元数据的 shell 副作用归因不出来。

### Flag

| Flag                   | 说明                                              |
| ---------------------- | ------------------------------------------------- |
| `--out <path>`         | 投影写进这个文件，而不是 stdout，文件仅允许所有者读写。写进会话目录内、或硬链接到会话目录内文件的路径会被拒绝，投影不可能覆盖它正在读取的会话 |
| `--session-dir <path>` | 直接投影这个会话目录，可以省略 `<session-id>`       |
| `--max-bytes <n>`      | 调高或调低 JSONL 大小上限（字节）。超过上限直接报错，不会悄悄截断。`0` 保持默认（256 KiB） |

### 示例

```bash
chord sessions project 20260428064910975 > projection.jsonl
chord sessions project 20260428064910975 --out projection.jsonl
chord sessions project --session-dir /path/to/session --out projection.jsonl
```

## `chord completion <shell>`

为 `bash`、`fish`、`powershell` 或 `zsh` 生成 shell completion 脚本。生成后按对应 shell 的常规方式加载即可。

```bash
chord completion zsh
chord completion bash
chord completion fish
chord completion powershell
```

## `chord help [command]`

显示命令帮助，效果等同于给对应命令传 `--help`。

```bash
chord help
chord help doctor models
chord doctor models --help
```

## 从源码运行

从源码运行时一定要用包路径，**不要**用 `main.go`：

```bash
go run ./cmd/chord/
go run ./cmd/chord/ headless
go run ./cmd/chord/ --worktree feat-auth
```

`go run cmd/chord/main.go` 不会加载 `main` 包的其余文件，会失败。

## 相关

- [快速开始](./quickstart_CN.md)
- [使用指南](./usage_CN.md)
- [配置与认证](./configuration_CN.md)
- [目录与路径](./paths_CN.md)
- [环境变量](./environment_CN.md)
- [Headless](./headless_CN.md)
- [ACP Agent 模式](./acp_CN.md)
