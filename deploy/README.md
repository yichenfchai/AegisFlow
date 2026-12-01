# 多人、多实例部署基础

应用采用模块化单体、多个无本地会话状态的 Go/Gin 副本。入口负载均衡 → 应用副本 → 共享 PostgreSQL + Redis。用户/会话/刷新历史保存在 PostgreSQL；Redis 只负责共享登录限流。任何副本都可处理登录后请求，无需 sticky session。

## 本地双副本样例

根目录 compose.yaml 提供 PostgreSQL 17、Redis 7.4、两个应用副本和 Nginx 轮询入口，入口只绑定 127.0.0.1:8080。它是联调样例，不是生产高可用模板。

官方镜像 [backend/Dockerfile](../backend/Dockerfile) 的运行阶段包含 `git`（仓库 clone）、`openssh-client`（SSH deploy key clone 使用 `ssh`）与 `docker-cli`（container 构建沙箱），以非 root 用户 `aegis` 运行，默认监听容器内 `0.0.0.0:8080`（宿主暴露仍由 compose 网络与 gateway 端口决定），并内置 `wget /healthz` 健康检查。compose 给两个 api 副本配置了 healthcheck，gateway 等 `service_healthy` 后才启动。

PowerShell 设置 AEGIS_POSTGRES_PASSWORD、AEGIS_JWT_SECRET、AEGIS_BOOTSTRAP_USERNAME、AEGIS_BOOTSTRAP_PASSWORD、AEGIS_BUILD_SANDBOX（本地样例用 `none`，生产用 `container`）后，在仓库根目录运行：

```powershell
docker compose up --build -d
```

变量不要提交仓库。数据库密码在连接 URL 中需要 URL 编码；为简化样例，建议本地使用足够长的字母数字密码。首次初始化后去掉 bootstrap 配置并重建应用容器。前端仍通过 npm run dev 访问 localhost:5173，其 /api 代理到这个 8080 入口。

compose 还透传了部署目标凭据与私有仓库凭据共用的密钥（`AEGIS_SECRET_KEY`、`AEGIS_SECRET_KEY_PREVIOUS`，base64 恰好 32 字节，留空表示禁用凭据存储；生成用 `openssl rand -base64 32`）、审批环境（默认 production）、构建相关开关（`AEGIS_BUILD_*`；沙箱模式必填，本地样例用 `none`，生产用 `container`）与独立监听地址 `AEGIS_METRICS_ADDR`（留空关闭）。要在本地验收 P4 的凭据加密与 rekey 或私有仓库凭据（HTTPS Token 与增强批次 4 的 SSH 私钥），至少设置 `AEGIS_SECRET_KEY`；SSH deploy key 还需要 API 容器内有 `ssh` 客户端（官方镜像已包含）。变量含义见 [后端文档](../backend/README.md)。container 构建沙箱需要额外挂载宿主 Docker socket，compose 末尾以注释给出可选覆盖片段，安全边界见下文「构建沙箱部署」，默认不启用。

Nginx 仅信任固定地址 172.30.88.10/32，对传入 X-Forwarded-For 进行覆盖；如网段冲突，需同时调整 compose 网络、gateway 地址与 AEGIS_TRUSTED_PROXIES。网关不自动重试鉴权写请求，避免 refresh 在上游已提交后被再次执行。不能把 0.0.0.0/0 当作可信代理。本地样例的 gateway 配置同样带构建日志 SSE 专用 location（关闭缓冲、11 分钟读超时），与 TLS 样例一致。

Docker 未安装时，可单独启动 PostgreSQL/Redis，按 backend/.env.example 设置共享 URL，再以不同 AEGIS_HTTP_ADDR 启动多个 Go 进程。

## TLS 终止与反向代理

生产必须让 SPA 与 `/api/v1` 共用同一个 HTTPS 入口（同源），否则 `SameSite=Strict` 的 refresh Cookie、Origin 白名单与 CORS 凭据约定都会失效。TLS 在入口代理终止，应用副本之间保持内网明文；见 [nginx-tls.example.conf](nginx-tls.example.conf)，它在本地样例 [nginx.conf](nginx.conf) 的基础上补了 HTTPS、HSTS、SSE 专用 location、`/healthz`/`/readyz`/`/version` 代理与 SPA 静态托管。

- **版本/健康端点**：`/healthz`、`/readyz` 与发布后冒烟用的 `/version` 都必须在 SPA 兜底之前代理到 API；否则 `location / { try_files ... /index.html; }` 会把它们变成返回 200 HTML 的页面，监控与 `curl -fsS https://<入口>/version` 会“成功”但拿到 `index.html`。compose 的 [nginx.conf](nginx.conf) 是全量代理、不受影响。

- **Cookie 与来源**：入口启用 HTTPS 后设置 `AEGIS_COOKIE_SECURE=true`。该值是显式配置，不会从 `X-Forwarded-Proto` 推断，代理也无法用转发头改变它。
- **可信代理**：`AEGIS_TRUSTED_PROXIES` 只写入口代理的精确地址/CIDR（样例为 `172.30.88.10/32`）。应用只信任来自这些地址的 `X-Forwarded-For`，代理侧必须覆盖而不是追加该头（样例 `proxy_set_header X-Forwarded-For $remote_addr`）。把它写成 `0.0.0.0/0` 等于让任意客户端伪造登录限流来源。
- **SSE**：`/api/v1/builds/{id}/events` 需要关闭代理缓冲，并把上游读超时设到 15s 心跳与 10 分钟服务端流寿命之上（样例用 11m，让服务端先收尾）。普通路径保持 35s 读超时。两个样例都使用该专用 location，且必须排在通用 `/` 或 `/api/` 代理规则之前，避免被普通 location 吞掉。
- **不重试鉴权写**：`proxy_next_upstream off` 必须保留。refresh 在上游已提交后如果被代理重放到另一个副本，会被判定为重放并撤销会话。
- **请求体**：API 的 JSON 处理器限制 16 KiB，入口 `client_max_body_size 16k` 与之一致，超限在代理层直接拒绝。
- **证书**：可用 ACME webroot（样例保留了 `/.well-known/acme-challenge/`），续期后 `nginx -s reload`。证书私钥与 `AEGIS_JWT_SECRET` 一样属于需要备份的机密。
- **数据库与 Redis**：样例 compose 中 `sslmode=disable` 且 Redis 无密码，仅适用于隔离本地网络。生产必须启用 PostgreSQL TLS、Redis 认证/TLS 与网络隔离；应用侧只改连接 URL，不改代码。

## 租户子域路由（增强批次 7，可选）

可选能力：让每个工作空间使用独立 host（`https://acme.example.com`），登录页据此**预填**工作空间标识。它只影响浏览器端的登录预填与提示，**不改变鉴权、租户隔离、Cookie 与 Origin 约定**：服务端仍不按 Host 解析租户，登录请求照常携带 `tenantSlug`，跨租户会话不存在。未配置 `AEGIS_TENANT_BASE_DOMAIN` 时功能完全关闭，行为与升级前一致。

- **配置**：`AEGIS_TENANT_BASE_DOMAIN`（可选）必须是**普通 DNS 域名**——至少两段、小写化、每段 1–63 个 ASCII 字母/数字/中间短横线、总长 ≤253 字节，且不得包含 scheme、端口、路径、查询串、末尾点或 IP 地址（非法值启动失败，日志与错误不回显其他配置）。设置后 `GET /api/v1/public-config` 的 `tenantBaseDomain` 为归一化域名（例如 `"example.com"`），未设置返回 `null`；同一响应还包含增强批次 8 的 `samlEnabled` 布尔字段（未启用 SAML 时为 `false`，见下文「SAML 2.0 单点登录接入」）。该端点无会话、只暴露这两个公开字段、响应 `Cache-Control: no-store`，不泄露租户列表或其他部署配置。
- **浏览器语义**：只有 `https://<slug>.example.com` 的**最左单标签**会被当作工作空间，且必须是合法租户 slug（1–32 个小写字母/数字/中间短横线）。`example.com`（base 本身）、`www.example.com`、`a.b.example.com`（多级子域）、带端口/非法字符的 host 一律**不预填**，宁可让用户手填也不猜测。子域来源的工作空间输入框为**只读**并提示「当前工作空间由访问子域确定」；用户要换工作空间必须走用户菜单「切换工作空间」——确认后先调用既有登出撤销会话，再回到登录页并预填当前工作空间，由用户重新登录（不自动登录、不保留旧会话）。`?tenant=<slug>`（含切换入口）优先于子域且可编辑。
- **DNS 与证书**：为 `example.com` 与 `*.example.com` 配置 A/AAAA（或 CNAME）记录指向入口；TLS 使用同时覆盖 `example.com` 与 `*.example.com` 的证书（通配符只匹配一级，与浏览器侧「只认最左单标签」一致）。只签 base 域名会让所有租户 host TLS 失败；通配证书的私钥与 `AEGIS_JWT_SECRET` 一样属于需要备份的机密。样例见 [nginx-tenant-subdomain.example.conf](nginx-tenant-subdomain.example.conf)（通配 `server_name`、wildcard 证书占位、SSE/健康检查/SPA fallback 与既有 TLS 样例一致）。
- **Cookie 与工作空间隔离**：refresh Cookie 仍是 host-only（无 `Domain` 属性、`Path=/api/v1/auth`、`SameSite=Strict`），因此一个工作空间 host 的会话**不会**自动带到另一个租户 host；用户在每个 host 需要单独登录。这正是「切换工作空间 = 登出 + 重新登录」的语义基础，不要为了「无感切换」给 Cookie 加 `Domain=.example.com`（那会让所有租户 host 共享同一 Cookie，扩大凭证面）。
- **Origin 白名单（必须显式列出，不能放宽）**：既有安全约定要求 `AEGIS_ALLOWED_ORIGINS` 与浏览器实际 Origin **逐字符精确匹配**，没有通配符；浏览器对同源 POST 也会发送 `Origin`，因此每个实际使用的租户 host 都必须列入，例如：
  ```text
  AEGIS_ALLOWED_ORIGINS=https://example.com,https://acme.example.com,https://globex.example.com
  ```
  代理必须原样透传 `Origin`/`Sec-Fetch-Site`（样例只覆盖 `X-Forwarded-For`），**不要**用 `proxy_set_header Origin ...` 改写或用通配符放宽校验。平台控制台动态新建的租户不会自动加入该列表：新增 host 后必须更新 `AEGIS_ALLOWED_ORIGINS` 并滚动重启所有副本，否则该 host 的登录 POST 会被 403 `origin_denied`。若租户集合无法预先枚举（频繁动态开通），建议不使用子域路由，继续用单一 base 域名 + `?tenant=` 预填/深链（功能未配置时行为完全不变）。
- **反向代理**：子域与 base 域共用同一入口与同一批 API 副本；保留 `/api` 代理、SSE 专用 location、`/healthz`/`/readyz` 与 SPA `try_files` fallback；`proxy_set_header Host $host` 只是把 Host 原样转发（应用不据此选租户），不要把它改写成单一固定域名。`/api/v1/public-config` 不需要额外代理规则，也不要在代理层缓存它。
- **验证与边界**：本批单测覆盖 base domain 校验、子域解析（正常/www/多级/端口/非法 slug/未配置）、登录页预填与切换入口参数、切换动作顺序与失败保留会话、public-config 响应形状与缓存头、OpenAPI 双向契约；E2E 覆盖「用户菜单 → 切换工作空间 → 确认 → 登录页预填/提示/密码为空 → 旧会话失效与受保护页重定向」。**未在真实 DNS/证书环境验证**：通配 DNS、通配证书签发与自动续期、真实浏览器在子域的 Cookie/Origin 行为、多副本 TLS 入口；未做每租户品牌、租户配额、按子域自动开通租户、深于一级的子域（如 `eu.acme.example.com`）语义。上线前需在预发环境用真实通配证书跑一遍登录、刷新与退出流程。

## 出站 TLS 与私有 CA

批次 G3 增加**统一的出站 TLS 配置**：服务作为客户端发起的全部 TLS 连接共用一份在启动时构建、之后只读的配置——部署目标探测与部署请求、审批/审查 Webhook、OIDC discovery/JWKS/token、LDAP LDAPS/StartTLS。入站 HTTPS 仍由入口代理终止（见上节），本配置不改变服务端 TLS；构建 `git clone` 由 git 二进制自身的配置决定，也不在本范围。

- **`AEGIS_TLS_CA_FILE`（可选，PEM CA bundle 路径）**：文件被读取并解析后**追加**到操作系统根证书池，而不是替换它，因此公共 CA 与私有 CA 可同时使用。约束：不超过 1 MiB、至少一张证书；文件不存在、为空、非 PEM、含非法证书或超限都会**拒绝启动**，错误信息只含配置项与原因，不含文件内容。私有层级建议把**根 CA 与所有签发中间 CA** 一起放入（Go 用服务端返回的链 + 池中证书构链）；文件内证书顺序不影响结果。
- **容器部署**：把 PEM 挂载进容器并配置容器内路径，例如 `volumes: ['/etc/aegisflow/private-ca.pem:/etc/aegisflow/private-ca.pem:ro']` 与 `AEGIS_TLS_CA_FILE=/etc/aegisflow/private-ca.pem`（compose.yaml 已透传该变量并给出注释示例）。文件在**启动时读取一次**，替换文件后需滚动重启，应用不会热加载。
- **证书轮换建议**：新旧 CA 交叉期先发布**同时包含新旧 CA** 的 bundle 并滚动重启所有副本，再逐步换发服务端证书，最后从 bundle 移除旧 CA 再重启一次；不要在服务端证书未全部换发前删除旧 CA。bundle 可作为配置制品纳入配置管理/部署仓库，但私钥绝不可入库或挂载给应用。
- **覆盖范围与不覆盖**：覆盖部署目标健康探测与部署 POST、审批 `approval.*` 与审查 `review.*` 通知、OIDC 三个客户端（discovery/JWKS/token）、LDAP `ldaps://` 与 StartTLS。不覆盖入站 HTTPS（反向代理职责）、构建 `git clone`（git 自身 `http.sslCAInfo` 等配置）以及 PostgreSQL/Redis 连接（由连接 URL 参数控制）。
- **`AEGIS_TLS_INSECURE_SKIP_VERIFY`（可选，默认 `false`，仅接受 true/false）**：`true` 时跳过所有出站 TLS 证书校验，启动日志打印 WARN（不含敏感信息）。**强烈不建议生产使用**：跳过校验可被内网 MITM 或错误主机冒充，并掩盖证书过期与主机名错误；只用于临时调试或无法获取 CA 的自签内网兜底，用后立即关闭并改用 `AEGIS_TLS_CA_FILE`。
- **`AEGIS_TLS_MIN_VERSION`（可选，默认 `1.2`）**：只允许 `1.2`/`1.3`；`1.0`/`1.1` 及非法值启动失败，不能通过配置降低下限。
- **系统信任库差异**：未配置 `AEGIS_TLS_CA_FILE` 时使用运行环境的系统根证书（Linux 通常来自 `ca-certificates` 包，Windows 是系统证书存储，容器以镜像内证书为准）；不同镜像/宿主信任集合可能不同。生产建议显式配置私有 CA，不要依赖"把 CA 装进宿主"的隐式行为——容器内看不到宿主根证书。
- **未支持/未验证**：mTLS（客户端证书）未支持；部署探测与审批 Webhook 客户端刻意禁用 HTTP 代理（网络守卫需要看到真实目标地址，见 `internal/deployments/netguard.go`），OIDC/审查 Webhook 使用默认 transport 的代理环境变量；多级中间 CA、交叉签名、CRL/OCSP 与真实企业私有 CA 层级需在目标环境验证。

## LDAP 目录认证部署与 TLS

可选能力，未配置 `AEGIS_LDAP_URL` 时功能完全关闭（登录页与密码登录无变化、探针 `enabled=false`、登录 503），不需要任何目录侧准备。启用时：

- **最小配置**：`AEGIS_LDAP_URL`（`ldaps://directory.example.com` 或 `ldap://...`）、`AEGIS_LDAP_BASE_DN`；其他变量按需设置，默认值见 [backend/.env.example](../backend/.env.example) 与 [后端文档](../backend/README.md)。只设置 URL 之外的任一 `AEGIS_LDAP_*` 会启动失败（fail closed）。
- **传输加密是硬性要求**：生产必须使用 `ldaps://`（636）或 `ldap://` + `AEGIS_LDAP_STARTTLS=true`；明文 `ldap://` 仅允许 loopback（本地测试），远端明文会在启动时被拒绝。应用使用系统根证书或 `AEGIS_TLS_CA_FILE` 配置的私有 CA 做证书校验，并强制执行 `AEGIS_TLS_MIN_VERSION`（默认 TLS 1.2）；企业私有 CA 不再需要改装信任库，直接按上文「出站 TLS 与私有 CA」挂载 PEM 即可（跨域主机名/SAN 仍需与目录地址一致）。
- **服务账号**：`AEGIS_LDAP_BIND_DN`/`AEGIS_LDAP_BIND_PASSWORD` 成对配置（搜索需要 bind 时）；留空表示匿名搜索。凭据应由密钥注入工具/环境变量提供，不要写进镜像或提交到仓库；服务账号只需搜索权限。
- **网络与高可用**：应用副本需要能访问目录的 389/636 端口（经防火墙白名单），目录不可达时登录返回 503 而不是拖垮进程；`AEGIS_LDAP_TIMEOUT`（默认 5s，最大 30s）限制单次认证，目录故障时注意与入口代理超时的关系。目录本身的高可用由目录侧负责。
- **账号策略**：默认不自动开通（目录身份必须已关联本地账号）；`AEGIS_LDAP_AUTO_PROVISION=true` 时首登可创建 **member**（永不 admin），并写入请求的租户或 `AEGIS_DEFAULT_TENANT_SLUG` 默认租户，目录必须返回合法 `mail`。目录口令不落本地密码；已有账号的本地密码不受影响。自动开通不放宽角色：即使目录组映射为 admin/viewer，创建当次登录恒为 member，租户管理员必须事先存在于本地（bootstrap、管理员或租户 CLI 创建）。
- **组→角色映射（批次 G1，默认关闭）**：生产建议按「目录组负责授权、本地账号负责人与身份关联」规划：目录侧准备专用组（例如 `cn=aegis-admins,ou=groups,dc=example,dc=com` 与 `cn=aegis-viewers,...`），**不要**把范围过大的内置组（如 AD `Domain Users`）配成 viewer/admin；组 DN 写在 `AEGIS_LDAP_ADMIN_GROUPS`/`AEGIS_LDAP_VIEWER_GROUPS`（多组用分号 `;` 分隔，或用逗号且每个 DN 加双引号），`AEGIS_LDAP_SYNC_ROLES=true` 开启。`AEGIS_LDAP_GROUP_ATTRIBUTE` 默认 `memberOf`（AD/OpenLDAP 常见），其他目录按实际属性名配置；服务账号必须能读取用户条目上的该属性。映射只在**已存在的本地账号**上生效（首次自动开通当次恒为 member）；降级租户内最后一个启用中管理员会被最后管理员保护跳过（登录成功，`user.role_change` 失败结果审计留痕）。嵌套组不递归展开、AD 主组/`memberUid` 反向组不会自动出现，上线前用真实目录账号验证；组结果每次登录实时读取、无缓存，超大目录受单次 100 项上限。上线后监控 `user.role_change` 审计（含 `method=ldap`）确认权限变化符合预期；关闭 `AEGIS_LDAP_SYNC_ROLES`（或清空两个组列表）即可立即回到「本地角色决定」的阶段 G 行为。
- **多租户**：同一份目录配置服务所有租户，账号按租户内用户名/邮箱关联，组→角色映射也只在账号所属租户内生效；如需不同租户使用不同目录 BaseDN/服务账号/组映射，需要后续批次支持（当前不支持）。
- **目录侧检查清单**：`AEGIS_LDAP_USER_FILTER` 恰好一个 `{username}` 且与目录属性匹配；`AEGIS_LDAP_BASE_DN` 下能搜到目标用户且 `username/email/displayName` 属性名正确；开启组映射时确认用户条目上 `AEGIS_LDAP_GROUP_ATTRIBUTE`（默认 `memberOf`）返回的是期望组的完整 DN（大小写/空格不影响匹配，但不做 CN 子串匹配）；目录不允许匿名搜索时必须配置服务账号；口令策略、账号锁定与目录审计由目录侧负责，AegisFlow 只记录本地登录成功/自动开通/角色同步审计。

