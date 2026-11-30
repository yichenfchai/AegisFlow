# AegisFlow 生产化运维脚本

本目录提供备份/恢复、租户级导出/导入、schema 校验、GB 级负载生成与性能基准七个 PowerShell 脚本，用于真实生产与演练环境。它们**不进入 CI**：脚本需要真实 PostgreSQL 客户端与真实数据库（甚至生产只读账号），CI 无生产凭据，因此手工或运维流水线执行。

与业务代码无关：脚本只调用 `pg_dump` / `pg_restore` / `psql` 和服务已有的运维命令（`cmd/tenant`、`cmd/rekey`），不修改 schema、不写业务表（导入、负载生成与基准的 `ANALYZE` 除外；负载生成只写它自己创建的、带 `load-` 标记的合成行，且只写一次性库）。

## 脚本清单

| 脚本 | 用途 | 关键参数 | 退出码 |
| --- | --- | --- | --- |
| `backup-postgres.ps1` | 全库逻辑备份（custom 格式）+ SHA-256 sidecar + `pg_restore --list` 校验 | `-Database`（必填）、`-Host`、`-Port`、`-User`、`-OutputDir`、`-SkipVerify` | 0 成功；非 0 失败 |
| `restore-postgres.ps1` | 恢复整库备份到新/重建的数据库并校验 schema 与行数 | `-DumpFile`（必填）、`-TargetDatabase`（必填）、`-Host`、`-Port`、`-User`、`-Force` | 0 成功；非 0 失败 |
| `export-tenant.ps1` | 导出一个租户到 CSV + manifest + README | `-TenantSlug`（必填）、`-Database`（必填）、`-Host`、`-Port`、`-User`、`-OutputDir` | 0 成功；非 0 失败 |
| `import-tenant.ps1` | 单事务导入一个租户导出包 | `-TenantDir`（必填）、`-Database`（必填）、`-Host`、`-Port`、`-User`、`-Force`、`-AllowNewerSchema` | 0 成功；非 0 失败 |
| `verify-schema.ps1` | 只读、**版本感知**校验 schema：v19 基线（租户隔离列/外键/索引与行数摘要） + schema >= 24 时追加 v21–v24 新表/列/约束/索引 + schema >= 25 时追加 `project_repo_credentials.repo_url` | `-Database`（必填）、`-Host`、`-Port`、`-User`、`-ExpectedVersion` | 0 全部适用检查通过（v21–v24 已校验）；1 有失败项（含 `-ExpectedVersion` 高于检测版本）；2 仅校验 v19 基线（版本 19–23 或 `-ExpectedVersion < 24`；不是失败） |
| `generate-load.ps1` | 在一次性空业务库生成 GB 级合成负载数据（项目/构建/日志/审计/审查/扫描） | `-Database`（必填）、`-Host`、`-Port`、`-User`、`-Projects`、`-BuildsPerProject`、`-LogEventsPerBuild`、`-AuditEvents`、`-MessageBytes`、`-SkipAnalyze`、`-Force`、`-PsqlPath` | 0 成功；非 0 失败 |
| `benchmark.ps1` | 实测库/表/索引体积、备份、恢复+verify-schema、ANALYZE、代表性查询 EXPLAIN 基准、租户导出耗时与可选 API 延迟，输出 JSON + Markdown | `-Database`（必填）、`-OutputDir`、`-RunLabel`、`-SkipBackupRestore`、`-SkipTenantExport`、`-SkipQueryBench`、`-SkipServerBench`、`-SkipRestoreCleanup`、`-RestoreDatabase`、`-ServerExecutable`、`-ServerDatabaseUrl`、`-AdminUsername`、`-AdminPassword`、`-ServerPort`、`-ApiRequestCount` | 0 成功；非 0 失败 |

`ops-common.ps1` 为以上脚本共享的辅助函数（工具解析、psql 调用、租户表清单/清理语句、序列修复 SQL），不单独执行。`tenant-export-readme.md` 是导出包内 `README.md` 的模板（导出时复制，中文说明密钥绑定与恢复方式）。

## 前置条件

- **PowerShell**：Windows PowerShell 5.1 与 PowerShell 7（`pwsh`）均可；脚本只用 5.1 兼容语法。示例统一用 `powershell.exe -NoProfile -ExecutionPolicy Bypass -File`。
- **PostgreSQL 客户端**：需要 `pg_dump`、`pg_restore`、`psql`（版本与服务器主版本一致或更高）。解析顺序：
  1. 显式参数 `-PgDumpPath` / `-PgRestorePath` / `-PsqlPath`；
  2. 环境变量 `AEGIS_PG_DUMP_PATH` / `AEGIS_PG_RESTORE_PATH` / `AEGIS_PSQL_PATH`；
  3. 本机工具目录 `D:\AegisFlow-tools\pgsql\pgsql\bin\`；
  4. `PATH`。

  例如：`$env:AEGIS_PSQL_PATH = 'C:\Program Files\PostgreSQL\17\bin\psql.exe'`。
- **口令**：脚本**没有密码参数**，也从不把口令放到命令行或打印。认证完全交给 libpq：
  - 进程内 `$env:PGPASSWORD`（只影响当前 PowerShell 进程）；
  - `$env:PGPASSFILE` 或 `%APPDATA%\postgresql\pgpass.conf`；
  - peer/trust 连接（本地演练常见）。

  生产建议由密钥注入工具临时设置 `PGPASSWORD`，不要写进脚本、命令历史或工单。
- **主机/端口/用户**：默认 `-Host 127.0.0.1 -Port 5433 -User postgres`（本仓库本地演练环境）。生产显式传 `-Host`/`-Port`/`-User`。可用 `-SslMode require|verify-ca|verify-full` 开启 TLS（不传时沿用环境里的 `PGSSLMODE`）。
- **数据库权限**：备份账号至少对所有表有 `SELECT`（建议独立只读账号）；恢复/创建库需要 `CREATEDB`；租户导入需要目标库写权限与建临时表权限。`cmd/tenant`/`cmd/rekey` 复用 `AEGIS_DATABASE_URL`。
- **负载/基准数据库**：`generate-load.ps1` 只接受已完成迁移（schema 为当前发布版本，当前 v26）且已有 bootstrap 管理员的**一次性空业务库**（推荐 `aegis_load`）；`benchmark.ps1` 对该库做只读查询与 `ANALYZE`，并需要 `CREATEDB` 创建/删除 `aegis_bench_restore`。GB 级演练至少预留“数据库体积（约 1.5–2 GB）+ dump（约 0.6–1 GB）+ 恢复副本（与数据库同量级）+ 租户导出 CSV（与日志体积同量级）”的磁盘空间，并确认没有其他进程在写该库。
- **schema 版本**：租户导出/导入要求 **schema >= 23**（v21–v23 引入 5 张租户业务表；当前发布 v26），更旧的库必须先用当前 server 启动完成迁移；导入脚本本身不执行迁移。`verify-schema.ps1` 是版本感知的：v19 基线 + schema >= 24 时追加 v21–v24 结构 + schema >= 25 时追加 `repo_url`；版本 19–23（或 `-ExpectedVersion < 24`）只校验 v19 基线并明确提示 `[SKIP]`、以退出码 2 结束，`-ExpectedVersion` 高于检测版本则退出码 1（见第 5 节）。
- **密钥**：`secrets.ciphertext`、`deployment_targets.secret_cipher` 与 `project_repo_credentials.ciphertext` 由 `AEGIS_SECRET_KEY` 密封（轮换期还可能需要 `AEGIS_SECRET_KEY_PREVIOUS`）。备份/导出前确认密钥已单独备份，恢复/导入后使用同一密钥。

## 用法

所有示例都假定在仓库根目录执行，且已按上一节设置 `$env:PGPASSWORD`（或使用 trust/pgpass）。

### 1. 全库备份

```powershell
$env:PGPASSWORD = Get-Content C:\secrets\pg.txt
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/backup-postgres.ps1 `
  -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup -OutputDir D:\backups
```

