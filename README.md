# AegisFlow

AegisFlow 是一个自托管的交付治理平台，覆盖项目、构建、审查、安全扫描、部署与审计，支持多租户和多副本部署。后端使用 Go（Gin），前端使用 React/TypeScript，元数据存于 PostgreSQL，登录限流使用 Redis。

## 快速开始

依赖 Go 1.27、Node（版本见 `package.json`）、PostgreSQL 17 和 Redis 7。

```powershell
cd backend
$env:AEGIS_DATABASE_URL='postgres://user:pass@127.0.0.1:5432/aegisflow?sslmode=disable'
$env:AEGIS_REDIS_URL='redis://127.0.0.1:6379/0'
$env:AEGIS_JWT_SECRET='<32 字节以上随机串>'
$env:AEGIS_BOOTSTRAP_USERNAME='admin'
$env:AEGIS_BOOTSTRAP_PASSWORD='<12-72 字节口令>'
$env:AEGIS_BUILD_SANDBOX='none'   # 必填；本地使用 none，生产使用 container
go run ./cmd/server
```

在前端目录启动开发服务器：

```powershell
npm install
npm run dev
```

访问 http://localhost:5173。Vite 将 `/api` 代理到 `127.0.0.1:8080`；修改监听端口时需同步调整 `AEGIS_ALLOWED_ORIGINS`。

包含 PostgreSQL、Redis、两个 API 副本和 Nginx 的联调栈见 [compose.yaml](compose.yaml)，操作步骤见 [deploy/README.md](deploy/README.md)。该栈仅用于本地联调，不作为生产高可用模板。

## 核心能力

- 账号与会话：支持密码、OIDC、LDAP 和 SAML 登录；access token 仅保存在内存，refresh token 通过 HttpOnly Cookie 传输，服务端对每个请求校验会话和权限。
- 项目与权限：支持公开/私有项目，成员角色分为 admin、member、viewer；跨租户访问统一返回 404。
- 构建：支持单命令和多阶段构建，日志通过 SSE 推送；构建沙箱可选 `container`、`user` 或 `none`；可选产物、缓存和私有仓库凭据。
- 审查与部署：提供审查门禁、签名外部结果回写、部署审批、回滚、产物关联和签名下载。
- 主机管理（Phase 1 + 命令通道）：管理员生成一次性注册令牌，主机运行出站 Agent 注册并上报心跳、指标与有界清单；90 秒无心跳显示离线。管理员可下发白名单动作（systemd/Windows 服务、进程、Docker 容器），服务端与 Agent 双重校验类型化 payload，不接受任意 shell；Agent token 只存哈希，不开放入站端口。主机详情页已接入进程/服务/容器列表与受控动作，systemd unit 与 Windows Service 安装脚本见 [deploy/agent](deploy/agent/README.md)。
- Kubernetes 管理（Phase 3 + 页面）：管理员显式注册集群（token/CA 加密保存），`/k8s` 页面列出 namespace / Deployment / StatefulSet / DaemonSet / Pod，执行扩缩容、滚动重启和 Pod 日志读取；没有任意 manifest、kubectl 或 exec 入口。
- 平台管理：多租户与平台控制台、审计 CSV 导出、Prometheus/Grafana 监控资产。

未实现的页面统一显示未实现声明，不提供演示数据。

## 已知限制

- 尚未进行真实 HA 故障演练，目前只有拓扑设计和演练清单。
- 发布产物仅提供 `SHA256SUMS`，未提供签名、SBOM 或 provenance。
- 前端没有组件测试，渲染层由 Playwright E2E 覆盖。
- 单点登录仅支持单 IdP、SP 发起，不支持 SLO。
- 构建沙箱模式必须显式配置；`none` 模式以服务账号执行租户命令，仅适用于本地开发。
- 部署目标为 HTTP(S) 回调端点；主机 Agent 目前只上报指标/清单，尚未执行部署或服务/进程操作。
- 产物下载不支持 Range；S3 后端使用单次 PUT，不支持 multipart。
- `/metrics` 无身份认证且默认关闭。
- compose 样例的 PostgreSQL 未启用 TLS、Redis 未启用认证，仅适用于本地隔离网络。
- 登录相关接口之外没有全局限流。

安全边界见 [docs/security.md](docs/security.md)，构建沙箱的设计取舍见 [docs/design/build-execution.md](docs/design/build-execution.md)。

## 文档

- [docs/README.md](docs/README.md)：文档索引
- [docs/auth-contract.md](docs/auth-contract.md)：鉴权与会话契约
- [backend/README.md](backend/README.md)：后端开发、环境变量、HTTP 契约
- [deploy/README.md](deploy/README.md)：部署、TLS、HA、备份
- [backend/openapi.yaml](backend/openapi.yaml)：API 契约

发布流程见 [RELEASING.md](RELEASING.md)，变更记录见 [CHANGELOG.md](CHANGELOG.md)。

## 开发

```powershell
cd backend
go build ./... ; go vet ./... ; go test ./... ; gofmt -l ./cmd ./internal

npm run build ; npm run lint ; npm test ; npm run test:e2e
```

集成测试和 E2E 需要真实的 PostgreSQL/Redis；E2E 还需要 `AEGIS_E2E_DATABASE_URL` 和 `AEGIS_E2E_REDIS_URL`。

所有变更通过 PR 提交，合并前需经仓库所有者 review，具体规则见 [AGENTS.md](AGENTS.md)。
