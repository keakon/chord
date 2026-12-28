# Platform Support

<!-- description: Which Chord features work on macOS, Linux, Windows, and WSL, and what to install for each. -->

Chord is developed and tested primarily on macOS. Other platforms work to varying degrees: most features are platform-agnostic, but a few depend on OS-specific machinery and degrade or no-op elsewhere. This page lists where features really work, where they fall back, and what to install on each OS.

## Quick matrix

| Feature                                             | macOS | Linux        | Windows        | WSL             |
| --------------------------------------------------- | ----- | ------------ | -------------- | --------------- |
| Core TUI (modes, transcript, sessions)              | ✅     | ✅            | ⚠️ (best-effort) | ✅               |
| `chord headless` JSON control plane                 | ✅     | ✅            | ✅              | ✅               |
| Worktrees (`chord --worktree`, `chord worktree …`)  | ✅     | ✅            | ✅              | ✅               |
| `prevent_sleep` (idle-sleep prevention) | ✅ | ⚠️ (logind / GNOME) | ⚠️ (power policy) | ⚠️ (Linux only) |
| `ime_switch_target` (auto IM switch on mode change) | ✅[^im]| ⚠️[^im-linux]| ✅[^im-win]    | ⚠️[^im-wsl]     |
| `desktop_notification` (terminal notifications)       | ⚠️[^osc] | ⚠️[^osc] | ⚠️[^osc]    | ⚠️[^osc]      |
| Clipboard image/PDF attachment (`Ctrl+V` / `Alt+V`) | ✅     | ⚠️[^clip]   | ⚠️[^clip]      | ⚠️[^clip]       |
| Terminal-rendered images (Kitty / iTerm2)           | ⚠️[^img]| ⚠️[^img]  | ⚠️[^img]      | ⚠️[^img]        |
| LSP — gopls / typescript / rust-analyzer            | ✅[^lsp]| ✅[^lsp]   | ✅[^lsp]      | ✅[^lsp]        |
| LSP — Pyright with project venv auto-discovery      | ✅[^py-unix] | ✅[^py-unix] | ✅[^py-win] | ✅[^py-unix] (WSL Linux venvs only — see below) |
| MCP servers (stdio / HTTP)                          | ✅     | ✅            | ✅              | ✅               |

