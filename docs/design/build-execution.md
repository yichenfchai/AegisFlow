# 构建执行设计

状态：已实现（v1.0.0）。本文描述**当前行为**与安全边界；实现以代码为准，链接指向对应文件。

## 1. 目标与非目标

构建命令来自项目配置，由租户成员触发，等价于在服务进程所在的机器上执行任意代码。设计目标：

- 让「没有配置隔离」不再等于「以服务身份执行租户代码」：沙箱模式必须显式选择。
- 在可用性与隔离之间给出可解释的三档选择，而不是一个开关。
- 即使没有隔离，也限制凭据暴露面、文件系统访问面与日志泄露面。
- 所有执行失败都收敛到明确状态，不留下孤儿进程或半个工作区。

非目标：多租户共享同一构建机的强隔离（需要独立 runner）、构建网络出站策略、镜像供应链校验、每租户配额。

## 2. 威胁模型

| 攻击者 | 起点 | 目标 |
|---|---|---|
| 可写项目的 member | 能配置 `buildCommand`/阶段并触发构建 | 读取服务凭据、其他租户数据、宿主文件，或横向访问内网 |
| 恶意仓库 | 公共/私有仓库内容 | 通过 clone 或构建脚本执行代码 |
| 失控构建 | 死循环、超大输出、写满磁盘 | 拖垮服务或掩盖审计 |

信任边界：**构建命令始终不可信**。`member` 能在自己可写的项目里执行任意命令，这是产品能力，不是漏洞；隔离负责把影响限制在声明的范围内。

## 3. 模式与选择

| 模式 | 隔离手段 | 前提 | 适用 |
|---|---|---|---|
| `container` | 一次性容器、独立网络命名空间、只读根、cap-drop、资源上限 | 可用的 Docker CLI/daemon；挂载 socket | 生产推荐 |
| `user` | `setpriv` 降权到专用 OS 账号 | Linux；服务以 root 启动；账号存在且 uid≠0 | 单机受控环境 |
| `none` | 无 | 无 | 仅本地开发 |

`AEGIS_BUILD_SANDBOX` **没有默认值**：未设置时 `config.Load` 直接拒绝启动（[config.go](../../backend/internal/config/config.go)）。
选择 `container`/`user` 时启动会做能力探测，探测失败拒绝启动，不会回落到 `none`（[main.go](../../backend/cmd/server/main.go)）。
`compose.yaml` 同样用 `${AEGIS_BUILD_SANDBOX:?...}` 强制显式提供。

选择 `none` 时启动日志打印警告，但仍允许运行——这是开发路径的明确取舍，不是隐式回退。

## 4. 执行生命周期

1. 触发构建：在项目行锁下快照命令/阶段到构建记录，状态 `queued`。
2. 租约：部署级单副本持有 PostgreSQL 会话租约；只有持锁副本领取任务，其余待命。
3. 工作区：每次构建创建独立的 0700 临时目录（[env.go](../../backend/internal/builds/env.go)）。
4. clone（可选）：`AEGIS_BUILD_CLONE=true` 时在宿主侧浅克隆到工作区，再进入命令执行。
5. 阶段：按 position 串行执行；每阶段一个 shell/容器，失败即终止并把剩余阶段标为 `skipped`。
6. 终态：成功、失败、取消、中断；日志与阶段状态在同一套语义下落库。

超时 `AEGIS_BUILD_TIMEOUT` 是整次构建（所有阶段合计）的预算。磁盘看门狗按工作区统计，超过 `AEGIS_BUILD_DISK` 即取消；读不到大小时按 fail-closed 取消，而不是放行。
取消、超时、服务退出都会终止整个进程组（Unix 进程组 / Windows `taskkill /T`），容器模式额外 `docker kill`。

## 5. 环境与文件系统

- 只注入白名单变量：`PATH`、`HOME`、`TMPDIR`、`TMP`、`TEMP`、`LANG` 等；不继承任何 `AEGIS_*` 服务凭据。
- `HOME` 与临时目录都指向 0700 构建目录，工具状态落在工作区内。
- 工作区在构建结束即删除；产物/缓存是显式收集到独立目录，不共享构建工作区。
- 构建以独立进程组运行，超时/取消/停机按组终止并设置等待上限，避免管道被孙进程占住。