- 产物：`<db>-<yyyyMMdd-HHmmss>.dump` 与同名 `.dump.sha256`（`<sha256>  <文件名>`，与 `sha256sum` 兼容）。
- 默认执行 `pg_restore --list` 校验：打印归档内表数、TOC 条目数、归档库名、dump 版本、大小、SHA-256 与耗时；校验失败退出码非 0。
- `-SkipVerify` 跳过读取校验（哈希仍会写），仅在已另有校验流程时使用。
- 归档包含用户密码哈希、会话/refresh 哈希、审计、密封凭据密文：**必须加密存储、异地保存、限制访问**，并按 RPO 设置保留策略。

### 2. 恢复整库

```powershell
# 恢复到全新库（目标库必须不存在）
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/restore-postgres.ps1 `
  -DumpFile D:\backups\aegisflow-20261128-231500.dump -TargetDatabase aegisflow_restore_drill

# 仅用于可丢弃的演练库：-Force 会 DROP 并重建目标库
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/restore-postgres.ps1 `
  -DumpFile D:\backups\aegisflow-20261128-231500.dump -TargetDatabase aegisflow_restore_drill -Force
```

- 目标库已存在时**默认拒绝**；`-Force` 会先 `DROP DATABASE ... WITH (FORCE)` 再重建，等价于销毁目标库内容，绝不要指向在线生产库。
- dump 旁存在 `.sha256` 时先校验；不匹配或 sidecar 格式非法则**在触碰目标库之前**失败。
- `pg_restore` 使用 `--exit-on-error --single-transaction`：失败时不会留下半恢复结构（库可能已创建但为空）。
- 恢复后自动校验：`schema_migrations` 存在且从 1 连续；脚本先读取恢复库的 `schema_migrations` 最大版本，再打印 `schema version X`、所需表 N/N 齐全与关键表/治理数据行数摘要（含 `tenants`、`auth_users`、`projects`、`builds`、`deployment_targets`、`deployments`、`approvals`、`secrets`）。**恢复库的 schema 版本由 dump 决定**：恢复 v18 备份（回滚）是合法场景，版本低于 v19 时脚本打印 WARNING 提示（不阻塞、不按 v19 列检查），结构校验失败才退出码非 0。
- **恢复演练的密钥一致性校验不要用 `cmd/rekey` 单钥运行。** `cmd/rekey` 是部署凭据**轮换**工具，强制要求 `AEGIS_SECRET_KEY` 与 `AEGIS_SECRET_KEY_PREVIOUS` 同时存在且不同（单钥运行 `exit=1`，报 `rekey: AEGIS_SECRET_KEY_PREVIOUS is required`），它不是“备份恢复校验”命令。

**rekey：轮换用法与恢复库可解性冒烟（两者不同）**

1. **正式轮换（唯一支持的正式用法）**：新钥写入 `AEGIS_SECRET_KEY`、原当前钥移到 `AEGIS_SECRET_KEY_PREVIOUS` → 在 `backend` 目录跑默认 dry run 看 `scanned`/`reencrypted`/`failed` 统计 → `-apply` 重加密 → 再跑一次 dry run 确认 `reencrypted=0` → 移除 `AEGIS_SECRET_KEY_PREVIOUS`。

   ```powershell
   cd backend
   $env:AEGIS_DATABASE_URL = '<连接 URL>'
   $env:AEGIS_SECRET_KEY = '<新钥 base64 32B>'
   $env:AEGIS_SECRET_KEY_PREVIOUS = '<旧钥 base64 32B>'
   go run ./cmd/rekey          # dry run：确认 reencrypted 与预期一致且 failed=0
   go run ./cmd/rekey -apply   # 按行重加密（只改 deployment_targets.secret_cipher）
   go run ./cmd/rekey          # 再跑：reencrypted=0 表示轮换完成
   ```
2. **恢复/导入库的可解性冒烟（只读）**：只能做“轮换模拟”——`AEGIS_SECRET_KEY` 用**新随机钥**、`AEGIS_SECRET_KEY_PREVIOUS` 用**备份/导出时点的钥**，默认 dry run 要求 `failed=0`；`reencrypted>0` 说明备份期密钥能解开这些密文。**不要**对要保留基线的恢复库加 `-apply`（那会改变恢复库状态）。

   ```powershell
   # 只读冒烟：不要加 -apply
   $env:AEGIS_DATABASE_URL = '<恢复库 URL>'
   $env:AEGIS_SECRET_KEY = '<本次演练新生成的随机钥>'
   $env:AEGIS_SECRET_KEY_PREVIOUS = '<备份时点的当前钥>'
   go run ./cmd/rekey
   ```
3. **备份恢复后的密钥一致性**优先走应用路径：用恢复库启动临时实例，管理员登录并读取/探测依赖凭据的业务路径（例如部署目标「检查」会在内存中解密凭据并发起请求）；`secrets` 表按设计没有读取路径，只能通过密钥管理流程确认。不要为了“单钥校验”修改 `cmd/rekey`；预发演练与生产恢复都要保留备份时点的密钥（及轮换期旧钥），详见 [deploy/README.md](../../deploy/README.md) 的备份与恢复、密钥轮换章节。