## SAML 2.0 单点登录接入

增强批次 8 提供部署级 **SAML 2.0 Service Provider（SP）**：从单一 IdP 发起 SP-initiated 登录，按断言邮箱把用户映射到 `AEGIS_SAML_TENANT_SLUG` 工作空间内**已存在**的账号。**无自动建号、无 IdP 发起登录、无 SLO、无多 IdP**；不启用时不需要任何 IdP 侧准备（不注册 `/saml/*` 路由、登录页不变、`GET /api/v1/public-config` 的 `samlEnabled=false`）。配置项完整语义见 [后端文档](../backend/README.md)「SAML 2.0 单点登录」与 [backend/.env.example](../backend/.env.example)。

- **前置条件**：服务必须以 **HTTPS** 公网地址暴露（`AEGIS_PUBLIC_BASE_URL` 非 loopback 时必须 https），且 `AEGIS_SAML_ENABLED=true` 时 `AEGIS_PUBLIC_BASE_URL` 必填；反向代理要保留 302（`/saml/login` → IdP）与 POST（IdP → `<publicBaseURL><ACS_PATH>`）语义，不能把 POST 改写成 GET、不能吞掉 `Set-Cookie`；若使用路径前缀（如 `https://host/aegis`），代理需把 `/aegis/saml/*` 转发到后端顶层 `/saml/*`（失败跳转固定为根路径 `/login`，子路径部署时需由入口代理重写/转发）。生产 `AEGIS_COOKIE_SECURE=true`。所有副本的 IdP metadata / SP 证书配置必须一致（metadata 启动时读取，运行期不刷新）。主机与 IdP 之间需 NTP 同步：库默认允许 180s 时钟偏移、断言签发后 90s 内必须送达，超过即 `assertion_invalid`。
- **多副本与临时证书**：未配置 SP 证书时生成的临时自签名证书**只适合单副本部署**——请求跟踪 Cookie 是用 SP 私钥签名的 JWT、IdP 加密断言也使用该证书，请求落到另一副本会 `state_expired` 或无法解密。**多副本必须为所有副本配置同一对固定 `AEGIS_SAML_SP_CERT_FILE`/`AEGIS_SAML_SP_KEY_FILE`**（同一份 PEM 由密钥管理下发/只读挂载），或由入口保证粘性路由；库的重放缓存是进程内的（每副本独立），跨副本的重复断言由一次性跟踪 Cookie + InResponseTo 拒绝。
- **最小配置**：

  ```bash
  AEGIS_SAML_ENABLED=true
  AEGIS_PUBLIC_BASE_URL=https://aegis.example.com
  AEGIS_SAML_IDP_METADATA_URL=https://idp.example.com/app/.../metadata
  AEGIS_SAML_TENANT_SLUG=acme
  # 生产建议配置固定 SP 证书（PEM，成对；容器内路径需只读挂载）
  AEGIS_SAML_SP_CERT_FILE=/etc/aegisflow/saml-sp.crt
  AEGIS_SAML_SP_KEY_FILE=/etc/aegisflow/saml-sp.key
  ```

  未提供 SP 证书时进程启动生成临时自签名证书并 WARN：**metadata 每次重启都会变化**，导入过 SP metadata 的 IdP 需要重新导入/更新，且重启前的加密断言材料失效；**临时证书只适合单副本**（见上一条“多副本与临时证书”），生产必须配置固定证书并在多副本间使用同一对。IdP metadata 可来自 URL（https；启动时 10s 超时、1 MiB 上限、最多 5 跳，**每一跳复用同一 https/loopback 策略**）或本地文件（运行前由配置管理下发，容器只读挂载）。两者只能配置一个。
- **向 IdP 注册 SP**：IdP 侧需要的两个值可直接从部署环境推出，或打开 `https://aegis.example.com/saml/metadata` 导入 SP metadata：
  - **Entity ID（Audience）**：`https://aegis.example.com/saml/metadata`（可用 `AEGIS_SAML_ENTITY_ID` 覆盖）。
  - **ACS URL（Single Sign-On URL / Reply URL）**：`https://aegis.example.com/saml/acs`（可用 `AEGIS_SAML_ACS_PATH` 覆盖路径）。
  - **NameID**：IdP 可用 emailAddress 格式或任意持久标识；账号匹配依赖**属性**（默认 `email`），NameID 仅在属性缺失且自身是合法邮箱时作为回退。
  - **属性**：IdP 需要在 SAML 断言里下发的账号邮箱属性名必须等于 `AEGIS_SAML_EMAIL_ATTRIBUTE`（默认 `email`），且值是用户本地账号已关联的邮箱（大小写不敏感）。SAML **不会**在登录时改角色：角色始终取既有本地账号记录。
- **常见 IdP 接入步骤示例**（界面名称随厂商版本可能变化，以实际控制台为准）：
  - **Okta**：Applications → Create App Integration → SAML 2.0 → 填写 Single sign-on URL=`https://aegis.example.com/saml/acs`、Audience URI=`https://aegis.example.com/saml/metadata`、Name ID format 选 Email/持久标识；Attribute Statements 增加 `email` → `user.email`（或把 `AEGIS_SAML_EMAIL_ATTRIBUTE` 改成 Okta 的 `user.email` 属性名）；保存后用 **View SAML setup instructions** 里的 **Identity Provider metadata** URL 或 XML 文件配置 `AEGIS_SAML_IDP_METADATA_URL`/`_FILE`；在 Okta 给用户/组分配该应用。
  - **Azure AD（Entra ID）**：Enterprise applications → New application → Create your own application（非库应用）→ Single sign-on → SAML → Basic SAML Configuration：Identifier (Entity ID)=`https://aegis.example.com/saml/metadata`，Reply URL (ACS URL)=`https://aegis.example.com/saml/acs`；Attributes & Claims 增加 `email` = `user.mail`（或 `user.userprincipalname`，并把 `AEGIS_SAML_EMAIL_ATTRIBUTE` 配成对应 claim 名）；下载 **Federation Metadata XML** 作为 `AEGIS_SAML_IDP_METADATA_FILE`，或使用 **App Federation Metadata Url** 作为 `AEGIS_SAML_IDP_METADATA_URL`；通过 Users and groups 分配用户。
  - **Keycloak**：Clients → Create client（Client type SAML）→ 在 Settings 填 Client ID=`https://aegis.example.com/saml/metadata`、Valid redirect URIs=`https://aegis.example.com/saml/acs`；Client scopes 中给该 client 增加 mapper（SAML Attribute，Name=`email`，Value 取 `user.email`）；保存后从 Realm Settings → Endpoints → **SAML 2.0 Identity Provider Metadata** 取得 metadata URL 配置 `AEGIS_SAML_IDP_METADATA_URL`；给用户分配角色/组成员以允许登录。
- **metadata 与证书轮换**：IdP metadata 与 SP 证书/私钥都只在**启动时读取一次**：IdP 侧轮换签名证书后，更新 `AEGIS_SAML_IDP_METADATA_URL` 指向的新文档（或替换 metadata 文件）并**滚动重启**所有副本；SP 证书轮换同理（先让 IdP 同时信任新旧 SP 证书/metadata，再滚动替换）。IdP metadata 的 `validUntil` 到期不会在运行期自动刷新或强制拒绝（库默认不检查过期 metadata），运维需在到期前按计划重启；SP 自身 metadata **不写 `validUntil`**（启动时渲染一次并长期提供，避免运行 48 小时后被 IdP 判为过期）。SP metadata 与 `/saml/*` 是 XML/跳转/表单端点，**不登记在 `backend/openapi.yaml` 契约中**，其路由例外由 `internal/httpapi/openapi_test.go` 的显式白名单 + SAML-enabled engine 双向断言固定。临时 SP 证书没有轮换问题，但每次重启都会变化，不适合生产、也不适合多副本。
- **反向代理与安全**：只在 HTTPS 入口暴露 `/saml/*`；入口代理不要缓存 `/saml/metadata`、`/saml/login`、ACS 响应（后端已 `Cache-Control: no-store`，仍建议代理不缓存）。ACS 是 IdP 从**其自身 Origin 发起的跨站 POST**：后端只对配置的 ACS 路径豁免全局 `Sec-Fetch-Site: cross-site`/Origin 白名单（断言验签是唯一授权），因此**不要**在代理层额外强制 Origin 白名单而拦住 ACS，也不要让 WAF 把 SAML POST 误判拦截。`/saml/login` 与 `/saml/acs` 与密码登录共用 Redis 登录限流（`AEGIS_LOGIN_RATE_LIMIT`），IdP 集中大量用户登录时可适当评估限流值（按客户端 IP）。限流拒绝或 Redis 依赖不可用时这两个端点返回 JSON 429/503（fail-closed，与密码登录一致），**不会** 302 到登录页；只有签名/租户/账号类失败才 302 `/login?saml_error=<固定码>`。
- **故障排查**：`/saml/*` 404 → `AEGIS_SAML_ENABLED` 未开启或启动时未成功构建 SP（启动日志有 `SAML single sign-on enabled`/错误原因）；`state_expired` → 浏览器未带请求跟踪 Cookie（跨站 Cookie 被阻止、经过多跳代理、超过 10 分钟、重复提交、**多副本使用临时 SP 证书导致请求落到另一副本**）或直接在浏览器打开 ACS；`assertion_invalid` → 签名/audience/ACS/时间/InResponseTo 校验失败（IdP 配置的 Entity ID/ACS URL、IdP 证书轮换、时钟偏移）；`email_missing` → 断言没有配置的属性也没有邮箱 NameID；`user_not_found` → 该邮箱在目标租户没有本地账号（SAML 不会建号）；`user_disabled` → 账号或租户被禁用/挂起；`tenant_invalid` → `AEGIS_SAML_TENANT_SLUG` 不存在或已 suspended（`cmd/tenant list` 检查）。失败审计为 `auth.login` + `result=failure` + `method=saml code=<code>`，可据 `requestId` 关联结构化日志中的**固定失败类别**（如 `signature_invalid`、`expired`、`request_id_mismatch`、`unclassified`；日志不含断言/邮箱）。

## 平台管理员开通与平台控制台安全建议

批次 G2 增加**部署级平台管理员**与**平台控制台**（`/api/v1/platform/tenants`）：平台管理员可跨工作空间列出全部租户、创建租户（同时创建该租户首位管理员）、修改租户名称、停用/激活租户。这是部署级运维能力，不是租户内角色：它只解锁平台 API/控制台，**不会**让平台管理员读取其他租户的项目、构建、审计等业务数据（租户边界不变，跨租户业务访问仍一律 404）。

- **首次开通（全新部署）**：在首次初始化时除 `AEGIS_BOOTSTRAP_USERNAME`/`AEGIS_BOOTSTRAP_PASSWORD` 外设置 `AEGIS_BOOTSTRAP_PLATFORM_ADMIN=true`，bootstrap 的首位管理员即平台管理员。该开关**只在真正插入首位账号时生效**，已有管理员不会被隐式提权；设置 `true` 但未配置 bootstrap 账号密码会拒绝启动。初始化完成后按既有要求移除全部 bootstrap 变量。
- **既有部署开通**：使用租户运维 CLI（复用 `AEGIS_DATABASE_URL`，数据库须已由 server 迁移到当前版本）：

  ```bash
  cd backend
  go run ./cmd/tenant promote-platform --email ops@example.com --tenant acme
  # 解除
  go run ./cmd/tenant demote-platform --email ops@example.com --tenant acme
  # 查看哪些租户已有平台管理员（PLATFORM_ADMIN 列）
  go run ./cmd/tenant list
  ```

  按租户内 email 定位；省略 `--tenant` 时若 email 命中多个租户会报歧义并列出候选 slug（需补 `--tenant`）。命令输出不含邮箱/密码。平台标记在数据库读取、JWT 不携带，因此**下一次请求立即生效**（不需要重启或重新登录）。**既有账号的 email 关联**：G2 之前的存量账号（含 bootstrap 管理员、早期 CLI 创建的管理员）没有保存 email，因此按 email 无法定位；请先用 `create-admin --tenant <slug> --email <ops@example.com>`（G2 起会把该 email 关联到首个账号，且 email 在租户内唯一）创建一个专用运维管理员，再执行 `promote-platform --email <ops@example.com>`；OIDC/LDAP 自动开通的账号已带可信邮箱。同一租户内若对同一 email 多次 `create-admin`，仅第一个账号保存该 email（后续账号仍可登录，但不会被 email 定位），这是 email 作为唯一身份关联键的既有语义。
- **最小权限**：只给确实负责跨租户开通/停用的运维账号授予平台管理员；平台管理员同时仍是某个租户内的普通账号，建议单独使用一个专用运维账号并纳入密钥/账号管理。不要用共享账号，不要把平台管理员当作「超级用户」宣传——它不放大租户内权限。
- **防自锁**：平台管理员不能停用**自己所属的租户**（服务端 409 `self_suspend_forbidden`，控制台按钮同时禁用），避免一次操作撤销自身会话。停用其他租户会立即使其登录、refresh 与既有 access token 失效（可恢复）；请确认该租户的业务窗口与通知流程后再操作。
- **恢复路径**：若平台管理员账号被禁用/离职，运维可用同一 CLI 为另一个本地账号 `promote-platform`；若平台管理员所属租户被误停用，可通过 CLI `enable --tenant <slug>` 恢复（CLI 不受平台 API 权限限制，只要求数据库访问）。**不要**直接改库代替 CLI；如需人工修库，必须同时记录变更单并确认审计（平台操作审计写在 actor 所属租户）。
- **暴露面**：平台 API 与普通业务 API 同一端口/同一 HTTPS 入口，没有额外监听；访问控制完全依赖 `is_platform_admin` 标记（每次请求实时校验）与既有 Origin/Cookie/Bearer 约定。入口代理无需新增配置。
- **升级**：schema v20 只新增 `auth_users.is_platform_admin`（NOT NULL DEFAULT false）与部分索引，属于**纯加法迁移**（无数据回填）。但纯加法不等于零锁窗口：`dbmigrate.Apply` 在**同一个事务**内应用全部待执行迁移并持锁到提交（见「滚动升级」→「迁移锁窗口」），运行中的旧副本可继续服务、**不得重启**（账本版本高于旧代码支持范围会拒绝启动，实测 exit 1）。当前发布 schema 为 **v25**，升级窗口与回滚要求见下文。

## 前端静态资源

前端是 Vite 构建的 SPA，生产由 TLS 入口同源托管（[nginx-tls.example.conf](nginx-tls.example.conf) 的 `root /usr/share/nginx/html` 与 `try_files ... /index.html`）；本地开发继续用 `npm run dev`（Vite 代理 `/api` 到 8080 入口），开发服务器不要对外提供服务。

在仓库根目录构建并把产物同步到入口机的静态目录：

```bash
npm ci
npm run build
# dist/ 是唯一需要发布的目录；按入口机实际路径调整目标目录：
rsync -a --delete dist/ /srv/aegisflow/www/
# 若 nginx 以容器运行，把该目录挂到 /usr/share/nginx/html，然后：
nginx -t && nginx -s reload
```

- 发布顺序：先发布后端再发布前端，或先同步静态文件再 reload；API 与前端各自可独立回滚。回滚前端只需把上一版 `dist/` 同步回去并 reload，不需要重启 API。
- 部署后把浏览器看到的入口源（如 `https://aegis.example.com`）加入 `AEGIS_ALLOWED_ORIGINS`，并设置 `AEGIS_COOKIE_SECURE=true`；入口源必须与 SPA/API 实际访问地址一致。
- 缓存策略：`index.html` 不缓存（样例 `expires -1`），`assets/` 下带内容 hash 的文件缓存一年（样例 `expires 1y`）；不要给 `/api/` 响应加缓存，refresh Cookie 与鉴权响应必须 `no-store`（应用自身已设置）。
- `nginx-tls.example.conf` 中 `/api/` 代理、SSE location 与 `/healthz`、`/readyz` 代理都排在 SPA fallback 之前；如果改动顺序，注意不要让 `try_files` 把 API 与健康检查请求返回成 `index.html`（监控会把 200 的 HTML 当成健康）。
- 入口静态根目录只放构建产物，不要把仓库源码、`.env` 或 source map 同步过去；确需保留 source map 时单独存放，不对外公开。
- 若静态资源改由 CDN/独立静态站点提供，仍必须与 API 同源或处于同一站点（见上文同源要求），否则 refresh Cookie 与 Origin 校验会失效。

## 构建沙箱部署

生产推荐 `AEGIS_BUILD_SANDBOX=container` + 宿主 Docker socket（单机或受控内网自托管）。该变量没有默认值：未设置时服务拒绝启动，避免把 `none` 当成隐式回退。官方镜像已包含 `git` 与 `docker-cli`，镜像内仍以非 root 用户 `aegis` 运行；compose 末尾的注释片段给出启用方式（挂载 `/var/run/docker.sock`、设置 `AEGIS_BUILD_SANDBOX=container` 和 `group_add`），默认不启用。

