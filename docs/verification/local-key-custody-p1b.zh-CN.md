# Local 双槽托管 P1-B 操作与验证记录

适用于从 `a4ebe21b` 开发的单机预览版。默认仍为 File，升级不会自动迁移。请在隔离环境完成验证。所有写操作均需维护窗口，先停服务、自动拉起和计划任务。KMS 和 HA 沿用原流程。

## 升级及迁移

1. 先用新程序和原 File 配置启动，按原升级指南完成必要的配置、定价和元数据升级。核对实例、管理员、Gateway Key、账本和审计。相对路径按工作目录解析，保留服务启动时的工作目录。
2. 将同目录 File 密钥按外置流程迁出，保留原值，使用绝对路径。切换后复验，完成独立 File 备份和隔离还原。保管好旧版程序、配置、备份和旧代密钥。预检不替你验证备份或确认历史副本已隔离。
3. 另存目标配置，仅替换 `storage.master_key`，确保两份配置解析到同一数据目录与元数据文件。为 Primary、Recovery 和 Backup Key 分别生成独立的 32 字节随机文件，和原 File 密钥分开。各放在独立的私有目录中，位于工作目录、配置、数据及归档目录之外。使用服务账号持有的普通文件，目录权限 `0700`，文件 `0400` 或 `0600`，避免链接。不要将密钥值写入配置、命令行、日志或操作 ID。

```yaml
# local.yaml 中的 storage.master_key
mode: local
local:
  primary_file: /run/primary/key
```

```sh
halro key migrate --config file.yaml --target-config local.yaml --dry-run \
  --recovery-key-file /run/recovery/key
halro key migrate --config file.yaml --target-config local.yaml --apply \
  --operation-id migrate-01 --recovery-key-file /run/recovery/key
```

预检会检查工作目录、配置所在目录和数据目录顶层的 `master.key` 与 `master.key.*` 残留。对数据树中的 32 字节普通文件，预检会比对本次提供的密钥，实际发布还会检查候选中的副本。若拒绝迁移，先核对归属并隔离历史副本，工具不会替你删除。预检不递归检查工作目录和配置目录，也无法识别所有改名、编码、压缩或快照中的副本。

检查返回的实例 ID、`key_version`、`wrapping_generation`、`descriptor_revision` 和 `previous_data_dir`。确认成功后再切换部署配置。程序不会改写 YAML、删除旧目录或覆盖外部密钥。移除 Recovery，按下文执行离线检查、隔离冷启动和新备份恢复演练。

**迁移保留原 DEK，旧 File 裸钥仍可解开同代密文。** 历史副本须独立隔离。若疑似泄露，隔离原主机、处理上游秘密和 MFA 风险，并另行轮换 DEK。换包装不会使历史副本失效。

## 发布中断

- 父目录必须可写，且与数据子目录位于同一文件系统。预估值只含文件逻辑大小，还要为元数据压缩、临时空间、文件系统开销和旧目录留出余量。旧目录不会自动回收。
- 同级 `.halro-publication-*.custody` 记录未完成的操作。发布前完成候选校验、同步文件和目录。macOS 使用 `RENAME_SWAP`，Linux 使用 `RENAME_EXCHANGE`。目标不存在时使用排他改名。文件系统不支持时拒绝发布。任一时刻目录名都不会因两次改名之间的空窗消失。
- 遇到停电、退出或未收到成功回执，保持停服，保留整个父目录、配置和外部材料。排除空间或挂载问题，使用**原命令、原工作目录、相同配置、材料和操作 ID** 重试。不要删除记录、运行初始化或手工拼接数据库和日志。发布前从校验过的源重建，发布后按封存回执确认。现场变化或前代矛盾时停止，另用空目录恢复。
- 操作 ID 每次新操作使用新值。已完成的相同请求返回原结果。它不能代替当前状态检查。用 `doctor` 和 `key slot status` 检查当前实例。崩溃后可能留有未发布的 `.halro-previous-*` 或 `.halro-local-extract-*` 临时目录，程序不会按时间戳猜测并删除。保护这些目录，按回执、审计和恢复验证区分真实前代与残留。
- 中断续做会核对已发布目录和前代的内容摘要。保留原挂载与数据，勿在现场写入排障文件。若旧预览构建已有未结操作，先用原构建完成续做，再更换程序。旧的未决记录可能缺少候选摘要。
- 原地回退会保留被替换代使用过的操作 ID，迟到的换钥请求会被拒绝。确认当前状态后，新的变更应分配新 ID。空目录跨主机恢复只知道归档当时已记录的操作，切换前先停用旧主机的自动化任务。
- 回退时在隔离目录用匹配的旧程序、旧配置、旧备份、Backup Key 和该代外部密钥恢复。核对备份水位以后的账务、审计和吊销差异，确定是否可切流。有新增写入时优先向前修复。

