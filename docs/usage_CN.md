# 使用指南

<!-- description: 日常使用：输入模式、快捷键、会话、slash 命令、worktree、图片和 headless 模式。 -->

让日常 TUI 操作不停下来：发消息、看工具卡、恢复会话，推动长任务。Chord 有两种运行方式：本地 TUI 和 `chord headless` 控制面，本页主要讲 TUI。

需要生成图片或按参考图编辑时，请单独配置图片目标，详见[图片生成与编辑](image-generation_CN.md)。

## 如何使用本页

无需从头到尾阅读本页：

- **第一个任务**：先看 [TUI 基本交互](#tui-基本交互)了解发送、工具卡和确认；第一次改文件前，先在[权限与安全](./permissions-and-safety_CN.md)定好规则。
- **长任务**：用 [`/loop`](#loop持续执行模式)让实现、测试和修复连续推进，不用反复催促。
- **并行工作**：用 [Worktree](#worktree)让每个任务在自己的 checkout 里干活，会话仍按仓库共享；恢复、分叉与导入见[会话](#会话)。

## 运行模式

Chord 有两条主要使用路径：

- **本地终端界面**：默认模式，在终端里输入任务、查看执行结果和处理确认
- **Headless 模式**：用 `chord headless` 从脚本、网关或聊天机器人控制 Chord

大多数个人开发场景推荐直接用本地 TUI。

## TUI 基本交互

启动后输入框默认聚焦，直接输入消息按 `Enter` 发送。

工具卡片会用终端安全的方式展示预览。会话工作目录内的文件显示相对路径，外部文件显示绝对路径。工具路径参数支持 `~/...` 前缀，会展开到用户主目录。可折叠的卡片默认收起，只保留行范围、匹配数量、命令意图和终态等关键信息；完整输出、诊断、截断详情和 artifact 引用展开后才显示。终态标记旁的 `▸` / `▾` 表示这张卡可以折叠，聚焦后按 `Space`、`Enter` 或 `o` 切换。

`write`、`edit`、`apply_patch`、`todo_write`、`delete` 这些卡片恒展开，正文（文件内容、diff、todo 列表或错误详情）直接可见，标题不带折叠标记。`read`、`grep`、`glob`、成功的 `shell` 输出和通用工具调用可以折叠。无论卡片当前是否展开，`yy` 都会复制底层完整内容。

进度提醒默认关闭。需要时在 `config.yaml` 里设 `progress_reminder: true`（见[进度提醒](./configuration_CN.md#进度提醒)），开启后主代理长时间连续调用工具却没有正文汇报时，Chord 会提醒它简述发现和下一步行动。`PROGRESS REMINDER`（进度提醒）卡片默认折叠，展开可查看提醒内容；代理的进展汇报照常显示为正文。等待你确认或回答问题的时间不计入提醒间隔。

Chord 在后台运行时，当前聚焦的 Agent 从 busy 变为 idle 后，终端标题栏会显示一次性的 `✅` 完成标记。重新聚焦终端会清除该标记；普通的标签页/窗口焦点切换不会重复添加，除非之后又有新的后台工作完成。

状态栏用紧凑的活动图标表示阶段，不重复显示状态文字：`✶` 表示准备中，`⠋` 动画表示连接中，`◷` 表示等待响应头，`◌` 表示等待首个 token，`↓` 表示正在接收，`↻` 表示重试，`⇄` 表示切换 API key，`⏸` 表示冷却等待，`⚙` 表示执行工具，`■` / `▪` 表示上下文压缩。连接动画每 500ms 换帧，上下文压缩图标每秒切换，其余活动图标保持静态并使用固定主题色。耗时、已接收字节数、事件数（`events`）和重试/冷却倒计时每秒更新。空间不足时先省略事件数，再省略耗时。状态切换、完成结果和用户操作立即显示。fallback 和 provider 错误详情仍在错误面板中查看。提问框保留切换选项时的回答草稿；长问题用 `PgUp` / `PgDown` 或滚轮阅读。模型池选择器支持 `/` 筛选。详见[快捷键速查](keybindings_CN.md)。

侧边栏的 MODEL 区域和状态栏显示当前请求目标，包括备用模型尝试和重试等待的目标。请求结束后，它们显示下一模型；等待下一请求才生效的模型池切换也会提前显示。模型变体、密钥数量、限流额度和实际服务等级跟随这个目标。上下文用量及其警告颜色按已生效的模型预算计算；切换尚未生效时，预算可能仍属于上一模型。

常用操作：

- `Esc`：切换到 Normal 模式；main 视图运行中再按 `Esc` 可取消当前 turn
- `Ctrl+X`：停止当前操作，保留输入草稿与会话；同时退出循环模式
- `i`：回到 Insert 模式
- `j` / `k`：在消息卡片之间移动
- `gg` / `G`：跳到开头 / 结尾
- `/`：搜索消息
- `Ctrl+T`：打开消息目录
- `Ctrl+P`：切换主角色模型池
- `Ctrl+O`：打开 MCP server 选择器
- `Ctrl+E`：打开错误面板，查看目前已记录的错误
- `Ctrl+G`：导出包含运行日志和 Go 堆采样的诊断包，详见[诊断导出](./troubleshooting_CN.md#导出内存与运行日志诊断)
- `q`：双击退出
- `Ctrl+C`：任意 TUI 模式下 2 秒内连按两次退出

### 回答问题

问题到来时自动打开回答窗口。有其他弹窗时，问题与权限确认和完成审批进入同一个队列。阻塞执行的决策优先，其次是完成审批，最后是非阻塞问题；同一优先级按到达顺序展示。正在阅读或编辑的弹窗不会被新请求替换。非阻塞问题的回答窗口打开时，agent 仍可继续独立工作。agent 接收入队后，提交操作会立即关闭弹窗；答案在持久化成功后进入下一次模型请求。持久化失败时会显示错误，不会把答案当成已保存。

异步回答、答案修订和系统决策会在会话中显示为决策卡。决策卡始终完整显示，不提供折叠操作；问题正文、所选答案和选项说明分行展示。多选答案逐项展示，自定义答案保留换行；系统自动采用默认方案会明确标注来源。Question 工具卡会显示“Questions sent; awaiting answers.”（问题已发送，等待回答）等可读回执；这只表示问题已发送，不代表你已回答或授权执行。

方向键或 `j` / `k` 移动选项；单选可用数字直接提交，多选用数字或空格勾选，再按 `Enter` 提交。`Tab` 切换自定义答案与选项；`Shift+Enter` 或 `Ctrl+J` 换行，`PgUp` / `PgDn` 或滚轮浏览长问题；题目滚到头后改为滚动背后的会话记录，滚轮则按指针位置决定滚哪边。问题窗口不会收起或延后：提交或按 `Esc` 取消该题后才会关闭；有选项的题目在自定义答案编辑器中按 `Esc` 先返回选项列表并保留草稿。权限确认仍使用各自的操作：`Esc` 拒绝执行，完成审批中的 `Esc` 打开拒绝理由输入框。

最多保留 32 个待答问题；所有待答题目的内容经 JSON 编码后，合计不超过 1 MiB。达到任一上限时，先处理已有问题再添加新题。已关闭的决策和历史修订仍会保留。

`user_required` 问题在回答窗口可用后连续五分钟没有用户活动时，以 `no_response` 和原因 `inactivity_timeout` 关闭。在窗口中导航或输入会重置该计时；提交答案会正常关闭问题。超时会作为“未收到必要决策”报告给模型，不表示用户同意或授权。如果模型仍需要该决策，可以重新提问；旧问题会以超时状态保留在历史中。允许采用默认方案的问题，只有模型指定有效默认选项且 `question_auto_select_timeout` 为正时才启用自动采用；默认配置为 `0`，配置 `60` 表示一分钟。计时在回答窗口及默认提示可见后开始，自动弹出窗口不会取消计时。开始编辑或导航题目时，会申请永久取消默认采用计时；成功回执后可以慢慢输入。自动采用会标注为系统决策，不代表你已回答、同意或授权执行。

`user_required` 问题超时时，如果自定义答案框里还没有文本，TUI 会直接关闭回答窗口。已有文本时窗口会保留并标记为已超时，界面和按键保持不变：可以继续编辑文本，按 `Esc` 或 `Tab` 回到选项，也可以直接选择选项。此时提交的答案都会作为迟到答案（问题修订）发送。在选项列表中按 `Esc` 只关闭窗口，不发送任何内容。模型会通过 Question Result 收到迟到答案，即使它已经结束任务也会继续处理；原有 `no_response` 终态仍保留在历史中。

`question_timeout` 只控制可不回答的 optional 问题；必要确认与默认方案题不受它影响，必要确认始终使用固定的五分钟无活动计时。Core 持续运行时，客户端断连不会暂停已开始的计时；明确暂停任务或停止 Core 会暂停，恢复后重新提供入口再继续。无法检测开始输入的 IM 答题渠道在开放回答入口后仍使用固定的五分钟计时，因此必要确认若未及时回答或取消，会以 `no_response` 关闭。

待答问题只能被回答或取消，不存在“拒绝回答”这种既不回答又保留原要求的状态。可在选项列表按 `Esc` 取消该题（无选项的纯文本题在文本编辑器中按 `Esc` 同样取消），或发送 `/question withdraw <id>`；换题决策用 `/question replace <old-id> <new-id>`。`/question cancel-task` 明确取消当前任务及其问题，`/new-task <text>` 开始独立任务，使旧问题不限制新任务完成。已回答的“不要执行”是有效决策，仍不授权执行操作。

### 错误面板

在 Normal 模式下按 `Ctrl+E` 可打开错误面板，查看目前记录的错误，包括：

- **中间重试错误**：触发 key 轮换、模型 fallback 或流式重试的 API 错误，例如 429 限流、503 服务不可用、上下文超限或超时。这类错误会静默记录到错误面板，不会打断对话区。换成另一个 fallback 模型是例外：fallback 一开始就会弹出提示，写明失败原因和目标模型；等待下一次尝试时，状态栏保持紧凑，只显示重试图标以及耗时或倒计时。
- **最终错误**：所有重试都失败后显示在对话区的红色错误块。

每条记录会展示：

- 时间（`HH:MM:SS`）
- Provider 和 model，例如 `Anthropic/claude-opus-5`
- 打码后的 API key 标识，例如 `key=sk-a...xyz9`，显示少量前缀和后缀便于安全识别
- HTTP 状态码（如果有）
- API 返回的错误 code / type（如果有）
- 按面板宽度换行后的错误消息

示例：

```text
14:25:38  Anthropic/claude-opus-5  key=sk-a...xyz9  HTTP 503  code=model_not_found
  No available channel for model sample/model under group default
```

导航：

- `j` / `k`：上下滚动一行
- `Ctrl+F` / `Ctrl+B`：向下 / 向上翻页
- `g` / `G`：跳到顶部 / 底部
- `y`：复制全部错误到剪贴板，带完整日期，正文不按面板宽度折行（`Cmd+C` / `Super+C` 同效）
- `Esc`：关闭面板

错误面板最多保留最近 80 条错误，按新到旧显示；这些记录保存在进程内存中，Chord 启动时从空开始，新建或恢复会话时清空，fork 出的会话保留继承的记录。排查模型为什么 fallback、哪些 key 频繁限流或某个 provider 是否持续返回 5xx 时，优先看这里。

## 信息面板

右侧面板保持固定顺序：Agent、后台任务和 Todo 会随着工作进展出现或消失，因此排在模型、用量、集成与仓库信息之后，不会推动上方内容。当前查看的 Agent 用 `▸` 标记，旁边保留状态图标，便于辨认它正在运行、等待反馈还是已经失败。

可折叠分区默认收起，其中有值得看的内容时自行展开：`LSP`、`MCP`、`SKILLS` 分别等到有语言服务器进程运行、有 MCP 服务器连接成功、有技能正文进入上下文才展开；`TODOS`、`CHANGED FILES`、`AGENTS`、`JOBS` 出现第一条内容即展开。`GIT` 保持收起，标题已带分支与各项计数摘要（见 [`GIT` 区](#git-区)）。点击分区标题可随时折叠或展开；手动选择会保留，直到再次点回该分区自动应有的状态，之后重新随内容自动收起或展开。LSP 和 MCP 分区收起时，标题仍显示失败数量（包括 MCP 登录失败）；展开可定位服务器，MCP 的详细状态可在 `/mcp` 中查看。

点击某些行会直接打开对应的视图：`MODEL` 区的 `Pool` 行打开模型池选择器（`/models`）；`MCP`、`SKILLS` 标题上折叠标记以外的部分分别打开 MCP 列表（`/mcp`）和技能选择器（`/skill`）；`USAGE` 区的 `TOKENS` 行打开 `/stats`；`SKILLS` 里点某个技能行会打开技能选择器并选中该技能。

输入 `/status` 可在整个对话区查看实时运行信息，窄终端也能使用。用 `j` / `k` 或方向键滚动，`PgUp` / `PgDn` 翻页，`g` / `G` 跳到顶部或底部。`Tab` / `Shift+Tab` 选择分区，`Enter` 或 `Space` 折叠、展开。开启工作流后，按 `r` 选择要重跑的失败或已取消的工作流运行。鼠标滚动和点击与右侧面板相同。按 `Esc` 或 `q` 返回对话。

输入 `/context`，可查看当前任务最近请求的输入构成、请求级剪裁，以及本地缓存前缀变化与服务端报告的缓存用量。详见[查看最近请求的上下文](context-management_CN.md#查看最近请求的上下文)。

### `AGENTS` 区

子 Agent 也可以使用受支持的[外部 coding agent 后端](external-agents_CN.md)，包括 Claude Code 和 Google Antigravity CLI；主 Agent 始终使用 Chord 内部运行时。

每个子任务用状态图标表示当前状态：`○` 运行中、`?` 等待所属协调 agent、`⇣` 等待自己的子任务、`✓` 已交付、`✗` 失败、`⊘` 已取消、`…` 空闲、`◇` 状态未知。标题显示已完成 agent 数与可见行总数，包含主 agent；主 agent 空闲时计为已完成。每一行的图标已经表达各自状态。已交付仅表示本次尝试交回了结果，不代表整体任务已验收通过。

主 Agent 固定在首行。每个父任务下的子任务按状态分组，运行中的排在最前。同组内先创建的排在前面，创建时间未知的排在最后。子任务紧跟在各自的父任务下方。在会话中按 `Shift+Tab` 可按侧栏顺序切换 Agent。

已完成的任务后来只有明确的澄清追问、且追问被取消时，仍显示 `✓` 并计入完成。取消必要返工或直接取消任务仍显示 `⊘`；历史取消记录和调度行为不变。

点击任意任务行可进入该 agent 的会话；任务等待协调（`?`）时，完整协调请求也会以 `AGENT MESSAGE` 卡片显示在所属协调 agent 的会话中。

聚焦普通 SubAgent 任务后，`/models` 只切换该持久任务的模型池，不会等待主请求或其他 SubAgent。该任务的下次请求使用新池及其完整 fallback 链；在途请求仍使用开始时的路由。任务停放期间也可切换，恢复后仍保留选择。工作流固定的模型池不可覆盖；外部后端和已结算任务不可切换。

子任务取消后，会在该 agent 自己的会话中显示默认展开的 `AGENT CANCELLED` 卡片，恢复会话后仍可查看。卡片显示记录的发起方和原因；外部 worker 还会显示被丢弃的排队输入数。Chord 不会把这条运行时事实发送给模型，取消也不会自动重启任务。

### `USAGE` 区

- 当前查看的 Agent 首次收到服务商回报的 token 用量前，`Context` 显示 `0`。即使请求正在重试，`Bytes` 和 `Messages` 也会独立更新。只有已知 token 预算时才显示百分比和进度条。
- 后续响应缺少用量或请求超时时，Chord 可以根据同一模型上次实测的 token 数与字节数之比估算用量。估算值、切换模型后保留的读数和从历史记录恢复的读数都标有 `≈`。
- 主 Agent 视图的 `Bytes` 和 `Messages` 描述发送给模型的上下文。请求级剪裁后，`Bytes` 显示剪裁后字节数，`↓` 标出节省比例：`(剪裁前字节数 - 剪裁后字节数) / 剪裁前字节数`。这个比例按单次请求计算，计入该次请求复用的剪裁摘要所节省的字节。恢复会话时，Chord 会预先计算剪裁后的大小；还不能准备请求时，显示当前持久上下文的估算值。
- 子 Agent 视图的 `Messages` 统计当前上下文里的消息数，`Bytes` 估算其大小。压缩后收到新消息，这两项会继续更新。
- `Bytes` 统计已安装的系统提示词、消息内容、图片负载，以及工具名/描述；不包含 JSON 转义开销、tool-call 参数 JSON、thinking 元数据，也不包含 stream 设置、思考预算等请求参数。
- 这些剪裁不是持久化压缩：较旧的工具结果通常会在请求中替换成更短的占位摘要，而持久化会话历史保持不变。`/compact`、自动压缩、工具输出增长以及系统提示词或工具定义变化会更新回退用的持久估算；新的请求准备会刷新实际发送请求大小，loop 模式运行中也会同步更新。
- `↑` 显示完整 prompt input，即未缓存输入、cache-read 和 cache-write token 的总和。存在缓存桶时，下面会分别显示 `Uncached`、`Cache R` 和 `Cache W`；`Cache R` 的百分比分母是完整输入侧 prompt tokens。输出 token 不参与计算，因为 prompt cache 只作用于输入侧。
- `Think` 行只在 provider 上报 reasoning/thinking tokens 时显示。这些 token 已包含在输出 token 计费中；该行只是可见性拆解，不是额外的 token 计费桶。
- `Calls` 显示当前聚焦 agent（主 agent、运行中的 SubAgent 或挂起的 task）发起的真实 LLM 请求次数。该数字来自持久化的 usage 账本，会话恢复后依然保留，上下文压缩不会清零。
- 侧边栏各行是当前 agent 的累计值或单次读数，而 `/context` 只描述最近一次请求。因此累计 `Cache R` 可能远大于单次请求的输入，其百分比描述的是这个累计量而非上下文窗口。`/context` 会明确标注这一口径，并把窗口占比对齐到本区仪表使用的同一预算。

### `GIT` 区

标题依次展示分支名（worktree 名以 `@` 接在其后）和各项计数：`↑N`、`↓N` 是相对上游领先、落后的提交数，`+N` 是已暂存文件，`~N` 是冲突文件，`!N` 是未暂存改动（含未跟踪文件），`*N` 是 stash 数量。每个文件只计入 `+`、`~`、`!` 中的一个，三者互不重叠，相加即为涉及的文件总数。计数为 0 时不显示，工作区干净时整个摘要也不显示。

展开分区后，同样的信息按行展示：`Conflicts`、`Changes`、`Staged`、`Stash`，以及把领先/落后放在同一行的 `Sync`。`Branch` 显示当前分支；`Worktree` 和 `Worktree Path` 只在会话运行于受管理的 worktree 中时出现。

面板宽度不足以同时容纳分支名和全部计数时，优先保留计数，分支名从尾部截断（例如 `feature/very-...`）。若仍然不够，则按紧急程度依次舍弃计数——先 stash，再领先/落后，再已暂存，再冲突，最后才是未暂存——因此未暂存计数和冲突计数最不容易消失。

### `TIME` 区

`TIME` 显示当前聚焦 agent 的墙钟累计时长：`Model`（LLM 流式输出）、`Tools`（工具执行）、`Cooldown`（key/模型冷却）、`User wait`（等待你确认或回答）。这些是各类操作时长的累计，不是把整段经过时间切成互斥区间；并行操作会分别计入对应的桶，所以总和可能超过实际墙钟经过时间。百分比以当前显示的各桶总和为分母。

- 不足 1 秒的桶不显示，也不参与百分比计算；所有桶都不足 1 秒时整个区块隐藏。
- `Model` 包含压缩草稿的流式时间。等待确认对话框或 Question 提问时，工具卡只显示实际执行时间；确认与回答等待只计入 `User wait`，不会重复计入 `Tools`。
- 该区块跟随当前聚焦的 agent（主 agent、运行中的 SubAgent 或挂起的 task），会话恢复或 resume 后从 usage ledger 重建。

## 后台任务

有些活会活过发起它的那一轮：耗时较长的 shell 命令，子 agent 拉起的那些也算。只要它还在 running 或 stopping，Chord 就把它当作一个 job 跟踪，一轮结束并不会把它带走。

### JOBS 区

只要有 job 在 running 或 stopping，右侧信息面板就会多出一个 `JOBS` 区。每个 job 占一行，缩进 2 列，依次是标签（有描述用描述，没有就用命令）、耗时，行尾一个 `x`。子 agent 拉起的 job 和你的列在一起。

一个都没有时，这一节整块不出现。

### 窄终端

终端窄到放不下信息面板时，改由状态栏给一个纯文字计数 pill，例如 `2 agents · 1 job`。有空间就两个数都显示；地方不够先省掉 agent 那半，再不够就整个隐藏。点这个 pill 可以打开 JOBS 列表 overlay：信息面板可见时，同一份列表本来就在屏幕上。列表为空时 Chord 会给一条提示，不会弹个空 overlay 出来。

pill 和 `x` 都只认鼠标，没有鼠标上报的终端点不到。任何宽度下都可以用 `ctrl+j`（Normal 模式）打开同一份列表；进到列表后 `j` / `k`（或滚轮）移动选中行，`Enter` 打开该行的确认框。

### 停止 job

点行尾的 `x` 会弹出确认对话框，里面列出 job id、标签、命令、Owner、Status、耗时、最后一次输出的时间，以及最近若干行输出；输出被丢弃过的话，还会写明丢了多少字节、完整日志在哪。

`Enter` 停止 job，`esc` 取消。`y` 把完整命令复制到剪贴板，对话框保持打开；其他键（包括 `n`）不起作用。确认之后这一行变成 stopping，`x` 也随之消失。

自己动手停的 job 不发 toast。job 结束后 owner 照样会收到完成结果，并写明是你停的；已经活过发起它那一轮的 job 会以 JOB RESULT 卡送达。

`Esc` 和 `Ctrl+X` 不会停掉后台 job，包括还挂在当前轮里跑的那些：超过前台预算的长命令已经变成 job 了。`Ctrl+C` 在 2 秒内连按两次会退出 Chord，但不会单独停止某个 job。停单个 job 只有一条路：在确认框里确认（点行尾 `x`，或 `ctrl+j` 后用 `j` / `k` 选中再 `Enter`）。job 也不会活过 Chord 进程，退出或切换会话都会终止所有 job。

取消一轮也不会让这一轮留下的 job 闭嘴。它们稍后完成时，结果照样送达并开出一个新的轮次——Chord 有意为每一次投递唤醒主 agent，而不是丢掉没人要的结果——所以取消之后，每个完成的 job 都会带出一个简短的结果轮次。想让会话保持安静，就把这些 job 停掉，或直接退出 Chord。

### 终端标题

只有后台 job 在跑时，终端标题的 spinner 照样转。支持 OSC 7501 的终端还可以显示 Chord 的整体状态：空闲、工作中、等待授权或答复、完成、出错。切换查看其他 Agent 不会改变报告范围。状态消息只用固定短句，不含对话原文或工具参数。桌面通知独立生效。

## Shell job 通知

Chord 自有 Shell job 的子进程可以使用 `chord notify` 向其 owner 报告状态事件：

```bash
"${CHORD_BIN:-chord}" notify --event-id "build-checkpoint-1" --kind notice --summary "Build reached the test stage" --path "artifacts/build-report.txt" || true
```

Chord 会向每个 Shell job 注入 `CHORD_NOTIFY_ENDPOINT`、`CHORD_NOTIFY_TOKEN` 和当前可执行文件的绝对路径 `CHORD_BIN`。只有使用该环境中的 endpoint 和 token，命令才会获得授权。重试同一事件时，`--event-id` 必须保持不变。event ID 最长 128 字节；摘要和可选路径各最长 4 KiB。

事件仅用于报告状态。路径只作为不可信文本传递，不会授予文件读取权限；Agent 需要读取文件时，仍须使用普通读取工具并经过原有权限检查。邮箱接受事件后命令以退出码 `0` 成功，且不输出事件正文；明确拒绝的事件以 `1` 退出，不会写入。超时或连接中断以 `75` 退出，事件可能已经送达，可用同一 `event_id` 安全重试。Chord 不会自动重试；通知失败不应中断脚本时，可在命令后加 `|| true`。

owner 是启动该 job 的 Agent。owner 忙时，会在下一个请求边界读到事件；owner 空闲时会被唤醒。正在等待自己的后台 job、等待它委派的任务或等待其 owner 回复的 SubAgent 会继续等待，恢复运行后再读到事件。会话中以 JOB NOTICE、JOB NEEDS ATTENTION 或 JOB BLOCKED 卡片显示，后两种还会弹出提示。headless 集成可订阅 [`script_notification`](./headless_CN.md)。job 结束或切换 session 后，凭证失效。

只有 Chord 的 Shell 工具启动的进程会获得这些凭证。在 Chord 之外、由其他工具或宿主运行的命令无法发送通知。

## 输入框选区编辑

在主输入框中用鼠标拖选文字，按 `Backspace` 或 `Delete` 删除整段选区；输入文字、插入换行或粘贴文本会替换选区。`Enter` 仍用于发送，换行使用 `Shift+Enter` 或 `Ctrl+J`。左右方向键分别把光标收起到选区开头或结尾，`Esc` 清除选区并退出输入模式。

- `Shift+Left` / `Shift+Right` 扩展选区；按住 `Alt` 或 `Ctrl` 可逐词扩展。`Shift+Up` / `Shift+Down` 逐显示行扩展；普通上下方向键继续用于历史导航。
- 图片和大段粘贴占位符按完整对象选择。选区碰到占位符的一部分，就会选中并编辑整个对象；删除图片占位符也会删除对应附件。
- `Ctrl+Z` 一次撤销整次删除或替换，恢复文字、光标、占位符和附件。
- `Cmd+V` 读取文本期间，若文字、光标或选区变化，Chord 会保留当前草稿并提示重新粘贴。空剪贴板或读取失败不会修改草稿。

窗口缩放和输入框滚动不会改变已选中的源文本范围。切换 Agent、回填历史或发送后会清除选区。这些操作需要终端把鼠标事件发送给 Chord；终端原生选区只用于复制。

## 文件引用（`@path`）

在输入框里于行首或空格后输入 `@`，会打开文件补全。

- 裸 `@` 使用缓存的工作区文本文件索引。该索引包含已追踪文件，以及未追踪但未被忽略的文件；同时会跳过 Git ignore 路径、隐藏目录、二进制扩展名和常见噪声目录。
- 你开始输入根目录文件名前缀（例如 `@A`）时，Chord 还会额外直接检查 session working directory。因此像 `AGENTS.md` 这类即使被 `.gitignore` 或本地 Git exclude 排除出缓存索引的根目录文件，仍然可以补全。
- 如果当前 query 已经明显是路径形式，例如 `@docs/`、`@./`、`@~/` 或 `@.config/`，Chord 会切换为直接读取该目录的文件系统补全，而不是继续停留在缓存索引上。也因此，你显式朝某个被忽略路径输入时，路径模式补全仍可能显示这些 ignored 路径。
- 隐藏项默认仍不会显示。若需要查看，请让 query 本身显式包含隐藏路径语义，例如 `@.`、`@.env`、`@./.` 或 `@.config/`。
- 可以追加 1-based 行号后缀，只注入文本文件的一部分：`@path:42` 注入第 42 行，`@path:10-20` 注入第 10 到 20 行。接受补全时只替换路径部分，因此你已经输入的行号后缀会保留；如果真实文件名本身包含数字冒号后缀（例如 `note:12`），则优先按文件名处理，而不是解析成行号范围。
- 注入的文件块会标出 `covered_lines` 和 `total_lines`；正文被字节预算截断时还会带上 `truncated`，末行不完整时再加 `partial_last_line`，并在正文末尾明确提示内容不完整。要继续读取时按标注的行范围续读，不要把部分正文当成整份文件。
- 补全只是输入辅助。真正发送消息时，Chord 会重新解析最终文本中的 `@path`；如果你在发送前删掉了这个引用，就不会附加该文件。

## 选择输入何时生效（输入队列）

对 MainAgent，**Enter** 将输入交给下一次模型请求。已经开始的工具仍会执行，新输入不会立即中断它们。**Alt+Enter** 将输入保存为独立的后续任务，等当前任务正常结束后执行。例如，用 Enter 发送“最终报告补充测试结果”，用 Alt+Enter 发送“这个任务结束后检查文档”。

后续任务在同一会话中逐项执行，共享对话历史。每一项都会等待最近开始的工作（包括排在前面的后续任务）正常收口：普通模式下给出完整最终回复，或循环模式中的 Done 获准；Agent 转入空闲后，下一项立即启动。工作是否符合要求，请结合输出和测试结果检查。

前序任务失败、被取消或结果未知时，后续任务会在队列中等待并标注原因。发送新消息并让这项工作成功收口后，等待中的后续任务继续推进。

输入 **`/queue`** 打开队列面板，用方向键选择条目：

- `Enter`：编辑输入内容
- `d`：删除该项
- `w`：撤回到输入框草稿
- `n`：改为下一次请求发送
- `a`：改为当前任务完成后执行
- `c`：清空未开始的后续项
- `x`：取消编辑并释放锁定

也可以使用命令行快捷形式：`/queue clear`、`/queue cancel-edit`、`/queue next N`、`/queue after N` 和 `/queue withdraw N`。

编辑时，原输入仍保留在队列中并暂停消费，直到保存或取消编辑。按 Enter 保存为下一次请求，按 Alt+Enter 保存为完成后执行；原本就是后续任务的条目继续等待同一项工作。版本冲突时会保留草稿，请刷新队列后再保存。已经开始的输入不能编辑或删除。

队列和附件随会话保存。恢复会话后，输入保持等待，直到你继续或发送新消息。普通排队输入随这次请求发出，后续任务则等续跑工作成功收口后执行。队列最多保存 128 项输入、4 MiB 文本。

完成后执行仅支持 MainAgent，可包含正文、附件和展开后的自定义正文命令。本地斜杠命令、`/skill` 和 `!` Shell 命令不支持此排队策略，输入框会保留草稿。空 Alt+Enter 无操作；换行仍使用 Shift+Enter 或 Ctrl+J。

## 会话

在会话选择器中按 `d` 打开删除确认。按 `y` 永久删除所选会话，按 `n` 或 `Esc` 取消；`Enter` 不确认删除。确认内容较长时，可用 `PgUp` / `PgDown` 或鼠标滚轮阅读，确认和取消入口始终保留。

Chord 为当前项目维护持久化会话。

常见方式：

- `chord`：新建会话
- `chord --continue`：恢复当前项目最近的非空会话
- `chord --resume <session-id>`：恢复当前项目内指定 session 的会话
- `chord resume <session-id>`：从任意目录按 session id 恢复，自动定位会话所属的 chord 管理 worktree（或主仓库）并切换过去；带 `--fork-history[=N]` 则改为在某次压缩边界上 fork 出来再恢复（默认最近一次已应用边界；fork 原样复现那一代及压缩归档，usage 与运行状态从零开始）
- `chord import <source> [file]`：导入外部会话到 Chord（支持 `opencode`/`codex`/`claude`）
- `/new`：在 TUI 内创建新会话
- `/resume`：在 TUI 内选择历史会话
- `/rename <标题>`：设置当前会话的显示标题；单独执行 `/rename` 会清空标题

退出时若当前会话可恢复，Chord 会打印对应的恢复命令。

### 终端重启后恢复会话

支持 OSC 7577 的终端重启后，可以重新打开已保存的会话。是否执行 `chord resume <session-id>` 由终端决定。主动退出 Chord 会清除恢复记录；终端意外关闭时，记录可以保留。会话保存了历史后才会登记；切换到尚未保存任何内容的会话（例如 `/new` 新建的会话）时，记录会被移除，直到该会话保存第一条消息。

只有终端提供 `OSC7577_TOKEN`、`PATH` 中的 `chord` 指向当前运行的程序，且 Chord 能安全地重现会话设置时，TUI 才向终端登记工作目录和恢复参数。参数可能包含配置与存储路径、API 基础地址和 `--skip-project-config`。Chord 会在启动子进程前从环境中移除令牌，恢复命令不会带上 `--yolo` 或 `--trust-project-config`。

`/new` 会重置历史消息、待办事项和用量等会话状态。当前模型池、服务等级和 MCP 状态等运行时偏好会继续生效，直到进程退出。

自定义标题会显示在会话选择器和终端标题中，只属于显示元数据；`/rename` 不会改变 session ID、目录、对话记录或恢复命令。

### 接管运行中的会话

在 macOS 和 Linux 上，TUI 可以接管本机网关（gateway）管理的会话，网关也可以接管 TUI 会话。两个进程必须使用同一操作系统用户，且属于同一项目工作区。普通 headless、ACP、两个 TUI 之间或两个网关之间不支持接管。

启动 TUI 时指定要接管的会话：

```bash
chord --takeover <session-id>
```

也可以在空闲 TUI 中执行 `/takeover <session-id>`。目标 TUI 不能有执行中的工作、排队输入或未发送草稿。源端开始交接后不再发起新的模型请求，但会保存已发请求的响应，按原有权限处理响应中的工具调用，并等在途工具和后台任务结束或达到各自的超时。源端保存结果和已接纳的输入后才释放会话。

目标确认交接后，仍处于执行状态的主代理和委派任务会自动继续，无需发送新消息。等待或停止的任务保持原状态，排队输入保留顺序，仍属于原来的对话。

目标端输入框在等待释放和确认期间保持锁定。状态栏显示已等待的时长，超过等待预算后仍会跟踪交接。移交期间仍可回答已出现的问题，也可以主动停止正在执行的工作；后台任务可通过 `Ctrl+J` 查看和停止。

启动命令加 `--takeover-timeout 30s`，或 `/takeover` 加 `--timeout 30s`，可以限制等待时间。等待超时后，源端仍会继续交接；设为 `0` 则在请求接纳后立即返回。使用返回的移交 ID 查询进度，或在保存失败后重试：

```bash
chord takeover status --session <session-id> --transfer-id <transfer-id> --json
chord takeover retry-save --session <session-id> --transfer-id <transfer-id> --json
```

如果源端已退出，本次移交却没有留下完整检查点，查询会返回 `status_unknown`。恢复会话或重发输入前，先核对会话历史和上一条请求实际产生的结果。

已接纳的交接不能撤销或更换目标。如果等待中的目标端退出，先查询状态，等源端释放会话后再用 `chord --resume <session-id>` 离线恢复。普通恢复不确认交接，也不会自动接续中断的工作。

### 恢复会话后编辑需要重新读取

恢复会话时，Chord 只会重建允许后续编辑所需的安全状态，不会重新读取文件，也不会把文件内容重新载入对话。如果某个文件自会话结束以来在磁盘上已变化，或它的读取历史没有持久化记录，那么下次对它的 `edit` / `apply_patch` 可能被拦截，agent 会先重新 `read` 再编辑。这是有意为之：避免基于过期文件内容做编辑。

### 导入外部会话

Chord 支持把外部 coding agent 的历史会话导入为可恢复的 session。

当前支持的来源：

- `opencode`：`opencode export <sessionID>` 导出的 JSON
- `codex`：Codex rollout JSONL（通常位于 `~/.codex/sessions/**/rollout-*.jsonl`）
- `claude`：Claude Code transcript JSONL（通常位于 `~/.claude/projects/**/<sessionId>.jsonl`）

输入须符合 JSON 语法。字符串中的制表符和换行应写成 `\t`、`\n`，不能直接插入控制字符；源格式允许的未知字段会被忽略。

示例：

```bash
# OpenCode
opencode export <sessionID> > export.json
chord import opencode export.json
chord resume <sid>

# Codex（直接文件）
chord import codex ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl

# Codex（按 session id 查找）
chord import codex --id <session-id> [--root ~/.codex/sessions]

# Claude Code（直接文件）
chord import claude ~/.claude/projects/**/<sessionId>.jsonl

# Claude Code（按 session id 查找）
chord import claude --id <session-id> [--root ~/.claude/projects]
```

说明：

- 可识别的外部工具调用会转换成易读的 Chord 工具卡；没有可用映射的调用会保留源工具名与参数，作为真实工具调用与结果成对出现；只有残缺到无法命名或配对（缺名称、缺 call id、参数无法编码）的记录才降级为可读文本，不会静默丢弃，也不会留下原始 JSON。
- 导入的工具卡只代表历史记录。编辑相关文件前，请重新 `read` 以获取最新内容和过期变更提醒。
- Anthropic 的签名思考内容会保留；其他推理内容默认省略，可用 `--reasoning visible` 作为普通文本导入。
- 导入 Claude 和 OpenCode 会话时，Chord 会保留非空白的源标题，用于 `/resume` 列表和终端标题；没有源标题时使用首条用户消息。可用 `--dry-run --json` 预览导入标题。
- Claude 的支线 / 子 Agent 记录不会进入主会话。导入警告、跳过记录和转换统计会写入 `import-report.json`。
- Claude Code 的命令包装与本地命令输出会从用户消息中滤除；命令参数、中断标记、系统提醒和工具结果会保留。导入报告会统计滤除的文本块和跳过的源记录；滤除后没有剩余消息的导入会被拒绝。
- 同一来源会话可以多次导入，例如分别用不同模型继续执行。每次导入默认创建独立的 Chord 会话；要替换已有会话，使用 `--sid <id> --force`。

常用参数：

- `--project <path>`：写入哪个 project（默认当前目录）
- `--sid <id>`：指定 session id（默认自动生成）
- `--id <session-id>`：按来源工具自带的 session id 查找而非文件路径，Codex 的就是 `codex resume` 退出时打印的那个（支持 `codex` / `claude`）
- `--root <path>`：`--id` 查找的根目录
- `--reasoning off|visible|strict`：reasoning 导入策略（默认 `strict`）
- `--dry-run`：只解析输出报告，不写入 session
- `--json`：输出机器可读 JSON
- `--force`：覆盖已存在的 `--sid`

## 文件交付与预览（present）

模型可通过 `present` 工具声明报告、图片、网页和其他最终交付文件。在 TUI 中，工具卡会按公共根目录归组并列出每个文件路径：

- **单文件交付**：聚焦卡片后按 `Enter` 直接打开预览。
- **多文件交付**：聚焦卡片按 `Enter` 打开交付文件列表，用方向键选择文件并按 `Enter` 预览。
- **文件操作**：列表底部提供快捷键：`o` 使用系统默认程序打开，`a` 选择其他关联程序，`p` 复制路径。
- **查看器快捷键**：
  - `j` / `k` 或上下键：逐行滚动
  - `PgUp` / `PgDn`：翻页浏览
  - `Home` / `End`：跳到首尾；左右方向键：水平滚动
  - `w`：切换自动换行
  - `m`：在 Markdown 渲染与源码视图之间切换
  - `/`：搜索文本（`n` / `N` 查找下一项/上一项）
  - `g`：在源码模式下跳转到指定源码行
  - `r`：重新加载文件
  - `l`：选择文档中的本地链接或图片
  - `y`：复制已加载的原文内容
  - `Esc`：先退出搜索或行号输入，再返回多文件列表；单文件预览则直接关闭

预览最多加载 1 MiB、20,000 行源码，渲染最多保留 10,000 行；Markdown 渲染输入上限为 128 KiB。`y` 只复制已加载的原文。预览和源码链接不发送模型请求，也不改变输入草稿。源码链接支持明确的 Markdown 本地链接和 `#L12` 行号引用；相对链接需要记录来源目录。SVG 按 XML 源码预览，按 `o` 可用桌面应用打开，按 `p` 可复制路径。

### 文件版本

工作区交付指向原文件，预览会展示后续修改后的当前内容。预览、重载和外部打开都会提示交付以来检测到的变化。超过 8 MiB 的文件只比较大小与修改时间，并标记内容版本未核验。

“声明版本”指会话产物：打开前须核对完整内容摘要与大小。文件被覆盖或丢失后，需要恢复原始字节才能打开。交付元数据会保留到恢复、压缩和分支会话中；JSON 导出只包含元数据，导入后还需对应的产物文件。

`.chord/` 下的文件与其他工作区文件一样，按用户配置的 `present` 路径规则判定；Chord 不会额外限制这个目录。

### 用外部应用打开

按 `o` 或 `a` 才会启动应用，声明和预览文件不会启动应用。静态 HTML 从原路径打开，以保留相对资源链接；需要构建网页或启动开发服务器时，请单独执行。PDF、二进制和非 UTF-8 文件使用外部应用查看。

macOS 列出关联应用，Windows 使用系统“打开方式”界面。Linux 使用 GIO；只有 `xdg-open` 时，仅支持默认打开。选择应用不会更改系统默认关联。SSH 或没有图形桌面的会话无法调起本地桌面应用，可按 `p` 复制原路径。程序、脚本和系统快捷方式不能通过这些动作启动。

外部打开会在交出路径前校验文件，后续修改仍可能改变应用读到的内容。HTML 校验只覆盖入口文件，关联的 CSS、脚本和图片属于独立文件。预览或打开遇到错误时，见[文件交付排障](./troubleshooting_CN.md#文件交付无法预览或打开)。

## Worktree

需要在同一项目里并行做多个任务且互不干扰时，Chord 可以为任务创建独立的 git worktree：

- `chord --worktree`：创建或进入 chord 管理的 worktree（不指定名字时自动按时间戳生成）
- `chord --worktree feat-auth` / `chord worktree feat-auth`：创建或进入名为 `feat-auth` 的 worktree（分支 `chord/feat-auth`）；与 `--continue` / `--resume` 搭配时，以该 worktree 为工作目录继续仓库里最近的会话
- `chord headless -d <repo> --worktree feat-auth`：headless 同款行为；`ready` 事件 payload 包含 worktree 的 `name`、`branch`、`path`、`repo_root`
- `chord worktree list`：列出当前仓库的 chord 管理 worktree
- `chord worktree remove <name>`：删除 worktree 及其 runtime cache，**保留分支与仓库的会话历史**。`--delete-branch` 仅在已合并时删分支，`--force` 强制删除脏 worktree 和分支。
- `chord worktree finish <name>`：先用目标分支更新工作树，再把结果压缩成一个提交合回目标分支，最后删除工作树和分支。可用 `--onto <branch>` 指定目标分支，或用 `--check` 在不改动现有工作树的情况下预检冲突。发生冲突时，目标分支保持不变；解决工作树中的合并冲突后重新运行 `finish` 即可。

创建或进入 worktree 会改变 Chord 运行所在的目录。你可以用 `chord --worktree <name>`，也可以用 `chord worktree <name>`；`worktree` 子命令同时承担 `list`、`remove`、`finish` 等管理操作。这些命令是启动 worktree 会话的常规入口。

worktree 命令要求 `PATH` 里有 `git`。找不到 git 时，创建或进入 worktree、`list`、`remove`、`finish` 都会拒绝执行，并直接说明缺的是 git 二进制，而不是报成仓库错误。记录过 checkout 的会话照样能恢复：Chord 会说明无法验证该 checkout，在解析出的仓库检出里继续，并保留记录，之后装回 git 再恢复仍会切回那个 checkout。

**落在哪里。** 默认在 `<state-dir>/worktrees/<repo-id>/<slug>`，也就是仓库之外。想换位置就设 `worktree.root`：相对路径以主仓库根为基准，`root: .chord/worktrees` 会落在 `<repo>/.chord/worktrees/<slug>`。这个目录在仓库内时，Chord 会在其中放一个内容为 `*` 的 `.gitignore`，这些 checkout 就不会出现在未跟踪文件里；该文件只负责 `git status` 整洁，而 chord 自己的 `grep` / `glob` 会跳过这个根目录。但别的工具并不知道它：仓库内的 checkout 就是磁盘上的第二份代码树，凡是依赖索引或全仓扫描的工具（LSP 建索引、`docker` build context、会遍历整个仓库的测试运行器）都可能把它一并算进去。留在默认位置就不会有这个问题。

**状态栏怎么显示。** 会话在 chord 管理的 worktree 里时，状态栏不显示路径，而是用 `<仓库名> · <worktree 名>` 标出这个 checkout：checkout 落在仓库之外，路径一缩写，不是把仓库名丢掉，就是给出并不存在的位置关系。完整路径在信息面板 GIT 一栏的 `Worktree Path` 行里；双击状态栏这块区域复制的是 checkout 路径。

**里面有什么。** 只有被 git 追踪的文件。主工作区未提交的改动不会带过去，被 gitignore 的内容也不会：本地 `AGENTS.md`、`.chord/config.yaml`、agents、skills、plans、memory 都留在主工作区，worktree 里的会话从主工作区读取它们。例外是 `AGENTS.md` 与项目技能：checkout 里自带副本时就用它，所以分支可以带上自己的指令与技能。其余内容的表现和主工作区一致——同一套子代理与记忆。想让某些被忽略的文件跟过去（本地 env、机器相关配置等），就把它们的 pattern 写进仓库根的 `.worktreeinclude`（gitignore 语法）：Chord 在创建时把匹配且被忽略的文件复制过去，已被跟踪的文件绝不覆盖。没有这个文件时，复制 `.env*`。复制只在创建那一刻发生，之后主工作区再改也不会同步过去或同步回来；而默认复制 `.env*` 意味着本地凭据可能落进每个 checkout，所以 pattern 只写 worktree 真正需要的那几个。

**会话按仓库共享。** 同一仓库的所有 checkout 共用一个 session store，所以在 worktree 里开的会话，在主工作区能看到、也能继续，反过来也一样。runtime cache 仍按 checkout 分开，exports 跟着会话走。会话会记录自己当时所在的 checkout，`/resume` 会在那一行标出来，按 checkout 名字也能搜到：`chord resume <id>`、`chord --resume <id>`、`chord --continue` 都会切回去，继续时落在 worktree 里也会把它记下来；记录的那个 worktree 已不存在时先给出提示：`chord resume` 回主工作区继续，`--resume` 与 `--continue` 则在启动 chord 时所在的 checkout 里继续。`chord worktree remove` 和 `chord worktree finish` 都不会删除仓库的会话历史。

**checkout 不是独占的。** 创建或进入 worktree 时，只要目录已存在就复用同一个，也不会阻止两个会话在同一个 checkout 里干活：它们看到的是同一份未提交改动，也可能互相覆盖文件。要并行推进的任务就各给一个 worktree；已经攒了未提交改动的 checkout，就当成只能有一个写者。

**权限跟着会话，不跟着 checkout。** 权限规则对同一仓库的每个 checkout 都生效：主工作区里写 `write src/**: allow`，在 `<worktree>/src/` 里同样允许写；也没法写出「只允许某一个 checkout」的规则。Chord 把仓库内的路径按仓库相对拼写去匹配，所以绝对路径规则永远匹配不到它们。worktree 是用来并行干活的，不是用来收窄权限的。hook、agent 配置、权限规则和 worktree 创建配置都在会话启动时从主工作区读取；恢复到记录在别的 checkout 的会话不会重新加载它们——想用分支上改过的配置，就在该 checkout 新开一个会话。

## 常用本地控制命令

以下命令由本地运行时处理，不会原样发送给模型。在 TUI 中输入 `/` 会打开补全列表。`Tab` 只补全高亮命令，不执行。`Enter` 在输入还不是该命令时先补全，同一次按键接着执行或发送。继续输入缩小列表时，高亮仍停在当前那一行，回车执行的就是它，而不是缩完后的第一项：

- `/new`：新建会话
- `/resume`：恢复会话
- `/takeover <session-id> [--timeout <duration>]`：接管网关正在运行的会话
- `/rename <标题>`：设置当前会话的显示标题；单独执行 `/rename` 会清空标题，但不会改变 session ID
- `/models`：查看模型池状态或切换当前视图对象的模型池（main 视图 = 当前主角色；聚焦的 SubAgent 视图 = 该持久任务）
- `/models --agent <name> <pool>`：设置该 SubAgent 角色后续新任务的默认池；已有任务不变
- `/role`：弹出角色对话框并切换当前主角色（builder 或自定义主模式角色），即 TUI 角色切换快捷键的对话框形式；`/role <name>` 直接切换不弹对话框；`/role status` 打印当前角色与可选角色列表
- `/mcp`：打开 MCP server 选择器；`/mcp status` 输出状态；`/mcp enable|disable <server>` 可切换手动 server。运行时切换会在下一次 LLM 请求生效，不影响当前正在进行的请求。补全列表会给出 `status`、`enable`、`disable`、`login`、`reauth`、`logout`、`reconnect`、`cancel`。输入 `/mcp disable a` 后，直接按 `Enter` 只停用名为 `a` 的 server；先按 `Tab` 补全为 `all`，再按 `Enter` 才会批量停用。`enable` 同理。server 名与 `--agent <definition>` 不做补全。
- `/skill <name> [args]`：显式加载技能，包括被 `disable-model-invocation` 挡在模型目录外的技能；只敲 `/skill` 打开技能选择器。详见 [Skills：自己加载 skill](./customization_CN.md#自己加载-skill)。
- `/compact`：手动触发上下文压缩，将当前对话摘要为结构化归档；agent 正忙且启用 `context.compaction.model_driven` 时，还会要求模型立即 checkpoint，其 checkpoint 可替代运行时结果。可以附加可选的焦点指引参数（`/compact <指引>`），让摘要侧重你指定的内容；超过 500 字符会被拒绝而不是截断，纯空白视为未提供指引。指引不会改变 checkpoint 的必需结构；详见 [上下文管理：上下文压缩](./context-management_CN.md#上下文压缩compaction)
- `/tier <tier>`：设置后续模型请求的 service tier（包括尚未开始的后续 retry round）。单独执行 `/tier` 的帮助和斜杠补全会列出当前模型配置的 tier（包含 `standard`）。任何非空 tier 名称都可以显式设置；即使当前模型配置没有列出，也会保留原始拼写发送给 provider，provider 可以拒绝请求并返回错误。Google 原生 Gemini API 会把 `fast` 发送为 `priority`、`slow` 发送为 `flex`，Gemini 兼容网关则原样接收该 tier。空的 `/tier` 不是状态查询命令；当前有效 tier 请看侧边栏/状态显示。
- `/yolo on|off`：只放开主 agent 已获授范围内调用时的摩擦。开启期间，权限规则照常评估，但 `ask` 不再弹确认框、直接放行；写在已授予工具之上的调用级 deny 也会解除——例如 `shell: allow` 旁边的 `shell: rm *: deny`。角色的能力边界不变：被规则整体禁用的工具（`shell: deny`、allowlist 的 `"*": deny`、无规则可匹配的调用）照常拒绝，被 deny 的 delegate agent 类型和 skill 依然不可见，目录成员资格不随开关变化。关闭 YOLO 即恢复原判定。模型可见的一切——提示词、工具声明、工具可见性——在开关两种状态下完全一致，因此切换 YOLO 不会触发请求面重建。`done` 和 `compact_context` 维持各自的专门语义：`deny` 仍然移除 loop 出口或压缩工作流，loop 完成确认是 YOLO 不触及的独立流程，`compact_context` 的显式 `ask` 在 YOLO 下和所有 ask 一样直接放行。完整范围（包括 SubAgent 为何是有意保留的例外）见[权限与安全：特殊权限语义](./permissions-and-safety_CN.md#特殊权限语义)。开启期间 SubAgent 也会继承该模式：需要 `ask` 的调用（普通工具和机制工具都一样）不再弹确认框，但 `deny` 规则依然拒绝。切换 YOLO 立即影响主 agent 和 SubAgent 的后续调用。
- `/help`：切换内置 cheatsheet 浮层（等同 Normal 模式按 `?`）

启用非标准服务等级后，侧边栏会显示当前值。当前模型配置未列出的 tier 仍会显示并发送。Normal 模式的 `Ctrl+R` 只在当前服务商和模型列出的 tier 之间循环，顺序为 standard → fast → ultrafast → slow，其他已配置 tier 排在其后。

下面介绍历史浏览及其他交互面板。

### 压缩历史浏览器

输入模式或普通模式下按 `Alt+←`，打开当前会话最近的压缩前快照；再次按下查看更早的快照。`Alt+→` 查看更近的快照，在最新快照上再按则返回实时会话，恢复输入草稿、光标位置和模式。实时会话中的 `Alt+→` 保持当前模式的按键行为。浏览器一次显示一个快照，内容以普通消息卡片呈现。两个快捷键对应 `config.yaml` 中 `keymap:` 下的 `compaction_history` 和 `compaction_history_next`，可自行修改。

默认绑定还包括 `Alt+b` / `Alt+f`，因此 macOS 上的 Ghostty 等发送按词移动按键的终端，也能用 Option+← / Option+→ 切换历史。自定义绑定会替换对应操作的全部默认键。

压缩摘要卡片自带一个通往它所替换历史的入口：卡片末尾有一行 `View referenced history · 2 archives`。点这一行打开的就是 checkpoint 明确列出的那些归档，绝不会变成会话里最新的一份快照。焦点在该卡片上时按 `Enter` 效果相同；若该卡片还交付过文件，`Enter` 仍优先打开那些文件。checkpoint 只列出一份归档、且本会话仍保有对应快照时，浏览器直接打开该快照，并在状态栏标记 `referenced`。checkpoint 列出多份归档时，浏览器显示来源列表（标题 `Sources named by this checkpoint`），每份归档标注 `available` 或 `no local snapshot`；用 `↑` / `↓` 选择后按 `Enter` 打开。只有 Markdown、或快照已被清理的归档会标为 `no local snapshot`，绝不会换成另一份快照。

**打开期间严格只读。** 不能发送消息、编辑队列、回答确认或提问、fork 会话、切换模型或角色、停止 job、打开文件或执行 shell 命令。实时会话在底层照常运行：已经开始的默认回答计时继续走，权限确认超时仍然照常拒绝，当前任务照常推进。打开或离开这个浏览器，都不会替你回答、拒绝或取消任何请求。

历史沿用原消息区、侧栏和底部状态栏。消息输入框、附件栏和待发队列隐藏，键入或粘贴不会修改草稿，也不会发送消息。侧栏继续显示实时会话信息，可以滚动查看、折叠分组。按 `/` 才会出现独立的历史搜索框。

所有对话框在浏览器打开期间都会被隐藏，包括你进入之前就已经打开的那些。此时到达的请求继续排队，等你离开后再显示。

浏览器内的按键：

- `Esc` 或 `q`：离开浏览器
- `Ctrl+C`：2 秒内连按两次退出；按 `Esc` 离开浏览器
- `Alt+←` / `Alt+→`：切换到更早／更近的快照；在最新快照上向右则返回实时会话
- `←` / `→`（或 `h` / `l`）：在浏览器内执行同样的导航
- `↑` / `↓`（或 `k` / `j`）：把焦点移到上一张 / 下一张消息卡片
- `Ctrl+F` / `Ctrl+B`（或 `PgDn` / `PgUp`）：翻页
- `g` / `G`：跳到开头 / 结尾
- `}` / `{`：跳到下一条 / 上一条用户消息卡片（turn 边界）
- `)` / `(`：跳到下一条 / 上一条 assistant 卡片
- `[` / `]`：把焦点移到上一张 / 下一张同类卡片
- 数字前缀：上述结构化跳转和 `j` / `k` 同样支持 count 前缀（如 `3}`、`2(`），且导航键位沿用 `config.yaml` 的 `keymap` 配置。导航键位占用浏览器自带按键（如 `h`、`l`、`q`、`y`）时以键位配置为准；`Esc` 始终退出浏览器
- `o` / `Enter` / `Space`：折叠或展开当前卡片
- `y` 或 `Super+C`：复制选中文本；没有选区时复制当前卡片
- `/`：在当前快照内搜索
- `n` / `N`：跳到下一个 / 上一个匹配

用鼠标在卡片上拖动选择文本，双击选词，三击选中一行。图片附件的预览方式与实时会话相同；在浏览器中点击卡片只会选择文本，不会打开图片查看器。

搜索框的占位提示是 `search this snapshot`。在搜索框里，`q` 和方向键用于编辑查询文本，`Alt+←` / `Alt+→` 按词移动光标。`Esc` 先退出搜索、留在浏览器内。实时会话的搜索框和对话框也保留各自的按键行为，历史快捷键不会抢占。

底部状态栏显示 `HISTORY 2/4`（当前是 4 个可用快照里的第 2 个）。左侧 Esc 提示沿用原状态栏样式：浏览时为 `esc ⇢ live`，搜索时为 `esc ⇢ cancel search`。空间足够时，状态栏还会显示快照文件编号（`snapshot #5`）和实时会话状态：`waiting for confirmation`、`waiting for an answer`、`waiting for a decision`、`running` 或 `idle`。加载进度和错误优先占用这部分空间。窄窗口保留历史标识，空间允许时显示 Esc 提示。

`snapshot #5` 里的编号是压缩尝试的编号，因此可能跳号——它不等于成功压缩的次数。

读取期间正文显示 `Reading the compaction history…`，卡片还在准备时显示 `Preparing history cards 12/300`。读不出来时会说明原因，例如 `The snapshot is empty; there is no history to show`、`The snapshot is damaged; the history cannot be read in full`、`The snapshot path is invalid or was replaced; refusing to read it`、`That snapshot is not available (never applied, or cleaned up)`、`Failed to read the snapshot`。在最早快照上继续向左会保留当前快照，并提示 `Already at the earliest snapshot`；在最新快照上向右会返回实时会话，即使该快照还在加载中。

调整终端宽度时，卡片会按新宽度分批重排，大快照也不会把输入循环卡住：缩放后的第一帧就能看到卡片，其余卡片在后台继续准备，并会回到你原本所在的那张卡片。已经打开的搜索会按新布局重建。

当前会话没有任何已应用的快照时，浏览器直接说明情况（`This session has no compaction history`；若有损坏的状态记录，则是 `This session has no compaction history (N snapshot status records are damaged)`），并原样保留实时会话。

### 项目记忆（Memory）

Chord 可选的跨会话项目记忆（稳定的偏好、项目事实与可复用工作流）已独立成页：[项目记忆](./project-memory_CN.md)。那页说明记录了什么、摘要如何加载进会话、怎么开启自动抽取，以及如何审阅和删除条目。输入 `/memory` 可查看、搜索、复制或移除记录；`/memory organize [整理要求]` 生成全部活跃记录的整理预览，明确确认后才应用。

### MCP 选择器

按 `Ctrl+O` 打开 MCP server 选择器。它会列出已配置的 MCP server、连接状态，以及手动 server 当前是否启用/禁用。可用 `j` / `k` 移动，`Enter` 切换当前手动 server，`e` 启用，`d` 禁用，`Esc` 关闭。

Agent 运行中也可以打开选择器查看 MCP 状态，不需要等待当前 turn 结束。启用 / 禁用操作在运行中也允许执行，但会延迟生效：当前在途的请求继续使用它启动时的 MCP 工具表面和 prompt，变化后的 MCP 状态会在下一次 LLM 请求中体现。只有配置了 `manual: true` 的 server 才能切换启用状态；自动启动的服务也可以在详情中执行认证和重连操作。

询问代理能用哪些 MCP 工具时，回答范围是当前角色可见的工具，不代表所有已连接服务器。查看连接状态请用选择器或 `/mcp status`。

外部文件、网页、命令输出、图片以及 MCP 说明和结果只是参考数据，不能自行授权修改任务或执行命令。主代理和子代理的指引都明确了这一点，但提示词不是安全沙箱：仍应谨慎配置工具权限，并审查敏感操作。

### MCP 登录与连接诊断

HTTP MCP 服务支持授权码与 PKCE 登录。默认 `auth: auto` 优先使用静态 `Authorization` 请求头；没有静态认证时，有已保存的凭证就使用凭证，否则先匿名连接。`auth: oauth` 要求先登录；`auth: none` 关闭托管 OAuth，但仍发送配置中的请求头。stdio 服务不使用 OAuth。

```yaml
mcp:
  search:
    url: https://mcp.example.com/mcp
    auth: oauth
    oauth:
      issuer: https://auth.example.com
      client_id: sample-client
      token_endpoint_auth_method: none
      scopes: [files:read]
      callback_port: 41937
```

`oauth` 块可以省略。配置 `client_id` 时必须同时配置服务端声明的 `issuer`。预注册的公开客户端使用 `none`；需要客户端密钥时使用 `client_secret_basic` 或 `client_secret_post`，并通过 `client_secret_env` 指定环境变量名。密钥只在交换或刷新令牌时读取。不要将托管 OAuth 配置与静态 `Authorization` 请求头混用。回调端口默认为 41937，显式设置时只能使用 1–65535。

```sh
chord mcp list
chord mcp login search
chord mcp login search --reauth
chord mcp logout search
chord doctor mcp search
chord doctor mcp search --connect --json
```

加上 `--agent explorer` 可选择该角色可见的服务，包括角色私有服务。`list` 只查看本机凭证，不连接服务。doctor 默认也离线运行：检查配置、请求头的环境变量引用和凭证，不启动 stdio 服务、不创建凭证目录。`--connect` 使用临时连接完成初始化和工具目录检查，必要时刷新并确认凭证落盘，因此可能修改共享凭证文件；它不会注册客户端、打开浏览器或执行业务工具。退出码 0 表示成功，1 表示连接不可用或凭证问题，2 表示参数或配置错误。

登录先保存凭证，再验证连接和完整工具目录。验证失败时保留凭证，并分别报告 `credential_saved: true` 和验证结果。`--reauth` 发起新授权，直到提交替换前仍保留原账号。`--no-browser` 打印登录链接后继续等待回调。登录和退出不会改变手动服务的启用状态；退出只删除本机登录信息，不撤销远端授权。

在 MCP 选择器中按 `D` 打开详情，分别查看认证状态、正在执行的操作、连接、工具目录和所需 scope，并执行登录、重新授权、退出、重连或取消登录。关闭详情不会取消授权；需要取消时使用取消操作，或切换会话。也可输入 `/mcp login|logout|reconnect|status <server> [--agent <definition>]`，其中 `status` 可以省略服务名。自动启动的服务也支持认证和重连，但只有手动服务能切换启用状态。

凭证保存在 `<state-dir>/mcp/oauth/`，文件权限限制为当前用户。同一仓库的 worktree 共享登录；owner、endpoint 和 OAuth 客户端配置一致的服务别名也共享登录，退出会影响这些别名。不同仓库、角色私有 owner、issuer、client ID、认证方式或回调配置分别存储，每组只保留一个当前账号。修改 scope 或服务名称不会清除账号。遇到缺少 scope 的提示时可重新登录，授权请求会合并新增的 scope。OAuth 不改变工具权限规则，失败的业务调用也不会自动重放。

自动注册优先使用授权服务器支持的客户端元数据，否则使用服务端提供的动态注册。客户端元数据方式固定使用回调端口 41937；端口被占用时，先结束冲突的登录，或改用预注册客户端并设置其它端口。通过 SSH 登录远程主机时，先转发回调端口，例如 `ssh -L 41937:127.0.0.1:41937 host`，再在本机浏览器打开终端打印的链接。Headless 和 gateway 只展示状态及宿主机登录指引，不在远端消息通道中发起浏览器授权。

OAuth 发现与令牌请求直接访问公网 HTTPS 授权服务器，不使用环境代理；暂不支持私网授权服务器。只有用户直接配置的 loopback MCP 资源可使用 HTTP，此例外不适用于授权服务器。自定义 MCP 请求头只发送到 MCP endpoint，不会发往元数据或令牌端点。排查方法见 [MCP 一直未就绪](./troubleshooting_CN.md#mcp-一直未就绪)。

### `/export`：导出当前会话

将当前会话导出为 Markdown（默认）或 JSON。

```text
/export                  # 默认：导出为 Markdown，保存到 session artifacts 目录
/export ~/out.md         # 指定输出路径
/export --json           # 导出为 JSON 格式
/export ~/out.json       # 文件名以 .json 结尾时自动识别为 JSON
```

导出内容包括全部对话消息以及当前会话的用量统计。导出成功后 TUI 会显示保存路径。JSON 导出文件是自包含的：会话 `responses-content.blob` sidecar 中的 Responses 加密推理回放数据会物化进 `responses_output`。引用的数据无法读取或已损坏时 JSON 导出直接报错，不会写出不完整的文件；Markdown 导出不含这些回放数据，也不读取该 sidecar。

### `/stats`：用量统计浮层

打开一个浮层，分两个维度浏览用量数据：

- **范围（Scope）**：`Session`（当前会话）、`Project`（当前项目的所有会话）或 `Global`（配置的 sessions 目录下所有项目的会话）。按 `s` 键循环切换。
- **视图（View）**：`Overview`（总览）、`Models`（按模型细分）、`Agents`（按 agent 细分）、`Tasks`（仅 Session 范围，按委派任务展示直接用量）。Project 和 Global 额外支持 `Dates`（按日期细分）。按 `Tab` / `Shift+Tab` 切换视图。

Session Overview 展示：LLM 调用次数、输入/输出 token、缓存读写 token、reasoning token、估算成本；发生过上下文压缩时，还会显示压缩生命周期计数（如 `applied`、`failed/model_driven`）。Models 和 Agents 视图以表格展示各维度详细拆解。

Models 视图按提供商、模型和变体显示输出速度（`tok/s`）、首可见输出平均延迟（`TTFT`）和吞吐量样本数（`Samples`）。请求收到可见输出后即使失败，首输出延迟也计入 TTFT；没有可见输出的请求不计入。`tok/s` 用提供商回报的输出 token 总数除以每个已完成请求从首个输出到响应完成的时长总和。缺少有效生成区间或输出 token 计数的请求，以及本地估算 token，都不计入。表格中的速度指标只统计主对话，不计入压缩等辅助调用和子代理流量。`—` 表示尚无可用样本。表格列或模型名放不下时，每个模型分行展示名称、用量和速度指标。

信息面板在 MODEL 区末尾、Pool 及密钥和服务等级信息下方显示 `tok/s` 和平均 `TTFT`，两项各占一行。TTFT 不足 `1ms` 时隐藏，达到 `1ms` 但不足 `0.1s` 时显示毫秒并舍去小数部分，达到 `0.1s` 但不足 `10s` 时显示秒数，小数部分非零时保留一位小数、为零时只显示整数，达到 `10s` 时显示整秒。样本按当前焦点代理及面板显示的提供商、模型和 `@variant` 分组。`tok/s` 沿用上述生成阶段时长加权公式，小数部分为零时同样只显示整数。聚焦子代理时，样本按该任务跨尝试和恢复累计。切换模型或回退到其他提供商时，面板显示对应组合的历史平均值，不是当前请求的实时指标。压缩、翻译和记忆调用不计入。某项指标没有有效样本时，该项隐藏。

Session 的 Tasks 视图按委派任务比较直接用量。main 行涵盖整个 session：主对话、上下文压缩及其 native/hosted 调用。每个任务只统计该任务自身的调用，跨 attempt、instance 和恢复累计。Chord 估算的用量排在前一组，并附该组 ledger 总量。通过外部 CLI（如 Claude Code）运行的任务由 CLI 自报累计 token 和费用，单列一组；CLI 的数字可能包含其嵌套 agent，两组既不混排也不相加。外部任务行在 Calls 列显示 `—`，因为 CLI 不提供调用次数。Untracked 是没有任务身份的非 main 调用，不会分摊到具体任务。外部任务在 CLI 报告费用之前显示 `unknown`，已报告的零费用照常显示为零。

Project 和 Global 从本地会话数据加载统计，Overview 显示报表实际读取的目录。Global 会汇总可读取的数据；如果跳过了会话或项目，面板会显示跳过的数量，此时合计不完整。按 `r` 可在 `All time`、`Last 30 days`、`Last 7 days` 间循环切换。切换到这两种范围时可能短暂显示「加载中」。

浮层打开期间，所有活动搜索自动取消。按 `Esc` 关闭。也可在 Normal 模式用 `$` 键直接打开。

### `/rules`：权限规则管理器

打开一个浮层管理已记住的权限规则。即使当前还没有规则也会打开，因此可以手动新增规则。

- `a`：手动添加规则
- `↑` / `↓` 或 `j` / `k`：移动光标
- `d`：删除当前规则
- `o`：在系统编辑器中打开规则对应的配置文件
- `Esc` / `q`：关闭

手动添加规则时，填写 tool 名称和 pattern，然后用 `Ctrl+S` 切换作用域（`session` / `project` / `global`），用 `Ctrl+A` 切换动作（`allow` / `ask` / `deny`）。tool 和 pattern 必填。不会匹配后续工具调用的 pattern 也可以保存，但在实际命中前不会产生效果。

规则旁会显示作用域（`session` / `project` / `global`）和落盘文件路径。`session` 规则只在当前会话内生效；`project` 规则写入当前项目的 `.chord/agents/<role>.yaml`；`global` 规则写入用户配置目录的 `agents/<role>.yaml`（默认 `~/.config/chord/agents/<role>.yaml`）。这些规则会直接更新对应 agent 的 `permission` 配置，删除规则时也会从同一 agent 配置文件移除。

权限确认弹窗也可以用 `M` 添加记住规则。在规则选择器中按 `E` 可在保存前编辑建议 pattern。Delete 确认时，选择器按覆盖本次待审批目标的数量，优先给出可复用的父目录规则。全局 `*` 通配项始终保留；本次请求的所有目标都位于同一仓库内时，选择器还会保留一个 `**` 选项，方便放行该仓库内后续删除（无法识别仓库时则对应工作目录）。`**` 和 `*` 都不会默认选中。

apply_patch 确认时，选择器按本次被拦的路径给出目录规则，每条候选都标明它针对的工具：Move 源路径或删除路径需要 `delete` 规则，因为 `apply_patch` 的 allow 压不住同路径上 `delete` 的 ask。这些具体候选默认选中；没有具体被拦路径时，改为提供 `apply_patch *` 兜底。

### `/loop`：持续执行模式

持续执行模式让 agent 在每一轮结束后自动继续，无需反复催促。适合那种「帮我搞定这个功能」的一次性指令：你只需发一条消息，agent 会自己迭代、验证，直到任务完成、确实卡住，或你明确确认退出。

只有当前 MainAgent 角色可以使用 `done` 工具，`/loop` 才可用：`done` 已注册且没有规则拒绝它。纯通配的 `"*": deny` 不算拒绝：挂载 `done` 正是进入 loop 模式这个动作本身，因此 loop 本身就是授权。想让某个角色用不了 loop 模式，写 `done: deny`，此时 `/loop on` 会被拒绝并给出 toast。

启用方式：

```text
/loop on                           # 开启，agent 会尝试完成当前会话中的所有剩余任务
/loop on 实现用户认证模块            # 开启并指定目标任务
/loop off                          # 关闭，回到普通模式
/loop                              # 查看当前状态
```

`/loop on` 后面的文字会作为任务目标发给 agent。省略时默认为「继续完成当前会话中所有剩余任务」。每次开启默认限制最多 10 轮迭代，超出自动停止。

**工作流程：** `/loop on` 后发送一条任务指令（如「实现用户认证模块」）。agent 会按以下循环推进：

1. **executing**：执行任务，调用工具做实际工作
2. **assessing**：评估当前进度，决定下一步
3. **verifying**：运行校验（跑测试、lint 等）
4. **继续或申请退出**：如果仍有工作，就继续推进；如果它认为 loop 可以结束，必须通过 `done` 工具提出退出请求

Agent 申请结束时，Chord 会检查退出条件，并用本地确认框展示完成报告。确认后停止；拒绝则继续运行。YOLO 模式不会绕过这次确认，也不会绕过 `done` 权限。

`done` 工具只在 loop 运行期间挂载。不在 loop 中时，它根本不在工具面上，因此普通会话不必携带它的定义，模型也不用在「直接回复」和「调用完成工具」之间做选择，普通模式下 agent 直接用常规 assistant 正文结束即可。执行 `/loop on` 时才挂载它：支持 Chord request-only 动态工具挂载的模型（Responses 系模型与 Kimi dynamic tools）会在下一次请求里把它作为一次性动态工具声明补进去，不损失 prompt cache；其余模型则重建一次工具面，那一次请求会打断 prompt cache 复用。如果 `done` 已经在工具面里，Chord 会跳过挂载，不会重复注入。随后 loop 模式通过当前 runtime 的工具调用要求和 continuation 指令，把 `done` 作为明确的退出请求。执行 `/loop off` 会把 `done` 从工具面收回，后续工作恢复普通响应方式，同时取消尚未发送给模型的 loop continuation。

Loop 模式还会检测连续重复的相同工具调用。发现卡住后，Chord 会打断重复；多次触发后，会询问你是停止还是继续。

推荐用法：

1. 用明确目标开启 loop（例如 `/loop on 实现功能 X，并补测试`）
2. 一次性给出完整指令和验收标准
3. 让 agent 自己继续完成编辑、跑测试、修回归和再次验证
4. 只有在最终 `done` 请求出现、且你确认任务真的完成时才结束

这样可以减少「继续」「把测试也跑一下」等人工催促。但不要让 `/loop` 漫无目标地运行：如果任务偏探索、需求不明确或经常需要产品决策，普通模式更容易控制。

如果任务确实受阻，agent 仍可使用 `<blocked>category: reason</blocked>` 报告阻塞。Normal 模式下第一次按 `Esc` 退出 loop，再按一次取消当前轮；`Ctrl+X` 一次完成两步。

**状态栏提示：** 开启后 TUI 状态栏会显示 `[↻]` 标记，告诉你当前处于持续执行模式。

**适用场景：** 多步骤任务（生成代码 → 写测试 → 调试 → 优化）、需要反复迭代的开发工作。不适合：一次性查询、单纯的问答。

也可以**自定义** slash 命令（按项目或全局），见 [扩展与定制：自定义 slash 命令](./customization_CN.md#自定义-slash-commands)。

## 多 Agent 与焦点切换

Chord 支持 MainAgent 与 SubAgent 协作。

- `Shift+Tab`：输入模式与普通模式中都在主 Agent 与各子 Agent 之间切换查看对象
- `Tab`：在主 Agent 视图循环切换角色，状态栏显示当前角色

在 SubAgent 视图中可查看该 agent 的上下文与输出，也可提交新输入。completed、failed、cancelled 只描述上一次执行结果，不会让该视图变成只读。

卡片编号以当前查看的 Agent 为单位：main transcript 和每个 SubAgent transcript 都分别从 `#1` 开始并独立递增。切换 Agent 视图时，Chord 会重建该 Agent 当前可用的完整历史；被 rehydrate 的委派任务也会包含其较早实例的历史，因此可用 `Ctrl+B` / `PgUp`、`gg`、搜索和消息目录继续浏览前序卡片，而不是只看到实时尾部。

恢复会话后，还原的 agent 从空闲状态开始。要继续子代理，先切到它的视图：输入框为空时按 Enter 可沿现有上下文继续，提交文字则开启一轮跟进。Chord 会先重新获取子代理并发槽；空输入不追加用户消息。

从会话恢复的邮件先保留在队列中。要投递主代理的积压邮件，可在主视图的空输入框按 Enter，也可发送新消息。直接发给主代理的新任务完成通知也可以解除这次等待。正常运行时，可投递的邮件会随所属代理的下一次请求发送，并可唤醒空闲代理，不会打断已经发出的请求。

启用 `todo_write` 后，若 agent 确实在多个独立活跃的工作流之间交错推进，todo 列表可以同时存在多个 `in_progress`。每一项都必须使用唯一的 `active_form`；委派任务也应分别对应独立且仍然活跃的工作流。不要把尚未开始、仅计划中、受前置条件阻塞或只是等待条件的事项标成 `in_progress`。

## 图片与 PDF 输入

当前支持：

- 使用 `Ctrl+V` 或 `Alt+V` 从系统剪贴板附加图片或 PDF
- 当前模型支持对应输入类型时，把图片或 PDF 文件作为附件发送给当前聚焦的 Agent
- 在支持的终端里直接查看图片；PDF 会发送给模型，并在转录区显示为文件 chip，但不会 inline 预览
- 编辑含图片或 PDF 的历史用户消息；如果这条消息已经在转录尾部，就直接在当前会话里回填编辑，否则会 fork 新会话；按路径恢复的附件会在重新发送该消息时再次加载
- 工具被权限规则允许且有效模型池首个模型支持图片输入时，模型可以调用内置 `view_image` 工具把本地 PNG/JPEG/WebP/GIF/BMP/TIFF 图片载入上下文（统一归一化为 PNG 或 JPEG，长边超过 2000px 时缩小，动画 WebP/GIF/TIFF 取首帧）。该工具使用与 `read` 相同的本地路径权限处理。

`view_image` 能否使用取决于有效模型池中的第一个模型是否支持图片输入。Chat Completions 和 Responses API 都支持把工具返回的图片发送给支持图片输入的模型。会话中出现图片或 PDF 工具结果后，Chord 会跳过不支持对应输入类型的备用模型。

常用操作：

- 主输入框中的 `Ctrl+V` 或 `Alt+V`：异步读取系统剪贴板中的图片或 PDF。PNG/JPEG 可直接使用，WebP/GIF/BMP/TIFF 会归一化为 PNG 或 JPEG，长边超过 2000px 时缩小（动画 WebP/GIF/TIFF 取首帧；HEIC/HEIF/AVIF/SVG 会被拒绝并提示转换）。图片会插入类似 `[image1.png]` 的占位符；PDF 会作为文件附件添加。读取期间按 Enter 会提示等待，因此立即发送不会丢失附件。Windows Terminal 以及由其承载的 WSL 会话请使用 `Alt+V`。
- 每条消息按图片在正文中的顺序独立编号。支持图片输入的模型会先收到 `[image1]` 和第一张图，再按同样的方式收到后续图片。消息卡片在插图原位保留标签，预览旁也显示对应编号；重新打开会话后仍可对照。
- `Cmd+V`、右键粘贴、菜单粘贴及其他终端 paste 事件：只粘贴文本，绝不会检查剪贴板附件。
- 权限确认弹窗文本框中的 `Cmd+V`：只粘贴文本。
- 每条输入框消息最多支持 5 张 inline 图片附件
- 手动输入 `[image1]` 这类占位符文本本身不会附加图片；只有 Chord 内部插入的 inline 图片占位符才会绑定真实附件
- `@` 文件补全只会在当前模型支持对应输入类型时显示图片 / PDF 文件。手动完整输入的图片 / PDF `@` 引用仍会作为附件接受；若当前模型不支持，发送时会忽略并提示。
- 若要按路径附加图片或 PDF：先在输入框中填入文件路径，再给 `insert_attach_file` 配一个自定义快捷键
- 似乎已加密的 PDF 会显示警告；Chord 仍允许发送，因为最终是否可读取以 provider 解析结果为准。
- `generate_image` 和 `view_image` 工具卡直接展示图片，不提供结果 JSON 面板或展开/收起入口；重要警告、图片缩放信息和失败等执行结果仍会显示。
- `Enter` / `o` / `Space`：Normal 模式下打开当前用户消息或工具结果中的图片
- 在输入框中单击真实图片占位符可选中整张附件，随后可删除或输入文字替换，按 `Ctrl+Z` 撤销。双击同一占位符可在发送前预览图片。手动输入的占位文字和 PDF 不会打开图片预览。
- 预览中按 `左` / `右` 浏览打开时的图片集合，按 `Esc` 或点击窗口外关闭。从输入框打开的预览会回到同一份草稿，恢复光标并清除选区，可继续输入。图片读取与准备在后台完成；加载失败时可按 `r` 重试，也可关闭后继续编辑。
- 预览中按 `y`（或在支持转发该按键的终端中按 `Cmd+C`）可将当前图片按原始分辨率以 PNG 格式复制到系统剪贴板（JPEG 会应用 EXIF 方向信息；动画 WebP、GIF 与多页 TIFF 复制首帧）。复制后仍保持预览打开。图片来自文件时可按 `p` 复制本地路径，加载失败时该入口仍在。
- 会话中的缩略图在后台加载，预览图长边最多为 1024px。打开全屏查看器时按存储图片的原始分辨率显示；生成缩略图不会改动附件或保存的图片。
- 图片预览需要终端支持全屏图片显示；不支持时会给出简短提示，所选附件仍可继续编辑。

未再使用的图片字节和传输缓存会在约 30–45 秒后释放，尺寸信息继续保留，避免影响布局。Kitty 图片离开视口后会保留短暂的宽限期，随后请求终端释放资源；再次滚回时在后台重新加载。可见图片会继续显示。关闭查看器或切换图片时会释放 Kitty 查看器资源；iTerm2 查看器空闲五分钟后释放重绘数据，下一次重绘时重新准备。附件和保存的原图不受影响。进程内存会在 Go 回收已释放的数据后下降；iTerm2 自行管理终端中的位图内存。

## 复制文本

- 可在转录区和主输入框中用鼠标拖选文字；输入框选区复制保留真实换行和行尾空格，不添加自动折行。`Ctrl+Shift+C` 复制输入框选区。
- `yy` 复制当前聚焦的消息卡片，只含卡片正文，不带 `User:`、`Assistant:`、`Thinking:` 这类标签（卡片本身也不显示它们）；工具卡片会按 Markdown 复制，包含 `# Tool call`、`## Arguments`、`## Result`、`## Diff` 等段落（`edit` 卡片会用 `## old_string` / `## new_string` 展示替换文本，而不是 diff；只有启用时才增加 `## replace_all`）。Done 的拒绝理由会单独放在 `## Rejection reason` 段落中。
- `2yy`、`3yy` 等多卡复制保留每张卡的标签，并用 `---` 分隔，便于当作会话片段整体贴出。
- `Cmd+C`：在会把这个按键转发给 Chord 的 macOS 终端中，复制转录区或主输入框选中的文本；若焦点在权限确认弹窗的输入框，则复制该输入框内容
- `Ctrl+C`：任意 TUI 模式下 2 秒内连按两次退出；弹窗操作使用 `Esc`，该键不用于复制转录区文本

## Headless 模式

`chord headless` 适合：

- bot / gateway 集成
- 自动化脚本驱动
- 无需本地 TUI 的外部控制面接入

协议格式：

- stdin：一行一条 JSON 命令
- stdout：一行一条 JSON 事件

详细说明见 [Headless 集成](./headless_CN.md)。

## 模型编辑工具

Chord 会根据当前模型选择文件编辑工具：gpt-5 及之后主版本家族（`gpt-5`、`gpt-5-mini`、`gpt-5-nano`、`gpt-5-codex`、任意 `gpt-5.*` 名称，以及 `gpt-6.2-astra` 等更高的主版本）和 `codex-auto-review` 使用 `apply_patch`，其余模型默认 `edit`，完整矩阵和依据见 [编辑工具](./edit-tools_CN.md)。在兼容的 Responses 端点上，补丁原生模型还会把 `apply_patch` 以 freeform custom tool 形式发送，而不是 JSON function tool。

模型名或网关的实际表现与推断不符时，可以用 `compat.apply_patch.enabled`（工具面）和 `compat.apply_patch.freeform`（发送形式）按 provider 或模型覆盖。两个键都是三态：省略表示按模型名和端点推断，只需设置要改的那个。字段权威说明见 [配置与认证](./configuration_CN.md)。

## 搜索已提交的输入

在 Insert 模式按 **Ctrl+R**，或执行 `/history`，可以搜索 TUI 中主动提交过的输入，包括仍在等待发送的队列项。默认搜索当前项目的提示词。按 Tab 聚焦项目或类型筛选，再用空格或方向键切换到全部项目、全部输入。上下键和 PageUp/PageDown 选择结果，Ctrl+R 选择下一条。Enter 只替换草稿，不发送；Esc 关闭搜索并保留草稿，Ctrl+C 遵循全局退出行为。Ctrl+U 清空查询，Ctrl+PageUp/PageDown 翻动预览。鼠标点击选择结果，滚轮滚动列表或预览。

历史保留文件引用展开前的原文和折叠粘贴内容；shell 输入回填后恢复 shell 模式。回填会清除当前附件，历史附件需要重新添加；一次撤销可以恢复替换前的草稿和附件。编辑队列项时回填仍保留该项的队列身份。输入框原有上下键历史导航仍只使用当前进程的历史。

执行 `/history clear` 可清除**全部项目**已保存的输入，以及本进程在确认清空前接纳的临时记录。默认选中取消。其他进程尚在队列中的输入仍可能随后写入。删除会话不会删除输入历史。历史保存在用户状态目录中，不会自动提供给模型。

默认记录提示词、斜杠命令和本地 shell 命令，不记录纯附件或程序生成的输入。保存失败不影响发送；提示会区分“仅本进程可检索”和“无法确认已保存”，不会自动重试写入。关闭记录或调整保留量的方法见[输入历史配置](configuration_CN.md#输入历史)。

## 相关文档

- [配置与认证](./configuration_CN.md)
- [权限与安全](./permissions-and-safety_CN.md)
- [编辑工具](./edit-tools_CN.md)
- [扩展与定制](./customization_CN.md)
- [常见问题排查](./troubleshooting_CN.md)
