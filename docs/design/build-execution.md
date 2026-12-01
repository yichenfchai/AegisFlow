# 构建沙箱

构建命令由项目配置、由租户成员触发，等价于在服务端执行任意代码。沙箱模式决定该代码可以访问的资源范围。

## 模式

| 模式 | 隔离方式 | 前提 |
|---|---|---|
| container | 一次性容器：无网络、只读根文件系统、cap-drop、资源上限 | 可用的 Docker 运行时并挂载 socket |
| user | 通过 `setpriv` 降权到专用账号 | Linux，服务以 root 启动 |
| none | 无隔离 | 无 |

## 必须显式选择

此前版本在未配置时默认使用 `none`，导致“未配置”等同于“以服务账号执行租户代码”。当前 `AEGIS_BUILD_SANDBOX` 为必填项，未设置时服务拒绝启动；选择 `container` 或 `user` 时会在启动阶段探测运行环境，探测失败同样拒绝启动，不会回退到 `none`。

## none 模式的风险

- 与服务进程使用同一 uid：可读取 `/proc/<pid>/environ`、0700 权限的产物和缓存目录，并可访问服务所在网络。
- 没有 CPU、内存和进程数限制，仅有超时和磁盘看门狗。

该模式仅适用于本地开发。

## container 模式

- `--network none`、`--read-only`、`--cap-drop ALL`、`no-new-privileges`
- 通过 `--cpus`、`--memory`、`--pids-limit` 限制资源
- 仅挂载构建目录到 `/workspace`，`/tmp` 为 64 MiB tmpfs
- 非 Windows 平台以服务进程的 uid/gid 运行，容器内不是 root
- 超时、取消或退出时执行 `docker kill`

挂载 `/var/run/docker.sock` 会使应用容器获得宿主 Docker 控制权，接近宿主 root 权限，不应承载不可信租户的构建。

## user 模式

- 仅支持 Linux，服务必须以 root 启动，以便 chown 工作区
- 目标账号的 uid 不能为 0
- clone 和命令均通过 `setpriv` 执行，工作区归属该账号

## 日志与凭据

- 日志在落库前脱敏：`AEGIS_*`、Bearer、Basic、内联凭据 URL、常见 token 前缀、JWT、PEM 私钥；多行 PEM 由状态机处理，缺少 END 时持续脱敏。
- 单构建最多 5000 条事件，单行最多 4096 字节，超出后截断。
- 私有仓库凭据绑定 `repoUrl`；HTTPS 通过一次性 header 注入，SSH 在工作区临时写入 0600 权限文件，clone 完成后删除。

## 失败语义

阶段非零退出、超时或磁盘超限时，构建状态为 `failed`；人工取消为 `cancelled`；服务停机为 `interrupted`。当前阶段标记为 `cancelled`，剩余阶段标记为 `skipped`。

## 已知缺口

- 未提供 DinD 或独立 runner
- 未提供每租户并发配额
- 未提供自定义 seccomp/AppArmor 配置
- 未提供构建出站网络策略，`none` 模式尤其明显

实现细节见 [sandbox.go](../../backend/internal/builds/sandbox.go)、[env.go](../../backend/internal/builds/env.go)、[worker.go](../../backend/internal/builds/worker.go)。
