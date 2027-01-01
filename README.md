<div align="center">

# CD-Switcher

**Switch between Claude Desktop accounts from the menu bar or system tray.**

[![CI](https://github.com/lavluda/cd-switcher/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/lavluda/cd-switcher/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/lavluda/cd-switcher?sort=semver)](https://github.com/lavluda/cd-switcher/releases/latest)
[![Downloads](https://img.shields.io/github/downloads/lavluda/cd-switcher/total)](https://github.com/lavluda/cd-switcher/releases)
[![Platforms](https://img.shields.io/badge/platform-macOS%20%7C%20Linux-informational)](#install)
[![Go version](https://img.shields.io/github/go-mod/go-version/lavluda/cd-switcher)](https://github.com/lavluda/cd-switcher/blob/main/go.mod)
[![License](https://img.shields.io/github/license/lavluda/cd-switcher)](https://github.com/lavluda/cd-switcher/blob/main/LICENSE)
[![Open issues](https://img.shields.io/github/issues/lavluda/cd-switcher)](https://github.com/lavluda/cd-switcher/issues)

[Install](#install) · [How it works](#how-it-works) · [Modes](#modes) · [Tabs](#tabs) · [Other AI tools](#other-ai-tools) · [Usage](#usage) · [Build](#build) · [Safety notes](#safety-notes) · [Contributing](#contributing)

</div>

A tiny menu-bar / system-tray app that switches the logged-in account of **Claude
Desktop** and relaunches it signed into the account you pick. Built for people who
juggle two (or more) Claude accounts and prefer the desktop app, which has no
native multi-account support.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/home-dark.png">
  <img src="docs/screenshots/home-light.png" alt="Home tab: the active account's session and weekly limits, other accounts with Switch buttons, usage by tool, and recent sessions">
</picture>

## Highlights

- **Switch accounts in one click.** Your current account is saved first, and a failed switch rolls back.
- **Or keep them side by side,** with one Claude window for each account.
- **See your limits.** Session and weekly usage for every account, with alerts and optional auto-switch.
- **Look after your other AI tools.** Usage, logins, providers, MCP servers, skills and instructions
  for Claude Code, Codex and more, in one panel.

## Install

On macOS, with [Homebrew](https://brew.sh):

```sh
brew install --cask lavluda/tap/cd-switcher
```

Homebrew asks you to trust `lavluda/tap` the first time you install from it. That installs `CD-Switcher.app`. Launch it from Spotlight, or run `open -a CD-Switcher`.

On Linux, download `cd-switcher-linux-amd64.tar.gz` from the
[latest release](https://github.com/lavluda/cd-switcher/releases/latest), unpack it and run its
installer. It installs for your user only, so it needs no root:

```sh
tar xzf cd-switcher-linux-amd64.tar.gz
sh cd-switcher-*-linux-amd64/install.sh        # add --uninstall to remove it again
```

That puts `cd-switcher` in `~/.local/bin` and adds it to your app menu. On
Debian or Ubuntu, the runtime extras are:

```sh
sudo apt-get install libsecret-tools xdg-utils   # secret-tool for usage stats, xdg-open for cdswitcher:// links
```

The tray icon is a StatusNotifierItem (the AppIndicator protocol), so it needs
a panel that hosts one. KDE Plasma does out of the box and GNOME does with the
AppIndicator extension. Window managers whose bar only has an XEmbed tray,
such as i3 with i3bar or polybar, need a bridge: run
[snixembed](https://git.sr.ht/~steef/snixembed) before CD-Switcher (for i3,
`exec --no-startup-id snixembed` in your config). With no tray host at all,
CD-Switcher opens its panel as an ordinary window at start; closing that
window quits the app.

Install Claude Desktop itself from [Anthropic's apt repository](https://code.claude.com/docs/en/desktop-linux)
(beta, Debian 12+ and Ubuntu 22.04+). CD-Switcher starts `claude-desktop` from
your `PATH`, or `claude` if that is missing.

To build from source instead, see [Build](#build).

## How it works

Claude Desktop stores a single logged-in identity in one data directory:

| OS | Data directory |
|----|----------------|
| macOS | `~/Library/Application Support/Claude` |
| Windows | `%APPDATA%\Claude` |
| Linux | `~/.config/Claude` |

The account lives in `Cookies` (the `.claude.ai` `sessionKey`), `config.json`
(`oauth:tokenCache*`), and the local web-storage dirs. Those secrets are encrypted
with a **per-app OS key** (macOS Keychain / Windows DPAPI / Linux libsecret) that's
identical across profiles on the same machine — so **switching accounts** swaps the
files wholesale and never decrypts anything.

Fetching usage stats (below) is the one exception: it transiently decrypts a
profile's cached OAuth token, in memory, to call Claude's own usage API.

A **profile** is a snapshot of that data directory (minus pure caches). Switching:

1. Quit Claude Desktop and wait until it has fully exited (file locks).
2. Snapshot the current account back into its profile (preserves local state).
3. Swap the target profile's snapshot into the live directory (with rollback on
   failure).
4. Relaunch Claude Desktop.

Snapshots and config live under `<user-config-dir>/cd-switcher/`.

MCP servers and extensions (`claude_desktop_config.json`, `Claude Extensions`,
and the extension install lists) stay in the live data directory. Switching
accounts does not replace them, and side-by-side windows symlink those files
back to the same copies.

## Modes

**Switch accounts** (the default) is the flow above: one Claude window, and
picking an account quits, swaps, and relaunches.

**Side by side** quits that window and opens each account with its own
`--user-data-dir`, so more than one Claude window can stay open. Turn it on
on the General tab. Claude has to accept a second process; if a window does not stay
open, switch back to one account.

Control-Option-S opens the next account (macOS only). Right-clicking the tray
icon can also switch to, or open, the account with the most session room left.

## Tabs

Clicking the tray icon opens a panel. Its General, Switching and Accounts
tabs cover Claude Desktop; the tabs for the other tools are described under
[Other AI tools](#other-ai-tools).

**General** — switching mode, limit alerts, open at login, automatic
update checks, the agent inbox, the terminal app, and export/import. Limit alerts notify you once when a session or
weekly limit reaches 80% (or 70% or 90%); the notice stays quiet until that
window resets, or until usage falls back under the line. Choose Off to
silence it.

**Switching** — auto-switch and how accounts appear:

- **Show every account in the menu bar** draws one compact colored swatch per
  account, with a ring around the active one, instead of a single app icon.
  Takes effect with more than one account.
- **Switch accounts automatically** switches away from the active account the moment its
  session usage reaches the chosen percent, to the account with the most room
  left or, if you prefer, the one whose weekly limit resets soonest (so that
  allowance is spent before it expires). "Skip in auto-switch" on an account
  card keeps an account out of it. It fires once per limit window, does
  nothing in side-by-side mode (where every account is already open), and
  needs at least two profiles.

**Accounts** — every captured account with its live plan meters, a chart of
the last day of session usage on a 0-100% axis, and the switch, reorder,
rename, and remove actions.

![Accounts tab: a card for each account with session and weekly limits and a chart of the last day](docs/screenshots/accounts.png)

## Other AI tools

CD-Switcher also looks after the command-line tools you use next to Claude
Desktop. Each one has a tab in the panel.

**Usage.** Today, the last 7 or the last 30 days of Claude Code, Codex, OpenCode
and Antigravity use, read from local session logs and databases on this machine: estimated
cost at API list prices, requests, tokens and cache hits, a chart by hour or
day (click a figure to chart it), and tables by model and by project. Those
logs are only read; nothing leaves the machine. Cursor does not keep a token
log, so the page also shows the included-usage percent from the Cursor
account signed in on this Mac. That request goes only to Cursor. When the
account returns a per-request history, those requests join the same chart and
model table.

![Usage tab: estimated cost, requests, tokens and cache hits over 30 days, with a daily cost chart](docs/screenshots/usage.png)

**Claude Code login.** "Switch Claude Code login too" (Switching) gives
each account its own CLI login: the Keychain item on macOS,
`~/.claude/.credentials.json` on Linux and Windows. Only the account keys
move; MCP sign-ins and plugin secrets stay put. The switch waits for Claude Code's own locks, so it
never races a token refresh. Quit open `claude` sessions before switching.
A login is saved under the account it belongs to, even when another one is
active, for example after you add an account. When CD-Switcher cannot be sure,
as on an account's first CLI sign-in, it asks before the switch whether to save
the login for the active account. If you say no, or do not answer within two
minutes, only Claude Desktop switches: the CLI stays signed in as it is and no
saved login changes. An automatic switch can wait those two minutes too. `/logout` in Claude Code discards the login in use.

**Claude Code limits.** "Read limits from Claude Code" (Switching) makes
CD-Switcher Claude Code's statusline command. Claude Code reports each
account's session and weekly limits there after every reply; CD-Switcher
records them and then runs the statusline you already had, so nothing
changes on screen. Meters then stay current without polling Anthropic.

**Codex, Copilot & Antigravity.** Save the Codex login you use now, or sign in to another
ChatGPT account (Codex opens your browser). Switching swaps
`~/.codex/auth.json` under Codex's own lock, or the Keychain item when Codex
is set to keep its login there; restart running `codex` sessions
afterwards. Each account shows its session and weekly limits, and
auto-switch moves Codex to the account with the most room too. When a GitHub
Copilot editor plugin is signed in on this Mac, its premium-request
allowance shows up as well. For Google Antigravity, live rate limits and quota
meters for Gemini Models, Claude/GPT models, and Gemini 4 Argon are fetched from the
local language server daemon, alongside session tokens, cache hits, and estimated costs
parsed from local session transcripts.

**Providers.** Point Claude Code or Codex at another model API: OpenRouter,
Bedrock, Vertex, Microsoft Foundry, a local Ollama, LM Studio, llama.cpp or vLLM server, or any
compatible endpoint. Only the endpoint, key and model settings change, in
`~/.claude/settings.json` (Claude Code picks this up live) or
`~/.codex/config.toml` (next Codex start). Switching back to Official puts
back what was there before. The tab also lists shell variables such as
`ANTHROPIC_BASE_URL` that would override the choice, with a button to comment
the line out, and four Claude Code switches: hide Claude attribution, tool
search, auto-update, and the artifact tool.

**MCP.** One list of MCP servers, written into Claude Code, Claude Desktop,
Codex, Cursor, OpenCode, Gemini CLI and Antigravity in each one's own format. On first
start CD-Switcher reads in the servers those tools already have. Tick a tool
to add a server there; untick to remove it. An entry is rewritten only when
you edit it, so tool-specific options in it survive.

**Skills.** Install skills from a GitHub path (for example
`anthropics/skills/skills/pdf`), a zip or a local folder. They go to `~/.agents/skills`,
which Codex, Gemini CLI, Cursor, OpenCode, Qwen Code and Antigravity read, and are linked
into `~/.claude/skills` for Claude Code. "Share with every tool" does the same
for a skill that only Claude Code had.

**Instructions.** One set of global instructions written to `CLAUDE.md`,
`AGENTS.md`, `GEMINI.md`, `QWEN.md` and `~/.gemini/config/AGENTS.md` for the tools you tick. Your existing
files are read in on first start; nothing is written until you choose Use.

**Agent inbox.** Turn it on in General and the menu lists your Claude Code,
Codex, Cursor and OpenCode sessions: working, needs you, or done. You get one
notification when a session asks for permission and one when it finishes.
On macOS, clicking a session or its notification brings forward the app it
runs in, when the hook identifies that app (not the exact chat or window).
Notification clicks require the app bundle, as launched by `make run`.
It works by
adding a small hook for a few events to `~/.claude/settings.json`,
`~/.codex/hooks.json` and `~/.cursor/hooks.json`, and a plugin at
`~/.config/opencode/plugins/cd-switcher.js`. Your other hooks stay as they
are, and turning the inbox off removes only CD-Switcher's. Codex asks you to
trust new hooks once: run `/hooks` in Codex after turning the inbox on.
Cursor has no permission hook, so a Cursor session stays "working" until it
finishes. OpenCode picks up the plugin the next time it starts.

**Terminal and links.** The Open in Terminal buttons at the bottom of Home
start Claude Code, Codex or OpenCode in your terminal app, or activate
Antigravity; only the tools installed on this machine get a button. Export writes
providers, MCP servers,
skills and instructions to a file for another Mac; accounts and API keys are
never exported. `cdswitcher://v1/import?resource=provider|mcp|skill` links
add a provider, MCP servers or a skill after you confirm what they contain.
On Linux and Windows the app registers the link type for your user when it
starts.

## Usage

```sh
make run        # builds and launches; on macOS, uses an app bundle for the notification logo
```

A tray icon appears. On Linux without a tray host the panel opens as a
window instead (see [Install](#install)).

- **First run** offers to capture the account you're currently signed into,
  and (on macOS and Linux) asks once whether to open CD-Switcher at login
  (on Linux, through an entry in `~/.config/autostart`). The General tab
  can change that answer later.
- **Add account** quits Claude, saves the current account, and opens a fresh
  login. Sign into the other account, then choose **Save account** on Home.
  **Cancel** there drops the new login and switches back.
- Click **Switch** next to an account on Home or the Accounts tab to switch to it.

### Usage stats

Home shows the active account's session and weekly limits, with a compact
line for each other account. The **Accounts** tab shows every
limit window Claude returns (session, week, and model windows such as Opus),
extra usage as real spend, and token totals when the usage response includes
them. Claude's plan API reports how full each limit is, not a token ledger,
so a percentage is the real reading unless token counts are present. Stats
refresh every few minutes, or when you press Refresh. This is
best-effort: only the **active** account's stored token is guaranteed fresh,
so inactive profiles may show `—` until a refresh succeeds. Windows uses
DPAPI and Linux uses libsecret for the same decrypt.

The first fetch triggers a one-time macOS Keychain prompt ("cd-switcher wants
to access Claude Safe Storage") — approving it grants persistent read access
for future fetches. To revoke: open **Keychain Access.app**, search "Claude
Safe Storage", open the generic-password item's **Access Control** tab, and
remove cd-switcher (or re-enable "Confirm before allowing access"). After
revoking, usage stats fail soft to `—` until re-approved.

## Updates

CD-Switcher checks GitHub once a day for a newer release and shows **Update
available: vX.Y.Z** in the tray menu when there is one, opening the release
page when clicked. **Check for Updates** runs one on demand, and the General
tab turns the daily check off. The check only reads GitHub's public release
metadata.

On macOS the row reads **Install update: vX.Y.Z** instead. Clicking it downloads
that release's disk image from GitHub, checks that the app in it is signed by the
same team as the installed one, swaps it in and relaunches. If that is not
possible, it opens the release page.

Released binaries are stamped with their tag at build time. A local `make
build` reports its version as `dev` and never claims to be out of date.

## Build

```sh
make build      # native (macOS/Linux/Windows — run on the target OS)
make mac-app    # macOS dev bundle with the app icon and native notifications
make windows    # prints the fyne-cross command; Fyne cannot cross-compile without cgo
make install    # Linux: build, then install for your user (make uninstall removes it)
make test       # unit tests (snapshot/restore, usage parsing, icons, update checks)
```

The UI uses Fyne (OpenGL + cgo), so every binary is built on its target OS.
On Debian or Ubuntu, a Linux build needs these packages:

```sh
sudo apt-get install gcc pkg-config libgl1-mesa-dev xorg-dev libxkbcommon-dev libayatana-appindicator3-dev
```

A link error such as `cannot find -lXxf86vm` means one of these is missing
(`xorg-dev` pulls in that library). Builds are tested on Debian 13 with i3.

A Windows build needs [fyne-cross](https://github.com/fyne-io/fyne-cross) or a
Windows host with a C toolchain. `make windows` only prints that command.

## Code signing policy

After project approval, free code signing is provided by
[SignPath.io](https://about.signpath.io/), with a certificate by
[SignPath Foundation](https://signpath.org/). The
[repository owner](https://github.com/lavluda) maintains the code, reviews
contributions, and approves signing requests.

CD-Switcher keeps account profiles on the device. Usage and token refresh
requests go to the relevant account provider when those features are enabled.
Update checks fetch public release metadata from GitHub. See
[Safety notes](#safety-notes) for how local account data is handled.

Maintainers: see [RELEASING.md](RELEASING.md) for the macOS and Windows release steps.

## Safety notes

- Every file CD-Switcher edits for another tool is parsed first and left
  alone if it does not parse. Only the keys it was asked to change are
  written; key order, comments in TOML, and symlinked dotfiles are kept. The
  first time it changes a file, the original is copied to
  `<user-config-dir>/cd-switcher/backups/first-write/`. These copies can hold
  API keys. Older versions also put copies of CD-Switcher's own files there,
  with saved Codex logins and provider keys, and removing an account or provider
  does not remove its copy. CD-Switcher never reads the folder, so you can delete
  it when you no longer want the originals.
- Provider API keys are kept in an owner-only file next to the config, and
  written owner-only into the tool's own settings when that provider is in
  use.

- Claude must be **fully quit** before any swap; the app waits, escalates once,
  and aborts without touching files if it can't exit.
- Every restore backs up the live directory first and rolls back on error. A
  switch cut off by a crash or power loss is undone at the next start or switch.
  Anything in the way by then is moved to `Claude.recovered-<date>` beside
  Claude's data folder. A backup left there by an older version is renamed to
  `Claude.old-backup-<date>`. CD-Switcher tells you about both. They can hold a
  login and are never cleaned up, so delete them once you have what you need.
- Only one CD-Switcher runs at a time, so two can never swap the same files.
- Caches (`Cache`, `GPUCache`, `blob_storage`, `sentry`, …) and the local sandbox
  VM image (`vm_bundles`, multiple GB) are never copied — Claude regenerates them,
  and copying them per profile would bloat snapshots and risk filling the disk.
- Account labels are entered by you — emails live only inside encrypted blobs.
- Usage stats decrypt a profile's cached OAuth token in memory to call
  Anthropic's usage API. On macOS the key comes from the Keychain; on Windows
  from DPAPI; on Linux from libsecret. When an idle account's token is near
  expiry, a refresh grant is requested and, if the server rotates the refresh
  token, that new grant is written back into the profile's encrypted
  `config.json`. The access token itself is not logged. Fetches stay infrequent
  (every few minutes) because the endpoint is undocumented.

## Status / roadmap

- Switch accounts is the default. Side by side is the other mode on the General tab.
- Update notifications work from v0.2.0 on: earlier binaries were built
  without a stamped version, so they never report themselves as behind.
- macOS releases are signed with a Developer ID and notarized (see
  [RELEASING.md](RELEASING.md#macos-release)).

## Contributing

Bug reports and pull requests are welcome. For a large change, please
[open an issue](https://github.com/lavluda/cd-switcher/issues) first. Run `make test` before you send a pull request.

## License

[Apache-2.0](LICENSE)
