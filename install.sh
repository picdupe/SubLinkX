#!/usr/bin/env bash
set -Eeuo pipefail

INSTALL_DIR="/usr/local/bin/sublink"
SERVICE_NAME="sublink"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
MENU_PATH="/usr/bin/sublink"
REPO_URL="${SUBLINK_REPO_URL:-https://github.com/picdupe/SubLinkX.git}"
BRANCH="${SUBLINK_BRANCH:-main}"
RELEASE_REPO="${SUBLINK_RELEASE_REPO:-picdupe/SubLinkX}"

fail() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
}

if [[ "$(id -u)" -ne 0 ]]; then
    fail "Run this installer as root (for example: curl ... | sudo bash)."
fi

package_manager=""
if command -v apt-get >/dev/null 2>&1; then
    package_manager="apt"
elif command -v dnf >/dev/null 2>&1; then
    package_manager="dnf"
elif command -v yum >/dev/null 2>&1; then
    package_manager="yum"
elif command -v zypper >/dev/null 2>&1; then
    package_manager="zypper"
fi

install_packages() {
    local package
    local mapped_package
    local -a packages=()

    if [[ -z "$package_manager" ]]; then
        printf 'No supported package manager found; cannot install: %s\n' "$*" >&2
        return 1
    fi

    for package in "$@"; do
        mapped_package="$package"
        case "$package" in
          go)
            case "$package_manager" in
                apt) mapped_package="golang-go" ;;
                dnf|yum) mapped_package="golang" ;;
            esac
            ;;
          awk) mapped_package="gawk" ;;
          systemctl|journalctl) mapped_package="systemd" ;;
        esac
        packages+=("$mapped_package")
    done

    case "$package_manager" in
        apt)
            DEBIAN_FRONTEND=noninteractive apt-get update || return 1
            DEBIAN_FRONTEND=noninteractive apt-get install -y "${packages[@]}" || return 1
            ;;
        dnf) dnf install -y "${packages[@]}" || return 1 ;;
        yum) yum install -y "${packages[@]}" || return 1 ;;
        zypper) zypper --non-interactive install "${packages[@]}" || return 1 ;;
    esac
}

if [[ ! -d /run/systemd/system ]]; then
    fail "A running systemd service manager is required."
fi

ensure_tools() {
    local command_name
    local package
    local missing=false
    local -a packages=()

    for command_name in "$@"; do
        if command -v "$command_name" >/dev/null 2>&1; then
            continue
        fi
        missing=true
        case "$command_name" in
            sha256sum|install|head|tail|tr|sort|cut|date|cp|chmod|mkdir|rm|sleep) package="coreutils" ;;
            *) package="$command_name" ;;
        esac
        case " ${packages[*]} " in
            *" $package "*) ;;
            *) packages+=("$package") ;;
        esac
    done

    if [[ ! -s /etc/ssl/certs/ca-certificates.crt && ! -s /etc/pki/tls/certs/ca-bundle.crt ]]; then
        packages+=(ca-certificates)
        missing=true
    fi

    if [[ "$missing" == true ]]; then
        install_packages "${packages[@]}" || fail "Unable to install required tools: ${packages[*]}"
    fi

    for command_name in "$@"; do
        command -v "$command_name" >/dev/null 2>&1 || fail "Required tool is unavailable: $command_name"
    done
}

if ! command -v systemctl >/dev/null 2>&1; then
    install_packages systemd || fail "Unable to install systemd tools."
fi
command -v systemctl >/dev/null 2>&1 || fail "systemctl is not available."

timezone=""
if command -v timedatectl >/dev/null 2>&1; then
    timezone="$(timedatectl show --property=Timezone --value 2>/dev/null || true)"
fi
if [[ -z "$timezone" && -r /etc/timezone ]]; then
    IFS= read -r timezone </etc/timezone || timezone=""
