
# KoKo

**English** · [简体中文](./README_zh-CN.md)

KoKo is a connector of JumpServer for secure connections using character protocols, supporting SSH, Telnet, Kubernetes, SFTP and database protocols

Koko is implemented using Golang and Vue, and the name comes from a Dota hero [Kunkka](https://www.dota2.com.cn/hero/kunkka)。

## Features


- SSH
- SFTP
- Web Terminal
- Web File Management


## Installation

1. Clone the project

```shell
git clone https://github.com/jumpserver/koko.git
```

2. Build the application

Install Go 1.26+, a C compiler, `pkg-config`, Node.js 20 and Yarn. Run from the repository root.

```shell
make local
```

`make local` and `make all` build the UI and package the current platform in `build/`. Releases use native Linux and macOS runners for amd64 and arm64.

KoKo uses CGO to link libghostty-vt 1.1.0. If `pkg-config` cannot find that version of `libghostty-vt-static`, the build downloads the [prebuilt library](https://github.com/LeeEirc/libghostty-vt/releases/tag/ghostty-58deb5fb9250-zig-0.17.1), checks the archive against `SHA256SUMS` and caches it under `third_party/libghostty-vt/`. For offline builds, set `PKG_CONFIG_PATH` to the installed library's `lib/pkgconfig` directory.

## Usage (for Linux amd64 server)

1. Copy the compressed package file to the corresponding server

```
koko-Unknown-linux-amd64.tar.gz
```

2. Unzip the compiled compressed package
```shell
tar xzvf koko-Unknown-linux-amd64.tar.gz
cd koko-Unknown-linux-amd64
```

3. Create the file `config.yml`, refer to [config_example.yml](https://github.com/jumpserver/koko/blob/master/config_example.yml)
```shell
touch config.yml
```

4. run koko
```shell
./koko
```


## Setup development environment

1. Run the backend server

```shell

$ cp config_example.yml config.yml # 1. Prepare the configuration file
$ vim config.yml  # 2. Modify the configuration file, edit the address and bootstrap key
CORE_HOST: http://127.0.0.1:8080
BOOTSTRAP_TOKEN: PleaseChangeMe <change to the same as core>

$ make run # 3. Build the UI on first use and run the server
```

For direct Go commands, set `CGO_ENABLED=1` and `PKG_CONFIG_PATH="$(./utils/setup-libghostty-vt.sh)"` after building the UI with `make koko-ui`.

2. Run the ui frontend

```shell
$ cd ui 
$ yarn install
$ npm run serve
```

## Docker
To build multi-platform images using Docker Buildx, you need to install Docker version 19.03 or higher and enable the Docker Buildx plugin.

```shell
make docker
```

## Acknowledgments
This project depends on [usql](https://github.com/xo/usql) for database connections. We appreciate their support.
