# AegisFlow Go 后端

Go 1.27（构建、CI 与镜像使用 1.27 线最新补丁；`go.mod` 最低要求 1.26），Gin 1.12 + slog，PostgreSQL（pgx）+ Redis 共享限流，多应用实例部署，bcrypt，HS256 JWT。浏览器鉴权采用短期 Bearer access token + HttpOnly refresh Cookie；推荐前后端通过**同源代理**部署。项目注册表、最小构建闭环（触发、列表、详情、取消、游标日志）、构建产物（成功构建收集、认证下载、项目 `artifactPaths` 配置、保留期 GC CLI 与签名分发下载）、按项目/分支的构建缓存（restore/save、`cachePaths` 配置、默认关闭、失败不影响构建）、部署目标、部署任务（可选关联构建产物快照）、部署审批与审批 Webhook 通知、审查中心（门禁式变更审查的请求/决策/取消、编号与审计、签名外部结果回写与审查事件通知）、安全扫描（外部工具签名回写结果登记、按项目可见性查询）、攻击防御事件（外部检测工具签名回写、admin 查询与确认+审计）、知识库、独立密钥管理、项目自动化策略与审计 CSV 导出、OIDC 单点登录（真实授权码 + PKCE，可选自动开通 member）、LDAP 目录认证（真实 bind，可选自动开通 member 与目录组→租户角色映射，默认关闭）已实现；多租户基础（`tenants` 表、用户/会话/JWT/审计的租户归属、默认租户与 `AEGIS_DEFAULT_TENANT_SLUG`）与**业务数据全量租户隔离 + 租户运维 CLI**（阶段 F2：14 张业务表 tenant_id；全部查询按租户过滤、跨租户一律 404；唯一约束租户化；入站证据按资源归属；worker/outbox 携带租户；`cmd/tenant` 开通/列出租户与管理员）已交付。阶段 F3 交付租户前端与双租户验收：登录/刷新/`/auth/me` 以及用户列表与创建返回的 User 统一带 `tenant:{id,slug,name}`；登录页在 `tenant_required` 时展开「工作空间标识」输入（支持 `?tenant=<slug>` 预填、格式校验、保留已填账号密码），顶栏展示当前工作空间名称（title 提示 slug）；E2E 用真实 `cmd/tenant` CLI 开通第二租户，验收跨租户项目列表/深链/API/审计隔离与同标识登录提示。批次 G2 交付**部署级平台管理员**（schema v20 `auth_users.is_platform_admin`、bootstrap 开关、`cmd/tenant promote-platform/demote-platform`）与**平台控制台**（`/api/v1/platform/tenants` 跨租户列表/创建租户+首位管理员/更新状态，platform admin only，前端 `/platform/tenants` 页面）以及 `/t/{tenantSlug}` 租户路径深链；子域路由、租户切换、每租户品牌、租户配额与计费仍未开始。完整接口契约见 [openapi.yaml](openapi.yaml)。

## 本地启动（PowerShell）

在 backend 目录执行：

```powershell
go mod download
# 先创建独立数据库并启动 Redis；生产 URL 启用 TLS，凭据按 URL 编码。
$env:AEGIS_DATABASE_URL = 'postgres://aegis:CHANGE_ME@127.0.0.1:5432/aegisflow?sslmode=disable'
$env:AEGIS_REDIS_URL = 'redis://127.0.0.1:6379/0'
$env:AEGIS_REDIS_NAMESPACE = 'aegisflow'
$keyBytes = New-Object byte[] 48
$rng = [Security.Cryptography.RandomNumberGenerator]::Create()
$rng.GetBytes($keyBytes)
$rng.Dispose()
$env:AEGIS_JWT_SECRET = [Convert]::ToBase64String($keyBytes)
$env:AEGIS_BOOTSTRAP_USERNAME = 'admin'
# 密码为 12–72 UTF-8 字节，避免写入脚本或提交 Git。
$credential = Get-Credential -UserName 'admin' -Message '设置首次管理员密码'
$env:AEGIS_BOOTSTRAP_PASSWORD = $credential.GetNetworkCredential().Password
$env:AEGIS_ALLOWED_ORIGINS = 'http://localhost:5173'
$env:AEGIS_COOKIE_SECURE = 'false' # 本地 HTTP；生产 HTTPS 必须 true
# 后端仅读取环境变量，不自动加载 .env 文件。
go run ./cmd/server
```

默认监听 http://127.0.0.1:8080。PostgreSQL 数据库须预先创建，服务自动执行版本化表迁移；advisory 事务锁保证多实例并发启动安全。首次空库原子创建一位管理员；已有用户时不覆盖。迁移 v18 创建 `tenants` 并 seed 一个固定 id 的默认租户；启动时按 `AEGIS_DEFAULT_TENANT_SLUG` 保证该租户存在（首次可原子重命名 seed slug），仍不存在则拒绝启动。迁移 v19（阶段 F2）为全部业务表回填默认租户并加 `tenant_id` NOT NULL 外键、把唯一约束租户化、重建租户优先的列表索引；租户开通走 `cmd/tenant`，不再有第二租户入口与业务隔离之间的时间窗。迁移 v20（批次 G2）为 `auth_users` 增加 `is_platform_admin BOOLEAN NOT NULL DEFAULT false`（纯加法，既有账号保持 false、不隐式提权）与 `(tenant_id) WHERE is_platform_admin` 部分索引。第 1 次启动时可用 `AEGIS_BOOTSTRAP_PLATFORM_ADMIN=true` 把 bootstrap 管理员设为平台管理员（只在真正插入首位账号时生效）；已有部署改用 `cmd/tenant promote-platform`。初始化后移除 bootstrap 环境变量。迁移 v21–v26（批次 H1–H4 + 安全修复 FIX-A + 批次 2）都是**纯加法迁移**：新增项目私有仓库凭据表（v21）、多阶段构建配置/快照表（v22）、构建产物与项目产物 glob 表（v23）、`deployments` 的产物关联列（v24：可空 `artifact_id` 外键 `ON DELETE SET NULL` + `artifact_name/path/size/sha256` 快照列 + 部分索引）、`project_repo_credentials.repo_url`（v25：`TEXT NOT NULL DEFAULT ''` 并从 `projects.repo_url` 回填，把凭据绑定到保存时的仓库地址）与项目构建缓存 glob 表 `project_cache_paths`（v26）。增强批次 3 与增强批次 6（发布流程/HA 监控）**不新增迁移**，schema 仍为 v26。既有部署行的产物快照为空、响应为 `artifact:null`，已存凭据升级后获得 URL 绑定（项目 URL 为空/非 http(s) 的历史行回填空串，worker 对空绑定 fail-closed），可按「滚动升级」逐副本替换。JWT 密钥至少 32 字节，所有实例必须使用同一密钥、issuer/audience、Cookie 与来源配置；通过部署密钥管理保存并保持一致，重启无需粘性会话。

环境配置见 [.env.example](.env.example)。AEGIS_DATABASE_URL 和 AEGIS_REDIS_URL 均必填，无 SQLite/进程内限流自动回退；旧 AEGIS_DATABASE_PATH 会使启动失败。每个实例默认最多 20 个数据库连接、空闲 5 个，可通过 AEGIS_DB_MAX_OPEN/IDLE 调整，连接总数需按副本数控制。**AEGIS_ACCESS_TTL** 是 access token 有效期（默认 15m，必须不超过 1h 且短于 AEGIS_REFRESH_TTL）；**AEGIS_REFRESH_TTL** 是会话绝对期限（默认 720h，refresh 轮换保留原绝对期限、不延长）；AEGIS_BUILD_TIMEOUT 是单次构建（含全部阶段）的执行上限（默认 10m，最大 24h）；**AEGIS_BUILD_WORKERS** 是持 worker 租约的副本内并发执行的构建数（默认 1，范围 1–16；1 保持原有串行行为，0/负数/超过 16/非数字启动失败；租约与部署级单副本语义不变，资源预算与调优见下文「并行构建」与 [部署说明](../deploy/README.md)「构建容量与并发调优」）；AEGIS_LOGIN_RATE_LIMIT 是每 IP 每分钟的登录配额（默认 10，取值 1-1000，仅供测试环境在单地址多账号时放宽）；**AEGIS_DEFAULT_TENANT_SLUG** 是部署默认租户的 slug（默认 `default`，1–32 个小写字母、数字和中间短横线，不可首尾为短横线；首次启动且只有 seed 租户时原子改名，之后配置值必须已存在，否则启动失败）；**AEGIS_BOOTSTRAP_PLATFORM_ADMIN** 默认 `false`，只接受 `true/false`，为 `true` 时把首次 bootstrap 插入的管理员设为平台管理员（`is_platform_admin`，可访问 `/api/v1/platform/*`；只在真正插入首位账号时生效，已有管理员不会被隐式提权），该开关要求同时配置 bootstrap 用户名/密码，否则启动失败，已有部署改用 `cmd/tenant promote-platform/demote-platform`；AEGIS_AUDIT_RETENTION 是审计保留窗口（默认 `0` 永久保留；取值 24h–8760h 时每小时清理更早的审计行）。**AEGIS_OIDC_ISSUER** 是 OIDC issuer（https，测试允许 loopback http；无 userinfo/query/fragment；未设置则单点登录完全关闭，且只设置其他 `AEGIS_OIDC_*` 会启动失败）；启用时 **AEGIS_OIDC_CLIENT_ID** 与 **AEGIS_OIDC_REDIRECT_URL**（本服务 callback 的绝对 URL，同样遵守 https/loopback 规则）必填，**AEGIS_OIDC_CLIENT_SECRET** 可选（配置即 `client_secret_post` 保密客户端，不配置为 public client PKCE），**AEGIS_OIDC_SCOPES** 默认 `openid profile email`（必须含 `openid`），**AEGIS_OIDC_AUTO_PROVISION** 默认 false（true 时首次登录只自动创建 member，永不 admin），**AEGIS_OIDC_LABEL** 默认 `企业单点登录`，**AEGIS_OIDC_DISCOVERY_TIMEOUT** 默认 5s、上限 30s。启用时启动会先拉取 `{issuer}/.well-known/openid-configuration` 并校验 issuer 与端点（discovery/JWKS/token 响应上限 256 KiB，不跟随 3xx），失败拒绝启动。**AEGIS_SECRET_KEY** 是部署目标凭据、独立密钥库与项目私有仓库凭据共用的 AES-256-GCM 密钥（base64 恰好 32 字节；留空表示禁用凭据存储，无凭据目标仍可用，写入凭据返回 400/503）；**AEGIS_SECRET_KEY_PREVIOUS** 是轮换期间只用于解密旧密文的退役密钥（同样 base64 32 字节，必须与当前钥不同，且不能单独配置；写入永远用当前钥）；**AEGIS_DEPLOY_CHECK_TIMEOUT** 是单次部署目标连通性探测的上限（默认 5s，最大 1m）；**AEGIS_DEPLOY_TIMEOUT** 是单次部署执行的上限（默认 10m，最大 1h）；**AEGIS_DEPLOY_HEALTH_ATTEMPTS** 是部署端点返回 2xx 后对目标健康路径的复查次数（默认 3，0 关闭，最大 20），**AEGIS_DEPLOY_HEALTH_INTERVAL** 是两次复查的间隔（默认 2s，1s–1m）。**AEGIS_BUILD_SANDBOX** 选择构建执行方式：`none`（默认，开发用）以服务账号执行并在启动时打印警告；`container` 为每个构建启动一次性容器，配合 `AEGIS_BUILD_IMAGE`（默认 `alpine:3.20`）、`AEGIS_BUILD_CPU`（默认 2）、`AEGIS_BUILD_MEMORY`（默认 2g）、`AEGIS_BUILD_PIDS`（默认 512）使用，启动时探测容器运行时，不可用即拒绝启动；`user` 在 Linux 上通过 `setpriv` 降权到 `AEGIS_BUILD_USER` 指定的专用账号，服务必须以 root 启动，否则启动失败（Windows 不支持该模式）。**AEGIS_BUILD_DISK**（默认 2g，范围 16MiB–1TiB）限制单次构建的工作区大小；**AEGIS_BUILD_CLONE**（默认 false）开启仓库 clone，**AEGIS_BUILD_ALLOW_LOCAL_REPO**（默认 false）额外允许 `file:///` 与绝对本地路径。数据库和 Redis 应使用隔离网络、访问控制、TLS 与备份保护。

**出站 TLS（批次 G3）**：服务作为客户端发起的全部 TLS 连接共用一份启动时构建、之后只读的配置——部署目标探测与部署 POST、审批/审查 Webhook、OIDC discovery/JWKS/token、LDAP LDAPS/StartTLS。**AEGIS_TLS_CA_FILE** 是可选 PEM CA bundle 路径，启动时读取（≤1 MiB、至少一张证书）并追加到系统根证书池；文件不存在/为空/非 PEM/含非法证书/超限会使启动失败，错误信息不含文件内容。**AEGIS_TLS_INSECURE_SKIP_VERIFY** 默认 `false`，只接受 true/false；`true` 时跳过所有出站证书校验并打 WARN，仅用于调试/内网自签兜底，生产不建议使用。**AEGIS_TLS_MIN_VERSION** 默认 `1.2`，只允许 `1.2`/`1.3`。三者对上述所有出站客户端一致生效；不覆盖入站 HTTPS 服务端（反向代理职责）与构建 `git clone`（git 自身配置）。私有 CA 的部署方式、证书链顺序与轮换建议见 [部署说明](../deploy/README.md)「出站 TLS 与私有 CA」。未配置时行为与之前完全一致（系统根证书、校验开启、TLS 1.2 下限）。

租户运维命令 `cmd/tenant` 复用既有连接配置：只需要 `AEGIS_DATABASE_URL`（与 server 相同；数据库须先由 server 完成迁移），不需要 Redis、JWT 等运行配置。命令失败以非 0 退出并给出明确原因：

```powershell
# 开通租户；可选同时创建首位 admin。未给密码时生成 24 字节随机口令，仅在 stdout 显示一次。
go run ./cmd/tenant create --slug acme --name 'Acme Corp' [--admin-email ops@acme.example] [--admin-password <password>]
# 在既有租户创建 admin（用户名由 email local part 派生，冲突自动加 -2/-3… 后缀）
go run ./cmd/tenant create-admin --tenant acme --email dev@acme.example [--password <password>]
# 列出 id/slug/name/status/用户数/平台管理员标记/创建时间（不含任何凭据）
go run ./cmd/tenant list
# 暂停/恢复租户（suspended 期间登录、刷新与既有 access token 均被拒绝）
go run ./cmd/tenant disable --tenant acme
go run ./cmd/tenant enable --tenant acme
# 部署级平台管理员（可访问 /api/v1/platform/* 平台控制台）：按租户内 email 定位；
# 省略 --tenant 时若 email 命中多个租户会报歧义并列出候选 slug。输出不含邮箱/密码。
go run ./cmd/tenant promote-platform --email ops@acme.example [--tenant acme]
go run ./cmd/tenant demote-platform --email ops@acme.example [--tenant acme]
```

生成的初始口令只打印一次，不写日志、不写审计明文；`--password`/`--admin-password` 会出现在进程列表与 shell 历史中，应优先使用生成口令或由密钥注入工具传入。CLI 与 HTTP 用户接口共用同一套校验、bcrypt 哈希、租户内唯一约束与审计写入（审计 actor 记为 `tenant-cli` 系统标签，只写用户名）。G2 起 `create`/`create-admin` 会保存管理员 email（租户内唯一；同一 email 第二次创建时账号仍创建但不关联该 email），因为 `promote-platform`/`demote-platform` 按租户内 email 定位账号；**G2 之前的存量账号（含 bootstrap 管理员）没有 email，需先创建带 email 的运维管理员再 promote**。E2E（阶段 F3）用 Node `child_process` 以 `cwd=backend` 执行真实 `go run ./cmd/tenant` 开通第二租户：`tests/e2e/tenantCli.ts` 把 `AEGIS_E2E_DATABASE_URL` 映射为 CLI 需要的 `AEGIS_DATABASE_URL`、只从 stdout 捕获一次性口令，并继承 Go 缓存/代理环境；因此本地与 CI 跑 E2E 需要 Go 工具链，且数据库已由后端 webServer 完成迁移。

## 构建版本与发布产物

发布版本以仓库根目录 `VERSION` 为唯一来源（发布 PR 手动 bump），完整发布流程、产物清单与回滚
见 [RELEASING.md](../RELEASING.md) 与根 [CHANGELOG.md](../CHANGELOG.md)。正式构建通过 `-ldflags`
注入版本，`GET /version` 与三个命令的 `-version` 报告同一组值；不注入时如实报告开发默认值
（`0.0.0-dev`/`unknown`/`unknown`），服务启动日志也会打印该组值。

```powershell
# 版本注入（PowerShell 5.1+；不连接数据库，-version 只打印并退出）
$commit = (git rev-parse HEAD).Trim()
$date = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$ldflags = "-X main.version=1.0.0 -X main.commit=$commit -X main.date=$date"
go build -trimpath -ldflags $ldflags -o server.exe ./cmd/server
.\server.exe -version        # aegisflow-server 1.0.0 (commit <sha>, built <UTC>)
go build -trimpath -ldflags $ldflags -o tenant.exe ./cmd/tenant
go build -trimpath -ldflags $ldflags -o artifact-gc.exe ./cmd/artifact-gc
.\tenant.exe -version
.\artifact-gc.exe -version
```

release workflow 用同一组 ldflags 交叉编译 `linux/amd64`、`linux/arm64`、`windows/amd64` 的
server/tenant/artifact-gc（`CGO_ENABLED=0`，与生产镜像一致），打包前端 zip 并生成
`SHA256SUMS`；容器镜像用 `--build-arg VERSION/COMMIT/DATE` 注入（见 [Dockerfile](Dockerfile)
注释与 [部署说明](../deploy/README.md)「发布产物与版本化部署」）。`/version` 是只读构建身份，
不改变任何 `/api/v1` 契约；OpenAPI 中登记为 `Health` 分组的公开操作。

## 推荐部署：同源代理

浏览器只访问前端源，例如本地 `http://localhost:5173` 或生产 `https://aegis.example.com`，所有 `/api` 请求代理到后端。前端始终用相对 `/api/v1/...`，不要在浏览器中混用 localhost 与 127.0.0.1，也不要把生产 API 部署到不同站点再依赖跨站 Cookie。

本地 Vite 配置示例（供前端维护者使用；本次后端实现不会修改前端配置）：

```ts
server: {
  proxy: {
    '/api': { target: 'http://127.0.0.1:8080', changeOrigin: false },
  },
}
```

必须保留浏览器原始 `Origin`，且将**浏览器看到的前端源**加入 `AEGIS_ALLOWED_ORIGINS`。允许列表使用逗号分隔、精确匹配 scheme/host/port、无路径/尾斜杠/通配符。默认只允许 `http://localhost:5173`；使用 `http://127.0.0.1:5173` 需显式增加。同源请求仍必须带 Origin，代理不得删除或伪造它。

生产在 TLS 反向代理后运行，后端绑定回环或受控内部网络；**显式设 `AEGIS_COOKIE_SECURE=true`**。本地默认 false，服务不会根据 X-Forwarded-Proto、Host 等可伪造头推断 Secure，也没有隐含的“生产环境检测”。代理需要透传 Cookie/Set-Cookie/Origin，不能缓存 auth 响应。请勿用明文 HTTP 传输账号和令牌。完整的入口代理、证书与 SSE 超时示例见 [deploy/nginx-tls.example.conf](../deploy/nginx-tls.example.conf)，运维步骤（TLS、备份恢复、滚动升级）见 [部署说明](../deploy/README.md)。

`SameSite=Strict` 拒绝跨站发送 Cookie；即使配置允许某源，`Sec-Fetch-Site: cross-site` 仍拒绝。CORS 仅兼容受控同站/调试源，不是跨站部署方案。Gin 默认不信任转发地址；AEGIS_TRUSTED_PROXIES 可配置实际入口代理的精确 CIDR，只在来自可信代理时解析 X-Forwarded-For，忽略 X-Real-IP。代理必须覆盖客户端传入的转发头，不可开放所有地址。登录使用 Redis Lua 原子共享限流，每 IP 固定一分钟最多 10 次（AEGIS_LOGIN_RATE_LIMIT 可调），所有副本共享同一 AEGIS_REDIS_NAMESPACE；Redis 故障登录返回 503，不回退本地计数。

## HTTP 契约

成功：`{"data": ..., "requestId":"..."}`；失败：`{"error":{"code":"unauthorized","message":"..."},"requestId":"..."}`。所有响应有 `X-Request-ID`、`Cache-Control: no-store`。写请求需要 `Content-Type: application/json`，单个 JSON 对象，拒绝未知字段、null 字段、额外 JSON、数组、非对象和超过 16 KiB 的正文。

