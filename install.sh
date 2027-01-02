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
          flock) mapped_package="util-linux" ;;
          ip)
            case "$package_manager" in
                apt) mapped_package="iproute2" ;;
                dnf|yum) mapped_package="iproute" ;;
                zypper) mapped_package="iproute2" ;;
            esac
            ;;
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
            sha256sum|install|head|tail|tr|sort|cut|date|cp|chmod|mkdir|rm|sleep|mktemp|mv|cat|readlink) package="coreutils" ;;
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

read_install_setting() {
    local key="$1"
    [[ -r "$INSTALL_DIR/.env" ]] || return 0
    sed -n "s/^${key}=//p" "$INSTALL_DIR/.env" | tail -n1 | tr -d '\r"'
}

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

update_mode="${SUBLINK_UPDATE:-0}"
stored_language="$(read_install_setting SUBLINK_LANG | tr '[:upper:]' '[:lower:]')"
stored_install_method="$(read_install_setting SUBLINK_INSTALL_METHOD | tr '[:upper:]' '[:lower:]')"
reuse_install_settings=false

if [[ "$update_mode" == "1" && ( "$stored_install_method" == "source" || "$stored_install_method" == "prebuilt" ) ]]; then
    reuse_install_settings=true
    case "$stored_language" in
        zh|zh-cn) ui_language="zh" ;;
        en|en-us) ui_language="en" ;;
        *) ui_language="$default_language" ;;
    esac
else
    ui_language="$default_language"
    if [[ "$update_mode" == "1" ]]; then
        case "$stored_language" in
            zh|zh-cn) default_language="zh"; ui_language="zh" ;;
            en|en-us) default_language="en"; ui_language="en" ;;
        esac
    fi
fi

if [[ "$reuse_install_settings" != true && -r /dev/tty ]]; then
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
elif [[ "$reuse_install_settings" != true ]]; then
    ui_language="${SUBLINK_LANG:-$default_language}"
    case "$ui_language" in
        1|zh|zh-CN|zh-cn) ui_language="zh" ;;
        2|en|en-US|en-us) ui_language="en" ;;
        *) fail "SUBLINK_LANG must be 'zh' or 'en'." ;;
    esac
fi

if [[ "$reuse_install_settings" == true ]]; then
    install_method="$stored_install_method"
else
    install_method="${SUBLINK_INSTALL_METHOD:-}"
fi
if [[ "$reuse_install_settings" != true && -z "$install_method" ]]; then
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

ensure_tools mktemp
mkdir -p "$INSTALL_DIR" || fail "$(say '无法创建安装目录：%s' 'Unable to create installation directory: %s' "$INSTALL_DIR")"
tmp_dir="$(mktemp -d "$INSTALL_DIR/.install.XXXXXX")"
install_transaction=false
install_committed=false
service_was_active=false
service_was_enabled=false
service_update_started=false
database_snapshot_ready=false
service_state=""
service_main_pid=""
database_snapshot_paths=()
database_snapshot_names=()
database_symlink_paths=()
database_symlink_names=()
database_files=(
    "$INSTALL_DIR/db/sublink.db"
    "$INSTALL_DIR/db/sublink.db-wal"
    "$INSTALL_DIR/db/sublink.db-shm"
    "$INSTALL_DIR/db/sublink.db-journal"
    "$INSTALL_DIR/db/config.yaml"
)
env_target_path=""
env_target_snapshot_ready=false
env_file_tmp=""
binary_backup_path=""
menu_backup_path=""
service_file_tmp=""
menu_path_tmp=""

detect_panel_origins() {
    local line index interface address panel_port="8000"
    local config_file="$INSTALL_DIR/db/config.yaml"
    local -a addresses=("http://localhost:8000" "http://127.0.0.1:8000")

    if [[ -r "$config_file" ]]; then
        panel_port="$(sed -nE 's/^[[:space:]]*port:[[:space:]]*([0-9]+).*$/\1/p' "$config_file" | tail -n1)"
        [[ "$panel_port" =~ ^[0-9]+$ ]] || panel_port="8000"
        addresses=("http://localhost:${panel_port}" "http://127.0.0.1:${panel_port}")
    fi

    while IFS= read -r line; do
        read -r index interface _ address _ <<<"$line"
        interface="${interface%%@*}"
        case "$interface" in
            docker*|br-*|veth*|virbr*|cni*|flannel*|podman*) continue ;;
        esac
        address="${address%%/*}"
        case "$address" in
            ""|127.*|169.254.*) continue ;;
        esac
        case " ${addresses[*]} " in
            *"http://${address}:${panel_port}"*) ;;
            *) addresses+=("http://${address}:${panel_port}") ;;
        esac
    done < <(ip -o -4 addr show scope global 2>/dev/null || true)

    local IFS=,
    printf '%s\n' "${addresses[*]}"
}

