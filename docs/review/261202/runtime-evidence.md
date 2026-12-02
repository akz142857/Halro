# Halro `v0.18.0`（`9649ecb8`）S0/S2/S3 运行与自动化证据日志

> **采集日期**：2026-12-02
> **绑定精确 SHA**：`9649ecb8e2006769a42bdb56da7c159984f60a36`（tag `v0.18.0`，工作区仅新增 `docs/review/261202/`，零业务代码修改）

---

## 1. S0 环境与工具链基线

| 字段 | 实测值 |
| --- | --- |
| Git SHA / 分支 | `9649ecb8e2006769a42bdb56da7c159984f60a36` (`main` / `v0.18.0`) |
| 操作系统 / 架构 | macOS Darwin 27.3.0 `arm64`（Apple M4, 10 CPUs, 24 GiB RAM） |
| Go 工具链 | `go1.26.11 darwin/arm64` |
| Node / npm | `v24.18.0` / `11.16.0` *(注：CI 锁定 Node 22.23.5 重建 `internal/webui/dist`，本轮未重写已提交 bundle)* |
| 文件描述符软上限 | `ulimit -n = 1048575` |
| 沙箱限制说明 | 标准沙箱禁止 loopback TCP `connect`（`operation not permitted`），故需 loopback TCP 连接的测试标记 `BLOCKED (sandbox)`，不伪造通过。 |

---

## 2. S2 自动化测试、竞态检测与静态门禁（证据等级 E2）

| 检查项 | 命令 | 结果 | 详情 |
| --- | --- | :---: | --- |
| Go `-race` 波次 1（8 包） | `go test -race -count=1 ./internal/routegate/ ./internal/budget/ ./internal/limiter/ ./internal/tokenguard/ ./internal/sourcelimit/ ./internal/keylimit/ ./internal/sse/ ./internal/redaction/` | **PASS** | 8/8 包通过，零竞态（总耗时 ~13.6s） |
| Go `-race` 波次 2（8 包） | `go test -race -count=1 ./internal/gateway/ ./internal/gatewayapi/ ./internal/store/bolt/ ./internal/ledger/ ./internal/replication/ ./internal/safetransport/ ./internal/adminauth/ ./internal/auth/` | **7 PASS / 1 BLOCKED** | `gateway`(32.1s)、`gatewayapi`(1.6s)、`store/bolt`(58.7s)、`ledger`(148.4s)、`safetransport`(1.5s)、`adminauth`(7.3s)、`auth`(1.5s) 全部零竞态通过；`replication` 仅 2 个 loopback TCP 用例因沙箱阻断 `connect: operation not permitted` |
| Go 静态分析 | `go vet ./...` | **PASS** | 退出码 0 |
| 可观测性与发布契约校验（D8 执行） | `go test -count=1 ./deploy/observability/ ./internal/backup/` + `python3 -m unittest tools/release/test_release_workflow_contract.py` | **PASS** | Runbook 链接、Schema 与 8/8 Fuzz 目标双向 CI 契约全部通过 |
| 前端定向 Vitest（7 文件） | `cd web && npx vitest run src/design-system.test.ts src/i18n/i18n.test.tsx src/accessibility.test.tsx src/pages/ProvidersPage.test.tsx src/pages/ProjectsPage.test.tsx src/pages/DeploymentsPage.test.tsx src/pages/readOnlyRole.test.tsx` | **PASS** | 7 文件 / **296 tests passed** (3.85s) |
| 前端包体门禁 | `cd web && npm run check:bundle` | **PASS** | Initial bundle: **259,635 bytes gzip**（7 entry assets + heaviest locale；预算 500 KiB） |
| 前端零存储/密文扫描 | `cd web && npm run check:artifacts` | **PASS** | `Browser artifact secret scan: 35 files clean`（零 `localStorage`/`sessionStorage`/`indexedDB`/source maps/secret canaries） |

---

## 3. S2 同机微基准基线（Apple M4 · `GOMAXPROCS=4` · `-count=3`）

> 命令：`GOMAXPROCS=4 go test -run=^$ -bench='...' -benchmem -count=3 ./internal/provider ./internal/limiter ./internal/tokenguard ./internal/redaction ./internal/ledger ./internal/budget ./internal/store/bolt`

