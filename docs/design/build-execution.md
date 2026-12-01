# 构建沙箱

构建命令是项目里配的，member 能改、能触发，等于在服务器上执行任意代码。沙箱只解决一个问题：这段代码能碰到什么。

## 三种模式

| 模式 | 怎么隔离 | 前提 |
|---|---|---|
| container | 一次性容器：无网络、只读根、cap-drop、资源上限 | 有 Docker，挂 socket |
| user | `setpriv` 降到专用账号 | Linux，服务以 root 起 |
| none | 不隔离 | 无 |

## 为什么没有默认值

以前不配置就是 none，等于“忘了配”就变成“把服务账号借给租户”。现在 `AEGIS_BUILD_SANDBOX` 必须显式写，没写就启动失败；`container`/`user` 启动时会探能力，探不到也失败，不会悄悄退回 none。

## none 到底有多危险

- 和 API 同一个 uid：能读 `/proc/<pid>/environ`，能读 0700 的产物/缓存目录，能访问服务所在网络。
- 没有 CPU/内存/进程数上限，只有超时和磁盘看门狗。

所以它只适合本地开发。

## container 做了什么

- `--network none`、`--read-only`、`--cap-drop ALL`、`no-new-privileges`
- `--cpus`/`--memory`/`--pids-limit` 限制资源
- 只挂构建目录到 `/workspace`，`/tmp` 是 64m tmpfs
- 非 Windows 以服务 uid/gid 跑，容器里不是 root
- 超时、取消、退出都 `docker kill`

挂 `/var/run/docker.sock` 等于把宿主 Docker 交给应用容器，接近宿主 root。别拿它跑不可信租户。

## user 模式

- 只支持 Linux，服务必须以 root 启动（要 chown 工作区）
- 目标账号 uid 不能是 0
- clone 和命令都走 `setpriv`，工作区归那个账号

## 日志和凭据

- 落库前脱敏：`AEGIS_*`、Bearer、Basic、内联凭据 URL、token 前缀、JWT、PEM 私钥；多行 PEM 用状态机，缺 END 就一直脱敏。
- 单构建 5000 条、单行 4096 字节，超了截断。
- 私有仓库凭据绑定 `repoUrl`，HTTPS 走一次性 header，SSH 临时写 0600 文件，clone 完就删。

## 失败怎么算

阶段非零退出、超时、磁盘超限 → 构建 failed；人工取消 → cancelled；服务停机 → interrupted。当前阶段 cancelled，剩余 skipped。

## 还没做的

- 没有 DinD 或独立 runner
- 没有每租户并发配额
- 没有自定义 seccomp/AppArmor
- 没有构建出站网络策略（none 模式尤其明显）

实现细节在 [sandbox.go](../../backend/internal/builds/sandbox.go)、[env.go](../../backend/internal/builds/env.go)、[worker.go](../../backend/internal/builds/worker.go)。
