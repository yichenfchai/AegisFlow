# AegisFlow

自托管的交付治理平台。Go 后端 + React 前端，管项目、构建、审查、扫描、部署和审计，支持多租户与多副本。

## 跑起来

需要 Go 1.27、Node（版本见 `package.json`）、PostgreSQL 17、Redis 7。

```powershell
cd backend
$env:AEGIS_DATABASE_URL='postgres://user:pass@127.0.0.1:5432/aegisflow?sslmode=disable'
$env:AEGIS_REDIS_URL='redis://127.0.0.1:6379/0'
$env:AEGIS_JWT_SECRET='<32 字节以上随机串>'
$env:AEGIS_BOOTSTRAP_USERNAME='admin'
$env:AEGIS_BOOTSTRAP_PASSWORD='<12-72 字节口令>'
$env:AEGIS_BUILD_SANDBOX='none'   # 必填；本地用 none，生产用 container
go run ./cmd/server
```

另一个终端：

```powershell
npm install
npm run dev
```

浏览器打开 http://localhost:5173。Vite 把 `/api` 转到 8080；改端口记得同步 `AEGIS_ALLOWED_ORIGINS`。

想把 PostgreSQL、Redis、两个 API 和 Nginx 一起跑，用 [compose.yaml](compose.yaml)，步骤在 [deploy/README.md](deploy/README.md)。那是联调用的，不是生产模板。

## 能做什么

- 账号：密码、OIDC、LDAP、SAML 登录；access token 只在内存，refresh 走 HttpOnly Cookie，服务端每个请求都回库校验。
- 项目：公开/私有，成员分 admin/member/viewer，跨租户一律 404。
- 构建：单命令或多阶段，日志走 SSE；沙箱三选一（container / user / none）；产物、缓存、私有仓库凭据可选。
- 审查与部署：审查门禁、签名外部结果回写、审批、回滚、产物关联和签名下载。
- 平台：多租户与平台控制台、审计 CSV、Prometheus/Grafana 资产。

没接入的页面会明确显示“未实现”，不塞演示数据。

## 现在还不能做什么

- 没做过真实 HA 故障演练，只有拓扑和清单。
- 发布包只有 SHA256SUMS，没有签名、SBOM。
- 前端没有组件测试，靠 E2E 兜底。
- SSO 只支持单 IdP、SP 发起，没有 SLO。
- 构建沙箱必须显式选；`none` 就是把服务账号借给租户，只适合本地。
- 部署目标是 HTTP(S) 回调，没有 SSH/agent。
- 产物不支持 Range，S3 后端没有 multipart。
- `/metrics` 没有鉴权，默认关闭。
- compose 样例的 Postgres 不开 TLS、Redis 没密码，只适合本地。
- 登录以外的接口没有限流。

安全边界见 [docs/security.md](docs/security.md)，沙箱的取舍见 [docs/design/build-execution.md](docs/design/build-execution.md)。

## 文档

- [docs/README.md](docs/README.md)：文档索引
- [docs/auth-contract.md](docs/auth-contract.md)：鉴权与会话契约
- [backend/README.md](backend/README.md)：后端开发、环境变量、HTTP 契约
- [deploy/README.md](deploy/README.md)：部署、TLS、HA、备份
- [backend/openapi.yaml](backend/openapi.yaml)：API 契约

发布流程见 [RELEASING.md](RELEASING.md)，变更见 [CHANGELOG.md](CHANGELOG.md)。

## 开发

```powershell
cd backend
go build ./... ; go vet ./... ; go test ./... ; gofmt -l ./cmd ./internal

npm run build ; npm run lint ; npm test ; npm run test:e2e
```

集成测试和 E2E 需要真实的 PostgreSQL/Redis；E2E 还要 `AEGIS_E2E_DATABASE_URL` 和 `AEGIS_E2E_REDIS_URL`。

所有改动走 PR，合并前需要仓库所有者 review，规则在 [AGENTS.md](AGENTS.md)。
