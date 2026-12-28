# 常见问题排查

<!-- description: 常见问题的处理：启动与 provider 错误、终端渲染异常、会话丢失和工具输出刷屏。 -->

从症状出发，找到下一步该运行的命令。内容按通常会遇到的顺序排列：先是启动与认证，然后是请求失败、会话、TUI 渲染、工具执行与性能。

## 启动失败

先在终端运行 `chord --version`，确认命令能找到且程序可以启动。下载的二进制不需要 Go；只有源码构建才需要检查 Go 版本和启动入口。

1. **命令找不到或被系统阻止**：检查安装路径。安装脚本会把二进制放到已在 `PATH` 的 `/usr/local/bin`：`curl -fsSL https://raw.githubusercontent.com/keakon/chord/main/scripts/install.sh | bash`。`go install` 装出来的二进制在 `$(go env GOPATH)/bin`（通常是 `~/go/bin`），该目录常常不在 `PATH` 里；用 `export PATH="$PATH:$(go env GOPATH)/bin"` 补上，或用 `sudo install -m 0755 "$(go env GOPATH)/bin/chord" /usr/local/bin/chord` 复制到已在 `PATH` 的目录。macOS 下载版的处理步骤见[快速开始](./quickstart_CN.md#1-安装)。
2. **配置缺失**：在交互式终端运行 `chord`，按[初始化向导](./quickstart_CN.md#2-第一次运行)配置。
3. **配置错误**：运行 `chord doctor config`，根据报告修正 YAML 或字段。
4. **仍无法启动**：保留终端错误输出，再查看本页末尾的日志采集说明。

初始化向导只在 `config.yaml` 缺失时运行，不会覆盖已有的损坏配置。没有控制终端时会返回初始化错误，应先在交互式环境完成配置。

## 自定义快捷键不生效

运行 `chord doctor config` 并查看启动提示。快捷键诊断会指出原始文件、行号和字段路径；动作声明被忽略时，还会显示最终绑定及其来源。无效的项目声明会继承全局配置，包括表示禁用的空列表。修正后重新启动。可用键名和部分确定的遮蔽检查见[快捷键说明](./keybindings_CN.md#键名与配置诊断)。配置有效时，再检查终端是否实际转发了该按键。

## 401 / 403 / 认证失败

检查：

- `auth.yaml` 中 provider 名称是否与 `config.yaml` 对应
- API key 是否有效
- OAuth provider 是否配置了 `preset: codex`

可以用以下命令排查：

```bash
chord doctor models
```

如果要缩小到明确的模型或模型池：

```bash
chord doctor models --model openai/gpt-5.5@high
chord doctor models --pool thinking
```

## 429 / quota exhausted

常见原因：

- key 已达配额上限
- provider 限流
- 并发或高频请求触发了速率限制

建议：

- 换一个 key
- 降低并发或减少重试
- 检查是否存在异常循环调用

如果要判断哪些 key 或模型反复限流 / 报错：

- 在 TUI 的 Normal 模式下按 `Ctrl+E` 打开错误面板；这里会记录包含 429 在内的重试错误，并显示 provider、model 和打码后的 `key=...` 标识。
- 看错误面板里的模式：如果总是同一个 key 返回 429，通常是这个 key 被限流；如果同一 provider 的多个 key 都返回 503，更可能是 provider 侧异常。

界面说明：

- 右侧 RATE LIMIT 面板展示的是 Codex 最近一次用量/限流快照（如 `5h: 42% 2h30m`）。到达 reset 时间点后倒计时会短暂消失，Chord 触发一次用量刷新；由于服务端可能使用滚动窗口，刷新后百分比不一定立即变成 0%，可能是逐步下降。
- Codex OAuth 运行时状态也会在其它 Chord 进程更新 `auth.state.json` 后自动重新加载，因此额度快照、reset 计时、账号元数据和账号状态变化无需重启当前会话也应能生效。
- 如果 RATE LIMIT 面板长期不更新，可打开 `log_level: debug`，在 `chord.log` 中搜索 `responses codex ws: rate_limits event ...`（收到事件）或 `responses codex ws: rate_limits event ignored ...`（事件未识别/解析失败）。

## TUI 启动了但无法正常请求

检查：

- 当前 provider / model 是否存在
- 网络是否能访问对应 API
- 代理配置是否生效

例如：

```bash
curl -I https://api.anthropic.com
curl -I https://api.openai.com/v1
```

### OpenAI 兼容网关的 400 与超时

遵循官方 API 错误语义的端点请设置 `trust_http_400: true`，Chord 会把 HTTP 400 视为终止性请求错误。对于可重试的错误，显式配置的 `retry_backoff` 或 `retry_delay_ms` 决定该目标的等待；未显式配置时，Chord 遵循 `Retry-After`，并受 `retry_after_max_s` 限制（`preset: codex` 默认 86400 秒，其他 provider 默认 3600 秒）。模型池中其它更早可重试的目标可以先行重试。聚合或代理网关可能把上游故障包装成 HTTP 400；这类端点可设置 `trust_http_400: false` 或省略该字段，让未知 400 进入正常的重试和备用模型流程。

模型池失败中，取消、关闭进程、外部操作结果未知，以及已确认的请求格式或权限错误会结束整个模型池；只影响当前目标的兼容性错误会跳过当前目标；临时的 429、5xx、容量错误和连接错误会尝试其它可用目标。即使网关错误体写了 `invalid_request_error` 或 `model_not_found`，HTTP 5xx 仍按临时错误处理。

如果所有 dump 中的 `provider/model` 都相同，见[返回 5xx 后没有尝试备用模型](#返回-5xx-后没有尝试备用模型)。

如果请求长时间停在 `connecting` 后重试，请直接测试端点、检查代理设置并查看错误面板。Chord 会限制连接等待时间，避免单个不可用密钥或网关无限阻塞。

### 返回 5xx 后没有尝试备用模型

同时检查会话 LLM dump 中的 HTTP 状态和错误体。HTTP 500–599 通常按临时上游错误处理；即使网关在容量错误的 JSON 错误体中写了 `invalid_request_error` 或 `model_not_found`，也不应阻止 fallback，并应遵循 `Retry-After`。明确的 Responses 客户端契约拒绝或清晰的请求结构错误仍属于终态。

如果所有 dump 中的 `provider/model` 都相同，说明第二个模型没有真正进入本 agent 的有效模型池，或在派发前被 provider 级规则跳过。检查 agent 的 `models` / `model_pools` 选择和模型池顺序。仅在 provider 的 `models` 定义模型，不会自动把所有模型加入当前有效池。
配置了多个 target 时，错误面板会记录实际进入重试上报的每个失败；正在冷却、被 provider 级规则跳过，或根本不在有效模型池中的模型不会产生第二条 wire 错误。

### Responses 客户端契约错误

`400 invalid_responses_request` 或 `invalid codex request` 表示端点拒绝了 Responses 客户端契约。Chord 不会在当前模型上轮换密钥或重放历史，但仍可能尝试已配置的其他模型。请确认 provider URL 支持 Responses，且 `compat.responses.send_prompt_cache_key` 已开启。检查会话 LLM dump 的 `request_body` 是否包含 `prompt_cache_key` 和 `client_metadata`，以及请求覆盖配置是否删除或替换了这些字段或会话请求头。

HTTP LLM dump 的 `request_headers` 保存部分协议及会话请求头，内容反映请求覆盖配置生效后的值。凭据值会被隐藏，未识别的请求头不会保存。请求体看起来正确时，可将这些请求头与端点要求对照检查。

### 流式网关格式错误

SSE 事件以空行结束。同一事件内的多条 `data:` 行会以换行拼接，再作为一份 JSON 数据解码；网关发送独立 JSON 消息时，必须在消息之间加空行。Chord 支持 LF、CRLF 和单独 CR 换行，也接受开头的 UTF-8 BOM；字段冒号后的空格可有可无。

反复出现 JSON 解析错误或事件缺失时，请检查网关原始 HTTP 流中的空行；解析后的模型请求转储不保留原始分帧。MCP 结果必须来自完整 SSE 事件。事件中断或数据无效、调用显示结果未知时，重试前先核对外部服务是否已经执行。

如果 Chat Completions 网关在并行调用工具时反复返回无效参数，请检查会话转储中各个 `tool_calls[].index`。同一索引下的参数片段拼接后必须是一个 JSON 对象。如果两个文件的读取参数被拼在一起，可在受影响的模型上尝试 `parallel_tool_calls: false`。网关应为每个独立调用保留不同的索引和调用 ID。

### `prompt_cache_options is not supported on this model`

Chord 默认不发送显式缓存字段。如果你在 GPT-5.6 及之后的 Responses 模型上开启了显式缓存开关，而端点不实现这些字段，它会拒绝 `prompt_cache_options` 或 `prompt_cache_breakpoint`，导致请求失败。设置 `send_prompt_cache_breakpoint: false` 可同时去掉标记和顶层字段；设置 `send_prompt_cache_options: false` 则只去掉顶层字段、保留标记。此时端点的自动（隐式）缓存仍然生效。参见[Provider 字段参考](./configuration_CN.md#provider-字段参考)中的 `compat.responses.*` 条目。

### DeepSeek / OpenAI 兼容 thinking 模式 400

如果你使用的是 DeepSeek 这类 `chat-completions` provider，并看到下面这类报错：

- `The reasoning_content in the thinking mode must be passed back to the API.`
- `Invalid assistant message: content or tool_calls must be set`

通常说明这个 provider 要求把上一轮工具调用里的 thinking/reasoning 内容按严格的 assistant message 形状一并带回后续请求。如果同一类报错持续重复，请保留对应的 session dump / trace 供排查。

请在受影响的 model 或 provider 上启用
`compat.reasoning_continuity.mode: openai_visible`。该选项会回放
assistant `reasoning_content`，并把其他 wire family 的可移植可见 reasoning
映射为 `reasoning_content`；provider 专属思考字段应通过
`compat.request_overrides.body` 添加。

第三方 OpenAI 兼容网关继续使用配置中的原 endpoint。Chord 不会把请求
重定向到 DeepSeek 官方 `/beta` endpoint，也不会假设网关实现了 Chat Prefix
Completion。若模型在输出可见正文前耗尽预算，且已启用
`openai_visible`、model 没有变化，Chord 会在同一 endpoint 上用累计的
`reasoning_content` 执行有上限的 request-only 回放。网关拒绝这种消息形状
时，Chord 会移除临时回放，继续使用普通恢复提示。这只是尽力而为；网关不
消费 reasoning 回放时，应提高模型输出上限，或把任务拆成更小的请求。

GLM Preserved Thinking 的 body override 需要包含 `thinking.type: enabled` 和
`thinking.clear_thinking: false`，并设置
`reasoning_continuity.reasoning_replay: all`，让 Chord 在回放历史中保留
已完成轮次的 reasoning。DeepSeek 的 Chat 与 Messages 路由会自动完整回传
历史 `reasoning_content`：请求带 tools 却缺少它时，DeepSeek 会返回 `400`。
哪些模型 ID 会被当作 DeepSeek 见
[DeepSeek 的思考与历史回放](./reasoning_CN.md#deepseek-的思考与历史回放)。第三方路由的
模型 ID 符合规则、后端却不是 DeepSeek 时，用 `reasoning_continuity.contract: none`
退出；名字不在规则内的 DeepSeek 路由，用 `reasoning_continuity.contract: deepseek`
显式开启。两种情况下，回放的
`reasoning_content` 都必须保持完整、未修改且顺序不变。

Anthropic 还会把每个 thinking 块绑定到生成它的对话前缀，所以压缩或恢复
会话等历史改写可能让原本完好的块被拒，报
`Invalid \`signature\` in \`thinking\` block. The block is bound to a
different conversation.`。Chord 能识别这类拒绝，并自动丢弃 thinking 块重试
一次，通常无需手动处理；重试会保留正文和已完成的工具事实。如果错误反复
出现，请导出诊断包，并在反馈中附上会话 ID。

### Codex WebSocket 400 「No tool call found for function call output」

这类 WebSocket 会话状态不一致通常会由 Chord 使用本地完整对话自动重试恢复。如果错误反复出现，请导出诊断包，并在反馈中附上会话 ID。

### Responses 流在工具请求完成前结束

Chord 会跳过尚未完成的写操作请求，即使已收到的参数看起来合法。已完成的调用仍可能正常执行，因此重试前先查看它们的结果。若频繁出现，请检查端点的输出上限和流式传输是否稳定，并在反馈中附上诊断包。`conflicting Responses tool call identity` 表示端点把不同调用分配到了同一个流位置；请使用能正确发送调用标识和输出索引的端点。

### `Cache R` 百分比明显偏低

信息面板的 `Cache R` = cache-read token 数 ÷ 完整输入侧（未缓存 + cache-read + cache-write）。它只看输入侧，输出量不会稀释它。较长的相同上下文前缀并不保证高命中率：前缀还必须在服务端可查找的缓存断点结束。

先检查这些因素：

- **缓存断点**：GPT-5.6 及之后的 Responses 模型按消息边界缓存。开启显式断点后，Chord 会在可标记的持久文本消息和工具结果上设置断点；有临时尾部提醒且存在显式断点时，只写入这些断点，避免缓存一次性提醒。旧模型沿用其隐式缓存规则。可在 LLM dump 的 `request_body` 中检查 `prompt_cache_options` 和 `prompt_cache_breakpoint`，以及端点或请求覆盖配置是否保留了这些字段。
- **请求变化**：模型、工具定义与顺序、系统提示、reasoning effort、verbosity 或输出格式变化都可能改变服务端前缀。上下文剪裁或持久压缩也可能缩短可复用范围。
- **缓存身份与有效期**：检查 `prompt_cache_key` 是否稳定，以及是否切换了端点、凭据或模型。Codex / ChatGPT 通道还使用会话请求头维持缓存亲和性；检查同一 client 的 `session-id`、`thread-id` 和 `x-client-request-id` 是否一致，并与已发送的 `prompt_cache_key` 相同。长时间空闲、服务端路由变化和缓存淘汰都可能导致未命中。同一用户 turn 内，`client_metadata` 的 turn ID 与开始时间保持一致。
- **统计语义**：兼容网关可能使用与其端点协议不同的 usage 定义，导致同一批缓存 token 被重复计数。按下方步骤核对原始响应，而不要仅凭低百分比判断服务端异常。

Chord 对 `messages` provider 默认把 `input_tokens` 视为未缓存输入，缓存桶单独上报；对 `chat-completions` / `responses` provider 默认把输入总量视为已包含缓存命中部分。如果网关的 `messages` 响应中，`input_tokens` 实际是完整输入，而 `cache_read_input_tokens` 只是其中的命中子集，显示的百分比可能大约被砍半。

查看会话 LLM dump 的原始 usage，并核对网关的 usage 文档。只有确认上述定义后，才给该 provider 设置 `compat.usage.input_includes_cache_read: true`（见[配置](./configuration_CN.md)）。两个字段的大小关系不足以判断语义。已写入的 usage 记录不会因配置修改而重算，只有新请求会采用调整后的定义。

缓存诊断中的 `suspected_provider_miss` 只是怀疑：本地消息估算不能证明服务端渲染、缓存路由或有效期一致。没有显式前置断点的协议会将临时尾部纳入请求比较，避免把客户端请求变化隐藏掉。

## MCP 一直未就绪

先确认：

- MCP 地址是否可访问
- 配置名称是否正确
- 本地模式下是否仅是异步初始化尚未完成

启动后短暂显示灰色的 pending 状态可能只是初始化尚未完成。先执行 `chord doctor mcp <server>` 离线检查，再加 `--connect` 验证连接及完整工具目录。连接检查可能刷新或确认共享凭证落盘，但不会打开浏览器或执行工具。

- **需要登录**：在宿主机执行 `chord mcp login <server>`；角色私有服务加 `--agent <definition>`。使用静态认证时，检查请求头引用的环境变量。
- **凭证已保存，但验证失败**：登录信息仍然保留。查看失败发生在初始化还是工具目录阶段；网络或目录错误通常不需要反复授权。
- **刷新受阻**：修正 client ID、issuer、认证方式或密钥环境变量后，明确执行登录或重连。普通请求不会不断重试同一次受阻刷新。
- **刷新结果未知**：令牌交换断开前，服务端可能已经废弃原刷新令牌。请重新登录，不要假定旧令牌仍可重用。
- **缺少 scope**：重新登录以申请新增访问范围。单个工具失败不会自动禁用其它工具，也不会改变其权限。
- **回调不可用**：41937 端口可能已被另一项授权占用。客户端元数据方式必须使用此固定端口。通过 SSH 使用时，先建立对应的 loopback 端口转发；`--no-browser` 仍需监听回调。
- **网络策略拒绝或直连失败**：授权服务器必须使用公网 HTTPS。OAuth 请求不使用环境代理，因此即使普通 MCP 请求可经代理连接，也要确认宿主机能直连授权服务器。私网授权服务器暂不支持。连接诊断会区分网络策略拒绝、TLS 和协议错误，并标明 OAuth 使用直连以及是否检测到代理环境变量。
- **凭证文件权限错误**：检查 `<state-dir>/mcp/oauth/` 的所有者及仅当前用户可访问的权限。Chord 不会擅自放宽已有权限，也不会用空记录覆盖损坏的凭证；修复前先保留副本以便排查。

登录、退出和 `doctor --connect` 不会改变手动服务的启用状态，需要使用时单独启用。业务工具返回认证错误后，本次调用会直接失败，不会静默重放。详见 [MCP 登录](./usage_CN.md#mcp-登录与连接诊断)。

## MCP 工具结果未知

MCP 工具卡失败，不一定代表服务端拒绝了这次操作。请求可能已经发出、但 Chord 没拿到匹配且可信的回执时，工具结果会标为结果未知，并提示模型重试前先核对外部状态。

重发之前先核对：

- 工具结果正文：明确说明没有发送的失败，才可以从传输角度排除已送达；带结果未知提示的不能这样推断
- 服务端自己的记录或审计日志，按这次操作的业务键查询；网关错误或连接断开都可能发生在服务端已经提交之后
- 调用进行期间是否取消、替换了 turn，或会话已经结束；取消的卡片同样可能带着未知结果
- `chord doctor mcp <server> --connect` 只能证明连接可用，不能证明业务调用是否已提交

服务端已报告的错误（`isError` 或 JSON-RPC 错误）表示服务端报告了失败，不保证部分副作用已经回滚。已经通过执行准入的调用不会被写成「未开始」，Chord 也不会自动重发结果未知的调用。恢复会话时，有 started 记录但没有保存结果的调用按同一规则处理。

## 会话空闲一段时间后，LSP / MCP 行变成灰色

如果右侧环境面板里的 LSP 或 MCP 行在 agent 空闲一段时间后变成灰色，这**不一定**表示集成坏了。

Chord 会在会话空闲时主动卸载空闲的 LSP / MCP 运行时资源，以降低后台占用。处于这种状态时：

- 行会显示为灰色的 idle 状态，而不是错误色；
- 这表示资源是因空闲而被**主动卸载**，不是连接或配置一定出错；
- 下一次真实请求 / busy 周期开始前，Chord 会先恢复这些运行时依赖，再重建请求面。

只有当该行持续显示红色、明确给出连接/配置错误，或下一次请求时仍恢复失败，才应把它当作故障排查。

## 写文件后没有诊断

编辑 Go 文件时，`apply_patch`、`edit` 或 `write` 的参数还在流式接收，只要目标路径完整、权限明确允许，Chord 就可以在后台启动已配置的语言服务器，让启动与文件内容生成重叠。此时只准备服务器，诊断仍在实际写入后获取。只读任务不触发预启动；需要确认或同步钩子的调用等到正常执行时再启动。

已配置 LSP 但写文件后没有看到诊断：

- 检查本机是否安装了对应语言服务器
- 检查 `lsp` 配置格式是否正确
- 确认目标文件类型与 `file_types` 是否匹配
- 检查是否通过 `diagnostics.enabled: false` 关闭了工具后诊断
- 写入结果只显示诊断发现。启动、连接、同步失败、等待预算耗尽，以及 Python 检查器缺失或执行失败都记录在 `chord.log` 中，侧栏显示语言服务器状态。结果保持安静不代表诊断已经验证。所需服务就绪后，Chord 会同步文件内容。
- 等待结束或后台同步完成后，被写版本有 15 秒补送窗口，诊断可随下一次请求送达，前提是文件未变，同一服务之后也没有同步其他文件。TypeScript 等不提供文档版本的服务无法补送这类结果。超时本身不代表编辑已验证；需要确认结果而迟迟没有当前诊断时，运行构建或检查命令。
- 一次编辑多个文件时，没有拿到本次诊断的文件不会显示缓存诊断；部分语言服务器成功时仍会显示已验证的诊断，并在 `Diagnostics:` 块中用 `diagnostics incomplete.` 标明结果不完整，避免被当作全量结论。

文件同步通知失败时，Chord 不会用该服务的诊断验证编辑，但仍会等待同步成功的其他服务；全部失败才跳过等待。确认连接断开后，Chord 会移除对应实例及无其他实例提供的旧诊断，下次写文件时重新启动服务。取消请求或普通协议错误本身不代表连接断开。

Go 的 `No packages found for open file` 可能是包加载失败的后果，应先检查 LSP 日志，而不是修改模块路径。如果日志出现 `too many open files`，且配置了 `lsp.gopls.options.gopls.fileWatcher`，删掉这项让 gopls 回到默认的 `off`，再重启受影响的会话。macOS 上对大型工作区使用 `fsnotify` 可能耗尽文件描述符，`poll` 同样会遍历工作区里的每个目录。文件编辑成功不代表 LSP 已完成诊断。

Python 还需要注意：

- 小文件使用 `diagnostics.python.semantic_backend`，通常是 `lsp.pyright`。请确认 `diagnostics.python.semantic_backend.server` 与 `lsp` 下的 server key 一致。
- 大 Python 文件在 `PATH` 中能找到 `ruff` 时使用 Ruff quick diagnostics。
- 如果 Python 文件写入后一直没有诊断，在 `chord.log` 中搜索 `python diagnostics unavailable`，该行会写明原因：没有可用检查器、大文件且 Ruff 不可用，或 Ruff 执行失败。可以安装 Ruff、修正 `diagnostics.python.quick_backend`，或设置 `diagnostics.python.large_file.run_semantic_when_quick_unavailable: true`，强制大文件也运行 Pyright。
- Ruff quick diagnostics 不更新 LSP 侧边栏，其诊断发现只出现在 `edit`、`apply_patch` 或 `write` 工具结果中。

推荐 Python 配置骨架：

```yaml
lsp:
  pyright:
    command: pyright-langserver
    args: ["--stdio"]
    file_types: [".py", ".pyi"]

diagnostics:
  python:
    quick_backend:
      type: command
      command: ruff
```

完整推荐配置见 [配置：工具后诊断](./configuration_CN.md#工具后诊断)。

## 会话恢复异常

`--continue` 或 `--resume` 没按预期工作：

- 确认当前目录与原会话是否属于同一项目
- 尝试显式使用 `--resume <session-id>`
- 检查是否只是恢复过程较慢而非真的丢失

Chord 会在恢复前自动修复进程中断造成的不完整轮次。如果恢复后的模型 / 服务商状态或对话顺序异常，请导出诊断包，并附上会话 ID。

结果没来得及保存的工具，修复后的卡片会标出两种状态之一：

- **未启动**：工具在中断前还没有开始执行，不可能产生副作用，重新核对前置条件后可以重试。
- **结果未知**：工具已经开始执行，副作用可能部分或全部发生，先核对当前文件或远端状态，再决定是否重试。

> **Warning:** 「结果未知」表示工具可能已经改了文件或远端状态，先核对再决定是否重试。

Chord 会在运行工具前先把对应的工具调用消息写盘，因此中断后不会出现「副作用已经发生、但 Chord 不知道当时要执行这个工具」的情况。如果会话目录写不进去（例如磁盘满了），Chord 会暂停工具执行，避免产生无法恢复的重复副作用；状态卡会说明原因，写入恢复后工具会自动继续可用。

## 会话接管一直等待，或无法完成

用 `chord takeover status --session <session-id> --transfer-id <transfer-id> --json` 查询移交状态。等待超时只会停止等待，源端仍持有会话锁并继续交接。状态中的阻塞项（blocker）会列出尚未结束的请求、工具、后台任务或交互。持续监听的进程、等待输入的工具可能让交接一直等待；你可以回答待处理的交互，或通过现有停止入口独立取消这些工作。

如果状态为 `save_failed`，先处理报错中的存储问题，再执行 `chord takeover retry-save --session <session-id> --transfer-id <transfer-id> --json`，按同一移交 ID 重试保存。不要重新发起交接：保存成功前，源端会保持冻结并持有会话锁。`recoverable_action: "manual-recovery"` 表示 写入器关闭时的保存结果未知，无法安全重试。先检查存储和会话记录，必要时显式终止旧进程，再通过普通 resume 恢复并核对历史；不要把它当作交接成功。

如果源端已经释放会话，但目标端恢复失败，在同一项目中执行 `chord --resume <session-id>`。会话仍会保持暂停，直到你明确继续或发送新请求。排队输入属于接收它们的对话；继续主对话不会自动启动所有委派任务。

确认两端使用同一操作系统用户、同一工作区，且源端是 TUI 或 网关（gateway）管理的 headless 进程。空闲目标端不能有排队输入或未发送草稿。`transfer_busy` 表示已有交接正在准备或已接纳，应查询现有移交 ID。Windows 不支持本机会话接管。

## 委派的 SubAgent 看似卡住，或 `escalate` 卡片一直执行

下面两类故障会导致委派的 SubAgent 看似卡住，Chord 都会自动恢复：

如果恢复会话后聚焦 SubAgent，右侧 MODEL 或 Pool 为空，Chord 会先读取任务、recovery snapshot 和 usage ledger 中保存的模型；记录里没有模型数据时，会按最新 Agent 配置解析。因此不需要手动编辑 `subagents/tasks.json` 或 meta 文件。

恢复时，durable `task_id` 是委派工作的稳定身份；`explorer-4`、`explorer-6` 之类的 `agent_id` 只是该任务历次 runtime instance。历史 instance 的 transcript 会按 task 合并，但 sidebar 和焦点路由只暴露该 task 的 canonical 最新实例。不要把旧 `agent_id` 当作另一项独立任务，也不要通过手工复制/删除 instance 文件改变恢复结果。

如果切换到大型 SubAgent transcript，或在 parked SubAgent 视图按 Enter 继续后整个 TUI 不再响应，Chord 只加载有界 transcript 窗口，其余内容在后台继续加载。工作区共享 skill catalog，但 MainAgent 与每个 SubAgent 会按各自最新权限过滤可见项，并分别记录 invoked 状态。

进程 stderr 直接写入 rotating log 文件，因此即使出现 runtime fatal，完整堆栈也会写入 `chord.log` 并让进程退出，不会表现为所有按键（包括 raw-mode Ctrl+C）都失效的永久卡死。若 TUI 卡死，先从另一个终端终止对应进程并用 `reset` 恢复原终端，然后导出 diagnostics。

- Parked SubAgent 恢复后，排队输入会唤醒它；如果 worker 保持 `running` 却没有创建 turn，Chord 会自动重试一次唤醒。
- 如果 worker 仍无法启动，或者 provider / 模型重试最终失败，Chord 会把任务标记为 failed、记录 `risk_alert`，并唤醒 owner/MainAgent，由其重试、重新委派或报告 blocker；系统不会伪造成功的 `complete` 结果。

`escalate` 是本地协调事件，不是长时间运行的网络操作。如果恢复后一个已经完成的卡片看起来仍是 pending，Chord 会在相邻消息具有相同 `tool_call_id` 时做严格的局部修复；无法匹配的 orphan result 会被丢弃。

如果恢复后的会话仍然卡住：

1. 通过 `--resume <session-id>` 重启；
2. 重试或定向通知委派任务时使用稳定的 `task_id`，不要使用旧 runtime 的 `agent_id`；
3. 不要手工编辑 `agents/*.jsonl`、`subagents/tasks.json` 或 mailbox 文件；
4. 开启 `log_level: debug` 后，在 `chord.log` 中搜索 `startup watchdog retrying wake`、`SubAgent failed` 或 `removed orphan tool messages`。

正常的响应后 watchdog 可能提醒仍存活的 worker 调用 `complete` 或 `escalate`。无法恢复的 worker 则会以 failed 终态关闭并路由回 owner；失败不会被当作成功完成。

## 查看日志 / dump / shell 输出时，TUI 卡片出现异色、背景泄漏或换行错乱

查看诊断 dump、原始命令输出或其他外部文本时，工具卡片、本地 shell 结果、问题对话框或确认摘要出现异常颜色、背景泄漏或换行错乱：

- 重新执行同样的 `read`、`shell`、`web_fetch` 或本地 shell 操作
- 如果仍能复现，同时保留原始文件/输出和截图

Chord 会在渲染前清洗 assistant/thinking 流式回复、工具结果、本地 shell 结果、状态/错误卡片，以及 `apply_patch` 补丁预览这类工具请求预览，转成终端安全的纯文本。`\x1b[1;1H` 这类光标控制序列以及其他控制字符、ANSI 转义都会显示为字面量，不会影响卡片布局或背景色。补丁预览里夹带的裸回车符按同样规则处理：CRLF 仍显示为正常换行，单独的 CR 显示为字面量 `\r`，预览不会在行中折行，卡片背景或左侧边缘也不会被截断或弄脏。如果同一段内容持续导致布局错乱，请同时附上原始文本和截图，以便复现渲染问题。

## 颜色异常或发灰

Chord 自己绘制黑色背景和默认文字颜色，不使用终端的配色，因此卡片和文字在任何终端主题下看起来都一样，包括浅色主题。运行期间 Chord 还会把终端的默认背景设为同样的黑色，让最右一列和终端窗口内边距保持一致；退出或挂起时恢复终端原来的背景。如果 Chord 来不及恢复就被结束（例如 `kill -9`），运行 `printf '\e]111\a'` 或新开一个窗口即可。不支持这项设置的终端，最右一列和内边距仍显示终端自己的背景。检测为 16 色的终端保留终端自己的配色。

Chord 的暗色主题用 24-bit RGB 定义。Chord 启动时会检测终端支持的色深，低于 24-bit 时会在绘制前把每个颜色换成最接近的 256 色索引，或者 16 个基础色之一。检测在运行 Chord 的主机上进行：

- `COLORTERM=truecolor`（或 `24bit`）会启用 24-bit 颜色，`TERM` 以 `tmux` 或 `screen` 开头时除外。
- `TERM` 指向支持 truecolor 的终端（例如 `xterm-ghostty`、`xterm-kitty`、`alacritty`、`wezterm`），或者 terminfo 条目带 `Tc` / `RGB` 能力，也会启用 24-bit 颜色。
- 在 tmux 里，`tmux info` 报告 `Tc` 或 `RGB` 时启用 24-bit 颜色。
- 其余情况下，`TERM` 以 `256color` 结尾时使用 256 色，裸 `xterm` 等其他值使用 16 色。
- `NO_COLOR=1`（或 `true` 等布尔真值）时不输出颜色；`NO_COLOR` 为空值时不生效。

以下两种现象说明发生了降级：

- **整个界面发灰、饱和度偏低。** 这出现在会把主题套用到 256 色调色板的终端里，例如开启「Use extended theme palette」的 Rex。原因是 Chord 被检测为 256 色，终端又用自己的调色板替换了索引色。
- **色相不对。** 例如启动 logo 的强调色变成橙粉色而不是琥珀金，或者 Context 用量条显示成粉色而不是蓝色渐变。原因是 Chord 被检测为 16 色。

先在运行 Chord 的主机上确认：

```bash
echo "TERM=$TERM COLORTERM=$COLORTERM"
```

然后按对应情况修正，并重启 Chord：

- **本地终端没有设置 `COLORTERM`。** 如果终端支持 24-bit 颜色但没有设置 `COLORTERM`，在 `~/.zshrc` 或 `~/.bashrc` 中加上 `export COLORTERM=truecolor`。只支持 256 色的终端不要这样设置。
- **通过 SSH 运行。** SSH 会转发 `TERM`，但不会转发 `COLORTERM`。可以在客户端 `~/.ssh/config` 中加 `SendEnv COLORTERM`、在服务端 `sshd_config` 中加 `AcceptEnv COLORTERM` 来转发；如果只从支持 truecolor 的终端连接，也可以直接在远程主机的 rc 文件中加 `export COLORTERM=truecolor`。如果 `tput colors` 输出小于 `256`，再加上 `export TERM=xterm-256color`。
- **在 tmux 里运行。** 使用 tmux 默认的 `TERM`（`tmux-256color` 或 `screen-256color`）时，Chord 不读取 `COLORTERM`，而是读取 `tmux info`。tmux 3.2 及以上版本在 `~/.tmux.conf` 中加 `set -as terminal-features ",*:RGB"`（更早的版本用 `set -ga terminal-overrides ",*:Tc"`），然后 detach 再重新 attach。`tmux info | grep -E 'Tc|RGB'` 应显示 `true`。
- **GNU screen，或无法启用 24-bit 颜色。** Chord 会继续使用 256 色。如果终端会把主题套用到 256 色调色板，关闭这个选项。Rex 中在 Settings → Themes → Dark/Light Mode 关闭「Use extended theme palette」。

如果已经检测为 24-bit 颜色仍然不对，通常是终端收到颜色后又改写了它们。最小对比度、对比度增强、强制把主题调色板套用到文字等选项会偏移或重映射前景色，关闭这些选项后再对比。

如果问题仍然存在，请附上截图、上面 `echo` 命令的输出、终端名称与版本，以及是否通过 SSH 或多路复用器运行。

## 卡片右缘出现深色竖条，或 emoji 后面的文字位置偏移

如果卡片右缘出现一列深的色块，或者 emoji 后面的文字整体偏左了一点，说明终端和 Chord 对这个 emoji 占几列的认识不一致。emoji 的单元格宽度没有权威标准：同一个 emoji 序列在主流终端上能画出 1 到 6 列不等，`1️⃣` 这样的 keycap emoji 按规范算 2 列，很多终端实际只画 1 列。

Chord 按 Unicode 规范宽度计量文本，并在渲染端做了补偿：只要某一行卡片包含宽字符，就用「擦除到行尾」序列重画整行，卡片背景因此总能铺到真实的行尾，不受终端少画一列的影响。

已知的残留问题在应用层无解：

- 计量不准的 emoji 后面的文字在行内会有偏移；
- 终端把 emoji 画得比计量值更宽时，该行可能有一列残留旧内容，直到这一行下次重画；
- 终端擦除时不保留当前背景色、而是填默认背景的情况下，擦除区域只能显示默认背景。

这些都只影响显示：会话内容、回滚翻阅的文本、复制出来的内容都不受影响。想检查你的终端对宽度规范的遵循程度，可以跑一下 [ucs-detect](https://ucs-detect.readthedocs.io/)。反馈这类显示问题时，请附上截图和终端名称、版本号。

## 输出触发 TUI 渲染 panic / 进程被 killed

如果外层只显示：

```text
Error: program was killed: program experienced a panic
```

并且当前会话需要重新 `--resume` 才能继续，先查看 `chord.log`（位置见[何时检查日志](#何时检查日志)）末尾的 Go panic 栈。`main.jsonl` 通常不会保存这句 panic，因为它发生在 TUI 渲染层，而不是作为会话消息写入。

如果栈里出现以下路径，优先按 TUI markdown/ANSI 渲染问题处理，不要直接归因到模型或工具本身：

```text
github.com/charmbracelet/x/ansi.(*Parser).Advance
charm.land/lipgloss/v2.(*WrapWriter).Write
charm.land/glamour/v2/ansi.(*HeadingElement).Finish
github.com/keakon/chord/internal/tui.renderMarkdownContent
```

排查 dump 时注意：

- 如果崩溃前最后一个 shell/tool 结果已经写入 `main.jsonl`，通常说明该工具输出没有丢。
- 如果崩溃时正在等待 LLM SSE 流，`dumps/llm/*.json` 里可能只有 `request_body`、部分 `sse_chunks` 和 `reading SSE stream: context canceled`，表示该次 LLM 响应只 dump 到中途，没有完整 final text。
- `context canceled` 多数是进程关闭后的结果，不一定是根因。

反馈问题时，请附上 panic 栈、诊断包、终端名称与版本，以及当时正在渲染的内容。

## 切换 tab 或重新获焦后画面错乱

切换 tab、切回终端窗口或重新获得焦点后，TUI 偶发出现旧行残留、横线伪影或工具卡片局部错位：

- 画面已错乱时，轻微调整终端窗口尺寸或切走再切回，通常可强制触发一次完整重绘
- 如果仍能复现，同时保留 diagnostics bundle 和截图

如果现象主要发生在**获焦后的流式输出过程中**，请同时保留 diagnostics bundle 和截图，方便维护者对比 Chord 最近渲染的 frame 与终端实际可见输出。

补充：画面错乱时看到类似 `;250m pyright` 的残片，通常不是 LSP 内容，而是被截断的终端控制序列（ANSI/OSC）尾部字符。

### 重复分隔线 / 旧边框残留

如果主要现象是横线重复、输入区或状态栏分隔线重复、旧卡片边框残留，或右侧栏旧边框残留：

1. 先截图，不要先调整窗口尺寸。截图应包含完整终端窗口，尤其是输入区、状态栏和右侧栏。
2. 立即导出 diagnostics bundle（`Ctrl+G`），尽量在 resize 之前完成，bundle 记录了 Chord 最近渲染的 frame，维护者据此能区分是 Chord 画出的重复线还是终端残留伪影。
3. 把两者连同终端名称和版本一起附在反馈里。

两个本地观察也有助于缩小范围：

- 把终端宽度缩小一两列后这条线就消失的话，请在反馈里说明：这指向右边界 wrap 行为。
- 伪影出现在图片预览、粘贴图片或导出 diagnostics 之后的话，也请说明。

## 长会话里转录区底部内容滚不到

看到最后几行转录内容像被裁掉、最后一个卡片几乎贴着输入分隔线，或已经滚到底但最新对话仍有一部分不可见：

- 留意问题是否出现在长会话中的后台任务结束或状态卡更新之后
- 如果仍能复现，同时保留截图和日志，便于比对转录状态与底部渲染结果

## 文件编辑工具提示文件在观察后发生变化

这个警告表示文件在 Agent 上次读取后发生了变化。Chord 会基于当前内容验证编辑；`write` 和 `delete` 继续执行前还可能创建备份。

常见原因：

- 你在 `read` 与 `edit` 之间用编辑器/格式化器等外部进程改动了文件；
- 另一个 Agent 或 Chord 进程改动了文件；
- 格式化器、代码生成器或构建步骤改动了文件。

重试前请重新 `read`。Chord 成功创建备份时，工具结果会给出它在当前会话目录下的路径，并标明对应的源文件，模型和用户看到的是同一段文本。备份是尽力而为：失败时编辑照常进行，不会有任何内容声称存在备份，只有本地日志记录原因。`edit` 和 `apply_patch` 的匹配行为详见[编辑工具](./edit-tools_CN.md)。

## apply_patch 报 `hunk not found`

`apply_patch` 按行匹配 hunk：先做精确上下文匹配，随后是一个独立的标点/空白容错步骤，且只有容错匹配恰好落在一个位置才应用；命中多个位置时会被拒绝并列出歧义行号，而不是静默取第一个。重复块仍需要足够的邻近上下文，让目标位置明确。

看到这个错误时：

- 重新 `read` 目标文件，并基于最新内容重建 patch；
- 从最新 `read` 输出中重新复制目标块，并确认 context/removal 行缩进与当前文件一致；如果 hunk 来自旧的带编号输出，先移除复制进来的行号前缀；
- 同样的代码块在文件中重复出现时，在 `@@` hunk 中加入附近未变化的行、使用 `@@ header` 锚点，或用 `*** End of File` 钉住文件末尾的修改，让目标位置无歧义；
- 把过大的 patch 拆成更小的补丁或更小的 hunk；
- 不要通过 `shell` 执行外部 `apply_patch`；请使用 Chord 原生 `apply_patch` 工具，这样权限、stale tracking、diff、LSP 和回滚才会保持接入。

## 文件交付无法预览或打开

通过 `present` 工具交付的文件无法在 TUI 中预览或用外部应用打开时：

- **提示版本不可用**：会话产物文件缺失，或内容与交付时不同。需要在记录的路径恢复原始字节，大小与 SHA-256 摘要都须符合声明。内容不同的同名文件仍会校验失败；只导入会话元数据也无法恢复产物文件。
- **提示文件已变更 / 内容版本未核验**：工作区预览显示当前文件。超过 8 MiB 的文件只比较大小与修改时间，即使两者相同，也会标记内容未核验。按 `r` 重载，或在外部应用中检查完整文件。
- **文本或 Markdown 提示截断**：Markdown 渲染最多接受 128 KiB，按 `m` 可切换源码。文本预览最多加载 1 MiB、20,000 行源码，完整内容须用外部应用查看；`y` 只复制已加载的原文。PDF 和非 UTF-8 文件也须使用外部应用。
- **SVG 显示 XML 源码**：终端图片查看器无法渲染 SVG 这类矢量图。文件视图会显示 XML 源码，按 `o` 可用桌面查看器或浏览器打开，按 `p` 可复制路径；图片查看器加载失败时也可用 `p` 复制本地路径。
- **无法选择打开方式**：Linux 环境需要安装 `gio` 才能枚举已安装的应用；若系统仅有 `xdg-open`，则只支持以默认方式打开。在 SSH 或无图形界面的远端终端中不支持调起桌面应用，可按 `p` 复制路径到本地查看。
- **提示系统请求仍在处理中**：等待外部打开请求结束后再试。关闭查看器不会终止已交给系统的应用。
- **提示交付结果未知**：会话写入或同步失败。先检查磁盘空间和会话目录权限，再恢复会话核对已保存的结果，确定是否需要重新声明；结果不明确时避免重复交付。

## 性能问题

感觉滚屏、流式输出或大消息渲染明显变慢：

- 先缩小当前会话上下文规模（`/compact`，或为无关工作另开新会话）
- 尝试在不同终端中对比

渲染与流式输出的优化原理、以及如何采集 CPU profile 用于反馈，见[性能](./performance_CN.md)。

## 上下文压缩不触发 / 触发过频繁

**现象**：上下文使用率很高但一直没有压缩；或相反，频繁压缩影响使用体验。

排查步骤：

1. 确认 `context.compaction.threshold` 是否已设置且大于 0（0 表示关闭自动压缩）。
2. 检查 TUI 底部栏或信息面板的 `Context` 百分比。它按扣除预留余量后的**固定压缩预算**计算；模型的最大输出或独立输入上限可能使这个基数小于总窗口（详见 [上下文管理：上下文压缩](./context-management_CN.md#上下文压缩compaction)）。
3. 如果设置了 `context.compaction.reserved`，由于会先扣除预留再应用 `threshold`，自动压缩会在更低的绝对 token 数触发；若压缩过于频繁，可检查 reserved 是否设得过大。
4. 如果网关返回缺失或为 0 的用量数据，请开启 `log_level: debug`，并在自动压缩日志中查看 `estimated_input_tokens` 和 `effective_input_tokens`。

**注意**：loop 模式既不会改变自动压缩，也不会改变请求级上下文剪裁，两者都保持启用。

## 上下文剪裁误裁重要内容

**现象**：模型似乎「忘了」之前的工具输出，但会话文件里内容还在。

排查步骤：

1. 这是上下文剪裁（Reduction）的正常行为：每次 LLM 请求前，过时的工具输出会被从 prompt 中剪裁，但**不会修改**磁盘上的会话文件。
2. 仍然现行的 `read` 输出不会被剪裁。`read_like_age_turns` 和 `read_like_output_bytes` 只影响 `grep` / `glob` 等其他读取类输出；被标为过时或已被取代的读取需要重新读取。
3. 如果构建 / 测试日志仍然是重要上下文，可调高 `shell_success_bytes`。
4. 如果希望更保守的剪裁行为，整体调高各 `*_age_turns` 和 `*_bytes` 参数。

详见 [上下文管理：上下文剪裁](./context-management_CN.md#上下文剪裁reduction)。

## 请求被拒绝：`context length` / `input too large`

**现象**：provider 返回类似「context length exceeded」或「input too large」的错误。

排查步骤：

1. 确认模型 `limit.input` 和 `limit.context` 配置正确。如果 provider 公布了单独的输入上限，必须同时配置 `limit.input`。
2. 检查 `context.compaction.threshold` 是否过高导致自动压缩触发偏晚。
3. 增大 `context.compaction.reserved` 可提前触发压缩，避免请求被拒。
4. 如果频繁出现，可使用 `/compact` 立即手动压缩，或降低 `threshold` 提前触发自动压缩。
5. 在 `log_level: debug` 的日志中搜索 `oversize`，确认是否触发了 oversize recovery（压缩后再重试）。如果自动压缩已关闭，Chord 会停止并报告实际尝试过的所有候选模型都超过当前上下文，而不是无限重试。

## OAuth 账号池很大时启动慢

`auth.yaml` 中包含数百或数千个 OpenAI / ChatGPT OAuth 账号时，Chord 会在后台加载凭据元数据。仅缺少元数据不应阻止启动。

- 个人 Plus/Pro 账号可能只有 `user_id`，没有 `chatgpt_account_id`。这类账号仍可用于普通请求，但不会发送 `ChatGPT-Account-ID`，也不会参与依赖 account id 的 Codex usage / rate-limit polling。
- 若日志显示 `account_user_id mismatch` 或 `account_id mismatch`，说明配置里显式写出的身份和 token 自身能解析出的身份冲突；这类应修正或移除对应 credential。

手动转换 Codex/sub2api 导出的账号时，请保留能获取到的 `email`、`account_id` 和 `account_user_id`。需要逐项诊断时，运行 `chord doctor models`。

## 后台 job 的进程还在跑，但 `job_list` 里看不到

**症状**：`ps` 能看到某个 job 命令起出来的进程，但 `job_list` 显示没有活跃 job。

排查顺序：

1. job 可能已经结束了。`job_list` 默认只列正在运行和正在停止的 job，要看保留的终态 job 得传 `include_finished: true`，或者直接看这个 job 的完成卡片。
2. 进程可能已经脱离了这个 job 的进程组。job 管的是命令启动的整个进程组，留在组里的子进程会让 job 保持活跃；而调用 `setsid`、`setpgid` 的进程（会自我 daemon 化的工具，或包装层主动 detach）已经在 job 之外，不再受这个 job 的截止时间、`job_kill` 或会话清理约束，需要你自己停掉。
3. 直接写 `命令 &` 或 `nohup 命令 &` 不会脱组，因此不会自行逃逸；只有显式脱离进程组才会。Chord 不会为逃逸的进程扫描进程树。
4. 停止这个 job 时可能没能向进程组发信号。命令退出之后，只有命令退出那一刻记录到的某个成员仍在这个组里，Chord 才会向该进程组发信号；主动离组的成员不算数。没有这份依据时，停止会按「未能确认」报告，命令留下的进程则继续运行。可在日志里搜 `no member witness` 或 `no recorded member is still in the group`，并自己停掉这些进程。

## 何时检查日志

遇到以下问题时，优先查看日志：

- provider 请求失败但终端只显示摘要错误
- 上下文压缩未触发 / 上下文超限
- MCP / LSP 初始化异常
- hook 执行结果与预期不符
- headless 集成事件不完整

默认日志目录：`${XDG_STATE_HOME:-~/.local/state}/chord/logs/`。当前日志文件为 `chord.log`，轮转文件为 `chord.log.1` 和 `chord.log.2`。

可通过 `--logs-dir <path>` 或环境变量 `CHORD_LOGS_DIR=<path>` 覆盖。快速复现并收集日志：

```bash
chord --logs-dir ./chord-logs
```

## 导出内存与运行日志诊断

在 TUI 中按 `Ctrl+G` 导出诊断 ZIP，完成后提示会显示文件路径。日志扫描、堆采样和打包在后台执行；已有导出正在运行时，重复按键不会启动另一份导出。

包内的 `heap.pprof` 包含 Go 堆分配栈和采样计数，不包含对象内容。安装 Go 后，解压诊断包并运行：

```bash
go tool pprof -top heap.pprof
```

`metadata.txt` 记录堆采样时间、采样率，以及采样前后的 Go 内存统计；`tui-dump.txt` 保留按键时的界面和会话载荷快照。两者采样时间不同。普通导出不会强制垃圾回收（GC），堆 profile 的释放统计可能滞后最多两轮 GC；`HeapAlloc` 也包含尚未回收的垃圾，不能直接当作存活对象总量。

`runtime-log-tail.txt` 按日志头部的进程 ID 筛选当前进程，最多保留最近 240 行、约 256 KiB，扫描总量限制为 16 MiB，包含轮转文件。`metadata.txt` 会标明是否达到扫描或输出上限，以及是否发生读取错误。包内没有日志文件时，先查看这些状态，再到日志目录查找更早的记录。导出内容中的项目根目录、用户主目录和已识别的凭据会脱敏。

## 相关文档

- [快速开始](./quickstart_CN.md)
- [配置与认证](./configuration_CN.md)
- [权限与安全](./permissions-and-safety_CN.md)
- [Headless 集成](./headless_CN.md)
