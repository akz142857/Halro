# Opsique Halro 0.8.5 升级到 0.9.1 实施交接

交接对象：`wahool/opsique-mono-infra` 的维护者。目标是保留现有平台、凭据、模型部署、路由、项目及 Gateway Key，将现有 Halro 0.8.5 实例升级到 0.9.1。

这次升级可以直接跨版本完成，不需要先部署 0.9.0，也不需要重新初始化。它需要将 YAML 配置版本从 1 迁移到 2；首次启动会将元数据库 schema 从 38 迁移到 41。**迁移后的数据不能直接交给 0.8.5 运行，回退必须恢复升级前完整备份。**

本文提供实施要求与验收步骤，不表示生产升级已经执行。生产实际镜像、挂载、运行时配置、资源余量及备份可恢复性须由 infra 项目在执行前核实。

## 1 版本与配置基线

| 项目 | 值 |
|---|---|
| 目标版本 | `v0.9.1` |
| Halro 发布提交 | `08af8c8b0b10a2f464509b6ac19ec4e3a25567b7` |
| 发布页 | https://github.com/akz142857/Halro/releases/tag/v0.9.1 |
| 目标多架构镜像 | `ghcr.io/akz142857/halro@sha256:0fb102eb5141876b8d65e78a3906d8eb43c67f3eee9eea53693c9ddbe4d39abb` |
| 镜像架构 | Linux amd64、arm64 |
| infra 本地路径 | `/Users/ziy/Code/AiWahool/opsique-mono-infra` |
| 核对的生产分支 | `master`，提交 `39f844c2a9f80f0d457ba9bcfa2b4ba04bd20d33` |
| 核对日期 | 2026-10-20 |

核对时本地处于 `dev`，但生产配置模板、stack、deploy/upgrade 脚本和生产工作流与上述远端 `master` 内容一致。开始实施前重新检查分支差异，不要用整个 `dev` 分支覆盖生产配置。

正式发布、Homebrew 检查和 APT 的 Debian/Ubuntu、amd64/arm64 安装升级验收均已通过。当前 infra 模板经配置迁移并补充本文参数后，使用正式 0.9.1 二进制执行 `config check` 已通过。该检查不替代生产数据副本上的升级与恢复演练。

## 2 infra 项目需要修改的文件

以下路径相对于 `opsique-mono-infra`：

| 文件或配置 | 修改要求 |
|---|---|
| `infra/production/halro/config.template.yaml` | 配置迁移、启用 Ledger 分段、补充新增参数 |
| `infra/production/halro/stack.yml` | 更新默认镜像 digest；评估内存限制；保留数据挂载、单实例和节点约束 |
| `infra/production/halro/scripts/deploy.sh` | 更新默认镜像 digest；保留镜像升级必须持有已验证备份的保护 |
| `infra/production/halro/scripts/upgrade.sh` | 适配 schema 41 来源版本；检查停止等待和恢复分支；补充升级验收 |
| `infra/production/halro/scripts/rollback.sh` | 检查停止等待和恢复分支，完成 41 → 38 的备份恢复演练 |
| `.github/workflows/deploy-production-halro.yml` | 同步两处默认镜像 digest；继续使用受保护的生产环境 |
| GitHub `HALRO_PROD_IMAGE` | 若已设置，更新为目标 digest；它优先于工作流中的默认值 |
| `infra/production/halro/README.md` 及相关测试 | 补充此次配置迁移、回退边界和操作步骤 |
| dev 对应模板、stack、deploy 脚本及 `HALRO_DEV_IMAGE` | 如同时升级 dev，同步版本及配置，并先补齐 dev 数据备份恢复路径 |

提交前搜索旧 digest，区分需要更新的活动默认值与应保留的历史升级记录：

```text
14760989878dbf4523ac4a013a6156e9773b8c6aae137c664f571dc37426bded
```

## 3 配置修改

### 3.1 必须完成的配置迁移

将 `version: 1` 改为 `version: 2`，删除原来的整个 `circuit_breaker` 段，替换为：

```yaml
routing:
  availability_failures: 5
  suspend_for: 30s
  max_suspend_for: 5m
  probe_requests: 1
```

对应关系：

| 旧字段 | 新字段 |
|---|---|
| `circuit_breaker.consecutive_failures` | `routing.availability_failures` |
| `circuit_breaker.open_duration` | `routing.suspend_for` |
| `circuit_breaker.half_open_max_requests` | `routing.probe_requests` |

