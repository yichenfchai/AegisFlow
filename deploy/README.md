# 部署与运维

AegisFlow 是模块化单体：多个无状态 Go 副本 + 共享 PostgreSQL + Redis。用户、会话、业务数据和审计存于 PostgreSQL；Redis 只承担登录限流。任何副本都能处理登录后的请求，不需要粘性会话。

## 拓扑

```text
浏览器 → 同源 HTTPS 入口（Nginx/LB） → API 副本 1..N → PostgreSQL（权威数据）
                                             └──────→ Redis（登录限流）
所有副本共享产物目录（local 后端）或使用同一 S3 存储
```

`/healthz` 用于 liveness，`/readyz` 检查 PostgreSQL 与 Redis，用于入口摘流。构建与部署 worker 通过 PostgreSQL 会话租约保证部署级单副本执行。

## 本地双副本栈

[compose.yaml](../compose.yaml) 提供 PostgreSQL 17、Redis 7.4、两个 API 副本和 Nginx 入口，入口只绑定 `127.0.0.1:8080`。该栈仅用于联调，不是生产高可用模板。

```powershell
$env:AEGIS_POSTGRES_PASSWORD = '<密码>'
$env:AEGIS_JWT_SECRET = '<32 字节以上随机串>'
$env:AEGIS_BOOTSTRAP_USERNAME = 'admin'
$env:AEGIS_BOOTSTRAP_PASSWORD = '<口令>'
$env:AEGIS_BUILD_SANDBOX = 'none'   # 本地用 none，生产用 container
docker compose up --build -d
```

变量不要提交仓库。首次初始化后移除 bootstrap 配置并重建应用容器。前端通过 `npm run dev` 访问 `localhost:5173`，其 `/api` 代理到该入口。

不安装 Docker 时，可单独启动 PostgreSQL/Redis，按 [backend/.env.example](../backend/.env.example) 配置连接串，再用不同的 `AEGIS_HTTP_ADDR` 启动多个 Go 进程。

## TLS 与反向代理

生产必须让 SPA 与 `/api/v1` 共用同一个 HTTPS 入口。TLS 在入口终止，副本之间为内网明文。配置样例见 [nginx-tls.example.conf](nginx-tls.example.conf)。

- `/healthz`、`/readyz`、`/version` 必须排在 SPA fallback 之前代理到 API，否则监控会拿到 200 的 `index.html`。
- 入口启用 HTTPS 后设置 `AEGIS_COOKIE_SECURE=true`；该值不会从转发头推断。
- `AEGIS_TRUSTED_PROXIES` 只写入口代理的精确地址/CIDR；代理侧应覆盖而不是追加 `X-Forwarded-For`。
- SSE（`/api/v1/builds/{id}/events`）需关闭代理缓冲，读超时高于 15s 心跳和 10 分钟服务端流寿命（样例 11m），并排在通用代理规则之前。
- 保留 `proxy_next_upstream off`：refresh/logout 不能被重放到另一个副本，否则会触发重放撤销。
- API 的 JSON 正文上限 16 KiB，入口 `client_max_body_size` 保持一致。
- 证书私钥与 `AEGIS_JWT_SECRET` 一样属于需要单独备份的机密。
- 前端静态资源：`npm run build` 后把 `dist/` 同步到入口静态目录并 `nginx -s reload`。

## 构建沙箱

`AEGIS_BUILD_SANDBOX` 必填，可选：

- `container`：每个阶段一个一次性容器，`--network none`、只读根、cap-drop、CPU/内存/进程数上限。需要 Docker CLI/daemon；挂载 `/var/run/docker.sock` 等价于把宿主 Docker 控制权交给应用容器。
- `user`：仅 Linux，服务以 root 启动，通过 `setpriv` 降权到专用账号。
- `none`：无隔离，以服务账号执行租户命令，仅用于本地开发。

`container` 与 `user` 启动时会探测运行环境，探测失败拒绝启动，不会回退到 `none`。设计细节与风险见 [构建执行设计](../docs/design/build-execution.md)。

## 构建容量

`AEGIS_BUILD_WORKERS`（1–16，默认 1）控制持租约副本内的并发构建数；部署级仍只有一个副本执行。每个运行中构建会持续占用连接池（状态看门狗、日志批量写入），因此 `AEGIS_BUILD_WORKERS` 应明显小于 `AEGIS_DB_MAX_OPEN`。经验起点：单副本预留 `workers + 8` 个连接。

`AEGIS_BUILD_TIMEOUT` 是整次构建（所有阶段合计）的预算；`AEGIS_BUILD_DISK` 限制单个工作区大小，超限由看门狗取消。

## 产物与缓存

