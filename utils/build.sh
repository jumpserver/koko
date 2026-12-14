#!/usr/bin/env bash
utils_dir=$(cd "$(dirname "$0")" && pwd)
project_dir=$(dirname "$utils_dir")
release_dir=${project_dir}/release
OS=${GOOS:-${INPUT_OS:-$(go env GOOS)}}

function install_git() {
  sed -i 's/dl-cdn.alpinelinux.org/mirrors.aliyun.com/g' /etc/apk/repositories \
  && apk update \
  && apk add git
}

# 安装依赖包
command -v git || install_git
# 下载依赖模块并构建
cd "$project_dir" && go mod download || exit 3
GOOS="$OS" make build BUILDDIR=. VERSION="${VERSION:-unknown}" || exit 4

# 打包
rm -rf "${release_dir:?}/*"
to_dir="${release_dir}/koko"
mkdir -p "${to_dir}"

cp -r "${utils_dir}/init-kubectl.sh" "${to_dir}"

for i in koko kubectl helm static templates locale config_example.yml;do
  cp -r $i "${to_dir}"
done
