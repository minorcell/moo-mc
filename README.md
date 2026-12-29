<p align="center">
  <img src="./dashboard/static/mc/block/grass_block_side.png" alt="moo-mc" width="64" style="image-rendering: pixelated;" />
</p>

<h1 align="center">moo-mc</h1>

<p align="center">
  <strong>Full-stack autonomous Minecraft player &amp; live 3D WebGL observatory.</strong><br />
  Native Go agent speaking MC <code>26.4.1</code> (Protocol <code>779</code>), Fabric server, and zero-build Three.js live 3D viewer.
</p>

<p align="center">
  <a href="https://github.com/minorcell/moo-mc/actions/workflows/ci.yml"><img src="https://github.com/minorcell/moo-mc/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://codecov.io/gh/minorcell/moo-mc"><img src="https://codecov.io/gh/minorcell/moo-mc/graph/badge.svg" alt="Codecov" /></a>
  <a href="https://github.com/minorcell/moo-mc/releases"><img src="https://img.shields.io/github/v/release/minorcell/moo-mc?color=18181B" alt="Release" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="License: MIT" /></a>
  <img src="https://img.shields.io/badge/Go-1.25-00ADD8?logo=go&logoColor=white" alt="Go 1.25" />
  <img src="https://img.shields.io/badge/Minecraft-26.4.1%20(Proto%20779)-52A535?logo=minecraft&logoColor=white" alt="Minecraft 26.4.1" />
  <img src="https://img.shields.io/badge/Three.js-WebGL%203D-000000?logo=threedotjs&logoColor=white" alt="Three.js" />
  <img src="https://img.shields.io/badge/Docker-Compose-2496ED?logo=docker&logoColor=white" alt="Docker Compose" />
</p>

<p align="center">
  <strong>English</strong> &nbsp;·&nbsp; <a href="./README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <a href="https://agent.minorcell.dev">Live Observatory</a> &nbsp;·&nbsp;
  <a href="#architecture">Architecture</a> &nbsp;·&nbsp;
  <a href="#key-design">Key Design</a> &nbsp;·&nbsp;
  <a href="#quick-start">Quick Start</a> &nbsp;·&nbsp;
  <a href="#cicd--releases">CI/CD</a> &nbsp;·&nbsp;
  <a href="#upgrading-mc-version">Upgrading MC</a> &nbsp;·&nbsp;
  <a href="./AGENTS.md">AGENTS.md</a>
</p>

---

## What is `moo-mc`

`moo-mc` is an **autonomous AI player stack** that lives inside a vanilla Minecraft survival world. It bundles the game server, a native Go autonomous agent (`moo`), and a zero-build browser 3D observatory.

- **An AI player that truly lives in the world**: Online 24/7 to explore, gather, build, and survive with persistent memory and todo planning. Supports two-way chat in both in-game public chat and Discord, so you can hop in and play alongside it anytime.
- **Dual-layer "Slow Thinking + Fast Reflex" native engine**: A single Go binary implements the Minecraft protocol, physics engine, A\* pathfinder, and 20Hz survival reflex loop—letting the LLM focus on spatial reasoning and long-horizon planning while the local engine handles millisecond-level movement, evasion, and combat without any game client or scripting bridge.
- **Zero-install live 3D observatory**: Open a browser to watch the agent's first/third-person view, live terrain chunks, entities, and reasoning stream in Three.js WebGL—no Minecraft client required.

---

## Architecture

```text
                        ┌───────────────────────────────┐
                        │  OpenAI-Compatible LLM API    │
                        │  (OpenAI / DeepSeek / ...)    │
                        └───────────────▲───────────────┘
                                        │
┌───────────────────┐   MC Proto 779    │   RCON / Telemetry    ┌──────────────────────┐
│   moo-mc (Fabric) │◄─────────────────►│◄─────────────────────►│  moo-agent (Go 1.25) │
│   MC 26.4.1       │                   │                       │  Physics · A* · LLM  │
└───────────────────┘                   │                       │  20Hz Reflex · Alert │
                                        │                       └──────────▲───────────┘
                                        │                                  │ HTTP / SSE (18081)
                      Discord Bot ◄─────┴─────► SMTP Email Alerts          │
                                                                ┌──────────▼───────────┐
                                                                │ moo-dashboard (Nginx)│
                                                                │ Three.js WebGL 3D    │
                                                                │ Live Logs · Admin UI │
                                                                └──────────────────────┘
```

| Service | Container | Memory Limit | Responsibility |
| :--- | :--- | :---: | :--- |
| **`mc`** | `moo-mc` | 5120 MB | Fabric `26.4.1` vanilla survival server (Carpet + Fabric API + EasyAuth) |
| **`agent`** | `moo-agent` | 192 MB | Native Go autonomous agent (protocol, physics, A\* pathfinding, reflex layer, orthogonal tools, memory &amp; alerts) |
| **`dashboard`** | `moo-dashboard` | 64 MB | Zero-build Three.js 3D observatory, live log stream, and password-protected Admin hot-config panel |

---

## Key Design