| 基准项 | 中位延迟 (`ns/op`) | 吞吐 / 批量 | 堆分配 (`B/op` · `allocs/op`) | 观察解读 |
| --- | ---: | --- | ---: | --- |
| `BenchmarkRegistryResolveCandidates-4` | **5,589 ns** | — | `18,640 B` · `41 allocs` | 每次路由解析深拷贝 `CapabilityEvidence` map（`H-26`） |
| `BenchmarkProjectAdmission/unlimited-4` | **115.1 ns** | — | `200 B` · `5 allocs` | 含 `LoadOrStore(&projectState{})` 热路径堆分配 |
| `BenchmarkProjectAdmission/limited-4` | **142.5 ns** | — | `200 B` · `5 allocs` | 稳定亚微秒 |
| `BenchmarkProjectAdmissionContended-4` | **319.0 ns** | — | `200 B` · `5 allocs` | 锁竞争下约 2.2× 放大 |
| `BenchmarkAdmit/fixed-4` | **172.2 ns** | — | `64 B` · `2 allocs` | 高效；未启 `UniqueIPsPerMinute` 时可再降 |
| `BenchmarkAdmit/ewma-4` | **194.0 ns** | — | `64 B` · `2 allocs` | 与 fixed 接近 |
| `BenchmarkStandardRedaction-4` | **82,071 ns** | `11.22 MB/s` | `13,737 B` · `32 allocs` | — |
| `BenchmarkRollingRedaction-4` | **19,275 ns** | `12.66 MB/s` | `18,074 B` · `79 allocs` | — |
| `BenchmarkConcurrentAppend/appenders=1-4` | **6,039,501 ns** | `165.6 events/s` | `60,234 B` · `18 allocs` | macOS APFS `F_FULLFSYNC` ~6ms 物理落盘成本 |
| `BenchmarkConcurrentAppend/appenders=64-4` | **210,531 ns** | `4,750 events/s` (`32/batch`) | `5,321 B` · `18 allocs` | 组提交显著摊薄 fsync |
| `BenchmarkConcurrentAppend/appenders=256-4` | **63,660 ns** | `15,709 events/s` (`64/batch`) | `4,386 B` · `18 allocs` | — |
| `BenchmarkRequestLifecycle/projects=1/workers=64-4` | **728,588 ns** | `1,373 req/s` (`6,863 ev/s`) | `57,865 B` · `162 allocs` | 受 `applyMu` + `Broadcast()` 惊群制约（`H-13`） |
| `BenchmarkRequestLifecycle/projects=64/workers=64-4` | **634,006 ns** | `1,577 req/s` (`7,886 ev/s`) | `57,554 B` · `162 allocs` | ADR 0018 跨项目无明显劣化 |
| `BenchmarkDeploymentPricePinCeiling/workers=1-4` | **27,028,469 ns** | `37.0 attempts/s` | `88,610 B` · `511 allocs` | **单并发每次尝试仅价格钉 Prepare+Commit 即耗时 ~27 ms / 511 allocs**（`H-16`） |
| `BenchmarkDeploymentPricePinCeiling/workers=64-4` | **910,709 ns** | `1,098 attempts/s` | `28,063 B` · `316 allocs` | 64 并发下批处理吞吐 ~1.1k attempts/s |

---

## 4. S3 真二进制、Fuzz 与备份/恢复演练（证据等级 E3）

| 演练项 | 结果 | 关键观察与证据 |
| --- | :---: | --- |
| 二进制构建 (`go build ./cmd/halro`) | **PASS** | 成功产出隔离测试二进制并运行 `halro version`（`tzdata: 2026f`） |
| `halro init` + `config check` + `doctor` | **PASS** | 隔离目录 `/tmp/halro-review-261202/run` 初始化成功；`doctor` 27 项检查通过（`healthy: true`, `vault_status: verified`, `bbolt schema v43`, `metadata_journal epoch 1 seq 5`）+ 5 条 Advisor 规则完整输出 |
| `ledger verify` / `usage verify`（空目录） | **PASS (Fail-Closed)** | 按设计 fail-closed 返回非零退出码与清晰提示（区分“未记账”与“WAL/Usage 被恶意擦除”） |
| `audit verify` + `route suspensions` | **PASS** | 退出码 0，`records: 0` / `{"items":[]}` |
| 加密备份与校验 (`backup create` → `backup verify`) | **PASS（且实证 `D8-F-02`）** | 成功生成并校验 `bkp_6d1c1273159f8efa92f57a0df5aec051`（`format_version: 3`, 6 核心文件全 SHA-256 校验）。**实机输出直接印证 `D8-F-02`**：备份 Manifest 记录 `schema_version: 43, ledger_feature_epoch: 5, minimum_ledger_reader_version: "v5"`（未推进至 Epoch 6 / `"v6"`） |
| 隔离恢复与恢复后 `doctor` (`restore` → `doctor`) | **PASS** | 独立目录 `/tmp/halro-review-261202/restore` 恢复成功，自动保留前目录回滚快照，`vault_verified: true`，`metadata_journal` 正确切升至 `epoch 2 authenticated through sequence 0`，恢复后 `doctor` `healthy: true` |
| Fuzz 冒烟 (`internal/sse` `FuzzDecoderNeverPanics`, 5s) | **PASS** | 10 workers 执行 **1,542,474 次（307,235/s）**，发现 3 个新语料，零 panic |
| 千并发 SSE 压力测试 (`HALRO_STRESS=1`) | **BLOCKED (Sandbox)** | 沙箱禁止 loopback TCP `connect`，0/1000 流建立；须在非沙箱宿主或 CI 补跑 |
| 24 小时 `release_24h` 长稳 / 真实浏览器旅程 | **UNVERIFIED** | 需非沙箱浏览器与 24h 长稳环境在 S5 整改后补齐 |
