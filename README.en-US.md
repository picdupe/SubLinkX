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

<div align="center"><a href="README.md">中文</a> | English</div>

SubLinkX is a self-hosted panel for proxy nodes, subscriptions, templates, and relay routes. The backend uses Go; the UI uses Vue 3; data is stored in SQLite.

## Project origins

This project is forked from [gooaclok819/sublinkX](https://github.com/gooaclok819/sublinkX). The admin UI is based on [vue3-element-admin](https://github.com/youlaitech/vue3-element-admin).

## Project features

- Manage nodes, groups, subscriptions, and Clash output templates.
- Generate Clash, Surge, or V2Ray client configurations for subscriptions.
- V2Ray output is a Base64-encoded universal node list. Clash supports SS, SSR, Trojan, VMess, VLESS, Hysteria, Hysteria2, and TUIC; Surge supports SS, VMess, Trojan, Hysteria2, and TUIC.
- Manage relay servers and routes. A relay Agent runs on each relay host and communicates with the panel.
- Chinese and English UI, password changes, access records, and client source IP restrictions.
- Configure CORS, trusted proxies, and client IP allowlists through environment variables.

## Preview

![SubLinkX dashboard](webs/src/assets/1.png)
![SubLinkX management](webs/src/assets/2.png)

## Current version

#### Backend updates

1. The backend uses Go, Gin, GORM, and SQLite. It runs as a binary or in Docker.
2. Node, subscription, and template management supports groups and output settings. The panel provides relay route management and Relay Agent APIs.
3. Subscription tokens are stored as hashes. First startup generates an administrator password and writes it to the log.

#### Frontend updates

1. The Vue 3 and Element Plus UI includes node, subscription, template, relay, and settings pages.
2. The UI provides Chinese and English language packs and a Vite development server.

## Installation instructions

### Linux

Run `install.sh` as root and choose source compilation or prebuilt installation. The installer detects and installs the required tools:

```sh
curl -fsSL https://raw.githubusercontent.com/picdupe/SubLinkX/main/install.sh | sudo bash
```

On a first install without `.env`, the installer prompts for the client IP allowlist. A blank value allows loopback clients only. The generated administrator password appears in the installation output. View service logs with `journalctl -u sublink`.

Prebuilt packages are published for Linux amd64 and arm64 when a `v*.*.*` version tag is pushed.

Run `sublink` to open the service manager, or use `systemctl` directly.

## Quick start

### Docker (Docker Compose)

Requires Docker Engine and Docker Compose v2. Run from the repository root:

```sh
cp .env.example .env
docker compose up -d
docker compose logs -f sublink
```

To run the published image without Compose, create `.env` and persistent directories, then pull and start it. On Linux, UID/GID `10001:10001` must be able to write to these directories:

```sh
mkdir -p db logs template
sudo chown -R 10001:10001 db logs template
docker pull ghcr.io/picdupe/sublinkx:latest
docker run -d --name SubLinkX --user 10001:10001 -p 8000:8000 --env-file .env \
  -v "$PWD/db:/app/db" -v "$PWD/template:/app/template" -v "$PWD/logs:/app/logs" \
  --restart unless-stopped ghcr.io/picdupe/sublinkx:latest
```

To build a local image from source, run `docker build -t sublinkx:latest .`.

### Backend development

Requires Go 1.22 or later. Run from the repository root:

```sh
go mod download
go run . run -port 8000
```

Build and run the binary:

```sh
go build -o sublinkx .
./sublinkx run -port 8000
```

On Windows, run `sublinkx.exe`. Without a subcommand, the application uses the port in `db/config.yaml`.

### Frontend development

Requires Node.js 18 or later and pnpm. In another terminal, run:

```sh
cd webs
pnpm install
pnpm dev
```

Vite listens on port `8081` and proxies API requests to `http://localhost:8000` by default. Set `VITE_APP_PORT` and `VITE_APP_API_URL` in `webs/.env.development`. Build with `pnpm build`; the Go service serves frontend assets from `static`.

## First login

On first startup, the application creates `admin` and prints a randomly generated password in the backend log. Change it after signing in.

```sh
docker compose logs sublink
```

For a systemd installation, use `journalctl -u sublink -n 100 --no-pager` to view the password and startup logs.

## Environment variables

Configure `.env` in the repository root. Compose passes its variables to the container; local Go runs read the file from the current directory.

| Variable | Purpose |
| --- | --- |
| `CORS_ALLOWED_ORIGINS` | Comma-separated browser Origins allowed to call the API. Include the scheme and any non-default port. Wildcards are not supported. |
| `TRUSTED_PROXIES` | Trusted reverse proxy or CDN IP/CIDR list. Forwarded headers are used to determine the client IP only when the direct peer is trusted. |
| `ALLOWED_CLIENT_IPS` | Client source IP/CIDR allowlist. When empty, only loopback clients are allowed. |
| `SUBLINK_UID`, `SUBLINK_GID` | UID/GID for the Docker process; both default to `10001`. |

`TRUSTED_PROXIES` identifies trusted proxies; `ALLOWED_CLIENT_IPS` restricts client addresses. Behind a CDN or reverse proxy, add the direct proxy address seen by the application to `TRUSTED_PROXIES` and configure it to forward a supported client IP header. For cross-origin browser access, add the site Origin to `CORS_ALLOWED_ORIGINS`.

## Data and backups

- `db/sublink.db`: SQLite database containing accounts, nodes, subscriptions, and relay management data.
- `db/config.yaml`: server port and runtime configuration.
- `template/`: subscription output templates.
- `logs/`: application logs.

Back up `db/` and custom templates before upgrading. Database migrations run at startup.

## Subscription links

Subscription URLs use the `/c/` path and include an access token and client type. Keep tokens private.

## License

[MIT](LICENSE)

