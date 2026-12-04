# cftunnelX

cftunnelX 是一个面向 **Cloudflare Tunnel** 与 **自建 Relay（frp）** 的跨平台内网穿透与运维管理工具。仓库统一维护 CLI、Web 管理控制台、Wails 原生桌面客户端、Docker 多架构镜像以及 OpenWrt IPK 打包方案。

[![CI & Release](https://github.com/shiranzby/cftunnelX/actions/workflows/build.yml/badge.svg)](https://github.com/shiranzby/cftunnelX/actions/workflows/build.yml)

---

## 核心特性（v5.0.0）

### 穿透与路由管理
- **Cloudflare Tunnel 多隧道管理**：创建/销毁隧道、路由编排、自动 CNAME 同步、内置 HTTP/2 协议保障（适配 WSL1 与受限网络）以及连接级健康自愈与边缘节点（Colo）实时观测。
- **原生回源选项（Origin Request）与多协议模板**：支持自签名 HTTPS 跳过证书校验（`--no-tls-verify`，适合 PVE / 群晖 / ESXi）、自定义 `Host` 头与 TLS SNI、连接超时配置，以及 `http://`、`https://`、`ssh://`、`rdp://`、`tcp://`、`smb://` 回源协议。
- **路由级密码保护（Fail-Closed 鉴权代理）**：本地反向代理接管登录与 Cookie 签发，支持 Cloudflare 路由与中继 HTTP/HTTPS 规则；推送 Ingress 前强制身份探活校验，绝不降级直连源站。
- **Relay 中继增强**：支持多中继服务端 Profile 主备切换、STCP 服务端/访问端（Visitor）、本地 Admin API 免断连热重载（`frpc reload`）、链路延迟检测与 SSH 远程一键部署 `frps`。

### 安全加固与运维可观测
- **凭据安全存储**：Web 面板密码与路由鉴权密码采用 `bcrypt` 哈希存储（自动兼容旧明文配置），修改凭据立即全端作废旧会话 Cookie。
- **CSRF 与防爆破防护**：所有写请求强制校验 `Sec-Fetch-Site` / `Origin` / `Content-Type`，杜绝浏览器跨站攻击本机面板；内置单 IP 登录限流与请求体大小上限。
- **远程终端默认关闭 + 审计日志**：内置 Web 终端默认仅允许本机回环调用，远程需显式开启（`--enable-terminal`、`CFTUNNEL_ENABLE_TERMINAL=1` 或面板安全设置）；登录、终端命令、路由/中继变更、备份导出导入均写入 `audit.jsonl` 结构化审计日志。
- **SSH TOFU 主机指纹校验**：远程部署中继服务端自动启用 Trust-On-First-Use（记录 SHA-256 指纹至 `known_hosts`），公钥变更时强制拒绝以防范中间人攻击。
- **供应链完整性校验**：CI 发布自动产出全产物 SHA-256 `checksums.txt`，`cftunnelX update`、`install.sh`、`install.ps1` 下载发行包时自动校验哈希与可执行文件格式。
- **内置健康告警推送**：支持 **Webhook（含 HMAC-SHA256 签名）/ Telegram / 飞书 / 钉钉**，在隧道状态降级、恢复、触发自愈重启或 24h 重启超阈值时自动推送（内置冷却去重）。
- **配置脱敏导出与加密备份**：一键导出脱敏 YAML（隐藏全部 Token/密码/密钥，安全分享排障），或使用 `scrypt + AES-256-GCM` 口令加密备份与跨设备恢复。

### 多端形态与跨平台服务
- **WebUI 控制台**：单二进制零外部依赖，支持日间/夜间主题、卡片自定义布局、实时日志、链路诊断、告警配置、配置备份与安全审计视图。
- **Wails 原生桌面端**：支持单实例防多开、原生菜单栏（快捷启停隧道、重启内置服务、开机自启切换、浏览器打开）与启动容错重试页。
- **跨平台开机服务**：自动识别 Windows SCM、Linux `systemd`、OpenWrt `procd`、macOS `LaunchDaemon`；无服务管理器环境（如 WSL1、精简容器）会明确提示并生成启动脚本。

---

## 一键安装

### Linux / macOS
```bash
curl -fsSL https://raw.githubusercontent.com/shiranzby/cftunnelX/master/install.sh | bash
```

### Windows (PowerShell)
```powershell
irm https://raw.githubusercontent.com/shiranzby/cftunnelX/master/install.ps1 | iex
```

### 中继服务端一键部署（Linux systemd / OpenWrt procd）
```bash
curl -fsSL https://raw.githubusercontent.com/shiranzby/cftunnelX/master/install-relay.sh | sudo sh
```

---

## 快速开始

### Cloudflare Tunnel 模式
```bash
cftunnelX web                                                     # 启动 Web 控制台（默认 7860）
cftunnelX init                                                    # 配置 API Token 与 Account ID
cftunnelX create my-tunnel                                        # 创建隧道
cftunnelX add web 3000 -d app.example.com                         # 添加普通 HTTP 路由
cftunnelX add pve --service https://192.168.1.10:8006 \
  -d pve.example.com --no-tls-verify --auth admin:StrongPass!     # 自签名 HTTPS + 密码保护
cftunnelX add ssh --service ssh://127.0.0.1:22 -d ssh.example.com # SSH 路由
cftunnelX up                                                      # 启动隧道
```

### Relay 中继模式
```bash
cftunnelX relay init --server 203.0.113.10:7000 --token your-token
cftunnelX relay profile add backup --server 198.51.100.20:7000 --token backup-token
cftunnelX relay add ssh --proto tcp --local 22 --remote 6001
cftunnelX relay add nas --proto http --local 5000 --domain nas.example.com --auth admin:StrongPass!
cftunnelX relay up
cftunnelX relay profile use backup                                # 一键切换主备节点并热重载
```

### 告警测试与加密备份
```bash
cftunnelX notify status
cftunnelX notify test
cftunnelX backup export -o config-redacted.yml                    # 脱敏导出（不含任何密钥）
cftunnelX backup export --encrypt --passphrase <口令> -o backup.enc.json
cftunnelX backup import backup.enc.json --passphrase <口令>
```

---

## Docker 部署

公开镜像：`ghcr.io/shiranzby/cftunnelx`（支持 `linux/amd64`、`linux/arm64`，已内置对应架构 `cloudflared`，基于 `alpine:3.22` 非 root 用户 `uid 10001` 运行）。

```bash
docker compose pull
docker compose up -d
```

默认 `docker-compose.yml` 仅绑定宿主机 `127.0.0.1:7860` 并启用 `init: true` 与 `no-new-privileges:true`。如需局域网访问，请先配置管理员凭据再调整绑定地址：

```bash
CFTUNNEL_WEB_USER=admin CFTUNNEL_WEB_PASS='YourStrongPassword' CFTUNNEL_WEB_BIND=0.0.0.0 docker compose up -d
```

### 环境变量

| 变量 | 用途 |
| --- | --- |
| `CFTUNNEL_API_TOKEN` | Cloudflare API Token（不回写磁盘） |
| `CFTUNNEL_ACCOUNT_ID` | Cloudflare Account ID |
| `CFTUNNEL_WEB_USER` / `CFTUNNEL_WEB_PASS` | Web 面板管理账密（不回写磁盘） |
| `CFTUNNEL_ENABLE_TERMINAL` | 设为 `1`/`true` 显式允许远程调用 Web 终端（默认关闭） |
| `CFTUNNEL_RELAY_SERVER` / `CFTUNNEL_RELAY_TOKEN` | 中继服务器与令牌 |
| `CFTUNNEL_WEB_BIND` / `CFTUNNEL_WEB_PORT` | Compose 宿主机监听地址（默认 `127.0.0.1`）与端口（默认 `7860`） |
| `CFTUNNEL_IMAGE_TAG` | 镜像版本标签（默认 `latest`） |
| `CFTUNNEL_HEALTHCHECK_PORT` | 容器健康检查端口（默认 `7860`） |
| `CFTUNNEL_HOME` | 覆盖数据目录根路径 |

> 绑定挂载目录时请先执行 `chown -R 10001:10001 ./config ./log`。

---

## 桌面端与源码构建

```bash
# 构建 CLI
go build -buildvcs=false -trimpath -ldflags "-s -w" -o cftunnelX .

# 构建离线内嵌 cloudflared 版本
scripts/fetch-cloudflared.sh linux amd64
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -tags bundled_cloudflared -buildvcs=false -ldflags "-s -w" -o cftunnelX .

# 构建 Wails 桌面端
cd desktop-client
npm ci --prefix frontend
wails build -clean
```

### 发布产物清单（GitHub Releases）
每次发布标签（`v*`）由 GitHub Actions 自动通过质量与安全门禁（`go vet`、`go test -race`、`govulncheck`、Shell 语法检查、私钥扫描）后打包并附带 **`checksums.txt`（SHA-256）**：
- CLI 发行包：`linux/darwin/windows` × `amd64/arm64`（`.tar.gz` / `.zip` 及裸二进制）
- Windows 浏览器 GUI 双击版与 Windows Portable 便携包（含 GUI + CLI + Wails 桌面端 + 内置 `cloudflared`）
- Wails 原生桌面客户端（Windows / Linux / macOS）
- OpenWrt `.ipk` 软件包（`x86_64`、`aarch64_generic`、`arm_cortex-a7`、`mipsel_24kc`、`mips_24kc`、`riscv64`）
- Docker 多架构镜像（`ghcr.io/shiranzby/cftunnelx:latest` 及版本标签）

---

## 数据目录

| 模式 | 触发条件 | 配置 | 日志与审计 | 依赖二进制 |
| --- | --- | --- | --- | --- |
| 便携 | 程序同级已有 `config/` 或不在系统目录 | `<程序目录>/config` | `<程序目录>/log` | `<程序目录>/config/bin` |
| 系统 | 位于 `/usr/bin`、`/usr/local/bin` 等 | `/etc/cftunnelx` | `/var/log/cftunnelx` | `/var/lib/cftunnelx/bin` |
| 用户 | 系统目录不可写时自动降级 | `~/.config/cftunnelX` | `~/.local/state/cftunnelX/log` | `~/.local/share/cftunnelX/bin` |
| 自定义 | 设置了 `CFTUNNEL_HOME` | `$CFTUNNEL_HOME/config` | `$CFTUNNEL_HOME/log` | `$CFTUNNEL_HOME/bin` |

## License

MIT