atomic_install() {
    local source="$1"
    local destination="$2"
    local mode="$3"
    local temporary

    temporary="$(mktemp "${destination}.XXXXXX")" || return 1
    if install -m "$mode" "$source" "$temporary" && mv -fT -- "$temporary" "$destination"; then
        return 0
    fi
    rm -f -- "$temporary"
    return 1
}

backup_existing() {
    local path="$1"
    local name="$2"
    if [[ -e "$path" || -L "$path" ]]; then
        cp -a -- "$path" "$tmp_dir/backup-$name"
    fi
}

restore_existing() {
    local path="$1"
    local name="$2"
    rm -f -- "$path" || return 1
    if [[ -e "$tmp_dir/backup-$name" || -L "$tmp_dir/backup-$name" ]]; then
        cp -a -- "$tmp_dir/backup-$name" "$path" || return 1
    fi
}

finish_install() {
    local exit_code=$?
    local rollback_failed=false
    local service_stopped=true
    local service_state=""
    local service_main_pid=""
    local database_index
    trap - EXIT
    [[ -z "$service_file_tmp" ]] || rm -f -- "$service_file_tmp" || true
    [[ -z "$menu_path_tmp" ]] || rm -f -- "$menu_path_tmp" || true
    [[ -z "$env_file_tmp" ]] || rm -f -- "$env_file_tmp" || true
    if [[ "$install_transaction" == true && "$install_committed" != true ]]; then
        say '安装未完成，正在恢复之前的文件和服务状态。\n' 'Installation failed; restoring previous files and service state.\n' >&2 || true
        if [[ "$service_update_started" == true ]]; then
            service_state="$(systemctl show --property=ActiveState --value "$SERVICE_NAME" 2>/dev/null || true)"
            service_main_pid="$(systemctl show --property=MainPID --value "$SERVICE_NAME" 2>/dev/null || true)"
            if [[ "$service_main_pid" =~ ^[1-9][0-9]*$ ]] || [[ "$service_state" =~ ^(active|activating|reloading|deactivating)$ ]]; then
                if ! systemctl stop "$SERVICE_NAME" >/dev/null 2>&1; then
                    rollback_failed=true
                    service_stopped=false
                fi
            fi
            if [[ "$service_stopped" == true ]]; then
                service_state="$(systemctl show --property=ActiveState --value "$SERVICE_NAME" 2>/dev/null || true)"
                service_main_pid="$(systemctl show --property=MainPID --value "$SERVICE_NAME" 2>/dev/null || true)"
                if [[ "$service_main_pid" =~ ^[1-9][0-9]*$ ]] || [[ "$service_state" =~ ^(active|activating|reloading|deactivating)$ ]]; then
                    rollback_failed=true
                    service_stopped=false
                fi
            fi
        fi
        if [[ "$service_stopped" == true ]]; then
            restore_existing "$INSTALL_DIR/sublink" sublink || rollback_failed=true
            restore_existing "$INSTALL_DIR/menu.sh" install-menu || rollback_failed=true
            restore_existing "$INSTALL_DIR/install.sh" install-script || rollback_failed=true
            restore_existing "$INSTALL_DIR/.env" env || rollback_failed=true
            if [[ "$env_target_snapshot_ready" == true ]]; then
                restore_existing "$env_target_path" env-target || rollback_failed=true
            fi
            restore_existing "$SERVICE_FILE" service || rollback_failed=true
            restore_existing "$MENU_PATH" menu-path || rollback_failed=true
            if [[ "$database_snapshot_ready" == true ]]; then
                for database_index in "${!database_snapshot_paths[@]}"; do
                    restore_existing "${database_snapshot_paths[$database_index]}" "${database_snapshot_names[$database_index]}" || rollback_failed=true
                done
                for database_index in "${!database_symlink_paths[@]}"; do
                    restore_existing "${database_symlink_paths[$database_index]}" "${database_symlink_names[$database_index]}" || rollback_failed=true
                done
            fi
        fi
        if [[ "$service_update_started" == true && "$service_stopped" == true && "$rollback_failed" == false ]]; then
            systemctl daemon-reload >/dev/null 2>&1 || rollback_failed=true
            if [[ "$rollback_failed" == false ]]; then
                if [[ "$service_was_enabled" == true ]]; then
                    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1 || rollback_failed=true
                elif systemctl is-enabled --quiet "$SERVICE_NAME"; then
                    systemctl disable "$SERVICE_NAME" >/dev/null 2>&1 || rollback_failed=true
                fi
            fi
            if [[ "$service_was_active" == true && "$rollback_failed" == false ]]; then
                systemctl start "$SERVICE_NAME" >/dev/null 2>&1 || rollback_failed=true
            fi
        fi
        if [[ "$rollback_failed" == true ]]; then
            say '自动回滚未能完全完成；备份保留在：%s\n' 'Automatic rollback was incomplete; backups were kept at: %s\n' "$tmp_dir" >&2
        else
            [[ -z "$binary_backup_path" ]] || rm -f -- "$binary_backup_path"
            [[ -z "$menu_backup_path" ]] || rm -f -- "$menu_backup_path"
            if ! rm -rf -- "$tmp_dir"; then
                say '安装已回滚，但临时备份无法清理：%s\n' 'Installation was rolled back, but temporary backups could not be removed: %s\n' "$tmp_dir" >&2 || true
            fi
        fi
    else
        if ! rm -rf -- "$tmp_dir"; then
            say '临时文件无法清理：%s\n' 'Temporary installer files could not be removed: %s\n' "$tmp_dir" >&2 || true
        fi
    fi
    exit "$exit_code"
}
trap finish_install EXIT