## 重绑、重包和轮换

以下是独立示例。使用当前有效配置和对应代的材料。目标配置只替换 Primary 路径。丢失旧 Primary 时仍需原配置，但不需要读取旧钥。

```sh
# 丢失 Primary，持完整数据和 Recovery
halro key recover-device --config local.yaml --target-config new-device.yaml \
  --recovery-key-file /run/recovery/key --operation-id rescue-01
# 计划更换 Primary，原 Primary 与 Recovery 都在
halro key rewrap --purpose primary --config local.yaml --target-config planned.yaml \
  --recovery-key-file /run/recovery/key --operation-id primary-01
# 丢失或计划更换 Recovery，使用当前 Primary 和新 Recovery
halro key rewrap --purpose recovery --config local.yaml \
  --recovery-key-file /run/next-recovery/key --operation-id recovery-01
# 轮换 DEK，提供当前两份材料
halro key rotate --config local.yaml --recovery-key-file /run/recovery/key \
  --operation-id rotate-01
```

计划重包保留会话和 DEK。救援重绑、还原和 DEK 轮换均使管理员会话和待处理 MFA 挑战失效。轮换重加密已保存的凭证和 TOTP，保留 Gateway Key。存在保留期内的失败捕获或 Provider 对象时，先处理其保留周期。Local 不提供自动清除选项。

## 备份与跨主机救援

```sh
halro backup create --config local.yaml --key-file /run/backup/key \
  --output /archives/local.hmbk
halro backup verify --file /archives/local.hmbk --key-file /run/backup/key
# 在新主机使用可信目标配置，指向新 Primary 和独立空数据子目录
halro backup restore --config target.yaml --file /archives/local.hmbk \
  --key-file /run/backup/key --confirm-backup-id "$BACKUP_ID" \
  --recovery-key-file /run/recovery/key --operation-id dr-01
```

`BACKUP_ID` 取自校验输出并与台账核对。Local 单机使用 v5，Replica 仍用 v4。记录每份归档的实例 ID、DEK 版本、两槽修订、描述摘要、外部密钥保管编号和数据水位。不要在台账保存密钥值。外层校验不能证明内层可解锁。普通还原在可信目标配置中提供归档当时的 Primary，省略 Recovery 和救援操作 ID。缺少当时的 Primary 时，应提供当时的 Recovery 和新的 Primary。丢失两条解锁路径后，Backup Key 单独无法恢复。

归档和可信目标配置均须位于目标数据目录之外。使用绝对路径提供独立的 Backup Key，按 Primary 同等要求保护其目录、属主和权限。归档创建时会复核用于备份的 YAML 与当前实例配置是否一致。原地覆盖还要求本次指定的解锁材料能验证现场的托管记录、实例身份及日志。旧代归档能解锁但现场无法通过验证时，保全现场，改用独立空目录恢复。

撤走 Recovery 与 Backup Key，保持隔离，检查恢复报告中重新启用的 Gateway Key ID 和被隔离的定价任务。撤销不应继续生效的 Key，核对审计和账本。确认普通、流式调用及结算后再放量。切换或恢复成功后重新备份并验证。

```sh
halro doctor --config target.yaml
halro audit verify --config target.yaml
halro ledger verify --config target.yaml
halro serve --config target.yaml
```

Docker 应挂载可写父卷，例如将卷挂到 `/var/lib/halro`，在该工作目录中使用 `./data`。不要直接把 `data` 设为卷根。一次性维护容器与服务容器使用相同用户、工作目录和配置映射。新空卷预置服务用户所有权，挂载时使用 `nocopy`。常驻容器只读挂入 Primary，按需给维护容器单独挂入其他密钥。保护整个父卷，包括保留目录和隐藏文件。

## 本轮证据

