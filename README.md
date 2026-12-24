# gt-hub

Centralized WebSocket Hub, WebTerminal service, reverse agent cluster manager, and MCP server for Gemini Terminal (`gt`).

Built as a single static `CGO_ENABLED=0` Go binary (`gt`) that embeds the React 18 + Vite Web UI (`internal/web/dist`) and serves the Hub server, host Agent daemon, CLI, and Model Context Protocol (MCP) server from one executable.

## Features

- **Single Static Binary (`gt`)**: Zero runtime dependencies — includes Hub, reverse Agent, CLI, and embedded Web UI.
- **Centralized WebSocket Hub (`gt hub`)**: Multiplexed WebSocket endpoints for browser terminals, reverse agent tunnels, CLI streaming exec, and TCP/HTTP reverse proxy forwarding.
- **Web Terminal UI**: Built-in React 18 + xterm.js + Monaco Editor SPA with multi-host management, split panes, file manager, script drawer, cron scheduler, and audit logs.
- **Docker/kubectl-style CLI (`gt`)**: Multi-context Hub management, remote streaming/interactive command execution, resumable file copy, background task management, distributed cron, port forwarding, network speedtest, and MCP server (`stdio` & HTTP).

## Installation

### macOS / Linux (One-Line Installer)

Install from a running Hub (automatically configures Hub context):
```bash
curl -fsSL http://<hub-host>:8000/install.sh | bash
```

Or install directly from GitHub Releases:
```bash
curl -fsSL https://raw.githubusercontent.com/Tonyogo/gt-hub/main/scripts/install-gt.sh | bash
```

Optional environment variables:
- `GT_VERSION`: Pin a release version (e.g. `v2.0.0`, default `latest`).
- `GT_INSTALL_DIR`: Custom install directory (defaults to `/usr/local/bin` when writable, otherwise `~/.local/bin`).
- `GT_NO_MODIFY_PATH=1`: Skip adding `GT_INSTALL_DIR` to shell profile.

### Windows (PowerShell Installer)

From a running Hub:
```powershell
irm "http://<hub-host>:8000/install.ps1" | iex
```

Or directly from GitHub Releases:
```powershell
irm "https://raw.githubusercontent.com/Tonyogo/gt-hub/main/scripts/install-gt.ps1" | iex
```

### Manual Download