| 方法 | 路径 | 请求与权限 | 成功 data |
| --- | --- | --- | --- |
| GET | /healthz | 无鉴权 | `{status:"ok"}` |
| GET | /readyz | 无鉴权，PostgreSQL + Redis 检查（结果缓存 1s） | `{status:"ready"}` |
| GET | /version | 无鉴权，公开端点（位于 `/api/v1` 之外，不要求 Bearer/会话） | `{version,commit,date}`：发布构建由 `-ldflags` 注入；本地未注入的构建为 `0.0.0-dev`/`unknown`/`unknown`。只含这三个构建字段，不含环境变量、路径或凭据 |
| POST | /api/v1/auth/login | `{username,password,remember?:boolean,tenantSlug?:string}`；Origin 必需；未提供 `tenantSlug` 时用户名须跨租户唯一，同名返回 400 `tenant_required` | `{user（含 tenant{id,slug,name}）,accessToken,expiresIn}` |
| POST | /api/v1/auth/refresh | **`{}`** + Cookie；Origin 必需 | `{user（含 tenant{id,slug,name}）,accessToken,expiresIn}` |
| POST | /api/v1/auth/logout | **`{}`** + Cookie（可缺省）；Origin 必需 | `{loggedOut:true}` |
| GET | /api/v1/auth/oidc/config | 无鉴权（公开探针） | `{enabled,label}`；未配置时 `enabled=false,label=""`，不泄露 issuer/client id |
| GET | /api/v1/auth/oidc/start | 无鉴权；`?redirectTo=`（仅站内相对路径，否则回退 `/`）；计入共享登录限流 | 302 到授权端点（PKCE S256 + state + nonce），设置一次性 `aegis_oidc_state` Cookie（HttpOnly、SameSite=Lax、Path=/api/v1/auth/oidc、Max-Age=600）；未配置 503，限流 429/503 |
| GET | /api/v1/auth/oidc/callback | 无鉴权；`?code=&state=` + state Cookie；计入共享登录限流 | 成功 302 到站内 redirectTo 并设置既有 refresh Cookie（会话 Cookie）；失败 302 `/login?sso_error=<state_expired\|token_exchange_failed\|invalid_token\|email_unverified\|account_not_found\|account_disabled\|server_error>`，不泄露 IdP 原文；未配置 503 |
| GET | /api/v1/auth/ldap/config | 无鉴权（公开探针） | `{enabled,label}`；未配置时 `enabled=false,label=""`，不泄露目录 URL/BaseDN/过滤器 |
| POST | /api/v1/auth/ldap/login | 无鉴权但 Origin 必需，计入共享登录限流（fail-closed）；严格 JSON `{username,password,tenantSlug?}` | `{user（含 tenant{id,slug,name} 与同步后的 role）,accessToken,expiresIn}` + refresh Cookie（非持久会话）；未配置 503（`ldap is not configured`）；目录不可达/超时/服务 bind 失败 503 `dependencies_unavailable`（通用消息）；凭证错误与目录歧义统一 401；无本地账号/未知租户 403 `account_not_found`；账号禁用 403 `account_disabled`；跨租户歧义 400 `tenant_required`；开启组映射时返回/写入同步后的 admin/viewer/member（最后管理员保护触发时保持 admin 并告警审计） |
| GET | /api/v1/auth/me | `Authorization: Bearer <accessToken>` | User（含 `tenant{id,slug,name}`） |
| POST | /api/v1/auth/password | Bearer；`{currentPassword,newPassword}`；Origin 必需 | `{changed:true}`，撤销其他会话 |
| GET | /api/v1/auth/sessions | Bearer | SessionInfo[]（标记当前会话，不含令牌） |
| DELETE | /api/v1/auth/sessions | Bearer | `{revoked:N}`（撤销除当前外全部） |
| DELETE | /api/v1/auth/sessions/{id} | Bearer，仅自己的会话；未知 404 | `{revoked:true}` |
| GET | /api/v1/users | Bearer + admin；`?limit=&offset=`（1-100，默认 20） | `{items,total,limit,offset}` |
| POST | /api/v1/users | Bearer + admin；`{username,password,displayName?,role}` | User，201 |
| PATCH | /api/v1/users/{id} | Bearer + admin；`{role?,disabled?}` 至少一项 | `{updated:true}` |
| POST | /api/v1/users/{id}/password-reset | Bearer + admin；`{password}` | `{reset:true}`，撤销目标全部会话 |
| GET | /api/v1/platform/tenants | **平台管理员** Bearer；`?limit=&offset=&status=active\|suspended` | `{items,total,limit,offset}`：部署内全部租户（跨租户），每项 `{id,slug,name,status,userCount,projectCount,createdAt,updatedAt}`，按 createdAt/id 稳定排序；非平台管理员 403 |
| POST | /api/v1/platform/tenants | **平台管理员** Bearer；`{slug,name,adminEmail,adminPassword}` | `{tenant,admin:{id,username,email}}`，201；租户与首位 admin 原子创建、失败整体回滚；绝不返回密码；slug 冲突 409 |
| PATCH | /api/v1/platform/tenants/{tenantId} | **平台管理员** Bearer；`{name?,status?}` 至少一项 | PlatformTenant；禁止停用自己所属租户（409 `self_suspend_forbidden`）；停用即时使该租户登录/refresh/既有 token 失效；未知 id 404 |
| GET | /api/v1/audit | Bearer + admin；`?limit=&offset=` | `{items,total,limit,offset}`，最新在前 |
| GET | /api/v1/audit/export.csv | Bearer + admin；与审计列表相同的 `action`/`objectType`/`result`/`actor`/`from`/`to` 筛选 | `text/csv; charset=utf-8`（RFC 4180，表头 `id,createdAt,action,objectType,objectId,result,actor,detail`，createdAt 为 RFC3339 UTC）；最多 10000 行，超出时响应头 `X-Audit-Truncated: true`；无匹配也返回表头行；不含凭据/令牌/请求正文 |
| GET | /api/v1/projects | Bearer（所有角色）；`?limit=&offset=&status=active\|archived` | `{items,total,limit,offset}`，按名称排序，仅列调用者可见项目 |
| POST | /api/v1/projects | Bearer + admin/member；`{name,description?,repoUrl?,defaultBranch?,buildCommand?,stages?,artifactPaths?,cachePaths?,visibility?}`（`stages` 0–20 个 `{name,command}`，`artifactPaths`/`cachePaths` 各 0–10 个相对 glob） | Project，201；创建者自动成为 maintainer；服务端未配置产物存储时非空 `artifactPaths` 返回 400 `artifact_paths_disabled`，未配置缓存存储时非空 `cachePaths` 返回 400 `cache_paths_disabled` |
| GET | /api/v1/projects/{id} | Bearer（可见者） | Project（含按 position 排序的 `stages`、`artifactPaths` 与 `cachePaths`，空数组表示单命令模式 / 不收集产物 / 不使用构建缓存）；私有项目对非成员 404 |
| PATCH | /api/v1/projects/{id} | Bearer + admin/member；`{name?,description?,repoUrl?,defaultBranch?,buildCommand?,stages?,artifactPaths?,cachePaths?,visibility?,archived?}` 至少一项；`stages`/`artifactPaths`/`cachePaths` 非 null 时整体替换（`[]` 清空） | Project（含替换后的 `stages`/`artifactPaths`/`cachePaths`）；归档项目只接受恢复；不可见项目 404、字段校验失败 400；**`repoUrl` 实际变化时自动清除该项目已存私有仓库凭据**（`project.repo_credential.clear`，detail `reason=repo_url_changed`），之后需重新保存凭据 |
| POST | /api/v1/projects/{id}/builds | Bearer + admin/member；`{branch?}`；项目须活跃且配置了阶段或 buildCommand（两者都空则 400） | Build，201（queued，含 queued 阶段快照）；不可见项目 404 |
| GET | /api/v1/projects/{id}/members | Bearer（可见者） | ProjectMember[]，maintainer 在前 |
| POST | /api/v1/projects/{id}/members | Bearer + admin/member；`{userId,role}` | ProjectMember，201；重复成员 409，账号不存在 404 |
| PATCH | /api/v1/projects/{id}/members/{userId} | Bearer + admin/member；`{role}` | ProjectMember；无该成员 404 |
| DELETE | /api/v1/projects/{id}/members/{userId} | Bearer + admin/member | `{removed:true}`；创建者不可移除（400） |
| GET | /api/v1/projects/{id}/policy | Bearer（可见者） | ProjectPolicy；无策略行时返回默认值（requireReview=false、requiredScanVerdict=none、updatedBy 空、updatedAt=0）；不可见项目 404 |
| PUT | /api/v1/projects/{id}/policy | Bearer + 全局 admin 或项目 maintainer；严格 JSON `{requireReview,requiredScanVerdict}`（两者必填，`requiredScanVerdict ∈ none\|passed`） | ProjectPolicy（含 updatedBy/updatedAt）；不可见 404、可见但无权 403；upsert 与 `policy.update` 审计同事务 |
| GET | /api/v1/projects/{id}/repo-credential | Bearer（可见者） | RepoCredentialMetadata：`{configured,kind?,username?,updatedByUsername?,updatedAt?}`；未配置 `configured=false`；**任何响应都不含 token 或密文**；凭据与保存时的 repoUrl 绑定；不可见 404 |
| PUT | /api/v1/projects/{id}/repo-credential | Bearer + 全局 admin 或项目 maintainer；严格 JSON `{kind,username?,token}`（`kind=https_token`，username ≤256B 无控制字符，token 1–4096B 无控制字符；项目 repoUrl 必须是 https 或本机回环 http，且无内联凭据） | RepoCredentialMetadata（token 只写不读，AES-256-GCM 加密入库；schema v25 同时存绑定 URL）；项目不存在/不可见 404、可见但无权 403、非 https/非回环 http 仓库或 SSH kind 400；未配置 `AEGIS_SECRET_KEY` 503 `secrets are not configured`；upsert 与 `project.repo_credential.set` 审计同事务 |
| DELETE | /api/v1/projects/{id}/repo-credential | Bearer + 全局 admin 或项目 maintainer | `{cleared:true}`；幂等（无行也 200 且不重复审计）；不可见 404、可见但无权 403；未配置 `AEGIS_SECRET_KEY` 503；删除行与 `project.repo_credential.clear` 审计同事务；项目 PATCH 改变 repoUrl 时自动清除并审计 `reason=repo_url_changed` |
| GET | /api/v1/builds | Bearer（所有角色）；`?limit=&offset=&projectId=` | `{items,total,limit,offset}`，最新在前，仅含可见项目的构建；列表省略 `stages` |
| GET | /api/v1/builds/{id} | Bearer（可见者） | Build + 阶段快照 `stages:[{position,name,command,status,startedAt?,finishedAt?,exitCode?}]`；不可见项目的构建 404；schema v22 之前的构建省略 `stages` |
| GET | /api/v1/builds/{id}/logs | Bearer（可见者）；`?after=&limit=`（after 为事件 id 游标，limit 1-1000，默认 200） | `{items}`，按事件 id 升序（SSE 的回退通道）；不可见 404 |
| GET | /api/v1/builds/{id}/events | Bearer（所有角色）；`?after=` 或 `Last-Event-ID` 续传 | `text/event-stream`：`status` / `logs` / `done` 帧 + `: ping` 心跳 |
| POST | /api/v1/builds/{id}/cancel | Bearer + admin/member；**`{}`** | Build；重复取消幂等 200，终态构建 409 |
| POST | /api/v1/builds/{id}/retry | Bearer + admin/member；**`{}`** | 新 Build（201，queued，含阶段快照）；沿用原构建的分支、使用项目**当前**命令/阶段配置；排队/运行中的构建 409 |
| GET | /api/v1/builds/{id}/artifacts | Bearer（可见者） | `{items}`：`[{id,name,path,size,sha256,createdAt,downloadUrl}]`，按 `createdAt`/`id` 稳定排序，最多 100 条；不可见项目/跨租户 404；未配置产物存储时为空数组 |
| GET | /api/v1/builds/{id}/artifacts/{artifactId} | Bearer（可见者） | 流式下载已存储的产物：`application/octet-stream`、`Content-Disposition: attachment; filename="<安全文件名>"`、`Content-Length`、`ETag: "<sha256>"`、`Cache-Control: private, no-store`；行存在但文件被清理 404；文件长度与 DB 不符时按实际长度响应并记录不含路径的告警；不可见 404 |
| GET | /api/v1/artifacts/download | **签名令牌（无用户会话）**：query `buildId`、`artifactId`、`expires`（Unix 秒）、`signature`（`hex(HMAC-SHA256(AEGIS_ARTIFACT_DOWNLOAD_SECRET, buildId+"\n"+artifactId+"\n"+expires))`） | 流式下载目标产物（头与 Bearer 下载一致：`application/octet-stream`、ASCII 安全 `Content-Disposition`、`Content-Length`、`ETag: "<sha256>"`、`Cache-Control: private, no-store`）；缺参/签名错误/过期统一 401（同一消息）；未知产物或文件已清理 404；未配置 `AEGIS_ARTIFACT_DOWNLOAD_SECRET` 时 503 `dependencies_unavailable`；供部署目标机器拉取，token 在 TTL 内即授权 |
| GET | /api/v1/deployment-targets/options | Bearer（所有已登录角色） | `{items}`，启用中目标的只读投影（id/name/environment/endpoint） |
| GET | /api/v1/deployment-targets | Bearer + admin；`?limit=&offset=` | `{items,total,limit,offset}`，按名称排序 |
| POST | /api/v1/deployment-targets | Bearer + admin；`{name,endpoint,kind?,environment?,healthPath?,deployPath?,secret?,status?}` | DeploymentTarget，201；名称重复 409 |
| GET | /api/v1/deployment-targets/{id} | Bearer + admin | DeploymentTarget |
| PATCH | /api/v1/deployment-targets/{id} | Bearer + admin；至少一字段；`secret` 省略保留、空串清除、非空替换 | DeploymentTarget；重名 409 |
| DELETE | /api/v1/deployment-targets/{id} | Bearer + admin | `{removed:true}`；被部署历史引用 409 |
| POST | /api/v1/deployment-targets/{id}/check | Bearer + admin；**`{}`** | DeploymentTargetCheck（探测结果同时落库并写审计） |
| GET | /api/v1/projects/{id}/deployments | Bearer（可见者）；`?limit=&offset=&status=` | 部署分页，最新在前；不可见项目 404 |
| POST | /api/v1/projects/{id}/deployments | Bearer + 项目写权限（admin，或可写项目的 member）；`{targetId,version,buildId?,artifactId?,reviewId?}` | Deployment，201（含 `artifact` 快照，未关联为 `null`）；`queued`，命中审批环境为 `awaiting_approval`；`artifactId` 必须是同项目/同租户成功构建收集到的产物（不存在/跨项目/跨租户/构建未成功统一 400 `validation_failed`），只给产物时自动采用其构建作为 `buildId` 快照、两者同时给出必须一致；命中审查门禁环境或项目策略 requireReview 时缺 `reviewId`/审查未批准 400，项目策略要求最新扫描通过而最新扫描未通过 400；不可见 404 |
| GET | /api/v1/deployments | Bearer（所有角色）；`?limit=&offset=&projectId=&status=` | 部署分页，最新在前，仅含可见项目的部署 |
| GET | /api/v1/deployments/{id} | Bearer（可见者） | Deployment；不可见 404 |
| GET | /api/v1/deployments/{id}/events | Bearer（可见者）；`?after=&limit=`（after 为事件 id 游标，limit 1-1000，默认 200） | `{items}`，按事件 id 升序；不可见 404 |
| POST | /api/v1/deployments/{id}/cancel | Bearer + 项目写权限；**`{}`** | Deployment；重复取消幂等 200，终态 409 |
| POST | /api/v1/deployments/{id}/rollback | Bearer + 项目写权限；**`{reviewId?}`** | 新 Deployment，201（queued；命中审批环境为 awaiting_approval；源部署有产物快照时继承同一快照：产物行仍存在则带 id 并保留源 `buildId` 快照，产物行已清理则 id 为空、快照仍可读）；无更早成功 400，源非终态 409；与创建相同地叠加环境审查门禁与项目策略（审查/最新扫描） |
| GET | /api/v1/approvals | Bearer + admin；`?limit=&offset=&status=` | `{items,total,limit,offset}`，最新在前 |
| POST | /api/v1/approvals/{id}/approve | Bearer + admin；**`{}`** | Approval；重复批准幂等 200，冲突 409 |
| POST | /api/v1/approvals/{id}/reject | Bearer + admin；`{reason?}`（可选、trim、单行、≤512 字节） | Approval；重复拒绝幂等 200，冲突 409 |
| GET | /api/v1/projects/{id}/reviews | Bearer（可见者）；`?status=&limit=&offset=` | `{items,total,limit,offset}`，最新在前；不可见项目 404 |
| POST | /api/v1/projects/{id}/reviews | Bearer + 项目写权限（admin，或可写项目的 member）；`{subject,description?,version?,externalUrl?}` | Review，201（pending）；不可见 404 |
| GET | /api/v1/reviews | Bearer（所有角色）；`?limit=&offset=&projectId=&status=` | `{items,total,limit,offset}`，最新在前，仅含可见项目的审查；不可见 `projectId` 过滤返回空列表（与全局部署列表一致，不可枚举） |
| GET | /api/v1/reviews/{id} | Bearer（可见者） | Review；不可见 404 |
| POST | /api/v1/reviews/{id}/approve | Bearer + 全局 admin 或项目 maintainer；**`{reason?}`**（可选、trim、单行、≤512 字节） | Review；重复批准幂等 200，终态 409 |
| POST | /api/v1/reviews/{id}/reject | Bearer + 全局 admin 或项目 maintainer；**`{reason}`**（必填、trim、单行、≤512 字节） | Review；重复拒绝幂等 200，终态 409 |
| POST | /api/v1/reviews/{id}/cancel | Bearer + 发起人本人或 admin/maintainer；**`{}`** | Review；重复取消幂等 200，终态 409 |
| POST | /api/v1/reviews/{id}/external-results | **HMAC 签名（无会话）**：`X-AegisFlow-Timestamp` + `X-AegisFlow-Signature` + `X-AegisFlow-Delivery`，`Content-Type: application/json`，`{source,verdict,summary?,url?}` | ReviewExternalResult，201；重复 `deliveryId` 幂等 200 返回既有记录；签名/时间戳/头缺失 401；未知审查 404；未配置 `AEGIS_REVIEW_WEBHOOK_SECRET` 503 |
| GET | /api/v1/reviews/{id}/external-results | Bearer（可见者） | `{items}`，按 `receivedAt` 倒序最多 50 条；不可见 404 |
| GET | /api/v1/projects/{id}/scans | Bearer（可见者）；`?verdict=&limit=&offset=` | `{items,total,limit,offset}`，最新在前；不可见项目 404 |
| POST | /api/v1/projects/{id}/scans | **HMAC 签名（无会话）**：`X-AegisFlow-Timestamp` + `X-AegisFlow-Signature` + `X-AegisFlow-Delivery`，`Content-Type: application/json`，`{source,tool?,version?,verdict,summary?,reportUrl?}` | Scan，201；重复 `deliveryId` 幂等 200 返回既有记录；签名/时间戳/头缺失 401；未知项目 404；未配置 `AEGIS_INGEST_WEBHOOK_SECRET` 503 |
| GET | /api/v1/scans | Bearer（所有角色）；`?limit=&offset=&projectId=&verdict=` | `{items,total,limit,offset}`，最新在前，仅含可见项目的扫描；不可见 `projectId` 过滤返回空列表（不可枚举） |
| GET | /api/v1/scans/{id} | Bearer（可见者） | Scan（含 projectName）；不可见/不存在 404 |
| POST | /api/v1/security-events | **HMAC 签名（无会话）**：同上三个签名头，`{source,severity,eventType,summary,occurredAt?,detailsUrl?}` | SecurityEvent，201；重复 `deliveryId` 幂等 200；`occurredAt` 不得晚于 now+300s；未配置 `AEGIS_INGEST_WEBHOOK_SECRET` 503 |
| GET | /api/v1/security-events | Bearer + admin；`?severity=&status=&source=&limit=&offset=` | `{items,total,limit,offset}`，按 `occurredAt` 倒序；非 admin 403 |
| GET | /api/v1/security-events/{id} | Bearer + admin | SecurityEvent；不存在 404；非 admin 403 |
| POST | /api/v1/security-events/{id}/ack | Bearer + admin；**`{}`** | SecurityEvent；open→acknowledged，重复确认幂等 200 且不重复审计；不存在 404 |
| GET | /api/v1/knowledge | Bearer（所有已登录角色）；`?q=&limit=&offset=` | `{items,total,limit,offset}`，按 `updatedAt` 倒序；q 为标题 ILIKE 子串（`%`/`_` 转义），列表项不含 body |
| POST | /api/v1/knowledge | Bearer + admin；`{title,body,tags?}` | KnowledgeDocument，201；title 1–200B 单行、body ≤100KB（原样存储，不做富文本服务端渲染）、tags ≤200B 单行逗号分隔；同事务写 `knowledge.create` |
| GET | /api/v1/knowledge/{id} | Bearer（所有已登录角色） | KnowledgeDocument（含 body）；不存在 404 |
| PUT | /api/v1/knowledge/{id} | Bearer + admin；`{title,body,tags?}` | KnowledgeDocument；不存在 404；同事务写 `knowledge.update` |
| DELETE | /api/v1/knowledge/{id} | Bearer + admin | `{deleted:true}`；不存在 404；同事务写 `knowledge.delete` |
| GET | /api/v1/secrets | Bearer + admin；`?limit=&offset=` | `{items,total,limit,offset}`，按 createdAt 倒序；只返回元数据（id/name/createdBy/createdByName/createdAt/updatedAt），不含值或密文 |
| POST | /api/v1/secrets | Bearer + admin；`{name,value}` | SecretMetadata，201；name 1–128B 单行唯一（冲突 409），value 1–4096B 以 AES-256-GCM 加密后入库；未配置 `AEGIS_SECRET_KEY` 时 503 `secrets are not configured`；同事务写 `secret.create` |
| PUT | /api/v1/secrets/{id} | Bearer + admin；`{value}` | SecretMetadata（轮换，`key_version` +1）；不存在 404；未配置密钥 503；同事务写 `secret.update` |
| DELETE | /api/v1/secrets/{id} | Bearer + admin | `{deleted:true}`；不存在 404；同事务写 `secret.delete` |

**所有 auth POST（包括 login）强制恰好一个 Origin，且精确匹配允许列表**；缺失、不匹配、`null` 或跨站请求返回 `403 origin_denied`，在登录、轮换和退出之前拦截。非浏览器 curl/脚本也必须带该 Origin。其他请求如果携带 Origin 也须符合允许列表。全局拒绝 `Sec-Fetch-Site: cross-site`。允许来源响应包含 `Access-Control-Allow-Origin: <原始允许源>`、`Access-Control-Allow-Credentials: true`，`Vary: Origin, Sec-Fetch-Site`；OPTIONS 额外 Vary 请求方法与请求头，允许 `GET, POST, PATCH, DELETE, OPTIONS` 和 Authorization/Content-Type（覆盖全部 PATCH/DELETE 端点）。

### 项目可见性与成员（P1 + P2）

- `projects.visibility` 为 `public`（默认）或 `private`。全局 admin 永远可见；其他角色可见 public 项目，以及自己创建或被加入的项目（`project_members`）。
- 可见性在服务端逐请求解析：项目列表、项目详情、构建列表/详情/日志/SSE、成员列表、触发构建与改项目都带同一条可见性谓词。**不可见一律 404**（而非 403），避免用私有 id 枚举项目。
- **写权限叠加（P2）**：全局角色是上限（viewer 永不可写、admin 永远可写）；private 项目另外要求调用者是该项目 `maintainer`，否则 **403**（可见但无权）。public 项目保持「任意 member 可写」。判定集中在 `projects.AuthorizeWrite`，项目修改、归档、触发/取消/重试构建、成员增删改都复用它；构建侧在自己的事务里传入同一个 `*sql.Tx`。
- 成员变更与状态同事务写审计：`project.member_add` / `project.member_update` / `project.member_remove`（objectType `project`，detail 只写用户名与角色）。
- 创建者在同一事务内写入 maintainer 成员行，语义上是 owner：不能被移除（400）。成员目标是真实账号（不存在 404），重复添加 409。
- 迁移 v5 为存量项目补写创建者的 maintainer 行，并把 `visibility` 默认为 `public`，因此升级后行为不变。
- 已知的决策待确认点：public 项目的成员管理目前允许任意 admin/member（P1 行为），设计稿矩阵写作「member 仅成员列表」；若按后者收紧，只需调整 `AuthorizeWrite` 的一个分支。

### 构建执行（P3 第一批）

- 状态机六态：`queued → running → succeeded/failed/cancelled`，只有持有 worker 租约的实例在启动后把遗留的 `running` 统一转为 `interrupted`。`interrupted` 表示进程被打断而不是业务失败，需要重新触发。租约是 PostgreSQL 会话级 advisory lock（按 database + schema 隔离）：同一部署只有一个副本执行与恢复，其余副本待命并在下一重试周期接管；连接或进程消失时锁自动释放。持有人在执行期间每 5 秒（单次 3 秒超时）用租约专用连接探活，失败即记录告警、取消本次执行上下文并回到待命循环，避免锁已释放却继续领取、与接管副本并行。它保证"同一时刻只有一个副本执行 worker"；该副本内可并发执行多个构建（`AEGIS_BUILD_WORKERS`，默认 1 串行，见下节「并行构建」），并发不改变部署级租约语义。
- 触发时固化命令、分支、仓库地址（`repoUrl`）与触发人快照，构建号在每个项目内自增；之后修改项目不影响已触发的构建。命令在系统临时目录执行（Unix `sh -c`、Windows `cmd /c`），结束后删除目录。目录显式以 0700 创建；构建命令只获得显式白名单环境变量（`PATH`、`HOME`、`TMPDIR`/`TMP`/`TEMP`、`LANG` 等，Windows 另加 `SYSTEMROOT` 等系统变量），**不继承** `AEGIS_*` 服务凭据。
- 仓库 clone（`AEGIS_BUILD_CLONE=true` 且构建有 `repoUrl`）：开始时用 `git clone --depth 1 --single-branch --branch <构建分支>` 把仓库拉到 `repo/`，命令在该目录执行；clone 在宿主侧完成（容器模式容器无网络），并沿用同一执行身份（`user` 模式下即为构建账号）。公共仓库直接克隆；**私有仓库凭据（批次 H1）** 另见下节：项目保存 https_token 后，worker 仅在 repoUrl 为 http(s) 且**凭据绑定的 URL 与该构建快照 repoUrl 一致**（trim 精确相等）时通过进程环境注入一次性 `http.extraHeader`（`Authorization: Basic base64(username:token)`，username 为空用 `x-access-token`），命令行与日志都不含 token；不一致/绑定为空则构建 fail-closed（通用 system 错误，不发送任何带凭据请求）。含内联凭据的 URL（http/https）直接失败；`file:///` 与绝对路径仅在 `AEGIS_BUILD_ALLOW_LOCAL_REPO=true` 时允许；SSH（`git@`）仓库克隆本身可用，但本批不提供 SSH 私钥凭据。clone 失败写一条脱敏后的 `git clone failed: ...` system 日志并把构建置 `failed`（凭据加载/解密失败则写通用 `repository credential unavailable` 日志并失败，绝不静默重试无凭据克隆）。未开启 clone 时若项目配了 `repoUrl`，会显式记录"cloning is disabled"并在空工作区执行。
- 每个构建工作区受 `AEGIS_BUILD_DISK` 限制：worker 每 2 秒统计 `repo/` 与生成文件的大小，超限即取消构建（含容器）并写 system 日志置 `failed`。看门狗 fail-closed：遍历中出现任何错误（目录不可读、`stat`/`Info` 失败、条目在统计途中消失）都视为"无法确认上限"，同样立即取消构建、置 `failed`，并在 system 日志写明原因；不会把"读不到大小"当成"未超限"放行。这是尽力而为的看门狗，不是文件系统配额，正常统计时超限最多会越过上限一个轮询周期的写入量。
- worker 随服务进程启动；持有租约的副本用 `SELECT ... FOR UPDATE SKIP LOCKED` 领取任务，并按 `AEGIS_BUILD_WORKERS`（默认 1）在该副本内并发执行多个构建——每个执行协程独立领取/执行、互不共享工作区与日志 writer，租约仍是部署级单副本。`AEGIS_BUILD_TIMEOUT`（默认 10m，最大 24h，启动时经 config 接到 worker）到期、收到取消请求、服务退出或磁盘超限时终止整个进程树：Unix 使用独立进程组并对组发 `SIGKILL`，Windows 使用 `taskkill /PID <pid> /T /F`（失败回退 `Process.Kill`），并设置 10 秒 `WaitDelay` 兜底被继承的输出管道。取消通过 300ms 状态看门狗传播到正在运行的命令；看门狗读库失败只记录错误并在下个周期重试，不当作取消，终态写入失败同样记录错误日志。待命副本不领取、不恢复，只定期重试租约。批次 H2 起 `AEGIS_BUILD_TIMEOUT` 是**整次构建（所有阶段共享）**的预算：阶段之间也会检查截止时间，任一阶段吃满预算后构建以既有 `failed` + `build timed out` 语义结束。
- 日志按行写入 `build_log_events`，批量 500ms 落库；单行超过 4096 字节按 rune 边界截断并追加 `…[truncated]`，但读取继续到 EOF——单行超长不再丢失后续输出或让子进程卡在写满的管道上；单构建最多记录 5000 条事件，超限后追加一条 system 截断说明。读取有两条通道：`GET /builds/{id}/events` 的 SSE 推送（`status`/`logs`/`done` 帧，`Last-Event-ID` 或 `after` 续传，15s 心跳，终态后等日志静默 3s 再结束，单连接上限 10 分钟后发 `reconnect`，并发连接上限默认 64（超出时新流立即返回 503 `not_ready`），单帧写入有 10s 超时以隔离不读数据的慢客户端；服务关停时向活跃流发 `{"reason":"shutdown"}` 帧后立即返回，不阻塞优雅退出），以及保留的 `after` 游标轮询作为回退。SSE 由前端用 `fetch` 流式读取并携带 Bearer——`EventSource` 无法设置 Authorization 头，token 不放进 URL。
- 执行隔离由 `AEGIS_BUILD_SANDBOX` 决定。`container` 模式下每个构建是一个一次性容器：`--network none`、`--read-only` 根文件系统、`--cap-drop ALL`、`no-new-privileges`，只把构建目录挂到 `/workspace`，CPU/内存/进程数由 `--cpus`/`--memory`/`--pids-limit` 限制；在非 Windows 平台还以服务进程的 uid/gid 通过 `--user <uid>:<gid>` 运行（绑定挂载的 0700 工作区因此对容器可写，且容器内进程不是 root）；Windows（Docker Desktop）的宿主 uid 不映射进其 Linux VM，因此不添加该参数，隔离依赖 Docker Desktop 自身的文件共享与用户映射。超时、取消或服务退出时显式 `docker kill` 容器，避免留下孤儿进程。`user` 模式在 Linux 上把 clone 与命令都经 `setpriv` 降权到 `AEGIS_BUILD_USER`，工作区 chown 给该账号，启动时校验 root、账号存在、目标账号 uid 不为 0（root 不能作为构建账号）与 `setpriv` 可用，否则拒绝启动；Windows 不支持该模式。`none` 模式仍以服务账号执行，只用于开发。所有模式都只注入最小环境变量白名单，不继承 `AEGIS_*` 服务凭据。
- 输出脱敏已实现：所有落库行（stdout/stderr 与 system 生命周期行）在写入前经过同一套规则——`AEGIS_*=...`、`Bearer ...`、`Authorization: Basic <base64>`/`Basic <base64>`、任意 scheme 的内联凭据 URL（`postgres://`/`redis://`/`mysql://`、带 userinfo 的 `https://` 等，用户部分可省略）替换为 `[redacted]`；`ghp_`/`github_pat_`/`glpat-`/`AKIA`/`xox[baprs]-`/`sk-` 前缀、JWT、PEM 私钥头替换为对应的 `[redacted-*]` 标记。多行 PEM 私钥由跨行状态机处理：从 `-----BEGIN ... PRIVATE KEY-----`（RSA/EC/OPENSSH/普通）到匹配的 `-----END ... PRIVATE KEY-----` 之间的每一行（含首尾）都以 system 流写成 `[redacted]`，块内任意内容不落库；缺少 END 时该流后续行持续脱敏（fail closed）；stdout/stderr 各自维护块状态，块外正常输出不受影响。构建结束时追加一条 system 统计行（只记数量）。命中但无法确认移除的行整行丢弃并计数（fail closed）。自由文本口令仍不覆盖。
- 本批边界（仍不做）：构建缓存、跨副本并行/分布式构建 worker、每租户构建并发配额与优先级、阶段并行/依赖图、阶段级超时与失败重试策略、SSH 私钥/部署密钥凭据；构建产物已在批次 H3 交付（见下节，含无保留期/GC、无压缩/对象存储的边界）。`container` 与 `user` 模式已提供隔离和资源上限；`none` 模式仅用于开发。

