# 发布流程（RELEASING）

本文是 AegisFlow 的版本化发布流程。它约束**发布什么、谁可以发布、如何验证、如何回滚**；
变更协作纪律仍以 [AGENTS.md](AGENTS.md) 为准：所有变更走 PR，且每个 PR 必须由仓库所有者
（@yichenfchai）review 批准。AI 代理可以准备发布 PR 与发布正文，但**不得打 tag、不得发布
GitHub Release、不得合并 PR**。

## 1. 版本模型

- **唯一版本来源是根目录 [`VERSION`](VERSION)**，格式为 `MAJOR.MINOR.PATCH`（如 `1.0.0`），
  只由发布 PR 手动 bump；发布 tag 为 `v` + `VERSION`（如 `v1.0.0`）。
- 版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)：不兼容变更 → MAJOR；向后兼容的
  功能 → MINOR；向后兼容的修复/运维变更 → PATCH。发布 workflow 只接受
  `v[0-9]+.[0-9]+.[0-9]+`（不支持 `-rc`/`+build` 后缀），避免 tag、文件名与部署脚本出现
  多套版本字符串。
- `backend/openapi.yaml` 的 `info.version` 是 **API 契约版本**，只在契约有不兼容变更时调整，
  与发布版本各自独立；构建产物、`/version`、容器镜像 tag 都使用 `VERSION` 的发布版本。
- 一个 tag 对应一个已合并的 main 提交；**已推送到远端的 tag 不可移动、不可覆盖**（不 force push
  tag）。发布内容有误时按第 7 节发布新的 PATCH 版本。
- 历史版本只记录在 [`CHANGELOG.md`](CHANGELOG.md) 与 GitHub Releases；本文与 CHANGELOG 不虚构
  未发布的版本或日期。

## 2. 版本信息的注入与暴露

| 入口 | 内容 | 说明 |
| --- | --- | --- |
| `GET /version` | `{data:{version,commit,date},requestId}` | 公开、无需认证，位于 `/api/v1` 之外，只返回三个构建字段 |
| `aegisflow-server -version`（以及 tenant/artifact-gc） | 一行文本 | 不连接数据库、不加载环境变量，供发布自检与运维核对 |
| 容器镜像 | 同一组值 | 构建时用 `--build-arg VERSION=... COMMIT=... DATE=...` 注入，默认 `0.0.0-dev`/`unknown` |

三个二进制都由 release workflow 通过
`-ldflags "-s -w -X main.version=<版本> -X main.commit=<commit> -X main.date=<UTC RFC3339>"`
注入；未注入的本地构建如实报告 `0.0.0-dev`/`unknown`，不会伪装成发布版本。

## 3. 发布前检查清单

发布 PR 合并前（PR 正文必须贴出命令与结果）：

1. **main 的 CI 全绿**：`backend`、`frontend`、`e2e`、`infra`、`security`、`windows`、`pr-text`。
2. **`VERSION` 已 bump** 到本次要发布的版本，且 `CHANGELOG.md` 有对应的
   `## [X.Y.Z] - YYYY-MM-DD` 节（内容从 `## [Unreleased]` 整理而来）。
3. **CHANGELOG 只写真实变更**：不写未合并的功能，不虚构日期/版本；面向运维的升级/回滚注意事项
   同时写进 `deploy/README.md`。
4. **文档同步**：接口/行为变更已同步 `backend/openapi.yaml`、`backend/README.md`、根 `README.md`
   与 `docs/auth-contract.md`（如涉及鉴权契约）。
5. **发布 PR 由仓库所有者 review 并合并**，合并后确认 main 的最新提交就是待发布提交：
   `git log -1 --oneline`，并且该提交的 CI 全绿。

本地可先做与 release workflow 相同的静态校验（不需要 tag）：

```bash
# tag/版本/CHANGELOG 一致性：应输出 1.0.0 的已整理发布说明
bash scripts/release/notes.sh v1.0.0
# tag 与 VERSION 不一致或 CHANGELOG 缺节时脚本以非 0 退出
```

CI 的 `infra` 任务在每次 PR 上执行 `bash -n scripts/release/notes.sh` 与
`bash scripts/release/notes.sh "v$(cat VERSION)"`，发布 PR 的 VERSION/CHANGELOG 漂移在合并前就会
暴露，而不是等到打 tag。

## 4. 打 tag 与触发发布

以下步骤由**仓库所有者**在已合并的 main 上执行（AI 代理不执行）：

```bash
git switch main
git pull --ff-only
git log -1 --oneline                      # 确认是发布 PR 的合并提交
git tag -a v1.0.0 -m "AegisFlow v1.0.0"   # 注释 tag，v 前缀必须与 VERSION 匹配
git push origin v1.0.0                    # push tag 即触发 Release workflow
```

[`.github/workflows/release.yml`](.github/workflows/release.yml) 在 push `v*` tag 时运行：

- 校验 tag 格式、`VERSION` 与 tag 一致、CHANGELOG 有非空版本节（`scripts/release/notes.sh`）；
- 用与 CI 相同的 Go/Node 版本交叉编译 `linux/amd64`、`linux/arm64`、`windows/amd64` 的
  `aegisflow-server-*`、`aegisflow-tenant-*`、`aegisflow-artifact-gc-*`（`CGO_ENABLED=0`，与
  生产镜像一致），并构建前端 `npm run build` 打包 `aegisflow-web-<版本>.zip`；
