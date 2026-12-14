#!/usr/bin/env bash
set -euo pipefail

tag=v1.16.2-1
asset=xvnc-darwin-arm64.tar.gz
sha256=3f94572ba5307c362fdc7155c7dc09c7bcd8daab0254550c308c5e0f6140beaf
project_dir=$(cd "$(dirname "$0")/.." && pwd)
target=${XVNC_CACHE_DIR:-$project_dir/third_party/xvnc}/$tag/darwin-arm64

if [[ $OSTYPE != darwin* || $(uname -m) != arm64 || ! -x /opt/X11/bin/twm ]]; then
    echo "Xvnc requires Apple Silicon and XQuartz in /opt/X11" >&2
    exit 1
fi

if [[ ! -x $target/Xvnc ]]; then
    mkdir -p "$target"
    work=$(mktemp -d "$target/install.XXXXXX")
    trap 'rm -rf "$work"' EXIT
    echo "Downloading Xvnc $tag for Apple Silicon" >&2
    curl -q -fsSL --connect-timeout 5 --max-time 30 --retry 1 --proto '=https' \
        "https://github.com/LeeEirc/xvnc/releases/download/$tag/$asset" -o "$work/$asset"
    echo "$sha256  $work/$asset" | shasum -a 256 -c - >&2
    tar -xzf "$work/$asset" -C "$work" xvnc/Xvnc
    "$work/xvnc/Xvnc" -version >&2
    mv -f "$work/xvnc/Xvnc" "$target/Xvnc"
fi
printf '%s\n' "$target"