### 并行构建（批次 B1）

- 定位与配置：`AEGIS_BUILD_WORKERS`（默认 1，范围 1–16，`0`/负数/大于 16/非数字启动失败）决定**持有构建 worker 租约的副本内**同时执行的构建数。默认 1 与升级前的串行行为完全一致；调大只提高单副本吞吐，部署级租约语义不变——同一时刻仍只有一个副本执行构建，其余副本待命接管。
- 并发模型：worker 在进程内启动 N 个执行协程，每个协程独立 `claimNext`（沿用 `FOR UPDATE SKIP LOCKED`）→ `execute` → 循环；队列为空时等待触发唤醒或 2 秒兜底轮询（任一构建触发会唤醒全部空闲协程），不空转。并发构建之间**不共享可变执行状态**：每个构建拥有独立临时工作区、`logWriter`（5000 条上限/4096 字节截断/跨行 PEM 脱敏状态均按 build 隔离）、执行/超时/服务关闭/磁盘看门狗上下文、阶段状态与进程树（container 模式为独立一次性容器），因此日志与阶段状态不会串写；`builds` 行由 SKIP LOCKED 保证每个构建只被领取一次。
- 资源预算：并发构建不按构建独占数据库连接，但每个运行中构建会周期性使用连接池——300ms 一次状态看门狗读、500ms 一次日志批量写、阶段状态与终态更新，再叠加 HTTP/迁移/运维连接。开启构建缓存（`AEGIS_BUILD_CACHE_DIR`）后，每次 restore/save 还会短暂占用一个**独立连接**持有会话级 advisory lock（等待锁期间也算一个连接），因此建议在 `workers + 8` 之上再预留 `workers` 个连接。因此 `AEGIS_BUILD_WORKERS` 必须明显小于 `AEGIS_DB_MAX_OPEN`（建议至少预留 `workers + 8` 个连接，例如 `AEGIS_DB_MAX_OPEN=20` 时单副本 workers ≤ 4；连接总预算仍是副本数 × `AEGIS_DB_MAX_OPEN`）。CPU/内存按 `workers` 个进程树或容器（`AEGIS_BUILD_CPU`/`AEGIS_BUILD_MEMORY`/`AEGIS_BUILD_PIDS`）预留，临时目录磁盘按 `workers × AEGIS_BUILD_DISK` 预留，缓存目录容量按项目/分支数 × `AEGIS_BUILD_CACHE_MAX_BYTES` 规划。部署侧容量建议见 [部署说明](../deploy/README.md)「构建容量与并发调优」。
- 关闭与租约丢失：worker ctx 取消（服务退出）或租约探活失败时，所有执行协程同时停止领取新构建；正在执行的构建按既有语义终止并收尾（服务退出/租约丢失 → `interrupted` 并写 `interrupted by server shutdown`、阶段 running→cancelled/queued→skipped；超时 → `failed`；操作者取消 → `cancelled`，API 拥有该状态转换）。`run` 等待全部执行协程退出（15 秒上限，超时记录错误日志）后才返回，租约随后释放；`cmd/server` 在进程退出前再等待构建 worker 完成收尾（10 秒上限），避免进程退出截断终态写入。收尾只发生一次（`finish` 的 `WHERE status='running'` CAS），未被收尾的 running 行由下一个持租约副本按既有 `RecoverInterrupted` 标记 `interrupted`——该语义未改变。
- 失败隔离：单个执行协程的 claim 错误只记录日志并在 1 秒后退避重试，不影响同一副本的其他协程，也不会终止 worker；单次 `execute` 的失败按既有构建终态处理，协程继续领取下一个构建。启动日志 `build workers configured` 与租约获取日志 `build worker lease acquired` 都带 `workers` 字段；本批不新增并发/队列深度指标。
- 测试：真实 PostgreSQL 下覆盖配置解析（默认 1、1、3、16、0/负数/17/非数字失败）、`WithWorkers(3)` 下 3 个约 1 秒构建并行完成（总耗时 < 2.5 秒，串行约 3 秒）且每个构建日志只含自己的输出、3 并发中取消 1 个另 2 个成功且取消者状态/日志正确、关闭时 3 个运行中构建各自只收尾一次为 `interrupted` 且 `RecoverInterrupted` 返回 0、并行 worker 不越过租约且待命副本在持锁副本停止后接管；`cmd/server` 覆盖非法值启动失败与启动日志打印并发数；既有 N=1 串行用例全部保留。
- 本批边界（未做/风险）：仅单副本内并发（部署级仍单副本执行），跨副本/分布式 worker、每租户/每项目并发配额、优先级与公平调度、构建缓存、并发度相关指标与告警阈值不在本批；并发数调大后 CPU/内存/磁盘/连接占用按乘积放大，需按部署容量设置；`WithWorkers` / `AEGIS_BUILD_WORKERS` 改变后需重启进程生效。

### 多阶段构建（批次 H2）

- 定位与模型：一个项目可以按顺序配置 0–20 个构建阶段（`project_build_stages`，主键 `(project_id, position)`），也可以继续使用单条 `build_command`。两者可以同时存在：**非空阶段列表优先**，`buildCommand` 仅在无阶段时生效；因此阶段模式下 `buildCommand` 可为空，项目创建/修改本身不强制任一字段非空，只在**触发**时要求“至少有一个可执行内容”（无阶段且 `buildCommand` 为空返回 400 `validation_failed`，与旧行为一致）。
- 校验：阶段 `name` 为 1–64 字节、合法 UTF-8、单行、无首尾空白，且在同一项目内唯一（**大小写敏感、按原值比较**，例如 `Build` 与 `build` 可共存）；名称拒绝**所有控制字符**（C0/C1，含 NUL/ESC——NUL 曾会在 PostgreSQL 插入时变成 500）与 Unicode 控制符；`command` 为 1–4096 字节、合法 UTF-8、trim 后非空，**允许制表符、换行与回车**（多行 shell 脚本是常见用法；命令本身就是有意交给 shell 执行的），但**拒绝其它 C0/C1 控制字符（含 NUL）**，整条命令最终交予同一个 `sh -c`/`cmd /c` 执行。单命令模式的 `buildCommand` 是单行字段：拒绝换行/回车与其它控制字符（制表符允许）。阶段数量超过 20、名称重复/空白/控制字符/超长、命令为空/超长/含非法控制字符都在写事务前返回 `validation_failed`，前端 `projectForm.ts` 与后端同一套规则；触发构建时对历史遗留的内联凭据 `repoUrl` 也会在入队前 400（见批次 C 加固）。
- 读取与写入：项目 create/get/list/update 响应始终返回按 position 排序的 `stages` 数组（空数组表示单命令模式；列表页一次批量查询，避免 N+1）。create/update 在同一事务内替换阶段行（`DELETE` 后按数组顺序插入），并写入既有 `project.create`/`project.update` 审计；**审计 detail 仍只记录 `fields updated`，不含任何阶段命令原文**（与构建审计不写命令的既有约定一致）。归档项目只读，阶段修改与字段修改一样被 409 拒绝。
- 触发快照：`Trigger`/`Retry` 在项目行 `FOR UPDATE` 锁内读取当前阶段，并在**同一事务**里写入 `builds` 行与 `build_stages`（status=`queued`），因此并发编辑与触发串行化，历史构建不会被后续项目修改改写；重试重新从项目当前配置快照，而不是复制原构建。无阶段项目写入一条隐式阶段 `position=0, name=build, command=buildCommand`。兼容字段 `builds.command` 保留：单命令模式存整条命令，阶段模式存**第一阶段命令**，旧客户端/日志/审计语义不变。
- 执行语义：worker 先完成工作区准备（clone 若有）再按 `position` 顺序执行阶段。每个阶段前写 `stage i/n "name" started` system 日志并置 `running`/`started_at`；成功写一条 `stage i/n "name" succeeded` 并置 `succeeded`/`finished_at`/`exit_code=0`，继续下一阶段。非零退出或启动失败：阶段置 `failed`/`finished_at`/`exit_code`（无退出状态时 exit_code 为 NULL）、写 `stage ... failed` 与既有 `build failed: <err>`，构建置 `failed`，剩余阶段置 `skipped`（从未启动，无 started_at/finished_at/exit_code）。取消/超时/服务退出/磁盘看门狗：正在运行的阶段置 `cancelled`（被外部杀掉，无退出码）、未开始的阶段置 `skipped`，构建分别保持 `cancelled`/`failed`（超时）/`failed`（磁盘）/`interrupted`（服务退出）；启动恢复（`RecoverInterrupted`）同样把崩溃时 running 的阶段置 cancelled、queued 置 skipped，避免阶段永远停在 running。由于 `AEGIS_BUILD_TIMEOUT` 是整次构建预算，阶段之间会检查截止时间；会话内阶段共享同一临时工作区（后一阶段能看到前一阶段生成的文件），但构建结束即删除工作区。
- 日志与审计：阶段边界日志走同一 `logWriter`，因此 5000 条上限、单行 4096 字节截断、脱敏与 SSE/游标读取对每个阶段一致；阶段状态变更不额外写审计（触发/取消/重试审计与旧版一致）。
- 迁移：schema v22 为**纯加法迁移**（只新增两张表，不改既有列），可滚动升级：`project_build_stages(project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE, position INTEGER NOT NULL, name TEXT NOT NULL, command TEXT NOT NULL, PRIMARY KEY(project_id, position))` 与 `build_stages(build_id TEXT NOT NULL REFERENCES builds(id) ON DELETE CASCADE, position INTEGER NOT NULL, name TEXT NOT NULL, command TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('queued','running','succeeded','failed','cancelled','skipped')), started_at BIGINT, finished_at BIGINT, exit_code INTEGER, PRIMARY KEY(build_id, position))`。两表都不带 `tenant_id`：父项目/构建行承载租户，读取沿用同一可见性谓词（与 `build_log_events`/`project_members` 同一边界）。升级前已存在的 queued/running 构建没有阶段行，worker 会回退为单条隐式阶段；历史构建详情不返回 `stages`（`command` 即全部内容）。
- 接口：`GET /api/v1/projects/{id}` 与 project 列表/create/update 响应带 `stages`；`POST /api/v1/projects/{id}/builds`、`POST /api/v1/builds/{id}/retry` 响应与 `GET /api/v1/builds/{id}` 详情带 `stages:[{position,name,command,status,startedAt?,finishedAt?,exitCode?}]`；`GET /api/v1/builds` 列表为兼容与体积省略 `stages`。OpenAPI 新增 `ProjectStage`/`BuildStage` schema，`openapi_test.go` 双向契约继续通过。机器人/脚本可继续只读 `command` 字段。
- 前端：项目编辑页新增「构建阶段」编辑器（添加/删除/上移/下移、名称与命令输入、多行命令、客户端校验非空与长度与名称唯一；留空提示回退单命令模式），保存随项目 PATCH 发送 `stages`；构建详情页新增阶段时间线（按序展示名称、状态徽章：排队/运行/成功/失败/取消/跳过、耗时、退出码与命令快照，运行中阶段高亮），随既有详情轮询/SSE 状态帧刷新，无阶段快照的旧构建不渲染该区块。
- 测试：`internal/projects` 覆盖阶段字段边界（数量/名称/命令/名称大小写敏感唯一、名称所有控制字符、命令除 tab/换行/回车外的控制字符（含 NUL/C1））、create/get/list/update 的顺序与替换/清空语义、空数组非 null、归档只读拒绝、审计 detail 不含命令；`internal/builds` 覆盖触发快照（构建行+阶段行同事务、编辑项目不改历史、单命令隐式阶段、重试重新快照）、worker 三段顺序执行与阶段状态/耗时/退出码、失败即停且后续阶段 skipped 不执行、取消/超时/重启恢复的阶段终态、取消与超时后剩余阶段不执行；`internal/httpapi` 覆盖项目 stages JSON/严格 JSON/校验错误（含 NUL/ESC 400）、触发/重试/详情响应 stages、列表省略 stages；`internal/dbmigrate` 从 v21 + 存量项目/构建验证 v22 表结构、PK、CHECK、级联与纯加法；前端 Vitest 覆盖表单阶段校验/序列化与 builds API 阶段类型（名称/命令控制字符与 tab/换行/回车允许矩阵），E2E 覆盖 3 阶段成功时间线、4 阶段第 3 阶段失败后第 4 阶段跳过（状态与无执行日志）以及既有单命令构建、取消、失败用例全绿。
- 本批边界（未做/风险）：阶段严格串行（无并行、依赖图或矩阵）；阶段间不隔离（同一 shell 环境与工作区，阶段可修改前一阶段产物，但**阶段产物不归档、不跨构建持久化**，构建结束即随工作区删除）；无阶段级超时/重试策略（整次构建共用 `AEGIS_BUILD_TIMEOUT`，失败即停，人工重试从第一阶段重跑）；阶段命令原文会出现在构建详情（`stages[].command`）与项目详情中——这与既有 `buildCommand` 可见性一致（按项目可见性过滤），但不要把秘密写进命令；磁盘看门狗按整个工作区统计，不区分阶段；阶段名称唯一性大小写敏感是有意选择（`Build`/`build` 是两个阶段）。


### 构建产物（批次 H3）


- 定位与开关：构建产物是成功构建从临时工作区复制到服务端存储、可经认证接口下载的文件，让“构建成功”产生可交付物。功能默认关闭：`AEGIS_ARTIFACT_DIR` 未设置时不收集、不提供下载（升级行为不变）；设置后启动时创建目录（`0700`）、校验它是目录且可写（写一个临时探测文件后删除），失败即拒绝启动，错误信息只点名变量、不回显路径；`cmd/server` 启动日志只打印 enabled/disabled 与单构建上限，不打印路径。单构建上限 `AEGIS_ARTIFACT_MAX_BYTES`（默认 512MiB，1MiB–10GiB，复用 k/m/g/t 解析）与 `AEGIS_ARTIFACT_MAX_FILES`（默认 1000，1–10000）。
- 项目配置：`projects` 新增有序 `artifactPaths`（`project_artifact_paths`，主键 `(project_id, position)`，0–10 条，每条 trim 后 1–256 字节），只接受**相对 glob**（`*`/`?`/`**`，`/` 分隔）：绝对路径、盘符、`..`/`.`/空段、反斜杠、控制字符、非法 glob 语法在写事务前返回 400；服务端未配置 `AEGIS_ARTIFACT_DIR` 时保存非空列表返回专用 400 `artifact_paths_disabled`（清空/留空仍可保存）。create/get/list/update 响应始终返回数组（空数组表示不收集），审计仍只写 `fields updated`，不含 glob 原文。project 行锁内更新，与既有阶段/字段编辑同一事务语义；归档项目只读。
- 迁移：schema v23 为**纯加法迁移**：`project_artifact_paths(project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE, position INTEGER NOT NULL, path TEXT NOT NULL, PRIMARY KEY(project_id,position))` 与 `build_artifacts(id TEXT PRIMARY KEY, build_id TEXT NOT NULL REFERENCES builds(id) ON DELETE CASCADE, name TEXT NOT NULL, path TEXT NOT NULL, size BIGINT NOT NULL, sha256 TEXT NOT NULL, storage_key TEXT NOT NULL, created_at BIGINT NOT NULL, UNIQUE(build_id,path))`，另加索引 `build_artifacts_build_idx(build_id, created_at, id)`。两表都不带 `tenant_id`：父项目/构建行承载租户，读取沿用同一可见性谓词（与 `build_log_events`/`build_stages` 同一边界）。可滚动升级。
- 收集生命周期：只有在**所有阶段成功后**收集，匹配/复制/限额在事务外完成，随后**构建终态与产物行在同一数据库事务内原子提交**（修复批次 C：`UPDATE builds SET status='succeeded', finished_at=... WHERE id=$1 AND status='running'` 的 CAS 命中才在同一事务插入全部 `build_artifacts` 行；CAS 未命中说明构建已被取消/中断（或数据库瞬断），则不写任何行并删除已复制文件）。因此**不会出现 cancelled/interrupted 构建带可下载产物行**，也不会出现“状态已成功但产物行部分提交”；DB 失败时事务回滚同时撤销状态变更，worker 继续走既有“构建 failed、清理文件”语义。收集前会再次检查取消/超时/服务退出/磁盘看门狗（避免迟到终态误判）。匹配根目录：有 clone 时 `repo/`，否则构建工作目录；用 `github.com/bmatcuk/doublestar/v4` 展开 glob。收集失败（匹配/复制/写库）会让构建 `failed` 并写 system 日志，**不写部分 DB 行**；已复制文件与构建产物目录被删除。项目没有 artifactPaths 或服务端关闭存储时不收集；项目有 glob 但服务端关闭时构建仍成功并写一条 system 提示。
- 存储与安全：只收集工作目录内的**普通文件**（`Lstat`，符号链接/目录/设备一律跳过；复制打开后再校验普通文件，防 TOCTOU 替换）；glob 在 `os.DirFS(工作目录)` 上展开并再次用 `filepath.Rel` 校验不逃逸；同一文件被多个 pattern 命中只收一次；相对路径以 `/` 分隔存 `path`。复制到 `<AEGIS_ARTIFACT_DIR>/<buildId>/<sha256[:12]>-<sanitized basename>`：先写 0600 临时文件、流式计算 sha256、fsync 后 rename，绝不执行产物内容；构建目录与根目录为 0700。字节/文件数超限立即失败并清理；单个 0 字节文件是合法产物；空匹配集合保持构建成功并写 `no artifacts matched the configured artifact paths`。**API 暴露的 `name`（`displayArtifactName`）把控制字符与 Unicode 格式/双向控制符（Cf：U+061C、U+200E/200F、U+202A–202E、U+2066–2069 等）替换为 `_`**，避免恶意文件名在客户端列表/保存对话框中视觉重排；存储键本身只保留 ASCII 字母数字 `.-_`。
- 读取接口与下载契约：`GET /api/v1/builds/{id}/artifacts` 返回 `{items:[{id,name,path,size,sha256,createdAt,downloadUrl}]}`（按 `created_at,id` 稳定排序，最多 100 条）；`GET /api/v1/builds/{id}/artifacts/{artifactId}` 流式返回 `application/octet-stream`，`Content-Disposition: attachment; filename="<ASCII 安全文件名>"`（可打印 ASCII 白名单：引号、反斜杠、路径分隔符、控制字符、非 ASCII 与 bidi/格式字符一律 `_`，空名回退 `artifact`，限长 100）、`Content-Length`、`ETag: "<sha256>"`、`Cache-Control: private, no-store`，并对大文件清除服务端写超时。文件被清理 ⇒ 404；文件长度与 DB 不符 ⇒ 按实际长度响应并在服务端记录不含存储路径的告警；存储键不出现在任何响应中。权限/租户复用 build 详情可见性（不可见项目与跨租户一律 404），`downloadUrl` 不含 token，前端用带 Bearer 的 fetch→Blob 下载，客户端文件名再做一次控制字符/Cf 清理。
- 前端：项目编辑页新增「构建产物」编辑器（输入相对 glob → 添加/删除，客户端校验数量/长度/绝对路径/`..`/反斜杠/控制字符/未闭合 glob，保存时只发送变化的 `artifactPaths`，`artifact_paths_disabled` 有明确中文提示；创建向导保持最小、产物路径在编辑页配置）；构建详情页新增「构建产物」区块（名称、目录短显示、人性化大小、sha256 前 12 位，下载按钮走 Blob 并给出 `download` 文件名；空态区分「未匹配到产物」与「本次构建没有产物」），构建状态变为 succeeded 后自动加载，下载失败 404/403 有中文映射。
- 测试：`internal/config` 覆盖未设置/合法目录/目录被占用（文件）/控制字符/上限边界；`internal/dbmigrate` 从 v22 + 存量项目/构建验证 v23 列类型、主键、`UNIQUE(build_id,path)`、级联与索引；`internal/projects` 覆盖相对 glob 校验、禁用时 400、create/get/list/update 的顺序与替换/清空、归档只读、审计不含 glob；`internal/builds` 覆盖多 pattern 合并去重、`**`、空匹配、0 字节、文件数/字节上限与清理、符号链接跳过（Windows 无权限创建符号链接时跳过该断言，Linux CI 覆盖）、路径逃逸、sha256/0600、worker 成功收集/空匹配提示/超限失败/数据库失败清理/存储关闭提示/可见性 404/文件被清理 404，以及**终态原子性**：成功路径状态与产物行同事务提交、预置 cancelled 后 finalize 不写行且删除已复制文件、产物插入失败时状态回滚（保持 running）并清理文件、收集失败 system 日志不出现宿主产物根目录（占位符替换）、`displayArtifactName` 过滤控制字符与 Cf；`internal/httpapi` 覆盖列表/下载契约（Content-Type/Disposition/ETag/Cache-Control/长度，含 bidi/Cf 文件名的 ASCII 安全化）、401/404/400、租户与可见性、文件缺失 404、空态、非法 glob 400 与 `artifact_paths_disabled`，以及 OpenAPI 双向契约；前端 Vitest 覆盖产物大小/sha 短显示/空态/文件名（含控制字符与 Cf 清理）、API 路径与 Blob 下载；E2E 覆盖真实构建产物显示与浏览器下载（文件名与内容）以及未匹配空态。
- 本批边界（未做/风险）：**保留期与 GC 由增强批次 3 的 `cmd/artifact-gc` 提供（显式运维命令、默认 dry-run，服务端从不自动删除）**；无压缩、无对象存储/分布式存储（多副本部署必须让所有副本挂载同一可写共享目录，否则下载可能命中没有该文件的副本；单 worker 租约保证只有持锁副本收集）；跨构建复用由独立构建缓存批次提供（见「构建缓存」章节）；无 Range/断点续传约定（整体流式下载，大文件依赖长连接与代理超时配置）；无产物内容脱敏（产物原样存储，构建命令不要产出秘密）；无跨阶段产物声明；单个产物的“单文件上限”等于总上限，超限构建失败而不是部分成功。


### 私有仓库凭据（批次 H1）

