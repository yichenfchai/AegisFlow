# 监控与告警资产

本目录提供 AegisFlow 的 Prometheus 抓取配置、告警规则、Grafana dashboard 与部署说明。示例按
单机 compose 联调编写，生产需要把目标/存储/通知替换为实际环境（Kubernetes SD、托管 Prometheus、
Alertmanager 等）。

## 文件

| 文件 | 用途 |
| --- | --- |
| [`prometheus.yml`](prometheus.yml) | Prometheus 主配置：全局抓取/评估周期、`rule_files`、`aegisflow-api` 抓取目标、可选 exporter 占位（注释） |
| [`alerts.yml`](alerts.yml) | 告警规则组：只使用 AegisFlow 真实暴露的指标与 Prometheus `up`；exporter 依赖规则默认注释 |
| [`grafana-dashboard.json`](grafana-dashboard.json) | 可导入/可 provisioning 的 Grafana dashboard（固定 UID `aegisflow-overview`、数据源变量 `DS_PROMETHEUS`） |
| [`grafana-provisioning/datasources.yml`](grafana-provisioning/datasources.yml) | Grafana 数据源 provisioning（`http://prometheus:9090`） |
| [`grafana-provisioning/dashboards.yml`](grafana-provisioning/dashboards.yml) | Grafana dashboard provider（加载 `/var/lib/grafana/dashboards`） |

`compose.yaml` 的 `monitoring` profile 会挂载以上文件启动 Prometheus 与 Grafana；**默认不启动**，
不影响既有本地双副本样例。

## AegisFlow 实际暴露的指标

`AEGIS_METRICS_ADDR` 设置后，服务在**独立监听地址**提供 `GET /metrics`（Prometheus 文本格式
`text/plain; version=0.0.4`，`Cache-Control: no-store`）。该端点**没有用户鉴权**（scraper 无法持
会话），因此只应绑定回环或仅经受保护的网络/代理抓取；不要与 API 端口共用，也不要发布到公网。
未设置该变量时没有 metrics 监听，也没有任何指标。

| 指标 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `aegisflow_http_requests_total` | counter | `method`、`route`、`status` | API 请求数；`route` 是 Gin 匹配到的路由模板（如 `/api/v1/builds/:id`），未匹配请求归入 `unmatched`，因此原始路径/资源 id 不会进入标签 |
| `aegisflow_http_request_duration_seconds` | histogram | `method`、`route` | 请求延迟，桶为 5ms、10ms、25ms、50ms、100ms、250ms、500ms、1s、2.5s、5s、10s（`le` 标签） |
| `aegisflow_builds` | gauge | `status` ∈ queued/running/succeeded/failed/cancelled/interrupted | 抓取时按状态统计的构建数（六个状态始终存在，含 0，序列稳定）；构建状态查询失败时整组缺失并记录服务端错误日志 |
| `up`（Prometheus 自带） | gauge | `job`、`instance` | 每个抓取目标的最后一次抓取是否成功 |

**不暴露**（因此 `alerts.yml` 的活动规则不引用，见「可选 exporter」）：`database/sql` 连接池
使用量、Redis 指标、宿主文件系统/产物目录容量、构建 worker 租约状态、构建耗时/失败率等。需要
这些信号时必须先部署 exporter 或为服务新增指标，不能只写规则。

`GET /metrics` 自身不在 API 监听器上，因此不进入 `aegisflow_http_*` 指标；`POST /version` 等所有
经过 API 中间件的请求会按路由模板计入。

## 本地 compose 启动（monitoring profile）

```bash
# 1) 让两个 api 副本在容器内监听 metrics 端口（Prometheus 在同一 compose 网络内抓取，
#    不需要把 9090 发布到宿主）
export AEGIS_METRICS_ADDR=0.0.0.0:9090
# 2) 启动联调栈 + monitoring profile
docker compose --profile monitoring up -d --build
# 3) 检查
docker compose ps
curl -fsS http://127.0.0.1:9090/-/ready
curl -fsS http://127.0.0.1:3000/api/health
```

- Prometheus: <http://127.0.0.1:9090>（Targets 页应看到 `aegisflow-api` 的 `api1:9090`/`api2:9090`
  为 UP；Alerts 页显示规则状态）。
