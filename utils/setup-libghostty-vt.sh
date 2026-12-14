#!/usr/bin/env bash
set -euo pipefail

# Print the pkg-config directory for the requested Go target.
release=ghostty-58deb5fb9250-zig-0.17.1
base=https://github.com/LeeEirc/libghostty-vt/releases/download/${release}
root=$(cd "$(dirname "$0")/.." && pwd)
cache=${LIBGHOSTTY_VT_CACHE_DIR:-${root}/third_party/libghostty-vt}
pkg_config=${PKG_CONFIG:-pkg-config}

die() {
	printf 'libghostty-vt: %s\n' "$*" >&2
	exit 1
}

command -v "$pkg_config" >/dev/null || die "missing $pkg_config"
target="$(go env GOOS)-$(go env GOARCH)"
if [[ $target != "$(go env GOHOSTOS)-$(go env GOHOSTARCH)" ]]; then
	[[ -n ${CC:-} && -n ${PKG_CONFIG_PATH:-}${PKG_CONFIG_LIBDIR:-}${PKG_CONFIG:-} ]] ||
		die "cross-building for $target requires a target CC and pkg-config settings"
fi
if "$pkg_config" --exact-version=1.1.0 libghostty-vt-static; then
	"$pkg_config" --variable=pcfiledir libghostty-vt-static
	exit 0
fi

case "$target" in
	darwin-amd64|darwin-arm64) ;;
	linux-amd64|linux-arm64)
		libc=${LIBGHOSTTY_VT_LIBC:-}
		if [[ -z $libc ]]; then
			if getconf GNU_LIBC_VERSION >/dev/null 2>&1; then
				libc=glibc
			elif (ldd --version 2>&1 || true) | grep -qi musl; then
				libc=musl
			fi
		fi
		[[ $libc == glibc || $libc == musl ]] || die "set LIBGHOSTTY_VT_LIBC to glibc or musl"
		target=$target-$libc
		;;
	*) die "no prebuilt package for $target, provide libghostty-vt-static 1.1.0 via pkg-config" ;;
esac

dest=$cache/$release/$target
if [[ ! -d $dest ]]; then
	mkdir -p "$cache/$release"
	tmp=$(mktemp -d "$cache/$release/download.XXXXXX")
	trap 'rm -rf "$tmp"' EXIT
	asset=libghostty-vt-${release#ghostty-}-$target.tar.gz
	printf 'libghostty-vt: downloading %s\n' "$asset" >&2
	(
		cd "$tmp"
		curl -fsSL --retry 3 -O "$base/SHA256SUMS"
		curl -fsSL --retry 3 -O "$base/$asset"
		awk -v asset="$asset" '$2 == asset' SHA256SUMS > checksum
		if command -v sha256sum >/dev/null; then
			sha256sum -c checksum >&2
		else
			shasum -a 256 -c checksum >&2
		fi
		tar -xzf "$asset"
	)
	mv "$tmp/libghostty-vt" "$dest"
fi

pc=$dest/lib/pkgconfig
[[ -f $dest/include/ghostty/vt.h && -f $dest/lib/libghostty-vt.a &&
	-f $pc/libghostty-vt-static.pc ]] || die "incomplete installation in $dest"
PKG_CONFIG_PATH="$pc" "$pkg_config" --exact-version=1.1.0 libghostty-vt-static ||
	die "expected libghostty-vt 1.1.0 in $pc"
printf '%s\n' "$pc"