- **socket 的安全边界**：把 `/var/run/docker.sock` 挂进应用容器等价于把宿主 Docker daemon 的控制权交给应用容器——可以启动特权容器、挂载宿主目录，实际上接近宿主 root。只允许受信任管理员部署，不要用于多租户或不可信构建来源；构建命令来自项目配置，本身即可执行任意代码。可选的加固：用只读 Docker socket 代理限制可调用的 API、把构建镜像固定为内部仓库、对宿主 daemon 做审计。
- **socket 组权限**：socket 属主组在宿主上通常是 `docker`（Debian/Ubuntu）或 `root`，GID 因主机而异，不能写死在镜像里。用 `stat -c '%g' /var/run/docker.sock` 取得数字 GID，在 compose 里设置 `group_add: ['<GID>']`，或 `docker run --group-add "$(stat -c '%g' /var/run/docker.sock)"`。GID 变化（重装 Docker、换宿主）后要同步更新。
- **fail-closed**：配置 `AEGIS_BUILD_SANDBOX=container` 后，启动时会探测 docker CLI 与 daemon；缺失 CLI、socket 未挂载/权限不足或 daemon 不可达都会拒绝启动，不会静默回落到 `none`。构建镜像默认 `alpine:3.20`（`AEGIS_BUILD_IMAGE`），首次使用由宿主 daemon 拉取，离线环境要提前 `docker pull`。
- **镜像与资源上限**：每次构建是一个一次性容器：`--network none`、`--read-only`、`--cap-drop ALL`、`no-new-privileges`，只挂载构建目录，CPU/内存/进程数由 `AEGIS_BUILD_CPU`、`AEGIS_BUILD_MEMORY`、`AEGIS_BUILD_PIDS` 限制；超时或取消会显式 kill 容器。
- **多阶段构建与超时（批次 H2）**：同一个构建的全部阶段在同一容器/工作区内**串行**执行（一个阶段一个一次性容器，容器名带阶段序号），因此 `AEGIS_BUILD_TIMEOUT` 是整次构建（所有阶段合计）的预算，而不是每阶段预算——请按“所有阶段合计的最坏耗时”设置，阶段之间也会检查截止时间；超时/取消会杀掉当前阶段的容器并把剩余阶段标记为 `skipped`。阶段之间共享工作区（后一阶段能看到前一阶段生成的文件），工作区在构建结束即删除；批次 H3 起可以在项目配置 `artifactPaths` 把匹配到的文件复制到产物存储（见下文「构建产物存储、保留期与签名分发」），未配置时阶段产物仍不归档；批次 2 起可配置 `cachePaths` 在 clone 之后、执行阶段之前恢复构建缓存并在成功构建后保存（见下文「构建缓存存储」）——缓存只是加速，不改变阶段与产物语义。不要把秘密写进阶段命令（阶段命令原文与 `buildCommand` 一样会出现在项目/构建详情响应中，按项目可见性过滤）。磁盘看门狗（`AEGIS_BUILD_DISK`）按整个工作区统计，不区分阶段；失败即停，人工重试会从第一阶段重跑。
- **clone 与私有仓库凭据**：`AEGIS_BUILD_CLONE=true` 时由 API 进程（运行在应用容器内）用 `git clone --depth 1 --single-branch` 浅克隆，构建命令在 clone 出的仓库目录执行；构建容器本身无网络。公共仓库直接克隆，含内联凭据的 URL 直接失败。**私有仓库凭据支持两种类型**：`https_token`（用户名可选 + token/密码）与增强批次 4 的 `ssh_key`（**无口令** OpenSSH/PEM 私钥 deploy key + known_hosts，用于 `ssh://host[:port]/path` 或 `git@host:path`）。两类凭据都由 `AEGIS_SECRET_KEY` 以 AES-256-GCM 加密存储、任何接口都不回显；凭据**绑定保存时的项目仓库地址**（schema v25 的 `repo_url`），HTTPS Token 只允许 https 或本机回环 http（localhost、127.0.0.0/8、::1），SSH 私钥只允许 SSH 地址，kind 与仓库传输不匹配时保存 400。构建 worker 仅在凭据绑定 URL 与该构建快照 repoUrl 一致且 kind 匹配时注入：HTTPS 走一次性 `http.extraHeader`（Basic 认证），SSH 在构建工作区临时写 `.aegis-ssh/id_key`（0600）与 `known_hosts`（0600）并通过 `GIT_SSH_COMMAND`（`StrictHostKeyChecking=yes`、`IdentitiesOnly=yes`、`BatchMode=yes`、`UserKnownHostsFile` 指向临时文件）使用，clone 结束（成功或失败）立即删除；命令行与日志不含 token、私钥或密钥路径。**修改项目 repoUrl 会自动清除已保存的凭据**（审计 `project.repo_credential.clear`，reason=repo_url_changed），之后需在项目编辑页重新保存；未配置密钥时保存/清除返回 503，解密失败会以通用错误让构建失败，不会静默重试无凭据克隆。**SSH 运维要求**：官方镜像已包含 `openssh-client`（提供 `ssh`）；clone 在 API 容器内执行，容器必须能出网访问 SSH 端口（22 或 URL 中显式端口），`known_hosts` 由项目凭据提供（不会自动 ssh-keyscan、永不首次信任）。有口令私钥、多密钥管理与自动 known_hosts 维护不在本批范围。接口与安全细节见 [后端文档](../backend/README.md) 与 [鉴权契约](../docs/auth-contract.md)。
- **SSH deploy key 运维（增强批次 4）**：为每个私有仓库项目生成**专用、无口令**的 deploy key（`ssh-keygen -t ed25519 -N "" -f deploy_key -C "aegisflow-<project>"`），把 `deploy_key.pub` 以只读 deploy key 权限添加到 GitHub/GitLab/自建 git 的仓库设置中，私钥只粘贴到项目编辑页的「SSH 私钥」字段（write-only，保存后不可再查看）。known_hosts 通过受信任渠道获取（推荐 `ssh-keyscan -H <host>` 后在受控终端核对主机指纹），作为「known_hosts」字段保存；**不会自动 ssh-keyscan，也不会首次信任**，主机密钥轮换后需要重新保存 known_hosts。密钥轮换=重新保存凭据（无历史版本）；旧私钥在宿主侧撤销前仍可能被旧构建使用。修改项目 repoUrl 会自动清除凭据。轮换 `AEGIS_SECRET_KEY` 会使两种凭据都不可解密，构建以通用错误失败，需要重新保存。多副本部署时只有持 build worker 租约的副本执行 clone，凭据与 known_hosts 都存在数据库，不需要在副本间分发文件；每个副本都需安装 `ssh` 客户端（官方镜像已包含），并允许出网访问仓库的 SSH 端口。
- **user 模式**：仅 Linux 裸机且服务以 root 启动时可用，通过 `setpriv` 把 clone 与构建命令降权到 `AEGIS_BUILD_USER` 指定的专用账号；官方镜像是非 root 运行，不满足该模式。需要时单独构建以 root 启动的镜像，并保证该账号存在、`setpriv` 可用。
- **none 仅开发**：以服务账号执行构建命令，启动时打印警告，不代表任何隔离。仅用于本地联调；该模式必须显式设置 `AEGIS_BUILD_SANDBOX=none`，服务不提供隐式默认值。
- **后续选项（未实现）**：DinD（在独立容器内运行 dockerd，把构建流量与宿主 daemon 隔离）与专用 runner（把构建执行拆到独立服务/主机，通过队列或 API 通信）作为后续演进方向，当前版本只提供上述宿主 socket 方案，不包含这两种形态的实现或部署样例。

## 构建容量与并发调优

`AEGIS_BUILD_WORKERS`（1–16，默认 1）控制**持有 Build worker 租约的那个副本**内同时执行的构建数；租约本身不变（部署级仍只有一个副本执行构建，其余副本待命），默认 1 与升级前的串行行为一致。调大它是单副本吞吐手段，不是多副本并行方案。

- **与 `AEGIS_DB_MAX_OPEN` 的关系（最重要）**：运行中构建会持续使用连接池——每个构建 300ms 一次状态看门狗读、500ms 一次日志批量写、阶段状态更新与终态写入；HTTP 请求、迁移、`cmd/tenant`、备份与监控也要用同一 PostgreSQL。`AEGIS_BUILD_WORKERS` 不改变连接池上限，只增加并发占用，因此必须明显小于 `AEGIS_DB_MAX_OPEN`：保守起点是单副本预留 `workers + 8` 个连接（例如 `AEGIS_DB_MAX_OPEN=20`、2 副本时 workers ≤ 4），并为 PostgreSQL `max_connections` 保留 20–30% 冗余给迁移/备份/监控/人工操作。不要用大幅提高 `AEGIS_DB_MAX_OPEN` 的方式换并发：连接是部署级稀缺资源，连接总预算仍是「副本数 × `AEGIS_DB_MAX_OPEN`」。
- **CPU/内存**：`none`/`user` 模式每个并发构建是一条独立进程树；`container` 模式每个并发构建是一个一次性容器，同时占用 `AEGIS_BUILD_CPU`、`AEGIS_BUILD_MEMORY`、`AEGIS_BUILD_PIDS` 上限。按 `workers × (单构建上限 + 编译工具链/语言运行时开销)` 预留宿主 CPU 与内存；示例 compose 的默认 1 是有意保守值，单机建议从 2 起步观察，不要超过宿主实际核数。
- **磁盘**：每个并发构建都有自己的临时工作区，大小上限是 `AEGIS_BUILD_DISK`（默认 2g，超限由看门狗取消构建），因此临时目录所在磁盘至少按 `workers × AEGIS_BUILD_DISK` 预留（clone 与生成文件同时存在）；构建产物另受 `AEGIS_ARTIFACT_MAX_BYTES`/`AEGIS_ARTIFACT_MAX_FILES` 限制。local 后端要按成功构建速率与保留策略规划 `AEGIS_ARTIFACT_DIR` 容量；s3 后端则规划 bucket 容量/请求成本与网络出口带宽（见「构建产物存储、保留期与签名分发」）。构建缓存（批次 2）的容量按「项目/分支数 × 单缓存上限 `AEGIS_BUILD_CACHE_MAX_BYTES`」与保留策略规划：缓存目录与构建工作区通常在同一块共享盘上，恢复会额外占用最多一个缓存上限的空间（见「构建缓存存储」）。
- **连接**：开启构建缓存后，每次 restore/save 还会短暂占用一个**独立连接**持有 PostgreSQL 会话级 advisory lock（等待同一键的锁时也占着该连接，最多 30s）。连接预算在 `workers + 8` 之外再预留 `workers` 个连接（例如 `AEGIS_DB_MAX_OPEN=20`、workers=2 时共约 12 个），见「构建容量与并发调优」。
- **关闭与接管**：worker ctx 取消后不再领取新构建，正在执行的构建按既有语义收尾（服务退出 → `interrupted`，阶段 running→cancelled、queued→skipped），构建 worker 有有界等待（执行协程 15s、进程退出前等待 10s）后才退出；`docker stop`/compose `stop_grace_period` 建议 ≥ 15s。进程被强杀时未收尾的 `running` 行由下一个持租约副本在启动时按既有 `RecoverInterrupted` 标记 `interrupted`，不会重复执行。
- **观测**：启动日志 `build workers configured` 与租约日志 `build worker lease acquired` 都带 `workers` 字段；`AEGIS_METRICS_ADDR` 的 `aegisflow_builds{status="queued|running"}` 可观察队列水位。建议告警覆盖持续堆积（queued 上升且 running 长期不低于 workers）、构建超时率与失败率、构建临时目录磁盘水位与 PostgreSQL 连接使用率。

## 构建产物存储、保留期与签名分发

批次 H3 增加可选的构建产物：成功构建把项目 `artifactPaths` glob 匹配到的文件复制到服务端存储，并可通过 `GET /api/v1/builds/{id}/artifacts/{artifactId}`（Bearer）下载。**默认关闭**：不设置 `AEGIS_ARTIFACT_DIR`（且 `AEGIS_ARTIFACT_STORAGE` 保持默认 `local`）时不收集也不提供下载，升级行为不变；设置后启动会创建目录（`0700`）并验证可写，失败即拒绝启动。增强批次 3 在此基础上增加**显式保留期 GC**（运维命令，默认 dry-run，服务端不自动删除）与**签名分发**（部署目标用短时签名 URL 拉取产物，未配置 secret 时保持关闭）。**增强批次 5 起字节存储可切换到 S3 兼容对象存储**（`AEGIS_ARTIFACT_STORAGE=s3`，无需本地共享目录，见下），API 与数据库契约不变。

- **目录（local 后端，默认）**：`AEGIS_ARTIFACT_DIR` 指向专用目录（示例 compose 为 `/var/lib/aegisflow/artifacts`，镜像已预建并由非 root 用户 `aegis` 持有）。不要指向系统目录、数据库数据目录或 Web 根目录；文件是服务端内部存储，只应通过 API 提供。**s3 模式不使用也不允许配置该目录**（设置即启动失败），因此 s3 部署无需挂载该卷。单构建上限 `AEGIS_ARTIFACT_MAX_BYTES`（默认 512MiB，1MiB–10GiB）与 `AEGIS_ARTIFACT_MAX_FILES`（默认 1000，1–10000）用于限制一次构建可写出的量；注意产物写入发生在磁盘看门狗统计之外，这两个上限才是产物存储的保护（local 目录容量或对象存储配额）。
- **权限与安全**：根目录/构建目录 `0700`、文件 `0600`；只收集工作目录内普通文件（不跟随符号链接，校验路径不逃逸），复制先写临时文件再 rename 并流式计算 sha256，绝不执行产物内容。产物内容本身不做脱敏：不要把秘密写进构建输出文件。**终态原子性（修复批次 C）**：构建 succeeded 状态与产物行在同一事务内 CAS 提交（仅当构建仍为 running），取消/中断竞态不会留下可下载的产物行；收集失败或事务回滚会删除已复制文件。构建日志里的收集失败 system 行只保留相对产物路径与操作系统原因，宿主产物根目录/临时工作区以 `<artifact root>`/`<build workspace>` 占位，项目可见者（含 viewer）看不到宿主绝对路径（s3 后端的 SDK 传输错误 URL，即 endpoint/bucket/object key，以 `<artifact endpoint>` 占位）；API 返回的产物名与 `Content-Disposition` 会过滤控制字符与 Unicode 双向/格式控制符。
- **多副本**：构建收集只由持 worker 租约的副本执行，但**下载可能落到任意副本**。local 后端：单机多副本（示例 compose）必须让所有副本挂载同一个可写共享卷；跨主机部署需要 NFS/共享文件系统，否则一部分下载会 404。**s3 后端没有这个限制**：所有副本直连同一个 bucket，任意副本都能下载任一副本收集的产物，跨主机部署优先选 s3。
- **S3 兼容后端（增强批次 5）**：`AEGIS_ARTIFACT_STORAGE=s3` 后用 `AEGIS_ARTIFACT_S3_ENDPOINT`（如 `https://s3.example.com:9000` 或内网 `http://minio:9000`）、`AEGIS_ARTIFACT_S3_BUCKET`、`AEGIS_ARTIFACT_S3_ACCESS_KEY`/`AEGIS_ARTIFACT_S3_SECRET_KEY` 启用；`AEGIS_ARTIFACT_S3_REGION`（默认 `us-east-1`）、`AEGIS_ARTIFACT_S3_PATH_STYLE`（默认 true，MinIO/Ceph RGW 需要的 path-style）、`AEGIS_ARTIFACT_S3_PREFIX`（可选对象键前缀）与 `AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY`（默认 false）可选。**静态凭据只来自环境变量**（不读取实例角色/ambient 凭据链），启动只校验语法、不列桶/不做 HEAD（受限账号可以没有 ListBucket/HeadBucket 权限）；首次 Put/Get 失败会清晰地让构建 failed 或下载 500。使用**专用 IAM 用户/访问密钥**，最小权限策略（把 bucket/prefix 换成实际值）：
  ```json
  {
    "Version": "2012-10-17",
    "Statement": [
      {
        "Effect": "Allow",
        "Action": ["s3:PutObject", "s3:GetObject", "s3:DeleteObject"],
        "Resource": "arn:aws:s3:::<bucket>/<prefix>/*"
      }
    ]
  }
  ```
  不需要 `s3:ListBucket`（本批不做对象枚举/`-prune-orphans`）；需要 bucket 生命周期策略时由存储管理员单独配置。**TLS**：https endpoint 复用全局 `AEGIS_TLS_CA_FILE`/`AEGIS_TLS_MIN_VERSION`（私有 CA 只需挂载 PEM 并设置该变量），自签端点优先配 CA；`AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY=true` 只是测试/自签内网 fallback，`cmd/server` 会告警，生产不要开启。plain `http://` endpoint（内网 MinIO 常见）允许，但**凭据与产物字节明文传输**，必须只在可信内部网络/服务网格内使用，跨主机/公网必须 https。
- **切换与迁移**：从 local 切到 s3 **不迁移历史对象**——历史行的 `storage_key` 指向本地布局，切换后这些下载 404。保留历史下载的方案：先在 local 模式下用足够长的保留期继续服务，确认旧产物不再需要（或已按 GC 清理）后再切换；或保留原 `AEGIS_ARTIFACT_DIR` 卷只读归档（但旧二进制才能按其布局服务）。不要为了避免 404 在 s3 模式下继续配置本地目录（启动会失败）。反向切换同理：s3 收集的产物在 local 后端下无法读取。**模式切换必须所有副本同时切换配置，不要与滚动升级混用**：旧二进制不认识 `AEGIS_ARTIFACT_STORAGE`/`AEGIS_ARTIFACT_S3_*`，只按 `AEGIS_ARTIFACT_DIR` 接线，而 s3 模式还要求该目录为空；混合窗口内旧副本会把产物功能当成未配置（它执行的构建成功但不收集产物，下载命中旧副本会 404）。切换后再执行 `artifact-gc`：旧后端的历史行在新后端被视为 missing（dry-run 报 `missing_files`，`-apply` 会删行且旧后端对象成为孤儿），需按对象清单/bucket lifecycle 对账清理。**凭据轮换**：本批只有静态 access/secret key，轮换需更新环境变量并**滚动重启所有副本**（收集/下载路径都持客户端），旧密钥在轮换期间若立即失效，正在进行的构建/下载会失败（构建不会留下部分行，下载返回 500/404）；建议先在对象存储侧创建新密钥、滚动重启、再停用旧密钥，并保持 bucket policy 不依赖单一密钥。多个部署/租户可通过 `AEGIS_ARTIFACT_S3_PREFIX` 隔离前缀，但共享 bucket 时的配额/生命周期要统一规划。
- **保留期与 GC（增强批次 3/5）**：`AEGIS_ARTIFACT_RETENTION_DAYS`（整数 0–3650，默认 0）只被维护命令读取，服务端本身**从不自动删除**；0 表示永久保留，此时 `cmd/artifact-gc` 拒绝运行。设置 1–3650 后，通过**显式调度**执行 `artifact-gc`：默认 dry-run 只打印统计（`storage=local|s3 retention_days/would_delete_rows/would_delete_files/bytes/missing_files/skipped_referenced/failed`），确认后加 `-apply`；`-batch`（默认 1000，1–10000）控制每页读取行数，`-include-referenced` 允许删除仍被部署引用的产物，`-prune-orphans`（**仅 local**）额外清理没有 DB 行的文件与空目录，`-timeout` 为整体截止时间。命令读取与服务器相同的后端配置：local 模式需要 `AEGIS_DATABASE_URL`、`AEGIS_ARTIFACT_DIR`（**必须已挂载且存在**；缺失/不是目录会直接失败，绝不会把“卷没挂上”当成文件都已丢失）与保留期变量；s3 模式需要 `AEGIS_DATABASE_URL`、`AEGIS_ARTIFACT_S3_*`（含可选 `AEGIS_TLS_*` 私有 CA）与保留期变量，**不需要本地目录**。s3 模式拒绝 `-prune-orphans`（对象存储没有目录树可走、本批也没有 List/清单能力），请改用 bucket 生命周期/对象清单对账（见下）。local 只打印 `<artifact root>` 占位符、不输出宿主路径；s3 错误不含凭据。单行失败会打印错误并以非 0 退出，但不会中止整次清理；建议先在低峰跑一次 dry-run 评估数量，再开启定时任务。
  - **s3 的孤儿对象与 lifecycle**：`-include-referenced`/保留期的行删除与对象删除是幂等的；数据库回滚清理失败可能留下**没有 DB 行的对象**，本批不提供在线枚举清理，可用对象清单（S3 Inventory）或 `ListObjectsV2` 对账后手工删除，或配置 bucket lifecycle **只针对确定无人引用的前缀/对象年龄**（lifecycle 无法感知 `build_artifacts` 引用，配置过期的生命周期会把仍被部署引用的产物一并删除——必须让对象保留期**明显长于**数据库保留期并留出人工恢复窗口）。另外建议在 bucket 上开启 `AbortIncompleteMultipartUpload`（本批只做单次 PUT，不会产生分片，但其它工具/未来版本可能产生）与版本控制/对象锁策略由存储管理员评估。
  - **被引用产物的语义**：默认**跳过**仍被 `deployments.artifact_id` 引用的产物（删除会让该部署的产物下载变成 404）；`-include-referenced` 时按保留期删除，行删除触发既有 `ON DELETE SET NULL`——部署记录里的 `artifact` 快照（name/path/size/sha256）仍保留、`artifact.id` 变空串、详情页提示「历史产物记录已清理」，但**下载返回 404**。需要保留可下载历史时不要加该 flag，或把保留期设得比部署保留期长。`-prune-orphans` 只清理数据库完全不知道的文件（含符号链接本身，不跟随目标）与清理后为空的目录；删除文件后空的 build 目录在 `-apply` 时自动清理。
  - **cron 示例**（维护主机或后端容器内，先构建二进制 `go build -o /usr/local/bin/artifact-gc ./cmd/artifact-gc`）：
    ```cron
    # 每天 03:30 清理 30 天前的产物；dry-run 去掉 -apply 即可
    30 3 * * * cd /srv/aegisflow/backend && \
      AEGIS_DATABASE_URL='postgres://...' AEGIS_ARTIFACT_DIR=/var/lib/aegisflow/artifacts \
      AEGIS_ARTIFACT_RETENTION_DAYS=30 \
      /usr/local/bin/artifact-gc -apply -prune-orphans >> /var/log/aegisflow-artifact-gc.log 2>&1
    ```
  - **s3 后端的 cron 示例**（不需要挂载产物卷；`-prune-orphans` 不能用于 s3）：
    ```cron
    # 每天 03:30 清理 30 天前的产物对象与行（s3 后端）
    30 3 * * * cd /srv/aegisflow/backend && \
      AEGIS_DATABASE_URL='postgres://...' \
      AEGIS_ARTIFACT_STORAGE=s3 AEGIS_ARTIFACT_S3_ENDPOINT=https://s3.example.com:9000 \
      AEGIS_ARTIFACT_S3_BUCKET=aegis-artifacts AEGIS_ARTIFACT_S3_ACCESS_KEY=... \
      AEGIS_ARTIFACT_S3_SECRET_KEY=... AEGIS_ARTIFACT_RETENTION_DAYS=30 \
      /usr/local/bin/artifact-gc -apply >> /var/log/aegisflow-artifact-gc.log 2>&1
    ```
  - **Kubernetes CronJob 示例**（镜像默认只构建 `server`；可自行构建包含 `artifact-gc` 的维护镜像，或用带 Go 工具链的镜像挂载源码执行 `go run ./cmd/artifact-gc`）：
    ```yaml
    apiVersion: batch/v1
    kind: CronJob
    metadata:
      name: aegisflow-artifact-gc
    spec:
      schedule: "30 3 * * *"
      concurrencyPolicy: Forbid
      successfulJobsHistoryLimit: 3
      failedJobsHistoryLimit: 3
      jobTemplate:
        spec:
          backoffLimit: 1
          template:
            spec:
              restartPolicy: Never
              containers:
                - name: artifact-gc
                  image: <aegisflow-maintenance-image>
                  command: ["/app/artifact-gc"]
                  args: ["-apply", "-prune-orphans"]
                  env:
                    - name: AEGIS_DATABASE_URL
                      valueFrom:
                        secretKeyRef: { name: aegisflow-secrets, key: database-url }
                    - name: AEGIS_ARTIFACT_DIR
                      value: /var/lib/aegisflow/artifacts
                    - name: AEGIS_ARTIFACT_RETENTION_DAYS
                      value: "30"
                  volumeMounts:
                    - name: artifacts
                      mountPath: /var/lib/aegisflow/artifacts
              volumes:
                - name: artifacts
                  persistentVolumeClaim:
                    claimName: aegisflow-artifacts
    ```
    多副本部署时建议只由**一个**调度入口执行（命令本身幂等、重复运行安全，但没有跨副本互斥锁；`-apply` 期间与正在执行的构建/下载并发是安全的：GC 只处理早于保留期的行，文件被删除后下载返回 404，Windows 上被占用文件会保留到下次重试；s3 DeleteObject 幂等，重复运行安全）。s3 后端的 CronJob 把上例的 `AEGIS_ARTIFACT_DIR` 与 `volumeMounts`/`volumes` 换成 `AEGIS_ARTIFACT_STORAGE=s3` 与 `AEGIS_ARTIFACT_S3_*`（凭据用 Secret），不需要 PVC。**容量规划**：local 按「每日成功构建数 × 平均产物大小 × 保留天数」估算目录容量并额外留 inode 余量；s3 同样按对象总量估算 bucket 容量与请求成本（GET 下载、PUT 上传、DELETE 清理各计一次请求），产物不压缩、不去重，同一内容被多个构建收集时各存一份，GC 只释放保留期外的对象。
