# Changelog

本文件记录 AegisFlow 所有值得注意的变更。格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。发布流程见 [RELEASING.md](RELEASING.md)：
发布 PR 先把 `## [Unreleased]` 的内容整理进新的版本节，再 bump 根目录 `VERSION`，合并后由仓库所有者打 `vX.Y.Z` tag。

## [Unreleased]

### Added

- 待发布变更记录在此节；发布 PR 必须把本节内容移入新的 `## [X.Y.Z]` 版本节后再打 tag。
- **主机管理 Phase 1 + 命令通道**：新增 Agent 模式的主机纳管（schema v29）：一次性注册令牌、每主机 Bearer token（仅存哈希）、心跳与指标/清单上报、90 秒在线判定、管理员只读主机列表/详情/命令记录，以及 Linux/Windows Agent。Phase 2 增加管理员下发白名单命令（systemd/Windows 服务启停与重启、进程列表与 kill、Docker 容器列表/启停/重启/日志），服务端与 Agent 双重校验类型化 payload，不接受任意 shell；Docker 依赖主机 docker CLI，Windows 服务控制需要管理员权限。Phase 4 增加主机详情页进程/服务/容器动作面板、systemd unit 与 Windows Service 安装脚本/文档。
- **Kubernetes 管理 Phase 3 + 页面**：schema v30 新增 `k8s_clusters`，集群 token/CA 以 AES-256-GCM 加密保存，仅管理员可注册/检查/删除；支持 namespace、Deployment/StatefulSet/DaemonSet、Pod 列表，Deployment/StatefulSet 扩缩容，工作负载滚动重启和 Pod 日志（≤64 KiB）。没有任意 manifest、kubectl 或 exec；`/k8s` 页面已接入集群注册、检查、namespace/工作负载/Pod 列表与动作。
- **可选 AI 构建诊断与部署风险评估**：配置 OpenAI 兼容 provider（本地模型或云 API）后，失败、取消或中断的构建可生成原因、建议与日志锚点；项目策略新增 `aiMode`（off/advisory/gate），advisory 展示部署风险评估，gate 拦截高风险部署并在模型不可用时 fail-closed。默认关闭；只发送构建/部署元数据与已脱敏日志尾部，不发送命令/环境变量/凭据；诊断只做建议，不改变构建状态。

### Changed

- **构建沙箱模式改为必填**：`AEGIS_BUILD_SANDBOX` 不再有默认值，未设置时 `cmd/server` 拒绝启动；
  可选 `container`（生产推荐）、`user`（仅 Linux）或 `none`（仅开发，以服务账号执行租户命令）。
  现有部署必须显式设置该变量，本地样例使用 `none`；`compose.yaml` 同步改为 `${AEGIS_BUILD_SANDBOX:?…}`。
  根目录及子目录的 `.env` 一并加入 `.gitignore`，避免 Compose/Vite 自动加载的本地密钥文件被提交。

## [1.0.0] - 2026-11-30

首个正式发布版本，汇总 1.0.0 包含的能力。产物与校验方式见 [RELEASING.md](RELEASING.md)，
部署与升级见 [deploy/README.md](deploy/README.md)。

### Added

- **发布与版本可追溯**：新增根 `VERSION`（发布 PR 手动 bump）、`CHANGELOG.md`、`RELEASING.md` 与
  `.github/workflows/release.yml`；`cmd/server`、`cmd/tenant`、`cmd/artifact-gc` 通过
  `-ldflags "-X main.version=... -X main.commit=... -X main.date=..."` 注入版本/提交/构建时间并支持
  `-version`，未注入时如实报告 `0.0.0-dev`/`unknown`。新增公开端点 `GET /version`
  （位于 `/api/v1` 之外、无需认证，只返回 `version`/`commit`/`date`）。release workflow 从 `v*` tag
  交叉编译 linux/amd64、linux/arm64、windows/amd64 三个平台的 server/tenant/artifact-gc 与前端
  zip，生成 `SHA256SUMS` 并创建 **draft** GitHub Release（正文取自 CHANGELOG 对应版本节）；
  发布由仓库所有者人工完成。
- **监控与告警资产**：`deploy/monitoring/` 提供 Prometheus 抓取配置、基于真实指标的告警规则
  （服务不可用、5xx 比例、p95 延迟、构建队列停滞、构建状态 gauge 缺失）、可导入的 Grafana
  dashboard（固定 UID、`DS_PROMETHEUS` 数据源变量）与部署说明；`compose.yaml` 新增默认不启动的
  `monitoring` profile（Prometheus + Grafana）。`GET /metrics` 仍只存在于独立监听地址
  （`AEGIS_METRICS_ADDR`，默认关闭、无用户鉴权）。
- **HA 拓扑与故障演练文档**：`deploy/README.md` 新增高可用章节：N 个无状态 API 副本 + 外部
  PostgreSQL/Redis（主备或托管）、共享产物/缓存存储（目录后端 / NFS 共享卷；对象存储 S3 后端
  不在本版本范围）、入口健康检查（`/healthz` liveness、
  `/readyz` readiness）、构建 worker 租约语义（部署级仅一个副本执行构建，副本内
  `AEGIS_BUILD_WORKERS` 并行）、迁移窗口、Redis 依赖、RPO/RTO 建议与故障演练清单。
- **核心平台能力**（初始版本包含）：真实鉴权（短期 Bearer access token + HttpOnly refresh Cookie
  + PostgreSQL 会话、可选 OIDC 单点登录与 LDAP 目录认证）；用户、角色与审计（含 CSV 导出与
  保留期）；项目与成员、可见性；构建流水线（触发/取消/重试、多阶段、SSE 日志、副本内并行
  worker、构建产物收集与签名分发、构建缓存、私有仓库凭据）；部署目标、部署任务、审批与回滚；
  审查中心；外部扫描结果与防御事件登记；知识库；独立密钥库；项目自动化策略；多租户隔离、
  租户运维 CLI 与平台控制台。
- **部署与运维**：官方镜像（非 root、内置 `git`/`docker-cli`）、Nginx 同源入口样例、备份/恢复/
  租户导出与 schema 校验脚本、负载生成与性能基准脚本，以及可选的独立 metrics 监听。

### Changed

- `backend/Dockerfile` 支持 `--build-arg VERSION/COMMIT/DATE` 注入构建版本（默认开发值），
  `GET /version` 与 `-version` 报告同一组值；发布二进制与容器镜像因此可追溯到 tag 与 commit。

[Unreleased]: https://github.com/yichenfchai/AegisFlow/compare/v1.0.0...HEAD
[1.0.0]: https://github.com/yichenfchai/AegisFlow/releases/tag/v1.0.0
