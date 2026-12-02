# 鉴权与会话契约

本文定义 AegisFlow 的登录、会话、跨站防护、租户隔离与角色授权规则。接口字段以 [OpenAPI](../backend/openapi.yaml) 为准，部署要求见 [部署说明](../deploy/README.md)。

## 部署前提

- 前端与 `/api/v1` 必须同源，生产使用同一个 HTTPS 入口；跨站部署不在支持范围内。
- 用户、会话、refresh 令牌与审计存于 PostgreSQL；Redis 只承担共享登录限流，不存会话。
- 多副本无需粘性会话，但所有实例必须使用相同的 JWT 密钥、来源白名单、Cookie 与 TTL 配置、Redis namespace。
- 入口代理地址通过 `AEGIS_TRUSTED_PROXIES` 精确配置；默认不信任 `X-Forwarded-For`。

## 认证端点

| 端点 | 说明 |
|---|---|
| `POST /api/v1/auth/login` | 密码登录；`{username,password,remember?,tenantSlug?}`；返回用户、access token、过期时间并设置 refresh Cookie |
| `POST /api/v1/auth/refresh` | 携带 refresh Cookie，轮换 Cookie 并返回新的 access token |
| `POST /api/v1/auth/logout` | 撤销整个会话并清除 Cookie；幂等 |
| `GET /api/v1/auth/me` | Bearer；返回当前用户与租户信息 |
| `POST /api/v1/auth/password` | Bearer；修改自己的密码，撤销其他会话 |
| `GET/DELETE /api/v1/auth/sessions` | 列出或撤销自己的会话；不返回任何令牌 |
| `DELETE /api/v1/auth/sessions/{id}` | 撤销指定会话；未知会话 404，重复撤销幂等 |
| `GET /api/v1/auth/oidc/config`、`/oidc/start`、`/oidc/callback` | OIDC 单点登录；未配置时返回 503 |
| `GET /api/v1/auth/ldap/config`、`POST /api/v1/auth/ldap/login` | LDAP 目录登录；未配置时返回 503 |
| `GET /api/v1/public-config` | 公开探针，仅返回 `tenantBaseDomain` 与 `samlEnabled` |

`/saml/*` 位于 `/api/v1` 之外，仅在 SAML 启用时注册，见下文。

## 会话与 Cookie

- access token 为 HS256 JWT，默认 15 分钟，仅保存在页面内存，不写入 `localStorage` 或 `sessionStorage`。
- refresh token 不通过 JSON 返回，只保存在 Cookie：`HttpOnly`、`SameSite=Strict`、`Path=/api/v1/auth`、无 `Domain`；`Secure` 由 `AEGIS_COOKIE_SECURE` 显式控制，生产必须为 `true`。
- 勾选“保持登录”时 Cookie 为持久 Cookie，否则为会话 Cookie；绝对期限默认 30 天，刷新不延长。
- refresh 令牌只存 SHA-256 哈希，每次使用后轮换；检测到重放时撤销整个会话。旧 Cookie 失效时前端清空内存并回到登录页。
- 每个请求都回库校验会话、用户状态与角色；角色变更即时生效，禁用账号会立即撤销其全部会话。
- 前端使用 Web Locks 串行化同源多标签页的刷新，使用 BroadcastChannel 同步登录/退出；不支持 Web Locks 的浏览器直接报错，不做降级。
- 修改密码需验证当前密码，成功后仅保留当前会话；管理员重置密码或禁用账号会撤销目标用户的全部会话。
- 最后一个可用管理员不能被降级或禁用（按租户计算）。

## 跨站与限流

- 所有鉴权 POST 必须携带白名单内的 `Origin`；缺失或不在白名单内返回 403。
- 全局拒绝 `Sec-Fetch-Site: cross-site`。仅两个例外：
  - `GET /api/v1/auth/oidc/callback`：OIDC 顶级回跳，使用一次性 state Cookie 与原子消费的 state 行防护。
  - `POST /saml/acs`：IdP 发起的断言 POST，由签名断言与 InResponseTo 防护。
- 登录族（密码、OIDC、LDAP、SAML）共享 Redis 限流配额，默认每 IP 每分钟 10 次；Redis 不可用时返回 503，不回退到进程内计数。
- 限流只覆盖登录族；其他接口依靠角色授权与网络边界，不做全局限流。

## 租户与权限

- 每个用户属于一个租户；业务表均带 `tenant_id`，读写按会话租户过滤，跨租户资源统一返回 404，避免枚举。
- JWT 携带租户标识（`tid`）；服务端同时校验会话与用户记录的租户一致，任一不一致即拒绝。
- 平台管理员（`is_platform_admin`）是部署级标志，只解锁 `/api/v1/platform/*` 租户管理，不改变租户内角色，也不读取租户业务数据。
- 平台管理员不能停用自己所属的租户。

