#!/bin/sh
# Bootstrap a fresh NVIDIA Jetson (Linux ARM64) with WireGuard kernel module,
# wireguard-tools, resolvconf, dual-stack NTP, and wg-endpoint-manager.
# After running, only /etc/wireguard/wg0.conf needs to be added (or pass --config FILE).
set -eu

KERNEL_RELEASE=$(uname -r)
KERNEL_BUILD_DIR="/lib/modules/$KERNEL_RELEASE/build"

MANAGER_NAME="wg-endpoint-manager-arm64"
MANAGER_URL='https://raw.githubusercontent.com/grablya95/jetson-wg-manager/05ebfdfefdb3bb93c72bde2ec52e5630c4ede9eb/dist/wg-endpoint-manager-arm64'
MANAGER_SHA='9e51f0ef9eec88d283c63575f7a5eaca553df485b39442831598f11648f6c04d'

CONFIG_SRC=""
TIME_ONLY=0
REPLACE_CONFIG=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        --time-only)
            TIME_ONLY=1
            shift
            ;;
        --replace-config)
            REPLACE_CONFIG=1
            shift
            ;;
        --config)
            [ "$#" -ge 2 ] || { echo "Missing file after --config" >&2; exit 2; }
            CONFIG_SRC="$2"
            shift 2
            ;;
        -h|--help)
            echo "Usage: sh setup-jetson.sh [--config /path/to/wg0.conf [--replace-config] | --time-only]"
            exit 0
            ;;
        *)
            echo "Unknown argument: $1" >&2
            echo "Usage: sh setup-jetson.sh [--config /path/to/wg0.conf [--replace-config] | --time-only]" >&2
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

if [ "$REPLACE_CONFIG" = 1 ] && [ -z "$CONFIG_SRC" ]; then
    die "--replace-config requires --config FILE"
fi

if [ "$TIME_ONLY" = 1 ]; then
    [ -z "$CONFIG_SRC" ] || die "--time-only cannot be combined with --config"
    configure_time
    exit 0
fi

# Protect installed keys before any package or service changes.
if [ -n "$CONFIG_SRC" ]; then
    if run_root test -L /etc/wireguard/wg0.conf; then die "Refusing symlink wg0.conf"; fi
    if run_root test -e /etc/wireguard/wg0.conf; then
        run_root test -f /etc/wireguard/wg0.conf || die "Expected regular wg0.conf"
        if run_root cmp -s -- "$CONFIG_SRC" /etc/wireguard/wg0.conf; then
            CONFIG_SRC=""
        else
            [ "$REPLACE_CONFIG" = 1 ] || die "Existing wg0.conf differs. Use --replace-config only for an intentional replacement."
            [ ! -e /sys/class/net/wg0 ] || die "Refusing to replace configuration of a live wg0"
        fi
    fi
fi

# Always use new, root-owned build directories. Never reset an existing checkout.
build_wireguard() {
    run_root sh -eu -c '
        export DEBIAN_FRONTEND=noninteractive
        apt-get install -y --no-install-recommends build-essential libelf-dev pkg-config git
        dir=$(mktemp -d /var/tmp/wg-build.XXXXXXXX)
        trap '\''rm -rf -- "$dir"'\'' EXIT
        trap '\''exit 1'\'' HUP INT TERM
        case "$1" in
          tools)
            repo=wireguard-tools
            tag=v1.0.20260223
            commit=49ce333da02056ae7b22ee2aeb6afe8aaed79b19 ;;
          compat)
            repo=wireguard-linux-compat
            tag=v1.0.20220627
            commit=18fbcd68a35a892527345dc5679d0b2d860ee004 ;;
          *) exit 2 ;;
        esac
        git clone --depth=1 --branch "$tag" --no-checkout "https://github.com/WireGuard/$repo.git" "$dir/source"
        cd "$dir/source"
        [ "$(git rev-parse HEAD)" = "$commit" ] || { echo "Unexpected source revision for $repo" >&2; exit 1; }
        git checkout --detach "$commit"
        if [ "$1" = tools ]; then
            make -C src -j"$(nproc)" WITH_WGQUICK=yes WITH_SYSTEMDUNITS=yes PREFIX=/usr
            make -C src WITH_WGQUICK=yes WITH_SYSTEMDUNITS=yes PREFIX=/usr SYSCONFDIR=/etc SYSTEMDUNITDIR=/lib/systemd/system install
            systemctl daemon-reload
        else
            make -C "$2" -j"$(nproc)" M="$dir/source/src" modules
            make -C "$2" M="$dir/source/src" modules_install
            depmod -a "$3"
            modprobe wireguard
        fi
    ' sh "$1" "$KERNEL_BUILD_DIR" "$KERNEL_RELEASE"
}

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

# Reuse the distribution's installed packages and avoid unrelated upgrades.
command -v apt-get >/dev/null 2>&1 || die "Ubuntu/Debian is required."
root_sh '
export DEBIAN_FRONTEND=noninteractive
set --
command -v ip >/dev/null 2>&1 || set -- "$@" iproute2
command -v resolvconf >/dev/null 2>&1 || set -- "$@" resolvconf
if [ "$#" -gt 0 ] || ! command -v wg >/dev/null 2>&1 || ! command -v wg-quick >/dev/null 2>&1; then
    apt-get update
    if ! command -v wg >/dev/null 2>&1 && apt-cache show wireguard-tools >/dev/null 2>&1; then
        set -- "$@" wireguard-tools
    fi
    if [ "$#" -gt 0 ]; then apt-get install -y --no-install-recommends "$@"; fi
fi
'

if ! command -v wg >/dev/null 2>&1 || ! command -v wg-quick >/dev/null 2>&1 || ! systemctl cat wg-quick@wg0.service >/dev/null 2>&1; then
    log "Building pinned wireguard-tools from source"
    build_wireguard tools
fi

command -v wg >/dev/null 2>&1 || die "wg binary is missing after installation"
command -v wg-quick >/dev/null 2>&1 || die "wg-quick binary is missing after installation"

log "Checking WireGuard kernel module for $KERNEL_RELEASE"
if ! run_root modprobe wireguard 2>/dev/null && [ ! -d /sys/module/wireguard ]; then
    [ -d "$KERNEL_BUILD_DIR" ] && [ -f "$KERNEL_BUILD_DIR/Makefile" ] || \
        die "Kernel build headers not found in $KERNEL_BUILD_DIR. Install matching Jetson kernel headers first."

    log "Building pinned wireguard-linux-compat kernel module"
    build_wireguard compat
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
    run_root sh -eu -c '
        file=/etc/wireguard/wg0.conf
        [ ! -L "$file" ] || exit 1
        tmp=$(mktemp /etc/wireguard/.wg0.XXXXXXXX)
        trap '\''rm -f "$tmp"'\'' EXIT
        install -m 600 -- "$1" "$tmp"
        if [ -e "$file" ]; then
            [ "$2" = 1 ] && [ -f "$file" ] && [ ! -e /sys/class/net/wg0 ] || exit 1
            backup=$(mktemp /etc/wireguard/wg0.conf.backup.XXXXXXXX)
            install -m 600 "$file" "$backup"
            echo "Backup saved to $backup"
            mv -f "$tmp" "$file"
        else
            ln "$tmp" "$file"
        fi
    ' sh "$CONFIG_SRC" "$REPLACE_CONFIG"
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