- **备份**：构建产物字节与 PostgreSQL 分开备份。local 模式用文件系统快照/对象存储同步备份整个根目录；s3 模式由对象存储自身的版本控制/跨区复制/备份策略负责（开启 bucket versioning 后误删可恢复，但注意对象版本也会计费；审计/合规场景按组织策略保留），并把**同一套 S3 配置（endpoint/bucket/prefix/凭据来源）纳入部署配置备份**。`build_artifacts` 行在数据库备份中，但**没有对象时下载只能 404**，因此数据库与产物存储应尽量在同一备份时点。恢复后建议抽样下载验证；local→s3 或 s3→local 切换后历史对象不迁移（见上「切换与迁移」）。若启用了保留期，恢复旧备份时注意 GC 可能已经删除了比备份更老的行/对象：按备份时点重建存储后再跑 dry-run 核对，不要直接对恢复库执行 `-apply` 直到确认保留策略。
- **监控建议**：local 监控产物目录容量与 inode 数；s3 监控 bucket 对象数/容量、请求 4xx/5xx 与延迟（`s3:PutObject`/`GetObject`/`DeleteObject`）、凭据过期/权限错误（`AccessDenied`/`NoSuchBucket`）；两者都监控构建失败日志中的 `build artifacts could not be collected`/`could not be recorded`、下载 404/500 率、`artifact-gc` 的退出码与 `failed=`/`skipped_referenced=` 统计，以及 `AEGIS_ARTIFACT_MAX_BYTES` 触发频率（频繁触发说明项目 glob 或构建输出需要调整）。
- **边界**：无压缩、无 Range/断点续传约定；单文件上限即总上限；产物原样保存，不提供病毒扫描或内容类型校验。**S3 后端**：单次 `PutObject` 上限（AWS S3 为 5GiB）以下才能成功——未实现 multipart 上传，`AEGIS_ARTIFACT_MAX_BYTES` 超过存储单 PUT 上限时大产物会让构建失败；无服务端加密/KMS/Object Lock/存储类配置（由 bucket 策略负责）；无 List/对象清单清理与 lifecycle 自动化（`-prune-orphans` 仅 local）；只支持静态 access/secret key（无 STS/AssumeRole/session token），轮换需重启全部副本；从 local 切换 s3 不迁移历史对象。GC 是显式运维命令，无自动调度、无多副本互斥锁。构建缓存是独立目录（见「构建缓存存储」），**本批未迁移到 S3**，不与产物共用保留/备份策略。
- **部署记录与产物关联（批次 H4）**：部署创建/回滚可选择性关联一条同项目成功构建收集到的产物（schema v24 在 `deployments` 上保存产物元数据快照）。这是**追溯记录**；增强批次 3 起，若配置了签名分发，部署 payload 会额外携带产物元数据与短时签名下载 URL（见下），由目标自行拉取，平台不主动推送内容。产物行/磁盘文件被清理后，历史部署仍显示快照（`artifact.id` 为空、详情页提示「历史产物记录已清理」，下载 404）；若用 `-include-referenced` 清理，即使部署行仍在也会进入该状态。备份时部署记录的产物快照随 PostgreSQL 一起备份，产物明文文件按上文单独备份。回滚会继承被回滚源部署的产物快照，但不会重新上传/分发产物文件（回滚部署的 payload 也会携带继承快照的元数据；快照的产物行已清理时没有 URL）。
- **签名分发（增强批次 3，默认关闭）**：设置 `AEGIS_ARTIFACT_DOWNLOAD_SECRET`（16–256 字节，独立随机值）后，部署执行时会在 payload 的 `artifact` 块中追加 `downloadUrl` 与 `expiresAt`：
  ```json
  {
    "deploymentId": "…", "project": "web", "version": "v1.2.3",
    "environment": "production", "rollback": false, "rollbackVersion": "",
    "artifact": {
      "name": "release.bin", "size": 1024, "sha256": "…",
      "downloadUrl": "https://aegis.example.com/api/v1/artifacts/download?buildId=…&artifactId=…&expires=…&signature=…",
      "expiresAt": 1800000900
    }
  }
  ```
  公开端点 `GET /api/v1/artifacts/download` **不要求会话**（目标不是 AegisFlow 用户）：`signature = hex(HMAC-SHA256(secret, buildId + "\n" + artifactId + "\n" + expires))`，`expires` 为 Unix 秒且是该 token 的最后可用秒；缺参/被篡改/过期统一返回 401（同一消息），未知产物或文件已清理返回 404。响应头与 Bearer 下载一致（`application/octet-stream`、ASCII 安全 `Content-Disposition`、`Content-Length`、`ETag: "<sha256>"`、`Cache-Control: private, no-store`）。未配置 secret 时该端点返回 503、payload 只有 `{name,size,sha256}` 元数据（无 URL），无产物时 payload 不含 `artifact` 字段（保持旧结构兼容）。
  - **目标侧拉取示例**（wget/curl，无需 AegisFlow 账号；下载后务必校验 sha256）：
    ```bash
    #!/bin/sh
    set -eu
    payload=/tmp/aegis-deploy.json   # 部署端点收到的 JSON（此处按目标端实际解析位置调整）
    url=$(jq -r '.artifact.downloadUrl // empty' "$payload")
    sha=$(jq -r '.artifact.sha256' "$payload")
    [ -n "$url" ] || { echo "no artifact download URL in payload" >&2; exit 0; }
    curl -fsS --retry 3 --retry-delay 2 -o /tmp/release.bin "$url"
    echo "$sha  /tmp/release.bin" | sha256sum -c -
    ```
  - **secret 与 TTL**：`AEGIS_PUBLIC_BASE_URL`（必填，http(s)、无 userinfo/query/fragment、≤2048B，可含路径前缀）必须是**部署目标网络可达**的对外 origin；它不必等于浏览器入口，但通常共用同一反向代理/域名。`AEGIS_ARTIFACT_DOWNLOAD_TTL`（默认 15m，1m–60m）应覆盖“部署排队 + 执行 + 目标下载”的总时长；URL 在部署执行时按当前时间重新签名，所以排队不占用 TTL。**URL 是 bearer capability**：拿到即可在 TTL 内下载一次产物，目标侧访问日志、代理日志与 payload 日志都可能记录它，应把 URL 当秘密处理（不要把 payload 打到公开日志）。轮换 `AEGIS_ARTIFACT_DOWNLOAD_SECRET` 会立即使所有未过期 URL 失效（没有单条吊销），轮换后新部署自动使用新密钥；旧部署仍可能持有未过期旧 URL，可先等待 TTL 再停用旧密钥（与 `AEGIS_SECRET_KEY` 轮换不同，本批不支持同时配置新旧分发密钥）。
  - **公网暴露与反向代理**：签名端点与 API 共用同一入口；反向代理必须**原样透传 query string**（`expires`/`signature` 不能被改写/丢弃）、不要对它做缓存（响应已是 `private, no-store`，但代理层也不要覆盖）、不要把 `/api/v1/artifacts/download` 单独限制为仅内网（除非目标也在同一内网）。入口必须使用 HTTPS：token 虽然短时但可被网络中间人截获；若 `AEGIS_PUBLIC_BASE_URL` 配成内网地址而目标在公网，payload 里的 URL 不可达。全局 Origin/`Sec-Fetch-Site` 中间件仍生效：目标应使用普通 HTTP 客户端（curl/wget/语言 SDK），浏览器跨站导航到该 URL 会被 403 拒绝。
  - **未配置/部分配置**：不设置 secret 时功能完全关闭（端点 503、payload 无 URL）；`AEGIS_PUBLIC_BASE_URL` / `AEGIS_ARTIFACT_DOWNLOAD_TTL` 在 secret 为空时不生效（仍校验格式，便于保留 compose 默认 TTL 而不影响启动）。设置 secret 时 `AEGIS_PUBLIC_BASE_URL` 变为必填（缺失启动失败），二者都不回显在日志/错误里。

## 构建缓存存储

批次 2 增加可选的**按项目/分支构建缓存**：成功构建把项目 `cachePaths` glob 匹配到的普通文件保存到服务端目录；同项目同分支的下一次构建在 clone 之后、执行阶段之前把它们恢复回工作区，从而复用依赖/增量产物。**默认关闭**：不设置 `AEGIS_BUILD_CACHE_DIR` 时不恢复、不保存，项目也不能保存非空 `cachePaths`（400 `cache_paths_disabled`），升级行为不变；设置后启动创建目录（`0700`）并验证可写，失败即拒绝启动（错误只点名变量，不回显路径）。

- **目录**：`AEGIS_BUILD_CACHE_DIR` 指向专用目录（示例 compose 为 `/var/lib/aegisflow/build-cache`，镜像已预建并由非 root 用户 `aegis` 持有）。布局为 `<root>/<projectID>/<sha256(branch)[:16]>/current/{manifest.json,files/<工作区相对路径>}`：项目 ID 隔离项目，分支哈希隔离分支（任意 git ref 名都不会变成嵌套路径），`current` 只在保存完成后通过目录 rename 整体替换。`0600` 文件 / `0700` 目录。
- **限额**：`AEGIS_BUILD_CACHE_MAX_BYTES`（默认 1GiB，1MiB–10GiB）与 `AEGIS_BUILD_CACHE_MAX_FILES`（默认 10000，1–100000）是**每个项目/分支缓存**的上限。超限时**跳过保存并记录 warning**，旧缓存保留、构建仍成功；恢复时 manifest 超过当前配置上限按未命中处理。这两个上限只保护缓存目录，不会让构建失败。
- **best-effort 语义**：restore/save 的任何失败（锁等待超时、目录不可写、manifest 损坏、路径/链接异常、磁盘满）都只写构建 system 日志与服务端 warning，**不改变构建状态、退出码、阶段时间线与产物**；日志里的宿主缓存根目录/构建工作区以 `<cache root>`/`<build workspace>` 占位，项目可见者看不到宿主绝对路径。缓存禁用或项目未配置 `cachePaths` 时零行为变化。
- **并发与多副本**：同一 (project, branch) 的 restore/save 通过 PostgreSQL 会话级 advisory lock 串行化（每次最多等待 30s，超时则跳过缓存）；同副本并行 workers 与共享缓存目录的多副本都安全，不同项目/分支的锁与目录互不阻塞。多副本必须共享同一 `AEGIS_BUILD_CACHE_DIR`（单机挂同一个卷；跨主机用共享文件系统）才能共享缓存；不共享则各副本各自缓存，不会互相破坏（锁仍是部署级 PostgreSQL）。目录 rename 保证读者只看到完整旧缓存或完整新缓存；失败的保存不会覆盖旧缓存。
- **安全**：缓存内容不通过任何 API 提供、不被执行，只复制回构建工作区；restore 只接受 manifest 中列出的普通文件（大小逐字节校验），拒绝路径穿越、符号链接/junction 与工作区外的写入，`os.Root` 双向约束。缓存明文存储——**不要把秘密写入被缓存的文件**；文件名与内容不做脱敏。
- **容量与清理**：本批**没有保留期/GC**（与产物相同）。可按 `du -sh "$AEGIS_BUILD_CACHE_DIR"/*/*/current` 监控；清理某个项目的缓存时删除 `<root>/<projectID>/` 即可（构建下一轮会重新生成），无需改数据库；删除项目会级联删除 `project_cache_paths` 配置行，但不会删除磁盘缓存目录，需要运维清理。清理前确认没有正在进行的同键构建（持有锁的 restore/save 会等待）。
- **备份**：缓存是**可丢弃的优化**，通常**不纳入备份**；数据库备份包含 `project_cache_paths` 配置行，恢复后缓存目录为空只会让首次构建变慢。若要保留热缓存，可在停机/低峰时对目录做文件系统快照，但不必与数据库备份严格同一时点。
- **监控建议**：缓存目录容量与 inode、构建日志中的 `build cache save skipped`/`build cache restore skipped`/`build cache lock wait timed out`/`saved N build cache file(s)`/`restored N build cache file(s)`，以及 `AEGIS_BUILD_CACHE_MAX_BYTES` 触发频率（频繁触发说明 `cachePaths` 过宽或需要调大上限/项目拆分）。
- **边界（未实现）**：对象存储后端、跨主机非共享目录的缓存复制、缓存内容加密/病毒扫描、保留期/容量 GC、命中率指标、按依赖锁文件哈希细分缓存键、阶段级缓存。

## 发布产物与版本化部署

发布流程、产物清单、校验与回滚策略见 [RELEASING.md](../RELEASING.md)，版本历史见
[CHANGELOG.md](../CHANGELOG.md)；根目录 `VERSION` 是发布版本的唯一来源。release workflow 在
推送 `vX.Y.Z` tag 后交叉编译 linux/amd64、linux/arm64、windows/amd64 的
`aegisflow-server-*`、`aegisflow-tenant-*`、`aegisflow-artifact-gc-*`，打包前端
`aegisflow-web-<版本>.zip`，附 `SHA256SUMS`，并创建**草稿** GitHub Release；草稿由仓库所有者
核对后人工发布。所有二进制通过 `-ldflags` 注入版本/提交/构建时间，`-version`（三个命令都支持）
与 API 的 `GET /version` 返回同一组值。

### 使用发布二进制部署

1. **校验产物**：下载后 `sha256sum -c SHA256SUMS`；运行 `./aegisflow-server-linux-amd64 -version`
   应输出 tag 版本、tag 提交与 UTC 构建时间。
2. **目录布局（示例）**：`/opt/aegisflow/{server,tenant,artifact-gc}`（可执行）；前端 zip 解压到
   同源入口的静态目录（例如 `/srv/aegisflow/www`，含 `index.html` 与 `assets/`）；配置文件与环境
   变量由密钥注入工具提供，仓库只提供示例（见 [backend/.env.example](../backend/.env.example)）。
3. **启动与健康检查**：用 systemd/supervisor/编排系统托管 server，liveness 用 `/healthz`、
   readiness 用 `/readyz`；`tenant`/`artifact-gc` 是运维命令，不需要常驻。部署后
   `curl -fsS https://<入口>/version` 核对 `version`/`commit`/`date`，确认线上是目标发布版本。
4. **升级**：没有新迁移时滚动替换二进制并重启，一次一个副本、等 `/readyz` 200 后再下一个；
   有迁移时按「滚动升级」先起新副本完成迁移、旧副本不得重启、入口摘流后替换。构建/部署 worker
   所在的副本停止时，运行中的构建会标记 `interrupted`（可重试），尽量避开构建高峰或先排空队列。
5. **回滚**：未应用新迁移 → 换回上一版二进制并重启即可；已应用迁移 → 只能恢复升级前备份 + 旧
   二进制（见「生产化运维」→「回滚策略」），没有“只回退代码”。`tenant`/`artifact-gc` 无持久
   状态，随 server 换回同一版本即可（`artifact-gc` 操作数据库与产物目录，回滚前后先 dry-run
   核对）。

### 使用容器镜像部署

`backend/Dockerfile` 支持在构建时注入版本（默认 `0.0.0-dev`/`unknown`，不冒充发布版本）：

```bash
VERSION="$(cat VERSION)"
docker build \
  --build-arg VERSION="$VERSION" \
  --build-arg COMMIT="$(git rev-parse HEAD)" \
  --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t "aegisflow-api:$VERSION" ./backend
# 构建自检：应输出 aegisflow-server <VERSION> (commit <SHA>, built <DATE>)
docker run --rm --entrypoint /app/server "aegisflow-api:$VERSION" -version
```

镜像 tag 建议与 `VERSION` 一致，生产按 digest 固定并记录在发布单中；容器的路径/端口/健康检查
（非 root、8080、`/healthz`）见上文「本地双副本样例」。容器升级/回滚与应用二进制相同：滚动替换
时注意迁移账本与 `/readyz`，不要用“只换镜像 tag”的方式跳过迁移窗口约束。

## 生产约束

