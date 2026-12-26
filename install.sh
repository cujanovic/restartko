#!/bin/bash

# RestartKO Installation Script
# This script installs RestartKO as a systemd service

set -e

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# Configuration
SERVICE_NAME="restartko"
SERVICE_USER="restartko"
INSTALL_DIR="/opt/restartko"
STATE_DIR="/var/log/restartko"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"

# Check if this is an update or fresh install
UPDATE_MODE=false
if [ -d "$INSTALL_DIR" ] && [ -f "$SERVICE_FILE" ]; then
    UPDATE_MODE=true
    echo -e "${YELLOW}🔄 Existing installation detected - Running in UPDATE mode${NC}"
else
    echo -e "${GREEN}🚀 Installing RestartKO Service${NC}"
fi
echo "================================================"

# Check if running as root
if [[ $EUID -ne 0 ]]; then
   echo -e "${RED}❌ This script must be run as root${NC}"
   echo "Please run: sudo $0"
   exit 1
fi

cd "$(dirname "$0")"

# Keep the installer in sync with dependency toolchain requirements.
REQUIRED_VERSION=$(awk '$1 == "go" {print $2; exit}' go.mod)
# Check if Go is installed
if ! command -v go &> /dev/null; then
    echo -e "${YELLOW}⚠️  Go is not installed. Please install Go $REQUIRED_VERSION or later.${NC}"
    echo "   Visit: https://golang.org/doc/install"
    exit 1
fi

GO_VERSION=$(go version | awk '{print $3}' | sed 's/go//')
echo -e "${GREEN}✓ Go version: $GO_VERSION${NC}"

if [ "$(printf '%s\n' "$REQUIRED_VERSION" "$GO_VERSION" | sort -V | head -n1)" != "$REQUIRED_VERSION" ]; then
    echo -e "${RED}❌ Go version $REQUIRED_VERSION or later is required. Current version: $GO_VERSION${NC}"
    exit 1
fi

# Never replace a live configuration with a sample during a failed or partial update.
if [ "$UPDATE_MODE" = true ] && [ ! -f "$INSTALL_DIR/config.json" ]; then
    echo "Missing installed config.json. Restore the configuration before updating." >&2
    exit 1
fi

if ! id "$SERVICE_USER" &>/dev/null; then
    useradd -r -U -s /bin/false -d "$INSTALL_DIR" -c "RestartKO Network Monitor" "$SERVICE_USER"
fi
mkdir -p "$INSTALL_DIR" "$STATE_DIR"
chown "$SERVICE_USER:$SERVICE_USER" "$INSTALL_DIR" "$STATE_DIR"
if [ -f "$STATE_DIR/state.json" ]; then
    chown "$SERVICE_USER:$SERVICE_USER" "$STATE_DIR/state.json"
    chmod u+rw "$STATE_DIR/state.json"
fi

if [ ! -f "$INSTALL_DIR/config.json" ]; then
    CONFIG="config.json"
    if [ -f config.serbia.json ]; then
        CONFIG="config.serbia.json"
    fi
    install -m 600 "$CONFIG" "$INSTALL_DIR/config.json"
fi
if [ "$UPDATE_MODE" = false ] && [ ! -f "$INSTALL_DIR/config.json.original" ]; then
    install -m 600 "$INSTALL_DIR/config.json" "$INSTALL_DIR/config.json.original"
fi
chown "$SERVICE_USER:$SERVICE_USER" "$INSTALL_DIR/config.json"
chmod 600 "$INSTALL_DIR/config.json"

