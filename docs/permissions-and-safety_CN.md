# 权限与安全

<!-- description: Chord 如何决定哪些操作不必询问：allow / ask / deny 规则、YOLO 模式、shell 风险与凭据存放位置。 -->

Chord 是一个可读取文件、修改文件、执行命令并调用外部工具的 coding agent。执行前请检查审批内容；权限规则是风险控制，不是操作系统级沙箱。

## 本页怎么读

- **规则如何判定**：[核心原则](#核心原则)、[权限模型](#权限模型)。
- **放行命令之前**：[Shell 与 shell 风险](#shell-与-shell-风险)：`shell` 是你能授予的最大能力。
- **放行写文件之前**：[文件修改风险](#文件修改风险)。
- **凭据与对外接口**：[凭据与配置](#凭据与配置)、[Headless 模式安全边界](#headless-模式安全边界)、[网络与外部集成](#网络与外部集成)。

## 核心原则

- 默认把高风险能力设为 `ask`
- 对明显危险或不需要的能力使用 `deny`
- 仅对低风险、可预期的动作使用 `allow`
- 把 API keys 放在 `auth.yaml` 或环境变量里，不要写进项目文件

## 权限模型

### 规则语法与判定优先级

常见权限状态：

- `allow`：自动允许调用。
- `ask`：执行前要求确认。
- `deny`：拒绝调用。其中 pattern 为 `*` 的通配 `deny`（包含 `tool: deny` 简写）还会将该工具从模型的可用列表中整体移除，模型不会看到它的 schema；带具体 pattern 的 `deny` 则仅拦截匹配的调用，工具本身仍可见。

规则按工具名匹配（内置工具名清单见[内置工具](./tools_CN.md)）：

- **匹配与覆盖顺序**：是否移除工具由**最后一条匹配该工具名**的规则决定，且仅当该规则自身的 pattern 是通配 `*` 时才会移除。因此通配兜底应写在前面，具体放行规则写在后面。两个控制工具不受通配 deny 约束（`compact_context` 与 `done`），`edit` / `apply_patch` 家族的两个格式共享同一条拒绝规则；详见[特殊权限语义](#特殊权限语义)。
- **规则匹配维度**：`shell` 规则匹配整条命令文本；`delete` / `write` 规则匹配归一化后的文件路径。为某个路径配置 `delete: allow`，不会放行 shell 里针对该路径执行的 `rm` 命令。拼写不存在的工具名会导致规则无法命中。

### 在 TUI 中审批确认

工具调用触发 `ask` 规则时，终端会弹出确认对话框：

- **查看触发规则**：请求携带命中规则时，确认框会在参数摘要下方显示 `Rules requiring approval (N)`，列出工具与规则（例如 `shell: "rm *" → ask`）。部分审批路径不提供这份列表；无论是否显示，都应核对工具和参数。
- **编辑参数（`E`）**：按 `E` 可打开 JSON 参数编辑器；修改并提交后，将按编辑后的参数放行本次调用。
- **保存规则（`M`）**：按 `M` 选择后续调用可复用的规则，再按 `Enter` 保存并允许本次调用。这里选择的是要保存的规则，与触发本次询问的规则列表分开。

`delete` 的父目录规则按覆盖本次目标的数量排序。全局 `*` 始终可选；只有本次全部目标都在仓库内时，才提供仓库范围的 `**`。这两个宽范围选项都不会默认选中。

`shell` 提供命令前缀、命令词和全局规则。`rm -rf *` 这类带选项的前缀会标为宽泛规则，允许任意匹配路径，范围不限于本次请求中的目标。`*` 可以匹配空格和后续参数，无法把每个路径参数都限制在某个目录。要填写精确的命令 pattern，在规则选择器中按 `E`。

权限可在 Agent 配置中定义。推荐从下面这套个人开发模板开始，再按项目风险收紧或放宽：

```yaml
permission:
  "*": allow
  handoff: deny
  delegate: deny
  delete: ask
  web_fetch:
    "localhost:8000": ask
    "169.254.0.0/16": deny
    "10.0.0.0/8": deny
    "192.168.0.0/16": deny
  shell:
    "sudo *": ask
    "rm *": ask
    "rmdir *": ask
    "mv *": ask
    "dd *": ask
    "truncate *": ask
    "shred *": ask
    "git add *": ask
    "git checkout *": ask
    "git clean *": ask
    "git commit *": ask
    "git push *": ask
    "git reset *": ask
    "git restore *": ask
    "git tag *": ask
```

这套配置的含义：默认允许大多数工具；禁用 `handoff` 与 `delegate`；删除文件、选定的 WebFetch URL pattern、以及常见高风险 shell/git 命令需要确认。权限规则按「最后匹配优先」生效，因此 `web_fetch` 和 `shell` 下更具体的规则会覆盖顶层 `"*": allow`。适合单人、可信工作区；共享仓库、团队服务或自动化 headless 部署应进一步收紧。本页以 `"*": allow` 作为可信工作区基线；若想改用最小授权基线，[配置：Agent 配置](./configuration_CN.md#agent-配置)中的 `builder` agent 从 `"*": deny` 起步，只对角色确需的工具逐项放开。

权限匹配会看工具调用与会话所在的仓库。`shell` 只匹配命令字符串，`workdir` 参数不参与。文件类工具（`read`、`write`、`edit`、`apply_patch`、`delete`、`view_image`）的目标路径会先归一化，再与规则匹配：位于当前仓库任一 checkout 内的路径按仓库相对形式匹配（如 `src/main.go`），因此 `foo.go`、`./foo.go`、`internal/../foo.go` 以及同一文件的绝对拼写都会命中同一条规则，也与当前位于哪个 checkout 或子目录无关；各 checkout 之外的路径保持绝对形式。无法识别仓库时（普通目录，或没有 `git` 二进制），由会话工作目录顶替仓库的位置。

归一化先展开 `~`、按工具工作目录补全相对路径，并整理 `.` / `..`。整理后的路径已经落在某个检出目录内时，Chord 会保留它的仓库相对拼写：即使 `alias` 指向别处，`alias/sample.go` 仍按 `alias/sample.go` 匹配。只有原路径未命中任何检出目录时，才会尝试解析符号链接，将路径映回某个检出目录；仍在仓库外就保留原有绝对拼写。规则不会沿链接链逐个检查目标。

文件类规则的生效范围由写法决定：

- `*` 匹配一切路径拼写，表示「任意路径」。
- 相对写法（`**`、`src/**`、`tmp/*`）只匹配归一化后的相对路径，即上面作用域内的路径。`**` 表示「仓库内任意路径」，覆盖所有 checkout；无法识别仓库时表示「工作目录下任意路径」。`./**` 也按同一语义处理。
- 绝对写法（`/Users/me/other/**`、`~/other/**`、`/**`）只匹配各 checkout 之外的路径。`/**` 表示「所有绝对路径」，和 `**` 合起来覆盖的范围相当于 `*`。Windows 上 home 相对写法两种分隔符都可以用（`~\other\**` 或 `~/other/**`）。
- 绝对写法不会命中仓库内的文件；要限制仓库内路径，请改用相对写法。

下面这套配置允许删除仓库内和系统临时目录下的任意文件，而 `.git`、`.chord` 以及任何 `AGENTS.md` 仍需确认：

```yaml
permission:
  delete:
    "*": ask
    "**": allow
    "/tmp/*": allow
    "/private/tmp/*": allow
    ".git": ask
    ".git/*": ask
    "**/.git": ask
    "**/.git/*": ask
    ".chord": ask
    ".chord/*": ask
    "**/.chord": ask
    "**/.chord/*": ask
    "AGENTS.md": ask
    "**/AGENTS.md": ask
```

权限规则按「最后匹配优先」生效，因此宽泛的 `**` 放行写在前面，后面更窄的规则把受保护路径收回确认。仓库外的路径保留调用方使用的拼写，所以 `/tmp/*` 与 `/private/tmp/*` 都要列出：macOS 上 `/tmp` 是指向 `/private/tmp` 的符号链接，只有拼写一致的那条规则才会命中。

`shell` 规则只约束提交的命令字符串，并不是文件系统沙箱。放行的命令仍可在内部 `cd` 到别处、调用其他程序或操作绝对路径。审批策略应使用尽量窄的 shell pattern；若要真正限制文件系统范围，还需使用操作系统级沙箱。

### WebFetch 目标匹配

`web_fetch` 的规则 pattern 按网络语义匹配主机，形如 `host[:port]`：

- **host（主机）**：域名（`example.com`）、域名通配（`*.internal`、`*`）、单个 IP（`127.0.0.1`、`::1`），或 CIDR 网段（`10.0.0.0/8`、`169.254.0.0/16`、`fd00::/8`）。IPv6 地址或 IPv6 CIDR 指定端口时需要方括号，例如 `[fd00::/8]:443`。
- **port（端口）**：省略或写 `*` 表示任意；可以是单个端口（`8080`）或范围（`8000-9000`）。请求 URL 未写端口时按其协议取默认（http→80、https→443）。
- 不支持 scheme（协议）和 path（路径）pattern。

```yaml
web_fetch:
  "*": allow                  # 默认放行一切
  "0.0.0.0/8": deny
  "10.0.0.0/8": deny
  "127.0.0.0/8": deny
  "169.254.0.0/16": deny      # 云元数据 endpoint
  "192.168.0.0/16": deny
  "*:8000-9000": ask         # 任意主机的这些端口需确认
  "*.internal": deny         # 内网域名
```

Chord 在**请求发出之前**匹配模型给出的 URL，并在跟随每次 HTTP 重定向前重新检查目标 URL。重定向目标必须命中 `allow`；命中 `ask` 时会停止获取，除非 YOLO 放宽了该规则。重定向 URL 直接使用 IP 地址时，IP/CIDR 规则会拦截匹配的地址。Chord 不按解析后的连接 IP 复检，因此域名解析到内网地址时仍可能通过域名规则。请把这类规则视为意图层面的管控，而非网络沙箱。

### 特殊权限语义

大多数工具都按上面的 `allow` / `ask` / `deny` 字面含义执行，但少数编排工具有意带有额外联动，使权限设置与 Chord 能安全运行的工作流保持一致：

- `edit` 和 `apply_patch` 属于同一个文件编辑工具族，只是面向模型暴露的编辑格式不同（`patch` 作为 `apply_patch` 的旧别名仍被接受）。另一个编辑器没有同名显式规则时，一个编辑器的规则会作用到另一个编辑器。这也包括 `deny`：`*: allow` 后面配置 `edit: deny` 会同时禁用 `edit` 和 `apply_patch`，因为 `apply_patch` 继承了编辑工具族的拒绝规则。如果需要两个格式有不同行为，请同时配置 `edit` 和 `apply_patch`。例如 `edit: allow` 加 `apply_patch: deny` 会禁用 `apply_patch` 但保留 `edit`，GPT/o 系列模型会退回使用 `edit`；反过来，`apply_patch: allow` 加 `edit: deny` 会让默认偏好 `edit` 的非 GPT 模型退回使用 `apply_patch`。
- `apply_patch` 还会对同一个补丁内的路径同时考虑 `write` 与 `delete`：新增或修改的文件额外与指名 `write` 的规则比对，删除的文件和移动的源路径额外与指名 `delete` 的规则比对。这些规则只能让判定更严格（`deny` > `ask` > `allow`），`"*": allow` 这类通配默认值不参与；因此 `delete: deny` 不会被「用补丁删文件」绕过。
- `present` 不交付文件所属 checkout 中 `.chord/` 目录下的文件。这棵树是私有工作状态——任务笔记、计划、记忆记录、skills、项目配置——通配 `allow` 不应把它们变成面向用户的交付卡片。位于某个已知 checkout 内的文件按它在那个 checkout 根下的路径判定，而不是按发起交付的 Agent 的工作目录：自身位于 `.chord` 之下的链接 worktree（`worktree.root: .chord/worktrees`）照常交付普通文件——主 Agent 代为交付时也一样——而它自己的 `.chord` 和其他工作区的 `.chord` 仍然受保护。如果确实要交付其中某个文件，需要在 `present` 规则里点名它的路径：只由通配符和分隔符组成的模式（`"*"`、`"./*"`、`"**/*"`）没有点名任何路径，无法解除这个默认拒绝，正如工具名为 `"*"` 的模式会被跳过一样。多条 `present` 规则都能匹配时，最后一条生效：

  ```yaml
  permission:
    "*": allow
    present:
      ".chord/plans/*": allow
  ```

  这条放行只覆盖它匹配到的路径，因此可以只放行计划目录，而不会连带交付任务笔记。该检查按 `.chord` 段名大小写敏感匹配，是意图门禁而非保密边界。
- `handoff` 和 `done` 会被当作控制 gate。设为 `deny` 会隐藏或禁用对应工作流；设为 `allow` 或 `ask` 都会让工作流可用，真正交接 / 完成时 Chord 仍可能显示本地确认（例如 loop 的 `done` 确认）。也就是说，`ask` 不是这两个工具的「更强工作流模式」，它主要表示工具保持可见 / 可用，同时保留 Chord 内建确认 gate。这个取舍可以避免模型看到一个可用控制工具却最终无法完成，同时仍防止静默切换角色或过早退出 loop。
- `done` 是 loop 工作流的退出信号：Chord **只在 loop 运行期间**挂载它；规则拒绝 `done` 时 `/loop on` 会被拒绝并给出 toast，因此 `done: deny` 等于把 loop 的终止权保留给用户。详见[使用指南：持续执行模式](./usage_CN.md#loop持续执行模式)。
- `delegate` 会匹配调用参数中的 `agent_type`，因此每个角色都可以只允许委派给指定的 SubAgent 定义。例如，下面按声明顺序先拒绝所有目标，再允许 `reviewer`，并要求委派给 `tester` 前先确认：

  ```yaml
  permission:
    delegate:
      "*": deny
      reviewer: allow
      tester: ask
  ```

  pattern 支持 glob，因此 `rev*` 可以覆盖所有名字以 `rev` 开头的目标。Delegate 工具 schema 是 SubAgent 名称与描述进入模型上下文的唯一位置：它的 `agent_type` enum 与描述只列出本角色可用的目标，因此被拒绝的目标对模型不可见；即使调用里强行写上了被拒绝的目标，也会在启动 worker 之前被拒绝。如果所有已配置的 SubAgent 目标都被拒绝，Delegate 会被隐藏。
- `delegate` 也控制一组委派工作流。如果有效的通配 `deny` 将它整体禁用，Chord 还会禁用通过 `cancel` 取消 SubAgent、从 SubAgent 中隐藏嵌套的 `delegate` / `cancel`，并把 SubAgent 的 `notify` 限制为只通知自己的 owner，而不是任意指定目标。原因是取消或定向通知其他委派任务本身属于管理 delegated workstreams；如果禁用委派却允许这些片段，会形成一个不完整但仍可干扰委派工作的控制面。
- 因此 `cancel` 依赖 `delegate`：即使配置了 `cancel: allow`，只要 `delegate` 被禁用，`cancel` 仍会被拒绝。若希望某个角色能取消委派工作，需要同时启用 `delegate` 和 `cancel`。
- `workflow` 的 `action: "cancel"` 与取消普通委派任务一样，也检查 `cancel` 规则。只要 `workflow` 或 `cancel` 判定为拒绝，就不会停止节点；两者都不拒绝但至少一个要求审批时，按普通确认策略处理。`cancel` 规则不影响其他工作流动作。
- `question: ask` 会被归一化为 `allow`。`question` 工具本身就是向用户提出结构化问题并等待回答；如果在提问前再加一次权限确认，只会产生重复弹窗，并不能降低最终决策风险。
- 有两个控制工具不受纯通配规则约束，因为让它们变得可用的那个开关本身就是授权：`compact_context` 和 `done`。allowlist 角色的 `"*": deny` 既不会隐藏它们，也不会拦截其调用，否则用户启用了模型驱动压缩或开启了 loop，却发现毫无反应。只有**指名**该工具的规则才能覆盖这个默认：`deny` 移除工具，`ask` 保留工具但每次调用需确认，`allow` 与默认一致。像 `compact_*` 这样的窄匹配算指名，写成带参数形式的规则也算：这两个工具都不接受用于权限匹配的参数。它们也都没有对外副作用：一个收缩上下文，一个结束 loop，通配规则在这里没有可保护的能力。
- YOLO 保持配置授予角色的能力范围。主代理的 `ask` 判定不再弹确认框，直接放行。只有工具的有效全范围规则为 `allow` 或 `ask` 时，才解除调用级 `deny`：例如，`shell: allow` 允许 YOLO 解除后面的 `"rm *": deny`。`"git *": allow` 这类窄范围授权不会授予范围之外的能力，只有拒绝规则的配置也不会产生授权。默认拒绝和白名单边界继续生效，工具名通配符及 `edit`/`apply_patch` 继承沿用普通权限检查的规则。只读角色仍然只读；需要更多能力时，修改角色规则或切换角色。关闭 YOLO 即恢复配置中的判定。切换不改变系统提示词、工具描述、参数定义或可见性，也不重建请求前缀。
  - 目录成员资格不随开关变化：指名 delegate agent 类型或 skill 的 scoped deny 照常拒绝，delegate 与 skill 目录始终与配置一致。`handoff`、`delegate`、`cancel` 与关闭时一样按配置的规则判定：`allow` 照常放行，通配 `deny` 默认与关闭时判定一致，`ask` 与所有 ask 一样不弹确认框、直接放行。所以 YOLO 不会授予规则之外的新编排能力：`builder` 这类单 agent 角色在 YOLO 开启时仍然是单 agent，是因为它自己的规则 deny 了 `handoff` 和 `delegate`。
  - `done` 保持专门语义：`deny` 仍然移除 loop 出口，`done` 上的显式 `ask` 本来就不弹确认框，loop 完成确认是 YOLO 不触及的独立流程。`compact_context` 走普通 ask 的处理：YOLO 开启期间显式 `ask` 与所有 ask 一样直接放行，`deny` 仍然移除工具或工作流。
  - SubAgent 始终按自己的完整规则集判定，只在执行时继承该模式：YOLO 开启期间，它们需要 `ask` 的调用不再弹共享确认框、直接放行；`deny` 依然拒绝（只读 worker 的 `write: deny` 仍然生效）。关闭 YOLO 后，SubAgent 的后续调用立即恢复确认。与主 agent 的这种不对称是有意为之：SubAgent 的规则集是父角色交给它的委派契约，YOLO 可以去掉 worker 的确认，但不能放宽它被委派时的范围。

> 权限属于 Agent 级配置，不是简单的全局开关。

对于 `shell`，像 `"git *": allow` 这样的具体 `allow` pattern 不会自动放行这类命令：含未引用 shell 分隔符（`;`、`&&`、`||`、`|`、`&` 或换行）、含命令替换（`$(...)` 或反引号，双引号里的也算）、含进程替换（`<(...)` 或 `>(...)`，同样会起子进程）、含环境变量赋值或声明（`PATH=...`、`LD_PRELOAD=...` 等任意变量，以及 `export` / `declare` / `local` 的同类写法，不管写在命令前面还是单独成行），以及引号解析不出来（引号没闭合、结尾是反斜杠）。这类调用会继续匹配后续规则，通常回到 `ask` 或 `deny`。单引号里或反斜杠转义后的分隔符只是字面量，仍会命中窄规则。这只是安全兜底，不是 shell 沙箱；`shell: allow` 或 `shell: { "*": allow }` 这类宽泛规则只应给完全可信的角色使用。

但一条针对具体命令的 `allow` 会覆盖该命令的全部能力，包括输出重定向。若放行了 `echo *`，那么 `echo secret > ~/.bashrc`、`echo x >> file`、`data > /dev/tcp/host/port` 都会被允许：重定向目标和命令文本属于同一条 shell 命令，而非独立的工具调用，因此不会被单独匹配或管控。环境变量赋值前缀则不同：`LD_PRELOAD=./x.so echo hi` 会按 `LD_PRELOAD=... echo hi` 整段文本匹配，因此不会借 `echo *` 放行，而是继续匹配后续规则。按命令本身文本写的规则仍然决定结果：赋值让窄 `allow` 匹配不上时，既不会把被拒绝的命令挤到更宽的规则里，也不会让窄 `ask` 落到更宽的 `allow` 上。同一道理适用于路径：`rm -rf /tmp/scratch/*` 并不会把授权限制在 `/tmp/scratch` 里面。规则匹配的是整条命令文本，`*` 会吃掉空格和它后面的全部参数，所以 `rm -rf /tmp/scratch/x AGENTS.md` 也一并放行。要按路径授权，就写在 `delete`、`write` 这些文件工具的规则里，它们会先把路径归一化再去匹配。只有能接受某命令的最坏情况（如通过重定向任意写文件），才给它命令级 `allow`；否则保持 `ask`。

### 只读 shell 命令（只影响并行，不影响权限）

有些 shell 命令能证明只读，Chord 会让它们和其他只读工具并行，而不是一个个串行。判定偏保守：拿不准就按非只读处理。管道和 `&&` / `||` / `;` 只有两侧都只读才算只读；`command` / `nice` 只剥一层；重定向里除了 `<`、`<<<` 和 `2>&1` 这类描述符复制，其余一律按写处理。不认识的 flag 直接判否，新版本工具加了写选项也不会漏放行。`rg` 只有带 `--no-config` 才算只读：否则 `RIPGREP_CONFIG_PATH` 可以加上 `--pre`，去跑外部命令。会被 shell 改写的词同样判否：glob 展开（`*`、`?`、`[`）、反斜杠的转义消除、brace 展开（`{...}`）、以及执行前会解码转义的 `$'...'`——它们都跑在 flag 解析前面，能把看起来人畜无害的操作数变成 flag（目录里有个叫 `-o` 的文件，`sort *` 就会变成 `sort -o ...`）。这些字符写在引号里只是字面量，不受影响。

这个判定只管并行，不管权限：你写的 `ask` / `deny` 照样优先，只读命令该确认还是会确认。只读命令偶尔还是串行，那是判定在保守起见，不是 bug。但如果你看到写操作被拿去并行，那就是 bug，把完整命令串报上来。

## Shell 与 shell 风险

`shell` 能执行系统命令，应格外谨慎。无论是前台运行还是作为后台 job，`shell` 都是刻意设计的非交互工具：Chord 不会把模型可控的 stdin 接入子进程；Unix 子进程会在没有 controlling TTY 的环境中运行；高置信的交互式命令会在执行前被拒绝。普通 stdin 读取（如 shell `read`/`select`）会看到 EOF，而不是等待模型输入；如果命令需要输入，请通过 pipe、here-doc、文件或参数显式提供。登录向导、终端编辑器、pager / 全屏 TUI、密码提示、以及需要 `/dev/tty` 的命令，应在真实终端中手动执行，或改写为显式提供输入/参数的非交互命令。

`shell`（前台或后台 job）的平台说明：

- 在 Unix 上，Chord 会把子进程放到新的 session 中，并在超时/取消时按进程组清理。
- 在 Windows 上，Chord 仍然保持 `shell`（前台命令与后台 job）非交互，但这里没有与 Unix `setsid` / 进程组控制完全等价的路径；超时/取消时会退回到直接终止进程，对后代进程的清理可能不如 Unix 完整。

常见改写方式：

- 用 `git commit -m "message"` 或 `git commit -F file` 代替会打开编辑器的 `git commit`
- amend 时如果要保留现有提交信息，使用明确不会打开编辑器的形式，如 `git commit --amend --no-edit` 或 `git commit --amend -C HEAD`
- 避免在 `shell` 中运行交互式 Git patch 流程（`git add -p`、`git commit -p`、`git stash -p`）；改为显式指定 pathspec，或在真实终端中手动执行
- 容器命令不要分配 TTY（如 `docker exec -it`、`docker run -t`、`podman run -t`、`kubectl exec -it`），除非你是在真实终端中手动运行
- 用 `npm init -y` / `--yes`，或显式提供所有必要选项
- 需要 sudo 非交互失败时用 `sudo -n`，避免等待密码提示
- 命令确实支持非交互 stdin 时，用 pipe 或 here-doc 显式提供输入

建议：

- 默认把文件删除、批量改写、网络下载、数据库操作保留为 `ask` 或 `deny`
- 如需管控本地/内网服务或敏感 endpoint，使用 `web_fetch` pattern：按主机/端口（`web_fetch: { "localhost:8000": ask }`）或按地址段（`web_fetch: { "169.254.0.0/16": deny, "*:8000-9000": ask }`）
- 仅对少量可预期的开发命令设置 `allow`
- 不要把权限匹配理解为安全沙箱

**重要**：Chord 的权限匹配是产品层面的风险控制，不是操作系统级隔离或安全沙箱。

## 文件修改风险

文件工具会直接操作工作区，不是预演。重要仓库应配合 Git 使用，生产配置、部署脚本和密钥文件建议保持 `ask`。

### 哪些操作会改文件

| 操作 | 影响 |
| --- | --- |
| `write` | 创建文件，或整体替换已有普通文件。 |
| `edit` / `apply_patch` | 修改局部内容；补丁还可新增、移动和删除文件。独立文件组可能部分成功，重试前先看已应用的修改。 |
| `delete` | 删除文件，不要求模型先完整读取。删除符号链接只移除链接，不删除目标；`write` 拒绝跟随符号链接。 |
| `read` / `view_image` / `grep` | 不修改文件，但读取的内容会进入对话上下文并发送给模型，请避免引导模型读取包含敏感密钥或隐私数据的文件。 |

在 Unix 上，`write` 和 `edit` 会拒绝路径最后一段的符号链接；`apply_patch` 也会拒绝符号链接文件目标。这些针对文件目标的检查不会拒绝父目录中的符号链接。

### 写入前的检查与备份

- **整体覆盖**：`write` 不会仅因模型没读过当前版本而拒绝。未读取、读取不完整或文件后来有变化时，会尝试备份旧内容并在结果中给出位置。内容与模型最近一次写入或编辑的结果一致时，不另做备份。
- **无法读取旧内容**：写入仍可能继续，但无法备份，结果只会提示风险。新文件不需要旧版本备份。
- **局部编辑**：`edit` 和 `apply_patch` 会核对当前文件的定位内容。即使文件有变化，只要定位仍有效，也可能在警告后继续修改，并尽力备份有风险的非空旧内容。
- **删除文件**：模型尚未观察到文件当前内容时，会尝试备份确切的磁盘字节，包括空文件；不会跟随符号链接备份目标。

备份最多每个路径 10 份、每个会话 200 份，单文件上限 10 MiB，会话总上限 50 MiB。局部编辑的备份超限或失败不会阻止修改，且失败可能只记入日志。**不要把会话备份当作可靠的版本管理；清理会话也会删除这些备份。**

### 文件读取限制

按路径读取的工具拒绝 `/dev/stdin`、`/dev/stdout`、`/dev/stderr` 等受限设备路径。本地文本工具优先使用 UTF-8 或带 BOM 的 Unicode，也对 GB18030、Big5、Shift-JIS 等编码提供有限支持；无法明确识别或不支持的编码会报错。`web_fetch` 按 HTTP 响应声明的字符集解码。

## 凭据与配置

- API keys 建议放在 `~/.config/chord/auth.yaml`
- 也可通过环境变量引用
- 不要将真实密钥写入示例配置、脚本或项目仓库
- 为 `auth.yaml` 设置严格权限，如 `chmod 600 ~/.config/chord/auth.yaml`

## 项目配置信任

项目级配置与能力声明——`.chord/config.yaml`、agent 定义、命令、skill 和保存的 workflow——都是仓库内容，不是用户设置。Chord 会把它们与「不应用项目层时生效的配置」比较，只有当改动会启动进程、把请求或凭据发往项目指定的目的地，或让角色不经确认就执行操作时才要求确认：包括 MCP server、hooks、LSP server、新增或改向的 provider、代理改动、启用自动记忆抽取、`worktree.root`、已启用托管工具的发送内容、可以不经确认运行 `shell`、`write`、`edit`、`apply_patch`、`delete`、`NotebookEdit` 或 `web_fetch` 而对照角色仍要求确认或拒绝的 agent，以及外部 agent backend 启动声明。无法解析的声明同样需要确认。命令、skill、保存的 workflow 以及不超出现有副作用策略的 agent 不需要确认即可生效——它们属于你在使用时可选择调用或拒绝的参考内容。在已配置的 provider 之间做选择——池内顺序，以及上下文压缩、思考翻译、图像生成、记忆或托管工具所用的池——同样无需确认。需要确认时，提示会在「需要你批准的项目配置改动」下逐条列出具体变化；拒绝或关闭提示，就按不带项目层的方式启动。

外部 agent 的 `backend.command`、`launch_args`、`env` 会在委派时启动本地进程，角色的工具规则不约束进程本身。配置、代理定义和命令模板使用与评估、披露相同的字节加载，后续文件编辑不能在启动期间替换已审阅内容。改动 `worktree.root` 需要确认：它既决定新 checkout 的创建位置，也作为容器参与路径权限匹配。

选择「应用并记住」会保存这批声明文件以及每项已批准高危改动的具体内容。之后的编辑只要每项高危改动仍是已批准的内容就直接应用；新增或修改了高危改动才会再次询问，并只列出这些改动。低风险项目层不保存授权，每次启动都会重新评估；因此后续引入高危改动，或全局基线变化使同一 delta 升级为高危，仍会被拦下。记录以 `project-trust.json` 保存在你的 state 目录中（默认 `~/.local/state/chord/project-trust.json`，设置 `CHORD_STATE_DIR` 时为 `$CHORD_STATE_DIR/project-trust.json`）；`chord doctor config` 可以查看状态和存储路径，`chord doctor config --revoke-project-trust` 撤销授权。非交互入口（`chord headless`、ACP、`chord mcp login`，以及 `chord auth` 的 provider 登录与刷新流程）遇到未授权的高危项目层会拒绝应用并退出，同时给出处理说明；`--skip-project-config` 与 `--trust-project-config` 提供单次运行的替代方式。

这道门禁是同意边界，不是沙箱。它覆盖的是配置声明的内容，而不是仓库里的所有东西：配置要运行的脚本、依赖和普通源码在 checkout 之后就是受信任的。`AGENTS.md` 的目录指令和项目记忆同样只作参考，但它们的文本和其他仓库内容一样会进入模型上下文并可能影响模型行为——信任一个项目前应一并审查。完整行为见[配置：项目配置信任门禁](./configuration_CN.md#项目配置信任门禁)。

## Headless 模式安全边界

`chord headless` 适合作为 bot / gateway 的底层控制面，但它本身不负责多租户隔离、浏览器安全边界或权限托管。

接入聊天平台、自动化系统或团队服务时，应在外层额外控制：

- 允许访问哪些工作目录
- 允许调用哪些命令
- 谁可以批准高风险操作
- 事件如何审计与留痕

## 网络与外部集成

Chord 支持接入：

- provider API
- LSP
- MCP
- Hooks
- 本地 shell 命令

语言服务器（LSP）按发现的工作区分析代码，可能读取本次编辑目标之外的文件。它的工作区根不会改写文件工具的权限匹配路径，读取行为也不受这些规则逐文件检查。需要限制语言服务器的文件系统访问时，应使用操作系统级隔离。

这些能力都会扩大运行时边界。接入前建议逐项确认：

- 是否真的需要该能力
- 它会读写哪些资源
- 出错时如何回滚或停用
- 是否会把敏感数据带到外部服务

## 使用建议

- 在共享仓库或团队环境中，不要默认全局 `allow`
- 对自动化 Hook 和 MCP 工具做最小权限暴露

## 相关文档

- [配置与认证](./configuration_CN.md)
- [扩展与定制](./customization_CN.md)
- [Headless 集成](./headless_CN.md)