- 前端和 /api 使用同一 HTTPS 入口；生产显式 AEGIS_COOKIE_SECURE=true，保留 Cookie/Origin/Set-Cookie，禁止缓存鉴权响应。
- 官方镜像以非 root 用户 `aegis` 运行，容器内监听 `0.0.0.0:8080` 以便网关访问；只通过受控内部网络和入口代理暴露 API 端口，不要把 8080 直接发布到公网，也不要因为容器内监听通配地址就放宽 `AEGIS_TRUSTED_PROXIES`。
- 所有应用实例使用一致的 JWT 密钥、来源白名单、Cookie 与令牌期限配置、Redis namespace。JWT 密钥轮换需另行设计，不混用旧新密钥副本；密钥丢失会使全部会话失效（用户重新登录即可），因此必须与数据库备份分开保存。
- PostgreSQL 与 Redis 均使用网络隔离、认证和 TLS。Compose 的 sslmode=disable、无 Redis 密码仅适用于隔离本地联调。
- PostgreSQL 是用户、密码哈希、会话的权威来源；需要独立备份、恢复演练与高可用方案，见下文「备份与恢复」。Redis 中断会阻止新登录并使 readyz 返回503，不退回各副本自己的限流。
- 连接预算 = 应用副本数 × AEGIS_DB_MAX_OPEN，须为迁移、管理和其他服务预留空间。应用不持有本地数据库文件。构建并发（AEGIS_BUILD_WORKERS）不改变连接池上限，但每个运行中构建的状态看门狗/日志写入会持续占用池内连接，应明显小于 AEGIS_DB_MAX_OPEN，见「构建容量与并发调优」。
- 迁移和 bootstrap 使用数据库事务 advisory 锁，版本迁移账本检查未知新版本。滚动升级要求 schema 变更遵循先扩展后收缩，见下文「滚动升级」；**带 NOT NULL 新列并回填的迁移（如 v19 的 `tenant_id`）不支持滚动升级，必须全停窗口**，见「生产化运维」→「升级步骤」。纯加法迁移（v20–v26）兼容新旧代码，增强批次 3（产物 GC + 签名分发）**不新增迁移**（schema 仍 v26），但迁移启动时仍在一个事务内持锁（`deployments` ACCESS EXCLUSIVE、`projects`/`builds` SHARE ROW EXCLUSIVE，含非并发索引扫描），大表需低峰/维护窗口，见「滚动升级」→「迁移锁窗口」；已应用迁移后旧二进制不得重启（账本版本高于代码会拒绝启动）。
- PostgreSQL/Redis/Nginx 在示例中各只有一个副本；扩容应用不等于消除依赖单点。生产需按可用性目标配置托管服务、主备或集群及告警。
- 构建 worker 由 PostgreSQL 会话锁保证每个部署只有一个副本执行与恢复；该副本内的并发执行数由 `AEGIS_BUILD_WORKERS` 控制（默认 1 串行，1–16，见「构建容量与并发调优」），租约本身不提供跨副本并行。停止持锁副本时，其正在运行的构建会被标记为 `interrupted`（阶段状态同步为运行阶段 cancelled、未开始阶段 skipped），由下一个持锁副本接管恢复。多阶段构建（批次 H2）在同一 worker 内串行执行，不改变单副本吞吐模型。构建产物（批次 H3）的**收集**也只发生在持锁副本，但**下载可由任意副本提供**：多副本必须共享同一 `AEGIS_ARTIFACT_DIR`（单机挂同一个卷，跨主机用共享文件系统），否则下载可能落到没有文件的副本而 404。构建缓存（批次 2）的 restore/save 在持锁副本内执行，但缓存目录也必须由所有副本共享同一 `AEGIS_BUILD_CACHE_DIR` 才能共享缓存；同一 (project, branch) 的并发 restore/save 由 PostgreSQL 会话级 advisory lock 串行化，不共享目录也不会互相破坏（各副本各自缓存）。
- 审批 Webhook 通知（可选）使用 PostgreSQL outbox 与独立 notifier；生产必须使用 HTTPS（仅回环测试允许 HTTP），配置 `AEGIS_APPROVAL_WEBHOOK_SECRET` 时接收方应校验 `X-AegisFlow-Signature`，并按 `X-AegisFlow-Delivery` 幂等处理。投递失败不会改变审批状态，失败行保留在 `approval_notifications` 供排查。同一通道自 P5-A E4 起同时投递 `review.*` 审查事件（`review_notifications` outbox，签名/重试语义相同），接收方需同时处理 `approval.*` 与 `review.*`。
- 审查外部结果回写（可选，P5-A E4）：设置 `AEGIS_REVIEW_WEBHOOK_SECRET`（16–256 字节）后启用 `POST /api/v1/reviews/{id}/external-results`，第三方工具以 `X-AegisFlow-Timestamp`（±300s）、`X-AegisFlow-Signature`（HMAC-SHA256）与 `X-AegisFlow-Delivery`（幂等键）回写只读结果；未设置时该接口返回 503，读取接口仍可用。外部结果不改变审查状态或部署门禁。密钥未设置/非法不会影响出站审批与审查通知通道。
- 扫描结果与防御事件回写（可选，P5 剩余模块批次 A）：设置 `AEGIS_INGEST_WEBHOOK_SECRET`（16–256 字节，与审查回写密钥独立）后启用 `POST /api/v1/projects/{id}/scans` 与 `POST /api/v1/security-events`，外部扫描/检测工具使用相同的 `X-AegisFlow-Timestamp`/`X-AegisFlow-Signature`/`X-AegisFlow-Delivery` 约定回写（delivery 幂等，`Content-Type: application/json`）；未设置时两个入站接口返回 503，扫描读取接口与防御事件 admin 读取/确认接口仍可用。平台不自研扫描或检测引擎，扫描结果按项目可见性只读展示，防御事件仅管理员可确认（同事务写审计）。
- 部署审查门禁（可选，P5-A E2）：`AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS` 未设置或为空（默认）时不启用，部署创建/回滚行为与之前完全一致。用逗号分隔填写 `development`/`staging`/`production` 后，这些环境的部署创建与回滚必须引用**同一项目**已批准审查的 `reviewId`；缺失、跨项目或未批准统一返回 400 `validation_failed`，请求不会进入审批队列。审查门禁与 `AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS` **叠加**：先校验审查，再走审批状态机。部署行会快照 `deployments.review_id`（schema v12，可空），审计 detail 追加 `review=<id>`。启用前先确认全部副本都升级到包含 v13 的版本：迁移账本不允许数据库版本高于代码支持范围，因此**升级后不能直接回退到旧二进制**，回退需同时恢复数据库备份（见「滚动升级」）。
- 项目自动化策略（P5 剩余模块批次 C，schema v16）：策略是**数据库配置**，不新增环境变量；在项目「策略」页由全局 admin 或项目 maintainer 写入 `requireReview`/`requiredScanVerdict`。策略叠加在 `AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS` 之上，只会加严：`requireReview=true` 时任何目标环境都要求同项目已批准审查，`requiredScanVerdict=passed` 时项目最新一条扫描必须存在且结论为 passed；无策略行 = 默认关闭，既有部署行为不变。创建与回滚走同一套门禁（审查 → 最新扫描 → 审批），命中策略时审计 detail 追加 `policy=<projectId>`。与既有门禁一样，迁移账本不允许数据库版本高于代码支持范围：升级到包含 v16 的版本后**不能直接回退到旧二进制**，回退需同时恢复数据库备份（见「滚动升级」）。审计 CSV 导出（admin-only）只读 `auth_audit`，不改变任何部署状态，也不存在额外的数据面依赖。
- 多租户（阶段 F1–F2 + 批次 G2）：同一部署内的租户共享 PostgreSQL/Redis 与 worker，隔离由 `tenant_id` 与查询谓词保证（业务数据、审计、凭据互不可见，跨租户一律 404）；租户开通有两种入口——运维 CLI `backend/cmd/tenant`（复用 `AEGIS_DATABASE_URL`）与批次 G2 的平台控制台 HTTP API（仅 `is_platform_admin` 账号可用，前端 `/platform/tenants`）。平台控制台只做租户级元数据管理，不读取其他租户业务数据；租户停用/激活走 `PATCH`（停用自己所属租户被拒绝）。升级到 schema v26（当前发布版本，批次 2 的 `project_cache_paths` 构建缓存配置；增强批次 3 的产物 GC 与签名分发不新增迁移）后**不能直接回退旧二进制**（迁移账本高于旧代码支持范围，实测 exit 1），回退只有「恢复升级前备份 + 旧二进制」一条路径；**v18→v19 升级与回滚都必须全停窗口**（旧代码写入不兼容、旧二进制拒绝启动），**v19→v20、v20→v21、v21→v22、v22→v23、v23→v24、v24→v25 与 v25→v26 均为纯加法迁移**（v21 只新增 `project_repo_credentials`；v22 只新增 `project_build_stages` 与 `build_stages`；v23 只新增 `project_artifact_paths`、`build_artifacts` 与一个索引；v24 只给 `deployments` 增加可空 `artifact_id` 外键、四个产物快照列与一个部分索引；v25 只给 `project_repo_credentials` 增加 `repo_url TEXT NOT NULL DEFAULT ''` 并从 `projects.repo_url` 回填；v26 只新增 `project_cache_paths` 项目缓存 glob 表），代码兼容性上可逐副本替换；但迁移启动时由 `dbmigrate.Apply` 在**同一事务**内应用全部待执行版本并持锁到提交（`deployments` 为 ACCESS EXCLUSIVE、`projects`/`builds` 为 SHARE ROW EXCLUSIVE，含非并发 `CREATE INDEX` 扫描），大表需评估并安排低峰/维护窗口、确保没有长事务，迁移窗口内运行中的旧副本不得重启，详见「滚动升级」的「迁移锁窗口」；升级前排队/运行中的构建无需特殊处理——旧构建没有阶段行时 worker 会回退为单条隐式阶段，历史构建详情不返回 `stages`；v23 升级后既有项目 artifactPaths 为空、不收集产物，已成功的旧构建没有产物行；v24 升级后既有部署 `artifact:null`、行为不变；v25 升级后既有凭据获得 URL 绑定（项目 URL 已为空/非 http(s) 的历史行绑定为空串，构建会 fail-closed，需要重新保存凭据）；v26 升级后既有项目 cachePaths 为空、不使用构建缓存，磁盘缓存目录为空，不影响构建。`/t/{tenantSlug}` 租户路径深链已交付；子域路由（浏览器只读预填）与「切换工作空间」已由增强批次 7 交付（见上文「租户子域路由」）；每租户任意自定义域名（子域接管风险见该节）、同一账号跨租户的会话切换、每租户品牌、租户配额与计费仍为后续。其余业务对象级权限按 TODO 推进。
- 部署目标 endpoint 由 admin 配置，admin 是可信配置者，目标 endpoint 属于受信配置面：允许私网/回环（自托管内网场景），拒绝 link-local 与云元数据地址（169.254.0.0/16、fe80::/10、100.100.100.200、fd00:ec2::254）；创建/更新返回 400，运行时在连接建立前按解析后的 IP 再校验一次（防 DNS rebinding）。

## 备份与恢复

### 需要备份的内容

| 对象 | 说明 | 丢失的后果 |
| --- | --- | --- |
| PostgreSQL 数据 | 用户、密码哈希、会话/refresh 哈希、项目（含多阶段构建配置 `project_build_stages`、构建产物 glob `project_artifact_paths` 与构建缓存 glob `project_cache_paths`）、构建与构建日志（含阶段快照 `build_stages`）、构建产物行（`build_artifacts`，文件在磁盘上）、部署目标（含密文 `secret_cipher`）、部署任务（含 schema v24 的产物关联快照 `artifact_id/artifact_name/artifact_path/artifact_size/artifact_sha256`）与部署事件、审批、审批通知 outbox、审查记录与部署的审查引用（`deployments.review_id`）、审查外部结果与审查通知 outbox、项目自动化策略（`project_policies`）、项目私有仓库凭据（`project_repo_credentials`，密文）、审计 | 无法恢复账号、历史、审查记录与待处理审批；未投递的通知事件丢失（审批/审查状态本身在各自业务表）；项目策略丢失后该项目回到默认关闭门禁（部署不再被策略拦截）；仓库凭据丢失后私有仓库构建失败，需重新保存 token；阶段配置/快照丢失后已触发构建无法展示阶段时间线（但仍按快照执行），需从备份恢复；产物行丢失后即使文件还在也无法通过接口下载，需从备份恢复；构建缓存配置丢失后项目不再恢复/保存缓存（构建仍正确，只是变慢），磁盘缓存文件可丢弃重建；部署的产物关联快照丢失后历史部署不再显示关联产物（`artifact:null`），需从备份恢复 |
| 构建产物文件（local 后端） | `AEGIS_ARTIFACT_DIR` 下的 `<buildId>/<序号>-<name>` 文件（构建产物内容，见「构建产物存储、保留期与签名分发」） | 数据库行仍在但下载返回 404；需要重新构建或从文件备份恢复。与数据库备份放在同一时点并分开存放介质；若配置了 `AEGIS_ARTIFACT_RETENTION_DAYS` 定时 GC，旧备份恢复后可能已缺少 GC 删除的行/文件，恢复演练要以 dry-run 核对而不是直接 `-apply` |
| 构建产物对象（s3 后端） | `AEGIS_ARTIFACT_S3_BUCKET`（含可选 prefix）下的对象；备份由对象存储的版本控制/复制/备份策略负责 | 同上：行在而对象缺失时下载 404；跨区复制/版本控制要覆盖到该 bucket/prefix 且与数据库备份时点尽量一致。恢复演练时用 `artifact-gc` dry-run 核对行与对象的保留期，确认对象保留策略比数据库保留期更长再执行清理 |
| 构建缓存文件（通常不必备份） | `AEGIS_BUILD_CACHE_DIR` 下的 `<projectID>/<branchHash>/current/`（可丢弃的构建加速数据，见「构建缓存存储」） | 无数据损失：下一次构建会重新生成；只是首批构建变慢。若需要保留热缓存，可在低峰对目录做文件系统快照，无需与数据库备份同一时点 |
| `AEGIS_SECRET_KEY` | 部署目标凭据、独立密钥库与项目私有仓库凭据（HTTPS Token / SSH deploy key）共用的 AES-256-GCM 当前密钥（base64 恰好 32 字节） | `deployment_targets.secret_cipher` 永久不可解密（受影响目标需重新录入凭据）；`secrets` 历史密文不可解析（无读取路径，影响有限）；`project_repo_credentials.ciphertext` 永久不可解密，相关项目的私有仓库构建失败，需在项目编辑页重新保存凭据 |
| `AEGIS_SECRET_KEY_PREVIOUS` | 密钥轮换期间只用于解密旧密文的退役密钥 | 轮换未完成时旧密文同样不可解密，`rekey` 无法迁移；轮换完成并移除后可不备份 |
| `AEGIS_JWT_SECRET` | 签发 access/refresh 的密钥 | 全部会话失效，用户需重新登录（数据不丢） |
| 入口 TLS 私钥 | 证书私钥 | 需重新签发证书 |
| 部署配置 | 环境变量清单（只写密钥存放位置，不含明文）、编排文件、外部依赖连接信息 | 灾难恢复时需要重建 |

`AEGIS_SECRET_KEY`（及轮换期的 `AEGIS_SECRET_KEY_PREVIOUS`）必须与数据库备份**分开**保存：只有数据库备份而没有密钥，部署目标凭据与项目私有仓库凭据永久不可解密；两者同时泄漏则等价于凭据泄漏。备份里同时包含 `deployment_targets`、`deployments`、`deployment_events`、`approvals`、`approval_notifications`、`reviews`、`review_external_results`、`review_notifications`、`project_policies`、`project_repo_credentials` 等部署治理数据，恢复时整库恢复，不要单独重建这些表。

Redis **不需要备份**：它只保存登录限流计数与 namespace，丢失只会重置配额；重启后 readyz 短暂返回 503、新登录被拒，连接恢复即恢复。不要把 Redis 当作会话或业务存储。

### PostgreSQL 逻辑备份

```bash
# 自定义格式：压缩且可按对象恢复；--no-owner/--no-privileges 便于恢复到不同角色。
pg_dump --format=custom --compress=9 --no-owner --no-privileges \
  --file="aegisflow-$(date -u +%Y%m%dT%H%M%SZ).dump" "$AEGIS_DATABASE_URL"
```

- 频率与保留按 RPO 决定：常见起点是每日全量 + 保留 30 天，重要操作前额外做一次。
- 备份要加密并异地存放；备份内含密码哈希、refresh 哈希与审计记录，泄漏等价于数据库泄漏。
- 建议用只读账号或独立连接做备份，避免与迁移争用 advisory 锁。

### 恢复与演练

```bash
createdb "$RESTORE_URL"
pg_restore --no-owner --no-privileges --dbname="$RESTORE_URL" aegisflow-20260101T000000Z.dump

# 1) 迁移账本必须完整，且不高于目标版本应用支持的版本。
psql "$RESTORE_URL" -c "SELECT max(version) FROM schema_migrations"
# 2) 关键表行数与最近审计时间。
psql "$RESTORE_URL" -c "SELECT count(*) FROM auth_users"
psql "$RESTORE_URL" -c "SELECT max(created_at) FROM auth_audit"
# 3) 部署治理数据恢复完整性。
psql "$RESTORE_URL" -c "SELECT count(*) FROM deployment_targets WHERE secret_cipher IS NOT NULL"
psql "$RESTORE_URL" -c "SELECT count(*) FROM approvals WHERE status = 'pending'"
psql "$RESTORE_URL" -c "SELECT count(*) FROM approval_notifications WHERE status <> 'delivered'"
psql "$RESTORE_URL" -c "SELECT count(*) FROM reviews"
psql "$RESTORE_URL" -c "SELECT count(*) FROM deployments WHERE review_id IS NOT NULL"
psql "$RESTORE_URL" -c "SELECT count(*) FROM review_external_results"
psql "$RESTORE_URL" -c "SELECT count(*) FROM review_notifications WHERE status <> 'delivered'"

# 4) 凭据可解密性（可选冒烟）：cmd/rekey 是“轮换”工具，不是恢复校验工具。
#    它强制要求 AEGIS_SECRET_KEY_PREVIOUS 且必须与 AEGIS_SECRET_KEY 不同；
#    单钥运行会失败（rekey: AEGIS_SECRET_KEY_PREVIOUS is required，exit 1），
#    因此不要用“备份时同一密钥”直接跑 rekey。
#    若确实要用它做只读冒烟，只能做“轮换模拟”：新随机钥当当前钥、备份时点钥当 previous，
#    在 backend 模块目录执行（仓库根目录没有 go.mod），且不要对恢复库加 -apply：
cd backend
AEGIS_DATABASE_URL="$RESTORE_URL" \
AEGIS_SECRET_KEY=<本次演练新生成的随机钥> \
AEGIS_SECRET_KEY_PREVIOUS=<备份时点的当前钥> \
go run ./cmd/rekey
```

第 4 步输出 `dry run: scanned=N already_current=... reencrypted=... failed=0` 表示恢复出的 `deployment_targets.secret_cipher` 能被**备份时点的钥**解开（`reencrypted>0` 即旧钥可解；`already_current` 表示已用本次提供的新钥密封）。`failed>0` 说明恢复出的密文与提供的钥不匹配，先核对备份记录，**不要删除旧钥**；恢复演练不要 `-apply`（会改变恢复库的校验基线）。

**备份恢复后的密钥一致性校验不要用 `cmd/rekey` 单钥进行**，应优先走应用路径：用恢复库启动临时实例，登录管理员并对带凭据的部署目标执行一次「检查」——探测会在内存中解密凭据并发请求，成功即证明密文可解；`secrets` 表按设计没有读取路径，只能通过密钥管理流程确认。`cmd/rekey` 的正式用法是部署凭据轮换（见下文「部署凭据密钥轮换」与 [scripts/ops/README.md](../scripts/ops/README.md) 第 2 节）。

把恢复出的库指向一个**临时**应用实例（不同端口、独立 Redis namespace），等 `/readyz` 返回 200、能登录并读到项目后，再按变更窗口切换生产连接。不要在副本仍在运行时直接覆盖生产库：`pg_restore --clean` 会与在线连接和迁移锁冲突。

- 至少每季度做一次恢复演练并记录实测 RTO/RPO；演练在隔离环境进行，不接触生产凭据。
- 需要秒级 RPO 时使用托管服务的 PITR 或 PostgreSQL WAL 归档；应用本身不实现时间点恢复。
- 应用层审计保留只影响在线数据；备份中更早的审计记录会随备份保留周期存在，两者策略需要分别说明。

## 部署凭据密钥轮换

目标凭据用 `AEGIS_SECRET_KEY` 密封，轮换分两步：先让新钥接管写入、旧钥保留读取，再用维护命令把存量密文改写为新钥。

1. 生成新钥（`openssl rand -base64 32`），把新钥写入 `AEGIS_SECRET_KEY`，把原来的当前钥移到 `AEGIS_SECRET_KEY_PREVIOUS`，滚动重启所有副本。此阶段读路径先试新钥、失败回退旧钥，写入只用新钥，服务不中断。
2. dry run 估算（默认不写库）。命令必须在 `backend` 模块目录执行，仓库根目录没有 `go.mod`：

   ```bash
   cd backend
   AEGIS_DATABASE_URL=<连接 URL> \
   AEGIS_SECRET_KEY=<新钥> \
   AEGIS_SECRET_KEY_PREVIOUS=<旧钥> \
   go run ./cmd/rekey
   ```

   确认 `reencrypted` 与预期一致且 `failed=0`。
3. 加 `-apply` 重跑，逐行重加密：`go run ./cmd/rekey -apply`。
4. 再跑一次 dry run：`reencrypted=0` 且 `already_current` 等于存储凭据的目标数后，删除 `AEGIS_SECRET_KEY_PREVIOUS`，再滚动重启一次。

以上为 bash 语法；PowerShell 依次设置 `$env:AEGIS_DATABASE_URL`、`$env:AEGIS_SECRET_KEY`、`$env:AEGIS_SECRET_KEY_PREVIOUS` 后执行同一 `go run` 命令即可。

`failed>0` 表示某些行的密文两把钥都打不开：命令不会改动这些行，先核对配置与历史数据，**不要删除旧钥**。重加密只改 `deployment_targets.secret_cipher`，不改 `updated_at`、不写审计；命令可以在服务运行期间执行（此时服务已同时持有两把钥）。

## 滚动升级

应用启动时自动执行版本化迁移，并用 advisory 事务锁保证多副本串行；发现数据库版本高于代码支持范围时**拒绝启动**。因此升级的基本约束是「schema 先扩展、代码后使用、旧列最后删除」。