## 6. 容器模式

每个阶段一个一次性容器（[sandbox.go](../../backend/internal/builds/sandbox.go)）：

- `--network none`、`--read-only`、`--cap-drop ALL`、`--security-opt no-new-privileges`
- `--cpus`、`--memory`、`--pids-limit` 来自 `AEGIS_BUILD_CPU/MEMORY/PIDS`
- 只把构建目录挂到 `/workspace`，`/tmp` 为受限 tmpfs
- 非 Windows 平台以服务进程 uid/gid 运行（`--user`），容器内不是 root
- 超时/取消/退出显式 `docker kill`，避免孤儿容器

**边界**：挂载 `/var/run/docker.sock` 意味着应用容器可以控制宿主 Docker daemon，等价于宿主 root；不要把该模式用于不可信租户。构建镜像本身也不受签名校验。

## 7. user 模式

- 仅 Linux；服务必须以 root 启动，才能 `chown` 工作区并 `setpriv` 降权。
- 目标账号必须存在且 uid≠0；否则启动失败。
- clone 与命令都通过 `setpriv --reuid/--regid --clear-groups` 执行，工作区归该账号所有。
- Windows 不支持该模式。

## 8. none 模式

以服务进程同一 uid 执行，**没有任何隔离**：

- 可以读取同 uid 进程的 `/proc/<pid>/environ`（包括服务的 `AEGIS_*` 环境变量）。
- 可以读取 uid 拥有的 0700 产物/缓存目录，从而跨租户读取文件。
- 可以访问服务所在网络，包括内网数据库/Redis 与云元数据地址。
- 没有 CPU/内存/进程数上限，只有超时与磁盘看门狗。

因此 `none` 只用于本地开发；生产必须显式选择 `container` 或 `user`。

## 9. 日志与脱敏

- 单行超过 4096 字节按 rune 边界截断并标记 `…[truncated]`。
- 单构建最多记录 5000 条事件，超出后追加一条 system 截断说明；读取分页上限 1000。
- 所有落库行在写入前脱敏：`AEGIS_*=...`、`Bearer ...`、`Basic <base64>`、带内联凭据的 URL、常见 token 前缀、JWT、PEM 私钥头。
- 多行 PEM 私钥由跨行状态机处理，直到匹配的 END；缺少 END 时后续行持续脱敏。
- 命中但无法确认移除的行整行丢弃并计数（fail-closed），不用“可能安全”的文本落库。

## 10. clone 与仓库凭据

- clone 在宿主侧执行，构建容器本身无网络。
- 私有仓库凭据（HTTPS token 或 SSH deploy key）加密存储，绑定保存时的 `repoUrl`；URL 变化自动清除。
- HTTPS 通过一次性 `http.extraHeader` 注入 Basic 认证；SSH 在工作区临时写 0600 私钥与 known_hosts，clone 结束即删除。
- 命令行与日志不包含 token、私钥或密钥路径；凭据不匹配/解密失败时构建 fail-closed，不降级为无凭据重试。

## 11. 失败语义

| 触发 | 构建状态 | 阶段处理 |
|---|---|---|
| 阶段非零退出 | `failed` | 当前 `failed`，剩余 `skipped` |
| 超时 | `failed` | 当前 `cancelled`，剩余 `skipped` |
| 人工取消 | `cancelled` | 当前 `cancelled`，剩余 `skipped` |
| 服务停机 | `interrupted` | 当前 `cancelled`，剩余 `skipped` |
| 磁盘超限 | `failed` | 当前 `cancelled`，剩余 `skipped` |

## 12. 已知缺口

- 无 DinD 或独立 runner：`container` 依赖宿主 Docker socket，隔离强度受宿主配置限制。
- 无每租户构建并发/配额；`AEGIS_BUILD_WORKERS` 是副本级预算。
- 无自定义 seccomp/AppArmor profile；无构建网络出站策略（`none` 模式尤其明显）。
- 无构建产物扫描/签名；产物内容原样存储。
- `user` 模式要求服务以 root 启动，这与最小权限原则存在张力，部署时需单独评估。
