# 快捷键速查

Chord TUI 的快捷键参考。输入模式与普通模式的操作可通过 `config.yaml` 的 `keymap:` 重新映射；弹窗使用各自提示的按键。

## 模式

TUI 有两种模式：

- **Insert（输入模式）**：输入框聚焦，正在打字
- **Normal（普通模式）**：消息区聚焦，用于浏览、搜索、折叠与滚动

按 `Esc` 从 Insert 切到 Normal；按 `i`（或任意未绑定的可见字符）从 Normal 切回 Insert。agent 正在执行时，Normal 模式下再按一次 `Esc` 会取消当前轮次。

## 速查表

### Insert 模式

| 按键               | 动作                                                                                                |
| ------------------ | --------------------------------------------------------------------------------------------------- |
| `Esc`              | 离开 Insert 模式，进入 Normal 模式                                                                  |
| `Enter`            | 补全当前显示的 slash 命令候选；没有候选时发送消息                                                  |
| `Alt+Enter` | MainAgent：保存为当前任务正常结束后执行的后续任务 |
| `Shift+Enter`      | 输入换行                                                                                            |
| `Ctrl+J`           | 输入换行（终端不传 `Shift+Enter` 时的备选）                                                         |
| `Up`               | 输入框为空时载入上一条用户消息；非空时历史上翻                                                       |
| `Down` / `Ctrl+N`  | 历史下翻                                                                                            |
| `Ctrl+V` / `Alt+V` | 异步读取系统剪贴板中的图片或 PDF，并作为附件添加；终端占用 `Ctrl+V` 时使用 `Alt+V`     |
| `Cmd+V` / 普通粘贴 | 只粘贴文本；终端 paste 事件不会探测剪贴板附件                                          |
| `Ctrl+U`           | 清空输入框和待发送附件                                                                              |
| `Ctrl+Z` | 撤销最近一次输入框编辑，包含文本、内联粘贴与附件 |
| `Alt+←` | 打开最近的压缩前快照，保留输入草稿和光标位置 |
| `PgUp` / `PgDown`  | 不离开 Insert 模式直接向上 / 向下翻页会话记录                                                       |
| `Shift+Tab` | 在主 Agent 与子 Agent 之间切换查看对象，保持角色不变。 |
| `Tab`              | 补全 slash 命令候选或操作打开的 `@` mention 选择器；否则在主 Agent 视图切换角色 |

撤销历史最多保留 64 次编辑，总预算 8 MiB（包括附件字节）。连续输入在 750 ms 内合并；移动光标、粘贴、补全或删除会分开事务。单份快照超过预算时清除撤销历史；携带较大附件时，普通文字编辑也可能无法撤销。因超限无法恢复时，按撤销键会显示容量限制提示。发送消息、切换会话或 Agent、浏览输入历史后不能撤销之前的编辑。选择区在恢复时清除。通过 `insert_undo` 可修改快捷键。

### Normal 模式：退出与元操作

| 按键               | 动作                                              |
| ------------------ | ------------------------------------------------- |
| `i`                | 回到 Insert 模式                                  |
| `q`                | 2 秒内连按两次退出                                |
| `Ctrl+C`           | 任意 TUI 模式下 2 秒内连按两次退出；对话框操作使用 `Esc` |
| `?`                | 切换内置帮助/键位速查浮层                         |
| `Esc`              | （agent 运行中）取消当前轮次；loop 模式下第一次按先退出 loop，再按一次取消当前轮 |
| `Shift+Tab` | 在主 Agent 与子 Agent 之间切换查看对象，保持角色不变。 |

`Shift+Tab` 在输入模式与普通模式中都切换查看对象。`Tab` 在主 Agent 视图切换角色。Insert 模式下，slash 命令补全和打开的 `@` mention 选择器优先处理 Tab；mention 选择器没有候选时，Tab 会关闭它。`Ctrl+X` 停止当前轮次及运行中的子任务，退出循环模式并保留输入草稿。

### Normal 模式：滚动

