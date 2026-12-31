# Halro v0.22.2 跨主机恢复演练

2026-12-31（UTC） · Standalone · File · ARM64 · 发布提交 `6dffe3696b7d39219fa4584a59c34af1696b47b2`

## 结论与范围

macOS → Ubuntu → Debian → macOS 的三段恢复通过。每次恢复到新位置时均未执行初始化。原主密钥、管理员 MFA、Gateway Key 和账本连续有效。没有发现需要修改 Halro 二进制的恢复缺陷。

源端为 macOS 原生进程。两台目标机是同一物理设备上的 OrbStack 隔离 Linux 实例，具有不同的 machine-id、文件系统视图、Docker 守护进程和独立数据卷。关闭了宿主文件共享和主机网络互访。两台 Linux 实例共享虚拟化基础设施，未验证独立物理故障域、断电或跨机房切换。测试使用临时账号和受控的 HTTPS 模拟上游，未使用生产数据、真实模型、KMS 或 HA。

| 主机 | 部署 | 恢复后的校验 |
| --- | --- | --- |
| macOS ARM64 | v0.22.2 官方二进制，临时 HOME | 首次启动自动外置密钥。换目录后读取同一份数据，迁移前后账本链头不变 |
| Ubuntu 24.04 | Docker 29.1.3，Compose 2.40.3 | 恢复至空卷，链头序号 5。普通和流式各两次，重建后最终序号 25，用量 5 条 |
| Debian 13 | Docker CE 29.10.2，Compose 5.8.1 | Ubuntu 已关机，独立恢复序号 25。再次完成两组请求与重建，最终序号 45，用量 9 条 |
| macOS 全新恢复目录 | 全新配置和独立密钥路径 | 恢复序号 45，回滚到迁移前的 5，再恢复到 45。两次最新恢复均有 9 条用量 |

使用官方发布清单的 Sigstore 签名验证发布身份，并校验 Darwin、Linux 及容器 ARM64 归档 SHA-256。容器从校验过的归档加载。镜像运行身份为 65532:65532，密钥目录只读，外部数据卷挂载到父目录。两台 Linux 主机均从空的 Docker 卷列表开始。

## 操作与证据

1. 本机首次启动生成外部主密钥，配置测试管理员、TOTP、Provider、路由和 Gateway Key。用保留的无效域名产生一笔预期失败的请求，获得可核对的初始账本。离线备份后复制同一份主密钥至另一个私有目录，修改配置路径，从不同工作目录启动并再次备份。
2. 分别传送加密归档、对应 Backup Key 和原 Master Key。目标机使用独立配置。测试客户端的登录资料单独提供，未复制源实例目录、数据库、运行中会话或 Docker 卷。先在没有主密钥时校验归档，再验证恢复必须有正确的主密钥。
3. 依次执行 [离线恢复及异机核对](../guides/backup-restore.md#recovering-a-file-installation-on-a-different-host)。每次均确认备份 ID、Vault 校验和账本序号，恢复后在任何请求写入前比对完整链头。两次 Linux 恢复均为 schema 44，启用的 Gateway Key 数量为 1。Audit 记录数分别从 19 增至 21、31 增至 33。
4. 在隔离 Linux 主机内将测试域名解析到本机 HTTPS 模拟上游。模拟上游校验由恢复的 Vault 提供的测试凭据。验证原管理员密码与 TOTP、模型列表、普通和流式响应。先确认数据使用 external volume，主密钥使用独立宿主目录，再在测试环境执行 `docker compose down --volumes`。重新创建容器并比对容器 ID、密钥内容和挂载权限。**不要在生产的项目管理卷上执行这个删除命令。**
5. 每台 Linux 主机都使用新 Backup Key 生成下一份备份，比较归档 SHA-256。Ubuntu 停机后，在 Debian 使用独立保管的原主密钥完成恢复。最后回迁到 macOS，验证错误确认 ID 不会改变已有数据库，恢复较早备份时 `previous_data_dir` 保留原数据库字节。
6. Doctor、Ledger、Audit、Usage 离线校验通过。Ubuntu 和 Debian 的 Ledger 与 Parquet 用量记录数分别为 5/5 和 9/9，缺失、重复及额外记录均为 0。最终回迁时账本序号 45，Audit 记录 42。

| 归档 | 非秘密 Backup ID | 账本序号 |
| --- | --- | ---: |
| 迁移前 | `bkp_402631e37f425f93dffda43fb262bb5f` | 5 |
| macOS 迁移后 | `bkp_b4f29b7e3f545bb17906add58680e198` | 5 |
| Ubuntu 重建后 | `bkp_99a38bc7d6cde1d75e1c86cf7fa28ac8` | 25 |
| Debian 重建后 | `bkp_f7135eaa2e04724b30e055828417cc42` | 45 |

## 拒绝路径与现场修正

- 两台 Linux 主机均拒绝缺失或不匹配的 Backup Key、截断归档、错误确认 ID、缺失或不匹配的主密钥，以及权限过宽的主密钥。空目标没有发布待恢复目录，也没有生成替代密钥。运行中恢复被单写锁拒绝，原服务仍可用。移走密钥后，`init --if-needed` 和 `serve` 均拒绝启动，恢复原文件后正常。
- 本机固定测试端口存在冲突，改用空闲端口和新的合成实例。Debian 自带的 runc 1.1.15 在嵌套环境中无法附加设备 cgroup 规则，容器在 Halro 执行前失败。仅在临时 Debian 实例中切换到 Docker 官方签名软件源的 Engine 和 Compose，未降低宿主隔离要求。
- 非默认网关端口 28080 已就绪时，镜像默认健康检查仍访问 8080。在服务环境设置 `HALRO_HEALTH_URL=http://127.0.0.1:28080/health/ready` 并重建后，Compose 和直接执行 `halro healthcheck` 均成功。见[容器配置](../guides/operator-guide.md#optional-container-image)。