- 定位与范围：每个项目最多一条凭据，本批**只支持 `https_token`**（可选用户名 + token/密码，GitHub PAT / GitLab token / 私有 registry 等，构建时以 HTTP Basic 认证使用）；**SSH 私钥不实现**，PUT 传 SSH kind 返回 400，文档列为后续边界。凭据只能用于 **https 或本机回环 http** 的项目 `repoUrl`：https 始终允许；http 仅允许回环主机（`localhost`、`127.0.0.0/8`、`::1`），非回环 `http://` 会明文传输 Basic token 而返回 400。项目 `repoUrl` 本身仍接受 `http(s)://`（公开/内网/本地仓库），但非回环 http 仓库不能保存凭据，前端凭据区显示禁止提示并禁用保存；`file:///`、`git@`、本地路径与内联 userinfo 的 URL 同样 400。
- 项目级 `repoUrl` 校验（修复批次 C）：项目 create/PATCH 对 http(s) `repoUrl` **拒绝内联 userinfo**（`https://user:pass@host/repo` 与 `https://user@host/repo` 都返回 400，提示改用加密的私有仓库凭据），因为项目/构建 JSON 会回显 `repoUrl` 快照；历史遗留（该校验上线前保存）的内联凭据 URL 在**触发构建时**由 `builds.enqueue` 在入队前返回 400 `validation_failed`，不进入队列、不产生构建快照，worker 的 clone 前拒绝仍是最后一道防线。前端项目表单/向导同步提示并本地拦截。`git@host:path` 是 SSH 语法而非 userinfo，保持可用。
- 迁移：schema v21 新增 `project_repo_credentials`（`project_id` 主键、外键 `ON DELETE CASCADE`；`kind TEXT NOT NULL CHECK(kind='https_token')`、`username TEXT NOT NULL DEFAULT ''`、`ciphertext BYTEA NOT NULL`、`key_version INTEGER NOT NULL DEFAULT 1`、`created_by/updated_by TEXT NOT NULL`、`created_at/updated_at BIGINT NOT NULL`）。表**不带 tenant_id**：父项目行承载租户，读取总是先经项目可见性谓词，与 `build_log_events`/`project_members` 同一边界。这是纯加法迁移，可滚动升级。**安全修复 F1 的 schema v25** 追加 `repo_url TEXT NOT NULL DEFAULT ''` 并从 `projects.repo_url` 回填（每条凭据绑定保存时的仓库地址）；同一迁移故意不加 `CHECK(repo_url <> '')`——v24 部署上历史项目的 URL 可能在保存凭据后被清空/改写，回填空串是诚实结果，强制约束会阻塞升级；非空绑定由写路径（Set 只存通过校验的 URL）与 worker（空绑定 fail-closed）保证。v25 仍是纯加法迁移（只加带默认值的列并回填），v24 库上的旧二进制可继续运行。schema v26（批次 2）新增 `project_cache_paths`（项目构建缓存 glob 列表，`(project_id, position)` 主键、项目外键 `ON DELETE CASCADE`、`path NOT NULL`），仍是**纯加法迁移**（只建新表），支持滚动升级；升级测试从 v25 + 存量项目验证列类型、主键、position 顺序、级联删除与既有产物 glob 配置不受影响。
- 加密与密钥：复用 `AEGIS_SECRET_KEY`（base64 恰好 32 字节）做 AES-256-GCM，密文布局 `[12 字节随机 nonce][ciphertext+tag]`，AAD 为 `aegisflow:repo_credential:<projectId>`（密文不能跨项目搬用）。写入前在内存中加密，数据库、审计、日志与任何响应都不出现明文 token 或密文；`key_version` 在每次替换凭据时 +1。**本批没有多密钥迁移**：轮换 `AEGIS_SECRET_KEY` 后旧凭据不可解密，构建会以通用错误失败，需要在项目编辑页重新保存凭据（`deploy/README.md` 的密钥轮换章节记录该影响）。
- 接口与权限：`GET /api/v1/projects/{id}/repo-credential` 对项目可见者开放（不可见 404），只返回 `{configured,kind?,username?,updatedByUsername?,updatedAt?}`；`PUT` 与 `DELETE` 复用审查决策权限（`projects.AuthorizeDecide`：全局 admin 或该项目 maintainer；public 项目的普通 member 403，viewer 403）。**项目 URL 写权限模型不变**：public 项目任意 member 仍可通过项目 PATCH 改 `repoUrl`（与既有约定一致），但不能设置凭据；URL 实际变更会清除已存凭据。未配置 `AEGIS_SECRET_KEY` 时 `PUT`/`DELETE` 返回 503 `secrets are not configured`（与独立密钥库同一语义），`GET` 不受影响。请求体是严格 JSON（未知/null 字段拒绝）；用户名 ≤256 字节、token 1–4096 字节且都不得含控制字符。`DELETE` 幂等：无凭据行也返回 200 `{cleared:true}` 且不写审计（无状态变更）。
- URL 绑定与变更失效：`PUT` 在项目行锁读取中把当前 `repo_url`（trim）写进凭据行；项目 PATCH 真正改变 `repoUrl` 时，handler 在项目更新成功后调用凭据库内部方法删除凭据行并写审计（`project.repo_credential.clear`，detail `project=<id> reason=repo_url_changed`），删除与审计同一事务，无凭据行时不写审计；同值 PATCH（更新前后 URL 相同）不清除。清理失败时项目更新仍成功返回（worker 侧 URL 校验兜底），服务端记录不含 token 的错误日志。重命名/描述等其它字段修改不影响凭据。
- 构建注入（安全）：worker 通过 `builds.RepoCredentialProvider` 接口（由 `cmd/server` 适配 `internal/repoauth`，避免包循环）读取凭据，provider 同时返回凭据绑定的仓库 URL；worker 仅在构建快照 repoUrl 为 http(s) 时继续，并比较两者（均 trim 后**精确相等**）。不一致或绑定为空：构建直接 `failed`，system 日志只写通用 `repository credential is bound to a different repository URL; re-save it for the current repository`（不含 token/密文/内部错误），**不发送任何带凭据的请求、不降级为无凭据克隆**。匹配时才在既有 git 工具环境白名单之上追加 `GIT_CONFIG_COUNT=1`、`GIT_CONFIG_KEY_0=http.extraHeader`、`GIT_CONFIG_VALUE_0=Authorization: Basic <base64(username:token)>`（username 为空用 `x-access-token`）与 `GIT_TERMINAL_PROMPT=0`；clone 参数不含凭据，AEGIS_* 服务环境不继承。凭据加载或解密失败时构建直接 `failed`，system 日志只写通用错误（不含密文/token/内部错误详情），不降级为无凭据静默重试。clone 失败摘要同时用静态脱敏规则与本次凭据派生值（token、base64、Authorization 头）二次清洗，命中未清除的行整行丢弃。
- 审计：`project.repo_credential.set` / `project.repo_credential.clear`（objectType `project`）与写入/删除同事务；set detail 只写 `project=<id> kind=https_token username=<name>`（username 可为空），用户主动清除的 clear detail 只写 `project=<id>`，URL 变更触发的清除 detail 为 `project=<id> reason=repo_url_changed`；**绝不含 token、密文、Authorization 头或新 URL**。两个动作已列入 OpenAPI `AuditEntry.action` 枚举，审计页有中文标签与筛选项。
- 测试：`internal/repoauth` 用真实 PostgreSQL 覆盖 CRUD/AAD 行绑定、权限矩阵（admin/maintainer 可写、public 普通 member 与 viewer 403、private 非成员 404）、URL scheme/内联凭据/空 URL 与 **https/回环 http/非回环 http** 矩阵、SSH kind、字段边界、未配置密钥 503、幂等清除、URL 变更清除（审计 reason、幂等、无密钥可清除）、审计无 token；`internal/projects` 覆盖 create/PATCH 拒绝内联 userinfo（含 userinfo-only、密码、回环 http）与 `git@` 不误伤；`internal/builds` 覆盖历史内联凭据项目触发时返回 validation 且不入队；`internal/dbmigrate` 从 v24 + 存量项目/凭据行验证 v25 列类型/默认值/回填（含项目 URL 为空的历史行）与既有列不变；`internal/builds` 用 `net/http/cgi` 包装真实 `git http-backend` 起本地 smart HTTP 服务器（bare 仓库 + Basic Auth），验证正确凭据可完成 `--depth 1 --single-branch` 真实克隆且日志无 token、错误 token/无凭据构建失败且错误与日志无 token、解密失败 fail-closed 且未发起克隆，以及**凭据绑定 URL 与构建快照不一致（含公开项目普通 member 改 URL 的场景）时构建失败且两个服务器都收到 0 请求、日志无 token**；`internal/httpapi` 覆盖三个路由的严格 JSON/权限/404/503/审计、URL 变更清除与审计 reason、非回环 http 400 与回环 http/https 允许、内联 userinfo 的项目 create/PATCH 400、跨租户 repo-credential GET/PUT/DELETE 404、审计动作字符串与 OpenAPI 双向契约（含 AuditEntry 枚举）；前端 Vitest 覆盖 API 路径与请求体且 token 不进入日志/状态、http 仓库地址 pattern、内联 userinfo 表单提示、https/回环 http/非回环 http 的凭据可用性判断、审计动作中文标签，E2E 覆盖保存后显示已配置、刷新与 DOM 不出现 token、普通成员只读、二次确认清除后恢复未配置。
- 本批边界（未做/风险）：SSH 私钥与部署密钥；真实 GitHub/GitLab 联调与各 registry 的 token 形态差异；凭据轮换（重新保存即可，无历史版本）；进程环境可见性（`GIT_CONFIG_VALUE_0` 只在该 git 子进程环境内可见，受同机同账号进程权限约束，宿主机多租户/不可信账号场景需额外的进程隔离）；明文 `http://` 只允许回环地址携带凭据，非回环 http 凭据在 Set 时直接 400（生产仓库仍应统一使用 `https://`）；项目 `repoUrl` 仍接受 `git@`/`file:///`/本地路径，但这些仓库只能无凭据克隆。

### 部署目标（P4 第一批）

- `deployment_targets` 是全局管理对象：`/api/v1/deployment-targets` 的列表、创建、详情、修改、删除与连通性探测仅 admin 可用，member/viewer 返回 403；只有目标选项 `GET /api/v1/deployment-targets/options` 对任何已登录角色开放（见下）。`kind` 目前只有 `http`。
- 目标字段：`name`（3–64 字节、单行、大小写不敏感唯一）、`environment`（`development`/`staging`/`production`，默认 development）、`endpoint`（http/https，禁止 userinfo、query、fragment）、`healthPath`（默认 `/`，必须以 `/` 开头）、`deployPath`（默认 `/deploy`，必须以 `/` 开头，≤256 字节）、`status`（`active`/`disabled`）。
- 网络边界：部署目标 endpoint 由 admin 配置，admin 是可信配置者，目标 endpoint 属于受信配置面；允许私网与回环地址（自托管内网场景），但拒绝 link-local 与云元数据地址（`169.254.0.0/16`、`fe80::/10`、`100.100.100.200`、`fd00:ec2::254`）——IP 字面量在创建/更新时返回 400，主机名在运行时连接建立前按解析结果再次校验，覆盖 DNS rebinding。
- 凭据加密存储：`AEGIS_SECRET_KEY`（base64 32 字节）启用 AES-256-GCM；密文布局为 `[12 字节随机 nonce][ciphertext+tag]`，AAD 绑定目标 id（`deployment_target:<id>`），因此密文不能跨行复用。接口只返回 `hasSecret`，从不返回明文或密文；未配置密钥时仍可创建无凭据目标，但写入凭据返回 400。带凭据的目标必须使用 `https` 端点（仅回环地址允许 `http`），否则创建/更新直接 400，避免把 Bearer 凭据以明文发到网络上。
- 密钥轮换（第一批）：把新钥设为 `AEGIS_SECRET_KEY`、旧钥设为 `AEGIS_SECRET_KEY_PREVIOUS`，解密先试当前钥、失败再回退旧钥；**加密只用当前钥**，所以轮换后新写入的密文不再依赖旧钥。两键相同、或只配退役钥都会启动失败；解密失败的错误与具体用哪把钥匙无关，不构成探测面。存量密文用维护命令 `go run ./cmd/rekey`（见 `cmd/rekey`）重加密：默认 dry run 只报告不写，确认后加 `-apply`；它只重写能用退役钥打开的行，两把钥都打不开的行计入 `failed` 并保持原样。命令可重复执行（已迁移的行计入 `already_current`），全部完成后才能从配置里移除 `AEGIS_SECRET_KEY_PREVIOUS`。
- 目标选项：`GET /api/v1/deployment-targets/options` 向任何已登录角色返回启用中目标的只读投影（id/name/environment/endpoint），部署表单据此选择；完整目标列表、探测与凭据仍 admin-only。
- 探测：`POST /api/v1/deployment-targets/{id}/check` 对 `endpoint + healthPath` 发 GET，超时由 `AEGIS_DEPLOY_CHECK_TIMEOUT`（默认 5s，最大 1m）控制；有凭据时发送 `Authorization: Bearer <secret>`（仅在本次探测的内存中解密）。2xx 记为健康，其余记录 `http <code>`、`timeout` 或脱敏后的网络错误；结果写入 `last_check_at/last_check_ok/last_check_detail`。默认客户端最多 3 跳、不跨主机，并拒绝 `https`→`http` 降级。
- 审计：创建、修改、删除、探测分别写 `deployment_target.create|update|remove|check`（objectType `deployment_target`），与状态变更同事务；detail 只含名称或探测结果，绝不含凭据。
- 本批边界（P4.1 范围）：独立密钥管理页面与部署策略；删除为硬删除，但被部署历史引用的目标返回 409（保留历史快照）。审计保留策略已由 `AEGIS_AUDIT_RETENTION` 覆盖（见下文）。前端页面见「部署目标」相关 UI。

### 部署任务（P4.2）

- 协议：`POST <endpoint 去尾斜杠><deployPath>`（`deployPath` 默认 `/deploy`，可随目标配置），JSON 体 `{deploymentId, project, version, environment, rollback, rollbackVersion}`；当部署带产物快照时额外包含 `artifact:{name,size,sha256}`（增强批次 3），启用签名分发时再含 `downloadUrl`/`expiresAt`（见「构建产物保留期 GC 与签名分发」），无产物时保持既有结构不变。目标有凭据时携带 `Authorization: Bearer`，只在执行时内存解密，绝不进入事件、审计或错误信息。部署端点返回 2xx 后还会对 `endpoint + healthPath` 复查（`AEGIS_DEPLOY_HEALTH_ATTEMPTS`，默认 3，0 关闭；`AEGIS_DEPLOY_HEALTH_INTERVAL`，默认 2s）：只有复查也是 2xx 才记 `succeeded`，否则记 `failed`（detail `health check failed: <原因>`），每次复查写一条 system 事件且共用 `AEGIS_DEPLOY_TIMEOUT` 的总预算。部署端点非 2xx 记 `http <code>`，超时（`AEGIS_DEPLOY_TIMEOUT`，默认 10m，最大 1h）与网络错误记脱敏 detail；部署请求本身不重试。
- 状态：`queued → running → succeeded/failed/cancelled`，重启恢复把遗留 `running` 置 `interrupted`；命中审批环境时创建即 `awaiting_approval`（见下一节），否则直接排队。
- 单 worker：独立 PostgreSQL advisory 租约 `aegisflow:deployments:worker`，只有持锁副本恢复 `interrupted` 并用 `SELECT ... FOR UPDATE SKIP LOCKED` 领取；300ms 状态看门狗在取消/终态时中止 HTTP 请求；`finish` 用独立 5s 上下文落终态。上游响应按行写入 `deployment_events`（批量 500ms；单行 ≤4096 字节、最多 5000 行 response，system 生命周期行不计入上限）。
- 查询：项目内列表 `GET /api/v1/projects/{projectId}/deployments`，全局列表 `GET /api/v1/deployments?projectId&status&limit&offset`（与构建列表同形，任何已登录角色可用，按项目可见性过滤）；详情、事件游标（`after&limit`）与取消/回滚都在 `/api/v1/deployments/{id}` 下。
- 目标快照：创建时固化 `target_name/target_endpoint/target_environment`，之后改名或改端点不影响历史；执行使用目标当前配置，目标在执行前被禁用/删除会置 `failed`。
- 回滚：`POST /api/v1/deployments/{id}/rollback` 仅接受 `succeeded`/`failed` 源，取同项目+目标中比源部署更早的最近一次 `succeeded` 版本，新建一条部署（通常为 `queued`，命中审批环境时为 `awaiting_approval`；`rollbackOf` 指向源，payload `rollback=true`、`rollbackVersion` 为该版本）；无更早成功返回 400，源非终态 409；重复回滚会创建多条部署（非幂等，审计可追溯）。
- 审查门禁（P5-A E2）：`AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS`（逗号分隔的 development/staging/production，默认空 = 不启用，显式空值同样关闭）列出必须引用**已批准**审查的环境。创建与回滚都接受可选 `reviewId`；提供时必须属于同一项目且 `status=approved`（不存在、不可见或未批准统一返回 400 `validation_failed`，不保留可用于枚举的差异），目标环境命中门禁列表时 `reviewId` 必填。部署行 `review_id` 记录创建时的审查快照（无审查为 NULL），接口响应含 `reviewId`；审计 detail 追加 `review=<id>`，不写审查正文。门禁在审批状态机之前校验，与 P4.3 审批叠加（先审后批）；门禁默认关闭，因此升级后的既有部署行为完全不变。
- 权限与审计：部署端点按项目写权限授权——admin 全量；member 对可写项目（public，或 private 且为 maintainer）可创建、取消与回滚；viewer 只读不可写。列表与详情按项目可见性过滤，不可见一律 404（防枚举）；审批接口仍 admin-only。`deployment.create`（detail `target=<name> version=<v> approval=none|required`，命中审查门禁时追加 ` review=<id>`）、`deployment.cancel`（`from=<status>`）、`deployment.rollback`（`rollback_of=<id> version=<v>`，命中审查门禁时追加 ` review=<id>`）与状态变更同事务，重复取消失败不重复记账。
- 本批边界：自定义 HTTP 方法与路径、自动重试均未做；部署与构建产物的关联已在批次 H4 交付（见下节）。

### 部署产物关联（批次 H4）

- 定位：部署记录可选关联**一条构建产物**（`build_artifacts` 行），作为“这次部署对应哪个可交付文件”的追溯记录。平台只记录关联与快照；增强批次 3 起，若部署配置了签名分发，部署 payload 还会携带产物元数据与短时签名下载 URL，由**目标自行拉取**（平台不主动推送内容），详见「构建产物保留期 GC 与签名分发」。
- 迁移：schema v24 为**纯加法迁移**，`deployments` 增加 `artifact_id TEXT NULL REFERENCES build_artifacts(id) ON DELETE SET NULL`、`artifact_name TEXT NOT NULL DEFAULT ''`、`artifact_path TEXT NOT NULL DEFAULT ''`、`artifact_size BIGINT NOT NULL DEFAULT 0`、`artifact_sha256 TEXT NOT NULL DEFAULT ''` 与部分索引 `deployments_artifact_idx(artifact_id) WHERE artifact_id IS NOT NULL`。既有部署行的快照列为空、`artifact_id` 为 NULL（响应 `artifact:null`），升级不改变历史读；可滚动升级。
- 创建校验：`DeployInput` 增加可选 `ArtifactID`；`artifact_id` 必须属于**同项目、同租户**成功构建收集到的产物（`build_artifacts JOIN builds`，`project_id`/`tenant_id` 双条件），同时给出 `buildId` 时必须等于产物的 `build_id`，未给出时自动采用产物的 `build_id` 作为部署的 `buildId` 快照。产物不存在、属于其它项目/租户、或所属构建不是 `succeeded` 统一返回 `400 validation_failed`（不暴露差异、不可枚举）；非本项目/本租户的项目仍按既有可见性返回 404。artifact 校验在审查/扫描/审批门禁之前完成，门禁顺序与语义不变。
- 快照语义：创建时把产物 `name/path/size/sha256` 复制进部署行；之后产物行被删除（`ON DELETE SET NULL` 把 `artifact_id` 置 NULL）或磁盘文件被清理，历史部署仍返回完整快照，只是 `artifact.id` 为空串。部署 JSON（列表/详情/创建/回滚）固定带 `artifact` 字段：无关联为 `null`，有关联为 `{id,name,path,size,sha256}`（`id` 可为空串）。OpenAPI 用 `type: object` + `allOf: [$ref DeploymentArtifact]` + `nullable: true` 表示（OpenAPI 3.0.3 的 `nullable` 只与同层 `type` 搭配才生效；`openapi_test.go` 增加 schema lint 拒绝“nullable 无 type”的写法）。审计 detail 追加 ` artifact=<id>`（仅 id，不含文件内容/存储路径）；快照行已清理时无可写 id 故不追加。
- 回滚继承：回滚创建的新部署自动继承**被回滚源部署**的产物快照——快照字段直接复制自源部署行；产物行仍存在且属于同项目/同租户成功构建时带上 `artifact_id`，否则只保留快照（id 为空）。源部署有快照时同时保留源 `buildId`（构建行仍存在时），以便详情页仍能按 `GET /builds/{buildId}/artifacts/{artifactId}` 下载；构建行被人工清理时丢弃该构建快照、回滚不因此失败。不回滚产物文件本身。
- 接口/前端：创建部署请求新增可选 `artifactId`；响应 `artifact` 见上。前端新建部署页在选项目后加载本项目成功构建（`GET /builds?projectId=`），选构建后再加载其产物（`GET /builds/{id}/artifacts`）提供「部署产物」下拉（默认不关联；项目/构建变更会重置下游选择）；部署详情页新增「部署产物」卡片（名称、路径、大小、sha256 前 12 位、下载按钮），下载复用既有 build artifacts 下载接口（Bearer fetch→Blob，token 不进 URL）；`artifact.id` 为空时提示「历史产物记录已清理，无法下载」，缺少构建快照时提示「缺少构建记录，无法下载」。
- 测试：`internal/dbmigrate` 从 v23 + 存量项目/目标/构建/产物/部署验证 v24 列类型/默认值、可空外键与 `ON DELETE SET NULL`（删产物后快照保留）、部分索引与既有部署 `artifact:null`；`internal/deployments` 覆盖校验矩阵（不存在/跨项目/跨租户/非成功构建/`buildId` 不一致/非法 id）、只给产物的 `buildId` 派生、快照与 JSON `artifact:null`、产物行清理后快照保留、列表/详情、审计 detail、回滚继承（含产物行清理后的降级与无产物源的既有语义）、租户隔离；`internal/httpapi` 覆盖创建/详情/列表/回滚响应契约、400 `validation_failed` 映射、`artifact:null`、不泄露 storage key 与 OpenAPI 双向契约（含 nullable 必须带同层 type 的 schema lint）；前端 Vitest 覆盖类型/JSON 契约、构建与产物选择逻辑、标签与不可下载原因、下载路径与文件名；E2E 覆盖「配置产物路径→构建成功→新建部署选择构建与产物→详情展示快照→浏览器下载真实内容」主链路。

### 构建产物保留期 GC 与签名分发（增强批次 3）

- 定位：H3/H4 建立了产物收集、认证下载与部署关联快照，但产物目录只增不减，部署目标也无法在无用户会话的情况下拉取产物。本批交付两件互补的能力，**默认都不改变既有行为**：运维显式执行的保留期清理 CLI（默认 dry-run、服务端无后台删除任务），以及由部署目标消费的短时签名下载 URL（未配置 secret 时端点关闭、payload 不含 URL）。本批**不新增数据库迁移**（schema 仍为 v26），也不修改既有 Bearer 下载路由。
- 保留期配置：`AEGIS_ARTIFACT_RETENTION_DAYS` 为整数 0–3650，默认 0（不自动清理，`cmd/server` 只校验并记录日志、从不删除任何东西）；非法值启动失败。`cmd/artifact-gc` 读取该值，`-retention-days` 可显式覆盖；运行期解析到 0 时命令拒绝运行并提示未启用（避免“保留 0 天=清空全部”的误操作）。配置与 CLI 的 `ArtifactStorage` 共用一个校验入口，`AEGIS_ARTIFACT_DIR` 未设置或不存在/不是目录时直接失败（**存储卷未挂载时绝不能被当成“文件都已消失”而删光行**）。
- CLI（`backend/cmd/artifact-gc`）：默认 dry-run，只输出统计；`-apply` 执行删除；`-batch`（默认 1000，1–10000）为每页读取行数；`-include-referenced`（默认 false）允许删除仍被 `deployments.artifact_id` 引用的产物；`-prune-orphans`（默认 false）额外清理 `AEGIS_ARTIFACT_DIR` 中没有 DB 行的文件与空目录（dry-run 只统计）；`-timeout`（默认 30m）为整体截止时间。输出示例 `dry run: retention_days=… scanned=… would_delete_rows=… would_delete_files=… bytes=… missing_files=… skipped_referenced=… skipped_concurrent=… failed=…`，`-apply` 时对应 `applied: deleted_rows/deleted_files`；任何单行失败都会打印错误并让退出码非 0，但不会中止整次清理。
- 清理语义：按 `build_artifacts.created_at < now - retention` 用 `(created_at, id)` keyset 分页扫描（与列表同款稳定排序，删除行不会造成跳页）；**严格小于**截止时间，恰好等于截止时间的行保留。默认跳过仍被部署引用的行（删除会破坏部署下载）；`-include-referenced` 时按保留期删除，行删除触发既有 `ON DELETE SET NULL`：部署快照保留、`artifact.id` 变为空串、该部署的产物下载返回 404（文档与部署说明均警告此取舍）。`-apply` 先删除文件（不存在视为已清理并计入 `missing_files`）再删除行；行删除语句在非 `-include-referenced` 时再次检查 `NOT EXISTS(deployments.artifact_id)`，关闭“扫描后新建部署引用”的竞态。文件无法删除（例如 Windows 下正被下载占用）时保留该行并计入失败，下一次运行重试；删除后顺手清理空的 build 目录（失败忽略，交给 `-prune-orphans`）。`-prune-orphans` 只删除没有 DB 行的文件（符号链接只删链接本身、绝不跟随）与清理后为空的目录，需要 DB 引用列表读取失败时整步中止（不冒险猜“孤儿”）。
- 并发安全：与下载/worker 竞争时行为收敛——文件先被 GC 删除则下载 404、行先被删除则下载 404、POSIX 上已打开的句柄继续流式读取；单行失败不会 panic 或中断整次清理。GC 只处理早于保留期的行，正在写入/刚落库的新产物不在扫描窗口内。
- 日志与路径：CLI 与库的错误信息都把宿主存储根替换为 `<artifact root>` 占位符，不打印绝对路径、数据库 URL 或任何签名材料；`-prune-orphans` 的“空目录”只按目录名处理，不执行内容。
- 签名分发配置（全部可选，未配置时零行为变化）：`AEGIS_ARTIFACT_DOWNLOAD_SECRET`（16–256 字节）为总开关；设置后要求 `AEGIS_PUBLIC_BASE_URL`（http(s)、无 userinfo/query/fragment、≤2048 字节，可含路径前缀，用于拼绝对 URL）与 `AEGIS_ARTIFACT_DOWNLOAD_TTL`（默认 15m，1m–60m）。secret 为空时 URL/TTL 不生效但仍做格式校验（便于 compose 等配置携带默认 TTL 而不影响启动）；secret 设置后缺少 base URL 启动失败，secret 长度非法启动失败；secret 与 base URL 都不进入日志/审计/错误信息。未配置时公开端点返回 503 `dependencies_unavailable`。
- 签名算法：`expires` 为 Unix 秒（该秒是最后可用时刻，含该秒）；`signature = hex(HMAC-SHA256(secret, buildId + "\n" + artifactId + "\n" + expires))`。公开端点 `GET /api/v1/artifacts/download?buildId=&artifactId=&expires=&signature=` **不检查用户会话/租户/角色**：token 即授权，只能取一条产物且受 TTL 约束；签名常量时间比较、hex 必须合法，任何缺参/格式错误/过期/被篡改统一 401 且消息相同（不构成探测面）；签名有效但产物不存在是 404。TTL 在部署执行时按当前时间重新签名（不为创建时预签），覆盖“排队后执行”的时间差。
- 部署执行 payload：当部署带产物快照时新增 `artifact:{name,size,sha256}`（元数据始终来自部署行快照，不受产物行清理影响）；配置了 secret+base URL 且快照仍有 live `artifact_id`/`build_id` 时追加 `downloadUrl`（绝对签名 URL）与 `expiresAt`。没有产物时 payload 保持既有结构（`artifact` 字段不出现，`omitempty`），未配置分发时只有元数据、没有 URL；快照的产物行已被清理时同样只有元数据（无可下载文件）。审计与部署事件不写 `downloadUrl`/签名，worker 日志只写生命周期文本。
- 安全边界：签名 URL 是 **bearer capability**——拿到 URL 即可在 TTL 内下载该产物，因此应使用独立随机 secret、保持短 TTL、把 URL 视为秘密（目标侧访问日志/代理日志会记录它）；轮换 `AEGIS_ARTIFACT_DOWNLOAD_SECRET` 立即作废全部未过期 URL（无吊销列表）；公开端点不返回产物列表、不能枚举其它产物；响应头与 Bearer 下载完全一致（`application/octet-stream`、ASCII 安全文件名、`Content-Length`、`ETag: "<sha256>"`、`Cache-Control: private, no-store`）；全局 Origin/`Sec-Fetch-Site` 中间件仍生效（目标用普通 HTTP 客户端，不受浏览器跨站导航限制影响），不提供 Range/断点续传。
- 部署/运维文档：`deploy/README.md` 提供按保留期的 cron/k8s CronJob 示例、`-include-referenced` 语义与备份/磁盘规划、目标侧如何拉取签名 URL、secret 轮换与公网暴露/反向代理注意事项（`PUBLIC_BASE_URL` 必须与目标可达的对外地址一致，TLS 终止在代理、下载走同一 API）。
- 测试：`internal/config` 覆盖保留期默认/边界/非法值、`ArtifactStorage`（未设置/不存在/不是目录）、分发 secret 长度与不泄露、base URL 的 scheme/userinfo/query/fragment/长度、TTL 范围、secret 缺少 base URL 时失败、未配置 secret 时默认关闭；`internal/builds`（真实 PostgreSQL + 临时产物目录）覆盖 dry-run 无副作用、旧行删除/新行保留、截止边界（等于截止时间保留）、被引用默认跳过、`-include-referenced` 删除后部署 `artifact_id=NULL` 且快照保留、缺失文件优雅处理、keyset 分页跨 batch、`-prune-orphans` 孤儿文件/空目录（含嵌套目录变空）与引用文件保留、单行失败继续并统计、错误信息路径脱敏、无效 storage key 拒绝、打开中的文件（并发下载）不 panic、context 取消、非法选项拒绝；签名侧覆盖 URL 形状/算法独立复算、TTL 边界、逐字段篡改、过期、错误 secret、密钥轮换失效、公开打开路径的字节/缺失文件/非法 id、未配置/部分配置关闭；`internal/deployments` 用 httptest 目标捕获 payload，断言 artifact 元数据与签名 URL、未配置时无 URL、无产物时 payload 无 `artifact` 键、链接器拒绝/快照降级时不编造 URL，并断言部署事件不含 URL；`internal/httpapi` 覆盖签名端点下载字节/sha 与头一致、篡改/过期/缺参统一 401、未知/错配产物 404、未配置 503、恶意文件名安全化、跨包端到端（worker → 目标 payload → 用 URL 从应用 handler 下载到文件并校验 sha256）以及 OpenAPI 双向契约（该端点 `security: []` 且列入公开端点白名单）；`cmd/artifact-gc` 进程内集成测试覆盖 dry-run/apply、环境值 vs flag 覆盖、retention=0 拒绝、flag 与目录校验、`-prune-orphans`、单行失败非 0 退出与输出不含宿主路径。
- 边界（未做/风险）：无对象存储后端（GC 只清理本地/共享目录）；无自动调度（需运维配置 cron/CronJob），无多副本 GC 互斥锁（建议只在单个运维入口运行；删除是幂等的，重复运行安全但可能重复统计）；无带宽限制/Range/断点续传；签名 URL 无一次性使用与吊销列表（轮换 secret 才整体作废）；`AEGIS_PUBLIC_BASE_URL` 必须由运维保证从目标网络可达（反向代理/防火墙/NAT 不在本批验证范围）；分发重试由目标侧负责（payload 只给 URL 与 TTL）；GC 的 `created_at` 排序在当前索引下可能对大表做排序扫描，建议低峰执行并在容量规划中评估。