`routing.max_suspend_for` 是新增字段。探测再次失败时，暂停时长逐次翻倍，直到该上限。

使用目标版本命令迁移**配置副本**：

```bash
halro config migrate --config config.yaml
halro config migrate --config config.yaml --write
halro config check --config config.yaml
```

这里的 `halro` 必须是已验证的 0.9.1 二进制。`--write` 会保留 `config.yaml.before-migrate`。在生产中配置由 Docker Config 只读挂载，因此应修改仓库模板、渲染并验证，再创建新的 Docker Config；不要尝试在运行容器中原地编辑。

生产 `upgrade.sh` 从仓库模板生成新配置，不会自动保留服务器上所有额外定制。必须对比现有 Docker Config 与新模板，保留仍适用的人工配置。

### 3.2 Ledger 配置

将原来的 Ledger 段更新为：

```yaml
ledger:
  max_hot_state_bytes: 134217728
  seal:
    enabled: true
    max_active_bytes: 268435456
    compress: true
```

- `max_hot_state_bytes` 为新增参数，默认 128 MiB，允许 16 MiB～4 GiB。达到估算上限后，系统拒绝部分新工作并返回 `503 accounting_capacity_exhausted`，已经接收的工作继续结算。它不是整个进程的内存限制。
- 当前模板明确设置 `seal.enabled: false`、阈值 8 GiB。迁移命令会保留这些值，需要单独启用并将阈值改为 256 MiB。
- 分段和压缩不会删除账务历史。不要通过清空 Ledger 来缩短首次启动时间。
- 不要通过删除 `seal.enabled` 来请求新默认值；对现有配置应显式写入 `true`。

### 3.3 订阅 Provider 开关

新增并保持关闭：

```yaml
provider_subscriptions:
  anthropic_claude: false
```

它控制 Claude 消费者订阅类型的 Provider，不影响普通 Anthropic API Key 接入。本次生产升级不启用该功能。

### 3.4 重试策略保留现有值

0.9.1 的默认 `gateway.max_total_attempts` 从 3 改为 4，`retry.max_attempts_per_target` 从 2 改为 1。迁移不会覆盖当前模板显式设置的 3 和 2。

本次升级先保留现有 `3/2`，避免同时改变业务重试策略。infra 验收时确认多目标路由仍有足够的总尝试次数；若决定采用新默认 `4/1`，单独说明行为变化并验证故障切换。

### 3.5 保留现有环境配置

保留当前域名、端口、TLS 证书挂载、Master Key 路径、代理信任网段，以及已配置的请求和退出超时。不要直接用完整默认模板覆盖生产模板。

当前生产关键设置包括：

- Gateway：`gateway.halro.opsique.com`，后端端口 `18480`。
- Admin：`halro.opsique.com`，后端端口 `18481`。
- `usage.durability: strict`、`usage.timezone: Asia/Shanghai`。
- `gateway.route_total_timeout: 3m0s`。
- `server.shutdown_timeout: 3m30s`，容器 `stop_grace_period: 4m`。
- `replicas: 1`、`order: stop-first`、`node.labels.halro-prod == true`。

实际运行配置若与上述基线不同，以核实后的运行需求为准。

## 4 数据保留与资源要求

### 4.1 需要保留的数据

| 内容 | 生产宿主机默认路径 |
|---|---|
| 元数据库，包含平台、凭据、模型部署、路由、项目、Gateway Key 等对象 | `/data/halro-prod/storage/data/halro.db` |
| 完整持久化存储，包含 Ledger、审计、用量及其他资源 | `/data/halro-prod/storage/` |
| Master Key | `/data/halro-prod/secrets/halro-master.key` |
| 升级备份 | `/data/halro-prod/backups/` |
| 备份加密密钥 | `/data/halro-prod/backup-key/halro-backup.key` |

这些是宿主机 bind mount，替换容器不会清空它们。它们也不是跨节点共享存储；切换到另一台机器上的同名空目录可能被当作全新实例初始化。

38 → 41 的迁移新增路由暂停状态、资源幂等索引，并移除可重建的旧用量缓存，不删除平台和路由等业务配置。迁移后会新增 `data/history/history.db`、`data/history/archive.db` 和 `data/ledger/state.snap`。

不要删除、重新初始化或只恢复 `halro.db`。Master Key 必须与原数据配套，备份密钥与 Master Key 是两份用途不同的密钥，应分别保管。

### 4.2 内存和磁盘