### 3. 租户级导出

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/export-tenant.ps1 `
  -TenantSlug acme -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup -OutputDir D:\tenant-moves
```

- 按 `slug` 解析租户，在**单个 `REPEATABLE READ READ ONLY` 快照**中按外键安全顺序导出 **26 张表**：`tenants`（仅该行）→ `auth_users` → `auth_audit` → `projects` → `project_repo_credentials` → `project_build_stages` → `project_artifact_paths` → `project_cache_paths` → `builds` → `build_log_events` → `build_stages` → `build_artifacts` → `deployment_targets` → `reviews` → `review_external_results` → `review_notifications` → `deployments` → `deployment_events` → `approvals` → `approval_notifications` → `scans` → `security_events` → `knowledge_docs` → `secrets` → `project_policies` → `project_members`。
- 无独立 `tenant_id` 的表通过父行归属租户：`project_repo_credentials`/`project_build_stages`/`project_artifact_paths`/`project_cache_paths` 经 `projects`，`build_stages`/`build_artifacts` 经 `builds`，`build_log_events`/`deployment_events` 经各自父表，`project_members` 经项目归属（不导出会丢失私有项目成员）。
- **schema 版本**：导出要求源库 **schema >= 23**（v21–v23 引入 5 张新表；当前发布 v26）；更旧的库先由当前 server 启动完成迁移，否则脚本直接拒绝（不会生成静默缺表的导出包）。
- **产物文件不在导出包内**：只导出 `build_artifacts` 数据库行，`AEGIS_ARTIFACT_DIR` 下的产物文件需另行备份/同步；只恢复数据库行时产物下载返回 404。部署记录的产物关联快照（`deployments.artifact_*`）随行导出。构建缓存同理：只导出 `project_cache_paths` 配置行，`AEGIS_BUILD_CACHE_DIR` 下的缓存文件是可丢弃的加速数据，不必迁移（导入后首次构建会重建）。
- 刻意排除短期状态：`auth_sessions`、`auth_refresh_tokens`、`oidc_login_states`（迁移后用户重新登录）。
- 产物目录：

  ```text
  tenant-<slug>-<yyyyMMdd-HHmmss>/
    manifest.json          # 格式版本、schema 版本、租户信息、逐表行数/列顺序/SHA-256、生成时间、工具版本
    tenants.csv … project_members.csv
    README.md              # 导出包内说明：密钥绑定与恢复步骤
  ```

- 导出目录已存在时拒绝覆盖；中途失败会删除半成品目录。
- `secrets.ciphertext`、`deployment_targets.secret_cipher` 与 `project_repo_credentials.ciphertext` 是**密文**，不是明文；仓库凭据还带 v25 `repo_url`（凭据保存时的项目仓库地址，worker 只在构建快照 URL 与之一致时使用）；`auth_users.password_hash` 是 bcrypt 哈希，不含明文口令、令牌或 Cookie。导出包泄漏等价于数据库泄漏。
- 如果需要在迁移切换时得到"安静"快照（避免导出瞬间仍有部署/审批写入），请安排停写窗口；普通导出本身是快照一致的。

### 4. 租户级导入

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/import-tenant.ps1 `
  -TenantDir D:\tenant-moves\tenant-acme-20261128-231500 -Database aegisflow_drill `
  -Host db.internal -Port 5432 -User aegis_backup

# 目标库已有同 slug/同 id 租户、确认要替换时（只替换该租户，其他租户不动）：
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/import-tenant.ps1 `
  -TenantDir D:\tenant-moves\tenant-acme-20261128-231500 -Database aegisflow_drill -Force

# 目标 schema 比导出包新（确认新增迁移是加法）时：
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/import-tenant.ps1 `
  -TenantDir D:\tenant-moves\tenant-acme-20261128-231500 -Database aegisflow_drill -AllowNewerSchema

# 全新迁移库 + 默认租户导出包：首次导入默认租户必须 -Force（只替换该租户）
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/import-tenant.ps1 `
  -TenantDir D:\tenant-moves\tenant-default-20261128-231500 -Database aegisflow_drill -Force
```

> **全新迁移库首次导入默认租户必须 `-Force`。** 目标库由 server 启动完成 v19 迁移后会 seed 同 id/slug 的默认租户（`tenant_default_0000000000000001` / `default`）和 bootstrap 管理员；默认租户导出包携带同一 id/slug，脚本按设计默认拒绝覆盖。因此把**默认租户**导回全新库时，首次导入必须显式 `-Force`：
>
> - **语义**：在同一个导入事务内删除并重建**该租户**的数据（子表优先，最后删 `tenants` 行；外键 RESTRICT 兜底），其他租户完全不动；失败整体回滚。
> - **后果**：目标库该租户迁移后临时创建的数据（包括 seed 的 bootstrap 管理员、其会话/审计）会被导出包内容替换；导入后以导出包中的管理员/凭据为准。导入前确认目标库可丢弃该租户的现有数据。
> - **不需要 `-Force` 的情况**：导入其他（非默认）租户，且目标库没有同 slug/同 id 冲突；或目标库本就没有该租户。
>
> 常见错误信息：`target database '...' already contains tenant 'default' (id tenant_default_0000000000000001); refusing to import without -Force`（见「故障排查」）。

校验与安全语义：

1. 读取 `manifest.json`：格式/格式版本、租户 id/slug、**26 张表**清单、列顺序、逐文件 SHA-256 与表头均必须在写入前通过；清单缺表（例如旧脚本导出的 20 表包）直接拒绝，不会静默漏数据。
2. 目标库 `schema_migrations` 必须 **>= 导出包 schemaVersion**；更高时要求显式 `-AllowNewerSchema`（先确认新迁移是加法）。把 **pre-v25 导出包**（`project_repo_credentials` 无 `repo_url` 列）导入 v25+ 目标库时，导入事务会执行与 v25 迁移相同的回填 `repo_url = projects.repo_url`，避免凭据绑定为空导致构建 fail-closed；manifest 早于 v23 的旧包（只有 20 张 v19 表）仍会被拒绝。
3. 目标库已有同 slug（或同 tenant id）租户时默认拒绝；`-Force` 在**同一事务**内先删除该租户的全部数据再导入，绝不隐式覆盖其他租户。删除顺序为子表优先且覆盖 v21–v26 新表：`deployments` → `build_artifacts`/`build_stages`/`build_log_events` → `builds` → `project_artifact_paths`/`project_build_stages`/`project_repo_credentials` → `projects` → `tenants`（先删 `deployments` 避免 `artifact_id` 外键，最后删 `tenants` 由外键 RESTRICT 兜底）。全新迁移库导入默认租户即属此类（seed 默认租户已存在），首次必须 `-Force`，见上文说明。
4. 全部 `\copy`、序列修复与行数校验在**一个事务**内：任一行数/表头/schema 不匹配即整体回滚，目标库保持原样。序列修复只针对 `build_log_events`/`deployment_events` 两张 identity 表；v21–v26 新表使用应用生成的 text 主键（`build_artifacts.id`）或复合主键，无需序列修复。
5. 导入完成后逐表打印行数并与 manifest 比对；失败则数据库无变化。
6. 目标库必须已经迁移且 `AEGIS_DEFAULT_TENANT_SLUG` 指向的租户仍存在（服务器启动会校验默认租户，导入不会自动创建）。
7. **产物文件不随导出包迁移**：只导入 `build_artifacts` 行，`AEGIS_ARTIFACT_DIR` 下的文件需单独恢复，否则下载 404；部署记录的产物快照随行导入。

