<p align="center">
  <img src="./dashboard/static/mc/block/grass_block_side.png" alt="moo-mc" width="64" style="image-rendering: pixelated;" />
</p>

<h1 align="center">moo-mc</h1>

<p align="center">
  <strong>Full-stack autonomous Minecraft player &amp; live 3D WebGL observatory.</strong><br />
  原生 Go 直连 MC <code>26.4.1</code>（Protocol <code>779</code>）自主生存智能体、Fabric 服务端与零构建 Three.js 实时观测站。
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
  <a href="./README.md">English</a> &nbsp;·&nbsp; <strong>简体中文</strong>
</p>

<p align="center">
  <a href="https://agent.minorcell.dev">实时观测站</a> &nbsp;·&nbsp;
  <a href="#系统架构">系统架构</a> &nbsp;·&nbsp;
  <a href="#核心设计">核心设计</a> &nbsp;·&nbsp;
  <a href="#快速启动">快速启动</a> &nbsp;·&nbsp;
  <a href="#cicd-与发版流程">CI/CD 发版</a> &nbsp;·&nbsp;
  <a href="#升级-mc-版本">MC 版本升级</a> &nbsp;·&nbsp;
  <a href="./AGENTS.md">AGENTS.md</a>
</p>

---

## `moo-mc` 是什么

`moo-mc` 是一个运行在 Minecraft 原版生存世界里的**自主 AI 玩家系统**，包含游戏服务端、原生 Go 智能体（`moo`）以及纯浏览器的实时 3D 观测站。

- **真正“住在世界里”的 AI 玩家**：7×24 长期在线自主探索、采集、建造与冒险，拥有持久化记忆与待办规划；支持游戏公屏与 Discord 双向交流，你可以随时进服和它一起玩。
- **「慢思考 + 快反射」双层原生架构**：Go 进程直接实现 Minecraft 协议、物理引擎、A\* 寻路与 20Hz 生存反射层——LLM 专注高层空间理解与长期决策，本地引擎接管毫秒级移动、避险与战斗响应，不依赖客户端或脚本桥接。
- **打开网页即看的实时 3D 观测站**：无需启动 Minecraft 客户端，浏览器打开即可通过 Three.js WebGL 以第一/第三人称实时观看智能体的行动、世界地形与思考日志。

---

## 系统架构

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

| 服务 | 容器名 | 内存上限 | 职责 |
| :--- | :--- | :---: | :--- |
| **`mc`** | `moo-mc` | 5120 MB | Fabric `26.4.1` 原版生存主服（Carpet + Fabric API + EasyAuth） |
| **`agent`** | `moo-agent` | 192 MB | 原生 Go 自主智能体（协议、物理、A\* 寻路、反射层、正交工具集、记忆与告警） |
| **`dashboard`** | `moo-dashboard` | 64 MB | 零构建 Three.js 3D 观测站、实时日志流与密码保护的 Admin 热配置面板 |

---

## 核心设计

| 层次 | 设计要点 |
| :--- | :--- |
| **原生协议与真值生成** | Go 直连 MC `26.4.1`（Protocol `779`）；方块、物品、实体与协议属性均由官方运行期与资源包自动 Codegen 生成，避免手写白名单漂移。 |
| **3D 空间感知与正交工具** | 将体素世界抽象为高程图、连通区域与可见性掩码（`observe`），配合 `go`、`dig`、`place`、`use`、`todo`、`im` 等少量正交工具，让 LLM 真正理解立体空间。 |
| **物理引擎与 A\* 寻路** | 本地对齐原版移动属性、碰撞箱与地形改造（自动搭桥/挖穿/垫高），支持敌对排斥势场与区块变更即时重算。 |
| **20Hz 反射生存层** | 独立于 LLM 的毫秒级生存闭环：自动格挡/反弹来袭抛射物、基于实时 DPS 的动态撤退、危急保命与进食，并将反射结果回灌大脑。 |
| **实时 3D 观测与运维** | 零构建 Three.js WebGL 实时同步方块、光照与实体渲染；支持无人自动节流、邮件告警看门狗与网页 `⚙ Admin` 热配置。 |

---

## 快速启动

### 1. 本地开发（源码构建）

```bash
git clone https://github.com/minorcell/moo-mc.git && cd moo-mc
cp .env.example .env
# 编辑 .env，至少填入 OPENAI_API_KEY、AGENT_AUTH_PASS 与 ADMIN_PASSWORD

docker compose up -d --build
```