if [[ "$install_method" == "source" ]]; then
    ensure_tools install curl tar git sed grep awk head tail tr sort cut date cp chmod mkdir rm sleep journalctl ip sha256sum flock mv cat readlink
else
    ensure_tools install curl tar sha256sum sed grep head tail tr cut date cp chmod mkdir rm sleep journalctl ip flock mv cat readlink
fi

exec 9>/run/sublinkx-install.lock
flock -n 9 || fail "$(say '另一个安装或更新进程正在运行。' 'Another install or update is already running.')"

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
    local release_json
    local go_sha256

    release_json="$(curl -fsSL 'https://go.dev/dl/?mode=json')" || fail "$(say '无法获取最新 Go 版本。' 'Unable to get the latest Go version.')"
    go_version="$(sed -nE 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"go([^"]+)".*/\1/p' <<<"$release_json" | head -n1)"
    [[ -n "$go_version" ]] || fail "$(say '无法解析最新 Go 版本。' 'Unable to parse the latest Go version.')"
    go_archive="go${go_version}.linux-${go_arch}.tar.gz"
    go_sha256="$(awk -v archive="$go_archive" '
        /"filename"[[:space:]]*:/ {
            filename=$0
            sub(/^.*"filename"[[:space:]]*:[[:space:]]*"/, "", filename)
            sub(/".*$/, "", filename)
            in_archive=(filename == archive)
            next
        }
        in_archive && /"sha256"[[:space:]]*:/ {
            checksum=$0
            sub(/^.*"sha256"[[:space:]]*:[[:space:]]*"/, "", checksum)
            sub(/".*$/, "", checksum)
            print checksum
            exit
        }
        in_archive && /^[[:space:]]*}/ { in_archive=0 }
    ' <<<"$release_json")"
    [[ "$go_sha256" =~ ^[[:xdigit:]]{64}$ ]] || fail "$(say '无法验证 Go 安装包校验值。' 'Unable to obtain a valid Go archive checksum.')"
    go_root="/opt/sublink-go-${go_version}"
    say '正在下载 Go %s...\n' 'Downloading Go %s...\n' "$go_version"
    curl -fL "https://go.dev/dl/${go_archive}" -o "$tmp_dir/$go_archive" || fail "$(say '无法下载 Go %s。' 'Unable to download Go %s.' "$go_version")"
    printf '%s  %s\n' "$go_sha256" "$tmp_dir/$go_archive" | sha256sum --status -c - || fail "$(say 'Go 安装包校验失败。' 'Go archive checksum verification failed.')"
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
    if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1 ||
        ! node -e 'process.exit(Number(process.versions.node.split(".")[0]) >= 24 ? 0 : 1)'; then
        fail "$(say '源码安装需要 Node.js 24 或更高版本及 npm，请先安装。' 'Source installation requires Node.js 24 or newer and npm. Install them first.')"
    fi

    say '正在克隆 %s（分支 %s）...\n' 'Cloning %s (branch %s)...\n' "$REPO_URL" "$BRANCH"
    git clone --depth 1 --branch "$BRANCH" "$REPO_URL" "$tmp_dir/source" || fail "$(say '无法克隆项目源码。' 'Unable to clone the project source.')"

    say '正在构建前端资源...\n' 'Building frontend assets...\n'
    (
        cd "$tmp_dir/source/webs" &&
        HUSKY=0 npm exec --yes --package=pnpm@12.18.0 -- pnpm install --frozen-lockfile &&
        npm exec --yes --package=pnpm@12.18.0 -- pnpm build &&
        mkdir -p ../static &&
        cp -a dist/. ../static/
    ) || fail "$(say '前端构建失败，请检查 npm 网络访问和上方构建输出。' 'Frontend build failed. Check npm registry access and build output above.')"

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
[[ -s "$script_source/menu.sh" ]] || fail "Installation package does not contain the service menu."
[[ -s "$script_source/install.sh" ]] || fail "Installation package does not contain the installer."

for managed_path in \
    "$INSTALL_DIR/sublink" \
    "$INSTALL_DIR/menu.sh" \
    "$INSTALL_DIR/install.sh" \
    "$INSTALL_DIR/.env" \
    "$SERVICE_FILE" \
    "$MENU_PATH"; do
    if [[ -d "$managed_path" && ! -L "$managed_path" ]]; then
        fail "Managed file path is a directory: $managed_path"
    fi
done
mkdir -p "$INSTALL_DIR/db" "$INSTALL_DIR/logs" "$INSTALL_DIR/template"
for database_file in "${database_files[@]}"; do
    database_snapshot_path="$database_file"
    if [[ -L "$database_file" ]]; then
        database_snapshot_path="$(readlink -f -- "$database_file")" || fail "Unable to resolve database symlink: $database_file"
        [[ -n "$database_snapshot_path" && "$database_snapshot_path" != "/" ]] || fail "Invalid database symlink target: $database_file"
    fi
    if [[ -e "$database_snapshot_path" && ! -f "$database_snapshot_path" ]]; then
        fail "Database path is not a regular file: $database_snapshot_path"
    fi
done

backup_existing "$INSTALL_DIR/sublink" sublink
backup_existing "$INSTALL_DIR/menu.sh" install-menu
backup_existing "$INSTALL_DIR/install.sh" install-script
backup_existing "$INSTALL_DIR/.env" env
backup_existing "$SERVICE_FILE" service
backup_existing "$MENU_PATH" menu-path
if systemctl is-enabled --quiet "$SERVICE_NAME"; then
    service_was_enabled=true
fi
install_transaction=true

env_destination="$INSTALL_DIR/.env"
if [[ -L "$INSTALL_DIR/.env" ]]; then
    env_target_path="$(readlink -f -- "$INSTALL_DIR/.env")" || fail "Unable to resolve environment config symlink."
    [[ -n "$env_target_path" && "$env_target_path" != "/" ]] || fail "Invalid environment config symlink target."
    [[ ! -e "$env_target_path" || -f "$env_target_path" ]] || fail "Environment config target is not a regular file: $env_target_path"
    env_parent="${env_target_path%/*}"
    [[ -n "$env_parent" ]] || env_parent="/"
    [[ -d "$env_parent" ]] || fail "Environment config target directory does not exist: $env_parent"
    backup_existing "$env_target_path" env-target
    env_target_snapshot_ready=true
    env_destination="$env_target_path"
elif [[ -e "$INSTALL_DIR/.env" && ! -f "$INSTALL_DIR/.env" ]]; then
    fail "$(say '环境配置不是普通文件：%s/.env' 'Environment config is not a regular file: %s/.env' "$INSTALL_DIR")"
fi

env_file_tmp="$(mktemp "${env_destination}.XXXXXX")"
if [[ -e "$INSTALL_DIR/.env" ]]; then
    cat -- "$INSTALL_DIR/.env" >"$env_file_tmp"
else
    : >"$env_file_tmp"
    if [[ -r /dev/tty ]]; then
        say '允许访问的客户端 IP/CIDR（多个值用逗号分隔，留空仅允许本机访问）：' 'Allowed client IPs/CIDRs (comma-separated; leave blank for loopback only): ' >/dev/tty
        IFS= read -r allowed_client_ips </dev/tty || allowed_client_ips=""
        if [[ -n "$allowed_client_ips" ]]; then
            printf 'ALLOWED_CLIENT_IPS=%s\n' "$allowed_client_ips" >"$env_file_tmp"
        fi
    else
        say '尚未设置 ALLOWED_CLIENT_IPS；配置 %s/.env 前将阻止远程客户端访问。\n' 'ALLOWED_CLIENT_IPS is unset; remote clients will be blocked until you configure %s/.env.\n' "$INSTALL_DIR" >&2
    fi
fi

if ! grep -q '^CORS_ALLOWED_ORIGINS=' "$env_file_tmp" || [[ -z "$(sed -nE 's/^CORS_ALLOWED_ORIGINS=(.*)$/\1/p' "$env_file_tmp" | tail -n1)" ]]; then
    default_panel_origins="$(detect_panel_origins)"
    panel_origins="$default_panel_origins"
    if [[ -r /dev/tty ]]; then
        say '检测到的默认面板入口：%s\n' 'Detected default panel origins: %s\n' "$default_panel_origins" >/dev/tty
        say '面板访问入口（完整 Origin，多个用逗号分隔；留空使用默认值）：' 'Panel access origins (full Origins, comma-separated; press Enter to use defaults): ' >/dev/tty
        IFS= read -r configured_panel_origins </dev/tty || configured_panel_origins=""
        [[ -z "$configured_panel_origins" ]] || panel_origins="$configured_panel_origins"
    fi
    escaped_panel_origins="$(printf '%s' "$panel_origins" | sed 's/[\\&|]/\\&/g')"
    if grep -q '^CORS_ALLOWED_ORIGINS=' "$env_file_tmp"; then
        sed -i "s|^CORS_ALLOWED_ORIGINS=.*|CORS_ALLOWED_ORIGINS=$escaped_panel_origins|" "$env_file_tmp"
    else
        printf 'CORS_ALLOWED_ORIGINS=%s\n' "$panel_origins" >>"$env_file_tmp"
    fi
fi

chmod 0600 "$env_file_tmp"
if grep -q '^SUBLINK_LANG=' "$env_file_tmp"; then
    sed -i "s/^SUBLINK_LANG=.*/SUBLINK_LANG=$ui_language/" "$env_file_tmp"
else
    printf '\nSUBLINK_LANG=%s\n' "$ui_language" >>"$env_file_tmp"
fi
if grep -q '^SUBLINK_INSTALL_METHOD=' "$env_file_tmp"; then
    sed -i "s/^SUBLINK_INSTALL_METHOD=.*/SUBLINK_INSTALL_METHOD=$install_method/" "$env_file_tmp"
else
    printf 'SUBLINK_INSTALL_METHOD=%s\n' "$install_method" >>"$env_file_tmp"
fi
chmod 0600 "$env_file_tmp"
mv -fT -- "$env_file_tmp" "$env_destination"
env_file_tmp=""

timestamp="$(date +%Y%m%d%H%M%S)-$$"
backup_index=0
while [[ -e "$INSTALL_DIR/sublink.bak.${timestamp}" || -e "${MENU_PATH}.bak.${timestamp}" ]]; do
    backup_index=$((backup_index + 1))
    timestamp="$(date +%Y%m%d%H%M%S)-$$-${backup_index}"
done
if [[ -f "$INSTALL_DIR/sublink" ]]; then
    binary_backup_path="$INSTALL_DIR/sublink.bak.${timestamp}"
    cp -p "$INSTALL_DIR/sublink" "$binary_backup_path"
fi

service_state="$(systemctl show --property=ActiveState --value "$SERVICE_NAME" 2>/dev/null || true)"
service_main_pid="$(systemctl show --property=MainPID --value "$SERVICE_NAME" 2>/dev/null || true)"
if [[ "$service_main_pid" =~ ^[1-9][0-9]*$ ]] || [[ "$service_state" =~ ^(active|activating|reloading|deactivating)$ ]]; then
    service_was_active=true
fi
service_update_started=true
if [[ "$service_was_active" == true ]]; then
    systemctl stop "$SERVICE_NAME"
fi
service_state="$(systemctl show --property=ActiveState --value "$SERVICE_NAME" 2>/dev/null || true)"
service_main_pid="$(systemctl show --property=MainPID --value "$SERVICE_NAME" 2>/dev/null || true)"
if [[ "$service_main_pid" =~ ^[1-9][0-9]*$ ]] || [[ "$service_state" =~ ^(active|activating|reloading|deactivating)$ ]]; then
    fail "$(say '无法停止现有服务，已取消更新。' 'Could not stop the existing service; update cancelled.')"
fi

database_snapshot_paths=()
database_snapshot_names=()
database_symlink_paths=()
database_symlink_names=()
for database_file in "${database_files[@]}"; do
    database_snapshot_path="$database_file"
    if [[ -L "$database_file" ]]; then
        database_snapshot_path="$(readlink -f -- "$database_file")" || fail "Unable to resolve database symlink: $database_file"
        [[ -n "$database_snapshot_path" && "$database_snapshot_path" != "/" ]] || fail "Invalid database symlink target: $database_file"
        database_symlink_paths+=("$database_file")
        database_symlink_names+=("database-link-${database_file##*/}")
        backup_existing "$database_file" "database-link-${database_file##*/}"
    fi
    database_snapshot_paths+=("$database_snapshot_path")
    database_snapshot_names+=("database-${database_file##*/}")
    backup_existing "$database_snapshot_path" "database-${database_file##*/}"
done
database_snapshot_ready=true

if [[ -e "$MENU_PATH" ]] && ! grep -Fq 'SubLinkX service manager' "$MENU_PATH"; then
    menu_backup_path="${MENU_PATH}.bak.${timestamp}"
    cp -p "$MENU_PATH" "$menu_backup_path"
fi
atomic_install "$tmp_dir/sublink" "$INSTALL_DIR/sublink" 0755 || fail "$(say '无法安装 SubLinkX 程序文件。' 'Unable to install the SubLinkX executable.')"

service_file_tmp="$(mktemp "${SERVICE_FILE}.XXXXXX")"
cat >"$service_file_tmp" <<EOF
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
chmod 0644 "$service_file_tmp"
mv -fT -- "$service_file_tmp" "$SERVICE_FILE"
service_file_tmp=""

systemctl daemon-reload
systemctl enable "$SERVICE_NAME" >/dev/null
atomic_install "$script_source/menu.sh" "$INSTALL_DIR/menu.sh" 0755 || fail "$(say '无法安装服务菜单。' 'Unable to install the service menu.')"
atomic_install "$script_source/install.sh" "$INSTALL_DIR/install.sh" 0755 || fail "$(say '无法安装安装脚本。' 'Unable to install the installer.')"
menu_path_tmp="$(mktemp "${MENU_PATH}.XXXXXX")"
install -m 0755 "$INSTALL_DIR/menu.sh" "$menu_path_tmp"
mv -fT -- "$menu_path_tmp" "$MENU_PATH"
menu_path_tmp=""
service_start_time="$(date --iso-8601=seconds)"
if ! systemctl restart "$SERVICE_NAME"; then
    fail "$(say 'SubLinkX 未能启动。' 'SubLinkX did not start.')"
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
if [[ "$service_initialized" != true ]] || ! systemctl is-active --quiet "$SERVICE_NAME"; then
    fail "$(say '服务未能完成初始化，正在回滚安装。' 'Service initialization failed; rolling back the installation.')"
fi

install_committed=true

detect_private_ipv4() {
    local line index interface address
    local -a addresses=()

    while IFS= read -r line; do
        read -r index interface _ address _ <<<"$line"
        interface="${interface%%@*}"
        case "$interface" in
            docker*|br-*|veth*|virbr*|cni*|flannel*|podman*) continue ;;
        esac
        address="${address%%/*}"
        case "$address" in
            10.*|192.168.*|172.1[6-9].*|172.2[0-9].*|172.3[0-1].*|100.6[4-9].*|100.[7-9][0-9].*|100.1[0-1][0-9].*|100.12[0-7].*)
                case " ${addresses[*]} " in
                    *" $address "*) ;;
                    *) addresses+=("$address") ;;
                esac
                ;;
        esac
    done < <(ip -o -4 addr show scope global 2>/dev/null || true)

    printf '%s\n' "${addresses[@]}"
}

is_ipv4_address() {
    local octet
    local -a octets=()
    [[ "$1" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || return 1
    IFS=. read -r -a octets <<<"$1"
    for octet in "${octets[@]}"; do
        ((10#$octet <= 255)) || return 1
    done
}

private_ipv4="$(detect_private_ipv4)"
public_ipv4="$(curl -4fsS --max-time 5 https://api.ipify.org 2>/dev/null || true)"
is_ipv4_address "$public_ipv4" || public_ipv4=""
panel_port="$(sed -nE 's/^[[:space:]]*port:[[:space:]]*([0-9]+).*$/\1/p' "$INSTALL_DIR/db/config.yaml" 2>/dev/null | tail -n1)"
[[ "$panel_port" =~ ^[0-9]+$ ]] || panel_port=8000

say '\nSubLinkX 已安装并运行。\n' '\nSubLinkX is installed and running.\n'
allowed_client_ips="$(sed -nE 's/^[[:space:]]*ALLOWED_CLIENT_IPS[[:space:]]*=[[:space:]]*(.*)$/\1/p' "$INSTALL_DIR/.env" | tail -n1 | tr -d '[:space:]' | sed "s/[\"']//g")"
if [[ -z "$allowed_client_ips" ]]; then
    say 'ALLOWED_CLIENT_IPS 为空，仅允许本机访问面板。\n' 'ALLOWED_CLIENT_IPS is empty; only loopback clients can access the panel.\n'
fi

say '面板地址：\n内网：' 'Panel addresses:\nLAN: '
if [[ -n "$private_ipv4" ]]; then
    while IFS= read -r address; do
        [[ -z "$address" ]] || printf 'http://%s:%s\n' "$address" "$panel_port"
    done <<<"$private_ipv4"
else
    say '未检测到\n' 'Not detected\n'
fi
say '公网：' 'Public: '
if [[ -n "$public_ipv4" ]]; then
    printf 'http://%s:%s\n' "$public_ipv4" "$panel_port"
else
    say '未检测到\n' 'Not detected\n'
fi

if [[ -n "$initial_credentials" ]]; then
    initial_password="$(printf '%s\n' "$initial_credentials" | sed -nE 's/.*初始化密码：([^[:space:]]+).*/\1/p' | tail -n1)"
    [[ -n "$initial_password" ]] || initial_password="$initial_credentials"
    if [[ "$ui_language" == "zh" ]]; then
        printf '用户：admin\n密码：%s\n' "$initial_password"
    else
        printf 'Username: admin\nPassword: %s\n' "$initial_password"
    fi
elif [[ "$service_initialized" == true ]]; then
    if [[ "$ui_language" == "zh" ]]; then
        printf '用户：admin\n密码：已有账号密码未变更。如已忘记，请从服务菜单重置。\n'
    else
        printf 'Username: admin\nPassword: existing password unchanged. Reset it from the service menu if needed.\n'
    fi
else
    if [[ "$ui_language" == "zh" ]]; then
        printf '服务已启动，但未能确认数据库初始化完成，请检查服务状态后重试安装器。\n'
    else
        printf 'The service started, but database initialization could not be confirmed. Check the service status and rerun the installer.\n'
    fi
fi
