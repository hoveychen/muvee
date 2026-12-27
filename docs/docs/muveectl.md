---
id: muveectl
title: muveectl CLI
sidebar_position: 4
---

# muveectl – Muvee CLI

`muveectl` is the command-line client for Muvee. It lets you manage projects, datasets, and API tokens from your local machine without opening the web UI.

## Load the Skill into Your AI (Recommended)

muvee ships a built-in **Agent Skill** that teaches Cursor, Claude Code, Copilot, and other AI coding assistants everything they need to deploy your apps via `muveectl`. Once loaded, your AI can create projects, trigger deployments, and manage the platform — no manual commands required.

**Live skill URL** (pre-configured with your server address, no login needed):

```
https://YOUR_MUVEE_SERVER/api/skill
```

Copy this URL from the **Community page** of your muvee instance, or replace `YOUR_MUVEE_SERVER` with your domain.

**Install from GitHub** (available before you have a running server):

```bash
# macOS / Linux — global install for Cursor
curl -fsSL https://raw.githubusercontent.com/hoveychen/muvee/main/.cursor/skills/muveectl/SKILL.md \
  -o ~/.cursor/skills/muveectl/SKILL.md --create-dirs

# Claude Code
curl -fsSL https://raw.githubusercontent.com/hoveychen/muvee/main/.cursor/skills/muveectl/SKILL.md \
  -o ~/.claude/skills/muveectl/SKILL.md --create-dirs
```