### 构建缓存（批次 2：按项目/分支的 restore/save，默认关闭）

- 定位：成功构建把项目 `cachePaths` 匹配到的文件保存到服务端目录；同项目同分支的下一次构建在 clone 之后、执行任何阶段之前把它们恢复回工作区。缓存是**纯优化**：默认关闭（`AEGIS_BUILD_CACHE_DIR` 未设置时零行为变化），任何 restore/save 失败只写构建 system 日志与服务端 warning，**不改变构建状态、退出码、阶段时间线与产物**。缓存不建数据库行，只存在于磁盘目录。
- 迁移：schema v26 为**纯加法迁移**，新增 `project_cache_paths(project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE, position INTEGER NOT NULL, path TEXT NOT NULL, PRIMARY KEY(project_id, position))`。与 `project_artifact_paths` 一样不带 `tenant_id`：父项目行承载租户，读取复用同一可见性谓词；删除项目级联删除配置行，磁盘缓存目录由运维/后续 GC 清理。可滚动升级。
- 配置（开关与限额）：`AEGIS_BUILD_CACHE_DIR` 是总开关，未设置时不恢复、不保存、项目不能保存非空 `cachePaths`（400 `cache_paths_disabled`）；设置后启动创建目录（`0700`）并验证可写，失败拒绝启动且错误只点名变量、不回显路径。单缓存上限 `AEGIS_BUILD_CACHE_MAX_BYTES`（默认 1GiB，1MiB–10GiB，复用 k/m/g/t 解析）与 `AEGIS_BUILD_CACHE_MAX_FILES`（默认 10000，1–100000）；限额只约束**保存**，超限跳过保存并 warning（旧缓存保留、构建仍成功），恢复时 manifest 超过当前限额同样按缓存未命中处理。
- 项目配置：`cachePaths` 为 0–10 条相对 glob，规则与 `artifactPaths` 完全一致（`*`/`?`/`**`，`/` 分隔；绝对路径、盘符、`..`/`.`/空段、反斜杠、控制字符与非法 glob 在写事务前 400），create/get/list/update 都返回数组，归档项目只读；行替换与项目字段/阶段/审计同一事务，审计 detail 仍只有 `fields updated`，不含 glob 原文。
- 缓存键与布局：键为**项目 ID + 分支**，目录 `<AEGIS_BUILD_CACHE_DIR>/<projectID>/<sha256(branch)[:16]>/`（分支不直接进路径，避免任意 git ref 名形成嵌套路径；不同分支互不共享）。目录内 `current/` 是唯一可读缓存（`current/manifest.json` + `current/files/<工作区相对路径>`），`.staging-*`/`.previous-*` 只属于进行中的保存，重启后由下一次同键操作清理。
- 跨进程锁：同一 (project, branch) 的 restore 与 save 用 PostgreSQL **会话级 advisory lock**（独立连接上 `pg_try_advisory_lock(hashtextextended(database:schema:...:<key>,0))` 轮询，最多等待 30s）串行化，覆盖同副本并行 workers 与共享缓存目录的多副本；不同键的锁哈希/目录不同，互不阻塞。等待超时、连接失败或缓存目录不可写都只记 warning 并跳过缓存，构建继续。
- restore（clone 之后、执行阶段之前）：以 manifest 为唯一依据，只复制其中列出的文件——每个路径必须是工作区相对路径（无绝对路径/盘符/`..`/空段/控制字符），缓存侧用 `os.Root` 打开并校验普通文件与大小逐字节一致；工作区侧拒绝任何已存在的符号链接/junction 组件并用 `os.Root` 创建父目录与写入 0600，路径严格落在工作区内。缓存文件被替换/截断或工作区有链接时中止本次恢复（已恢复的前缀保留，构建继续）。恢复成功写 `restored N build cache file(s) (size)`，无条目写 `no build cache entry for this project/branch`。
- save（构建成功终态提交之后）：只在 `succeeded` 已提交后运行；按 `cachePaths` 用与产物收集相同的匹配器（普通文件、不跟随符号链接、路径不逃逸、多 pattern 去重）收集，空匹配**保留旧缓存**并 warning（一次无匹配构建不会误删可用缓存），文件数/字节超限跳过保存并保留旧缓存。收集完成后写入 `current` 的**同级临时目录**（files + manifest 全部落盘），再通过目录 rename 原子替换 `current`；旧缓存直到新缓存完整前都不动，失败/取消/重启只删除临时目录，绝不覆盖旧缓存。
- 日志与安全：restore/save 的失败 system 行只给出相对路径与操作系统原因，宿主缓存根目录/构建临时工作区替换为 `<cache root>` / `<build workspace>` 占位符，不泄露绝对路径；缓存内容不提供任何 API 下载、不被执行，只复制回构建工作区。缓存明文存储：不要把秘密写入被缓存的文件；租户隔离由项目键与项目可见性保证（缓存目录本身不含 API 入口）。
- 并行/多副本：缓存目录可以是单机挂载卷或跨主机共享文件系统；多副本必须共享同一 `AEGIS_BUILD_CACHE_DIR` 才能共享缓存（不共享则各自缓存，不互相破坏，因为锁仍按 PostgreSQL advisory lock）。同一键的并发保存由锁串行化、目录 rename 保证读者只看到完整旧/新缓存。
- 边界（本批未做）：对象存储后端、跨主机非共享目录的缓存复制、缓存内容加密/病毒扫描、保留期/容量 GC、缓存命中率指标、按构建参数（依赖锁文件哈希）细分缓存键、阶段级缓存与缓存命中/未命中对构建时长的报告。
- 测试：`internal/config` 覆盖未设置/合法目录（自动创建 0700）/目录被占用（文件）/控制字符/限额边界；`internal/dbmigrate` 从 v25 + 存量项目验证 v26 列类型、主键、position 顺序、项目外键级联与既有产物 glob 不变；`internal/projects` 覆盖未配置存储时 400（create/PATCH）、相对 glob 边界、trim/顺序、create/get/list/update 替换与清空、worker 读取、归档只读、审计不含 glob；`internal/builds`（真实 PostgreSQL）覆盖 save→restore 内容、分支隔离、失败构建不覆盖旧缓存、文件数/字节超限跳过保存、junction/符号链接拒绝与路径穿越拒绝、并行 workers 同键、不同项目不互阻塞、锁超时/缓存目录不可写仍构建成功且日志脱敏、未配置 cachePaths 零缓存日志；`internal/httpapi` 覆盖 cachePaths 回显/替换/400 `cache_paths_disabled` 与两次真实构建的 restore/save 主链路；前端 Vitest 覆盖缓存路径校验/序列化/变更检测；E2E 既有 36 例保持全绿（webServer 注入每次运行唯一 `AEGIS_BUILD_CACHE_DIR`）。

### CD 修复批次 C（E2E 稳健性、产物终态原子性、低危加固）

- 定位：审核报告 F8/F9/F10 的修复批次，不新增迁移、不改变正常路径的接口契约与状态机，只收紧边界并让 E2E 与产品列表分页行为解耦。
- F9 产物行与构建终态原子化：见「构建产物」收集生命周期——`finalizeSucceeded` 用 `WHERE status='running'` 的 CAS 与产物插入同事务；CAS 未命中（取消/中断/重启恢复抢先）不写行且删除已复制文件；插入/提交失败回滚状态并清理文件，worker 仍走 `failed` 语义。`finish` 的其它调用点（失败/取消/中断/超时/无产物成功）与重启恢复语义不变；succeeded 的“先日志后终态”顺序对外仍保持（终态事务提交后仍写 `build succeeded`，SSE 尾部静默窗口会拾取）。
- F10.1 repoUrl 内联凭据：项目 create/PATCH 与触发构建两级 400（见「私有仓库凭据」），文档与前端提示同步。
- F10.2 阶段/命令控制字符：见「多阶段构建」校验——阶段名拒绝所有控制字符；阶段命令只允许 tab/换行/回车；单行 `buildCommand` 允许 tab、拒绝其它控制字符；前端 `projectForm.ts` 与后端同规则。
- F10.3 下载文件名 bidi/格式字符：产物 API 的 `name` 与 `Content-Disposition` 都替换控制字符与 Cf（双向/格式控制符），前端下载名同样清理；单测覆盖。
- F10.4 隔离矩阵：`internal/httpapi/isolation_test.go` 的跨租户矩阵新增 repo-credential GET/PUT/DELETE、真实跨租户产物 id 的列表/下载 404、项目 JSON 中 stages/artifactPaths 的归属读取，以及“本租户项目 + 外租户真实 artifactId”创建部署统一 400 `validation_failed`（与不存在 id 同响应，防枚举）；两租户都插入真实 `build_artifacts` 行，矩阵不是空接口断言。
- F10.5 构建日志路径：产物收集失败的 system 日志在写入前把宿主产物根目录/构建临时工作区替换为 `<artifact root>` / `<build workspace>` 占位符（相对产物路径与操作系统原因保留），测试用真实 `MkdirAll` 失败路径断言日志不含宿主绝对路径。
- F10.6 OpenAPI：`Deployment.artifact` 改为 `type: object` + `allOf` + `nullable: true`，`openapi_test.go` 新增“nullable 必须有同层 type”的 lint；路由/security/枚举双向校验不变。
- 测试：`internal/builds` 新增 4 个终态/清理/日志路径用例与 `displayArtifactName` 用例，`internal/projects`/`internal/httpapi` 新增 userinfo 与控制字符 400 用例，`internal/httpapi` 扩充隔离矩阵；全量 `go test -race -p 1 ./...` 通过。E2E 侧新增 `tests/e2e/projectHelpers.ts`（UI 创建 + API 查 id、按 id 深链、分页列表按唯一名称找行、行触发构建），重构项目/用户/部署目标相关用例不再依赖列表行/顺序；**不重置 E2E 数据库连续跑两遍 `npx playwright test` 均 36 passed**（第二遍使用累积数据，验证唯一后缀与分页无关定位）。
- 本批边界（未做/风险）：产物内容不随部署分发到目标（目标拿不到产物文件/下载地址，需要时由目标侧另行拉取）；产物行/文件被清理后历史部署仅剩快照、无法下载（无部署级保留期或 GC，与批次 H3 相同）；无跨部署/跨构建产物复用 UI；回滚只继承源部署快照，不核对被恢复版本对应的产物；多个产物需要拆成多次部署记录或后续批次支持。


### 部署审批（P4.3）

- 命中 `AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS` 的环境：创建部署或回滚时在**同一事务**写入 `awaiting_approval` 部署、`pending` 审批（`expiresAt = now + AEGIS_APPROVAL_TTL`）、`deployments.approval_id`，并写 `deployment.create`（或 `deployment.rollback`）与 `approval.request` 两条审计。其余环境保持 `queued` 直接执行。变量未设置时默认 `production`；显式设为空值（含只有逗号/空白）时关闭审批，此时配置层返回非 nil 空切片，不会回落到 `production` 默认值。
- 审批接口全部 admin-only：`GET /api/v1/approvals?status=&limit=&offset=`（按创建时间倒序，可按 pending/approved/rejected/expired 过滤）、`POST /api/v1/approvals/{id}/approve`（body `{}`）、`POST /api/v1/approvals/{id}/reject`（body `{reason?}`，reason 可选、trim、单行、≤512 字节）。
- 批准：审批 `approved`，部署 `awaiting_approval → queued` 并立即唤醒 worker；重复批准返回同一审批（200）且不重复写审计。拒绝：审批 `rejected` + reason，部署 `rejected`（detail `approval rejected`）；重复拒绝同样幂等。
- 冲突：非 pending 审批、或审批对应部署已不再 `awaiting_approval`（例如已被取消）时返回 409；此时审批保持 pending，由过期扫描关闭。
- 过期：持租约 worker 每 30s（接管时先跑一次）扫描 `pending AND expires_at <= now`，每批最多 100 条、`FOR UPDATE SKIP LOCKED`；审批置 `expired`（reason `approval expired`），部署置 `rejected`（detail `approval expired`），并为每行写 `approval.expire` 审计（actor 为空）。
- 取消交互：取消 `awaiting_approval` 部署时，同一事务把审批置 `expired`（reason `deployment cancelled`，decided_at=now）并写 `approval.expire`；重复取消不会重复记账。审批状态机没有 cancelled，因此复用 `expired`。
- 审计：`approval.request`（detail `deployment=<id>`）、`approval.approve`（`deployment=<id>`）、`approval.reject`（`deployment=<id> reason=<...>` 可选）、`approval.expire`（`deployment=<id> reason=approval expired|deployment cancelled`），objectType `approval`。
- 本批边界：多级会签仍未实现；前端审批页面已接入（#42）；通知渠道见 P4.4。

### 审批通知（P4.4）

- 可选配置：`AEGIS_APPROVAL_WEBHOOK_URL` 非空时启用；为空时完全不写 outbox，启用后只对新事件入队、不回填历史审批。URL 必须是 http(s)，除回环地址外只允许 https，且禁止 userinfo/fragment。`AEGIS_APPROVAL_WEBHOOK_SECRET` 可选（16–256 字节），配置后对**原始 JSON 请求体**计算 HMAC-SHA256，写入 `X-AegisFlow-Signature: sha256=<hex>`；`AEGIS_APPROVAL_WEBHOOK_TIMEOUT` 默认 5s、最大 30s。
- 事件：`approval.requested`、`approval.approved`、`approval.rejected`、`approval.expired`。请求与三种终态在**审批状态变更的同一事务**写入 `approval_notifications` outbox，payload 记录事件发生时的审批、部署编号、项目名、目标、环境、版本与状态；不包含目标凭据、服务凭据、Cookie 或令牌。
- 投递：独立 notifier 轮询 outbox（不占部署 worker 租约），每行按 `FOR UPDATE SKIP LOCKED` 领取，多个副本可并行；成功 2xx 置 `delivered`。失败按 10s 起的指数退避重试，最多 8 次，之后置 `failed` 并保留脱敏后的 `last_error`。语义是**至少一次**：接收方应按 `X-AegisFlow-Delivery`（同时是 payload `deliveryId`）幂等去重。
- 通道复用（P5-A E4，审查通知）：同一 `AEGIS_APPROVAL_WEBHOOK_URL`/`AEGIS_APPROVAL_WEBHOOK_SECRET`/`AEGIS_APPROVAL_WEBHOOK_TIMEOUT` 现在同时投递 `review.requested|approved|rejected|cancelled` 事件；接收方按 `X-AegisFlow-Event` 前缀路由。审查通知使用独立 outbox `review_notifications`，由 reviews 包的 notifier 投递，签名、header 与重试语义与审批通知完全一致（见「审查中心」）。不新增出站配置。
- 可观测与边界：日志只记录审批 id、事件、尝试次数与 `http <code>`/`network error`，不记录 URL、签名密钥或 payload；通知失败不回滚、不改变审批或部署状态。没有管理 API、手动重放或通知历史页面；失败行保留在表中供运维排查。
- 审计：通知 outbox 与审批审计同事务；不新增一条独立审计动作，避免把投递重试写进业务审计。OpenAPI 无新增路由。

### 审查中心（P5-A，门禁式）

- 定位：对项目的一次变更（版本标签或外部构建链接）发起审查，由项目 maintainer 批准或拒绝，全程审计，并允许发起人/维护者取消；E2 起审查可作为部署门禁（见上节与「审查门禁」）。E4 起外部扫描/审查工具可通过**签名入站接口**回写只读结果，审查事件进入既有审批 Webhook 通知通道；本平台仍不自研扫描或 AI 审查引擎。
- 接口：`POST|GET /api/v1/projects/{projectId}/reviews`、`GET /api/v1/reviews`（全局列表，任何已登录角色，按项目可见性过滤，支持 `projectId`/`status`/分页）、`GET /api/v1/reviews/{id}`、`POST /api/v1/reviews/{id}/approve|reject|cancel`。发起复用项目写权限叠加（admin，或可写项目的 member）；批准/拒绝要求**全局 admin 或该项目 maintainer**（`projects.AuthorizeDecide`，比写权限更严：public 项目的普通 member 不能决策）；取消允许发起人本人，或 admin/maintainer。列表与详情按项目可见性过滤，不可见一律 404；全局列表按可见性过滤而非 404，`projectId` 过滤时不可见项目返回空列表（与 `GET /api/v1/deployments` 同语义，不可枚举）。
- 字段：`subject` 必填、3–200 字节、单行（trim 后校验）、`description` ≤2000 字节、`version` ≤64 字节单行（trim）、`externalUrl` 可选、仅 http(s)、禁止 userinfo/fragment、≤2048 字节；`externalUrl` 只做展示与校验，服务端不抓取。`number` 是项目内自增序号，在 `projects` 行锁下从 `review_count` 分配（与构建/部署编号同一模式）；并发创建不会重号。
- 状态机：`pending → approved | rejected | cancelled`，终态不可变。批准/拒绝/取消都只接受 pending，其余状态返回 409；重试已处于目标终态的请求幂等返回 200 与同一结果，且不重复写审计。`decidedBy/decidedByName/decidedAt` 记录决策（取消也记录取消人与时间），`reason` 保存批准的可选理由/拒绝的必填理由；取消不带理由，pending 时这些字段在 JSON 中省略。
- 审计：`review.request`（detail `project=<id> number=<n>`）、`review.approve`/`review.reject`/`review.cancel`（objectType `review`，detail 只写 `number=<n>` 及 reason（如有）），四项审计与编号分配、状态变更在同一事务提交；subject/description/version/externalUrl 正文不进入审计。重复的幂等请求不重复记账。
- 迁移：schema v11 新增 `reviews` 表、`projects.review_count`、`UNIQUE(project_id,number)` 与 `(project_id,status,created_at)`、`(status,created_at)` 索引；`project_id` 外键级联删除。schema v12 为 `deployments` 增加可空 `review_id`（引用 `reviews(id)`，`ON DELETE SET NULL`）与部分索引，部署可快照其审查门禁来源。schema v13（E4）新增 `review_external_results`（`delivery_id` 全局唯一、`UNIQUE`/索引 `(review_id,received_at DESC,id)`）与 `review_notifications` 通知 outbox（`UNIQUE(review_id,event)`、索引 `(status,next_attempt_at,id)`）；两表 `review_id` 外键均级联删除。
- 外部结果回写（P5-A E4，入站）：`POST /api/v1/reviews/{id}/external-results` 是**无会话的机器接口**，由 `AEGIS_REVIEW_WEBHOOK_SECRET`（16–256 字节，未设置时该接口返回 503 且消息为 `review results are not configured`，设置不合法启动失败）做 HMAC 保护。必填头：`X-AegisFlow-Timestamp`（Unix 秒，与服务器时间差 ≤300s，否则 401）、`X-AegisFlow-Signature: sha256=<hex HMAC-SHA256(secret, timestamp + "." + rawBody)>`、`X-AegisFlow-Delivery`（8–128 字符 `[A-Za-z0-9._-]`，幂等键）；body 为严格 JSON `{source,verdict,summary?,url?}`（≤16 KiB，未知/`null` 字段拒绝）。校验：`source` 必填 1–64 字节单行、`verdict ∈ passed|failed|warning`、`summary` ≤500 字节（保留换行、去除其他控制字符）、`url` 可选 http(s)、无 userinfo/fragment、≤2048 字节。签名/时间戳/头缺失或格式非法统一 401；未知审查 404；非法字段 400；同一 `deliveryId` 重复回写幂等返回 200 + 既有记录（不新增）。**外部结果只作为附加证据，不改变审查状态机，也不影响部署门禁判定**。
- 外部结果读取（P5-A E4）：`GET /api/v1/reviews/{id}/external-results` 为 Bearer 接口，沿用项目可见性（不可见/不存在 404），按 `receivedAt` 倒序最多返回 50 条 `ReviewExternalResult`；响应不含签名头或密钥。
- 审查通知（P5-A E4，出站）：`review.requested`（创建）、`review.approved`/`review.rejected`（决策）、`review.cancelled`（取消）在**与状态变更/审计同一事务**写入 `review_notifications` outbox，`UNIQUE(review_id,event)` 保证幂等重复不重复入队；重试/幂等决策路径在入队前已返回，不会产生第二条事件。payload 为 `{deliveryId,event,occurredAt,project:{id,name},review:{id,projectId,number,subject,description,version,status,requestedBy,requestedByName,decidedBy?,decidedByName?,reason?,externalUrl?}}`，不含凭据、Cookie、令牌或请求头。投递复用审批通道：`X-AegisFlow-Event`/`X-AegisFlow-Delivery`/`X-AegisFlow-Signature: sha256=...`（对 payload JSON 本体签名，与审批一致），1s 轮询、每次最多 20 条、`FOR UPDATE SKIP LOCKED` + claim lease、10s 起指数退避上限 1h、最多 8 次，成功置 `delivered`、失败记 `last_error` 并按 pending/failed 落库；通知失败不回滚审查状态，也不写业务审计动作。notifier 在 reviews 依赖存在且 webhook URL 配置时随 `cmd/server` 信号上下文启动/退出。
- 本批边界（P5-A E4）：外部结果不可编辑/删除、不做多来源聚合或按 verdict 自动改门禁；通知没有管理 API、手动重放或历史页面；前端审查详情页已回显外部结果（来源、verdict 徽章、摘要与报告外链，E4B 已交付）。

### 安全扫描与攻击防御事件（P5 剩余模块批次 A）

- 定位：**集成优先，不自研扫描/检测引擎**。外部扫描或检测工具通过签名入站接口回写结果，AegisFlow 只负责登记、可见性、审计与展示；扫描结果只读，防御事件由管理员确认。两个入站接口共用 `AEGIS_INGEST_WEBHOOK_SECRET`（16–256 字节，未设置时两者返回 503 且消息为 `ingest is not configured`，设置不合法启动失败），与审查外部结果的 `AEGIS_REVIEW_WEBHOOK_SECRET` 相互独立，权限不串用；读取接口不依赖该密钥。
- 签名与防重放（与 E4 完全一致）：必填头 `X-AegisFlow-Timestamp`（Unix 秒，与服务器时间差 ≤300s，否则 401）、`X-AegisFlow-Signature: sha256=<hex HMAC-SHA256(secret, timestamp + "." + rawBody)>`（对原始请求体字节签名）、`X-AegisFlow-Delivery`（8–128 字符 `[A-Za-z0-9._-]`，全局幂等键）。body 为严格 JSON（≤16 KiB，未知/`null` 字段拒绝，`Content-Type: application/json`）；缺头、签名错误、时间戳越界或格式非法统一 401；`delivery_id` 重复回写返回 200 + 既有记录（不新增），首次 201。
- 扫描（`POST /api/v1/projects/{id}/scans`）：`source` 必填 1–64 字节单行；`tool`/`version` 可选、≤64 字节单行；`verdict ∈ passed|failed|warning`；`summary` ≤1000 字节（保留换行、去除其他控制字符）；`reportUrl` 可选 http(s)、无 userinfo/fragment、≤2048 字节，仅展示不抓取。`delivery_id` 全局唯一、`project_id` 外键级联删除。读取：项目内列表（`GET /api/v1/projects/{id}/scans?verdict=&limit=&offset=`，不可见项目 404）、全局列表（`GET /api/v1/scans?projectId=&verdict=&limit=&offset=`，admin 全量、其他角色按项目可见性过滤，不可见 `projectId` 过滤返回空页）、详情（`GET /api/v1/scans/{id}`，不可见/不存在 404）。Scan JSON 含 `projectName`（从 projects join），不含签名头或密钥。
- 防御事件（`POST /api/v1/security-events`）：`source` 必填 1–64 字节单行；`severity ∈ low|medium|high|critical`；`eventType` 必填 1–64 字节单行；`summary` 必填 1–1000 字节；`occurredAt` 可选 Unix 秒（默认 now，不得晚于 now+300s）；`detailsUrl` 同 reportUrl 规则。事件为全局对象：`GET /api/v1/security-events?severity=&status=&source=&limit=&offset=`（按 occurredAt 倒序）、`GET /api/v1/security-events/{id}`、`POST /api/v1/security-events/{id}/ack`（body `{}`）全部 admin-only，member/viewer 403。确认把 open→acknowledged，记录 `acknowledgedBy/acknowledgedByName/acknowledgedAt`，与 `security_event.ack` 审计同事务（objectType `security_event`，detail 只写 id/severity/eventType，不含 summary 原文）；重复确认幂等 200 且不重复审计；不存在 404。
- 迁移：schema v14 新增 `scans`（`delivery_id` 唯一，索引 `(project_id,received_at DESC,id)`、`(verdict,received_at DESC)`）与 `security_events`（索引 `(status,occurred_at DESC,id)`、`(severity,occurred_at DESC)`）；`scans.project_id` 外键级联删除。签名验证留在 httpapi（三个入站接口复用同一验签/读取辅助），业务包不依赖 Gin。
- 本批边界：不自研扫描/检测引擎、不做扫描引擎编排、结果聚合看板或按扫描 verdict 自动改部署门禁；扫描结果不可编辑/删除；防御事件没有关闭/忽略状态或批量确认。前端：`/scans` 列表与详情、`/defense` admin-only 列表与确认已接入。

### 知识库与独立密钥管理（P5 剩余模块批次 B）

