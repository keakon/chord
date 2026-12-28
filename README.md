<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="./assets/logo/chord-wordmark-dark.svg">
    <img src="./assets/logo/chord-wordmark-light.svg" alt="Chord" width="360">
  </picture>
</p>

<p align="center">
  <strong>English</strong> · <a href="./README_CN.md">简体中文</a>
</p>

<p align="center">
  <strong>A faster, cheaper, lighter terminal coding agent.</strong><br>
  In one measured coding task, Chord was <strong>the fastest and cheapest of six agents.</strong><br>
  Chord 0.8.1's interactive app shell used 39 MB after loading 200 messages on macOS 15.3.2 (arm64); this is an estimate for that measured scenario.
</p>

<p align="center">
  <a href="./docs/quickstart.md">Quickstart</a> ·
  <a href="./docs/model-choice.md#supported-accounts-and-apis">Model access</a> ·
  <a href="./docs/configuration.md">Configuration</a> ·
  <a href="https://keakon.github.io/chord/">Docs site</a>
</p>

<p align="center">
  <a href="https://github.com/keakon/chord/actions/workflows/ci.yml"><img src="https://github.com/keakon/chord/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/keakon/chord/releases"><img src="https://img.shields.io/github/v/release/keakon/chord?display_name=release" alt="Release"></a>
  <a href="./go.mod"><img src="https://img.shields.io/github/go-mod/go-version/keakon/chord" alt="Go Version"></a>
  <a href="./LICENSE"><img src="https://img.shields.io/github/license/keakon/chord" alt="License"></a>
</p>

<p align="center">
  <img src="./docs/assets/screenshot.png" alt="Chord terminal UI: tool calls, patches, and diagnostics on the left; model, usage, todos, and changed files on the right" width="900">
</p>

## Measured results

