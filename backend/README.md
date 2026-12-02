# AegisFlow 后端

Go 1.27 + Gin + PostgreSQL（pgx）+ Redis。API 契约见 [openapi.yaml](openapi.yaml)，鉴权与会话规则见 [鉴权契约](../docs/auth-contract.md)，部署见 [部署说明](../deploy/README.md)。

## 本地启动

需要 PostgreSQL 17 与 Redis 7。数据库和 Redis 连接串均为必填，没有 SQLite 回退。

```powershell
go mod download
$env:AEGIS_DATABASE_URL = 'postgres://aegis:CHANGE_ME@127.0.0.1:5432/aegisflow?sslmode=disable'
$env:AEGIS_REDIS_URL = 'redis://127.0.0.1:6379/0'
$env:AEGIS_JWT_SECRET = '<32 字节以上随机串>'
$env:AEGIS_BOOTSTRAP_USERNAME = 'admin'
$env:AEGIS_BOOTSTRAP_PASSWORD = '<12-72 字节口令>'
$env:AEGIS_ALLOWED_ORIGINS = 'http://localhost:5173'
$env:AEGIS_COOKIE_SECURE = 'false'   # 本地 HTTP；生产 HTTPS 必须 true
$env:AEGIS_BUILD_SANDBOX = 'none'    # 必填；生产使用 container
go run ./cmd/server
```

服务默认监听 `127.0.0.1:8080`，启动时自动执行迁移。首次空库会创建一位管理员；已有用户时不覆盖。多实例启动由 advisory 事务锁串行化。

## 环境变量

完整清单与默认值见 [.env.example](.env.example)。常用的：

| 变量 | 说明 |
|---|---|
| `AEGIS_DATABASE_URL` | PostgreSQL 连接串，必填 |
| `AEGIS_REDIS_URL` | Redis 连接串，必填；仅用于登录限流 |
| `AEGIS_JWT_SECRET` | access/refresh 签名密钥，至少 32 字节 |
| `AEGIS_BUILD_SANDBOX` | 构建沙箱：`container`、`user` 或 `none`，必填 |
| `AEGIS_SECRET_KEY` | 凭据加密密钥，base64 32 字节；留空禁用凭据存储 |
| `AEGIS_PUBLIC_BASE_URL` | 绝对公网地址；产物签名分发与 SAML 需要 |
| `AEGIS_COOKIE_SECURE` | refresh Cookie 的 Secure 标志；生产必须 true |
| `AEGIS_ALLOWED_ORIGINS` | 逗号分隔的 Origin 白名单 |
| `AEGIS_TRUSTED_PROXIES` | 可信入口代理的地址或 CIDR |
| `AEGIS_ACCESS_TTL` / `AEGIS_REFRESH_TTL` | 默认 15m / 720h |
| `AEGIS_LOGIN_RATE_LIMIT` | 每 IP 每分钟登录次数，默认 10 |
| `AEGIS_METRICS_ADDR` | Prometheus 独立监听地址；留空关闭 |
| `AEGIS_BOOTSTRAP_USERNAME` / `_PASSWORD` | 首次启动创建管理员 |
| `AEGIS_DEFAULT_TENANT_SLUG` | 默认租户 slug，默认 `default` |

凭据类变量（部署目标、密钥库、仓库凭据）在未配置 `AEGIS_SECRET_KEY` 时写入返回 503，不会降级为明文。

## 构建与版本

```powershell
go build -trimpath -ldflags "-X main.version=1.2.3 -X main.commit=<sha> -X main.date=<RFC3339>" -o server ./cmd/server
./server -version
```

发布构建由 `-ldflags` 注入版本、提交和时间；未注入的本地构建报告 `0.0.0-dev`/`unknown`/`unknown`。`GET /version` 返回同一组值。发布流程见 [RELEASING.md](../RELEASING.md)。

## HTTP 契约

