# SubLinkX

<div align="center">
  <img src="webs/src/assets/logo.png" width="150" height="150" alt="SubLinkX logo" />
</div>

<div align="center">
  <img src="https://img.shields.io/badge/Vue-3.5.45-brightgreen.svg" alt="Vue 3.5.45" />
  <img src="https://img.shields.io/badge/Go-1.22.0-blue.svg" alt="Go 1.22.0" />
  <img src="https://img.shields.io/badge/Element%20Plus-2.14.8-409eff.svg" alt="Element Plus 2.14.8" />
  <img src="https://img.shields.io/badge/license-MIT-green.svg" alt="MIT license" />
</div>

<div align="center">中文 | <a href="README.en-US.md">English</a></div>

SubLinkX 是自托管代理管理面板，提供节点、订阅、模板和中转线路管理。后端使用 Go，前端使用 Vue 3，数据存储于 SQLite。

## 项目简介

本项目 fork 自 [gooaclok819/sublinkX](https://github.com/gooaclok819/sublinkX)，管理界面基于 [vue3-element-admin](https://github.com/youlaitech/vue3-element-admin)。

## 项目特色

- 管理节点、分组、订阅和 Clash 输出模板。
- 为订阅生成 Clash、Surge 或 V2Ray 格式的客户端配置。
- V2Ray 输出为 Base64 编码的通用节点链接；Clash 支持 SS、SSR、Trojan、VMess、VLESS、Hysteria、Hysteria2 和 TUIC；Surge 支持 SS、VMess、Trojan、Hysteria2 和 TUIC。
- 管理中转服务器和线路；中转 Agent 在中转服务器上运行并与面板通信。
- 提供中文和英文界面、账号密码修改、访问记录及来源 IP 限制。
- 支持通过环境变量配置 CORS、可信代理和客户端 IP 白名单。

## 界面预览

![SubLinkX dashboard](webs/src/assets/1.png)
![SubLinkX management](webs/src/assets/2.png)

## 当前版本说明

#### 后端更新

1. 后端使用 Go、Gin、GORM 和 SQLite，支持独立运行及 Docker 部署。
2. 节点、订阅和模板支持分组及输出配置；面板提供中转线路和 Relay Agent 管理接口。
3. 订阅 token 以哈希形式存储；首次启动时生成管理员随机密码并写入日志。

#### 前端更新

1. 管理界面使用 Vue 3 和 Element Plus，涵盖节点、订阅、模板、中转及设置。
2. 提供中英文语言包和 Vite 开发服务。

## 安装说明

### Linux 方式

以 root 运行 `install.sh`，选择源码编译或预构建包安装：

```sh
curl -fsSL https://raw.githubusercontent.com/picdupe/SubLinkX/main/install.sh | sudo bash
```

运行 `sublink` 打开管理菜单，或使用 `systemctl` 管理服务。

## 快速启动

### Docker 方式（Docker Compose）

需要 Docker Engine 和 Docker Compose v2。在项目根目录运行：

```sh
cp .env.example .env
docker compose up -d
docker compose logs -f sublink
```

不使用 Compose 时，可直接拉取并运行该镜像。Linux 下需确保容器 UID/GID `10001:10001` 可写入持久化目录：

```sh
mkdir -p db logs template
sudo chown -R 10001:10001 db logs template
docker pull ghcr.io/picdupe/sublinkx:latest
docker run -d --name SubLinkX --user 10001:10001 -p 8000:8000 --env-file .env \
  -v "$PWD/db:/app/db" -v "$PWD/template:/app/template" -v "$PWD/logs:/app/logs" \
  --restart unless-stopped ghcr.io/picdupe/sublinkx:latest
```

从源码构建本地镜像时，运行 `docker build -t sublinkx:latest .`。

### 本地后端开发

需要 Go 1.22 或更高版本。在项目根目录运行：

```sh
go mod download
go run . run -port 8000
```

编译并运行：

```sh
go build -o sublinkx .
./sublinkx run -port 8000
```

Windows PowerShell 下运行 `sublinkx.exe`。无子命令时，程序使用 `db/config.yaml` 中的端口。

### 前端开发

需要 Node.js 18 或更高版本及 pnpm。在另一个终端运行：

```sh
cd webs
pnpm install
pnpm dev
```

Vite 默认监听 `8081`，并将 API 代理到 `http://localhost:8000`。在 `webs/.env.development` 配置 `VITE_APP_PORT` 和 `VITE_APP_API_URL`。运行 `pnpm build` 构建前端；Go 服务从 `static` 提供资源。

## 首次登录

首次启动会创建管理员 `admin`，并在后端日志中输出随机初始密码。登录后修改密码。

```sh
docker compose logs sublink
```

systemd 部署可使用 `journalctl -u sublink -n 100 --no-pager` 查看密码和启动日志。

## 环境变量

在项目根目录配置 `.env`。Compose 将变量传入容器；本地运行时，Go 服务从当前目录读取该文件。

| 变量 | 用途 |
| --- | --- |
| `CORS_ALLOWED_ORIGINS` | 允许访问 API 的浏览器 Origin 列表，逗号分隔，需包含协议和非默认端口；不支持通配符。 |
| `TRUSTED_PROXIES` | 可信反向代理或 CDN 的 IP/CIDR 列表。仅来自这些代理的转发头会用于还原客户端 IP。 |
| `ALLOWED_CLIENT_IPS` | 客户端来源 IP/CIDR 白名单；留空时只允许本机回环来源。 |
| `SUBLINK_UID`、`SUBLINK_GID` | Docker 容器进程的 UID/GID，默认均为 `10001`。 |

`TRUSTED_PROXIES` 指定可信代理，`ALLOWED_CLIENT_IPS` 限制可访问的客户端 IP。使用 CDN 或反向代理时，将应用看到的直接代理地址加入 `TRUSTED_PROXIES`，并配置代理传递客户端 IP 请求头。跨域访问时，将浏览器 Origin 加入 `CORS_ALLOWED_ORIGINS`。

## 数据与备份

- `db/sublink.db`：SQLite 数据库，包含账号、节点、订阅及中转管理数据。
- `db/config.yaml`：服务端口和运行配置。
- `template/`：订阅输出模板。
- `logs/`：应用日志目录。

升级前备份 `db/` 和自定义模板。数据库在启动时自动迁移。

## 订阅地址

订阅链接使用 `/c/` 路径，包含访问 token 和客户端类型参数。请妥善保管 token。

## License

[MIT](LICENSE)

