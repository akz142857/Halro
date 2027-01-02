# Local 双槽托管 P1-A 验证记录

> 本文保留 P1-A 与早期预检的历史验证结论。当前离线迁移、重绑、轮换和归档恢复请参阅 [P1-B 操作与验证记录](local-key-custody-p1b.zh-CN.md)。

基线为 Halro `a4ebe21b`。本次验证使用 macOS ARM64、Go 1.26.12、独立临时目录、合成密钥和回环监听地址。没有接入真实模型或生产数据。

**P1-A 只允许新建隔离测试实例。** 新安装仍默认使用 File。升级沿用已有配置、主密钥和数据目录。现有 File、KMS、HA 实例不要修改模式。P1-A 当时不支持备份、归档恢复、旧实例迁移、换钥或设备救援。丢失 Primary 后，该阶段无法用 Recovery 恢复服务。

## 如何复验

为测试账号分别准备两个私有目录，每个目录权限为 `0700`，各放置一个独立生成的 32 字节随机文件，权限为 `0600` 或只读 `0400`。文件须由服务账号持有，无符号链接或硬链接。两个目录均在工作目录、配置目录和数据目录之外。另行保管 Backup Key。操作者应检查宿主机挂载源及保管边界。

从当前可用的单机配置副本开始，为演练分配空的测试数据目录和独立端口。完整替换 `storage` 段，删除原有的 `master_key.file` 和 KMS 字段。下例路径仅用于说明。

```yaml
storage:
  data_dir: /var/lib/halro-lab/data
  metadata_file: halro.db
  master_key:
    mode: local
    local:
      primary_file: /run/halro-primary/primary.key
```

在离线、无其他写入者的条件下执行以下命令。

```sh
halro config check --config /etc/halro-lab/config.yaml
halro init --config /etc/halro-lab/config.yaml --recovery-key-file /run/halro-recovery/recovery.key
```

检查 `instance_id`、`key_version`、`wrapping_generation` 和两项验证结果。撤走 Recovery 挂载，保留 Primary，再执行以下命令。

```sh
halro init --if-needed --config /etc/halro-lab/config.yaml
halro key slot status --config /etc/halro-lab/config.yaml
halro doctor --config /etc/halro-lab/config.yaml
halro audit verify --config /etc/halro-lab/config.yaml
halro serve --config /etc/halro-lab/config.yaml
```

重复初始化只检查完整实例。此时 `initialized=false`，`recovery_verified=false` 表示本次未加载离线密钥。槽上的时间戳记录此前的验证时间，不能证明当前恢复材料可取回。空实例没有已认证的账本记录或用量清单，不将其计为账务恢复成功。

## 数据边界