- 成功响应：`{"data":...,"requestId":"..."}`；失败：`{"error":{"code":"...","message":"..."},"requestId":"..."}`。
- 所有响应带 `X-Request-ID`、`Cache-Control: no-store`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`。
- 写请求要求 `Content-Type: application/json`，拒绝未知字段、null 字段、数组、多余 JSON 与超过 16 KiB 的正文。
- 分页统一为 `{items,total,limit,offset}`；时间字段为 Unix 秒或 RFC3339，具体见 OpenAPI。
- 鉴权使用 `Authorization: Bearer <accessToken>`；refresh 只走 HttpOnly Cookie。
- 构建日志优先通过 `GET /api/v1/builds/{id}/events` 的 SSE 推送，回退到 `after` 游标轮询。
- 产物下载返回 `application/octet-stream`、`Content-Length`、`ETag` 与 `Cache-Control: private, no-store`。
- 错误码、状态码与每个端点的请求/响应字段以 [openapi.yaml](openapi.yaml) 为准；`openapi_test.go` 会校验注册路由与契约一致。

## 模块

- `internal/auth`：用户、密码（bcrypt）、会话、JWT、刷新轮换与审计。
- `internal/projects`：项目注册表、可见性、成员、阶段/产物/缓存配置。
- `internal/builds`：构建队列、worker 租约、沙箱执行、日志、产物收集、缓存。
- `internal/deployments`：部署目标、凭据加密、部署任务、审批、回滚。
- `internal/reviews`：审查请求、决策状态机、外部结果回写。
- `internal/scans`、`internal/securityevents`：签名入站结果登记与防御事件。
- `internal/knowledge`、`internal/secrets`、`internal/repoauth`、`internal/policies`：知识库、只写密钥库、仓库凭据、项目策略。
- `internal/tenants`、`internal/platform`：租户身份原语与平台控制台。
- `internal/metrics`：Prometheus 文本输出。
- `internal/httpapi`：路由、中间件、错误映射；业务服务不依赖 Gin Context。

## 数据与迁移

- PostgreSQL 是用户、会话、项目、构建、部署、审计的唯一权威来源；Redis 只存限流计数，不做会话存储。
- 迁移只向前，没有 down migration。启动时由一个事务应用全部待执行版本并持锁到提交；已应用更高版本后旧二进制拒绝启动。
- 迁移账本见 `internal/dbmigrate`；新增列必须带默认值或允许 NULL，删除/重命名至少跨一个发布周期。
- 构建、部署、审批、审查等 worker 通过 PostgreSQL 会话租约保证部署级单副本执行。

## 验证

```powershell
# 测试库需要 CREATE/DROP SCHEMA 权限，不要指向生产库。
$env:AEGIS_TEST_DATABASE_URL = 'postgres://test:password@localhost:5432/aegis_test?sslmode=disable'
$env:AEGIS_TEST_REDIS_URL = 'redis://localhost:6379/1'
go test ./...
go vet ./...
go build ./cmd/server
gofmt -l ./cmd ./internal   # 输出应为空

