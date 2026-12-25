# 内置工具

本页列出模型可调用的全部内置工具名。在 agent 的 `permission:` 规则和 hook 的 `tools:` 过滤器中，请使用这些名称的原样拼写。

`allow` / `ask` / `deny` 的判定方式（包括编排类工具之间的特殊耦合）见[权限与安全](./permissions-and-safety_CN.md)。

## 本页怎么读

按要做的任务找对应小节：

- **读写文件**：[文件](#文件)、[搜索与导航](#搜索与导航)。
- **执行命令与长任务**：[执行](#执行)。
- **抓取网页**：[Web](#web)。
- **规划、提问与委派**：[工作流](#工作流)、[编排与控制](#编排与控制)。
- **外部工具服务**：[MCP 工具](#mcp-工具)。

`write` 和 `edit` 接收参数时，TUI 卡片会在路径字段完整到达后显示路径。`shell` 卡片可以先显示已完整到达的说明，再等待命令接收完成。字符接收进度会持续到参数接收完毕或执行开始；最终卡片按完整参数展示。

## 文件

| 工具 | 用途 |
| --- | --- |
| `read` | 读取本地文件进上下文，支持 1-based 的 `offset` / `limit` 行分页。 |
| `write` | 创建文件，或有意整体替换一个文件。 |
| `edit` | 在现有文件中替换精确文本。 |
| `apply_patch` | 应用 Codex 风格补丁（`*** Begin Patch`）：新增、更新、删除或移动文件。独立文件组可能部分成功；重试前先检查已应用的修改。 |
| `delete` | 删除整个文件。 |
| `present` | 把最终交付物（报告、图片、网页等）展示为可预览、可打开的卡片，见[文件交付与预览](./usage_CN.md#文件交付与预览present)。 |
| `view_image` | 加载本地 PNG/JPEG/WebP/GIF/BMP/TIFF 图片进上下文，统一归一化为 PNG 或 JPEG，长边超过 2000px 时缩小（动画 WebP/GIF/TIFF 取首帧；HEIC/HEIF/AVIF/SVG 会被拒绝）；仅在生效模型池的第一个模型支持图片输入时可用。本地路径权限处理与 `read` 相同。 |
| `generate_image` | 使用配置的图片模型池生成或编辑图片。参考图需要 `read` 权限，可选的 `output_path` 需要 `write` 权限。详见[图片生成与编辑](./image-generation_CN.md)。 |

模型每次只会看到 `edit` / `apply_patch` 中的一个（按模型家族选择）；补丁原生模型的文件创建/删除也经由 `apply_patch` 而非 `write`/`delete`。详见[编辑工具](./edit-tools_CN.md)。

## 搜索与导航

| 工具 | 用途 |
| --- | --- |
| `grep` | 按正则/字面文本搜索内容，输出有上限；支持多根 `paths`、`includes` glob 过滤，以及可选的 `context_lines`（0–20，默认 0；超出时自动限制并提示）返回每个命中周围的若干行。上下文行以 `\| path-line-text` 打印，命中行仍是 `path:line:text`；含空白或歧义分隔符的路径会加引号并转义；相邻命中的窗口会合并，超过 256 字节的上下文行会截短并以 `...` 结尾。上下文行占用输出预算但不占用命中数上限；预算放不下更多上下文时，更早的窗口保持完整，预算耗尽时仍在输出的那个窗口可能提前截断，之后的命中只列出命中行，并在末尾提示上下文已省略。 |
| `glob` | 按 glob 模式匹配路径，输出有上限。 |

内置 `grep` 成功结果只有在 tool-call ID 唯一时，才会为主代理或 Chord 子代理分组。同一文件的连续结果行中至少有一条命中、分组无歧义且能节省字节时，才会分组。每组只在开头用 `@@ "path"` 列一次路径，命中行写作 `:line:text`，上下文行写作 `| -line-text`。单行结果和其他未分组的结果仍逐行列出完整路径。分组不改变行号和正文，也不影响工具卡和保存的原始结果。

## 执行

| 工具 | 用途 |
| --- | --- |
| `shell` | 执行命令；长命令可转为后台任务，详见下方说明。 |
| `job_output` | 增量读取后台任务输出，或限时等待输出、完成。 |
| `job_list` | 列出你可读取或停止的后台 job（id、status、已运行时长、安静时长、标签），含主 agent 与你直接 owner 启动的 job；默认只列活跃 job，传 `include_finished: true` 才会带上保留的终态 job。 |
| `job_kill` | 按 `job_id` 停止后台 job，可选 `reason`。 |

### 命令执行与超时

执行非交互式 shell 命令。默认前台运行；带 `run_in_background: true` 时作为后台 job 启动。前台命令超过 `yield_time_ms`（默认 90000）会自动转成后台 job；`timeout_ms` 限制执行时长：前台命令默认 600000、上限 600000；`run_in_background: true` 上限 21600000（6 小时），且未显式给出 `timeout_ms` 时不设截止；`0` 表示不设截止。不可自动提升的前台命令（只由刻意等待（`sleep`）和短 `git` 查询组成的命令，或无法解析的命令）即使传 `timeout_ms: 0` 也保留默认上限，因此前台调用不会无限阻塞当前回合；耗时较长的 `git` 操作（`clone`、`fetch`、`pull`、`push`、`submodule`、`gc`、`fsck`、`repack`、`bundle`、`filter-branch`）和其它长命令一样可以提升。

长命令不必阻塞当前回合。超出前台预算的命令会继续作为后台 job 运行，工具卡片会显示它的 job id，job 结束时 agent 会收到通知，它可以先做别的事，或结束回合并等完成通知唤醒，无需干等。命令自身退出、但它起的进程组里还有进程时，即使传了 `yield_time_ms: 0` 也会同样转成后台 job，当前回合不会等这些后代结束。

一个 job 管的是命令启动的整个进程组，不只看直接子进程。命令自身退出、但它起的子进程还在跑时，job 会一直保持活跃到子进程也退出；这些子进程同样受这个 job 的 `timeout_ms` 截止、`job_kill` 和会话清理约束，所以 `nohup … &` 不再能靠熬死启动它的那层包装来逃逸。主动脱离进程组的进程（`setsid`、`setpgid`）不在此列——Chord 不会为此扫描进程树。只有命令退出那一刻记录到的某个成员仍在这个组里时，停止才会向它发信号；证明不了的话，`job_kill` 会报告「未能确认进程组已退出」，而不是朝可能已被系统回收的组号发信号。等待本身不需要这份证明：只要进程组还有响应，job 就保持活跃，所以即使 Chord 列不出某个继承了这个组的进程的 pid，job 也照样会继续等下去。在没有进程组的平台（Windows）上，job 只能以直接进程为界：`job_kill`、job 的截止时间和会话清理都只能停掉这个直接进程，结果里的停止状态会标为无法确认，因为命令留下的后代进程观察不到。

`job_output` 只返回增量输出；有界等待超时也不会杀掉 job。等待新输出时，输出停顿 2 秒或 job 退出才返回，持续打日志的 job 每次调用返回一整批输出，而不是一行。后台 job 也会随会话结束（切换会话或退出客户端都会终止它）。如果 Chord 无法确认 job 跟踪的进程已停止，就会拒绝切换会话，并将该 job 保留在当前会话的注册表中。天级任务应交给 tmux、systemd 或 CI 这类外部 runner。

`job_list` 列出正在运行或正在停止的 job，给出标签、已运行时长、安静时长和截止时间还剩多少；传 `include_finished: true` 才会连保留的终态 job 一起列出。

Shell 和后台输出超过 16 KiB 时，结果会显示简短预览及日志文件位置。需要更多细节时读取或搜索日志，不必重跑命令。不要用 `tail` 或 `grep` 管道裁掉检查输出：过滤掉的上游内容不会进入日志，管道也可能掩盖检查命令的退出状态。

前台命令耗时较长且包含这类管道时，Chord 会在结果中提醒保留输出、复用已有日志。

### 读取后台输出

如果 `shell` 或 `job_list` 显示任务编号 `35`，调用 `job_output` 或 `job_kill` 时传 `{"job_id":"35"}`。编号是纯数字字符串，仅在当前会话内有效。前台命令也会取号，所以 `job_list` 中的编号可能不连续。

读取后台 job 自上次读取以来的输出，末尾附 `[status: ...]` 状态行。`wait` 决定这次调用是否阻塞：`none`（默认）只返回当前已有输出，`output` 等到有新输出，`exit` 等到 job 结束，每次等待都由 runtime 限制在 30 秒内。等待超时不算错误：job 继续运行，结果里会标成 running，并多一行 `[notice]` 说明这次 `exit` 等待是超时还是被取消，以及 job 已经安静了多久。连续多次非阻塞读取都没有新输出时，仍会返回当前快照，并附带停止轮询的提示，所以只在有理由时才继续读。返回给模型的文本会去掉终端转义序列。

## Web

| 工具 | 用途 |
| --- | --- |
| `web_fetch` | 抓取 URL 并转成可读文本；权限规则可按 URL 模式匹配。 |
| `web_search` | 通过 provider 的 hosted 搜索工具检索网络，返回摘要与编号来源。默认关闭，需用 `compat.hosted_tools: [web_search]` 开启（见[配置与认证：WebSearch](./configuration_CN.md#websearch)）。 |

`web_search` 只在路由源里存在已启用、能承载声明的目标时出现：未设置 `model_pool` 时使用调用 agent 的模型池，设置具名 `model_pool` 后使用该配置池；目标必须是列出 `compat.hosted_tools` 的 Anthropic Messages 或 OpenAI Responses 模型。每次调用在 provider 侧执行一次搜索，返回摘要和编号来源；可用 `allowed_domains` / `blocked_domains` 缩小范围。顶层 `hosted_tools` 目录还能定义其他 hosted 工具（见[Hosted tools](./configuration_CN.md#hosted-tools)）。

启用[主请求原生搜索](./configuration_CN.md#主请求原生搜索)后，Anthropic 可以同时返回待执行的搜索和本地工具调用。Chord 用本地工具结果续跑，并将运行期提醒放在结果内部；新用户输入和邮箱消息留在队列中，等原生搜索完成后再投递。

## 工作流

| 工具 | 用途 |
| --- | --- |
| `todo_write` | 维护当前任务的可见 TODO 列表。 |
| `question` | 向用户提出结构化问题并等待回答。每次模型阻塞等待最长五分钟，超时可能返回 `wait_timed_out` 和仍待回答的问题 ID；问题本身保持开放，模型可以重新评估，或用这些 ID 再次等待。`user_required` 问题在回答入口可用后连续五分钟没有已上报的活动时以 `no_response` 关闭；已上报的活动会重置计时，无法上报活动的客户端则从展示时固定计时五分钟。外部 Agent 的提问和已保存工作流的输入不受模型等待上限限制，但它们也是 `user_required` 问题，同样在五分钟没有活动后关闭；此时外部提问被拒绝，工作流不会启动。该工具的 `ask` 会被归一化为 `allow`。 |
| `skill` | 按需加载已发现 skill 的内容。 |
| `save_artifact` | 在会话 artifacts 目录下保存或更新会话产物（报告、任务图、日志等），或保存不可变的机器可读结果。 |
| `read_artifact` | 按数字 `artifact_id`（由邮箱消息、handoff、任务结果、`save_artifact` 输出或已保存的 hosted 工具结果携带）或会话相对路径读取会话产物。 |

`save_artifact` 有两种互斥的参数形态：用 `filename` 加 `content`（必要时配 `mode: create / append / overwrite`）写入或更新会话产物；或者改用 `result_type` 加 `result` 参数对（`result` 必须是 JSON object）把载荷作为不可变、内容寻址的结果存入 `artifacts/results/`。两种形态都会返回 `artifact_id`；结果形态还会返回 ResultRef 的 `id`、`result_type`、`sha256`、`size_bytes` 字段，可以直接作为 `complete` 的 `result_ref` 传入（省略 `rel_path` 时由 `id` 推导）。

## 编排与控制

这些工具控制的是 agent 工作流而不是本地副作用，YOLO 不改变它们能做什么。模式开启期间，它们的 `ask` 与所有 ask 一样不弹确认框、直接放行，但 `deny` 照常拒绝——包括指名 delegate agent 类型或 skill 的 scoped deny（那是目录成员资格，不是路径摩擦）——通配 `deny` 默认与关闭时判定一致。YOLO 不会授予规则之外的新编排能力。`handoff`、`delegate`、`cancel`、`done`、`compact_context` 在 YOLO 下如何判定，见[权限与安全：特殊权限语义](./permissions-and-safety_CN.md#特殊权限语义)。

| 工具 | 用途 |
| --- | --- |
| `done` | 携带最终 Markdown 报告申请 loop 退出。仅在 loop 运行期间挂载，普通会话看不到它。见[使用指南：持续执行模式](./usage_CN.md#loop持续执行模式)。 |
| `handoff` | 把计划/工作移交给另一个角色执行。 |
| `delegate` | 启动子任务并立即返回句柄；worker 的文件与命令能力由角色的权限规则决定，可选的 `result_schema` 声明交付结果必须包含什么。 |
| `cancel` | 取消一个被委派的 worker；前提是 `delegate` 已启用。 |
| `complete` | SubAgent 侧：携带摘要完成当前委派任务；`blocked_reason` 非空时以失败收口。 |
| `escalate` | SubAgent 侧：用 `kind: needs_repair` 向 owner 求助但不结束任务；用 `kind: blocked` 报告走不通，任务以失败收口。 |
| `notify` | 向上级代理或指定子代理发送非阻塞通知。定向消息可唤醒已完成或已失败的子代理，并保留它自己的会话历史；已取消的任务不可恢复。具体参数见下方。 |
| `workflow` | 启动、查看、取消或保存声明式工作流运行；仅在开启工作流后可用，见[声明式工作流](./configuration_CN.md#声明式工作流)。 |
| `compact_context` | 请求 Chord 保存 checkpoint 并压缩会话历史，见[上下文压缩](./context-management_CN.md#上下文压缩compaction)。 |

### 委派与并发

`delegate` 启动一个委派的 SubAgent 工作流，并立即返回启动句柄（`task_id` / `agent_id`），不等它完成。调用参数为 `description`、`agent_type`，以及可选的 `plan_task_ref`、`semantic_task_key` 和 `result_schema`；不存在声明任务可触及哪些文件的独立参数。

worker 能否修改文件、能否运行命令，只由它所属角色的权限规则决定：角色 deny 了 `write`、`edit`、`delete`、`apply_patch`，就不会注册这些改文件工具；`shell` 等命令工具同样按角色权限执行。任务不应写入文件时，选择只读角色即可。禁用 `delegate` 也会一并禁用该角色的 `cancel` 和嵌套委派。

Chord 自己执行的工具，同一文件的并发写入会按调用串行执行，因此两个 Chord 内部 worker 不会交错写同一个文件。外部 coding-agent 后端在自己的进程内执行工具，其写入不受这条串行化保护。串行化保护的是文件完整性，而不是重叠修改之间的一致性；并行工作需要更大隔离时，改用独立检出或 Git worktree。

任务身份由 `semantic_task_key` 承担。显式复用某个仍活跃任务的 key 会以 `already_exists` 拒绝，应改用 `notify` 继续那个任务。仅复用同一个 `plan_task_ref` 而没有相同显式 key 时只是提示：新任务照常启动，句柄带 `duplicate_detected` 和另一个任务的 ID，是否保留两者由你判断。两边均有显式 key 且值不同时，视为不同交付，即使 `plan_task_ref` 相同也不提示；任务描述不参与重复判定。

可委派给哪些角色同样由权限决定：`delegate` 的规则匹配 `agent_type` 参数，因此一个角色可以被限制为只能委派给部分 SubAgent 定义，Delegate 工具也只列出这些可选目标。详见[权限与安全：特殊权限语义](./permissions-and-safety_CN.md#特殊权限语义)。

### 交付结果契约

`delegate` 可以带一个可选的 `result_schema`，声明 worker 交付的结果必须包含什么。可用的关键字只有 `type`、`required`、`properties`、`items`、`enum` 和 `description`，`type` 只能取 `object`、`array`、`string`、`integer`、`number`、`boolean`，顶层必须是 `type: "object"`。超出这个子集的 schema 会在委派时被拒绝，不会被静默忽略；未声明的字段一律放行，所以契约校验的是「你要的东西在不在、对不对」，而不是枚举 worker 能返回的全部内容。

`complete` 用 `result` 内联交付结果，或用 `result_ref` 引用 artifact（通常是 `save_artifact` 返回的 ResultRef）。Chord 在接受完成前会校验调用参数和实际载荷契约。参数错误与契约违例都会退回给 worker 并发出修正请求；每个任务 attempt 最多有三次修正请求，两类拒绝共享这份额度，交替出现也不会延长预算。拒绝会指出问题（契约违例最多列出 20 条），额度耗尽后任务以失败收口，机读诊断写进任务结算，被拒的 `complete` 不会降级为任务结果。存储完整性错误不消耗预算并立即失败：`result_ref` 的摘要对不上，或通过校验后内容读不回来，重试也修不好存储侧的问题。ref 缺失、`size_bytes` 写错属于 worker 能改正的输入，会占用同一份修正额度。不带 `result_schema` 时，修正额度同样覆盖无效的 `complete` 调用。

worker 无法交付成功结果时，可通过非空的 `blocked_reason` 报告阻塞，让 Chord 将任务以失败收口；此路径不要求结果满足 `result_schema`。角色不能使用 `escalate` 时，可改用这条路径。

运行在外部后端上的 Agent 没有 `complete` 工具，契约改走另一条路径，规则相同：它在初始化阶段随角色指令送给外部进程，最终答复必须是满足 schema 的单个 JSON 对象。答复不是 JSON 对象或不满足 schema 时，任务带着违规项失败；外部进程侧没有进程内改正轮次，需要重试时重新委派即可。

### 完成汇报

worker 在 `complete.summary` 中汇报实际运行的检查和结果，用 `remaining_limitations` 列出未运行的检查，需要完整日志时使用 `artifacts`。owner 按任务要求复核这些汇报。Chord 不会仅因未运行检查而拒绝完成，也不会根据命令退出码赋予验证状态。

上级代理收到的报告用 `reported_files_changed` 列出子代理通过 `complete.files_changed` 自报的文件，用 `actual_files_changed` 列出 Chord 通过工具观测到的路径。复核归属时以观测路径为准；它们记录任务期间的写入和删除，不能证明最终差异或代码正确。观测列表为空不能证明没有修改，自报路径缺少观测也不能单独认定为虚报。无法完整归属写入时，报告会包含 `file_attribution_incomplete`。

两份记录能用文本比较时，报告还会追加 `reported_only_in_records` 和 `observed_only_in_records` 两行，分别列出只出现在一份记录中的路径（每行最多给 3 个例子），最后跟一行 `file_list_note`。比较只看保留的路径写法，不会去当前文件系统解析；绝对路径和相对路径混用等无法安全比较的情况，不显示这几行。差集不能证明漏改，也不能证明自报是虚报；`file_attribution_incomplete` 本身就可能造成差异。

压缩检查点至多携带 128 条观测路径，超限时保留归属不完整标记。会话恢复会合并保留的路径和后续观测，不会找回检查点省略的路径。外部代码代理进程内的写入无法由 Chord 归属到具体文件。

### 升级

`escalate` 是 SubAgent 向 owner 求助的方式，必须用 `kind` 声明是哪一种：

- `needs_repair`：任务卡在只有 owner 才能决定或提供的事情上。请求作为 mailbox 消息投递，worker 停在 `WaitingOwner` 等你答复，任务继续存活。
- `blocked`：worker 判断这次尝试走不通。任务以失败收口并带上它给出的原因（owner 视图的 **AGENT BLOCKED** 卡片、`risk_alert` mailbox、`on_agent_error` hook 的 `error_kind: blocked`），而不是继续等待。

同一个任务最多留下两次未获答复的 `needs_repair` 升级；第三次会被拒绝并退回给 worker（escalate 卡片显示 error），同时提示它自己推进能做的部分，或用 `complete` 收口。这条上限是唯一的收敛手段：每次升级都会重新进入 `WaitingOwner` 并重置生命周期计时器，卡死超时永远抓不到这个循环。owner 答复了那次升级后额度清零，其他投递不清零。

被你的回复唤醒的 worker，如果第一次响应只是再次升级、没有调用其他工具，会直接回到 `WaitingOwner`，不新开请求；你会收到一条无需回复的通知。所有 agent 都空闲、而主代理名下的 worker 仍有未答请求时，主代理会针对每组待答请求收到一次 **COORDINATION** 提醒，列出每个 `task_id`、`correlation_id` 和已等待时长。

### 通知与请求回复

- **向上级汇报**：省略 `target_task_id`，使用 `message_type: progress`（默认）或 `notice`。此形式可带 `subtype`、`correlation_id`，以及不超过 32 KiB 的 JSON 对象 `payload`。主代理没有上级，不能使用此形式。
- **普通定向消息**：提供 `target_task_id`、`message`，可选填 `kind`；省略 `message_type`、`subtype`、`correlation_id` 和 `payload`。纠正或追加工作使用此形式。
- **回复待处理请求**：除 `target_task_id`、`message_type: response` 和 `message` 外，**必须**提供该请求的 `correlation_id`；可选填 `kind`。此形式不接受 `subtype` 与 `payload`。只能向上级汇报的角色不能发送定向回复。
- **让等待中的 worker 继续停放**：worker 应继续等待、且消息不含新指令时，在普通定向消息或回复中加上 `wake: false`。停在 `WaitingOwner` 的 worker 会把消息记入自己的历史，在下次被唤醒时先读到它，而不是现在就恢复运行；回复仍会答复对应请求。运行中的 worker 照常接收消息；处于其他状态的已停放任务会拒绝 `wake: false`。

### 长文本控制工具

`done`、`complete` 和 `escalate` 可能携带较长的 Markdown 报告、总结或升级原因。参数仍在流式接收时，TUI 会临时显示 `N chars received`；接收完成后，正文按 Markdown 直接渲染在卡片里。`complete` 还会保留结构化完成信息：修改文件、遗留限制、已知风险、后续建议和 artifact 引用。

这类卡片恒展开，标题行只有工具名：报告本身就是卡片的全部内容。`compact_context`、`delegate`、`question`、`notify`、`write`、`edit`、`apply_patch`、`delete`、`todo_write`、`handoff` 同样如此：没有折叠标记，也不响应折叠键。只有 `read`、`grep`、`glob`、`shell`、`cancel` 以及通用工具调用可以折叠，标题带 `▸` / `▾`。折叠键用法与收起后的样子见[使用指南：TUI 基本交互](./usage_CN.md#tui-基本交互)。

`delegate` 只有一个工具结果，即异步启动句柄。后续 `complete` 调用和 mailbox 更新是独立的 runtime 事件，按稳定的 `task_id` 更新已有委派任务/卡片，不会生成额外的 `delegate` 工具结果。每次 `complete` 报告都会在 owner 视图创建一张 **AGENT COMPLETE** 通知卡；worker 终止失败显示为 **AGENT BLOCKED**，并唤醒直接 owner。

### 委派任务边界

agent 间消息遵守请求边界：目标 busy 时，消息只入队并随其下一次 LLM 请求一并处理，不打断当前请求；空闲但可恢复的目标会被唤醒接收。发给空闲主代理的 progress / notice 不是纯信息：每一条未投递的更新都会保留，并按产出顺序投递；下一次回合之间的处理会把这些待投递更新合并成一批，为投递这批单独唤醒主代理多跑一回合（多一次 LLM 请求），之后它才可能重新静默。mailbox 与协调状态具备持久性：父子请求/响应记录与排队载荷都能跨 compaction 与重启存活，投递跨任务水合保持幂等。

委派状态以 runtime 为准，而不是以模型输出为准。worker 未能调用协调工具（`complete`、`escalate` 或 `notify`）时，会获得一次有界的后续请求；若仍然无法完成，或 provider/模型重试耗尽，Chord 会将其标记为 failed、记录 `risk_alert` 并唤醒 owner。Rehydrate 后的 runtime 可能获得新的 `agent_id`；后续协调应使用稳定的委派 `task_id`。

## MCP 工具

| 工具 | 用途 |
| --- | --- |
| `tool_search` | 通过自然语言 `query` 或精确的 `tool_names` 查找并加载 MCP 工具定义，每次最多返回五个定义，不执行工具。至少有一个按需加载的 MCP 工具可用，且当前代理有权看到它时，才会显示。 |

在 MCP server 配置中设置 `deferred: true` 后，模型通过 `tool_search` 加载所需定义，无需在每次请求中携带全部工具定义。搜索不会启用已禁用的服务器，也不改变工具权限，详见[配置：按需加载 MCP 工具定义](./configuration_CN.md#按需加载-mcp-工具定义)。

已配置 MCP server 暴露的工具会以 `mcp_<server>_<tool>` 形式注册（例如 `mcp_search_web_search_exa`），权限规则按这个完整名称匹配。用 MCP server 配置里的 `allowed_tools` 可以限制注册哪些远程工具，见[配置：MCP](./configuration_CN.md#mcp)。模型在同一个响应里发起的调用，只要资源没有冲突就可以并发执行，包括指向同一 server 的多次 MCP 调用。每个调用都会单独返回结果，模型可以据此判断失败后是否适合重试。

发现工具时会读取全部分页，完整成功后才更新目录。每次发现最多读取 1000 页、10000 个工具和累计 32 MiB 的结果 JSON。重复游标、重复远程工具名、无效页面或超出限制都会导致发现失败；已有完整目录时会继续使用它。工具缺失时，检查服务器的列表响应和 Chord 日志。

工具结果支持文本和嵌入文本资源；图片及嵌入图片资源沿用上文的图片归一化规则。结构化 JSON 结果会转成正文；如果已有文本块包含相同的 JSON，就不再重复追加。资源链接只显示名称和 URI，不自动读取。音频、其他二进制资源和不支持的内容类型会显示省略提示；图片无法读取时也会提示，并保留有效文本。服务器标记为错误的结果仍按工具失败处理。

服务器声明 `outputSchema` 时，Chord 会校验成功结果中的 `structuredContent`。结果不符合声明、缺少结构化内容，或 schema 无效、不受支持时，会附上警告，并保留结果文本和可用图片。警告不会触发自动重试；重复执行操作前，应先核对上次调用是否已产生效果。schema 默认使用 JSON Schema draft 2020-12，也支持通过 `$schema` 声明受支持的版本；引用必须在同一份 schema 文档内解析，不会读取文件或发起网络请求。校验只能检查数据结构，不能证明内容真实。

MCP 调用失败分三种情况。能排除已发送时（参数错误、连接或授权不可用、发送前被拒绝），调用按具体错误失败，不附加不确定性提示。收到有效的 JSON-RPC 错误或 `isError` 回执时，属于服务端已报告失败，但不代表操作已经回滚。请求可能已发出、却没拿到匹配且可信的回执时（发送后断连或超时、没有调用回执的错误响应、结果被截断或对不上、stdio EOF），结果标为**结果未知**。工具卡仍按失败收口，模型收到的结果会提示重试前先核对外部状态；Chord 不会自动重发这次调用。

取消或替换 turn 时，每个已声明调用只收口一次。已经产生可用结果的调用保留结果；已经通过执行准入却没有结果的调用按结果未知收口，不会写成「未开始」。恢复会话时，有 started 记录但没有保存结果，也沿用同一规则。

## 相关

- [权限与安全](./permissions-and-safety_CN.md)
- [使用指南](./usage_CN.md)
- [扩展与定制](./customization_CN.md)