### 5. schema 校验

```powershell
# 当前发布 schema v26：完整校验 v19 基线 + v21-v24 + v25 + v26（112 项）
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/verify-schema.ps1 `
  -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup -ExpectedVersion 26

# 恢复演练/巡检也可以省略 -ExpectedVersion：校验数据库自身版本应具备的结构
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/verify-schema.ps1 `
  -Database aegisflow -Host db.internal -Port 5432 -User aegis_backup
```

只读检查并以 `[PASS]`/`[FAIL]` 输出（**版本感知**）：

- **v19 基线（schema >= 19）**：
  - `schema_migrations` 存在、版本从 1 连续、可选 `-ExpectedVersion` 匹配；
  - `tenants` 存在且至少一行（并打印各租户 slug/status/用户数）；
  - 24 张 schema-v19 表齐全；
  - 14 张业务表的 `tenant_id` 为 `NOT NULL text` 且有指向 `tenants(id)` 的外键；`auth_users`/`auth_sessions`/`auth_audit` 同样 NOT NULL 外键，`oidc_login_states` 为可空外键；
  - 5 个代表性唯一索引存在且唯一（如 `projects_tenant_name_lower_idx`、`secrets_tenant_name_key`）；
  - 全部表行数摘要。
- **schema >= 24 追加 v21–v24 结构**：5 张新表（`project_repo_credentials`/`project_build_stages`/`build_stages`/`project_artifact_paths`/`build_artifacts`）存在、关键列类型/可空性、主键与 UNIQUE、`ON DELETE CASCADE` 外键、`build_stages.status` 与 `project_repo_credentials.kind` 的 CHECK；`deployments` 的 5 个 `artifact_*` 列、`artifact_id` 外键 `ON DELETE SET NULL`、`build_artifacts_build_idx` 与部分索引 `deployments_artifact_idx`；行数摘要同时包含 5 张新表。
- **schema >= 25 追加 v25 结构**：`project_repo_credentials.repo_url` 为 `NOT NULL text`。
- **schema >= 26 追加 v26 结构**：`project_cache_paths` 表存在，`project_id`/`path` 为 `NOT NULL text`、`position` 为 `NOT NULL integer`，主键 `(project_id, position)`，项目外键 `ON DELETE CASCADE`；行数摘要同时包含该表。

任何 `[FAIL]` 都会汇总并以非 0 退出。适合在迁移后、恢复后、导入后以及日常巡检中运行。带 `-ExpectedVersion 26` 时 v26 库共 **112 项**（48 项 v19 基线 + 58 项 v21–v24 + 1 项 v25 + 5 项 v26）。

**版本感知与退出码（当前发布 v26）**：

| 检测/期望版本 | 结构检查范围 | 退出码 |
| --- | --- | --- |
| >= 26 | v19 基线 + v21–v24 + v25 + v26（**完整**，升级校验门用这个） | 0 全 PASS；1 有失败 |
| 25 | v19 基线 + v21–v24 + v25；明确提示 v26 检查已跳过 | 0 全 PASS；1 有失败 |
| 24 | v19 基线 + v21–v24；明确提示 v25/v26 检查已跳过 | 0 全 PASS；1 有失败 |
| 19–23 | **仅 v19 基线**，输出 `[SKIP] verified schema version N is below v24 ... v21-v26 tables/columns were NOT verified` | 2（仅部分校验，不是数据库故障） |
| < 19 | 仅 `[SKIP] verify-schema supports schema >= 19; ...`，v18 基线用下面的 psql 检查 | 2 |
| `-ExpectedVersion` > 检测版本 | 版本门禁检查 FAIL（`older than the requested -ExpectedVersion N`） | 1 |
| `-ExpectedVersion < 24`（数据库 >= 24） | 跳过 v21–v24/v25 检查；版本不匹配同时 FAIL（`schema version is N (expected M)`） | 1 |

因此升级/恢复后的校验门必须用 `-ExpectedVersion 26` 并确认退出码 0；v19–v23 库上脚本会明确说明只校验了 v19 基线，**不会**再虚假宣称当前版本通过。脚本头注释与 `-ExpectedVersion` 参数说明包含同样的语义。

**v18 基线检查（升级前记录，使用 psql）**：

```powershell
$env:PGPASSWORD = Get-Content C:\secrets\pg.txt
$psql = 'D:\AegisFlow-tools\pgsql\pgsql\bin\psql.exe'   # 或 PATH/安装位置中的 psql
& $psql -X -w -h db.internal -p 5432 -U aegis_backup -d aegisflow `
  -c "SELECT COALESCE(MAX(version),0) AS schema_max, COUNT(*) AS migrations FROM schema_migrations" `
  -c "SELECT id, slug, name, status FROM tenants ORDER BY slug" `
  -c "SELECT table_name FROM information_schema.columns WHERE table_schema = 'public' AND column_name = 'tenant_id' AND table_name IN ('projects','builds','deployment_targets','deployments','approvals','approval_notifications','reviews','review_external_results','review_notifications','scans','security_events','knowledge_docs','secrets','project_policies') ORDER BY table_name" `
  -c "SELECT 'tenants' AS table_name, count(*) FROM tenants UNION ALL SELECT 'auth_users', count(*) FROM auth_users UNION ALL SELECT 'projects', count(*) FROM projects UNION ALL SELECT 'builds', count(*) FROM builds UNION ALL SELECT 'deployments', count(*) FROM deployments"
```

