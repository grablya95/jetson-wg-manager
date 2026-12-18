#!/bin/sh
# Bootstrap a fresh NVIDIA Jetson (Linux ARM64) with WireGuard kernel module,
# wireguard-tools, resolvconf, dual-stack NTP, and wg-endpoint-manager.
# After running, only /etc/wireguard/wg0.conf needs to be added (or pass --config FILE).
set -eu

WG_COMPAT_URL="${WG_COMPAT_URL:-https://git.zx2c4.com/wireguard-linux-compat}"
WG_TOOLS_URL="${WG_TOOLS_URL:-https://git.zx2c4.com/wireguard-tools}"
WG_SRC_DIR="${WG_SRC_DIR:-/usr/src/wireguard-linux-compat}"
WG_TOOLS_SRC_DIR="${WG_TOOLS_SRC_DIR:-/usr/src/wireguard-tools}"
KERNEL_RELEASE="${KERNEL_RELEASE:-$(uname -r)}"
KERNEL_BUILD_DIR="${KERNEL_BUILD_DIR:-/lib/modules/${KERNEL_RELEASE}/build}"

MANAGER_NAME="wg-endpoint-manager-arm64"
MANAGER_URL='https://raw.githubusercontent.com/grablya95/jetson-wg-manager/6e67bef8b17038bb4e5c61dfb74750f0ebc86ef0/dist/wg-endpoint-manager-arm64'
MANAGER_SHA='b6a185239180e3fbc52e968b0819bd3754665933ee45e9d86de0adecab669874'

CONFIG_SRC=""
TIME_ONLY=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        --time-only)
            TIME_ONLY=1
            shift
            ;;
        --config)
            [ "$#" -ge 2 ] || { echo "Missing file after --config" >&2; exit 2; }
            CONFIG_SRC="$2"
            shift 2
            ;;
        -h|--help)
            echo "Usage: sh setup-jetson.sh [--config /path/to/wg0.conf | --time-only]"
            exit 0
            ;;
        *)
            echo "Unknown argument: $1" >&2
            echo "Usage: sh setup-jetson.sh [--config /path/to/wg0.conf | --time-only]" >&2
            exit 2
            ;;
    esac
done

if [ "$(uname -s)-$(uname -m)" != "Linux-aarch64" ]; then
    echo "This installer requires Linux ARM64 (aarch64)." >&2
    exit 1
fi

if [ -n "$CONFIG_SRC" ] && [ ! -r "$CONFIG_SRC" ]; then
    echo "Cannot read config file: $CONFIG_SRC" >&2
    exit 1
fi

log() {
    printf '\n[setup-jetson] %s\n' "$*"
}

die() {
    printf '\n[setup-jetson] ERROR: %s\n' "$*" >&2
    exit 1
}

run_root() {
    if [ "$(id -u)" = 0 ]; then
        "$@"
    else
        sudo "$@"
    fi
}

root_sh() {
    if [ "$(id -u)" = 0 ]; then
        sh -eu -c "$1"
    else
        sudo sh -eu -c "$1"
    fi
}

configure_time() {
    if ! systemctl cat systemd-timesyncd.service >/dev/null 2>&1; then
        echo "systemd-timesyncd unavailable. Skipping time setup." >&2
        return 1
    fi
    if systemctl is-active --quiet chrony.service chronyd.service ntp.service ntpsec.service openntpd.service; then
        echo "Another time daemon is running. Skipping time setup." >&2
        return 1
    fi
    root_sh '
unit=systemd-timesyncd.service
dir=/etc/systemd/timesyncd.conf.d
file=$dir/60-dual-stack-ntp.conf
old="2606:4700:f1::1 162.159.200.1 2606:4700:f1::123"
servers="$old 162.159.200.123"
mkdir -p -m 0755 "$dir"
tmp=$(mktemp "$dir/.wg-ntp.XXXXXXXX")
trap '\''rm -f "$tmp"'\'' EXIT
trap '\''exit 1'\'' HUP INT TERM
if [ -L "$file" ] || { [ -e "$file" ] && [ ! -f "$file" ]; }; then
    echo "Unexpected file type: $file" >&2
    exit 1
fi
write_config() {
    printf "[Time]\nNTP=\nNTP=%s\n" "$1" > "$tmp"
    chmod 0644 "$tmp"
}
write_config "$servers"
changed=no
if ! cmp -s "$tmp" "$file"; then
    if [ -f "$file" ]; then
        write_config "$old"
        if ! cmp -s "$tmp" "$file"; then
            echo "Custom NTP settings preserved. Review $file" >&2
            exit 1
        fi
        backup="$file.pre-update"
        if [ -L "$backup" ] || { [ -e "$backup" ] && ! cmp -s "$backup" "$file"; }; then
            echo "Review existing backup: $backup" >&2
            exit 1
        fi
        if [ ! -e "$backup" ]; then cp -p "$file" "$backup"; fi
        write_config "$servers"
    fi
    mv -f "$tmp" "$file"
    changed=yes
fi
if ! systemctl is-enabled --quiet "$unit"; then systemctl enable "$unit"; fi
if [ "$changed" = yes ]; then
    systemctl restart "$unit"
else
    systemctl start "$unit"
fi
systemctl is-active --quiet "$unit"
echo "NTP configured in $file (changed=$changed). Check synchronization with timedatectl."
'
}

if [ "$TIME_ONLY" = 1 ]; then
    [ -z "$CONFIG_SRC" ] || die "--time-only cannot be combined with --config"
    configure_time
    exit 0
fi