> **例外（硬限制）：v18→v19 不能滚动升级。** v19 给 14 张业务表新增 `tenant_id NOT NULL` 并回填收紧：迁移完成后仍在运行的旧 v18 副本执行 INSERT 会失败（旧代码不写 `tenant_id`），且旧二进制看到 schema 19 会直接拒绝启动（`unsupported schema migration version 19`，exit 1）。凡带 NOT NULL 新列并需要回填的迁移都不能按本节“逐副本替换”执行，必须按「生产化运维」→「升级步骤」的全停窗口流程操作。
>
> **纯加法迁移也有锁窗口，且已应用的迁移没有「只回退代码」。** v19→v20 到 v25→v26 都是纯加法，但 `dbmigrate.Apply` 在启动时用**一个事务**应用全部待执行迁移，锁从第一条 DDL 持有到提交：`deployments` 上的 `ALTER TABLE ... ADD COLUMN`/非并发 `CREATE INDEX` 取 ACCESS EXCLUSIVE（阻塞读写），新表的外键引用 `projects`/`builds` 时取 SHARE ROW EXCLUSIVE（阻塞写），v25 的 `project_repo_credentials.repo_url` 加列与回填同理（详见下节「迁移锁窗口（v20–v25 实测）」）。此外迁移账本只增不减：一旦应用更高版本，旧二进制看到账本高于代码支持范围会**拒绝启动**（实测 exit 1），因此「滚动升级」只描述**升级方向**的新旧副本替换，不代表可以只回退代码；运行中的旧副本可继续服务，但**不得重启**。

1. **升级前**：完成一次备份并确认可恢复；记录当前 `SELECT max(version) FROM schema_migrations`；确认后端与前端来自同一发布版本。
2. **逐副本替换**：一次下线一个副本，等新副本 `/readyz` 返回 200 再处理下一个。入口应在此期间把该副本摘除；未持 worker 租约的副本可以安全替换。
3. **构建 worker**：停止持锁副本会把正在运行的构建标记为 `interrupted`（不是业务失败，可重试）。升级窗口尽量避开构建高峰，或提前清空排队构建。
4. **前端**：静态资源与 API 在同一入口后，先发布后端再发布前端；前端只调用同源 `/api/v1`。同步 `dist/` 后 `nginx -s reload`，见「前端静态资源」。
5. **验证**：`/readyz` 200；管理员登录；项目列表与构建详情可读；触发一次构建并看到日志；审计页出现对应 `build.trigger` 记录。
6. **回滚**：**没有「只回退代码」**。迁移账本只增不减，一旦应用了更高版本，旧二进制看到账本高于代码支持范围会拒绝启动（实测 v20/v23 二进制对 v24 库均 exit 1，`unsupported schema migration version ...`）；即使本次是纯加法迁移也一样。运行中的旧副本可继续服务到被替换，但**不得重启**，滚动发布只能「新替换旧」。真正回滚必须恢复**升级前备份**（建议恢复到新库）并让旧二进制指向它——迁移账本没有 down migration，不要指望回退脚本；若迁移删改过列，还必须先停掉全部副本（见「生产化运维」→「回滚策略」）。

**迁移锁窗口（v20–v25 实测；v26 同样是纯加法、只新增一张配置表，未重复压测）**

`dbmigrate.Apply` 先取 advisory 事务锁，然后**在同一个数据库事务内**按顺序执行所有待应用版本的 DDL，最后一次性提交。因此连续版本共享同一个持锁窗口（实测 v21–v24 的 `schema_migrations.applied_at` 完全相同），不是逐版本各自提交；任一语句失败整体回滚，不会留下半应用结构。

- **锁级别（v20→v24 实测，PostgreSQL 17.6）**：`deployments` 持 **ACCESS EXCLUSIVE**（来自 v24 的 `ALTER TABLE ... ADD COLUMN` 与非并发 `CREATE INDEX`，阻塞该表读写）；`projects`、`builds` 持 **SHARE ROW EXCLUSIVE**（来自 v21–v23 新建表的外键引用，阻塞写入但不阻塞普通 SELECT）；二者都持到整个事务提交才释放。
- **实测成本（1,000,000 行 `deployments`，626 MB）**：`ADD COLUMN artifact_id ... REFERENCES build_artifacts(id)` 12.8–20.8 ms（PG 17 对新加可空列跳过全表校验）；4 个 `NOT NULL DEFAULT` 快照列各 0.3–2.8 ms（仅元数据、`atthasmissing`、不重写表）；唯一随行数线性增长的成本是非并发 `CREATE INDEX deployments_artifact_idx` **375 ms**（约 0.375 s/100 万行）。小数据量库 v20→v24 从进程启动到 `/readyz` 共 **774–832 ms**，v24 重复启动 283 ms。
- **生产建议**：先查 `SELECT reltuples::bigint, pg_size_pretty(pg_total_relation_size('deployments')) FROM pg_class WHERE relname='deployments'`，按 ~0.375 s/100 万行估算索引时间并留余量；大表/高写入部署安排低峰或维护窗口，迁移期间避免长事务（长事务会延长锁等待）并观察 `pg_locks`。入口可让 `deployments`/`projects`/`builds` 的写入短暂排队，`deployments` 的读请求也会等待；若未来 `deployments` 达到千万级，应考虑把该索引拆到支持 `CREATE INDEX CONCURRENTLY` 的独立迁移机制（当前 `Apply` 的单事务模型不支持）。
- **迁移窗口内不要重启旧副本**：旧副本可以继续服务（不写新列），但重启会因账本版本高于旧代码支持范围而 exit 1；滚动发布只做「新替换旧」。

**网关 upstream 与静态地址**：样例 Nginx 的 `upstream` 是写死副本地址的静态列表，启动时只解析一次；副本重建后容器 IP 变化时，旧地址会继续被使用并返回 502/超时。因此每次替换副本后执行 `nginx -t && nginx -s reload`（reload 平滑），或改用 DNS `resolver` + 动态 upstream、服务发现或主动健康检查。compose 的 gateway `depends_on: service_healthy` 只覆盖首次启动，不覆盖运行期重建；滚动发布需要编排系统的健康检查与网关重载配合。健康判断用 `/readyz`（依赖就绪，503 表示不可用），`/healthz` 只表示进程存活。`proxy_next_upstream off` 是有意的安全取舍：login/refresh/logout 等鉴权写请求不会自动重放到另一个副本，上游故障时宁可返回 5xx 让客户端重试，也不冒 refresh 已提交后被再次执行的风险。

**schema 变更约定**：新增列必须带默认值或允许 NULL；新代码兼容旧数据；删除/重命名放在后续版本，并至少跨一个发布周期。

## 生产化运维（升级/回滚/备份/租户级迁移）

本节把升级、回滚、备份恢复与租户迁移串成可执行的运维流程；脚本用法、参数与故障排查见 [scripts/ops/README.md](../scripts/ops/README.md)，脚本本身（`scripts/ops/backup-postgres.ps1`、`restore-postgres.ps1`、`export-tenant.ps1`、`import-tenant.ps1`、`verify-schema.ps1`）面向 Windows PowerShell 5.1 与 `pwsh`，且**不在 CI 中运行**（需要真实数据库与凭据）。当前 schema 版本是 **v26**（v20 平台管理员标记；v21 私有仓库凭据；v22 多阶段构建；v23 构建产物；v24 部署产物关联；v25 凭据 URL 绑定/安全修复 F1；v26 项目构建缓存 glob），v20–v26 均为纯加法，但迁移在启动时同一事务内持锁，见「滚动升级」→「迁移锁窗口」；迁移只向前、没有 down migration，回滚必须走"恢复升级前备份 + 旧二进制"，不存在"只回退代码"。

**本版本的硬限制：v18→v19 必须全停窗口，不能滚动升级。** v19 迁移给 14 张业务表新增 `tenant_id NOT NULL` 并回填收紧：旧 v18 代码的 INSERT 不写该列（迁移后仍写入会失败），旧二进制看到 schema 19 会拒绝启动（实测 exit 1，`unsupported schema migration version 19`）。因此不能按“滚动升级/先起新副本”执行；回滚同样需要停全部副本。以下升级步骤即按全停窗口编写。

### 升级前检查清单

- [ ] 已用当前版本完成一次全库备份，`.dump` 与 `.sha256` 均落盘、**离线/加密保存**，并记录 SHA-256 到变更单。
- [ ] 已记录当前 `SELECT max(version) FROM schema_migrations`（例如此次升级前是 18），并确认目标版本所需迁移清单来自同一发布线；v18 基线另用 psql 记录结构/行数（见 [scripts/ops/README.md](../scripts/ops/README.md) 第 5 节；`verify-schema.ps1` 只适用于 v19+，对 v18 会 `[SKIP]`/exit 2）。
- [ ] 已确认磁盘空间：备份大小、恢复演练库、PostgreSQL 数据目录与 WAL 均有足够余量（恢复需要一份额外全库空间）。
- [ ] `AEGIS_SECRET_KEY`（轮换期还有 `AEGIS_SECRET_KEY_PREVIOUS`）、`AEGIS_JWT_SECRET`、TLS 私钥等机密已单独备份，且与数据库备份**分开存放**；轮换中的密钥不要提前删除。
- [ ] 已确认所有副本/worker 都能在窗口内停止与重启，构建/部署队列已排空或允许 `interrupted`，网关摘流与恢复步骤明确。
- [ ] 已确认这是**全停窗口**：起新版本前所有旧副本与 worker 都会停止（v18→v19 不支持逐副本滚动或“先起新副本”），且已用 `pg_stat_activity` 确认没有旧应用连接在写库；回滚同样需要全停。
- [ ] 已安排变更窗口与回滚决策人，并通知管理员/用户登录与在线请求会在窗口内中断（可接受会话连续，或按策略强制重新登录，见「升级后的会话与 token」）。
- [ ] 已确认部署的 `AEGIS_DEFAULT_TENANT_SLUG` 在数据库中仍存在（v18/v19 升级与租户导入后尤其重要），否则 server 会拒绝启动。

### 全库备份（升级前必须）

```powershell
$env:PGPASSWORD = Get-Content C:\secrets\pg.txt
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/backup-postgres.ps1 `
  -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup `
  -OutputDir D:\backups -SslMode verify-full
```

备份完成后确认输出中的 schema/归档库名、表数、TOC 条目数、文件大小与 SHA-256，并把哈希写入演练记录。`pg_restore --list` 校验失败或退出码非 0 时**不要继续升级**。Linux 环境等价的 `pg_dump` 命令见上文「备份与恢复」；恢复演练与租户导出同样可在隔离主机执行。

### 升级步骤

> **适用范围与硬限制**：本节按 v18→v19 的**全停窗口**编写。v19 给 14 张业务表新增 `tenant_id NOT NULL`（先加列、回填、再 `SET NOT NULL` 并建新索引），旧 v18 代码的 INSERT 不写该列，因此迁移完成后不能有任何旧副本继续写入；旧二进制看到 schema 19 也会拒绝启动（实测 exit 1：`unsupported schema migration version 19`）。**不得按“滚动升级/先起新副本”操作**；以后凡带 NOT NULL 新列并需要回填的迁移同样必须全停。