- 同一随机 DEK 分别由两个文件密钥包装。封装使用 Go 标准库的 [NewGCMWithRandomNonce](https://pkg.go.dev/crypto/cipher#NewGCMWithRandomNonce)。v1 认证数据的有序编码由 `TestLocalBindingAuthenticatesIndependentGenerations` 固定。实例、槽、用途、提供方、DEK 版本与包装代次分别绑定。路径、主机名和描述修订不进入单槽认证数据。
- 两次独立解锁均校验 Vault。完整槽描述、授权密钥环、实例标识、格式版本及审计、账本、元数据日志的加密信封另由 Vault 封存校验摘要。启动仅使用 Primary，也能拒绝 Recovery 密文被替换的实例。没有通过外部见证防止整份一致快照回滚。
- 初始化持父目录发布锁，在同级临时目录完成两次槽验证、四条审计记录和独立重开校验，完成后一次改名发布。禁止自动生成替代密钥。保留整个数据目录，包括隐藏项。
- 普通元数据仍为 schema 44。Local 专用版本的高 32 位记录读取格式 1，低 32 位为 44。旧程序拒绝更新该库。后续元数据升级须显式支持 Local。
- **禁止删除或改变 `.halro.lock/`。** Local 在该目录上持有独占锁。旧程序要求同名普通文件，因而在替换目录前停止。这个边界也保护不读取目标库就能执行切换的旧恢复命令。若人为删除该目录，版本保护仍能阻止旧程序写数据库，无法保证拦住旧工具对整个目录的替换。本机制不限制拥有宿主机写权限的操作者。

## 复验证据

| 范围 | 观察结果 |
| --- | --- |
| v0.21.2、v0.22.0、v0.22.2 File 升级 | 三版实际程序分别初始化并创建测试账户、Provider、路由、Gateway Key 和备份。新程序沿用只读配置、相对路径和自定义数据库名，原密钥内容保持不变。原 Gateway Key 可查询模型。主密钥外置后，历史归档可恢复到空目录，重启及诊断通过 |
| 旧程序误写 | 旧程序用真实 File 配置和匹配测试 DEK 的裸钥访问 Local。启动、管理员操作、Gateway Key、轮换、备份、账本、用量、定价和路由入口在锁或版本检查停止。使用各自合法的旧归档、Backup Key 和旧 File 密钥执行恢复，被挡在目标切换前。逐文件比较 Local 数据未变 |
| 旧版幂等检查 | v0.21.2 和 v0.22.0 的 `init --if-needed` 只检查文件是否存在，可能成功返回 unchanged。两版均无数据写入。v0.22.2 明确拒绝，不能用旧命令的退出码判断 Local 是否可服务 |
| Local 运行 | 移除 Recovery 后，管理员初始化、模拟 Provider、两种启动命令、原 Gateway Key 访问模型列表、诊断和审计校验通过。Primary 缺失、错误或误用 Recovery 时，八个入口共 24 次被拒绝，数据文件未变。重新挂载原 Primary 后原 Gateway Key 仍可用 |
| 失败和并发 | 错误权限、链接、复用、错代、密钥和信封篡改均被拒绝。失败不发布候选实例。两个并发初始化只有一个成功。测试还搜索了合成数据树，未发现明文 DEK、外部密钥及其路径 |

使用以下命令复测。最后一项需要指定可信的历史版本程序，每个版本分别执行一次。未指定程序时仅该用例跳过。

```sh
go test -count=1 ./internal/masterkey ./internal/app -run '^TestLocal(Binding|Custody)'
go test -race -count=1 ./internal/app -run '^TestLocalCustody'
HALRO_LEGACY_BINARY=/absolute/path/to/halro go test -count=1 ./internal/app -run '^TestLocalCustodyLegacyBinary$' -v
```

容器删建结果见后文。本次没有进行 Local 跨主机恢复、真实 KMS/HA 部署、断电或磁盘耗尽演练。P0 的 File 灾备结果不适用于 Local。

## P1-A 复审与修复

以下结果取自同一基线的后续修复。仅使用临时合成实例。先运行失败用例，再以同一输入验证修复。风险等级按误写和数据丢失后果判断。

| 风险 | 复现与影响 | 修复与回归 |
| --- | --- | --- |
| 高 | 漏拷隐藏锁目录，再以另一套 File 密钥及其合法备份恢复到 Local 路径，原实现会替换整个目录 | [目标版本检查](../../internal/app/backup.go#L1318) 在创建 PID 文件前与持发布锁时各执行一次。新建 Local 另存可见标记 `audit/halro-local-custody-v1`。测试 `TestLocalCustodyFileRestoreWithoutHiddenLock` 同时覆盖丢失隐藏锁与丢失两处文件标记，按配置定位的数据库仍可阻止切换 |
| 高 | 数据锁是符号链接或硬链接时，写 PID 会截断被引用的普通文件 | [锁文件检查](../../internal/store/lock/lock_unix.go#L41) 拒绝跟随链接，核验打开句柄的类型和链接数，并传播截断失败。回归 `TestDataLockRefusesAliases` 比较受影响文件原文 |
| 高 | 截断审计、损坏元数据日志、留下账本残帧，或删除凭证表、残留日志代次切换意图，幂等初始化仍可报告完整 | [离线快照核验](../../internal/app/local_custody.go#L149) 复用审计与账本检查，并要求已认证日志与数据库的代次及水位一致。[投影检查](../../internal/store/bolt/local_custody.go#L23) 复用必需表清单，拒绝未完成的代次切换。回归 `TestLocalCustodyIfNeededRequiresCompleteSnapshot` 逐文件比较拒绝前后的内容。正常启动仍允许既有日志重放 |
| 高 | 用全零占位文件作为包装密钥也能完成初始化 | [Local 密钥读取](../../internal/masterkey/local.go#L37) 拒绝全零、非 0400/0600、复用及不安全文件。回归 `TestLocalCustodyInvalidMaterialNeverPublishes`。原 File 启动权限契约保持不变。程序无法证明操作者使用了可信随机源 |
| 中 | 已有实例同时传 `--if-needed` 和恢复文件时会忽略后者。离线定价预览也能在 Local 解锁前读取投影 | 拒绝冲突参数。Local 定价预览先验证 Primary。对较早的预览版数据，允许缺少新增可见标记，仍强制验证隐藏锁、版本及封存记录，不自动补写 |

新程序遇到目标数据库不可读、版本未知或比当前更新时会拒绝原地恢复。应保留现场，将匹配的历史备份恢复到独立空目录，核对账务、审计与业务状态后再切流。两处文件标记均丢失且配置也指向其他数据库名时，没有可靠依据识别任意遗留目录。已发布旧程序不认识新增标记，复制时仍须包括整个 `.halro.lock/`。

### Docker 复测

本轮将当前 Linux ARM64 静态二进制只读挂入仓库采用的 distroless 运行基础镜像，以 `65532:65532` 和独立命名卷、只读根文件系统、无外部网络运行。数据卷挂在 `/var/lib/halro`，数据目录是卷内的 `data` 子目录。这样同一文件系统上的父目录可以放发布锁和候选目录。只挂单个数据子目录并让其父目录只读不满足发布条件。

- 裸运行镜像第一次挂载空卷时出现发布锁权限不足。给专用空卷预置服务用户所有权及 `0700`，挂载时使用 `nocopy` 保留权限，重新验证全空卷可初始化，无须占位文件。不要对存量数据卷递归改权限。
- 初始化使用独立的只读 Primary 和 Recovery。之后移除 Recovery，先后创建两个服务容器，均通过容器内健康检查。停服后以只读数据卷执行 `init --if-needed`，实例 ID 相同，未重新初始化。缺少 Primary 时拒绝。
- 另一套 File 卷以只读方式挂载后完成迁移预检。所有临时卷已清理。没有构建正式发行镜像，也未演练跨主机 Local 恢复。

## P1-B 首步，离线迁移预检

该阶段的[命令入口](../../cmd/halro/main.go) 和 [预检实现](../../internal/app/local_migration.go#L42) 仅接受显式 `--dry-run`。先用原模式升级和验证，停止服务，完成 File 主密钥外置。保留原配置，另存目标配置副本，仅修改 `storage.master_key` 为上文的 Local 设置，两个配置按同一工作目录解析。预置独立的 Primary，按需临时提供 Recovery。

```sh
halro key migrate --dry-run --config /etc/halro/file.yaml --target-config /etc/halro/local.yaml
halro key migrate --dry-run --config /etc/halro/file.yaml --target-config /etc/halro/local.yaml \
  --recovery-key-file /run/halro-recovery/recovery.key
```

- 只读检查已存在的锁、单机模式、版本、密钥及路径独立性、未完成操作、Vault、日志、账本和审计。报告保留当前 DEK 代与实例 ID。缺少实例 ID 时仅返回 `would_seed_instance_id=true`。连续完成两次 File 轮换后，`key_version=3`，计划包装代为 1。
- `material_checked` 只代表本次材料检查。未提供 Recovery 时为 `not_supplied`。没有生成包装、验证双槽解锁、验证备份或确认旧裸钥已隔离。候选空间仅按文件逻辑大小估算，未预留空间，仍需考虑文件系统开销、配额及日志增长。
- v0.21.2、v0.22.0、v0.22.2 三版实际程序建立的 File 数据，升级并外置主密钥后，两种预检都通过。预检前后所有测试文件内容和修改时间相同。原 File 配置重启后 Gateway Key 可用。拒绝未指定 dry-run、apply、占锁、HA、配置漂移、复用密钥、损坏投影和未清理的轮换桥。
- **预检后继续使用原 File 配置。** 该阶段未开放实际迁移、重绑、重新包装、Local 轮换或 Local 归档恢复。存在旧裸钥时应按同代 DEK 保管。迁移本身不能撤销旧副本。