预期（v18 = 多租户 F1 基线）：

- `schema_max=18, migrations=18`（连续 1..18）；
- `tenants` 至少一行，默认租户为 `tenant_default_0000000000000001 / default / active`；
- 第三条查询**返回 0 行**：14 张业务表还没有 `tenant_id`（v18 只有 `auth_users`/`auth_sessions`/`auth_audit`/`oidc_login_states` 4 张 auth 表有该列）；
- 最后一条行数摘要是升级前基线，升级到 v19 后用同一命令对比（业务表行数应不变）。

升级到 v19 后，第三条查询应返回 14 行，且可用 psql 复核 14 张表的 `tenant_id` 全部非空并回填到默认租户（例如 `SELECT count(*) FROM projects WHERE tenant_id IS NULL` 应为 0）。恢复 v18 备份（回滚）后同样用本节 psql 基线检查，`verify-schema` 会 `[SKIP]`/exit 2，属预期。

## 负载生成与性能基准（批次 G4）

这两节面向“上线前用接近生产规模的数据演练容量/RTO/查询延迟”。脚本只操作**一次性演练库**：`generate-load.ps1` 写入合成业务数据，`benchmark.ps1` 只读目标库（`ANALYZE` 与可选 API 登录会写统计/会话/审计），并在测量完成后自行清理 dump、导出目录与恢复库。

### 6. GB 级负载数据生成（generate-load.ps1）

**目标库要求（脚本会拒绝不满足的库）**：

1. 先由**同版本 server** 启动一次完成迁移（当前 schema v26），并创建 bootstrap 管理员（`AEGIS_BOOTSTRAP_USERNAME`/`AEGIS_BOOTSTRAP_PASSWORD`，见 [backend/README.md](../../backend/README.md)）；生成的数据用该管理员的 `id`/`tenant_id` 作为 owner 与租户。
2. 业务表必须为空（projects/builds/build_log_events/auth_audit/deployments/approvals/reviews/scans/... 共 16 张表，脚本逐表计数）；非空默认拒绝。
3. 库名：`postgres`/`template0`/`template1`/`aegis_test`/`aegis_e2e`/`aegisflow` 一律拒绝；其他名称必须带 `aegis_load` 前缀，否则需要显式 `-Force`。

**安全语义**：`-Force` 不是“清空目标库”，它只删除带本脚本标记的行（`load-project-*`、`load-build-*`、`load-audit-*`、`load-review-*`、`load-scan-*`），删除后若仍有其他业务行会再次失败并提示换干净库，因此不会清空一个不在预期内的数据库。**不要**对任何生产库或共享测试库执行本脚本。

**参数**（默认值按“GB 级、约 1.5–2 GB 目标”校准）：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-Database` | 必填 | 一次性目标库名（推荐 `aegis_load`） |
| `-Host` / `-Port` / `-User` | `127.0.0.1` / `5433` / `postgres` | 连接参数；口令仍走 PGPASSWORD/pgpass/trust，无口令参数 |
| `-Projects` | 20 | 项目数（名称/ID 为 `load-project-NNNN`） |
| `-BuildsPerProject` | 500 | 每项目构建数（状态/时间按最近约 90 天分布，**不生成 queued 构建**：server 启动会真的执行 queued 构建的命令） |
| `-LogEventsPerBuild` | 200 | 每构建日志事件数（identity id，消息以 `load-<n>` 开头、定长 `-MessageBytes` 字节的 md5 伪随机文本） |
| `-AuditEvents` | 200000 | 审计行数（混合动作/操作人、最近约 139 天；上限 100 万） |
| `-MessageBytes` | 1024 | 单条日志字节数，**体积主开关**；本次 1.5–2 GB 实测用 560 |
| `-ReviewsPerProject` / `-ScansPerProject` | 20 / 20 | 让全局审查/扫描列表基准有数据（数据量很小） |
| `-SkipAnalyze` | 关 | 跳过最后的全库 `ANALYZE` |
| `-Force` | 关 | 允许先删除本脚本上一次生成的带标记数据再重建 |

**体积校准（2026-11-29 本机实测）**：默认 20 项目 × 500 构建 × 200 事件 × 560 B + 20 万审计 = 2,000,000 条日志 ≈ **1558 MB / 221 万业务行**；生成总耗时 **77.2 s**（日志阶段 69.5 s、28,777 行/s；审计 3.5 s；`ANALYZE` 3.5 s）。按 200 MB 试跑（4 项目 × 500 构建 × 100 事件，265 MB，生成 9.3 s）的单行开销外推，`-MessageBytes 1024` 的同一形状约 2.4–2.6 GB（未全量实测）。**先小后大**：先跑一次 ~200 MB 确认脚本与目标库正常，再按目标体积选择 `-MessageBytes`/计数。

**行为**：全部通过 psql `generate_series` 批量插入，每个事务最多 5 万行、逐块提交；会话内 `SET synchronous_commit = off` 并在结束前恢复；最后 `ANALYZE`（除非 `-SkipAnalyze`）；打印各业务表行数、表/索引大小、`pg_database_size` 与各阶段耗时。

```powershell
# 1) 一次性库 + 一次 server 启动完成迁移与 bootstrap admin（略，见上文）
# 2) 生成 1.5-2 GB 负载数据
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/generate-load.ps1 `
  -Database aegis_load -Projects 20 -BuildsPerProject 500 -LogEventsPerBuild 200 `
  -AuditEvents 200000 -MessageBytes 560
