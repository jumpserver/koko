# Agent 资产执行与 MCP 接入

Koko 提供标准 MCP Streamable HTTP 服务，使 Agent 通过 JumpServer 操作授权资产。支持 SSH、WinRM、Kubernetes（资源查询、详情和有限日志）、SFTP、MySQL/MariaDB、OceanBase MySQL/Oracle 租户、PostgreSQL、SQL Server、Oracle、DB2 LUW、达梦、ClickHouse、Redis 和 MongoDB。Codex 使用原生远程 MCP；DSH（DeepSeek Harness）通过独立插件适配同一服务端契约。

| 组件 | 职责 |
| --- | --- |
| Core | 用户登录、OAuth 与组织授权、资产权限、既有审批、操作登记与派发授权、集中审计 |
| Koko | MCP 与文件流接口、资产连接与执行、执行资源限制、证据持久化及向 Core 交付 |
| Lina | AI 助手中的 MCP 系统配置、个人客户端与接入文档、会话记录和命令记录中的 Agent 审计 Tab |
| docker-web / Nginx | 外部 HTTP/HTTPS 入口、TLS 终止与反向代理 |
| Codex / DSH 插件 | 浏览器授权、客户端令牌管理、工具调用、结果查询和审批链接呈现；按需实现 PC 文件传输 |

MCP 数据库执行复用 Go 原生驱动：MySQL/MariaDB 使用 `go-sql-driver/mysql`，OceanBase 使用现有 OceanBase 驱动，PostgreSQL 使用 `pgx`，DB2 和达梦使用与 usql 一致的 `go-db2/go-db2`、`chunanyong/dm` 驱动，SQL Server、Oracle、ClickHouse、Redis 和 MongoDB 使用现有对应驱动。该路径不需要数据库命令行程序。WinRM 复用现有 PSRP/NTLM 通信与 TLS 配置。`open_terminal` 打开的人工数据库终端使用现有终端实现，完整 Koko 部署须保留其 `usql` 等依赖。

## 首次部署

当前按单个 Koko 节点部署。客户端须能访问 MCP 地址和 Core 登录页面。多节点随机负载均衡、资产连接迁移和不确定操作的自动重放不在支持范围内。

1. 部署包含此功能的 Core、Koko 和 Lina，并执行 Core 数据库迁移。
2. 确认 Koko 已通过现有组件注册取得 Access Key，能访问 Core。
3. 在 Lina 的 **系统设置 > AI 助手 > MCP** 配置以下 Core 参数。AI 助手和 MCP 使用独立权限和保存请求，旧 MCP 设置链接自动跳转。
4. 配置 Koko 持久目录和 docker-web 转发，启动 Koko；在 Core 启用 MCP，确认资源元数据已就绪后开放客户端接入。

| Core 配置 | 要求 |
| --- | --- |
| `MCP_ENABLED` | 默认 `false`；统一启停 MCP 接入，Koko 最多每 60 秒同步一次 |
| `MCP_PUBLIC_URL` | 用户可达的完整 HTTP 或 HTTPS 地址，通常以 `/koko/mcp` 结尾；不含末尾斜线、查询参数或片段。Core 是唯一配置源 |
| `MCP_DCR_ENABLED` | 默认 `false`；开启后允许客户端自动登记，用户只需提供 MCP 地址即可进入登录授权流程 |
| `SITE_URL` | 在 **基本设置 > 网站地址** 填写客户端可访问的 Core 地址；Core 从中生成授权 origin，并同时用于 OAuth 元数据和组件下发 |

MCP 地址始终可编辑。启用 MCP 时地址不能为空，网站地址也必须有效；关闭 MCP 后可清空地址并保留自动注册偏好，自动注册仅在 MCP 启用时生效。设置页面使用现有配置权限和变更审计，Core 的授权与组件 API 说明见 Core 仓库的 `docs/agent-mcp.md`。
地址支持合法的 UTF-8 百分号转义，保留原始字符串作为 OAuth resource；Core 与 Koko 均拒绝无效转义、解码后的末尾斜线、控制字符和反斜杠。资源元数据地址按 URL 编码生成。

Core 通过现有组件接口下发 `MCP_ENABLED`、`MCP_PUBLIC_URL` 和由网站地址生成的 `MCP_AUTHORIZATION_SERVER`。节点资源容量由 Koko 自己的配置文件或环境变量控制，重启 Koko 生效：

| 配置 | 默认值 | 含义 |
| --- | ---: | --- |
| `MCP_MAX_SESSIONS` | 0 | 默认不限制资产会话总数；正整数启用上限，包括正在连接和等待人工接管的会话 |
| `MCP_MAX_PENDING` | 64 | 已接收、尚未退出处理的任务总量，包括审批等待、排队和执行中的任务 |
| `MCP_MAX_RUNNING` | 20 | 同时执行的任务数；同一资产会话始终串行 |
| `MCP_QUEUE_TIMEOUT` | 1200 | 审批及排队等待时限，单位秒；开始执行后另按操作自身时限控制 |
| `MCP_MAX_REQUESTS` | 32 | 普通 MCP 工具调用和文件传输共享的 HTTP 处理名额 |
| `MCP_CONTROL_REQUESTS` | 4 | 普通名额满时，预留给查询、取消、断开、协议初始化和发现的处理名额 |
| `MCP_JOURNAL_MAX_SIZE` | 1024 | 本节点审计 journal 逻辑额度，单位 MiB，至少为 16；可按需调大，例如 4096 为 4 GiB |
| `MCP_MAX_STAGED_FILES` | 128 | 本节点暂存文件数量上限，至少为 1；包括传输中、已完成留存和中断的暂存文件，与 1 GiB 暂存容量共同生效 |