[^im]: Requires the `im-select` binary in `PATH` (`im-select.exe` on Windows). Install separately; Chord ships only the integration, not the binary itself.
[^im-linux]: `im-select` is a macOS-first tool; on Linux you need a compatible build or a wrapper script with the same CLI.
[^im-win]: Use `im-select.exe` (e.g. from <https://github.com/daipeihust/im-select#-windows>).
[^im-wsl]: Inside WSL, IM switching usually targets the host (Windows) IM. You typically run `im-select.exe` over interop and may need PATH or wrapper setup.
[^osc]: Notification support is a terminal capability, not an OS capability. Chord auto-selects a notification escape sequence by terminal (OSC 9 or OSC 777). Some terminals may ignore unsupported sequences; see [Terminal compatibility](#terminal-compatibility) below.
[^clip]: `Ctrl+V` / `Alt+V` reads the system clipboard through a native backend. Availability still depends on the local display/clipboard environment; remote SSH sessions usually expose the remote host clipboard, not the terminal client's clipboard. Windows Terminal reserves `Ctrl+V`, so use `Alt+V` there and in WSL sessions hosted by it.
[^img]: Image rendering currently auto-detects Kitty graphics and iTerm2 inline images (kitty and Ghostty use Kitty; WezTerm uses iTerm2; other terminals are asked whether they support Kitty graphics, except macOS Terminal and the Linux console, which mishandle the query). When the terminal does not support those, image attachments are still sent to the model but are not previewed in the TUI. `tmux` / `zellij` / GNU `screen` are disabled by default for safety.
[^lsp]: Requires the relevant language server installed locally (e.g. `gopls`, `typescript-language-server`, `rust-analyzer`). Chord does not bundle them.
[^py-unix]: On Unix-like systems Chord searches upward from the LSP root for the nearest `.venv/bin/python`, `venv/bin/python`, or `env/bin/python`.
[^py-win]: On Windows Chord probes `.venv\Scripts\python.exe`, `venv\Scripts\python.exe`, `env\Scripts\python.exe`.

Legend: ✅ supported · ⚠️ supported with caveats · ❌ not supported / no-op.

## Per-feature details

### `prevent_sleep`

`prevent_sleep: true` requests sleep prevention on the host running Chord while the main agent or a SubAgent is working. The request is released once all agents have been idle for one second. It applies to TUI, headless, and ACP; remote clients do not control their own machine's power. Omitted or `false` leaves power management untouched. The first-run wizard offers this option on macOS, Linux, and Windows, with **No** as the default.

- **macOS:** uses `caffeinate -i`, bound to the Chord process lifetime, to inhibit system idle sleep.
- **Linux:** independently requests logind `idle/block` and GNOME session `suspend` inhibition over local Unix D-Bus sockets. Either available service can provide partial coverage: logind covers its `IdleAction`, while GNOME covers session suspension. GNOME inhibition can also prompt during user-requested suspend; users can override it. No GNOME idle inhibitor is requested, so Chord does not request changes to screen blanking or locking. KDE and other desktops are only covered by any available logind IdleAction inhibition. Containers, SSH, and servers depend on available local services; Chord does not use forwarded or TCP D-Bus connections.
- **Windows:** requests `SystemRequired` through the Windows power API. Device policy still applies. On battery-powered Modern Standby devices, system/execution requests terminate five minutes after the system sleep timeout expires; a successful API request does not guarantee indefinite protection.
- **WSL:** only requests available Linux services; it cannot prevent the Windows host from sleeping. Other platforms are unsupported.

Chord does not request that the display stay on. This setting does not guarantee protection against manual sleep, lid closure, shutdown, administrator overrides, forced policies, or low-battery protection. Service or authorization failures are logged and do not stop agent work. Chord does not change persistent power settings.

### `ime_switch_target`

When you switch from Insert mode to Normal mode, Chord can call `im-select` (or `im-select.exe`) to switch to a configured input method (typically the system English layout) and restore the previous one when you switch back to Insert.

On supported platforms, the first-run setup wizard can also ask for this value. Skip it unless you actively use a non-Latin IME and want more reliable Normal-mode shortcuts.

```yaml
# ~/.config/chord/config.yaml
ime_switch_target: com.apple.keylayout.ABC          # macOS example
# ime_switch_target: 1033                           # Windows example (locale id)
```

Install `im-select` separately. The variable name is just a string: Chord passes it verbatim to `im-select`, so the format depends on the platform-specific tool.

### `desktop_notification` (terminal notifications)

When enabled, Chord emits terminal notification escape sequences when the agent actually ran and then stopped (a completed, cancelled, or loop-finished turn, or all SubAgents finishing) and for permissions, questions, Handoff, loop decisions, and notify-protocol corrections waiting for input. User-initiated navigation that settles into idle (session / model-pool / MCP switches, idle slash commands) stays silent. There is no Chord-side notifier daemon; the terminal is responsible for surfacing the notification.

Chord auto-selects the protocol by terminal. Unsupported terminals usually ignore the sequence.

In practice:

- **Ghostty / WezTerm / Windows Terminal**: Chord attempts **OSC 777**
- **iTerm2**: Chord uses **OSC 9**
- **Other terminals**: Chord conservatively falls back to **OSC 9**

Inside `tmux` you may need `set -g allow-passthrough on` for notifications to reach the host terminal.

Most terminals (including Ghostty and iTerm2) suppress notification banners and sounds while they are the focused application, so an OSC notification sent while you are looking at the terminal is usually silent. Chord therefore pairs every notification with a terminal bell (BEL), which terminals treat as an attention signal instead of a notification. Set `desktop_notification_foreground: false` if you want everything silent while the terminal is focused.

Bell sound is off by default in many terminals and how to enable it varies per terminal/system:

- **Ghostty (macOS ≥ 1.3, GTK ≥ 1.2)**: add `bell-features = system,audio` to the Ghostty config (system plays the alert sound; `audio` can also play a custom file via `bell-audio-path` and `bell-audio-volume`). Other features like `attention` (Dock bounce) and `title` (🔔 prefix) are enabled by default.
- **iTerm2**: *Settings → Profiles → Terminal → Notification Center alerts*; silence can be toggled per-profile, and "Silence bell" must be off for the bell to reach the notification center.
- **kitty**: `enable_audio_bell` / `visual_bell_duration` in `kitty.conf`.
- **tmux**: bells are routed through `monitor-bell`/`bell-action` per window; set `set -g bell-action any` to be alerted in other windows.
- **Windows Terminal**: bells play the system sound by default; configure or mute it in Terminal settings → Advanced → Bell notification style.

Terminals not listed here may ignore BEL entirely or only flash the window; check the terminal's own documentation for bell/attention options.

### Clipboard image/PDF attachment

`Ctrl+V` or `Alt+V` reads an image or PDF from the system clipboard and adds it as an attachment. The read and any image conversion run asynchronously, so the TUI remains responsive; sending is temporarily held until the read finishes. Ordinary terminal paste events, including the usual macOS `Cmd+V`, are text-only and never probe clipboard attachments.

Chord reads the clipboard through each platform's own backend: the native library on Linux and Windows, and the system `osascript` on macOS. Clipboard PNG is preferred, then TIFF on macOS, followed by JPEG, WebP, BMP, and GIF. Formats other than PNG and JPEG are converted to one of the two; any image longer than 2000px on its longest edge is scaled down, PNG and JPEG included (animated WebP and GIF use their first frame). If both PDF and image representations are present, PDF takes priority. If no supported attachment is available, Chord shows a warning and does not fall back to text.

Inline image attachments are capped at 5 per composer message. Literal placeholder text like `[image1]` is not special by itself; only Chord-inserted inline placeholders are backed by real attachments.

Common cases:

- **macOS + iTerm2 / WezTerm / Ghostty**: use `Ctrl+V` for clipboard attachments and `Cmd+V` for text.
- **macOS + cmux**: use `Ctrl+V` for clipboard attachments. `Cmd+V` may be intercepted by cmux and converted into pasted temporary-file path text.
- **Linux Wayland / X11**: `Ctrl+V` uses the local clipboard when the compositor exposes data-control or an X11/XWayland display is available.
- **Windows Terminal / WSL hosted by it**: use `Alt+V`; Windows Terminal reserves `Ctrl+V` for ordinary text paste by default. WSLg BMP clipboard images are normalized before attachment.
- **Inside tmux / SSH**: the Chord process reads the clipboard of the machine where it runs, not automatically the terminal client's clipboard.

On macOS the probe runs in a short-lived `osascript` process, so the clipboard framework never loads in Chord itself and its memory is reclaimed as soon as the read finishes. Nothing extra needs to be installed: the read is built into `chord`.

Copying an image from the fullscreen image viewer (`y`) uses the same platform backends (`osascript` on macOS, the native clipboard library on Linux and Windows) and writes PNG bytes at the image's original resolution.

When clipboard attachment access is unavailable, you can still bind `insert_attach_file` and attach images/PDFs by path from the composer.

### Terminal-rendered images

Chord currently auto-detects and enables:

- **Kitty graphics**: kitty and Ghostty are recognized from their environment. Any other terminal is asked once at startup whether it supports the Kitty graphics protocol, so terminals such as Rex work without terminal-specific setup.
- **iTerm2 inline images** (iTerm2, WezTerm)

If neither protocol is available, image attachments are still sent to the model and shown as a one-line label in the TUI; clicking an image opens it with the system's default image viewer.

Notes:

- **Sixel is not currently implemented as a Chord backend**
- **Inside `tmux` / `zellij` / GNU `screen`, image preview is conservatively disabled by default** to avoid common passthrough / placeholder issues
- Advanced users can override auto-detection with `CHORD_IMAGE_BACKEND=kitty|iterm2|none`, plus `CHORD_IMAGE_INLINE=0|1` and `CHORD_IMAGE_FULLSCREEN=0|1`
- If a terminal answers the Kitty graphics query but shows boxes or stray characters instead of images in messages, set `CHORD_IMAGE_INLINE=0` to keep labels in messages while still opening images in the fullscreen viewer

### Pyright venv auto-discovery

Pyright's workspace root is discovered by walking upward from the edited file to the checkout or workspace boundary. At each directory Chord checks `pyrightconfig.json`, `pyproject.toml`, and `requirements.txt`, and also treats a directory containing a valid Python virtual environment (`.venv`, `venv`, or `env` with a `bin/python` on Unix-like systems or `Scripts\python.exe` on Windows) as a root signal. Markers are checked before the environment signal in the same directory, and the nearest directory with either wins. An explicit `root_markers` list replaces all of these default signals, including the environment signal. This lets a nested Python project without its own project metadata start Pyright at the directory holding its environment instead of the repository root.

When no Python interpreter is configured for Pyright, Chord then searches upward from that LSP root for a local venv, stopping at the checkout or workspace boundary. At each directory it checks these paths in order:

- Unix-like (macOS, Linux, WSL): `.venv/bin/python` → `venv/bin/python` → `env/bin/python`
- Windows: `.venv\Scripts\python.exe` → `venv\Scripts\python.exe` → `env\Scripts\python.exe`

WSL auto-discovery intentionally **does not** pick up Windows venvs under `Scripts\python.exe`. If you work inside WSL, create a Linux venv inside WSL, or set `python.pythonPath` explicitly under `lsp.pyright.options`.

If no local venv is found, Chord can reuse one from a [linked Git worktree with matching dependency files](./customization.md#lsp).

## Terminal compatibility

Most "this works on macOS but not on my Linux box" reports really come down to the terminal emulator, not the OS. Recommended terminals where Chord behaves best:

- **iTerm2** (macOS): image preview, terminal notifications, clipboard image paste
- **Ghostty** (cross-platform): image preview, terminal notifications (tries OSC 777)
- **WezTerm** (cross-platform): image preview, terminal notifications (tries OSC 777), clipboard image paste
- **kitty** (Linux/macOS): image preview, terminal notifications
- **Windows Terminal**: fine as a general TUI host; image protocols and notifications depend on its version and the host chain
- **macOS Terminal.app** works for basic TUI use, but it does **not** reliably deliver modified `Enter` keys (for example `Shift+Enter`). Use `Ctrl+J` for newline in the composer, or switch to iTerm2 / Ghostty / WezTerm for full key behavior.

Key disambiguation note: in terminal multiplexers like `tmux` / `zellij`, modified keys such as `Shift+Enter` can be lost or rewritten unless the host chain is configured for extended keys. When in doubt, use `Ctrl+J` for newline (it works everywhere).

`tmux` and `screen` add a layer between Chord and your terminal; some features (terminal notifications, certain image flows) require explicit pass-through configuration, and Chord currently disables image preview by default inside `tmux` / `zellij` / `screen`.

## What Windows users should expect

Chord runs on Windows but is not the primary platform. Concretely:

- TUI works in modern terminals (Windows Terminal, WezTerm).
- `prevent_sleep` requests system sleep prevention, subject to device power policy; see the limits above.
- `ime_switch_target` works with `im-select.exe`.
- File paths in tool calls follow Windows conventions; backslashes are preserved verbatim.
- `shell` (foreground commands and background jobs) remains non-interactive on Windows too, but timeout/cancellation cleanup uses direct process termination instead of Unix-style session/process-group control; descendant process cleanup may therefore be less complete than on Unix.
- If you hit a Windows-specific bug, it is more likely to be undiscovered than a deliberate limitation. Capture a diagnostics bundle with `Ctrl+G` and report it.

## What WSL users should expect

WSL behaves like Linux for the most part:

- Chord runs as a Linux binary inside WSL; sessions and config use Linux paths (`~/.config/chord/`, etc.).
- `prevent_sleep` only affects available Linux services; Windows host power settings remain separate.
- `ime_switch_target` typically goes through Windows interop (`im-select.exe`).
- Pyright venv auto-discovery uses **Linux** venvs (`.venv/bin/python` etc.) inside WSL; Windows-style `Scripts\python.exe` venvs are intentionally not selected.
- Terminal capabilities depend on the Windows terminal hosting WSL (Windows Terminal, WezTerm).

## Reporting platform-specific issues

When reporting a bug that you suspect is platform-related, include:

- OS and version
- Terminal emulator and version
- Whether you are inside `tmux` / `screen` / WSL
- A diagnostics bundle (`Ctrl+G`)

See [Troubleshooting: When to check logs](./troubleshooting.md#when-to-check-logs) for the log location and [Exporting memory and runtime diagnostics](./troubleshooting.md#exporting-memory-and-runtime-diagnostics) for the bundle layout.

## Related

- [Configuration & Auth](./configuration.md)
- [Customization](./customization.md)
- [Troubleshooting](./troubleshooting.md)