# 3) 复用/重建同一个一次性库：-Force 只清理本脚本标记的行
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/generate-load.ps1 -Database aegis_load -Force
```

> **server 与负载库的交互**：不要用 server 长期指向负载库。API 基准会短暂启动 server，它在启动时会把遗留 `running` 构建标记 `interrupted`（正常重启恢复、无命令执行），并可能领取 queued 构建；脚本不生成 queued 构建正是为了避免执行任何真实命令。

### 7. 性能基准（benchmark.ps1）

对目标库测量并输出 **JSON + Markdown** 结构化结果（控制台同时打印摘要）：

| 阶段 | 测量内容 |
| --- | --- |
| a | `pg_database_size`、全部用户表 `pg_total_relation_size`（heap/index 拆分）、Top 表；PostgreSQL 版本/关键参数、OS/CPU/内存/磁盘、pg 工具版本 |
| b | 调用 `backup-postgres.ps1` 做全库备份：总耗时、dump 体积、SHA-256、`pg_restore --list` 归档校验（表数/TOC） |
| c | 调用 `restore-postgres.ps1` 恢复到 `aegis_bench_restore` 并计时，随后单独计时 `verify-schema.ps1`（默认删除恢复库） |
| d | 全库 `ANALYZE` 耗时 |
| e | 17 项代表性查询，每项重复 5 次，记录 min/median/max 与规划耗时；每项输出 `EXPLAIN (ANALYZE, BUFFERS)` 全文到 `explain/<query>.txt`。SQL 与后端一致（项目列表计数/分页、构建列表计数/分页/按项目/详情/按状态/状态计数、构建日志游标页/尾页/日志计数、审计动作+操作人+日期筛选计数/分页、全局审查/扫描列表） |
| f | 调用 `export-tenant.ps1` 导出默认租户：总耗时、目录体积、文件数、manifest 行数/逐表体积（默认删除导出目录） |
| g | 可选：用 `-ServerExecutable` 启动 server（默认端口 18090）对负载库，登录 bootstrap 管理员，对 `GET /api/v1/projects`、`/builds`、`/audit` 各发 `-ApiRequestCount`（默认 20）次，记录 min/median/p50/p95/max 与启动/登录耗时 |

**参数**：`-Database`（必填）、`-Host`/`-Port`/`-User`、`-OutputDir`（默认 `D:\AegisFlow-tools\logs`）、`-RunLabel`（默认 `g4`，运行目录为 `<OutputDir>\<RunLabel>-<Database>-<时间戳>`）、`-RestoreDatabase`（默认 `aegis_bench_restore`）、`-TenantSlug`（默认 `default`）、`-QueryRepetitions`（默认 5）、`-SkipBackupRestore`/`-SkipTenantExport`/`-SkipQueryBench`/`-SkipServerBench`（分阶段跳过）、`-SkipRestoreCleanup`/`-SkipBackupCleanup`/`-SkipTenantExportCleanup`（保留产物）、`-ServerExecutable`/`-ServerDatabaseUrl`/`-RedisURL`/`-AdminUsername`/`-AdminPassword`/`-ServerPort`/`-ApiRequestCount`（API 阶段）。调试时可以组合 `-SkipBackupRestore -SkipTenantExport -SkipQueryBench` 只跑 API 阶段。

```powershell
$env:PGPASSWORD = Get-Content C:\secrets\pg.txt
# 2) 跑全流程（含可选 API 延迟；-AdminPassword 传一次性负载库的 bootstrap 管理员口令）
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/benchmark.ps1 `
  -Database aegis_load -OutputDir D:\AegisFlow-tools\logs -RunLabel g4 `
  -ServerExecutable D:\AegisFlow-tools\run\aegisflow-server.exe `
  -AdminUsername loadadmin -AdminPassword '<一次性口令>'
# 3) 结果
#    D:\AegisFlow-tools\logs\g4-aegis_load-<时间戳>\benchmark-results.json
#    D:\AegisFlow-tools\logs\g4-aegis_load-<时间戳>\benchmark-results.md
#    ...\explain\*.txt  ...\logs\*.log
```

**本机实测参考（2026-11-29，1.52 GB 库）**：全流程 **85.4 s**；备份 40.4 s（dump 623.63 MiB、SHA-256 已记录、归档 24 表/165 TOC）、恢复 23.24 s + verify-schema 48/48 PASS 2.03 s、`ANALYZE` 2.90 s、租户导出 9.10 s（1.17 GiB、22 文件、221 万行）、查询中位耗时 0.02–5.3 ms、API p50 `/projects` 1.53 ms、`/builds` 3.52 ms、`/audit` 39.78 ms（默认无筛选的审计列表，被全量 `COUNT(*)` 主导）。逐项数字、EXPLAIN 观察与容量建议见 [deploy/README.md](../../deploy/README.md) 的「容量与性能基线（2026-11-29 实测）」。以上为当时 main（schema v20）的历史测量；当前发布 schema 为 v25，租户导出为 25 张表，`verify-schema -ExpectedVersion 26` 在 v25 库上校验 112 项。

**安全与清理**：

- 基准只应指向**一次性负载库**：它会创建/删除 `aegis_bench_restore`、对目标库 `ANALYZE`、导出默认租户、启动 server 并登录写会话/审计；**不要**对生产库运行。
- 口令不打印、不进结果 JSON；`-AdminPassword` 只用于一次性库的 bootstrap 管理员。服务端/子脚本日志只写库名、耗时、体积与哈希。
- 默认清理：恢复库验证后 DROP、dump 与租户导出目录测量后删除；结果 JSON/Markdown、`explain/`、`logs/` 保留。需要留存 dump 或导出包时加 `-SkipBackupCleanup` / `-SkipTenantExportCleanup` / `-SkipRestoreCleanup`，并注意 dump 与导出包按敏感数据管理（含密码哈希、审计与密文凭据）。
- 收尾：`DROP DATABASE aegis_load;`（及任何 `aegis_bench_restore` 残留），删除临时备份/导出目录，确认演练库集合恢复原状、没有残留 server 进程占用 18090。

### 负载/基准演练顺序（建议）

1. 建一次性库并启动一次当前版本 server：确认 `schema_migrations` 到 v26、bootstrap 管理员存在，然后停止进程。
2. 小规模试跑（约 200 MB）验证脚本、磁盘与清理逻辑；`-Force` 复用同一库。
3. 按目标体积生成（本批 20×500×200×560 B ≈ 1.52 GB，77 s）。
4. 跑 `benchmark.ps1` 全流程（本机 85 s），检查 `benchmark-results.md/json`、`explain/` 与日志。
5. 记录数字到内部报告（`reports/` 不入库），清理一次性库/备份/导出目录。

## 演练执行顺序（建议，覆盖 v18→v19 全停窗口与当前 v19→v26 纯加法升级）

> **v18→v19 必须是全停窗口，不能滚动升级。** v19 迁移给 14 张业务表新增 `tenant_id NOT NULL` 并回填收紧：旧 v18 代码的 INSERT 不写该列，迁移完成后仍运行的旧副本写入会失败；旧二进制看到 schema 19 会拒绝启动（`unsupported schema migration version 19`，exit 1）。因此 v18→v19 升级与回滚演练都按“全停”设计，不要演练“先起新副本/逐副本滚动”。
>
> **当前发布 schema 为 v26。** v19→v20 … v25→v26 是纯加法链，代码层面可逐副本替换，但迁移启动时 `dbmigrate.Apply` 在**同一事务**内应用全部待执行版本并持锁到提交（`deployments` ACCESS EXCLUSIVE、`projects`/`builds` SHARE ROW EXCLUSIVE；非并发索引 1M 行实测约 375 ms，见 [deploy/README.md](../../deploy/README.md) 的「迁移锁窗口」）。演练时按目标库 `deployments` 行数评估窗口、确认无长事务，迁移窗口内不要重启旧副本（账本更高会拒绝启动，实测 exit 1）；已应用迁移后回滚只能恢复备份 + 旧二进制，没有「只回退代码」。

