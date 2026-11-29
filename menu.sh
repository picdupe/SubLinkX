#!/usr/bin/env bash
set -Eeuo pipefail

INSTALL_DIR="/usr/local/bin/sublink"
SERVICE_NAME="sublink"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
BIN="$INSTALL_DIR/sublink"
MENU_PATH="/usr/bin/sublink"

ui_language="$(sed -n 's/^SUBLINK_LANG=//p' "$INSTALL_DIR/.env" 2>/dev/null | tail -n1 | tr -d '\r' | tr '[:upper:]' '[:lower:]')"
case "$ui_language" in
    zh|zh-cn) ui_language="zh" ;;
    *) ui_language="en" ;;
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

if [[ "$(id -u)" -ne 0 ]]; then
    printf 'Run this command as root.\n' >&2
    exit 1
fi

if [[ ! -x "$BIN" ]]; then
    printf 'SubLinkX binary not found: %s\n' "$BIN" >&2
    exit 1
fi

pause() {
    read -r -p "$(say '按回车键继续...' 'Press Enter to continue...')" _ || true
}

change_username() {
    local username
    read -r -p "$(say '新用户名：' 'New username: ')" username || return 0
    if [[ -z "$username" ]]; then
        return 2
    fi
    if (cd -- "$INSTALL_DIR" && "$BIN" setting -username "$username"); then
        say '用户名已更新。\n' 'Username updated.\n'
    else
        say '用户名更新失败。\n' 'Failed to update username.\n' >&2
        return 1
    fi
}

change_password() {
    local password confirmation password_bytes
    read -r -s -p "$(say '新密码：' 'New password: ')" password || return 0
    printf '\n'
    if [[ -z "$password" ]]; then
        return 2
    fi
    read -r -s -p "$(say '确认新密码：' 'Confirm new password: ')" confirmation || return 0
    printf '\n'
    if [[ -z "$confirmation" ]]; then
        unset password confirmation
        return 2
    fi
    if [[ "$password" != "$confirmation" ]]; then
        say '两次输入的密码不一致。\n' 'Passwords do not match.\n' >&2
        unset password confirmation
        return 1
    fi
    password_bytes="$(LC_ALL=C printf '%s' "$password" | wc -c)"
    if ((password_bytes < 8 || password_bytes > 72)); then
        say '密码长度必须为 8 到 72 字节。\n' 'Password must be between 8 and 72 bytes.\n' >&2
        unset password confirmation
        return 1
    fi
    if printf '%s' "$password" | (cd -- "$INSTALL_DIR" && "$BIN" setting -password-stdin); then
        say '密码已更新，现有登录令牌已失效。\n' 'Password updated; existing login tokens have been revoked.\n'
    else
        say '密码更新失败。\n' 'Failed to update password.\n' >&2
        unset password confirmation
        return 1
    fi
    unset password confirmation
}

update_env_setting() {
    local key="$1" value="$2" env_path="$INSTALL_DIR/.env"
    local env_backup env_tmp had_env=false service_was_active=false

    if [[ -L "$env_path" ]]; then
        env_path="$(readlink -f -- "$env_path")" || {
            say '无法解析环境配置符号链接。\n' 'Could not resolve the environment file symlink.\n' >&2
            return 1
        }
    fi
    if [[ -e "$env_path" && ! -f "$env_path" ]]; then
        say '环境配置不是普通文件。\n' 'Environment config is not a regular file.\n' >&2
        return 1
    fi
    if [[ "$key" == "CORS_ALLOWED_ORIGINS" && -z "$value" ]]; then
        say 'CORS 入口不能为空。\n' 'CORS origins cannot be empty.\n' >&2
        return 1
    fi

    env_tmp="$(mktemp "${env_path}.XXXXXX")" || return 1
    env_backup="$(mktemp "${env_path}.backup.XXXXXX")" || {
        rm -f -- "$env_tmp"
        return 1
    }
    if [[ -e "$env_path" ]]; then
        cp -p -- "$env_path" "$env_backup" || {
            rm -f -- "$env_tmp" "$env_backup"
            return 1
        }
        had_env=true
        ENV_KEY="$key" ENV_VALUE="$value" awk '
            BEGIN { key=ENVIRON["ENV_KEY"]; value=ENVIRON["ENV_VALUE"]; found=0 }
            index($0, key "=") == 1 { print key "=" value; found=1; next }
            { print }
            END { if (!found) print key "=" value }
        ' "$env_path" >"$env_tmp" || {
            rm -f -- "$env_tmp" "$env_backup"
            return 1
        }
    else
        ENV_KEY="$key" ENV_VALUE="$value" awk 'END { print ENVIRON["ENV_KEY"] "=" ENVIRON["ENV_VALUE"] }' </dev/null >"$env_tmp" || {
            rm -f -- "$env_tmp" "$env_backup"
            return 1
        }
    fi
    chmod 0600 "$env_tmp" || {
        rm -f -- "$env_tmp" "$env_backup"
        return 1
    }
    mv -fT -- "$env_tmp" "$env_path" || {
        rm -f -- "$env_tmp" "$env_backup"
        return 1
    }

    if systemctl is-active --quiet "$SERVICE_NAME"; then
        service_was_active=true
    fi
    if [[ "$service_was_active" == true ]]; then
        if systemctl restart "$SERVICE_NAME"; then
            sleep 1
            if systemctl is-active --quiet "$SERVICE_NAME"; then
                rm -f -- "$env_backup"
                say '配置已更新，服务已重启。\n' 'Configuration updated and service restarted.\n'
                return 0
            fi
        fi
        if [[ "$had_env" == true ]]; then
            cp -p -- "$env_backup" "$env_path"
        else
            rm -f -- "$env_path"
        fi
        if systemctl restart "$SERVICE_NAME"; then
            say '新配置启动失败，已恢复原配置和服务。\n' 'New config failed; previous config and service were restored.\n' >&2
        else
            say '新配置启动失败，已恢复原配置，但服务恢复失败。\n' 'New config failed; previous config restored, but service recovery failed.\n' >&2
        fi
        rm -f -- "$env_backup"
        return 1
    fi
    rm -f -- "$env_backup"
    say '配置已保存，将在服务下次启动时生效。\n' 'Configuration saved; it will take effect on the next service start.\n'
}

