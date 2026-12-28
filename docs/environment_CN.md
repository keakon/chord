# 环境变量

本页列出可用来调整 Chord 行为的环境变量，按用途分组，附优先级规则。

## 优先级

路径与 API 基础地址按以下顺序解析最终值：

1. **CLI flag**（如 `--state-dir /tmp/chord-state`）
2. **Chord 自有环境变量**（如 `CHORD_STATE_DIR`）
3. **`config.yaml` 中的 `paths:` 字段**（如 `paths.state_dir`）
4. **XDG 标准环境变量**（如 `XDG_STATE_HOME`）
5. **内置默认值**（如 `~/.local/state/chord`）

`auth.yaml` 中的凭据变量仅在标量以 `$` 或 `${...}` 开头时展开。详见 [配置与认证：auth.yaml 中的环境变量](./configuration_CN.md#authyaml-中的环境变量)。

## 路径覆盖

| 变量                   | 作用                                                                                             | 未设置时的默认                                                       |
| ---------------------- | ------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------- |
| `CHORD_CONFIG_HOME`    | 配置主目录（provider 配置、agent、skill、自定义命令、`auth.yaml`）                               | 已有 `$XDG_CONFIG_HOME` 时取 `$XDG_CONFIG_HOME/chord`，否则 `~/.config/chord` |
| `CHORD_STATE_DIR`      | 持久运行时状态根目录（sessions、exports、logs、projects、worktrees）                             | 已有 `$XDG_STATE_HOME` 时取 `$XDG_STATE_HOME/chord`，否则 `~/.local/state/chord` |
| `CHORD_CACHE_DIR`      | 可重建缓存根                                                                                     | 已有 `$XDG_CACHE_HOME` 时取 `$XDG_CACHE_HOME/chord`，否则 `~/.cache/chord` |
| `CHORD_SESSIONS_DIR`   | 仅覆盖 sessions 根                                                                               | `<state-dir>/sessions`                                                |
| `CHORD_LOGS_DIR`       | 仅覆盖 logs 目录                                                                                 | `<state-dir>/logs`                                                    |
| `XDG_CONFIG_HOME`      | XDG 标准配置根                                                                                   | `~/.config`                                                           |
| `XDG_STATE_HOME`       | XDG 标准 state 根                                                                                | `~/.local/state`                                                      |
| `XDG_CACHE_HOME`       | XDG 标准 cache 根                                                                                | `~/.cache`                                                            |

具体目录布局见 [目录与路径](./paths_CN.md)。

## auth.yaml 引用的凭据

Chord 不直接从环境读取 provider key：它读 `auth.yaml`，展开其中的 `$VAR` / `${VAR}` 占位符。惯例是用 `<PROVIDER>_API_KEY` 风格命名，但变量名随意。

```yaml
# ~/.config/chord/auth.yaml
anthropic:
  - "$ANTHROPIC_API_KEY"
openai:
  - "${OPENAI_API_KEY}"
gemini:
  - "$GEMINI_API_KEY"
my-gateway:
  - "$MY_GATEWAY_KEY"        # 任意变量名都可以
```

| 常见命名                | 作用                                                       |
| ----------------------- | ---------------------------------------------------------- |
| `ANTHROPIC_API_KEY`     | 配 `anthropic` provider 时在 `auth.yaml` 引用              |
| `OPENAI_API_KEY`        | `openai` 或 `openai-compatible` provider                   |
| `GEMINI_API_KEY`        | Google Gemini provider                                     |
| 任意自定义 `*_API_KEY`  | 对应 `auth.yaml` 中绑的那个 provider 名                    |

注意事项：

- 未设置的变量会展开为空字符串并被过滤；除非 YAML 值本身就是字面空字符串。
- 该展开仅作用于 `auth.yaml`，不会作用于 `config.yaml` 的所有字段。

## 网络代理

所在网络无法直连 Anthropic、OpenAI、Google 等官方 API 时，需要给 Chord 配代理，否则 provider 请求会超时或连接失败。可用标准环境变量，也可在 `config.yaml` 中配全局或 provider 级 `proxy`。

Chord 使用 Go 标准的 `http.ProxyFromEnvironment` 解析出站 HTTP 代理，标准变量直接生效：

| 变量                | 用途                                                                            |
| ------------------- | ------------------------------------------------------------------------------- |
| `HTTP_PROXY`        | `http://` 请求的代理                                                            |
| `HTTPS_PROXY`       | `https://` 请求的代理                                                           |
| `NO_PROXY`          | 用逗号分隔的不走代理的主机模式                                                  |
| `http_proxy` / `https_proxy` / `no_proxy` | 小写变体也会识别                                            |

只想给某个工具单独设代理（如只让 `web_fetch` 走 SOCKS5），见 [配置与认证：WebFetch](./configuration_CN.md#webfetch)。

Chord 按以下顺序为每个请求目标（provider / `web_fetch` / 图像生成）选择代理配置。

1. 目标自身的 `proxy` 字段（写 `""` 表示强制直连）；
2. 否则继承全局 `proxy`；
3. 都未配置时，才应用上表的标准环境变量。

`web_fetch` 配置了 SOCKS5 时，仍可能通过它连接环境变量指定的代理。两者同时配置时，请核对 [WebFetch 网络出口](./permissions-and-safety_CN.md#webfetch-网络出口)。

把全局代理设为 `direct` 后，继承全局配置的目标会忽略代理环境变量。

```yaml
proxy: direct  # 忽略 HTTP_PROXY / HTTPS_PROXY / NO_PROXY
providers:
  gateway:
    proxy: socks5://127.0.0.1:1080  # 只有这个 provider 走代理
```

provider 级 `proxy: ""`（空字符串）同样能让该 provider 无视环境变量强制直连。见 [Provider 字段参考](./configuration_CN.md#provider-字段参考)。

## 终端检测（只读）

下面是标准变量，Chord 只读不写，通常不需主动设置。

| 变量                    | 用途                                                                                          |
| ----------------------- | --------------------------------------------------------------------------------------------- |
| `TERM`                  | 识别终端类型，做能力协商                                                                      |
| `TERM_PROGRAM`          | 识别终端模拟器（iTerm2、WezTerm、Ghostty 等），选择图片协议与通知协议                                |
| `TERM_PROGRAM_VERSION`  | 与 `TERM_PROGRAM` 配合使用                                                                    |
| `TMUX`                  | 检测 Chord 跑在 tmux 内                                                                       |
| `CMUX_SOCKET` / `CMUX_SOCKET_PATH` | 检测 Chord 跑在 cmux 内；影响图片协议管线与 TUI 刷新节奏                                  |
| `NO_COLOR`              | 任意非空值会禁用启动时 stderr 的 ANSI 颜色                                                    |
| `USER` / `USERNAME`     | 部分诊断输出会用到                                                                              |

Chord 会对所有终端禁用终端硬滚动优化，因为这些滚动序列可能在 Chord 的 sticky transcript 布局中留下残影。检测到 cmux 时，Chord 还会使用更保守的 TUI 策略，因为 cmux/libghostty 嵌入层处理高频小块终端更新时，CPU 开销可能明显高于 Ghostty.app。该策略是自动的，没有用户配置项：cmux 会降低流式输出/滚动刷新频率，并关闭仅前台可见的视觉动画 tick，同时保留 terminal title 动画，方便从后台标签观察运行状态。

## 终端能力覆盖（图片）

以下变量仅在排查或强制覆盖自动检测时使用：

| 变量                     | 用途                                                                 |
| ------------------------ | -------------------------------------------------------------------- |
| `CHORD_IMAGE_BACKEND`    | 强制图片后端：`kitty` / `iterm2` / `none` / `auto`（默认自动检测）   |
| `CHORD_IMAGE_INLINE`     | 强制是否启用 inline 图片：`1` / `0`                                  |
| `CHORD_IMAGE_FULLSCREEN` | 强制是否启用全屏图片查看：`1` / `0`                                  |

说明：

- `tmux` / `zellij` / GNU `screen` 内默认会保守禁用图片预览；这些变量主要用于调试或已知兼容环境下的手动覆盖。
- WezTerm 当前会自动走 iTerm2 图片协议；Ghostty / kitty 自动走 Kitty graphics。其他终端会在启动时被询问一次是否支持 Kitty graphics，除非 `CHORD_IMAGE_BACKEND` 设为 `auto` 以外的值。

## 内存调优（GC）

环境里没有 `GOGC` 时，Chord 会把 GC 目标设为 `GOGC=50`，TUI 与 `chord headless` 统一适用。长会话会一直握着一大批消息，目标压低后常驻堆更平稳，不会一路涨向默认目标，代价是多花一点 CPU。显式设置的 `GOGC` 始终优先。

`GOMEMLIMIT` 交给 Go runtime 直接读取，Chord 不做改动。只有在 Chord 跑在外部内存预算下时才需要设它：

- **TUI**：不要设 `GOMEMLIMIT`。桌面会话没有外部预算，而上限压到接近实际存活堆会让 GC 一直运行，表现就是滚屏和流式输出变慢。
- **容器里的 `chord headless`**：把 `GOMEMLIMIT` 设在容器上限略低处（常见取法是上限的 90% 左右），给进程留出余量、别被 OOM 杀掉；也别低于进程常规占用，太低会开始 GC 空转。默认的 `GOGC=50` 保留即可，两个变量同时生效。

## 开发与调试

| 变量                 | 用途                                                                                                                              |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| `CHORD_HOOK_DEBUG`   | 设为 `1` 时额外记录被 `tools` / `paths` / agent 过滤条件跳过的 hook，适合排查 hook 为什么没运行。 |
| `CHORD_PPROF_PORT`   | 设为端口号（如 `6060`）会在 `127.0.0.1` 暴露 Go pprof。默认关闭。                                                                 |

这些用于开发、排障、上报 bug，不建议日常常开。

## 关于 `CHORD_API_BASE`

`CHORD_API_BASE` 会覆盖本次运行所有 provider 的基础 URL，效果等同于传 `--api-base`；两者同时设置时 CLI flag 优先。由于它作用于该次运行的全部 provider，长期的按 provider 覆盖建议直接在 `config.yaml` 里给各 provider 配 `api_url`。

## 相关

- [目录与路径](./paths_CN.md)
- [CLI：全局 flag](./cli_CN.md#全局-flag)
- [配置与认证](./configuration_CN.md)
- [常见问题排查](./troubleshooting_CN.md)