- 产物存储：`local`（`AEGIS_ARTIFACT_DIR`，默认关闭）或 S3 兼容对象存储（`AEGIS_ARTIFACT_STORAGE=s3`，需 endpoint/bucket/静态凭据）。多副本使用 local 时必须共享同一目录；S3 无此要求。
- 产物收集只发生在持租约副本，下载可由任意副本提供。单构建上限由 `AEGIS_ARTIFACT_MAX_BYTES` 与 `AEGIS_ARTIFACT_MAX_FILES` 控制。
- 保留期由 `cmd/artifact-gc` 执行，默认 dry run，`-apply` 才删除；`AEGIS_ARTIFACT_RETENTION_DAYS` 只被该命令读取。
- 签名分发：配置 `AEGIS_ARTIFACT_DOWNLOAD_SECRET`（16–256 字节）与 `AEGIS_PUBLIC_BASE_URL` 后，部署 payload 会附带短时 `downloadUrl`；公开端点只认 HMAC 签名，不检查会话。
- 构建缓存：`AEGIS_BUILD_CACHE_DIR` 开启，按项目和分支 restore/save；多副本需共享同一目录，缓存失败不影响构建结果。

## 发布与版本化部署

发布流程见 [RELEASING.md](../RELEASING.md)。根目录 `VERSION` 是版本唯一来源；release workflow 交叉编译三平台二进制、打包前端、生成 `SHA256SUMS` 并创建草稿 Release。

发布二进制部署：

1. 校验 `SHA256SUMS`，运行 `./aegisflow-server-linux-amd64 -version`。
2. 目录示例：`/opt/aegisflow/{server,tenant,artifact-gc}`；前端解压到入口静态目录。
3. 用 systemd/supervisor 托管 `server`；`tenant` 与 `artifact-gc` 是运维命令，不常驻。
4. 部署后 `curl -fsS https://<入口>/version` 核对版本、提交与构建时间。

容器镜像：

```bash
VERSION="$(cat VERSION)"
docker build \
  --build-arg VERSION="$VERSION" \
  --build-arg COMMIT="$(git rev-parse HEAD)" \
  --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t "aegisflow-api:$VERSION" ./backend
docker run --rm --entrypoint /app/server "aegisflow-api:$VERSION" -version
```

生产按 digest 固定镜像，并记录在发布单中。

## 生产约束

- 所有副本使用一致的 JWT 密钥、Origin 白名单、Cookie/TTL 配置与 Redis namespace。
- JWT 密钥丢失会使全部 access token 失效；用户重新登录即可，数据不丢。密钥必须与数据库备份分开保存。
- PostgreSQL 与 Redis 使用网络隔离、认证和 TLS。Compose 的 `sslmode=disable` 与无密码 Redis 仅适用于本地。
- PostgreSQL 是会话与业务的权威来源；Redis 故障会阻止新登录并让 `/readyz` 返回 503，但不会使已签发的 Bearer 会话失效。
- 连接总预算 = 副本数 × `AEGIS_DB_MAX_OPEN`，并为迁移、备份、监控留余量。
- `AEGIS_DEFAULT_TENANT_SLUG` 必须指向已存在的租户，否则启动失败。
- 迁移只向前，没有 down migration；已应用更高版本后旧二进制拒绝启动。
- 构建/部署 worker 停止时，运行中的任务标记为 `interrupted`，由下一个租约持有者接管。
- 部署目标仅封禁云元数据与链路本地地址；回环与内网地址放行，管理员可将连通性检查用于内网探测。这是明确的取舍。

## 备份与恢复

需要备份：

| 对象 | 说明 |
|---|---|
| PostgreSQL | 用户、密码哈希、会话/refresh 哈希、项目、构建、产物行、部署、审批、审查、审计、凭据密文 |
| 产物文件/对象 | local 目录或 S3 bucket；与数据库备份尽量同一时点 |
| `AEGIS_SECRET_KEY` | 凭据加密密钥；丢失后部署目标、密钥库、仓库凭据密文不可解密 |
| `AEGIS_SECRET_KEY_PREVIOUS` | 轮换期间使用，完成前不要删除 |
| `AEGIS_JWT_SECRET` | 丢失仅导致重新登录 |
| 入口 TLS 私钥 | 丢失需重新签发 |
| 部署配置 | 环境变量清单、编排文件、连接信息 |

`AEGIS_SECRET_KEY` 必须与数据库备份分开保存：只有数据库备份时凭据永久不可解密；两者同时泄漏等价于凭据泄漏。Redis 不需要备份。

逻辑备份：

```bash
pg_dump --format=custom --compress=9 --no-owner --no-privileges \
  --file="aegisflow-$(date -u +%Y%m%dT%H%M%SZ).dump" "$AEGIS_DATABASE_URL"
```