fi
if [[ -z "$timezone" && -e /etc/localtime ]]; then
    resolved_timezone="$(readlink -f /etc/localtime 2>/dev/null || true)"
    if [[ "$resolved_timezone" == */zoneinfo/* ]]; then
        timezone="${resolved_timezone#*/zoneinfo/}"
    fi
fi
case "${timezone,,}" in
    asia/shanghai|asia/chongqing|asia/harbin|asia/urumqi|asia/hong_kong|asia/macau|asia/taipei|prc|roc)
        default_language="zh"
        ;;
    *) default_language="en" ;;
esac

say() {
    local chinese="$1"
    local english="$2"
    shift 2
    if [[ "$ui_language" == "zh" ]]; then
        printf "$chinese" "$@"
    else
        printf "$english" "$@"
    fi
}

if [[ -r /dev/tty ]]; then
    ui_language="$default_language"
    if [[ "$default_language" == "zh" ]]; then
        language_prompt='当前默认语言：简体中文'
    else
        language_prompt='Current default language: English'
    fi
    printf '%s\nChoose language / 选择语言:\n  1. English\n  2. 简体中文\n' "$language_prompt" >/dev/tty
    printf 'Selection [1-2, Enter to accept default]: ' >/dev/tty
    IFS= read -r language_choice </dev/tty || language_choice=""
    if [[ -z "$language_choice" ]]; then
        language_choice="$ui_language"
    fi
    case "$language_choice" in
        1|en|en-US|en-us) ui_language="en" ;;
        2|zh|zh-CN|zh-cn) ui_language="zh" ;;
        *) fail "$(say '请输入 1（简体中文）或 2（English）。' 'Choose 1 (Simplified Chinese) or 2 (English).')" ;;
    esac
else
    ui_language="${SUBLINK_LANG:-$default_language}"
    case "$ui_language" in
        1|zh|zh-CN|zh-cn) ui_language="zh" ;;
        2|en|en-US|en-us) ui_language="en" ;;
        *) fail "SUBLINK_LANG must be 'zh' or 'en'." ;;
    esac
fi

install_method="${SUBLINK_INSTALL_METHOD:-}"
if [[ -z "$install_method" ]]; then
    if [[ -r /dev/tty ]]; then
        say '请选择安装方式：\n  1. 从源码编译\n  2. 安装预构建包\n' 'Choose installation method:\n  1. Build from source\n  2. Install prebuilt release\n' >/dev/tty
        say '请输入选项 [1-2]：' 'Selection [1-2]: ' >/dev/tty
        IFS= read -r install_method </dev/tty || install_method=""
    else
        fail "$(say '非交互安装请设置 SUBLINK_INSTALL_METHOD 为 source 或 prebuilt。' 'Set SUBLINK_INSTALL_METHOD to source or prebuilt for non-interactive installation.')"
    fi
fi

case "$(uname -m)" in
    x86_64|amd64) go_arch="amd64" ;;
    aarch64|arm64) go_arch="arm64" ;;
    *) fail "$(say '不支持的 CPU 架构：%s\n' 'Unsupported CPU architecture: %s\n' "$(uname -m)")" ;;
esac

case "$install_method" in
    1|source)
        install_method="source"
        ;;
    2|prebuilt)
        install_method="prebuilt"
        ;;
    *) fail "$(say '请选择 1/source 或 2/prebuilt。' 'Choose 1/source or 2/prebuilt.')" ;;
esac

tmp_dir="$(mktemp -d)"
cleanup() {
    rm -rf "$tmp_dir"
}
trap cleanup EXIT

if [[ "$install_method" == "source" ]]; then
    ensure_tools install curl tar git sed grep awk head tail tr sort cut date cp chmod mkdir rm sleep journalctl
else
    ensure_tools install curl tar sha256sum sed grep head tail tr cut date cp chmod mkdir rm sleep journalctl
fi

