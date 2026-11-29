#!/usr/bin/env bash
set -Eeuo pipefail

INSTALL_DIR="/usr/local/bin/sublink"
SERVICE_NAME="sublink"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
BIN="$INSTALL_DIR/sublink"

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
    say '7. 更新或重新安装\n' '7. Update or reinstall\n'
    say '8. 重置管理员账号\n' '8. Reset administrator account\n'
    say '9. 修改端口\n' '9. Change port\n'
    say '10. 卸载\n' '10. Uninstall\n'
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
        7)
            if [[ ! -x "$INSTALL_DIR/install.sh" ]]; then
                say '未找到安装脚本：%s/install.sh\n' 'Installer not found: %s/install.sh\n' "$INSTALL_DIR" >&2
            else
                bash "$INSTALL_DIR/install.sh"
            fi
            ;;
        8)
            read -r -p "$(say '新用户名：' 'New username: ')" username
            read -r -s -p "$(say '新密码：' 'New password: ')" password
            printf '\n'
            if [[ -z "$username" || -z "$password" ]]; then
                say '用户名和密码不能为空。\n' 'Username and password cannot be empty.\n' >&2
            else
                password_bytes="$(LC_ALL=C printf '%s' "$password" | wc -c)"
                if ((password_bytes < 8 || password_bytes > 72)); then
                    say '密码长度必须为 8 到 72 字节。\n' 'Password must be between 8 and 72 bytes.\n' >&2
                elif printf '%s' "$password" | (cd -- "$INSTALL_DIR" && "$BIN" setting -username "$username" -password-stdin); then
                    systemctl restart "$SERVICE_NAME"
                fi
            fi
            unset password
            ;;
        9)
            read -r -p "$(say '新端口（1-65535）：' 'New port (1-65535): ')" port
            if [[ ! "$port" =~ ^[0-9]+$ ]] || ((port < 1 || port > 65535)); then
                say '端口无效，请输入 1 到 65535。\n' 'Invalid port. Enter a value from 1 to 65535.\n' >&2
            elif [[ ! -f "$SERVICE_FILE" ]]; then
                say '未找到服务文件：%s\n' 'Service file not found: %s\n' "$SERVICE_FILE" >&2
            else
                service_backup="$(mktemp)"
                cp -p "$SERVICE_FILE" "$service_backup"
                systemctl stop "$SERVICE_NAME"
                if sed -i -E "s|^ExecStart=.*$|ExecStart=$BIN run -port $port|" "$SERVICE_FILE"; then
                    systemctl daemon-reload
                    if ! systemctl start "$SERVICE_NAME"; then
                        cp -p "$service_backup" "$SERVICE_FILE"
                        systemctl daemon-reload
                        systemctl start "$SERVICE_NAME" || true
                        say '端口修改失败，已恢复之前的服务设置。\n' 'Port update failed; previous service settings restored.\n' >&2
                    else
                        say '服务端口已设置为 %s。\n' 'Service port set to %s.\n' "$port"
                    fi
                else
                    cp -p "$service_backup" "$SERVICE_FILE"
                    systemctl daemon-reload
                    systemctl start "$SERVICE_NAME" || true
                    say '无法更新服务文件。\n' 'Could not update the service file.\n' >&2
                fi
                rm -f "$service_backup"
            fi
            ;;
        10)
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
