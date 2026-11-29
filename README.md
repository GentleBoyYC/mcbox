<div align="center">

# mcbox

**Zero-config, single-binary Minecraft server appliance & TUI manager over SSH**

You SSH into a fresh VPS. You get a Minecraft server. Not a 300 MB web panel, not a
Docker tutorial, not a CrashLoopBackOff at 3 a.m.

[![Go Version](https://img.shields.io/github/go-mod/go-version/GentleBoyYC/mcbox?style=flat-square&label=go)](go.mod)
[![License](https://img.shields.io/badge/license-MIT-blue?style=flat-square)](LICENSE)
[![CI](https://img.shields.io/github/actions/workflow/status/GentleBoyYC/mcbox/ci.yml?branch=main&style=flat-square&label=ci)](../../actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/GentleBoyYC/mcbox?style=flat-square&label=release)](../../releases/latest)

![mcbox demo](docs/demo.gif)

</div>

---

## Why mcbox?

Most Minecraft tooling optimises for the wrong thing. A web panel gives you a
dashboard and adds a JVM, a reverse proxy, a database and a 300 MB Node process
to the same 2 GB VPS your server needs. Then the server gets OOM-killed and the
panel cheerfully reports "Restarting…".

`mcbox` is a **10 MB static binary that idles at ~11 MB of RAM**. It talks to the
Docker daemon directly over the socket and renders in your terminal. There is no
agent, no database, no web server, no port 8080 to expose.

It is opinionated about the four things that actually break self-hosted Minecraft
servers. Each of these is a bug we got wrong first, then encoded as a rule with a
unit test:

| What goes wrong | What everyone else does | What mcbox does |
| --- | --- | --- |
| **`CrashLoopBackOff`** after a few hours | Gives the JVM the whole machine, then the kernel OOM-kills it | Plans **two separate reserves** — one for the host, one for JVM off-heap — and refuses hosts under 1.5 GB |
| **Port already in use** | Fails at `docker compose up` | Pre-flight scans 25565 upward and proposes the first free port before anything is written |
| **World directory owned by root** | You `chown -R 1000:1000` and hope | Uses the image's `UID`/`GID` so its `chown -R /data` actually runs; never a compose `user:` |
| **Bedrock players can't join** | Publishes `19132/udp` only | Publishes **TCP *and* UDP**, because modern Geyser uses `nethernet`: TCP signalling, UDP media |

### The memory math, precisely

The naive plan — give the container all the RAM — is the single most common cause
of a Minecraft server dying overnight. `mcbox` computes two numbers, not one:

```
heap            = clamp(host_total - 900 MB, 1024 MB, 65536 MB)   # JVM -Xms/-Xmx
container_limit = min(heap + 384 MB, host_total - 256 MB)         # docker mem_limit
```

The **900 MB host reserve** keeps the kernel, `sshd` and the Docker daemon alive.
The **384 MB container headroom** absorbs metaspace, code cache, ~40 thread stacks
and Netty direct buffers. Set `mem_limit == MEMORY` and the JVM dies with exit
code 137 minutes after a clean boot — which is exactly what the crash parser
recognises and explains when it happens anyway.

Hosts below **1536 MB** are rejected with a specific reason instead of a generic
failure. The container limit is **never** the heap, and the difference is always
at least 256 MB. Both invariants are property-tested across every host size from
1.5 GB to 128 GB.

---

## Quick Start

**30 seconds, from a bare VPS:**

```bash
curl -fsSL https://raw.githubusercontent.com/GentleBoyYC/mcbox/main/scripts/install.sh | bash
```

That installs the binary, verifies its SHA-256 against the release checksums, and
offers to add an SSH-login hook. Reconnect and you land in the setup wizard.

**Then it asks five questions** — core, version, features, network, world source —
and does the rest:

```
  ▸ Host check     8.0 GB RAM · 4 cores · heap 7.1 GB · port 25565 free
  ▸ Core           Paper · 1.21.4
  ▸ Features       online-mode · whitelist · Geyser
  ▸ Network        China mirror / international
  ▸ World          fresh
  ▸ Deploy         pulling itzg/minecraft-server… done (34s)
```

When the deploy finishes it opens the dashboard straight away — no second command
to type. Press `Q` to hand the terminal back to bash.

**If a pull times out**, the wizard does not just print the Docker daemon's
`i/o timeout`. It explains the cause and the fix in both English and 简体中文, with
the exact `daemon.json` mirror block and the `mcbox wizard --cn` alternative. The
advice changes when CN mode is already on — telling a host that already has a
mirror to "configure a mirror" would be useless.

### Mainland China (中国大陆)

The blocking problem on an Alibaba/Tencent node is not bandwidth, it is that
`github.com/releases` and Docker Hub are unreachable. Both paths have a mirror,
and both keep their integrity checks:

```bash
# Binary through a GitHub proxy, falling back to GitHub direct
curl -fsSL https://raw.githubusercontent.com/GentleBoyYC/mcbox/main/scripts/install.sh \
  | bash -s -- --cn

# Or let it infer: TZ=Asia/Shanghai or MCBOX_CN=1 turns --cn on by itself
MCBOX_CN=1 curl -fsSL .../install.sh | bash
```

`--cn` tries `gh-proxy.com`, `mirror.ghproxy.com` and `ghfast.top` before falling
back to GitHub directly, and the release SHA-256 is **still** verified against the
checksums the release publishes — a mirror cannot substitute different bytes.

For the server image and the plugin APIs, `mcbox --cn` (or ticking the China
option in the wizard) prefixes the base image with `docker.1ms.run` and points
Modrinth/PaperMC at their mirrors. The generated compose file shows exactly what
it chose, so you can verify it with `grep image docker-compose.yml`.

<details>
<summary><b>Using your own registry mirror instead</b></summary>

The prefix is configurable, which is what a VPC-internal registry needs:

```bash
mcbox wizard --cn        # then override in the wizard, or:
```

Set `CNImagePrefix` on `core.ServerConfig` before generating the compose file, or
edit the `image:` line directly — mcbox never rewrites a compose file it did not
generate. A prefix with a path (`registry.example.com/mirror`) and a port
(`registry.example.com:5000`) both work; a prefix with a scheme (`https://…`) is
rejected with an explanation.

</details>

### Getting out, and staying out

| Action | How |
| --- | --- |
| **Exit to the native shell** | Press `Q` (or `Ctrl+C`) in any screen |
| **Reopen the panel** | Type `mcbox` |
| **Skip the hook for one session** | `MCBOX_DISABLE=1 ssh you@host` |
| **Skip the hook permanently** | `touch ~/.mcbox/disabled` |
| **Remove the hook** | `sudo ./install.sh --uninstall-hook` |
| **Pin a version** | `… \| bash -s -- --version v0.1.0` |

The login hook fires for an **interactive shell on an SSH session** — `scp`,
`rsync` and `ssh host 'cmd'` are untouched. It also fires after `sudo -i`, where
sudo has stripped `SSH_CONNECTION` from the environment; `SUDO_USER` and a
parent-process check cover that case and `su -`.

It cannot loop: `MCBOX_LAUNCHED` is exported before `mcbox` starts, and
`~/.bashrc` is not re-sourced when a foreground child exits, so pressing `Q`
leaves you at a normal prompt.

### Without the installer

```bash
git clone https://github.com/GentleBoyYC/mcbox && cd mcbox
go build -o mcbox ./cmd/mcbox
./mcbox            # wizard if undeployed, dashboard if deployed
./mcbox doctor     # non-interactive diagnosis, safe over SSH, no TTY needed
```

---

## The interface

A full-screen AltScreen TUI. Number keys or `Tab` switch panels; `Q` always exits
cleanly and restores your terminal.

| Panel | What it does |
| --- | --- |
| **`1` Console** | Live log stream with error-keyword highlighting, plus an RCON input |
| **`2` Worlds & Backups** | Timestamped backups, one-key restore, safe `.zip` world import |
| **`3` Plugins** | Modrinth search, compatible-version pick, one-key install |
| **`4` Doctor & Control** | Start / stop / restart, compose summary, crash-log scan |

The header is a single line at every width from 60 columns up, and colour carries
state rather than decoration — slate greys for structure, emerald healthy, amber
warning, crimson error. No emoji: wide glyphs render at inconsistent widths and
shear the layout over SSH. That is enforced by tests, not convention.

The key bar is always visible and always English:

```
[1-4] Tabs  [R] Restart  [S] Stop  [B] Backup  [Q] Exit to Shell
```

**Header degrades instead of wrapping.** At 120 columns it shows a CPU figure, a
memory bar and `3074 / 3139 MB`; at 80 it drops the bar and shortens the figures
to `3074/3139M`; at 60 it shows CPU only. The identity (server name and address)
is truncated last, never wrapped — a two-line header would push the panels down
and the footer off the screen.

**The footer cannot scroll away.** The viewport height is computed as
`max(5, termHeight - chromeHeight)`, and every panel is padded or clamped to
exactly that height. A first-world generation bursting thousands of lines scrolls
*inside* the console region; the header, tab bar and key bar stay pinned.

**The address shown is the one players can use.** On a cloud VM the interface
holds a private VPC address (`172.19.0.12`), so mcbox probes several public-IP
services concurrently with a 1.5 s budget and displays the routable
`public-ip:port`. If every probe fails it falls back to the local address rather
than showing nothing, and the dashboard marks it as private.

**Exiting leaves the terminal clean.** Before handing control back, mcbox drains
any pending terminal reply (the `ESC[?1;0c` answer to the DA1 device-attribute
query). Without that, bash reads the leftover sequence as input and the prompt
comes back with a literal `1;0c` in front of it.

**The wizard does not smudge.** It runs in inline mode, so huh redraws by moving
the cursor back over the previous frame — which only works if the frame height is
known exactly. Two rules keep it that way: every form is built with an explicit
width (`min(terminal, 78)`), and no option label exceeds 45 characters (details
live in the description above the list). A wrapped label used to make huh
miscount the frame, so each `↓` press left the previous options on screen; both
rules are enforced by tests, including a structural one that fails if a form is
ever constructed without the width helper.

---

## Architecture

Strict one-way dependencies. `core` is pure domain logic and imports **nothing**
but the standard library; `infra` never imports `core` or `ui`. This is verified
in CI with `go list -deps`, not by review.

```mermaid
graph TD
    subgraph cmd["cmd/mcbox"]
        CLI["cobra CLI<br/>bare · wizard · dashboard · doctor · version"]
    end

    subgraph ui["internal/ui"]
        Theme["theme.go<br/>palette · badges · bars"]
        Wizard["wizard.go<br/>5-step Huh setup"]
        Dash["dashboard.go<br/>Bubble Tea panels"]
    end

    subgraph core["internal/core — pure, stdlib only"]
        Config["config.go<br/>ServerConfig · memory planner"]
        Compose["compose.go<br/>deterministic compose.yml"]
        Crash["crash_parser.go<br/>exit code → Diagnosis"]
    end

    subgraph infra["internal/infra"]
        Sys["sysinfo · portcheck"]
        Dock["docker.go<br/>Docker SDK · stats · logs · RCON"]
        World["world.go<br/>zip import · backup"]
        Plug["plugins.go<br/>PaperMC Fill v3 · Modrinth v2"]
    end

    CLI --> ui
    Wizard --> core
    Wizard --> infra
    Dash --> core
    Dash --> infra
    Theme --> core
    core -.->|"never"| ui
    infra -.->|"never"| core
    infra -.->|"never"| ui

    style core fill:#eef7ee,stroke:#4a9d5f
    style infra fill:#eef2f7,stroke:#4a7d9d
    style ui fill:#f7f4ee,stroke:#9d7f4a
```

<details>
<summary><b>Why the boundaries matter</b></summary>

`core` is where the rules live — memory planning, compose generation, crash
diagnosis. It has no I/O, so it can be tested without Docker, a network or a
terminal, and it is the only package most contributors ever need to touch.

`infra` is where the outside world leaks in: the Docker socket, `/proc/meminfo`,
archives, HTTP APIs. It doesn't import `core` because the reverse would create a
cycle the moment `core` needed a host probe — and because the two concerns
change for different reasons.

`ui` is the only package allowed to depend on both. It holds no rules.

</details>

### Engineering highlights

- **786 unit tests, 0 failures.** Hermetic by design: no Docker daemon, no
  network, no TTY. `go test ./...` on a laptop and on a runner behave identically.
- **Zip Slip hardened.** Archive entry names are validated *before a single byte
  is written*: `..` as **any** path component (not just leading), absolute paths,
  Windows drive letters, UNC prefixes, NUL bytes, and symlink/hardlink entries.
  Extraction is staged and only renamed into place after `level.dat` is found, so
  a failed import leaves the previous world bit-for-bit intact.
- **Deterministic compose output.** Every scalar is double-quoted because YAML 1.1
  parses an unquoted `19132:19132` as a base-60 integer. `mem_limit` and
  `memswap_limit` are pinned equal so a box fails fast instead of thrashing.
- **Crash diagnosis, not just logs.** Exit code 137, `OutOfMemoryError` variants
  (heap / metaspace / native thread), `UnsupportedClassVersionError`,
  port conflicts, missing plugin dependencies — each maps to a structured
  `Diagnosis` with a cause and a concrete fix.
- **Release binaries are verified.** The installer downloads `checksums.txt`
  first and refuses to continue if it is missing or the digest mismatches.

<details>
<summary><b>Verification status — what is not proven</b></summary>

Being explicit about the gaps is more useful than a wall of green checkmarks:

- The TUI has never run against a real terminal in CI: AltScreen entry/restore,
  SIGWINCH resize and real key delivery are untested. `View` is a pure function,
  so layout is verified; the *terminal handoff* is not.
- The Docker paths (`Up`, `Stats`, `Logs`, `SendCommand`, `rcon-cli`) have never
  executed against a live daemon. Wiring and message handling are tested with
  synthetic messages; the formula and the parse logic are unit-tested.
- PaperMC and Modrinth responses are covered by fixtures, not live calls.
- The installer's privileged path (real root install into `/usr/local/bin`,
  `uname -m` detection on ARM) has not been exercised; the `~/.bashrc` hook
  logic has, against a throwaway `HOME`.

</details>

---

## Contributing

```bash
git clone https://github.com/GentleBoyYC/mcbox
cd mcbox
go test ./...        # 786 tests, ~35s, no external services
gofmt -l . && go vet ./...
```

If you are changing a rule, change it in `internal/core` and add the test that
would have caught the bug. If you are changing the compose output, note that
`internal/core/compose_test.go` pins the exact bytes — that is deliberate.

Please read [`CLAUDE.md`](CLAUDE.md) for the architecture and the guardrails the
project enforces, and [`scripts/README.md`](scripts/README.md) before touching
the installer.

## License

[MIT](LICENSE) © 2026 GentleBoyYC

Not affiliated with Mojang, Microsoft, PaperMC or GeyserMC. Minecraft is a
trademark of Mojang Synergies AB.