1. **停写/摘流（全停）**：入口摘流后**停掉全部旧版本副本与 worker**，不要保留任何旧进程；用 `pg_stat_activity` 确认没有旧应用连接在写库。停 worker 时正在运行的构建会被标记 `interrupted`（不是业务失败，可重试），排空或接受该状态。
2. **备份**：按上一节执行全库备份并校验归档（`pg_restore --list` 失败不得继续）；记录 `schema_migrations` 当前最大版本。升级前 v18 基线另用 psql 记录（见 [scripts/ops/README.md](../scripts/ops/README.md) 第 5 节）：账本 18、默认租户行、14 张业务表 `tenant_id` 查询返回 0 行、关键表行数；`verify-schema.ps1` 只适用于 v19+，对 v18 会 `[SKIP]`/exit 2，这是预期而不是失败。
3. **起单个新版本实例完成迁移**：只启动**一个**目标版本实例（当前发布目标 schema 为 **v26**；若从 v18 起跳，迁移链包含 v19 的全停变更，必须按全停窗口执行；从 v19/v20 升级到 v25 是 v20–v25 的纯加法链，代码兼容性上可逐副本替换，但迁移在启动时由 `dbmigrate.Apply` 在**同一事务**内持锁（`deployments` ACCESS EXCLUSIVE、`projects`/`builds` SHARE ROW EXCLUSIVE，含非并发索引扫描，见「滚动升级」→「迁移锁窗口」），大表应安排低峰/维护窗口并确保没有长事务；迁移窗口内不要重启仍在运行的旧副本），等待 `/readyz` 返回 200，观察启动日志确认 `schema_migrations` 已推进到目标版本；**迁移校验通过前不要启动其余副本**。
4. **校验 schema**：

   ```powershell
   powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/verify-schema.ps1 `
     -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup -ExpectedVersion 26
   ```

   要求退出码 0 且全部 `[PASS]`（v26 库共 112 项）：v19 基线（`schema_migrations` 连续、24 张表齐全、14 张业务表 `tenant_id` NOT NULL 且外键/唯一索引存在）+ v21–v24（`project_repo_credentials`/`project_build_stages`/`build_stages`/`project_artifact_paths`/`build_artifacts` 表、关键列、PK/FK/UNIQUE/CHECK、`deployments.artifact_*` 列与 FK `ON DELETE SET NULL`、两个索引）+ v25（`project_repo_credentials.repo_url NOT NULL text`）+ v26（`project_cache_paths` 表、三列类型、`(project_id, position)` 主键与项目级 `ON DELETE CASCADE` 外键）；24 张 v19 表 + 5 张 v21–v23 新表 + 1 张 v26 新表 = 30 张 public 表。版本感知说明见 [scripts/ops/README.md](../scripts/ops/README.md) 第 5 节：v19–v23 库（或 `-ExpectedVersion < 24`）只校验 v19 基线并明确提示、退出码 2，不会虚假宣称当前版本通过；v24 库只校验 v19+v21–v24，v25 库再校验 v25 列；`-ExpectedVersion` 高于检测版本则退出码 1。再用 psql 抽查回填：14 张表 `tenant_id` 全部非空并回填到默认租户（如 `SELECT count(*) FROM projects WHERE tenant_id IS NULL` 应为 0；单租户部署中 `SELECT DISTINCT tenant_id FROM projects` 只有默认租户）。
5. **冒烟（单实例）**：`/healthz` 与 `/readyz` 200；管理员与一个普通租户用户（带 `tenantSlug`）登录成功；项目列表、构建详情、部署目标与审查/审批列表可读；多租户环境抽查另一个租户数据不可见（跨租户 404）。
6. **起其余副本并恢复流量**：确认迁移与冒烟通过后，再按依赖顺序启动其余副本、接回网关并恢复写入，观察错误率、`/readyz`、构建/部署 worker 日志。
7. **收尾**：确认构建/部署 worker 已领取租约、队列恢复；把备份哈希、迁移版本、冒烟结果、负责人写入演练记录。

**升级后的会话与 token（v18→v19）**：不要默认声称升级会让 token 失效。v18（阶段 F1，自 commit `9c0bb46` 起）签发的 access token 已带 `tid`（租户 id），v19 迁移不改 `auth_sessions`/`auth_refresh_tokens`，因此**升级前签发的 access token 与 refresh 会话在升级后通常仍然有效**（实测旧 access token 访问 `/auth/me`、`/projects` 均 200；会话连续不影响隔离，租户 id 已在 token 内强制）。若安全策略要求升级窗口强制全体重新登录，可选：

- **接受会话连续（默认）**：不做额外操作；v18 起 token 已带租户 id，升级不降低隔离强度。
- **强制重新登录**：轮换 `AEGIS_JWT_SECRET`（所有副本统一使用新密钥并重启）使**所有 access token 立即失效**；refresh token 是数据库中的不透明令牌，不受 JWT 密钥影响，还需**清理或等待 refresh 会话过期**（默认 `AEGIS_REFRESH_TTL=720h`/30 天）：DBA 按运维策略删除 `auth_sessions`/`auth_refresh_tokens`（当前没有会话吊销运维 CLI，需按租户/时间批量执行 SQL）或等待其过期，也可通过禁用/重设账号等既有策略撤销会话。

两种方式影响不同：只轮换 JWT 密钥会让在线 access token 立即 401、前端触发重新登录，但未清理的 refresh 会话仍可换取新 access token；清理 refresh 会话则所有用户必须重新登录。请在变更单记录所选策略与执行时间。

### 回滚策略（已应用迁移后不可 down migrate）

迁移账本没有 down migration，且 v13/v16/v19 之后（含 v20–v26）旧二进制无法读取更高版本 schema（启动时拒绝，实测 exit 1，`unsupported schema migration version N`）。因此**「只回退代码」不是一条可行路径**：运行中的旧副本可以继续服务到被替换，但**不得重启**（重启即拒绝启动），滚动发布只能「新替换旧」。因此：

- **回滚 = 恢复升级前备份 + 回退旧二进制**，不是执行反向 SQL、也不是只回退代码。升级前备份是唯一可信回滚点，没有可用备份就不应在生产执行不可逆迁移；即使本次迁移是纯加法（v19→v20 … v25→v26）也一样，纯加法只保证**升级方向**的代码兼容性。
- **v18→v19 回滚同样需要全停窗口**：停掉**全部** v19 副本与 worker → 在**新库**恢复升级前 dump（`restore-postgres.ps1` 默认拒绝覆盖；建议恢复到新库；脚本会打印恢复库的 `schema version X / 表数 / 行数摘要`）→ 校验恢复库：v18 版本时 `verify-schema.ps1` 会 `[SKIP]`/exit 2（预期行为），改用 psql 基线检查（账本 18、默认租户行、14 张业务表 `tenant_id` 返回 0 行、关键表行数与升级前一致）→ 用旧版本二进制指向恢复库启动 → `/readyz`+登录+关键列表冒烟 → 切流量。不要用 `pg_restore --clean` 直接覆盖在线库（会与在线连接/迁移锁冲突）。
- 恢复出的库同样需要备份时点的 `AEGIS_SECRET_KEY`（及轮换期旧钥）。**不要用单钥 `cmd/rekey` 校验**：rekey 是轮换工具（要求 `AEGIS_SECRET_KEY_PREVIOUS` 且与当前钥不同）；可做“轮换模拟”dry run（新随机钥当当前钥、备份时点钥当 previous，`failed=0`）或用临时实例登录 + 部署目标探测路径验证，见「备份与恢复」。
- 前端静态资源可独立回滚到上一版 `dist/` 并 `nginx -s reload`；API 与前端允许分开回退，但 schema 只能通过恢复备份回退。
- 若只是应用版本问题而 schema 未变，可以只回退二进制；一旦迁移已应用，回退二进制前必须确认它兼容当前 schema 版本（任何已应用的更高版本迁移之后，旧二进制都会拒绝启动）。

### 租户级备份/恢复（tenant 迁移）

单个租户迁移不搬整库、不迁移会话：用 `export-tenant.ps1` 导出该租户 **26 张表**的全部业务数据（schema v26：含 `secrets`/`deployment_targets`/`project_repo_credentials` 密文与凭据 URL 绑定、`project_build_stages`/`project_artifact_paths` 阶段与产物 glob 配置、`project_cache_paths` 构建缓存 glob 配置、`build_stages` 阶段快照、`build_artifacts` 产物行、`deployments` 的产物关联快照列，以及 `project_members` 项目成员），在目标库用 `import-tenant.ps1` 单事务导入。

- **产物文件不在导出包内**：`build_artifacts` 只导出数据库行，`AEGIS_ARTIFACT_DIR` 下的产物文件需要按「构建产物存储、保留期与签名分发」单独备份/同步；只导入数据库行会让下载返回 404。部署记录里的产物快照随数据库行一起迁移。
- **凭据绑定**：`project_repo_credentials.ciphertext` 由源部署的 `AEGIS_SECRET_KEY` 密封，导入后必须使用同一密钥；`repo_url`（v25）记录凭据保存时的项目仓库地址。v21–v25 新表都通过父项目/构建行归属租户（无独立 `tenant_id`），导出/导入按父行过滤，不会跨租户搬运。
- **版本要求**：导出/导入要求 schema >= 23（v21–v23 引入上述新表；当前发布 v26）。更旧的源库先由当前 server 启动完成迁移再导出；更旧的导出包（20 表清单）会被导入脚本拒绝，需重新导出；把 v24 及更早的导出包导入 v25+ 目标库时，导入脚本会像 v25 迁移一样用 `projects.repo_url` 回填凭据行的 `repo_url`。

1. **准备**：目标库必须已由同发布线 server 启动并迁移到 **>= 导出包 schemaVersion**（当前发布为 v26，导出/导入脚本要求源 schema >= 23）；记录源/目标 `max(version)` 与 `AEGIS_DEFAULT_TENANT_SLUG`，并确认 `AEGIS_SECRET_KEY` 与源部署一致（轮换期还需 `AEGIS_SECRET_KEY_PREVIOUS`）。
2. **停写窗口**：让该租户暂停触发构建/部署/审批/审查等写入（或整体摘流），避免导出快照之后仍有新写入未被迁移；导出本身是单快照一致的，但切换时应以停写窗口保证"导出后无新增"。
3. **导出**：

   ```powershell
   powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/export-tenant.ps1 `
     -TenantSlug acme -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup `
     -OutputDir D:\tenant-moves
   ```

   核对目录内 `manifest.json`：`schemaVersion`（当前 v26）、租户 id/slug、**26 张表**逐表行数/列顺序/SHA-256 与总行数；导出包 README 说明密钥绑定与产物/缓存文件边界，目录按机密数据管理（加密、访问控制、不入库）。
4. **导入**：

   ```powershell
   powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/import-tenant.ps1 `
     -TenantDir D:\tenant-moves\tenant-acme-20261128-231500 -Database aegisflow_new `
     -Host db-new.internal -Port 5432 -User aegis_backup
   ```

   导入前会校验 manifest、每个 CSV 的 SHA-256 与表头、目标 schema 版本；目标库已有同 slug/同 id 租户时默认拒绝，确认替换才用 `-Force`（同一事务内删除并重建该租户数据，失败整体回滚）。目标 schema 更高时需显式 `-AllowNewerSchema`，并先确认新增迁移是加法变更。**全新迁移库首次导入默认租户必须 `-Force`**：目标库由 server 迁移后已 seed 同 id/slug 的默认租户（同一 `tenant_default_0000000000000001`/`default`），默认租户导出包携带同一 id/slug，不带 `-Force` 会失败（`already contains tenant 'default' ... refusing to import without -Force`）；`-Force` 语义=只替换该租户（含目标库 seed 的 bootstrap 管理员），同一事务、失败回滚，其他租户不动。导入其他租户或目标库没有同 slug/同 id 冲突时不需要 `-Force`。示例见 [scripts/ops/README.md](../scripts/ops/README.md) 第 4 节。
5. **校验**：目标库 `verify-schema.ps1 -ExpectedVersion 26` 退出码 0（v26 共 112 项）；逐表行数/关键数据与源库比对，至少覆盖 v21–v26 新表——凭据密文字节与 `repo_url`、阶段配置/快照的 `position` 顺序与 `status`、产物行（`build_artifacts`）、构建缓存配置（`project_cache_paths` 的 `position` 顺序）、部署的产物快照（`deployments.artifact_*` 列与 `artifact_id` 外键）；确认**默认租户与其他租户的行数未被改动**（导出包不应包含它们）；用带 `tenantSlug` 的登录、项目/构建/部署/审查/审批列表与跨租户 404 做冒烟。**密钥要求**：目标部署必须配置与源部署相同的 `AEGIS_SECRET_KEY`（轮换期还需 `AEGIS_SECRET_KEY_PREVIOUS`），否则 `secrets`/`deployment_targets`/`project_repo_credentials` 密文不可解密，只能重新录入。**不要用单钥 `cmd/rekey` 验证**（它是轮换工具，要求 `AEGIS_SECRET_KEY_PREVIOUS` 且必须与当前钥不同）；按「备份与恢复」做轮换模拟 dry run（`failed=0`）或走登录/部署目标探测路径核对。**产物文件**：如需迁移构建产物下载，另行同步 `AEGIS_ARTIFACT_DIR` 下对应 `<buildId>/` 文件，否则导入后产物行存在但下载 404。
6. **切换与回退**：确认目标部署 `AEGIS_DEFAULT_TENANT_SLUG` 指向仍存在的租户后切流量；保留源库数据与导出包直到租户验收完成。若导入出错，事务已回滚，修复后重试；若目标租户已被部分使用，用 `-Force` 从同一导出包重建（先确认目标库数据可丢弃）。

### 密钥轮换注意

- 部署目标凭据（`deployment_targets.secret_cipher`）轮换分两步：先设 `AEGIS_SECRET_KEY`=新钥、`AEGIS_SECRET_KEY_PREVIOUS`=旧钥并滚动重启（读先新后旧、写入只用新钥），再 `cmd/rekey` dry run 确认后 `-apply` 重加密，最后确认 `reencrypted=0` 再移除旧钥。详见「部署凭据密钥轮换」。
- 独立密钥库（`secrets` 表，P5 批次 B）**没有多钥迁移**：轮换 `AEGIS_SECRET_KEY` 后旧密文不可读，且读取路径不存在，只能按运维流程重建。备份/恢复与租户迁移时，`secrets` 密文与**备份时点的当前密钥**绑定：恢复演练必须使用该时点的 `AEGIS_SECRET_KEY`，否则整库恢复后这些密文无法解密。
- 项目私有仓库凭据（`project_repo_credentials`，批次 H1）**同样没有多钥迁移**：轮换 `AEGIS_SECRET_KEY` 后旧凭据不可解密，该项目的私有仓库构建会以通用错误失败。轮换前逐项目在编辑页重新保存凭据（一次性成本），或先接受轮换后按需重新保存；`cmd/rekey` 只重加密 `deployment_targets`，不处理仓库凭据，因此**不能**移除旧钥来“等 rekey 覆盖”。备份/恢复与租户迁移时，这些密文与备份时点的 `AEGIS_SECRET_KEY` 绑定，恢复演练必须使用该时点密钥，否则需重新保存凭据。另外，**修改项目仓库地址会自动清除该项目的凭据**（安全修复 F1：凭据绑定保存时的 URL），只有重新保存才恢复私有仓库构建；轮换密钥与调整仓库地址可以合并为同一次重新保存。
- 轮换窗口内不要删除 `AEGIS_SECRET_KEY_PREVIOUS`；备份与导出包应按"需要哪把钥"记录密钥标识（不要记录密钥明文）。密钥与数据库备份必须分开保存。

### 演练记录模板

| 字段 | 内容 |
| --- | --- |
| 演练时间 | YYYY-MM-DD HH:MM–HH:MM（时区） |
| 版本 | 后端/前端发布版本、期望 schema 版本、实际 `schema_migrations` 最大版本 |
| 备份 | dump 文件名、大小、SHA-256、存储位置（加密/异地） |
| 恢复 | 目标库、`restore-postgres.ps1` 结果、恢复后行数摘要、`verify-schema` 结果 |
| 租户迁移 | 租户 slug/id、导出目录、manifest 总行数、导入目标库、导入后总行数、逐表比对结果 |
| 密钥校验 | 备份时点 `AEGIS_SECRET_KEY`（及轮换期旧钥）的可解性验证方式与结果：轮换模拟 `cmd/rekey` dry run（scanned/already_current/reencrypted/failed）或临时实例登录/部署目标探测路径；注意 rekey 需要两把不同的钥，不要记录“单钥 rekey”结果 |
| 冒烟 | `/readyz`、管理员登录、项目/构建/部署/审查列表、跨租户 404 |
| 实测 RTO/RPO | 从开始恢复到可登录的耗时、最近可恢复数据时间点 |
| 负责人/结论 | 执行人、复核人、是否通过、遗留问题与后续动作 |

演练至少每季度一次，在隔离环境进行，不接触生产凭据；演练记录按内部合规要求留存，不写入仓库。

#### 真实演练结论（2026-11-28，批次 O2）

- **范围**：v18（commit `9c0bb46`，schema 18）→ v19（commit `ca45eed`，schema 19）全量真实演练（真实 PostgreSQL 17.6 / Redis / 编译二进制），覆盖升级、升级前后数据一致性、租户隔离、整库备份/恢复、v18 回滚路径、租户导出/导入，**全部通过**。完整时间线、命令与证据路径见内部报告 `reports/ops-rehearsal-2026-11-28.md`（`reports/` 被 `.gitignore` 忽略，仅本地/内部留存）。
- **v18→v19 关键结论**：迁移只加列/回填/索引，升级前后 23 张表行数与 20 个数据摘要完全一致（仅 `schema_migrations` 版本 18→19 不同）；14 张业务表 `tenant_id` 回填后每表 `NOT NULL` 行数=总行数、`DISTINCT tenant_id`=1（默认租户）；`verify-schema.ps1 -ExpectedVersion 19` **48/48 PASS**；A/B 双向跨租户访问均 404；备份 SHA-256 与 `.sha256` sidecar 一致。v18 二进制指向 schema-19 库实测 **exit 1**（`unsupported schema migration version 19`），是“全停窗口 + 恢复备份回滚”结论的直接证据；升级前 v18 access token 在 v19 上仍有效（v18 已带 `tid`，见「升级后的会话与 token」）。
- **耗时（小数据量，dump 61.9 KiB）**：迁移随启动完成 0.44s、备份 0.1s、恢复 0.81s、租户导入 0.92s（导出 0.63s）。**这些数字只验证流程，不代表生产 RTO**：v19 的全表 `UPDATE` 回填 + `SET NOT NULL` 会随数据量放大，GB 级/大表必须用接近生产规模的数据重新演练，并测量维护窗口、锁等待、WAL 与磁盘余量。
- **本次未覆盖（生产前待验证）**：大库 RTO、`/metrics` 监控与告警、备份调度/保留/校验自动化、多副本摘流顺序、含排队或运行中构建/部署的完整升级窗口。详见报告 §7。

## 容量与性能基线（2026-11-29 实测）

批次 G4 用一次性负载库在真实 PostgreSQL 17.6 上实测了 GB 级容量、备份/恢复/导出耗时、代表性查询计划与可选 API 延迟，脚本为 [scripts/ops/generate-load.ps1](../scripts/ops/generate-load.ps1) 与 [scripts/ops/benchmark.ps1](../scripts/ops/benchmark.ps1)（参数、用法与演练顺序见 [scripts/ops/README.md](../scripts/ops/README.md)）。数据是**合成数据**，只用于容量规划、RTO 估算与后续回归对比，不代表生产的真实写入/查询分布。

> 本节数字在 main `507f07d`（schema v20）时测得，作为容量基线保留；当前发布 schema 为 **v26**，`verify-schema.ps1` 在 v26 库上使用 `-ExpectedVersion 26`（112 项，覆盖 v19 基线 + v21–v26，见 [scripts/ops/README.md](../scripts/ops/README.md) 第 5 节）。当时的 48/48 PASS 是 v19–v20 结构的历史记录。

### 实测环境

| 项 | 值 |
| --- | --- |
| 主机 | Windows 11（NT 10.0.28000），Intel Core Ultra 5 250K Plus，18 逻辑处理器，15.4 GiB 内存 |
| 磁盘 | D: 盘（PostgreSQL 数据目录 `D:/AegisFlow-tools/pgdata`），测量时剩余约 139 GiB |
| PostgreSQL | 17.6（x86_64-windows），`shared_buffers=128MB`、`work_mem=4MB`、`maintenance_work_mem=64MB`、`effective_cache_size=4GB`、`max_wal_size=1GB`、`wal_level=replica`、autovacuum 开启 |
| 客户端工具 | psql / pg_dump / pg_restore 17.6；Redis 8.10.3（API 调用栈的 DB 9） |
| 服务端 | 由 main `507f07d` 编译的 `backend/cmd/server`（schema v20），仅用于可选 API 延迟测量 |
| 测量时间 | 2026-11-29 11:16–11:18（Asia/Shanghai），生成 11:15–11:16 |

### 数据规模（1.52 GB）

生成参数：`-Projects 20 -BuildsPerProject 500 -LogEventsPerBuild 200 -AuditEvents 200000 -ReviewsPerProject 20 -ScansPerProject 20 -MessageBytes 560`。日志消息为定长 560 B 的 md5 伪随机文本（以 `load-<n>` 开头），刻意保持高熵，避免重复文本让 dump 压缩率虚高。

| 表 | 行数 | 合计 | heap | indexes |
| --- | --- | --- | --- | --- |
| build_log_events | 2,000,000 | 1.41 GiB | 1.27 GiB | 137.34 MiB |
| auth_audit | 200,000 | 102.36 MiB | 45.43 MiB | 56.89 MiB |
| builds | 10,000 | 5.63 MiB | 2.24 MiB | 3.34 MiB |
| reviews / scans | 400 / 400 | 各 344 KiB | 约 100 KiB | 约 210 KiB |
| projects / tenants / auth_users | 20 / 1 / 1 | 合计 < 200 KiB | - | - |
| **pg_database_size** | 2,210,820 业务行 | **1558 MB（1,633,242,259 bytes）** | - | - |

- 生成总耗时 **77.2 s**：项目 0.08 s、构建 10,000 行 0.27 s、日志 2,000,000 行 **69.5 s（28,777 行/s）**、审计 200,000 行 3.52 s、审查/扫描 0.2 s/0.07 s、`ANALYZE` 3.5 s。
- 校准参照：200 MB 级试跑（4 项目 × 500 构建 × 100 事件 + 2 万审计 = 265 MB）生成 9.3 s、基准 29.4 s。脚本默认 `-MessageBytes 1024` 的同一形状按单行开销外推约 2.4–2.6 GB（未全量实测）；为落在 1.5–2 GB 目标本次使用 560 B。
- 日志表占库体积的 **93%**（1.41 GiB / 1.52 GiB）；构建/审计/项目数据相对很小。每条日志事件约 0.7 KiB（560 B payload + 行与索引开销），即每 100 万条日志约 0.7 GB。

### 备份 / 恢复 / 导出 / ANALYZE 实测

| 阶段 | 实测耗时 | 实测结果 |
| --- | --- | --- |
| 全库备份（`pg_dump -Fc --compress=9` + SHA-256 + `pg_restore --list` 校验） | **40.40 s**（其中 pg_dump 38.2 s，其余为哈希与归档校验） | dump **623.63 MiB**、24 表定义/24 表数据/165 TOC、sha256 `978ab529…c2bde`；压缩比约 2.5:1（合成高熵文本偏难压缩，真实日志通常更高，故 dump 体积估计偏保守） |
| 恢复到新库（`restore-postgres.ps1` → `aegis_bench_restore`，`pg_restore --single-transaction`） | **23.24 s** | 恢复后 schema v20、24/24 表齐全、行摘要与源库一致（tenants=1 auth_users=1 projects=20 builds=10000 build_log_events=2000000） |
| 恢复后结构校验（`verify-schema.ps1 -ExpectedVersion 20`） | **2.03 s** | **48/48 PASS**；验证后 DROP 恢复库 0.35 s |
| 全库 `ANALYZE` | **2.90 s** | - |
| 租户导出（`export-tenant.ps1`，默认租户 CSV+manifest+SHA-256） | **9.10 s** | 目录 **1.17 GiB**、22 个文件、manifest 2,210,822 行；其中 `build_log_events.csv` 1.13 GiB |
| API 延迟（可选，server 监听 18090，单客户端顺序） | 启动到 `/readyz` 200 **319.7 ms**；管理员登录 **77 ms**；每端点 20 次 | `GET /api/v1/projects` p50 **1.53 ms** / p95 2.92 ms；`GET /api/v1/builds` p50 **3.52 ms** / p95 4.05 ms；`GET /api/v1/audit`（无筛选）p50 **39.78 ms** / p95 **146.31 ms** |

`benchmark.ps1` 全流程（a–g）总耗时 **85.4 s**。加上生成 77.2 s，本机完成一次 1.5 GB 级完整演练约 **3 分钟**（不含建库/迁移）。

### 查询基线（EXPLAIN ANALYZE，每项 5 次）

| 查询（与后端 SQL 语义一致） | 最小 / 中位 / 最大 | 关键计划观察 |
| --- | --- | --- |
| `projects.list.count`（状态空） | 0.009 / 0.016 / 0.197 ms | 20 个项目，Seq Scan + 过滤，无压力 |
| `projects.list.page`（ORDER BY lower(name),id，LIMIT 20） | 0.022 / 0.025 / 0.127 ms | Seq Scan + Sort（小表比走索引便宜） |
| `builds.list.count`（全量可见） | 1.748 / 1.966 / 2.609 ms | `builds` 10k 行 **Seq Scan + Hash Join**；精确计数与构建总量线性（估算 100 万行 ≈ 200 ms） |
| `builds.list.page`（全量，LIMIT 20） | 0.054 / 0.081 / 0.421 ms | `builds_created_idx` 索引扫描 + Memoize 项目探测 |
| `builds.list.project.page`（按项目） | 0.036 / 0.037 / 0.251 ms | 项目过滤后 `builds_created_idx`/唯一索引路径，亚毫秒 |
| `builds.get`（单构建 join 项目可见性） | 0.021 / 0.026 / 0.103 ms | 主键索引 + 项目 PK 索引 |
| `builds.status.page`（status='failed' 按时间倒序，LIMIT 20） | 0.021 / 0.029 / 0.807 ms | **v9 的 `builds_status_created_idx` 生效**（Index Scan Backward + Memoize） |
| `builds.status.counts`（`GROUP BY status`，metrics 源） | 1.087 / 1.683 / 2.916 ms | 10k 行 Seq Scan + HashAggregate；随构建总量线性 |
| `builds.logs.page`（游标页，ORDER BY id LIMIT 200） | 0.103 / 0.126 / 0.541 ms | `build_log_events_build_idx` 索引扫描 + 项目可见性 join |
| `builds.logs.tail`（尾页，ORDER BY id DESC LIMIT 200） | 0.095 / 0.099 / 0.238 ms | 同一索引反向扫描，无额外排序 |
| `builds.logs.count`（单构建日志计数） | 0.032 / 0.037 / 0.201 ms | `build_log_events_build_idx` **Index Only Scan**（Heap Fetches 0） |
| `audit.list.count`（action+actor+from 筛选） | 4.772 / 5.285 / 25.034 ms | `auth_audit_action_idx` Bitmap Index Scan（17,279 索引行/1,240 heap blocks，4,319 行命中，首次冷缓存 25 ms） |
| `audit.list.page`（同样筛选，ORDER BY created_at DESC LIMIT 20） | 0.037 / 0.044 / 0.650 ms | `auth_audit_time_idx` 反向扫描，扫约 200 行后即取满 20 行 |
| `reviews.list.count` / `reviews.list.page`（全局可见） | 0.078/0.079/0.185 ms；0.333/0.358/0.575 ms | 400 行 Seq Scan/Hash Join + top-N heapsort，随审查量线性 |
| `scans.list.count` / `scans.list.page`（全局可见） | 0.077/0.080/0.183 ms；0.150/0.229/0.297 ms | 400 行，同上 |

### 实测发现的问题（需转为后续工作项）

1. **审计列表默认无筛选的精确 `COUNT(*)` 是审计页延迟主因。** `GET /api/v1/audit` 无筛选时后端先对租户**全量**审计行精确计数：20 万行实测 26.5 ms（2 worker 并行 Seq Scan），因此 API p50 39.78 ms、p95 146.31 ms（p95 抖动来自并行扫描的冷块 I/O）。该计数随历史线性增长，估算 100 万行约 130 ms、1000 万行约 1.3 s。**AEGIS_AUDIT_RETENTION 默认 0（永久保留）**，GB 级生产必须显式设置保留窗口（24h–8760h），否则审计页会逐年变慢。
2. **构建列表/状态计数的精确 `COUNT(*)` 同样全表扫描**（10k 行 1.97 ms/1.68 ms），与构建总量线性（100 万行约 200 ms）。前端分页需要 total，但生产建议改为 keyset 分页 + “是否有下一页”，或缓存/近似计数，避免每页全表计数。
3. **构建日志没有保留/清理策略**：代码只有审计保留（`AEGIS_AUDIT_RETENTION`），`build_log_events` 既无 TTL 也不随构建删除（构建不删除），日志表已占库 93%。GB 级生产需要按月分区、归档到对象存储或新增保留任务（本批只做压测，不改业务代码）。
4. **运维产物与库同量级**：1.52 GB 库导出 dump 623.63 MiB、租户 CSV 1.17 GiB；恢复还需要一份全库空间。GB 级库的备份/恢复/导出必须按“库体积 + dump + 恢复副本 + 导出包”规划磁盘（实测本机 D: 余量 139 GiB 可支撑单轮演练）。
5. **未发现缺失索引导致的顺序扫描**：项目/构建/日志/审计的列表、尾页、按状态筛选都命中了 v9 已建的索引；唯一“扫全表”的查询就是上述全量精确计数本身，属于查询设计而不是索引缺失。低基数的 `builds.status.counts` 与审计全量计数可考虑物化/近似方案。
6. **本机 shared_buffers 128 MB 相对 1.5 GB 库偏小**，审计计数的并行扫表在冷块上出现 25→5 ms 的波动；更大库/更高并发需按内存调参并观察 `pg_stat_statements` 与慢查询日志。

### 生产容量与保留建议

- **存储估算**：按“每条日志事件 0.7 KiB（560 B payload；1 KB payload 时约 1.2 KiB）+ 少量构建/审计/审查数据”估算，每 100 万条日志约 0.7–1.2 GB；再加 WAL、临时文件、恢复副本与备份，主机至少预留 3–4 倍数据库体积的可用空间。
- **RTO/RPO**：1.5 GB 库单机同盘实测备份 40 s、恢复 23 s、结构校验 2 s，加上停写、dump 跨机传输、密钥可解性冒烟、实例启动与冒烟后，建议 GB 级维护窗口按 **30–60 分钟**规划（而不是 O2 小数据量演练的秒级数字）；RPO 由备份频率决定，逻辑备份建议至少每日全备并异地加密保存，重要变更前额外备份。
- **备份存储/保留**：dump 约为库体积的 0.4–0.6 倍（`--compress=9`，本次 2.5:1 偏保守）；按“保留 N 天 × 每日备份 + 恢复副本”估算异地容量，并定期做恢复演练（`restore-postgres.ps1` + `verify-schema.ps1` 已可脚本化）。备份与租户导出包含密码哈希、审计与 `AEGIS_SECRET_KEY` 密封的密文，必须加密、限制访问、与密钥分开存放。
- **保留策略**：审计建议 `AEGIS_AUDIT_RETENTION` 90–365 天（GB 级生产不要永久保留）；构建日志需要新增按构建/按月归档与清理任务（本批未实现，属后续功能）；知识库/审查/扫描按业务策略留档。
- **分区/归档**：`build_log_events` 建议按月分区或把历史构建日志导出到对象存储后删除；至少避免单表无界增长，并让 autovacuum 只处理热分区。
- **参数/维护**：生产按内存配置 `shared_buffers`（约 25%）、`effective_cache_size`；对超大日志表调高 autovacuum 阈值或按分区；启用 `log_min_duration_statement` 与 `pg_stat_statements` 做慢查询回归，并监控表/索引大小、死元组与 autovacuum 延迟。
- **租户级导出限制**：默认租户 1.5 GB 数据导出 9.1 s/1.17 GiB（单机），导出会占满磁盘与 I/O 且 CSV 无分片/续传；GB 级租户迁移应安排停写窗口、限速并预留导出目录空间。
- **监控指标**：`/readyz`、`pg_database_size` 与增长速率、Top 表/索引大小、autovacuum 延迟与死元组、慢查询（审计页计数、构建/日志全量计数）、备份成功率/耗时/大小/SHA-256、恢复演练 RTO、审计与日志表行数增长、磁盘余量。

### 未覆盖与局限

- 单机 Windows、单 PostgreSQL 实例、本地磁盘（未测 IOPS/RAID/云盘），未覆盖并发连接池压力、WAL 高写入、流复制/HA 切换、跨网络 dump 传输、容器/多副本环境。
- 合成数据：日志为高熵伪随机文本而非真实构建输出；查询以单租户、全局 admin 视图为主；未生成 deployments/approvals/deployment_events 数据（相关列表未基准）、未覆盖 SSE 长连接与日志大响应压力。
- API 基准为单客户端顺序请求，不是并发压测；`benchmark.ps1` 的 API 阶段在完整流程末端运行（紧跟 1.5 GB 恢复与导出），p95 受本机 I/O 回写影响，静置后复测 audit p50 25 ms/p95 132 ms 仍是同一数量级，结论不变。
- 完整逐项数字、EXPLAIN 全文与运行目录见本机报告 `reports/gb-load-test-2026-11-29.md` 与 `D:\AegisFlow-tools\logs\g4-aegis_load-<时间戳>\`（`reports/` 不入库）。

## 高可用拓扑（HA）

> **文档边界：本节是 HA 设计目标与演练清单，本机未执行真实 HA 故障演练。** 本地只有单机
> 双副本 compose 样例与单进程集成测试，没有 PostgreSQL 主备、Redis 集群、多主机 NFS 或真实
> 负载均衡环境；下表每项都必须在预发/演练环境按清单执行并记录实测 RTO/RPO，不能把本文当作
> “已验证高可用”。

### 拓扑

```text
                ┌──────────────────────────────┐
  浏览器/客户端 →│ 同源 HTTPS 入口（LB / Nginx）  │
                └──────────────┬───────────────┘
                               │ /healthz（liveness）、/readyz（readiness）
          ┌────────────────────┼────────────────────┐
          ▼                    ▼                    ▼
   ┌─────────────┐     ┌─────────────┐     ┌─────────────┐
   │ API 副本 1   │     │ API 副本 2   │ ... │ API 副本 N   │   无本地会话状态
   │ (无状态)     │     │ (无状态)     │     │ (无状态)     │
   └──┬───┬───┬──┘     └──┬───┬───┬──┘     └──┬───┬───┬──┘
      │   │   │            │   │   │            │   │   │
      │   │   └────────────┼───┼───┘            │   │   └── 构建/部署 worker 租约
      │   │                │   │                │   │      （PostgreSQL 会话锁，仅一个副本执行）
      │   │                ▼   ▼                │   │
      │   │      ┌──────────────────┐           │   │
      │   └─────→│ PostgreSQL 主备/  │←──────────┘   │
      │          │ 托管（权威数据）   │               │
      │          └──────────────────┘               │
      │          ┌──────────────────┐               │
      └─────────→│ Redis 主备/托管   │←──────────────┘
                 │（共享登录限流）   │
                 └──────────────────┘
      所有副本挂载同一共享文件系统（NFS/共享卷）：构建产物 + 构建缓存