change_port() {
    local port service_backup service_tmp service_was_active=false
    read -r -p "$(say '新端口（1-65535）：' 'New port (1-65535): ')" port || return 0
    if [[ -z "$port" ]]; then
        return 2
    fi
    if [[ ! "$port" =~ ^[0-9]+$ ]] || ((port < 1 || port > 65535)); then
        say '端口无效，请输入 1 到 65535。\n' 'Invalid port. Enter 1 to 65535.\n' >&2
        return 1
    fi
    if [[ ! -f "$SERVICE_FILE" ]]; then
        say '未找到服务文件：%s\n' 'Service file not found: %s\n' "$SERVICE_FILE" >&2
        return 1
    fi
    service_backup="$(mktemp "${SERVICE_FILE}.backup.XXXXXX")" || return 1
    service_tmp="$(mktemp "${SERVICE_FILE}.XXXXXX")" || {
        rm -f -- "$service_backup"
        return 1
    }
    cp -p -- "$SERVICE_FILE" "$service_backup" || {
        rm -f -- "$service_backup" "$service_tmp"
        return 1
    }
    if systemctl is-active --quiet "$SERVICE_NAME"; then
        service_was_active=true
        if ! systemctl stop "$SERVICE_NAME" || systemctl is-active --quiet "$SERVICE_NAME"; then
            rm -f -- "$service_backup" "$service_tmp"
            say '无法停止服务，端口未修改。\n' 'Could not stop the service; port was not changed.\n' >&2
            return 1
        fi
    fi
    if ! sed -E "s|^ExecStart=.*$|ExecStart=$BIN run -port $port|" "$SERVICE_FILE" >"$service_tmp" ||
        ! chmod 0644 "$service_tmp" || ! mv -fT -- "$service_tmp" "$SERVICE_FILE"; then
        cp -p -- "$service_backup" "$SERVICE_FILE"
        systemctl daemon-reload >/dev/null 2>&1 || true
        [[ "$service_was_active" != true ]] || systemctl start "$SERVICE_NAME" || true
        rm -f -- "$service_backup" "$service_tmp"
        say '无法更新服务端口。\n' 'Could not update the service port.\n' >&2
        return 1
    fi
    if ! systemctl daemon-reload || {
        [[ "$service_was_active" == true ]] && {
            ! systemctl start "$SERVICE_NAME" ||
                sleep 1 && ! systemctl is-active --quiet "$SERVICE_NAME"
        }
    }; then
        cp -p -- "$service_backup" "$SERVICE_FILE"
        systemctl daemon-reload >/dev/null 2>&1 || true
        [[ "$service_was_active" != true ]] || systemctl start "$SERVICE_NAME" || true
        rm -f -- "$service_backup" "$service_tmp"
        say '端口修改失败，已恢复之前的服务设置。\n' 'Port update failed; previous service settings restored.\n' >&2
        return 1
    fi
    rm -f -- "$service_backup" "$service_tmp"
    say '服务端口已设置为 %s。\n' 'Service port set to %s.\n' "$port"
}