数量和并发名额由同一 Koko 进程上的所有用户、客户端共享，多节点分别计算；`MCP_QUEUE_TIMEOUT` 则对每个任务独立计时，并非所有任务共用一个倒计时。

会话总数使用 `0` 表示不限，负数无效；Core 不再另设每用户、每组织的资产会话数量配额，正整数 `MCP_MAX_SESSIONS` 仅控制本节点容量。任务队列、执行并发、HTTP 名额和排队时限继续要求正整数，保留资源保护。文件大小、输出大小及审计存储预算仍保留独立校验。HTTP 入口还限制同时进行的认证、解析和处理请求不超过普通名额与预留名额之和，普通 Web/SSH 终端不使用这些 MCP 配额。

提交任务后立即返回 `action_id`，执行名额繁忙时在已有任务范围内排队，通过 `query_actions` 查询进度。排队到期返回 `expired`，客户端可以取消；执行前继续复核当前权限和审批。任务总量满时才拒绝新任务，容量错误标记为 `capacity_exceeded` 和 `wait_capacity`，不得把它当成参数错误反复改参或重放不确定操作。会话关闭和空闲回收继续释放连接名额。

MCP 地址和网站地址描述客户端实际访问的外部入口，内部 `CORE_HOST` 仅用于组件通信。TLS 在 docker-web/Nginx 配置，代理可通过 HTTP 转发到 Koko 和 Core；Agent OAuth 的 issuer 和端点来自 Core 网站地址。Core/Koko 接受 HTTP/HTTPS 地址并执行身份、权限和 Origin 校验。客户端自身须支持部署所用协议，可由 docker-web 对外提供 HTTPS。

MCP 和文件流接口沿用 Koko 普通 Web 终端的 `ClientIP()` 来源 IP 解析，不单独配置可信代理。生产环境由 docker-web 统一入口清洗转发头，Koko HTTP 端口和 docker-web 内部端口仅允许可信内部网络访问；默认 `USE_LB=1` 时入口覆盖客户端传入的 `X-Forwarded-For`。显式设置 `USE_LB=0` 时，外层负载均衡必须清洗来源头，并限制客户端绕过它访问后端。该来源 IP 经组件鉴权的请求传递给 Core，用于资产登录 IP 规则和审计。

开发时可直接通过 Koko 的 `5000` 端口使用 MCP，无需 docker-web、HTTPS 或额外的开发开关。在 Core 将 `MCP_PUBLIC_URL` 配置为客户端实际可达的 `http://<Koko开发机>:5000/koko/mcp`，网站地址填写 Core 登录授权入口，再启用 MCP；同机客户端可使用 `127.0.0.1`。无转发头时使用 TCP 对端 IP。直连开发服务应限制在可信开发网络；沿用普通终端的解析方式意味着直接传入的转发头也会被解析。

反向代理须将 MCP 地址及其 `/files/upload`、`/files/download`、`/.well-known/oauth-protected-resource` 子路径转发到该 Koko 节点，保留 Authorization、Content-Type、MCP 协议头和文件长度。文件上传大小需允许 100 MiB，文件请求超时需允许五分钟。Core 的 `/.well-known/oauth-authorization-server`、`/core/auth/` 和现有 API 路由转发到 Core。客户端从 Koko 的 401 响应 `WWW-Authenticate` 获取资源元数据地址。

持久挂载 Koko 的 data 目录，保留 `data/agent/journal.db` 及同目录 `journal.key`，目录只允许进程用户访问。审计事件与内部 capability 加密保存；文件 artifact 可使用加密卷保护。打开已有 journal 时校验结构和密钥，校验失败则停止初始化，不改写记录或生成替代密钥。停用服务前先排空操作并确认审计交付，不能通过删除 journal 恢复故障。

## 配置动态更新

Koko 启动时即通过现有组件配置接口获取 MCP 开关和地址，此后每 60 秒同步，未启用时也持续同步。首次启用时创建执行引擎；有效更新整体切换 MCP 路由、元数据、授权地址和鉴权资源，保留已有执行引擎、资产连接、任务及审计存储。地址不能覆盖 Koko 的既有路由。

| 配置或状态变化 | 行为 |
| --- | --- |
| 拉取失败、字段缺失或地址非法 | 保留上次有效配置并重试 |
| Core 关闭 MCP | 停止接收新 MCP 请求，保留已接受操作、资产连接和审计维护；可随后清空地址 |
| 启动时未启用或没有有效配置 | MCP 等待配置，其他 Koko 服务正常运行；无历史 journal 时不创建持久目录 |
| 已有 journal 或初始化失败 | 即使 Core 禁用或暂不可达也尝试恢复历史审计；失败只停用 MCP，记录错误并重试 |
| 关闭 DCR | 仅停止新客户端登记，不清空地址、不撤销已有授权、不停止 MCP |