恢复：

```bash
createdb "$RESTORE_URL"
pg_restore --no-owner --no-privileges --dbname="$RESTORE_URL" aegisflow-20260101T000000Z.dump

psql "$RESTORE_URL" -c "SELECT max(version) FROM schema_migrations"
psql "$RESTORE_URL" -c "SELECT count(*) FROM auth_users"
psql "$RESTORE_URL" -c "SELECT count(*) FROM deployment_targets WHERE secret_cipher IS NOT NULL"
psql "$RESTORE_URL" -c "SELECT count(*) FROM approvals WHERE status = 'pending'"
psql "$RESTORE_URL" -c "SELECT count(*) FROM reviews"
```

恢复后把库指向一个临时实例（不同端口、独立 Redis namespace），等 `/readyz` 200、能登录并读到项目后再切换流量。不要用 `pg_restore --clean` 覆盖在线库。

验证凭据可解密性时优先走应用路径：用恢复库启动临时实例，登录管理员并对带凭据的部署目标执行一次检查。`cmd/rekey` 是轮换工具，要求两把不同的密钥，不能当恢复校验工具使用。

至少每季度做一次恢复演练并记录 RTO/RPO；需要秒级 RPO 时使用托管 PITR 或 WAL 归档。Windows 环境可使用 `scripts/ops/backup-postgres.ps1`、`restore-postgres.ps1` 与 `verify-schema.ps1`，参数见 [scripts/ops/README.md](../scripts/ops/README.md)。

## 密钥轮换

部署目标凭据使用 `AEGIS_SECRET_KEY` 加密，轮换分两步：

1. 生成新钥，把新钥写入 `AEGIS_SECRET_KEY`，旧钥移到 `AEGIS_SECRET_KEY_PREVIOUS`，滚动重启所有副本。读路径先试新钥、失败回退旧钥，写入只用新钥。
2. 在 `backend` 目录执行 dry run：

   ```bash
   cd backend
   AEGIS_DATABASE_URL=<连接 URL> \
   AEGIS_SECRET_KEY=<新钥> \
   AEGIS_SECRET_KEY_PREVIOUS=<旧钥> \
   go run ./cmd/rekey
   ```

   确认 `reencrypted` 符合预期且 `failed=0`，再加 `-apply` 重跑。之后再次 dry run，`reencrypted=0` 后移除 `AEGIS_SECRET_KEY_PREVIOUS` 并重启。

`failed>0` 表示有行两把钥都打不开，先核对配置与历史数据，不要删除旧钥。重加密只改 `deployment_targets.secret_cipher`，可以在服务运行期间执行。

独立密钥库与项目仓库凭据没有多钥迁移：轮换 `AEGIS_SECRET_KEY` 后旧密文不可读，需要重新保存。`cmd/rekey` 只处理部署目标凭据。

## 滚动升级与回滚

启动时自动执行迁移；数据库版本高于代码支持范围时拒绝启动。

1. 升级前完成一次可恢复的备份，记录 `SELECT max(version) FROM schema_migrations`。
2. 一次替换一个副本，等新副本 `/readyz` 200 再处理下一个；入口先摘流。
3. 停止持构建租约的副本会把运行中构建标记为 `interrupted`，尽量避开构建高峰。
4. 前端可独立发布或回滚；API 与前端允许分开回退，但 schema 只能通过恢复备份回退。

**v18→v19 是例外**：该迁移给业务表新增 `tenant_id NOT NULL` 并回填，不能滚动升级，必须全停窗口，回滚同样需要全停。v20–v27 为纯加法迁移，兼容新旧代码，但 `dbmigrate.Apply` 在同一个事务内应用全部待执行版本并持锁到提交（`deployments` ACCESS EXCLUSIVE、`projects`/`builds` SHARE ROW EXCLUSIVE），大表需安排低峰窗口并避免长事务。

**没有“只回退代码”**：迁移账本只增不减，已应用更高版本后旧二进制拒绝启动。回滚 = 恢复升级前备份 + 旧二进制。运行中的旧副本可以继续服务，但不得重启。

升级后校验：

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/verify-schema.ps1 `
  -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup -ExpectedVersion 27
```

冒烟：`/readyz` 200、管理员登录、项目/构建/部署/审查列表可读、跨租户返回 404、触发一次构建并看到日志与审计记录。

## 租户级迁移

单个租户迁移使用 `export-tenant.ps1` / `import-tenant.ps1`，不迁移会话。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/export-tenant.ps1 `
  -TenantSlug acme -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup `
  -OutputDir D:\tenant-moves

powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/import-tenant.ps1 `
  -TenantDir D:\tenant-moves\tenant-acme-20261128-231500 -Database aegisflow_new `
  -Host db-new.internal -Port 5432 -User aegis_backup
```

- 目标库必须先由同一发布线的 server 迁移到不低于导出包的 schema 版本。
- 导入前校验 manifest、逐表 CSV 的 SHA-256 与表头；目标已有同 slug/id 租户时默认拒绝，确认替换才用 `-Force`。
- 产物文件不在导出包内，需要另行同步；凭据密文要求目标部署使用与源相同的 `AEGIS_SECRET_KEY`。
- 默认租户在新库中已由 server seed，首次导入默认租户需要 `-Force`。
- 迁移期间让该租户停止写入，切换前用带 `tenantSlug` 的登录与跨租户 404 做冒烟。

## 高可用

本节是设计目标与演练清单，**本机未执行真实 HA 故障演练**。生产需要 PostgreSQL 主备或托管实例、Redis 主备、多副本 API、共享产物/缓存存储和入口健康检查。

- 所有副本无本地状态；入口按 `/readyz` 摘流，不要按 `/healthz` 判断依赖。
- PostgreSQL 故障时 `/readyz` 503、写请求 5xx；failover 后连接池自动重连。
- Redis 故障时新登录 503，已签发的 Bearer 仍可用。
- 构建 worker 使用会话级 advisory lock；持锁副本退出后由待命副本接管并把遗留构建标记为 `interrupted`。
- 迁移窗口内旧副本不得重启；带 NOT NULL 回填的迁移必须全停。

故障演练清单：

| 演练项 | 预期 |
|---|---|
| 停止一个 API 副本 | 入口摘流，其余副本继续服务；若持构建租约，运行中构建转为 `interrupted` |
| 强杀 API 副本 | 未完成请求失败；租约释放，待命副本 5s 内接管 |
| PostgreSQL 主备切换 | 切换窗口 `/readyz` 503、写请求 5xx；完成后自动恢复，无重复执行 |
| Redis 故障 | 登录/刷新 503；已签发 Bearer 仍可用；恢复后登录自动恢复 |
| 构建 worker 副本失联 | 运行中构建 `interrupted`，无半成品产物；重试成功 |
| 产物/缓存卷不可用 | 启动探测失败拒绝启动；运行中写失败使构建 failed，无残留行 |
| 迁移窗口 | 单事务完成；旧二进制在已应用迁移后启动失败；回滚走备份恢复 |

每项记录开始/恢复时间、错误率、`/readyz` 状态与最终 RTO/RPO。

## 监控

- 完整资产见 [deploy/monitoring/README.md](monitoring/README.md)：Prometheus 抓取、告警规则、Grafana dashboard。
- `/healthz` 只表示进程存活；`/readyz` 检查 PostgreSQL 与 Redis，依赖不可用返回 503。
- `AEGIS_METRICS_ADDR` 默认关闭；启用后是独立、无鉴权的监听地址，只能绑回环或放在受保护代理后面。
- 日志为结构化 JSON，带 `requestId`、method、path、status、duration；用 `X-Request-ID` 贯穿代理与应用日志。
- 告警至少覆盖 `up==0`、`/readyz` 连续 5xx、API 5xx 比例与 p95 延迟、构建队列停滞、构建状态 gauge 缺失。

## 容量基线

2026-11-29 在 1.52 GB 数据集上实测：全库备份约 40s，恢复约 23s，`ANALYZE` 与代表性查询见内部报告。该数字只验证流程，不代表生产 RTO；GB 级以上部署应按接近生产的数据量重新演练，并预留 `workers × AEGIS_BUILD_DISK` 的临时空间和产物/缓存容量。

## 主机 Agent

主机 Agent 使用一次性注册令牌出站注册，之后每 15 秒心跳并领取管理员白名单命令（systemd/Windows 服务、进程、Docker 容器）。Linux 用 systemd unit，Windows 用 LocalSystem 服务；安装、升级、卸载与权限边界见 [主机 Agent 安装](agent/README.md)。Agent 不开放入站端口，也不提供远程终端或文件管理。

## 测试与 CI

后端真实集成测试需要 `AEGIS_TEST_DATABASE_URL` 与 `AEGIS_TEST_REDIS_URL`，在 `backend` 目录运行 `go test ./...`；E2E 需要 `AEGIS_E2E_DATABASE_URL` 与 `AEGIS_E2E_REDIS_URL`，详见 [backend/README.md](../backend/README.md)「验证」。

CI 的 `infra` 任务会构建镜像、用占位变量执行 `docker compose config -q`、校验监控资产与 Nginx 配置；`backend`/`e2e` 任务使用真实 PostgreSQL + Redis。