1. 记录版本与配置：`cmd/tenant list`、`SELECT max(version) FROM schema_migrations`、`AEGIS_SECRET_KEY` 指纹（只记录哈希前的标识，不要记录密钥本身）；v18 基线另用第 5 节 psql 检查记录（14 张业务表 `tenant_id` 应返回 0 行）。
2. 全库备份并保留 `.sha256`；`backup-postgres.ps1` 输出中的 SHA-256 写入演练记录，`pg_restore --list` 校验失败不得继续。
3. **升级演练（隔离库/预发）**：网关摘流 → 若从 v18 起跳（含 v19 全停变更）先停掉**全部**旧副本与 worker（确认无旧进程在写库）→ 起**单个**目标版本（当前 v26）实例完成迁移并等 `/readyz` 200 → `verify-schema.ps1 -ExpectedVersion 26`（112 项全 PASS、退出码 0；若演练库低于 v24 会退出码 2，只代表 v19 基线通过，不能当作当前版本校验门）→ 冒烟（`/healthz`、管理员/租户登录、列表、跨租户 404）→ 再起其余副本恢复流量。v19→v25 可逐副本替换，但迁移启动时同一事务持锁（大表安排低峰/维护窗口），迁移窗口内不要重启旧副本；v18→v19 **不要**先起新副本或逐副本滚动。
4. **回滚演练（v18→v19 同样全停）**：停全部副本 → `restore-postgres.ps1` 把升级前 dump 恢复到新库（脚本会打印恢复库的 `schema version X / 表数 N/N / 行数摘要`；恢复 v18 dump 时会提示版本低于 v19 并继续，属合法回滚路径）→ 用旧 v18 二进制指向恢复库完成 `/readyz` + 登录 + 项目列表冒烟。恢复库是 v18 时 `verify-schema` 会 `[SKIP]`/exit 2，用第 5 节 psql 基线检查代替，不要当成失败。**没有「只回退代码」**：旧二进制看到更高账本会 exit 1，运行中的旧副本可继续服务但不得重启。
5. 密文可解性冒烟：按第 2 节“rekey：轮换用法与恢复库可解性冒烟”做**轮换模拟**（新随机钥当 `AEGIS_SECRET_KEY`、备份时点钥当 `AEGIS_SECRET_KEY_PREVIOUS`），默认 dry run 要求 `failed=0`；不要单钥跑 `cmd/rekey`，也不要对恢复库加 `-apply`。
6. 租户迁移演练：`export-tenant.ps1`（当前 26 张表 + manifest）→ 在另一个已迁移到 v26（或 >= 导出版本）的临时库 `import-tenant.ps1`（**默认租户首次导入必须 `-Force`**，见第 4 节）→ `verify-schema.ps1 -ExpectedVersion 26`（112 项全 PASS）→ 逐表行数/关键数据与源库比对（必须覆盖 v21–v26 新表：凭据密文字节与 `repo_url`、阶段 position/status、产物行、部署产物快照）→ 临时实例按 `tenantSlug` 登录该租户验证。
7. 记录：时间、版本、备份哈希、恢复/导入行数、校验结果、RTO/RPO 实测、负责人；模板见 [deploy/README.md](../../deploy/README.md) 的「生产化运维」章节。
8. 清理临时库/实例与本地导出目录，确认未改动生产库。

## 安全注意事项

- **备份/导出即敏感数据**：dump 与租户导出包包含用户 bcrypt 密码哈希、审计、会话/refresh 哈希（整库备份）、以及 `AEGIS_SECRET_KEY` 密封的凭据密文。必须加密存储、最小权限访问、按保留策略销毁；不要把文件放进仓库、CI artifact、工单或聊天。
- **不要在日志中打印秘密**：脚本只打印库名/host/port、行数、文件大小、dump 文件哈希；不打印 `PGPASSWORD`、密钥、密文或用户哈希。排障时也不要手工 `SELECT ciphertext` 贴到工单。
- **恢复目标隔离**：`restore-postgres.ps1` 默认拒绝覆盖已存在库；`-Force` 仅用于可丢弃演练库。恢复出的库在验证前不要接入生产流量；恢复到生产必须按变更窗口停写、切连接串并保留回滚备份。
- **租户导入的破坏性**：`import-tenant.ps1 -Force` 会删除目标库中同 slug/同 id 租户的数据（同一事务内，失败回滚）。对生产执行前先确认目标库、备份目标库、并确认没有其他租户数据被误删。
- **密钥绑定**：备份/导出包只有在持有对应 `AEGIS_SECRET_KEY` 时才完整；密钥与备份必须分开保存，二者同时泄漏等价于凭据泄漏。轮换期间保留 `AEGIS_SECRET_KEY_PREVIOUS`，直到 `cmd/rekey` 轮换完成（再次 dry run 为 `reencrypted=0`）才可移除；不要用单钥 `cmd/rekey` 校验恢复库（见第 2 节）。
- **连接安全**：生产显式 `-SslMode verify-full` 并配置 `PGSSLROOTCERT`；不要把 `sslmode=disable` 用于生产。脚本使用 `-w`（从不交互式询问口令），口令缺失会直接失败而不是挂起。
- **文件路径**：脚本用 psql `\copy` 写文件，导出/备份目录不要放在 Web 根目录、共享盘或同步目录；Windows 上路径中的单引号会被正确转义，但请保持路径简洁。

## 产物与 .gitignore

仓库根 `.gitignore` 已忽略运维产物，避免误提交：

```text
*.dump
*.dump.sha256
tenant-*-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]-[0-9][0-9][0-9][0-9][0-9][0-9]/
```

即便如此，也请把 `-OutputDir` 指向仓库外（例如 `D:\backups`、`D:\tenant-moves`）。备份/导出产物永不入库。

## 故障排查