对外地址也是 OAuth 资源标识。更换地址前先收尾重要会话、暂关 DCR，再修改 Core 配置与 docker-web 转发；确认 Koko 元数据已更新后重新开启 DCR。客户端随后更新地址并重新登记、授权。已有令牌和资产会话不会改绑到新地址，新客户端也不能接管其他客户端的会话。网站地址变化也会更新授权 issuer 和对外链接，应同步客户端的登录授权信息。

轮询并非原子发布，网络异常时不保证一分钟内生效。地址更新期间，已接受操作继续遵守原有授权及超时规则，执行证据继续交付，不自动重放操作。

## 用户接入与操作流程

### 接入前准备

1. 向管理员取得 Core 中保存的完整 `MCP_PUBLIC_URL`，确认客户端能访问该地址，浏览器能访问 Core 网站地址。下文命令中的 `<MCP_PUBLIC_URL>` 须连同尖括号替换为实际地址，保留引号。
2. 首次自动登记客户端时，管理员须同时启用 `MCP_ENABLED` 和 `MCP_DCR_ENABLED`。关闭 DCR 后，已登记且授权有效的客户端仍可使用；新客户端不能自动登记。
3. 客户端选择 **Streamable HTTP / HTTP** 和浏览器 OAuth 授权。无需填写资产密码、client secret 或组织 header；新授权默认覆盖本人当前可访问的全部组织，无需选择组织。
4. 使用本机 CLI 时，在同一台电脑的浏览器完成授权。SSH、容器或远程开发环境中的客户端须另外确保浏览器回调能到达客户端监听端口。

### 客户端接入要求

当前配套 Core 的 DCR 仅接受主机为字面 IP `127.0.0.1` 或 `::1` 的 HTTP 回调，注册请求中的**每个**回调地址都必须满足要求；`localhost`、自定义 URI scheme 和外部 HTTPS 回调均不符合该注册契约。回调路径与查询参数固定，本机端口可变化；仅支持 public client、PKCE S256 和 `agent:access`，未启用 CIMD。

以下接入方式依据当前 Core 实现和 Codex 官方文档核对，尚未完成端到端联调。保存配置后，仍须完成浏览器授权和实际工具调用验证。

### Codex CLI / IDE

1. 在终端执行 `codex mcp add jumpserver --url "<MCP_PUBLIC_URL>"`，添加远程服务。
2. 执行 `codex mcp login jumpserver --scopes agent:access`，按浏览器提示登录 JumpServer 并确认授权。Codex 从 MCP 元数据发现 Core，自动登记 public OAuth 客户端及本机回调地址。
3. 执行 `codex mcp list` 确认配置已保存，再启动或重新打开 Codex 会话，通过 `/mcp` 检查服务与工具是否可用。
4. 按下述统一流程验证 `search_assets`。