- 知识库定位：**纯文本 / Markdown 原文存储**，服务端只做校验与持久化，不自研富文本编辑器、不做服务端渲染；安全渲染由客户端负责（禁用原始 HTML、链接协议白名单）。读取对所有已登录角色开放，写入仅全局 admin。
- 接口与校验：`GET /api/v1/knowledge?q=&limit=&offset=`（按 `updated_at DESC,id DESC` 倒序，q 为 title ILIKE 子串且 `%`/`_`/`\` 按字面转义、`ESCAPE '\'`，limit 1–100 默认 20；列表投影不含 body）、`POST /api/v1/knowledge`、`GET|PUT|DELETE /api/v1/knowledge/{id}`。字段：title 必填 1–200 UTF-8 字节单行（trim）；body ≤102400 字节、合法 UTF-8、不含 NUL，原样保存（换行/缩进对 Markdown 有意义）；tags 可选 ≤200 字节单行逗号分隔，服务端清洗为规范形式（逐项 trim、内部空白折叠、丢弃空项、逗号无空格连接）。body 的传输上限为 256 KiB JSON（转义膨胀余量），业务上限仍是 100 KiB。
- 知识库审计与迁移：schema v15 新增 `knowledge_docs`（索引 `(updated_at DESC, id)`；`created_by`/`updated_by` 是操作者快照而非外键）。`knowledge.create` / `knowledge.update` / `knowledge.delete` 与数据变更同事务写入 `auth_audit`（objectType `knowledge_doc`），detail 只写 id 与 title，正文永不进入审计；删除是硬删除。
- 独立密钥管理定位：与部署目标凭据共用 `AEGIS_SECRET_KEY`，但**值只写不读**——没有任何接口返回明文或密文，列表只返回元数据。全部接口 admin-only（`GET /api/v1/secrets`、`POST /api/v1/secrets`、`PUT|DELETE /api/v1/secrets/{id}`），member/viewer 403。
- 加密方案：AES-256-GCM，密文布局 `[12 字节随机 nonce][ciphertext+tag]`，AAD 为 `aegisflow:secrets:<id>`（密文不能跨行复用），每次写入使用新随机 nonce（相同值不产生相同密文）。`secrets` 表含 `ciphertext BYTEA`、`key_version INTEGER`（每次轮换 +1，仅记录轮换代次）与创建人/时间；**本批不做多密钥迁移逻辑**：更换 `AEGIS_SECRET_KEY` 后旧密文不可解，但值本就不读回，因此只影响历史行的可解析性，文档如实说明该边界。
- 密钥校验与未配置行为：name 1–128 UTF-8 字节单行（trim，唯一，重复 409）；value 1–4096 UTF-8 字节，仅存在于请求体，不进入日志、错误或审计。未配置 `AEGIS_SECRET_KEY`（base64 恰好 32 字节）时，创建与轮换返回 503 且消息为 `secrets are not configured`（`error.code=secrets_not_configured`），列表与删除仍可用；配置值非法时启动失败。密钥审计 `secret.create` / `secret.update` / `secret.delete`（objectType `secret`）与写入/轮换/删除同事务提交，detail 只写 id/name，绝不含值或密文。
- 前端：`/knowledge` 列表（标题搜索、服务端分页、标签、空态/加载/中文错误）与 `/knowledge/:id` 详情（安全 Markdown 渲染、标签、创建/更新时间；管理员可新建/编辑/删除）；`/keys` 密钥管理仅管理员可见（导航隐藏 + 路由守卫 + 服务端角色强制），列表只显示名称/创建人/创建与轮换时间，新建为 name + 值密码框 + 二次确认，轮换与删除二次确认，保存后提示值不可再查看。Markdown 渲染在客户端使用 `marked` + `DOMPurify`：原始 HTML token 一律转义为文本（XSS payload 按文本显示）、链接仅允许绝对 http(s) 并强制 `rel="noopener noreferrer"`、图片降级为 alt 文本，DOMPurify 再按标签/属性白名单清洗。
- 本批边界：知识库不提供版本历史、附件、富文本编辑器或服务端渲染；密钥管理不提供值读取、密钥使用方绑定、多密钥轮换迁移、过期提醒或访问审计之外的审批流。

### 项目自动化策略与审计 CSV 导出（P5 剩余模块批次 C）

- 定位：策略是**数据库配置**（不新增环境变量），按项目叠加在既有门禁之上，只会加严不会放松：`requireReview=true` 时无论目标环境是否在 `AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS` 中，创建与回滚部署都必须关联同项目 `approved` 审查；`requiredScanVerdict=passed` 时项目**最新一条扫描**（`received_at DESC, id DESC`，与扫描列表同排序）必须存在且 `verdict=passed`。两者默认关闭；**无策略行等价于默认策略**，升级后既有部署行为完全不变。
- 门禁顺序：环境审查门禁与项目策略先合成审查门禁 → 最新扫描门禁 → 既有审批状态机。失败统一映射为 400 `validation_failed`（扫描门禁错误信息包含 `scan gate` 提示，不含扫描内容）；创建与回滚都走同一套门禁，命中策略时 `deployment.create` / `deployment.rollback` 的审计 detail 追加 ` policy=<projectId>`。
- 接口与权限：读取 `GET /api/v1/projects/{id}/policy` 对所有项目可见者开放（无行返回默认值）；写入 `PUT` 复用审查中心的决策权限（`projects.AuthorizeDecide`：全局 admin 或该项目 maintainer，public 项目普通 member 不能写），不可见项目 404、可见无权 403。请求体为严格 JSON，`requireReview` 与 `requiredScanVerdict` 都必填（缺字段 400 `invalid_request`，未知/null 字段同样拒绝），枚举非法 400 `validation_failed`。upsert 与 `policy.update` 审计（objectType `policy`，detail 只写 `projectId` 与两个门禁值）在同一事务提交。
- 迁移：schema v16 新增 `project_policies`（`project_id` 主键、外键级联删除，`require_review BOOLEAN NOT NULL DEFAULT false`、`required_scan_verdict TEXT NOT NULL DEFAULT 'none' CHECK(...)`、`updated_by`/`updated_at`）。实现位于 `internal/policies`（不依赖 Gin，读写在调用者事务内进行）：`DeploymentGate` 返回纯量门禁输入，`internal/deployments` 通过 `PolicyGate` 接口注入以避免包循环。
- 前端：项目列表「策略」入口打开 `/projects/:id/policy`（admin/maintainer 可编辑，其他角色只读并有说明），保存成功提示、失败中文映射；部署表单在选择项目后加载该策略，`requireReview`/`requiredScanVerdict` 生效时显示中文提示，默认关闭时体验不变。既有全局 `/policies` 入口仍是未实现占位（策略按项目配置）。
- 审计 CSV 导出：`GET /api/v1/audit/export.csv`（admin-only，非 admin 403、未登录 401）复用审计列表的筛选语义与 `from`/`to` 格式，返回 `text/csv; charset=utf-8` 并带 `Content-Disposition: attachment; filename="audit-YYYYMMDD-HHMMSS.csv"`。CSV 按 RFC 4180 转义（逗号/引号/换行，记录以 CRLF 结束），表头固定为 `id,createdAt,action,objectType,objectId,result,actor,detail`（createdAt 为 RFC3339 UTC，actor 优先用户名、为空时回退 id），最多导出 10000 行，超出时响应头 `X-Audit-Truncated: true`；无匹配仍返回表头行。导出不含 `requestId` 列、请求正文、凭据、令牌或 Cookie，detail 沿用审计既有的脱敏内容。前端设置页审计面板的「导出 CSV」按钮带上当前筛选，通过带 Bearer 的 fetch 下载 Blob（文件名含日期时间），导出中禁用按钮、失败中文提示、截断时提示缩小筛选范围。
- 本批边界：策略不提供定时自动触发、跨项目继承/优先级、审批豁免或按扫描工具细分；CSV 导出为一次性有界查询（未做逐行流式输出）；策略变更立即影响之后的创建与回滚，已存在部署不受影响。

### OIDC 单点登录（P5 剩余模块批次 D）

- 定位：标准 OIDC **授权码 + PKCE（S256）** 单点登录。未配置 `AEGIS_OIDC_ISSUER` 时功能完全关闭：登录页行为不变、`/auth/oidc/config` 返回 `enabled=false`（不泄露 issuer），`start`/`callback` 返回 503（文档化选择：便于区分「未配置」与「路径错误」）。启用时启动阶段完成 provider discovery，失败拒绝启动。
- 协议：`GET /start` 生成 32 字节 state/nonce 与 43 字节 PKCE verifier，把 `SHA-256(state)`+nonce+verifier+redirectTo+10 分钟过期写入 `oidc_login_states`，设置一次性 `aegis_oidc_state` Cookie（HttpOnly、SameSite=Lax、Path=/api/v1/auth/oidc、Max-Age=600；Secure 由 `AEGIS_COOKIE_SECURE` 显式控制），302 到授权端点。`GET /callback` 是 OIDC provider 的顶级跨站 GET 回跳（全局 `Sec-Fetch-Site: cross-site` 拒绝只对这一条路径豁免，CSRF 由一次性 state Cookie + 原子消费的 state 行承担），先常量时间比较 query state 与 Cookie，再原子消费 state 行（`UPDATE ... WHERE consumed_at IS NULL AND expires_at > now RETURNING`，重放/过期/缺失一律 `state_expired`），用 verifier 换取 id_token：为配置了 secret 的客户端附加 `client_secret_post`，否则 public client PKCE；token/discovery/JWKS 请求有超时、256 KiB 响应上限且拒绝跟随 3xx。
- 出站 TLS：discovery、JWKS 与 token 三个请求共用部署级 `AEGIS_TLS_*` 配置（批次 G3）。私有 CA 通过 `AEGIS_TLS_CA_FILE` 信任，`AEGIS_TLS_MIN_VERSION` 控制下限；未配置时使用系统根证书与 TLS 1.2 下限。`AEGIS_TLS_INSECURE_SKIP_VERIFY=true` 会同样作用于 OIDC，仅限调试，生产必须改用 CA bundle。详见 [部署说明](../deploy/README.md)「出站 TLS 与私有 CA」。
- id_token 校验（无部分信任路径）：RS256（拒绝其他 alg）、JWKS 按 kid 取钥（未知 kid 刷新一次以支持轮换；仅接受 RSA 2048–8192 位、`use` 为空或 sig、`alg` 为空或 RS256）、`iss` 精确等于配置 issuer、`aud` 含 client_id、`exp` 必填与 `iat`/`nbf` 校验（±60s 时钟容差）、nonce 常量时间匹配、`azp`（如存在）等于 client_id、`email_verified=true` 且 email 非空合法。失败按固定错误码 302 `/login?sso_error=...`，不包含 IdP 错误原文、令牌或 claims。
- 账号关联与自动开通：按验证后 email 大小写不敏感匹配 `auth_users.email`（空 email 不参与，绝不按用户名推测身份）。匹配到账号：禁用返回 `account_disabled`，否则复用密码登录的 session/refresh/审计路径（同样的 Cookie 属性、非持久会话、同一张 session 表）；未匹配且 `AEGIS_OIDC_AUTO_PROVISION=true` 时创建**全局 member**（永不 admin/viewer，用户名取 preferred_username/email local part、冲突加随机后缀，密码为随机不可用值，displayName 取 name 并清洗），与 `user.create`、`auth.login` 审计同事务；否则 `account_not_found`。并发首登同一 email 由唯一 email 索引收敛到同一账号。
- 限流与审计：`start`/`callback` 与密码登录共用 Redis 登录限流（fail-closed，Redis 故障 503，无进程内 fallback）；成功登录 `auth.login` detail `method=oidc`，自动开通追加 `user.create`（detail 仅 `method=oidc`），失败也写 `auth.login` 失败审计（detail 仅 `method=oidc code=<固定错误码>`，不含 email/令牌/claims/IdP 原文）。
- 迁移：schema v17 新增 `oidc_login_states`（`state_hash` 主键、`nonce`/`code_verifier`/`redirect_to`/`expires_at`/`consumed_at`/`created_at`，`expires_at` 索引，start 时顺带删除过期行）与 `auth_users.email`（`lower(email)` 部分唯一索引，`email <> ''`）。
- 迁移：schema v18 新增 `tenants`（`id` 主键、`slug` 唯一、`name`、`status` active/suspended、时间戳；迁移内 seed 固定 id `tenant_default_0000000000000001`、slug `default`、name `Default`），为 `auth_users`/`auth_sessions`/`auth_audit` 增加回填默认租户的 `tenant_id` NOT NULL 外键、为 `oidc_login_states` 增加可空 `tenant_id` 外键；`auth_users` 的全局用户名/邮箱唯一索引替换为租户内唯一 `(tenant_id, lower(username))`、`(tenant_id, lower(email))`（email 非空部分索引）；`auth_audit` 增加 `(tenant_id, created_at DESC, id)` 索引并保留既有筛选索引。业务表（projects/builds/deployments 等）**不在本迁移加 tenant_id**：阶段 F1 没有任何开通第二租户的入口，业务隔离查询与租户 CLI 在下一批同一 PR 上线，保证“能建第二租户的那一刻”业务隔离已生效。
- 前端：登录页加载 `/auth/oidc/config`，启用时在密码表单上方显示「{label}」按钮，同窗口跳转 `/api/v1/auth/oidc/start?redirectTo=<站内 returnTo>`；未启用或探针失败时页面与之前完全一致（无按钮、无占位）。`?sso_error=` 由前端映射中文提示（状态过期/账号未开通/账号已禁用/单点登录暂不可用等），随后从地址栏清除该参数。
- 测试：配置校验单测；`internal/oidc` 的 discovery/SafeRedirectTo/PKCE/state 单测；`internal/httpapi` 使用 httptest 假 IdP（crypto/rsa、discovery/JWKS/authorize/token，token 端点校验 PKCE）覆盖未启用/启用、state Cookie 缺失/不一致/重放/过期、nonce/aud/iss/exp/iat/nbf 与 ±60s 容差、email 未验证、账号关联成功（Cookie+审计）、禁用账号、自动开通开关、admin 不自动创建、开放重定向、kid 轮换/未知 kid、token 端点失败；`internal/oidc/tls_test.go`（批次 G3）另起 httptest TLS 假 IdP，覆盖私有 CA 配置下 discovery/token/JWKS 全链路成功、未配置 CA 时启动发现失败、insecure 覆盖可达。可选 E2E（`AEGIS_E2E_OIDC=1`）启动本地假 provider，验证浏览器内授权码+PKCE 登录成功与 member 角色。
- 本批边界：不联调真实 IdP、不做 LDAP/多租户、不做 RP-Initiated Logout 或单点登出、不使用 IdP access token/userinfo；管理员维护 `email` 的接口/界面未做（本批 email 由自动开通写入，存量账号需后续批次或 SQL 关联）；`email_verified` 仅接受 JSON 布尔值。
### LDAP 目录认证（阶段 G）

- 定位：可选的**真实目录认证**（LDAP v3 简单 bind + subtree 搜索）。未配置 `AEGIS_LDAP_URL` 时功能完全关闭：登录页与密码登录行为不变、`/auth/ldap/config` 返回 `enabled=false`（不泄露 URL/BaseDN/过滤器）、`/auth/ldap/login` 返回 503（与 OIDC 相同的文档化选择，便于区分「未配置」与「路径错误」）。**不新增数据库迁移**：目录数据不落库，本地只做账号关联。批次 G1 增加可选的**目录组→租户角色映射**（`AEGIS_LDAP_SYNC_ROLES`，默认关闭，关闭时与阶段 G 完全一致）。
- 配置（启动校验，失败拒绝启动）：`AEGIS_LDAP_URL` 为启用开关（`ldaps://`/`ldap://`，绝对 URL、无 userinfo/path/query/fragment、≤2048B；非 loopback 明文 `ldap://` 必须配 StartTLS）；`AEGIS_LDAP_STARTTLS`（默认 false，与 ldaps 互斥）；`AEGIS_LDAP_BIND_DN`/`AEGIS_LDAP_BIND_PASSWORD`（成对配置服务账号，或都留空匿名搜索）；`AEGIS_LDAP_BASE_DN`（必填，合法 DN）；`AEGIS_LDAP_USER_FILTER`（默认 `(uid={username})`，必须恰好一个 `{username}` 且语法合法）；`AEGIS_LDAP_USERNAME_ATTRIBUTE`/`AEGIS_LDAP_EMAIL_ATTRIBUTE`/`AEGIS_LDAP_DISPLAY_NAME_ATTRIBUTE`（默认 uid/mail/cn）；`AEGIS_LDAP_GROUP_ATTRIBUTE`（组属性名，默认 `memberOf`，也可配 `isMemberOf` 等；仅映射启用时读取）；`AEGIS_LDAP_ADMIN_GROUPS`/`AEGIS_LDAP_VIEWER_GROUPS`（组 DN 列表，默认空；每项 trim 后非空、≤1024B、最多 50 项；DN 非法或同一组出现在两个列表时启动失败）；`AEGIS_LDAP_SYNC_ROLES`（默认 false；需同时配置至少一个组列表才启用映射）；`AEGIS_LDAP_AUTO_PROVISION`（默认 false）；`AEGIS_LDAP_LABEL`（默认 `LDAP 登录`）；`AEGIS_LDAP_TIMEOUT`（默认 5s，上限 30s）。只设置 URL 之外的任一 LDAP 变量会启动失败（fail closed）。组 DN 自身含逗号，多个组用分号 `;` 分隔（推荐），或用逗号分隔且每个 DN 用双引号包裹（CSV 形式）；否则按单个完整 DN 解析。
- 流程（每次尝试一个总 deadline，请求取消即关闭连接）：建立 `ldaps://`/StartTLS 连接（使用系统根证书或 `AEGIS_TLS_CA_FILE` 私有 CA，`AEGIS_TLS_MIN_VERSION` 默认 TLS 1.2 下限）→ 可选服务账号 bind → 以 RFC 4515 转义后的登录名替换 `{username}` 搜索（BaseDN、wholeSubtree、sizeLimit=2；条目 0 或多于 1 统一 401；映射启用时同时请求组属性）→ 用匹配条目 DN + 用户密码重新 bind 验证 → 读取属性：身份属性单值（≤1024B，控制字符视为不可用；邮箱不可用按缺失处理，用户名缺失回退为提交的登录名）；组属性多值，最多 100 项，超长/含控制字符的值丢弃、超过 100 项截断（只记脱敏计数日志，不阻塞登录）。
- 账号关联（复用 F1 租户语义）：有 `tenantSlug` 时仅在该租户内按目录邮箱或目录用户名（大小写不敏感）匹配；无 `tenantSlug` 时跨租户匹配，唯一命中登录、多命中 400 `tenant_required`、0 命中进入自动开通判断。目录 bind 成功但本地无账号 → 403 `account_not_found`（未知租户同此，不泄露存在性）；账号禁用 → 403 `account_disabled`；租户 suspended 按 `account_disabled` 处理（与 OIDC 一致）。`AEGIS_LDAP_AUTO_PROVISION=true` 且目录返回合法邮箱时创建 **member（永不 admin/viewer）**：有 slug 写入该租户，否则写入默认租户（`AEGIS_DEFAULT_TENANT_SLUG`，启动已保证 active）；用户名由目录用户名/邮箱 local part 清洗派生、冲突加随机后缀；密码为随机不可用值（bcrypt 后丢弃明文）；目录无合法邮箱时拒绝开通（403 `account_not_found`，消息明确要求邮箱）。组映射不放宽开通权限：即使目录组映射为 admin/viewer，开通事务仍只创建 member，并在 `user.create` 审计 detail 追加 `role=member mapped=<role> reason=auto-provision-member-only`，创建当次登录恒为 member；要目录组映射出 admin/viewer，本地账号必须事先创建。
- 组→角色映射（批次 G1，默认关闭）：仅当 `AEGIS_LDAP_SYNC_ROLES=true` 且 admin/viewer 组列表至少一项非空时启用；否则不读取组属性、角色不变。启用后每次 LDAP 登录成功对**已有本地账号**同步：命中 admin 组 → `admin`，否则命中 viewer 组 → `viewer`，都不命中或组属性缺失/为空 → `member`（admin 优先）。匹配**大小写不敏感、按完整 DN 结构化规范化**（两侧按 RFC 4514 解析；忽略分隔符周围空格与属性类型大小写、多值 RDN 顺序无关、转义逗号不当作分隔符），**不做 CN 子串匹配**；目录组值只在内存比较，不落库、不写审计。角色变化复用 `user.role_change` 审计，detail 为 `<旧角色> -> <新角色> method=ldap`（不含 DN）；无变化不写审计。角色更新在会话事务前独立事务完成并持有 `users` advisory 锁，复用**租户内最后管理员保护**：目录要求降级最后一个启用中 admin 时保留原角色、**登录照常成功**，并写 `user.role_change` + `result=failure` 安全告警审计（detail `last admin protection: keep role=admin requested=<role> method=ldap`）。登录响应、`/auth/me` 与 refresh 都返回同步后的最新角色。
- Session 与审计：复用密码登录同一条 session/refresh 签发路径与 Cookie 属性，目录表单无「保持登录」→ 非持久会话 Cookie；响应 user 含 `tenant:{id,slug,name}`。成功登录写 `auth.login`（detail `method=ldap tenant=<slug>`），自动开通在同一事务追加 `user.create`（detail `method=ldap`，组映射被忽略时含说明字段），角色同步写 `user.role_change`（detail 含 `method=ldap`）。审计、日志与错误不含口令、服务账号凭据、DN、组 DN 列表、目录地址或邮箱；目录失败按固定 category 只写结构化日志，不写审计表。
- 安全属性：登录名进入过滤器前 RFC 4515 转义（防 LDAP 注入）；凭证错误/未知用户/目录歧义/条目属性不可用统一 401；目录不可达、超时、StartTLS 失败、服务账号 bind 失败统一 503 `dependencies_unavailable`（不泄露内网地址与目录诊断）；组属性最多 100 项、单项 ≤1024B，超标只截断/丢弃并记录脱敏计数日志；组匹配不做 CN 子串匹配；登录端点与密码登录共用 Redis 登录限流（fail-closed，无进程内 fallback）和同样的 Origin/Sec-Fetch-Site 校验；客户端 TLS 使用系统根证书或 `AEGIS_TLS_CA_FILE` 配置的私有 CA，并强制执行 `AEGIS_TLS_MIN_VERSION`（默认 TLS 1.2），`AEGIS_TLS_INSECURE_SKIP_VERIFY` 为仅调试的危险覆盖（启动 WARN）。信任边界：目录 `mail` 被视为可信邮箱来源（无 OIDC `email_verified` 语义）；按用户名关联意味着目录管理员可为同名本地用户名（包括 admin）建立目录身份，部署时应保证目录命名空间与本地账号一致并严格管理目录写权限；目录组管理员能决定角色，应按最小权限维护组。目录口令不写本地，已有本地密码不受影响。
- 未做/风险：嵌套组不递归展开（需目录侧展开或配置内层组）、AD 主组（`primaryGroupID`）与仅靠 `member`/`memberUid` 反向维护的组不会出现在用户条目上（需目录侧启用 `memberOf` 覆盖或调整属性名）、组结果不缓存（每次登录实时读取）、超大目录的成员值超过 100 项会截断；SASL/GSSAPI/AD 专属扩展、按租户区分 BaseDN/服务账号（同一目录配置服务所有租户）；真实企业目录联调（OpenLDAP/AD）与各厂商组格式差异、多级私有 CA/交叉签名/CRL/OCSP 需在目标环境验证（私有 CA 已可通过 `AEGIS_TLS_CA_FILE` 配置）。
- 前端：登录页加载 `/auth/ldap/config`，启用时在密码表单上方显示「{label}」入口，展开表单（目录用户名、密码、可选工作空间标识）后提交；401 →「用户名或密码错误」、403 `account_not_found` →「账号未开通，请联系管理员」、`account_disabled`/`tenant_required` 复用统一映射、503 →「目录服务暂不可用，请稍后重试」；`tenant_required` 保留输入并展开工作空间标识。未配置时页面与既有纯密码登录完全一致。组→角色映射不新增登录页交互：同步后的角色随登录/刷新/`/auth/me` 响应进入既有 session 状态，刷新后导航与守卫按服务端角色生效。
- 测试：`internal/ldaptest` 提供**内嵌真实 LDAP v3 服务器**（BER 线协议，支持匿名/服务账号 bind、subtree 搜索、RFC 4511 过滤器与 sizeLimit、StartTLS、LDAPS，并支持 `memberOf` 多值属性与按需返回）；`internal/ldap` 覆盖成功/错误口令/未知用户/注入转义/字面量元字符/多条目歧义/不可达/请求超时/服务 bind 失败/属性上限/可配置过滤器与属性/LDAPS 证书校验，以及组属性多值读取、可配置组属性名、100 项截断与超长/空值丢弃的脱敏日志、DN 规范化（大小写/空格/多值 RDN/转义逗号/无子串匹配）；`internal/auth` 覆盖账号关联、跨租户歧义、自动开通矩阵、审计细节与禁用/挂起矩阵，以及映射开关、admin>viewer>member 优先级、组缺失→member、角色变化审计、最后管理员保护、自动开通 member 不变式、多租户同步与映射构造校验；`internal/httpapi` 用真实 PostgreSQL + 内嵌目录覆盖两个端点、Cookie/refresh/会话、严格 JSON、429 限流与 401/403/400/503 映射、登录响应/`/auth/me`/refresh 角色一致、审计不含口令/DN/组 DN。默认 E2E 不配置 LDAP，既有套件验证关闭时零行为变化；批次 G3 增加测试 CA 签发服务端证书对应用 `AEGIS_TLS_CA_FILE` 配置的 LDAPS/StartTLS 成功与未配置时失败用例。

### 运行指标（P4）

- 可选启用：`AEGIS_METRICS_ADDR=127.0.0.1:9090` 时服务在**独立监听地址**提供 `GET /metrics`（Prometheus 文本格式，`text/plain; version=0.0.4`）。默认关闭；该端点**没有用户鉴权**（scraper 无法持会话），因此只应绑定回环地址，或仅经受保护的代理暴露，且不要与 API 端口共用。
- 指标：`aegisflow_http_requests_total{method,route,status}`、`aegisflow_http_request_duration_seconds`（histogram，桶 5ms–10s），标签使用 **Gin 匹配到的路由模板**（如 `/api/v1/builds/:id`），未匹配请求归入 `unmatched`，因此原始路径、资源 id 不会进入标签；另有 `aegisflow_builds{status}` 在抓取时按状态统计构建数（含 0，保证序列稳定）。
- 抓取失败时 `aegisflow_builds` 整组缺失并记录错误日志，HTTP 计数器不受影响；指标端点自身不计入 HTTP 指标（它不在 API 监听器上）。
- **告警规则与 dashboard 随仓库提供**：[`deploy/monitoring/`](../deploy/monitoring/README.md) 含
  Prometheus 抓取配置、基于上述真实指标的告警规则（服务不可用 `up==0`、`/api/v1` 5xx 比例、
  p95 延迟、构建队列停滞、构建状态 gauge 缺失）与可导入的 Grafana dashboard（固定 UID、
  `DS_PROMETHEUS` 数据源变量）；`compose.yaml` 提供默认不启动的 `monitoring` profile。
  `internal/metrics` 的测试会校验告警/面板只引用本包/`cmd/server` 真实暴露的指标族，防止指标
  改名后规则静默失效。PostgreSQL 连接池、Redis、磁盘/产物目录容量需要可选 exporter，规则以
  注释占位（服务本身不暴露这些指标）。链路追踪仍未引入，按需另行评估。