- 用 release notes 校验发布身份（linux-amd64 二进制执行 `-version` 必须报告 tag 版本与**tag 提交**）；
- 生成 `SHA256SUMS`；
- 用 `gh release create --draft --verify-tag` 创建**草稿** GitHub Release 并上传全部产物。
  该命令只为**已存在**的 tag 创建草稿；workflow **不会**发布 Release、不会创建/移动/推送 tag、
  不发布容器镜像或任何 package manifest。

可选的 `workflow_dispatch` 输入 `version` 仅用于 tag 已存在但草稿构建失败的补跑，规则是：

- **tag 必须已存在于远端**：workflow 先校验 `refs/tags/<version>`，不存在立即失败，绝不会在
  创建草稿时隐式生成 tag；`gh release create --verify-tag` 再做一道远端校验。
- **构建的是 tag 提交，不是所选 ref**：dispatch 页面选择的分支只决定运行哪份 workflow 定义；
  workflow 在构建前执行 `git checkout --detach refs/tags/<version>^{commit}` 并断言 `HEAD`
  等于该提交，随后 `VERSION`/`CHANGELOG.md` 校验、交叉编译、`COMMIT` 注入与 `-version` 冒烟
  全部基于 tag 树。即使所选分支已前进，产物与 `-version` 报告仍属于 tag。
- 正常发布始终以 push tag 为准；首次发布不要用 dispatch 代替 push tag。

## 5. 校验产物（发布前必做）

在 Actions 的 release run 完成后、点击 "Publish release" 之前，由仓库所有者核对：

1. **产物清单**：`aegisflow-server-{linux-amd64,linux-arm64,windows-amd64}[.exe]`、
   `aegisflow-tenant-*`、`aegisflow-artifact-gc-*`、`aegisflow-web-<版本>.zip`、`SHA256SUMS`。
2. **release 正文**与 CHANGELOG 对应版本节一致（workflow 从 CHANGELOG 提取；不一致说明 tag 与
   main 不匹配，应放弃该次发布而不是手工改正文）。
3. **下载并校验**（任一平台均可，示例为 Linux）：

   ```bash
   gh release download v1.0.0 --dir /tmp/aegisflow-release
   cd /tmp/aegisflow-release && sha256sum -c SHA256SUMS
   ./aegisflow-server-linux-amd64 -version
   # 期望：aegisflow-server 1.0.0 (commit <tag 提交 SHA>, built <UTC 时间>)
   ```

4. **部署后核对**：实例的 `GET /version`（如 `curl -fsS https://aegis.example.com/version`）
   返回同一组 `version`/`commit`/`date`；该端点只读、无认证，可直接用于发布后冒烟。生产同源
   TLS 入口样例 `deploy/nginx-tls.example.conf` 已把 `/version` 与 `/healthz`/`/readyz` 一起
   代理到 API（不能被 SPA 静态兜底）；若入口由其它网关提供，先确认 `/version` 返回 JSON 而不是
   `index.html`。
5. **草稿确认无误后**，仓库所有者在 GitHub Releases 页面点击 **Publish release**（这一步只能
   人工完成，任何人不得用脚本/API 代替所有者发布）。

## 6. 发布记录

- GitHub Release 的 tag、提交 SHA、产物 SHA256 与发布时间即为发布记录；RELEASING/CHANGELOG 不
  重复维护版本历史表。
- 重要版本（含迁移、HA/监控拓扑变化）应在发布后按 `deploy/README.md`「高可用拓扑」的故障演练
  清单在预发/演练环境执行一次，并把结论记录在内部运维报告（`reports/` 不入库）。

## 7. 回滚与失败处理

**草稿阶段失败（尚未 Publish）**：直接删除草稿 Release 与 Actions run，修复后重新推送**新**
tag；如果只是 workflow 配置问题且 tag 尚未对外发布，可在仓库所有者明确批准后删除远端 tag
（`git push origin :refs/tags/vX.Y.Z`）再重打——发布之后绝不移动 tag。

**已发布版本有缺陷**：

1. GitHub Releases 上把该版本标记为问题版本（草稿可删除；已发布版本保留可追溯性，正文补充
   说明），不要删除历史产物。
2. 应用侧回滚按 [`deploy/README.md`](deploy/README.md)「生产化运维（升级/回滚/备份/租户级
   迁移）」执行：**已应用迁移后不能只回退二进制**——旧二进制看到更高迁移版本会拒绝启动，
   回滚 = 恢复升级前备份 + 旧二进制；未应用新迁移时才可滚动替换旧产物。
3. 代码修复走新的 PR + **新的 PATCH tag**（例如 `v1.0.1`），重新按本流程发布；不得改写已发布
   tag 或在旧 tag 上重新构建覆盖产物。

## 8. 权限与边界

- 打 tag、push tag、Publish release 只能由仓库所有者执行；AI 代理只准备发布 PR 与发布正文。
- release workflow 的 `permissions` 仅 `contents: write`（创建草稿 release 必须），不申请
  `packages`/`id-token`，不推送镜像、不发布 manifest。
- release workflow **不创建、不移动、不推送 tag**：`push` 触发时只使用触发它的 tag；
  `workflow_dispatch` 要求 tag 已在远端存在（缺失即失败）并在构建前检出该 tag 提交；
  `gh release create --verify-tag` 拒绝为不存在的 tag 创建 release，因此不存在“创建草稿时
  由 GitHub 隐式补 tag”的路径。`--target` 回退已删除。
- 当前**未实现**：自动生成 changelog、容器镜像/多架构 manifest 发布、产物签名
  （cosign/SLSA attestation）、stable/nightly 双通道、预发布（`-rc`）版本。需要时先补设计再
  扩展本流程。