打开 `http://127.0.0.1:18080` 即可进入 3D 观测站。

### 2. 生产更新（拉取 GHCR 预构建镜像）

```bash
IMAGE_TAG=latest docker compose pull agent dashboard
# 始终使用 --no-deps，避免无故重启 moo-mc 游戏主服
IMAGE_TAG=latest docker compose up -d --no-deps agent dashboard
```

### 3. 配置分层

| 位置 | 生效方式 | 存放内容 |
| :--- | :--- | :--- |
| `.env` | 重建容器生效（**绝不入库**） | `OPENAI_API_KEY`、`AGENT_AUTH_PASS`、`ADMIN_PASSWORD`、`DISCORD_BOT_TOKEN`、`SMTP_*`、`ALERT_EMAIL_TO` |
| `agent-data/config.json` | **自动热加载**（也可在网页 `⚙ Admin` 修改） | `model`、`reasoning_effort`、`max_context_tokens`、`idle_throttle`、`idle_min_sec`、`idle_max_sec`、`goal` |
| `data/server.properties` | MC 服务端原生配置 | 游戏难度、视距、RCON 密码等（Compose 已设 `OVERRIDE_SERVER_PROPERTIES=FALSE`） |

---

## CI/CD 与发版流程

仓库通过 GitHub Actions 完成全自动测试、镜像构建、发版与部署（生产机零编译缓存）：

| 触发方式 | Workflow | 执行内容 |
| :--- | :--- | :--- |
| PR / Push `main` | [`.github/workflows/ci.yml`](./.github/workflows/ci.yml) | `go vet`、`go test -race -cover`、上传覆盖率到 Codecov（目标 `90%`）、前端 JS 语法校验 |
| 推送 `v*` Tag | [`.github/workflows/release.yml`](./.github/workflows/release.yml) | 全量测试 → 编译静态二进制 → 推送 `ghcr.io/minorcell/moo-mc-{agent,dashboard}` 双镜像 → 发布 GitHub Release → 自动触发生产部署 |
| 手动触发 / 回滚 | [`.github/workflows/deploy.yml`](./.github/workflows/deploy.yml) | 在 GitHub Actions 页面指定任意历史 Tag，30 秒内完成 `--no-deps` 滚动部署或回滚 |

**发版命令**：

```bash
git tag -a v0.2.10 -m "v0.2.10: ..."
git push origin v0.2.10
```

**仓库 Actions Secrets**：`VM_HOST`、`VM_USER`、`VM_SSH_KEY`、`CODECOV_TOKEN`（可选 `VM_DEPLOY_DIR`，默认 `/opt/moo-mc`）。

---

## 升级 MC 版本

所有协议、属性与 3D 观测站贴图/模型均由官方资源自动生成，不依赖任何本机硬编码路径：

```bash
cd agent

# 1. 生成协议、注册表、Tag 位掩码与运行期属性表
#    未传 -jar 时自动从 Mojang 官方 piston-meta 下载客户端 JAR 到 data/cache/ 并校验 SHA1
go run ./cmd/codegen -mc-version 26.4.1

# 2. 解压官方 JAR 资源并重新烘焙 3D 观测站图集与方块模型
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

## 本地测试与协作规范

```bash
# Go 静态检查、竞态检测与覆盖率
cd agent && go vet ./... && go test -race -cover ./...

# 前端观测站 JS 语法检查
for f in dashboard/static/*.js; do node --check "$f"; done
```

参与开发或使用 AI 编程助手（Claude Code / Cursor / Codex / Antigravity）前，请先阅读 **[AGENTS.md](./AGENTS.md)**（`CLAUDE.md` 软链接指向同一文件），其中明确了第一性原理排障、禁止过拟合、Codegen 优先、并发安全及生产部署红线。

---

## 开源协议与免责声明

- 本仓库源代码基于 [MIT License](./LICENSE) 开源。
- **非 Minecraft 官方产品，未获 Mojang 或 Microsoft 批准或与其关联（NOT AN OFFICIAL MINECRAFT PRODUCT. NOT APPROVED BY OR ASSOCIATED WITH MOJANG OR MICROSOFT）。**
- `dashboard/static/mc/` 与 `agent/internal/maprender/atlas.png` 中的原版 Minecraft 贴图与模型资产版权归 Mojang Studios / Microsoft 所有，**不包含**在 MIT 授权范围内，仅作非商业可视化与研究用途；如需二次分发或商业部署，请自行替换或从合法获取的 Minecraft 客户端 JAR 重新生成。
