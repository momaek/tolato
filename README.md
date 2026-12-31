# Tolato
> English · [简体中文](README.zh-CN.md)

Manage your server fleet from the AI agent you already use. Deploy Tolato, put a small agent on each server, paste one prompt into Claude Code or Codex — and from then on "which box is running out of disk?" is something your agent just answers. Every command it runs is audited, and the dangerous ones wait for your OK.

There is no LLM to configure on the server: the model is whatever already runs your coding agent.

## How it works

1. **Deploy the server** — one line, see [Deploy](#deploy-docker-compose).
2. **Add your nodes** — log in, click *Add node*, run the install command it gives you on each server.
3. **Install Tolato into your AI agent** — the home page hands you a prompt. Paste it into Claude Code, Codex, or any coding agent and it will:
   - fetch the [skill](skills/tolato/SKILL.md) from your own server (`/skill.md`) into its skills directory,
   - install the `tolato` CLI from your server's release mirror (works where github.com doesn't),
   - run `tolato auth login`, which opens a consent screen in your browser — you pick read-only or read-and-run, and you click approve yourself.

That's it. Ask in plain language:

> Which of my servers are low on disk?
>
> nginx on web-01 is returning 502s — take a look.
>
> Push this nginx.conf to web-01, test it, and reload.

Under the hood the agent drives the CLI — `tolato nodes list`, `tolato exec web-01 -- …`, `tolato cp ./nginx.conf web-01:/etc/nginx/` — and the skill teaches it when to stop and ask you.

## Guardrails

- **You choose the reach.** Each CLI login is its own key, read-only or read-and-run, chosen by you on the consent screen. Keys are listed and revocable in the web UI; `tolato auth logout` revokes from the terminal.
- **Dangerous commands wait.** `rm -rf`, `reboot`, `mkfs` and friends are refused unless confirmed, and the skill tells the agent to ask you before it confirms. A blacklist is refused outright. Both lists are editable in Settings.
- **Everything is audited.** Every command, from any client, lands in the audit log with who ran it and from where.
- **Team access.** Users, groups and per-node-group grants decide who can see and who can operate which machines; SSO via OIDC with group sync.
- **Several fleets.** The CLI keeps one profile per server, so a work fleet and a personal one live side by side — and the skill makes the agent name the profile on every command once there's more than one.

## Prometheus monitoring

Enable the embedded upstream node_exporter with `--node-exporter.enabled` on tolato-agent. One binary and service per node sends metrics over the existing WebSocket; Prometheus scrapes the server's authenticated `/api/v1/metrics` endpoint. Collection is disabled by default. See [configuration, collector options, and dashboard queries](docs/prometheus.md).

## Screenshots

| Nodes inventory | Audit log |
|---|---|
| ![Nodes](docs/screenshots/nodelist.png) | ![Audit log](docs/screenshots/auditlog.png) |

## Architecture

```
  Claude Code / Codex / …
    └─ tolato CLI (+ skill) ── HTTPS /api/v1 ──┐
                                               ▼
┌──────────┐     /api, /ws      ┌──────────┐    /ws/agent    ┌──────────┐
│   web    │ ◄────────────────► │  server  │ ◄─────────────► │  agent   │
│ (Vue 3)  │                    │   (Go)   │                 │   (Go)   │
└──────────┘                    └────┬─────┘                 └──────────┘
                                     │                           nodes
                                     ▼
                                ┌─────────┐
                                │Postgres │
                                └─────────┘
```