Six coding agents completed the same [DeepSWE v1.1 task](https://deepswe.datacurve.ai/data/v1.1/tasks/httpx-streaming-json-iteration) with the same model (`DeepSeek-V4.1-Flash-1017`). Chord was fastest and cheapest:

| Harness | Time | Estimated cost |
|---------|------|------|
| Chord 0.8.1 | **6m37s** | **$0.052** |
| deepseek-harness 0.1.5-rc.1 | 9m50s (1.49×) | $0.079 (1.51×) |
| pi 0.85.1 | 10m22s (1.57×) | $0.086 (1.65×) |
| Codex 0.154.0 | 17m01s (2.57×) | $0.139 (2.67×) |
| mini-swe-agent 2.4.6 | 18m29s (2.79×) | $0.125 (2.40×) |
| Claude Code 2.1.272 | 22m25s (3.39×) | $0.166 (3.17×) |

After loading 200 messages, Chord uses 39 MB of memory (Codex: 47 MB; Claude Code: 216 MB). These numbers come from one task and one memory test, so yours will differ; see [Performance](./docs/performance.md#measured-results) for token breakdowns and test conditions.

## Three-step setup

### 1. Install

On macOS or Linux with [Homebrew](https://brew.sh):

```bash
brew install keakon/tap/chord
chord --version
```

<details>
<summary>Other install methods: install script, Windows, Go</summary>

On Linux and macOS without Homebrew:

```bash
curl -fsSL https://raw.githubusercontent.com/keakon/chord/main/scripts/install.sh | bash
chord --version
```

On Windows, download the archive from [GitHub Releases](https://github.com/keakon/chord/releases), extract it, and put `chord` on your `PATH`.

With Go 1.27.5 or newer:

```bash
go install github.com/keakon/chord/cmd/chord@latest
```

`go install` puts the binary in `$(go env GOPATH)/bin`, so make sure that directory is on your `PATH`. See [Quickstart](./docs/quickstart.md#install-with-go) for the PATH fix.

</details>

For upgrades and unblocking a downloaded binary on macOS, see [Quickstart](./docs/quickstart.md#1-install).

### 2. Start in your project

Open your project in an interactive terminal:

```bash
cd my-project
chord
```

On the first run, a setup wizard asks for your model API URL, model name, and API key, or lets you [sign in with Codex OAuth](./docs/cli.md#chord-auth-provider). See [supported accounts and APIs](./docs/model-choice.md#supported-accounts-and-apis) to check whether your keys or accounts work.

### 3. Send your first task

> [!IMPORTANT]
> By default, Chord edits files and runs commands without asking. File deletions through `delete` and deletions or moves through `apply_patch` require confirmation. To approve other actions first, set up [permission rules](./docs/permissions-and-safety.md) before sending a task.

Describe your task and press <kbd>Enter</kbd>. Start by asking about your project:

```text
Explain this project's main modules and how to run its tests. Do not change any files yet.
```

Press <kbd>Esc</kbd> to enter Normal mode, then press <kbd>q</kbd> twice within two seconds to quit. Run `chord --continue` from the same project directory next time to resume the most recent session.

## Features

- [Multi-agent workflows](./docs/usage.md#multi-agent-focus-switching): after you [define subagent roles and grant the main role delegation permission](./docs/configuration.md#agent-config), the main agent delegates subtasks in parallel or in sequence. Subagents report back when done. Focus a SubAgent task to select its own model pool with `/models`; `/models --agent <name> <pool>` sets the default for new tasks of that role. Press <kbd>Shift</kbd>+<kbd>Tab</kbd> to cycle through agents in [sidebar order](./docs/usage.md#agents-block).
- [Declarative workflows](./docs/configuration.md#declarative-workflows): enable workflows in global config, then run a saved plan with `/workflow`.
- [Background commands](./docs/tools.md#reading-background-output) have numeric IDs such as `35`. Use the ID to read new output or stop the command.
- [Shell job notifications](./docs/usage.md#shell-job-notifications): child processes of Chord-owned Shell jobs can run `chord notify` to report `notice`, `needs_attention`, or `blocked` events to the agent that started the job. Each job gets its own credentials.
- [Long sessions that fit](./docs/context-management.md): Chord trims bulky old tool output before each request. Model requests can list the path once per group of built-in `grep` results. Near the limit, it compacts history and archives the original. The [context gauge](./docs/usage.md#usage-block) starts at `0` and marks estimates with `≈`.
- [Automatic model fallback](./docs/configuration.md#model-pools-selecting-providermodel) lets another model take over when a request fails. Chord skips routes with configuration or parameter errors for the rest of the request. Retries continue through the pool in configured order and skip models that are cooling down.
- [Model diagnostics](./docs/cli.md#chord-doctor-models): `chord doctor models` probes one representative model per configured provider and reports success, latency, and token usage when the endpoint reports it.
- [Approve before it runs](./docs/permissions-and-safety.md): `allow` / `ask` / `deny` rules per tool and command decide which actions wait for confirmation.
- [Import existing sessions](./docs/usage.md#importing-external-sessions): bring your Claude Code, Codex, or OpenCode history into Chord and continue working.
- Compatible terminals can show when Chord needs your attention (OSC 7501) and [reopen a saved session after a restart](./docs/usage.md#terminal-session-restore) (OSC 7577).
- [Headless](./docs/headless.md) and [ACP](./docs/acp.md): use `chord headless` for external interfaces or `chord acp` with editors such as Zed.

## Find a guide

- [Quickstart](./docs/quickstart.md): install, connect a model, and complete your first task
- [Usage](./docs/usage.md): everyday controls, session recovery and takeover, long tasks, and parallel work
- [Model configuration](./docs/model-configs.md) · [Configuration examples](./docs/examples/index.md): connect models or custom gateways, including [Responses over WebSocket](./docs/configuration.md#responses-websocket-transport)
- [Model diagnostics](./docs/cli.md#chord-doctor-models): test model connections and compare configured names with those reported by the endpoint
- [Permissions & Safety](./docs/permissions-and-safety.md): choose which actions need approval, review project configuration changes and [verify WebFetch egress in shared deployments](./docs/permissions-and-safety.md#webfetch-network-egress)
- [Customization](./docs/customization.md): configure multiple agents, [load edited skills](./docs/customization.md#explicit-loads), set up [code diagnostics and Python environment discovery](./docs/customization.md#lsp), and connect external tools
- [Hooks](./docs/hooks.md): run commands on Chord events, including when delegated tasks start or settle
- [Headless](./docs/headless.md): control Chord from another interface with `chord headless`
- [ACP agent mode](./docs/acp.md): drive Chord from ACP clients such as Zed with `chord acp`
- [Troubleshooting](./docs/troubleshooting.md) · [Full documentation index](./docs/index.md)

## Project links

- Companion project: [keakon/chord-gateway](https://github.com/keakon/chord-gateway)
- [Contributing](./CONTRIBUTING.md)
- [Changelog](./CHANGELOG.md)
- [Issues](https://github.com/keakon/chord/issues)

## Platform support

Chord is developed and tested primarily on macOS. Linux works well, and Windows mostly works but may have undiscovered bugs. See [Platform support](./docs/platforms.md) for per-feature differences.

## Acknowledgements

Chord is built on [Bubble Tea](https://github.com/charmbracelet/bubbletea), with design and feature inspiration from Claude Code, Codex, OpenCode, and Crush. Most of its development was assisted by GPT-5.4/5.5. Thanks to the many community-run API proxies on [linux.do](https://linux.do/) for providing token access.

## License

MIT License. See [LICENSE](./LICENSE).
