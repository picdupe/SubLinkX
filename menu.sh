#!/usr/bin/env bash
set -Eeuo pipefail

INSTALL_DIR="/usr/local/bin/sublink"
SERVICE_NAME="sublink"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
BIN="$INSTALL_DIR/sublink"

if [[ "$(id -u)" -ne 0 ]]; then
    printf 'Run this command as root.\n' >&2
    exit 1
fi

if [[ ! -x "$BIN" ]]; then
    printf 'SubLinkX binary not found: %s\n' "$BIN" >&2
    exit 1
fi

pause() {
    read -r -p 'Press Enter to continue...' _ || true
}

while true; do
    printf '\nSubLinkX service manager\n'
    printf 'Version: %s\n' "$("$BIN" --version 2>/dev/null || printf 'unknown')"
    printf 'Status: %s\n' "$(systemctl is-active "$SERVICE_NAME" 2>/dev/null || printf 'not installed')"
    printf '\n'
    printf '1. Start service\n'
    printf '2. Stop service\n'
    printf '3. Restart service\n'
    printf '4. Service status\n'
    printf '5. View service logs\n'
    printf '6. Show data locations\n'
    printf '7. Update or reinstall\n'
    printf '8. Reset administrator account\n'
    printf '9. Change port\n'
    printf '10. Uninstall\n'
    printf '0. Exit\n'
    read -r -p 'Choose an option: ' option || exit 0

    case "$option" in
        1) systemctl start "$SERVICE_NAME" ;;
        2) systemctl stop "$SERVICE_NAME" ;;
        3) systemctl restart "$SERVICE_NAME" ;;
        4) systemctl status --no-pager "$SERVICE_NAME" ;;
        5) journalctl -u "$SERVICE_NAME" -f ;;
        6)
            printf 'Database and config: %s/db\n' "$INSTALL_DIR"
            printf 'Templates: %s/template\n' "$INSTALL_DIR"
            printf 'Environment: %s/.env\n' "$INSTALL_DIR"
            printf 'Logs: journalctl -u %s\n' "$SERVICE_NAME"
            ;;
        7)
            if [[ ! -x "$INSTALL_DIR/install.sh" ]]; then
                printf 'Installer not found: %s/install.sh\n' "$INSTALL_DIR" >&2
            else
                bash "$INSTALL_DIR/install.sh"
            fi
            ;;
        8)
            read -r -p 'New username: ' username
            read -r -s -p 'New password: ' password
            printf '\n'
            if [[ -z "$username" || -z "$password" ]]; then
                printf 'Username and password cannot be empty.\n' >&2
            else
                "$BIN" setting -username "$username" -password "$password"
                systemctl restart "$SERVICE_NAME"
            fi
            unset password
            ;;
        9)
            read -r -p 'New port (1-65535): ' port
            if [[ ! "$port" =~ ^[0-9]+$ ]] || ((port < 1 || port > 65535)); then
                printf 'Invalid port. Enter a value from 1 to 65535.\n' >&2
            elif [[ ! -f "$SERVICE_FILE" ]]; then
                printf 'Service file not found: %s\n' "$SERVICE_FILE" >&2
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
                        printf 'Port update failed; previous service settings restored.\n' >&2
                    else
                        printf 'Service port set to %s.\n' "$port"
                    fi
                else
                    cp -p "$service_backup" "$SERVICE_FILE"
                    systemctl daemon-reload
                    systemctl start "$SERVICE_NAME" || true
                    printf 'Could not update the service file.\n' >&2
                fi
                rm -f "$service_backup"
            fi
            ;;
        10)
            read -r -p 'Uninstall SubLinkX? (y/N): ' confirm
            if [[ "$confirm" =~ ^[Yy]$ ]]; then
                systemctl disable --now "$SERVICE_NAME" || true
                rm -f "$SERVICE_FILE"
                systemctl daemon-reload
                rm -f "$BIN" "$INSTALL_DIR/menu.sh" "$INSTALL_DIR/install.sh" /usr/bin/sublink
                read -r -p 'Also delete database, templates, environment, and logs? (y/N): ' delete_data
                if [[ "$delete_data" =~ ^[Yy]$ ]]; then
                    rm -rf "$INSTALL_DIR/db" "$INSTALL_DIR/template" "$INSTALL_DIR/logs" "$INSTALL_DIR/.env"
                fi
                printf 'SubLinkX service removed.\n'
                exit 0
            fi
            ;;
        0) exit 0 ;;
        *) printf 'Unknown option.\n' >&2 ;;
    esac

    pause
done