find_usable_go() {
    local candidate
    local version
    local -a candidates=()

    if command -v go >/dev/null 2>&1; then
        candidates+=("$(command -v go)")
    fi
    for candidate in /opt/sublink-go-*/bin/go; do
        [[ -x "$candidate" ]] && candidates+=("$candidate")
    done

    for candidate in "${candidates[@]}"; do
        version="$("$candidate" version 2>/dev/null | awk '{print $3}' | sed 's/^go//')"
        if [[ -n "$version" && "$(printf '%s\n' "1.22" "$version" | sort -V | head -n1)" == "1.22" ]]; then
            GO_BIN="$candidate"
            return 0
        fi
    done
    return 1
}

install_go_toolchain() {
    local go_version
    local go_archive
    local go_root

    go_version="$(curl -fsSL 'https://go.dev/dl/?mode=json' | sed -nE 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"go([^"]+)".*/\1/p' | head -n1)" || fail "$(say '无法获取最新 Go 版本。' 'Unable to get the latest Go version.')"
    [[ -n "$go_version" ]] || fail "$(say '无法解析最新 Go 版本。' 'Unable to parse the latest Go version.')"
    go_archive="go${go_version}.linux-${go_arch}.tar.gz"
    go_root="/opt/sublink-go-${go_version}"
    say '正在下载 Go %s...\n' 'Downloading Go %s...\n' "$go_version"
    curl -fL "https://go.dev/dl/${go_archive}" -o "$tmp_dir/$go_archive" || fail "$(say '无法下载 Go %s。' 'Unable to download Go %s.' "$go_version")"
    mkdir -p "$go_root"
    tar -xzf "$tmp_dir/$go_archive" -C "$go_root" --strip-components=1 || fail "$(say '无法安装 Go %s。' 'Unable to install Go %s.' "$go_version")"
    GO_BIN="$go_root/bin/go"
}

if [[ "$install_method" == "source" ]] && ! find_usable_go; then
    install_packages go || true
    if ! find_usable_go; then
        install_go_toolchain
        find_usable_go || fail "Installed Go toolchain is not usable."
    fi
fi

if [[ "$install_method" == "source" ]]; then
    say '正在克隆 %s（分支 %s）...\n' 'Cloning %s (branch %s)...\n' "$REPO_URL" "$BRANCH"
    git clone --depth 1 --branch "$BRANCH" "$REPO_URL" "$tmp_dir/source" || fail "$(say '无法克隆项目源码。' 'Unable to clone the project source.')"

    say '正在为 linux/%s 编译 SubLinkX...\n' 'Building SubLinkX for linux/%s...\n' "$go_arch"
    (
        cd "$tmp_dir/source"
        CGO_ENABLED=0 GOOS=linux GOARCH="$go_arch" "$GO_BIN" build -ldflags='-w -s' -o "$tmp_dir/sublink" .
    ) || fail "$(say '编译失败，请检查 Go 模块网络访问和上方构建输出。' 'Build failed. Check Go module access and build output above.')"
    script_source="$tmp_dir/source"
else
    say '正在使用 %s 的最新预构建发行版。\n' 'Using the latest prebuilt release from %s.\n' "$RELEASE_REPO"
    asset="sublink-linux-${go_arch}.tar.gz"
    release_api="https://api.github.com/repos/${RELEASE_REPO}/releases/latest"
    release_tag="$(curl -fsSL -H 'Accept: application/vnd.github+json' "$release_api" | sed -nE 's/.*"tag_name"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' | head -n1)" || fail "$(say '无法获取最新发行版。' 'Unable to find the latest release.')"
    [[ -n "$release_tag" ]] || fail "$(say '没有已发布的发行版，请先发布版本标签或选择源码安装。' 'No published release found. Publish a version tag or choose source installation.')"

    asset_base="https://github.com/${RELEASE_REPO}/releases/download/${release_tag}/${asset}"
    say '正在下载 SubLinkX %s 预构建包（linux/%s）...\n' 'Downloading prebuilt SubLinkX %s for linux/%s...\n' "$release_tag" "$go_arch"
    curl -fL "$asset_base" -o "$tmp_dir/$asset" || fail "$(say '未找到预构建文件：%s' 'Prebuilt asset not found: %s' "$asset")"
    curl -fL "${asset_base}.sha256" -o "$tmp_dir/${asset}.sha256" || fail "$(say '未找到预构建包校验文件。' 'Prebuilt checksum not found.')"
    (cd "$tmp_dir" && sha256sum --status -c "${asset}.sha256") || fail "$(say '预构建包校验失败。' 'Prebuilt package checksum verification failed.')"
    say '预构建包校验通过。\n' 'Prebuilt package checksum verified.\n'

    mkdir -p "$tmp_dir/prebuilt"
    tar -xzf "$tmp_dir/$asset" -C "$tmp_dir/prebuilt" || fail "$(say '无法解压预构建包。' 'Unable to extract the prebuilt package.')"
    install -m 0755 "$tmp_dir/prebuilt/sublink" "$tmp_dir/sublink"
    script_source="$tmp_dir/prebuilt"
fi

[[ -s "$tmp_dir/sublink" ]] || fail "Installation package does not contain the SubLinkX executable."

mkdir -p "$INSTALL_DIR/db" "$INSTALL_DIR/logs" "$INSTALL_DIR/template"
install -m 0755 "$script_source/menu.sh" "$INSTALL_DIR/menu.sh"
install -m 0755 "$script_source/install.sh" "$INSTALL_DIR/install.sh"

if [[ ! -e "$INSTALL_DIR/.env" ]]; then
    install -m 0600 /dev/null "$INSTALL_DIR/.env"
    if [[ -r /dev/tty ]]; then
        say '允许访问的客户端 IP/CIDR（多个值用逗号分隔，留空仅允许本机访问）：' 'Allowed client IPs/CIDRs (comma-separated; leave blank for loopback only): ' >/dev/tty
        IFS= read -r allowed_client_ips </dev/tty || allowed_client_ips=""
        if [[ -n "$allowed_client_ips" ]]; then
            printf 'ALLOWED_CLIENT_IPS=%s\n' "$allowed_client_ips" >"$INSTALL_DIR/.env"
        fi
    else
        say '尚未设置 ALLOWED_CLIENT_IPS；配置 %s/.env 前将阻止远程客户端访问。\n' 'ALLOWED_CLIENT_IPS is unset; remote clients will be blocked until you configure %s/.env.\n' "$INSTALL_DIR" >&2
    fi
fi
chmod 0600 "$INSTALL_DIR/.env"
if grep -q '^SUBLINK_LANG=' "$INSTALL_DIR/.env"; then
    sed -i "s/^SUBLINK_LANG=.*/SUBLINK_LANG=$ui_language/" "$INSTALL_DIR/.env"
else
    printf '\nSUBLINK_LANG=%s\n' "$ui_language" >>"$INSTALL_DIR/.env"
fi
chmod 0600 "$INSTALL_DIR/.env"

timestamp="$(date +%Y%m%d%H%M%S)"
had_binary=false
had_service=false
if [[ -f "$INSTALL_DIR/sublink" ]]; then
    cp -p "$INSTALL_DIR/sublink" "$tmp_dir/previous-sublink"
    had_binary=true
fi
if [[ -f "$SERVICE_FILE" ]]; then
    cp -p "$SERVICE_FILE" "$tmp_dir/previous-service"
    had_service=true
fi

if systemctl is-active --quiet "$SERVICE_NAME"; then
    systemctl stop "$SERVICE_NAME"
fi

if [[ "$had_binary" == true ]]; then
    cp -p "$INSTALL_DIR/sublink" "$INSTALL_DIR/sublink.bak.${timestamp}"
fi
if [[ -e "$MENU_PATH" ]] && ! grep -Fq 'SubLinkX service manager' "$MENU_PATH"; then
    cp -p "$MENU_PATH" "${MENU_PATH}.bak.${timestamp}"
fi
install -m 0755 "$INSTALL_DIR/menu.sh" "$MENU_PATH"
install -m 0755 "$tmp_dir/sublink" "$INSTALL_DIR/sublink"

cat >"$SERVICE_FILE" <<EOF
[Unit]
Description=SubLinkX Service
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=$INSTALL_DIR
EnvironmentFile=-$INSTALL_DIR/.env
ExecStart=$INSTALL_DIR/sublink
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable "$SERVICE_NAME" >/dev/null
service_start_time="$(date --iso-8601=seconds)"
if ! systemctl restart "$SERVICE_NAME"; then
    printf 'Service failed to start; restoring the previous installation.\n' >&2
    if [[ "$had_binary" == true ]]; then
        install -m 0755 "$tmp_dir/previous-sublink" "$INSTALL_DIR/sublink"
    else
        rm -f "$INSTALL_DIR/sublink"
    fi
    if [[ "$had_service" == true ]]; then
        cp -p "$tmp_dir/previous-service" "$SERVICE_FILE"
    else
        systemctl disable "$SERVICE_NAME" >/dev/null 2>&1 || true
        rm -f "$SERVICE_FILE"
    fi
    systemctl daemon-reload
    if [[ "$had_service" == true ]]; then
        systemctl restart "$SERVICE_NAME" || true
    fi
    fail "SubLinkX did not start. See: journalctl -u ${SERVICE_NAME} -n 100 --no-pager"
fi

initial_credentials=""
service_initialized=false
if command -v journalctl >/dev/null 2>&1; then
    for ((attempt = 0; attempt < 30; attempt++)); do
        service_logs="$(journalctl -u "$SERVICE_NAME" --since "$service_start_time" -o cat --no-pager 2>/dev/null || true)"
        initial_credentials="$(printf '%s\n' "$service_logs" | grep -F '已创建初始管理员账号' | tail -n1 || true)"
        if grep -Fq '数据库初始化成功' <<<"$service_logs"; then
            service_initialized=true
            break
        fi
        if ! systemctl is-active --quiet "$SERVICE_NAME"; then
            break
        fi
        sleep 1
    done
fi

say '\nSubLinkX 已安装并运行。\n' '\nSubLinkX is installed and running.\n'
say '面板地址：http://<服务器 IP>:8000（默认端口，可在 db/config.yaml 中配置）\n' 'Panel: http://<server-ip>:8000 (default; configured in db/config.yaml)\n'
say '服务状态：systemctl status %s\n' 'Service status: systemctl status %s\n' "$SERVICE_NAME"
say '服务日志：journalctl -u %s -f\n' 'Service logs: journalctl -u %s -f\n' "$SERVICE_NAME"
say '安装目录：%s\n' 'Installation directory: %s\n' "$INSTALL_DIR"
allowed_client_ips="$(sed -nE 's/^[[:space:]]*ALLOWED_CLIENT_IPS[[:space:]]*=[[:space:]]*(.*)$/\1/p' "$INSTALL_DIR/.env" | tail -n1 | tr -d '[:space:]' | sed "s/[\"']//g")"
if [[ -z "$allowed_client_ips" ]]; then
    say 'ALLOWED_CLIENT_IPS 为空，仅允许本机访问面板。\n' 'ALLOWED_CLIENT_IPS is empty; only loopback clients can access the panel.\n'
fi

if [[ -n "$initial_credentials" ]]; then
    if [[ "$ui_language" == "zh" ]]; then
        printf '\n初始管理员凭据（请妥善保存）：\n%s\n' "$initial_credentials"
    else
        printf '\nInitial administrator credentials (store them securely):\n%s\n' "$initial_credentials"
    fi
elif [[ "$service_initialized" == true ]]; then
    if [[ "$ui_language" == "zh" ]]; then
        printf '数据库中已有管理员账号，未生成新密码。请使用原密码登录；如已忘记，请从服务菜单选择“重置管理员账号”。\n'
    else
        printf 'An administrator account already exists, so no new password was generated. Use the existing password or reset it from the service menu if needed.\n'
    fi
else
    if [[ "$ui_language" == "zh" ]]; then
        printf '服务已启动，但未能确认数据库初始化完成，请检查服务状态后重试安装器。\n'
    else
        printf 'The service started, but database initialization could not be confirmed. Check the service status and rerun the installer.\n'
    fi
fi
