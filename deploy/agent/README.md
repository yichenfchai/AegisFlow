# 主机 Agent 安装

`aegis-agent` 只主动出站连接 AegisFlow，不开放入站端口，也不接受任意 shell。它执行平台管理员下发的类型化白名单动作（systemd/Windows 服务、进程、Docker 容器），所有操作写审计。

## 前置条件

- AegisFlow 管理员在 `/hosts` 生成一次性注册令牌（默认 1 小时有效，只显示一次）。
- 目标主机能访问 AegisFlow 的 HTTPS 地址；自建 CA 时由系统信任链提供，或使用 `-insecure` 仅限开发。
- Linux 需要 systemd；Docker 操作需要主机安装 `docker` CLI。Windows 服务控制与进程终止需要管理员/LocalSystem。
- 运行 Agent 需要主机 root / LocalSystem：服务控制和进程管理无法用普通账号完成。Agent 的入站端口为零，命令只来自平台白名单；请把 AegisFlow 管理端视为高权限系统保护。

## Linux（systemd）

构建并复制二进制与安装脚本：

```bash
GOOS=linux GOARCH=amd64 go build -o aegis-agent ./backend/cmd/agent
scp aegis-agent deploy/agent/aegisflow-agent.service deploy/agent/install-linux.sh root@host:/tmp/
```

在目标主机执行：

```bash
chmod +x /tmp/install-linux.sh
/tmp/install-linux.sh https://aegis.example.com <one-time-token> web-01 /tmp/aegis-agent
systemctl status aegisflow-agent
journalctl -u aegisflow-agent -f
```

安装脚本会：安装到 `/usr/local/bin/aegis-agent`，以 0600 写入 `/etc/aegisflow/agent.json`，安装并启动 `aegisflow-agent.service`。unit 使用 `User=root`、`ProtectSystem=strict`、`NoNewPrivileges=yes`；若收紧权限，需要保留 systemd D-Bus 访问和 `/proc` 读取。

## Windows（服务）

以管理员 PowerShell 执行：

```powershell
.\install-windows.ps1 -Server https://aegis.example.com -EnrollToken <one-time-token> -Name web-01
Get-Service AegisFlowAgent
```

脚本会把 `agent.exe` 安装到 `%ProgramFiles%\AegisFlow\agent`，首次运行 `-once` 完成注册并生成本地配置，用 `icacls` 限制配置只允许 `SYSTEM` 与 `Administrators` 读取，然后注册并启动 `AegisFlowAgent` 服务（LocalSystem）。Agent 检测到由 SCM 启动时进入 Windows Service 模式；普通命令行运行仍是前台 heartbeat 模式。

## 升级与卸载

- 升级：重新运行安装脚本（已有配置时跳过注册，保留 host 身份），或替换二进制后 `systemctl restart aegisflow-agent` / `Restart-Service AegisFlowAgent`。
- 卸载 Linux：`systemctl disable --now aegisflow-agent && rm /etc/systemd/system/aegisflow-agent.service && rm -rf /etc/aegisflow /usr/local/bin/aegis-agent`。
- 卸载 Windows：`Stop-Service AegisFlowAgent; sc.exe delete AegisFlowAgent`，再删除安装目录。
- 吊销主机：在平台侧删除主机记录会使 Agent token 失效（后续阶段提供显式吊销 UI；当前删除主机行后心跳返回 401，Agent 需重新注册）。