配置默认保存在 `~/.codex/config.toml`；同一 Codex 主机的 CLI 与 IDE 扩展共享配置。参见 [Codex 官方 MCP 文档](https://learn.chatgpt.com/docs/extend/mcp)。

### 授权、验证与资产操作

首次验证时，让 Agent 使用 `jumpserver` 的 `search_assets` 查询本人获准访问的资产、账号和协议，暂不连接资产或执行命令。展开工具调用，确认结果来自该服务且没有认证或连接错误；成功返回空列表时，再核对当前授权组织及资产权限。

1. 在浏览器登录 JumpServer 并确认授权，无需选择组织。没有可访问组织的用户不能授权。
2. Agent 通过 `initialize`、`tools/list` 发现工具，用 `search_assets` 查询本人在全部可访问组织中获准使用的资产、账号和协议。结果携带组织名称和 ID，按统一顺序分页。
3. 调用 `connect_asset`，保存返回的 `session_id` 和连接 `action_id`，通过 `query_actions(operation=get)` 查询连接或审批状态。
4. 按 `next_step` 处理连接要求。收到 `open_authorization` 时，由 MCP 授权用户本人打开 `authorization_url`，填写连接原因、完成 MFA 或提供个人凭据。收到 `open_approval` 时，当前审批人通过 `ticket_url` 进入工单。多级审批共用同一工单，后续审批人等流程到达自己的节点再处理。工单生成前按 `poll_after_ms` 继续查询，勿自行拼接链接或将申请人的授权页转发给审批人。
5. 连接就绪后提交命令、SQL 或 SFTP 操作，保存 `action_id` 并查询到终态。结束后调用 `disconnect_asset` 释放连接。

OAuth 使用 authorization code、PKCE S256、`agent:access` scope 和精确的 MCP resource。授权范围绑定到每次授权及后续刷新，不能通过 header 扩大；无需发送 `X-JMS-ORG`。授权覆盖本人当前可访问的全部组织，每次请求重新校验组织资格；组织成员关系移除后，已有上下文也不能继续访问该组织。连接根据资产 ID 自动定位实际组织，账号、协议、审批和操作权限仍在该组织内校验，会话和操作审计也归属该组织。

每次浏览器授权固定有效 7 天，刷新令牌不会延长截止时间。到期后 Core 拒绝刷新、访问鉴权和新操作，已有资产连接沿用授权检查及关闭流程，审计补报和历史记录保留。用户在客户端重新发起浏览器授权即可获得新的 7 天期限，旧授权及旧资产连接不会恢复。个人设置展示到期时间，无需新增配置，密码和 MFA 沿用现有登录策略。

Lina 的“个人设置 → Agent / MCP”提供“我的客户端”和“接入文档”。客户端列表跨组织汇总本人授权，不受页面当前组织影响；每人最多授权 10 个不同客户端，同一客户端跨组织只计一个。撤销只影响本人授权，没有其他用户授权时自动回收客户端注册，保留历史审计。管理员只管理系统配置，用户管理界面和系统设置不提供个人客户端列表或操作。

客户端保存并复用自动登记的 client ID，管理访问令牌刷新与撤销。资产密码、私钥和内部执行 capability 不返回 PC。客户端类型不改变资产权限、审批、幂等与审计规则。

DSH 插件使用同一套发现、登记、浏览器授权、令牌管理、工具调用和审批链接呈现契约。PC 大文件传输属于额外客户端能力，按下述文件流协议实现；原生 MCP 工具调用不会自动传输 PC 文件，也不能把本地路径交给远端 Koko 读取。DSH 插件的开发和发布独立于 Core/Koko。

### 常见接入问题

| 现象 | 排查步骤 |
| --- | --- |
| HTTP 503，提示等待配置 | 核对 Core 的 MCP 开关与地址、Koko 到 Core 的连通性和配置同步日志；配置通常每 60 秒同步，失败时会重试 |
| HTTP 404 或返回登录页 HTML | 核对完整 MCP 地址及代理路由，确认没有把 Core 登录地址或旧 SSE 地址填作 MCP 地址 |
| 首次 HTTP 401 | 属于 OAuth 发现入口，客户端应继续读取 `WWW-Authenticate` 指向的元数据并发起授权；持续 401 时核对令牌、精确 resource、授权组织及客户端是否被停用 |
| 未发现自动登记入口 | 确认 Core 同时启用 MCP 与 DCR，且授权服务器元数据路由可达 |
| `invalid_redirect_uri` | 检查注册提交的全部回调地址；`localhost` 与 `127.0.0.1` 在当前契约下不同，仅改回调端口或 MCP 地址不能解决客户端回调兼容性 |
| `invalid_scope` 或 `invalid_client_metadata` | 核对客户端是否使用 public client、`agent:access` 和符合要求的注册参数；自动申请额外 scope 或 client secret 的配置不符合当前契约 |
| TLS 错误或浏览器授权后无法回到客户端 | 确认客户端信任入口证书，并检查本机回调端口、浏览器所在电脑与客户端运行位置 |
| 配置已保存但 Agent 没有工具 | 在客户端重新加载服务，检查连接和授权状态，确认当前会话已启用该服务的工具，再验证 `search_assets` |

## 工具与执行语义

| 工具 | 行为 |
| --- | --- |
| `search_assets` | 分页查询授权资产、账号和协议 |
| `connect_asset` | 创建或复用显式资产会话，返回 `session_id` 和连接 `action_id` |
| `query_sessions` | `operation=get` 按会话 ID 或原连接幂等键找回有效会话，关闭或到期后仅短时确认；`operation=list` 分页列出有效会话；不重连 |
| `disconnect_asset` | 拒绝新操作，等待已接受操作排空后释放连接 |
| `execute_command` | 提交 SSH 独立命令、WinRM PowerShell 命令、有限 kubectl 查询、SQL、Redis 命令或 MongoDB `db.runCommand`，返回 `action_id` |
| `query_actions` | `operation=get` 查询运行状态、限时结果、分页输出及审计交付状态；`operation=list` 必须提供 `session_id`，分页列出该会话的运行中操作及近期结果 |
| `cancel_action` | 请求取消；远端未确认停止时结果可能仍不确定 |
| `file_read` | `operation=list/stat/read/download`：SFTP 目录分页、元信息、小文本读取、下载登记，均返回 `action_id` |
| `file_write` | `operation=write/upload/mkdir/rename/remove`：小文本写入、上传登记、创建目录、重命名、删除；保留上传/删除权限，目录仅支持删除空目录 |
| `open_terminal` | 准备登录后的 JumpServer 人工终端入口 |

分组工具必须明确提供 `operation`，每种操作独立约束必填和允许字段；不接受其他操作的参数。连接、断开和取消独立于只读查询，保持客户端确认策略的粒度。文件 `download/upload` 使用 `remote_path`，其他文件操作使用 `path`；登记后仍须通过同一 MCP 资源下的 HTTP 接口传输字节。

每次新操作使用新的 `idempotency_key`；重试同一请求时复用原键。相同键改变资产、命令、工作目录或文件摘要会被拒绝。Core 持久登记并原子授予派发资格，Koko 在执行前持久记录意图。HTTP 200、工具调用成功和操作已接受均不代表资产执行成功。

10 个工具均提供输入约束、返回结构和读写注解。工具错误同时返回 `isError=true`、JSON 文本和 `structuredContent.error`，包含稳定 `code`、`message`、`retryable`、`retry_mode`、`next_step`，需要等待时附 `retry_after_ms`。查询遇到临时服务错误可以延迟重试；提交是否成功不确定时先按原幂等键找回记录，禁止直接创建新的操作。协议级 JSON-RPC 错误及 OAuth HTTP 错误仍按各自协议处理。

会话返回当前 `capabilities.allowed_actions`、执行模式和命令上下文是否需要审核，以及文件、命令和时间上限；能力提示不代替派发时的权限与 ACL 检查。`connection_status=ready` 才表示本地连接就绪。`next_step` 提示查询连接、等待审批、打开人工终端或提交操作；按 `poll_after_ms` 控制查询间隔，等待人工输入时无需密集轮询。恢复查询限定当前用户、客户端、Koko 节点和当前授权组织，不返回内部执行凭据，也不会重连或恢复数据库事务。跨组织幂等键重名时须使用明确的资源 ID，或用会话 ID 缩小操作查询范围。

命令 ACL 的 `warning` 允许执行，并保留命中规则、风险信息及既有告警通知；`notify_and_warn` 要求用户确认，自动执行会被拒绝并提示使用 `open_terminal` 完成人工确认。取消待审批操作或关闭会话会收尾关联待办，仍供其他连接使用的共享审批工单保留。

操作状态包含 `queued`、`awaiting_approval`、`dispatching`、`running`、`awaiting_input`，终态包含 `succeeded`、`failed`、`cancelled`、`rejected`、`expired`、`unknown`。`unknown` 表示无法确认副作用，必须先核对资产状态，禁止自动重发。SSH 成功需要收到退出码 0，关闭连接不代表远端进程已停止。

`query_actions(operation=get)` 默认从 0 开始，单页最多 32 条；后续将 `next_cursor` 作为 `cursor` 继续。游标同时保存事件序号和 stdout/stderr 各自尚未完整的 UTF-8 字节，`output[].text` 因此可跨事件、跨页连续拼接。原始 `events` 保留不能单独解码的 base64 字节；无效 UTF-8 的文本预览会标记 `output_lossy`。兼容旧的 `offset` / `next_offset`（最后读取的事件序号），但从非零 offset 开始且未携带游标时不生成连续文本，返回 `output_requires_cursor`。`is_terminal` 表示操作终态，`output_complete` 另行表示连续输出已经取完；`evidence_pending` 表示证据尚未齐全，应保留游标继续查询。`audit_status=pending` 表示证据已在 Koko 落盘、尚待 Core 确认。资产输出始终按不可信数据处理。

`file_read(operation=list)` 每页最多 200 项，结果有 `next_cursor` 时以同一会话和目录、该游标及新的幂等键继续。游标不授予文件权限，每页仍独立审核和审计。目录按实时内容读取，变化后需重新查询；每页最多扫描 10,000 个可见条目和 8 MiB 协议数据，达到扫描边界返回 `scan_limit_reached`，不再给出无法推进的游标。

资产搜索每页最多 100 项，每个资产的账号也分页返回。指定 `asset_id` 后，将该资产的 `accounts_next_offset` 作为下一次请求的 `account_offset` 继续查询。

SSH 复用传输连接，每条命令开启独立 exec。需要工作目录或环境变量时显式传入 `cwd` 和 `env`；一次调用中的 `cd`、`export` 不影响下一次。包装 `cwd`/`env` 要求目标提供 POSIX Shell、`/bin/sh` 和 `/usr/bin/env`，不传时原样提交命令。`cwd` 和 `env` 仅适用于 SSH。

连接就绪后，`capabilities.command_language`、`dialect`（SQL）与 `stateful` 说明实际执行语言、SQL 方言和是否保留连接内状态。连接操作完成的 `result.capabilities` 与 `query_sessions(operation=get)` 均返回这些提示，无需为确认语言额外发起一次查询；提示由 Koko 根据已建立连接生成。

WinRM 每个 MCP 资产会话独占一个 PowerShell Runspace，同一会话内串行执行并保留变量和工作目录，不与其他 MCP 会话或 Web 终端共享。拒绝 `cwd/env`，需要修改目录或环境时使用经审核的 PowerShell 命令。输出与错误流分别纳入现有审计；`pipeline_state` 记录明确收到的 PSRP 终态，PowerShell 错误流会使操作失败。原生程序的 `exit_code` 仅来自本次执行，纯 PowerShell 操作不伪造退出码。超时、取消、网络中断或输出超限时关闭本会话；没有确认终态的已派发操作保留为 `unknown`，不自动重放。交互式 Host 输入仍不支持；人工审批与终端使用现有入口，但不会继承 MCP Runspace。

Kubernetes 使用已有 `k8s` 资产协议和 token 账号，经现有 10 个工具完成发现、连接、`execute_command` 和结果查询。自动执行仅接受 `kubectl get`、`describe`、有限 `logs`；支持命名空间、选择器、容器、JSON/YAML 等输出及日志时间范围。日志默认最近 200 行、256 KiB，最多 10,000 行、1 MiB；资源查询分页大小默认为 100、最多 500。拒绝 Shell 组合、连接/凭据覆盖、本地文件、插件、watch/follow、exec、写操作和文件复制；其他操作使用 `open_terminal`。命令先规范化并补齐日志/分页限制，再交给 Core 审核和审计，实际执行使用同一组参数，不经过 Shell。

K8s 默认命名空间来自平台配置，未配置时使用 `default`，连接能力提示返回 `default_namespace` 和 `supported_commands`。命名空间是默认值，跨命名空间及敏感资源访问由该账号的集群 RBAC 控制，Core 仍逐次检查资产、账号、协议、审批和命令 ACL。连接使用 Core 下发的集群地址与 token，复用网关；临时 kubeconfig 权限为 0600，关闭或连接失败时删除。提供 CA 时验证服务端证书，否则沿用现有 K8s 自签名证书行为。

K8s 执行直接使用已有的 `kubectl`，不额外依赖外部资源限制工具，也不另设 Kubernetes 专属并发配额。资产操作使用通用 `MCP_MAX_RUNNING` 执行名额，同一资产会话仍串行；建连时的 API 连通探测不占操作执行名额。子进程保留 `GOMAXPROCS=1`、`GOMEMLIMIT=64MiB`，并沿用操作时限和输出预算；Go 内存设置是软目标，子进程的硬资源边界由部署环境提供。禁用 kuberc、插件环境和继承的代理/凭据配置。只有确认 kubectl 整数退出码 0 才成功；API 拒绝产生明确非零退出码。超时、取消或输出超限会结束本地客户端，未确认完成的操作保持 `unknown`，不会把本地客户端退出当成远端停止证据。该路径不改变现有 Web Kubernetes 终端。

SQL 会话保持同一物理连接，执行一条完整语句并保留协议支持的连接内状态；除 ClickHouse 外，断开时尝试回滚未提交事务。ClickHouse 使用原生 TCP 协议及其对应端口，结果最多 1000 行和 8 MiB。SQL Server 使用网关时，首次连接、服务端路由重定向及其主机名解析均经同一网关。

DB2 支持 LUW，必须配置实际服务端口和不超过 18 字节的数据库名；不据此声明支持 z/OS、IBM i 或全部认证方式。TLS 复用资产的 CA、客户端证书和原始服务器名称并强制校验服务端证书。达梦的数据库名作为默认 Schema，未填写时使用账号默认值；用户名不能含冒号，Schema 不能含 `/@?&`。驱动按原始字符串接收密码，保留 `@`、`?` 等字符。两者通过仅绑定本机、只接受一次连接的转发复用资产网关及网络预算，连接取消会关闭转发，不自动重连或重放语句。驱动不支持的 TLS 策略不会静默降级：当前达梦驱动固定跳过证书校验，MCP 拒绝要求 TLS/证书的配置及服务端 TLS 协商。

OceanBase 两种租户都使用资产的 `mysql` 连接协议，由平台的 `tenant_mode=mysql/oracle` 决定 SQL 方言；缺失或未知模式会在连接前拒绝。驱动、网络预算和事务生命周期沿用受控 SQL 连接，明确的 OceanBase SQL 错误记录为失败，网络故障或取消导致的结果不确定不自动重放。

Redis 使用单条 Redis 命令语法。事务、切库、订阅、连接状态控制和阻塞操作使用 `open_terminal`；`CLIENT` 仅接受只读信息查询子命令。MCP 在驱动解码前校验每条 RESP 响应，最多 10 MiB、8 KiB 响应头行、100,000 个数组元素、64 层嵌套，超限中断本会话。Redis 集群根据槽位信息路由，收到重定向或网络错误后不自动重试。

MongoDB 使用包含严格 Extended JSON 的 `db.runCommand`，带 BSON 类型时使用 `EJSON.deserialize` 包装。后续游标读取和事务控制等依赖交互状态的操作使用 `open_terminal`；MCP 拒绝命令顶层的 `lsid`、`txnNumber`、`startTransaction` 等会话或事务控制字段，查询条件和文档中的同名数据字段不受影响。明确的写入拒绝记录为失败；写关注错误保留为结果不确定。驱动自动读写重试禁用。

Redis 和 MongoDB 复用现有执行器，文本输出最多 100 KiB 并标记截断；网关连接下的集群发现流量仍经同一网关转发。取消或网络故障导致 `context_lost` 后须新建会话，不自动重放命令。上述远程 MCP 校验不改变现有人工终端的执行规则。

有命令过滤规则时，非空 `cwd` 或 `env` 必须命中审核规则并通过完整请求审批；仅命令文本匹配放行、告警放行或未匹配规则都不能自动执行带上下文的请求。Core 在派发认领时再次校验，拒绝结果和原始请求保留审计；可使用 `open_terminal` 进入受控人工终端，或去掉上下文后按原规则提交新操作。没有命令过滤规则时继续支持显式上下文。

### 扩展执行能力

Koko 的资产执行器统一维护协议与执行模式，在组件鉴权的 `introspect/` 请求中声明版本 `1` 的能力，模式限于 `shell`、`process`、`pipeline`、`database`、`files`。SSH 声明 `shell`、K8s 声明 `process`，成功证据必须包含整数退出码 0；WinRM 声明 `pipeline`，成功证据必须包含 `pipeline_state=Completed`、`had_errors=false`，且原生程序退出码为空或整数 0。声明不来自 MCP 客户端参数。Core 将能力绑定到节点签名上下文，发现和连接均取节点能力与用户资产、账号、协议权限的交集，并在既有会话 JSON 中固定执行模式，不能通过上报字段切换成功证据类型。

工具名称、工具参数结构和驱动实现由 Koko 管理；Core 集中维护稳定操作的权限、审批、请求绑定和审计。新增已有安全语义内的工具，或为 Core 已支持的资产协议增加驱动，无需再修改 Core 的执行器协议白名单；新增权限效果仍须定义 Core 策略，未知操作和能力版本默认拒绝。节点必须声明执行能力，会话必须包含执行模式；缺失或不受支持的值会被拒绝，Core 不保留协议驱动兜底名单。

长时间交互和敏感输入使用 `open_terminal`。MCP 连接及 Agent 终端接管均不支持人脸认证和人脸在线策略，命中时返回 `mcp_face_not_supported`，需改用普通 Web 终端。自动连接失败后的逻辑会话在有效期及授权内仍可人工交接；Core 重新验证权限，并通过新的交互令牌执行现有连接审批。创建真实终端会话后交接才成功，其后输入沿用原有命令 ACL、审计和录像，不共享独立 exec 的 Shell 状态。

资产会话加入 Koko 的在线心跳、权限复验和管理员任务管理。管理员关闭、权限到期或锁定会话会取消操作并关闭连接；解锁不会重建已失去的事务或进程上下文。PC/MCP 断开不会撤销已提交操作或取消已接受任务。

原生会话结束复用 Core 的既有会话结束流程，符合条件的资产继续执行已配置的会话结束改密策略。
空闲会话也复核 Agent 授权：维护循环每隔至少 5 秒轮转检查最多 16 个会话，单请求最多 1 秒、每批最多 5 秒。Core 明确返回授权失效或会话不存在时关闭连接，数据库尝试回滚未提交事务；临时网络或服务错误保留连接并重试，新操作仍须取得 Core 授权。批处理和网络耗时会影响全节点检查时间，不保证全部会话在 5 秒内关闭。

## 客户端文件流协议

以下路径追加在 `MCP_PUBLIC_URL` 后，认证与 MCP 请求一致。客户端使用 Authorization header，不把令牌放进 URL，也不自动跟随重定向转发令牌。

| 阶段 | 契约 |
| --- | --- |
| 上传登记 | 调用 `file_write(operation=upload)`，提交 `session_id`、`remote_path`、`size`、64 位小写十六进制 `sha256`、`idempotency_key` 和可选 `overwrite`（默认 false），取得 `action_id` |
| 上传字节 | 操作允许上传后，POST `/files/upload`，提供 `X-JumpServer-Action-ID`、`Content-Length`、`X-Content-SHA256`；大小和摘要须与登记值一致 |
| 上传结果 | 接口返回 Action JSON；继续查询 `query_actions(operation=get)`。完整暂存并校验字节后才向资产派发写入 |
| 下载登记 | 调用 `file_read(operation=download)`，提交 `session_id`、`remote_path`、`idempotency_key`，查询到 `succeeded` |
| 下载字节 | GET `/files/download`，提供 `X-JumpServer-Action-ID`；响应为 `application/octet-stream`，包含 `Content-Length` 和 `X-Content-SHA256` |
| 本地完成 | 客户端对照响应头及 Action 的 `result.size`、`result.sha256` 校验实际字节，再发布本地文件；服务端成功不代表 PC 已保存 |

上传缺少固定长度返回 411，超限返回 413，操作未就绪或内容不匹配可返回 409。文件接口错误通常为 HTTP 文本，客户端须与 MCP JSON-RPC 错误分别处理。审批后用原参数、原幂等键重调 `file_write(operation=upload)`，确认 `queued` 后传输字节。网络中断时先查询原操作，不能自动重复 `unknown` 操作。暂存文件有保留期限，不支持 HTTP Range 断点续传。

文件操作返回 `transfer`，包含 URL、HTTP 方法、必需请求头、大小、摘要和 `ready`；暂存过期时间已知时附 `expires_at`。`requires_client_transfer=true` 表示仍需客户端读取或保存本地字节，`requires_bearer=true` 表示客户端附加自己的 OAuth Authorization header，描述本身不包含令牌。上传须等 `next_step=upload_bytes` 且 `transfer.ready=true` 后传输，下载须等 `succeeded` 和描述就绪。服务端描述不代替客户端的本地文件选择和保存能力。

本地目录限制、符号链接检查、下载原子发布及覆盖策略由客户端负责。文件通过字节流传输，不放进模型的 base64 参数；小文本使用 `file_read(operation=read)` / `file_write(operation=write)`。

MCP 文件读写复用现有 FTP 文件留存组件、审计存储及 `FTP_FILE_MAX_STORE` 大小限制（MiB，0 表示关闭）。成功传输的文件从已校验的本地快照归档，不再次读取资产；关闭留存、超出上限或归档失败时，仍保留操作日志和 Agent 执行结果。归档完成后，可在“审计 → 文件传输”下载留存副本。MCP 临时传输文件与审计归档分别管理。

## 资源、恢复与验证

- 默认 15 分钟无操作且没有待处理或执行中的任务时回收连接；新会话不再另设两小时绝对寿命，最晚到原始 OAuth 授权截止时间，令牌刷新不延长该期限。升级前已建立的会话沿用已记录的截止时间，可新建会话使用新规则。
- 单条命令默认 120 秒，最多 600 秒；审批及排队工作总上限 20 分钟，连接审批最多等待 10 分钟。
- 命令最多 4 KiB，输出最多 8 MiB；数据库结果最多 1,000 行，单语句网络读取 16 MiB，PG 单消息 8 MiB。
- 小文本最多 64 KiB UTF-8 字节。`file_write(operation=write)` 独立校验内容字节数，编码后的 JSON 预算为 512 KiB；其他操作请求仍最多 64 KiB。目录每页最多 200 项，文本读取和目录结果仍受编码后的证据预算限制。
- 文件单个最多 100 MiB；节点暂存最多 1 GiB，文件数量默认 128，由 `MCP_MAX_STAGED_FILES` 调整并在重启后生效，并发上传提前预留空间和文件名额。
- journal 默认逻辑容量 1 GiB，通过 Koko 配置文件或环境变量 `MCP_JOURNAL_MAX_SIZE` 调整，重启生效，不再设独立的 1 GiB 上限。额度由本节点所有用户和会话共享，普通写入最多使用 90%，其余为最终状态预留。Core 确认事件后立即删除本地事件及索引并归还逻辑额度；终态操作记录和 artifact 在全部事件交付后保留 24 小时再回收，未交付事件不自动丢弃。数据库空闲页供后续写入复用，文件不会随逻辑占用下降自动缩小，本地清理不删除 Core 的历史审计。
- 空闲回收每轮最多检查 128 个连接，权限检查独立轮转。journal 清理每轮扫描最多 128 条记录；会话及操作对账按实际处理位置推进，并保留操作对账的时间预算。大量记录会增加回收延迟，不缩短现有保留期限。
- 单个操作还受编码后证据预算限制，包含小块输出的事件开销，并为最终状态预留容量。审计按操作轮转投递，同一操作保持顺序；某个操作持续失败时保留其证据并记录错误，其他操作仍可交付。
- 重启后不重连并重发命令。未派发操作过期，派发但未确认的操作标记 `unknown`；人工终端交接向 Core 对账。资产连接需显式重新建立。

journal 使用本地 bbolt 数据库，位于 `<DataFolderPath>/agent/journal.db`，记录使用同目录的 `journal.key` 加密。默认 Docker 部署的目录为 `/opt/koko/data/agent`；备份和恢复应保留完整 data 目录，包含原组件凭据 `data/keys/.access_key`。正常退出会尝试补传并关闭数据库，但不保证停机前上传完全部积压；重启后会继续补传已落盘的未确认事件，Core 按原事件 ID 去重。OAuth 到期或关闭 MCP 不阻止审计补报，仍需原组件身份有效且原 Core 数据可用。当前没有独立的 journal 导出或手动补传命令。

审计统一在 Lina 的“会话记录 → Agent 会话”和“命令记录 → Agent 操作”中查看，分别要求 `terminal.view_agentsession`、`terminal.view_agentaction` 及相应组织审计权限。普通用户不会因记录属于本人或拥有 MCP 授权而获得历史审计浏览权限。终端录像及留存文件仍遵循各自权限。Core 保留审批、凭据和终端交接页面，移除独立审计页及 MCP `audit_url`。

运行查询继续校验 OAuth、本人与客户端、节点、资源、组织和原授权。操作结果自 Core 记录的 `date_finished` 起可领取 15 分钟，返回 `result_expires_at`；翻页、轮询、刷新 OAuth 和证据补报均不续期。关闭或过期的会话仅在较早结束时间之后 15 分钟内允许按 ID/原键确认。超过期限返回业务错误 `result_expired`（HTTP 410），停止查询，不重新授权或重提操作。旧幂等键仍保持去重；取消回包、本地 journal 和下载字节不能绕过 Core。关闭有效连接不依赖建连操作的旧结果。审计证据补报和留存不受领取期限影响；本地文件描述的到期时间取 Core 期限与暂存期限的较早值。

构建沿用项目流程，包括 libghostty-vt。基础回归运行 `GOMAXPROCS=2 GOMEMLIMIT=512MiB go test -race -p 1 ./internal/agentexec ./internal/assetexec ./pkg/httpd`。数据库、K8s 及 Core 贯通测试仅在显式提供隔离 fixture 时执行。`KOKO_AGENT_KUBERNETES_TEST_CONFIG` 指向仅含隔离 API 地址、token、CA、默认及禁止访问命名空间的私有 JSON 文件；测试命名空间须有 `mcp-execution` ConfigMap，其 `message` 为 `bounded-kubernetes-output`，账号仅能读取本命名空间的 ConfigMap、Pod 和日志。部署验收使用隔离资产与账户，覆盖浏览器登录、多组织授权、资产连接、审批、结果与审计查询，以及反向代理和文件传输。