| 按键                 | 动作                                |
| -------------------- | ----------------------------------- |
| `↓` / `↑`            | 行滚动                              |
| `Ctrl+F` / `PgDown`  | 整页向下                            |
| `Ctrl+B` / `PgUp`    | 整页向上                            |
| `G`                  | 跳到最底                            |
| `gg`                 | 跳到最顶（双键序列）                |

### Normal 模式：消息卡片

| 按键                          | 动作                                                                                |
| ----------------------------- | ----------------------------------------------------------------------------------- |
| `j`                           | 跳到下一条消息卡片                                                                  |
| `k`                           | 跳到上一条消息卡片                                                                  |
| `}` / `{`                     | 跳到下一条 / 上一条用户消息卡片（turn 边界）                                        |
| `)` / `(`                     | 跳到下一条 / 上一条 assistant 卡片                                                  |
| `]` / `[`                     | 跳到与当前卡同类型的下一条 / 上一条卡片                                              |
| `o` / `Enter` / `Space`       | 折叠/展开当前卡片；图片卡片下打开图片                                                      |
| `ee`                          | 编辑当前用户消息（两键序列）；只有它后面还有卡片时才分叉到新会话                   |

结构化跳转（`}`、`)`、`]` 及对应反向键）支持 count 前缀：`3}` 前进三张用户卡，`2(` 后退两张 assistant 卡。跳转会跳过其它所有卡片类型，且永远不会落在错误卡上；方向内没有匹配卡片时视图保持不动。`]` / `[` 以当前聚焦卡的类型为模板，没有聚焦卡时以视口顶部的卡片为模板。

### Normal 模式：浮层

| 按键      | 动作                                                |
| --------- | --------------------------------------------------- |
| `Ctrl+T`  | 打开消息目录（跳转到指定卡片）                      |
| `Ctrl+E`  | 打开错误面板                                        |
| `$`       | 打开 Usage 统计浮层                                 |
| `Alt+←`   | 打开最近的压缩前快照                                 |

