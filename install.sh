#!/bin/sh
# Download the pinned build as the current user. Only the verified executable
# requests root privileges. --download-only works on a separate build host.
set -eu
case "$#:${1:-}" in
    0:) ;;
    1:--download-only) ;;
    *) echo "Usage: sh install.sh [--download-only]" >&2; exit 2 ;;
esac
if [ "$#" = 0 ] && [ "$(uname -s)-$(uname -m)" != Linux-aarch64 ]; then
    echo "This build requires Linux ARM64 (aarch64)." >&2
    exit 1
fi
name=wg-endpoint-manager-arm64
url='https://raw.githubusercontent.com/grablya95/wg-endpoint-manager/5813713439c52e6227700c8fcb1550b54ba85af4/dist/wg-endpoint-manager-arm64'
sha='55126f0ca886dd401b61cd262748a9066142a0b89e58614684d0d6dde13bd75d'
umask 077
dir=$(mktemp -d "./.wg-install.XXXXXXXX")
trap 'rm -f "$dir/$name"; rmdir "$dir"' EXIT
trap 'exit 1' HUP INT TERM
if command -v wget >/dev/null 2>&1; then
    wget -nv -O "$dir/$name" "$url"
elif command -v curl >/dev/null 2>&1; then
    curl -fLsS "$url" -o "$dir/$name"
else
    echo "wget or curl is required" >&2
    exit 1
fi
(cd "$dir" && printf '%s  %s\n' "$sha" "$name" | sha256sum -c -)
chmod 755 "$dir/$name"
if [ "$#" = 1 ]; then
    if [ -e "$name" ] || [ -L "$name" ]; then
        echo "File already exists: $name" >&2
        exit 1
    fi
    mv "$dir/$name" "./$name"
elif [ "$(id -u)" = 0 ]; then
    "$dir/$name" -install
else
    sudo "$dir/$name" -install
fi