Prebuilt archives and `SHA256SUMS.txt` for `linux-x64`, `linux-arm64`, `darwin-x64`, `darwin-arm64`, `win32-x64`, and `win32-arm64` are published on [GitHub Releases](https://github.com/Tonyogo/gt-hub/releases).

### Build from Source

Requires Go 1.26+ and Node.js 20+ (only to build the `frontend/` SPA bundle).

```bash
# Build frontend + embed into host single binary (./dist/gt)
bash scripts/build-go.sh

# Build all 6 platform release archives + SHA256SUMS.txt under dist/releases/
bash scripts/build-go.sh --all

# Skip frontend rebuild during Go-only iteration
bash scripts/build-go.sh --skip-frontend
```

## Running the Hub Server

```bash
# Start Hub server on default port 8000
gt hub

# Alias: gt server
gt hub --host 0.0.0.0 --port 8000 --key <your-strong-secret>
```

Available flags for `gt hub` (and `gt server`):
- `--host`: Bind host address (default: `GT_HOST` env or `0.0.0.0`)
- `-p, --port`: Listen port (default: `PORT` env or `8000`)
- `-k, --key`: Admin secret key (default: `ADMIN_SECRET_KEY` / `GT_KEY` env or `gt-hub`)
- `--no-ui`: Disable Web UI static hosting
- `--log-level`: Log level (default: `LOG_LEVEL` env or `info`)
- `--time-zone`: Server timezone (default: `TIME_ZONE` / `TZ` env or `Asia/Shanghai`)

> **Production Security**: When `NODE_ENV=production` or `GT_ENV=production` is set, `gt hub` refuses to start with an empty or default (`gt-hub`) secret key unless `GT_ALLOW_INSECURE_NO_AUTH=true` is explicitly provided.

## CLI Overview

### Authentication (`gt auth`, `gt login`, `gt logout`)

```bash
# Authenticate against Hub server and save credentials
gt auth login http://localhost:8000 <secret-key>

# Authenticate for a specific named context
gt auth login http://hub.prod.example.com <prod-key> -c prod

# View connection and authentication status
gt auth status

# Log out of current context (or all contexts with --all)
gt auth logout
gt auth logout --all
```

### Multi-Context Management (`gt config`)

```bash
# List all configured contexts (* marks active context)
gt config get-contexts

# Show current active context
gt config current-context

# Switch to another context
gt config use-context prod

# Create or update a named context
gt config set-context staging --server http://staging-hub:8000 --key staging-secret

# Delete a context (active context falls back to default)
gt config delete-context staging

# View full configuration (keys masked by default, or use --raw)
gt config view
```

### Remote Cluster Management (`gt nodes`, `gt ps`, `gt exec`, `gt cp`, `gt task`)

```bash
# List connected hosts (shortcut: gt ps)
gt nodes
gt ps                       # Shortcut for gt nodes
gt nodes -a                 # Include offline nodes
gt nodes prune              # Remove offline hosts

# Execute command on a remote host (streaming output with exit code forwarding)
gt exec my-server uptime
gt exec -it my-server bash
gt exec -d my-server "sleep 30"    # Run detached in background

# Copy files between local machine and remote host
gt cp ./file.txt my-server:/tmp/file.txt
gt cp my-server:/var/log/app.log ./app.log

# Inspect and manage remote execution tasks
gt task ls my-server
gt task logs -f my-server <task-id>
gt task kill my-server <task-id>
```

### Distributed Cron (`gt cron`)

```bash
gt cron ls my-server
gt cron add my-server --name daily-check --cron "0 2 * * *" --cmd "df -h"
gt cron pause my-server <job-id>
gt cron resume my-server <job-id>
gt cron run my-server <job-id>
gt cron logs -f my-server <job-id>
gt cron rm my-server <job-id>
```

### Reverse Proxy, Port Forwarding & Speedtest (`gt forward`, `gt proxy`, `gt speedtest`)

```bash
# Forward local port(s) to a remote node or target service
gt forward my-server 8080:80

# Start a local HTTP/HTTPS forward proxy routing through a remote node
gt proxy my-server -p 1080

# Benchmark latency, jitter, bandwidth, and outbound connectivity
gt speedtest my-server
```

### Local Machine Agent (`gt agent`)

```bash
gt agent name [new-name] # View or configure persistent agent node name
gt agent start           # Start the background reverse agent daemon
gt agent stop            # Stop the running agent daemon
gt agent restart         # Restart the agent daemon
gt agent status          # View daemon status (running/stopped, PID, version)
gt agent logs -f         # Follow daemon logs
```

### Version Information & Diagnostics (`gt -v`, `gt version`)

```bash
# Fast local client version
gt -v

# Full diagnostic output querying active target Hub server
gt version

# Offline client-only version / JSON output
gt version --client
gt version --json
```

### Model Context Protocol (`gt mcp`)

Expose cluster management, remote execution, file operations, and cron tools over MCP (`stdio` or Hub HTTP `/api/terminal/mcp`). See [docs/mcp.md](docs/mcp.md).

```bash
gt mcp
gt mcp --read-only --nodes web-1,web-2
```

## Release & Versioning

Git tags (`vX.Y.Z`) are the single source of truth for versioning:

- Local builds (`bash scripts/build-go.sh`) resolve the version from `git describe --tags --abbrev=0` (stripping leading `v`), falling back to `dev`, or `--version <ver>` when overridden.
- Pushing a `v*` tag triggers [`.github/workflows/release.yml`](.github/workflows/release.yml) with [`.goreleaser.yaml`](.goreleaser.yaml) to build all 6 platform archives + `SHA256SUMS.txt` and publish the GitHub Release to `Tonyogo/gt-hub`.