- Grafana: <http://127.0.0.1:3000>，默认管理员口令由 `AEGIS_GRAFANA_ADMIN_PASSWORD` 提供（compose
  默认 `admin`，仅限本机联调；生产必须显式设置强口令并限制访问）。dashboard 由 provisioning
  自动加载为 **AegisFlow / AegisFlow overview**。
- 两个 `127.0.0.1` 端口只用于本机查看；不要把 Grafana/Prometheus 暴露到公网。Grafana
  的匿名访问在本样例中未开启。
- 关闭 monitoring 而不影响业务栈：`docker compose --profile monitoring stop prometheus grafana`，
  或 `docker compose up -d` 重新只启动默认服务。

不使用 compose 时，把 `prometheus.yml`/`alerts.yml` 改成本机路径（`rule_files: ['./alerts.yml']`）
并用 `prometheus --config.file=... --storage.tsdb.path=...` 启动；`api1/api2` 换成本机
`127.0.0.1:9090` 等实际目标。

**Dashboard 手动导入**：Grafana → Dashboards → Import → 上传 `grafana-dashboard.json`，在
`DS_PROMETHEUS` 处选择目标 Prometheus 数据源即可。UID 固定为 `aegisflow-overview`，重复导入会
覆盖同一 dashboard 而不是新建重复项。

## 生产部署要点

1. **抓取网络**：给每个 API 副本配置 `AEGIS_METRICS_ADDR=0.0.0.0:<port>` 或绑定到内网地址，
   只允许 Prometheus/代理访问；多副本时每个副本一个 target（`aegisflow-api` job 的 instance 默认
   是 target 地址）。Kubernetes 用 Endpoints/Pod SD 替换静态 targets。
2. **规则**：把 `alerts.yml` 挂载到 Prometheus 的 `rule_files`；`alerts.yml` 引用的指标必须真实
   存在，否则规则不会触发（Prometheus 不会因为未知指标报错）。修改规则后用
   `promtool check rules alerts.yml` 校验（本仓库本机无 Docker/promtool，CI 用 YAML 结构校验，
   见「校验」）。
3. **告警通知**：`prometheus.yml` 不含 Alertmanager。生产必须部署 Alertmanager（或托管告警服务）
   并取消注释 `alerting` 段，按严重度路由；没有 Alertmanager 时规则仍在 `/alerts` 可见但不会
   通知任何人。
4. **保留与容量**：Prometheus 默认本地 TSDB；按抓取目标数 × 保留期规划磁盘。构建状态 gauge 与
   HTTP 计数器基数都很低（路由模板数量有限），长期保留成本可控。
5. **认证边界**：`/metrics` 无鉴权，Prometheus 侧不要在公网暴露；如必须跨网络抓取，走 mTLS
   代理或内网专线，不要给 `/metrics` 加应用层 token（其所在监听器没有用户会话模型）。
6. **Grafana 安全**：生产用 SSO/强口令、关闭匿名访问、限制入口；本样例的 provisioning 数据源
   指向 compose 网络的 `http://prometheus:9090`，跨环境时改为实际地址。

## 告警含义与处理

规则同时写在 `alerts.yml` 注释里，锚点与下表一致。