- **版本可观测**：`GET /version`（公开，`/api/v1` 之外）与三个命令的 `-version` 返回发布构建注入的
  `version`/`commit`/`date`，用于部署后核对线上版本；不含环境变量、路径或凭据。

### Cookie 与前端对齐

- 名称 `aegis_refresh`，host-only（无 Domain），`Path=/api/v1/auth`，`HttpOnly`，`SameSite=Strict`；Secure 完全由 `AEGIS_COOKIE_SECURE` 显式布尔 `true/false` 控制，其他值启动失败。
- `remember` 可省略，默认 false；false 签发 session cookie，不含 Max-Age/Expires。true 签发持久 Cookie，Max-Age/Expires 为服务端绝对会话截止时间的剩余寿命（默认 30 天）。
- refresh 每次替换 Cookie，但**保留原 remember 与绝对截止时间**，不重置成新的 30 天。服务端记住期限与模式；客户端不能通过 refresh 请求修改。
- login/refresh 的 JSON **恰好只有 `user/accessToken/expiresIn`**，绝不返回 refreshToken，也不存在 JSON refreshToken 请求降级；发送该字段返回 400。expiresIn 为 access token 剩余秒数，默认 15 分钟，受绝对会话期限限制。
- refresh 缺 Cookie、值非法、过期、已撤销或重放：401 并删除 Cookie。logout 对不存在、未知或已撤销 Cookie 幂等返回 200，同时清 Cookie；已知 Cookie（包括已轮换的历史值）撤销整个会话，使其 access token 立即失效。Cookie 删除保持原 Path/HttpOnly/SameSite/Secure，Max-Age=0。数据库撤销失败返回 500 时不删除 Cookie，保留重试撤销凭据。
- `/auth/me` 和 users **仅接受 Bearer**，Cookie 不授予这些接口权限。刷新与退出不需要 Bearer。退出时若 Cookie 缺失就无法标识并撤销其他会话，但仍清 Cookie 并成功。
- access token 建议只保存在内存；Cookie 由浏览器自动处理，不能读取、不能写 localStorage/sessionStorage。浏览器请求可显式 `credentials: 'include'`，即使同源默认也会携带 Cookie。刷新必须串行化（多标签页也协调）；使用旧 Cookie 重放会撤销整个会话。
- **HttpOnly session cookie 不保证浏览器关闭即注销**：浏览器会话恢复可能恢复 session cookie。remember=false 不应宣传为可靠“关闭浏览器退出”；要立即注销必须调用 logout，服务端绝对期限始终有效。

浏览器调用示例（使用同源代理，无需也不要从 JavaScript 手写 Origin）：

```js
const response = await fetch('/api/v1/auth/login', {
  method: 'POST', credentials: 'include',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ username, password, remember: false }),
});
const { data } = await response.json(); // user, accessToken, expiresIn
await fetch('/api/v1/auth/me', {
  headers: { Authorization: `Bearer ${data.accessToken}` },
});
// 刷新/退出都是 JSON 空对象；浏览器自动携带 Cookie。
await fetch('/api/v1/auth/refresh', {
  method: 'POST', credentials: 'include',
  headers: { 'Content-Type': 'application/json' }, body: '{}',
});
```

PowerShell Cookie 容器调用示例：

```powershell
$origin = @{ Origin = 'http://localhost:5173' }
$body = @{ username = 'admin'; password = $credential.GetNetworkCredential().Password; remember = $false } | ConvertTo-Json
$login = Invoke-RestMethod 'http://127.0.0.1:8080/api/v1/auth/login' -Method Post -Headers $origin -ContentType 'application/json' -Body $body -SessionVariable browser
Invoke-RestMethod 'http://127.0.0.1:8080/api/v1/auth/me' -Headers @{ Authorization = "Bearer $($login.data.accessToken)" }
Invoke-RestMethod 'http://127.0.0.1:8080/api/v1/auth/refresh' -Method Post -Headers $origin -ContentType 'application/json' -Body '{}' -WebSession $browser
Invoke-RestMethod 'http://127.0.0.1:8080/api/v1/auth/logout' -Method Post -Headers $origin -ContentType 'application/json' -Body '{}' -WebSession $browser
```

User 字段为 `id/username/displayName/role/isPlatformAdmin/disabled/createdAt`（以及公开的 `tenant:{id,slug,name}`），无密码或哈希、无邮箱；`isPlatformAdmin` 是部署级平台管理员标记（批 G2），服务端每次请求从数据库读取（JWT 不携带），与租户内 `role` 正交，只决定能否访问 `/api/v1/platform/*`。用户名为 3–64 个 ASCII 字母、数字、下划线、点、短横线，首字符须为字母或数字；匹配不区分大小写。密码为 12–72 UTF-8 字节；displayName 最多 256 字节，省略/空串回退 username。角色为 admin/member/viewer；只有 admin 能管理用户与查询审计，所有角色可修改自己的密码并管理自己的会话。禁用账号会立即撤销其全部会话，且只有密码正确时登录才返回 403 `account_disabled`，不会向无凭据者泄露禁用状态。禁用或降级最后一个可用管理员返回 400，角色变更对既有会话即时生效（每次请求读取数据库角色）。当前没有公共注册接口。

常见错误：400 `invalid_request`/`validation_failed`/`tenant_required`；401 `unauthorized`；403 `origin_denied`/`forbidden`/`account_disabled`/`account_not_found`（LDAP 目录身份未关联本地账号且未开启自动开通）；409 `conflict`；415 `unsupported_media_type`；429 `rate_limited`（Retry-After 为窗口剩余秒数，向上取整）；503 `not_ready`/`dependencies_unavailable`/`secrets_not_configured`（独立密钥库与私有仓库凭据在未配置 `AEGIS_SECRET_KEY` 时的写入/清除）；500 `internal_error`。未知路径、错误方法和额外尾斜杠均为统一 404 `not_found`，不自动重定向。Origin/CSRF 拦截优先于正文与身份验证。

## 会话、迁移与运行边界

- JWT 验证 HS256、issuer、audience、`tid`（租户）、到期时间、PostgreSQL 会话状态和当前数据库用户角色；auth 核心继续使用标准 context.Context，可直接用于 Go 测试/非 HTTP 调用。`Login` 默认非持久会话，`LoginWithRemember` 显式控制 remember，`Tokens.RefreshToken/Remember/SessionExpiresAt` 均为 JSON 隐藏字段。
- Refresh 为密码学随机值，只存 SHA-256 哈希，事务性单次消费和轮换；历史令牌用于重放检测、撤销。refreshTTL 控制**绝对会话期限**，不是滑动窗口。
- PostgreSQL 版本化 schema_migrations 在 advisory 事务锁下执行，未知更高版本或缺号会拒绝启动。首管理员初始化独立加锁，多个实例同时启动也只创建一位管理员。
- 迁移：schema v19（阶段 F2）为 `projects`、`builds`、`deployment_targets`、`deployments`、`approvals`、`approval_notifications`、`reviews`、`review_external_results`、`review_notifications`、`scans`、`security_events`、`knowledge_docs`、`secrets`、`project_policies` 增加回填默认租户的 `tenant_id` NOT NULL 外键（`ON DELETE RESTRICT`）；唯一约束租户化：`projects`/`deployment_targets` 名称 `(tenant_id, lower(name))`、`secrets.name` → `(tenant_id, name)`、`review_external_results`/`scans`/`security_events` 的 `delivery_id` → `(tenant_id, delivery_id)`；列表索引改为租户优先（`(tenant_id, created_at DESC, id)` 等），旧的全局名称/投递/排序索引在迁移内替换。`build_log_events`/`deployment_events`/`project_members` 走父资源路径，按设计保持无 `tenant_id` 列（读取总是先按租户校验父项目/构建/部署）。升级路径从 v18 可重放：迁移测试从 v17/v18 旧结构 + 存量行验证回填、NOT NULL、外键、索引与跨租户唯一性。schema v20（批次 G2）为 `auth_users` 增加 `is_platform_admin BOOLEAN NOT NULL DEFAULT false` 与 `(tenant_id) WHERE is_platform_admin` 部分索引；这是**纯加法迁移**（不删改列、不收紧既有 NOT NULL），支持按「滚动升级」逐副本替换，与 v18→v19 的全停窗口限制不同；升级测试从 v19 结构 + 存量账号验证既有行保持 false 且列/索引就绪。schema v21（批次 H1）新增 `project_repo_credentials`（每项目一条加密 HTTPS-token 凭据，`project_id` 主键 + `ON DELETE CASCADE`，`kind` CHECK 只允许 `https_token`，`ciphertext BYTEA` 与 `key_version`），同样是**纯加法迁移**（只建新表），支持滚动升级；升级测试从 v20 结构验证新表列类型/默认值/外键级联/CHECK 约束，既有数据不受影响。schema v22（批次 H2）新增 `project_build_stages`（`(project_id, position)` 主键、项目外键 `ON DELETE CASCADE`、`name/command` NOT NULL）与 `build_stages`（`(build_id, position)` 主键、构建外键 `ON DELETE CASCADE`、`status CHECK` 六态、可空 `started_at/finished_at/exit_code`），同样是**纯加法迁移**（只建新表），支持滚动升级；升级测试从 v21 + 存量项目/构建验证两表列类型/可空性、组合主键、状态 CHECK、级联删除与既有数据不受影响。schema v23（批次 H3）新增 `project_artifact_paths`（项目产物 glob 列表）与 `build_artifacts`（构建产物行，`UNIQUE(build_id,path)`、构建外键 `ON DELETE CASCADE`、`(build_id, created_at, id)` 索引），仍是纯加法迁移。schema v24（批次 H4）为 `deployments` 增加可空 `artifact_id` 外键（`ON DELETE SET NULL`）+ `artifact_name/path/size/sha256` 快照列 + 部分索引；这也是**纯加法迁移**（只加列/索引，既有行取空默认），升级测试从 v23 + 存量业务行验证列类型/默认值、外键 `SET NULL` 行为与既有部署不受影响。schema v25（安全修复 F1）给 `project_repo_credentials` 增加 `repo_url TEXT NOT NULL DEFAULT ''` 并从 `projects.repo_url` 回填（同一事务内 `UPDATE ... FROM`），把凭据绑定到保存时的仓库地址；这也是**纯加法迁移**（只加带默认值的列，不收紧既有行，v24 二进制可继续运行），升级测试从 v24 + 存量项目/凭据行验证列类型/默认值/回填（含项目 URL 为空的历史行）与既有凭据列不变。
- 多租户基础（阶段 F1）：`auth_users`/`auth_sessions`/`auth_audit` 均带 `tenant_id`；用户归属单一租户，用户名与邮箱在租户内唯一。登录可选 `tenantSlug`：提供时按（租户, 用户名）解析，未知租户/用户/密码统一 401；未提供时跨租户查找，唯一命中才登录，同名返回 400 `tenant_required`。access token 携带 `tid`，中间件要求会话行、用户行与 token 的租户一致、用户启用且租户 active，否则视为未认证；refresh 在跨租户或租户 suspended 时撤销该会话并返回 401。管理员用户接口只作用于调用者租户（跨租户用户 404），审计查询与 CSV 导出按租户过滤。OIDC 登录 state 记录默认租户，回调只在发起租户内按已验证 email 关联/自动开通账号；本批不做租户切换、子域路由、跨租户 OIDC 歧义与租户开通入口。
- 业务数据隔离（阶段 F2）：租户谓词是唯一读路径——`projects.VisiblePredicate` 同时校验 `tenant_id` 与可见性，builds/deployments/reviews/scans/policies/approvals 等嵌入该谓词或按父资源租户过滤；`deployment_targets`/`knowledge_docs`/`secrets`/`security_events`/`users`/`audit` 的每个列表、详情、更新、删除、唯一冲突与编号分配均按会话租户过滤，跨租户一律 404（管理员接口也只限本租户）。写入时租户一律来自可信来源：会话 actor、父项目/目标行或已验签入站资源；服务端从不从请求体推断租户（例外仅签名安全事件 body 中显式 `tenantSlug`，由 HMAC 覆盖）。审计写入全部带租户：审批过期的系统审计用所属审批的租户，不再硬编码默认租户。worker（构建/部署/审批过期/通知 notifier）领取的行携带 tenant_id 并传播到取数、审计与通知 payload；审批/审查 Webhook payload 增加 `tenant:{id,slug}`（不含敏感信息）。审计/CSV、列表/分页/筛选/搜索/outbox 均不会出现其他租户数据；指标为无租户标签的部署级聚合状态计数，不暴露任何跨租户明细。OIDC 仍只在默认租户内完成关联/开通，跨租户 SSO 歧义留 F3。租户创建只有 `cmd/tenant` 运维入口，没有 HTTP API；`tenants` 状态 suspended 时登录/刷新/既有 access token 均被拒绝。
- 租户元数据与前端（阶段 F3）：`auth.User` 的公开 JSON 增加 `tenant:{id,slug,name}`（`TenantID` 仍只在服务端使用）；登录（含 OIDC）、refresh、`/auth/me`、`/users` 列表与创建返回的 User 都带同一对象，租户由令牌/会话/查询结果中的服务端租户派生，不读取请求体。登录页在 400 `tenant_required` 时展开「工作空间标识」输入并保留已填账号密码，支持 `?tenant=<slug>` 预填与「只能小写字母、数字和中间短横线」的前端校验（提交时 trim、空值省略 `tenantSlug`）；`/api/v1/auth/me` 与登录/刷新响应是前端顶栏展示当前工作空间名称（title 提示 slug）的唯一来源。移动端/窄屏只显示名称，不新增租户切换 UI。阶段 F3 边界（未做）：子域/路径路由、租户切换、每租户品牌、平台控制台、租户配额与计费、跨租户 OIDC 歧义、SAML（LDAP 目录认证已由阶段 G 交付，见下）。
### 平台管理员与平台控制台（批次 G2）

- 模型：schema v20 为 `auth_users` 增加 `is_platform_admin BOOLEAN NOT NULL DEFAULT false` 与 `(tenant_id) WHERE is_platform_admin` 部分索引（纯加法迁移，既有账号保持 false）。该标记是**部署级**能力，与租户内角色正交：平台管理员在本租户内仍只是 admin/member/viewer，租户内读/写边界完全不变。标记**不进入 JWT**，每个已认证请求从数据库会话用户读取，所以 `promote/demote` 下一次请求立即生效，无提权延迟；所有用户响应（登录/refresh/`/auth/me`/用户列表与创建）带 `isPlatformAdmin` 布尔字段。
- 开通：首次 bootstrap 时 `AEGIS_BOOTSTRAP_PLATFORM_ADMIN=true`（默认 false）把首位管理员设为平台管理员，仅真正插入时生效、已有管理员不隐式提权、缺少 bootstrap 账号密码时启动失败；已有部署用 `cmd/tenant promote-platform --email <email> [--tenant <slug>]` / `demote-platform ...`。CLI 按租户内 email 定位（未给 tenant 且命中多租户时报歧义并列出候选 slug），输出不含邮箱/密码；`tenant list` 增加 `PLATFORM_ADMIN` 标记列。CLI 操作不入业务审计。
- 平台 API（仅 `isPlatformAdmin=true`；未认证 401、非平台管理员 403，租户 admin 也不例外）：`GET /api/v1/platform/tenants?limit=&offset=&status=` 返回部署内全部租户分页，每项 `{id,slug,name,status,userCount,projectCount,createdAt,updatedAt}`（计数按租户统计；limit 1–100 默认 20；按 createdAt/id 稳定排序；status 过滤 active/suspended）；`POST /api/v1/platform/tenants` `{slug,name,adminEmail,adminPassword}` 在**同一事务**创建租户与首位管理员并返回 `{tenant,admin:{id,username,email}}`（绝不返回密码；slug 冲突 409；任一失败整体回滚），首位管理员是该租户 admin、**不是**平台管理员；`PATCH /api/v1/platform/tenants/{tenantId}` `{name?,status?}` 更新名称/状态，**禁止停用自己所属租户**（409 `self_suspend_forbidden`，防止撤销自身会话与自锁），停用后该租户登录/refresh/既有 access token 立即失效（F1 语义复验），重新激活后旧会话不恢复。
- 审计：`platform.tenant.create` / `platform.tenant.update`（objectType `tenant`）与租户变更**同事务**写入 **actor 所属租户**的 `auth_audit`，detail 只写目标租户 id/slug 与 status/name，不含密码/管理员邮箱；目标租户管理员看不到这些审计行。
- 前端与深链：仅 `user.isPlatformAdmin` 时显示「平台控制台」侧边栏/命令面板/用户菜单入口；`/platform/tenants` 页面（表格、状态筛选、服务端分页、刷新、新建租户对话框与停用/激活确认；停用自己所属租户按钮禁用；新建成功展示初始管理员用户名/邮箱、不回显密码）对非平台管理员走既有「无权访问」守卫。`/t/{tenantSlug}` 路径深链（不做子域路由）：未登录 → `/login?tenant=<slug>`；已登录且租户匹配 → `/`；不匹配 → 中文提示页 + 「重新登录」（退出后跳预填登录页），**不自动退出**；平台控制台租户行提供「登录入口」链接。
- 测试：`internal/dbmigrate` 覆盖 v19→v20 升级回填（既有账号 false、NOT NULL、部分索引）；`internal/auth` 覆盖 bootstrap 开关仅首次生效、email 定位 promote/demote、跨租户歧义、会话即时感知标记变化；`internal/httpapi` 覆盖 401/403、跨租户列表与计数/分页/筛选、创建原子性与回滚/校验/冲突、停用对登录/refresh/token 的即时效果、自停用 409 与审计字段；`cmd/tenant` 覆盖 promote/demote/歧义/list 标记且输出无敏感信息；E2E `tests/e2e/platform.spec.ts` 覆盖平台管理员 UI 全流程与非平台管理员守卫/深链三态。
- 边界（未做）：子域/自定义域名路由、租户切换、每租户品牌、租户配额/计费、平台管理员跨租户读取业务数据（平台能力不放宽租户边界）、平台侧直接管理租户内用户/角色、软删除/恢复租户。

- Refresh/Logout 统一锁定 session 行，再读取 token 状态；同一会话跨多个实例串行化刷新与撤销，重放撤销会提交到共享数据库。数据库事务使用 READ COMMITTED。
- SQLite 开发库不会自动导入 PostgreSQL。现阶段开发数据可重新初始化；如有需要保留的用户，必须先备份并单独编写审核过的离线迁移，保留 bcrypt 哈希、校验用户名大小写唯一性并撤销旧会话，不能直接复制文件或将 SQLite 挂共享盘。
- /readyz 同时检查 PostgreSQL 和 Redis；Redis 故障使就绪返回 503，登录也 503。探测结果在进程内缓存 1 秒（成功与失败都缓存，探测超时仍为 2 秒），因此无鉴权的 /readyz 轮询不会按请求数放大对依赖的负载。已存在 Bearer 会话在 PostgreSQL 正常时仍可鉴权；负载均衡是否摘除整个实例取决于运维策略。
- 请求 ID、slog JSON 访问日志、鉴权操作日志、panic 恢复、安全响应头、HTTP 超时、信号触发优雅退出；日志不记录密码、Cookie、令牌、正文。
- 持久化审计记录操作人、时间、动作、对象、结果与请求 ID：登录成功、创建用户、修改/重置密码（含当前密码错误失败）、禁用/启用、角色变更、会话撤销、项目成员增删改（project.member_add / project.member_update / project.member_remove）、构建触发（build.trigger）、取消（build.cancel）与重试（build.retry）、部署目标增删改查与探测（deployment_target.create / deployment_target.update / deployment_target.remove / deployment_target.check）、部署创建/取消/回滚（deployment.create / deployment.cancel / deployment.rollback）、审批请求/批准/拒绝/过期（approval.request / approval.approve / approval.reject / approval.expire）、审查请求与批准/拒绝/取消（review.request / review.approve / review.reject / review.cancel，objectType `review`）、防御事件确认（security_event.ack，objectType `security_event`）。构建、成员、部署目标、部署任务、审批、审查与防御事件确认审计都和状态变更在同一事务提交；幂等重复取消/确认不重复记账，detail 只写项目/成员与构建号或角色（重试额外写 `retry_of=<原构建号>`）、审查编号与理由、防御事件 id/severity/eventType，不写命令或凭据，也不写审查正文或事件 summary 原文。部署创建/回滚命中审查门禁时 detail 追加 `review=<id>`（只写 id，不写审查正文），关联构建产物时追加 `artifact=<id>`（只写 id，不写文件名/路径/内容），命中项目自动化策略时追加 `policy=<projectId>`。项目策略写入在同一事务写 `policy.update`（objectType `policy`，detail 只写 projectId 与两个门禁值）。签名扫描回写属于外部证据登记，不写业务审计动作。失败登录因限流兜底仅进结构化日志，不写审计表。审计查询走 GET /api/v1/audit（admin），支持 `action`/`objectType`/`result`/`actor`/`from`/`to` 服务端筛选（AND 组合，同时作用于分页与 total；`from`/`to` 接受 RFC3339 或 `YYYY-MM-DD`，只给日期时 `to` 覆盖该 UTC 全天）；`GET /api/v1/audit/export.csv` 用同一组筛选导出最多 10000 行 RFC 4180 CSV（admin-only，截断时 `X-Audit-Truncated: true`，不含请求正文/凭据/令牌）。
- 审计保留策略可选：`AEGIS_AUDIT_RETENTION` 未设置或为 `0` 时永久保留（默认）；设置 24h–8760h 后，与过期会话清理共用的小时任务会删除早于该窗口的审计行。删除是运维显式选择，默认不丢证据。
- 过期会话与 refresh 历史由后台任务每小时清理（启动时先执行一次）：删除超过绝对期限的会话及其全部 refresh 令牌记录。重放检测只需保留到会话有效期，这与文档化的保留边界一致。

## 验证

```powershell
# 测试库必须可创建/删除隔离 schema，不要指向生产库。
$env:AEGIS_TEST_DATABASE_URL = 'postgres://test:password@localhost:5432/aegis_test?sslmode=disable'
$env:AEGIS_TEST_REDIS_URL = 'redis://localhost:6379/1'
go test ./...
go vet ./...
go build ./cmd/server
# 安装 C 编译器并支持 race detector 时可额外：
go test -race ./...
# 真实进程生命周期验收（启动/就绪/优雅退出/重启持久化），可复用同一测试库：
$env:AEGIS_OPS_DATABASE_URL = $env:AEGIS_TEST_DATABASE_URL
$env:AEGIS_OPS_REDIS_URL = 'redis://localhost:6379/2'
go test ./cmd/server/ -run TestRealProcessLifecycle -count=1
# 已知漏洞扫描（CI 的 security 任务执行同一命令，为阻断门禁；该任务用最新 stable Go 扫描标准库）：
go install golang.org/x/vuln/cmd/govulncheck@latest
& "$(go env GOPATH)/bin/govulncheck" ./...
# CI 的 windows 任务在 Windows 上跑不依赖 PostgreSQL/Redis 的部分：
gofmt -l ./cmd ./internal   # 输出为空
go vet ./...
go build ./...
go test ./internal/config ./internal/metrics -count=1
# 版本注入自检（不连接数据库）：输出应包含注入的版本/提交/时间
go build -trimpath -ldflags "-X main.version=0.0.0-test -X main.commit=deadbeef -X main.date=2026-01-01T00:00:00Z" -o server-test.exe ./cmd/server
.\server-test.exe -version
# 交叉编译发布目标（与 release workflow 相同；Windows 本机可验证 GOOS/GOARCH）
$env:CGO_ENABLED = '0'
$ld = "-s -w -X main.version=0.0.0-test -X main.commit=deadbeef -X main.date=2026-01-01T00:00:00Z"
$env:GOOS = 'linux';   $env:GOARCH = 'amd64'; go build -trimpath -ldflags $ld -o server-linux-amd64 ./cmd/server
$env:GOOS = 'linux';   $env:GOARCH = 'arm64'; go build -trimpath -ldflags $ld -o server-linux-arm64 ./cmd/server
$env:GOOS = 'windows'; $env:GOARCH = 'amd64'; go build -trimpath -ldflags $ld -o server-windows-amd64.exe ./cmd/server
.\server-windows-amd64.exe -version   # 本机可直接运行 Windows 产物自检
Remove-Item Env:GOOS, Env:GOARCH
# 监控资产与真实指标一致性（无需 PostgreSQL/Redis）：
go test ./internal/metrics -run TestMonitoringAssetsReferenceRealMetrics -count=1
```

Go 工具链：构建与 CI 使用 Go 1.27 线的最新补丁（CI 的 `backend`/`e2e`/`windows` 任务通过 `go-version: '1.27.x'` 解析最新 1.27 补丁，`security` 任务用 `go-version: stable` 以扫描最新稳定版标准库），生产构建镜像为 `golang:1.27-alpine` 的固定 digest。`backend/go.mod` 的 `go 1.26.0` 只是依赖所需的最低 Go 版本，不随补丁升级，也不需要 `toolchain` 指令。

CI（[.github/workflows/ci.yml](../.github/workflows/ci.yml)）在 `backend`（Linux、真实 PostgreSQL + Redis、`-race`）、`frontend` 与 `e2e` 之外还运行：`security` 任务的 `govulncheck ./...`（阻断门禁；用最新 stable Go 扫描标准库）、`windows` 任务（Windows 上执行上面这组 gofmt/vet/build 与不依赖外部服务的单测，命令相同，本机 Windows 上可直接复核）和 `infra` 任务（`docker build -t aegisflow-api:ci ./backend`、占位环境变量下的 `docker compose config -q`、网关 `nginx -t`）。Windows 任务的测试范围只有 `internal/config` 与 `internal/metrics`，完整测试套件仍以 `backend` 任务为准。

