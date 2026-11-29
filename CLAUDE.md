# Project: mcbox (Zero-Config Minecraft Server Appliance & TUI Manager)

## 1. Product Vision
`mcbox` is a lightweight, single-binary, zero-dependency Go CLI & TUI appliance for deploying, diagnosing, and managing containerized Minecraft servers (`itzg/minecraft-server`) over SSH.
- **Core UX**: When a user connects via SSH, `mcbox` takes over the terminal. If no server exists, it runs an interactive setup wizard. Once deployed, it launches a real-time TUI dashboard with live logs, resource metrics, world backup/import, plugin browser, and a clean exit to the native Linux shell.
- **Key Pain Points Solved**: Eliminates Docker CrashLoopBackOff (OOM memory calculation, UID/GID volume permission alignment), port mapping failures (pre-flight port checks & firewall inspection), and complex setup.

## 2. Tech Stack (STRICTLY ENFORCED)
- **Language**: Go 1.23+
- **CLI Framework**: `github.com/spf13/cobra`
- **Interactive Wizard**: `github.com/charmbracelet/huh`
- **Full-Screen TUI Dashboard**: `github.com/charmbracelet/bubbletea` + `github.com/charmbracelet/lipgloss` + `github.com/charmbracelet/bubbles`
- **Container Orchestration**: Official Docker Engine SDK (`github.com/docker/docker/client`) + `docker-compose.yml` generator for portability.
- **Base Server Image**: `itzg/minecraft-server:latest` (handles Java version selection, Paper/Purpur/Vanilla downloads, EULA, and RCON).

## 3. Architecture & Directory Boundaries
Strict separation of concerns is mandatory. **Business logic MUST NOT import TUI/CLI packages.**

```text
mcbox/
├── cmd/mcbox/
│   └── main.go                 # Entrypoint, SSH login hook check, routes to Wizard or Dashboard
├── internal/
│   ├── core/                   # Pure domain models & business logic (NO UI imports)
│   │   ├── config.go           # ServerConfig struct, safe JVM/memory calculator
│   │   ├── compose.go          # Generates deterministic, crash-proof docker-compose.yml
│   │   └── crash_parser.go     # Parses container exit codes & Minecraft crash logs
│   ├── infra/                  # OS, Network, Docker & External API interactions
│   │   ├── sysinfo.go          # Reads host RAM (/proc/meminfo or gopsutil), CPU, disk
│   │   ├── portcheck.go        # TCP/UDP port availability & firewall status checks
│   │   ├── docker.go           # Docker SDK wrapper (pull, up, stop, logs stream, stats)
│   │   ├── world.go            # Zip import/export, directory chown/chmod alignment, backups
│   │   └── plugins.go          # Modrinth / Hangar API client (with mirror URL support)
│   └── ui/                     # Charm TUI layer (imports core & infra, never vice-versa)
│       ├── theme.go            # Minimalist Apple/Keynote-inspired Lip Gloss color palette
│       ├── wizard.go           # Huh-based multi-step setup form
│       └── dashboard.go        # Bubble Tea real-time multi-tab dashboard
├── scripts/
│   └── install.sh              # One-line installer + safe ~/.bashrc SSH takeover hook
├── CLAUDE.md
└── go.mod
```

## 4. Engineering & Aesthetic Guardrails
1. **Crash-Proof Memory Math**: Never allocate 100% of host RAM to Minecraft. Always reserve at least 800MB–1024MB for host OS and JVM overhead (`safe_mc_ram = max(1024MB, host_total_ram - 900MB)`). Reject deployment if host RAM is below 1.5GB.
2. **External APIs**:
   - Use **PaperMC Fill v3 API** (`https://fill.papermc.io/v3/projects/paper`) if querying Paper versions directly (do NOT use deprecated v2 endpoints).
   - Use **Modrinth API v2** (`https://api.modrinth.com/v2/search`) for plugin search, supporting configurable base URLs for mirror acceleration.
3. **Minimalist TUI Design**: Use a clean, restrained color palette (slate grays, soft emerald for healthy/running, amber for warnings, crimson for errors). No cluttered emojis or noisy ASCII art. Every TUI screen MUST display a clear `[Q] Exit to Linux Shell` keybinding.
4. **Testing**: Every package in `internal/core/` MUST include `*_test.go` unit tests covering edge cases (e.g., low memory host, occupied port 25565, invalid zip archive).
5. **Error Handling**: Never swallow errors silently. Wrap errors with actionable human-readable hints (`fmt.Errorf("port 25565 in use: %w", err)`).