| 现象 | 处理 |
| --- | --- |
| `pg_dump/psql/pg_restore not found` | 安装 PostgreSQL 客户端，或设置 `AEGIS_*_PATH`，或传 `-PgDumpPath`/`-PsqlPath`/`-PgRestorePath`。 |
| `psql exited with code 2` 且提示 `fe_sendauth: no password supplied` | 当前进程没有 `PGPASSWORD`/pgpass 且服务器要求口令；设置后重试（脚本不会提示输入）。 |
| `database ... is at schema version X; tenant export requires version 23 or newer` | 租户导出要求 schema >= 23（当前发布 v26）；先用当前 server 启动目标库完成迁移；不要用脚本手工改 `schema_migrations`。 |
| `target database ... already exists; refusing ... without -Force` | 换一个新库名做演练；只有确认目标可丢弃时才用 `-Force`。 |
| `target database ... already contains tenant ...` | 目标库已有同 slug/同 id 租户；确认要替换时用 `-Force`，否则先清理目标或换库。**全新迁移库的 seed 默认租户是常见情况**：首次导入默认租户必须 `-Force`（只替换该租户），见第 4 节。 |
| `[SKIP] verify-schema supports schema >= 19; ...`（退出码 2） | 检测版本或 `-ExpectedVersion` 低于 v19（例如升级前 v18 基线）；这不是失败。用第 5 节 psql 基线检查；升级后再运行 `verify-schema -ExpectedVersion 26`。 |
| `[SKIP] verified schema version N is below v24: ...`（退出码 2） | 数据库只到 v19–v23（或 `-ExpectedVersion < 24`）：只校验了 v19 基线，v21–v26 结构**未校验**。这不是当前发布版本的校验门；升级到 v26 后重跑 `-ExpectedVersion 26`。 |
| `database schema version is N, older than the requested -ExpectedVersion M`（退出码 1） | 数据库未迁移到期望版本：先由当前 server 启动完成迁移再重试；`-ExpectedVersion` 表示必须精确达到的版本。 |
| `manifest schemaVersion N is older than v23` / `manifest.json is incomplete; missing tables: ...` | 导出包由旧脚本生成或缺表（旧脚本只导 20 张 v19 表，会漏 v21+ 数据）；用当前 `export-tenant.ps1` 从已迁移源库重新导出，不要导入旧包。 |
| `SHA-256 mismatch` | 备份/导出包损坏或被修改；不要继续恢复/导入，回到备份源重新获取。 |
| `generate-load.ps1` 报 `already contains business rows (...)` | 目标库不是空业务库；换一个全新迁移库；确认该库可丢弃后加 `-Force`（只删除本脚本 `load-` 标记的行，仍有其他业务行会再次失败）。 |
| `generate-load.ps1` 报 `no administrator account exists` | 先启动一次同版本 server 完成迁移与 bootstrap 管理员（`AEGIS_BOOTSTRAP_USERNAME`/`AEGIS_BOOTSTRAP_PASSWORD`），再重试。 |
| `benchmark.ps1` 报 `backup-postgres.ps1 exited with code ...` / `restore-postgres.ps1 exited ...` | 查看本次运行目录 `logs\backup.log`、`logs\restore.log`（及同名 `.stderr`）；默认会删除 dump/导出目录，排障可加 `-SkipBackupCleanup`/`-SkipTenantExportCleanup` 保留。 |
| `benchmark.ps1` 报 `server did not answer /readyz` | 端口（默认 18090）被占用，或 `-ServerExecutable`/数据库 URL/Redis URL 不正确；换 `-ServerPort` 并检查 `logs\server.log`。 |
| `benchmark.ps1` 报 `admin login failed` | `-AdminPassword`（或 `AEGIS_BENCH_ADMIN_PASSWORD`）与该库 bootstrap 管理员不符，或用错了 `-AdminUsername`；脚本已按服务端 CSRF 规则自动带允许的 `Origin`，不要手工替换。 |
| `tenant import row count mismatch` | 导出包与 manifest 不一致或列映射不兼容；事务已回滚，检查 psql 报错与 schema 版本。 |
| `restored database ... failed structural verification` | 归档不是 AegisFlow schema，或 `schema_migrations` 不完整/不连续；检查是否选错 dump。恢复更旧版本的 dump 不会因此失败（脚本按 dump 版本打印摘要并提示）。 |
| 恢复后凭据不可解密 | 未使用与备份时点对应的 `AEGIS_SECRET_KEY`（轮换期还需旧钥）。**不要**用 `cmd/rekey` 单钥运行校验：它需要 `AEGIS_SECRET_KEY_PREVIOUS` 且必须不同。按第 2 节做轮换模拟 dry run（`failed=0`）或走登录/部署目标探测路径核对；确认前不要删除旧钥。 |

## 与升级/回滚的关系

`deploy/README.md` 的「生产化运维（升级/回滚/备份/租户级迁移）」是这些脚本的流程上下文：当前发布 schema 为 **v26**，v19 起迁移只向前、不提供 down migration，**回滚 = 恢复升级前备份 + 旧二进制**，没有「只回退代码」——已应用更高版本迁移后旧二进制看到更高账本会拒绝启动（实测 exit 1），运行中的旧副本可继续服务但**不得重启**，滚动发布只做「新替换旧」。v18→v19（以及任何新增 NOT NULL 列并回填收紧的迁移）要求**全停窗口**：旧代码写入不兼容，旧二进制看到 schema 19 会拒绝启动，**不能滚动升级**。v20–v25 是纯加法链，但迁移在启动时由 `dbmigrate.Apply` 在**同一事务**内应用并持锁（`deployments` ACCESS EXCLUSIVE、`projects`/`builds` SHARE ROW EXCLUSIVE；1,000,000 行 `deployments` 的非并发索引实测约 375 ms），大表需按 `deployments` 行数评估并安排低峰/维护窗口、确保没有长事务，详见 deploy README 的「迁移锁窗口」。升级前必须先用本目录的 `backup-postgres.ps1` 备份，并记录当前 schema 版本与结构基线：v19+ 用 `verify-schema.ps1`（当前发布用 `-ExpectedVersion 26` 校验 112 项；v19–v23 只校验 v19 基线并退出码 2，不代表当前版本通过），v18 基线用第 5 节 psql 检查（`verify-schema` 对 v18 会 `[SKIP]`/exit 2）。租户导出/导入覆盖 **26 张表**（含 v21–v26 新表与凭据 `repo_url`），构建产物文件需单独备份；恢复演练与租户迁移演练都应在隔离库中进行，不接触生产凭据。GB 级容量/性能基线（数据规模、备份/恢复/导出耗时、查询延迟、RTO 与保留建议）见 [deploy/README.md](../../deploy/README.md) 的「容量与性能基线（2026-11-29 实测）」；上线前应按该基线规划维护窗口、备份存储与审计/日志保留策略，而不是沿用 O2 小数据量演练的秒级数字。