- **server/** — Gin HTTP + WebSocket, GORM/Postgres, external API (`/api/v1`) for the CLI, permissions and audit, notifications, JWT + API-key auth. Also serves `/skill.md` and mirrors release assets under `/releases/`.
- **agent/** — Binary running on managed nodes. Command executor, web terminal (PTY), file transfer, system metrics collector, self-update. Registers via one-time token; persistent identity in `~/.tolato`.
- **cli/** — The `tolato` command your AI agent drives: `nodes`, `exec`, `cp`, `auth`, `profile`.
- **skills/** — The skill that teaches a coding agent how to use the CLI safely.
- **web/** — Vue 3 + Vite + shadcn-vue. Onboarding, nodes, web terminal, audit log, users and permissions, settings, optional web chat.
- **docs/** — Design, loop architecture, frontend architecture, implementation plan.

## Deploy (docker-compose)

The included [docker-compose.yaml](docker-compose.yaml) runs the server image from GHCR plus a Postgres container. The web UI is embedded in the server binary, so there's nothing else to run.

Requirements: Docker with Compose v2.

### One-line install

```sh
curl -fsSL https://raw.githubusercontent.com/momaek/tolato/main/scripts/install-server.sh | bash
```

Downloads `docker-compose.yaml` + `config.example.yaml` into `./tolato/`, generates random `encrypt_key` / `jwt_secret` / admin password, and runs `docker compose up -d`. Prints the login credentials at the end — **save them, they aren't shown again.**

Flags: `--dir <path>` target directory, `--port <port>` host port (default `8080`), `--admin-user <name>` (default `admin`). Env: `TOLATO_VERSION=v0.1.0` pins the image tag.

### Manual

```sh
# 1. Create the runtime config from the sample.
cp config.example.yaml config.yaml

# 2. Edit config.yaml — change every `CHANGE ME` marker:
#      security.encrypt_key   (32 bytes, encrypts authenticator secrets at rest)
#      security.jwt_secret    (signs session tokens)
#      auth.username / auth.password  (web UI login)
#    and set:
#      server.public_address  (your public URL, e.g. https://tolato.example.com)
#      server.allowed_origins (same URL, for CORS + WS origin check)

# 3. Start.
docker compose up -d
```

Open `http://localhost:8080` and log in with the `auth` credentials. The first login has you set up an authenticator app (see [Two-factor sign-in](#two-factor-sign-in)). The home page walks you through adding a node and installing Tolato into your AI agent.

**Version pinning.** The compose file uses `${TOLATO_VERSION:-latest}`. For reproducible deploys pin to a release tag:

```sh
TOLATO_VERSION=v0.1.0 docker compose up -d
```

**Upgrade.**

```sh
docker compose pull server && docker compose up -d
```

Schema migrations run automatically on startup.

**Behind a reverse proxy** (Caddy / Nginx / Traefik): terminate TLS upstream, forward `/` to the server container on port 8080, and make sure WebSocket upgrades are preserved. Set `server.public_address` to the proxied URL so the agent install command and WebSocket URL are generated correctly. The proxy must also set `X-Forwarded-For` itself (Caddy does; for Nginx, `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`): the sign-in rate limits and the source IP in the audit log are based on it, and it is only believed from loopback and private addresses.

**Postgres credentials.** The defaults in compose and `config.example.yaml` match (`tolato/tolato/tolato`). If you change `POSTGRES_PASSWORD` in the compose file, update `database.dsn` in `config.yaml` to match — the YAML config does not interpolate env vars.

**Agent install.** From the **Nodes** page in the web UI, click *Add Node* to generate a registration token and the `curl | sudo bash` install command — point it at `server.public_address`.

Append `--binary /path/to/tolato-agent` to that command to install a binary you already copied to the node instead of downloading one (offline hosts, locked-down egress), or `--skip-download` to keep the agent already at `/usr/local/bin/tolato-agent` and only rewrite and restart the service. Either way the script runs the binary's `--version` first and stops if it won't run on that machine.

**Upgrading.** Upgrade the server before the agents. Agents now authenticate with an `Authorization` header instead of the URL query, which a server from before that change refuses. The other way round is fine: a new server still accepts old agents, and logs which nodes are using the old scheme.

**Rotating a node's secret.** If an agent's credential may have leaked (older agents wrote it to their own log), update the agent, then have an admin click *Rotate Secret* on the node's page. The old secret stops working once the agent has reconnected with the new one, not before, so a rotation that fails or is interrupted leaves the node reachable. Whoever is connected as the node receives the new secret; if someone else may be using the leaked one, delete the node and register the machine again instead.

For a machine that doesn't exist yet, `tolato nodes add --user-data --alias web-03` prints the same install as a cloud-init script. Pass it as the instance's user-data (AWS and most other clouds) and the node joins on first boot. It needs a writable key owned by an admin; the token lasts 24h unless `--expires` says otherwise.

### Two-factor sign-in

Signing in, with a password or through single sign-on, always takes a second step: a 6-digit code from an authenticator app (any TOTP app), or one of ten single-use recovery codes. A user without an authenticator sets one up at their next login, and there is no option to skip it. This applies to SSO users even if your identity provider asks for a second factor of its own. API keys and node agents are not affected. `tolato auth login` needs no change, because the browser half of it goes through this login.

Changing your own password takes a code too, and signs you out everywhere else.

- **New phone, or codes running out:** Settings → Account → *Change authenticator* / *New recovery codes*. Both ask for the password and a current code; a recovery code will do. SSO users have no password here, so they need a current code from the authenticator itself; if it is gone, an admin has to reset it.
- **Lost both:** another admin resets it on the **Users** page. That signs the user out everywhere, and they set up a new authenticator at their next login. API keys stay valid; revoke them separately if they may have leaked.
- **The only admin lost both:** reset it on the server, without a restart:

  ```sh
  docker compose exec server tolato-server reset-totp -config /app/config.yaml -username admin
  ```

Between a reset and the next login, the password (or the SSO account) alone is enough to set up a new authenticator, so sign in right away.

When a local account is linked to SSO, by signing in with an identity that has the same verified email, its password stops working but its authenticator and recovery codes stay.

Codes depend on the time, so keep the server's clock in sync (NTP).

**Upgrading from a version without it:** everyone, SSO users included, is signed out once. Before the first login, make sure `security.encrypt_key` is your own value. Changing it later leaves existing authenticators unreadable, unless you list the old value under `security.previous_encrypt_keys`; each secret then moves to the new key the next time its owner signs in with a code.

## Quick start (local dev)

### Prerequisites

- Go 1.27.5+
- Node.js 20+ and pnpm
- Docker (for Postgres) or an existing Postgres instance

### 1. Database

```sh
docker compose up -d postgres
```

### 2. Server

```sh
cd server
cp config.yaml config.local.yaml   # edit secrets before anything real
go run ./cmd/server -config config.local.yaml
```

Listens on `:8080` by default. See [server/config.yaml](server/config.yaml) for all options.

**Before deploying**: replace `security.encrypt_key`, `security.jwt_secret`, and `auth.password`. Set `server.allowed_origins` for your frontend host.

### 3. Web

```sh
cd web
pnpm install
pnpm dev
```

Dev server at `http://localhost:5173`, proxying API/WS to `:8080`.

### 4. Agent

Generate a registration token from the **Nodes** page in the web UI, then on the target node:

```sh
./agent --server ws://your-server:8080/ws/agent --token <one-time-token>
```

The agent saves its identity to `~/.tolato/` and reconnects using that on subsequent runs — no token needed.

## Configuration

### Server (`server/config.yaml`)

| Section    | Key                                      | Purpose                                         |
|------------|------------------------------------------|-------------------------------------------------|
| `server`   | `host`, `port`, `allowed_origins`        | Bind + CORS/WS origin allowlist                 |
| `database` | `driver`, `dsn`                          | Postgres connection                             |
| `security` | `encrypt_key`, `previous_encrypt_keys`, `jwt_secret`, `agent_token_expiry` | Secrets — **must** override defaults     |
| `defaults` | `heartbeat_interval`, `command_timeout`, `max_rounds`, `context_rounds`, `output_truncate_lines` | Chat loop + agent tuning |
| `auth`     | `username`, `password`                   | Bootstrap admin (default: `admin/admin`)        |

Everything else — sensitive-command rules, offline notifications, SSO, and the optional web-chat LLM — lives in the database and is edited on the **Settings** page.

## Other ways to connect

The skill + CLI route above is the recommended one. These cover the cases it doesn't.

### Over SSH, without a browser

`tolato auth login` needs a browser on the same machine. On a remote box, create a key in **Settings → API Keys** and export it instead:

```sh
export TOLATO_URL=https://tolato.example.com
export TOLATO_API_KEY=tlat_...
```

### API keys expire

Every new key has a lifetime of 1 to 365 days, chosen when you create it or approve `tolato auth login`. From then on the server answers it with a 401 and the error code `api_key_expired`; run `tolato auth login` again, or create a new key and put it where the old one was.

Keys from before this was required have no expiry and keep working. **Settings → API Keys** marks them; replace them when you can.

`POST /api/api-keys` and `POST /api/auth/cli/authorize` now require `expires_in_days`, which matters only if you call them from your own code.

### Scripts, via the HTTP API

The CLI is a thin client over the external API under `/api/v1` (list/get/add nodes, run a command, file operations). Scripts can call it directly with the same kind of key, sent as `Authorization: Bearer tlat_...`; the key's permission tier applies just as it does for the CLI.

```sh
curl -s https://tolato.example.com/api/v1/nodes \
  -H "Authorization: Bearer tlat_xxxxxxxxxxxxxxxx" | jq
```

### Web chat (optional)

The web UI also has a built-in chat that drives the same nodes, for when you're away from your coding agent. It's the one feature that needs an LLM on the server: an admin adds an OpenAI-compatible endpoint and key under **Settings → LLM Config**. Until then the chat page says so and points back to the AI agent setup.

| Ask about a node | Tool calls in action |
|---|---|
| ![Chat — ask about a node, get a rendered answer](docs/screenshots/chat_3.png) | ![Tool calls in action](docs/screenshots/chat_2.png) |

## Development

- Server build: `cd server && go build ./cmd/server`
- Agent build: `cd agent && go build ./cmd/agent`
- CLI build: `go build -C cli -o ~/bin/tolato .`
- Web build: `cd web && pnpm build`
- Branch layout: `main` is the release branch.

## Docs

- [Patato integration](docs/patato-integration.md) — inventory, activity cursors, machine proofs and managed patato-node