# Build in isolation so stale .go files cannot leak into the new binary.
# Keep the previous service running through dependency, build, and config checks.
STAGE=$(mktemp -d "$INSTALL_DIR.install.XXXXXXXX")
ROLLBACK=false
WAS_ACTIVE=false
cleanup() {
    local status=$?
    if [ "$ROLLBACK" = true ]; then
        echo "Update failed. Restoring the previous service." >&2
        if ! restore_service; then
            echo "Rollback incomplete. Previous files retained in $STAGE." >&2
            exit 1
        fi
    fi
    rm -rf -- "$STAGE"
    exit "$status"
}
restore_service() {
    if [ "$WAS_ACTIVE" = true ]; then
        systemctl stop "$SERVICE_NAME" || return 1
    fi
    for file in restartko wait-for-network.sh; do
        if [ -f "$STAGE/previous/$file" ]; then
            mv -f "$STAGE/previous/$file" "$INSTALL_DIR/$file" || return 1
        fi
    done
    cp -a "$STAGE/previous/service" "$SERVICE_FILE" || return 1
    systemctl daemon-reload || return 1
    if [ "$WAS_ACTIVE" = true ]; then
        systemctl start "$SERVICE_NAME" || return 1
    fi
}
trap cleanup EXIT
chmod 711 "$STAGE"
mkdir "$STAGE/build"
cp ./*.go go.mod go.sum "$STAGE/build/"
chown -R "$SERVICE_USER:$SERVICE_USER" "$STAGE/build"

echo "Building restartko binary..."
(
    cd "$STAGE/build"
    su -s /bin/bash -c "go mod download && go build -ldflags='-s -w' -trimpath -o restartko" "$SERVICE_USER"
)

cd "$INSTALL_DIR"
USE_RAW=$(su -s /bin/bash -c "'$STAGE/build/restartko' -check-config" "$SERVICE_USER")
NO_NEW_PRIVILEGES=true
case "$USE_RAW" in
    true)
        if ! setcap cap_net_raw+ep "$STAGE/build/restartko"; then
            echo "Failed to grant CAP_NET_RAW. Install setcap or disable use_raw_sockets." >&2
            exit 1
        fi
        NO_NEW_PRIVILEGES=false
        ;;
    false) ;;
    *) echo "Unexpected configuration check output" >&2; exit 1 ;;
esac

# Create network wait script
echo -e "${GREEN}📡 Creating network wait script...${NC}"
cat > "$STAGE/wait-for-network.sh" << 'WAITSCRIPT'
#!/bin/bash
# Wait for network to be ready
MAX_WAIT=60
WAIT_INTERVAL=2
elapsed=0

echo "Waiting for network to be ready..."

# Wait for default route to be available
while [ $elapsed -lt $MAX_WAIT ]; do
    if ip route | grep -q default; then
        echo "✅ Network is ready (default route found)"
        exit 0
    fi
    echo "⏳ Waiting for network... ($elapsed/$MAX_WAIT seconds)"
    sleep $WAIT_INTERVAL
    elapsed=$((elapsed + WAIT_INTERVAL))
done

echo "⚠️  Timeout waiting for network, proceeding anyway (service will auto-restart if needed)"
exit 0
WAITSCRIPT

chmod 755 "$STAGE/wait-for-network.sh"

# Create systemd service file
echo -e "${GREEN}⚙️  Creating systemd service...${NC}"
cat > "$STAGE/service" << EOF
[Unit]
Description=RestartKO Network Monitor
Documentation=https://github.com/cujanovic/restartko
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
WorkingDirectory=$INSTALL_DIR

# Wait for network to be ready before starting
ExecStartPre=$INSTALL_DIR/wait-for-network.sh
ExecStart=$INSTALL_DIR/restartko

# Auto-restart if service crashes or network wasn't ready
Restart=always
RestartSec=15

StandardOutput=journal
StandardError=journal
SyslogIdentifier=restartko

# Security settings
NoNewPrivileges=$NO_NEW_PRIVILEGES
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$STATE_DIR

# Resource limits
LimitNOFILE=65536
MemoryMax=256M

[Install]
WantedBy=multi-user.target
EOF

# Restore the prior binary and unit if the new version fails to start.
if [ "$UPDATE_MODE" = true ]; then
    mkdir -m 700 "$STAGE/previous"
    cp -a "$SERVICE_FILE" "$STAGE/previous/service"
    for file in restartko wait-for-network.sh; do
        if [ -f "$file" ]; then
            cp -a "$file" "$STAGE/previous/$file"
        fi
    done
    if systemctl is-active --quiet "$SERVICE_NAME"; then
        WAS_ACTIVE=true
        systemctl stop "$SERVICE_NAME"
    elif [ "$?" -ne 3 ]; then
        echo "Cannot determine the previous service status. Update aborted." >&2
        exit 1
    fi
    ROLLBACK=true
fi

mv -f "$STAGE/build/restartko" "$INSTALL_DIR/restartko"
mv -f "$STAGE/wait-for-network.sh" "$INSTALL_DIR/wait-for-network.sh"
install -m 644 "$STAGE/service" "$SERVICE_FILE"
systemctl daemon-reload

if [ "$UPDATE_MODE" = true ]; then
    if [ "$WAS_ACTIVE" = true ]; then
        systemctl start "$SERVICE_NAME"
        sleep 3
        systemctl is-active --quiet "$SERVICE_NAME"
        echo "Service restarted successfully."
    else
        echo "The service was stopped before the update and remains stopped."
    fi
    ROLLBACK=false
    echo "Update completed. Existing configuration and history preserved."
else
    systemctl enable "$SERVICE_NAME"
    echo -e "${GREEN}🎉 Installation completed successfully!${NC}"
    echo "================================================"
    echo -e "${GREEN}Service Details:${NC}"
    echo "  • Service Name: $SERVICE_NAME"
    echo "  • Install Directory: $INSTALL_DIR"
    echo "  • Service User: $SERVICE_USER"
    echo "  • Config File: $INSTALL_DIR/config.json"
    echo "  • State File: $STATE_DIR/state.json"
    echo ""
    echo -e "${YELLOW}⚠️  Next Steps:${NC}"
    echo "  1. Update router password in: $INSTALL_DIR/config.json"
    echo "  2. Start the service with: sudo systemctl start $SERVICE_NAME"
fi

echo ""
echo -e "${GREEN}Management Commands:${NC}"
echo "  • Start service:    sudo systemctl start $SERVICE_NAME"
echo "  • Stop service:     sudo systemctl stop $SERVICE_NAME"
echo "  • Restart service:  sudo systemctl restart $SERVICE_NAME"
echo "  • Check status:     sudo systemctl status $SERVICE_NAME"
echo "  • View logs:        sudo journalctl -u $SERVICE_NAME -f"
echo ""
echo -e "${GREEN}📝 Configuration:${NC}"
echo "  • Edit config:      sudo nano $INSTALL_DIR/config.json"
if [ -f "$INSTALL_DIR/config.json.original" ]; then
    echo "  • Original backup:  $INSTALL_DIR/config.json.original"
fi
echo ""
if [ "$UPDATE_MODE" = true ]; then
    echo -e "${GREEN}🔄 To update again in the future:${NC}"
else
    echo -e "${GREEN}🔄 To update in the future:${NC}"
fi
echo "  • Pull latest code from git"
echo "  • Run: sudo ./install.sh"
echo ""
echo -e "${GREEN}🚀 Service is ready!${NC}"
