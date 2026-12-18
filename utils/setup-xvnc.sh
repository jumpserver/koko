#!/usr/bin/env bash
set -euo pipefail

tag=v1.16.2-5
if [[ $OSTYPE != darwin* ]]; then
    echo "These Xvnc packages are for macOS only." >&2
    exit 1
fi
version=$(sw_vers -productVersion)
if (( ${version%%.*} < 14 )) || [[ ! -x /opt/X11/bin/twm ]]; then
    echo "Xvnc requires macOS 14 or later and XQuartz in /opt/X11." >&2
    exit 1
fi

# uname reports x86_64 under Rosetta. Prefer the native Apple Silicon build.
if [[ $(/usr/sbin/sysctl -in hw.optional.arm64) == 1 ]]; then
    arch=arm64
    sha256=a295af440cdaf8a58ad4da075c5d8f60e31ed4d709cbe24a522f7f3bdb8dae6f
else
    arch=amd64
    sha256=efcd1f18e763efc203bcb6dc3a2e025b441e21542ca071dd0825c94b8d12d786
fi

asset=xvnc-darwin-$arch.tar.gz
project_dir=$(cd "$(dirname "$0")/.." && pwd)
target=${XVNC_CACHE_DIR:-$project_dir/third_party/xvnc}/$tag/darwin-$arch
if [[ ! -x $target/Xvnc ]]; then
    mkdir -p "$target"
    work=$(mktemp -d "$target/install.XXXXXX")
    trap 'rm -rf "$work"' EXIT
    echo "Downloading $asset ($tag)" >&2
    curl -q -fsSL --connect-timeout 5 --max-time 30 --retry 1 --proto '=https' \
        "https://github.com/LeeEirc/xvnc/releases/download/$tag/$asset" -o "$work/$asset"
    echo "$sha256  $work/$asset" | shasum -a 256 -c - >&2
    tar -xzf "$work/$asset" -C "$work" xvnc/Xvnc
    "$work/xvnc/Xvnc" -version >&2
    mv -f "$work/xvnc/Xvnc" "$target/Xvnc"
fi
(cd "$target" && pwd)
