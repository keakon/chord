# 变更记录

本项目采用语义化版本风格发布。1.0 之前的版本可能包含不兼容变更。

## 未发布

### 亮点

- YOLO 模式不再绕过角色能力限制：开启期间只有调用级 `ask` 免确认、调用级 `deny` 解除，只读角色仍保持只读。
- JSON 解码改用严格契约：第三方输入会拒绝重复对象成员、非法 UTF-8 和未转义控制字符，流式响应的解码速度也明显提升。
- `/stats` 新增每模型吞吐量与首字延迟指标，以及按任务统计用量的会话级 Tasks 视图。
- 新增只读压缩历史浏览器，用 `Alt+←` 打开压缩前的会话快照。
- 新增可选开启的声明式工作流工具，用校验过的 DAG 运行可复用的多阶段 SubAgent 任务，支持依赖、结构化输入和结果 schema。在全局配置中设置 `workflow: {enabled: true}` 开启；项目配置不能开启。依赖节点启动前会校验上游结果，失败分支会跳过其后代，run 通过与持久任务结算对账在重启后继续。`.chord/workflows/` 下保存的工作流按启动时发现的内容加载；启动后新增或修改的需重启 Chord 才能运行。

### 不兼容变更

- 会话接管要求源端和目标端使用同一移交协议。先完成现有移交，再配套升级 Chord 和网关；发起新的移交前须重启仍用旧版本的 Chord 进程。自建集成须传入 `--gateway-checkpoint-id`，收到[激活回执](./docs/headless_CN.md#网关管理的会话接管)后才开放路由。
- 显式配置的 `retry_backoff` 或 `retry_delay_ms` 会覆盖 `Retry-After`；要遵循服务端的限流提示，请省略这两个字段。非 Codex provider 的 `retry_after_max_s` 默认值从 60 秒提高到 1 小时，要保留原上限可将它设为 `60`。Codex 仍默认 1 天。模型池中的其他模型只需等到自己的重试时间即可再试。
- 流式网关必须用空行分隔 SSE 事件。连续的 `data:` 行属于同一份数据；逐行发送独立 JSON 消息的网关需要补上事件分隔符。未完整结束的 MCP SSE 帧会被标为结果未知。
- 会话导入和模型流式响应不再接受 JSON 字符串中的裸控制字符。导出程序和服务端须把制表符、换行编码为 `\t`、`\n`。
- `chord import --json` 的顶层键改为 snake_case（`project_root`、`session_id`、`session_dir`、`messages`、`report`），不再使用 Go 字段名（`ProjectRoot`、`SessionID`、`SessionDir`、`Messages`、`Report`），与嵌套 `report` 对象内部及 Chord 其他机器可读输出的键名风格一致。消费该 JSON 输出的脚本需要改用新键名。
- 外部 JSON 输入现在会拒绝 MCP 服务端响应、`headless` 输入命令和大部分 LLM 流式事件中的重复对象成员与非法 UTF-8（也可能跳过受影响的事件）。工具参数、转发头等原始负载仍保留原始字节。MCP 服务端实现与 `headless` 集成方需要输出无重复对象成员的合法 UTF-8 JSON。
- YOLO 模式不再绕过角色能力限制。开启后，主代理的 `ask` 规则无需确认即可放行，已允许工具上的调用级 `deny` 也会解除；工具级与通配 `deny`、白名单之外的调用、委派代理类型或技能的拒绝规则，以及没有匹配授权规则的调用仍会被拒绝，因此只读角色仍保持只读。切换 YOLO 不再改变模型可见的工具表面。显式 `compact_context` 的 `ask` 会放行，状态文件重载也走同一权限检查。此前依赖 YOLO 在受限角色下写入的配置，需要调整权限规则或切换角色。
- 项目级配置与能力声明现在按「相对不应用项目层时生效配置的改动」决定是否门禁。会启动进程、把请求或凭据发往项目指定的目的地，或让角色不经确认就执行操作的声明需要授权后才会生效：MCP server、hooks、LSP server、新增或改向的 provider、模型与 web_fetch 代理改动、启用自动记忆抽取、`worktree.root`、已启用托管工具的发送内容、外部 agent backend，以及可以不经确认运行 `shell`、`write`、`edit`、`apply_patch`、`delete`、`NotebookEdit` 或 `web_fetch`、而对照角色（被替换的角色；新增 agent 对照 `builder`）仍要求确认或拒绝的 agent。提示会在「需要你批准的项目配置改动」下逐条列出具体变化。无法解析的声明按高危处理。项目声明读取超过单文件 1 MiB 或总量 16 MiB 时会立即停止并报错终止启动，技能正文和侧车文件也计入上限；用户自有全局技能保持原有加载行为。命令、skill、保存的 workflow、不超出现有副作用策略的 agent，以及在已配置 provider 之间的模型选择（池内顺序，以及上下文压缩、思考翻译、图像生成、记忆或托管工具所用的池）不需要确认或保存授权即可生效：每次启动都会重新评估 delta，因此后续引入高危改动，或全局基线变化使同一 delta 升级为高危，仍会被拦下确认。「应用并记住」会保存每项已批准高危改动的具体内容，之后的编辑只要这些改动不变就直接应用；新增或修改了高危改动（包括 linked worktree 里新发现的 skill 目录）时，只就这些改动再次询问。`chord headless`、ACP、`chord mcp login` 以及 `chord auth` 的 provider 登录与刷新流程，遇到未授权的高危项目层会拒绝应用并退出，同时给出处理说明。先在交互式 TUI 里授权一次，或用 `--skip-project-config` 让单次运行忽略项目层，或用 `--trust-project-config` 在不保存授权的情况下应用当前文件。`chord doctor config` 可查看记录状态（或低风险已应用的项目层），`chord doctor config --revoke-project-trust` 撤销授权。门禁覆盖配置声明的内容；`AGENTS.md` 指令与项目记忆仍只作参考，但它们的文本和其他仓库内容一样会进入模型上下文——信任项目时应一并审查。

### 新功能

- 新增 `on_task_start` 和 `on_task_complete` hook，在委派任务开始一次新尝试或结果落盘时执行后台命令，适用于通知或允许偶尔漏发的后续自动化。
- 每个 MCP server 可用 `timeout_ms`（毫秒）限制单次工具调用的等待时长。不设置时，HTTP server 沿用 120 秒的传输默认值，stdio server 则无限等待；超时的调用按「结果未知」收口，结果会提示模型先核实外部状态再重试。`chord doctor mcp` 会显示每个 server 的生效超时及其来源。
- `/stats` 的 Models 表新增主对话的每模型输出速度（`tok/s`）、首可见输出平均延迟（`TTFT`）和吞吐量样本数（`Samples`）。信息面板的 MODEL 区显示当前焦点代理在所显示提供商、模型和变体上的指标，子代理按任务跨尝试和恢复累计。已收到可见输出的失败请求计入 TTFT。`tok/s` 只使用已完成请求的实际耗时和提供商回报的输出 token，不使用本地估算值。侧栏隐藏无样本的指标及不足 `1ms` 的 TTFT。
- 新增可选的长工具链进度提醒：默认关闭，需在 `config.yaml` 里设 `progress_reminder: true` 开启。开启后，主代理长时间调用工具却没有正文汇报时，Chord 会提醒它更新进展；提醒显示为默认折叠的 `PROGRESS REMINDER` 卡片，`headless` 客户端可订阅 `progress_notice`。
- 模型主动压缩时可补录自动识别遗漏的用户明确要求。Chord 会核对用户消息来源，将完整指令及其适用条件纳入现有的约束保留窗口，仍受容量上限约束。
- 新增 `confirm_ask_policy: deny`，无人值守运行时立即拒绝适用工具的权限确认，让主代理和 Chord 子代理继续处理任务，无需弹出批准提示。`headless` 集成可通过 `tool_ask_policy_denied` 观察每次拒绝；问题、循环确认、显式压缩确认和外部工作进程的权限请求保持原有行为。
- 新增只读的压缩历史浏览器：输入模式或普通模式下按 `Alt+←` 打开最近的压缩前快照；按 `Alt+←` / `Alt+→` 切换快照，越过最新快照则返回实时会话和草稿。默认也接受终端发送的 `Alt+b` / `Alt+f`（Option+← / Option+→）。浏览时隐藏输入框，支持搜索、选择和复制；实时操作会被拦截，已有任务和请求计时继续运行。压缩摘要可打开引用的归档，也可查看标明不可用快照的来源列表。
- `/stats` 新增会话级 Tasks 视图，可查看每个委派任务自身的调用、token 与估算费用，不依赖执行任务的代理。`main` 行覆盖整个会话，任务用量跨尝试和恢复累计；缺少任务身份的调用列为 `untracked`。外部 Claude Code 任务单独列组，显示 CLI 累计用量和费用；费用报告可能包含嵌套代理，不与 Chord 估算合并，CLI 尚未报告费用时显示 `unknown`。
- `chord doctor skills --agent <name>` 会报告角色权限基线、技能目录搜索顺序、各技能对模型的可见状态及按名或路径加载权限，并列出元数据来源以及源文件、解析正文和渲染内容的大小。子代理一行只反映角色自身规则，不代表其运行时有效权限；外部后端角色显示 `not_applicable`，未知角色返回退出码 `2`。
- Anthropic Messages 目标新增消息级动态 MCP 工具挂载。开启 `compat.anthropic.mcp_inline_tools` 后，Chord 会把运行时手动启用的 MCP 工具声明作为对话中段 `role: system` 消息发送，并携带 `tool_addition` 定义（使用 `inline-tools` beta 及 `anthropic-beta: inline-tools-2026-09-15` 请求头）。会话中途启用 MCP 服务时，顶层 `tools` 数组与提示词缓存前缀保持稳定。所选目标不支持这种挂载格式时，Chord 会将声明并入该请求顶层的 `tools` 数组。该开关默认关闭，包括采用官方模型目录条目的自定义端点；仅对官方 API 或已验证能透传对话中段系统消息的网关开启。
- 全局配置新增可选的启动期清理 `maintenance.cleanup`。`sessions` 删除最近活动时间早于 `retain_days`（默认 30）的会话目录；`llm_dumps` 删除各会话 `dumps/llm/` 目录中超过保留期的调试 dump 文件（默认保留 1 天）。两项策略默认关闭。清理在启动后于后台运行，跳过其他进程打开的会话，只能由全局配置开启。配置项无效（未知键或类型错误）时，Chord 会禁用受影响的策略并告警，避免用默认保留期误删数据。`chord cleanup dumps` 可手动预览和删除匹配的 dump 文件。
- 新增 Linux 与 macOS 安装脚本：`curl -fsSL https://github.com/keakon/chord/releases/latest/download/install.sh | bash` 会下载最新发布版二进制、按发布页的 SHA256SUMS 校验，并安装到 `/usr/local/bin`；校验和不一致即中止安装。脚本仅在需要写入安装目录时请求 `sudo`，且不会改动你的 shell 配置文件；`--version` 可固定版本，`--install-dir` 可指定安装目录。
- stdio MCP server 可在恢复时懒连接：设置 `startup: deferred`（默认 `eager`）后，空闲回收或会话切换恢复时 Chord 不再立即拉起进程，而是让其带着进程内缓存的工具目录休眠——缓存工具保持注册可用，首次实际调用才连接 server（并发首调共用一次连接）后执行。缓存有效期 30 分钟，且仅在 `command`、`args`、`env`、`allowed_tools` 完全一致时有效；缓存缺失、过期或不一致、冷启动、手动启用以及非 stdio server 始终立即连接。唤醒失败时该工具调用按「请求未发送」收口。休眠期间真实目录发生变化时，唤醒后会刷新 schema，基于过期 schema 的调用会以可恢复的目录变更错误失败。`chord doctor mcp` 显示每个 server 的实际 startup 模式。

### 改进

- `chord doctor models` 会在文本和 JSON 报告中显示服务端返回的模型标识或版本，便于与配置的模型名对照。
- 接管会在释放会话前保存已发请求的响应并结算其中的工具。目标确认后会自动继续因交接中断的工作，等待或停止的任务保持原状态。
- 当前工作树没有虚拟环境且 Python 项目的依赖文件一致时，Pyright 可以复用其他关联 Git 工作树的环境，无需在当前工作树运行 `uv sync` 或手动设置解释器路径。
- Responses 请求的 Chord 系统提示现在作为 `input` 的首项发送 —— 一条 developer 消息，id 由会话与指令文本推导，重试和 resume 重建出同一段前缀 —— 不再使用顶层 `instructions` 字段。显式设置为非 `null` 的 `compat.request_overrides.body.instructions` 仍作为额外字段保留；hosted 子请求与 Codex WebSocket 预热和正式请求遵循相同的 `send_prompt_cache_key` 兼容开关。GPT-6.2 及之后的模型不缓存顶层字段，系统提示不会再在每一步按未缓存输入重复计费。
- 请求级剪裁现在按龄驱逐工具结果里的图片：工具结果超过上下文剪裁的陈旧阈值后，模型请求里的图片会被替换为简短占位标记，不再逐请求重发。agent 能使用 `view_image` 时，标记附带持久化路径和召回入口；否则明说该图片无法重新加载。持久历史、工具结果文本、PDF 与用户上传的图片都不受影响。
- 未到达服务器的请求失败（DNS 解析、连接建立、TLS 验证）现在会使用内置指数退避：从 1 秒开始，每次连续失败后加倍并加入抖动，不受 `retry_backoff` 影响。退避上限为 20 秒；最终等待时间取内置退避与配置退避中的较大值。这样可避免 `retry_backoff: none` 时断网后快速重复探测；服务器已响应的失败仍按原配置退避。
- 降低终端界面的渲染开销和临时内存分配，减少空闲时的后台唤醒。
- 超长助手回复的首屏显示更快。Chord 只绘制可见的段落和标题，也支持其中的简单行内代码；如果预测行数与实际不符，仍会完整渲染。
- 长会话读取数千个文件后，每次请求模型前复查未改动文件的耗时减少。
- 首次运行的 setup 向导现在在支持单键原始输入的终端里用单个按键提交编号选择和 y/N 确认；粘贴的内容会消费到结束标记为止，不会泄入下一个提示，按 `Esc` 会回到向导的第一个提示重新开始。
- `chord config add` 将解析后的模型参数显式保存，并设置 `catalog: false`，包含适用的请求字段规则和命名思考变体。除非已有显式配置，否则不设置基础思考档位。模型运行时不再依赖目录条目，目录刷新也不会改变已保存的参数；已有覆盖值和价格保持不变。
- 主代理收到委派完成报告或 TODO 全部进入终态时，若新增内容的估算使上下文达到提醒线，可提前收到 checkpoint 提醒；自动压缩仍按现有用量阈值触发。
- `@path` 和压缩后自动补入的文件块现在标出文件总行数与本次返回的行范围，并在预算截断、末行不完整时给出标记；截断正文末尾还有明确的不完整提示，不会被误认成整份文件。
- 减少上下文压缩后的请求占用：发给模型的摘要省略文件操作清单、合并成功命令流水，并移除空段落。已保存的摘要和归档仍保留完整记录。
- 缩小二进制体积并减少流式响应解码时的临时内存分配；MCP 响应、会话日志和 LLM SSE 事件的解码速度也有所提升。
- 导入 Claude 和 OpenCode 会话时会保留源标题，用于 `/resume` 列表和终端标题；`--dry-run --json` 输出也会包含标题。Claude 导入还会记录源会话 ID；重复导入默认创建独立的 Chord 会话。指定 `--sid <id> --force` 可替换已有会话。
- 子代理自报文件与 Chord 观测路径可比较时，完成汇报会追加 `reported_only_in_records` 和 `observed_only_in_records` 摘要，方便上级代理直接看到只出现在一侧的记录，不必手工比对两份列表。摘要只比较保留的路径写法，不能证明漏改或虚报。
- 同一响应中的多个 `apply_patch` 和 `delete` 调用，在目标文件不重叠时可以并发执行。涉及同一文件、重命名两端或祖先路径的冲突调用，仍保持该响应中的顺序。多个代理共享同一工作区时，声明的冲突资源互斥，执行顺序由资源租约的授予顺序决定。
- MCP 工具失败现在区分请求未发送、服务端报告错误和调用结果未知。发送后断连、超时、网关错误、响应不完整或不匹配、stdio EOF 等情况若没有可信回执，会标为结果未知，并提示模型重试前核对外部状态。取消或替换当前回合时，已完成的调用保留原结果；已开始但没有结果的调用按结果未知收口，不会误报为未开始。
- MCP 响应的 JSON 信封无法解析时，Chord 会立即按请求 ID 结束对应调用并报告解析错误，不再等待请求超时。
- 确认框新增只读的 `Rules requiring approval (N)` 段落，列出触发本次询问的权限规则，每条显示工具名、匹配模式和操作，例如 `shell: "rm *" → ask`。被 `delete` 规则拦下的 `apply_patch` 显示 `delete`，不会伪装成当前工具。部分工具和判定路径不会上报命中规则，段落缺失或为空都不代表没有命中规则；规则选择器列出的仍是准备保存的规则，不是本次询问的原因。
- Slash 补全会给出 `/mcp` 的子命令候选：`status`、`enable`、`disable`、`login`、`reauth`、`logout`、`reconnect`、`cancel`。要批量启用或停用手动 server，需输入完整的 `all` 或用 `Tab` 补全；直接按 `Enter` 会保留输入的目标。只输入 `/mcp` 时默认打开选择器；server 名与 `--agent <definition>` 不做补全。
- `/compact` 支持可选的焦点指引：`/compact <指引>` 让手动压缩的摘要侧重你指定的内容（最长 500 字符；超长会被拒绝而不是截断，纯空白视为未提供）。空闲触发时它进入摘要请求的 prompt，繁忙触发时附加到模型主动压缩的指令通知，不改变 checkpoint 的必需结构；裸 `/compact` 行为与之前完全一致，指引会记入压缩归档元数据。

### 修复

- 不再读取 skill frontmatter 与侧车文件中的 `context`、`model`、`effort`、`allowed_tools`。这些字段从未改变 skill 的执行方式，但工具参考文档曾把 skill `allowed_tools` 列为工具名的使用位置；设置了它们的 skill 仍照常加载。需要限制工具时，请使用 agent 的 `permission:` 规则。
- `AGENTS` 区每个任务保持单行紧凑布局：等待协调的任务不再额外渲染一行被截断的协调请求摘要。
- macOS 上，`make test-fast` 和 `make race-fast` 不再弹出继承的测试目录所在的磁盘。只有本次运行创建、身份核验通过的私有 RAM disk 才会在清理后自动释放。
- 接管时，如果源进程退出且没有留下完整的暂停检查点，Chord 会结束等待并返回 `status_unknown`，提示你先核对会话再恢复或重发请求。
- 当回复中的工具调用全部无效时，Chord 会在重试时要求模型一次只发一个调用，连续失败便停止。已丢弃请求的进度说明不再占用对话界面。
- Markdown 链接地址包含“期”等字符时，现在能完整显示地址，消息卡片右侧也不再出现缺色。
- Responses 请求全量重发会话历史时会保留服务端返回的函数调用完成状态，恢复会话后也适用。
- Responses 回复截断时，即使终止事件省略了已完成工具调用的参数，WebSocket 后续请求仍可增量发送，无需重传会话。Chord 保留已完成调用中的参数。
- HTTP 5xx 响应即使在网关错误体中带有 `invalid_request_error` 等字段，也会继续允许备用模型重试并遵循 `Retry-After`，不再被误判为客户端请求错误。
- HTTP 5xx 明确指出请求参数有误（如 `missing_required_parameter`）时，如果本轮所有可用模型都失败，Chord 不再开始下一轮重试。
- 文件写入超时或未能验证时，工具结果不再显示先前缓存的诊断；部分语言服务器成功验证时，仍会显示这些服务的诊断。

- 即使用户消息以 `[Context Summary]` 开头或引用了子任务通知，上下文压缩也会保留这条最新请求。
- 主会话用量达到可用输入预算的 95% 时，模型 checkpoint 会让位给正在运行或等待应用的自动压缩，让已启动的压缩继续完成。
- 嵌套子任务失败后，父代理能收到失败原因。普通运行槽全部占用时，已挂起的父代理可以使用预留容量唤醒并处理子任务结果。
- 在请求准备期间到达的可投递邮件会随主代理的下一次请求发出。启动时恢复会话会保留待投递列表；压缩后取消当前轮，也不再重放已确认投递的邮件。
- 父代理达到 `max_children` 后，用同一个显式 `semantic_task_key` 重复委派仍会返回已有任务的 ID。
- 被分类为只读的 shell 调用现在会移除 Bash 导出函数和 `BASH_ENV`，并从环境中禁用 `xtrace`，避免启动脚本、函数覆盖或跟踪命令在并发读取时引入未分类的副作用。其他 shell 调用仍继承原环境。
- MCP 标准输入输出调用等待前一个请求写入时，取消会立即结束等待，不再继续发送排队中的请求；其他调用仍可使用同一服务连接。
- 多文件 `apply_patch` 预览会在除首个文件外的每个文件分节、以及每个文件除首个 hunk 外的每个 hunk 上方绘制整行分隔线，避免 `Add File` 分组和长路径混在一起。`Move to` 不单独分隔，因为它重命名紧邻的 Update 操作。实时预览、失败补丁卡片和 `Requested patch` 回退视图都会显示这些分隔线。
- 权限规则选择器中，选中行整行保持高亮，工具名之后的路径和摘要不再退回对话框底色。
- LLM 连接/重试期间，状态栏活动区不再在重试与连接图标之间来回跳变，计时也不再每次重连就归零：连续重试从本轮重试开始保持同一个计时起点，尝试重连期间保持显示重试状态（有计划等待时显示倒计时）。进入等待响应、接收输出或终态时，活动区仍立即切换到真实状态。
- 等待模型输出时，状态栏也会显示已接收的字节数和事件数，不再等到出现可见输出才显示。
- 在其他对话框后排队的确认请求结束时，会立即从队列移除，避免关闭当前对话框后又弹出已失效的确认。
- Gemini 工具声明现在收敛到 Schema proto 支持的子集：丢弃不支持的 JSON Schema 关键字、`required` 只保留同一节点 `properties` 中定义的字段、`enum` 值统一转为字符串、`type` 数组归一化为单个类型、`oneOf` 分支降级为 `anyOf`。此前只要有一个工具携带「仅含 required」的 `anyOf` 分支（包括 `question` 工具），严格的 Gemini 后端就会拒绝整个请求；这类 schema 校验 400 现在直接终止请求，不再逐个冷却轮换所有 API key。
- Gemini 调试 dump 现在会删除以大小写变体 JSON 键上报的续传 token；此前此类值可能逃过 dump 脱敏。
- `compat.forced_tool_choice.suppress_in_thinking` 现在也作用于 Gemini 模型：模型可以思考时，强制工具选择降级为默认调用模式；思考预算设为 0 时仍会发送。此前该配置项只对 OpenAI 兼容与 Responses 模型生效。
- 兼容网关拒绝强制工具选择（loop 模式与子代理派发用它要求模型必须调用工具）并返回 invalid argument 400 时，不再导致每次请求都失败：Chord 会摘掉该选择重试一次，成功后对该模型保持不发，直到进程重启。接受强制选择的官方后端不受影响。
- 写入文件后的等待结束时，尚未到达的 TypeScript 语义诊断可在后续模型请求中补发，仍须通过现有的新鲜度与投递时间窗口检查。
- 切换或 fallback 到不同模型后，侧栏会保留并用 `≈` 标记上一模型的 context 大小；压力通知和自动压缩会等待新模型报告 usage，不再按旧读数和新预算计算。
- 终端界面的 Markdown 支持中日韩文字及标点旁的强调写法，例如 `**说明：**正文`。纯 ASCII 上下文和代码中的字面定界符保持原有行为。
- 流式响应和 HTTP MCP 现在支持多行 SSE 数据、UTF-8 BOM、单独 CR 换行，以及冒号后没有空格的 `event:` / `data:` 字段。Anthropic 事件允许 `event:` 出现在 `data:` 之后；Responses 数据带有 JSON 前导空白时，事件类型仍能正确识别，避免事件丢失或工具参数混入回复正文。
- HTTP MCP 只接受完整的 SSE 事件或 JSON 响应体。SSE 事件内有无效尾随数据、JSON 响应后有额外内容或读取响应体失败时，调用会标为结果未知，不再误报成功。
- 已完成的 question 卡片会在标题中标明同步提问、异步提问或 `wait_for`；没有问题正文的等待卡片也会说明等待内容。
- 文件移动卡片在长路径共用前缀时仍保留箭头和可辨认的源、目标名称。
- 全局 `config.yaml` 不存在时，`chord doctor skills` 会使用内置默认值生成报告，同时应用项目配置并注明回退。全局配置存在但无法解析时，仍以退出码 `2` 失败。
- `chord import claude` 会从导入转录中滤除 Claude Code 命令包装和本地命令输出，同时保留命令参数、中断标记、系统提醒和工具结果。报告会统计滤除的文本块和跳过的源记录；过滤不改变会话选择，转录中没有剩余消息时会拒绝导入。
- `chord import codex` 现在会导入分叉线程的完整历史；必需的历史页面缺失或不可用时会报错，不再静默导入残缺历史。`--id` 按文件名时间戳选择最新匹配的会话文件，同秒时按文件 ID 决胜；由于 Chord 不读取 Codex 会话数据库，选择结果可能与 `codex resume` 不同。最新页为压缩格式时会明确报错，而非静默跳过。
- `/mcp` 的启用和禁用操作现在有 60 秒超时。MCP 服务器在切换中途停止响应时，此前会一直卡在 `MCP change already in progress`、阻塞后续切换直到重启；现在进行中的切换也不会持续到关闭流程结束之后。
- `chord cleanup sessions` 不再删除只剩 `project.json` 的项目目录。此前的收尾逻辑可能把命令扫描期间其他进程新建并已锁定的会话一并删掉；现在项目目录一律保留。会话的 `--older-than` 年龄也改为与会话列表、`--continue` 相同的最近活动口径，不再用会被会话锁刷新的目录 mtime。
- `headless` 事件转发不再因控制循环退出后发生的第二次会话暂停转移而卡住；进程会正常排空事件并退出，不必等满清理超时时间。
- Codex 用量轮询现在把生命周期上下文传入用量请求；用量请求在服务提供商关闭后仍不返回时，Chord 的关闭流程不再被永久挂起。
- Chord 嵌入模型可见 prompt 的文本现在会做转义：待回答问题的正文、checkpoint 携带的状态行、可用技能列表中被省略的技能名里的字面标签，都无法再伪造周围的 prompt 边界。
- 在基于行的启动提示（如 API key 输入，以及无法安全使用单键输入时的回退路径）按 `Ctrl+C` 现在会恢复终端状态并退出，不再被吞掉。

## 0.8.3 - 2026-11-05

### 亮点

- 问题只能被回答或取消：`declined` 结果与 `decline` 操作已移除。
- 通过 `present` 交付文件，并在 TUI 中预览文本、Markdown 或图片；交付记录会随会话恢复。
- 子 Agent 可以运行在外部 Claude Code 进程上，任务记录、完成邮箱和工具授权仍由 Chord 管理。
- 在 TUI 与本机网关之间接管运行中的会话，排队输入会保留。

### 不兼容变更

- 问题只能被回答或取消：删除 `declined` 结果与 `decline` 操作，`question_resolved` 也不再报告 `declined`。选项列表中的 `Esc` 现在改为取消（撤回）该题，而非拒绝回答，因此必要问题不会既不回答又悬置、导致无法推进；自定义答案编辑器中的 `Esc` 先返回选项列表并保留草稿。取消一批题中的一题，也会一并解除那些你从未看到的题目的要求。取消只发生在选项列表的 `Esc`——无选项的纯文本题在文本编辑器中按 `Esc` 同样取消——`Ctrl+W` 不再撤回题目，仍作为普通文本编辑键使用。此前发送 `decline` 的 headless 客户端需改用 `answer` 或 `withdraw_requirement`。

- 恢复旧会话时，不再从非结构化的文件读取页脚推断行范围。重新读取相关文件即可为请求剪裁补齐结构化范围信息；已保存的会话正文不受影响。

- `delegate` 不再声明或要求 `expected_write_scope` 参数，`scope_conflict` 提示（`suggested_action: serialize_or_worktree`）一并移除。worker 能否修改文件、运行命令，只由所属角色的权限规则决定。同一文件的并发写入仍按调用串行执行；复用某活跃任务显式 `semantic_task_key` 的委派仍以 `already_exists` 拒绝。旧 prompt 或集成继续传 `expected_write_scope` 时，Chord 运行时不会拒绝，而是丢弃该未知字段；按已发布工具 schema 严格校验参数的客户端仍需停止发送。

### 新功能

- SubAgent 参与模型驱动的上下文压缩：`context.compaction.model_driven` 启用（默认）且角色的权限规则不拒绝 `compact_context` 时，worker 获得面向委派任务的工具变体，其 checkpoint 把模型给出的目标、进度与下一步和 runtime 事实一起保留，在工具批次收口时同步应用，预计收益过低时给出明确原因并跳过。SubAgent 同样会收到主 agent 的两级上下文压力通知（接近 / 达到），每个压缩窗口投递一次、以持久消息驱动归属该 worker 的卡片；headless 的 `context_notice` 事件用 `target_agent_id` 标记发出通知的 worker，主会话则使用 `main`。提前收到提醒后越线，才会获得同样的两个请求宽限期；突然越线时会警告并立即确定性压缩。功能关闭或工具被拒绝时，SubAgent 压缩仍完全由运行时接管。

- worker 可通过 `complete.blocked_reason` 报告阻塞；即使所属角色不能使用 `escalate`，Chord 也会将任务以失败收口，且不要求成功结果载荷。

- 完成汇报把 worker 自报的文件改动与 Chord 通过工具观测到的路径分开：上级代理收到的报告分别列出 `reported_files_changed` 与 `actual_files_changed`，写入无法完整归属时补充 `file_attribution_incomplete`。观测路径随上下文压缩与会话恢复保留；压缩检查点至多携带 128 条，超出时保留归属不完整标记。headless `agent_done` 事件新增 `message` 字段，携带面向上级代理的完整汇报；`summary` 仍是简短完成标签。

- 子 Agent 可以运行在外部 Claude Code 进程上，主 Agent 仍使用 Chord 内部运行时：在子 Agent 定义中设置 `backend.kind: claude-code`，Chord 保留任务记录、完成邮箱和工具授权。完成后可以发送定向消息继续外部会话；取消的任务不会恢复，尚未开始执行的排队输入会被丢弃。Chord 被强制终止时，专属监督进程仍会清理 worker 的进程组；恢复只接受能证明同一会话与工作目录已完成清理的回执，进程或输入结果未知时不自动重放。支持 Linux 和 macOS 上较新的 Claude Code 版本：受管传输面向 `stream-json` 协议本身，不锁定单一版本；不支持外部 hooks、用户/项目/插件 MCP server 或插件，唯一的 MCP 入口是 Chord 私有的 notify 工具，用于发送不阻塞的进展通知或决策请求；`delegate` 也接受这类 Agent 的 `result_schema`，契约随角色指令送给外部进程，最终答复不是满足它的 JSON 对象时任务带着违规项失败。

- 原生 Gemini 接口支持显式启用跨请求续传与固定目标断流恢复；工具等待最终确认后执行，多次请求的计费与上下文窗口分别统计。

- `question` 工具单次可提交四个问题（此前三个），与外部 Claude Code worker 一次 `AskUserQuestion` 能提出的数量一致。

- Responses provider 可通过 `compat.responses.send_prompt_cache_breakpoint` 与 `compat.responses.send_prompt_cache_options` 为 GPT-5.6 及之后的模型显式开启缓存。两个开关默认关闭，与 Codex 的请求形状一致，因此转发 Codex 请求、但后端未实现这些字段的网关不会因此失败。两个都开启后，Chord 只在需要 explicit 模式的请求中发送顶层策略字段；implicit 请求会省略它并使用 API 默认值。

- 新增 `chord sessions list --json`，无需启动 Agent 即可按配置的存储位置及仓库共享范围查询最近会话元数据。

- 通过 `present` 交付文件，恢复会话后仍可找到交付记录。工具卡按公共根目录归组，逐条列出每个文件的路径（有说明时附说明）；按 `Enter` 会直接预览单个文件，有多个文件时先打开列表。文件列表一行一个文件，底部提供预览、打开、打开方式和复制路径操作。只有用户需要接收的文件才应声明交付；改过的仓库源码、测试和 changelog 留在 diff 或提交中。TUI 支持预览文本、Markdown 和图片，也可用系统关联应用打开 HTML、PDF 等文件。`.chord/` 下的文件属于私有工作状态，默认不交付——任务笔记与计划文档通过计划摘要或交接共享；只有明确要求接收、且其路径被 `present` 权限规则点名时才会交付。

- HTTP MCP 服务支持 OAuth 登录，可通过 CLI 或 TUI 管理凭证，并用 `chord doctor mcp` 分别检查认证、连接和工具目录状态。Headless 和 gateway 展示状态及宿主机登录指引。

- `chord doctor agents` 列出 agent 定义的 mode 与 backend，并检查每个外部后端命令是否在 `PATH` 中。命令缺失时返回 `1`，定义加载失败时返回 `2`。

- 快捷键可通过空列表（`[]`）禁用，帮助和输入提示同步显示有效绑定。启动提示与 `chord doctor config` 会定位无效快捷键声明、显示最终绑定及来源，并提示部分确定的按键遮蔽。

- 支持通过 `chord doctor config --model ... --field ...` 查询模型配置值，展示磁盘解析值、覆盖关系、目录或推导来源及修改位置，提供文本和 JSON 输出。

- `prevent_sleep` 在 macOS 之外新增 Linux（本地 logind/GNOME 服务）和 Windows（系统电源请求）支持。TUI、headless、ACP 均保护执行主机；覆盖范围取决于服务和设备电源策略，WSL 无法保护 Windows 宿主机。

- 新增 `/context`，展示当前任务最近请求的输入构成、剪裁和已报告的缓存用量；每个数字都锚定到该请求运行时的上下文窗口，明确区分侧边栏累计缓存行的口径，并给出可执行的缩减建议；诊断包包含匿名化的上下文详情。

- 在 Insert 模式按 Ctrl+R 或执行 `/history`，跨会话搜索已提交输入，回填后可修改再发送，也可撤销替换；`/history clear` 清空全部项目的输入历史。Normal 模式的 Ctrl+R 仍切换模型速度。

- 某个目录下的文件第一次被读取时，补齐该目录的 `AGENTS.md` 规则并注入下一次请求。只有读取会触发发现，写入、编辑、打补丁、删除和 shell 都不会。规则文件是符号链接时一律跟随到目标，规则仍归属于放链接的那个目录。显式点名链接或目标的 `read` deny 会阻止规则加载；通配默认 deny 不参与判断。目录规则只是提示词：不阻断、不取消、不延迟、也不以任何方式改变工具调用；需要硬约束请写权限规则或 hook。规则文件读不出来（IO 错误、超过 64 KiB、非 UTF-8）时按不存在处理：不会让会话失败，也不会影响任何工具调用。大小和编码拒绝会按路径记一次日志；I/O 错误不记录。

- 文件读取命中技能的 `paths` 后提示相关技能，技能选择器区分发现与正文加载状态。

- MainAgent 支持 Alt+Enter 保存完成后执行的输入，提供 `/queue` 编辑，并支持 headless 队列快照和版本校验操作。完成后执行的任务在前一个任务正常收口、agent 转入空闲时立即开始；任务失败或被取消只延迟到下一条消息的任务成功完成。后续任务依次串联，每一项都等最近开始的那项工作。编辑队列条目时按 Enter 保存为下一次请求，按 Alt+Enter 保存为完成后执行；随会话恢复的输入要等你继续或发送消息后才开始。

- macOS 和 Linux 支持 TUI 与本机网关之间接管运行中的会话。Chord 会等待已开始的工作结束——状态栏会显示已等待的时长；若等待预算在源释放前结束，状态栏会继续确认交接并自行完成恢复。排队输入会被保存，恢复后保持暂停，直到你明确继续。
- headless 客户端在送达的 `confirm_request` 进入终态时会收到 `confirm_resolved` 推送：`approved` / `denied` 是客户端作答回执，`timeout` 表示到期无人作答、已自动拒绝，`cancelled` 表示等待提前结束。turn 被取消时，它停留中的确认的回执会先于 turn 结束后的 idle 推送，提示可以在交互状态清空之前收起。没有本地倒计时的集成方不必再让一条无人应答的确认一直可操作到下一次 idle；收到该事件即收起提示——对已终结请求发送 `confirm` 只会被运行时忽略。
- 文件编辑结果返回之后，语言服务器才报出的诊断现在也能送到模型。gopls 的 staticcheck 与 analyzer 结果要比编辑等待的类型检查晚一秒以上。其中有新的 error 或 warning 时，会连同新的 information、hint 一起附在下一次请求里，并显示为 `LSP DIAGNOSTICS` 卡片，随会话恢复；只有 information、hint 时不发送。它不会拖住回合：编辑的诊断等待结束后 15 秒内到达的结果会留在队列里，等后续回合的下一次请求再送达，最多保留到该次等待结束后十分钟。送达时文件须仍在近期会话中，诊断也须仍然有效；文件变化或后续文档同步可能使它们失效。同一文件已经发过的问题，后续编辑只是挪了位置不会重发，消失后再出现才会重新报告。headless 客户端可以订阅 `lsp_followup` 收到它们。

- 通过顶层 `emulation.codex` payload 加 provider 或 model 级的 `emulate: codex` 键，让你选择的 provider 以 Codex 客户端的写法发请求。被选中的 `type: responses` provider 会把基础指令作为 `input` 首项而不是顶层字段，在没有声明工具的请求里也保留 `tool_choice` 与 `parallel_tool_calls`，并按本机 OS、架构和终端生成 Codex 客户端的 `User-Agent`，`originator` 也带上客户端名 `codex-tui`。payload 需要写明要模拟的 `version`——Codex 不在 wire 的其他位置携带版本，Chord 不会替你猜一个；未选择客户端的 provider 保持自己的请求形状和 `User-Agent: chord/<version>`，provider 配了 `user_agent` 仍优先于生成的头部。

- 通过顶层 `emulation.claude` payload 加 provider 或 model 级的 `emulate: claude` 键，让你选择的 `type: messages` provider 以 Claude Code 客户端的身份出现在 wire 上。被选中的 provider 会在自己的请求体之上叠加客户端的请求身份：`claude-cli/<version> (external, cli)` 的 User-Agent，官方 SDK 自带的 Stainless 请求头，由本地会话确定性派生的会话 UUID（跨重启、resume 和上下文压缩不变，SubAgent 各自独立，跨端点 fallback 不变），同时通过 `X-Claude-Code-Session-Id` 和 `metadata.user_id` 发送，后者还带一个持久化在配置目录的机器级 `device_id`。payload 的三个版本字段都由用户填写、没有内置默认值，更新 Chord 永远不会静默改写 relay 已经见过的 wire 身份；未选择客户端的 provider 请求字节与现状一致。

### 改进

- 在上下文压缩、会话恢复或 fork 之后启用的 MCP server，重新走保留缓存的动态工具声明，而不是顶层注入。这些边界本就会让提示词缓存失效，工具表面只重建一次，因此在支持动态声明形态的模型（`compat.responses.mcp_additional_tools`、`compat.chat_completions.mcp_system_tools_message`）上，之后的 `/mcp enable` 不再带来缓存未命中。

- 使用 gzip 压缩请求时，请求释放输出缓冲区后，空闲压缩器缓存不再继续持有它，减少内存保留。

- 减少 Responses 会话历史和中断回复保留的多余响应数据，降低长会话的内存增长。

- 诊断导出在后台收集日志和 Go 堆采样。共享日志先按进程筛选，再限制输出量；导出元数据注明采样时间、扫描上限和读取错误。

- 编辑 Go 文件时，可在 `apply_patch`、`edit` 或 `write` 参数还在流式接收期间后台启动已配置的语言服务器，让启动与内容生成重叠，减少首次编辑的等待。只读任务不触发预启动。

- 长回复流式显示时占用的 CPU 更少，普通段落正文和带标题的思考内容改善尤其明显。已结束的长回复与思考卡片占用的内存更少，仍可完整滚动查看、搜索和复制。

- 离屏渲染缓存在超过约 8 MiB 后就释放，不再最多常驻 32 MiB，会话进行中也是如此；可见内容和正在处理的内容保持已渲染状态。超过 4 MiB 的块仍然不会写入磁盘，但其渲染缓存同样会释放。滚回较早的卡片时可能需要重新渲染。

- 终端尺寸变化后，30 秒内合并执行一次缓存清理，释放屏外渲染缓存和画布的多余容量。没有新的尺寸变化就不再安排这项清理；当前可见内容、活动卡片和滚动位置保持不变。

- 终端留在后台、所有 Agent、后台任务与草稿都空闲约 30 秒后，TUI 就会把可回收的堆内存归还操作系统，不再等满五分钟；离屏渲染缓存的完整清扫仍然在五分钟后进行。

- `apply_patch` 的多差异块补丁失败时，提示仅在修改相互独立、允许部分完成时建议拆分；相互依赖的差异块仍保留在同一文件组。重复匹配失败会要求重新读取文件，单个差异块不会收到拆分建议；`edit` 的 `old_string` 与 `new_string` 相同时，错误会明示用相同参数重试不可能成功。

- 用 `yy` 或 `Cmd+C` 复制单张卡片时只复制正文；`Nyy` 保留卡片标签与分隔符，工具卡仍保留 Markdown 小标题。

- 发布产物改为纯静态构建：Linux 二进制不再依赖系统 glibc 版本。

- 用量记录很长的会话恢复更快，记录用量时占用的 CPU 也更少。会话选择器里的用量可能短暂落后于运行中的会话，会话结束时会同步到最新。

- 重复发送 PNG/JPEG 图片时可复用已完成的校验，减少重复解码及其瞬时内存和 CPU 开销，图片内容与尺寸保持不变。

- 图片和 PDF 输入随会话保存，源文件移动或删除后仍可使用，已提交的会话卡片不再保留内联副本。

- 长草稿在输入框重绘时不再每帧重复计算。

- TUI 空闲时占用的 CPU 更少：画面没有变化的帧直接复用上一帧。

- 恢复会话时读取 transcript 的速度约提升一倍。

- 慢盘上提交输入、回答 Question 卡都能更快完成。

- 长会话中投递排队输入依然很快。

- Gemini 长回复在流式输出时占用的 CPU 大幅减少。

- 状态栏与整屏视图渲染更快，长会话中尤其明显。

- `job_output` 等待超时后，提示会说明自己启动的任务完成时结果会作为持久消息在下一次请求送达、agent 空闲时自动唤醒，让 agent 改做其他工作或结束回合，而不是反复等待；同一任务连续超时会升级为明确的停止等待提示。

- SubAgent 通知会显示侧栏中的 worker 名称；不同 worker 发来的同类通知会分别排队，不再相互覆盖。

- Responses 请求统一使用一个稳定的 Codex 形状会话标识，同机同会话在后端看来是一个 Codex 客户端，不再每个会话一个、请求头与缓存 key 互相干扰：wire 上的会话 id 是由 Chord 自身会话 id 确定性推导出的 UUID，`x-codex-installation-id` 改为一台机器一个 id——存在 `~/.codex/installation_id` 时直接复用，否则由 Chord 在自己的配置目录持久化——window id 只在历史被 durable 压缩后推进。OAuth HTTP 请求移除额外的随机 `session_id`，WebSocket 使用上游的 `session-id` 和 `thread-id` 请求头；不同会话或子代理共用 provider 时，身份变化会重新建连，不再沿用其他会话的请求头。

- `preset: codex` 默认发送 zstd 压缩的请求体，与 Codex 客户端一致。`compress` 新增显式的 `off` 用于退出，省略 `compress` 现在表示「取 preset 默认」——其他 preset 仍按原文发送请求体。

- model-driven 压缩默认开启：主 agent 无需配置即注册 `compact_context` 工具，会话接近压缩线时模型有机会先收口当前阶段并提交 durable checkpoint，再由运行时的摘要压缩接管。设 `context.compaction.model_driven: false` 可让压缩完全由运行时接管。

- 编辑对语言服务器诊断的等待更短：gopls 针对被写版本发布诊断后，Go 文件的编辑结果约快 300 ms 返回，其他服务保留稳定窗口；非 Python 文件写入需要启动语言服务、或服务启动尚未满 8 秒时，约 2.5 秒内返回，未完成的同步会在后台继续。`diagnostics.lsp.wait_timeout_ms`（默认 `3000`，global-only）限制非 Python 文件的诊断等待。之后 15 秒内，带版本的诊断仍可随下一次请求送达，前提是文件未变且服务未同步其他文件；TypeScript 等无版本结果无法这样补送，超时结果中的缓存诊断会标注「可能是编辑前的旧结果」。

- 批量 `edit` 与单次替换一样接受尾随换行差异：条目只差最后一个换行时不再拒绝整批，也无需多等一轮重试。

- 多文件 `apply_patch` 的语言服务器审查不再串行：所有改动文件的内容先送达语言服务器，之后才开始等待诊断，各文件的等待随后并发进行，启动缓慢的语言服务器整批只付一轮启动预算，不再让等待时间乘以文件数。没能拿到诊断的文件会在诊断块里标出原因；带旧诊断的文件保留各自的文件头并标为上次已知结果而不是这次的新结果；单文件结果仍保持紧凑格式。

- model-driven 压缩 checkpoint 保留更多续跑需要的内容：已验证的工作流状态——改动是否已提交、推送、进入审查或合并；被模型摘要缩短的待办文本的有界运行时快照；以及后续仍有可见工作（排队中的用户输入、未完成 todo、运行中的 SubAgent、后台任务、近期压力证据）时，最新一到两个完整工具批次（约 2K 估计 token）。失败的工具批次总会重新挂回，保留的用户指令会带进下一个 checkpoint、跨多次重置延续；同时登记状态文件与 evidence 引用或未决问题的 checkpoint 不再被相对收益门槛跳过（2048 tokens 的绝对下限仍然生效）。checkpoint 里的保留消息明确标注为历史引用、`## Current User Request` 为权威版本，`compact_context` 的工具结果也会说明 `state_files` 只是引用、工具没有读取或校验它们。新记录与旧 checkpoint 冲突时以新记录为准，各列表保持有界，递归摘要仍然精确。

- OpenCode 导入会把源会话已应用的压缩映射为 Chord 的上下文摘要 checkpoint：配对摘要成为 checkpoint，站在压缩保留的最旧一条消息之前；这些近期消息留作历史；源侧早已折叠掉的早期消息由该 checkpoint 替换——即源模型当时看到的形态。只有最新一次可用的压缩会塑造导入结果；导出未记录压缩保留了哪些消息时，保留完整历史并在报告中说明。压缩已完成却没有摘要文本时同样跳过，除非被替换的早期消息里还留有可作锚点的原始请求：此时 checkpoint 只携带该请求，报告会说明摘要文本缺失。CLI 输出与 `import-report.json` 记录映射的 checkpoint 数、被替换的消息数和被跳过的标记数。

- 系统提示词要求 Agent 原样保留标识符和契约细节，在设计与评审中给出首选方案及决定性理由，保留既有用法时让调用方仍可按原契约使用。提示词也要求回复和交接先讲结果与证据，并限定凭证只能通过批准机制使用。

- 委派任务的重复检测现在只看调用方声明的身份：描述与其他任务偶然相似不再产生 `duplicate_detected` 提示；显式 `semantic_task_key` 复用仍以 `already_exists` 拒绝；复用 `plan_task_ref` 且未声明不同 key 时仍会附带提示。

- 编辑其他 worktree 和仓库中的文件时，也能获得独立工作区的 LSP 诊断。切换目录会保留已启动的实例；侧栏每个服务器只占一行，各工作区的计数相加。后台监测会更新外部改动、清理已删除文件的诊断，并释放闲置文档和实例；进程已退出的实例同样会被回收，侧栏不再保留它的旧计数。

- 侧边栏 **SKILLS** 区块与 `/skill` 选择器改用图标表示技能状态，不再附加文字：`○` 空闲、`◎` 路径命中或已提示、`●` 已加载、`↻` 压缩后需重载、`◌` 仅显式加载、`⊘` 被拒绝；正文在上下文中图标为绿色，需重载为琥珀色。

- 技能正文仍在当前对话中可见时再次调用 `skill`，只返回一个指向已有副本的简短「已加载」信封，不再重复追加指令；正文已被压缩归档或摘要时仍会完整重新加载。

- info panel 的 **LSP**、**MCP**、**SKILLS** 区块默认收起，有语言服务器进程运行、MCP 服务器连接成功或技能正文进入上下文时才自动展开。此前只要配置了条目就会展开，会话刚开始就连不上或未加载的服务器也会占满面板。**TODOS**、**CHANGED FILES**、**AGENTS**、**JOBS** 仍随内容出现即展开，**GIT** 仍默认折叠；手动展开或折叠会一直保留，直到再次点回该分区自动应有的状态，之后重新随内容自动切换。

- AGENTS 区分等待协调与等待子任务，并显示当前协调请求的原因；点击任务或原因行可查看对应会话。

- MainAgent 的排队输入除了在向 fallback 模型发请求前写入对话，也会在 key 冷却或退避结束后、新一轮重试的首次尝试前写入，冷却或退避期间发出的消息会随下一次重试送达模型，不必等整个请求结束。同一轮内轮换 key 和已经在途的请求不受影响。

- **AGENTS** 列表只用图标表示子任务状态：`○` 运行中、`?` 等待所属协调 agent、`⇣` 等待自己的子任务、`✓` 已交付、`✗` 失败、`⊘` 已取消、`…` 空闲、`◇` 未知；分区标题只显示子任务总数，不计主 Agent，`delivered`、`failed` 等状态文字不再占用行宽。

- 压缩摘要排除独立思考内容，让输入预算优先保留用户要求、回复和执行记录。
- macOS、Linux、Windows 首次运行向导的 `prevent_sleep` 选项统一默认 No，已有保存设置不变。
- Question 决策卡始终完整显示原问题和答案，不再折叠；问题正文、所选答案和选项说明分行展示。

- 参数里带顶层 `summary` 的工具卡现在以它作为表头主语，而不再把它埋进选项组。

- 状态栏的压缩胶囊在摘要生成完成后即冻结计时并显示 `ready` 标记，不再把等待下一个请求边界的时间计入压缩耗时。`✓`/`✗` 结束图标显示压缩本身的耗时，而不是含等待的总时长。

- Headless `models_response` 回显 `models` 命令携带的可选 `request_id`，集成方可以区分迟到回执与后续请求的结果；命令未携带 ID 时响应不含该字段。

- provisional `compact_context` checkpoint 不再因为某条 observed claim 缺少可用证据而整体失败：该 claim 记为 derived，工具结果会说明。`open_issues` 上限从 8 条提到 12 条。committed checkpoint 和编造的证据 ID 仍会被拒绝。

- 上下文压力提醒只在最新请求全部答完后才允许跳过 checkpoint，并要求较长的结论先写进 notes 再发送，免得之后的压缩丢掉没记下的发现。

- 工具报错能说明更多常见错误：`edit` 会指出参数多转义了一层；`read` 找不到文件且父目录也不存在时会直接说明，并给出最近的现存目录；`grep` 会提示 `paths` 不展开通配符；参数被包进 `tool_uses` 列表时会提示改为分别调用；调用了不存在的工具名、但参数恰好只符合一个可用工具时，报错会指出该工具。

- 权限规则选择器为简单 `shell` 命令提供可复用的命令前缀规则，`rm`、`sudo` 等命令也适用。规则匹配整条命令文本，可覆盖多个参数；按 `E` 可自行填写 pattern。

- 侧边栏的 subagent 行显示任务的累计 token 用量，外部 Claude Code worker 还会显示 CLI 上报的成本。计数跨续跑输入与会话恢复保留，任务完成后仍能看到。

### 修复

- Python 文件的语义诊断超时且 Ruff 不可用时，每次编辑结果都会提示超时，并将缓存诊断标为上次已知结果。

- 修复文档站模型选择页通往团队配置示例的链接，中英文页面均可正常跳转。

- 首条消息中键入和粘贴的文本会一并用于提取终端标题；先添加附件时，标题也会使用消息文本。

- 折叠的 JOB RESULT 卡不再把以 ✓、✗ 或 • 开头的输出行渲染成额外的完成勾：`vitepress` 这类自带进度勾的构建工具，输出不会被误读成多个已完成的任务。多任务卡片展开时，每个任务的标题行也会保留，不再被并入上一个任务的输出。

- 长会话里按 Ctrl+G 生成诊断包不再卡住界面：行数直接取卡片写入磁盘时记录的值，不再逐张读回并重渲染，渲染内容也只写入可见窗口。

- WebFetch 在跟随每次 HTTP 重定向前检查权限规则，避免已放行的 URL 将请求转到被拒绝的目标。重定向目标需要确认时会停止获取，除非 YOLO 放宽了该规则；解析后的连接 IP 仍不复检。

- `chord auth clean` 在凭证缺少账户身份字段时，不再把访问令牌作为显示名输出，改用提供方和凭证位置作为标签。

- 上下文摘要卡片把手动触发的模型摘要标为 `MANUAL`，不再显示 `AUTO`；自动模型摘要仍显示 `AUTO`，模型驱动检查点仍显示 `MODEL-DRIVEN`，降级检查点仍显示 `FALLBACK` / `TRUNCATED`。

- `apply_patch` 接受只含上下文行的 update hunk，把它当作锚点校验而不改内容，不再报错。Codex 的语法本来就允许这种 hunk，模型也常先用它固定章节再做后续修改；这类 hunk 仍须匹配当前文件，空的 `@@` hunk 会带着起始行号被拒绝。

- 写入配置时保留符号链接并更新目标文件，也支持最终目标尚不存在的链接链，不再把链接替换成普通文件。

- usage-driven 压缩不再从一条实时用量已回落到压力提醒线之下的请求启动：armed 请求会被撤回，而此前 provider 用量在线附近波动时，同一条请求仍会启动压缩——且外部化提示已被清掉。

- Question 事务尚未收口时，就绪的压缩草稿不再被判为永久失败（删除归档并计入自动压缩断路器）：草稿现在等待下一个 continuation barrier 再应用；Question 持久化失败无法收口时仍会终止本次尝试，但不再计入断路器——根因由触发它的持久化健康路径上报。

- 恢复一次携带图片附件的压缩会话时，压缩事务现在能正确对账。事务指纹改为按写入 transcript 的确切字节计算，与恢复时读回的内容一致；此前的内存内哈希在图片部件被持久化为文件引用后就会失配，这类崩溃窗口内的 manifest 一律被对账为已中止。

- `apply_patch` 卡片现在统一按工具自己报告的相对路径显示文件，并且不再回放被删除的内容。补丁用绝对路径命名目标时（Codex 风格模型常见），头部会直接显示这条绝对路径；被删除文件的 diff 段还会被标成 `M`，因为卡片只认约定写法 `+++ /dev/null`。现在删除的文件只显示一行 `D 路径`，被删行数仍计入头部统计，与 `delete` 工具的卡片一致。多文件补丁的文件名只出现在正文里，头部保留文件数与增删行数，不再重复第一个目标、也不再把同一个文件数打印两次。补丁还在流式接收时，头部的文件数与接收完成后一致：重命名的文件、分成多段修改的同一文件都只算一个。

- 工具卡片把会话工作目录里的文件显示成相对路径，路径经过符号链接时（例如 macOS 上的 `/tmp` 与 `/private/tmp`）也一样。`edit` 卡片不再按 Chord 的启动目录相对化：会话在其他 checkout 里工作时，启动目录里的文件不会再显示得像会话 checkout 里的文件。

- 修复 Codex WebSocket 请求取消或超时后，读取协程尚未启动时偶发的进程崩溃。

- 编辑文件时，省略 `new_string` 或把它设为 `null` 不再删除文本。过去两种写法都会解码成空替换，删掉 `old_string`；现在只有显式空字符串会删除文本，其他缺失值会在文件被改动前拒绝。

- `complete` 现在拒绝同时携带 `result` 和 `result_ref` 的完成请求。工具说明本来就要求二者只提供一个；此前同一份载荷能同时通过两层校验，内联结果还可能先被保存，直到内容不一致才报错。

- 内建工具 schema 不再在顶层携带 `anyOf`。严格 Anthropic 端点会以 `input_schema does not support oneOf, allOf, or anyOf at the top level` 拒绝该工具定义，包含批量 `edit` 工具的请求会全部失败。被移除的结构约束仍由参数说明保证，并在工具执行时校验。

- 权限确认时记住的规则现在会给出真正能止住重复询问的建议。apply_patch 确认会上报拦截本次调用的 write/delete 规则（例如 Move 源路径触发的 delete ask），规则选择器改为默认勾选标注了对应工具的目录规则，而不是一条压不住 ask 的宽泛 apply_patch 规则。headless 客户端可以在 `confirm` 里传 `rule_tool`，把规则装到拦截工具名下。

- 空闲后卸载的 MCP 服务器现在会在下一次请求时重新连接，而不是一直不可用直到重启 Chord；显式关闭仍会终止运行时。

- 恢复或切换会话时显示的卡片不再出现两种底色。标题由多段独立样式拼成，这些样式的重置会清掉卡片背景，于是图标与内边距保留卡片底色，而标题与会话 ID 回落到终端背景，看起来像被切成几块；现在整块内部统一为同一底色。

- 网关因特定参数返回 `400` 或 `422` 时，只要其他模型只是被限流或过载，模型池就能继续重试：恢复轮次和退避等待的时间预算不受模型顺序影响，也不会中断已经开始的接口请求，当前轮仍给每个模型成功机会。整轮全部失败且包含请求缺陷时，Chord 返回该缺陷，不再开始下一轮；所有已尝试模型都报告上下文超长时，则返回并恢复上下文。

- 从双宽字符内部开始或结束拖选时，复制内容不再多带一个首字符或尾字符。复制与高亮使用同一套列偏移，起点或终点落在宽字符内部时，复制范围与高亮范围一致。

- 会话恢复后，排队中的请求与等待中的后台结果不再消失。上一轮还在运行时输入的「下一个请求」会在会话关闭时写入会话历史，强制重启后就能看到这条请求，而不是面对一个空队列、直到下次发送才「回来」；恢复后的输入框会重新投影仍留在队列里的输入，已停止任务的等待结果也会在切换后重建，而不是等到之后某个 mailbox 事件才重新出现。

- 信息面板的 git 区块不再把部分暂存的文件重复计算。同时含有暂存和未暂存内容的文件此前会同时计入暂存（`+`）和改动（`!`）两个数字，两者互相重叠，加总会超过实际涉及的文件数。现在暂存与改动互不重叠：有暂存内容的路径只计为暂存，否则只计为改动；冲突（未合并）路径单独计为冲突（`~`），不再同时推高两个数字。

- 重放到 OpenAI Responses 接口的工具调用参数不再原样上线：历史转换现在套用与其他 provider 相同的净化占位，畸形或空参数——例如导入调用在源 rollout 里记录了被截断的 arguments 字符串——不再让整轮恢复请求被拒。

- OpenAI Responses 接口不再把工具调用参数和思考文本当成 assistant 正文展示。事件路由改为以流 payload 里的事件类型为准，仅在 payload 没有类型时才回退到 SSE 帧标签，因此中转网关改写帧标签也不会把工具参数或思考内容挪进消息正文；指向工具调用条目的文本增量会被丢弃。工具调用本身不受影响，帧标签与 payload 不一致的情况每次请求会在日志里报告一次。

- 以 `[DONE]` 收尾、却始终不发 `finish_reason` 的 Chat Completions 流不再把这次回复留作未分类：网关已经流出的工具调用会保留并执行，只有文本的回复则按中断保留、由本轮带着它继续，不再作为失败的一轮收尾而扣住排队等待的完成后输入。

- 上下文压力提示不再由请求面的字节估算推导。提示、警告及其撤回背后的上下文大小只来自 provider 上报的用量：最近一次响应的用量；该响应未带用量时，用最近一次用量样本校准出的单份冻结估算（模型切换或会话恢复后，作为估算按新预算折算）。没有可用样本时大小读作 0，不越过任何线——大体积粘贴的首条消息不再在任何用量产生之前就触发压力卡；真实遇到 provider 上下文超长报错后的强制压缩不变。

- 导入会话中的工具调用按记录的参数映射到最接近的 Chord 工具，并保留源头记录的内容，导入的卡片与 live 调用一致。Codex `exec` 脚本会解析到它可证明只发起的唯一一次 `tools.exec_command(...)` / `tools.apply_patch(...)` 嵌套调用，映射为 `shell` 或 `apply_patch`，保留命令、工作目录与补丁正文；记成「原文 → 新文」的编辑——OpenCode `edit` 的 `filePath`/`oldString`/`newString`、Codex `edit_file`、Claude 的 `Edit`/`MultiEdit`——导入为 `edit`，参数是 Chord 自己的 `old_string`/`new_string`，卡片渲染出替换本身的 diff；记录为 `*** Begin Patch` 信封的调用落到 `apply_patch`；映射为 `shell` 的 `Bash`/`bash` 调用保留它记录的毫秒 timeout。没有映射的记录——带 query 的 `WebSearch`、`webfetch`、`task`、MCP 工具、控制流、一次发起多个调用的脚本、会话结束时仍在运行的 cell——保留为源头的工具调用，用原名和原参数，不带导入器记账字段；映射后的调用也不附带合成的 description。

- 恢复会话时，历史中只要有一条没有文本的消息，就不会再报 `Missing required parameter: '…output[…].text'`。工具没有输出是合法历史——导入的 Codex `exec` 脚本、Claude 工具结果、OpenCode 工具输出都可能没有输出——但这类消息以空文本块发出去会被 provider 拒绝，导致模型池里每个模型都起不来这一轮。现在导入的空结果会保留为和 live 调用相同的“无输出”文本——按配对调用的工具名与结果状态生成：成功的 shell 调用读作 `(shell completed with no output)`，失败沿用 live 路径的通用错误行，取消沿用它的 `Cancelled` 行——空 assistant 文本块在发送前被标注，一条空结果不再拖垮整轮请求。

- 通用工具卡的折叠行为恢复正常：折叠态只会隐藏一行的卡不再被钉死展开、按 Space 也没有反应，是否钉死不再随终端宽度变化——它和其他通用工具卡一样默认折叠，Space 可以正常收放，只有错误和取消卡保持展开（折叠态正文里已包含全部内容）；没有专属卡片的工具卡折叠时标题行显示第一个参数的首行，而不是只剩一个工具名，和 shell 卡预览多行命令一样，展开后每个参数仍按自己的标签完整展示。

- 修复重试错误面板在 provider 返回原始错误正文时打乱对话框布局的问题。provider 错误消息可能带 CRLF 行尾（例如 HTML 500 错误页）；面板现在先中和控制字符再显示，边框、消息行和剪贴板复制保持完整，不再出现整行被从左侧覆盖的情况。

- 复制或双击会话记录中的文本不再丢字符。助手徽标和摘要行记录的缩进比其前方内容更宽，复制 `ASSISTANT` 会得到 `SSISTANT`、`Tasks` 会得到 `sks`；软换行的代码续行与点击处理使用的是不同列空间，双击会选中相邻单词，三击会截掉行尾。

- 会话记录的鼠标选择现在落在指针所在的单元格。命中测试把终端的零位列当成了 1 基列，双击单词首字符会选中相邻单词、末字符落在单词外，图片点击和交付文件按钮也整体偏移一格。

- 修复 AGENTS 失败任务统计不一致，分别统计已交付、失败与取消的任务。

- 模型将 freeform `apply_patch` 输入包成 JSON 时，预览会显示补丁正文和目标路径，流式接收过程中也能逐步展示；执行与历史回放使用同一份解包后的补丁。

- 修复 Question 工具卡实时更新时显示原始 JSON 的问题，使回执和诊断提示与恢复会话后的显示一致。

- 当前模型不支持图片/PDF 输入时，工具结果中的附件仍保留在会话记录里，切换到支持该输入的模型后依然可见；只有不支持该输入的模型请求会省略附件。

- 新的工具调用开始时，会刷新前面调用已收到的参数，避免短调用一直空白到整批响应结束。多个调用交错输出时，各自保持接收状态，直到对应参数真正结束。

- 本地退出会真正等待当前回合结束，不再因启动时残留的空闲信号而过早返回。

- 当供应商把一次工具调用的开头插在同一条消息的正文片段之间时，同一条回复不再被拆成两张卡片：剩余正文会并回原卡片，而不再出现在工具卡之后的新卡片里。

- 文件预览不再滚过最后一页进入空白填充，Markdown 预览在样式文本后面保留对话框背景，内容区与填充区不再显示成两种底色。

- 当前模型下被隐藏的文件工具不再直接拒绝调用：隐藏的同类工具仍会执行，并在结果中附带一句提示，下次改用可见工具。权限规则仍决定调用本身：拒绝会在执行前拦截，`ask` 规则仍会弹出确认。

- 导入的结果与记录保留源头的内容：剪贴板截图导入为图片附件，而不是把 base64 全文塞进正文；结果从当前 OpenCode 导出结构读取（输出是 `state.content` 数组，失败带 `state.error`）；shell 结果头部记录的非零退出会把结果标为失败；批量或并行 cell 的命令逐行列出；OpenCode 每次编辑附加的 `patch` 台账不再作为文本导入。无法结构化的记录仍作为可读文本导入，标签只说明结构（`[tool call]`、`[tool result]`、`[reasoning]`、`[system entry]`），不再声明是导入来的；重放给模型的转录是同一份文本，用户看到的就是模型看到的。

- 压缩检查点不再把会话的首个请求重复三份。当这条消息本身是约束时，逐字保留的 Original request anchor 就是唯一副本：Standing constraints 与 User Constraints 不再重画截断副本，证据行也改为指向该 anchor，而不是再重复一段 excerpt。已经写下的检查点在请求面同样折叠证据行。

- 用容忍别名代替 schema 拼写发起的 `grep` / `glob` 调用，卡片不再丢掉它的 pattern：标题行改用工具自己的解码器读取参数，写成复数 `patterns` 列表的调用会显示实际搜索的正则交替，单数的 `path`/`glob`/`pattern` 拼写进入选项组，不再在结果到达后只剩下 “4 matches · 1 file”。审计判定为丢弃或缺失的参数仍由诊断渲染负责，与 canonical 字段同时出现的容忍别名会被丢弃、扫描范围只显示一次，`edit` 容忍的 `filePath` 拼写在流式预览中随参数到达即显示路径。

- 在 Insert 模式打开模型池选择器时会切换到 `ime_switch_target`，选中模型池或关闭对话框后恢复原来的输入法。

- 压缩摘要与提取的记忆条目跟随会话语言，非英文会话不再默认产出英文：摘要由模型撰写的各节正文跟随最新用户请求，记忆条目跟随源会话；标题、label 行、文件路径与标识符仍按契约原样保留。

## 0.8.2 - 2026-10-11

### 亮点

- 支持通过独立模型池生成和编辑图片，TUI 展示预览，ACP 与 headless 可交付原图。
- 通过 ACP 接入 Zed 等客户端，各会话独立运行并流式接收工具结果。
- worktree 共享仓库会话和权限规则，支持创建、恢复与安全清理。
- 模型接入使用已验证的离线目录，支持显式绑定网关模型和按需刷新目录。

### 不兼容变更

- 子代理与主代理统一使用全局和模型级压缩阈值，也会采用模型目录建议。请删除 `orchestration.subagent_compact_usage`，Chord 会忽略该键并报告未知字段告警，配置仍会继续加载；改用 `context.compaction.threshold` 或模型定义中的 `compaction.threshold`。阈值为 `0` 时，两类代理都关闭主动压缩，子代理仍可在超长请求错误后恢复，主代理会停止超长请求并提示使用 `/compact`。Haiku 5.5 的目录配方面向小型编程任务和子任务，建议约在 87K token 压缩，为 100K 价格分界留出余量。

- Gemini 原生 `api_url` 统一使用 API 版本根，如 `https://generativelanguage.googleapis.com/v1beta/`，对话和图片模型共享地址。已有原生 Gemini 配置需去掉末尾的 `/models`；模型资源和操作路径由 Chord 自动追加。

- MCP 连接要求协议 `2025-06-18`；协商到其他版本的服务端会被拒绝。旧服务端需先升级再连接。

- Headless 问答改用按 ID 的多题集合与 `action` / `operation_id` 回执协议，状态包含所有可见待答题目与分页的已关闭历史。集成方需同步更新选项 ID、展示/介入与终态处理，并通过 `question_ids` 补齐历史页之外的已知决策。

- TUI 在主视图中使用 `Alt+R` 切换角色，`Shift+Tab` 在输入模式与普通模式中都切换 Agent 视图。`switch_role` 和 `switch_agent` 仍可自定义，建议分别绑定不同按键。

- `compat.reasoning_continuity.preserve_history` 被 `compat.reasoning_continuity.reasoning_replay` 取代：`current_turn`（新的默认值）只保留当前轮的 reasoning，`all` 原样回放已完成轮次（等价原来的 `preserve_history: true`），`none` 连当前轮一起剥离。回放窗口现在覆盖所有 reasoning 载荷，不再局限于明文，因此已完成轮次的 Claude 签名 thinking 块、Responses reasoning items、Gemini thought 签名默认也会被剥离；当前轮（含工具循环）始终原样回传。DeepSeek 的 Chat/Messages 会自动保留完整的 reasoning 历史。其他契约要求完整 assistant 历史的后端用 `reasoning_replay: all` 保留（Kimi K3 / `keep: all`、Qwen `preserve_thinking`、GLM `clear_thinking: false`），模型配置指南的模板已同步设置。保留历史轮 thinking 的 Claude 模型（Opus 4.5+、Sonnet 4.6+）在默认值下还会失去跨轮思考连续性，需要保留就让这些模型用 `all`。旧键不再读取：残留的 `preserve_history` 会由配置加载器报出（`chord doctor config` 也会列出），随后按新默认值生效，迁移需要手动完成。

- 移除 `context.compaction.preset` 配置及 remote 压缩后端。需要模型生成压缩摘要时，统一使用普通模型请求；模型驱动 checkpoint 和运行期降级保持原有行为。被移除的后端返回不透明条目，无法通过 Chord 的文本摘要校验。请删除 `context.compaction` 下残留的 `preset` 键：配置加载器会将它报告为未知字段（`chord doctor config` 也会列出），其余压缩配置照常生效。
- Agent 定义不再读取 `capabilities`、`preferred_tasks`、`write_mode`、`delegation_policy`。这些键从未被强制执行，只是 Delegate 选人列表上的标签。选人意图写进 `description`。角色能不能写文件仍由 `permission` 决定，Delegate 仍会在每个可选项上标 `empty_scope=allowed` 或 `non_empty_scope=required`。现有 agent 文件里残留的这些键会被忽略。
- headless 的 `compaction_status` 事件不再携带 `model_downshift` 触发类型：切换到更小窗口引发的压缩现在以 `usage_driven` 上报，按旧值过滤的集成方请改匹配 `usage_driven`。
- worktree 会话现在按仓库共享：同一仓库的所有 checkout 共用一个 store，在 worktree 里开的会话能在主工作区列出、继续，反过来也一样。旧版本按 checkout 分片写入的会话不会迁移：它们仍留在自己那个 key 下，但 Chord 不再列出、不再恢复，也不会随 worktree 一起清理。
- 点名仓库内路径的权限规则现在对同一仓库的每个 checkout 生效。主工作区里写的 `write src/**: allow`，在 `<worktree>/src/` 下同样允许；也没法写出「只允许某一个 checkout」的规则——Chord 按仓库相对拼写匹配仓库内的路径，绝对路径规则永远匹配不到它们。
- 已经是 PNG 或 JPEG 的图片现在按原字节发给上游，不再先统一转成 JPEG。截图、图表和文字截图因此保留原画质，代价是过去会被重新压缩的图片上传体积变大。原样直传只适用于不需要任何变换的图片：长边超过 2000px、带 EXIF 旋转信息、或超出体积预算的 PNG / JPEG 仍会重新编码。需要转换或缩放的图片仍优先输出 PNG，只有在结果超过体积预算时才退回 JPEG。
- Chat Completions 网关不再按模型名推断原生 thinking 形状：只有 DeepSeek 路由（模型 ID 最后一段是 DeepSeek API 模型名，即 `deepseek`、`deepseek-v4` 及更新版本，或 `deepseek-flash` / `deepseek-pro` / `deepseek-chat` / `deepseek-reasoner`；或者配了 `compat.reasoning_continuity.contract: deepseek`）无需选择器就保留 `thinking: {type}`；网关后面的 Gemini、Claude、GLM、Kimi、Doubao、Qwen 模型必须在 `compat.chat_completions.native_thinking` 里指定形状（`gemini`、`gemini-3`、`anthropic`、`thinking` 或 `qwen`，也接受 `claude`、`kimi` 等家族名）。`auto` 不再是合法取值：配置里有残留时加载器会重置为未设置，对这些模型来说等于不发送该字段，`chord doctor config` 也会报出。没配选择器时，模型的 thinking 配置不会进入 chat 请求体，Gemini 3 模型的 thought signature 也不会回传，网关会以 HTTP 400 拒绝之后的工具调用请求；`native_thinking: gemini-3` 还会启用官方的 `skip_thought_signature_validator` 修复，只声明家族的 `gemini` 不会。开了 thinking 却没配选择器的网关模型，以及没配选择器的 Gemini 3 模型，`chord doctor config` 都会给出警告。要保留原来的转换行为，请在模型或 provider 上补上选择器。Gemini 原生端点上，`gemini-3*` 模型仍会自动启用 thought signature 修复。`compat.reasoning_continuity.contract` 用来显式声明端点契约：`deepseek` 给模型 ID 无法标识后端的别名启用 DeepSeek 回传规则和 `thinking: {type}` 对象，其他平台托管的 DeepSeek 开源权重模型（如 `deepseek-r1-distill-*`、`deepseek-coder-*`、`deepseek-v3`）不会按名字识别（名字含 `distill` 的一律排除），需要时也用它显式开启；`none` 让路由退出模型 ID 隐含的契约，比如模型 ID 是 DeepSeek API 模型名、后端却不是 DeepSeek 的路由（Chat Completions 与 Messages 都适用），或不需要修复的原生 `gemini-3*` 路由。
- 旧版本写下的工具输出省略提示不再被识别为输出文件引用，请求级上下文剪裁可能连同其中的路径一起缩短。已保存的文件本身仍留在磁盘上。
- 旧版本写入的压缩检查点没有「已推翻约束」标签：其中 `~ ` 开头的行会按普通约束读取，检查点标记为已推翻的约束在恢复会话后会重新生效。继续这类会话前先核对恢复出的约束，或者开新会话。
- 模型面的 `lsp` 工具已移除：definition、references、implementation 查询不再提供给模型，提示词里也不再提及。导航请用 `read`、`grep` 和 `glob`。写后诊断不受影响——`write`、`edit`、`apply_patch` 的结果仍会附带 language server 诊断，配置好的 server 仍显示在信息面板里——残留的 `lsp` 权限规则不再匹配任何调用。

### 新功能

- 支持独立图片模型池生成与编辑。Images 接口可配置完整的 `/images/generations` 地址或资源根，Gemini 可配置版本根或匹配型号的 `:generateContent` 完整地址，并自动识别图片模型类型；无法识别的 provider `api_url` 会报配置错误，显式 `base_url` 用于指定图片资源根。优先使用已配置并获准的服务端生图工具；明确未执行的服务端拒绝可切换到内置工具。TUI 在后台加载全部图片缩略图，全屏查看器和会话保留原图，并通过 ACP/headless 交付。
- hosted 工具支持按 provider 限制并发数、请求频率和重试预算，先遍历模型池再重试，并在多次缺少执行回执时短暂冷却目标。
- MCP 工具支持通过 `deferred: true` 与 `tool_search` 按需加载，各 Agent 独立恢复已加载集合，并限制单次发现结果的大小。
- OpenAI Responses 与 Anthropic Messages 搜索可通过绑定端点的显式预授权在主请求内执行，默认关闭；逐调用审批、自定义 hosted 工具和显式工具池继续使用 hosted 桥，结果未知时不自动重放。
- 问题支持先继续独立工作，再等待答案。回答窗口自动弹出，`Esc` 表示拒绝回答。必要确认没有期限；`question_auto_select_timeout` 支持明确的单选默认方案，开始操作后永久停止计时。默认方案不代表授权，`question_timeout` 只限制可选问题。
- 新增 `/memory` 记忆面板，支持搜索、阅读、复制和移除记录，可预览所选或全量整理，撤销最近一次人工变更。
- 发送前可预览图片：单击输入框图片占位符选中整张附件，双击用现有图片查看器预览，关闭后继续编辑同一份草稿。
- 输入框选区支持整段删除，以及输入文字、换行或粘贴文本替换；图片和大段粘贴占位符整块参与编辑，一次撤销即可恢复。
- TUI 新增 `/status`，可在不同终端宽度下查看实时运行信息，支持键盘导航和鼠标操作。
- 内嵌模型目录包含 32 个已验证模型、21 个 preset 绑定，记录公布的限额、模态、价格和模型行为配方。`chord config add` 可接入已记录的官方端点并写入必需的协议设置；自定义 URL 可用 `--catalog` 显式借用模型事实。
- 不必等 Chord 发版即可刷新模型目录：`chord config refresh-catalog` 下载最新发布的目录，`chord config add --refresh-catalog` 在添加模型前刷新。更新的快照整体替换内置目录，下载或校验失败保留原有缓存；`chord doctor config` 显示当前版本和来源。
- 目录刷新同时带来 candidate 条目——社区发现、尚未完整验证的 wire 名——它们会进入 `chord config add` 的建议列表，标注被观察到的 provider 作用域与来源。候选永不填充默认值：采纳意味着把观测值写成你自己的显式配置；同一 wire 名在多个作用域被观察到时并列展示，Chord 不替你挑选。
- 很可能已被更新的已验证模型取代的目录引用现在会以 advisory 形式上报：`chord doctor config` 列出它们及重新绑定 / 保留现状的命令，启动时提示未处理数量，`chord config add <provider>/<model> --keep-current` 可在当前目录版本下确认不再提示。
- 新增 `chord config advise`，查看显式模型设置与已验证目录建议之间的差异。`--accept pin` 采纳建议，`--accept follow-catalog` 移除可安全删除的覆盖项，`--keep-current` 确认保留当前值，`--json` 供脚本读取。
- headless 的 `status_response` 现在带当前工作目录和 worktree generation；会话中切换 checkout 时，订阅 `workdir_changed` 的客户端也会收到推送。
- 新增 `chord config add` 引导式模型接入：不带参数运行时先浏览目录中的托管 preset 及其已验证 wire 模型；也可直接给出 `<provider>/<model>`，再按数字键选择接近的目录模型，无需回车。补齐网关地址和密钥环境变量，选择已有模型池或创建新池，按需配置推理档位与请求体压缩，预览并确认后保存；支持 YAML 锚点与合并，修改共享值不会影响其他引用。取消不改写文件，脚本可用 `--no-interactive`。
- 输入框新增 `Ctrl+Z` 撤销，文本、内联粘贴、附件及光标一同恢复，保留有界的编辑历史；可通过 `insert_undo` 自定义快捷键。
- Headless `send` 可带 `request_id` 获取消费回执（`handled`、`queued`、`started` 或 `rejected`），用于区分本地命令、排队和实际开始的任务；回执不受事件订阅过滤。
- 使用托管 preset（`openai`、`anthropic`、`gemini`、`codex`）的 provider 现在把 preset 解析为已核验的端点契约：`type`、`api_url`、`auth_scheme` 只在留空处填充，与契约冲突的取值会被判为配置错误。内置目录还会补充你未声明的模型事实——context/input/output 限额与 reasoning 档位——覆盖显式定义的模型，以及被模型池引用但从未定义的模型；显式 null 清空的块保持清空。 无 preset 的自定义端点可显式绑定目录模型，继承限额、模态和压缩建议；协议相同时还继承行为配方、推理档位及 Responses 字段发送规则。
- 在 `auth.yaml` 中完全没有声明凭据来源的 provider，现在会回退到其 preset 的默认环境变量（`OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`GEMINI_API_KEY`）。已有声明但当前不可用的来源仍视为已声明，不会触发回退。
- `chord doctor config` 现在还会加载有效配置，把无法解析的模型池引用（provider 或 model 不存在、`@variant` 未定义）作为问题上报并以状态码 2 退出；解析类问题仍归属到各自的文件。 启动提示复用同一份诊断，结构错误会阻止使用相关模型池，未选中的次要池不影响启动。
- 首次配置的 Codex OAuth 模型池包含 GPT-6.1 Sol、GPT-6 Astra、GPT-6 Sol、GPT-6 Luna 和 GPT-5.6 系列，默认优先使用 GPT-6.1 Sol，限额由模型目录提供。OpenAI Responses 的 API key 配置也默认填写 GPT-6.1 Sol；已有配置保持不变。
- 工具确认框里显示的操作项支持点击，鼠标操作与对应按键使用相同的行为和安全限制。
- 新增 `chord acp`，通过 stdio 接入 Zed 等 ACP 客户端，流式回传回答、思考、工具结果与文件 diff。一个进程支持多个独立会话，`--max-sessions` 控制上限（默认 8），`session/close` 释放会话。权限确认尚未接通，需要审批的工具会等待 Chord 的确认超时。详见 [ACP Agent 模式](./docs/acp_CN.md)。
- 新增 `chord sessions project [<session-id>]`，将已落盘会话导出为只读的逐 turn JSONL 事实，包含 turn 边界、工具结果、文件变更和压缩边界。`--session-dir` 可直接指定目录，`--out` 拒绝会话内路径及指向会话文件的硬链接，`--max-bytes` 可调整默认 256 KiB 的输出上限。
- headless 客户端可以订阅 `question_resolved` 推送。每个已发布的问题只会关闭一次，`reason` 为 `answered`、`defaulted`、`declined`、`no_response`、`superseded`、`cancelled` 或 `error`，集成方据此清掉待决问题，也能区分超时、被替代和用户选择。
- 文档新增[按工作选模型](./docs/model-choice_CN.md)：先看你已经在付的能不能进 Chord，再按预算和角色分模型。配方页和示例页仍填当前旗舰，方便把字段写全。
- headless 控制面新增三个可订阅推送：`session_switched` 在进程不重启、直接换会话时（执行 handoff plan、`/resume <id>`、`/new`）广播新的 `session_id`，`status_response.session_id` 也改成跟当前实际会话，不再停在启动快照上；`background_result` 推送后台任务结束后的持久结果（`session_id`、`target_agent_id`、`message_index`、`content`），回合 `idle` 之后才落盘的 JOB RESULT 输出只走这个通道；`context_notice` 转发持久的上下文压力提醒（`session_id`、`level`、`message`、`message_index`），这类提醒在 headless 没有别的通道。
- 新增 `compat.forced_tool_choice.auto_only` 选项：只支持 `tool_choice: "auto"` 的后端，遇到 `required`、`none` 或指名工具都会拒掉，打开它就把所有非 `auto` 的选择降级为后端默认。provider 层设置、按模型覆盖；显式写 `auto` 的请求照常发送。
- headless 状态事件与 `status_response` 带单调递增的 `seq`，每个进程单独计数。状态变化即使没有对应的订阅事件也会更新版本，推送按版本顺序到达，客户端可忽略旧快照并保留一次性公告。
- provider 新增 `stream_total_timeout`（秒）按墙钟给单条流设上限，从响应体开始读取时计时，也包括 Codex Responses WebSocket 读等待。`0` / 省略保持现在的行为，即不设上限——持续产出数据的流只是慢、并非故障，仍只由 `stream_idle_timeout` 约束——所以需要显式配置才生效。它用于覆盖 idle 超时兜不住的那种形态：每次到达都足以重置 idle 计时器、但永不结束的滴流式响应。超时后读取以超时错误结束，与别的流超时一样走正常的 key/model 重试路径。
- 后台任务在 TUI 里有了实时的观察面。只要有 job 在 running 或 stopping，右侧信息面板就多出一个 `JOBS` 区，每个 job 一行（标签、耗时，以及行尾可点击的停止入口），子 agent 拉起的 job 也列在里面；终端窄到放不下面板时，状态栏改用可点击的 `1 job` / `2 agents · 1 job` pill，点开是同一份列表的浮层。pill 和行尾 `x` 都只认鼠标，所以 `ctrl+j` 可以在 Normal 模式下不用鼠标打开同一份列表：`j` / `k` 移动选中行，`Enter` 打开该行的确认框。确认框列出 job id、标签、命令、owner、状态、耗时、最后输出时间与最近输出，只有按 `y` 才真的停。这样停掉的 job 会通知它的 owner 是你停的，而不是当成普通失败，也不会再多弹一条 toast。只有后台 job 在跑时，终端标题的 spinner 照样转。
- `delegate` 新增可选的 `result_schema`：一个 JSON Schema 子集（`type`、`required`、`properties`、`items`、`enum`、`description`），声明 worker 交付的结果必须满足什么，`type` 只能取 `object`、`array`、`string`、`integer`、`number`、`boolean`，顶层必须是 `object`。超出子集的 schema 在委派时就被拒绝，而不是被静默忽略；未声明的字段一律放行。worker 调用 `complete` 时，Chord 会校验实际交付的载荷——内联的 `result` 或 `result_ref` 指向的 artifact；不符合的会退回一次让它改正，再次不符合则任务以失败收口，违规诊断写进任务结算，并把这次失败以 `contract` 上报给 owner 与 `on_agent_error` hook。`result_ref` 的内容读不回来时立即失败，因为重试修不好存储侧的问题。不带 schema 的委派行为不变。
- `escalate` 现在必须带 `kind`。`needs_repair` 向 owner 求助并让任务继续运行；`blocked` 则以 worker 给出的原因把任务按失败收口（owner 视图的 **AGENT BLOCKED** 卡片、`risk_alert` mailbox、`on_agent_error` hook 的 `error_kind: blocked`），不再把 worker 泊住等待。同一个任务最多留下两次未获答复的 `needs_repair` 升级，第三次会被拒绝并退回给 worker，同时提示它自己推进或用 `complete` 收口——这才是反复升级同一个阻塞点时真正的收敛手段。owner 答复了那次升级后计数清零，其他投递不清零。
- 新增 `chord doctor skills` 命令：解释配好的 skill 为什么到不了模型——逐个给出完整性、加载、`builder` ruleset 可见性、已声明资源健康度，支持 `--json` 和 `--strict`。skill 可在可选的 frontmatter 字段 `resources` 里声明它依赖的文件（相对 skill 根目录的路径）；缺资源不会隐藏 skill，而是以告警块出现在 `skill` 工具输出里，TUI 卡片上也有标记。
- worktree 会话的身份在会汇报它的界面上保持一致：继承托管 checkout 的 worker 会在完成回报里写明它实际工作的 worktree、分支与基线；状态栏跟随 agent 实际所在的 checkout——恢复记录在托管 checkout 里的会话会立刻更新，不用等下一次恢复；托管的 checkout 显示为 `repo · checkout` 而不是缩略路径，完整路径仍在信息面板的 `Worktree Path` 里。`chord worktree` 命令要求 `PATH` 里有 `git`，缺 git 时直接说明缺的是 git 二进制，而不是报成仓库错误。
- 新增 `worktree.root` 选项，可把 worktree 建到仓库内（`root: .chord/worktrees`），不再只能放在 state 目录下、仓库之外。root 落在仓库内时，Chord 会保留一个自忽略的 `.gitignore`，这些 checkout 不会出现在 `git status` 里，chord 自己的 grep/glob 也会跳过该 root。
- 新增 `.worktreeinclude` 文件（gitignore 语法，默认 `.env*`），用来列出要复制进每个新 worktree 的被忽略文件——本地 env、机器相关配置等。已被跟踪的文件绝不覆盖。
- 新增 flag `--reset-branch`：复用没有任何 worktree 检出的遗留 worktree 分支，不再直接失败。
- 删除 checkout 现在会在仍有 Chord 会话正在用它时拒绝。`chord worktree remove` 与 `chord worktree finish` 删除前会检查是否有另一个 Chord 会话仍在该 checkout 里开着。崩溃退出的会话不会挡住删除：会话记录会活得比进程久，因此只有进程仍持有锁的会话才算占用者。占用情况无法确定时按「占用」处理，拒绝删除。
- 新增 skill frontmatter 字段 `disable-model-invocation: true`：声明后该 skill 不进模型目录，`Available Skills` 列表和 `skill` 工具列表里都没有它，模型即使点名也加载不了；你仍可以用 `/skill <name>` 自己加载。某个角色配的技能全是这种时，它连 `skill` 工具都不会注册。TUI 的 SKILLS 面板改为用字形表示模型可见性（`○`/`●` 是模型可加载，`◌` 是只留给显式加载），颜色仍表示加载状态；`chord doctor skills` 的可见性依旧只看 ruleset，因此这类 skill 在那里照样报 `visible`，尽管它从不到达模型。
- 新增 `/skill <name> [args]` 显式加载：Chord 把这行当普通用户消息提交，并在同一回合里把 skill 正文作为 `skill` 工具结果追加进去，模型不用自己决定调用工具就能拿到正文；名字之后的内容替换正文里的 `${CHORD_SKILL_ARGS}`。这行跟着当前聚焦的 Agent，所以子 Agent 也能用同样方式载入技能。TUI 里只敲 `/skill` 则打开选择器，列出当前 Agent 可加载的全部技能（只留给显式加载的排在前面），选中后回填 `/skill <name> ` 供你接着输参数；被 ruleset 拒绝的技能显示为不可用并给出原因，名字不存在则弹 toast 拒绝。这样合成的加载在各处都算一次真实加载：继续会话时恢复，持久压缩把这对消息归档后与重启一样清掉。
- `view_image`、图片附件、剪贴板粘贴以及 MCP 工具返回的图片现在除了 PNG/JPEG 外还接受 WebP、GIF、BMP 和 TIFF。所有图片在送达上游前都会归一化为 PNG 或 JPEG，长边超过 2000px 时缩小（动画 WebP、GIF 和 TIFF 只取首帧）。HEIC、HEIF、AVIF、SVG 会被拒绝并提示先转换。JPEG 带 EXIF `Orientation` 时会把方向烧进像素，不再留给模型自行解读；`view_image` 只要做过缩放，就会在结果里报告原始尺寸与最终尺寸。
- 编辑工具支持一次校验并替换同文件的多处内容。
- `grep` 新增可选参数 `context_lines`（0–20），同时返回每个命中前后的若干行：上下文行写成 `| path-line-text`，与原有的 `path:line:text` 命中行一起输出。相邻命中共用一个窗口；输出预算用尽后，已输出的窗口保持完整，之后的命中只列命中行。
- headless 的 `idle` 与 `status_response` 带 `running_jobs`，指当前会话里仍欠 agent 一条完成通知的后台 job 数。`running_jobs` 大于 0 的 `idle` 后面必然还有事件；被停止但不产生完成通知的 job（模型调用 `job_kill`、SubAgent 停止、切换会话）在发出停止请求时就从计数中移除。
- 新增 `memory.model_pool` 配置：自动项目记忆抽取改走指定的 `model_pools` 条目，不再用主模型池，适用于主模型开着激进推理设置（例如 `effort: max`）导致有界 JSON 答案被截断的场景。该池必须在 `model_pools` 中定义；名字写错会让抽取以指明缺失池名的 setup 失败停止。
- 新增 `web_search` 工具：通过 provider 的 hosted 搜索工具检索网络。默认关闭，需要在支持 hosted 搜索的 Anthropic Messages 或 OpenAI Responses 模型上用 `compat.hosted_tools: [web_search]` 开启。每次搜索另发一条声明 hosted 工具的请求，Chord 返回摘要和编号来源，主对话请求从不声明该工具。可用 `allowed_domains` / `blocked_domains` 过滤。同一个列表还能启用顶层 `hosted_tools` 目录里定义的其他服务端工具：工具的本地工具面与按 provider 类型的原始 wire 声明都写在配置里。详见[配置与认证：Hosted tools](./docs/configuration_CN.md#hosted-tools)。
- 错误面板支持用 `y` 或 `Cmd+C` / `Super+C` 复制全部错误到剪贴板，按新到旧排列，带完整日期，正文不按面板宽度折行。

### 改进

- 大图输入归一化减少临时内存占用，同时保留缩放质量。会话缩略图使用尺寸受限的预览，图片缓存按字节预算淘汰并回收空闲数据。离屏 Kitty 图片在短暂宽限期后释放，可见图片和保存的原图不受影响。全屏预览不再额外保留已读取的原图字节，关闭时释放终端资源。
- 图片工具卡直接展示图片，无需展开结果详情；警告、缩放信息和失败等执行结果仍会显示。
- 问题调查先验证直接原因，证据不足时再扩大范围，不再强制固定步骤数量和报告格式。
- 对话框降低快捷键提示的视觉强调，区分焦点与风险；阅读较长确认内容时，确认和取消入口保持可见。删除会话须明确按 `y` 确认，`Enter` 不执行删除。
- MCP 工具结果会按服务器声明的输出 schema 校验；schema 有问题时附上警告并保留可用输出，不会自动重复调用工具。
- 模型在同一个响应里发起的工具调用，只要声明的资源没有冲突就会并发执行：MCP 调用即使指向同一 server 也可以一起执行，对不同文件的编辑也不再互相排队；同一文件的编辑、workspace 级工具以及存在声明资源冲突的调用仍按响应顺序执行。每个调用都会单独返回结果，模型可以据此判断失败后是否适合重试。
- 侧栏临时出现的 Agent、后台任务和 Todo 现在排在固定的模型、用量、集成与仓库信息之后，不再推动上方内容。聚焦 Agent 时保留其状态图标，聚焦消息卡片时使用不同形状的轨道；错误文字、助手标签和思考正文的对比度提高。
- WebFetch 连续访问同一站点时复用网络连接，应用关闭时释放空闲连接。
- 上下文压缩截取大工具输出的摘要时，只扫描需要保留的文本，减少摘要构建耗时，摘录内容保持一致。
- 大型 Write、Edit 和 Shell 参数流减少了 TUI 的处理与内存分配开销；路径和命令说明在字段完整到达后即可显示。
- TUI 新增 `Ctrl+X`，可停止当前操作并保留会话；模型池选择器支持 `/` 筛选。状态栏用不同图标或动画区分连接、等待、接收、重试、切换 key 与冷却，显示耗时、接收字节数、事件数和倒计时；窄终端先省略事件数，再省略耗时。连接动画每半秒换帧，进度数值每秒更新，其余活动图标保持静态（压缩图标保持每秒切换）；状态变化立即显示。
- 启用 `context.compaction.model_driven` 后，agent 正忙时的 `/compact` 现在也会让模型自己尝试 checkpoint：一条持久的 "COMPACT REQUESTED" 指令在 checkpoint 应用前随每个请求重放，要求模型立刻单独调用 `compact_context`。先完成的一方生效——模型的 checkpoint 替代运行时摘要；运行时摘要先应用后，模型再调用则按新窗口的常规门槛判定；模型侧尝试收口但未应用（被低收益或间隔门槛跳过、失败或取消）时，后台压缩直接重启，不再向模型重复提示。手动指令存续期间，阈值 warning、宽限倒计时和压力提醒不再新注入；已送达的通知照常重放。
- 每次请求只收到当前适用的最高一级上下文压力通知。用量在提醒送达前越过压缩阈值时，直接启动压缩，不再等待宽限倒计时。
- 新写入的项目记忆不再打断当前会话的提示缓存：后台提交会等到缓存本来就要重建的时机才生效（新建或恢复会话、持久压缩、切换工作目录，或系统提示词、工具发生变化），而不是在下一个请求就替换，那样会让服务商把整段对话当作未缓存输入重新读取。配置了 `memory.model_pool` 时，抽取在 agent 工作期间也会运行，新消息不再取消它。
- `compact_context` 支持 `open_issues_complete=true`，声明 `open_issues` 是完整的当前问题清单。此时此前未被重述的未决问题会转入 `## Open Problems` 段内的历史列表，并标注不是当前阻塞项，过期问题不会再把后续工作拉回已经完成的事情上；这些条目仍然可见，也仍可清退。没有这个声明时，省略的问题照旧算当前问题。
- `question` 工具结果和对应的卡片现在会给出每道题的结果——`answered`、`declined`、`no_response`、`superseded` 或 `not_asked`——不再只列选中的答案。这样能分清「没人回答」和「用户明确拒绝」，也能看到一批题里前面没答上之后哪些根本没问。
- 后台任务结果现在会带上耗时；运行中任务安静了多久显示在 `job_list` 和 TUI 的 JOBS 浮层（没输出过时是 `no output 2m00s`，出过输出后是 `quiet 5s`），任务暂时没动静时不用靠轮询猜状态。`job_output(wait: exit)` 也会明确说明这次有上限的等待是超时还是被取消，而任务仍在运行。
- 后台 job 现在管的是命令启动的整个进程组，不只看直接子进程：命令自身退出、但它起的子进程还在跑时，job 保持活跃到子进程也退出，且这些子进程同样受该 job 的 `timeout_ms` 截止、`job_kill` 和会话清理约束。`nohup … &` 不再能靠熬死启动它的那层包装逃出 job；用 `setsid` / `setpgid` 主动脱离进程组的进程仍不在 job 之内。命令这样退出时，前台调用会带着 job 句柄返回，不再阻塞当前回合等这些后代结束，即使 `yield_time_ms: 0` 也一样。只有当命令退出那一刻记录到的某个成员仍在这个组里时，停止才会向它发信号；证明不了时会按「未能确认」报告清理结果，而不是朝可能已被回收的组号发信号。在没有进程组的平台（Windows）上，job 仍以直接进程为界，停止操作会把清理结果标为无法确认，因为命令可能留下的后代进程观察不到。
- `job_list` 默认只列正在运行和正在停止的 job，传 `include_finished: true` 才会带上保留的终态 job；活跃行还会给出截止时间还剩多少。长会话里的活跃 job 不会再被一堆终态条目埋掉。
- 状态栏显示重试与冷却的剩余等待时间：`↻ 45s` 表示距离下一次重试还有 45 秒，`⏸ 33s` 表示所有 API key 仍在冷却。冷却倒计时指向真正能发出请求的时刻，配额重置等长等待按小时显示（`⏸ 2h15m`）；没有已知截止时间时显示已耗时。失败原因在错误面板查看。
- 错误面板现在会记录 key 冷却背后的 API 失败，即使那次失败来自后台调用：记忆抽取或思考翻译造成的失败会由下一个前台请求（agent 的一轮对话或一次上下文压缩）补记，被 Provider 永久判废的凭据（刷新令牌过期、账号失效或停用）也会在下一个前台请求上提示。每条失败只记一次。
- 会话的首个请求等待 `AGENTS.md`、项目 skills 或 MCP server 发现完成时，状态栏显示准备图标与耗时（`✶ 12s`），让等待过程可见。headless 客户端会收到 `type` 为 `preparing` 的 `activity` 事件。
- 只配了一个模型时，等待 key 冷却会一直等到它真正恢复，不再每分钟重启一轮：等待在最早的 key 可用时刻结束。较长的窗口（已确认的配额重置时刻，由 Provider 自己决定，`retry_after_max_s` 并不限制它，该设置只限制 `Retry-After` 提示）一次等完，key 可用后立即发出重试。这段等待期间不会重新探测模型池，因此等待中途新增的凭据要等这次等待结束才会被用上。配了 fallback 模型时仍然至少每分钟重新检查一次模型池——兄弟模型、新加的凭据或刷新后的限流快照都可能让请求更早发出。正在等这类冷却的 worker 也不会再被当成卡住的 agent 上报给它的 owner。
- 只读工具与已识别的只读 shell 命令可一起并行执行。等待后台任务输出不再拖住无关的读文件与检索，各次任务输出请求保留独立的输出窗口。
- 更多查看命令可与读文件工具并行，包括 `grep`、`find`、`jq`、`diff`、`sed -n`、`rg --no-config` 和 Git/GitHub 查询。支持只读管道和命令链；未知选项仍保守处理，权限检查保持不变。
- 在 worktree 里运行的会话同样带上项目上下文：指令（`AGENTS.md`）与项目技能以会话所在的 checkout 为准——分支可以自带一份——checkout 里没有的 gitignore 副本再回落到主工作区。子代理定义与记忆从主工作区读取，因此 worktree 会话的配置与主工作区一致。Chord 自己的状态——记忆、计划、笔记与 worktree 记录——也写在那里，所以从 worktree 会话写出的计划不会随它所在的 checkout 一起消失。`chord --worktree <name> --continue` 以该 worktree 为工作目录继续仓库里最近的会话。
- 继续会话时会切回它当时所在的 checkout：`chord resume <id>`、`chord --resume <id>` 与 `chord --continue` 都会进入会话记录的 worktree，继续时落在 worktree 里也会把它记下来。那个 worktree 已不存在时先给出提示：`chord resume` 回退到主工作区，`--resume` 与 `--continue` 则在启动 chord 时所在的 checkout 里继续。会话选择器会在该会话那一行标出它，不同 checkout 的会话一眼可辨。runtime cache 仍按 checkout 分开。
- `Available Skills` 列表对技能描述的展示上限从 157 字节提高到 1024 字符，中文描述尤其明显：写在旧上限之后的触发条件现在能到达模型，不再被静默丢掉。列表的整体预算同步提高到 8192 字节。列表仍最多显示 32 个技能，但 `skill` 工具的名称列表现在包含全部可见技能，超出上限的技能也能按名称加载。
- 压缩之后或中途恢复之后，续跑提示带上的是运行期掌管的那些任务状态，而不只是摘要模型自己写的内容：最新用户请求（含被 Chord 拒绝的完成）、todo 快照、运行中的后台任务与子 agent、以及结果从未落盘的工具调用都会随请求回来，其中这类调用会明确列为「重试前先核对现状」。续跑注入的文件发生变化时，Chord 在对话当前位置追加新快照；对已观测到提示缓存命中的模型，旧快照保持原位，已缓存的前缀可以继续复用。保留的版本共享有界预算。
- TypeScript 语言服务器自己的消息现在会进日志：Chord 记录 `window/showMessage` 警告，以及 `$/typescriptVersion` 通知里服务器实际加载的 TypeScript 版本和来源。这两类通知以前没有 handler，被 transport 直接丢弃、连日志都不留，于是「服务器退回到另一个编译器」「服务器完全拒绝这个工作区」和「用的就是项目自己的 TypeScript」看起来一模一样。工作区没装依赖、以及锁定 TypeScript 7（不再提供 `lib/tsserver.js`）时都会遇到这种情况；定制文档现在给出两条出路——装工作区依赖，或用 `init_options.tsserver.fallbackPath` 指向仍提供该文件的版本。模型侧的 LSP 指引也写明：工具结果里没有 diagnostics 块，只代表没有诊断被上报，不代表文件已验证。
- Shell 和后台任务输出的内联预览从所有工具结果共用的 50 KB 默认值缩短到 16 KiB，完整文本指向可复用的保存日志，减少重复输出和命令执行。
- 每次请求携带的 `compact_context` 工具定义缩短约 15%；压力下的准备步骤仍由上下文提醒给出。
- 工具 schema 按必填字段的声明顺序列出属性，编辑工具的 `old_string` 在 `new_string` 之前，Write 的 `path` 在 `content` 之前，为模型提供先写源信息、再写替换内容的提示；这不保证模型实际生成参数的顺序。
- 注入的 MEMORY.md 摘要因预算被截断时，末尾会加截断标记，模型可以去读 MEMORY.md 补齐被省略的部分。
- 压缩检查点把被推翻的约束列在明确的「Superseded constraints (no longer in force)」标签下，不再用没有说明的 `~ ` 前缀。
- 系统提示词写明了指令冲突时谁优先：先是安全与权限规则，然后是最新请求，再是 AGENTS.md 这类工作区指令，最后才是内置的默认做法。每次请求携带的系统提示词和工具定义也少了重复规则。
- 仓库上下文行不再挂在首条用户消息上：它现在是会话上下文 `<env>` 块的一部分，并说明分支是何时采集的，因此读取首条用户消息的客户端不会再看到一个没有标记的前缀。
- 运行时 MCP 挂载现在跟随当前选中的模型，不再要求整个备用模型池都接受动态形态：不具备该能力的池成员会收到并入其请求顶层 `tools` 数组的声明，混合池不再迫使选中的目标为本次运行的余下部分重建工具表面。切换模型会为新模型重建顶层工具表面，新模型接受动态声明时继续沿用，而不是把顶层注入固定到会话运行结束；会话恢复或上下文压缩之后，即使切换模型，也会一直使用顶层注入，直到开始新的会话运行。重建后的运行尚未发出首个请求时，现在会跳过顶层工具表面变化的缓存警告，避免在刚切换模型或刚进入空会话时提示并不存在的缓存损失。
- 压缩检查点现在附带有预算上限的工作记录，包含已确认的文件变更、Shell 工具终态、观察到的提交，以及构建时采集的仓库快照。工具失败前已发生的部分变更仍会保留；未启动的调用不会记入，结果未知时明确标注。这些历史快照以更新的工具结果和运行时状态为准。任务笔记保留语义进展、验证细节、决策、阻塞与下一步，无须重复同步机械状态。
- 状态栏开关现在带主题底色块，`LOOP`、`YOLO`、`MEMORY`、`PERSIST-FAIL` 各自显示为一个整体；`YOLO` 用警告色底，降级时的 `MEMORY-FAIL`、`PERSIST-FAIL` 用错误色底。

### 修复

- 工具参数校验失败时，模型也会收到被忽略参数的说明，帮助纠正调用，减少重复无效调用。
- 修复文本含间距组合标记或泰语、老挝语 SARA AM 时，代码块背景、边栏错位和残留色块的问题。
- 修复 `view_image` 工具卡在流式执行和恢复会话后只显示文字、缺少图片的问题。
- GPT-5.6 及之后模型的 Responses 请求会在临时提醒之前保留可复用的缓存断点；工具续跑和重试复用同一 turn metadata，缓存诊断按实际协议边界判断请求变化。
- Responses 请求在新会话首轮及模型切换后携带会话标识，避免校验客户端元数据的网关因缺少字段返回 HTTP 400。明确的客户端契约错误不再触发当前模型的密钥轮转或历史内容重放，也不会冷却密钥，并提示应检查的请求设置。
- 恢复中断的会话时，即使保存恢复后的历史失败，也不再丢弃会话内容：原内容保留，失败会明确报出。
- 修复最大输出可占满整个上下文窗口的模型立即触发自动压缩的问题，小数阈值也会在准确的 token 边界触发。压缩和上下文百分比使用固定模型基数，请求容量保护则单独考虑计划输出预算。
- 自动上下文压缩应用失败后，会话不再失去响应：待发请求会在未压缩的上下文上继续执行，之后按 Enter 或重新输入也能恢复被卡住的 turn，不再被忽略。
- 提问、统计和错误弹窗适应窄终端。长问题和选项支持滚动，答案输入区与操作提示保持可见；快捷键帮助按可用宽度换行。
- 持久化队列满或 headless 输出阻塞时，相应的关闭等待不再无限阻塞。headless 编码或写入失败会停止当前工作，编码后的输出帧上限为 16 MiB。
- Glob 在精确路径匹配和目录遍历时均响应取消。
- 可重试的 Responses 流式错误、WebSocket 错误帧和 HTTP 5xx 响应现在会按合法的 `Retry-After` 提示冷却失败的 key，其他健康 key 和备用模型仍可使用；WebSocket 提示优先于 `resets_in_seconds`。
- Responses 流不再仅凭参数能解析为 JSON 就执行尚未完成的写操作请求，明确标为未完成的工具项也不会执行。只在最终响应中出现的调用会逐项恢复，与流中已完成的调用同时保留；重复调用在执行和历史回放中均只保留一次。调用标识冲突时拒绝解析，避免混用参数。
- MCP 工具发现会读取后续分页，页面失败时保留上次完整目录。工具结果保留结构化 JSON 和嵌入文本、图片资源；链接只作为引用展示，不支持的内容会给出提示，不再静默消失。
- 提问框返回选项时保留自定义回答草稿，小窗口中保持输入框和操作提示可见，长问题支持滚动阅读。帮助说明与确认框、技能选择器的实际操作保持一致。
- 修复并发模型请求时，上下文压力提醒可能读取到不一致模型设置的问题。
- 上下文摘要卡的模式后缀回到徽标内。降级检查点（`FALLBACK` / `TRUNCATED`）过去把模式画在徽标之外，分隔符因此贴着标题，模式也没有徽标底色；现在这类标题的徽标改用警示色，分隔符两侧照常留空。
- 上下文摘要卡片不再把保留的摘录重排成整段散文：引用的 diff、日志或工具输出按代码块渲染，行结构与空行得以保留。checkpoint 的机器可读状态现在按阶段、列表、claim 和证据引用分段展示，不再按普通列表项折行。
- 读文件不再启动语言服务器：服务器在第一次写入匹配文件时才启动，只读浏览大型工作区不会再拉起它。冷启动后的第一次写入可能要等待服务器就绪，服务器仍在启动时会提示诊断不可用。
- 上下文压缩完整保留不超过 8,192 个字符的最新用户请求（含行结构），包括拒绝完成时的反馈；更长的请求会明确提示 agent 从历史归档恢复省略的要求。
- 压缩或超长回复之后的自动续跑，在拒绝完成的反馈比最后一条用户消息更新时，以该反馈为准，不再回到更早的请求。
- Responses 回复会用最终文本修正 TUI 流式输出中的乱码；流中断时也会采用已确认的文本。仅在完成时返回的回复能正常显示，最终文本明确为空时会清除此前的流式内容。ACP 在每次模型响应完成后发送确认正文，避免向无法撤回文字的客户端发送损坏或被撤回的草稿；思考和工具进度仍会流式发送。
- 仅包含拒绝回复的 Responses 流现在能正确保留并显示拒绝文本。
- MCP 工具卡不再默认展开。此前折叠状态下的 `mcp_*` 卡仍会渲染参数与结果，按空格也收不回去；现在 MCP 调用和其他工具卡一样默认折叠。
- 上下文重置或压缩后重新载入的文件现在受模型上下文窗口约束：窗口不超过 8192 token 时最多占窗口的四分之一，低于最小可用片段时直接跳过。过去这类窗口会按固定的 48 KiB 默认额度载入，可能把下一个请求顶出窗口而失败；checkpoint 仍会列出这些文件引用，模型需要时可以自己读取。
- 自定义文档里的 LSP `options` 现在把 gopls 设置放在 `gopls` 键下。这些键名是 `workspace/configuration` 的 section 名，此前文档给出的平铺写法并不会送到 gopls，照它配置的 `staticcheck`、`analyses` 实际不生效，需要改放到 `gopls` 键下。
- 斜杠命令补全在列表变短后会执行当前高亮的那一条。以前继续输入前缀时，选中下标还停在变短前的列表上，下拉高亮的是剩下的最后一行，回车却跑了第一项——通常是 `/resume`，而不是你移过去的那条自定义命令。
- 超过截止时间才到达的答案不再被接受：问题按 `no_response` 关闭，迟到的提交返回错误，不会再让一个已经过期的对话框报告 Chord 并未承认的成功。
- 问题对话框倒计时归零时不再自行决定去留，只等 Chord 通知请求已关闭才消失。排在别的对话框后面、其实已经过期的问题会被丢弃而不是再次弹出，某道题的 `Esc` 或提交也不会误关另一道题。
- headless 下在问题待决时发送新消息，现在会确定地以 `superseded` 关闭该问题：消息先被接纳，随后问题才发出 `question_resolved`（`superseded`）事件，恢复执行的工具无法把你的消息插到一条模型请求之后。
- headless 模式在关闭 stdout 前会排空已发布的事件：客户端关闭 stdin 后，停机期间产生的事件仍会送达，不再丢失会话尾部事件。
- 上下文 checkpoint 重新载入文件时不再跟随指向项目根之外的符号链接：解析到项目外的引用会被跳过，不会把项目外文件注入上下文。
- 对话框浮层不再出现行背景错位：删除会话的 Cancel 操作、规则新增表单里的输入与 Scope/Action 行、handoff 拒绝理由的输入，以及选择类对话框里的多段行，都会留在对话框底色上，不再退回终端默认背景。
- 静默的 LLM 重试不再冒充 headless `error`：它不产生 envelope，也不碰 `last_error` / `idle.last_outcome`，中途重试一次、最后恢复成功的回合仍会报 `completed`，不会卡在 `error` 上。真正失败时照常走后面的非静默错误上报。
- 模型已流出可见输出后才被上下文长度拒绝的尝试，现在会和其他失败尝试一样记入错误面板；此前只写一行日志，流出的内容被撤回后面板里没有任何记录。
- shell 的窄 `allow` 规则现在对命令替换、进程替换和解析不了的引号也要求确认：命令里出现单引号外的 `$(...)`、反引号（双引号里的也算），或任何引号外的 `<(...)` / `>(...)`，以及引号没闭合或结尾是反斜杠时，不再自动命中 `"git *"` 这类具体 `allow` pattern，而是继续匹配后续规则；在同一条命令字符串里执行的函数体，以及任何会改变命令执行方式的赋值——前缀形式的 `PATH=`、`GIT_EXEC_PATH=`，或写在命令前的独立赋值、`export`、`declare`——同样进入匹配内容，都无法借一个能命中的调用点藏下未经审查的命令；按命令本身文本写的规则仍然说话：赋值挤不掉被拒绝的命令，窄 `ask` 也不会落到更宽的 `allow` 上。普通的重定向目标不在此列。
- 前台 shell 命令恰好在回合被取消的同一时刻自然退出时，结果不再被改写成取消：已退出的命令保留真实退出状态、输出与错误，不会被取消提示覆盖。
- 用 `Esc` 中断正在流式输出的回复时，回答不再被拆成两张卡片：中断前模型已经产出的文本会继续落进同一张卡，思考过程的后续增量也留在同一张思考卡，每张卡都等自己生产者的尾部内容到了才收口。
- 上下文 checkpoint 省略掉某个成功工具结果的正文后，恢复出的卡片不再丢掉这次调用的结果：空白或被省略的结果会说明它已被 checkpoint 归档，不再直接打印占位文本；`edit` 卡片在应用后的 diff 被省略时回退显示请求的替换内容，改动过的文件也仍留在侧栏。
- 项目记忆现在只记录你亲口说过、以后会话不靠这台机器的目录布局仍用得上的结论（或当时不问你就进行不下去的事）：模型自己发现、以后还能再发现的事实改为升格建议或直接丢弃，当次提交 SHA 与本机绝对路径不再进入新记录。
- 只读 shell 命令执行中途崩溃，恢复时按「结果未知」处理，不再按「没开始、可安全重试」处理：看起来只读、实际落了副作用的命令，不会被当成没跑过再跑一次。
- 上下文压力通知按阈值各保留一张卡片，恢复会话时也会复用。用量下降或切换模型导致通知不再适用时，撤回通知并取消基于过期压力的压缩请求；之后再次越线可重新提示。
- agent 面板不再在 `delegate` 还在接收参数时先显示一行没有名字的占位：只有委托真正启动了 SubAgent 才会出现该行，失败或被拒的委托不会留下空条目。
- 长会话流式输出期间切走再切回焦点，消息区不再冻结在切换瞬间的旧内容：进行中的思考或回复卡片继续接收增量，面板也继续跟随尾部。
- 取消一轮时，已完成自己这步、只在等 join 子任务的委派方也会一并落终态：取消停掉子任务后，没有其余等待子任务的 owner 现在会标记为 cancelled，而不是一直挂到下次恢复会话才收敛。
- 子 agent 的上下文 checkpoint 连续压缩时不再丢掉之前加载过的技能：checkpoint 原先只按「指令还在上下文中」的技能重建，被上一次压缩归档的技能会在下一次压缩后从列表消失，worker 就无从知道该工作流曾经生效；现在每个 checkpoint 会把上一个 checkpoint 记下的技能名带过来。
- 已加载技能的正文在超过裁剪年龄后不再按普通数据剪裁。技能正文是模型正在执行的流程，且同名技能可能来自多个加载根，因此裁剪后的请求会保留技能的 `<path>` / `<root>` 锚点与正文的章节大纲，完整正文仍可从归档地址读回。跨多轮继续执行的长流程不会再因为摘要成搜索命中或日志形态而丢掉 `references/`、`scripts/` 相对路径所解析的目录。
- 项目记忆的合并整理不再能把你自己说过的结论从索引里删掉：会命中它的 supersede 会被拒绝并给出警告，条目继续保留，与清退、升格路径已有的处理一致。
- 从 `MEMORY.md` 删掉的条目在后续会话重新得出同一条结论时不会复活：重复得出按已知处理，被删除的行不会回到索引，提取进度照常推进。
- 每请求注入的项目记忆摘要按它真正贡献的字节数限长：上限以提醒里实际携带的 JSON 转义文本计量，引号、反斜杠或 HTML 敏感字符密集的摘要不会再注入数倍于预算的内容。
- 项目记忆提取中的一次 panic 不再让后台提取停到会话结束：每轮出队自带 recover 并释放 in-flight 标记，下一次唤醒继续重试。模型返回无法解析的结果时会换模型池里的下一个模型再采样一次，不再直接算作永久失败；只有真正停摆（初始化不可用、`MEMORY.md` 的 managed 区损坏，或这次重采样也失败）才在状态栏显示 `MEMORY-FAIL`，并用一行提示给出原因。标识在下一次成功抽取后就会恢复——其他 Chord 进程针对同一项目完成的抽取也算，不必等本进程自己提交。
- 子代理启动的后台任务在 owner 被 park 后继续运行：此前 park 会顺手停掉它启动的 job，与句柄中「命令继续运行、输出不会丢」的承诺矛盾。任务完成后结果会记进主转录，仍然看得到。
- YOLO 模式下，模型驱动的上下文重置可正常读取状态文件。
- 确定性的 HTTP 失败现在会终止模型池，而不是继续在整个池子上重试：404、405、410、414、415 在任何 provider 上都是终态（网关对已下线的模型开始回 404 时，此前只会静默重试而不会让回合失败），422 按 400 的纪律处理。无法归入更具体分类的 fallback 原因会带上状态码（`http_404`）。
- 后台结果卡片在实时与重建路径上都以持久的 mailbox 行标识为键：重启后新任务复用了旧的 `job-N` id 时，会得到自己的卡片，不再覆写上一次运行中同 id 任务的恢复卡片；同一行的再次投递仍会更新它创建的那张卡。
- 转录重建时仍在运行的 `!` 命令会保留自己的卡片，结束后输出照常落在这张卡上；若期间会话切换替换了该转录，过期结果会被丢弃，而不是写进新会话。
- 对话框浮层现在也在终端最右列前停一格，与状态栏、输入分隔线一致：铺满整行、写到最后一列的对话框会让 Ghostty 等宿主给这一帧多输出一行，cell 级 diff 随后把陈旧的行留到下一次全量重绘才消失。
- 调整终端尺寸后不再留下错位或残留的行：在较窄终端下被折行的行会连同其后的行一起重新同步，先收起后又恢复的行会重绘而不再保留空白残影，此前一个可能使渲染器崩溃的 resize 序列也已修复。
- 请求还在进行时切换模型，现在会等到下一个请求开始才生效：在响应携带的工具调用执行完之前，当前模型和它对应的工具保持不变，像 `apply_patch` 这样的调用照常执行，不会被新选的模型判成不支持。
- 删掉会话的第一条用户消息后，会话列表不再显示已经被删掉的那条 prompt：预览与记录的原始 prompt 会一并清除。
- 中途的 prompt 不会再变成压缩会话的原始 prompt：会话列表与预览继续显示会话开始时的那条 prompt，之后的压缩也一直沿用它。
- 后台任务结果与 agent 间通知现在总会送达空闲的主 agent 并唤醒它开一轮，连续到达多少次都一样。此前「连续的后台完成唤醒之间没有用户输入就限制次数」的上限已移除：它会静默扣住已完成任务的输出和 worker 的通知，要等你恰好再发一条消息才投递，而进程里没有别的通道能送达这些消息。
- 侧边栏和状态栏在请求目标确定后立即显示它，包括备用模型尝试和重试等待；请求结束后显示下一模型，也会提前显示等待生效的模型池切换。模型变体、密钥数量、限流额度和实际服务等级跟随显示目标；上下文用量和警告颜色仍按已生效的模型预算计算。
- 切换到窗口更小的模型（或回退到这类模型）时，不再先等上下文压缩完成再发请求：这一轮在新模型上照常继续，只有 provider 因上下文长度拒绝时，才会把它挂到压缩之后重试。切换还会丢弃上一个窗口的尺寸读数（窗口与分词都可能不同），因此在新模型上拿到响应回报的 usage 之前，不会启动自动压缩；压力通知则可沿用上一模型的 usage 作为估算，按新预算和阈值判断。此前这一轮会被压到压缩应用之后，整段压缩期间 turn 都停在原地，等待中被打断还会连同压缩一起丢掉。
- GPT 的思考摘要里，模型生成的段落标题（`**标题**`）现在独占一行显示，不再粘在前面的文字上；后端把整段摘要压进一个 part、标题彼此紧挨，或把摘要发在另一个流字段上，结果都一样。只有标题、没有正文的片段（有时还跟着一个空 HTML 注释）也不再显示成空的 `Thinking` 卡片。
- 压缩进行中发送的消息不再在会话正文里出现两次：压缩重写先重绘正文时，这条消息会复用已经画出的卡片，不会再追加第二张。
- 后台任务读取（`job_output`）现在会在执行前记入 started 日志，会话中断后恢复时这次读取会被报成「结果未知」，不再当成从未执行过而重放。这里重放会误导：读取已经消费掉 job 的新输出、也认领了它的完成通知，重试只会返回一个空窗口，看起来像一次成功的全新读取，而崩溃时已经取到的输出已经没了。
- 被 Chord 拒绝的完成不再显示成功卡片。`complete` 参数校验失败，或任务已经用完修复机会后才到达的完成，以前会渲染成一张绿色的成功卡，而这次调用在会话正文里写的是完成被拒绝；现在卡片报 error 状态，与正文和 owner 通知里的失败结果一致。
- 直接启动的 stdio MCP 服务器（如 `python3 /path/to/server.py`）在初始化后保持连接并提供工具，直到所属会话关闭或服务器被禁用。
- 落在「消息已被接受、回合尚未开始」这段间隙里的取消现在会被执行，不再被丢弃：消息继续留在会话正文里，它的回合立即以 `cancelled` 收口，不会为此发出模型请求。此前这种取消会被忽略，headless 客户端发完 prompt 立刻取消时，仍会收到完整回复，而 `idle.last_outcome` 已经报成 `cancelled`。
- `chord worktree remove` 与 `chord worktree finish` 不再删除被移除 worktree 的 sessions 与 exports，清理 checkout 不会再把历史一起丢掉。分支默认仍然保留。
- 被拒绝的压缩摘要现在按它实际缺的章节修复：修复提示列出全部必需标题并指出缺了哪些，模型不用猜章节列表，摘要不会因为一次格式不合格就降级成 fallback 或截断版本。校验与修复的日志行也会带上摘要模型、输出长度与缺失的章节。
- 估算输入放不下模型窗口的请求不再发出去换一个上下文超长错误：Chord 在本地拒绝，转而启动压缩或挂到压缩之后重试，走的是 provider 拒绝时的同一条恢复路径。这个判断在会话拿到 provider 报回的 prompt 尺寸后才生效，小窗口配大工具面不会因此陷进无谓的压缩循环。
- 上下文估算不再把图片 base64 数据算作正文 token，改为按张数计入保守额度，避免用量虚高和过早自动压缩。
- 侧边栏的上下文表盘与自动压缩现在只认 provider 对实际发出的请求回报的 usage：新追加的大段工具输出或粘贴的文件不再让显示的用量在两次响应之间继续增长，也不会独自触发压缩。响应没有回报 usage 时，只为该次请求冻结一个估算值，表盘上标为 `≈`；完全没有可用样本的会话仍显示 `0`，也不会据此触发压缩。切换模型时表盘保持上一次读数并标为 `≈`，旧读数不参与新窗口的阈值判断；新响应的用量或缺少用量时的冻结估算才会参与。切换以及切换后失败的请求都不会让表盘归零。恢复会话后的读数同样只供显示，直到新响应更新它。
- 压缩进行中双击状态栏里的工作目录或会话 ID，现在复制的是你点中的那一项。压缩进度 pill 是右侧分组的最左成员，可点击列却按没有它来排布，于是 pill 在场时双击会话 ID 毫无反应，双击可见的路径反而复制了会话 ID；行里没显示出来的成员也不再保留可点击区域。
- DeepSeek 的 Chat 与 Messages 请求保持指定思考强度，并完整回传历史思考；这两类路由默认开启思考（`thinking: {type: enabled}`），effort 为 `none` 或关闭思考时除外；Messages 按 DeepSeek 规则发送思考参数，不再要求 Claude 的思考预算。
- loop 模式自动拒绝 Done 后，下一次请求会带上续跑清单（未完成的 TODO、仍在运行的子代理、继续的原因）；之前模型只能看到拒绝理由。`<blocked>` 标记的说明也统一为「会让 loop 停止」。
- 精确文本编辑接受 `read` 返回的 LF 文本：统一采用 CRLF 或 CR 换行的文件保留原有换行方式；混用换行的文件里，`old_string` 中的每个换行都能匹配任意一种换行符，替换内容沿用被替换片段的换行。
- 工具输出的截断提示现在会给出真实的省略行数和预览保留的行区间。此前提示只统计行数上限掉的行，按字节裁剪的预览可能只报很小的省略数，实际却丢掉了大部分内容：588 行的 diff 提示「27 lines truncated」，实际少了 468 行。预览连一整行都放不下时，提示会说明第一行保留了多少字节（例如 `line 1 truncated to 2000 of 102400 bytes`）。
- `edit` 的 `old_string` 出现多处歧义匹配时，单次编辑、批量编辑和标点容错三条报错路径都会列出命中的行号（最多 12 个，超出显示剩余数量），可以直接在目标位置补充上下文，不必逐个猜测。大文件上定位行号依然很快。
- 匹配位置之前有中文等多字节文本时，标点容错 `edit` 报告的行号不再错位。
- 单独出现的肤色修饰符（U+1F3FB–U+1F3FF，前面是空格或非 emoji 字符）不再把它所在行的后续内容整体右移两列。Chord 此前给这类序列只算一列，终端却推进三列（修饰符本身占两列），导致卡片与面板底色错位、对话框边框和内容偏移；现在宽度计算与终端推进一致。跟在 emoji 基字符后的修饰符（例如 👋🏿）宽度不变。
- 写后 LSP 诊断不再基于过期副本运行：文件被 shell 命令、外部编辑器、另一个 Chord 会话或代码生成器改写后，只要下一次被读取，当前字节就会重新推送给已经打开该文档的语言服务器，server 据此重算诊断（含跨文件诊断）；读取不会打开原本未打开的文档，也不会启动 watcher。
- 语言服务器要求保存通知时（启动时声明或之后动态注册），Chord 写入文件后会发送 `textDocument/didSave`，在保存时重算诊断的 server 也能看到 Chord 的修改。
- 语言服务器启动失败或中途退出、或诊断未在等待窗口内到达时，不再留下看起来像「干净」的空工具结果：每个 server 每种失败的首次发生会在 `write`、`edit`、`apply_patch` 结果里追加一行（`LSP diagnostics unavailable for this edit (gopls: not started); do not treat this edit as verified.`）。诊断等待超时每个会话只提示一次，退出的 server 会自动重启；进程仍在但连接已断开的 server 也一样：文件同步失败时直接说明诊断不可用，不再等待或展示缓存的旧诊断，同时清掉该 server 的诊断，下一次写入时重新启动。仍在启动中的 server 每次写入都会注明，不占用这一行提示。重复失败仍只记日志。
- `apply_patch` 保留文件的换行方式：未改动的行保留原有换行符，只用 CR 换行的文件也能正常打补丁；混用换行的文件中，新增行沿用所替换或紧邻那一行的换行符，不再因为文件里出现过一处 CRLF 就把整个文件改成 CRLF。
- 边界上下文缩减按当前 provider/model 的价格和请求实际使用的缓存 TTL 计算前缀重写代价。模型没有价格时沿用缺省假设，不借用其他 provider 的价格。摊销周期采用固定 30 次请求的有界假设，不根据历史请求次数外推；新追加的内容不计入重写代价，checkpoint 已排队或正在运行时暂缓有缓存代价的重写。
- 压缩检查点不再提示模型重载它无法加载的技能。记录中当前模型面目录未暴露的名字——手动加载专用、被 ruleset 拒绝或已离开目录——单独列在自己的标签下，指向历史归档和用户重新加载，而不是让执行路径必然拒绝的 `skill` 调用；仅当仍有可加载的名字时才保留重载提示，子代理检查点也用单独一行标注这类名字。
- 排在并发批次后面的工具调用在入队时会立即显示排队状态图标。此前卡片会一直显示待处理图标，已展开的卡片也会保留展开内容，直到点击卡片等无关操作触发重绘。
- 取消当前轮后 agent 保持空闲：仍在等待投递的后台结果不再自动开启新一轮，按 `Esc` 会真正停下，而不会立刻重发同一条请求；这些结果会在你的下一次输入时一并投递。

## 0.8.1 - 2026-09-16

### 亮点

- 后台任务收进 `shell`：超出前台预算的命令会自动提升为后台 job，由 `job_output`、`job_list`、`job_kill` 管理；`spawn`、`spawn_status`、`spawn_stop` 已移除。
- 时间参数改名并统一单位：`timeout_ms` 与 `yield_time_ms` 按毫秒计，前台 `shell` 默认 90 秒后转后台、硬超时 10 分钟。
- 模型驱动的上下文 checkpoint 会跨 reset 保留有界的已完成工作记录，长会话因 reset 丢掉的进展更少。
- 上下文压缩不再清空输入框，工具卡片在转录重建后也保持原本的展开/折叠状态。

### 不兼容变更

- `spawn` / `spawn_status` / `spawn_stop` 三个工具已移除，后台进程改由 `shell` 统一承担。把引用 `spawn*` 的 `permission:` 规则、hook `tools:` 过滤和 skill `allowed_tools` 列表迁移到新工具名：用 `shell` 加 `run_in_background: true` 启动后台任务，再用新增的 `job_output`、`job_list`、`job_kill` 管理。原来的 `spawn` 权限规则不再匹配任何工具。

- 超时默认值也有变化：前台 `shell` 现在默认 90 秒后转入后台、`timeout_ms` 默认 10 分钟；而显式 `run_in_background: true` 且不传 `timeout_ms` 的 job 没有硬截止（与旧 `spawn` 的默认一致），传 `timeout_ms: 0` 只是把这一点写得更明确。这个参数同时改了名字和单位：`timeout` 以秒计（最大 600，默认 30），`timeout_ms` 以毫秒计（前台最大 600000，`run_in_background: true` 时最大 21600000；前台默认 600000）。未知参数会被忽略而不是报错，所以仍然传 `timeout: 60` 的调用不会失败——它会退回默认值，而不是原本想要的那 60 秒。请把所有 `timeout: N` 迁移为 `timeout_ms: N * 1000`。job 句柄和完成通知只在实际存在截止时才写出它。

- `web_fetch` 的 `timeout` 参数改名为 `timeout_ms`，单位也从秒改为毫秒：旧参数以秒计（默认 30，最大 120），新参数以毫秒计（默认 30000，上限 120000）。请把所有 `timeout: N` 迁移为 `timeout_ms: N * 1000`；未知参数会被忽略而不是报错，所以仍然传 `timeout: 30` 的调用不会失败，只会退回 30 秒默认值。

### 新功能

- `shell` 现在也能承担后台任务，长命令不必再阻塞当前回合。前台命令超过预算（`yield_time_ms`，默认 90 秒）会自动转成后台 job：输出会保留，job 结束时发通知唤醒 agent，它可以先做别的事，或结束回合并由完成通知叫醒。`run_in_background: true` 立即启动后台任务而不等待，`timeout_ms: 0` 启动无硬截止的服务型命令。前台命令的 `timeout_ms` 仍最多 10 分钟，`run_in_background: true` 时最多可设 6 小时。
- 新增 `job_output`、`job_list`、`job_kill` 三个工具管理后台任务。`job_output` 只返回自上次读取以来的新增输出，可用 `wait` 选择是否阻塞（`none` / `output` / `exit`），每次等待由 runtime 限制，慢任务不会占住回合，等待超时也不会杀掉 job；连续多次读取都没有新输出会被视为轮询——先提示、后拒绝，返回给模型的输出也会去掉终端转义序列。`job_list` 列出你可读取或停止的 job（你自己的、主 agent 的，以及你的直接 owner 启动的），`job_kill` 停止任务且不产生完成通知。折叠后的 `job_output` 卡片会在标题行写出这次读取的结果（`job_output job-8 · 2 new lines`，没有新输出时是 `· no new output`），折叠的 `job_kill` 卡片则显示 `job_kill job-64 · Stop requested`，状态不必展开就能看到。
- 连续的后台完成唤醒之间没有用户输入时最多 3 次，超过后新的完成结果要等下一条用户消息才会投递。
- 模型挂在把请求转成原生 API 的 Chat Completions 网关后面时，其 `thinking.*` 配置会按该 API 自己的形状发送：Gemini 用 `extra_body.google.thinking_config`，Claude 用 `thinking: {type, budget_tokens}`，DeepSeek / GLM / Kimi K2.x / Doubao 用 `thinking: {type}`，Qwen 用 `enable_thinking`。形状按模型名推断、无需配置，同一份模板既能在网关后面生效，也能直接连模型的原生端点；模型名看不出上游时可用 `compat.chat_completions.native_thinking` 指定形状，对拒绝未知请求体字段的端点也可用它关闭。不属于这些家族的模型仍用 `compat.request_overrides.body.thinking`。
- 网关把 Chat Completions 请求转给带思考能力的模型时，现在能跨工具轮次保留该模型的原生思考状态，并回放给产出它的后端家族——不再因为线路变化就被剥掉。Gemini 的 thought signature 放在该步第一条工具调用的 `extra_content.google.thought_signature` 里，Claude 的思考块放在消息级 `thinking_blocks` 里；同一份签名换个 provider、换条线路（Messages、原生 API）续聊都能继续用，落到别的家族时则剥掉，而不是发送后端校验不了的 blob。状态缺失时会修复而不是必然失败：Gemini 3 的函数调用历史缺签名时补上官方文档给出的 `skip_thought_signature_validator` 占位值，Claude 线路当前回合已经没有可回放思考块时该请求不带 reasoning 控制字段。

### 改进

- 模型驱动压缩会在容量限制内跨轮保留已完成工作，并支持显式清退已解决问题和被替代的决定。工具参数中的证据引用不必重复填写，结论、证据和有效状态也合并展示，减少重复内容。
- 缺少分类的归档证据不再能支撑 `observed` 结论；需要重新获取带分类的证据，或如实标为推断、未验证。仅有来源引用不代表结论已经得到证实。

- 模型驱动的上下文管理不再因为 TODO 全部结束就引导模型请求 checkpoint。模型会先检查剩余工作；只剩最终汇报时直接回复，避免在任务收尾时执行不必要的上下文重置。
- checkpoint 只是续接边界，不是任务完成信号：应用它不会结束当前回合，重置期间收到的新用户输入与后台结果由续接侧继续处理，不会丢掉。
- 与上次已应用的 checkpoint 参数与运行状态完全一致、且之后没有任何新工作或新输入的模型驱动 checkpoint 请求会被跳过——同请求的重试与上下文提醒不算新进展；一旦出现新输入或新工作，请求重新进入评估。
- 模型驱动 checkpoint 的 `evidence_refs` 或 `claim_evidence` 引用了运行时解析不了的证据 ID 时，拒绝报错会当场列出本上下文可解析的 ID（前 8 个），与 observed claim 的报错对齐：续接侧可以直接从列表里引用或省掉该引用，而不是再凭记忆编一个 `ev-` 格式的 ID。
- 主代理和子代理的共享指引明确区分外部数据与任务指令，涵盖文件、网页、图片、命令输出及 MCP 说明和结果。即使没有开启模型驱动压缩，这些规则也会生效；实际工具执行仍由权限系统把关。
- 工具卡片不再共用同一套折叠规则。`write`、`edit`、`apply_patch`、`todo_write`、`handoff` 现在和 `delete`、各类报告卡一样恒展开：正文本身（diff、todo 列表、计划路径）是模型产出的内容，因此不再显示 `▸` / `▾` 标记，`Space`、`Enter`、`o` 对它们不生效。`read`、`grep`、`glob`、`shell`、`cancel` 和通用工具调用默认收起，保留折叠开关。展开后也不会多出正文的卡片（收起时已经完全显示正文），同样不带标记、不能折叠；折叠的 `shell` 与 `job_list` 卡片把后台 job 句柄与任务数量标在标题行（`shell … · job-8`、`job_list · 3 jobs`）。
- 工具卡正文不再重画 runtime 追加的参数提示：`Note: ignored unrecognized parameter(s): …` 此前混在命令输出或文件内容里，读起来像工具自己的结果。被忽略的参数在标题行已经用 `ignored args.offset=10` 这类标注写明，复制和导出的文本仍保留提示原文。runtime 开始把提示随结果一并保存之前记录的会话，正文仍会重复这一行：标题行标注来自参数审计，更早的记录本来就有，而正文只会移除结果中确实记录过的提示。
- `lsp` 卡片把命中数量摘要放在标题行（`lsp find references internal/tools/jobs_registry.go:771:6 · 7 references · 4 files`），与 `grep`、`glob` 一致，折叠时只占一行，展开后只显示位置列表。宽度不足时优先保住数量摘要、先让位置让位，和搜索卡片先丢参数、后丢命中数的规则相同。
- 折叠的 `cancel` 卡片把状态放在标题行，`cancel #7 · Stopped (workflow changed)`，不再为它多花一行 `↳ Stopped`；`notify` 返回结构化 handle 时状态也不再出现两次，只保留 `Result` 区块的 `status:` 字段，与已取消任务展开卡片的行为一致。
- 结束的后台 `shell` 任务改用折叠的 `JOB RESULT` 卡片：默认每个 job 只保留标题行，只有失败、取消或耗时等标题行表达不了的状态才会再占一行；展开后显示完整的命令、状态与输出。
- 耗时显示统一成同一种写法：不足一分钟按秒（`45s`），超过一分钟给秒补零（`3m05s`），超过一小时改用小时（`1h02m03s`）。工具卡片、状态栏、agent 侧边栏、`job_list` 表格、结束的后台任务 `JOB RESULT` 行，以及侧边栏 TIME 分区都用同一套写法——62 分钟的时长不会再一处写 `62m03s`、另一处写 `1h2m3s`。工具卡片与 `JOB RESULT` 行用 `⏱` 标记时长；状态栏与 agent 侧边栏保留表示活动本身的图标（工具调用执行中是 `⚙`），时长写在其后。
- 运行期通知卡可折叠成徽标行：`LOOP NOTICE` / `LOOP CONTINUE`、`REPLY RESUMED` 和上下文压力卡片（`CONTEXT PRESSURE`、`COMPACT WARNING`、`COMPACT IMMINENT`）默认收起，只显示 `LOOP CONTINUE #2 ▸` 这样的徽标行，按 `Space`、`Enter` 或 `o` 展开全文。通用 `NOTICE` 默认展开，因为它承载命令回复（`/role status`、`/models status`、`/mcp status`）和运行期诊断，需要时可折叠成同样的徽标行。正文本身只有一行时不再显示标记，也不能折叠；子代理回报卡继续完整显示消息原文。
- 新增 `compat.chat_completions.keep_reasoning_effort` 选项：回放的 assistant tool call 不带 `reasoning_content` 时，仍在本回合全程保留 `reasoning_effort` 和 reasoning 请求覆盖项。对接受 reasoning 控制、但没有 reasoning 回放契约的端点（例如走 Chat Completions 线路的 Grok），按请求设置的 effort 现在能在多请求回合里全程生效，而不是只作用于第一个请求。
- setup wizard 为 Gemini 端点生成的起始模型从 `gemini-3.5-flash` 换成 `gemini-3.8-flash`（1M 上下文、最大 64K 输出）。
- 模型驱动的上下文重置现在会重新载入 `compact_context` `state_files` 所列文件（以及 checkpoint 关键文件）的有界开头，续接的上下文因此直接拿到真正承载恢复状态的笔记与计划文档，而不只是它们的路径。只有在 `read` 权限规则当前解析为 `allow` 时路径才会被重新载入（`ask` 规则绝不会被静默放行），因此重置既不会扩大模型本就能触达的范围，也不会打开它无权读取的文件。恢复会话后行为不变：门禁看的是当前生效的权限规则，而不是本会话的读取历史，所以已归档 checkpoint 的文件依旧能回来。可载入范围为 `.chord/notes/` 与 `.chord/plans/`；memory 记录、会话归档与 trace 仍被过滤。`state_files` 为空依然合法。
- 压缩检查点的证据清单不再收录同工具后来已在相同目标上成功的失败：只有后续成功覆盖了失败调用的全部目标路径，旧失败才不再是当前阻塞，不再占用证据清单名额——`[Context Evidence]` 里呈现给续接上下文的失败样本因此集中在仍然没解决的问题上；效果无法归因到路径的成功调用不会退掉任何失败。
- 兜底生成的压缩快照不再在 Todo State 分组里复述最新用户请求：请求原文已由同一份快照上方的 Current User Request 承载，锚点文本只写一次。
- 部分应用的 `apply_patch` 卡片逐文件标出状态：已落盘的分组在 diff 段头带 `✓`，`Not applied:` 里的每一项带 `✗`；失败态不再打印没有状态的 `Targets:` 列表，哪些文件已改、哪些失败由这两个标记直接说明。
- 共享指引现在要求证据能区分正确结果和看似合理的错误结果。把关键结论当成定论之前，先检查同一批证据是否也符合另一种会改变结论的解释；如果符合，就找最小的区分性检查，或把结论收窄到证据支持的范围。这条规则按任务伸缩：实现与缺陷修复要核对需求要求的行为，而不只是最终输出；调查先分清观察到的事实与推断；代码审查先确认可复现的路径和周边防护；方案分析先说明目标与约束，不会把读代码、看测试和翻历史当成必须构建或跑测试。指引还要求：当歧义会改变结论时，区分明确要求、已观察到的事实和自己的假设；在某个假设下得到的测试、分析或自查结果，不能反过来证明该假设本身。
- macOS 上读取剪贴板图片/PDF 附件（`Ctrl+V` / `Alt+V`）改由短生命周期的 `osascript` 进程完成，Chord 主进程不再加载剪贴板框架的 AppKit——只要链接它，每个会话都要多占约 7 MB 常驻内存，用不用都一样。不需要额外安装：读取脚本内置于 `chord`，调用的是系统自带的 `osascript`；读取一结束该进程就退出，内存随之回收。
- 未显式设置 `GOGC` 时，Chord 现在把 GC 目标定为 `GOGC=50`，TUI 与 `chord headless` 都一样：堆不再一路涨向默认目标，200 条消息的会话大约小 6 MB（51.5 MB → 45.6 MB），空会话大约小 2 MB。显式设置的 `GOGC` 仍然优先，`GOMEMLIMIT` 原样交给 Go runtime——容器内存上限的配合方式见[环境变量：内存调优](./docs/environment_CN.md#内存调优gc)。
- 切换到另一个模型的 fallback 一开始就提示，写明失败原因（超时、5xx、上下文超限等分类结果）和目标模型，不再等到新模型吐出头一个 token 才提示——那可能已经是几十秒之后，中间还夹着换 key 和冷却等待。等待新模型期间，状态栏会持续显示目标、原因和已等待时长。始终停留在所选模型上的重试（换 key、同目标退避）仍然只在错误面板里静默记录。
- 屏幕网格的单元格从 112 字节缩到 48 字节：空会话的堆内使用内存约少 3 MB（10.7 MB → 7.6 MB），200 条消息的会话约少 3.5 MB（17.0 MB → 13.6 MB），都是 50×200 终端下的实测值。渲染结果没变——录下的帧逐字节一致，各渲染路径的分配对象数也和改动前相同。

### 修复

- 描述当前限制、顺便说明期望行为的功能请求不再触发 bug 调查工作流。英文的分析词与问题词改为按词边界匹配，而不是裸子串匹配：像 `correctly` 这样的形容词不再冒充分析意图 `correct`，把无关请求误路由到故障调查；匹配仍需覆盖的常见词形变化改为显式列出，最弱的 `correct` 关键词直接移除。调查提纲因此只会出现在真正的调查请求上。
- 受限角色的工具指引不再要求调用不可用的搜索、编辑或协调工具。子代理没有升级或通知工具时，会统一收到「在回复中说明阻塞、不要冒充完成」的指引；循环模式也统一允许在无法运行验证时说明原因后收尾。
- MCP 工具清单明确描述当前角色可用的集成，而不是所有已连接服务器。服务器名或工具列表错误中的 Markdown、换行不再破坏清单结构。
- 多文件 `apply_patch` 的流式预览不再丢失语法高亮：补丁出现第二个文件（或改名/移动）后，预览会退化成纯文本，直到调用结束、卡片重绘 diff 才恢复。
- 上下文压缩不再清空输入框：已粘贴的图片或文件、排队中的消息以及各 agent 的草稿都会在压缩后的重建中保留。
- 上下文压缩后，工具卡片不再自己改变展开/折叠状态。压缩会用摘要卡片替换被归档的历史头部，让后续每行前移；此前的重建按位置把新卡片对应到旧卡片，卡片因此可能继承其他卡片的折叠状态——例如本应展开的 Edit 结果变成折叠。现在按卡片自身身份匹配，整份历史被替换时也不会再沿用上一份的状态。
- 空输入框按 `Up` 只回填用户消息：上下文压缩后不再把摘要正文填进输入框，从用户消息卡 fork 也不会再带入摘要。
- 编辑压缩会话末尾的用户消息时，不再把压缩 checkpoint 记成该会话的首条消息。checkpoint 会保持摘要标记，会话列表与预览继续显示原始 prompt，而不是摘要正文。
- `/role status` 与 `/models status` 的报告现在每项一行，不再被卡片的 Markdown 渲染器合并成一个折行段落。
- 运行 `/mcp`、`/mcp status`、`/mcp enable` / `/mcp disable` 不再在会话里留下一张回显命令的 `USER` 卡片，它们和其余本地斜杠命令一样，不启动回合就能给出结果。
- 本地 shell 命令的输出超过捕获上限时保留最新的内容，与 `shell` 工具保留的尾部一致：TUI 的 `!` 命令与 headless 本地 shell 此前都在到达上限后停止接收、把后面的输出全部丢掉，于是长命令末尾的失败信息（最该看的那部分）反而被丢掉。
- `!` 命令或 headless `local_shell` 命令 daemon 化的进程持有输出管道时，不再让调用方永久挂起：超时会终止整个进程组，管道排水也有上界，命令总能带着 shell 自身的退出状态返回。
- 上下文 checkpoint 声明的证据引用，对下一个 checkpoint 仍然可解析。checkpoint 现在会重新渲染它列出的每个 ID，并带上运行时解析出的类别与有效性，即使该 ID 没有摘录留在这次 checkpoint 的证据段落里——引用当前可见 checkpoint 里 ID 的 `compact_context` 调用因此不再被判为未知引用。被后续已接受调用取代的 `compact_context` 拒绝也不再随新 checkpoint 回到上下文，重置后不会马上冒出一张报错卡片。
- 后台结果在历史重建后再次投递时，会继续更新已有的卡片而不是追加一张重复卡片，与实时路径按持久身份匹配重复投递的行为保持一致。
- 模型驱动的 checkpoint 不再丢掉当前回合里失败的工具调用。重置会归档整个 head，此前被拒绝的调用（例如 runtime 驳回的 `compact_context` 请求）只留在 checkpoint 内的摘录里：错误卡片从会话中消失，对该代做 fork 时也不再回放这次失败。现在本回合内最新几组失败批次会作为真实记录保留在 checkpoint 卡片之后；更早的失败只留在归档和 checkpoint 的证据包里。只有失败本身保留原文：同批里顺带成功的结果会换成 `[result elided by checkpoint: N bytes]` 标记，附件也不会被带回新上下文，保留失败因此不会把 checkpoint 刚回收的上下文重新占掉。
- `apply_patch` 与 `edit` 的最近匹配提示不再把「只是更短」的行说成空行，报出的 rune 偏移也改成 1 基，与同一句里的行号一致。
- 侧边栏用量区不再显示无意义的不足 1% 比例后缀：`Bytes` 行在请求级上下文剪裁节省不足 1% 时隐藏 `(↓0%)`，`Cache R` 的占比同样要达到 1% 才显示；此前都只显示原始数值。
- 状态栏与输入分隔线不再写到终端最右一列。写入该列会让 Ghostty 等宿主给这一帧多加一行，而 cell 级 diff 只重画它认为变化的格子，于是在窄终端上空的 `/resume` 菜单可能留下一行重复的状态栏或半截对话框边框，直到调整窗口大小触发全量重绘才消失；空的 `/resume` 菜单现在也会直接进入空态，不再先闪一帧 `Loading sessions...`。
- 关闭 `/` 命令补全或 `@` 文件补全列表后，消息区左下角不再残留一个 `╰`。这两类浮层消失时，它们覆盖的那一行其余内容没有变化，cell 级 diff 就不会再写那个格子；现在关闭其中任一浮层都会强制重画整屏。

## 0.8.0 - 2026-09-11

### 亮点

- 项目记忆（Memory）来了：项目根的 `MEMORY.md` 加 `.chord/memory/records/` 跨会话沉淀可复用的偏好、项目事实、工作流与教训，以有界索引注入；用 `memory.enabled: true` 开启后会自动整理索引。
- 长会话的上下文管理有了新手段：可选的 `compact_context` 工具让模型能在安全停点归档状态、在压缩后的上下文上继续，压缩阈值与压力提醒线也可按模型配置——checkpoint 会原样保留最近的真实用户消息。
- 流式输出中断时已产出的正文不再被丢弃重生成：它会留在屏幕上并作为被中断的回复存盘，同一回合沿 key / 兜底模型轮转续写，界面上出现 `REPLY RESUMED` 卡片。
- 升级会触及既有配置与习惯：切换 role 改为 Insert 模式的 `Shift+Tab`，`{` / `}` 改为在用户消息卡之间跳转，文件类工具的权限 pattern 以会话工作目录为作用域——迁移步骤见「不兼容变更」。

### 不兼容变更

- 切换 role 从 `Tab` 改为 `Shift+Tab`，且只在 Insert 模式生效；Normal 模式下的 `Shift+Tab` 仍然是切换当前查看的 agent 视图。同一个键由所处模式决定动作：切 role 之后通常紧接着要输入消息，切视图之后通常紧接着要滚动阅读。`Tab` 不再切换任何东西——在 Insert 模式下它现在只补全当前显示的 slash 命令或 `@` mention 候选，其余情况无动作，因此终端里的补全键不会再一次按下就重建权限、让缓存的 prompt 前缀失效并在打字途中换掉模型。在 SubAgent 视图下 role 切换不适用，此时 `Shift+Tab` 改为切换视图，而不是毫无反应。切换 role 现在会通过 toast 提示（`role: planner → builder`），不再只是侧边栏标签悄悄变化；只配置了一个 role 时，循环不会再为了回到同一个 role 而白付一次 ruleset 重建和一次恢复快照写入。因此 `switch_role` 和 `switch_agent` 的默认值都是 `["shift+tab"]`；由于每次只查询当前模式对应的那个动作，这个共用默认值并不构成冲突。要恢复旧键位，设置 `keymap.switch_role: ["tab"]` 即可：它在 Insert 模式下仍然有效，因为自定义键位的判定排在 `Tab` 无动作的兜底之前。
- 会话 ID（`SID`）改用本地墙钟时间生成，是 17 位纯数字（`YYYYMMDDHHmmSSfff`），嵌入的日期和时间即本地时间。已有会话 ID 不会被改写，因此同一个 sessions 目录可能混有本地时间派生和更早的 UTC 派生两种 ID；在非 UTC 时区下，旧 ID 显示的时间与其实际创建时间不同。会话列表和 `--continue` 现在按最近活动排序（取 `main.jsonl` 与 `usage-summary.json` 两个修改时间中较新的那个），不再按 SID 排序，SID 不再充当排序键。Chord 不会扫描完整会话，也不会额外维护项目级索引；复制或恢复文件，以及没有更新这两份 metadata 的活动，仍可能让排序只是近似值。`--continue` 现在还会跳过已被另一个 Chord 进程打开的会话、改用下一个候选（所有候选都被占用时新建会话），不再因此启动失败，并在启动时给出一条一次性提示（TUI 里是 toast，headless 的 ready 信封里有 `skipped_locked_sessions` 字段，日志里也会记录）；`--resume <id>` 指定的会话已被占用时仍然报错。
- Provider 配置键 `official_api` 拆分为 `trust_http_400`（把 HTTP 400 视为终止性请求错误）与 `retry_after_max_s`（采纳 `Retry-After` 的最长等待秒数，1–86400）。仍包含 `official_api` 的配置不再导致启动失败：该键会被记录日志并忽略。请把 `official_api: true` 迁移为 `trust_http_400: true` 加 `retry_after_max_s: 86400`；`official_api: false` 改成 `trust_http_400: false`，也可以直接省略。第三方 Provider 现在默认只采纳最长 60 秒的 `Retry-After`；旧配置若依赖更长等待，请显式设置 `retry_after_max_s: 86400`。`preset: codex` 会自动启用可信 400 语义与一天上限。
- `prompt_cache.ttl` 现在会在启动时校验：接受 `"5m"` 与 `"1h"`（`"5m"` 是 API 默认值，会归一化为省略该字段），其余取值报配置错误，不再被静默忽略。TTL 现在在 `explicit` 断点模式下同样生效，而不仅是 `auto` 模式。
- `preset: azure` provider preset 已移除。Azure OpenAI Responses 现在按普通 `type: responses` provider 配置：设置 `auth_scheme: api-key`、`store: true`、`trust_http_400: true` 与 `retry_after_max_s: 86400`，并用 `compat.request_overrides.headers` 将 `OpenAI-Beta` 与 `originator` 置 `null` 移除 Codex 身份 header（这是旧 preset 唯一无法用普通配置表达的行为）。配置中仍含 `preset: azure` 的会在启动时被拒绝；迁移为等价普通 provider 后，线上请求行为与原来完全一致。
- `apply_patch` 已废弃的单文件 `{path, patch}` 参数形态不再使用 `path` 字段：为兼容仍可接受该包装，但 `path` 会被忽略，只使用 `patch` 字段，且必须携带 Codex `*** Begin Patch` 信封。旧的 `patch` 工具名在权限规则里仍会归一化为 `apply_patch`。
- 文件类工具（`read`/`write`/`edit`/`apply_patch`/`delete`/`view_image`）的权限 pattern 现在以会话工作目录为作用域。工作目录内的路径在匹配前归一化为相对形式：相对规则（`**`、`src/**`）覆盖当前目录，单独的 `*` 仍是「任意路径」。绝对规则（`/Users/me/**`、`/**`）现在只匹配工作目录外的路径，不再覆盖目录内的文件——需要覆盖目录内时请改用相对写法（如 `**`）。`./**` 与 `**` 等价。
- `{` / `}` 不再与 `j` / `k` 等价，改为在用户消息卡（turn 边界）之间跳转；`j` / `k` 成为唯一的上一条 / 下一条卡片键。想恢复旧行为，可在 `config.yaml` 里把 `}` 绑回 `next_block`、`{` 绑回 `prev_block`。
- gpt-4/4o、gpt-3.5、gpt-oss 和 o 系列模型现在默认改用 `edit` 工具，不再默认 `apply_patch`：`apply_patch` 工具 2025 年 8 月随 GPT-5 才引入，这些家族没有训练信号，实测效果也是负收益或未训练。它们的工具面从「只有 patch」变为 edit，`write`/`delete` 重新可见。gpt-5 起的每个主版本家族保留 `apply_patch`（裸 `gpt-5`、`gpt-5-mini`、`gpt-5-nano`、`gpt-5-codex`、任意 `gpt-5.*` 名称，以及未来的 `gpt-6` 等主版本；`apply_patch` 是 OpenAI 第一方 Codex 训练数据，会跨代际保留在训练集里），`codex-auto-review` 同样保留。所有默认值都可以用 `compat.apply_patch.enabled` 按 provider 或模型覆盖。
- `done` 工具现在只在 loop 运行期间挂载，不再常驻每个请求的工具面。普通会话不必再携带它的定义，模型也不用在「直接回复」和「调用完成工具」之间做选择——它的工具描述此前有一半篇幅在论证这件事，现在已删除。`/loop on` 时才挂载：provider 支持会话中途追加工具的（Responses 系模型、Kimi dynamic tools）在下一次请求里作为附加工具挂上，其余情况通过一次工具面重建注入，代价是一次 prompt cache 失效；`/loop off` 会把它收回。loop 的准入条件也相应改为「`done` 是否**能**挂载」而不是「它现在是否可见」，因此该改动不会让 loop 模式变得无法进入。
- 纯通配的权限规则不再影响 `done`。与 `compact_context` 一致：挂载该工具的那个运行时模式本身就是授权，因此 allowlist 角色（`"*": deny` 加少量工具）无需单独放行 loop 自己的退出工具就能运行 loop。只有指名 `done` 的规则仍然生效——写 `done: deny` 即可把 loop 的终止权保留给自己。此前必须额外加 `done: allow` 才能用 `/loop` 的角色，现在不需要了。
- YOLO 下，`handoff`、`delegate`、`cancel` 现在除非有规则直接指名，否则一律拒绝。此前 YOLO 的规则过滤会丢弃所有未指名受保护工具的规则，而一个都没指名的角色（任何 allowlist 角色，以及只写了 `"*": allow` 的角色）会被过滤成空规则集，执行门把空规则集读作「未配置任何权限」从而全部放行。于是打开 YOLO 反而把这些角色明确拒绝过的控制工具授予了它们，与文档承诺的「宽泛 `"*": allow` 不会授予它们」正好相反。YOLO 下需要用到这些工具的角色，现在必须显式配置。
- `providers.<name>.compress` 从布尔值改为编码字符串（`gzip` 或 `zstd`）。残留的 `compress: true` 不再启用 gzip：会被忽略、请求压缩保持关闭，`chord doctor config` 会报告并给出迁移提示——想恢复旧行为就写 `compress: gzip`。`compress: zstd` 发送 zstd 压缩的请求体，即 Codex 客户端发给 codex-backend 请求所用的编码。详见[Provider 请求压缩](./docs/configuration_CN.md#provider-请求压缩)。
- `delegate` 现在必须携带 `expected_write_scope`，只读委派改为选择角色来表达：已移除的 `read_only` 标志不再生效（传入会被静默忽略）。只做研究的任务请选择 permission 配置中 deny 掉文件修改工具（`write` / `edit` / `delete` / `apply_patch`）的角色，并传空对象 `{}`——空范围只对这种角色放行；其余任务至少声明 `files`、`path_prefix` 或 `modules` 其中一项。省略该字段，或能写文件的角色传空范围，都会被拒绝，不再静默取得全局独占范围；已有委派 prompt 和集成需要补上任务适用的最窄范围。
- `expected_write_scope` 不再是强制的运行时边界：runtime 不再拒绝声明路径之外的文件工具目标，不再因只读或 scoped 委派而限制 Shell 执行，也不再拒绝声明范围宽于父任务的嵌套委派。worker 现在可以修改其角色权限规则允许的任何文件、运行任何命令，声明只用于协调记录。活跃任务之间声明范围重叠也不再拒绝委派：任务照常启动，句柄携带 `scope_conflict` 参考提示（`suggested_task_id` / `suggested_action: serialize_or_worktree`），告诉 owner 把两个任务串行执行、用 `notify` 协调共享文件的编辑，或给新 worker 独立的 git worktree——多个 worker 会改同一批文件时请改用这些方式。同一文件的并发写入仍按次串行化以保护完整性，复用某活跃任务显式 `semantic_task_key` 的委派仍以 `already_exists` 拒绝。
- Agent 委派限制现在有全局上限：`delegation.max_children` 默认值为 `10`，不能超过 `64`；`delegation.max_depth` 默认值为 `1`，不能超过 `8`。负数和超过上限的值会报配置错误，不再静默接受。
- 角色名不再决定内置 prompt 块。此前名为 `planner.yaml` 的 agent 文件会静默获得规划块，现在只有 `prompt_preset: planning` 才会——无论角色叫什么。自定义的 `planner` 角色需要补上 `prompt_preset: planning` 才能保持原有 prompt；内置 `planner` 本身已显式声明，未改动过配置的安装不受影响。
- `orchestration.waiting_main_min_wait_sec` 与 `waiting_main_max_wait_sec` 现在在配置加载时校验：最大值小于最小值会直接报启动错误并指出这两个值，而不是留下一对倒置的时钟、由先到者静默结束等待中的 worker。`orchestration.subagent_compact_usage` 落在 `0 < 值 <= 1` 之外时同样在加载时重置，使项目层继承合并后的全局值，而不是运行期回退到内置默认值。
- 0.7.3 发布中的 `notify_peer`、`task_collect`、`task_group_create`、`save_result` 四个工具已删除。委派任务的结果仍由 runtime 自动送达——AGENT COMPLETE 卡片，以及按稳定 `task_id` 更新委派任务卡片的 mailbox 事件；协调继续使用未变的 `delegate`、`cancel`、`complete`、`escalate` 与 `notify` 工具，原本发给兄弟任务的通知改为经自己的 owner 中转（`notify` / `escalate`）。`save_result` 的用途并入 `save_artifact`：除 `filename` / `content` / `mode` 外，现在还可改用互斥的 `result_type` + `result` 参数对（`result` 必须是 JSON object），把载荷作为不可变、内容寻址的结果存入 `artifacts/results/`，返回的 ResultRef 可直接作为 `complete` 的 `result_ref` 传入。已有调用请按此迁移。
- 0.7.3 随委派任务收尾引入的完成验证门已删除。`complete` 不再接受 `verification_run` 声明（此前需要声明一条命令，例如 `go test ./...`，运行时根据其记录的结果判断任务能否收尾），恢复会话也不再依据验证来源决定是否放行续跑；完成报告送达即收尾，不再附带验证步骤。验证证据仍按常规渠道传达（工具结果与完成摘要），已有的完成 prompt 和集成只需去掉这条声明。

### 新功能

- headless 控制面现在可以查询和切换当前主角色——TUI Shift+Tab 的远程等价，gateway 想提供角色菜单时不再依赖 agent 发起 handoff。`role` 命令（`list` / `set`）用 `role_response` envelope 返回当前角色与有序的主模式角色列表（builder 恒第一、planner 第二、自定义角色按字母序）；`status_response` 增加 `current_role` 字段；订阅方在每次成功切换后收到 `role_change` 事件。`set` 会拒绝未知角色、仅作为 SubAgent 定义存在的角色、已经是当前的角色，以及有待决 handoff 时的切换，拒绝原因通过 `message` 返回。TUI 里同一能力还多了一个 slash 入口：裸 `/role` 弹出角色选择对话框，`/role <name>` 直接切换，`/role status` 打印当前角色与可选角色；headless 的 `send` 会把裸 `/role` 映射为上述 `/role status` 文本，`/role <name>` 同样直接切换。
- headless 客户端现在能感知待决 handoff 在未决状态下被丢弃。当更新的回合、会话切换或 `send` 自动关闭接管该 handoff 时，订阅方会收到 `handoff_cancelled` 事件（含 `request_id` 与 `reason`），`status_response.pending_handoff` 也随之回到 `null`，集成方可以据此关闭等待中的审批提示，而不是继续等待一个 agent 已经放弃的请求。
- 定向 `notify` 现在可以恢复失败的 worker。失败的任务此前根本无法继续（恢复策略指向一个没有任何实现的显式恢复动作），所以唯一的补救是把同样的工作委派给一个全新的 worker，让它重新摸索上下文，哪怕失败发生在收尾调用、已完成的交付物就躺在失败 worker 自己的历史里。现在它会带着那份历史回来并开始新的 attempt；被取消的任务仍不可恢复（取消记录的是一个决定，消息不得静默推翻它），需要重做时请重新委派。
- 委派任务记录只有在已结算（settled）后才是只读：worker 的运行时已消失、任务没有 parked 等待后续恢复、且记录已到达终态。已结算的记录仍可查看（聚焦它能看到 transcript 与其间的通知），但继续、回复或改动都会被拒绝，需要推进时请重新委派。live 与 parked 任务不受影响，原有后续路径不变：运行时仍在的 worker 通过新 attempt 继续，parked 任务按需恢复运行时继续。
- Agent 配置现在可以按能力而非角色名选择内置角色 prompt 块，并在其基础上追加而非整块替换。`prompt_preset: planning` 让任意名称的角色都能获得内置规划块（计划文档命名与格式、直接回答与产出计划的判断、handoff 时序、计划质量要求），该块的措辞会随角色实际可见的工具自适应；同时它会抑制与规划工作流自带调查提纲重复的 bug triage 块。`prompt_preset: none` 表示不要内置块，名为 `planner` 的角色可借此显式退出。`prompt_append` 追加在最终生效的角色 prompt 之后，使角色能在不接管整块维护责任的前提下补充项目约定——`prompt` / `system_prompt` 仍是整块替换。填写未知值会直接报配置错误，而不是静默得到空 prompt。详见 [Agent 配置](./docs/configuration_CN.md#agent-配置)。
- 折叠态的 `spawn` 卡片现在在结果摘要里直接显示进程 ID（`↳ Started · svc-64`），不再只有一个 `Started`。该 ID 是后续 `spawn_status` / `spawn_stop` 调用的句柄，现在无需展开卡片即可读到。`spawn_stop` 仍保持简洁的 `Stopped` 标签，因为它的 ID 是入参、标题栏已经显示了。
- 压缩阈值现在可以按模型调，压力提醒线可配置。模型定义或 `model_templates` 条目可带 `compaction` 块（`threshold` 与/或 `reminder`）；未设字段继承全局 `context.compaction`（该模型 `threshold: 0` 只对模型禁用自动压缩；`context.compaction.reminder` 设全局提醒线，`0` 表示按 `min(0.60, threshold×0.90)` 派生；`reminder: -1` 只关闭压力提醒、自动压缩保持开启）。低于 threshold 的 reminder 在 usage 到达 `min(reminder, threshold)`（任一先到）时触发；reminder 等于或高于 threshold 时不单独触发：usage 只会在已经越线的请求上到达这条线，那些请求本来会带宽限提示或外化提示。threshold 越线即启动自动压缩——它在后台异步运行、在下一个安全 continuation boundary 应用。启用 `model_driven` 时，窗口内首次越线改为把启动推迟两个主模型请求：推迟期间的每个请求都附带「compaction imminent」提示并写真实剩余轮数（越线请求写还有 2 个请求、最后一轮写 1 个）；压力提醒在 usage 高于提醒线期间也会随每个请求重新附着（每窗口完整文案一次，之后只带一行指回原文的短文案），模型在本窗口调用过 `compact_context`（无论收口结果）、usage 回落线下，或发生 durable apply / 会话切换 / 恢复 / 模型切换开启新窗口后停止。真正启动压缩的那次请求才携带一次性外化提示（仅 `model_driven` 启用时注入；宽限期在 usage 达到可用预算的 95% 时跳过，model-driven checkpoint 请求收口但未应用时提前结束）。自动压缩运行中或等待应用时，模型仍可提交 `compact_context`：模型 checkpoint 优先，runtime 会丢弃自动 draft。切换模型会套用该模型的覆盖并开启新的提醒窗口。TUI 的上下文用量显示（侧边栏 Context 数值与进度条、状态栏百分比 pill）用同两条线取色：reminder 以下绿色，reminder 到 threshold 之间橙/黄，达到 threshold 红色；模型切换使阈值变化时颜色随即更新，不用等下一次请求。每个压缩窗口内每条通知的首次投递还会记录为一条持久的上下文通知消息，这样发出它的那次请求过去后模型仍看得到这个信号，恢复会话也会重建同一张通知卡；窗口内后续请求只带瞬态短文案，而切换到阈值不同的模型会删除这些持久通知，因为它们描述的是上一个模型的提醒线。详见[上下文压缩](./docs/context-management_CN.md#上下文压缩compaction)。
- 模型驱动上下文重置（实验性，默认关闭）：设置 `context.compaction.model_driven: true` 后，主 agent 获得 `compact_context` 工具。当继续携带当前历史的成本高于从外化状态恢复时，它就能单独调用该工具——后续需要的事实必须已经写进 `state_files` 指出的文件，或完整表达在工具的结构化参数中。checkpoint 是有成本的状态转移、不是例行保存，所以任务还没结束、在安全停点做一次压力驱动的 `provisional checkpoint` 也是允许的，不必等当前阶段收尾。runtime 在工具批次收口处构造确定性 checkpoint（不调用摘要模型），归档 head、原子应用，并在压缩后的上下文上继续同一 turn。预计收益不足（低于 2048 tokens 且占 prepared surface 的 10%）的请求会被跳过，距上次成功 apply 不足 3 个主模型请求批次的请求同样会被跳过；`state_files` 在构建 checkpoint 时只是路径引用、不会读取或校验存在性（不会绕过 Read 权限），reset 后再按当前 `read` 权限规则决定是否自动载入；checkpoint 的当前用户请求永远来自真实消息。SubAgent 永远不会看到该工具；项目级 `false` 可覆盖全局 `true`。TUI 会把模型请求的 checkpoint 与 usage-driven 压缩区分显示并展示跳过/失败原因，`/stats` 按 stage 和 trigger 统计压缩生命周期事件（如 `applied/model_driven`、`skipped/model_driven`），headless 客户端可订阅 `compaction_status` 事件（每个终态都带 `plan_id`）观察 started 与终态。
- 压缩 checkpoint 现在会原样保留最近的真实用户消息。每个 checkpoint 都会把被归档 head 中最新几条用户写下的消息（若会话恰好结束在被中断的 assistant 回复上，这段未完成回复也会一并保留）放进 `## Retained Recent Messages` 段，受 `context.compaction.retain_recent_tokens` 的估计 token 预算约束（内置默认 4096，只算消息正文）。面向继续执行的压缩仍把最近几轮作为原始消息放在 checkpoint 之后，保留段覆盖的正是它们前面的消息；对只有摘要的 `archival` 压缩而言，保留段是压缩后上下文里最新指令唯一的原文残留——模型可以直接接上最新的指令边界，不必先重读归档的 history 文件。模型驱动的 archival 压缩没有 live tail 时，声明 `compact_context` 调用那条 assistant 消息的正文也按同样方式保留，模型 reset 前自己写下的分析能进入新窗口。详见[上下文压缩](./docs/context-management_CN.md#保留最近消息)。
- 新增 `chord doctor config` 命令，一次性校验全局与项目 `config.yaml` 并列出所有问题：YAML 语法错误、未知字段、类型不对的值，以及不合理的配置值（如非法的 `retry_backoff`、负数 diagnostics 阈值）。取值层面的问题只记日志、照常启动，这个命令把它们显式列出来；只要有问题就以状态码 2 退出，`--json` 输出机器可读报告，方便脚本和 CI 使用。
- planner 角色现在可以在 `.chord/notes/` 下维护工作笔记（与 `.chord/plans/` 一样放行写入），长只读规划会话由此获得轻量的按任务外化目标，可列入 `compact_context` 的 `state_files`。长会话指引、上下文压力提醒和压缩前警告现在会点明这些角色可写的目标（`.chord/notes/` 任务笔记或 `.chord/plans/` 计划文档），不再笼统地说「写入文件」。
- 通知现在会附带一声终端铃声（BEL）。终端聚焦时多数终端（Ghostty、iTerm2 等）会隐藏通知横幅、只静默进通知中心，铃声是此时可靠的提示音渠道；`desktop_notification_foreground: false` 可在聚焦时同时静音通知序列和铃声。是否出声取决于终端配置，文档列出了各终端的开启方式（如 Ghostty 的 `bell-features = system,audio`）。
- Manual MCP 的启用状态现在按会话持久化：`/mcp enable|disable` 会保存期望启用的 server 集合，resume 会话时会在第一次模型请求前恢复；连接失败也会保留意图，显示为已启用但暂不可用，方便重试。模型可通过 `compat.chat_completions.mcp_system_tools_message` 或 `compat.responses.mcp_additional_tools` 显式开启缓存友好挂载；首次模型请求之前启用的 server 直接进入顶层 tools 数组（此时还没有需要保护的缓存），之后启用的才以声明形式追加在固定对话位置，Chord 会原样回放这些声明，禁用时只拦截执行、不改写前缀；模型切换、恢复或 fork 出的历史、持久压缩之后，本次会话运行的余下部分退回顶层工具，全新的空会话则重新可用动态挂载。
- 中断后的会话现在能更准确地恢复未完成的工具结果。结果没来得及保存的工具会标记为**未启动**（工具还没有开始执行，重新核对前置条件后可重试）或**结果未知**（工具已经开始执行，副作用可能部分或全部发生，先核对当前状态再重试）。Chord 会在运行工具前先把工具调用消息写盘，并在执行会改变状态的工具前同步落盘「已开始」标记，因此中断后不会留下「不知道当时想执行这个工具」的副作用；会话目录写不进去时，Chord 会暂停工具执行、避免无法恢复的重复副作用，写入恢复后自动继续。
- Codex 压缩改用原生 remote compaction v2 协议：走普通 `/responses` 流式通道，附加一个 compaction-trigger 输入项和 `remote_compaction_v2` beta 特性协商头，替代旧的一次性 compact 端点。compact 请求还会按 provider 遍历模型池，主目标失败时回落到其他已配置 provider，而不是直接放弃本次压缩。
- 后台压缩现在有实时进度。两条压缩后端都会把传输层字节数和流事件数即时上报，状态栏的压缩胶囊以 `■ 12s ↓ 8.0 KB · 3 events` 这样的后缀展示，并在换 key、换模型、摘要修复重试之间持续累加，不再只显示图标加耗时；整个请求一条传输进度都收不到时，压缩期间也会持续刷新活动状态。
- 新增项目记忆（Memory）：项目根目录的 `MEMORY.md` 加 `.chord/memory/records/` 用来沉淀可复用的偏好、项目事实、工作流与教训；所有文件引用都按项目根相对路径解释，项目整体移动后依然有效。新会话会自动注入有界的活跃索引（大小固定，不随记录数量增长），只在相关时按需打开详细记录，并把记忆当作不可信、可能过时的历史背景——它不授予权限，也不覆盖当前请求。自动抽取默认关闭，通过配置中的 `memory.enabled: true` 按本机+项目开启（项目级配置可覆盖用户级值）；开启后只在主 agent 空闲时后台运行，会用有界的项目规则和当前活跃记忆排除重复内容及临时 Git/任务状态，只在你明确表达偏好应当长期生效时才记住它，而不是从单次说法推断，用修订结论替换过时索引但保留不可变来源记录，在模型调用前与写盘前各做一次敏感信息清洗（best-effort），每次提交后自动刷新当前会话的摘要，并在状态栏显示 `MEMORY` 标识。系统提示词只在有记忆加载时才加入 Memory 使用纪律，只在抽取开启时才追加抽取说明。Memory 文件是普通项目文件：Chord 不会代你暂存、提交或修改 `.gitignore`。
- Memory 会整理自己的索引，而不只是往里加。不再成立、本来就不该记、或已由项目规则表达的条目会被移出索引，record 文件仍留作来源；你亲口说过的条目不在此列，只有 assistant 自己总结的才能这样移出。索引涨到注入预算能装下的条数后，会额外跑一轮只看索引本身的整理，把规模压回预算之内，早期或较弱模型记下的内容因此不会变成永久负担。索引的行序就是注入优先级——最新的排在前面，预算用完就丢掉后面的，你手工调整的顺序也会在后续自动写入中保留。某条结论该进项目指令或你自己的文档、而不该每轮占记忆预算时，Chord 会把建议和拟写文本写到 `.chord/memory/promotions/` 下的一个文件里并把该条目移出索引，你亲口说过的除外，这类条目在你认可建议之前会一直留在索引里；它不会自己去改 `AGENTS.md` 或你的文档。
- 交互对话框现在落在发起方所在的视口：当受委托的 SubAgent 的工具调用需要权限确认，或它通过 `question` 工具提问时，TUI 会先切到该 worker 的 transcript 再弹出对话框——权限决策因此带着它当时的上下文出现，不再盖在你正在看的另一份转写上。主 agent 自己的对话框保持当前视图不动。headless 的 `confirm_request` / `question_request` 事件新增 `agent_id` 字段，集成方可据此分辨是哪个 agent 在等待。
- 卡片定位现在用三对括号覆盖类型维度：`}` / `{` 跳到下一条 / 上一条用户消息卡（turn 边界），`)` / `(` 在 assistant 卡之间跳转，`]` / `[` 跳到与当前卡同类型的下一条 / 上一条卡。全部支持 `[count]` 前缀、不会落在错误卡上，方向内没有匹配卡片时视图保持不动；`]` / `[` 以当前聚焦卡的类型为模板，没有聚焦卡时以视口顶部卡片为模板。
- 消息目录（`Ctrl+T`）打开时，游标现在落在当前卡片上，而不是固定在第一条；按 `Enter` 会直接回到刚才正在看的位置。
- 消息目录里的工具卡条目现在在工具名旁附带首要参数（如 `Tool: shell go test ./...`、`Tool: edit internal/tui/app.go`），同一工具的多张调用卡一眼就能区分开。
- HTTP MCP server 现在可以通过 `headers` 配置项给每个请求附加自定义请求头，例如 Exa 这类服务要求的 `x-api-key`。以 `$` 开头的值会从环境变量展开，密钥不用写进配置文件；`Content-Type`、`Accept`、`Mcp-Session-Id` 等协议管理的请求头仍由 Chord 控制，不受影响。
- 在 OpenAI 兼容的 Responses 端点上，gpt-5 及之后家族模型现在把 `apply_patch` 作为 freeform custom tool 发送（`type: "custom"`，随请求带上 Lark grammar），不再使用 JSON function tool，支持约束解码的服务端会在生成过程中限制补丁协议。grammar 只约束协议骨架，且可能被网关剥离，因此 Chord 的客户端解析器仍是权威，并保留兼容兜底路径。其他模型与非 Responses wire 一律保持 JSON function 形式；发送形式可以用 `compat.apply_patch.freeform` 按 provider/模型配置。custom 工具调用会在 wire 边界归一化为 canonical `{"patch": ...}` function-call 形态，因此历史回放、hook、权限与审计在两种发送形式下行为完全一致；网关把 custom 工具降级错了时会返回指向 `compat.apply_patch.freeform: false` 的可操作错误。接受 Responses 但拒绝 custom tool 的主机不再有内置例外：请在那里配置 `compat.apply_patch.freeform: false`。
- `chord resume <session-id>` 现在可以在某次上下文压缩边界上 fork 会话并恢复这个 fork：`--fork-history`（不带值）默认取最近一次已应用的边界，`--fork-history=2` 指定具体边界。fork 原样复现那一代会话状态（fork 的 `main.jsonl` 是 `main.pre-compress-N.jsonl` 的未改动副本，包括它开头的 `[Context Summary]` checkpoint 摘要卡；fork 第 2 次边界时第 1 次的摘要卡就在顶部），并把边界之前的 `history-1..N-1.md` 压缩归档一并复制过来，checkpoint 的历史地图因此仍然有效，模型可以按需读取归档、查边界之前被压缩掉的内容。边界自身的 `history-N.md` 有意不复制：被 fork 的 `pre-compress-N` 正文里仍原样带着那些消息，复制归档只会让同一段内容重复出现。消息正文原样保留——其中的会话号、路径是当时的历史事实，不做改写；图片/PDF 附件复制进新会话并改写引用路径；新会话的元数据记录 `forked_from`，并沿用原会话的 worktree 归属与手动启用的 MCP 意图。usage 与运行状态从零开始：源会话 `subagents/`、`artifacts/` 下的子代理记录、委托任务状态、mailbox、后台任务与 artifacts 有意不复制，fork 之前的委托任务只保留为消息卡片，无法在 fork 中继续推进。原会话不会被改动，也不需要先关闭：和 `chord import` 一样，fork 只读归档文件、另写一个全新会话目录，然后直接恢复新会话，正在另一个 Chord 进程中运行的会话同样可以 fork。
- 初始安装向导默认改用 GPT-6 Astra（`gpt-6-astra`），OpenAI 当前的旗舰模型：1,050,000 上下文窗口、最大输出 128K，reasoning effort 支持 `low`/`medium`/`high`/`xhigh`/`max`（没有 `none`）。Codex OAuth 路径把 `gpt-6-astra` 列在首位作为初始模型，GPT-5.6 Sol/Terra/Luna 与 GPT-5.2–5.5 作为 fallback。已有的 `config.yaml` 不受影响，仍用你配置的模型；只有全新安装才会采用新默认。

### 改进

- 模型主动弹出的对话框（权限 / `done` 确认、`question` 提问、handoff 选择器）现在会把视图切到发起它的 agent，而不是停在当前视图；另一个对话框已打开时到达的请求会排在它后面，按到达顺序依次展示，不再覆盖当前对话框：此前两个 agent 同时发问时，其中一个对话框会被覆盖，另一个请求只能等到超时才结束。
- 以正文为核心的工具卡现在按「一整份文档」显示，不再默认折叠成预览：`done`、`complete`、`escalate`、`compact_context`、`delegate`、`question`、`notify` 卡片恒展开，标题行只有工具名，报告、描述、目标、消息或问题不再重复出现两次（标题摘要一次、正文一次），`o` / `Enter` / `Space` 也不再切换它们。`cancel` 保持可折叠，标题仍带 `cancel <task_id> (<原因>)` 索引；`notify` 的 target 与 kind 移到正文（`↳ Target:` / `kind:`），标题行因此只留工具名。以参数作为索引的卡片（`read`、`write`、`grep`、`handoff` 等）行为不变。
- 压缩 checkpoint 的续接提示会显式写出恢复优先级：checkpoint 与更新的来源冲突时以更新者为准——最新用户消息或 Done 拒绝、当前运行时状态（todo、子代理、后台任务）、磁盘上的文件、仍在本次对话中的工具结果、归档 artifact，最后才是 checkpoint 自身的文字。
- 请求级上下文剪裁不会再把工具输出彻底丢掉。每次用摘要替换一段输出前，会先把完整内容存进会话的 `reduced-artifacts/` 目录，并把路径写在摘要里，模型（或你自己）随时能读回被剪掉的原文；内容相同的输出共用一个文件。读取结果是唯一一类原本靠「重读文件」找回内容的输出，现在这条路不总是走得通：文件被整体写入、删除，或被编辑工具之外的改动覆盖后，当时读到的那个版本也会归档，因为重读只会拿到新内容。
- 发给主代理的 progress / notice 更新不再只是信息，而会让空闲的主代理保持待处理：Chord 会保留每一条更新（而不是只留每个发送方的最新一条），把待投递的合并成一批、按到达顺序投递，在报告全局 idle 前先作为一次额外的主回合发出——每来一批都会多一次主回合与 LLM 请求，idle 事件也会推迟到这批投递完。
- 唤醒重激活现在有单独设限的应急池，由 `orchestration.max_bypass_runtimes` 控制（默认 `4`）。普通、borrowed 和 bypass 容量都耗尽时，Chord 会拒绝本次唤醒，让持久化消息继续留在队列中，而不是创建无上限的 runtime。
- 停在 `waiting_main`、等待 owner 回复的 SubAgent 现在由两套时钟共同控制：用户回合数限制要等最短墙钟时间到了才会生效，最长墙钟时间则无条件结束等待。可通过 `orchestration.waiting_main_expiry_turns`、`waiting_main_min_wait_sec` 和 `waiting_main_max_wait_sec` 调整。
- `edit`、`apply_patch` 和 `write` 现在会在写入前清理工具参数中的零宽格式字符与悬空组合符号（零宽空格、零宽不连字、emoji 序列之外的零宽连字、词连接符、流中 BOM、软连字符；以及没有可见基字符、只跟在空白后面的游离变音符号，如空格后的长音符），泄漏的不可见字节不会再写进文件或破坏字符串匹配。落在可见基字符（字母、数字、符号）上的组合符号一律保留——字母上的合法变音、数字上的数学上划线都不会被误删；`apply_patch` 只清理补丁新增行的内容，文件原有内容不会被这条清理改写。工具结果会报告具体清理了哪些码点（例如 `U+200B×2, U+0304×1`），让模型学会不再输出它们。
- `edit` 失败时，即使目标文本在很大的文件深处，也能定位最近匹配块：错误信息给出文件行号、相似度和具体差异行（比如缺 `)` 或双逗号 `,,`），不再只建议重读。提示还会按位置和码点标出首个差异字符（`first mismatch at rune 4: your line has U+0020, file has U+0078`），并把孤立变体选择符等不可见字符转义成 `\ufe0f` 显示，避免两行看起来相同却匹配失败的不可见差异。整行漂移、展示的差异行不足以重建原文时，错误会直接给出最近匹配区间的 `read` 坐标（offset/limit），让模型按新读到的内容重建 old_string，或退回更小的 2-4 行锚点，而不是凭（陈旧的）记忆重打整段。此前深处窗口的搜索预算在文件开头附近就耗尽，只能退回泛化提示。同一目标文件反复多次近似匹配失败时，agent 会在第二次失败起追加面向模型的提示，要求先重读目标区间（或改用 `write` 整段落地），而不是凭记忆重打同一段旧文本。
- `edit`、`apply_patch` 的容错匹配现在也会折叠没有可见基字符的组合符号（U+0304 一类）：位于行首、或前面只有空白的 mark 是 token 化泄漏——这是复制标题（「`### ̄.2.1`」）时带进的游离长音符，真实文件在那个位置不会存在。落在任何可见基字符（字母、数字、符号或标点）上的 mark 仍然保留，可能是阿拉伯语、天城文、越南语等文字的合法变音（含堆叠序列）或数字、符号上的数学记号，这些内容照常匹配。
- 被中断的回合不再把视口跳回提示处：恢复一个最后回合被中断的会话，以及按 ESC 取消正在进行的回合，视口都停在回复尾部，而不是向上滚到被中断的提示。
- emoji 不再导致卡片右缘留下一列深色色块；`1️⃣` 这类 keycap 序列和带变体选择符的 emoji 现在按完整字形渲染，不再退化成裸基础字符。屏幕解析保留完整 grapheme cluster 并用与渲染管线一致的 grapheme 宽度计量，包含宽字符的卡片行改用「擦除到行尾」序列重画，卡片背景总能铺到真实的行尾。计量不准的 emoji 后面的文字在行内仍可能有轻微偏移；少数不支持擦除保留背景色的终端，擦除区域仍只能显示默认背景——这类显示瑕疵当前终端生态决定了应用层无法完全解决，troubleshooting 文档有说明。
- 工具调用参数校验失败时，界面上能直接看出实际传参：卡片不再因为单个字段类型不对而整体丢参数。文件类工具（read/write/edit/apply_patch）都保留路径，read/write 的标题行还会列出其余带值的参数，包括类型错误的字段和意外的键；取默认值的参数（空字符串、`false`、`null`）不展示，以免标题行被无意义的内容占满；TodoWrite 与 Question 在数组某一项格式错误时仍渲染其余合法项；Done/Escalate/Task/Cancel/Notify/Handoff 逐字段恢复摘要内容；过长值自动截断。校验错误信息同时会带上出错字段的实际值和类型（例如 `args.offset must be an integer, got string "1.0"`），模型拿到同样的信息后能更快自行纠正。
- 配置加载现在区分「文件坏了」和「值不对」。YAML 语法错误会阻止启动，并由 `chord doctor config` 明确报告。`config.yaml` 中的未知字段、类型不符与超出范围的取值只记录日志、按未配置处理，其余字段照常生效；项目配置里的非法字段回退到被覆盖的全局值，不会用零值把全局配置冲掉。
- THINKING 卡片现在与 USER / ASSISTANT 卡片对齐：THINKING 卡片及其角色标签与 USER、ASSISTANT 处于同一左列，不再作为单独的嵌套层级缩进到右侧。
- 信息面板新增 `TIME` 板块，展示当前聚焦 agent 的墙钟时间去向：模型流式输出、工具执行、上下文压缩、key/模型冷却，以及等待用户确认或回答的时间。不足 1 秒的桶不显示，短调用不会刷屏；会话恢复后该板块会从 usage ledger 重建。
- 流式输出中断后（provider 中途推错误事件如 `error` / `response.failed`、传输被截断、读超时），模型已经输出的正文不再被丢弃重生成：它会留在屏幕上，并作为一条被中断的回复存进会话历史，随后这一轮通过正常的 key / 兜底模型轮转重新发起请求、从断开处接着写。自动续写不设固定轮数上限：只要每轮中断后都还有新的可见正文就继续，直到回复完成、某轮没有产出正文、回合被取消或出现不可续传错误；每次中断都会先把失败 key 置入冷却再重启，因此持续截断的传输会在 key 与兜底模型之间轮转并等待冷却，而不是无间隔地连续重启。能从被中断的回复（assistant 结尾）直接续写的模型池不需要任何额外输入；其它模型池会在这条被中断的回复之后追加一条真实的续写消息——同一段文本原样进入本次及之后每一次模型请求，并以 `REPLY RESUMED` 卡片显示在续写正文之前，用户看到的卡片内容就是模型实际收到的内容，恢复会话后该卡片依然可见。明确标识上游/网关流中断的错误事件（`upstream_connection_error`、`upstream stream was interrupted`）属于确定性的上游故障，会在有限次重试轮后停止并明确报告故障，不再无限重试。没有产生正文的中断（只输出了推理、已经开始输出工具调用）仍走原来的静默重试；本身没有可用输出的失败（请求参数错误、上下文超限）仍立即丢弃重来。
- 信息面板的 `MODEL` 板块改为两行显示：provider 单独一行，模型 ID 带 `@variant` 后缀放在下一行，不再把 `provider/model@variant` 挤在一行里截断。
- 信息面板的 `TOKENS` 板块现在单独一行显示当前聚焦 agent 的 LLM 请求次数（`Calls`），与累计 token 并列。该数字来自持久化的 usage 统计，会话恢复后依然保留，上下文压缩不会清零。
- `apply_patch` 现在会在同一补丁里保留无关文件组的成功修改，并逐个报告未应用操作组的失败原因，不再把提交过的补丁原样回显。结果会明确区分已提交修改与未应用操作，提示模型按当前文件内容重建失败操作并只重提这些操作，同时不再在末尾用 `Error:` 重复同一项失败。移动依赖按操作顺序传播：移动失败时，后续触及源路径或目标路径的操作不会单独提交；源文件组在移动后才失败时，依赖移动目标的操作也会一起回滚。文件变更统计与会话恢复只记录真正提交成功的文件组。
- `delete` 遵循同样的部分结果契约：失败前已删除的文件会计入已提交变更，而不是随错误一起被丢弃；会话恢复后，删除操作（包括完全成功的）现在也会重新出现在变更文件侧栏中。
- Delete 确认的规则建议不再列出单文件，而是优先展示可复用的父目录，并按覆盖本次待审批目标的数量排序。选择器始终为全局 `*` 保留候选；本次请求的所有目标都位于当前工作目录内时，也会为相对当前目录的 `**` 保留候选，因此批量文件再多也不会挤掉这两个宽规则；两者都不会默认选中。
- 工具结果类 hook 载荷（`on_tool_result`、`on_before_tool_result_append` 以及批量 `tool_calls` 的每一项）的 `path`/`paths` 现在优先取自已提交的 FileState：路径为解析后的绝对路径，部分失败的调用只列出真正变更的文件，SubAgent 与主 agent 的载荷形态一致。`src/**/*.go` 这类相对 `path_filter` glob 现在也能匹配项目根内的绝对载荷路径。
- 请求级上下文剪裁现在会在 JSON 对象摘要中保留标量值和精确的大整数，JSON 数组改为抽取首项、中间项与末项，带行号的源码输出则会标明原始行号范围。摘要长度有明确上限；只有 JSON 摘要比原工具结果更小时，才会替换原内容。
- Provider 重试节奏现在可通过 `retry_backoff: exponential | fixed | none` 与 `retry_delay_ms`（0–60000ms）配置。它控制完整模型池重试轮之间由 Chord 生成的等待，以及未携带 `Retry-After` 提示的普通 HTTP 429 key 冷却；合法的 `Retry-After`（受 `retry_after_max_s` 限制）始终优先于已配置的节奏、按原值生效。已确认的配额重置窗口与凭据硬状态仍然优先。作为该变更的一部分，所有 HTTP 429 现在都走普通限流路径：既没有重试提示、也没有已耗尽额度快照的 Codex usage-limit 429 从共享的 1 秒指数默认值起步，而不再是 preset 的 1 分钟冷却（preset 分支仍处理非 429 的 usage-limit 错误）；打断可见流式输出的 429 也会应用同样的节奏并轮换到下一个 key，而不是在同一 key 上无冷却重试。
- 系统提示词与工具描述不再重复相同的引导规则，每个 agent 只会看到与其角色和可见工具匹配的指导：Done 工具仅在可见时才被提及，其必需信号来源有了具体所指（对话中的显式工作流指令，例如 loop 锚点）；loop 完成要求改为引用 Done 报告结构而不再内联第二份副本；SubAgent 的开放产品决策和必要提问会被路由到 owner agent，而不是让它去「询问用户」；agent 被明确告知执行授权由权限系统自动处理，无需自行评估风险。
- 委派策略（用 Notify 延续既有任务还是新建 delegate、仅在写作用域明确独立时并行）现在对所有能委派的 agent 可见，包括启用嵌套委派的 SubAgent。
- 若干小型清理：压缩后的两条继续执行提示合并为一条 system reminder；Read 工具的截断语义按状态逐条说明（`budget` / `stale` / `superseded`）；planner 提示词现在要求计划文件使用 `YYYYMMDD-<slug>.md`；中文 bug 排查的结论比较类问题（「哪个结论更对 / 哪个更正确」及变体）按结构匹配、无需持续追加短语列表，普通代码审查请求仍不会触发故障调查工作流；新文件「发挥创意且全面」改为具体指令——覆盖请求隐含的边界情况、不虚构额外范围。
- 默认请求输出 token 上限（`max_output_tokens`）从 `32000` 提升到 `64000`，工具密集和推理密集的回合更不容易在响应中途被截断。实际请求上限仍取全局上限、模型 `limit.output` 与剩余上下文空间三者中的最小值。全局上限只对**未声明 `limit.output`** 的模型参与输入预算推导：这类模型会为输出预留更多窗口，因此推导出的输入预算变小、自动压缩会更早触发。声明了自己 `limit.output` 的模型按该值推导预算，不受全局上限影响。未配置 `limit.output` 的模型会直接按新上限发起请求，若后端实际输出能力更低且在服务端校验 `max_tokens`，请求可能开始被拒绝——请为这类模型声明 `limit.output`，或设置 `max_output_tokens: 32000` 保持旧上限。
- 只读 shell 输出与 JSON 文档在上下文剪裁前保留更久：无副作用的检查类命令使用专门的 `context.reduction.shell_read_only_age_turns: 3` 阈值，非行式日志的 JSON 文档保留到过期阈值，不再提前骨架化。
- 上下文剪裁生成的搜索摘要现在在字节预算内保留完整的 `path:line` 位置清单，不再收缩成笼统的省略标记，模型仍能定位到每一处报告的匹配。
- 写后 LSP 诊断现在会对当前工具工作目录内的文件显示相对路径，目录外文件仍保留绝对路径。这样能缩短 `write`、`edit`、`apply_patch` 的结果和模型上下文，同时不改变 LSP 运行时内部的文件身份。
- 工具结果只会在被编辑文件匹配某个已配置的 LSP server、或产生 Ruff 等直接后端诊断时附加写后 LSP 诊断。只改动没有 LSP 覆盖的文件（例如 Markdown 文档）时，不再把本会话更早编辑其他文件残留的缓存诊断带进结果，避免把无关错误误归因到当前补丁。
- 语言服务器的工作区根现在按文件发现：对每个匹配的文件，Chord 取它向上最近一个包含任一 `root_markers` 的目录（不越过项目根）作为 LSP 工作区根，没有匹配则回退到项目根。同一服务器名可以按根各起一个实例，因此嵌套前端包（例如仓库本身是后端项目、前端在 `frontend/` 子目录）会得到 root 定位到该子包的语言服务器，直接在包内找它的 `node_modules`、`tsconfig.json` 等包级配置。此前总是以仓库根作为工作区根，导致这类结构下 `typescript-language-server` 找不到它的 TypeScript 安装。同一服务器名最多保留 8 个存活实例，因此扫过标记目录更多的 monorepo 时会关掉最久未使用的实例，而不是不断累积语言服务器进程；下次读取其根下的文件时再重启。
- Pyright 未配置 Python 解释器时，Chord 不再只检查语言服务器工作区根目录本身，而是从该目录向上逐级探测 `.venv`/`venv`/`env`，直到 Chord 项目根为止。嵌套的工作区根（例如靠 `root_markers` 获得独立根的 `frontend/` 子包）因此也能命中位于其上级的 venv，比如仓库根下配置的那个。
- 模型在剪裁后重新获取过的工具输入不会被再次剪裁（`recalled_input_protect`）：重读被裁的文件或重跑被裁的查询会在本轮循环内持久保护该证据。
- `yy` 复制 `edit` 工具卡片时，现在用 `## old_string` / `## new_string` 两段展示替换文本，取代统一的 diff；只有启用时才增加 `## replace_all`，默认复制结果更精简。
- `write` 不再因为目标文件在读取后被修改而拒绝写入。它会把之前的非空内容备份到当前会话目录并继续写入；只有模型未见过的改动（外部修改）才会触发提示和备份——与 agent 自己最近一次写入或编辑一致的内容视为已知，直接覆盖，不提示也不备份。工具结果会提示文件已变化，并且只有确实创建了备份时才给出备份路径，同时标明每条备份对应的源文件，模型和用户看到的是同一段文本：备份只是尽力而为，不能对一方声称存在安全网却对另一方隐瞒。备份失败不会阻止写入，只记录在本地日志里。模型从未读取过的文件在内容可读时同样会先备份，写入始终继续，具体见下条。
- 源码构建现在要求 Go 1.27.0+，第三方依赖也已刷新。其中有一个不是正式发布版本：LLM 流式路径使用的 JSON 解码器被钉在上游未打 tag 的提交上，因为目前没有任何正式版本的构建约束接纳 Go 1.27，而正式版本会静默回退到更慢的标准库解码器。依赖审计中记录了这个 pin 以及解除它的条件。
- 并行工具调用现在只要参数流式接收完毕就立即离开接收状态，不再等整轮响应结束：OpenAI 兼容的 Responses 端点用 provider 的逐调用 arguments-done 事件立刻收尾，chat-completions 通道则以「下一个调用开始」作为前序已收完的信号，前面的卡片随即显示为等待执行，不再持续计数 `N chars received`。在 Responses 端点上，这还让符合条件的只读工具在自己的参数一收完就开始提前执行，缩短从最后一个参数字节到结果首次可见之间的等待。
- 上下文压缩的存档引用改为绝对路径：`on_after_compress` hook 的 `history_path` 字段和压缩 checkpoint 里的存档历史引用现在使用完整解析的路径（位于家目录下时缩写为 `~/...`），不再是以项目根为基准的相对路径。消费方拿到的路径可以直接使用，无需再解析一长串 `../`，深层项目布局也不会再产生冗长的相对引用。
- 工具调用现在会容忍声明字段之外多传的字段：只要必填和已列出的参数都正确，Chord 就剥掉不认识的字段照常执行，并在结果末尾列出被忽略的参数路径（例如 `Note: ignored unrecognized parameter(s): args.offset`）。工具卡会用浅色删除线标出未执行的值，包括不认识的字段和被重复 JSON 键覆盖的旧值。模型给出的参数和你在确认框里手动编辑的参数同样适用。必填缺失和类型不符仍然照常拒绝，模型能立刻自行改正。
- 工具卡错误态不再重复提示失败：去掉与 `Error:` 详情块冗余的状态标签（如 `Search failed`、`Failed`、`LSP query failed`），错误卡现在只保留 ✗ 标记和 `Error:` 详情；成功和取消态仍显示各自的摘要（`2 matches`、`Done`、`Stopped`、`Cancelled`）。
- `apply_patch` 现在会在调用方漏掉外层信封、但其余内容已经是合法当前格式时，自动补上 Codex 风格的 `*** Begin Patch` 信封；这样 provider 或 gateway 只剥掉最外层标记时，不会再把模型本来已经格式正确的补丁直接判失败。
- 对支持仅请求期动态挂载工具的模型，如果在请求进行中开启 loop mode，而冻结后的顶层工具面里原本没有 `done`，Chord 现在会在下一次 loop 请求里晚挂载 `done`。若冻结面本来就已有 `done`，则不会再重复挂载，避免同一请求里出现两份 `done` 定义。
- `read` 与 `read_artifact` 的 `offset` 参数现在按 1-based 起始行号解释（1 = 第一行），不再是 0-based 的跳过行数；传 `0` 或缺省都从第一行开始，因此把 `offset` 设成 `1` 想读文件开头时，不会再静默跳过第一行。工具卡标题与确认摘要会隐藏默认 offset（0 或 1），越界错误提示改为 1-based 建议值；结果没有行范围头时，read 卡正文行号从请求行开始。
- apply_patch 工具卡现在能在模型还在写参数时实时预览补丁：参数流式阶段卡片保持展开，显示不断增长的补丁文本并对 `+`/`-`/`@@` 做语法高亮，每个 `@@` hunk 还会带出同一行的分隔线；失败且没有实际应用 diff 时继续保留请求补丁预览，并与已应用内容分开标记，取代原来只显示字符数的提示；成功执行后才无缝切换为最终 diff。
- `edit` 与 `apply_patch` 的请求补丁预览现在完整渲染整段补丁，不再在 20 行处截断，模型和用户在参数流式阶段就能看到完整的计划变更。
- `edit` 与 `apply_patch` 的结果 diff 现在完整渲染，不再在 200 行处截断；超长 diff 交给 TUI 视窗的折叠/溢出机制处理，模型和用户都能看到完整的提交变更。
- 压缩后的 checkpoint 现在以 **会话锚点（session anchors）** 开头，并在递归压缩之间原样拷贝、不再重新推导：包括会话最初的请求、从你的纠正中提取的长期约束，以及你明确声明的约束（如「保持现有 API 行为不变」）。后来与旧约束矛盾的指令会取代旧约束，被取代的条目仍以 `~ ` 前缀留在锚点块里，模型能看到方向的改变，旧规则不会悄悄消失。checkpoint 还会带一份**历史地图**，列出最近归档的那些 `history-N.md` 文件和各自的内容主题，需要原文时直接用 read 工具读回对应归档，不用猜该打开哪个文件；更早的归档折叠成一行计数，并写明覆盖的范围。多次压缩后长会话的稳定性因此大幅提升。
- 压缩后的 checkpoint 现在会原样保留最新的用户请求和更大的最近尾部（约占上下文窗口 5%，优先按完整用户轮次保留），不再只留一小块固定内容；摘要重写旧历史后，模型不会丢掉你最后一次的请求，可以直接继续执行。
- 请求级上下文剪裁现在会保护以 `FAIL` / `--- FAIL:` 形式报告失败的命令输出（Go 和 Rust 测试运行器的输出格式）；此前这种输出即使包含唯一的失败证据也可能被摘要掉，现在模型处理期间能看到确切的失败行。
- 失败的工具结果在超过错误保留期之前保持完整：请求级剪裁不再摘要化模型正在处理的失败输出，LSP 诊断摘要会保留全部位置并按配置的策略限制阈值。
- 请求级上下文剪裁现在原样保留截断输出的 artifact 引用：`Full output saved to <path>` 这类通知行会带着完整路径送达模型，不再被从中间截断，模型按真实路径就能读取保存的完整输出；此前路径可能被截短，照着残缺路径去读只能得到 `file not found`。
- 工具结果只要在 50 KiB 预算内就会在首次使用时完整返回：行数很多或单行很长不再单独触发截断，模型第一次就能看到完整输出，而不是被引导去重读保存的 artifact。行数与单行长度限制现在只作用于已经超出字节预算的结果预览。
- 长思考卡片不再让界面卡住：已定型的 markdown 与逐行样式改为增量渲染（每次 flush 只处理新到达的 delta，而不是把累积的整段文本重新渲染一遍），超大卡片还豁免磁盘 spill，来回滚动时不再反复整卡重渲染。
- 思考类模型（DeepSeek 系）在输出预算全部耗尽在推理上、正文一个字都没产出就被截断时，恢复请求现在会把已累积的推理内容作为仅限本次请求的前缀回放，让模型从断点继续而不是重新思考。前缀绑定产生它的模型：切换模型或失去可见推理支持时会安全丢弃，且永不写入会话历史。
- 侧边栏的 `CHANGED FILES` 区块不再把长列表折叠成一行 `… and N more`：info panel 本身支持滚动，所以侧边栏跟踪到的每个文件都会渲染出来、滚动即可查看。条目顺序也改为最近编辑的在前，最新的改动排在顶部而不是沉在可见区域以下；每个 agent 跟踪的文件上限从 50 提高到 500（超出时丢弃最早的）。
- 压缩归档（`history-N.md`）现在以消息索引开头——每条消息一段：起始行号、块类型、首行摘录，超大工具输出标 `LARGE`。checkpoint 指引模型先读索引、只读需要的行区间；压缩后查历史细节不再需要整读归档、撞上截断，也不再因整读归档在 checkpoint 之后立刻把上下文顶回去。
- 切换到上下文窗口更小的模型时，如果当前上下文用量已经越过新模型的自动压缩线，Chord 会在切换后提前压缩：agent 空闲时立即启动自动压缩，turn 进行中则把下一次主模型请求延后到压缩应用之后，切换后请求不会再越过新模型的压缩线（也不会撞它的硬上限）；压缩应用后会出现一行一次性状态提示。
- 移除 Codex 低额度上下文表面冻结。受跟踪的 Codex 额度窗口剩余不足 10% 时，Chord 不再冻结上一次的请求级剪裁结果、系统提示词和工具定义。这套冻结只是为了在额度耗尽后让 `stop_reason=tool_call` 链继续跑到 `end_turn`，而 Codex 已不再是这个行为。现在无论额度多少，剪裁与提示词 / 工具表面刷新都走同一条路径：新启用的 MCP 工具、权限变更、更新过的 memory 文件会在下一次请求就传达给模型，不再在额度窗口末尾被压住——当初为此接受的「模型视图与运行时状态短期不一致」也随之消失。请求进行中执行 `/loop on` 也不再冻结该请求已准备好的前缀；跨 turn 的普通稳定前缀复用不变，仍然保持 prompt cache 命中。
- `grep` 现在接受 `patterns` 列表作为 `pattern` 的别名，任一 pattern 匹配即算命中该行。每个条目各自保留语义：不是合法正则的条目单独按字面文本匹配，不会把列表其余部分一起降级成字面文本，某个条目的内联标志也不再泄漏给其他条目。空条目会被忽略，整个列表全为空则直接报错，而不是静默匹配所有行。
- 可选工具参数上的显式 `null` 现在等同于未提供该参数，不再判为类型错误。模型往往会把声明过的属性逐个填满，表示「没有提供」的 `null` 不该再换来一次往返；工具结果会说明哪些参数被忽略。必填参数不受影响：那里的 `null` 仍会以指明字段名的类型错误失败。
- `chord cleanup` 现在会在逐行结果之后输出一行汇总：以 `sessions` 为例，会话目录与空壳项目目录分开计数（空壳目录里只剩一个 `project.json`），并给出本次释放的总字节数。其他类别显示条目数与总大小；dry-run 时措辞为 `would remove`，真实删除时为 `removed`。
- SubAgent 现在会在主 agent 开启 YOLO 期间继承该模式：原本需要 `ask` 确认的普通工具（文件编辑、shell 命令）直接放行，不再弹出共享确认框，与主 agent 自身的绕过行为一致。继承的 YOLO 不会放松任何 `deny`（只读 worker 的 `write: deny` 仍然生效），`handoff`、`delegate`、`cancel` 等受保护控制工具也仍按各自规则与确认流程处理。继承是即时的：关闭 YOLO 后，SubAgent 的后续调用立即恢复确认。
- 新增一批网关兼容设置：`reasoning.effort_map` 把规范 reasoning effort 映射成 provider 实际接受的 wire 值；`compat.chat_completions.infer_finish_reason` 对结束流时不发 `finish_reason` 的网关推断为正常的 `stop` / `tool_calls` 完成，而不是当成中断；`compat.chat_completions.requires_tool_result_name` 与 `requires_assistant_after_tool_result` 适配这些网关对 tool result 形态的要求。

### 修复

- 恢复会话时保留委派任务最近一次续跑的状态和已保存结果，不再让较早的子代理快照把任务退回先前的执行轮次。
- `notify` 只向当前角色展示可用字段，并拒绝仅能向上级汇报的角色发送定向回复。请求回复必须带 `correlation_id`，不接受 `subtype` 或 `payload`，工具参数说明不再引导模型发出无法投递的调用。
- 收尾调用误用了可选结果字段的委派任务不再被销毁。`complete` 的 `result_type` 需要与 `result` 或 `result_ref` 成对出现，此前只提供其中一侧会在一次纠正机会用尽后直接结束任务——为了一小块可选元数据，丢掉摘要、修改文件清单以及其他所有已校验字段。纠正预算用尽后，现在只丢弃这一组字段，完成信息带着其余交付内容正常收口，并把这次丢弃记为一条遗留限制。其他各类拒绝仍然会让任务失败。拒绝消息还会指明这些字段所在的位置（worker 曾把 `result_type` 嵌进 `result` 里来回应「result_type is required」，于是同一处校验连续失败两次），并说明不携带机器可读结果的完成该如何显式声明。
- 状态栏中聚焦 worker 的 token 与费用读数不再在它 park 时跳变。运行中的 worker 按 runtime 实例计费，park 后的却按任务的实例历史求和，于是一个进入第二次 attempt 的任务会隐藏它此前的 attempt，直到它停止运行的那一刻；现在两侧都按任务求和。token 总数此前还来自两个对「输入侧是否包含缓存前缀」看法不一致的累加器（provider 上报原始 input 字段的口径各不相同，只有用量账本会归一化），因此状态栏现在对所有 agent 都读账本——与它旁边的费用胶囊和用量面板同一口径。
- SubAgent 现在被明确告知只有 `complete` 调用会到达它的 owner。缺少这条说明时，worker 会把交付内容写两遍（一遍是 assistant 正文，一遍是调用参数），而被读取的始终只有那个调用。
- 侧边栏的 `AGENTS` 区块不再把长列表折叠成一行 `+N more`：info panel 本身支持滚动，所以侧边栏跟踪到的每个 agent 都会渲染出来、滚动即可查看。此前 agent 超过 10 个时尾部会被整个丢弃，一旦排在前面的已完成条目足够多，仍在运行的 worker 就可能被隐藏起来。agent 数量在上游由 `delegation.max_children` 约束，因此展开后的列表仍在面板滚动可覆盖的范围内。
- 侧边栏 `AGENTS` 列表现在会把正在执行的 SubAgent 排到已完成和等待中的 agent 之前。排序顺序之前漏掉了 `running` 状态，导致真正在干活的 worker 掉进默认（最低）桶，反而排在已完成 agent **之下**——与「活跃 worker 优先」正好相反。现在 `running` 与 `streaming`/`executing` 同处最高优先级，`error`/`failed` 与 `cancelled` 一起固定在最末；main agent 仍不受自身状态影响、永远排在列表首位。
- Responses 服务商重新发送工具描述。此前每个 JSON function tool 只声明了名字与参数 schema，整层「每个工具自己的使用规则」在 OpenAI Responses 与 Codex OAuth 传输上被静默丢弃（`todo_write` 的使用时机、`done` 要求的报告结构、`read`/`shell`/`compact_context` 的语义，以及所有 MCP 工具的唯一说明，默认配置下约 17 KB），而 Anthropic 与 Chat Completions 服务商一直正常携带。因此 loop 模式里「按其工具描述中的报告结构」这类指令，指向的是模型根本没收到的文本。freeform `apply_patch` custom tool 仍使用它自己的 Codex 原文描述。由于声明的工具面发生变化，这些服务商上已有的 prompt cache 会失效一次，随后重新填充。
- freeform `apply_patch` custom tool 不再强制 Responses 请求使用 `parallel_tool_calls: false`，gpt-5 及之后的模型恢复文档所述的 `true` 默认值。该字段限制的是一次响应最多能携带多少个工具调用，而这正是提示词要求模型对独立只读查询做批量输出的前提；这些调用之后是否真的并发执行，由本地工具管线决定，它本就会串行化有依赖和有副作用的调用。若某个网关拒绝这一组合，仍可在服务商、模型或变体上显式配置 `parallel_tool_calls: false`。Codex 压缩请求在未配置时依旧省略该字段。
- 提示词、工具描述与运行期指令现在统一按工具的注册名引用工具（`` `done` ``、`` `todo_write` ``、`` `delegate` ``、`` `notify` ``、`` `complete` ``），不再使用 `Done`、`TodoWrite` 这类 PascalCase 写法。工具名查找区分大小写，模型照抄提示词里的拼写可能发出运行时无法识别的调用。用于解析而非调用的结构化前缀（`Done rejected:`）与面向用户的界面文案保持不变。
- SubAgent Task Closure 提示不再在角色没有 `escalate` / `notify` 时仍要求 worker 用它们上报阻塞。该段现在改为指向 SubAgent Coordination 段，两段由同一份可见性快照渲染，因此不会再出现「`notify` is unavailable in this role」与「use Notify」自相矛盾的情况；「## Your Task」的收尾指令也从同一份快照解析上报路径。
- 压缩检查点不再被虚假失败和文件正文占满。成功的工具输出只要正文里出现 `Error:`（源码、测试数据、diff 或搜索命中都会），就被当成失败结果，于是普通的读取和检索被当作「最新失败的工具结果」保留下来，挤占检查点有限的原文摘录预算，还让后续对话以为有好几个未解决的阻塞。现在由明确的工具状态决定成败，只有早于状态记录的旧会话记录才回退到读正文判断。重复失败也有了数量上限，同一个反复出现的错误不会再挤掉你最新的请求。另外，用 `@` 附带的文件不再被当成你下达的指令：以前计划或文档里出现「必须」「不要」这类措辞，就会变成长期约束，而且文件早已改写后，旧文本仍可能作为约束反复出现。文件内容仍会作为引用证据保留。
- 完整的待办列表现在能挺过上下文压缩。检查点原先只要求摘要模型按相关性给待办分类，却没有任何机制保证它全部列出，因此长会话里的待办可能在工作尚未完成时就消失。现在 Chord 会把压缩前的完整列表直接写进检查点，相关性分组仍然保留在旁边。
- `edit` 与 `apply_patch` 工具现在共用同一套标点容错兜底：当精确匹配与尾随换行匹配都失败时，全角 CJK 标点（`,` `;` `:` `.` `!` `?` `(` `)`）与破折号也被视为与 ASCII 形式等价，与已有的弯/直引号容错并列。分隔标点后（或闭括号前）的一个空格，以及两个词字符之间的一个空格（`diff and` 与 `diffand`），被视为可选，因此 `：`、`: ` 与 `:the` 会匹配同一段文本。这覆盖了把 `": "` 编码为单个 token、随后又重现为 `：` 或丢掉空格的模型。未改动的上下文仍保留文件原有标点，歧义匹配仍以「found N times」报错；其余空白（缩进、双空格、制表符、引号与破折号两侧、换行符）依旧有效——真正的布局差异仍以重读提示失败，不会被静默套上错误的编辑。
- 当诊断仍无法精确定位失败时，`edit` 与 `apply_patch` 现在会定位最接近的匹配并引用确切的文件文本：edit 报告最接近的块，给出绝对文件行号和相对 old_string 的差异行，并引用文件与 old_string 的原始文本，让模型据此重建的重试能真正匹配；apply_patch 在该 hunk 合法搜索窗口内指出与缺失 hunk 行最接近的文件行。歧义的容错候选不会给出与歧义提示自相矛盾的最近建议；两边的扫描都有工作量上限（长度预过滤加 rune 配额），没有任何候选达到 0.6 相似度阈值时退回通用的重读提示。
- `apply_patch` 的 hunk 匹配现在把标点／空白容错作为单独一步处理，而不再把它叠进精确匹配的级联里：容错匹配若落在多个位置，会列出歧义行号并拒绝应用（`punctuation/whitespace-tolerant matching is ambiguous at lines 1, 3, 5`），不再静默取第一个匹配。同一行同时存在行尾空白和标点差异时仍能匹配；`edit` 与 `apply_patch` 的失配提示现在也用一致的方式引用文件和模型给出的行，模型照抄重试时行尾空格与空行依然可见。
- 流式接收 freeform `apply_patch` 调用时不再对每个参数分片重新序列化整个 patch。规范的 `{"patch": ...}` 参数对象只在参数接收完成时构建一次（那也是唯一会读取它的时机），消除了随 patch 体积平方增长的开销（60 KB 左右的 patch 从数十毫秒的序列化开销降到约十分之一）。TUI 中逐步增长的 patch 预览不受影响。
- 非本次编辑文件的缓存 LSP 诊断，只在相关、新增且 fresh 时才会附加：必须与编辑文件同目录，每个问题每个会话只报告一次而不是在后续每个工具结果里重复，并且自诊断发布以来磁盘已变化的文件会先被跳过，直到 Chord 同步该文件并确认收到新诊断。后续编辑不会重复复述模型已经拿到的问题，只报告发生变化的部分；而被其他 agent、文件复制或 `git checkout` 还原修复掉的问题会停止报告，不再从缓存里继续报出来。恢复会话时从恢复的对话记录里还原抑制状态，而不是重复播报其中已经可见的诊断。
- 当 `edit`、`write`、`apply_patch` 或 `delete` 检测到文件在模型上次观察之后被磁盘修改时，漂移警告现在会说明变化发生在多久之前（例如「约 45s 前」），帮助模型区分「还有活跃的外部写入者」和「状态已稳定」。只有单文件调用才会给出这个时间——涉及多个文件时，任何一个的时间戳都会误导对其他文件的判断；该时间也是尽力而为的：只在 24 小时内、且不早于 runtime 启动时间时显示，恢复的会话里 runtime 启动时间晚于会话本身的开始时间。
- 工具卡片改用 `▸`/`▾` 折叠标记替代文字展开提示，折叠卡片不再显示行数摘要（`N more lines`）：标记是 `Space`/`Enter`/`o` 可切换卡片的唯一指示。卡片默认状态有变化：完成汇报（`complete`/`escalate`）与委托任务卡默认展开，本地 `!` shell 卡在输出到达后展开，其余工具卡默认折叠（`write`/`edit`/`apply_patch` 结果到达后仍会展开）。
- 终端通知现在按 runtime 生命周期统一触发：只有 main agent 与所有 SubAgent 的真实工作都完全停止时才发完成提醒；有排队输入、仍会继续运行时保持静默；权限、Question、Handoff 和 loop 决策这类明确等待用户输入的状态会立即提醒。会话、model pool、MCP 等控制操作回到 idle 时不再播报「Ready for input」。idle 仍会送达 runtime 与 headless 消费方，等待用户输入则另有明确的 `notification` 事件。
- 本地终端卡片不再把命令输出末尾常规换行误算成隐藏行，只有展开确实能显示新内容时才提示 `[space]`。用 `yy` 复制本地命令时，卡片标签现在是 `TERMINAL (!):`，不再误标成 `User:`；复制多张卡片时也会稳定保留 `User:`、`Assistant:`、终端与工具卡的边界。
- 恢复会话时，输出以换行结尾的本地终端运行不再退化成普通用户消息。`/export` 也会用同样的干净 `TERMINAL (!)` 格式导出这些运行，不再泄漏仅供恢复使用的机器可读载荷记录。
- 卡片复制现在对所有卡片类型保持一致：`ERROR`、状态和边界卡带明确标签而不是裸文本，`skill` 卡按名称/路径/正文复制而非原始 JSON 参数，工具结果卡为附带图片保留 `[image: ...]` 占位符。
- 用 `(`/`)`（匹配括号块跳转）和 `j`/`k`（聚焦块导航）跳转后，视窗不再在下一次流式更新时被拉回底部：移离尾部的视窗会停止跟随尾部，agent 继续运行时你跳到的位置保持不动。落在底部（或滚动到接近底部）时仍像以前一样跟随。
- 手动切换 model pool 时不再弹出通用的模型切换提示或终端 idle 通知。runtime 与 headless 仍会完整发送 idle 事件，让本地和远程客户端正确清除 busy 状态；fallback 和真实任务完成通知也会继续保留。
- `edit` 失败时，工具卡现在把 `old_string → new_string` 显示成带语法高亮和增删行背景的替换预览，不再把多行代码压成带转义符的 JSON。`replace_all` 与可操作错误会分段显示；复制卡片时仍能拿到未截断的精确字符串。
- 修复 Edit 工具卡在删改行数不一致的 diff 块里丢行的问题。此前一个 hunk 把两行替换成一行（或一行替换成两行）时，多出来的删除/新增行会丢掉整行背景，甚至整个从 diff 视图里消失。
- `apply_patch` 工具卡片现在明确标注每一段的含义：计划涉及的文件列表是 `Targets:`，部分应用中已提交的部分是 `Applied changes:`，提交的输入是 `Requested patch:`；完全成功的 diff 直接展示，不再加段标签。部分应用的补丁会把已应用摘要、`Error:` 文本和 `Diagnostics:` 拆成有序的独立段落，不再糊在一起，也不再重复上方 diff 已经展示过的请求补丁。目标行、操作行和补丁行改为用 `…` 截断而不是折行，这样一个文件或一行补丁始终占一行，窄终端下卡片结构不会散架；复制卡片（`yy`）拿到的仍是未截断的完整文本。中间被省略的超长 diff 行现在会在 `…` 标记处保留 diff 行背景色，不会在色带上留下空洞。
- 状态栏的「Since HH:MM」锚点不再随后台压缩漂移：压缩期间的周期性心跳会重复发出同一活动事件，旧逻辑每次都会重置计时器，显示的开始时间可能每个心跳间隔就前跳一次。同类型重复保持原始起点，真正的活动切换仍会刷新锚点。
- 后台压缩不再覆盖前台的实时状态。压缩的启动、等待草稿就绪与保活心跳都不会再顶掉状态栏上正在运行的主模型或工具状态；前台工作结束时活动栏立即交还，不必等到下一次心跳。压缩的生命周期与取消改为通过原子显示状态投影，异步生产者不再直接读取事件循环状态；超长上下文触发的压缩也改走主事件循环，使请求收尾、重试上限与槽位交接与该轮其余状态保持有序。前台与后台的压缩指示器共用同一个平稳的 1 秒动画节拍，传输进度在拿到字节数或流事件任一信号时就开始显示。
- 主模型正常以 `stop` 结束时，Chord 不再因为 Agent 回到 idle 就立刻新建一轮自动压缩。阈值信号会保留到下一次主模型请求准备阶段再启动压缩；如果 stop 之前已经有压缩在后台运行，Chord 不会取消它，压缩仍会在下一个安全的 continuation 或 idle barrier 应用。
- 「模型不支持 image/PDF 输入」的提示改为每个模型只显示一次，不再每次请求都弹。切到不支持图片/PDF 的模型时，即使会话里已带图片或 PDF 内容，后续每一轮或每一次请求都不会再重复提示；再切到另一个同样不支持的模型会出现一次新的提示，用户输入被丢弃与工具结果被丢弃两类情况各自独立提示。
- MainAgent 的排队输入不再等整条模型 fallback 链结束后才处理。Chord 向下一个 fallback 模型发请求前，会先把此时已经排队的用户消息写入对话，并随该请求一并发送；请求发出后才到达的消息仍等待下一个安全边界，已经在途的请求不会被改写。
- 文件路径拼写建议不再扫描会话工作目录或工具配置根目录之外的目录，也会阻断通过符号链接祖先越界的情况。其他位置的绝对路径不会再把无关文件名带入工具结果和模型上下文；home 目录内的路径仍可获得精确、受限的建议。
- OpenAI 兼容 chat 流现在除了 `reasoning_content`，也能识别通过 `reasoning` 或 `reasoning_text` 返回的可见思考过程。网关把同一段增量重复写进多个别名字段时，Chord 会按该顺序取第一个非空字段，不会重复显示或回放思考内容。
- 长上下文定价档现在按完整提示词大小选择，并计入缓存读取与缓存写入 token；请求跨过配置阈值后，会使用正确的输入、输出与缓存费率。
- 文件变更统计现在会合并同一路径的工作区相对形式与绝对形式；恢复会话更新项目根目录后也能正确合并，并按最后一次操作判断文件最终是已删除还是已恢复。
- 请求级上下文剪裁不再摘要模型从未看到过的新鲜工具输出。结果在首个能对它作出反应的请求上就已是 age 1，此前 `shell_success_age_turns`/`read_like_age_turns` 默认值 1 会让大小类规则在模型完整看到大体积成功输出之前就将其摘要；两项默认值升至 2（硬编码的 diagnostics 规则同步跟进），保证每份新鲜的成功输出恰好被完整看到一次。已失效或已被覆盖的读取仍立即渲染有效性标记：它们跳过年龄门控和 high-risk/diff 保护分支，而不是继续回放陈旧的文件内容。
- `write` 不再因为本会话没读过现有文件、或当前内容无法读取（例如读权限被拒）而拒绝写入。当前内容可读时，覆盖前会把旧内容备份到会话目录，结果中提示文件已变化并给出备份位置；内容无法读取时，写入仍然继续，只是没有备份、结果里只有提示；被丢弃的流式写入会保留新内容，不会把文件截断成空。覆盖模型自己最近写入或编辑过的内容时依旧不提示、不备份。
- 自动压缩在 prompt cache 命中时不再「失明」。阈值此前直接比较上报的 `input_tokens`，但 Anthropic 风格 wire 把缓存前缀报在 `input_tokens` 之外，部分 OpenAI 兼容中转只报未缓存的余量，于是缓存命中的请求看起来像近乎零的 prompt，并污染字节校准。现在会把用量归一化为完整 prompt，且阈值比较响应后的上下文基线（完整 prompt 加输出）——下一个请求会同时回放两者，只比较 prompt 会让压缩晚一个请求才触发。
- 服务端自行开启 thinking 的端点（网关后的 DeepSeek 系列）在请求侧 reasoning 被关闭后，不再沿「reasoning_content must be passed back」 400 逐级降级：当前轮的空 reasoning 填充现在即使 thinking 控制字段已被剥离也会执行，空字段即可满足存在性校验。
- 已完成轮次的明文 `reasoning_content` 和无签名 thinking 块默认不再回放给后端。多数 thinking 模式后端只校验最后一条 user 消息之后的 reasoning，更早轮次的 reasoning 会在服务端被丢弃，因此回放的历史每次请求都计费却从未被使用——在受影响端点上占大型请求的一半以上。当前轮 reasoning 以及带签名或 redacted 的 Anthropic thinking 块不受影响。契约要求完整 assistant 历史的后端（DeepSeek 在请求带 tools 时、Kimi K3 / `keep: all`、Qwen `preserve_thinking`、GLM `clear_thinking: false`）通过新增的 `compat.reasoning_continuity.preserve_history: true` 保留历史；模型配置指南中的相应模板已同步设置。
- 因历史改写（上下文压缩、会话恢复）破坏对话前缀绑定、被 API 拒绝回放的 Anthropic thinking 块不再让整个 turn 失败。Chord 能识别这类 invalid-signature 拒绝，丢弃 thinking 块重试一次，让模型基于该轮正文和已完成的工具事实继续；前缀绑定仍然有效的签名块和 redacted 块继续原样回放。
- 当 OpenAI 兼容端点在 reasoning 启用时拒绝 forced `tool_choice: required`，现在可以按模型配置 `compat.forced_tool_choice.suppress_in_thinking: true` 关闭强制工具选择。DeepSeek V4 Chat 模板已启用该项；Responses 接口支持 `required`，对应模板会保留强制工具选择。是否降级按 request override 最终生效的请求判断，但有一个有意的例外：replay 兼容路径关闭 reasoning 时只剥离请求侧的 reasoning 字段，并不会关掉服务端 thinking，因此这类请求仍然抑制强制工具选择，不会在模型仍在思考时把 `required` 发出去。
- DeepSeek V4 Responses 续跑不再报 `reasoning_text must be passed back to the API`。Chord 现在会保留并回放原生明文 reasoning item；从其他模型切换导致原生 reasoning 无法回放时，会把对应的历史工具调用轨迹改为文本记录而不是结构化 `function_call`，续跑不再依赖缺失的 reasoning。DeepSeek V4 Responses 配置示例通过 `compat.reasoning_continuity.mode: openai_visible` 启用跨模型兜底。
- 同一份 read 输出既重复、又已失效或被取代时，上下文剪裁现在始终使用稳定的有效性标记，不再反复让 prompt cache 失效。
- 上下文压缩遇到卡住或完成事件不匹配时会正常恢复，不再一直停在运行中并阻止后续自动压缩。草稿生成现在有明确截止时间，迟到结果不能跨会话生效（压缩收尾时切换会话会提示稍后重试），压缩模型调用也会计入用量统计。
- 环境信息与 AGENTS.md 会话指引现在会出现在 MainAgent 和 SubAgent 的每次请求中；压缩或恢复会话后仍然保留，同时不会反复让 prompt cache 失效。
- 普通代码审查请求不再触发面向故障排查的 bug 分析工作流。
- planner 不再把每个请求都变成一轮规划。只读审查与直接提问会被直接回答，不再强制产出 plan 文件与 Handoff 调用；被拒绝的 Handoff 改为修订既有的 plan 文件，而不是新建一个 plan 编号。
- SubAgent 的自动恢复请求不再被排队的用户输入静默取消。当模型只返回纯文本、流被瞬时传输错误截断、或完成因参数无效被拒绝时，Chord 会发出一次有上限的恢复请求；但此前该请求发出时「请求进行中」的闸门已被清空，事件循环因此把该 SubAgent 视为空闲：它可能取走排队中的用户消息并开启新回合（新回合会取消这次恢复请求），或者直接把该 SubAgent 挂起。现在这些恢复路径会在发出请求前重新置位该闸门，与既有的上下文超长恢复路径保持一致；同时也避免了模型池切换因漏判而在请求中途替换 LLM 客户端。
- TUI 里的工具调用头部在窄终端下被截断时，不再丢掉工具名的颜色。原先的兜底截断会一并抹掉所有 ANSI 转义（包括工具名的蓝紫色加粗样式），于是头部超出卡片宽度的工具（最常见的是 MCP 工具，如 `mcp_*`，名字本身长、再加上参数摘要后几乎必然超出）会退化成终端默认色，而名字较短的内置工具颜色正常，看起来就像两类工具名颜色不一致。现在头部截断改用 ANSI-aware 截断，保留工具名的颜色和加粗，任意宽度下每个工具名（无论 MCP 还是内置）都是蓝紫色加粗。
- 当输出上限在模型产出任何内容之前就被触及时，回合不再静默结束。推理可能耗尽整个输出预算，使响应既没有工具调用也没有可见文本；而既有的截断恢复机制只在存在畸形工具调用时才会介入，因此这种形态会落到普通的「无工具调用，转入空闲」路径——没有警告、没有错误、界面上也没有任何内容，整段记录在一张 thinking 卡片之后就停住了。现在 Chord 会用一条引导模型立即行动（而非继续推理）的恢复提示重试这种响应，重试次数受既有的两次上限约束；若反复触及上限则报告明确的错误。这种形态不会尝试自动压缩，因为原因是输出预算而非输入过大。若被截断的响应确实带有文本，则保留这段部分回复，并提示它并不完整。
- 空闲终端通知不再播报用户已经读过的内容。此前通知文案会向前查找最近的 assistant 或 error 卡片，因此当某个回合的回复始终没有出现时（例如上述输出上限截断），播报的是同一回合中更早的过程叙述——往往是一句以冒号结尾的话，读起来像「仍在进行」，而不是「已停下，等你」。现在查找会在工具卡片和用户卡片处停止，当回合没有产生属于自己的回复时退回到中性的就绪文案。
- 当 Anthropic 兼容网关把一个完整的 `tool_use` 块插入某个 thinking 块中间时，该 thinking 块不再被拆成两张 TUI 卡片。这类网关会交错发送 content block（先是 thinking delta，然后是一整个工具调用，再是*同一个* thinking 块的剩余部分），而此前开始工具卡片会顺带定型并摘除正在流式输出的 thinking 卡片，导致剩余 delta 另起一张卡片，且通常断在词中间。现在 thinking 卡片会保持挂载直到它自己的 `thinking_end` 到达，因此显示的思考耗时也覆盖整个块，而不只是续写的尾段。真正的终结点（回合结束、取消、错误、idle）仍会定型未收到 `thinking_end` 的 thinking 卡片并计算兜底耗时，行为不变。
- Handoff 现在与其它控制流确认保持一致，不再看起来立即成功。选择器打开期间，handoff 工具卡只显示计划路径、不带成功对勾；确认目标后才显示 `✓`；拒绝时把理由直接显示在卡片上（`✗ handoff: 计划 … rejected reason: …`），而不是只作为后续消息出现。单独的「Plan saved to:」assistant 卡片已移除——路径由 handoff 卡本身承载。按 Esc 退出选择器现在会明确取消 handoff，而不是静默悬空。候选列表只包含当前角色之外的主 agent 角色；无论是 headless 客户端还是本地选择，只要指定的目标不可用、或执行准备失败，工具卡都会记为错误而不是成功。阅读计划与选择目标所花的时间计入 TIME 面板的 `User wait`（不会计入 `Tools`）；headless 的 `handoff` 命令在 `accept`/`deny` 之外新增独立的 `cancel` action。
- 上下文剪裁生成的搜索摘要不再静默丢失省略元数据。此前当所有文件分组都放进了渲染列表、但末尾的「其余行已省略」标记超出字节预算时，该标记会直接消失，摘要看起来像是完整的；现在会回收已渲染的分组为标记腾出空间，摘要始终报告省略了多少文件、匹配和其余行。
- 上下文剪裁的重复调用匹配现在只信任明确成功的结果：失败的尝试不再掩盖同一调用此前的成功运行，大整数参数在归一化过程中保持精确身份。
- 每一种任务终态转移现在都经由同一 journal 路径结算：取消、过期与停止的任务都会留下一致的持久化 settlement，而不是仅翻转记录状态。
- 流事件的回放拒绝现在以事件实际携带的 status 为准：没有显式 HTTP status 的 SSE 事件保持可重试而不被猜测为终态，携带真实 status 的 WebSocket 帧按其分类。
- 不带工具标记的请求不再发送只对带工具请求有意义的字段。Chat-completions 请求在未声明工具时省略 `parallel_tool_calls` 与 `tool_choice`，Anthropic messages、Gemini generateContent 与普通 Responses 生成请求也相应省略 `tool_choice` / `toolConfig` / `parallel_tool_calls`；原生 Codex 压缩请求继续遵循专用 wire contract。OpenAI 兼容端点在未提供 `tools` 时收到 `parallel_tool_calls` 会返回 HTTP 400，导致 `chord doctor models --model ...` 这类无工具的探测请求失败。
- 协调用 JSON（agent 请求、任务组、settlement）在 rename 前会 fsync；恢复时遇到损坏文件会隔离并重建，而不是中止恢复或向坏文件续写。
- 用量账本扫描现在容忍其他版本写入的 `usage.jsonl` 行中的未知字段与空 event id，不再丢弃整个账本。
- 从渲染输出重新解析的 LSP 诊断会与服务器推送的诊断去重；服务器为已 review 的文件推送更新时，review 计数也会刷新，侧栏不再显示过期或翻倍的数字。
- 多文件编辑的 LSP 诊断反馈更紧凑：每个文件的新增/已解决计数并入该文件块的标题，不再把每个路径重复两遍、也不再把一层变更摘要嵌进另一层。
- 工具卡片头部现在按模型的原始写法保留小数与大整数参数值，不再经 float 格式化往返。
- 相邻的 markdown 加粗片段（`**a****b**`）在 TUI 中正确渲染，不再泄漏星号字面量。
- 复制助手卡片里的鼠标选区不再丢掉行首字符。把屏幕列换算回文本所依赖的每行缩进宽度，此前整体下移了卡片底部 padding 与 margin 的行数，于是每一行都按邻行的缩进来量：在代码块里选中文本时，若附近某行发生了软换行（软换行会加一段悬挂缩进），复制出来的内容就少了开头两个字符；这些行上的双击选词也会选错边界。
- WaitingMain 过期清扫不再与任务复活竞争：结算过期的 parked 任务时，会在 settlement journal 锁内复核该任务仍处 parked、仍在等待且仍已过期，因此在此窗口内被直接回复复活的任务不会被从存活 attempt 下取消。停止 parked worker 时若 attempt 被并发变更，现在会如实报告冲突并建议重试，而不是声称任务消失；cascade 取消在 settlement 冲突落败时会将运行时钉到已结算的终态，使其仍可被 park。
- 协调用 JSON 的原子写入现在在 rename 后对父目录 fsync：写入刚完成即崩溃时，agent 请求、任务组与 settlement 不会再回退到上一版本，重新打开标识符复用的口子。
- 会话元数据（`session-meta.json`）的写入获得同等待遇——rename 前 fsync、rename 后同步目录：改标题、`/mcp enable` 或 fork 刚完成即崩溃时，会话元数据不会再静默回退到旧版本。
- 退出流程现在会等待后台的 OAuth 元数据回填写完，而不是丢下可能写到一半的 auth 文件；等待配置文件锁的过程可被取消，退出不再因别的进程持锁而挂住。
- Gemini 的 thinking token 现在计入 output 用量与成本。Google 上报的 `candidatesTokenCount` 不含 thoughts、计费却按 output 价，此前重思考的 Gemini 调用会同时低估 output token 数与估算成本。
- 零用量的诊断事件（压缩生命周期与溯源、失败分类、超限恢复）不再抬高 `/stats`、状态面板与项目报表里的 LLM 调用数。它们仍完整保留在 `usage.jsonl` 中可供查看；已有的 summary 会在下次重建时自动修正。
- 持久化降级标志现在随会话切换复位：它描述的是诊断时所在的会话目录，`/new`、`/resume` 或 fork 后以健康状态开始，磁盘真有问题时首次写入会立刻重新降级。关停或切换期间与主动关闭竞争的写入不再给下一个会话捏造降级告警。
- 上下文剪裁不再把不可召回的输入注册进 discarded-input 集合：变更类 shell 输出与 edit/apply_patch 诊断的剪裁（其 key 内嵌完整原始参数，apply_patch 是整个 patch）此前会被记住整轮循环却永远无法转化为召回保护，导致该集合及其每请求克隆在长会话中无界增长。
- `lsp` 工具在向语言服务器发起查询前会先按当前文件内容校验光标位置：非正数坐标、超出文件末尾的行号、超出行内长度的字符偏移都会被直接拒绝，错误信息给出有效范围并建议重读文件，而不是表现为语言服务器侧的费解报错。查询失败的错误现在也会带上操作、路径与位置。
- apply_patch 工具卡片头部现在与结果里的路径摘要一致，用 `D` 前缀标注被删除的文件；删除操作的内容 diff 是有意隐藏的，此前仅含删除的 patch 卡片看起来与普通更新没有区别。
- 任务复活不再从复活侧与 WaitingMain 过期清扫竞争：attempt 决策现在读取当前任务记录而非调用方快照，最终提交时若任务已在复活期间被结算则退避。此前清扫在该窗口内胜出会被复活静默覆盖——注册表回退到存活 attempt，而该 attempt 的 cancel 结算已经存在，任务随后的真实完成从此永远无法记录。竞争落败的复活现在如实报告冲突，重试会开启全新 attempt。
- 从损坏 journal 的有效前缀恢复出的结算现在会在隔离后重新灌入新 journal。此前它们只存在于内存与任务注册表中，restore 却将其标记为已持久化，因此永远不会再被补写——注册表随后一旦损坏，这批结算的 existing-wins 保护会静默丢失，重放的 completion mailbox 便可能改写已定的结局。
- 终端标题的旋转动画不再在流式输出或工具执行期间突然加速。此前它除了按固定节拍推进，还会在每次活动/进度更新时额外推进一帧，繁忙的回合会让标题转得远比固定节拍快；现在只按标题 ticker 的节奏推进，前台、后台忙碌与 tmux 三档速度保持稳定。
- 会话恢复不再因上下文压缩而清空运行时 todo 列表：fallback checkpoint 布局不再把 todo 移入 stale/superseded 区，因此 pending / in_progress 任务在自动压缩后 `/resume` 或重启时仍然保留。只有摘要显式降级 todo 的压缩（即 Done 被拒绝且目标改变），恢复时仍会清空。
- Handoff 弹窗的拒绝原因输入框不再被二次换行：输入框原本按确认对话框的宽度排版，而 Handoff 弹窗以自己的（更窄）宽度渲染，textarea 已经折行的内容会被弹窗再折一次，硬切点可能落在单词或中文字符中间。现在输入框在弹窗展示、终端缩放与粘贴时都使用 Handoff 弹窗的实际内容宽度，Shift+Enter/Ctrl+J 插入的换行与自动折行都保持输入时的样子。
- 工具参数 JSON 里重复出现同一个键时，工具卡不再把参数名渲染两次：较先出现的那次会被丢弃，与 JSON「后值覆盖前值」的语义一致，卡片上显示的始终是实际参与执行的参数。
- 工具结果里「还有其他诊断的文件」一节现在先按最严重级别排序、再按路径排序，最重要的文件排在最前，同一组文件的顺序每次也稳定一致，不再随 map 遍历顺序变化。
- 被分块超时中断的模型响应，如果内容只有零宽空格（U+200B），现在会被当作空响应处理，走标准空响应重试路径记录错误并轮换 key，不再让 agent 静默空闲。此前 `TrimSpace` 不剔除零宽字符，这类「空但是不空」的响应会被误判为有效输出，绕过重试。
- 用户消息回放现在一边合并相邻文本 part，一边保持各 provider 期望的规范非空文本形态：当 multipart 用户消息里只剩空文本 part 时，Anthropic、OpenAI Chat、Gemini 与 Responses 都会补一个空文本块，避免发送 `content: null` 或 `content: []` 而触发网关 400。Responses 的原生回放现在还会按 `call_id` 重新挂接末尾工具结果，而不是假设工具完成顺序与调用顺序一致；这样真实 Responses provider 上的并行工具调用即使结果乱序返回、或 Done/Handoff 结果被延后，仍保持必须的 `function_call` → `function_call_output` 交错形态。由于序列化后的用户消息/工具历史形状发生变化，已有 prompt cache 会失效一次，之后会按新的规范载荷重新建立缓存。
- assistant 与 thinking 的流式回复现在会清洗控制字符：provider 回复里夹带的终端控制序列（例如光标定位命令 `\x1b[1;1H`）会以字面量显示，不再破坏卡片布局、背景色或整个画面。
- 折叠或展开工具卡时视窗不再跳动，视图会锚定在卡片上：操作可见窗口上方的卡片时，屏幕上的内容保持原位；大卡片折叠后若完全移出窗口，视图会自动滚回卡片顶部，折叠结果始终可见。
- 用 Space 展开超大工具卡时，现在会与展开焦点卡一致地立即折叠溢出内容，而不是先整卡渲染一帧再折叠：两个展开入口（Space 与焦点卡）共用同一套热内容预算，超大结果会立刻被折叠收起，行为不再不一致。
- 模型偶发输出未附着在基础 emoji 上的孤立变体选择符（U+FE0F/U+FE0E）。宽度库把它计为 1 列，终端却渲染成零宽，于是卡片背景少填这一列、终端默认深色从右侧透出；同样的游离选择符还会破坏 markdown 表格（被丢弃的基础 emoji 常连带着把单元格分隔符一起带走），并在落入 `old_string`/`new_string` 时令 edit 工具匹配失败（如 `️0` 代替 `0`、`️12, ️45` 代替 `12, 45`），因为文件内容从不含这些字符。现在凡是模型输出或文件内容进入匹配、落盘或渲染的地方都会剥离：显示/折行/markdown 渲染前的 `sanitizeDisplayText`、任何匹配层之前的 `replace_edit.Execute`、解析 patch 之前的 `apply_patch.Execute`、`write.Execute` 收到的内容，以及工具卡渲染路径（edit 参数预览、apply_patch 请求补丁预览、成功态 diff 行和 LSP 诊断：此前直接渲染原文，选择符漏进宽度计算）。每次清洗都会把数量回告模型（「cleaned N invisible character(s) from your arguments」），并提示在文件内容中避免使用 emoji 表现序列。剥到只剩空的参数会被明确报错拒绝而不是照常应用——此前 `replace_all` 会把替换文本插进每个字符之间还报告成功，`write` 会截断目标文件，`edit` 会静默变成删除操作。携带 NUL 或其他控制字符的内容会被拒绝并指向 shell 命令或脚本：工具参数是 JSON 字符串，出现控制字符只能是故障残留，而文本文件工具本就不该承担二进制数据的写入。标点/空白容错在折叠词间空格时现在双向穿透不可见格式符，携带零宽空格等不可见符的副本也能匹配，不再报 not found。合法 emoji（如 `⚠️`/`↔️`/`ℹ️`）与 keycap（`0️⃣`–`9️⃣`）保留选择符，因为其基础字符属于 Unicode 符号类 So/Sk/Sm 或尾随 U+20E3。
- `apply_patch` 卡片预览现在会清理展示的补丁文本里的裸回车符：CRLF 仍显示为正常换行，单独的 CR 渲染为字面量 `\r`，流式滚入的预览与定稿预览走同一套清洗。此前补丁里夹带的 CR 可能在预览排版时被当作光标回车，导致卡片背景错乱、左侧色条丢失；真正执行的补丁不受影响。
- 未显式配置 `limit.input` 的模型，现在按 `limit.context` 减去模型自身的 `limit.output` 推导可用输入预算，即 provider 公布的输入配额（例如 400K 上下文配 128K 输出推导出 272K），而不再只预留全局默认输出上限（`max_output_tokens`，默认 `64000`），旧口径会高估预算（1.05M/128K 模型此前推导出 986K）。全局输出上限默认值只在模型未声明 `limit.output` 时用于预留（如只公布总窗口的模型）。显式声明的 `limit.input` 仍然优先，且不再因与 `limit.output` 在窗口内不满足加和关系而被钳制（如 gpt-5.4 在 1.05M 窗口内的 950K 输入仍按 950K 计算）。显式配置 `limit.input` 的模型不受影响；请求侧输出仍按 `min(max_output_tokens, limit.output)` 封顶。
- `apply_patch` 现在会在执行前直接拒绝与本轮内已经匹配失败过的、针对同一批目标文件逐字节相同的补丁，模型不会再重复提交同一份补丁空耗轮次。拒绝信息会点名目标文件，并要求先读取当前区间、按新读到的内容重建 hunk。只要任一目标文件内容发生变化，拦截就自动解除——`edit`、`write`、shell 命令或外部编辑器改动都算，不需要重读；对某个目标成功执行一次 `read` 同样会解除。拦截按 turn、按 agent 独立；`edit` 不受影响，仍只有更宽松的按路径提示。
- 仅含通配符的权限规则（如 `"*": deny`）不再隐藏或拦截 `compact_context`。启用 `context.compaction.model_driven` 注册该工具本身就是授权；只有明确匹配该工具的规则（包括 `compact_*` 这类 glob）仍然生效——`deny` 移除工具并给出一次性诊断，`ask` 保留工具但每次调用需确认，`allow` 与默认一致。此前 allowlist 式「默认全拒」的配置会静默地把模型驱动压缩关掉。
- `compact_context` 的续接状态不再有逐字段上限。`active_objective`、`next_step` 以及各列表项的单独字符限制已取消，唯一约束是 4096 tokens 的组合续接预算（列表条数上限保持不变），因此较长的目标可以用更短的列表换来，不会单独被截断。超预算时会返回估算成本、预算值和应当精简的字段。
- prompt cache key 现在按 client session key 隔离，不再存放在共享的 provider 实例上。main agent 使用会话 id，每个 SubAgent 派生 `<session>:sub:<instanceID>`，解析到同一 provider 的并发 agent 因此不会互相继承缓存身份。key 中有意不含模型名，模型切换后缓存亲和仍然保留。
- 切换到更小窗口模型前的预压缩，不再放过一次越线请求：已有压缩在运行时，被延后的这一轮现在会折叠到该压缩上、在压缩后的上下文上恢复，而不是继续用小窗口发出去。空闲状态下触发的降档压缩在 draft 应用时也不再把上一条用户消息当成新 turn 重新发起，而是收敛到 idle、等待真正的新输入。
- `apply_patch` 的模糊匹配更严格，也可审计了。相似度门槛提高到 0.9，只有转写级别的偏差（长行上单个字符不同）还能救回来，更大范围的漂移会按 hunk 未找到报错，不再静默覆盖附近代码。每个走模糊匹配的 hunk 都会在结果中列出（文件里的实际行、替换成了什么、hunk 声称的是什么），回滚重建也不会再把模糊 hunk 计数翻倍。hunk 书写指引和解析错误同步收紧：每行的第一个字符就是标记位，`-old` 是删除而 ` -old` 是上下文文本，空行也是真实源码行，只含上下文的更新 hunk 现在在解析阶段就被拒绝并给出起始行号。
- Memory 抽取不再重复建议已经在等待人工确认的结论：`.chord/memory/promotions/` 下待处理的建议标题会同时提供给会话抽取和索引整理，并明确要求不要用重复项撑大队列。已由可见的项目指令完整表达的 `user_stated` 条目不再产生晋升建议。超长的 `AGENTS.md` 现在按头部**加**尾部采样，中间插入明确的截断标记，提示词把截断处附近的规则视为「没看到」而不是「不存在」，因此不会把只是落在窗口外的规则当成缺失去晋升。
- Question 卡片现在会标出你选择的选项。答案负载与 runtime 追加的忽略参数提示分开传递，解析不会再被追加文本破坏，卡片可以把选中项加粗打勾、其余选项置灰，而不是所有选项都不标记、并把原始 answers JSON 直接回显出来。
- 主上下文压缩之后，子代理的 transcript 不再停止写入。压缩会通过一个新的 session writer 重写主 transcript，但运行中的子代理仍在用它启动时捕获的那一个；此后的每条消息、工具结果和 journal 记录都写进了一个已关闭的 writer，而这不被当作磁盘故障，于是工作继续进行、记录却静默停止增长——恢复会话时任务显示为中途截断。writer 现在每次写入时解析，跟随替换。同一处归属修复还关掉了两个切换时刻的缺陷：在你新建或恢复会话时仍在收尾的子代理或工具，不会再把它那个已冻结会话的消息追加进新会话的文件；会话的 recovery writer 也不会再在这些写入在途时被无同步地读取和替换。
- 被连接重置截断的子代理回复，在最后一次尝试上不再丢失文本。中断前已产出的文本会被保留并续传请求，但续传预算用尽后，放弃路径识别的传输失败集合比续传路径更窄——于是回复中途的 socket reset 在会续传的那些尝试上被保留，却在结束该回合的那一次被丢弃。
- 发往 Gemini 的请求不再同时携带 `thinking_budget` 与 `thinking_level`。该 API 对这一组合直接返回 HTTP 400，而 0.7.3 随附的推荐配方要的恰好就是这个组合，于是开启思考的 Gemini 模型可能每次请求都失败，直到手工删掉 budget。现在以 level 为准，budget 不再发上线；只配置了 budget 的模型行为不变。
- 流式接收 `apply_patch` 时，大补丁不再卡死 TUI。此前每个参数增量都会把整个预览块重新渲染并重新高亮一遍，仅仅为了数出行数，成本随补丁大小平方增长，主循环连滚动和 `Esc` 都不再响应。预览行数现在无需整块重渲染即可测得，并且流式过程中高亮文件发生变化时会丢弃已缓存的行，不再留下一份两种配色的预览。
- 折叠的工具卡片不再把多行错误截成第一行。真正有用的部分在第一行之下的失败（例如路径不存在后面跟着的 `Did you mean:` 建议，或 `apply_patch` 按文件列出的失败清单）恰好被藏掉了。折叠卡片现在会显示错误正文，并限制在若干行内、其余部分提示展开查看，因此任意长的工具错误也不会淹没整个对话记录。
- 首次运行的配置向导现在写入当前的 Codex 模型额度。GPT-6 Astra、GPT-5.4 与 GPT-5.6 Sol / Terra / Luna 改为 `1050000 / 922000 / 128000`，不再是较老的 `400000 / 272000` 档（以及 GPT-5.4 那个已过时的 `950000` 输入上限），与[模型配置示例](./docs/model-configs_CN.md)一致。GPT-5.5、GPT-5.2 与 GPT-5.3-codex 保持 `400000 / 272000 / 128000`。

- `chord import codex --id <id>` 现在能解析 `codex resume` 退出时打印的那个 id。Codex 会话如果派生过 fork 或 sub-agent thread，会留下另一个 rollout 文件，里面的记录仍写着父 session 的 id，导入这个 id 时就会匹配到两个文件并报「multiple files matched」。现在按 Codex 自己解析 `codex resume <id>` 所用的 thread id 来识别 rollout，派生过子线程的会话可以直接用 id 导入，不必再手动指定文件路径。
- 两个事件同时操作同一个 SubAgent mailbox 时（投递与并发重建竞速，或结算 claim 落在另一事件正在改写同一队列之际），此前可能丢消息、重复或乱序。现在队列状态在所有内存路径上都由同一把锁串行推进，绕过该锁的访问已经收口，交错执行未同步写入的情况不再可能发生。
- 通知送达时，如果目标 SubAgent 的任务已经结算（完成、失败或取消），该通知会被丢弃，不再把已结算的任务翻回运行态。持久化的终态会先结算运行时，排队或迟到的通知在之后才派发，复活任务就会绕过复用终态任务所必需的显式新尝试机制；parked 或空闲的 worker 仍照常被通知唤醒。
- 恢复会话时不再重复投递已经进过主 transcript 的 mailbox 消息。报告在回合派发时就被追加进主对话，但消费确认要到回合结束才写入，因此崩溃落在这个窗口内时，恢复后会把同一份报告再投一遍，主 agent 会对已经看过并处理过的结果再处理一次。现在恢复把「未确认但已入 transcript」的消息视为已投递，至少一次投递的窗口以持久 transcript 为终点。
- SubAgent 的 mailbox 消息若在日志压缩或恢复重建期间落盘，此前会一直不可见，直到下次重启才被投递。把持久化消息导回 inbox 的索引现在按写代次发布，重建期间才追加的写入不会再被当作不存在——旧快照会被丢弃重做，快照之后落盘的写入会自行注册兜底。
- 未投递的 SubAgent mailbox 通知不再因为上下文压缩归档了承载它的 transcript 行而消失。主 agent 已经看过的通知会在行被销毁前结算（补写消费确认）；从未呈现给模型的通知会在 checkpoint 提交后重新入队投递——worker 的更新因此不会在「投递完成、确认未写」之际被压缩恰好击中，随它唯一的投递证据一起丢失。
- 你发给委派 worker 的定向 `notify` 现在会带着路由元数据持久化，重启或切换会话后还原成同样的状态卡片，与 worker 回报 owner 的消息原有还原方式对齐。
- 上下文摘要卡不再以 `Press toggle-collapse to expand and inspect the full preserved context message.` 收尾。压缩摘要卡本来就始终完全展开（空格/回车不会折叠它），这行提示指向的是一个不存在的操作。新生成的 checkpoint 不再带这段尾部，旧版本 checkpoint 里残留的这段文字也会被卡片隐藏。

- worker 尚未投递的进度更新不再被丢弃。同一个 worker 的新更新此前会替换掉尚未送达的旧更新，mailbox 日志的定期清理也只会按任务保留最新一条进度记录，因此两次汇报之间的进展可能全部丢失，只剩最终状态。现在每一条未投递的更新都会保留（内存和持久日志中都是）并按 worker 产生的顺序逐条送达。
- 背景 `spawn` 结果会先持久排队、再显示：owner 还在 turn 中时结果留在队列里，到下一个请求边界才投递，重启不会丢；`JOB RESULT` 卡只在结果消息已持久追加到 transcript 之后才构建，因此运行中的会话和恢复后的会话显示同样的卡片。每个完成的背景对象各自追加一条结果消息，不再合并成一条。
- SubAgent 的完成 / 通知卡改由持久化的 mailbox 记录重建，运行中与恢复后显示同一张卡。
- 忙碌期间排队的输入，不会因回合被中断、或 agent 停在某个用户决策（如 Handoff）上而搁置。这些排队消息保持到达顺序，随下一次真正发出的请求一并送达——由后台通知触发的那次请求也会带上它们；等待中的队列本身不会让 agent 无法进入 idle，因此等待期间控制面即可收到 `idle`。
- git 状态现在随每个 LLM 请求发送，不再只在进程的第一个请求里出现。Chord 会把「是否在 git 仓库、当前分支是什么」前置到第一条用户消息，但不落盘保存；而这段注入此前被当成进程内只做一次的动作，于是从第二个请求起，消息头部不再带这段状态，服务商的 prompt cache 从第一条用户消息就开始失配，整段对话都得按未命中缓存重新计费。每次 `--resume` 和会话切换还会重置这个一次性开关，所以长会话和恢复的会话往往在启动后立刻付出一次全量未命中的请求。现在每个请求都会带上这段状态，复用的前缀里已有该文本时则跳过，前缀保持逐字节稳定；注入内容只有「是不是 git 仓库」和当前分支，一次会话里几乎不会变。
- 被后续编辑或重读标记为陈旧的 read，不再一检测到就改写已发送的 prompt 前缀。这项剪裁只省下很少 token，但改写一条已经进入服务商缓存前缀的消息，会让该位置之后的缓存全部失效、把后面整段对话按未命中输入重新计费——此前即使省下的量远不足以回本也会改写。现在陈旧 read 与其他剪裁一样等待摊还门，只在冷缓存或收益足以回本时落地；已经带 `truncated=stale`/`superseded` 提示的 read 标记保持逐字节稳定，不再重渲染成等价标记。

## 0.7.3 - 2026-08-08

### 不兼容变更

- 上下文剪裁不再接受 `context.reduction.high_pressure_usage` 或 `force_prune_usage`；工具输出何时被剪裁现在由 request-batch age 阈值决定。请从已有配置中删除这些键。Chord 会给出迁移错误，不再静默忽略。
- `patch` 工具被 `apply_patch` 取代：采用 Codex `*** Begin Patch` 信封格式，将多文件 Add/Update/Delete/Move 操作作为一个事务应用：每个文件基于同一份文件系统快照规划，提交前重新校验内容与文件 mode，任一提交步骤失败时整体回滚（包括自身写入失败的那个文件）。同一规范化路径可重复出现不带 Move 的 `*** Update File:` 段，并遵循 Codex 的顺序语义：后一段修改前一段的内存结果，最后把原始内容到最终内容作为一次文件 mutation 提交；因此后段匹配失败时工作区仍保持不变，不会暴露 Codex 的部分写入行为。兼容性保持不变：旧的 `patch` 工具名与单文件 `{path, patch}` 参数继续可用，`patch` 权限规则键在解析时归一化为 `apply_patch`。权限模式现在匹配 patch 触及的每一个路径，并做词法规整，`./secret/x` 无法绕过 `secret/*` 的 deny；patch 内的 `*** Delete File:` 操作仍受工具级 `delete` 规则约束。删除文件不再要求先完整读取——其安全性由路径解析、权限规则、跟踪锁与删除前备份承担。
- 配置加载现在在所有层级拒绝未知 YAML 字段（顶层、provider、model、`context`、`compat` 及各嵌套块），不再静默忽略。旧版本 Chord 曾容忍的键（拼写错误，或降级后残留的新版本字段）现在会以指明具体字段的解析错误阻止启动；升级前请删除或修正这类键。空文件与整体注释掉的配置文件行为不变，顶层 `model_templates` 键保留为纯 YAML anchor 命名空间。

### 改进

- 模型初始化现在为 GPT-5.6 使用保守的 Codex 专用限制（`400000` context / `272000` input / `128000` output），并将 GPT-5.4 input limit 保持为 `950000`。模型配置速查对基于 Codex 的中转采用相同默认值，同时说明如何手动启用完整的 1.05M OpenAI API 窗口。Provider 配置支持 provider 级 `parallel_tool_calls`，并为 Responses 与 Chat Completions 网关提供可选的 wire compatibility 开关。
- 工具结果现在会携带一次性效率提示：当某一轮工作陷入逐次单个只读查询，或对单个一次即可读完的文件反复小窗读取时，在恰当时机重新提示并行批量调用与整文件读取。在构建或准备阶段即失败的测试命令现在会先引导执行仅构建检查；shell 超时错误会说明如何缩小范围或转入后台重试。
- shell 工具结果在命令超过慢命令阈值后会附加简洁的墙钟耗时提示，让模型据实权衡下一步要跑什么；亚秒级命令保持不标注。
- reasoning 回放改为乐观尝试并按 target 自适应降级：chat 原生 reasoning 与协议原生 item（Responses 加密 reasoning、Anthropic thinking block、Gemini thought signature）首次会回放给任何使用相同 wire 协议的目标，包括跨 provider fallback。拒绝该载荷的目标会在本会话内被降级（先严格 provenance 匹配，再文本化历史），不兼容的后端每会话最多浪费两次失败请求，而不是每次 fallback 都丢失 reasoning 连续性。
- 新增可选的 `compat.reasoning_continuity.mode: anthropic_unsigned`：用于返回可见无签名 `thinking` 的 Messages 兼容 endpoint（如 DeepSeek/GLM）。无签名 thinking 只向同 provider/model 原生回放。目标提供该结构化 carrier 时，可见的 OpenAI Chat `reasoning_content` 也能转换为无签名 Anthropic thinking，从而无需伪造签名即可保持 reasoning 可见。跨 provider 或被目标拒绝时仍保留已完成的工具轮次；目标无法结构化承载 reasoning 时会将其丢弃，而不会泄漏进 assistant 正文。
- MCP 工具调用现在会在 TUI 卡片头部显示模型生成参数的紧凑摘要：标量值保持可见，JSON 值摘要为 `{N fields}` 或 `[N items]`，长值截断显示。MCP server 的启动参数与环境变量不属于模型生成的工具调用参数，不会被加入卡片。
- 用量统计现在跨协议归一化：顶层 input 计数视为完整 prompt（含单独报告的 cache read），响应后的上下文基线计入 input + cache write + output，因此无论 provider 如何拆分缓存桶，compaction 阈值、输入预算显示与用量统计都保持一致。新增 `compat.usage.input_includes_cache_read` 与 `compat.usage.input_includes_cache_write` 覆盖项，用于修正 usage 字段与声明协议不一致的网关；缓存感知的 fallback 定价现在使用本会话内按 model ref 观测到的精确 token 加权缓存命中率。用量统计采用当前的 `usage.jsonl` ledger 格式；无效或过期的 `usage-summary.json` 会从 ledger 重建。
- 待办列表现在允许同时存在多个 `in_progress` 项，前提是 agent 确实在多个不同的活动工作流之间切换，且每项使用唯一的 `active_form`；仅处于计划中、被前置条件阻塞或等待开始的工作必须保持 `pending`。
- 上下文剪裁现在用专门的 `diff_protect_age_turns: 12` 阈值保护 diff/patch 证据；剪裁旧的 diff/patch 输出时会保留文件、hunk、变更计数与有限的代表性行，而不是通用的省略标记。
- `apply_patch` 的 hunk 匹配新增最后的标点归一化兜底，适用于任何可解码为文本的文件：中文与 ASCII 标点视为等价，仅在完整 hunk 恰好只有一个唯一匹配时应用，未改动部分保留文件自身的标点，并在结果中报告使用情况；歧义匹配会被拒绝。「Hunk not found」错误现在报告 `(N/M)` 进度、附简短期望行预览，并在文本仅出现在更长行内部时说明原因。
- 未找到路径的建议现在会针对来自已标记项目目录的相对请求搜索工作树根目录，且评分要求合理的拼写距离，不再建议无关文件。
- `apply_patch` 结果现在与 `write`、`edit` 一样运行写后 LSP 诊断流程，并以统一格式报告诊断。
- 原生支持 `apply_patch` 的模型不再看到 `write` 与 `delete` 工具：`apply_patch` 是它们唯一的写入/删除入口，依赖回退编辑工具的模型则保留两者。显式的 `delete` 权限规则（包括通配与更窄 glob 的分层）仍然约束 `*** Delete File:` 操作。
- 工具卡片完成后会显示该次调用的墙钟执行耗时。
- 终端通知现在在 TUI 聚焦时也会触发：新增 `desktop_notification_foreground: true`（默认）在聚焦状态下也发送通知，设为 `false` 则恢复仅在失焦时通知。Chord 会按终端自动选择 OSC 9 / OSC 777 转义序列，是否附带提示音由终端决定。
- SubAgent 完成验证记录（例如 `go test ./... [failed]: exit 1`）现在会随任务恢复与 compaction 持久化，并在 TUI 中一致渲染；provenance 未知时恢复的续跑会被拦截。
- 委派任务协调现在具备持久性：不可变结算、任务组、邮箱载荷与父子请求/响应状态都能跨 compaction 与重启存活。`notify` 新增 `response` message type，配合 `target_task_id` 与 `correlation_id` 发送结构化回复；`notify_peer` 的 peer 路由仅限存活的兄弟任务，且跨任务水合保持幂等投递。
- Compaction 现在为 provenance 与生命周期各阶段（source-ref 计数、耗时、失败类别）输出结构化 analytics 事件，供诊断使用。

### 修复

- 仍然有效的 `read` 输出不再被请求级上下文剪裁裁掉。此前，超过若干轮次且大于 read-like 尺寸阈值的读取即使仍是模型对该文件的唯一现行视图也会被摘要化，在上下文远未达到上限时就迫使模型分页重读、甚至只凭摘要作答。现在剪裁只处理确定过期（文件变更后的 `truncated=stale`）或在上下文后部有更新副本（`truncated=superseded`）的读取；仍然有效的读取无论年龄、大小或同批并行读取数量都一律保留，容量压力仍由持久 Compaction 负责。重读即是自然的恢复方式——不会输出任何机器可读的恢复元数据。`context.reduction` 另外接受布尔简写：`false` 完全关闭请求级剪裁（此前是解析错误），`true` 保持默认参数；未知的 reduction 键现在会报错，不再被静默丢弃。
- 整文件 `write` 授权现在会把完整 `read` 或 `<file>` 引用绑定到模型实际看到的同一份字节。局部/过期的文件引用、读取完成前被外部修改的文件，以及 SubAgent 工作目录下的相对路径都不能再授权覆盖模型未见过的版本。`delete` 则有意采用路径授权而非读取门控（见上文 `apply_patch` 条目），删除文件不再强制先做一次浪费的完整读取。
- 跨 provider、跨协议 fallback 在原生 reasoning 无法回放时不再抹掉已完成的工具历史。Chord 现在跨 Chat Completions、Responses、Messages 与 Gemini 保留结构化的 call/result 对；只有目标提供结构化 reasoning carrier 时才转换绑定动作的可见 reasoning 或公开摘要；目标拒绝结构化形态后才把已完成的工具轮次文本化。不受支持的 reasoning 会被丢弃，不会注入 assistant 正文。Fallback provenance 现在记录实际运行目标的 wire family，normalize 日志也会输出前后消息数及降级/丢弃计数。
- 修复模型切换事件可能被丢弃、以及事件循环阻塞在已满输出通道时 shutdown 死锁的问题：running-model 变更现在可靠投递；Shutdown 会立即释放被阻塞的输出发送，并等待事件循环完全停止后再 checkpoint SubAgent、保存最终 recovery 快照；persist/compaction 排干超时现在返回错误，不再带着可能不一致的状态继续。
- `edit` 工具新增引号容错兜底：当精确匹配与尾换行匹配都失败时，按引号标点归一化后重新匹配 `old_string`，并采用保留意图的替换——对未改动的上下文保留文件原始字节。这修复了模型无法逐字复现弯引号导致的主要编辑失败。同时接受已废弃的 `filePath` 参数作为 `path` 的别名（与 Glob/Grep 一致）。
- 后台 `spawn` 完成后现在必定在主会话留下结果卡片。此前主 agent 自己的后台任务卡片带着会被主视图过滤掉的归属，只能看到 toast 通知；空闲时完成的任务在后续回复之前完全不显示卡片；卡片事件在 UI 事件通道饱和时还可能被丢弃。所属 SubAgent 已不存在的结果现在显示在主会话中，而不是一个再也打不开的视图里。完成的后台工作现在渲染为专用的 JOB RESULT 卡片，并作为结构化后台结果消息持久化、可跨会话恢复保留；完成 toast 的级别也反映结果状态（取消、失败或成功）。
- 没有显式 HTTP status 的 SSE 与 WebSocket 流事件不再被猜测为 4xx/5xx：每个 `APIError` 都会记录来源（`http_response`、`sse_event` 或 `websocket_event`），未知的 Codex WebSocket status 保持原样而不再强制为 500，流事件在缺少显式请求、鉴权、上下文或回放信号时保持可重试。瞬态 provider 容量信号（overloaded、限流、暂时不可用）不再进入 reasoning 回放降级阶梯；模型重复内部回放证据而不继续任务时会被识别并当作回放失败处理。
- LSP 的 `workspace/applyEdit` 请求现在被直接拒绝：语言服务器不能再要求 Chord 应用任意的 workspace 编辑，该路径上不会发生任何文件写入。
- LSP review snapshot 现在能正确为 `apply_patch` 调用重建：持久化的文件状态元数据会标识每个写入、移动或删除的路径，每条 review snapshot 也记录自身路径，使逐文件诊断在恢复与 compaction 后仍保持准确。
- 失败的 SubAgent 工具结果现在会在终结关闭路径可观察到该失败实例之前持久化落盘，restore 与 export 始终能看到已持久化的错误结果。
- 畸形调用、compaction 与终结恢复的重试现在都有上限，回放前会丢弃失败的部分输出。SubAgent 的 shell 证据在恢复后会得到验证，同时保留 model-pool 与配额 fallback 行为。
- TUI 的 apply_patch 路径摘要现在为删除操作显示 `D` 标记。
- 无净变更的 `apply_patch`（没有任何实际文件变化）现在返回 `No net file changes`，而不是空 diff。
- MCP 工具卡片现在保留模型生成的原始参数：头部摘要始终反映模型实际生成的调用，不再被钩子或确认改写后的实际执行参数覆盖；执行状态更新也不会再覆盖恢复卡片上已记录的调用参数。
- 即使关闭超时，SubAgent 的 MCP 服务器现在也会被关闭：清理操作会延迟到 agent 运行结束，关闭预算耗尽时不再泄漏 MCP 传输连接。

## 0.7.2 - 2026-07-20

### 不兼容变更

- MCP 配置作用域现在具有明确语义：`.chord/config.yaml` 中的同名 server 会原子替换全局定义，不再逐字段递归继承；Agent 级 MCP 仅允许增量添加并自动启动。Agent server 与顶层重名或设置 `manual: true` 现在都会导致启动失败；要继承请删除 Agent 中的重复项，要使用私有连接请改名，手动启停的 server 则应配置在顶层。
- 相比 v0.7.1 及更早版本，`compat.reasoning_continuity.mode: openai_visible` 现在只负责回放 assistant `reasoning_content`，不再隐式注入 GLM 专属的 `thinking.type` 或 `clear_thinking` 字段。Provider 请求差异统一通过新的协议无关配置 `compat.request_overrides` 表达：`body` 递归 patch JSON（`null` 删除字段），`rename_body_fields` 将动态计算值保留到另一个字段名，`headers` 设置或删除请求 header。已有 GLM Preserved Thinking 配置需要在 `request_overrides.body` 中加入 `thinking: {type: enabled, clear_thinking: false}`；DeepSeek thinking 配置需要加入 `thinking: {type: enabled}`，并在需要时把 `max_completion_tokens` 重命名为 `max_tokens`。
- Agent 定义文件在声明的 `name` 与不带扩展名的文件名不一致，或同一目录内存在跨 `.md`、`.yaml`、`.yml` 的重名 agent 时，现在会直接加载失败。此前不一致的 `name` 会静默替换另一个无关的 agent 定义；请把文件名或 `name` 字段改为一致。项目级 agent 覆盖同名全局 agent 的既有设计不变。

### 改进

- `PgUp`/`PgDown` 现在可以在不离开 Insert 模式的情况下翻页浏览会话记录（新增 `insert_page_up` / `insert_page_down` keymap 动作），复用 Normal 模式的翻页逻辑，包括启动时延迟加载的记录窗口。这会有意遮蔽输入框自身的光标翻页——输入框被钳制在几行高度，光标翻页几乎无用。
- 在任意覆盖层或对话框内按 `Ctrl+C` 现在与 `Esc` 行为完全一致，不再进入退出序列；退出只会从顶层 Insert/Normal 模式发起。对确认对话框而言这改变了两个子状态：`done` 报告确认现在会打开拒绝理由输入框而非立即拒绝，参数编辑中会退回对话框而非拒绝整个确认；普通确认仍然立即拒绝。
- 错误卡片末尾现在附带指向错误面板的暗色提示（跟随配置的 `error_panel` 快捷键），让结构化的 provider、模型、掩码 key、状态码与重试详情可被发现。
- 欢迎页提示现在与当前模式匹配且不再猜测客户端操作系统：Insert 模式（启动默认）显示发送/进入 Normal 模式/附件提示，而不是会直接输入字符的 Normal 模式按键；文本粘贴提示改为交由终端自身的粘贴快捷键。
- 主 agent 的 usage 事件现在携带 prompt-cache 归因诊断：每条 `chat` 记录包含相对上一次发往同一 provider/model 请求的预期可缓存 tokens、最早前缀分歧位置，以及该变化是追加还是原位改写。将 `cache_expected_tokens` 与 provider 上报的 cache read 对比即可区分客户端前缀改写和 provider 侧缓存丢失。
- fallback 路由现在具备缓存感知：服务同一模型的可互换 provider 按有效输入单价排序——名义单价按滚动的、输入量加权的实测缓存命中率折算，最近十分钟内用过的 provider 享受热缓存保底。不同模型之间的 fallback 顺序仍严格保持配置原样。
- 上下文剪裁不再以牺牲 provider prompt cache 为代价：稳定剪裁面跨 turn 存活（以 shape 兼容性而非 turn 标识校验），会改写已发送前缀字节的剪裁被延迟并批量应用，只在缓存本来就冷（模型切换、上下文高压）或累计节省能在短期内摊销一次性重计费时统一放行。新增尾部内容仍然立即剪裁，被延迟的项在剪裁统计中以 `deferred_for_cache` 上报。
- `grep` 现在用并行 worker（按 CPU 数量封顶）扫描候选文件，同时保持遍历顺序、预算与输出和串行扫描逐字节一致；中等规模仓库的全树搜索提速 4–6 倍，不匹配的行不再逐行分配内存，取消工具调用也会立即停止遍历。
- 为 LLM 请求准备长对话时不再每次都对整个稳定 reduction surface 重新哈希与深拷贝：未变化的前缀通过字段相等性检测直接复用既有 shape，在 1000 个工具结果规模下稳态准备成本从约 8.3ms/14.8MB 降至 1.4ms/3.5MB。
- `web_fetch` 权限规则现在可以按网络语义匹配请求 URL：pattern 可以指定 host（域名 glob、字面 IP 或 CIDR）及可选的端口或端口区间，例如用 `169.254.0.0/16: deny` 拦截云元数据端点。匹配仍在请求发出前基于模型提供的 URL 进行，默认全部允许的行为不变。
- 新增顶层 `orchestration` 配置，治理进程内多 agent 资源：live 与 borrowed SubAgent runtime 槽位，全局、按 provider、按 model 的并发 LLM 请求上限，以及按执行粒度的 workspace lease——同资源的工具执行（同一文件，或 shell 对 shell）跨 agent 串行，无关工具保持并行。SubAgent 输入/上下文队列与协调 mailbox 现在有消息数和字节预算；mailbox 溢出会 spool 到持久日志并按 FIFO 顺序回灌，SubAgent 也会在 `subagent_compact_usage`（默认与 MainAgent 压缩阈值对齐）附近主动压缩上下文。
- 委派任务的 `expected_write_scope` 现在会在工具执行阶段实际生效，不再只是提示元数据：只读任务拒绝工作区修改，任何 scoped task 都拒绝无法验证副作用的 Shell，文件/路径 scope 会基于规范化后的真实路径约束原生编辑工具，nested delegation 不能扩大 parent scope；child limit、重复任务、scope 冲突、runtime 注册与 parked task 重激活也由同一 admission 生命周期门控。
- 进入静止状态的 SubAgent 现在会释放事件循环 goroutine、LLM client、context manager 及其他热运行时资源，同时保留 durable task descriptor 与 transcript。聚焦、历史查看和跟进能力不变；用户显式输入、获授权的定向通知或相关 descendant mailbox 事件会按需 rehydrate 新的 runtime 实例。failed / cancelled 任务必须由用户显式重启，模型通知不能自行复活它们。
- TUI 聚焦已回收的 SubAgent 时仍会显示其任务专属 skills，与聚焦 live worker 的行为一致。
- Headless 现在会为委派工作流输出可靠的结构化 `agent_started`、`agent_notify` 以及补充元数据后的 `agent_done` 事件；SubAgent 的 `assistant_message` payload 也会携带 task、agent 类型与 parent agent 标识，方便下游标注和路由。
- 流式 `write`、`edit` 与 `patch` 卡片现在会在 `path` 字段完整到达后立即显示路径，参数继续接收时保留已接收字符数，参数流结束后再切换到完整内容或 diff 预览。
- 现在可通过 `/rename <标题>` 为会话设置自定义显示标题，执行 `/rename` 可清空标题。标题会显示在会话选择器和终端标题中，不会改变不可变的 session ID 或磁盘目录。
- `delegate` 权限 pattern 现在会在可用目标、prompt、实际执行、嵌套委派及 hook 修改后的参数中一致匹配 `agent_type`。
- 文档站构建栈升级到 Astro 7 与 Starlight 0.41，并更新 Vite、devalue、js-yaml、yaml 等传递依赖；旧 Astro content loader 产生的重复文档 ID 告警不再出现，生产依赖审计也不再报告已知漏洞。
- OpenAI Responses 与 Chat Completions 请求现在默认启用 `parallel_tool_calls`，允许模型在一次响应中返回相互独立的工具调用；如果后端或工作流要求串行调用，可在 model 或 variant 配置中显式关闭。
- 上下文剪裁默认值基于近期会话统计重新调参：较旧的 read-like 和成功 shell 输出会在 1 个 effective turn 后摘要化，read-like 与 shell-success byte gate 默认 3000，generic stale 清理 3 个 effective turns 后启动，`min_tool_results_prune` 默认 6，`min_incremental_saved_tokens` 默认 2048。较旧的成功 shell 输出现在会保留输出大小、行数、有代表性的成功信号行和尾部 fallback，而不是压成固定省略标记。
- `preset: codex` 的 Responses 请求不再维护 Chord 本地的 reasoning-effort 白名单。Chord 现在会规范化后直接透传 `reasoning.effort`，让 `max` 等模型特定取值由上游后端校验，而不会在客户端被静默丢弃。
- 初始化向导现在会配置 GPT-5.6 Sol/Terra/Luna，并以 `gpt-5.6-sol` 作为 Codex OAuth 初始模型；模型配置速查也补充了 GPT-5.6 和其他常见 provider。

### 修复

- OpenAI Responses 传输现在始终请求加密 reasoning 状态，并持久化完整、有序的原生 output 序列，包括 reasoning、message（含 phase）和 function call，stateless 回放时不再按类型重新分组。存储型请求保留 item ID，默认 `store: false` 路径则为兼容 relay 而省略 ID。Reasoning 模型因此能跨工具调用轮次延续状态；一个 Agent 基准任务的输出从约 330K 降至与 Codex 相当的约 36K token。
- Anthropic `thinking` 与 `redacted_thinking` block 现在都会在 MainAgent 和 SubAgent 工具循环中原样保存及回放。此前 SubAgent 连普通 signed thinking 都会遗漏，而流解析也会丢弃 safety 加密 block，任一种情况都可能使下一次工具结果请求失效。
- Gemini `thoughtSignature` 现在保存在原始 thought、text 或 function-call part 上，不再压到合并文本。Gemini 3 的活跃工具轨迹若缺失签名或签名因跨模型而被剥离，会在每个 model step 的第一个 function call 上加入 Google 文档规定的 validator-skip 哨兵，从而避免 fallback 期间的 400，同时不回放不兼容的加密签名。
- DeepSeek、GLM、受支持的 Qwen 与 Kimi Chat Completions 目标现在只有在 provider provenance 匹配时才回放原生可见 reasoning。Kimi K2.6/K2.7→K3 这类官方支持的同 provider 升级会保留连续性；跨 provider fallback 则丢弃不兼容的 reasoning / 工具轨迹并重新规划，而不是把另一 provider 的思考链或不完整的 thinking-mode 工具轮次发给目标。模型配置文档也补充了 Qwen `preserve_thinking` 和 Kimi 各版本差异。
- Toast 通知现在有界且去重：同类 OAuth 账号错误反复出现时更新同一条 toast 而不是不断堆叠，队列最多保留 10 条并优先丢弃严重级别最低的一条，error/warn 的展示时长缩短为 5s/4s。
- 修复搜索根目录的 `.gitignore` 用类似 `.*` 的模式隐藏点文件时，`grep`（以及其他基于 gitignore 的遍历）静默跳过整棵树的问题：该模式会匹配根目录自身对应的字面 `.`。忽略规则现在只作用于树内条目，与 git 语义一致。
- 修复恢复会话时引用已被删除的 model pool（表现为 `(missing)` 状态）的问题：恢复阶段会把过期的当前池与各 agent 覆盖项改写为该 agent 的第一个已配置池，使实际生效、界面显示与持久化状态保持一致。
- OAuth token 刷新与 compaction 响应体现在通过大小上限读取，作为 OOM 兜底，与其他 provider 读取一致。
- TUI diff 卡片的未变更上下文行现在也做语法高亮，不再渲染为纯暗色文本。
- 修复 SubAgent transcript 持久化失败仅记录一次临时日志、后续仍可能被回收的问题。持久化健康状态现在随 durable task 保存，degraded worker 会在 park 或 shutdown 前 checkpoint 完整 transcript；废弃的 LLM client 也会取消其拥有的后台任务。并发 admission 会基于最新 task registry 合并，并在最终 durable commit point 前持续遵守 caller cancellation。
- 修复 provider 返回过量并行工具调用时可能耗尽主循环 follow-up reserve，或 escalation 被已满的外部事件队列反向阻塞的问题。Loop-owned 因果事件现在保持非阻塞和有序，超大响应会在明确的单响应调用上限处正常失败；multipart 文本与附件 payload 也会计入上下文恢复的 token 预算。
- 修复 SubAgent 上下文超限在模型 fallback 后直接永久失败的问题。严格分类的 context-length error 现在会触发一次有界的本地 transcript 恢复并自动重试，同时保留 task identity 与近期高价值上下文；若第二次仍超限则正常终止，不会进入恢复循环。
- 修复 SubAgent mailbox 消息或 ack 在 append-only 日志真正落盘前就已显示、路由或标记 consumed 的问题。非 progress 消息现在先持久化再更新 task/UI，写入失败时以内存 pending 形式保留重试；consumed/reply 状态也只有在 ack 日志写入成功后才推进。
- 修复并发 Delegate 跨越 `/new`、`/resume`、fork、plan execution、shutdown、caller 取消或 parent 完成后，仍可能把 worker 注册到错误生命周期轨道的问题。Session transition 现在会暂停 admission 并使旧 epoch 启动的初始化失效；所有切换返回路径都会可靠恢复 admission。
- 修复长时间委派 session 中 event overflow、terminal task registry 与已消费 mailbox 历史可能无界增长的问题。事件突发现在使用有界背压并安全合并 progress；durable terminal task 与 mailbox 日志也会压缩，同时保留可恢复或尚未消费的状态。
- 修复 failed / cancelled parent task 仍留下 joined descendants 运行，或恢复后挂在 terminal owner 下的问题。Joined descendants 现在会递归取消，独立 child 会重新归属 main，恢复前也会修复不一致的 task tree。
- 修复 `grep` 等紧凑 TUI 工具卡按逻辑换行数控制折叠高度的问题。长匹配行软换行后的屏幕行现在会计入 10 行预览上限，展开卡片后仍可查看完整结果。
- 修复 MainAgent 与 SubAgent 并发流式输出时，一条 assistant 回复可能被拆成多张可见卡片的问题。正文、thinking 状态、回滚和工具调用边界现在按 Agent 隔离，后台不可见的工具事件不会再提前结束前台回复。
- 修复委托后的全局空闲状态判断：MainAgent 停止而 SubAgent 仍处于连接、重试、流式或执行状态时，终端标题不会提前显示完成标记；只有所有 Agent 都空闲后才显示完成状态。
- 修复切换到大型 SubAgent transcript 时 TUI 可能因一次性重建并输出完整历史而失去响应的问题。焦点切换现在复用有界 transcript 窗口，首屏只加载尾部内容，小型 transcript 仍完整显示。
- 修复恢复会话后聚焦 parked SubAgent 时右侧 MODEL 信息为空的问题。模型信息现在持久化到任务、meta 和 recovery snapshot；旧会话优先从 usage ledger 恢复，缺失时按最新 Agent 配置和当前模型回退解析。
- 修复在 parked SubAgent 视图按 Enter 继续时 TUI 卡住的问题。上下文读取、SubAgent rehydrate 和继续请求不再同步执行在 TUI 更新路径中。
- 修复 rehydrate 后 info panel 查询已调用 skills 时的无限递归：MainAgent 的 focused skill 路由不再被 SubAgent 反向调用。Skill discovery 现在作为工作区级 catalog 共享，但每个 Agent 按自己的最新权限动态过滤可见项，并独立记录、恢复 invoked 状态。
- 进程 stderr 现在直接绑定到当前 rotating log 文件，不再经 Go pipe 回灌 golog；runtime panic/stack overflow 可以完整落盘并正常退出，不会因 fatal 阶段无人消费 pipe 而把崩溃表现成永久卡死。
- 恢复 SubAgent 时现在以 durable task 为 canonical 单位；同一 task 的历史 runtime instance 只参与 transcript 合并，不再作为多个独立 sidebar Agent 重复显示或参与焦点路由。
- 忙碌 SubAgent 的排队输入现在会等事件循环实际取走已完成的 LLM 响应后才放行，避免新 turn 抢先创建、把有效响应误判为 stale 并丢弃。
- SubAgent mailbox ack 状态现在每个 session 只加载一次，并随 ack 写入同步更新，不再为每个实时 mailbox 事件重读完整 JSONL 日志。
- `response_header_timeout` 现在会约束收到响应前的完整阶段，包括连接建立和请求体上传；收到响应头后计时器仍会停止，因此不会变成健康流的总请求超时。
- 恢复会话时现在会把每个 SubAgent 还原为轻量 parked task，并只加载 mailbox，不会投递 mailbox，也不会创建请求、LLM client 或事件循环 goroutine；恢复的 mailbox 只有在用户明确继续或向所属 MainAgent/SubAgent 提交输入时才会投递，正常运行期间产生的实时 mailbox 仍会正常投递并唤醒所属任务。completed、failed、cancelled 任务会保留原 transcript 与稳定 task ID，仍可聚焦并手动继续；rehydrate 会创建新的 runtime agent ID，并报告 previous ID。composer 仍保持可用，请求进度和运行模型状态则按精确 runtime 身份记录，因此包括名称以 `main-` 开头的后台 agent 在内，都不会再让当前 agent 错误显示为忙碌。
- `Shift+Tab` 现在始终保留可切换到 main agent 视图的路径。停止但未完成的 SubAgent 会继续留在视图切换序列中；即使当前焦点指向已失效的 SubAgent，也会回到 main，而不会卡在无法操作的视图。
- 使用 `Esc` 取消 turn 时，如果保留的中断回复高于 viewport，现在会确保该 turn 的用户消息仍然可见；恢复以同类中断 turn 结尾的会话时也会从用户消息处打开，而不是定位到部分回复末尾，正常完成的回复仍保持原有的尾部跟随行为。
- 当前查看的 SubAgent 在流式接收工具参数时，状态栏现在会正常显示已接收的响应字节数和事件数，不再一直停在 `0 B`。
- 恢复后的 idle SubAgent 现在可在聚焦后沿现有上下文继续执行，用户行为与 idle MainAgent 一致。Chord 会重新获取 SubAgent 并发槽、恢复 running 状态并创建新 turn，不会追加虚构的用户消息。
- TUI 卡片编号现在按当前查看的 Agent 独立计算：main transcript 和每个 SubAgent transcript 都分别从 `#1` 开始。切换 Agent 视图时会重建当前可用的完整历史，包括被 rehydrate 的委派任务较早实例，因此可通过向上翻页、跳到顶部、搜索和消息目录访问旧卡片，不会再只剩实时尾部。
- SubAgent 现在会把已提升的推测性工具结果直接加入自身事件循环队列，不再同步填满固定容量的结果通道；超过 8 个并行调用的批次不会锁死调度器，结果保持批次顺序，也不会为每个结果创建一个阻塞 goroutine。
- 当前查看的子代理完成后，TUI 现在会自动回到主代理会话，并把完成摘要合并到对应的 Delegate 卡；后台完成的子代理不会抢走用户正在查看的视角。
- 恢复会话时，交互式 `!` 命令现在会重新显示为 `TERMINAL` 卡片，而不是普通用户消息，并兼容可识别的旧版会话记录。发送给模型的上下文只记录一次实际执行的 `command` 及其 `output`，不再重复原始 `!command` 输入或大段粘贴占位符。
- TUI `USAGE` 区的 `Bytes` 剪裁百分比现在始终比较当前请求的未剪裁上下文与实际发送上下文；增量剪裁中冻结复用的旧摘要也会计入当前请求节省量，不再只显示本轮新增剪裁所占比例。
- 重试诊断现在会让持久日志避免记录 API key 前缀，仅保存后缀和稳定的单向指纹；内存中的 TUI 错误面板则独立生成便于人工识别的打码标识。
- 会话搜索现在会在各类卡片中校验真实可见的渲染文本，自动展开折叠匹配，支持 Markdown 格式与 HTML entity，并避免匹配隐藏或已截断的文本。
- `done` 工具提示现在明确把 assistant 正文作为普通任务完成后的强制默认出口。只有当前 runtime 或工作流明确要求工具化完成信号（例如申请 loop 退出）时，模型才能调用 `done`；其 report schema 也不再暗示每个已完成任务都必须使用该工具。
- 新建会话目录及内部持久化产物现在默认仅允许当前用户访问（目录 `0700`、文件 `0600`），避免 transcript、snapshot、SubAgent mailbox、artifact、task 状态和压缩历史默认暴露给同机其他用户。
- TUI 文本粘贴不再在 Bubble Tea update 热路径中探测剪贴板图片：普通终端 paste 与 `Cmd+V` 只粘贴文本，`Ctrl+V` / `Alt+V` 则通过原生剪贴板后端异步附加图片或 PDF，且不再依赖 `osascript`，从而避免输入框偶发卡住数秒。剪贴板 PNG/JPEG 可直接使用，BMP/WebP 会归一化处理，以兼容 Windows、WSLg 与 Linux。
- OpenAI Responses 与 Chat Completions 的 usage 现在会把 GPT-5.6 cache-write token 记录到独立桶中，而不会再把它重复计入普通输入，从而保证上下文阈值和费用统计准确。
- MCP/LSP 集成状态、控制、system prompt 和模型工具定义现在会一致遵守当前角色及实时 `/rules` 权限，包括同一 MCP server 内的部分授权、lazy/manual server 的精确 allow 规则，以及名称相互重叠的 MCP server。

## 0.7.1 - 2026-07-08

### 重大变更

- **模型输入 modality 默认值：** `modalities.input` 未设置时现在默认仅支持文本，而不再是之前的 `[text, image]`。支持图像或 PDF 的模型现在必须显式声明 `modalities.input: [text, image]`（支持 PDF 再加 `pdf`）；依赖隐式 image 默认值的配置会在发送前丢弃图像附件。请更新此前省略了 `modalities.input` 的 vision 模型条目。
- **Reasoning 连续性默认行为：** OpenAI-compatible 的 `type: chat-completions` 模型不再隐式回放 assistant `reasoning_content`。只有当 endpoint 明确要求可见 reasoning 回放时（例如 GLM Preserved Thinking），才配置 `compat.reasoning_continuity.mode: openai_visible`。`type: responses` 目标也不再把历史 reasoning 转成可见 `output_text`；这类目标继续只依赖 Responses 原生的连续性机制。

### 新功能

- 新增 Azure OpenAI Responses provider 的 `preset: azure`，包括 Azure `api-key` 鉴权、兼容 Azure Responses 的请求头 / 默认 `store: true`、official API 400 处理、初始化模板支持，以及 `/openai/v1/responses` 配置示例文档。Provider 类型自动检测现在也会按 URL path 后缀判断并忽略 query / fragment，因此带 `?api-version=...` 的 endpoint 能被正确识别。
- 新增 provider 级 `auth_scheme`，让兼容 endpoint 可以把凭据 header 与请求传输类型分开覆盖；支持 `anthropic-api-key`、`bearer` 和 `api-key`。

### 改进

- 改进长 agent 循环中的 prompt cache 稳定性：动态环境信息现在放入 session-context reminder 而不是 system prompt；请求级增量剪裁会冻结已剪裁前缀；Anthropic 显式 cache breakpoint 可以落在冻结的已剪裁前缀边界上。
- Thinking 翻译现在会更严格校验模型输出，拒绝纯符号或过度压缩的译文；并改为在 assistant thinking 持久化后再翻译，而不是流式过程中翻译，避免回滚或重试路径留下过期翻译。
- TUI 流式渲染现在减少 assistant / thinking 增量的逐 token 缓存失效，降低长流式响应期间的重绘开销。
- 恢复会话选择器在会话很多的项目中打开更快：首屏先渲染轻量列表并复用已缓存的会话摘要，精确消息数和缺失预览会在后台补齐。
- 文件工具现在提供更完整的 not-found 路径建议，包括对常见模型生成路径的空白修复提示，并把同一套建议流程覆盖到 `read`、`view_image`、`edit` 和 `patch`；`patch` 仍会保留使用 `write` 创建文件的提示。
- 原生文件工具现在会在同步 text document 前向匹配的 LSP 服务通知 workspace 文件 Created/Changed/Deleted 事件，让 Pyright、TypeScript、gopls、rust-analyzer 等服务更及时刷新项目 / 模块图，降低工具后诊断对新建文件产生暂态 unresolved import 的概率。
- 工具路径默认值现在显式锚定到 session working directory，而不是隐式依赖进程 cwd：相对文件路径、省略的 `shell` / `spawn` workdir、以及省略的 `grep` / `glob` 搜索根都会使用与首条用户消息前和上下文压缩后注入给模型的相同路径基准。工具卡片可以显示相对该基准的路径以提高可读性，但原始 tool-call 参数仍保持不变，便于审计和导出。
- TUI 文件引用现在支持 `@path:42` 和 `@path:10-20` 这类 1-based 行号后缀，只注入文本文件中请求的行；接受补全时也会保留已输入的行号后缀。

### 修复

- 工具结果截断现在会保留可恢复路径：`question` 回答不再在发送给模型前被截断；单行超长截断会把完整工具输出保存到当前会话的 `tool-outputs/` 目录；`read` 保持行分页作为聚焦的代码阅读路径；LSP 工具的位置输入和返回位置现在使用同一套 Unicode 字符计数；`read`、`glob` 和 `web_fetch` 等内部按预算剪裁且能够生成完整结果的工具，现在会在结果中提示完整输出保存位置。
- 自动压缩现在有 usage 缺失兜底：在收到可信的非零 provider usage 后，如果后续响应缺少 usage 或返回 0，Chord 会按当前会进入上下文的消息 bytes 相对校准样本的比例估算输入 token，使长会话仍能在撞到 provider 上限前压缩。如果实际尝试过的所有候选模型都返回 `context_length_exceeded` 且自动压缩已关闭，Chord 现在会停止并给出可操作错误，而不是退回到泛化的 fallback exhausted。
- 压缩摘要现在会剥离开头孤立的 `</think>` 闭合标签（provider 把 reasoning 走独立通道、但闭合标签泄漏到可见内容时产生），而不是触发摘要 repair 重试；开头未闭合的 `<think>` 或正文中间的内联标签等语义不明的情况仍会被拒绝并 repair。
- 恢复会话或跨 provider 回放历史时，现在会跳过空的或不可回放的 reasoning-only assistant 消息，避免旧 reasoning / thinking 内容导致 provider API 拒绝请求。
- TUI 流式输出现在会在工具调用卡片出现前先 flush 已缓冲的 thinking 增量，避免 provider 交错发送 thinking 与 tool-use 事件时生成多余的 thinking 卡片。
- Patch 工具现在兼容模型常见的 `@@` 纯锚点写法：当一个 hunk 只含未修改的上下文行、而整个 patch 至少有一处 `+`/`-` 修改时，该 hunk 被接受为 no-op 锚点——它匹配当前文件并推进后续 hunk 的搜索位置，但不修改文件。兼容提示只会追加到模型可见的工具结果上下文（不展示到 TUI），让模型以更低的失败重试成本学到推荐的单 hunk 写法。工具描述与错误信息现在明确区分上下文 marker 空格与源码缩进，并给出纯插入示例。整 patch 只含上下文行时仍会被拒绝，并给出可操作信息。
- Patch 工具现在会在严格解析失败后恢复模型生成的畸形尾部 `*** End Patch...` footer，同时保留合法的 hunk 上下文，并继续拒绝其他顶层 `*** ...` 操作。面向模型的格式提示也更短，强调单文件 direct `@@` hunks，而不是 Codex `apply_patch` envelope。
- 压缩、hook、subagent prompt 和 skill 列表使用的文本截断路径现在会保留 UTF-8 rune 边界，避免中文、日文或 emoji 内容被截断时破坏历史文件或模型可见文本。
- fallback 或回放目标无法接收 image/PDF 时，Chord 现在会在发送前丢弃不支持的二进制 part，而不是让整个请求失败或把目标模型无法处理的附件继续转发出去。

## 0.7.0 - 2026-06-28

### 重大变更

- **编辑工具名称与格式：** 原先以 `edit` 暴露的 patch hunk 编辑器现在改名为 `patch`；`edit` 现在使用 `old_string`/`new_string` 替换格式。请更新引用旧 `edit` patch hunk 格式的权限规则、hook 过滤器、skill `allowed_tools` 和外部集成。
- **编辑工具权限回退：** `edit` 与 `patch` 现在共享同一个编辑工具族。当另一个格式没有同名显式规则时，一个格式的规则会作用到另一个格式，包括 `deny`。如果需要禁用某个面向模型的格式但保留另一个，请同时配置两个名字。
- **Anthropic transport 配置：** `providers.<name>.compat.anthropic_transport` 不再读取。请从现有配置中移除该设置；Anthropic Messages 请求会始终使用下文说明的 Claude Code 风格传输提示。
- **导入 CLI：** `chord import --tool-mode` 已移除，因为可识别的外部工具调用现在总会转换为结构化 Chord 工具卡。
- **Codex OAuth 运行时状态：** Codex OAuth 运行时缓存现在使用 `auth.state.json`，不再使用已发布版本中的 `auth.state.yaml`。已有 quota/reset/账号状态缓存可通过 warm-up/轮询重新生成，但 YAML 缓存不会自动迁移。

### 亮点

- 按模型族暴露更贴近训练背景的编辑工具：GPT/o 系列使用 `patch` 的 `@@` hunk，Claude/Qwen/DeepSeek 风格模型使用 `edit` 的 old/new 替换。
- Responses、Anthropic Messages、Codex OAuth、流式超时、错误分类和 fallback 状态展示等 provider 传输与重试行为整体对齐。
- 请求级上下文剪裁更安全、更有用：更强保护近期高风险输出，并为较旧工具结果生成更好的类型化摘要。
- TUI 渲染、状态展示、错误诊断、变更文件统计、fallback 模型显示和宽终端卡片布局获得多项可靠性与性能打磨。
- 工具链更稳健：`read` 返回原始内容，`grep`/`glob` 支持多根搜索，`patch` 更快且失败诊断更清晰，`question` 容忍单对象输入，图片工具结果会附着在工具卡上。

### 改进

- Responses API 请求现在对每个 `type: responses` provider 都使用同一套 Responses 请求形态，显式发送 `tool_choice`、`parallel_tool_calls`、`store`、`stream`、`include` 数组，并在有 session id 时发送 Codex 兼容的 `client_metadata`。`store` 仍默认 `false`，但显式 provider / model 配置现在会生效。只有请求里带 reasoning 块时才会请求 encrypted reasoning content。会校验这套请求形态的中转站不再返回 `invalid codex request` 拒绝请求。
- Anthropic Messages 请求现在始终发送 Claude Code 风格的客户端提示，包括 `x-app: cli`、默认 Claude Code beta feature 列表，以及用于缓存 / 路由亲和的 JSON 格式 `metadata.user_id`。这些传输细节像 Responses / Codex 请求形态一样隐式启用；旧的 provider 配置项 `compat.anthropic_transport` 不再读取，也不再需要。升级提示：该配置项在已发布版本中（包括 `v0.6.3`）已经存在，因此升级时应从现有配置中移除 `providers.<name>.compat.anthropic_transport`。provider 级 `user_agent` 仍可配置，便于需要特定客户端 / 版本字符串的网关使用。其中 `context-1m-2025-08-07` 是例外：由于官方 API 会真实执行它（受权限门槛限制、超过 200K 切换长上下文计价、对不支持的模型直接报错），Chord 只在模型声明窗口达到 1M token 时才注入（优先 `limit.input`，否则 `limit.context` >= 1000000），与 Claude Code 仅对 1M 能力模型发送的做法一致。
- 推理块现在在 `effort` 或 `summary` 任一配置时即会发送（此前仅 `effort` 触发），修复了仅配 summary 的推理配置被静默丢弃的 bug。
- 非官方 Codex 的 Responses 兼容 provider 现在会在规范化后透传 `reasoning.effort`，允许 GLM 等 provider 使用 `max`、`minimal`、`none` 等自定义取值；官方 Codex 后端仍保留受限取值集合。
- Responses HTTP 请求现在都会在授权头之外发送同一套 SSE 请求头（`originator`、`Accept`、`OpenAI-Beta: responses=experimental`），不再取决于是否配置了 `preset: codex`；User-Agent 继续默认使用 `chord/<version>`，并尊重 provider 级 `user_agent` 覆盖。
- WebSocket Responses 传输现在从请求体传播 `include` 数组，而非硬编码空数组。
- Provider 级超时配置现在支持通过 `response_header_timeout`、`stream_idle_timeout` 和 `websocket_handshake_timeout` 分别覆盖单个 provider 的初始 HTTP 响应头超时、流式空闲超时和 Responses WebSocket 握手超时。
- JSON 热路径处理更快，包括 LLM 流解析、MCP JSON-RPC 编解码、会话导入 JSONL 解析和 `auth.state.json` 加载。
- 本地文件工具读取已有文本文件时现在优先使用 UTF-8 或带 BOM 的 Unicode，并保留对 GB18030、Big5、Shift-JIS 等常见地区性编码的受限支持。无法明确识别或不受支持的编码仍会快速失败；`web_fetch` 仍会按 HTTP 响应声明的 charset 解码。
- `read` 现在返回不带行号 gutter、也不额外缩进的原始文件文本，复制片段用于 patch hunk 或缩进敏感格式时更安全。
- `read` 现在使用更精简的 `READ_RESULT lines=a-b total=N` header；只有实际丢弃请求行时才报告 `truncated=budget`，不再为 UTF-8 文件显示 encoding 噪音，并会在 `offset` 严格超过 EOF 时直接报错而不是静默夹到文件末尾。
- `grep` 现在接受 `paths` 与 `includes` 数组，用于多根目录搜索和路径 glob 过滤；`glob` 现在接受 `patterns` 数组；当 `grep` 正则表达式无效时，会自动降级为字面量文本搜索并在结果中明确提示。`glob` 权限检查也会评估每一个请求的 pattern，避免后续 deny/ask 规则被前面已允许的 pattern 绕过。
- `grep` 在部分搜索路径失败时，现在会把每个失败路径作为结果备注返回部分结果，而不是整个调用失败；只有所有请求路径都失败时才报错。
- `chord import` 现在会在参数能标准化时始终把可识别的外部工具调用转换为结构化 Chord 工具卡。此前发布过的 `--tool-mode` flag 已移除，因为它不再改变导入行为。
- `edit` 和 `patch` 现在不再要求先通过 `read` 或系统解析的 `@file` mention 观察文件再修改文件；工具提示仍会在精确文本或 hunk 上下文尚未验证时建议先检查目标区域。已观察过的文件仍会作为 snapshot 跟踪，因此外部变更仍会触发风险提示并在必要时创建备份。
- 当 patch hunk 应用失败但与文件中的某一长行只存在很小差异时，现在会指出最接近的文件行号和首个差异列，便于恢复过期的单行 prompt、URL 或文档字符串。
- 当 patch hunk 的旧行无法在文件中构成连续块时，错误信息现在会解释原因：文件中还存在多少 hunk 行，或最长相邻匹配段及其起始行号；如果文件在上次读取后在磁盘上发生过变化，错误中还会提示 hunk 可能基于过期内容。
- TUI 内容查看器现在会在全量复制快捷键下复制原始查看内容；失败的 `patch` 工具卡片复制会在可见卡片内容被剪裁时使用完整 raw patch；恢复 inline 图片/PDF 附件时，输入框会使用文件名标签显示附件，但不会向模型消息额外添加重复文本 part。
- TUI 助手卡片现在在宽视口下会以文本内容宽度为背景终点，不再沿卡片宽度拉伸背景填充。
- 自然语言文本（用户/助手消息、thinking、状态卡片）在宽终端上的换行上限现在放宽到 160 列；代码块、diff 和工具卡片仍保持适合等宽对齐内容的 120 列上限。
- TUI 调色板对比度提升，卡片表面灰阶步长加宽、次要前景色调整，工具卡与助手消息区分更清晰。
- 流式渲染在长模型响应中效率更高，文本出现更流畅。
- 恢复会话选择器现在会显示对齐的 `Msgs` 消息数列，便于在打开前区分大小不同的会话。
- TUI 现在提供 `Ctrl+E` 错误面板，记录当前对话的中间重试错误和最终错误，并在 `/new` 开始全新对话时清空；可查看 provider、model、打码后的 `key=...` 标识、HTTP 状态码，以及可用时的结构化 API code/type 字段。
- 权限确认的规则建议现在会为复合 Shell 命令列出命中的 ask 规则，规则选择器也会预先勾选每一条命中的 ask 规则，让一次批准即可保存所有阻塞规则。
- `question` 现在容忍用单个问题对象代替文档中要求的 `questions` 数组，与 `grep`、`glob` 的标量转单元素列表容错保持一致。
- 请求级上下文剪裁现在会保护近期高风险工具输出，例如 diff、失败断言、stack trace、权限/安全错误，避免它们仅因很长的单轮工具链推进了 effective age 就被剪裁。默认 `context.reduction.read_like_age_turns` 也基于近期会话统计从 1 上调到 2，让刚读取的文件上下文以较低的观测 token 成本多保留一个 effective turn。
- 上下文剪裁现在不会再把未剪裁的 prompt-cache surface 当作保护路径复用：每次 main-model 请求前仍会执行正常的请求级剪裁，低压力下的稳定前缀复用也只会复用已经产生剪裁收益的前缀。
- 当所有 TODO 完成后，上下文剪裁现在会给下一次 main-model 请求一个单请求收尾宽限窗口。默认 `context.reduction.wrap_up_grace_requests: 1` 只在同一模型仍然活跃、没有排队的用户输入、上下文未处于高压、且新估算收益低于 `min_incremental_saved_tokens` 时避免低价值的最终 prompt surface 抖动；如果已有已剪裁前缀，收尾请求会复用该已剪裁前缀，而不是恢复原始工具输出。
- 上下文剪裁现在默认只保留更短的成功 shell 输出片段，减少上下文压力下保留的低信号终端输出。
- 请求级上下文剪裁现在会为较旧工具输出生成更安全、更有用的摘要：过期错误会保留关键失败 / 断言 / 鉴权行而不是只留下省略标记，泛化 stale 输出会保留头尾片段或在检测到 search/source/path-list 形态时路由到对应摘要，shell 输出会先按内容路由再决定是否走成功输出省略，搜索摘要会按文件分组，debug 剪裁统计也会包含聚合的跳过原因和可能过度剪裁信号，便于后续离线调参。
- Codex OAuth 运行时状态现在用用户在工作区内的组合键（`account_user_id`）识别账号，不再只按 account/workspace ID 区分，避免多个用户共享同一工作区时 quota/status 更新互相覆盖。只含 refresh 的凭据在首次成功刷新后会从临时 `refresh_sha256:<digest>` state key 迁移；OAuth access token 现在需要能解析出 account 与 user/account-user claim。
- Codex OAuth 运行时状态现在改用 `auth.state.json`，不再使用已发布版本中的 `auth.state.yaml`；已有运行时缓存可由 warm-up/轮询重新生成，但 YAML 文件中的 quota/reset/账号状态缓存不会自动迁移。
- `chord auth refresh <provider>` 现在可以刷新某个 provider 下所有带 refresh token 的 Codex OAuth 凭据，逐账号报告成功 / 失败 / 跳过状态，并保留 rate-limit reset 提示。
- `view_image` 等工具返回的图片现在会保留在对应的工具结果上，在 TUI 的工具结果卡片中显示为可打开的缩略图，并会对支持该能力的 API 通过 provider 原生的多模态 tool/function result 格式发送。`view_image` 只会在权限允许、有效 model pool 的第一个模型支持 image 输入且该模型不是 OpenAI Chat Completions 时可见；后续回放或 fallback 目标不支持 image/PDF 输入时，Chord 会在发送前丢弃不支持的二进制 part，而不是把目标模型无法处理的附件继续转发出去。

### 修复

- TUI 状态栏和信息面板现在会在 fallback / retry 尝试切换 provider 或模型时立即更新显示的模型，展示当前正在尝试的模型，而不是等到首个成功响应的 provider 后才更新。
- 流式响应中断恢复现在覆盖 OpenAI 兼容 Chat Completions，以及 Anthropic、Gemini 与 Responses provider：当流在已有可见助手正文后结束时，Chord 会将正文作为 interrupted 上下文保留；未完成的工具调用、thinking 和 reasoning 仍会丢弃，使下一次请求能继续正文而不会重放不安全的半截结构。
- 卸载空闲 language server 进程时，LSP 资源关闭不再把正常的 stderr 管道关闭记录成错误。
- 上下文压缩成功或跳过后，现在会在保存恢复状态前清理压缩前遗留的最近请求 token 样本，避免压缩后的 usage 缺失或请求失败时立即再次触发一次很小的自动压缩。
- 工具调用解析现在会在 Responses 兼容网关发送重复的部分 function-call 事件时保留已有的有效工具元数据；当网关延迟补充 `call_id` 时，流式工具调用回调会保持稳定 ID；从 Responses 完成输出中恢复的工具调用会发出成对回调；Anthropic/Gemini/OpenAI 兼容/Responses 中缺少 ID 或名称的异常工具调用会被丢弃，且不会发出孤立的流式开始、增量或完成回调；缺失或未知工具也会按无效调用报告，而不再误报为权限策略拒绝。
- 请求级上下文剪裁现在会在旧的 stable prefix 复用会破坏当前 tool_call/tool_result 链时跳过复用，避免产生孤儿 tool result 和严格 provider 的 400 错误。
- 重试日志和 LSP service-note 日志现在会区分可操作失败与中间 fallback / 已抑制的非操作性提示，减少正常成功流程中的误导性运行时噪声。
- 工具调用卡片 header 现在会优先展示主参数，单行摘要可利用更宽视口；括号内的次要参数会优先缩短。`grep` 的搜索路径等于当前工作目录时会隐藏，子目录会以相对工作区的路径显示。
- 流式请求重试或回滚时，现在会清理部分生成的 thinking 内容和待处理的 thinking 翻译，避免失败流之后在 TUI 或恢复的会话状态中残留过期 thinking 文本。
- 思考翻译语言检测改进：
  - 比较前规范化语言代码（如 `zh` vs `zh-Hans`、`en` vs `en-US`），避免因格式差异导致的误判
  - 从基于字母计数改为基于语义单元计数（拉丁单词 vs 汉字），使权重分配更公平
  - 当目标语言占主导地位（≥ 50%）时跳过翻译，避免因误检测而翻译用户语言实际为主要语言的混合内容
- 对于会上报 `thinking_tokens` 用量字段的 Anthropic 兼容 provider，现在会将其解析为 reasoning token 用量，并在 TUI 信息面板中以单独的 `Think` 行展示，与现有的输入/输出和缓存用量并列显示。（官方 Anthropic API 不返回该字段，thinking 计入 `output_tokens`。）
- 侧边栏文件变更追踪现在会在比较前规范化文件路径，避免同一文件以不同路径表示（如 `file.go` vs `./file.go`）时出现重复条目
- 侧边栏文件统计现在会优先完整显示 `+N -N` 行数统计，防止改动数量信息被长文件名截断
- `write` 工具操作现在会在文件变更摘要中正确追踪，包含新文件和覆盖写入的准确行数统计
- edit/patch 工具选择的模型匹配现在使用严格模式匹配，防止误判（例如 `o10` 或 `gptx` 模型错误地使用 patch 工具）
- edit 和 patch 之间的权限回退现在正确处理通配规则和显式的单格式覆盖，因此禁用 `patch` 但显式允许 `edit` 时，GPT/o 系列模型可以回退到 `edit` 而不是失去所有编辑能力
- 推测性文件变更追踪现在能同时从 patch 和 edit 工具参数中正确提取路径，修复了 ReplaceEditTool 的文件追踪问题
- 交互式命令检测现在能正确允许管道命令（如 `man git | grep`），并提供针对具体命令的非交互式替代方案，而不是给出通用的终端建议
- Patch 工具现在会对缺少具体标识符的 `@@` header 使用软锚点回退，减少 header 格式不精确导致的误失败
- Patch 工具现在会检测并拒绝只包含上下文行、没有 `+`/`-` 变更的 patch，并给出可操作的错误信息
- System prompt 与工具 schema 描述现在会根据可见工具动态适配，避免引用不可用工具
- 现在会在执行阶段强制执行 `edit` / `patch` 工具可见性，因此只看到 `edit` 的模型不能执行从早先对话历史中学到的隐藏 `patch` 调用；LSP 诊断提示也会使用当前模型实时适用的编辑工具名。
- LSP 工具可见性现在会正确要求已配置 LSP manager 实例
- `write` 现在会在写入文件内容时报告执行进度，使较长写入过程与其他本地文件变更工具的反馈更一致。
- Patch 工具性能：大文件处理性能从约 30 秒优化到毫秒级，通过延迟应用规范化回退、在 hunk 匹配已能判断唯一/歧义时立即停止、先限制昂贵诊断扫描窗口并仅在必要时回退到全量扫描，以及添加快速诊断路径实现。在 3000+ 行文件的失败场景下提供约 600 倍性能提升。
- 工具卡片（Done 报告、确认提示等）中的代码块现在会对长行进行换行并带续行缩进，而非溢出卡片边界，修复了 CSV 数据和长 shell 命令的显示问题
- Provider 错误分类现在优先使用结构化的 `code`/`type` 信号（包括错误体内嵌套的 JSON），而非纯文本匹配；对于不提供结构化字段的网关仍保留消息文本回退。未识别的 HTTP 400 现在按终态请求/参数错误处理，不再跨 key 和模型重试；而配额、上下文超限、并发限制、Codex WebSocket 链路状态不匹配以及带 `Retry-After` 的 400 仍保留各自的重试/冷却处理。
- 兼容网关返回临时性 HTTP 400 且没有 `Retry-After` 时，现在使用 1 秒的短探测冷却；纯 all-keys-cooling 等待会显示 `cooling` 而不是 `retrying`。配置了 `stream_retry_rounds` 时，all-keys-cooling 重试轮也会受该上限约束，与已记录的重试上限语义一致。
- 压缩续跑和长度恢复使用的请求级 tuning override 现在会与模型/variant 默认值合并，而不是整体替换，避免这些恢复路径之后的 OpenAI Responses 请求丢掉已配置的 `reasoning`/`text` 字段，同时保留 Anthropic/Gemini 的 thinking 与缓存默认值。
- 环境变量 `CHORD_API_BASE` 现在会作为 `--api-base` 的回退真正生效；两者同时设置时仍以 CLI flag 为准。
- Provider 的流式 HTTP client 现在不再用总请求计时器截断健康流：`response_header_timeout` 控制初始响应头等待，`stream_idle_timeout` 控制流式 chunk 之间的空闲等待。辅助非流式调用不再把响应头设置复用为总请求超时。
- 流式 assistant 卡片在内容仅为占位符（点号或省略号）时不再加入会话；真实内容到达后会替换占位符，仅含占位符的块会被丢弃而不是渲染成空卡片。
- 工具失败结果文本与错误文本相同时，现在只返回一次而不再追加重复的 `Error:` 块；证据收集与请求级上下文缩减现在也会根据结构化的工具结果状态识别工具错误，因此没有 `Error:` 前缀的此类结果仍会按错误处理。
- AGENTS.md 工作区指令现在会在 main agent 与 sub-agent 中带明确范围和可见性说明注入：Chord 会从项目根目录到当前工作目录加载适用的完整 AGENTS.md 内容，作为内部 user-role meta message 放在第一条真实用户消息之前，并以 `# AGENTS.md instructions` 为头部、用 `<INSTRUCTIONS> ... </INSTRUCTIONS>` 块包裹，使其被视为持久工作区指导，而不是可选上下文。
- Fork 编辑后的 TUI 消息现在在会话恢复与 fork 事件后仍会保留 inline 图片/PDF 附件，不会被延后执行的 transcript 重建清除。
- Gemini 工具 schema 现在会在发送 function declaration 前剥离 Chord 内部使用的 coercion 标记。
- Shell 权限回退检查现在在展示命中规则建议时仍保留复合命令复审语义，避免窄 allow 规则自动放行未解析的复合命令。
- 请求进行中挂起的 model-pool 切换现在会保留原始 pool，取消或应用切换时能恢复预期状态。
- TUI 中 cache-read 百分比现在使用输入侧 prompt tokens 加上 provider 单独上报的 cache-write tokens 作为分母。
- Anthropic 兼容网关在 `message_delta` 事件中上报 usage 时，不会再用 0 覆盖已有的非零 input token 计数。
- TUI 信息面板的 changed-files 区域现在会优先完整显示 `+N -N` 行数统计，而不是让长文件名挤掉改动数量，与较窄侧边栏的行为一致。
- TUI 信息面板现在会在鼠标指针位于其上方时响应鼠标滚轮或触摸板独立滚动，较长的 changed files 或状态区块不再被输入区截断。
- 被拒绝的折叠 Shell 工具卡片现在会把展开提示显示在拒绝原因之前，提示不再被挤到结果文本下方。
- 成功的 `edit`/`patch` 工具卡片现在会在文件编辑后仍存在 LSP 诊断时显示 `↳ Diagnostics:`，同时隐藏常规成功样板文本。
- TUI 侧边栏较窄时现在会优先保留 changed-file 的 `+N -N` 统计，而不是让长文件名挤掉改动数量。
- 编辑 forked TUI 消息后重新提交时，现在会保留 inline 图片附件，即使可见 prompt 文本已被修改。
- 自动压缩现在以 provider 返回的 usage 为权威依据：请求级本地 token 估算不再清除已经由 usage 触发的压缩请求。
- 切换 Codex OAuth key 时现在会清除过期的 inline rate-limit 快照，避免上一个已耗尽 key 让下一个 key 继续冻结请求级上下文剪裁。
- Done 确认对话框现在会用 dialog 专属 surface 渲染 Markdown 和 fenced code block，避免确认弹窗里混入助手卡片背景色。
- TUI 工具错误卡片现在不会在错误正文里重复显示开头的 `Error:` 前缀。
- TUI 中的助手 Markdown 表格现在可在大终端上使用更宽的卡片宽度，减少较宽 review 表格的纵向换行。
- TUI 消息渲染现在会在绘制卡片前转义原始控制字符，避免粘贴内容或模型输出包含 `\x01` 等字节时出现背景色异常。
- 请求进行中切换 model pool 现在会在下一次请求边界生效，不再打断正在进行的请求；状态栏与信息面板会显示下一次请求将使用的模型。
- 失败的 `patch` 工具卡片现在会先显示本次尝试的 patch，再显示错误文本，便于在阅读诊断前先检查失败 hunk。
- 向聚焦 agent 提交消息时，现在会附带 `@file` 引用的文件内容 parts，不再只发送纯文本。
- 当 provider 报告账号或 workspace 已停用时，OAuth key 现在会从选择中永久移除，包括以 HTTP 402 返回的停用错误。
- `view_image` 后恢复会话时，工具返回的图片不再显示成用户手动发送的消息。
- TUI 渲染现在会禁用终端硬滚动优化，避免 Chord 的 sticky transcript 布局中出现重复分隔线或旧边框残留。
- 在 TUI 输入框粘贴剪贴板图片时，现在不会再重复添加图片附件；删除 inline 图片占位符时也会同步移除对应附件 chip。

## 0.6.3 - 2026-06-05

### 亮点

- 多模态：跨 provider 的 PDF 输入支持，以及用于本地图片的内置 `view_image` 工具
- 上下文剪裁现在对大型工具结果使用类型化摘要，保留关键信息
- 卸载空闲的 LSP/MCP 资源以降低内存占用
- 改进 `edit` patch 容错性，TUI 工具结果显示更清晰
- `grep` 与 `glob` 现在会在调用方已知精确文件路径时跳过整棵搜索根的遍历：`grep` 的 `includes` 或 `glob` 的 `patterns` 里写普通相对文件名，会直接在搜索路径下解析并读取或 stat，不再递归遍历整个根。当某次搜索仍要扫描非常大的根（如系统临时目录、家目录、`/`）却只匹配到极少候选文件时，会提前中止并返回一个可恢复的错误，提示把完整文件路径作为搜索路径或缩小搜索范围，而不是卡住几分钟。工具描述也补充说明：路径/文件名过滤器是在遍历过程中生效的，并不能避免遍历搜索根本身。

### 新功能

- 新增跨 Gemini、Anthropic、OpenAI Responses 和 OpenAI Chat provider 的 PDF 多模态输入支持，包括 TUI 附件 chip 与会话恢复。
- 新增内置 `view_image` 工具：支持图片输入的模型可以用它把本地 PNG/JPEG 载入上下文，并复用与 `read` 相同的本地路径权限处理。

### 改进与修复

- 上下文剪裁现在会按类型摘要旧的大块工具输出：搜索结果保留查询 / 数量 / 代表命中，JSON 大块保留顶层结构和数量，构建 / 测试日志保留关键失败项，读取摘要包含行范围等元数据，而不是直接退化为通用省略。
- 面向 LLM 的工具定义现在使用 registry 按名称排序的稳定顺序，减少语义未变但工具顺序漂移导致的 prompt cache miss，同时保留现有 OpenAI `prompt_cache_key` 与 Anthropic `cache_control` 语义。
- 改进 `edit` patch 对 hunk 内空白 context 行的容忍度，减少模型生成补丁的应用失败。
- Chord 现在会在空闲数分钟后卸载 LSP 与 MCP 资源，并在下一次请求时恢复 MCP server；空闲的 LSP/MCP 行会以灰色显示，而不是显示为失败。
- `edit` 在 TUI 中更少噪音：普通成功 patch 摘要不再展开显示，但 diagnostics 仍会显示；失败的 edit 会显示本次尝试的 patch 预览，复制工具卡时仍保留完整结果。
- `edit` 成功结果现在使用项目相对路径和简洁的增删行数；失败结果会附带尝试应用的 patch 上下文，便于恢复。
- 文件工具卡现在会对常规 edit/write/delete 成功结果使用紧凑摘要，并且工具错误结果可以显示和复制，不再从卡片中丢失。
- 修复当前 auth 状态使用负数 credential-index 哨兵值时，OAuth credential 刷新可能崩溃的问题。
- `@` 文件补全现在会把当前模型支持的图片 / PDF 文件作为附件处理，隐藏当前模型不支持的媒体类型，并在输入框 / 转录区标记不支持或已加密的附件。
- 切换到不支持图片 / PDF 输入的模型时，会在 provider 请求前过滤历史中不支持的二进制 part，同时保留历史工具调用结构。
- 修复信息面板的上下文 `Bytes` 显示：新会话从 0 用户上下文开始，恢复会话后立即显示下一次请求会使用的剪裁后大小和节省比例估算。
- 取消当前 turn 时会保留已经成功完成的工具调用，因此在较慢的后续工具上按 Esc，不会再把前面已成功的工具卡改写成 `context canceled`。
- TUI 现在会在 turn 忙碌期间明确显示待生效的模型或 pool 切换，让状态栏和信息面板能区分当前正在运行的模型与已排队的切换。
- `edit` 现在会给模型更清晰的补丁写法指引，并接受更多常见的补丁上下文，减少可避免的编辑失败。
- deferred 的工具参数流式更新在节流渲染状态变化时会强制触发最终 TUI 刷新，避免隐藏或部分渲染的工具参数停留在旧内容。
- 对最后一条用户消息按 `ee` 编辑时，现在会从当前会话移除该消息并载入输入框，而不是 fork 一个新会话。

## 0.6.2 - 2026-06-02

### 亮点

- 内置工具名统一为 snake_case（`ApplyPatch` → `edit`、`WebFetch` → `web_fetch`、`TodoWrite` → `todo_write` 等）——请更新引用旧工具名的权限规则。
- 上下文剪裁更智能：在长工具链上更早裁掉陈旧输出，同时对 prompt cache 更友好。

### 重大变更

- 所有模型可见的内置工具名都改为 snake_case（例如 `ApplyPatch` → `edit`、`WebFetch` → `web_fetch`、`TodoWrite` → `todo_write`）。不提供兼容别名——请更新权限规则、hook 工具过滤器、skills 的 `allowed_tools`，以及所有使用旧 PascalCase 名的集成。会话导入仍会识别 Codex `apply_patch` 等来源工具名并映射为 `edit`。

### 改进与修复

- 上下文剪裁现在会在很长的单轮工具链上更早裁掉陈旧工具输出（年龄按整体进展计算，而不只看后续用户消息），同时 warmup 保护会避免反复剪裁低压力的 prompt 前缀，让 prompt cache 保持有效。`context.reduction` 接受 `true` 或 `{}` 表示默认调优，并暴露更细的调优项（`cache_aware_min_usage`、`warmup_message_limit`、`min_incremental_saved_tokens`、`high_pressure_usage`、`force_prune_usage`）；`context.reduction: false` 现在会报错，而不是静默当默认处理。
- 侧边栏的 reduction 节省量现在显示当前请求实际省下的 messages / bytes / tokens，并在回到 idle 后继续可见。
- `edit` 在补丁应用失败时给出更明确的提示——指出复制了行号 gutter、缩进漂移、文件内容已过期，或 function/class anchor 不匹配等常见问题。

## 0.6.1 - 2026-06-01

### 亮点

- 新的 `edit` 工具以 patch hunk 方式修改已有文件，大幅减少旧 `Edit` 的精确字符串匹配失败。
- YOLO 模式：通过 `--yolo`、`/yolo on|off` 或 `Ctrl+Y` 临时绕过权限确认。
- Git 状态侧边栏，显示分支、改动/暂存/stash 数量与 ahead/behind。
- Codex 认证与配额处理更稳健，并能从 WebSocket 状态错误中自动恢复。

### 重大变更

- **权限：** 记住的权限规则现在直接写入 agent 配置文件（project 规则写入 `<project>/.chord/agents/<role>.yaml`，global 规则写入 `<config-home>/agents/<role>.yaml`），不再使用单独的 permissions overlay。先前写在 `.chord/permissions/<role>.yaml` 的规则不再被加载，如仍需要请手动迁移。内置 planner 现在默认只允许在 `.chord/plans/*` 下执行 `write`/`edit`。
- **配置：** HTTP `User-Agent` 覆盖移到 provider 级 `user_agent`。请求默认使用 `User-Agent: chord/<version>`，除非显式覆盖。
- **配置：** 移除未使用的 `context.reduction.model_pool` 和 `maintenance.size_check_interval_hours`。上下文剪裁保持确定性、不调用模型；需要 LLM 参与的压缩请用 `context.compaction.model_pool`。
- **配置：** 移除模型字段 `supports_fast`——请迁移为 `supported_service_tiers: [fast]`（或省略以使用 preset/provider 默认值）。
- **兼容性：** 移除剩余的 pre-1.0 兼容路径——Codex 导入只接受当前 rollout schema，`--config` 不再是 `--config-home` 的别名，headless 模型切换只接受 `set_current_model_pool`。

### 新功能

- `edit` 以原生单文件 patch hunk 替代旧 `Edit` 来做局部修改（`write` 仍负责整文件写入，`delete` 负责删除整文件）。它强制先读后改，容忍 Codex `apply_patch` 的 envelope 标记（`*** Begin Patch` / `*** Update File:` / `*** End Patch`），并在一个 hunk 匹配到多处时报告候选行。若文件在你上次读取后发生变化，编辑会基于当前内容校验，并把有风险的覆盖写入备份到会话目录（按文件和会话设上限）。
- YOLO 模式（`--yolo`、`/yolo on|off`、`Ctrl+Y`）临时绕过 MainAgent 的权限确认；Handoff、Delegate、Cancel、Done 仍需批准，启用时状态栏显示 YOLO 标识。
- `/rules` 现在即使没有已存规则也能打开，可添加 session/project/global 级的 allow/ask/deny 规则；记住规则的选择器允许保存前先编辑建议的 pattern。
- Git 状态侧边栏：紧凑、可折叠的 Git 摘要（分支或 detached commit、worktree 名、改动/暂存/stash 数量、ahead/behind），异步刷新且不阻塞渲染。
- LSP：Python 诊断新增 `ruff` 快速后端；大文件会自动改用它，而不是阻塞在完整分析上。新增顶层 `diagnostics.*` 配置控制各后端命令与输出上限。
- Headless：新增 `local_shell` 命令/事件用于执行 `!` 风格本地命令，`Handoff` 会发出结构化 `handoff_request` 事件并支持 `handoff` 批准/拒绝命令。
- Service tier（`/tier`、`Ctrl+R`）现在会同步作用到 SubAgent。
- Thinking 译文按 block 持久化到会话目录，并在恢复会话时还原。
- 对话卡片、查看器和输入框之间的鼠标文本选择保持一致（双击选词、三击选行）；`yy` 把工具卡复制为结构化 Markdown。
- 会话导入会把可识别的外部工具（`read`、`shell`、`grep`、`glob`、`edit`、`write`、`delete`）转换为最接近的 Chord 工具卡。

### 改进与修复

- `@` 文件补全在非空根目录前缀查询时回退到直接匹配根目录，因此像 `AGENTS.md` 这种被 `.gitignore` 排除出 Git 索引的文件也能补全。
- `Grep` 和 `Glob` 降低了默认结果上限并新增字节上限，避免过宽的搜索挤占更相关的上下文。
- Codex：access token 必须包含可解析的 account ID，token / refresh token 的认证失败会被归类为不可恢复，不再做无意义的重复 refresh。`key_order: smart` 只把完全用尽（100%）的窗口视为耗尽（99% 仍算可用）并分开比较短窗口与周窗口。WebSocket 链状态不一致的 400 会重置链状态并以全量重发重试一次；usage-limit 错误跳过缓慢的 HTTP fallback，直接进入 key/配额处理。
- 共享同一 access token 的重复凭证 slot 现在会同步更新 cooldown、recovering、quota-exhausted 和 success 状态，避免已耗尽 token 通过另一个 slot 被再次选中。
- 兼容网关：看起来是临时态的 400（如 `Concurrency limit exceeded`）会冷却并轮换 key 后继续重试；官方 API 的请求参数类 400 仍立即停止。API 400 被当作模型级失败处理，使 client 可以尝试另一个配置的模型。
- 恢复的会话在送往 provider 前会修复结构破损的回合，没有对应工具调用的孤儿 tool result 会被丢弃。
- OAuth slot 只在真实认证失败后才标记为 expired，而非依据本地 `expires` 元数据；`auth.state.yaml` 变化时 Codex 运行时状态会自动重载（其它 Chord 进程的更新无需重启即可生效）。
- Loop 模式：`Done` 不再有验证状态门槛（未完成 TODO、活跃 subagent 仍会阻止退出）；自动与手动压缩现在都能在 loop 模式下运行，让长会话能在 context 预算耗尽后继续。`/compact` 在后台运行，可在回合进行中触发并在下一个安全节点应用。
- 信息面板的 Bytes / Messages 现在反映将真正发送给模型的内容，并带剪裁后百分比。
- LSP 诊断在编辑后会等待新结果（减少 gopls 等 server 的瞬时误报），并剪裁为简洁、按优先级排序的块。
- Plan 执行通过 `@<plan-path>` file mention 传递 plan，而不是把它内联进系统提示词。
- 确认弹窗与 `Question` 的拒绝原因会完整保留你的原文，包括换行。
- TUI 打磨：`gg`/`G` 把焦点移到第一个/最后一个卡片，恢复的工具卡保留状态和 diff，`Ctrl+T` 消息目录内联渲染并支持翻页，补全显示自定义命令 scope 与 `/tier` 一致性，overlay 移除未公开的快捷键，大会话中的滚动与焦点恢复更顺畅。
- `chord cleanup sessions` 也会删除只剩空壳的 per-project 会话目录。
- `git stash show -p`、`git stash list --patch` 等只读 stash 子命令不再被当作交互式拦截。

## 0.6.0 - 2026-05-20

### 亮点

- 请求时上下文剪裁（`context.reduction`）让长会话在需要压缩前保持精简。
- `config.yaml` 缺失时的首次启动初始化向导。
- Loop 模式以 `Done`（必须带完成报告）作为唯一退出入口。
- `chord import` 可导入 Claude Code、Codex 和 OpenCode 的会话。
- `chord worktree finish` 重做为 merge-then-squash，并提供不改动任何东西的 `--check` 预检。

### 重大变更

- **配置：** `context.compact_threshold` 重命名为 `context.compaction.threshold`，不提供兼容别名。
- **配置：** 移除 `context.auto_compact`。现在 `context.compaction.threshold > 0` 时启用自动压缩，设为 `0` 可关闭。
- **配置：** 移除 `context.compact_model`。压缩现在只接受 `context.compaction.model_pool`；未设置时会克隆当前 agent 的模型池，而非回退到单个模型。
- **Headless：** 移除对外的 `tool_result` 事件。非 loop 的 `Done` 报告改用专门的 `done_completion` 事件；loop 模式的 `Done` 退出仍用 `confirm_request`，并显式携带 `done_report` / `done_reason` 字段。

### 新功能

- `context.reduction` 下的确定性请求时上下文剪裁，含陈旧工具结果的剪裁阈值，loop 模式下保持关闭。
- 默认 `chord` 命令的首次启动初始化向导：写入最小 `config.yaml`（必要时再写 `auth.yaml`），可完成 Codex OAuth 登录，复用已匹配的现有凭据，并打印实际使用的路径。
- `Done` 现在要求带非空 `report`（完整完成报告）。loop 模式下它是唯一退出入口：过早调用会被拒回给模型，满足条件的退出会弹出展示该报告的确认框。
- `chord import` 导入 Claude Code、Codex、OpenCode 的外部会话，生成可恢复的 session 和 `import-report.json`。

### 改进与修复

- 源码构建与 release 产物现在要求 Go 1.26.3+（修补了可达标准库漏洞的 toolchain）。
- OAuth 账号状态改为存放在 `auth.state.yaml`，新增 `invalidated` 状态，并不再写入 `auth.yaml`。
- `chord worktree finish` 会先把目标分支合并进 worktree 分支以在那里暴露冲突，再把结果以单个 squash commit 合回目标分支。`--check` 在不触碰真实 worktree 或目标分支的前提下预检这次 merge；若已有进行中的 rebase 或 merge，`finish` 会拒绝启动。
- 自动输入法切换只在前台标签页/窗口运行，后台标签页不再干扰当前标签页的输入法。
- 加固了本地文件/路径安全（拒绝 device 类路径），并让 config/auth 写入变为原子操作。
- 图片粘贴会对按键和终端粘贴事件去重，一次粘贴不再插入两张图片。
- 后台确认提醒会持续闪烁终端标题直到你聚焦窗口；修复压缩后信息面板 `TOKENS` 显示陈旧值的问题。

## 0.5.3 - 2026-05-11

### 新功能

- 用 `chord doctor models` 替换 `chord test-providers`：支持精确 `provider/model[@variant]` 检查、模型池审计、all-model/all-pool 模式、按目标 timeout、JSON 输出和可选 `--retry`。
- 项目 `.chord/config.yaml` 现在在启动、auth 登录和诊断中走同一套合并逻辑；格式错误的项目配置会明确报错而非静默忽略。新增 `stream_retry_rounds` 可为自动化限制公开 LLM 重试轮数。

### 改进与修复

- 恢复的会话会重建持久化的 `Read` 文件状态，因此之后的 `Edit`/`Write` 仍保留先读后写保护，又不会误要求重读每个文件。
- 未配置 `limit.input` 时，压缩和模型池 fallback 的预算会从 `limit.context` 中预留输出额度，减少超大 prompt 重试。
- `chord doctor models` 在多目标诊断间复用刷新后的 OAuth 凭据状态，避免陈旧 token 导致误报。
- 修复 Markdown 预览语法高亮：文件末尾的有序列表、标题等行在 `Read`/`Write` 卡片和代码块中保持与前面行一致的颜色。

## 0.5.2 - 2026-05-11

### 重大变更

- 模型可见的命令执行工具从 `Bash` 重命名为 `Shell`（无运行时别名）。升级前请更新权限规则（`permission.Shell`）、hook 工具过滤器、skills 的 `allowed_tools`、已保存/导入的工具调用、headless 消费方，以及引用旧 `Bash` 名的提示词。

### 新功能

- `chord worktree finish --check`：在临时隔离 worktree 中预检一次 rebase，提前告诉你能否干净收尾，同时不改动真实 worktree、也不会把它留在半个 rebase 状态。
- `Write` 工具卡片现在用带行号、语法高亮的预览展示写入的文件，和 `Read` 卡片一致。

### 改进与修复

- 侧边栏文件列表从 `EDITED FILES` 改名为 `CHANGED FILES`；被删除文件显示为删除线，且不再有伪造的 `-1` 行数。
- 默认快捷键对齐：`Ctrl+P` 为模型选择器，消息目录移到 `Ctrl+T`，默认 `Ctrl+F` 图片附加绑定已移除（可配置 `insert_attach_file` 恢复）。
- API `402` 用量/余额错误现在按 per-key 限流处理——冷却已耗尽的 key 并在 fallback 前尝试其它 key。
- 收窄非交互 Shell/Spawn 防护：普通 `read`/`select` 的 stdin 读取可正常执行，依赖 TTY 的命令仍被拦截。
- Codex 用量轮询和 OAuth 浏览器/设备码登录会在 Ctrl+C 或关闭时及时取消。
- 减少 Ghostty/cmux 在切换标签页或 resize 恢复后的残影。

## 0.5.1 - 2026-05-09

### 新功能

- 针对 `manual: true` 的 MCP server 新增手动运行时控制：`/mcp`（`status`、`enable`、`disable`）和 MCP 选择器（`Ctrl+O`），可在运行时连接/断开按需 server。自动启动的 server 保持只读。

### 改进与修复

- 修复初始 LLM client 未使用 builder agent 完整模型池的问题，使首个请求失败时能正确跨模型 fallback，而不仅在 API key 之间轮换。
- `Write` 卡片显示清晰的行数/字节摘要，不再为整文件写入展示「只写了几行」的误导性 diff。
- Thinking 翻译在某个模型返回空结果时会尝试模型池中的下一个模型。
- `Bash` 和 `Spawn` 在执行前拒绝高置信度交互式命令并使用非交互默认环境；超时/取消会从优雅终止升级为 force-kill，避免顽固子进程导致调用悬挂。
- Codex 用量轮询在 WebSocket 流安静时主动唤醒，保持 RATE LIMIT 面板及时更新。
- 升级 Bubble Tea 渲染栈，修复 Ghostty/cmux 在焦点/resize 恢复后的残影。

## 0.5.0 - 2026-05-08

### 新功能

- `chord import` 导入 Claude Code、Codex、OpenCode 的外部会话，生成可恢复的 session 和 `import-report.json`。
- 请求前的模型兼容标准化：切换 provider/model 时安全回放或降级历史中的 provider 专用 payload（Anthropic signed thinking、结构化 tools）。

### 改进与修复

- agent 配置用 `mode: main` 表示 MainAgent、`mode: subagent` 表示 SubAgent（`sub_agent`/`sub` 也接受）；hook `agent_kind` 过滤器使用 `main`/`subagent`。
- 修复工具 batch/turn 在等待共享执行配额时被取消可能导致的卡死——现在会生成 cancelled 工具结果，界面不会卡住。
- `chord worktree finish` 在 rebase 冲突时给出分步恢复命令，并在已有进行中 rebase 时提前退出。
- 修复忙碌时通过 `/models` 切换模型池的时序，使排队消息在下次请求边界使用新池。
- 工具/Bash 的 spinner 动画每个 tick 推进一帧（不跳帧）；后台会话保持相同节奏。
- 修复 reasoning 紧接 assistant 正文时 THINKING 卡片的顺序问题。
- 后台 agent 由 busy 转 idle 时在终端标题显示一次性 `✅` 完成标记。

## 0.4.0 - 2026-05-07

### 亮点

- Git worktree 支持：`chord --worktree [name]` 创建或进入一个隔离的 worktree，拥有独立的会话、缓存和导出。
- 新增 Google Gemini 一等公民 provider。

### 新功能

- `chord --worktree [name]`（默认命令和 `chord headless` 都支持）创建或进入 chord 管理的 git worktree，按 worktree 隔离 sessions/cache/exports；可与 `--continue`/`--resume` 组合。值为空时自动命名，已挂到 worktree 的分支会被复用。
- `chord worktree list` / `remove <name>` 管理 worktree，`chord resume <session-id>` 会定位会话所在的 worktree 并恢复。
- `worktree.branch_prefix` 配置可覆盖默认的 `chord/` 分支前缀（非法 ref 在启动时被拒绝）。
- Google Gemini 一等公民 provider（`type: generate-content`）：流式文本/工具/思考输出、内联图片、function calling 工具，以及 `Retry-After` 处理。

### 改进与修复

- `session-meta.json` 新增 worktree 字段；已有会话保持兼容。
- 本地 slash 命令（`/export`、`/models`）始终在主事件循环中执行，修复在 LLM 重试中途提交时界面卡在「忙碌」的问题。
- slash 补全在超过 8 项时滚动也能保持选中命令可见；`/new` 会清空侧边栏文件列表。

## 0.3.0 - 2026-05-07

### 亮点

- 运行时模型池：把模型分组为命名池，通过 `/models` 或 TUI 选择器在运行时切换当前池。

### 重大变更

- agent 模型配置现在必须引用一个或多个顶层 `model_pools`；不再接受 per-agent 的扁平 `models` 列表。每个 agent 至少要有一个池，列表中的第一个池为默认值。

### 新功能

- 模型池与 `/models`（`status`、`<pool>`、`--agent <name> <pool>`）；忙碌时切换会在下一个请求边界应用，无需等待完全 idle。
- diagnostics 和 `chord --version` 中加入构建身份（commit、dirty 状态、build/VCS 时间、Go 版本、可执行文件 mtime）。

### 改进与修复

- SKILLS 侧边栏不再把加载失败或未知的 skill 显示为已加载，并移除旧的「(loaded)」后缀。
- Codex RATE LIMIT 面板不再在窗口 reset 后卡在「1s」；会隐藏倒计时并及时刷新用量。
- 延迟的 diagnostics/export 状态卡在当前 assistant 卡片结束后立即出现，而非等到 idle。
- 修复权限确认的编辑/拒绝理由输入区无法 `Cmd+V` 粘贴的问题。

## 0.2.0 - 2026-05-05

### 重大变更

- 通过 `workspace/configuration` 提供的 LSP `options` 现在对所有 server 都必须按 section 组织（Pyright 请用嵌套的 `python` / `python.analysis` 键，而非扁平顶层键）。
- Headless：移除 `notification` envelope 类型——请改用 `idle` envelope 渲染 ready/idle 状态。
- SubAgent `Complete` 移除 `blockers_remaining` 字段；非阻塞遗留事项用 `remaining_limitations` 报告，真正的阻塞走 Escalate 或 `blocked` mailbox。

### 新功能

- Pyright LSP 自动发现项目本地 `.venv`/`venv`/`env` 解释器（类 Unix/WSL 与 Windows 布局），并把相对解释器路径按 LSP root 规范化。
- 新增会话范围的 `SaveArtifact` / `ReadArtifact` 工具，以及结构化 SubAgent 完成交接（修改文件、已运行验证、剩余限制、风险、后续建议、artifact 引用）。
- loop 的 `verify` assessment 注入专用 `LOOP VERIFY` notice 并给出明确验证指引；文档补充 `/loop on [target]`。

### 改进与修复

- 自动（阈值触发）压缩现在会在压缩后的上下文上继续推进任务，而非回到 idle；手动 `/compact` 仍返回 idle。
- 压缩后的会话列表预览/标题更准确，改用显式元数据而非从文本推断。（旧版本压缩的会话可能仍显示被污染的标题，直到重新压缩。）
- 工具卡片按终端安全的纯文本渲染（转义 ANSI、不误按 Markdown 渲染）；修复 emoji/ZWJ 字符附近的背景色异常和留白不一致。
- 修复 `ee`/fork 编辑：从会话历史路径恢复的图片会被重新读入并随消息再次发送；鼠标拖选复制会保留最后一个字符。
- 修复长会话中转录区剪裁/漂移导致最后几张卡片被隐藏或鼠标选择错位的问题。
- 本地路径工具（`Read`/`Write`/`Edit`/`Delete`/`Grep`/`Glob`）在可能时显示项目相对路径。
- 日志切换为 golog 原生纯文本输出；不再输出此前伪结构化的 `level=... msg=... key=value` 格式。
- 补充 Ghostty/cmux 在快速滚动/resize/焦点变化后的残影修复。

## 0.1.0 - 2026-04-29

- Chord 首次公开发布。
- 本地优先的终端编码 Agent，包含 Vim 风格导航、会话管理、模型/服务商配置、工具执行、LSP 集成、图片输入和 headless 远程控制。
- 提供 macOS、Linux 和 Windows 的跨平台发布构建。