- macOS ARM64 上使用 v0.21.2、v0.22.0、v0.22.2 实际程序生成 File 实例。只读配置、相对路径、自定义数据库名、外置 File 和两次轮换后迁移通过。DEK 版本保持 3，包装代从 1 开始。旧程序与旧配置拒绝写入。三个版本各自以旧 File 备份在独立目录完成回退并验证原 Gateway Key。
- 三个来源分别还原迁移后、Recovery 重包后、DEK 轮换后的归档。旧读取器、错代密钥、错误 ID、损坏归档、另一实例目标和只提供外层密钥均有拒绝测试。轮换后 DEK 版本为 4，包装代为 2。
- [生命周期回归](../../internal/app/local_lifecycle_test.go) 在持久化意图、压缩、交换前后及父目录同步后让子进程直接退出。相同 ID 续做只产生一条迁移完成审计。另有模拟磁盘满、争锁、锁别名、保留文件、会话清理、TOTP 和日志代次测试。
- macOS → Docker Desktop 的 Linux ARM64 虚拟机 → macOS。目标使用独立命名卷、不同元数据文件名和新 Primary，未提供原 Primary 或 File 密钥。两个重建的容器均用原 Gateway Key 通过隔离网络中的 HTTPS 普通和流式模拟请求。认证账本序号从 0 到 10 再到 20。Linux 轮换至 DEK 版本 5 后重新备份，反向恢复校验 20 条记录及审计链。另在 Linux 独立卷完成 File 迁移、并发服务争锁、换钥和只挂 Primary 的冷启动。
- 提交前使用仓库根目录的 Dockerfile 构建完整的 `linux/arm64` 和 `linux/amd64` 开发镜像，包含 Node 前端构建、Go 编译和 distroless 运行层。两种镜像都通过上述双向恢复、容器重建及离线迁移演练。使用镜像内置入口和健康检查，未挂入外部 Halro 程序。容器以 `65532:65532` 和只读根文件系统运行。只提供外层 Backup Key 时恢复被拒绝，提供对应 Recovery 和新 Primary 后恢复成功，相同操作 ID 重试结果一致。
- 两种架构均在同一台 Mac 的 Docker Desktop 中验证，AMD64 经模拟执行。未使用第二台物理主机、生产数据或付费供应商。退出测试与错误注入没有模拟真实物理断电和存储设备故障。这些镜像只用于本地验证，未发布。

## P1-B 独立复审与修复

评审基线为本工作树在 P1-B 实施完成时的未提交快照，包含 P1-A。以下问题均在隔离夹具上复现。修复保留 File 默认值，现有用户无需切换托管方式。验证只使用合成材料。

| 优先级 | 触发条件与原影响 | 修复与回归证据 |
| --- | --- | --- |
| 高 | 外置后仍残留旧裸钥、Primary 或 Recovery 副本，整目录迁移会带入副本 | [预检](../../internal/app/local_migration.go#L172)与候选检查拒绝，原件不变。[四组残留测试](../../internal/app/local_review_test.go#L22) |
| 高 | 准备期间临时换挂密钥再切回、改写 YAML 或移走候选账本，原检查仍可发布。交换后目录变化也能清除中断记录 | [实际包装](../../internal/app/local_change.go#L434)核对本次请求的材料，发布前重读配置，持久记录并复核候选摘要，确认完成前检查两代。[发布变化测试](../../internal/app/local_review_test.go#L56) |
| 高 | 仅凭实例 ID 可能覆盖托管记录损坏的目标。恢复输入位于目标目录时，原地交换会移走重试材料 | [现场验证](../../internal/app/local_change.go#L72)与[恢复入口](../../internal/app/local_archive.go#L88)在交换前拒绝，同时比较归档全部元数据信息及事务号。[目标与快照测试](../../internal/app/local_review_test.go#L126) |
| 高 | 回退到轮换前的归档会丢失轮换回执，重复命令可重新生成 DEK | [保留已用 ID](../../internal/app/local_change.go#L309)，不重放旧结果。[回退、延迟重试和新请求](../../internal/app/local_review_test.go#L190) |
| 高 | 底层备份调用传入错误配置路径时，其他文件可能被作为 YAML 归档。新格式曾允许创建不完整归档 | [保存核对过的配置快照](../../internal/app/local_archive.go#L25)，使用独立私有密钥文件，v5 读写共用[格式检查](../../internal/backup/archive.go#L420)。[归档测试](../../internal/backup/archive_test.go#L228)和[硬链接测试](../../cmd/halro/main_test.go#L636) |
| 高 | 已存在的排队请求文件若封装为结果对象，只检查路径会发布无法使用的请求 | [复用网关读取逻辑](../../internal/gateway/inference_resources_store.go#L246)校验对象归属和用途，随即清理明文。[迁移、轮换保护、备份和异机救援测试](../../internal/app/local_review_test.go#L213) |

发布前新增的全目录内容校验会增加离线读取量。校验 Provider 对象时还会按对象读取和解密，维护窗口应按实际数据量预留。本轮没有测量生产规模的耗时和峰值内存。运行时请求路径没有新增密钥读取。

可在仓库根目录复验核心用例。跨版本测试需为每次运行指定一个可信旧程序的绝对路径。

```sh
go test -count=1 ./internal/app ./internal/backup ./cmd/halro -run '^TestLocal'
go test -race -count=1 ./internal/app ./internal/store/lock -run '^TestLocal'
HALRO_LEGACY_BINARY="$OLD_HALRO" go test -count=1 -v ./internal/app -run '^TestLocalCustodyLegacyBinary$'
```