当前容器内存上限为 1 GiB。默认 128 MiB 的账务热状态在生成快照时可能产生约 6 倍的堆内存峰值，另有其他运行时和请求开销。infra 应基于节点容量和数据副本演练结果，决定提高容器限制或调整热状态上限；不得仅凭配置检查通过就认定 1 GiB 足够。

升级前为完整备份、历史索引重建和回退时保留当前状态预留磁盘空间。历史索引的体量可能与 Ledger 相当；发布评估中的样本约为每请求 5.75 KB，仅作容量估算参考，不是固定配额。

`usage.retention_days: 90` 仅控制 Parquet 归档，不会自动清理 `history.db`。`usage.console_window_days: 30` 现在只决定控制台默认查询范围，不再限制历史保留。

首次启动需要回放 Ledger 并重建状态，不能承诺固定耗时。保留足够的 readiness 等待时间，并根据生产数据量验证维护窗口。

## 5 升级脚本需要核对和修正的事项

1. **来源 schema 白名单。** 当前 `upgrade.sh` 支持到 38，本次 0.8.5 升级符合条件。补充对已发布 schema 41 的支持及测试，保证以后能从 0.9.1 升级；不要无条件放行未知 schema。
2. **停止等待不能短于优雅退出预算。** 当前生产 `upgrade.sh`、`rollback.sh` 的停止轮询为约 150 秒，短于配置的 210 秒应用退出预算和 240 秒容器退出宽限。调整为至少覆盖 240 秒并留余量，例如 300 秒，并测试长请求退出场景。
3. **恢复前必须确认写进程退出。** 检查包括 `wait_stopped || true` 在内的恢复分支。未确认旧任务退出、数据锁释放时，应停止恢复操作并报告错误，不能继续执行离线备份或 restore。
4. **保留旧版本备份顺序。** 停止 0.8.5 后，用旧镜像运行 `doctor`、`backup create`、`backup verify`，成功后才允许新镜像打开数据目录。
5. **新版本 doctor 的时序。** 0.9.1 的 `doctor` 不执行迁移；在首次启动前读到 schema 38 会报版本不匹配。不要将它放在旧数据的升级前硬性健康门禁中；先用旧版检查，再由新版首次启动迁移。
6. **dev 不具备生产的完整恢复流程。** 当前 dev 部署脚本会在镜像变更失败时停止服务，但不会自动恢复完整数据。若升级 dev，应先建立停机备份、恢复和验收路径，不得依赖服务规格回滚跨越 schema 边界。

## 6 实施顺序

### 6.1 合并前验证

1. 在 infra 仓库完成上述修改，按该仓库规则运行相关脚本回归测试、模板渲染和 CI。
2. 用 0.9.1 验证渲染后的生产及 dev 配置；检查旧字段已移除，新参数生效，生产定制值未丢失。
3. 使用隔离的数据目录和适当的网络隔离，演练 0.8.5 数据升级、重启、完整性检查、备份恢复，以及回退到 0.8.5。不得将数据副本同时接入生产入口或让复制的凭据触发后台外部任务。
4. 比较升级前后的平台、凭据、模型部署、路由、项目、Key 的数量、ID、关联关系及路由目标顺序；不在日志或交接记录中输出密钥值。
5. 演练失败时中止生产发布，先修正流程。平台提供的通用升级烟测不能代替本实例的数据副本演练。

### 6.2 生产升级前

1. 将生产变更合并到 `master`；检查 `HALRO_PROD_IMAGE` 的最终有效值和本次工作流提交。
2. 核对运行中的镜像版本、服务名、节点、挂载目录和 Docker Config；确认唯一 `halro-prod=true` 节点就是持有原数据的 manager。
3. 记录业务配置基线、余额及用量检查结果，保存旧镜像 digest 和旧 Docker Config 名称。
4. 确认备份加密密钥存在、可用且已独立托管，Master Key 已另行托管；不要覆盖现有密钥。
5. 确认备份空间、内存余量、证书有效期和维护窗口。若配置 S3 备份上传，确认目标桶版本控制已启用。
6. 暂停或隔离业务入口，避免验收和回退决策期间持续产生新业务数据。本部署为单实例停机升级，不提供无中断承诺。

### 6.3 执行生产工作流

在 `[Prod] Deploy Halro` 中选择：

```text
Branch: master
operation: upgrade
confirm: upgrade
rollback_descriptor: 留空
```

不要选默认的 `deploy` 来跨版本更换镜像。现有生产脚本会拒绝没有已验证备份的镜像变更。

预期顺序：