| 告警 | 条件（摘要） | 级别 | 含义与处理 |
| --- | --- | --- | --- |
| `AegisFlowAPIDown` | `up{job="aegisflow-api"} == 0` 持续 2m | critical | 某副本的 metrics target 抓不到：进程挂了、`AEGIS_METRICS_ADDR` 未开启或网络/端口不通。用 `/healthz` 判断进程、`/readyz` 判断依赖；多副本时其余副本仍可服务，入口应摘除该副本。 |
| `AegisFlowNotReady` | `/readyz` 的 5xx 速率 > 0 持续 5m | critical | 入口/探针调用 `/readyz` 返回 503：PostgreSQL 或 Redis 不可用（readiness fail-closed，2s 超时）。排查两个依赖与副本日志；入口应已摘流。 |
| `AegisFlowHighAPI5xxRate` | `/api/v1/*` 5xx 比例 > 5% 持续 10m（流量 ≥ 0.2 req/s） | critical | 业务 API 错误率高。看 dashboard 状态码/按路由面板与 `X-Request-ID` 日志；常见根因是 PG/Redis 压力而非路由 bug，结合 `AegisFlowNotReady` 与构建队列判断。 |
| `AegisFlowHighLatencyP95` | `/api/v1/*` 聚合 p95 > 2s 持续 10m | warning | 延迟劣化。聚合 p95 是近似值，用 dashboard「p95 latency by route」定位慢路由；审计列表/构建列表的全量精确 `COUNT(*)` 与构建日志全量计数是已知慢查询（见 `deploy/README.md`「容量与性能基线」）。 |
| `AegisFlowBuildMetricsMissing` | `absent(aegisflow_builds{job="aegisflow-api"})` 持续 10m | warning | 抓取时构建状态查询失败（PostgreSQL 异常），服务日志有 `metrics build gauges unavailable`；HTTP 指标不受影响，但队列告警暂时失明。 |
| `AegisFlowBuildQueueStalled` | queued > 0 且 running == 0 持续 15m | warning | 构建队列停滞：没有副本持有构建 worker 租约（租约是 PostgreSQL 会话锁，只有持锁副本执行构建），或 worker 卡住。查副本日志 `build worker lease acquired`、崩溃循环、工作区/产物磁盘、卡住的构建；重启一个 standby 副本可触发接管。 |
| `AegisFlowBuildQueueBacklog` | queued > 25 持续 30m | warning | 构建积压。若仍在推进，按连接预算（`workers + 8` 每副本）与宿主资源调大 `AEGIS_BUILD_WORKERS`；若不推进，应同时触发 `AegisFlowBuildQueueStalled`。见 `deploy/README.md`「构建容量与并发调优」。 |

### 可选 exporter 规则（默认注释）

`alerts.yml` 末尾以注释给出依赖 exporter 的规则，启用前必须：

- **PostgreSQL 连接饱和**：部署 `postgres_exporter` 并抓取 `postgres` job，确认
  `pg_stat_activity_count{datname="aegisflow"}` 与 `pg_settings_max_connections` 存在。应用自身
  连接池使用量（每副本 `AEGIS_DB_MAX_OPEN`）没有指标，只能用服务端总连接数近似；连接预算仍是
  「副本数 × `AEGIS_DB_MAX_OPEN` + 迁移/备份/监控余量」。
- **Redis 故障**：部署 `redis_exporter`，`redis_up == 0`。Redis 是共享登录限流与会话依赖，故障
  时登录 fail-closed、`/readyz` 503。
- **磁盘/产物目录**：部署 `node_exporter`，用 `node_filesystem_*` 监控产物/缓存卷余量；**按目录
  的产物大小**需要 textfile collector + 自定义 gauge（例如定时 `du -sb` 写入
  `aegisflow_artifact_dir_bytes`），当前服务不暴露该指标。注意产物目录按「成功构建速率 × 平均
  产物大小 × 保留天数」规划，构建缓存是可丢弃数据。

## 校验

- **本地**（无 Python/Docker 守护进程）：用仓库 Go 模块自带的 `goccy/go-yaml` 解析
  `prometheus.yml`/`alerts.yml`/provisioning 文件，用 Node `JSON.parse` 解析 dashboard，并断言
  关键字段（`rule_files`、`scrape_configs[].job_name`、规则 `alert/expr/for/labels.severity/
  annotations.summary/annotations.runbook`、dashboard `uid/templating.DS_PROMETHEUS/panels`）。
- **CI**：`.github/workflows/ci.yml` 的 `infra` 任务在既有 `docker compose config -q` 之外：
  `docker compose --profile monitoring config -q`（校验 profile 服务可解析）与 `python3` 的
  YAML/JSON 结构断言（ubuntu-latest 预装 PyYAML；不引入新的 action/服务依赖）。
- **真实生效未在本机验证**：本机没有运行 Prometheus/Grafana/Alertmanager，也没有触发真实告警；
  规则语义与 dashboard 面板的查询在本机只做了语法/结构校验。生产接入前应在预发按
  `deploy/README.md`「高可用拓扑」的故障演练清单验证「down / 5xx / 延迟 / 队列停滞」四类告警
  能实际触发并按预期路由。
- 规则/面板若修改，建议同时用官方 `promtool check rules alerts.yml` 与 Grafana Import 校验（需要
  Prometheus/Grafana 运行环境）。
