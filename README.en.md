# Ferry

[简体中文](README.md)

Ferry deploys backend applications, static sites, and container services to Linux over SSH, runs them with systemd, and ships a unified desktop operations workbench.

[Download Ferry](https://github.com/shelbeii/ferry/releases/latest) · [5-minute quickstart](docs/en/quickstart.md) · [Configuration reference](docs/en/config.md)

![Ferry desktop workbench showing the shop project and application tabs](docs/images/hero-workbench.png)

## What you can do

- **Multi-stack builds and safe rollouts**: Select apps in the desktop app or run `ferry deploy prod`. Deploy Spring Boot JARs, native Linux executables, static sites, Python, Node.js backends, .NET, single-container Docker (`type: docker`), Docker Compose stacks (`type: compose`), and scheduled jobs (`job`). Ferry runs preflight checks, verifies artifacts, uploads incrementally (fat-JAR dependency reuse, Docker layer streaming, multi-stream chunking), checks service health, and rolls back failed starts automatically. Supports canary & batch rollouts with traffic-drain hooks (`rollout.drain`), two-slot zero-downtime switching, team-shared `age`-encrypted secrets, and automatic HTTPS certificates.
- **All-in-one server operations**: Manage multiple projects and standalone SSH connections (with `ProxyJump`, SOCKS5/HTTP proxies, `~/.ssh/config` import, and interactive MFA) from a single desktop workbench featuring 6 themes, a global overview, `Ctrl+K` command palette, SSH terminal (tabs, snippets, broadcast input), sudo-capable file manager, SSH tunnels (`-L` / `-R` / `-D`), built-in browser, network speed test, and server clock sync. Manage server software and runtimes (JDK / Node.js / Python / .NET), ports and firewalls (`firewalld` / `ufw` / `iptables` / `nftables` / Docker port guard), server alerts with 24h/7d metric charts, encrypted off-site backups (MySQL / PostgreSQL / Redis / MongoDB / SQLite / paths with `age` public-key ransomware protection and S3 storage), and audit trails.
- **Multi-engine database client & AI / MCP**: Connect directly or over SSH tunnels to MySQL / MariaDB, PostgreSQL, Redis / Valkey, MongoDB, local & remote SQLite, SQL Server, ClickHouse, DM8, KingbaseES, OceanBase, and TiDB, with SQL autocomplete, EXPLAIN plan analysis, and server-side migrations. Use the built-in AI assistant or connect coding agents (Claude Code, Cursor, VS Code, Codex) via MCP with human-in-the-loop approvals (including MCP Apps inline cards). The built-in assistant can optionally auto-approve a single eligible app start, stop, or restart per explicit message on a non-production project target. Production targets and standalone connections do not support auto-confirm; production targets, dangerous SQL/Redis statements, and MCP database writes require individual approval every time (non-production, non-dangerous DB writes in the built-in assistant may optionally opt into 5-minute identical-statement reuse for the same target). Separate [MCP settings](docs/guides/ai-mcp.md) determine which requests external editors can approve.

## Screenshots

### Global workbench overview & SSH tunnels

![Ferry global workbench overview showing projects, SSH connections, tunnels, and recent tasks](docs/images/overview-light.png)

### Multi-engine database client

![Ferry built-in database client browsing tables across multiple engines](docs/images/db-client.png)

### Built-in AI assistant

![Ferry AI assistant diagnosing an issue with logs and read-only SQL queries](docs/images/ai-assistant.png)

## Install

| Platform | Installation |
| --- | --- |
| Windows | Run `Ferry_<version>_x64-setup.exe`. Select the PATH option to use `ferry` in a terminal. |
| macOS | Download the `.dmg` for Apple silicon or Intel and drag Ferry into Applications. |
| Linux | Download `ferry-linux-amd64` or `ferry-linux-arm64`, make it executable, and place it on your PATH. |

Download the desktop app and CLI from [GitHub Releases](https://github.com/shelbeii/ferry/releases) (checksums are Ed25519-signed). The desktop interface and CLI messages are in Chinese. The English quickstart pairs each button's Chinese label with its English meaning.

If macOS cannot verify the developer, confirm that the installer came from Ferry's releases and follow [Apple's instructions for opening an app](https://support.apple.com/en-us/102445).

## Documentation

- [Quickstart](docs/en/quickstart.md) · [Configuration reference](docs/en/config.md)
- [CLI reference](docs/cli.md) · [CI deployment](docs/ci.md) · [Troubleshooting](docs/faq.md) (Chinese)
- [Deployment & rollback](docs/guides/deploy.md) · [App runtime inspection](docs/app-info.md) · [Server operations](docs/guides/servers.md) · [Software config](docs/software-config.md) (Chinese)
- [Monitoring & backups](docs/guides/monitor-backup.md) · [Team collaboration](docs/guides/team.md) · [Security](docs/guides/security.md) · [AI & MCP](docs/guides/ai-mcp.md) (Chinese)
- [Architecture](docs/design.md) · [Development and testing](docs/development.md) (Chinese)

[MIT License](LICENSE)
