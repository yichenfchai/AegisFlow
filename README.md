# AegisFlow

自托管交付治理平台：把「项目 → 构建 → 审查/扫描 → 部署 → 审计」收进一个可以自己托管的 Web 系统。
Go 后端（Gin + PostgreSQL + Redis）+ React/TypeScript 前端，支持多租户与多副本。

**适合**：希望数据与构建环境自控、需要租户隔离和操作审计的小团队。
**不适合**：不想维护 PostgreSQL/Redis；需要开箱即用的托管服务；把 `none` 构建沙箱当成生产隔离。

## 能力概览

| 模块 | 状态 | 边界 |
|---|---|---|
| 账号与会话 | 已实现 | JWT access + 轮换 refresh Cookie；密码 / OIDC / LDAP / SAML 登录 |
| 租户与权限 | 已实现 | 租户内 admin/member/viewer；平台管理员独立；跨租户 404 |
| 项目与构建 | 已实现 | 单/多阶段；三种沙箱（必须显式选择）；SSE 日志；产物、缓存、私有仓库凭据 |
| 审查中心 | 已实现 | 门禁式审查；可配置为部署前置条件 |
| 安全扫描 / 防御事件 | 已实现 | 只接收签名回写并展示，不自研扫描引擎 |
| 部署 | 已实现 | HTTP(S) 目标、审批、回滚、产物关联、签名分发 |
| 知识库 / 密钥 / 策略 | 已实现 | 密钥只写不读；项目策略门禁 |
| 审计 | 已实现 | 操作审计、CSV 导出、可配保留期 |
| 发布与监控 | 已实现 | 版本注入、发布流水线、Prometheus/Grafana 资产 |
| 未实现入口 | 占位 | 未接入的页面恒定显示未实现声明，不提供演示数据 |

接口契约以 [OpenAPI](backend/openapi.yaml) 为准，鉴权与会话规则见 [鉴权契约](docs/auth-contract.md)。

## 快速开始

依赖：Go 1.27、Node（版本见 `package.json`）、PostgreSQL 17、Redis 7。

```powershell
# 后端（完整环境变量见 backend/README.md）
cd backend
$env:AEGIS_DATABASE_URL='postgres://user:pass@127.0.0.1:5432/aegisflow?sslmode=disable'
$env:AEGIS_REDIS_URL='redis://127.0.0.1:6379/0'
$env:AEGIS_JWT_SECRET='<至少 32 字节的随机串>'
$env:AEGIS_BOOTSTRAP_USERNAME='admin'
$env:AEGIS_BOOTSTRAP_PASSWORD='<12-72 字节的强口令>'
$env:AEGIS_BUILD_SANDBOX='none'  # 必填；本地开发 none，生产 container
go run ./cmd/server

# 前端（项目根目录，另开终端）
npm install
npm run dev
```

打开 http://localhost:5173。Vite 将 `/api` 代理到 `127.0.0.1:8080`；修改域名或端口时同步 `AEGIS_ALLOWED_ORIGINS`。

本地双副本样栈（PostgreSQL + Redis + 2 个 API + Nginx）见 [compose.yaml](compose.yaml) 与 [部署说明](deploy/README.md)「本地双副本样例」。该样栈是联调环境，不是生产高可用模板。

## 部署形态

- **单机/小规模**：发布二进制 + Nginx TLS 入口，参考 [deploy/nginx-tls.example.conf](deploy/nginx-tls.example.conf)。
- **多副本**：无状态 API + 外部 PostgreSQL/Redis + 共享产物/缓存目录；HA 拓扑与故障清单见 [部署说明](deploy/README.md)「高可用拓扑」。
- **多租户 / SSO**：租户子域路由（可选）与 OIDC/LDAP/SAML（默认关闭），配置见 [backend/README.md](backend/README.md) 与 [部署说明](deploy/README.md)。

## 安全模型

- **会话**：短期 access token 只存页面内存，refresh 走 HttpOnly / SameSite=Strict Cookie，轮换且只存哈希；每个请求回库校验会话与权限。
- **跨站**：全局拒绝 `Sec-Fetch-Site: cross-site`，写请求校验 Origin 白名单；OIDC 回调与 SAML ACS 是有状态例外。
- **租户隔离**：业务查询按会话租户过滤，跨租户一律 404。
- **密钥**：部署目标凭据、密钥库、私有仓库凭据以 AES-256-GCM 加密，只写不读；没有默认密钥。
- **构建**：`none` 仅开发；`user`/`container` 提供不同强度的隔离；容器模式挂载 Docker socket 等同于宿主 root。
- **出站**：部署目标只封云元数据/链路本地地址，回环与内网段放行（自助部署所需，管理员可探测内网）。

完整边界与已知限制见 [安全模型](docs/security.md)。

## 状态与限制

1.0 表示**功能完整**，不等于生产加固完成：

- 未执行真实 HA 故障演练；HA 文档给出拓扑与清单，但结果未实测。
- 构建沙箱必须显式选择；`none` 以服务账号执行租户命令，只用于开发。
- 发布产物只提供 `SHA256SUMS`，没有签名、SBOM 或 provenance。
- 前端没有组件测试；渲染层由 Playwright E2E 覆盖。
- SSO 只支持单 IdP、SP 发起；SAML 未配置固定证书时每次启动生成新证书（仅适合单副本）。
- 部署目标是 HTTP(S) 回调式端点，没有 SSH/agent 执行器。
- 产物下载无 Range/断点续传；S3 后端单次 PUT，无 multipart。
- `/metrics` 无鉴权、默认关闭；开启后只能绑回环或放在受保护抓取路径后面。
- Compose 样例的 PostgreSQL `sslmode=disable`、Redis 无密码，仅限本地隔离网络。
- 登录族之外没有通用限流；管理员接口靠角色约束。

## 文档

| 文档 | 内容 |
|---|---|
| [docs/README.md](docs/README.md) | 文档索引 |
| [docs/security.md](docs/security.md) | 安全模型、信任边界、已知限制 |
| [docs/design/build-execution.md](docs/design/build-execution.md) | 构建沙箱的设计与威胁模型 |
| [docs/auth-contract.md](docs/auth-contract.md) | 鉴权与会话的规范性契约 |
| [backend/README.md](backend/README.md) | 后端开发、HTTP 契约、环境变量 |
| [deploy/README.md](deploy/README.md) | 部署、TLS、HA、备份、升级、运维 |
| [backend/openapi.yaml](backend/openapi.yaml) | 机器可读 API 契约 |
| [RELEASING.md](RELEASING.md) | 发布流程 |
| [CHANGELOG.md](CHANGELOG.md) | 版本变更 |
| [AGENTS.md](AGENTS.md) | 协作与验证约束 |

## 开发与验证

```powershell
# 后端（在 backend 目录；集成测试需要真实 PostgreSQL/Redis）
go build ./...
go vet ./...
go test ./...
gofmt -l ./cmd ./internal

# 前端（项目根目录）
npm run build
npm run lint
npm test
npm run test:e2e   # 需要 AEGIS_E2E_DATABASE_URL / AEGIS_E2E_REDIS_URL
```

所有变更通过 PR 进入 `main`，并由仓库所有者 review 后合并；PR 需附验证记录。详见 [AGENTS.md](AGENTS.md)。