```text
验证新配置及部署前提
→ 停止旧服务并确认数据锁释放
→ 旧版 doctor
→ 旧版 backup create / backup verify
→ 保留备份与旧配置
→ 新版首次启动并迁移 schema
→ Gateway readiness 和 Admin 探测
→ 写出 rollback descriptor
```

保存工作流输出中的备份路径、backup ID、manifest 和 `*.rollback.json` 路径。版本 0.8.5 已是 schema 38，应跳过仅面向 schema 30 的旧定价迁移。

## 7 升级验收

解除维护窗口前完成以下检查，并记录证据：

- [ ] 服务运行的确切镜像 digest 与本文目标一致，程序报告 `v0.9.1`。
- [ ] Gateway `/health/ready` 成功，Admin 可以访问并使用原管理员登录。
- [ ] 原平台、凭据、模型部署、路由、项目及 Gateway Key 的数量、ID、关联关系与升级前一致，无需重新创建。
- [ ] 原路由目标顺序、启用状态和价格配置仍然正确。
- [ ] 在受控维护步骤中停止写进程，使用新版离线配置运行 `doctor`、`ledger verify`、`usage verify`、`audit verify`；schema 为 41，完整性检查通过。不要并发启动另一个进程抢占运行服务的数据目录。
- [ ] 验证后再次启动成功，原对象、余额和用量仍正确。
- [ ] `history.db` 的后台追赶正常，无持续写入、重放、HMAC 或文件打开错误；大历史数据允许追赶时间。
- [ ] 无 OOM、反复重启、磁盘空间不足；检查快照阶段的内存峰值。
- [ ] 原 Gateway Key 认证行为符合预期。若客户端调用 `/v1/models`，按需授予新 `discovery` scope；旧 Key 返回 403 不等于路由或 Key 丢失。
- [ ] 如监控使用 `halro_usage_window_*`、`halro_usage_checkpoint_*`，改为对应 `halro_usage_history_*` 指标。
- [ ] 按运维约定批准实际计费调用后，再做真实上游业务验收；否则使用隔离的模拟上游，不将未执行的真实调用写成通过。
- [ ] 备份、旧配置、Master Key、备份密钥和 rollback descriptor 在回退保留期内可取得。

仅 Gateway ready 不足以证明平台和路由完整，应完成对象级对比后再恢复正常流量。

## 8 回退

0.9.1 一旦完成 schema 迁移，禁止直接将镜像改回 0.8.5，也不要用 `docker service rollback` 代替数据恢复。

生产工作流的回退入口为：

```text
Branch: master
operation: rollback
confirm: rollback-data-loss
rollback_descriptor: 本次升级生成的绝对路径 *.hmbk.rollback.json
```

执行前确认 descriptor 指向本次升级、正确的数据目录和已验证的旧版备份，且已演练这条路径。失败恢复期间保持入口关闭。

正确回退包括：停止新服务并确认退出，保存当前状态用于调查，恢复升级前完整备份及配套旧配置，保留匹配的 Master Key，再启动旧镜像并验收。

恢复旧备份会退回备份时点，**升级后新增的配置和业务数据不会出现在回退后的运行实例中**。即使额外保存了当前状态，也不表示这些新增数据能自动合并回旧版。

## 9 infra 项目最终交付

- 配置和脚本变更的 PR、合并提交及 CI 结果。
- 新增参数、保留的重试策略、最终内存限制和有效镜像变量值。
- 数据副本升级与回退演练结果。
- 生产工作流链接、运行镜像 digest、备份及 descriptor 的安全存放位置。
- 升级前后对象对比、完整性检查、资源观测及业务验收结果。
- 明确结论：升级成功且已恢复流量，或已停止／回退并说明尚未解决的问题。

## 10 依据

- [Halro 0.9.1 发布说明及 0.9.0 升级要求](../../CHANGELOG.md)
- [0.9.0 发布评估，包含 0.8.5 数据升级与回退验证](../verification/assessments/v0.9.0.md)
- [0.9.1 发布评估](../verification/assessments/v0.9.1.md)
- [配置字段、默认补齐与校验](../../internal/config/config.go)
- [配置迁移规则](../../internal/config/retirement.go)
- [元数据库迁移实现](../../internal/store/bolt/store.go)
- [完整配置参考](../../configs/config.example.yaml)
- infra 仓库的 `infra/production/halro/README.md`、`scripts/upgrade.sh`、`scripts/rollback.sh` 及 `.github/workflows/deploy-production-halro.yml`。