| Layer | Highlights |
| :--- | :--- |
| **Native Protocol &amp; Codegen Ground Truth** | Go connects directly to MC `26.4.1` (Protocol `779`). Block, item, entity, tag, and protocol properties are code-generated from official runtime reports and asset packs—eliminating hand-maintained whitelists. |
| **3D Spatial Perception &amp; Orthogonal Tools** | Abstracts voxels into heightfields, connected regions, and visibility masks (`observe`), paired with a minimal orthogonal toolset (`go`, `dig`, `place`, `use`, `todo`, `im`) so the LLM reasons over true 3D space. |
| **Physics Engine &amp; A\* Pathfinder** | Locally matches vanilla movement attributes, bounding boxes, and terrain modification (bridging, tunneling, pillaring) with hostile avoidance potential fields and instant replanning on chunk updates. |
| **20Hz Survival Reflex Layer** | LLM-independent millisecond survival loop: automatic shield blocking / projectile deflection, real-time DPS-based dynamic retreat, emergency eating and self-preservation, with reflex outcomes fed back to the brain. |
| **Live 3D Observatory &amp; Ops** | Zero-build Three.js WebGL streaming blocks, lighting, and entities in real time; supports idle auto-throttling, SMTP watchdog email alerts, and web `⚙ Admin` hot-reloading. |

---

## Quick Start

### 1. Local Development (Build from Source)

```bash
git clone https://github.com/minorcell/moo-mc.git && cd moo-mc
cp .env.example .env
# Edit .env and set at least OPENAI_API_KEY, AGENT_AUTH_PASS, and ADMIN_PASSWORD

docker compose up -d --build
```

Open `http://127.0.0.1:18080` to view the 3D observatory.

### 2. Production Update (Pull Prebuilt GHCR Images)

```bash
IMAGE_TAG=latest docker compose pull agent dashboard
# Always pass --no-deps to avoid restarting the moo-mc game server
IMAGE_TAG=latest docker compose up -d --no-deps agent dashboard
```

### 3. Configuration Layers

| Location | Reload Behavior | Contents |
| :--- | :--- | :--- |
| `.env` | Recreate container (**never commit**) | `OPENAI_API_KEY`, `AGENT_AUTH_PASS`, `ADMIN_PASSWORD`, `DISCORD_BOT_TOKEN`, `SMTP_*`, `ALERT_EMAIL_TO` |
| `agent-data/config.json` | **Hot-reloaded** (also editable via web `⚙ Admin`) | `model`, `reasoning_effort`, `max_context_tokens`, `idle_throttle`, `idle_min_sec`, `idle_max_sec`, `goal` |
| `data/server.properties` | Native MC server config | Difficulty, view distance, RCON password, etc. (`OVERRIDE_SERVER_PROPERTIES=FALSE`) |

---

## CI/CD &amp; Releases

GitHub Actions automates testing, image builds, releases, and rolling deployments:

| Trigger | Workflow | Actions |
| :--- | :--- | :--- |
| PR / Push `main` | [`.github/workflows/ci.yml`](./.github/workflows/ci.yml) | `go vet`, `go test -race -cover`, Codecov upload (target `90%`), dashboard JS syntax check |
| Push `v*` Tag | [`.github/workflows/release.yml`](./.github/workflows/release.yml) | Full test suite → static Linux binary → push `ghcr.io/minorcell/moo-mc-{agent,dashboard}` → GitHub Release → auto-deploy |
| Manual Dispatch / Rollback | [`.github/workflows/deploy.yml`](./.github/workflows/deploy.yml) | Pick any historical Tag in GitHub Actions for a `--no-deps` rolling deploy or rollback |

**Release command**:

```bash
git tag -a v0.2.10 -m "v0.2.10: ..."
git push origin v0.2.10
```

**Repository Actions Secrets**: `VM_HOST`, `VM_USER`, `VM_SSH_KEY`, `CODECOV_TOKEN` (optional `VM_DEPLOY_DIR`, default `/opt/moo-mc`).

---

## Upgrading MC Version

All protocol tables, runtime properties, and 3D observatory atlases/models are generated from official assets with no hardcoded local paths:

```bash
cd agent

# 1. Generate protocol, registries, tag bitmasks, and runtime property tables
#    Auto-downloads and SHA1-verifies the official client JAR from Mojang piston-meta when -jar is omitted
go run ./cmd/codegen -mc-version 26.4.1

# 2. Extract official JAR assets and re-bake the 3D observatory atlas and block models
unzip -oq data/cache/26.4.1.jar "assets/*" -d data/cache/mc_assets
go run ./cmd/bakeassets \
  -blocks data/reports/blocks.json \
  -blocks-props data/reports/blocks_props.json \
  -state-light data/reports/state_light.json \
  -assets data/cache/mc_assets/assets \
  -out-atlas ../dashboard/static/mc/vanilla_atlas.png \
  -out-models ../dashboard/static/mc/vanilla_models.json
```

---

## Testing &amp; Contributing

```bash
# Go vet, race detector, and coverage
cd agent && go vet ./... && go test -race -cover ./...

# Dashboard JS syntax check
for f in dashboard/static/*.js; do node --check "$f"; done
```

Before contributing or working with an AI coding assistant (Claude Code / Cursor / Codex / Antigravity), please read **[AGENTS.md](./AGENTS.md)** (`CLAUDE.md` symlinks to the same file).

---

## License &amp; Disclaimer

- Source code in this repository is licensed under the [MIT License](./LICENSE).
- **NOT AN OFFICIAL MINECRAFT PRODUCT. NOT APPROVED BY OR ASSOCIATED WITH MOJANG OR MICROSOFT.**
- Vanilla Minecraft textures and model data located under `dashboard/static/mc/` and `agent/internal/maprender/atlas.png` are copyright © Mojang Studios / Microsoft and are **not** covered by the MIT License. They are included solely for non-commercial visualization and research purposes; if you redistribute or deploy commercially, please replace them or generate assets directly from your own legally obtained Minecraft client JAR.