```

- **API 副本无本地状态**：用户、会话、刷新令牌、审计、项目/构建/部署/审批/审查/扫描/知识库/
  密钥等全部在 PostgreSQL；Redis 只承担共享登录限流（无进程内 fallback）。任何副本都能处理
  登录后的请求，不需要 sticky session；入口只需按健康检查摘流/恢复。
- **PostgreSQL 是单点依赖的权威源**：生产使用主备/流复制或托管实例（需要自动 failover）。
  所有副本连同一连接串（或指向主库的稳定 DNS/LB）；`AEGIS_DB_MAX_OPEN` 是**每副本**上限，
  连接总预算 = 副本数 × `AEGIS_DB_MAX_OPEN` + 迁移/备份/监控/人工余量（PostgreSQL
  `max_connections` 保留 20–30% 冗余）。数据库故障时 `/readyz` 503，写请求返回 5xx；
  failover 完成后副本自动重连（连接池按需重拨），无需重启进程。
- **Redis 同为主备/托管**：故障时新登录返回 503（fail-closed，不回退本地计数）、`/readyz`
  503，但已签发的 Bearer 会话仍由 PostgreSQL 校验、可继续服务；恢复后登录自动恢复。Redis
  数据可丢弃（限流计数）不需要与数据库同等级备份。
- **共享产物/缓存存储**：构建 worker 只在持租约副本上收集产物/保存缓存，但**产物下载可由任意
  副本提供**、缓存可由任意副本恢复，因此跨主机部署必须让所有副本挂载同一可写共享文件系统
  （NFS 或等价共享卷），并保证 `AEGIS_ARTIFACT_DIR`/`AEGIS_BUILD_CACHE_DIR` 在各副本上路径
  一致、权限可写。本版本原生只支持目录后端（`AEGIS_ARTIFACT_DIR`）；对象存储后端不在当前版本
  范围内，若用 NFS 需评估 rename/权限/latency 语义并做一次真实构建+下载验证。单机多副本（示例
  compose）挂同一个 named volume 即可。
- **负载均衡与健康检查**：`/healthz` 是进程存活（不查依赖），用于 liveness/快速判断进程；
  `/readyz` 检查 PostgreSQL 与 Redis（2s 超时、结果缓存 1s），依赖不可用返回 503，是入口
  **摘流/恢复**的唯一依据。建议 liveness 与 readiness 使用不同阈值（例如 readiness
  interval 5s、failureThreshold 3），并让入口先把副本摘流再重启。**鉴权写请求不要自动重试到
  另一个副本**（样例 `proxy_next_upstream off`）：refresh/logout 重放会触发会话撤销；SSE
  （`/api/v1/builds/{id}/events`）需要关闭代理缓冲并设置长读超时（样例 11m）。
- **构建 worker 租约语义**：构建 worker 用 PostgreSQL **会话级 advisory lock**（键含
  database/schema）保证部署级**只有一个副本执行/恢复构建**；其余副本每 5s 重试租约作为待命。
  持锁副本断开或退出后锁随连接释放，待命副本接管并把遗留的 `running` 构建恢复为
  `interrupted`（阶段 running→cancelled、queued→skipped），不会重复执行。`AEGIS_BUILD_WORKERS`
  （1–16）只增加**持锁副本内部**的并行执行数，不是多副本并行方案。部署 worker 使用**另一个
  独立租约键**（可与构建租约分布在不同副本）：**审批过期扫描只由部署租约持有者执行**（进入
  租约持有者循环时一次、之后每 30s 一次，租约释放即停止，避免多副本重复扫描）；**通知 outbox
  由所有副本以 claim/SKIP LOCKED 方式并发消费**，不依赖单一副本。
- **迁移窗口（关键）**：每个副本启动时在 advisory 事务锁下执行迁移，`dbmigrate.Apply`
  **在同一个事务内**应用全部待执行版本并持锁到提交（`deployments` ACCESS EXCLUSIVE、
  `projects`/`builds` SHARE ROW EXCLUSIVE 等，见「滚动升级」→「迁移锁窗口」）。滚动升级只做
  “新替换旧”：先让一个旧副本下线、起新副本完成迁移并等 `/readyz` 200；**迁移期间与迁移完成后
  运行中的旧副本不得重启**（旧二进制看到更高账本会 exit 1）。带 NOT NULL 回填的迁移
  （如 v18→v19）必须全停窗口；当前 v19–v26 链为纯加法，可滚动替换但仍受同一事务锁窗口约束，
  大表安排低峰。回滚没有“只回退代码”：要么未应用迁移时换回旧二进制，要么恢复升级前备份 +
  旧二进制。
- **RPO/RTO 建议**：以业务目标定，而不是以本机秒级数字定。
  - RPO：PostgreSQL 异步流复制通常秒级~分钟级；同步复制或托管 PITR 可把 RPO 压到秒级；
    仅靠每日逻辑备份则 RPO ≤24h（正式建议至少每日全备 + 重要变更前额外备份 + 连续 WAL/PITR）。
    Redis 数据可丢弃；构建缓存可丢弃；构建产物文件需与数据库备份同一时点（快照/对象存储同步），
    否则恢复后下载 404。
  - RTO：托管实例自动 failover 通常分钟级；手动切主/恢复按「容量与性能基线」实测（1.5 GB 库
    备份 40s、恢复 23s）加停写、传输、冒烟，建议按 **30–60 分钟**规划 GB 级维护窗口并演练。
  - 建议把目标写成「PG failover RTO ≤ 5 分钟（托管）/ 手工恢复 ≤ 60 分钟；RPO ≤ 5 分钟
    （PITR）/ 24 小时（仅逻辑备份）」并按演练结果修正，而不是承诺未验证的数字。
- **会话与限流**：会话/刷新不依赖 Redis（PostgreSQL 权威），Redis 故障不会让在线会话失效；
  但**所有副本必须使用同一 `AEGIS_JWT_SECRET`、来源白名单、Cookie/TTL 配置与
  `AEGIS_REDIS_NAMESPACE`**，否则会出现“某些副本登录/刷新失败”的隐性分区。

### 故障演练清单

每项在预发执行，记录开始/恢复时间、入口错误率、`/readyz` 状态、worker 日志与最终 RTO；失败项
必须有回滚/修复动作。**本机未执行真实 HA 故障演练**（见本节开头的文档边界）。

| 演练项 | 操作 | 预期行为 | 验证命令/观察 |
| --- | --- | --- | --- |
| 正常停止一个 API 副本 | `docker stop api1`（SIGTERM，或编排系统缩容） | 连接停止接收新请求；进行中的请求完成或客户端收到可重试错误；若该副本持构建租约，运行中构建被恢复为 `interrupted`（可重试） | 入口 `/readyz` 仍 200；`curl -fsS <入口>/readyz`；构建详情状态 `interrupted`；日志 `build worker lease acquired` 出现在另一副本 |
| 强杀 API 副本 | `docker kill api1`（SIGKILL / 节点掉电） | 同上，但无优雅收尾：未完成请求失败；运行中构建 `interrupted`，阶段 running→cancelled、queued→skipped；租约随连接释放，待命副本 5s 内接管 | 入口错误率短时上升后恢复；`docker compose ps`；新副本日志接管记录；构建/阶段状态 |
| PostgreSQL 主备切换 | 托管控制台 failover，或用 pg_ctl/promote 演练主备 | 切换窗口内 `/readyz` 503、写请求 5xx、worker 暂停领取；切换完成后副本自动重连、`/readyz` 200、构建/部署 worker 重新获取租约并恢复 interrupted 行；不要有重复执行/半提交 | 应用日志连接错误与恢复；`SELECT max(version) FROM schema_migrations` 不变；`/readyz` 200；队列恢复消费；错误率回到基线 |
| Redis 故障 | 停止 Redis 或断网 | 登录/刷新类请求返回 503 `dependencies_unavailable`（fail-closed，不本地限流兜底）；`/readyz` 503、入口摘流；**已签发 Bearer 会话仍可用**（PostgreSQL 校验）；恢复后登录自动恢复 | `curl -X POST <入口>/api/v1/auth/login ...` 期望 503；`/api/v1/auth/me` 带旧 token 期望 200；`/readyz` 503→200；无“每副本各自限流”的绕过 |
| 构建 worker 副本失联 | 在有运行中构建时 kill 持租约副本 | 运行中构建 `interrupted`、阶段状态正确、未产生可下载的半成品产物（终态原子性）；新租约持有者恢复并继续消费队列；重试构建成功 | 构建详情/阶段状态；`GET /api/v1/builds/{id}/artifacts` 无半成品；重试后 `succeeded`；`aegisflow_builds{status}` 指标回到预期 |
| 产物/缓存卷不可用 | 在副本上卸载或只读挂载 `AEGIS_ARTIFACT_DIR` | 启动时探测失败拒绝启动（fail-closed）；运行中写产物失败 → 构建 failed 且无残留行/文件；下载该副本返回 404/5xx，其余副本仍可下载（共享卷一致时） | 服务启动日志/退出码；构建详情失败原因；`curl` 下载路径对比不同副本；恢复挂载后重试成功 |
| 入口/网络分区 | 断开一个副本网络或改坏 `AEGIS_TRUSTED_PROXIES`/证书 | 入口摘除该副本；副本恢复后 `/readyz` 200 才重新接收流量；证书/来源配置错误应快速失败而不是静默降级 | 入口健康检查状态；`/readyz`；登录 Origin/Cookie 行为；审计与日志无泄漏 |
| 迁移窗口演练（隔离库） | 对预发库执行一次滚动升级 + 回滚 | 迁移单事务完成、旧副本在窗口内不重启；新副本 `/readyz` 200 后接流；已应用迁移后“只回退代码”必须失败（旧二进制 exit 1），回滚走备份恢复 | `schema_migrations` 版本；旧二进制启动退出码；`verify-schema.ps1 -ExpectedVersion 26`（112 项）或当前版本；RTO 计时 |

演练收尾：恢复被停服务与流量、删除临时库/备份、核对没有残留进程占用端口，并把结论写入内部
演练报告（`reports/` 不入库）。

## 监控与健康检查

- **完整监控资产与告警说明见 [deploy/monitoring/README.md](monitoring/README.md)**：Prometheus
  抓取配置、基于真实指标的告警规则（`up`、5xx 比例、p95 延迟、构建队列停滞、构建状态 gauge
  缺失）、可导入的 Grafana dashboard，以及可选 exporter（PostgreSQL 连接/Redis/磁盘）占位。
  `compose.yaml` 提供默认不启动的 `monitoring` profile。
- `/healthz` 是进程存活（不查依赖），供编排系统做 liveness；`/readyz` 检查 PostgreSQL 与 Redis
  （2s 超时），依赖不可用时返回 503，供 readiness 与入口摘流。
- 官方镜像内置 Docker `HEALTHCHECK`：每 30s 用 wget 请求 `/healthz`，3s 超时，启动宽限 10s；
  compose 样例给两个 api 副本配置了 10s 间隔的 healthcheck，并让 gateway 等 `service_healthy`
  后才启动。容器 healthy 不代表依赖可用，按依赖摘流仍应使用 `/readyz`。
- `AEGIS_METRICS_ADDR` 在 compose 中已透传，默认空表示关闭；启用后监听在独立地址，提供无鉴权的
  Prometheus 文本端点，因此只能绑定回环，或仅经内网/受保护代理抓取，不要与 API 端口共用。在
  容器内抓取需要显式监听 `0.0.0.0:<port>`；`monitoring` profile 会通过 compose 网络抓取，不需要
  发布该端口。指标清单见 [deploy/monitoring/README.md](monitoring/README.md)。
- 日志为结构化 JSON，带 `requestId`、method、path、status、duration；排查时用 `X-Request-ID`
  贯穿代理与应用日志。日志与审计都不含密码、令牌或 Cookie 明文。
- 告警至少覆盖：`up==0`（服务不可用）、`/readyz` 连续 5xx、`/api/v1` 5xx 比例与 p95 延迟、
  构建队列持续堆积/停滞、构建状态 gauge 缺失；PostgreSQL 连接数接近上限、Redis 不可用与
  磁盘/产物目录容量需要可选 exporter（规则以注释形式提供，见 monitoring README）。
- 发布后核对版本：`GET /version`（公开、只返回 `version`/`commit`/`date`）与
  `aegisflow-server -version` 应一致，便于确认线上确实跑的是目标发布版本。

## 测试

后端真实集成：在 `backend` 目录设置 AEGIS_TEST_DATABASE_URL 与 AEGIS_TEST_REDIS_URL 后运行 `go test ./...`（仓库根目录没有 `go.mod`），测试使用随机隔离 schema 和 Redis namespace。测试数据库角色需要 CREATE SCHEMA 与 DROP SCHEMA 权限，不使用生产数据库。

浏览器 E2E：设置 AEGIS_E2E_DATABASE_URL 指向专用可丢弃数据库、AEGIS_E2E_REDIS_URL 指向测试 Redis，再 npm run test:e2e。E2E 会初始化管理员和创建用户，不要指向生产；8080/5173 须空闲。本地重复运行需要空库时，先执行 `pwsh scripts/reset-e2e-db.ps1`（默认读取 `AEGIS_E2E_DATABASE_URL`，删除并重建该一次性库；`-WhatIf` 只打印将执行的 SQL）；CI 的 e2e 任务每次使用全新的 PostgreSQL 服务容器，无需重置。**批次 C 起默认套件不依赖重置**：项目/用户/部署目标等分页列表用唯一名称/ID 定位（`tests/e2e/projectHelpers.ts`），用户名与项目名带 `Date.now()` 后缀；不重置数据库连续运行两遍（第二遍数据累积）默认套件仍应全绿，这是本地复跑的推荐验收方式（`zz-` 文件名不再表示执行顺序依赖）。多实例集成测试额外启动两个真实 httptest HTTP server、独立数据库池及 Redis clients，验证会话互通、刷新/退出撤销及共享限额。

部署配置的 CI 检查：`infra` 任务执行 `docker build -t aegisflow-api:ci ./backend`，在占位 `AEGIS_POSTGRES_PASSWORD`/`AEGIS_JWT_SECRET`（只用于 compose 插值，不会启动服务）下运行 `docker compose config -q`，并用本样例同款 `nginx:1.28-alpine` 镜像对网关配置运行 `nginx -t`。同一任务还运行 `docker compose --profile monitoring config -q`、监控资产结构与 runbook 锚点校验，以及 `bash -n scripts/release/notes.sh` 与 `bash scripts/release/notes.sh "v$(cat VERSION)"`（发布说明提取与 VERSION/CHANGELOG 一致）。nginx 在加载配置时解析 upstream 主机名，因此该检查用 `--add-host api1:127.0.0.1 --add-host api2:127.0.0.1` 满足解析、只校验语法与指令，不启动整套双副本样例；本机没有 Docker 守护进程时以 CI 结果为准。

SQLite 开发库不自动迁移。若有重要数据先备份，另行执行经审核的离线导入；上线不依赖保留开发会话。