# 真实进程生命周期（启动、就绪、优雅退出、重启持久化）
$env:AEGIS_OPS_DATABASE_URL = $env:AEGIS_TEST_DATABASE_URL
$env:AEGIS_OPS_REDIS_URL = 'redis://localhost:6379/2'
go test ./cmd/server -run TestRealProcessLifecycle -count=1
```

CI 在 Linux 上跑真实 PostgreSQL + Redis 的 `go test -race ./...`，另有 `frontend`、`e2e`、`windows`、`security`（`govulncheck`）与 `infra`（镜像构建、compose 插值、Nginx 语法）任务。测试因缺少数据库而 Skip 不算通过。

## AI 诊断（可选）

配置 `AEGIS_AI_BASE_URL` 与 `AEGIS_AI_MODEL` 后，失败、取消或中断的构建可以生成诊断：

- `POST /api/v1/builds/{id}/diagnosis` 生成或返回缓存，`{"refresh":true}` 强制重新生成；
- `GET /api/v1/builds/{id}/diagnosis` 只读缓存，未生成时 404；
- 结果包含摘要、可能原因、置信度、建议和日志锚点；锚点只引用真实日志事件。

provider 只收到构建元数据和已脱敏的日志尾部，不收到构建命令、环境变量或项目凭据。诊断只是建议，不改变构建状态。未配置 provider 时两个路由返回 503，功能完全关闭。`AEGIS_AI_TIMEOUT` 默认 30s，`AEGIS_AI_MAX_INPUT_BYTES` 默认 65536；两者都在启动时校验。

项目的自动化策略另有 `aiMode`：

- `off`（默认）：不调用模型，行为与引入 AI 前一致。
- `advisory`：创建/回滚部署时生成一次风险评估并存到 `deployments.ai_assessment`，部署详情返回 `aiAssessment`；评估失败只记录警告，不阻断。
- `gate`：同上，但 `riskLevel=high` 返回 400 `ai_gate_blocked` 并拒绝部署；模型不可用返回 503，fail-closed，不放行。

策略写接口的 `aiMode` 可选（旧客户端省略时为 `off`），取值只能是 `off`/`advisory`/`gate`。

## 主机管理（Phase 1 + Phase 2 命令通道）

主机管理第一阶段交付「可注册、可心跳、只读可见」的最小闭环；第二阶段增加管理员下发白名单动作、Agent 执行并回报结果。

- **模型**：schema v29 新增 `hosts`、`host_enrollment_tokens`、`host_agents`、`host_commands`。主机按租户隔离；`hosts.metrics` / `hosts.inventory` 是 Agent 上报的有界 JSON 快照（分别 ≤64 KiB / 128 KiB，只存对象，不含凭据）。
- **注册**：管理员 `POST /api/v1/hosts/enrollment-tokens` 生成一次性令牌（默认 1h，可选 60–86400s），只返回一次；Agent 用 `POST /api/v1/agent/enroll` 换取每主机 Bearer token，平台只存 SHA-256 哈希。令牌重放返回 401。
- **心跳**：`POST /api/v1/agent/heartbeat` 使用 Agent Bearer token，上报 Agent 版本、指标与清单，并领取待执行命令。90 秒内收到心跳视为在线。
- **命令通道**：管理员 `POST /api/v1/hosts/{id}/commands` 下发白名单动作；`GET /api/v1/hosts/{id}/commands` 查看状态与结果。服务端和 Agent 双重校验同一份 `internal/hostcommand` 类型化 payload，不接受 shell 字符串、未知字段或选项注入；命令默认 5 分钟过期。
- **已支持动作**：`service.list/start/stop/restart`、`process.list/kill`、`container.list/start/stop/restart/logs`。Linux 服务走 `systemctl` 固定参数；Windows 服务走 SCM API（需要 LocalSystem/管理员权限）；进程 kill 拒绝 PID 1/0 与 Agent 自身；Docker 通过固定参数的 `docker` CLI 执行（主机需安装 docker CLI）。
- **管理端**：`GET /api/v1/hosts`、`GET /api/v1/hosts/{id}`、`GET /api/v1/hosts/{id}/commands` 仅管理员可读；前端 `/hosts` 展示在线状态、系统/Agent 版本、CPU/内存与最后心跳，并可生成注册命令。
- **Agent**：`backend/cmd/agent` 同时支持 Linux/Windows 构建。Agent 只主动出站连接，不开放入站端口、不提供远程 shell；配置中只保存服务地址、主机 ID 与 Agent token，文件权限 0600。Linux 采集 CPU/内存/磁盘/负载/进程数，Windows 采集内存/磁盘，CPU 采集在后续阶段补齐。
- **已知边界**：Docker 依赖主机安装 CLI（后续切换到 Engine API）；Windows 服务控制需要管理员权限；主机详情页提供进程/服务/容器列表与受控动作（扩缩容不适用于主机容器）；systemd unit / Windows Service 安装脚本见 [deploy/agent](../deploy/agent/README.md)。

## Kubernetes 管理（Phase 3）

Phase 3 增加显式注册的 Kubernetes 集群管理，不引入 client-go，直接使用集群 REST API：

- **模型**：schema v30 的 `k8s_clusters` 保存 API Server、名称、状态和检查结果；Bearer token 与可选 CA bundle 用 AES-256-GCM 加密（AAD 绑定集群 id），任何读取接口都不返回凭据。写入需要 `AEGIS_SECRET_KEY`，未配置时写入返回 503。
- **注册**：管理员 `POST /api/v1/k8s/clusters`，API Server 必须是 https；仅回环地址允许 http 开发集群。创建前会调用 `GET /version` 验证连接与凭据，成功后记录 `lastCheckOk`。
- **只读**：`GET /api/v1/k8s/clusters`、集群详情、`/check`、namespace、Deployment/StatefulSet/DaemonSet、Pod 列表。Pod 日志通过 `GET .../pods/{pod}/logs?tailLines=10..1000` 读取，最多保留 64 KiB。
- **受控动作**：Deployment/StatefulSet 扩缩容（`replicas` 0–1000）、Deployment/StatefulSet/DaemonSet 滚动重启（仅 patch `kubectl.kubernetes.io/restartedAt` 注解）。**没有**任意 manifest apply、kubectl、exec 或文件操作。
- **授权与审计**：所有 K8s 路由仅管理员可用；集群创建/删除/检查、扩缩容、重启、日志读取写 `auth_audit`，detail 只记录集群/namespace/workload/pod 名称与参数，不记录 token、CA 或日志正文。
- **已知边界**：前端 `/k8s` 集群列表与详情页已接入（注册、检查、namespace/工作负载/Pod 列表、扩缩容、滚动重启、Pod 日志）；集群 CA 轮换需要删除后重新注册；UPSTREAM 403/不可达分别映射为 502 `k8s_forbidden` / `k8s_unavailable`。

## 架构

- `cmd/server`：配置、连接池、迁移、HTTP 服务与 worker 生命周期。
- `cmd/tenant`：租户运维命令（create/create-admin/list/disable/enable），只依赖 `AEGIS_DATABASE_URL`。
- `cmd/rekey`：部署凭据重加密，默认 dry run，`-apply` 才写。
- `cmd/artifact-gc`：产物保留期清理，默认 dry run。
- `internal/*`：业务模块按 Repository/Service 分层，通过 `context.Context` 传递请求上下文，审计与状态变更同事务提交。

本地双副本栈见 [compose.yaml](../compose.yaml) 与 [部署说明](../deploy/README.md)。应用副本可横向扩展，数据库、Redis 与入口网关的高可用需另行部署。