分层测试覆盖 auth 核心（持久化、并发轮换/重放撤销、remember、绝对期限、版本迁移、多连接池会话互通、改密/重置/禁用/角色/最后管理员保护、会话列表与撤销、审计、过期清理）、projects 注册表（校验、大小写唯一、归档只读与恢复、分页与状态过滤、事务内审计、可见性读过滤与成员增删改、创建者不可移除与 404 枚举语义）、构建流水线（触发校验与每项目编号、成功与失败退出码、超时、取消与幂等、重启恢复为 interrupted、多阶段快照与顺序执行（失败即停并把剩余阶段置 skipped、取消/超时/重启的阶段终态、重试重新快照、单命令隐式阶段）、跨副本 worker 租约互斥与待命接管、SSE 推送与写超时豁免/终态收尾/非法游标、游标日志分页与截断、RBAC 与未接线 503）、部署目标（校验与默认值、大小写唯一与冲突、凭据 AES-256-GCM 加密与 AAD 绑定、更新时保留/替换/清空语义、非配置密钥时拒绝写入、探测成功/非 2xx/超时/网络错误与结果落库、事务内审计、admin-only RBAC 与未接线 503）、部署任务（项目/目标/版本/buildId 校验、每项目编号分配与目标快照、worker 成功/失败/超时/取消/重启恢复、部署后健康复查（首次通过/重试后通过/始终不健康/关闭）、事件游标分页、回滚版本选择与 400/409、事务内审计、目标被引用时 409、worker 租约互斥、项目写权限叠加与可见性 RBAC）、审查中心（subject/description/version/externalUrl 校验与项目内自增编号、并发创建不重号、可见性 404 与写权限 403/404、maintainer/admin 决策矩阵与发起人取消、pending→approved/rejected/cancelled 状态机与幂等、终态 409、事务内审计且 detail 不含审查正文、分页与状态过滤）、签名外部结果回写（HMAC 头/时间窗/内容校验/未知审查 404/幂等 200 且只一行/可见性读取/未配置 503）与审查通知 outbox（四类事件各一行、幂等重复不重复入队、payload 不含密钥或请求头、httptest 验证签名/header/重试/成功后 delivered/claim lease）、安全扫描与攻击防御事件（入站签名头/时间窗/严格 JSON/字段边界校验、delivery 幂等且只存一行、未知项目 404、项目可见性与全局列表过滤、防御事件 admin-only 读/确认与筛选、确认幂等且审计不含 summary 原文、未配置 503、OpenAPI 双向契约）、知识库（title/body/tags 边界与 UTF-8/单行校验、body 原样存储、ILIKE 通配符转义与分页排序、所有已登录角色可读而仅 admin 可写、事务内审计且 detail 不含正文、未知 id 404、未接线 503、HTTP CRUD/搜索/权限与审计不含正文）、独立密钥管理（AES-256-GCM 加密往返与随机 nonce、DB 密文不含明文、AAD 行绑定、轮换递增 key_version、列表/接口响应/审计绝不含值或密文、名称唯一冲突 409、未配置密钥时创建/轮换 503 而列表/删除可用、admin-only RBAC 与未接线 503）、项目自动化策略（无行默认值与 updatedAt=0、可见性 404、枚举与严格 JSON 校验、admin/maintainer 写入矩阵与事务内 `policy.update` 审计且 detail 只含 projectId 与门禁值、upsert 覆盖同一行、部署门禁输入按 received_at/id 取最新扫描、requireReview 与 requiredScanVerdict=passed 在创建与回滚上的完整矩阵、与审批叠加顺序、nil 门禁与默认策略的向后兼容）、审计 CSV 导出（RFC 4180 逗号/引号/换行转义与 CRLF、与列表一致的筛选语义、10000 行上限与 `X-Audit-Truncated`、admin-only 401/403、无匹配仍返回表头、导出不含 requestId/凭据/请求正文、Content-Type/文件名与 OpenAPI 双向契约）、OIDC 单点登录（配置未配置/启用与非法 URL/scope/label/timeout、discovery issuer 不一致与端点 https/loopback 规则、响应大小上限、SafeRedirectTo 开放重定向拒绝、PKCE challenge 与 state 哈希、state 一次性消费/过期、httptest 假 IdP 全链路、aud/iss/exp/iat/nbf 与 ±60s 时钟容差、nonce/azp、email_verified、已存在账号登录 Cookie+审计、禁用账号、自动开通开/关、admin 不被自动创建、JWKS kid 轮换与未知 kid、token 端点失败不泄露原文、共享登录限流 fail-closed、失败审计只含固定错误码）、HTTP（Cookie flags、Secure 显式配置、默认/session/持久模式、轮换、幂等退出、缺 Cookie、JSON 降级拒绝、CSRF、credentialed CORS、Bearer/RBAC、严格 JSON、限流/错误封装、账号管理与项目/构建/部署目标/审查/扫描/防御事件端点、未接线依赖 503）、真实进程生命周期（编译真实二进制、随机端口、readyz、登录与项目创建、Windows CTRL_BREAK/SIGTERM 优雅退出且退出码 0、重启后 access token/refresh Cookie/项目数据存活），以及真实 httptest.Server + CookieJar 登录→刷新→退出链路。

LDAP 目录认证（阶段 G）测试：配置校验单测覆盖未启用/启用、URL scheme 与明文规则、StartTLS 互斥、服务账号成对配置、BaseDN/过滤器占位符/属性/超时上限、部分配置 fail-closed 与自动开通默认租户关系；`internal/ldap` 用内嵌真实 LDAP v3 服务器（`internal/ldaptest`，BER 线协议）覆盖成功登录、错误口令、未知用户、RFC 4515 注入转义与字面量元字符、多条目歧义、目录不可达/请求超时/请求取消、服务账号 bind 失败、匿名搜索、属性长度与控制字符上限、可配置过滤器/属性、LDAPS 证书校验（不信任自签时失败）与 StartTLS；`internal/auth` 覆盖已有账号关联、跨租户单命中/多命中 tenant_required、带 slug 租户内解析、未知租户、禁用账号、suspended 租户、自动开通开关/默认租户/显式租户/member-only/无邮箱拒绝/重试复用、登录与 user.create 审计细节、目录错误到 401/503 的映射；`internal/httpapi` 用真实 PostgreSQL + 内嵌目录覆盖两个公开端点、Cookie 属性与非持久会话、refresh/logout、/auth/me 租户元数据、严格 JSON 与字段边界、Origin 校验、共享限流 429、目录不可达/服务 bind 失败 503、注入/歧义 401、审计不含口令/DN/邮箱，以及 OpenAPI 双向契约。批次 G1 追加：配置单测覆盖组属性/组列表默认值、分隔符（分号/引号 CSV/单个 DN）、DN 非法/超长/超过 50 项/两个列表重叠 fail-closed、sync 开关矩阵与部分配置 fail-closed；`internal/ldap` 覆盖 `memberOf` 多值读取、可配置组属性名、100 项截断与超长/空值丢弃的脱敏日志、组 DN 规范化（大小写/空格/多值 RDN/转义逗号/无子串匹配）；`internal/auth` 用真实 PostgreSQL 覆盖 sync 关闭时组不影响角色、admin>viewer>member 优先级、组缺失→member、角色变化 `user.role_change` 审计（`method=ldap`、不含 DN）、最后管理员保护（保留 admin、登录成功、失败告警审计）、自动开通 member-only 不变式与说明审计、多租户按当前租户同步；`internal/httpapi` 用真实 PostgreSQL + 内嵌目录断言登录响应、`/auth/me` 与 refresh 返回同步后的角色。默认 E2E 不注入 `AEGIS_LDAP_*`，套件全绿即验证关闭时零行为变化。多租户隔离测试（阶段 F2，`internal/httpapi/isolation_test.go`）用真实 PostgreSQL 在同一部署内建立默认租户与第二租户，两边创建同名项目/目标/密钥、相同 `delivery_id` 的扫描与防御事件、同样的知识文档与 Webhook 事件，然后逐项断言：两租户交叉访问项目/构建/目标/部署/审批/审查/扫描/防御事件/知识/密钥/用户全部 404，列表、分页、筛选、搜索、审计与 CSV 不出现对方数据，跨租户唯一约束互不影响（同名资源与同 delivery id 各自成功、租户内重复 409），HMAC 入站（扫描按项目、外部结果按审查、防御事件按签名 `tenantSlug`）写入资源所属租户且同租户重投幂等，审批过期系统审计归属所属租户，构建 worker 在跨越两租户的队列上保留每行租户且日志只对所属租户可见，approval/review notifier 投递的 payload 带正确 `tenant:{id,slug}`，suspended 租户登录/refresh/既有 access token 全部被拒。迁移升级测试从 v18 旧结构 + 存量业务行验证 v19 的回填、NOT NULL/外键、租户化唯一约束与索引；`cmd/tenant` 集成测试覆盖 create/list/create-admin 成功、slug 冲突、随机口令仅一次输出且不落日志/审计、用户名派生与冲突后缀、未知租户失败、disable/enable 对登录的即时影响、参数错误退出码。阶段 F3 增加：`internal/auth` 与 `internal/httpapi` 断言登录/refresh/token 检查/me/用户列表与创建都带正确 tenant 元数据且跨租户不串；前端 Vitest 覆盖 tenant_required 提示与展开、提交带 tenantSlug、slug 格式、错误码中文映射、session 保存/清除 tenant；Playwright 默认套件新增 `tests/e2e/tenants.spec.ts`（2 例）：用真实 `go run ./cmd/tenant` 创建唯一租户 B 与管理员，经 `?tenant=<slug>` 登录 B、顶栏展示名称/slug、在 B 创建私有项目后退出，A 侧项目列表/深链/`GET /projects/{id}`/审计 API 与页面均看不到 B 数据（404/空结果）；另建 A 侧 admin 与 B 侧同标识 admin，验证不带 tenantSlug 的登录返回 `tenant_required`、登录页展开工作空间标识并保留输入、非法 slug 本地拦截、补填 B slug 后登录成功且错误态清空。

私有仓库凭据（批次 H1）测试：`internal/secretbox` 覆盖加密往返、随机 nonce、AAD/密钥不匹配与未配置语义；`internal/repoauth` 用真实 PostgreSQL 覆盖 Set/GetMetadata/ForBuild/Clear、密文不回显（JSON 与 DB 均不含 token）、AAD 行绑定（密文搬到另一个项目不可解）、权限矩阵（admin 可写；public 项目普通 member 与 viewer 403；private 项目非成员 404、maintainer 可写、viewer 成员只读）、project repoUrl scheme/内联凭据/空 URL、SSH kind 与字段边界、未配置 `AEGIS_SECRET_KEY` 时写入 503 而元数据可读、幂等清除与事务内审计 detail 只含 project id/kind/username；**安全修复 FIX-A 追加**：repoauth 覆盖 https/回环 http/非回环 http 矩阵（localhost、127.0.0.0/8、::1 允许；lookalike 域名、内网地址 400）、Set 存入 `repo_url` 绑定（替换后刷新绑定、ForBuild 返回绑定值）、`InvalidateForURLChange`（幂等、审计 `reason=repo_url_changed`、无密钥可清除）；builds 覆盖 URL 绑定不一致/为空 fail-closed（含公开项目普通 member 改 repoUrl 后构建失败、两个 smart HTTP 服务器 0 请求、日志无 token）与不匹配错误不含 token；httpapi 覆盖审计动作字符串、项目 PATCH 改 repoUrl 清除凭据+reason、同值 PATCH 不清除、非回环 http 400/回环 http 与 https 允许、OpenAPI `AuditEntry` 枚举包含两个动作；`internal/dbmigrate` 从 v20 + 存量项目数据验证 v21 新表列类型/默认值/外键级联/CHECK 与纯加法升级，并从 v24 + 存量项目/凭据行验证 v25 `repo_url` 回填（含空 URL 历史行）与既有列不受影响；`internal/builds` 用 `net/http/cgi` 包装真实 `git http-backend` 起本地 smart HTTP 服务器（bare 仓库 + Basic Auth），验证正确凭据可完成 `--depth 1 --single-branch` 真实克隆、命令在 `repo/` 内执行、服务端收到预期 Basic 头而构建日志不含 token/Authorization/base64，错误 token 与无凭据构建失败且日志无 token，解密失败构建 fail-closed（通用 system 错误、不发起克隆、不泄漏内部错误）；另有 `gitCredentialEnv`/凭据派生值脱敏/非 http(s) 仓库不注入的单元测试；`internal/httpapi` 覆盖三个路由的严格 JSON、未知/null 字段、SSH kind/非 http(s) 仓库 400、权限 403/404、未接线 503、未配置密钥 503、幂等 DELETE 与审计，以及 OpenAPI 双向契约；前端 Vitest 覆盖 API 路径/请求体/错误传播且 token 不进入 console 或元数据响应、http repoUrl pattern、https/回环 http/非回环 http 凭据可用性与审计中文标签，E2E 覆盖保存后「已配置」、刷新与 DOM 不含 token、普通 member 只读、ConfirmDialog 清除后恢复「未配置」。

多阶段构建（批次 H2）测试：`internal/projects` 覆盖阶段数量/名称长度与单行/命令长度与 trim 非空/名称大小写敏感唯一、create/get/list/update 的 position 排序与整体替换/`[]` 清空语义、空数组非 null、归档只读拒绝、审计 detail 不含命令；`internal/builds` 覆盖触发快照（构建行与阶段行同事务提交、先构建后改项目不改历史、第二阶段触发/重试读取新配置、单命令项目的隐式 `build` 阶段、`builds.command` 兼容首阶段命令、删除构建级联删除阶段行）、worker 三阶段顺序执行（每阶段 running→succeeded、started/finished/exit_code=0、日志边界与输出顺序）、失败即停（第三阶段 `exit 3` → 构建 failed、前两阶段 succeeded、第四阶段 skipped 且无启动日志/输出）、取消与超时（运行阶段 cancelled、剩余 skipped、无后续输出）、启动恢复（崩溃时 running 阶段 cancelled、queued 阶段 skipped）、阶段命令 600 字节与多行命令接受；`internal/httpapi` 覆盖项目 stages 的 create/get/list/PATCH、严格 JSON 未知字段、业务校验 400、触发/重试/详情响应 stages、构建列表省略 stages、阶段执行完成后的详情状态与退出码、无 buildCommand 但有 stages 可触发且两者皆空仍 400；`internal/dbmigrate` 从 v21 + 存量项目/构建验证 v22 两表列类型/可空性、组合主键、状态 CHECK、外键级联与纯加法升级；前端 Vitest 覆盖项目表单阶段校验（数量/名称/命令/大小写敏感唯一）、trim 序列化与顺序敏感比较、builds API 的阶段类型与状态文案映射；E2E 覆盖 UI 配置 3 个阶段后触发构建并在详情页看到 3 个 succeeded 阶段（名称/状态/耗时/退出码/持久化）、4 阶段第 3 阶段 `exit 1` 场景（构建 failed、前两阶段 succeeded、第三 failed、第四 skipped 且没有执行日志），以及原有单命令构建/取消/失败用例继续全绿。

构建产物（批次 H3）测试：`internal/config` 覆盖 `AEGIS_ARTIFACT_DIR` 未设置（默认关闭）/合法目录（含自动创建）/目录被文件占用/控制字符与上限越界（自动创建失败即启动失败，错误只点名变量不回显路径），以及 `AEGIS_ARTIFACT_MAX_BYTES` 1MiB–10GiB 与 `AEGIS_ARTIFACT_MAX_FILES` 1–10000 的边界；`internal/dbmigrate` 从 v22 + 存量项目/构建验证 v23 的 `project_artifact_paths`/`build_artifacts` 列类型与可空性、组合主键、`UNIQUE(build_id,path)`、外键级联与 `(build_id, created_at, id)` 索引，且既有行不变（纯加法可滚动升级）；`internal/projects` 覆盖未配置存储时非空 artifactPaths 返回 `ErrArtifactPathsDisabled`、相对 glob 校验（绝对路径/盘符/`..`/`.`/空段/反斜杠/控制字符/非法 glob/数量与长度）、trim 与 position 顺序、create/get/list/update 的整表替换与 `[]` 清空、worker 读取方法、归档只读、审计 detail 不含 glob；`internal/builds` 覆盖多 pattern 合并去重、`**` 递归、空匹配不失败、0 字节文件、文件数与字节上限先失败后清理、符号链接跳过与工作区逃逸（Lstat/DirFS/Rel 三层；Windows 无符号链接权限时跳过该断言、Linux CI 覆盖）、sha256 流式计算与 0600/0700 权限、`no artifacts matched`/`collected N build artifact(s)` 系统行、worker 成功收集并在 succeeded 前写行、超限失败无部分行、DB 写失败删除已复制文件、存储关闭时构建仍成功并提示、跨项目可见性 404、文件被清理 404；`internal/httpapi` 覆盖列表与下载契约（envelope、排序、100 条上限、Content-Type/Content-Disposition/ETag/Cache-Control/Content-Length、401/400/404、私有项目不可见 404、缺失文件 404、空列表、非法 glob 400 与 `artifact_paths_disabled`、响应不出现 storageKey），以及 OpenAPI 双向契约；`cmd/server` 覆盖未配置（disabled 日志）/配置（创建目录并 enabled）/非法目录（启动失败且不回显路径）的接线；前端 Vitest 覆盖产物大小/sha 短显示/空态文案/路径标签/下载文件名、builds API 列表与 Blob 下载路径（Accept 覆盖、token 不进 URL）；E2E 在 webServer 注入临时 `AEGIS_ARTIFACT_DIR` 后覆盖真实构建产物显示与浏览器下载（文件名含 report.txt、内容 hello-artifact）以及配置了路径但未匹配的空态。

部署产物关联（批次 H4）测试：`internal/dbmigrate` 从 v23 + 存量项目/目标/构建/产物/部署重放后验证 v24 的五个列类型与默认值（`artifact_id` 可空、快照列 NOT NULL 空默认）、`artifact_id` 外键拒绝不存在的产物、删除构建/产物后 `artifact_id` 变 NULL 而快照保留、部分索引存在、既有部署读作无产物；`internal/deployments` 覆盖 `artifactId` 校验矩阵（不存在/跨项目/跨租户/非成功构建/非法 id/与 `buildId` 不一致，统一 `ErrValidation`）、只给 `artifactId` 时派生 `buildId`、快照写入与 `GetDeployment`/`ListDeployments` 读取、无产物时 JSON `artifact:null`、审计 detail `artifact=<id>`、删除产物行后快照保留且 id 为空、回滚继承快照（含 id 保留/产物行清理后降级/源无产物时保持既有回滚语义）、租户隔离；`internal/httpapi` 用真实 PostgreSQL 覆盖 POST 创建/详情/列表/回滚的 `artifact` 契约（派生 `buildId`、`artifact:null`、400 `validation_failed` 映射、不泄露 storage key）与 OpenAPI 双向契约；前端 Vitest 覆盖部署/产物类型与 JSON 字段契约、`succeededBuildOptions`/标签、不可下载原因、`downloadDeploymentArtifact` 的路径/文件名/空值分支；Playwright 新增 1 例（`tests/e2e/zz-deploy-artifacts.spec.ts`，以文件名字典序最后执行避免影响项目列表分页用例）覆盖真实构建产物→部署关联→详情快照→浏览器下载内容。默认 E2E 套件从 35 例增至 36 例。

构建缓存（批次 2）测试：`internal/config` 覆盖 `AEGIS_BUILD_CACHE_DIR` 未设置（默认关闭）/合法目录（含自动创建，Linux 断言 0700）/目录被文件占用/控制字符/上限越界（启动失败且只点名变量、不回显路径），以及 `AEGIS_BUILD_CACHE_MAX_BYTES` 1MiB–10GiB 与 `AEGIS_BUILD_CACHE_MAX_FILES` 1–100000 的边界；`internal/dbmigrate` 从 v25 + 存量项目/产物 glob 验证 v26 `project_cache_paths` 列类型与可空性、组合主键、position 顺序、项目外键级联与既有数据不变；`internal/projects` 覆盖未配置缓存存储时 create/PATCH 非空 cachePaths 返回 `ErrCachePathsDisabled`、与产物共享的相对 glob 边界（错误文案点名 cache path）、trim 与 position 顺序、create/get/list/update 整表替换与 `[]` 清空、worker `CachePaths` 读取、归档只读、审计 detail 不含 glob；`internal/builds` 用真实 PostgreSQL 覆盖：成功构建 save→第二次构建 restore（内容断言）、分支隔离（不同分支无缓存条目）、失败构建不覆盖旧缓存且后续构建仍恢复旧内容、文件数与字节超限跳过保存且构建成功、junction/符号链接收集拒绝、手工构造的路径穿越/符号链接缓存条目恢复被拒绝（构建继续成功）、并行 workers 同 project/branch 两次构建锁不冲突且最终缓存完整可恢复、不同 project 缓存锁互不阻塞、同键锁被外部持有时 restore/save 超时仍构建成功、缓存根目录不可写仍构建成功且日志用 `<cache root>` 占位、锁获取失败（数据库不可用）返回 best-effort nil、未配置 cachePaths 的项目零缓存日志；`internal/httpapi` 覆盖 cachePaths 回显/PATCH 替换/非法 glob 400/未配置存储 400 `cache_paths_disabled`，以及两次真实构建的 restore/save 与分支隔离；`cmd/server` 覆盖未配置（disabled 日志）/配置（创建目录并 enabled）/非法目录（启动失败且不回显路径）的接线；前端 Vitest 覆盖缓存路径单条/列表校验、trim 序列化、顺序敏感比较与 `projectFormError` 汇总；E2E 的 webServer 注入每次运行唯一的 `AEGIS_BUILD_CACHE_DIR`，既有 36 例保持全绿（现有用例不配置 cachePaths，缓存对其不生效）。

## 架构

cmd/server 负责配置、PostgreSQL 连接池、Redis、迁移与标准库 http.Server 生命周期（监听器先 net.Listen 再 Serve，日志报告实际绑定地址；worker 通过租约启动并随信号上下文退出；进程生命周期验收测试见 cmd/server/ops_test.go）；cmd/rekey 是一次性维护命令，用当前钥与退役钥把存量部署凭据重加密（默认 dry run、`-apply` 才写）；cmd/tenant 是租户运维命令（create/create-admin/list/disable/enable，仅需 `AEGIS_DATABASE_URL`，与 HTTP 用户接口共用校验/哈希/唯一约束/审计逻辑，不依赖 Gin）；internal/config 校验连接 URL、连接数、登录配额、凭据密钥与可信代理（并为运维命令提供同一套连接 URL 校验）；internal/dbmigrate 拥有唯一版本化迁移账本（auth 表与后续模块表共用）；internal/tenants 负责租户身份原语（默认租户保证、slug 校验、CLI 用的 create/list/status）；internal/auth 负责用户/密码/会话/JWT；internal/projects 是项目注册表（校验、活跃/归档生命周期、可见性与成员、分页与事务内审计，读写都带“租户+可见性”谓词，不依赖 Gin）；internal/builds 是构建流水线（触发与编号、单 worker 租约、SKIP LOCKED 领取、临时目录执行、取消看门狗、批量日志、多阶段快照与顺序执行、按项目/分支构建缓存的 restore/save（PostgreSQL advisory lock 串行化、best-effort）、重启恢复，不依赖 Gin）；internal/metrics 是零依赖的 Prometheus 文本暴露（HTTP 计数/延迟直方图 + 构建状态 gauge，独立监听）；internal/deployments 是部署目标（CRUD 与探测 admin-only）与部署任务、审批（按项目写权限授权、按项目可见性过滤；目标注册表、AES-256-GCM 凭据加密、连通性探测、部署编号/快照/状态机、构建产物关联快照（同项目/租户成功构建校验、只给产物时派生 buildId、回滚继承源部署快照）、租约 worker、事件游标、回滚、审批与事务内审计，不依赖 Gin）；internal/reviews 是审查中心（项目内审查编号在项目行锁下分配、pending→approved/rejected/cancelled 状态机、maintainer/admin 决策与发起人取消、事务内审计与可见性过滤、外部结果幂等写入与倒序读取、review.* 通知 outbox 与 notifier；HMAC 验签留在 httpapi，服务层不依赖 Gin）；internal/ingest 是三个签名入站契约共用的载荷规则（delivery id、单行/摘要清洗、展示 URL）；internal/scans 是扫描结果登记（delivery 幂等写入、项目可见性过滤的列表/详情、projectName join，不依赖 Gin）；internal/securityevents 是防御事件登记（签名写入、admin-only 列表/详情、open→acknowledged 确认与事务内审计，不依赖 Gin）；internal/knowledge 是知识库文档注册（纯文本/Markdown 原样存储、标题 ILIKE 搜索转义、所有已登录角色可读、admin-only 写入与事务内审计，不依赖 Gin）；internal/secrets 是独立只写密钥存储（AES-256-GCM + AAD 行绑定、元数据列表、admin-only 新建/轮换/删除与事务内审计，值无读取路径，不依赖 Gin）；internal/secretbox 是共享的 AES-256-GCM 封装（nonce 前置、AAD、密钥未配置语义），secrets 与仓库凭据共用同一实现；internal/repoauth 是项目私有仓库凭据存储（https_token 校验、AES-256-GCM + AAD `aegisflow:repo_credential:<projectId>` 加密 upsert、可见性/管理员或 maintainer 授权、事务内审计、worker 专用的 `ForBuild` 解密路径，不依赖 Gin）；internal/policies 是项目自动化策略（按项目读取/写入门禁配置、admin/maintainer 写入授权、事务内 `policy.update` 审计、为部署提供事务内最新扫描门禁输入，不依赖 Gin，部署服务通过接口注入）；internal/auth 也承载外部身份登录的本地账号侧（OIDC 已验证邮箱关联与 LDAP 目录身份关联、member-only 自动开通、租户内/跨租户解析与 tenant_required、同一 session/refresh/审计路径）；internal/ldap 是真实 LDAP v3 客户端（ldaps/StartTLS、可选服务账号 bind、RFC 4515 转义搜索、sizeLimit=2、用户 DN 二次 bind、固定错误分类与超时，不依赖 Gin 与数据库）；internal/ldaptest 是测试专用的内嵌 LDAP v3 服务器（BER 线协议，bind/搜索/StartTLS/LDAPS/sizeLimit，仅供集成测试）；internal/oidc 是 OIDC 单点登录 relying party（discovery/JWKS 缓存与未知 kid 刷新、授权码+PKCE S256、幂等一次性 state 存储、RS256 id_token 严格校验、成员自动开通策略与登录页 label，不依赖 Gin；Cookie/重定向/限流留在 httpapi）；internal/ratelimit 负责 Redis 共享限流；internal/httpapi 负责 Gin 路由与 Cookie、Origin、CORS、Bearer/RBAC，以及扫描/防御事件/外部结果三个入站接口共用的 HMAC 验签与审计 CSV 导出（RFC 4180 渲染留在 HTTP 层，查询复用 auth 的审计筛选）。JSON 解码按请求校验，不更改 Gin 全局 binding。Gin 1.12 与 Go 1.27 最新补丁兼容（`go.mod` 最低要求 Go 1.26）。

本地双实例样例见 [compose.yaml](../compose.yaml) 与 [部署说明](../deploy/README.md)。应用副本可横向扩展，但数据库、Redis、入口网关的高可用需另行部署；样例单节点依赖不等于整套服务高可用。数据库集成测试未配置 URL 会明确 Skip，不能将跳过当作生产验证通过。