configure_menu() {
    local option value result pause_after_action
    while true; do
        pause_after_action=true
        say '\n修改配置\n' '\nConfigure settings\n'
        say '0. 返回\n' '0. Back\n'
        say '1. 修改用户\n' '1. Change username\n'
        say '2. 修改密码\n' '2. Change password\n'
        say '3. 修改端口\n' '3. Change port\n'
        say '4. 修改访问 IP\n' '4. Change allowed client IPs\n'
        say '5. 修改 CORS\n' '5. Change CORS origins\n'
        read -r -p "$(say '请输入选项：' 'Choose an option: ')" option || return 0
        case "$option" in
            0) return 0 ;;
            1)
                if change_username; then :; else
                    result=$?
                    if ((result == 2)); then pause_after_action=false; fi
                fi
                ;;
            2)
                if change_password; then :; else
                    result=$?
                    if ((result == 2)); then pause_after_action=false; fi
                fi
                ;;
            3)
                if change_port; then :; else
                    result=$?
                    if ((result == 2)); then pause_after_action=false; fi
                fi
                ;;
            4)
                read -r -p "$(say '允许访问的客户端 IP/CIDR（逗号分隔）：' 'Allowed client IPs/CIDRs (comma-separated): ')" value || value=""
                if [[ -n "$value" ]]; then
                    update_env_setting ALLOWED_CLIENT_IPS "$value" || true
                else
                    pause_after_action=false
                fi
                ;;
            5)
                read -r -p "$(say '面板访问入口 Origin（完整 URL，多个用逗号分隔）：' 'Panel access origins (full Origins, comma-separated): ')" value || value=""
                if [[ -n "$value" ]]; then
                    update_env_setting CORS_ALLOWED_ORIGINS "$value" || true
                else
                    pause_after_action=false
                fi
                ;;
            *) say '无效选项。\n' 'Unknown option.\n' >&2 ;;
        esac
        if [[ "$pause_after_action" == true ]]; then pause; fi
    done
}

while true; do
    say '\nSubLinkX 服务管理\n' '\nSubLinkX service manager\n'
    version="$(cd -- "$INSTALL_DIR" && "$BIN" --version 2>/dev/null || printf 'unknown')"
    say '版本：%s\n' 'Version: %s\n' "$version"
    say '状态：%s\n' 'Status: %s\n' "$(systemctl is-active "$SERVICE_NAME" 2>/dev/null || printf '未安装')"
    printf '\n'
    say '0. 退出\n' '0. Exit\n'
    say '1. 启动服务\n' '1. Start service\n'
    say '2. 停止服务\n' '2. Stop service\n'
    say '3. 重启服务\n' '3. Restart service\n'
    say '4. 查看服务状态\n' '4. Service status\n'
    say '5. 查看最近日志\n' '5. View recent service logs\n'
    say '6. 查看数据目录\n' '6. Show data locations\n'
    say '7. 修改配置\n' '7. Configure settings\n'
    say '8. 更新\n' '8. Update\n'
    say '9. 卸载\n' '9. Uninstall\n'
    read -r -p "$(say '请输入选项：' 'Choose an option: ')" option || exit 0

    case "$option" in
        1) systemctl start "$SERVICE_NAME" ;;
        2) systemctl stop "$SERVICE_NAME" ;;
        3) systemctl restart "$SERVICE_NAME" ;;
        4) systemctl status --no-pager "$SERVICE_NAME" || true ;;
        5) journalctl -u "$SERVICE_NAME" -n 100 --no-pager ;;
        6)
            say '数据库和配置：%s/db\n' 'Database and config: %s/db\n' "$INSTALL_DIR"
            say '模板：%s/template\n' 'Templates: %s/template\n' "$INSTALL_DIR"
            say '环境配置：%s/.env\n' 'Environment: %s/.env\n' "$INSTALL_DIR"
            say '日志：journalctl -u %s\n' 'Logs: journalctl -u %s\n' "$SERVICE_NAME"
            ;;
        7) configure_menu ;;
        8)
            if [[ ! -x "$INSTALL_DIR/install.sh" ]]; then
                say '未找到安装脚本：%s/install.sh\n' 'Installer not found: %s/install.sh\n' "$INSTALL_DIR" >&2
            elif SUBLINK_UPDATE=1 bash "$INSTALL_DIR/install.sh"; then
                exec "$MENU_PATH"
            else
                :
            fi
            ;;
        9)
            read -r -p "$(say '确认卸载 SubLinkX？（y/N）：' 'Uninstall SubLinkX? (y/N): ')" confirm
            if [[ "$confirm" =~ ^[Yy]$ ]]; then
                if systemctl is-active --quiet "$SERVICE_NAME" && ! systemctl stop "$SERVICE_NAME"; then
                    say '无法停止服务，已取消卸载。\n' 'Could not stop the service; uninstall cancelled.\n' >&2
                    continue
                fi
                if systemctl is-active --quiet "$SERVICE_NAME"; then
                    say '服务仍在运行，已取消卸载。\n' 'The service is still running; uninstall cancelled.\n' >&2
                    continue
                fi
                systemctl disable "$SERVICE_NAME" || true
                rm -f "$SERVICE_FILE"
                systemctl daemon-reload
                rm -f "$BIN" "$INSTALL_DIR/menu.sh" "$INSTALL_DIR/install.sh" /usr/bin/sublink
                read -r -p "$(say '同时删除数据库、模板、环境配置和日志？（y/N）：' 'Also delete database, templates, environment, and logs? (y/N): ')" delete_data
                if [[ "$delete_data" =~ ^[Yy]$ ]]; then
                    rm -rf "$INSTALL_DIR/db" "$INSTALL_DIR/template" "$INSTALL_DIR/logs" "$INSTALL_DIR/.env"
                fi
                say 'SubLinkX 服务已卸载。\n' 'SubLinkX service removed.\n'
                exit 0
            fi
            ;;
        0) exit 0 ;;
        *) say '无效选项。\n' 'Unknown option.\n' >&2 ;;
    esac

    pause
done