| 操作 | admin | member | viewer |
|---|---|---|---|
| 读取自己的资料、退出、改密、管理自己的会话 | 允许 | 允许 | 允许 |
| 用户管理、审计查询与 CSV 导出 | 允许 | 禁止 | 禁止 |
| 读取 public 项目，或自己创建/被加入的 private 项目 | 允许 | 允许 | 允许 |
| 读取其他 private 项目 | 允许 | 404 | 404 |
| 创建/修改项目、归档/恢复、修改可见性 | 允许 | public 允许；private 需 maintainer | 禁止 |
| 触发/取消/重试构建、发起审查 | 允许 | public 允许；private 需 maintainer | 禁止 |
| 批准/拒绝审查、取消他人审查 | 允许 | 仅项目 maintainer；发起人可取消自己的 pending 审查 | 禁止 |
| 部署、回滚 | 允许 | 项目可写时允许 | 禁止 |
| 部署审批 | 允许 | 禁止 | 禁止 |
| 部署目标、密钥库、防御事件、审计导出 | 允许 | 禁止 | 禁止 |
| 知识库读取 / 写入 | 读取 | 读取 | 读取；写入禁止 |

写权限的判定顺序是：全局角色是上限，项目可见性决定能否读，项目 maintainer 决定 private 项目能否写。页面守卫只影响交互，不能代替服务端授权。

## 单点登录

**OIDC**：授权码 + PKCE（S256），一次性 state（只存哈希）与 nonce，JWKS 验签，`email_verified` 必须为 true。按已验证邮箱关联既有账号；`AEGIS_OIDC_AUTO_PROVISION=true` 时只创建 member，永不创建 admin。账号禁用时拒绝登录。

**LDAP**：真实 LDAP v3 bind，搜索过滤器按 RFC 4515 转义。目录口令不落本地，不写审计。可按配置自动开通 member；可选的组到角色映射默认关闭，开启后按 `memberOf` 同步 admin/viewer/member，仍受最后管理员保护。

**SAML**：SP 发起、单 IdP、单 ACS。启动时加载 IdP metadata；`AEGIS_PUBLIC_BASE_URL` 必填。断言需通过签名、有效期、audience、destination、InResponseTo 与重放校验，之后按邮箱映射到指定租户内**已有**账号。不自动建号、不提权、不支持 IdP 发起登录与 SLO。未配置固定 SP 证书时每次启动生成临时证书，仅适合单副本。

SSO 登录复用与密码登录相同的 session/refresh/审计路径；审计 detail 只记录 `method=<oidc|ldap|saml>` 与固定错误码，不记录断言、邮箱、DN 或 IdP 原文。

## 审计与会话清理

- 审计记录操作人、时间、动作、对象、结果、详情与请求 ID，覆盖登录、账号管理、项目成员、构建、部署目标、部署、审批、审查、防御事件确认、知识库、密钥、策略与仓库凭据等操作。
- 审计与对应状态变更在同一事务提交；重复决策、取消、确认等幂等操作不重复记账。
- 审计 detail 不包含密码、令牌、Cookie、私钥、请求正文或密钥值；构建命令原文也不写入审计。
- 审计查询按租户过滤，仅管理员可用；CSV 导出复用同一筛选，最多 10000 行，超出时返回 `X-Audit-Truncated: true`。
- `AEGIS_AUDIT_RETENTION` 默认 `0`（永久保留）；设置为 24h–8760h 时每小时清理更早的审计行。
- 过期会话与 refresh 历史每小时清理一次，启动时先执行一次。
- 密码登录失败只进结构化日志，不进审计表；限流拒绝同样只记日志。

## 主机 Agent 身份（Phase 1）

主机 Agent 不是用户会话，不能调用任何 `/api/v1` 用户接口：

- 注册：`POST /api/v1/agent/enroll` 由一次性注册令牌授权；令牌由管理员通过 `POST /api/v1/hosts/enrollment-tokens` 生成，只显示一次，默认 1 小时过期，使用后立即失效。
- 心跳与命令结果：`/api/v1/agent/heartbeat`、`/api/v1/agent/commands/{id}/result` 只接受 `Authorization: Bearer <agent token>`；agent token 每主机独立，服务端只保存 SHA-256 哈希。
- Agent 身份固定绑定自己的主机和租户，不能读写其他主机；主机列表、详情、注册令牌与命令记录仅管理员可用。
- Agent 只出站连接，不开放入站端口；Phase 1 不接受任意 shell，未知命令动作会被拒绝并回报失败。
- 注册、主机纳管与命令完成写入 `auth_audit`，detail 只包含主机名/命令 kind/状态，不包含令牌、指标原文或命令输出。

## 开发与验收

- 登录与鉴权始终调用真实后端，不提供 mock JWT、演示账号或 JSON refresh 通道。
- 未接入的页面恒定显示未实现声明，不用演示数据冒充业务结果。
- 后端验证：`go test ./...`、`go vet ./...`；前端验证：`npm run build`、`npm run lint`、`npm test`；浏览器验证：`npm run test:e2e`，需要一次性 PostgreSQL/Redis，配置见 [backend/README.md](../backend/README.md)「验证」。
- E2E 后端显式设置 `AEGIS_LOGIN_RATE_LIMIT=100`，避免同一地址在一分钟内驱动多个账号登录；生产默认仍为 10。