The skill works across Cursor, Claude Code, GitHub Copilot, Windsurf, and any AI assistant that supports the [Agent Skills standard](https://skill.md/).

| Platform | Global directory | Project directory |
|----------|-----------------|-------------------|
| Cursor | `~/.cursor/skills/` | `.cursor/skills/` |
| Claude Code | `~/.claude/skills/` | `.claude/skills/` |
| Copilot | `~/.copilot/skills/` | `.github/skills/` |
| Windsurf | `~/.windsurf/skills/` | `.windsurf/skills/` |

:::tip One-shot deployment
After adding the skill, just tell your AI: *"Deploy my app at github.com/me/repo to my muvee server"* — it will install `muveectl`, log in, create the project, and deploy, all in one go.
:::

## Installation

### One-liner (recommended, requires a running hub)

Your muvee hub serves an install script pre-filled with its own URL:

```bash
curl -fsSL https://YOUR_MUVEE_SERVER/api/install.sh | sh
```

The script auto-detects OS/arch and downloads the matching binary from the hub. The hub serves `muveectl` binaries that were cross-compiled alongside the server, so the install works even without internet access to GitHub. If the hub was built without embedded binaries, `/api/muveectl/*` transparently 302-redirects to the matching GitHub release asset — no action needed from the user.

### Direct download from the hub

If you prefer to fetch the binary yourself (e.g. to script a specific version), hit the hub directly:

```bash
curl -Lo muveectl https://YOUR_MUVEE_SERVER/api/muveectl/muveectl_darwin_arm64
chmod +x muveectl && sudo mv muveectl /usr/local/bin/
```

Replace the asset name with your platform: `muveectl_darwin_{arm64,amd64}`, `muveectl_linux_{amd64,arm64}`, or `muveectl_windows_{amd64,arm64}.exe`.

### Direct download from GitHub

If you don't yet have a hub (e.g. installing on the machine that will host it), use the prebuilt assets on the [Releases page](https://github.com/hoveychen/muvee/releases/latest):

**macOS (Apple Silicon)**
```bash
muveectl_<VERSION>_darwin_arm64.tar.gz
```

**macOS (Intel)**
```bash
muveectl_<VERSION>_darwin_amd64.tar.gz
```

**Linux (amd64)**
```bash
muveectl_<VERSION>_linux_amd64.tar.gz
```

**Linux (arm64)**
```bash
muveectl_<VERSION>_linux_arm64.tar.gz
```

**Windows (PowerShell)**
```powershell
muveectl_<VERSION>_windows_amd64.zip
muveectl_<VERSION>_windows_arm64.zip
```

After extracting, rename the binary to `muveectl` (or `muveectl.exe` on Windows) and place it on your `PATH`, for example `/usr/local/bin/muveectl` on macOS/Linux.

## Authentication

```bash
# First-time login (opens browser for Google OAuth)
muveectl login --server https://example.com

# Verify session
muveectl whoami
```

Config is saved at `~/.config/muveectl/config.json`. All subsequent commands use the stored server and token automatically.

## Projects

```bash
muveectl projects list
muveectl projects create --name NAME --git-url URL \
  [--branch BRANCH] [--domain PREFIX] [--dockerfile PATH] \
  [--auth-required] [--auth-domains example.com,corp.com] \
  [--auth-bypass-paths "/health\n/api/public/*"]
muveectl projects create --name NAME --git-source hosted \
  [--domain PREFIX] [--dockerfile PATH]
muveectl projects get PROJECT_ID
muveectl projects update PROJECT_ID [--branch BRANCH] [--auth-required] [--no-auth] [--auth-domains DOMAINS] \
  [--auth-bypass-paths PATHS]
muveectl projects deploy PROJECT_ID
muveectl projects deployments PROJECT_ID
muveectl projects metrics PROJECT_ID [--limit N]
muveectl projects workspace PROJECT_ID <ls|pull|push|rm> [args...]
muveectl projects repo PROJECT_ID <tree|log|branches|show> [args...]
muveectl projects port-forward PROJECT_ID [--port PORT]
muveectl projects delete PROJECT_ID
```

### Hosted Git Repository

Instead of pointing to an external Git URL, you can let muvee host the repository. Pass `--git-source hosted` when creating a project:

```bash
muveectl projects create --name my-app --git-source hosted
# → Created project my-app (ID: abc-123)
# → Git Source: hosted
# → Git Push URL: https://muvee.example.com/git/abc-123.git

git remote add muvee https://muvee.example.com/git/abc-123.git
git push muvee main
# When prompted: username = anything, password = your mvt_* project token
```

Create a project-scoped token first (see [API Tokens](#api-tokens-project-scoped) below), then use it as the git password.

### Repository Browser (hosted projects only)

```bash
muveectl projects repo PROJECT_ID tree [--ref main] [--path /]
muveectl projects repo PROJECT_ID log [--ref main] [--limit 20]
muveectl projects repo PROJECT_ID branches
muveectl projects repo PROJECT_ID show <ref>:<path>
```

### OAuth protection (`--auth-required`)

When enabled, Traefik intercepts every request and redirects unauthenticated users to the configured OAuth provider before forwarding to the container.

| Flag | Description |
|------|-------------|
| `--auth-required` | Enable per-project auth |
| `--no-auth` | Disable per-project auth |
| `--auth-domains example.com,corp.com` | Restrict to specific email domains (omit to allow all authenticated users) |
| `--auth-bypass-paths PATHS` | Newline-separated paths that skip auth. Use `*` suffix for prefix match (e.g. `/api/public/*`) |

The authenticated user's email is forwarded to the container via the `X-Forwarded-User` HTTP header:

```python
# Python / Flask
user_email = request.headers.get("X-Forwarded-User")
```

```go
// Go
userEmail := r.Header.Get("X-Forwarded-User")
```

```typescript
// Node.js / Express
const userEmail = req.headers["x-forwarded-user"]
```

### Project-to-Project Access (`--allow-project-access`)

Projects of the same owner can call each other from inside their containers at `http://<domain prefix>.muvee.internal/` without credentials; the target receives `X-Muvee-Caller-Project` / `X-Muvee-Caller-Project-Id`. The platform strips client-sent copies of these headers at the mesh gateway and (since v1.44.1) at the public Traefik entrypoints, but not on a node's published host ports or muvee-server's port 8080 — see the Project Mesh security notes. The switch is on the target and is **on by default**:

```bash
muveectl projects update PROJECT_ID --allow-project-access=false   # refuse calls from other projects
muveectl projects update PROJECT_ID --allow-project-access=true    # allow again
```

`projects create` accepts the same flag. See [Project-to-Project Access](./project-mesh) for details and limits.

### Account Badge (`--account-badge`)

For `--auth-required` projects: show a small **Account** link to `/_oauth/me` in the bottom-right corner of the protected pages. On by default for new projects, off for projects created before the switch existed:

```bash
muveectl projects update PROJECT_ID --account-badge          # show the badge
muveectl projects update PROJECT_ID --account-badge=false    # hide it
```

See [Service Auth Integration → Account badge](./service-auth-integration.md#account-badge-no-code).

### Container Metrics

The deploy agent collects resource usage from `docker stats` every ~15 seconds and reports it to the control plane. Use `projects metrics` to inspect a project's running container:

```bash
# Show the latest sample plus a history table (default: last 60 samples)
muveectl projects metrics PROJECT_ID

# Fetch up to 120 samples (~30 minutes of history)
muveectl projects metrics PROJECT_ID --limit 120
```

Each sample contains: `cpu_percent`, `mem_usage_bytes`, `mem_limit_bytes`, `net_rx_bytes`, `net_tx_bytes`, `block_read_bytes`, `block_write_bytes`, and `collected_at` (Unix epoch).

The maximum history retained per query is 1440 samples (~6 hours at 15-second intervals).

### Project Workspace

Each project can have a persistent **workspace volume** — an NFS-backed directory bind-mounted into the container. The mount path inside the container is configured per-project via the web UI (`volume_mount_path`, e.g. `/workspace`).

The control plane exposes a file management API so you can inspect and transfer workspace files without redeploying:

```bash
# List files in the workspace root (or a subdirectory)
muveectl projects workspace PROJECT_ID ls
muveectl projects workspace PROJECT_ID ls some/subdir

# Download a file from the workspace to the current directory
muveectl projects workspace PROJECT_ID pull data/output.csv

# Download and save with a specific local name
muveectl projects workspace PROJECT_ID pull data/output.csv ./local_copy.csv

# Upload a local file to the workspace root
muveectl projects workspace PROJECT_ID push ./model.bin

# Upload to a specific subdirectory (directory is created if it does not exist)
muveectl projects workspace PROJECT_ID push ./model.bin --remote-path models/

# Delete a file or directory (recursive)
muveectl projects workspace PROJECT_ID rm data/old_output.csv
muveectl projects workspace PROJECT_ID rm tmp/
```

:::info Prerequisite
The workspace feature requires `VOLUME_NFS_BASE_PATH` to be set on the control plane and the project's `volume_mount_path` to be configured. See [Configuration Reference](./configuration) for details.
:::

## Local Port Forwarding

Forward a project's running container to a local port for development. Authentication is automatically handled using your CLI identity — the container receives your email in the `X-Forwarded-User` header, just like in production.

```bash
# Auto-pick a free local port
muveectl projects port-forward PROJECT_ID

# Use a specific local port
muveectl projects port-forward PROJECT_ID --port 3000
```

Then call the project's API locally:

```bash
curl http://127.0.0.1:3000/api/some-endpoint
```

This is useful when your local development code needs to call APIs exposed by a deployed project, without dealing with OAuth login flows or TLS certificates. You can also open the local address in a browser.

:::note Bearer only
`port-forward` and `projects curl` go through the server-side proxy at `/api/projects/{id}/proxy/*`, which accepts **only** `Authorization: Bearer` (your CLI token, added by `muveectl`). Opening that path directly in a browser with your console login returns `401` — use `port-forward` instead.

Likewise, console write endpoints (anything other than GET/HEAD/OPTIONS) reject cookie-authenticated browser requests coming from another origin with `403`. Calls that carry a Bearer token — `muveectl`, curl, scripts — are not affected.
:::

## Datasets

```bash
muveectl datasets list
muveectl datasets create --name NAME --nfs-path NFS_PATH
muveectl datasets get DATASET_ID
muveectl datasets scan DATASET_ID
muveectl datasets delete DATASET_ID
```

## API Tokens (project-scoped)

Tokens are scoped to a single project. Use them for git push authentication (hosted repos) or project-level CLI/CI access.

```bash
muveectl tokens PROJECT_ID list
muveectl tokens PROJECT_ID create [--name NAME]   # token value is shown once on creation
muveectl tokens PROJECT_ID delete TOKEN_ID
```

You can also manage tokens from the web UI under each project's **Tokens** tab.

:::tip Git push authentication
For hosted repositories, create a project token and use it as the HTTPS password when pushing:
```bash
muveectl tokens PROJECT_ID create --name "git push"
# → Token: mvt_abc123...
git push https://muvee.example.com/git/PROJECT_ID.git main
# username: anything, password: mvt_abc123...
```
:::

## Secrets

```bash
# List secrets (values never returned)
muveectl secrets list

# Create a password secret
muveectl secrets create --name GITHUB_TOKEN --type password --value github_pat_xxxx

# Create an SSH key secret
muveectl secrets create --name DEPLOY_KEY --type ssh_key --value-file ~/.ssh/id_ed25519

# Delete a secret
muveectl secrets delete SECRET_ID
```

### Project Environment Variables

Each project owns its own environment variables (`KEY` + value + sensitive / runtime / build switches); every project member and admin sees the same list. `env copy` copies a personal secret into the project — the copy is independent of the source secret. See [Secrets & Environment Variables](./secrets) for the full model.

```bash
# List a project's variables
muveectl projects env PROJECT_ID

# Create or update a variable (sensitive by default)
muveectl projects env set PROJECT_ID GITHUB_TOKEN=github_pat_xxxx
muveectl projects env set PROJECT_ID LOG_LEVEL=debug --plain

# Build-time only (docker build secret, not injected at runtime)
muveectl projects env set PROJECT_ID GITHUB_TOKEN=github_pat_xxxx --build --no-runtime

# Copy a personal secret into the project
muveectl projects env copy PROJECT_ID --secret-id SECRET_ID [--key GITHUB_TOKEN] [--build] [--no-runtime]

# Delete a variable
muveectl projects env unset PROJECT_ID GITHUB_TOKEN
```

### Private Git Repository Credential

The credential used to clone an external repository is a separate project setting (not one of the environment variables above):

```bash
# Show the current credential (type, username, value_status)
muveectl projects git-credential PROJECT_ID

# HTTPS token (username defaults to x-access-token)
muveectl projects git-credential set PROJECT_ID --type https_token --value github_pat_xxxx

# SSH deploy key from a file
muveectl projects git-credential set PROJECT_ID --type ssh_key --value-file deploy_key

# Or copy one of your personal password / ssh_key secrets
muveectl projects git-credential set PROJECT_ID --from-secret-id SECRET_ID [--username oauth2]

# Remove it (clone anonymously)
muveectl projects git-credential clear PROJECT_ID
```

## Global Flags

| Flag | Description |
|------|-------------|
| `--server URL` | Override the configured server URL for this call |
| `--json` | Output raw JSON (pipe-friendly) |

## Git Repository Requirements

For a project to deploy successfully, the repository must satisfy:

### Build
- Accessible via `git clone --depth=1` over HTTPS (public, or with a PAT / SSH deploy key set via `projects git-credential`), or hosted on muvee (automatic internal auth)
- The configured branch must exist (default: `main`)
- A `Dockerfile` must exist at the configured path (default: `Dockerfile` in repo root)
- Image must build for **`linux/amd64`** (`docker buildx build --platform linux/amd64`)
- If private dependencies are required during build, add a build variable with `projects env set PROJECT_ID KEY=VALUE --build --no-runtime` and read it in the Dockerfile via `/run/secrets/KEY`

### Runtime
- Container must serve **HTTP** on port **8080** — Traefik handles TLS termination
- Do not start HTTPS inside the container
- App will be reachable at `https://<domain_prefix>.<base_domain>`

### Dataset mounts

Datasets are injected as Docker volumes at `/data/<dataset_name>`:

| Mode | Access |
|------|--------|
| `dependency` | Read-only — rsync-cached local copy |
| `readwrite` | Read-write — direct NFS mount |

## Adhoc Tunnel (self-hosted ngrok)

Publish a local port directly to the internet — no deployment, no Docker, no git repo required. This is ideal for sharing a local dev server, demoing work-in-progress, or letting an AI agent expose a service it's running locally.

```bash
# Publish local port 8080 to the internet
muveectl tunnel 8080
# → Tunnel active:
# →   https://t-bold-fox.example.com → 127.0.0.1:8080

# Override the auto-generated domain prefix
muveectl tunnel 3000 --domain t-my-demo

# Disable ForwardAuth (make the tunnel publicly accessible)
muveectl tunnel 8080 --no-auth
```

The tunnel stays open until you press Ctrl+C. All HTTP traffic to the generated `t-*.BASE_DOMAIN` URL is forwarded through a WebSocket connection to your local machine. By default, ForwardAuth is enabled — only authenticated users can access the tunnel. Pass `--no-auth` to make it publicly accessible.

**How the domain is generated:** SHA-256 of `cwd + port` selects an adjective-noun pair from a built-in word list, producing names like `t-bold-fox`, `t-calm-owl`, `t-keen-elk`. The same directory + port always produces the same name, so reconnecting reuses the URL.

:::info Prerequisite
The server must have `TUNNEL_BACKEND_URL` configured. This is set automatically in the default Docker Compose setup (`http://muvee-server:8080`). See [Configuration Reference](./configuration) for details. There may be a ~5 second delay on first connection while Traefik picks up the new route.
:::

## Typical Workflow

```bash
# 1. List projects and grab IDs
muveectl projects list --json

# 2. Deploy a project
muveectl projects deploy PROJECT_ID

# 3. Monitor deployment progress
muveectl projects deployments PROJECT_ID

# 4. Check container resource usage
muveectl projects metrics PROJECT_ID

# 5. Forward to local port for development
muveectl projects port-forward PROJECT_ID --port 3000

# 6. Download a file produced by the container
muveectl projects workspace PROJECT_ID pull output/result.json

# 7. Publish a local dev server to the internet
muveectl tunnel 8080
```
