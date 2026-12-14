
# KoKo

**简体中文** · [English](./README.md)

Koko 是 JumpServer 连接字符协议的终端组件，支持 SSH、TELNET、MySQL、Redis 等协议。

Koko 使用 Golang 和 Vue 来实现，名字来自 Dota 英雄 [Kunkka](https://www.dota2.com.cn/hero/kunkka)。

## 主要功能


- SSH
- SFTP
- web terminal
- web文件管理


## 安装

1.下载项目

```shell
git clone https://github.com/jumpserver/koko.git
```

2.编译应用

安装 Go 1.26 或更高版本、C 编译器、`pkg-config`、Node.js 20 和 Yarn，在项目根目录执行以下命令。

```shell
make local
```

`make local` 和 `make all` 均构建前端并在 `build/` 下生成当前平台的安装包。发布时分别在 Linux 和 macOS 上原生构建 amd64、arm64 两种架构的安装包。

KoKo 通过 CGO 链接 libghostty-vt 1.1.0。若 `pkg-config` 找不到该版本的 `libghostty-vt-static`，构建脚本会下载[预编译库](https://github.com/LeeEirc/libghostty-vt/releases/tag/ghostty-58deb5fb9250-zig-0.17.1)，按 SHA256SUMS 校验后缓存到 `third_party/libghostty-vt/`。离线构建时可将 `PKG_CONFIG_PATH` 指向已安装库的 `lib/pkgconfig` 目录。

## 使用 (以 Linux amd64 服务器为例)

1.拷贝压缩包文件到对应的服务器

```
koko-Unknown-linux-amd64.tar.gz
```

2.解压编译的压缩包
```shell
tar xzvf koko-Unknown-linux-amd64.tar.gz
cd koko-Unknown-linux-amd64
```

3.创建配置文件config.yml，配置参数请参考[config_example.yml](https://github.com/jumpserver/koko/blob/master/config_example.yml)文件
```shell
touch config.yml
```

4.运行koko
```shell
./koko
```


## 开发环境

1. 运行 server 后端

```shell

$ cp config_example.yml config.yml  # 1. 准备配置文件
$ vim config.yml  # 2. 修改配置文件, 编辑其中的地址 和 bootstrap key
CORE_HOST: http://127.0.0.1:8080
BOOTSTRAP_TOKEN: PleaseChangeMe<改成和core一样的>

$ make run # 3. 首次运行时构建前端并启动服务
```

直接执行 Go 命令前，先用 `make koko-ui` 构建前端，再设置 `CGO_ENABLED=1` 和 `PKG_CONFIG_PATH="$(./utils/setup-libghostty-vt.sh)"`。

2. 运行 ui 前端

```shell
$ cd ui 
$ yarn install
$ npm run serve
```

3. 测试
在 luna 访问 linux 资产，复制 iframe 地址，端口修改为 9530 即可，也可以修改 nginx 将 /koko 映射到这里

## 构建docker镜像
依赖 docker buildx 构建多平台镜像，需要安装 docker 19.03+ 版本，并开启 docker buildx 插件。

```shell
make docker
```
构建成功后，生成koko镜像