log "Preparing wg-endpoint-manager binary"
umask 077
TMP_DIR=$(mktemp -d "./.wg-setup.XXXXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT
trap 'exit 1' HUP INT TERM

if command -v wget >/dev/null 2>&1; then
    wget -nv -O "$TMP_DIR/$MANAGER_NAME" "$MANAGER_URL"
elif command -v curl >/dev/null 2>&1; then
    curl -fLsS "$MANAGER_URL" -o "$TMP_DIR/$MANAGER_NAME"
else
    die "wget or curl is required"
fi

(cd "$TMP_DIR" && printf '%s  %s\n' "$MANAGER_SHA" "$MANAGER_NAME" | sha256sum -c -)
chmod 755 "$TMP_DIR/$MANAGER_NAME"

log "Installing system packages (wireguard-tools, resolvconf)"
command -v apt-get >/dev/null 2>&1 || die "apt-get not found; this script expects Ubuntu/Debian."
root_sh '
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends iproute2 ca-certificates resolvconf wget curl
if apt-cache show wireguard-tools >/dev/null 2>&1; then
    apt-get install -y --no-install-recommends wireguard-tools
fi
'

if ! command -v wg >/dev/null 2>&1 || ! command -v wg-quick >/dev/null 2>&1 || ! systemctl cat wg-quick@wg0.service >/dev/null 2>&1; then
    log "Building wireguard-tools from source"
    root_sh "
    export DEBIAN_FRONTEND=noninteractive
    apt-get install -y --no-install-recommends build-essential pkg-config git
    if [ -d '$WG_TOOLS_SRC_DIR/.git' ]; then
        git -C '$WG_TOOLS_SRC_DIR' fetch --depth=1 origin
        git -C '$WG_TOOLS_SRC_DIR' reset --hard FETCH_HEAD
    else
        rm -rf '$WG_TOOLS_SRC_DIR'
        git clone --depth=1 '$WG_TOOLS_URL' '$WG_TOOLS_SRC_DIR'
    fi
    make -C '$WG_TOOLS_SRC_DIR/src' -j\"\$(nproc)\" WITH_WGQUICK=yes WITH_SYSTEMDUNITS=yes
    make -C '$WG_TOOLS_SRC_DIR/src' WITH_WGQUICK=yes WITH_SYSTEMDUNITS=yes PREFIX=/usr SYSCONFDIR=/etc SYSTEMDUNITDIR=/lib/systemd/system install
    systemctl daemon-reload
    "
fi

command -v wg >/dev/null 2>&1 || die "wg binary is missing after installation"
command -v wg-quick >/dev/null 2>&1 || die "wg-quick binary is missing after installation"

log "Checking WireGuard kernel module for $KERNEL_RELEASE"
if ! run_root modprobe wireguard 2>/dev/null && [ ! -d /sys/module/wireguard ]; then
    [ -d "$KERNEL_BUILD_DIR" ] && [ -f "$KERNEL_BUILD_DIR/Makefile" ] || \
        die "Kernel build headers not found in $KERNEL_BUILD_DIR. Install matching Jetson kernel headers first."

    log "Building wireguard-linux-compat kernel module"
    root_sh "
    export DEBIAN_FRONTEND=noninteractive
    apt-get install -y --no-install-recommends build-essential libelf-dev pkg-config git
    if [ -d '$WG_SRC_DIR/.git' ]; then
        git -C '$WG_SRC_DIR' fetch --depth=1 origin
        git -C '$WG_SRC_DIR' reset --hard FETCH_HEAD
    else
        rm -rf '$WG_SRC_DIR'
        git clone --depth=1 '$WG_COMPAT_URL' '$WG_SRC_DIR'
    fi
    make -C '$KERNEL_BUILD_DIR' -j\"\$(nproc)\" M='$WG_SRC_DIR/src' modules
    make -C '$KERNEL_BUILD_DIR' M='$WG_SRC_DIR/src' modules_install
    depmod -a '$KERNEL_RELEASE'
    modprobe wireguard
    "
fi

if ! lsmod | grep -q '^wireguard' && [ ! -d /sys/module/wireguard ]; then
    die "wireguard kernel module failed to load"
fi

log "Configuring module autoload, NetworkManager wait-online, and dual-stack NTP"
root_sh '
if [ -d /etc/modules-load.d ] && [ ! -f /etc/modules-load.d/wireguard.conf ]; then
    printf "wireguard\n" > /etc/modules-load.d/wireguard.conf
fi
if systemctl cat NetworkManager-wait-online.service >/dev/null 2>&1; then
    systemctl enable NetworkManager-wait-online.service >/dev/null 2>&1 || true
fi
install -d -m 700 /etc/wireguard
'
if ! configure_time; then
    echo "Time setup incomplete. Check your NTP service before relying on unattended boot." >&2
fi

if [ -n "$CONFIG_SRC" ]; then
    log "Installing WireGuard config to /etc/wireguard/wg0.conf"
    run_root install -m 600 "$CONFIG_SRC" /etc/wireguard/wg0.conf
fi

log "Installing wg-endpoint-manager"
run_root "$TMP_DIR/$MANAGER_NAME" -install

log "Done"
if run_root test -f /etc/wireguard/wg0.conf; then
    echo "WireGuard and wg-endpoint-manager are installed and started."
    echo "Check: sudo wg show wg0 && systemctl status wg-endpoint-manager --no-pager"
else
    echo "WireGuard and wg-endpoint-manager are installed and enabled."
    echo "Now add /etc/wireguard/wg0.conf and start the tunnel:"
    echo "  sudo install -m 600 /path/to/wg0.conf /etc/wireguard/wg0.conf"
    echo "  sudo systemctl start wg-endpoint-manager"
fi
