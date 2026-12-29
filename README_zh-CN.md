
# KoKo

**简体中文** · [English](./README.md)

Koko 是 JumpServer 连接字符协议的终端组件，支持 SSH、TELNET、WinRM、MySQL、Redis 等协议。

Koko 使用 Golang 来实现，名字来自 Dota 英雄 [Kunkka](https://www.dota2.com.cn/hero/kunkka)。

## 主要功能


- SSH
- SFTP
- web terminal
- web文件管理
- [Agent MCP 接入、常用客户端配置与排障](./docs/agent-mcp.md#用户接入与操作流程)

## 通过 TCP 代理接入 SSH 和 SFTP

环境变量 `TRUSTED_PROXY_CIDRS` 未设置或留空时，SSH、SFTP 和 Web 代理均不检测 PROXY 协议。如果负载均衡器会发送 PROXY 头，请在升级前设置该变量，否则可能导致连接失败，或使 KoKo 将代理 IP 记录为客户端 IP。

填写直接连接 KoKo 的代理所在的 IPv4 或 IPv6 网段，多个网段用逗号分隔。只信任单个地址时使用 `/32` 或 `/128`。SSH 和 SFTP 接受这些来源发送的 PROXY v1 和 v2 头，拒绝其他来源携带 PROXY 头的连接。未携带该头的客户端仍可正常直连。Web 代理共用这份配置，只接受 PROXY v1 TCP 头。

## Chen 数据库工作台

Koko 在自己的 HTTP 端口通过 `/koko/chen/api/v1/` 提供 Luna 数据库工作台。代理需要关闭 SSE 响应缓冲，覆盖客户端传入的 `X-Forwarded-For`，并将同一会话的后续请求转发到创建它的实例。数据库会话、审批与审计使用 Koko 的 Core 身份。每个 Koko 实例单独持久化 `CHEN_STATE_DIR`，默认目录为 `data/chen`。替换原 Chen 部署时，先让原服务完成已有会话和待传审计，再停止服务。

### 本地数据库工作台

在 Luna 运行 `pnpm generate:chen`。将[数据库配置模板](pkg/chen/standalone/standalone_backends_example.yaml)复制为 `backends.yml`，设置权限 `chmod 600 backends.yml`，填入测试库连接信息，然后运行以下命令。

```sh
koko --selector local-pg --selector local-mysql --backends ./backends.yml --web-dir /path/to/luna/.output/public
```

每个 `--selector` 开放配置中的一个数据库。分别在两个标签页打开 `http://127.0.0.1:8082/luna/chen/?selector=local-pg` 和 `http://127.0.0.1:8082/luna/chen/?selector=local-mysql`，即可建立独立会话。省略 `--backends` 时默认读取当前目录的 `standalone_backends.yml`。省略 `--web-dir` 可直接测试 `/koko/chen/api/v1/`。

本地模式默认只监听本机，使用 Koko 的数据库驱动和 SQL 会话引擎，审计写入 `data/chen-single/audit`。能访问监听端口的客户端可以使用本次开放的数据库账号，无需 Core 登录或审批。正常启动 `koko` 则使用 Core 托管模式。

## 直连个人凭据

直连用户名支持 `平台用户#个人凭据ID#资产IP或ID`、`平台用户#协议#个人凭据ID#资产IP或ID`，也支持使用 `@` 分隔。资产必须唯一匹配。Koko 使用本次 SSH 登录的本人 Bearer 查询凭据元数据并创建连接令牌，沿用 Core 的资产账号授权和 ACL。Bearer 过期时需要重新建立 SSH 连接。原有资产账号用户名优先匹配；个人凭据 ID 仅用于直连，不加入交互式资产菜单。

## 通过 WinRM 连接 Windows PowerShell

Windows 资产中已授权且公开的 `winrm` 协议可通过 Koko Web CLI 连接，支持 Luna 网页和桌面客户端。需要同步更新 JumpServer Core、Koko 和 Luna，并执行 `assets.0031_winrm_terminal_access` 迁移，使已有平台的 WinRM 协议可供用户连接。

Koko 使用 PSRP over WinRM 打开持久 PowerShell 会话，通过账号密码进行 NTLM 认证。配置资产的 WinRM 监听端口（HTTP 通常为 5985，HTTPS 通常为 5986）及平台的 `use_ssl` 设置。两种传输均要求 NTLM 消息加密。HTTPS 默认校验目标证书；可配置可信 CA，或在需要时明确启用平台的 `allow_invalid_cert`。Windows 账号需要具有 PowerShell 远程管理端点的访问权限。

终端支持完整的单行 PowerShell 命令或脚本、行编辑、历史记录、Ctrl-C 取消及 Ctrl-D 断开。变量与当前目录和 AI 命令执行器共享。AI 的 Auto 和 PTY 模式会在当前终端显示命令、流式输出并进入会话录像；Background 模式仅向 AI 返回输出。所有模式都通过 PSRP 执行并保留命令审计。不支持交互式宿主输入提示及全屏控制台程序。终端每条命令限制 4095 个字符，AI 命令限制 64 KiB、最长十分钟。PSRP 返回管道状态，因此 AI 结果不会虚构操作系统退出码。

提交的命令和有界输出接入现有命令审计、命令 ACL 审批及告警通知。AI 命令命中“通知并告警”ACL 时会停止执行，需要用户在手动终端执行并确认；AI 任务批准不能替代该风险确认。终端活动沿用会话录像和权限生命周期。传输失败后不会自动重发已经认证的 WinRM 请求；响应丢失时，命令的执行结果可能无法确认。


## 开发环境

1. 下载项目

```shell
git clone https://github.com/jumpserver/koko.git
cd koko
```

2. 运行 server 后端

`make run` 和 `make dev` 都默认在本地启动 KoKo 和 Kael。两个命令都可以通过 `KAEL_ENABLED=false` 或 `0` 关闭 Kael。
`make run` 还会通过 Docker Compose 启动 guacd，并在退出时停止它。使用 `make dev` 时，如需 guacd 可自行启动。

```shell

$ cp config_example.yml config.yml  # 1. 准备配置文件
$ vim config.yml  # 2. 修改配置文件, 编辑其中的地址 和 bootstrap key
CORE_HOST: http://127.0.0.1:8080
BOOTSTRAP_TOKEN: PleaseChangeMe<改成和core一样的>

$ make run # 3. 运行；从源码编译 usql，首次运行时准备 libghostty-vt
```


`make build` 生成 `build/koko`、`build/kael` 和 `build/usql`。WebCLI 仍以子进程运行 usql。手工运行解压后的离线包时，请把解压目录放在 `PATH` 最前面；`make dev` 和容器已使用随包构建的二进制。

在 macOS 14 及以上版本使用 Luna 的 SSH X11 转发时，先安装 [XQuartz](https://www.xquartz.org/)。`make dev` 和 `make run` 会自动识别 Apple Silicon 或 Intel，优先使用对应的 [Xvnc 预编译包](https://github.com/LeeEirc/xvnc/releases)。首次下载会校验 SHA-256，缓存位于 `third_party/xvnc`，`make clean` 会保留缓存。也可用 `make xvnc` 提前下载。下载失败仍可使用普通 SSH。Core 启用录像时还需要支持 `x11grab` 和 `libx264` 的 FFmpeg。

[usql](tools/usql/README.md) 与 KoKo 共用根目录的 go.mod 和 go.sum，仍作为独立的无 CGO 子进程构建。迁入基线为 [jumpserver-dev/usql v0.2.14](https://github.com/jumpserver-dev/usql/tree/3bb1da2711c04d84a3699aed75a209621e4eef86)。单独编译使用 `make usql`，测试使用 `CGO_ENABLED=0 go test ./tools/usql/...`。修改 usql 源码后随 KoKo 发布，无需单独发布 usql；模块依赖变化时才需要为此重建 base 镜像。

WebCLI 和 WebGUI 的公共数据库契约在 [dbkit](pkg/dbkit/README.md)。该模块只依赖标准库，独立测试使用 `go -C pkg/dbkit test ./...`。

[JumpServer Go SDK](sdk-go/) 是独立的 Go 模块，路径为 `github.com/jumpserver/koko/sdk-go`。KoKo 通过 `replace` 直接使用本地源码，其他项目可按指定提交或 `sdk-go/vX.Y.Z` 格式的版本标签引入。使用 `go -C sdk-go test ./...` 单独运行 SDK 测试。

本地运行 Kael 前，先根据 `cmd/kael/config_example.yml` 配置 `cmd/kael/config.yml`，并将 Codex CLI 加入 `PATH` 或设置 `CODEX_BINARY`。Kael 数据保存在 `cmd/kael/data/`。[Kael 文档](docs/kael/README.md)

## 构建docker镜像
使用 Docker Buildx 构建镜像并加载到本地 Docker：

```shell
make docker
```
构建成功后，生成koko镜像

本地开发测试时，导出与 JumpServer Core 一致的 Bootstrap Token，然后通过 Docker Compose 启动：

```shell
docker compose up --build
```

默认连接宿主机的 `http://host.docker.internal:8080`，SSH 端口为 `2222`，HTTP 端口为 `5050`，Web Proxy 端口为 `5001`。可通过 `CORE_HOST`、`KOKO_SSH_PORT`、`KOKO_HTTP_PORT` 和 `KOKO_WEB_PROXY_PORT` 覆盖。Web Proxy 通过现有 Koko connect ticket 和 Core 连接令牌建立会话；资产配置了“访问白名单”时只转发到资产地址、白名单和登录脚本中的站点，严格按配置的端口匹配（带协议时校验协议，不带协议时允许 HTTP 和 HTTPS，不再自动追加 80/443）；未配置时允许跨站但仅限 Web 端口（80、443 及资产/脚本端口）；回环、链路本地、云元数据及 JumpServer Core/内部组件地址始终拒绝。未认证的 HTTP 和 CONNECT 请求返回 407，不允许的目标返回 403，不再使用部署级主机白名单。建立后的 Web 会话由 Koko 公共 session 管理执行权限检查和管理任务。

## 许可证

Copyright (c) 2014-2026 FIT2CLOUD, All rights reserved.

本项目基于 GNU General Public License version 3（GPLv3）许可，与 [JumpServer 主仓库](https://github.com/jumpserver/jumpserver)一致。完整许可文本请参阅 [LICENSE](LICENSE)。