输入模式和普通模式都可用 `Alt+←` 打开历史。历史浏览中，`Alt+←` / `Alt+→` 切换到更早／更近的快照，向右越过最新快照返回实时会话，恢复输入草稿和光标位置；实时会话中的 `Alt+→` 保持当前模式的按键行为。搜索框和对话框保留原有编辑按键，详见[压缩历史浏览器](usage_CN.md#压缩历史浏览器)。

默认也接受 `Alt+b` / `Alt+f`：macOS 上的 Ghostty 等终端会把 Option+← / Option+→ 编码为这两个按键。重新绑定会替换该操作的全部默认键，空列表则禁用该操作。

历史浏览隐藏消息输入框，保留侧栏和底部状态栏。按 `Esc` 返回实时会话；搜索时，它会先关闭历史搜索框。状态栏左侧显示对应的 Esc 提示。

### Normal 模式：搜索

| 按键     | 动作                                  |
| -------- | ------------------------------------- |
| `/`      | 开始搜索                              |
| `n`      | 跳到下一个匹配                        |
| `N`      | 跳到上一个匹配                        |

输入搜索词时，`Enter` 确认搜索，`Esc` 取消搜索。搜索词非空时，`Backspace` 正常删除字符；搜索词本来已为空时，`Backspace` 与 `Esc` 一样取消搜索。因此删除最后一个字符后仍停留在搜索模式，再按一次 `Backspace` 才退出，与 Vim 行为一致。

搜索覆盖会话卡片中的可见文本，包括用户与 Assistant 正文、原始与翻译后的思考、工具参数与输出、文件 diff、完成报告、压缩摘要、本地 Shell 输出，以及可见的附件或文件引用标签。命中折叠卡片时，Chord 会先展开，再滚动并高亮对应文字。搜索仍以卡片为单位：每张命中卡片只计一次，并且只高亮当前卡片中的第一个可见匹配。图片像素不会做 OCR 搜索；Markdown 中不会渲染成可见文字的语法符号或隐藏链接目标也无法显示高亮。

搜索同样覆盖超大会话中尚未常驻内存的较早区域。Chord 只会短暂载入冷卡片，确认匹配文字确实可见；验证完成后，屏幕外区域仍保持冷却，直到导航真正需要它。

### 两种模式都有效：Agent / 模型 / 集成

| 按键          | 动作                                                                                                            |
| ------------- | --------------------------------------------------------------------------------------------------------------- |
| `Tab` | 在主 Agent 视图循环切换角色；子 Agent 视图提示先返回主视图 |
| `Ctrl+X` | 停止当前轮次及运行中的子任务，同时退出循环模式，保留草稿与会话 |
| `Ctrl+P`      | 在 Insert 和 Normal 两种模式下都打开模型池选择器                                                   |
| `Ctrl+R`      | Normal 模式：在当前 provider/model 支持的 tier 中循环切换后续模型请求的 service tier；`/tier` slash 补全会预测相同的下一个 tier，没有实际可切换目标时隐藏 |
| `Ctrl+Y`      | 切换 YOLO 模式：解除主 agent 已获授范围内的确认与调用级权限限制；角色能力边界与目录成员资格保持不变                         |
| `Ctrl+O`      | 打开 MCP server 选择器；agent 运行中修改会在下一次模型请求生效                                                |
| `Ctrl+G`      | 导出 diagnostics 包                                                                                             |

### 关于 `Ctrl+O` 与 MCP

`Ctrl+O` 在 Insert 和 Normal 模式下都会打开 MCP server 选择器。Agent 运行中也可以打开它查看 server 状态并切换手动 server；运行中的修改会在下一次模型请求生效。只有配置了 `manual: true` 的 server 才能启用或禁用；详情视图里的登录和重连对所有 server 都可用。

### 鼠标文本选择

对话卡片、composer 输入框以及 Done/Handoff Markdown viewer 使用一致的鼠标选择手势：拖拽选择范围，双击选中当前词，三击选中当前可见行。

### 状态栏

双击状态栏里的工作目录段或会话 ID 复制对应的值；段被截断显示时复制到的仍是完整值。可点的范围就是这一行实际画出来的列，被终端宽度或活动车道挤掉的段不在其中。点击 job 计数 pill 会打开 JOBS 列表浮层。

### 确认弹窗

点击确认弹窗中实际显示的操作项，会执行该操作对应的按键动作。点击正文或空白区域不会执行任何操作。终端没有转发鼠标事件时，仍可使用按键完成确认。

### Content viewer：Done report 与 Handoff plan

Done 确认弹窗和 Handoff plan 选择器中可按 `V` 打开只读 Markdown viewer。Viewer 会保留右侧侧边栏，支持鼠标滚轮滚动，并在状态栏显示 `esc ⇢ close view`。

| 按键 / 鼠标              | 动作                                                                     |
| ------------------------ | ------------------------------------------------------------------------ |
| `Esc` / `q`              | 关闭 viewer，回到之前的 Done 或 Handoff 弹窗                              |
| `j` / `k`、`↓` / `↑`     | 行滚动                                                                   |
| `Ctrl+F` / `Ctrl+B`      | 整页向下 / 向上                                                          |
| `g` / `G`                | 跳到顶部 / 底部                                                          |
| 鼠标拖拽                 | 在 viewer 内选中文本并高亮                                               |
| `Cmd+C` / `Super+C`      | 只复制当前高亮选区                                                       |
| `y`                      | 复制当前高亮选区并取消高亮                                               |
| `yy`                     | 复制完整原始 Markdown 内容                                               |

Handoff plan 的 viewer 顶部会显示 plan 路径，可用同样的选中/复制操作复制。

### 图片查看器

在 Normal 模式下对聚焦的用户消息或工具结果图片卡片按 `Enter`、`o` 或 `Space`（或在输入框双击图片占位符），可打开全屏图片查看器。

| 按键 / 鼠标 | 动作 |
| --- | --- |
| `←` / `→`、`h` / `l` | 切换当前打开消息或输入框中的图片 |
| `y` / `Cmd+C` | 将当前图片以 PNG 格式复制到系统剪贴板 |
| `r` | 重新加载 / 重试当前图片 |
| `Esc` / `q` / `Enter` / `o` / `Space`，或点击外部区域 | 关闭查看器 |

### 问题与选择器

问题自动弹出，与权限确认、完成审批和 Handoff 共用队列。自动弹出不取消计时；开始编辑或导航题目时记录用户活动：必要确认题会重置五分钟无活动计时，允许默认方案题与 optional 题会永久取消计时；变更是否成功以回执为准。

`Tab` 切换自定义输入与选项并保留草稿；`Enter` 提交，`Shift+Enter` / `Ctrl+J` 换行。单选数字直接提交，多选用数字或空格勾选。`Esc` 在选项列表取消该题；有选项的题目在自定义输入中按 `Esc` 返回选项并保留草稿。问题窗口保持打开，直到提交或取消。问题只能被回答或取消，不存在“拒绝回答”这种既不回答又保留必要决策的状态。`PgUp` / `PgDown` 或滚轮浏览长题目；题目滚到头后改为滚动背后的会话记录，滚轮则按指针位置决定滚哪边。

模型池选择器中按 `/` 开始筛选，输入文字后按 `Enter` 直接选择高亮的模型池。编辑筛选时，`Esc` 清空筛选并返回列表；列表中 `Esc` 关闭选择器。技能选择器按 `Enter` 会把命令填入输入框，补充参数并发送后才加载技能。

## 自定义键位

可在 `config.yaml` 中覆盖任意键位：

```yaml
keymap:
  next_block: ["j"]            # 下一条卡片只用 j
  prev_block: ["k"]            # 上一条卡片只用 k
  next_user_block: ["}"]       # } 跳到下一条用户卡（turn 边界）
  prev_user_block: ["{"]       # { 跳到上一条用户卡
  scroll_down: ["down"]        # 仅用方向键做行滚动
  scroll_up: ["up"]
  quit: ["Q"]                  # 退出要求大写 Q（防误触）
  switch_model: ["f2"]         # 选一个没有默认绑定的键
```

### 禁用快捷键与配置继承

将动作设为空列表，即可禁用它的可配置快捷键：

```yaml
keymap:
  insert_undo: []
```

项目配置按动作覆盖全局配置；两层都未设置的动作使用内置默认键位。

| 某一层的声明 | 生效方式 |
| --- | --- |
| 省略动作，或 `keymap: {}` | 继承下层配置 |
| `quit: []` | 禁用可配置的退出快捷键 |
| `quit: ["Q"]` | 整组替换该动作的键位 |
| `quit: null`、单个值，或列表中含无效项 | 忽略整个动作声明，继承下层配置 |
| `keymap: null`、单个值或列表 | 忽略该层整个 `keymap` |

例如，全局设置 `quit: []` 后，项目省略 `quit` 或写入无效声明，退出快捷键仍保持禁用；项目设置 `quit: ["Q"]` 则重新绑定。某个动作无效不会影响其他有效动作。

解绑后的按键仍可用于其他动作或文字输入。固定的 `Ctrl+C`、普通模式中用于取消的 `Esc`，以及弹窗自身的按键继续生效。禁用 `insert_newline` 会清空主输入框的换行键，多行粘贴和对话框编辑不受影响。帮助和欢迎提示会省略未绑定的动作。如果禁用了所需的发送或模式切换快捷键，请修改配置并重新启动来恢复。

### 键名与配置诊断

每个动作使用字符串列表。数字键要加引号，如 `"1"`；YAML 数字、布尔值和 null 都不能作为列表元素。键名可以是 `enter`、`esc`、`space`、`pgup`、`f1` 至 `f63` 等命名键，也可以是一个可打印字符或一个 Unicode 字素（如带组合重音的字符、emoji）。键名区分大小写，`g` 和 `G` 不同；`escape`、`return`、`f01`、`gg` 都不是有效键名。

修饰键支持 `ctrl`、`alt`、`shift`、`meta`、`hyper`、`super`，每种最多出现一次。Chord 会按上述顺序规范化，例如把 `shift+ctrl+left` 转成 `ctrl+shift+left`。`+` 和 `ctrl++` 均有效。单个空格会转成 `space`，规范化后相同的键名会去重。Chord 不会删除多余空白，也不会把 `shift+a` 改为 `A`；`ctrl+i` 与 `tab`、`ctrl+m` 与 `enter` 分别保留。

`scroll_to_top_seq` 和 `fork_session` 的列表表示两次按键中每次可用的键。例如 `["f1"]` 表示按两次 F1，`["g", "h"]` 表示两次都可任选 g 或 h。不要把 `"gg"` 写成一个键名。

启动提示和 `chord doctor config` 会报告未知动作、类型错误及无效键名，指出文件、行号和字段路径。动作声明被忽略时，报告还会显示最终绑定（或 `disabled`，表示未绑定）及其来源。按报告位置修正配置后重新启动即可。

Chord 会检测部分确定的遮蔽：固定 `ctrl+c` 和 `super+c` 先于可配置动作；输入模式中停止操作先于撤销；普通模式中停止操作先于切换角色（排除固定入口 `ctrl+m`）。这些告警不会改动绑定。检测未覆盖所有上下文、序列、补全、选区和弹窗；没有告警不代表快捷键一定可达，键名合法也不代表终端一定能发送。

### 终端兼容性注意事项

自定义键位只有在终端模拟器、操作系统，以及 tmux 等中间层把该按键序列转发给 Chord 时才会生效。优先选择 Normal 模式下的普通可打印键，或没有强终端语义的简单 `ctrl+字母` 组合。

macOS 上的 `Cmd+V` 经常会先被终端或外层封装处理。Chord 会把转发进来的 `super+v` 和终端 paste 事件都按纯文本处理；如需读取系统剪贴板中的图片或 PDF，请使用 `Ctrl+V` 或 `Alt+V`（`insert_attach_clipboard` action）。Windows Terminal 默认把 `Ctrl+V` 用于文本粘贴，因此 Windows 以及由其承载的 WSL 会话应使用 `Alt+V`。在 cmux 中，图片剪贴板的 `Cmd+V` 仍可能被 cmux/Ghostty 粘贴层转换成临时文件路径；Chord 会把该路径当作普通粘贴文本。

除非你已经在自己的终端环境里验证过，否则不建议把这些组合设为默认/自定义快捷键：

- macOS 上的其他 `alt+字母` / Option 组合：Ghostty 等终端可能把 Option 用于字符输入、菜单快捷键或应用级 keybind，请在所用终端中验证自定义组合。`Alt+V` 主要作为 Windows Terminal/WSL 的附件粘贴备用键。
- `ctrl+i`、`ctrl+m`、`ctrl+[`：传统终端会分别把它们编码成和 `Tab`、`Enter`、`Esc` 相同的输入。
- `ctrl+s` 和 `ctrl+q`：可能被软件流控截获。
- `ctrl+c`、`ctrl+z`、`ctrl+\\`：在终端里有中断/挂起等信号语义。
- 功能键或 `ctrl+shift+...` 组合：在不同终端、键盘布局、SSH 和 tmux 中支持不一致。

如果某个自定义键位不生效，先运行 `chord doctor config` 检查配置。有可用的帮助键时，用该键（默认在普通模式按 `?`）查看实际绑定，再用 `showkey`、`cat` 或终端自带的 key-event inspector 检查该按键是否真的传到了终端应用。

action 名就是 `config.yaml` 里可设置的 lower snake_case 标识符，下方速查表列出 Chord 自带的全部 action。键名沿用 Bubble Tea `tea.KeyMsg.String()` 的写法，如 `"esc"`、`"enter"`、`"shift+enter"`、`"ctrl+p"`、`"ctrl+shift+left"`、`"j"`、`"down"`、`"space"`、`" "`。

### Action 名速查

这里的 action 名是 `config.yaml` 里（`keymap:`）用的名称。

| Action                     | 默认值                            |
| -------------------------- | --------------------------------- |
| `insert_escape`            | `["esc"]`                         |
| `insert_submit`            | `["enter"]`                       |
| `insert_newline`           | `["shift+enter", "ctrl+j"]`       |
| `insert_history_search` | `["ctrl+r"]` |
| `insert_history_up`        | `["up"]`                           |
| `insert_history_down`      | `["down", "ctrl+n"]`              |
| `insert_attach_clipboard`  | `["ctrl+v", "alt+v"]`（附加剪贴板图片或 PDF） |
| `insert_attach_file`       | `[]`                               |
| `insert_clear_input`       | `["ctrl+u"]`                      |
| `insert_undo` | `["ctrl+z"]` |
| `insert_page_up`           | `["pgup"]`（翻页会话记录）        |
| `insert_page_down`         | `["pgdown"]`（翻页会话记录）      |
| `enter_insert`             | `["i"]`                           |
| `quit`                     | `["q"]`                           |
| `help_toggle`              | `["?"]`                           |
| `scroll_down`              | `["down"]`                        |
| `scroll_up`                | `["up"]`                          |
| `full_page_down`           | `["ctrl+f", "pgdown"]`           |
| `full_page_up`             | `["ctrl+b", "pgup"]`             |
| `scroll_to_bottom`         | `["G"]`                           |
| `scroll_to_top_seq`        | `["g"]`（`gg` 序列的首键）        |
| `next_block`               | `["j"]`                           |
| `prev_block`               | `["k"]`                           |
| `next_user_block`          | `["}"]`                           |
| `prev_user_block`          | `["{"]`                           |
| `next_assistant_block`     | `[")"]`                           |
| `prev_assistant_block`     | `["("]`                           |
| `next_same_type_block`     | `["]"]`                           |
| `prev_same_type_block`     | `["["]`                           |
| `toggle_collapse`          | `["o", "enter", "space"]`         |
| `fork_session`             | `["e"]`                           |
| `directory`                | `["ctrl+t"]`                      |
| `usage_stats`              | `["$"]`                           |
| `error_panel`              | `["ctrl+e"]`                      |
| `search_start`             | `["/"]`                           |
| `search_next`              | `["n"]`                           |
| `search_prev`              | `["N"]`                           |
| `switch_agent` | `["shift+tab"]` |
| `switch_role` | `["tab"]` |
| `stop` | `["ctrl+x"]` |
| `background_jobs` | `["ctrl+j"]` |
| `switch_model`             | `["ctrl+p"]`                      |
| `service_tier`             | `["ctrl+r"]`                      |
| `yolo`                     | `["ctrl+y"]`                      |
| `mcp`                      | `["ctrl+o"]`                      |
| `diagnostics`              | `["ctrl+g"]`                      |
| `compaction_history`       | `["alt+left", "alt+b"]`（输入模式或普通模式打开历史，或查看更早快照） |
| `compaction_history_next`  | `["alt+right", "alt+f"]`（查看更近快照，再返回实时会话） |

只有你列出的 action 会被覆盖，其余仍按上表默认值生效。

## 运行时查看当前键位

普通模式按已配置的帮助键（默认 `?`）唤出内置快捷键浮层，里面显示的是当前实际生效的键位，修改 `keymap` 后尤其有用。

## 相关

- [使用指南](./usage_CN.md)：键位对应的工作流上下文
- [配置与认证](./configuration_CN.md)：完整 `config.yaml` schema
- [扩展与定制](./customization_CN.md)：agents、hooks、skills、MCP、LSP

## 输入历史搜索

Insert 模式的 `Ctrl+R` 打开输入历史搜索；Normal 模式保留速度切换。可通过 `keymap.insert_history_search` 自定义搜索入口。搜索内 `Ctrl+R` 选择下一条，`Enter` 回填但不发送，`Esc` 关闭，`Ctrl+C` 遵循全局退出行为，`Ctrl+U` 清空查询，`Tab` / `Shift+Tab` 切换查询与筛选控件，`Ctrl+PageUp` / `Ctrl+PageDown` 翻动预览。
