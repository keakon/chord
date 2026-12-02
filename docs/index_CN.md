# Chord 文档

**更快、更省、更轻的终端 Coding Agent。**

六款编程 Agent 用同一模型（`DeepSeek-V4.1-Flash-1017`）完成同一 DeepSWE v1.1 任务（给 `httpx` 添加流式 JSON 迭代接口），Chord 用时最短、成本最低：6m37s，估算成本 ￥0.348，耗时和成本约为 Claude Code 的 1/3。完整对比表和测量条件见[性能](./performance_CN.md)。

单个会话只占几十 MB 内存，配置不高的电脑也能同时跑多个 Agent。

[快速开始](./quickstart_CN.md)带你安装、接入模型并完成第一个任务。查看已有账号或 API 是否支持，见[账号与 API 支持](./model-choice_CN.md#账号与-api-支持)。默认配置下，Chord 会直接修改文件和执行命令；使用 `delete` 删除文件，或通过 `apply_patch` 删除、移动文件时，需要确认。想让其他操作也先审批再执行，见[权限与安全](./permissions-and-safety_CN.md)。

[English](./index.md)

## 开始使用

- [快速开始](./quickstart_CN.md)：安装并完成第一个任务
- [使用指南](./usage_CN.md)：日常操作、会话恢复、长任务与并行工作
- [快捷键](./keybindings_CN.md)：查找按键和自定义键位

## 配置模型

- [配置与认证](./configuration_CN.md)：配置文件、凭据、模型池与字段参考
- [按工作选模型](./model-choice_CN.md)：按预算和角色选渠道与模型
- [模型配置](./model-configs_CN.md)：通过目录接入模型、刷新目录、配置自定义网关
- [推理与思考](./reasoning_CN.md)：选择思考设置，了解用量影响
- [上下文管理](./context-management_CN.md)：了解压缩、剪裁和长会话调优

## 工具与安全

- [权限与安全](./permissions-and-safety_CN.md)：设置审批规则，了解操作风险
- [内置工具](./tools_CN.md)：查找工具名、用途和重要限制
- [编辑工具](./edit-tools_CN.md)：理解文件修改、部分成功和重试
- [图片生成与编辑](./image-generation_CN.md)：配置图片模型池，生成或编辑图片并保留原图

## 扩展与集成

- [扩展与定制](./customization_CN.md)：配置角色、技能、代码诊断和外部工具
- [外部 Agent](./external-agents_CN.md)：把子任务交给外部 Claude Code 或 Google Antigravity CLI
- [Hooks](./hooks_CN.md)：自动通知、检查和处理工具结果
- [项目记忆](./project-memory_CN.md)：沉淀可跨会话复用、便于审阅的项目记忆
- [Headless 集成](./headless_CN.md)：从脚本或其他界面控制 Chord
- [ACP Agent 模式](./acp_CN.md)：提供 Agent Client Protocol，让 ACP 客户端直接调用 Chord

## 示例配置

- [配置示例](./examples/index_CN.md)：按场景选择完整配置
- [最小可用](./examples/examples-minimal_CN.md)：一个服务商、一个模型池
- [Codex + LSP](./examples/examples-codex-workstation_CN.md)：登录、代码诊断和审查角色
- [OpenAI 兼容网关](./examples/examples-openai-compat_CN.md)：多密钥和备用接口
- [团队方案](./examples/examples-team_CN.md)：项目配置和多角色分工

## 查阅与排障

- [CLI 参考](./cli_CN.md)：命令、选项和示例
- [目录与路径](./paths_CN.md)：配置、会话、缓存放在哪里，哪些可以删
- [环境变量](./environment_CN.md)：路径、代理和调试设置
- [平台支持](./platforms_CN.md)：按系统查找功能差异
- [性能](./performance_CN.md)：实测数据、测试条件和变慢时的排查
- [常见问题排查](./troubleshooting_CN.md)：从症状找到下一步操作
- [术语表](./glossary_CN.md)：查找文档中的术语
