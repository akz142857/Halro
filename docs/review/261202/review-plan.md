# Halro 全仓专业评审方案与跟踪清单（`v0.18.0` 基线）

> **文档性质**：可执行、可跟踪的跨专业全仓评审方案（覆盖安全、性能、架构、合理性、交互、流控、并发与账务持久化）
>
> **制定日期**：2026-12-02
>
> **冻结候选基线**：`v0.18.0` · Commit `9649ecb8`（`main` 分支，工作区干净）
>
> **评审编号前缀**：`261202`（发现编号统一采用 `261202-F-01` 起顺序分配；候选热点采用 `261202-H-01` ~ `261202-H-28`）
>
> **程序衔接**：角色独立性与两段式对抗证伪沿用 [`docs/review/README.md`](../README.md)；证据阶梯（E0–E4）、严重度（P0–P3）、硬门禁与裁决规则沿用 [`docs/review/milestone-professional-review-plan.zh-CN.md`](../milestone-professional-review-plan.zh-CN.md)；测试执行纪律严格遵循 [`AGENTS.md`](../../../AGENTS.md)。

---

## 0. 评审总览与跟踪看板

### 0.1 为什么要做本轮全仓评审

自上一次跨模块深度评审（[`261017`](../261017/review-report.md)，`v0.8.5` → `v0.9.0` 区间）以来，Halro 已连续演进 9 个次版本（`v0.10.0` → `v0.18.0`），核心变化跨度极大：

1. **存储与账务演化**：Ledger 升级至 Authenticated Epoch 6、Usage 导出升级至 Schema 11、Metadata DB 为 Schema 43；新增 `history.db`、`archive.db`、`metadata.journal`、`boltreopen`、热状态上限（`128 MiB`）及延迟结算/分时/缓存写入计价。
2. **流控与路由复杂度跃升**：形成 7 层准入与背压链路（Pre-Auth `sourcelimit` → Pre-Body `Guard` → `keylimit` → `RouteGate` 4-Scope 挂起与探活 → `TokenGuard` + EWMA → Project `limiter` → `HotState`/双轨预算/Deferred Queue）。
3. **HA 能力回归与多端形态**：Primary/Replica 同步复制（`internal/replication`）、`halro-ha-health` 外部评估器、36 个 Provider Profile（27 开放 / 8 预留 Withheld / 1 订阅门控）与 3 个可执行二进制并存。
4. **控制台持续重构**：12 个主页面 + 9 个 Settings 子页 + `261104` 界面精简，但尚未以“全系统安全 × 性能 × 并发 × 流控 × 交互 × 合理性”视角做端到端横断体检。

### 0.2 阶段执行进度跟踪

| 阶段 | 名称 | 核心产出 | 目标状态 | 当前状态 | 负责人 | 更新日期 |
| --- | --- | --- | --- | --- | --- | --- |
| **S0** | 范围冻结与基线确认 | 确认 SHA `9649ecb8`、工具链、热点目录 | 冻结完成 | **`DONE`** | Master Agent | 2026-12-02 |
| **S1** | 8 大专业域独立桌面评审 | 各域独立发现报告（不共享中间结论） | 8 域提交 | **`DONE`** | D1–D8 独立 Agent | 2026-12-02 |
| **S2** | 定向测试与微基准验证 | 定向 Go/Vitest、`benchstat`、`-race` | 绑定同 SHA | **`DONE`**（详见 [`runtime-evidence.md`](runtime-evidence.md)） | Master Agent | 2026-12-02 |
| **S3** | 实机、故障、并发与浏览器实测 | 真二进制、千并发 SSE、备份恢复、浏览器旅程 | 覆盖高危路径 | **`PARTIAL`**（真二进制/备份恢复/Fuzz PASS；loopback 压测与真浏览器受沙箱限制待补） | Master Agent | 2026-12-02 |
| **S4** | P0/P1 与争议项对抗证伪 | 独立证伪裁决 `CONFIRMED/PARTIAL/REFUTED` | 全部 P0/P1 裁决 | **`DONE`**（19 项裁决，详见 [`adversarial-verdicts.md`](adversarial-verdicts.md)） | S4 Verifier A–D | 2026-12-02 |
| **S5** | 整改排期与回归复验 | 关联 Issue/PR、反向验证、回归测试 | P0/P1 清零 | **`DONE (P0/P1 清零)`**（Wave 0 8/8 + Wave 1 6/6，共 **14/14 项 P0/P1 全部修复并通过 `-race` / Vitest 回归**；剩余 25 项 P2 / 5 项 P3 按 Wave 2–3 排期） | Antigravity | 2026-12-02 |
| **S6** | 最终门禁、评分与决策归档 | `make full-check`、评分卡、`GO/NO-GO` | 签字归档 | `READY FOR FULL GATE`（待推送前跑 `make full-check` 及 Wave 2/3 取舍） | 人类决策人 | 2026-12-02 |

### 0.3 八大专业评审域看板与评分卡

> **覆盖率与裁决规则**：有效覆盖率 < 80% 不输出数值总分（最高 `NOT READY`）；三个**关键域**（安全、并发、账务与持久化）须各自 ≥ 4.0 分且 `UNVERIFIED` 项不得留在关键域；任意硬门禁命中即强制 `NO-GO`。完整裁决报告见 [`review-report.md`](review-report.md)。

| 域 ID | 专业评审域 | 权重 | 关键域 | 最高证据等级目标 | 当前状态 | 得分 (0–5) | P0 / P1 / P2 / P3 | 评审人 |
| --- | --- | ---: | :---: | :---: | :---: | :---: | :---: | --- |
| **D1** | 安全与隐私（Security） | 16% | **是** | E3 / E2 | **`FAIL`** | **3.0** | 0 / 4 / 7 / 1 | D1 Agent + Verifier A |
| **D2** | 流控与准入治理（Flow Control） | 14% | 否 | E3 / E2 | **`FAIL`** | **2.8** | 0 / 4 / 4 / 1 | D2 Agent + Verifier B |
| **D3** | 并发、状态机与生命周期（Concurrency） | 14% | **是** | E3 (`-race`/stress) | **`FAIL`** | **2.5** | 1* / 3 / 3 / 1 | D3 Agent + Verifier C |
| **D4** | 性能与容量（Performance & Capacity） | 12% | 否 | E3 (`benchstat`/soak) | **`FAIL`** | **3.0** | 1* / 0 / 4 / 1 | D4 Agent + Verifier C |
| **D5** | 架构与演化治理（Architecture） | 12% | 否 | E1 / E2 | **`PASS WITH COND.`** | **3.5** | 0 / 0 / 2 / 1 | D5 Agent |
| **D6** | 合理性与一致性（Rationality & Coherence） | 10% | 否 | E1 / E2 | **`PASS WITH COND.`** | **2.8** | 0 / 0 / 2 / 0 | D6 Agent |
| **D7** | 前端控制台与交互（UX & Interaction） | 12% | 否 | E3 (真实浏览器) | **`FAIL`** | **3.0** | 0 / 1 / 4 / 1 | D7 Agent + Verifier D |
| **D8** | 账务、持久化、恢复与运维（Durability & SRE） | 10% | **是** | E3 (真二进制演练) | **`FAIL`** | **3.0** | 1* / 1 / 3 / 0 | D8 Agent + Verifier C |
| **合计** | **全仓去重综合评估（覆盖率 100%）** | **100%** | 3 关键域 | — | **`NO-GO`** | **58.84 / 100** | **1 / 13 / 25 / 5** | Master Agent |

---

## 1. 系统全貌与评审对象地图（`v0.18.0` 真实快照）

### 1.1 代码库体量与核心拓扑

- **可执行二进制（3 个）**：
  - `cmd/halro`：主服务 + 21 个运维/诊断 CLI 子命令（`start`, `init`, `bootstrap`, `admin`, `key`, `backup`, `restore`, `pricing`, `usage`, `ledger`, `route`, `audit`, `metrics`, `ha-status`, `stats`, `doctor`, `serve`, `healthcheck`, `config`, `cluster`, `version`）。
  - `cmd/halro-deadman`：独立故障域外部看门狗（`internal/deadman`）。
  - `cmd/halro-ha-health`：只读 HA 外部健康评估器 + 内嵌前端 UI + 7 个离线取证/切换 CLI 模式（`internal/hahealth`）。
- **后端核心规模**：68 个 Go 包；其中 `internal/app` 包含 **105 个生产文件（39,653 LOC）+ 186 个测试文件**，`Runtime` 持有 75+ 字段并管理 **13 个常驻后台 Goroutine**。
- **网络监听面（4 个）**：
  1. `Server.GatewayListen`（默认 loopback `8080`）：OpenAI `/v1/*`、Anthropic `/v1/messages*`、Run Governance `/halro/v1/*`、`/health/*`。
  2. `Server.AdminListen`（默认 loopback `8081`）：`/admin/*` 内嵌 SPA、`/admin/api/v1/*`（~90 端点，含默认开启的 Developer Workbench 代理）。
  3. `Server.MetricsListen`（可选）：`/metrics`、`/ha/status`、`/ha/transitions`、`/audit/anchors`（支持独立 mTLS 与 `bearercred`）。
  4. `Replication.Listen`（HA 模式）：mTLS + SPKI Pinning + 集群密钥挑战的对等复制通道。
- **前端控制台规模**：React 19.3 + TypeScript 7.0 + Vite 8.3 + TanStack Query v5 + i18next（中/英）；**12 个懒加载主页面 + 9 个 Settings 子页**，构建产物内嵌至 `internal/webui/dist`（当前初始包 **259,635 B gzip** / 预算 **500 KiB**；893 个前端测试）。
- **Provider Profile 矩阵**：共 **36 个 Profile**（27 开放 / 8 Withheld / 1 订阅门控 `ProfileAnthropicSubscriptionMessages`），通过 5 个适配包（`openai`, `anthropic`, `bedrock`, `bedrockmantle`, `gemini`）实现，统一经 `provider.LegacyAdapterBridge` 包装。

### 1.2 数据面请求与 7 层流控全链路图

```mermaid
flowchart TD
    Client["Client / SDK"] --> Ingress["Gateway HTTP Server (ReadHeader 5s / Read 15s / MaxBody 10 MiB)"]
    Ingress --> MW1["recoverPanics + requireMemberStartup + WithArrival + WithWriteDeadline (15s)"]
    MW1 --> L1["Layer 1: sourcelimit (600 RPM/IP, IPv6 /64, 16384 cap + overflow)"]
    L1 --> L2["Layer 2: GuardOpenAI/Anthropic (Pre-Body Key Auth + min Project/Server MaxBytes)"]
    L2 --> L3["Auth / Scope / Model ACL / CIDR / Policy Snapshot + Layer 3: keylimit (non-inference)"]
    L3 --> CapRed["Capability Filter + Inbound Redaction + Token Estimate"]
    CapRed --> L4["Layer 4: RouteGate Filter (4 Scopes) + Round-Robin Ordering"]
    L4 --> L5["Layer 5: Idempotency Claim (Chat / Embeddings / Deferred Responses)"]
    L5 --> L6["Layer 6: Run Attribution + TokenGuard + Project limiter (RPM/TPM/Conc) + HotState Cap (128 MiB)"]
    L6 --> WALAccept["Ledger WAL: EventRequestAccepted"]
    WALAccept --> Ladder["Attempt Ladder (MaxAttemptsPerTarget=1, MaxTotalAttempts=4)"]
    Ladder --> A1["RouteGate Admit + Provider/Deployment Concurrency"]
    A1 --> A2["Pricing Pin Prepare (bbolt + metadata.journal)"]
    A2 --> A3["TokenGuard RecheckCost + Dual Budget/Run Reservation (WAL + HA WaitConfirmed)"]
    A3 --> A4["Pricing Pin Commit + AttemptStarted (WAL + HA WaitConfirmed)"]
    A4 --> SafeT["SafeTransport (DNS Pin + IPv4/6 SSRF Check + TLS 1.2+ + No Redirect)"]
    SafeT --> Upstream["Upstream Provider"]
    Upstream --> Settle["Outbound Redaction + SSE/Wire Render + AttemptSettled + RequestFinalized"]
    Settle --> Cleanup["Release Leases + Reconcile TPM + Async Usage/FailureCapture"]
```

### 1.3 九大持久化存储面与版本锚点

| 存储面 | 路径 / 载体 | 当前版本 | 权威性 | 认证与完整性 | 备份覆盖 |
| --- | --- | --- | --- | --- | :---: |
| 元数据库 | `halro.db` (bbolt) | Schema `43` | 投影（源自 Journal） | 5 类 Bucket 严格分类 + `HVLT` 校验 | 是 |
| 元数据日志 | `metadata.journal` | `HMJL` v1 | **元数据权威** | 逐帧 HMAC-SHA256 哈希链 | 是 |
| 记账账本 | `ledger/` 分段 WAL | `HLDG` Epoch `6` (读 `>=4`) | **账务权威** | CRC32（断尾）+ HMAC 哈希链 | 是 |
| 账本快照 | `ledger-state` (`state.snap`) | v2 | 启动加速缓存 | HMAC-SHA256 绑定 `ChainHead` | 否（可重建） |
| 审计日志 | `audit.log` | `HAUD` v1 | **审计权威** | 逐帧 HMAC 链 + 外部锚点 | 是 |
| 治理日志 | `governance.log` | v1 | **Outcome 权威** | 逐帧 HMAC 链 + bbolt 锚点 | 是 |
| 用量历史索引 | `history.db` (`boltreopen`) | Format `2` | 可重建派生库 | 逐行 HMAC-SHA256 + 水位提交 | 否（可重建） |
| 治理历史归档 | `archive.db` (`boltreopen`) | Format `1` | 绑定日志哈希归档 | 逐行 HMAC-SHA256 | 否（可重建） |
| 用量导出与对象 | `usage/` + `provider-objects/` + `failures/` | Export Schema `11` | 导出 / 密封正文 | Manifest SHA-256 / AES-256-GCM AAD | 前两者是；`failures/` 否 |

> HA 模式另增 `replication/ordering.journal`（`HLRORD01` v1）、`state.json` 与 `TransitionJournal`，成员握手二进制版本为 `2`。

---

## 2. 八大专业评审域深度检查清单

> 使用方式：评审人逐条核查并勾选 `- [x]`，每条结论必须在工作记录中标注 `文件:行号` 与证据等级（E1–E4）；发现问题一律登记进第 3 节追踪表或分配新 `261202-F-NN`。

### 域 1：安全与隐私（Security — 16% · 关键域）

#### 1.1 监听暴露与认证授权矩阵
- [ ] **SEC-01 Admin 登录 Argon2id 队列 DoS 面**：核查 `internal/adminauth/password.go:32-45` 的 2 槽全局信号量（无 context 取消/超时）与 Admin `http.Server` 无 `WriteTimeout` 的组合风险；验证分布式 IP 绕过单 IP `login_rpm: 5` 时是否导致 Goroutine 无限积压或合法管理员饿死。
- [ ] **SEC-02 Developer Workbench 默认开启风险**：核查 `internal/config/default.go:50`（`developer_workbench: "enabled"`）与 `internal/app/admin_developer.go:66-79` 的代理隔离（XFF 重写、Admin ctx 剥离、权限校验），评估 Admin 监听暴露至非回环地址时的数据面旁路风险。
- [ ] **SEC-03 Admin RBAC / CSRF / Origin / Step-Up 全端点遍历**：核查 `internal/app/admin_session.go:414-555` 与 `admin_stepup.go`，确认所有写端点（含新增的 AI Config、Transfer、Governance、Pricing、Egress Proxy）均经过 `requireAdminMutation`、`adminSameOrigin`、常量时间 CSRF 校验与 Revision 乐观锁，且 `read_only` 无法触发任何有副作用的端点（含 Webhook 测试、能力检测触发等）。
- [ ] **SEC-04 Gateway Key 作用域、CIDR 与 XFF 信任链**：核查 `internal/auth/`、`internal/gatewayapi/handler.go:878-908`、`internal/gateway/service.go:327-345`，验证 7 种 `GatewayScope`（尤其 `discovery ⇒ inference`、`run:attach`、`outcome:write`）无越权组合，且 `TrustProxyHeaders` + `TrustedProxyCIDRs` 在多级代理与畸形 XFF 下不可伪造 `SourceIP`。
- [ ] **SEC-05 Replica 节点只读认证与 TOTP 重放防线**：核查 `internal/app/admin_session.go` 的 `AuthenticateReadOnly` 与文件水位 `verifyReplicaTOTP`，验证主备切换或 Replica 并发登录时 TOTP 不可重放、升主后既有 Session 是否彻底失效。

#### 1.2 密钥生命周期、出网安全与敏感正文边界
- [ ] **SEC-06 Master Key / KMS Slots / HKDF / AAD 隔离**：核查 `internal/vault/`、`internal/masterkey/slots.go`、`internal/kms/awskms` 与 `internal/app/retained_ciphertext_rotation.go`，验证不同业务域密钥派生隔离、跨租户/跨资源密文不可移植，评估存在 `failures/` 或 `provider-objects/` 时 Master Key 无法轮换的运维安全影响。
- [ ] **SEC-07 SafeTransport SSRF 与 Egress Proxy 边界**：核查 `internal/safetransport/transport.go` 与 `http_connect.go`，验证 DNS Rebinding 防护、IPv4/IPv6/NAT64/6to4/Teredo/云元数据地址阻断、禁重定向、禁环境代理、CONNECT 32 KiB 响应头上限与 Basic 凭据内存清零；核查仅拨号 `addresses[0]` 是否带来双栈故障或可用性问题。
- [ ] **SEC-08 日志脱敏、跨分块流式 Redaction 与 ContentScan**：核查 `internal/safelog/`、`internal/redaction/stream.go`、`internal/gateway/service.go:2319-2443`（`nativeStreamGate`）与 `internal/contentscan/`，验证恶意构造的跨 chunk secret、JSON 转义序列、tool arguments、异常编码不会漏检，且不触发无界内存缓冲。
- [ ] **SEC-09 两大正文留存区与前端零存储红线**：核查 `internal/failurecapture/`（关闭后是否继续清理过期 `.hfc`、读取是否强制审计）与 `data/provider-objects/`（按资源+项目密封、deferred 输入即时擦除、Files 无项目数量上限的磁盘耗尽风险）；核查 `web/scripts/check-artifacts.mjs` 对 `localStorage`/`sessionStorage`/`indexedDB`/source map/secret canary 的扫描覆盖。
- [ ] **SEC-10 完整性链、审计批处理与 HA 未确认写入窗口**：核查 `internal/app/admin_session.go:676-700`（`flushAdminAuditBatches` 的 1ms sleep 与 `context.Background()`）、`ledger_chain_checkpoint`/`audit_checkpoint` 在崩溃前的尾截断窗口，以及 HA `unconfirmedMetadata`（`replication_runtime.go:71-79`）在本地已提交但 `WaitConfirmed` 超时期间的授权失效闭环。

---

### 域 2：流控与准入治理（Flow Control — 14%）

- [ ] **FLOW-01 7 层准入顺序与短路成本**：逐层核对 `sourcelimit` → `GuardOpenAI/Anthropic` → `keylimit` → `RouteGate` → `Idempotency` → `TokenGuard` + `limiter` + `HotState` → `Provider/Deployment Concurrency` + `Budget` 的真实执行序，确认未认证/超体/禁模/禁 CIDR 请求均在产生高昂计算或磁盘写之前被拒绝。
- [ ] **FLOW-02 固定窗 2× 边界尖峰与共享 Overflow 桶连坐**：核查 `internal/sourcelimit/limiter.go:88-124` 与 `internal/keylimit/limiter.go`，评估整分钟边界 2× 突发、IPv6 `/64` 聚合粒度、以及超过 16,384 源后攻击者填满共享 `overflow` 桶对正常新来源造成的连坐拒绝。
- [ ] **FLOW-03 Project Limiter 1 分钟满桶突发与 TPM 负债机制**：核查 `internal/limiter/manager.go:67-210`，评估 `capacity == 1 full minute RPM/TPM` 允许瞬间打满整分钟配额的合理性；验证 `Reconcile` 将 `tpm.tokens` 扣成负数后在多并发流式请求下的恢复与排队行为。
- [ ] **FLOW-04 Streaming / Embeddings 与 Unary 的流控分叉**：对照 `internal/gateway/service.go` 中 `executeGenerate`（`1332-1641`）与 `generateStream`（`2553+`）、`Embeddings`（`2774+`），核查后者为何在能力/脱敏校验**之前**做 `admitInferenceIdempotency`、缺失 `generationFailures` 全 429 聚合与 `retryableRefused` 标记、以及未跳过 `definitiveRateLimit` / `RetryAfter > retryMaxDelay` 的同目标重试。
- [ ] **FLOW-05 Token 预估偏差与流式超支风险**：核查 `service.go:3679-3729` 与 `budget/manager.go:1148-1158`，评估调用方省略 `max_tokens` 且项目未设 `MaxOutputTokens` 时默认按 `1024` token 预留但上游返回 `8k+` token 导致的单次预算/TPM 击穿幅度；核查流式中断无 usage 帧时的 `cappedOutputEstimate` 计费边界。
- [ ] **FLOW-06 RouteGate 4-Scope 状态机与重试放大**：核查 `internal/routegate/policy.go:107-146` 与 `service.go:1461-1608,2955-3012`，验证 429/额度耗尽/凭据失效/5xx/超时分别映射至正确 Scope、上游 `Retry-After` 上限（15m）与退避抖动是否合理、客户端取消（`context.Canceled`）是否绝不污染熔断器、以及 4 次重试期间持有并发槽跨 `waitRetry` sleep 的放大效应。
- [ ] **FLOW-07 Token Guard 异常检测与撤回一致性**：核查 `internal/tokenguard/manager.go:365-486`，验证 `RecheckCost` 在价格定档后是否严格 fail-closed、`Retract()` 在并发撤回/重试场景下是否不破坏 violation epoch 与 EWMA 基线、`Events()` 通道（cap 256）溢出时是否有可观测告警。
- [ ] **FLOW-08 Deferred Response 调度公平性与失败分类**：核查 `internal/gateway/deferred_response.go:136-175,588-774`，验证：(1) 单项目 TPM/并发饱和设置共享 `e.blocked` 是否导致其他健康项目遭遇全局 5s 调度退避；(2) `deferredRetryableFailure` 在执行阶段实际不可达（死代码）的影响；(3) 每 tick 全量读取所有 pending 记录的扩展上限。

---

### 域 3：并发、状态机与生命周期（Concurrency — 14% · 关键域）

- [ ] **CONC-01 RouteGate 热路径队头阻塞（高危）**：核查 `internal/routegate/gate.go:383,415` 与 `persistence.go:173-210`，确认每次 `Filter()`/`Admit()` 均通过 `defer g.flush()` 无条件争抢 `g.persist.mu` 并二次加锁 `g.mu`；压测有挂起落盘或 Admin `ClearDurable` 时全网关 P99 延迟抖动。
- [ ] **CONC-02 HA 批量元数据提交锁持网络等待（高危）**：核查 `internal/store/bolt/journal_entry.go:245-248`，确认 `commitBatch` 在 `s.batches.commit.Lock()` 保护下调用 `s.journal.WaitConfirmed(context.Background(), receipt)`；评估当批量包含需确认写入（如 `in_flight` 幂等或密钥撤销）且 Replica 网络抖动时，是否阻塞全系统无关价格钉与元数据写入。
- [ ] **CONC-03 Ledger Apply 序列化与 Broadcast 惊群**：核查 `internal/budget/manager.go:1493-1520`，评估 `m.applyCond.Broadcast()` 在高并发（64–256 worker）下唤醒全部等待 Goroutine 的 CPU/锁竞争开销，以及 `observers` 在 `applyMu` 内执行是否可能拖慢记账主线。
- [ ] **CONC-04 全局互斥锁与锁顺序全景审计**：绘制并审查全仓跨包锁顺序图（`projectAdmission.mu`、`LockDeploymentPricingShared`、`ledger.Log.mu`、`applyMu`、`routegate.persist.mu -> mu`、`providerConcurrency.mu -> deploymentConcurrency.mu`、`sourcelimit.mu`、`keylimit.mu`、`boltreopen.RWMutex`），确认无循环锁依赖、无持锁做网络 I/O（除已识别的 CONC-02）。
- [ ] **CONC-05 13 个常驻后台 Goroutine 与子系统 Worker 生命周期**：逐一核对 `internal/app/runtime.go:1137-1205` 启动的 13 个协程 + `writerLoop`、`runFailureCapture`、`alert.Dispatcher`、`store.batch`、`replication` 的退出信号、panic 恢复、背压丢弃策略与 `WaitGroup` 汇聚；重点审查 `runActiveDeploymentProbes`（`app/health.go:46-92`）单协程串行探测被慢上游拖死的风险。
- [ ] **CONC-06 流式 SSE 取消、写超时与终端错误边界**：核查 `internal/gatewayapi/handler.go:181,290,631-635,685-689`（确认 `messagesNativeStream`/`messagesStream` 写终态 error 事件前缺失 `SetWriteDeadline` 的慢客户端卡死风险），验证客户端断开后上游连接及时关闭、detached `cleanupTimeout` (10s) 结算不泄漏 Goroutine。
- [ ] **CONC-07 优雅停机、排空与动态重载**：核查 `internal/app/runtime.go:1785-2027` 的停机序（`draining` → HTTP 排空 → `shutdown_truncated_attempts_total` 落盘 → 后台协程退出 → HA `system.shutdown` 确认 → 关闭 Replication → Flush/Snapshot/Checkpoint）、`tlsreload.go` 原子切换及 `boltreopen.DB.Reopen()` 失败后保持关闭与重试的边界行为。

---

### 域 4：性能与容量（Performance & Capacity — 12%）

- [ ] **PERF-01 单请求持久化写放大与 fsync 成本**：量化低并发（1–4 并发）与高并发（64 并发）下，单次推理触发 **5 次 WAL 追加 + 2 次权威 `Prepare/CommitDeploymentPricePin`（metadata journal + bbolt 双 fsync）** 乃至带 `Idempotency-Key` 时的真实延迟与 IOPS 成本；评估价格钉每次在 bbolt 写锁内重新反序列化 JSON 的必要性。
- [ ] **PERF-02 热路径内存分配与 CPU 热点**：使用 `go test -bench -benchmem -cpuprofile -memprofile` 实测并评估以下热点：
  - `provider.Registry.cloneTargets`（`provider/provider.go:1006-1016`，16.6 KiB / 41 allocs）+ `service.go:3250-3317` 连续 5 次 `slices.Clone(targets)`；
  - `tokenguard.aggregate`（`tokenguard/manager.go:872-890`）在 `UniqueIPsPerMinute == 0` 时仍分配 `sources` map；
  - `sse.Decoder.readLine` 逐字节 `ReadByte()` + 逐行分配，及 `sse.Encoder.Write` 多次 `ReplaceAll`/`Split`；
  - `budget.Manager.lockProject`（`budget/manager.go:681-696`）每次尝试调用 6 次 `time.Now()`；
  - `ledger.scanFrom` 启动期双读活动 WAL 及逐帧新建 `crc32`/`hmac`/slice。
- [ ] **PERF-03 长跑内存增长与无界结构审计**：核查长时间运行（数周/数月）与高频建删租户场景下的内存/磁盘驻留：
  - `ledger.State.balances`（`ledger/event.go:675,910`）按 `(ProjectID, PeriodID, TimezoneVersion)` 只增不减；
  - `limiter.Manager.projects` 与 `budget.Manager.projectLocks` 的 `sync.Map` 删除项目后不回收；
  - `tokenguard.Manager.subjects`（`tokenguard/manager.go:815-830`）已初始化 EWMA 的 subject 永不淘汰；
  - `halro.db` 未使用 `boltreopen`，在高频价格钉写入下 bbolt 内存 freelist map 的增长曲线；
  - `bucketDeploymentPricePins` 是否存在定期清理机制及 `CancelDeploymentPriceVersion`（`store_pricing.go:1267-1281`）全表 `ForEach` 扫描的性能退化。
- [ ] **PERF-04 冷启动、封存滞后与 24h Soak 容量缺口**：实测开启/关闭 `ledger.seal` 下大 WAL 启动耗时与 RSS；对照 `docs/verification/standalone-capacity-baseline.md` 与 `memory-bounded-baseline.zh-CN.md` 复核 `v0.18.0` 回归；跟踪 `performance-baseline.md:242-244` 仍缺失的 24 小时 `release_24h` 长稳归档证据。
- [ ] **PERF-05 前端包体与查询放大**：核查 `DeploymentsPage.tsx` 卡片分批拉取价格（`PRICE_FETCH_BATCH_SIZE=10`, 300ms）在百级 Deployment 下的请求风暴与渲染帧率；核查 `RunGovernancePage.tsx:90-94` 原生 `setInterval` 在后台标签页持续轮询；确认初始 gzip 包体保持在 500 KiB 硬红线内（当前 259.6 KiB）。

---

### 域 5：架构与演化治理（Architecture — 12%）

- [ ] **ARCH-01 `internal/app` 上帝包与 `Runtime` 职责收敛**：分析 `internal/app`（105 生产文件 / 39,653 LOC，`Runtime` 75+ 字段）的内部内聚边界（Admin HTTP、Offline CLI、HA Cluster、Provider Wiring、Runtime Lifecycle），评估是否应拆分独立子包或接口门面以降低修改爆炸半径与测试耗时（单包测试 ~80s、`-race` ~215s）。
- [ ] **ARCH-02 九大持久化面的复杂度收益比**：审查 `halro.db` + `metadata.journal` + `ledger` + `state.snap` + `audit.log` + `governance.log` + `history.db` + `archive.db` + `usage/` + `provider-objects/` + `failures/` 的协调复杂度，确认每个存储面是否均有不可替代的单一职责、无第二权威，并评估备份/恢复/轮换的交叉耦合（如 Master Key 轮换被 `failures/`/`provider-objects/` 阻断）。
- [ ] **ARCH-03 Provider 适配层扩展性与 `LegacyAdapterBridge` 脆弱点**：核查 `internal/provider/profile.go:146-350`，评估新增可选接口必须手工在 `LegacyAdapterBridge` 转发的隐式漏转风险；检查 `internal/compatibility/` 跨厂商规则隔离是否清晰、无互相污染。
- [ ] **ARCH-04 密钥管理控制面分裂**：核查 `internal/masterkey/masterkey.go:30-31`（对 `key_slots` 返回 `ErrModeUnavailable`）与 `internal/app/kms_*.go`、`internal/kms/awskms` 的职责边界，确认 KMS 依赖隔离（ADR 0010）未被破坏且接口语义不误导调用方。
- [ ] **ARCH-05 外部依赖、二进制体积与单二进制哲学**：核查 `go.mod`（12 个直接依赖，含 AWS SDK v2、bbolt、parquet-go、chi、jsonschema-go）与 `web/package.json`（含待清理的 `vite.config.ts:18` 过期 `@tanstack/react-table` chunk 规则），审视依赖健康度与 `govulncheck` / `npm audit` 态势。

---

### 域 6：合理性与产品-代码一致性（Rationality & Coherence — 10%）

- [ ] **RAT-01 跨端点 API 语义一致性**：
  - 核查请求体超限（`*http.MaxBytesError`）在 `ChatCompletions`/`Responses`/`Embeddings` 返回 **400** 而在 `Messages`/`CountTokens` 返回 **413**（`gatewayapi/handler.go:85,210,448,560,802`）是否符合各自上游协议契约还是历史遗留不一致；
  - 核查 `Idempotency-Key` 仅在 Chat/Embeddings/Deferred Responses 生效、在同步 `POST /v1/responses` 与 `POST /v1/messages` 被静默忽略是否合理（应支持或明确拒绝/文档声明，而非静默忽略）。
- [ ] **RAT-02 安全立场与默认配置自洽性**：评估 `admin.developer_workbench` 默认 `"enabled"`（在 Admin 口代理数据面推理）、`ledger.seal` 默认策略、以及 `failures/`/`provider-objects/` 阻断 Master Key 轮换等设计是否与“security-first / 运维最小惊讶”一致。
- [ ] **RAT-03 能力边界与成熟度标注诚实性**：核查 36 个 Provider Profile（27 开放 / 8 Withheld / 1 订阅门控）、Experimental 特性（HA、Deferred Responses、Files/Batches/Images/Audio/Moderations）在代码、API Manifest（`docs/compatibility/endpoint-manifests.json`）、控制台 UI、README 和发布说明中的状态是否完全一致。
- [ ] **RAT-04 文档与代码漂移核查**：清点关键文档与 `v0.18.0` 代码的失真点（例如 `docs/README.md` 仍写“`internal/routegate` 不存在”与“阶段 3 HA 健康系统仍在 `ha` 分支”，但两者已落地 `main`），确保契约/架构/运维手册不再误导维护者与用户。
- [ ] **RAT-05 Pre-1.0.0 克制原则与死代码清理**：对照 `CLAUDE.md` “fix in place, do not accumulate compatibility”，审查 `admin_prices_legacy.go`、`deferredRetryableFailure` 不可达分支、`vite.config.ts` 过期依赖分包、以及任何并行旧路径或未接线配置项。

---

### 域 7：前端控制台与交互体验（UX & Interaction — 12%）

#### 7.1 数据完整性与安全交互（高优核查）
- [ ] **UX-01 Provider 启停静默丢字段（疑似 BUG）**：核查 `web/src/pages/ProvidersPage.tsx:720-738`，验证 `stateMutation` 发送完整 `PUT /providers/:id` 时遗漏 `egress_proxy_id` 与 `allowed_anthropic_betas` 是否会静默清空代理/Beta 配置或触发 `provider_egress_change_locked_by_deployments` 报错。
- [ ] **UX-02 Project 编辑静默丢弃已禁用策略绑定（疑似 BUG）**：核查 `web/src/pages/ProjectsPage.tsx:775-776`，验证当项目绑定了已被禁用的 Token Guard 或 Redaction 策略时，打开编辑表单并保存是否静默将其重置为未绑定。
- [ ] **UX-03 一次性 Gateway Key 展示缺少浏览器返回/刷新防护**：核查 `web/src/pages/ProjectsPage.tsx:852-890`，对照 `MFASettings.tsx:41-47` 与 `ConfigurationTransferPanel.tsx:52-61`，验证 `CreateKey` 未绑定 `setNavigationBlocked` 与 `beforeunload` 导致误点返回/刷新永久丢失唯一明文密钥的问题。
- [ ] **UX-04 Settings → General 并发修改偏好竞争与状态漂移**：核查 `web/src/pages/AppearanceForm.tsx` 与 `LanguageSettingsForm.tsx:20-34`，验证连续切换外观与语言时的 `If-Match` revision 冲突、失败后 `PersonalLanguageForm` 下拉框不回滚、以及 `AppearanceForm.tsx:82` 暴露未本地化原始错误文本。

#### 7.2 权限呈现、错误反馈与表单防误触
- [ ] **UX-05 `read_only` 角色残留可操作写控件**：核查 `OutcomeWorkspace.tsx:137-140`、`OperationsPage.tsx:263,277`（Webhook Test / Enable）、`AccountingTimezoneForm.tsx:95,99`、`RuntimeSettingsForm.tsx:36`、`LanguageSettingsForm.tsx:78`，确保只读角色不会看到点击即 403 的误导性写按钮或可编辑表单。
- [ ] **UX-06 Step-Up 401 误弹常驻红色错误 Toast 及交互不统一**：核查 `DeploymentsPage.tsx:408-410` 与 `ProvidersPage.tsx:552` 缺少 `!isStepUpPrompt(...)` 保护导致的伪报错 Toast；梳理全站 Lazy（`useStepUpPrompt`）与 Upfront（`CreateKey` / `AdminUsersSection` / 定价弹窗）两套 Step-Up 体验的统一策略。
- [ ] **UX-07 模态框 `dirty` 拦截绕过与高危提交防误关**：核查 `ProjectsPage.tsx:788`、`RoutesPage.tsx:640`、`ProvidersPage.tsx:1245,1686`、`DeploymentsPage.tsx:2699`、`AdminUsersSection.tsx:116,143` 的 Cancel 按钮绕过 `Modal` `[data-modal-close]` 脏检查问题；核查定价/MFA/Outcome 弹窗缺失 `closeDisabled={isPending}`、`dirty`、Cancel 按钮及 `<ReauthFields>`（防密码管理器误填搜索框）的问题。

#### 7.3 导航、URL 同步、视觉、i18n 与无障碍
- [ ] **UX-08 SPA 导航、深链接与筛选状态一致性**：核查 `Layout.tsx:101`（`Link` 吞掉 `aria-label`）、`RunGovernancePage.tsx:185,196`（原生 `<a>` 触发整页刷新）、`SettingsPage.tsx:114`（破坏 Cmd/Ctrl+Click 新标签打开）、`PoliciesPage`/`ProvidersPage`/`governance-state` 直接调用 `history.pushState` 绕过拦截器、`ProjectsPage.tsx:135` 仅挂载时读 `?project_id=`、`PoliciesPage` 局部已加载页前端筛选、`UsageSummaryPanel`/`UsageFailuresPanel` 筛选不同步 URL。
- [ ] **UX-09 状态真实性、i18n 与真实浏览器回归**：核查 `Layout.tsx:145` 静态硬编码绿灯 `Gateway Online`（不反映 `/system/status` 或断网/排空）、`OperationsPage.tsx:128-134` 加载期审计链告警闪烁、`DeveloperPage.tsx:729` & `DeploymentsPage.tsx:2466` 在英文界面硬编码中文顿号 `、`；在真实浏览器验证核心配置链（`Setup → Credential → Provider → Deployment → Route → Project → Key → Developer`）、Light/Dark、中英文、320–1440px、200% 缩放与键盘焦点流。

---

### 域 8：账务、持久化、恢复与运维兜底（Durability & SRE — 10% · 关键域）

- [ ] **DATA-01 账务核心不变量验证**：确认预留先于 Provider I/O 落盘、结算原子释放预留并提交成本、模糊上游结果保守记账绝不静默退款、Dual Run-Budget 准入在并发关闭 Run 时不超花、时钟跳变定价隔离与人工恢复流程闭环。
- [ ] **DATA-02 升级、回滚围栏与灾难恢复**：使用真实填充数据验证 Epoch 6 / Schema 43 / Usage Schema 11 升级与旧版本 fail-closed 拒绝；在隔离目录演练 `backup create` → `backup verify` → `restore` → 启动 → `doctor` / `ledger verify` / `audit verify` / `usage verify` 全链路（含 `provider-objects/` 与派生库重建）。
- [ ] **DATA-03 HA 同步/异步边界与切换演练**：核查 `metadataOpRequiresConfirmation`（`journal_tx.go:251-330`）覆盖清单是否遗漏安全关键写操作；确认 `ReplicaApplier` 严格不越过 `ConfirmedIndex`；复核 `halro-ha-health` 指标抓取与离线取证脚本。
- [ ] **DATA-04 可观测性、Fuzz 门禁与测试盲区**：核查 Prometheus 指标标签无高基数/无密文泄漏、`deploy/observability/` 告警规则与 Runbook 指针有效、所有 `Fuzz*` 函数均已登记进 `.github/workflows/ci.yml`（防止静默未执行）、以及 `tests/compatibility/{go,node,python}` 官方 SDK 兼容回归。

---

## 3. 预置高优嫌疑热点追踪表（Pre-Seeded Hotspot Backlog）

> 以下 **28 项热点** 均基于 `v0.18.0`（`9649ecb8`）源码静态侦察定位。进入 S1–S4 后，需按本表逐项完成**实测复现 + 独立对抗证伪**，确认成立者转为正式 Finding ID（`261202-F-NN`）并关联 Issue/PR；不成立者记 `REFUTED` 并留证据。

| 热点 ID | 所属域 | 初步严重度 | 代码锚点（`文件:行号`） | 嫌疑现象与影响摘要 | 核查状态 | 对抗裁决 | 正式 Finding / Issue |
| --- | :---: | :---: | --- | --- | :---: | :---: | --- |
| `261202-H-01` | D3 并发 | **P1** | `internal/routegate/gate.go:383,415`<br>`internal/routegate/persistence.go:173-210` | `Filter()`/`Admit()` 每次调用均 `defer g.flush()` 无条件抢 `persist.mu` + 二次锁 `g.mu`；挂起落盘或 Admin 清除时阻塞全网关路由热路径 | `VERIFIED` | **`CONFIRMED` (P1)** | `261202-F-10` |
| `261202-H-02` | D3 并发 | **P1** | `internal/store/bolt/journal_entry.go:245-248` | HA 下 `commitBatch` 持批量提交锁调用 `WaitConfirmed`；`v0.18.0` 中 HA 已对 `PutProviderResource` 禁 batch，当前不可达（潜伏） | `VERIFIED` | **`PARTIAL` (降 P3)** | `261202-F-40` |
| `261202-H-03` | D7 交互 | **P1** | `web/src/pages/ProvidersPage.tsx:720-738` | 启停 Provider 的 `PUT` 遗漏 `egress_proxy_id`（后端 `optionalJSONString` 安全）与 `allowed_anthropic_betas`（确被 200 静默清空） | `VERIFIED` | **`CONFIRMED` (校 P2)** | `261202-F-16` |
| `261202-H-04` | D1 安全 | **P1** | `internal/adminauth/password.go:32-45`<br>`internal/app/runtime.go:2120-2130` | Admin 登录 Argon2id 全局 2 槽无 context 取消/超时且 Admin Server 无 `WriteTimeout`（仅非默认直连多 IP 暴露可达） | `VERIFIED` | **`PARTIAL` (校 P2)** | `261202-F-15` |
| `261202-H-05` | D2 流控 | **P1** | `internal/gateway/service.go:2553,2614-2619,2774` | `generateStream`/`Embeddings` 与 unary `executeGenerate` 4 重分叉：干净 429 烧毁 24h 幂等键、全 429 降 503、校验前双写、备选切换多睡 2s | `VERIFIED` | **`CONFIRMED` (P1)** | `261202-F-09` |
| `261202-H-06` | D7 交互 | **P1** | `web/src/pages/ProjectsPage.tsx:775-776` | 冷缓存/禁用策略过滤致 DOM 失步、禁用策略 409 锁死；Tab/blur 掠过 `<select>` 由 RHF `onBlur` 静默置空 `_formValues` 并 200 摘除线上 DLP | `VERIFIED` | **`PARTIAL` (P1)** | `261202-F-14` |
| `261202-H-07` | D7 交互 | **P1** | `web/src/pages/ProjectsPage.tsx:852-890` | 一次性 Gateway Key 弹窗缺 `setNavigationBlocked` 与 `beforeunload`，误按返回/刷新永久丢失唯一明文 | `VERIFIED` | **`CONFIRMED` (校 P2)** | `261202-F-17` |
| `261202-H-08` | D1 安全 | **P2** | `internal/app/replication_runtime.go:71-79` | HA 需确认元数据写先提交本地 bbolt 再等 `WaitConfirmed`；已由 D1+D8 实证 `noteUnconfirmedMetadataCommit` 立即标 stale 返回 503 闭环 | `CLOSED` | **`MITIGATED`** | — *(补见 `F-34`)* |
| `261202-H-09` | D1/D6 安全 | **P2** | `internal/config/default.go:50`<br>`internal/app/runtime.go:1571-1585` | `admin.developer_workbench` 默认 `"enabled"`，使 Admin 口默认代理数据面推理（非 loopback 仅打告警） | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-23` |
| `261202-H-10` | D1/D5 架构 | **P2** | `internal/app/retained_ciphertext_rotation.go` | 存在任意 `data/failures/` 或 `data/provider-objects/` 文件时 Master Key 轮换强制失败最长 30 天（4 域交叉证实） | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-24` |
| `261202-H-11` | D2/D6 合理性 | **P2** | `internal/gatewayapi/handler.go:64-122,398-503` | 同步 `POST /v1/responses` 与 `POST /v1/messages` 未接入 `withIdempotencyKey`，静默忽略调用方 `Idempotency-Key` | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-26` |
| `261202-H-12` | D2 流控 | **P2** | `internal/gateway/deferred_response.go:164-173,588-632,701-707` | Deferred 执行失败路径 `deferredRetryableFailure` 不可达；单项目限流设置全局 `blocked` 触发全实例 5s 退避；全桶 JSON 扫描 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-27` |
| `261202-H-13` | D3/D4 性能 | **P2** | `internal/budget/manager.go:1493-1520` | `appendApplyRecord` 全局 `applyMu` + `O(N²)` `applyCond.Broadcast()` 惊群 + 每事件 `slices.Clone(m.observers)` | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-31` |
| `261202-H-14` | D3 并发 | **P2** | `internal/app/health.go:46-92` | `runActiveDeploymentProbes` 单协程串行探测全部 Deployment，且停机取消未检 `ctx.Err()` 误标健康目标失败 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-33` |
| `261202-H-15` | D3 并发 | **P2** | `internal/gatewayapi/handler.go:631-635,685-689` | `messagesNativeStream`/`messagesStream` 写终态 SSE `error` 事件前缺 `SetWriteDeadline`（上游停顿 >15s 后静默丢弃错误帧） | `VERIFIED` | **`PARTIAL` (P2)** | `261202-F-33` |
| `261202-H-16` | D4 性能 | **P2** | `internal/store/bolt/store_pricing.go:802-1050,1267-1281` | `bucketDeploymentPricePins` 零清理路径，永久膨胀 `halro.db`/freelist 并令启动恢复与取消价格退化至 O(N)（D4+D8 交叉证实） | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-30` |
| `261202-H-17` | D4 性能 | **P2** | `internal/ledger/event.go:675`<br>`internal/tokenguard/manager.go:815-830`<br>`internal/limiter/manager.go:39` | 长期运行不回收集合：`State.balances`、`OutcomePinCommitFailed`、已初始化 EWMA 的 `tokenguard.subjects`、已删项目 `sync.Map` | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-32` |
| `261202-H-18` | D2 流控 | **P2** | `internal/limiter/manager.go:195-210`<br>`internal/gateway/service.go:3679-3696` | Project Limiter 1 分钟 100% 突发 + 改限清零负 TPM 债；省略 `max_tokens` 按 1024 预留易击穿预算/TPM | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-28` |
| `261202-H-19` | D1/D4 出网 | **P2** | `internal/safetransport/transport.go:259` | 校验全部解析 IP 后仅拨号 `addresses[0]`，不回退 `addresses[1:]`，双栈或单节点故障时降低可用性 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-25` |
| `261202-H-20` | D5 架构 | **P2** | `internal/app/` (39.6k LOC)<br>`internal/provider/profile.go:272-350` | `internal/app` 上帝包拖累 `halro-ha-health` 至 468 依赖/17.1 MiB；`LegacyAdapterBridge` 11 接口静态欺骗 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-37` |
| `261202-H-21` | D6 合理性 | **P2** | `internal/gatewayapi/handler.go:85,210,448,560,802`<br>`docs/README.md` | 请求体超限返回码不统一（400 vs 413）；`docs/README.md` 与 `default.yaml` 等多处文档滞后于 `v0.18.0` | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-38` |
| `261202-H-22` | D7 交互 | **P2** | `web/src/pages/DeploymentsPage.tsx:408-410,2549`<br>`web/src/pages/ProvidersPage.tsx:552` | 删除/能力检测触发 Step-Up 401 时未排除 `isStepUpPrompt`，误弹常驻红色错误 Toast/横幅 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-39` |
| `261202-H-23` | D7 交互 | **P2** | `web/src/pages/run-governance/OutcomeWorkspace.tsx:137-140`<br>`web/src/pages/OperationsPage.tsx:263,277`<br>`web/src/pages/PoliciesPage.tsx:150` | `read_only` 角色残留可点击写/模拟测试按钮或可编辑输入框，点击直接返回 403 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-18` |
| `261202-H-24` | D7 交互 | **P2** | `web/src/pages/AppearanceForm.tsx`<br>`web/src/pages/LanguageSettingsForm.tsx:20-34` | Settings → General 并发 `PUT /preferences` 触发 revision 竞争；语言修改失败不回滚且外观错误未本地化 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-39` |
| `261202-H-25` | D7 交互 | **P2** | `web/src/pages/ProjectsPage.tsx:788` 等 6 处 Cancel<br>`DeploymentsPage.tsx:804,834,1011,2080` | Cancel 按钮绕过 `Modal` `dirty` 拦截；高危定价/MFA 弹窗缺 `closeDisabled`/`dirty`/`<ReauthFields>`（MFA 回车绕过已证伪） | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-39` |
| `261202-H-26` | D4 性能 | **P3** | `internal/provider/provider.go:1006-1016`<br>`internal/gateway/service.go:3250-3317`<br>`internal/sse/sse.go:76-132` | 热路径可优化分配：`cloneTargets` + 5× `slices.Clone`、`limiter.LoadOrStore`、`tokenguard` 空 map、`sse` 逐字节读取、`ledger` 双读 | `VERIFIED` | **`CONFIRMED` (P3)** | `261202-F-41` |
| `261202-H-27` | D7 交互 | **P3** | `web/src/Layout.tsx:101,145`<br>`RunGovernancePage.tsx:90,185,196`<br>`DeveloperPage.tsx:729`, `DeploymentsPage.tsx:2466` | 导航/深链接/局部页筛选归 P2（`F-39`）；静态假绿灯 `Gateway Online`、审计加载闪烁、英文下中文顿号 `、` 归 P3（`F-44`） | `VERIFIED` | **`CONFIRMED` (P2/P3)** | `261202-F-39` / `F-44` |
| `261202-H-28` | D4/D8 运维 | **P2** | `docs/verification/performance-baseline.md:242-244`<br>`internal/app/admin_session.go:676-700` | 24h `release_24h` 长稳基线未归档；`flushAdminAuditBatches` 领航阻塞、双睡 2ms 及强制停机与 `store.Close()` 竞态 | `VERIFIED` | **`CONFIRMED` (P2)** | `261202-F-36` |

---

## 4. 评审执行方法与命令工具箱

> 严格遵循 [`AGENTS.md`](../../../AGENTS.md)：迭代与验证期先跑最小覆盖范围，结果作证据时必须带 `-count=1`，禁止通过管道读退出码（须重定向到日志后再检索），仅在最终候选合并/推送前跑一次完整 `make full-check`；**严禁未经授权运行计费真实 Provider 测试**。

### 4.1 角色分工与独立性约束（两段式评审）

1. **第一段（独立发现）**：按域派发独立评审人/Agent，互不共享中间判断；跨角色独立指向同一代码问题时标注**交叉证实**并提升优先级。
2. **第二段（对抗证伪）**：对全部 P0/P1 及高争议 P2 派发**无原会话上下文**的独立证伪角色，从公开入口（HTTP / CLI / Admin UI / 真实数据目录）尝试复现或寻找现有防线阻断，裁决 `CONFIRMED / PARTIAL / REFUTED / UNVERIFIED`。

### 4.2 定向验证与实机基准命令清单

#### A. 并发与竞态检测（D2 / D3 / D8）
```bash
# 仅针对高危并发包跑 -race，避免无谓全树慢跑
go test -race -count=1 ./internal/routegate/
go test -race -count=1 ./internal/budget/
go test -race -count=1 ./internal/limiter/ ./internal/tokenguard/ ./internal/sourcelimit/ ./internal/keylimit/
go test -race -count=1 ./internal/gateway/ ./internal/gatewayapi/ ./internal/sse/ ./internal/redaction/
go test -race -count=1 ./internal/store/bolt/ ./internal/ledger/ ./internal/replication/

# 千并发 SSE 长连接内存与泄漏压力测试
HALRO_STRESS=1 go test ./tests/stress -run TestThousandConcurrentSSEConnectionsCleanup -count=1 -v
```

#### B. 热路径微基准与内存剖析（D4）
```bash
# 同机固定 GOMAXPROCS 采集 6 轮样本，落盘后供 benchstat 对比
GOMAXPROCS=4 go test -run=^$ -bench='BenchmarkRegistryResolveCandidates|BenchmarkProjectAdmission|BenchmarkAdmit|BenchmarkStandardRedaction|BenchmarkRollingRedaction' -benchmem -count=6 ./internal/provider ./internal/limiter ./internal/tokenguard ./internal/redaction > /tmp/halro-bench-hotpath.txt

GOMAXPROCS=4 go test -run=^$ -bench='BenchmarkConcurrentAppend|BenchmarkRequestLifecycle|BenchmarkRunAttributedRequestLifecycle|BenchmarkDeploymentPricePinCeiling' -benchmem -count=6 ./internal/ledger ./internal/budget ./internal/store/bolt > /tmp/halro-bench-storage.txt
```

#### C. 模糊测试与边界健壮性（D1 / D3）
```bash
# 确认 .github/workflows/ci.yml 中全部 Fuzz 目标与代码同步并抽跑验证
go test ./internal/sse -run=^$ -fuzz=FuzzDecoderNeverPanics -fuzztime=30s
go test ./internal/redaction -run=^$ -fuzz=. -fuzztime=30s
```

#### D. 真二进制只读诊断与恢复演练（D1 / D8）
```bash
# 在隔离副本目录执行（切勿直接对生产数据目录做写操作）
./bin/halro doctor        --config /tmp/halro-review/config.yaml
./bin/halro config check  --config /tmp/halro-review/config.yaml
./bin/halro ledger verify --config /tmp/halro-review/config.yaml
./bin/halro audit verify  --config /tmp/halro-review/config.yaml
./bin/halro usage verify  --config /tmp/halro-review/config.yaml
./bin/halro route suspensions --config /tmp/halro-review/config.yaml
```

#### E. 前端与交互门禁（D7）
```bash
# 定向单测
cd web && npx vitest run src/design-system.test.ts src/i18n/i18n.test.tsx src/accessibility.test.tsx
cd web && npx vitest run src/pages/ProvidersPage.test.tsx src/pages/ProjectsPage.test.tsx src/pages/DeploymentsPage.test.tsx src/pages/readOnlyRole.test.tsx

# 包体与零存储/无泄露制品扫描（需先 build）
cd web && npm run check:bundle && npm run check:artifacts
```

#### F. 官方 SDK 兼容性与最终全量门禁（S6 仅跑一次）
```bash
# SDK 兼容性（独立 go.mod / Python / Node）
go -C tests/compatibility/go test ./...
python3 tests/compatibility/python/test_sdk.py
npm test --prefix tests/compatibility/node

# 最终发布/合入前完整门禁（含 internal/webui/dist 漂移校验）
make full-check
```

---

## 5. 准出硬门禁与裁决标准

### 5.1 硬门禁（命中任一条即强制 `NO-GO`，评分不可覆盖）

- [ ] **GATE-01**：零未关闭 `P0` 与 `P1`（含经对抗证伪 `CONFIRMED` 的缺陷）。
- [ ] **GATE-02**：账务权威零破坏（预留先于上游 I/O、无双结算/静默退款/第二账务源、单写者锁完整）。
- [ ] **GATE-03**：安全零越界（无认证/RBAC/CSRF/Step-Up 绕过、无密钥/正文进日志/指标/前端存储、SSRF 阻断完整）。
- [ ] **GATE-04**：资源增长有界（无无限增长的队列/重试/热状态/高基数指标；流式不在首字节后切换 Provider）。
- [ ] **GATE-05**：数据可恢复且版本防误读（旧格式 fail-closed 拒绝、加密备份→隔离恢复→真实启动通过 E3 演练）。
- [ ] **GATE-06**：所有验证结果绑定同一精确候选 SHA，且 `git diff --exit-code -- internal/webui/dist` 零漂移。
- [ ] **GATE-07**：对外文档、成熟度标签、API 契约与实际代码行为无实质矛盾。

### 5.2 最终决策表

| 最终裁决 | 必须满足条件 |
| --- | --- |
| **`GO`** | 硬门禁全过；P0/P1 = 0；有效覆盖率 ≥ 80%；总分 ≥ 85；D1/D3/D8 三个关键域均 ≥ 4.0；无未登记到期日的风险接受 |
| **`CONDITIONAL GO`** | 硬门禁全过；有效覆盖率 ≥ 80%；总分 ≥ 75；仅余有明确补偿控制、Owner、截止日与跟踪 Issue 的 P2/证据缺口；人类决策人签字接受 |
| **`NO-GO`** | 命中任一硬门禁、存在未清零 P0/P1、总分 < 75，或任一关键域证据不足（`UNVERIFIED`） |
| **`NOT READY`** | 候选 SHA 未冻结、有效覆盖率 < 80% 或基础运行环境未就绪 |

---

## 6. 正式发现记录与整改跟踪区（执行期填写）

### 6.1 正式 Finding 汇总表（P0/P1 阻断项速览；完整 44 项目录见 [`review-report.md`](review-report.md) §4）

| Finding ID | 来源热点 / 新发现 | 所属域 | 严重度 | 状态 | 对抗裁决 | 证据等级 | 标题 | Owner | 跟踪 Issue / PR | 复验结果 |
| --- | --- | :---: | :---: | :---: | :---: | :---: | --- | --- | --- | --- |
| **`261202-F-01`** | `D4-NEW-01` | D3/D4/D8 | **P0** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | 在线 `TrimMetadataJournal` 无锁竞态、失败砖化且 HA 永久丢失复制钩子 | Wave 0 | `store/bolt` + `app/metadata_journal_trim.go` | `TestTrim*` `-race` PASS |
| **`261202-F-02`** | `D1-NEW-01` | D1 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | 只写凭据/代理密码省略密文时静默重绑新 `base_url`/`endpoint` 外带明文 | Wave 0 | `app/admin_providers.go` + `admin_provider_egress.go` | `TestAdmin*RefusesEndpointChange*` PASS |
| **`261202-F-03`** | `D1-NEW-02` | D1 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | `GET /v1/files/{id}/content` (`downloadUpstreamFile`) 绕过 OpenAI Batch 出站脱敏 | Wave 0 | `gateway/inference_resources_store.go` + `gatewayapi` | `TestUpstreamBatchFileDownloadAppliesOutboundRedaction` PASS |
| **`261202-F-04`** | `D1-NEW-03` | D1 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race` + Vitest) | `PUT /projects/{id}` 与 `PUT /projects/{id}/keys/{keyID}` 缺 Step-Up 认证 | Wave 1 | `app/admin_projects.go` + `web/src/{api.ts,pages/ProjectsPage.tsx}` | `TestUpdatingProjectAndGatewayKeyRequiresStepUp` + `ProjectsPage.test.tsx` PASS |
| **`261202-F-05`** | `D1-NEW-04` | D1 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | Failure Capture 落盘未脱敏 `GatewayRequest` PII 并向 `read_only` 暴露 | Wave 0 | `gateway/capture.go` | `TestFailureCaptureRedactsInboundGatewayRequestPII` PASS |
| **`261202-F-06`** | `D2-NEW-01` | D2 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | `GuardOpenAI` 冲突双头绕过全部 OpenAI `/v1/*` Pre-Body Auth 与 `Project.MaxRequestBytes` | Wave 0 | `gatewayapi/handler.go` | `TestGuardOpenAIConflictingXAPIKey*` PASS |
| **`261202-F-07`** | `D2-NEW-02`/`D3-NEW-04` | D2/D3 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | 流式出站脱敏/慢客户端写超时/项目 `MaxStreamDuration` 投毒 `RouteGate` 跨租户熔断 | Wave 1 | `gateway/service.go` | `TestStreamDownstreamRedactionAndProjectTimeoutDoNotSuspendRouteGate` PASS |
| **`261202-F-08`** | `D2-NEW-03` | D2 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | `SubmitDeferredResponse` 缺 Token/TPM 校验触发 24h 无限重排风暴 | Wave 1 | `limiter/manager.go` + `gateway/{deferred_response,service}.go` | `TestAcquireDistinguishesSingleRequestExceedingTPMCeiling` + `TestDeferredResponseRejectsAndFailsOverTPMRequestsWithoutInfiniteRequeue` PASS |
| **`261202-F-09`** | `261202-H-05` | D2 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | `generateStream`/`Embeddings` 四重分叉（干净 429 永久烧毁 24h 幂等键等） | Wave 1 | `gateway/service.go` | `TestStreamAndEmbeddingsRateLimitAndIdempotencyParity` PASS |
| **`261202-F-10`** | `261202-H-01` | D3 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | `RouteGate` 8 入口无条件 `defer g.flush()` 争抢 `persist.mu` 致全网关队头阻塞 | Wave 0 | `routegate/{persistence,gate,explain,probe}.go` | `TestHotPathDoesNotBlockBehindSlowPersistence` PASS |
| **`261202-F-11`** | `D8-F-01` | D8 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | HA `reserveAttemptDetailed` 确认失败丢弃 `Attempt` 永久泄漏预算预留 | Wave 1 | `budget/manager.go` | `TestReserveLeaseWaitConfirmedFailureReleasesLocalReservation` PASS |
| **`261202-F-12`** | `D3-NEW-01` | D3 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | 停机/热替换期 `alert.Endpoint.secret` 原地清零与 worker 并发数据竞态 | Wave 0 | `alert/dispatcher.go` + `app/runtime.go` | `TestRetiredEndpointCloseDoesNotRaceInFlightDeliverySecret` PASS |
| **`261202-F-13`** | `D3-NEW-02` | D3 | **P1** | **`REMEDIATED`** | `CONFIRMED` | E2 (`-race`) | `alert.Dispatcher.Close()` 忽略 `shutdown` 排空队列致黑洞卡死停机最高 42 分钟 | Wave 0 | `alert/dispatcher.go` + `app/runtime.go` | `TestCloseContextCancelsBlackholedQueuePromptly` PASS |
| **`261202-F-14`** | `261202-H-06` | D7 | **P1** | **`REMEDIATED`** | `PARTIAL` | E2 (Vitest + Build) | `ProjectForm` 非受控 RHF `<select>` 冷缓存失步 + blur 静默 200 摘除线上 DLP/TokenGuard | Wave 1 | `web/src/pages/ProjectsPage.tsx` + `internal/webui/dist` | `ProjectsPage.test.tsx` (58/58) + `npm run build` PASS |
| **`261202-F-15`** | `261202-H-04` | D1 | **P2** | **`REMEDIATED`** | `PARTIAL` | E2 (`-race`) | Admin 登录 Argon2id 2 槽支持 `ctx` 取消/超时退让（10s 上限 + 503 `Retry-After`） | Wave 2A | `adminauth/password.go` + `app/admin_session.go` | `TestVerifyPasswordContextShedsOnCanceledContextWhenSlotsFull` PASS |
| **`261202-F-16`** | `261202-H-03` | D7 | **P2** | **`REMEDIATED`** | `CONFIRMED` | E2 (Vitest) | Provider 启停 `PUT` 保留 `allowed_anthropic_betas` | Wave 2A | `web/src/pages/ProvidersPage.tsx` | `ProvidersPage.test.tsx` (78/78) PASS |
| **`261202-F-17`** | `261202-H-07` | D7 | **P2** | **`REMEDIATED`** | `CONFIRMED` | E2 (Vitest) | 一次性 Gateway Key 弹窗接入 `setNavigationBlocked` 与 `beforeunload` | Wave 2A | `web/src/pages/ProjectsPage.tsx` | `ProjectsPage.test.tsx` (59/59) PASS |
| **`261202-F-18`** | `261202-H-23` | D7 | **P2** | **`REMEDIATED`** | `CONFIRMED` | E2 (Vitest) | 修复 5 处 `read_only` 写/测试按钮残留与 `RuntimeSettingsForm` 回车绕过 | Wave 2A | `PoliciesPage`/`RedactionPoliciesSection`/`OperationsPage`/`RuntimeSettingsForm`/`OutcomeWorkspace` | `readOnlyRole.test.tsx` (14/14) + 7 页套 PASS |
| **`261202-F-19`** | `D1/D3` | D1/D3 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 流式脱敏通道/Choice/Tool 上限与 `nativeStreamGate` 队列事件/字节双封顶防 OOM | Wave 2B | `redaction/{inspect,stream}.go` + `gateway/service.go` | `TestStreamInspectorRejectsTooManyChannels` + `redaction`/`gateway` `-race` PASS |
| **`261202-F-20`** | `D1/D2` | D1/D2 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `POST /v1/files` 强制单项目与全局文件数/字节硬配额（`429 file_quota_exceeded`） | Wave 2B | `gateway/inference_resources_store.go` | `TestCreateFileEnforcesPerProjectQuota` `-race` PASS |
| **`261202-F-21`** | `D1` | D1 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | Primary TOTP 尊重 `cluster/totp-watermark` 防切换重放；Replica MFA 接入逐账号失败限流 | Wave 2B | `app/{admin_mfa,admin_session}.go` | `TestPrimaryTOTPRespectsClusterWatermarkFloor` + `Test.*MFA` `-race` PASS |
| **`261202-F-22`** | `D1-NEW-08` | D1 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 封堵 `\x01` + `application/octet-stream` 绕过 `contentscan.Textual` 与入站文件脱敏（非文本 fail-closed 扫描） | Wave 2A | `contentscan/scanner.go` + `gateway/inference_resources_store.go` | `contentscan` + `gateway` `-race` PASS |
| **`261202-F-23`** | `261202-H-09` | D1/D6 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 非回环 Admin 监听默认关闭 `admin.developer_workbench`（回环保留默认开启） | Wave 2C | `config/config.go` | `TestMinimalYAMLDefaultsAndSafetyBounds` PASS |
| **`261202-F-24`** | `261202-H-10` | D1/D5/D8 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 新增离线加锁 `PurgeRetainedCiphertext` 与 `halro key rotate --purge-retained-ciphertext` 应急轮换解锁路径（默认仍 fail-closed） | Wave 2C | `app/retained_ciphertext_rotation.go` + `cmd/halro/main.go` | `TestPurgeRetainedCiphertextUnblocksEmergencyMasterKeyRotation` PASS |
| **`261202-F-25`** | `261202-H-19` | D1/D4 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `safetransport` 与 `HTTPConnectDialer` 校验全 IP 后按序回退拨号 `addresses[0:]` | Wave 2A | `safetransport/{transport,http_connect}.go` | `TestDialFallsBackAcrossValidatedAddresses` PASS |
| **`261202-F-26`** | `261202-H-11` | D2/D6 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 同步 `/v1/responses` 与 `/v1/messages`（含 Native/Stream）接入 `Idempotency-Key` 并 trim deferred 头 | Wave 2A | `gatewayapi/{handler,deferred_response}.go` + `gateway/service.go` | `TestResponsesAndMessagesForwardIdempotencyKey` PASS |
| **`261202-F-27`** | `261202-H-12` | D2 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | Deferred 退避隔离到单 Project 冷却窗口，消除跨租户全局 5s 队头阻塞 | Wave 2B | `gateway/deferred_response.go` | `TestDeferredProjectCooldownDoesNotBlockOtherProjects` `-race` PASS |
| **`261202-F-28`** | `261202-H-18` | D2 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `limiter.refill` 调整限额时严格保留负 TPM 超支债（不因改限清零） | Wave 2C | `limiter/manager.go` | `TestTPMReconcileRefundsUnusedCapacityAndChargesOverageDebt` `-race` PASS |
| **`261202-F-29`** | `D2-NEW-04/06` | D2 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `CreateFile` 本地拒单释放预约不烧 30 天键、`DownloadFile` 透传 429/403、`tokenguard.RecheckCost` 遵循 `observe`/`alert` 与 EWMA 仅检测 | Wave 2A | `gateway/inference_resources_store.go` + `tokenguard/manager.go` | `tokenguard` + `gateway` `-race` PASS |
| **`261202-F-30`** | `261202-H-16` | D4/D8 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 新增 `PruneCommittedDeploymentPricePins` 定期裁剪 24h 前已结算且生效价格 Pin（保留活跃/未来预约版本） | Wave 2C | `store/bolt/store_pricing.go` + `app/provider_resources.go` | `TestPruneCommittedDeploymentPricePinsKeepsPreparedAndFuturePins` `-race` PASS |
| **`261202-F-31`** | `261202-H-13` | D3/D4 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `budget.Manager` 替换 `applyCond.Broadcast()` O(N²) 惊群为按序定点唤醒并跳过空 `observers` 克隆 | Wave 2B | `budget/manager.go` | `budget` `-race` PASS |
| **`261202-F-32`** | `261202-H-17` | D4 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `DeleteProviderResourcesBatch` 批量清理过期幂等记录、`compactLedgerSegments` 提速至 8 段/tick、`tokenguard` 7 天不活跃 EWMA 回收 | Wave 2C | `store/bolt/store_providers.go` + `app/{provider_resources,ledger_seal}.go` + `tokenguard/manager.go` | `store/bolt` + `tokenguard` + `app` `-race` PASS |
| **`261202-F-33`** | `261202-H-14/15` | D3 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 主动探活并发化（≤8）并防停机取消误标、HTTP 服务并行优雅停机、Anthropic SSE 错误帧补 `SetWriteDeadline` | Wave 2B | `app/{health,runtime}.go` + `gatewayapi/handler.go` | `TestActiveProbeRefusesAModelTheRouteDoesNotServe` + `gatewayapi` `-race` PASS |
| **`261202-F-34`** | `D3/D8` | D3/D8 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | HA 确认边界补齐 Provider/Deployment/Route 删禁与定价隔离，17 处写路径改用 `updateContext(ctx)` | Wave 2B | `store/bolt/{journal_tx,store_admin,store_providers}.go` | `TestMetadataOpRequiresConfirmationCoversProviderDeploymentRouteLifecycle` `-race` PASS |
| **`261202-F-35`** | `D8-F-02` | D8 | **P2** | **`REMEDIATED`** | 已核实 | E2 | 新增 Migration 44 升 `keyLedgerFeatureEpoch` (`5→6`) 与 `"v6"` 兼容性门禁 | Wave 2A | `store/bolt/store.go` | `store/bolt` + `backup` PASS |
| **`261202-F-36`** | `D8-F-04/05` | D4/D8 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 修复 `/metrics` 4 处交错族头、补齐 5 条关键告警规则及 Runbook、`flushAdminAuditBatches` 消除冗余 1ms 休眠并接入停机 `WaitGroup` | Wave 2A/2C | `app/{metrics,replication_runtime,admin_session,runtime}.go` + `deploy/observability/` | `deploy/observability` + `internal/app` `-race` PASS |
| **`261202-F-37`** | `261202-H-20` | D5 | **P2** | `PARTIAL` | 已核实 | E2 (`-race`) | 已单例化 `defaultAnthropicNativeSchemaRegistry` 并新增 `provider.As[T]` 解包 `LegacyAdapterBridge`（接入 `app/health.go`）；`internal/app` 拆包与 `halro-ha-health` 独立化留作长期架构演进 | Wave 2C/3 | `gateway/service.go` + `provider/profile.go` + `app/health.go` | `TestProviderAsUnwrapsLegacyAdapterBridge` `-race` PASS |
| **`261202-F-38`** | `261202-H-21` | D6 | **P2** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | 统一全网关超体返回 `413`、15 资源端点补齐 `X-Request-ID`、精简 YAML 保留 `ledger.seal.enabled=true`、`config check` 校验 `console_window_days <= 3650` | Wave 2C | `gatewayapi/{handler,inference_resources}.go` + `config/config.go` | `gatewayapi` + `config` `-race` PASS |
| **`261202-F-39`** | `261202-H-22/24/25/27` | D7 | **P2** | **`REMEDIATED`** | 已核实 | E2 (Vitest + Build) | 排除 Step-Up 误弹红框、外观错误本地化、语言失败回滚+只读防提交、Brand `Link` 透传 `aria-label`、7 处弹窗 Cancel 接入 `data-modal-close` 脏拦截 | Wave 2B | `web/src/{navigation,pages/*}.tsx` + `internal/webui/dist` | 全量 56 Vitest (897/897) + `npm run build` PASS |
| **`261202-F-40`** | `261202-H-02` | D3 | **P3** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `store/bolt` `commitBatch` 释放批量锁后再由调用方等待 HA `waitJournalConfirmed`；`routegate.Lease.Done` 合并为单锁原子完成消除半开 TOCTOU | Wave 3 | `store/bolt/journal_entry.go` + `routegate/gate.go` | `store/bolt` + `routegate` `-race` PASS |
| **`261202-F-41`** | `261202-H-26` | D4 | **P3** | **`REMEDIATED`** | 已核实 | E2 (`-race`) | `limiter.admit` 先 `Load` 再 `LoadOrStore` 消除热路径堆分配；`tokenguard` 惰性分配 `sources` map | Wave 3 | `limiter/manager.go` + `tokenguard/manager.go` | `limiter` + `tokenguard` `-race` PASS |
| **`261202-F-42`** | `D1/D7` | D1/D7 | **P3** | **`REMEDIATED`** | 已核实 | E2 (`-race` + Vitest) | `safetransport` 在 `AllowPrivate: true` 下补封 AWS IPv6 IMDS (`fd00:ec2::254`)；`PasswordChangeForm` 取消清密、`MFASettings` 禁用防御性 `confirmed` 校验 | Wave 3 | `safetransport/transport.go` + `web/src/pages/{PasswordChangeForm,MFASettings}.tsx` | `TestAWSIPv6MetadataRefusedEvenWhenAllowPrivateIsTrue` + Vitest PASS |
| **`261202-F-43`** | `D2/D5` | D2/D5 | **P3** | **`REMEDIATED`** | 已核实 | E2 (`-race` + Build) | 清理 `vite.config.ts` 过期 `@tanstack/react-table` 分包规则；`sourcelimit` 限流 `Retry-After` 下限不低于 1s | Wave 3 | `web/vite.config.ts` + `sourcelimit/limiter.go` | `TestAllowRetryAfterFloorIsAtLeastOneSecond` + `npm run build` PASS |
| **`261202-F-44`** | `261202-H-27` | D7 | **P3** | **`REMEDIATED`** | 已核实 | E2 (Vitest + Build) | `Layout` 状态指示接入实时在线/离线状态、`OperationsPage` 审计链加载中性态、`DeveloperPage`/`DeploymentsPage` 改用 `common.listSeparator` | Wave 3 | `web/src/{Layout,pages/{OperationsPage,DeveloperPage,DeploymentsPage}}.tsx` | 全量 56 Vitest + `npm run build` PASS |
| `261202-F-40`..`F-44` | 详见报告 | D1–D7 | **P3 (5 项)** | `OPEN` | 已核实 | E1–E2 | 详见 [`review-report.md`](review-report.md) §4.4 | | | |

### 6.2 单条 Finding 标准记录模板

```markdown
### 261202-F-NN · <简短标题>

- **所属域 / 角色**：D<1-8> · <角色名>
- **严重度**：P0 / P1 / P2 / P3
- **状态**：OPEN / TRIAGED / IN REMEDIATION / READY FOR VERIFY / CLOSED / ACCEPTED / REFUTED
- **证据等级**：E1 / E2 / E3 / E4
- **代码位置**：`<path/to/file>:<start>-<end>`
- **入口与前置条件**：<公开 HTTP / CLI / UI 入口与配置条件>
- **观察事实**：<命令、日志、截图、数据或源码路径>
- **预期 vs 实际**：<违反的不变量或契约 vs 实际行为>
- **最坏可信影响**：<拒绝纯理论夸大，说明真实可达危害>
- **最小正确修复**：<修复方案>
- **回归验证**：<须反向验证“改前失败、改后通过”的测试>
- **对抗证伪裁决**：CONFIRMED / PARTIAL / REFUTED / UNVERIFIED（复核人 + 依据）
- **Owner / 截止日 / Issue**：<责任人 / YYYY-MM-DD / #Issue>
```

---

## 7. 变更日志（本评审方案维护记录）

| 日期 | 变更内容 | 操作人 |
| --- | --- | --- |
| 2026-12-02 | 基于 `v0.18.0`（`9649ecb8`）全仓源码侦察创建初版评审方案，固化 8 大域检查表与 28 项预置热点 | Antigravity |
| 2026-12-02 | 完成 S0–S4 全仓 8 域独立评审、S2/S3 定向测试/微基准/真二进制备份恢复演练及 4 路 S4 对抗证伪，输出 `review-report.md`、`adversarial-verdicts.md`、`runtime-evidence.md` 并同步全表裁决（1 P0 / 13 P1 / 25 P2 / 5 P3，裁决 `NO-GO`） | Antigravity Master Agent |
| 2026-12-02 | 完成 S5 **Wave 0 止血整改（8/8）**：修复 `F-01`（P0）及 `F-02`/`F-03`/`F-05`/`F-06`/`F-10`/`F-12`/`F-13`（7 项 P1），全部补充回归测试并通过 5 完整包 + `internal/app` 定向 `-race -count=1` 与 `go vet ./...` | Antigravity Master Agent |
| 2026-12-02 | 完成 S5 **Wave 1 全部剩余 P1 整改（6/6，累计 14/14 P0+P1 清零）**：修复 `F-11`/`F-07`/`F-08`/`F-09`/`F-04`/`F-14`，重建内嵌控制台产物 `internal/webui/dist`（`check-bundle` + `check-artifacts` 清洁），并通过 `budget`/`limiter`/`gateway`/`webui`/`app` `-race -count=1`、`go vet ./...`、`tsc -b` 与 Vitest（93/93）回归 | Antigravity Master Agent |
| 2026-12-02 | 通过全仓前端门禁（56 个测试文件 + `npm run build`）与全仓 Go 测试门禁，将 Wave 0 + Wave 1 提交并推送至 `origin/main`（`c8e8887d`） | Antigravity Master Agent |
| 2026-12-02 | 完成 **Wave 2A（9 项 P2 闭环 + 1 项 P2 部分闭环）**：修复 `F-15`/`F-16`/`F-17`/`F-18`/`F-22`/`F-25`/`F-26`/`F-29`/`F-35` 与 `F-36`（`/metrics` 4 处交错族头），重建 `internal/webui/dist` 并通过全部受影响 Go `-race -count=1` 与前端 252 条 Vitest 回归，提交推送至 `origin/main`（`53695a3f`） | Antigravity Master Agent |
| 2026-12-02 | 完成 **Wave 2B（8 项 P2 闭环，累计 17/25 P2 清零）**：修复 `F-19`/`F-20`/`F-21`/`F-27`/`F-31`/`F-33`/`F-34`/`F-39`，补齐回归测试、重建 `internal/webui/dist` 并通过全量 56 前端测试套与受影响 Go 包 `-race -count=1` 回归（`0bf46160`） | Antigravity Master Agent |
| 2026-12-02 | 完成 **Wave 2C（7 项 P2 全闭环 + `F-37` 单例化，累计 24/25 P2 清零）**：修复 `F-23`/`F-24`/`F-28`/`F-30`/`F-32`/`F-36`（5 告警规则 + 审计批刷停机闭环）/`F-38` 及 `F-37` `NativeSchemaRegistry` 单例，补齐全套回归测试并通过全仓推送前门禁（`54f2a432`） | Antigravity Master Agent |
| 2026-12-02 | 完成 **Wave 3（5 项 P3 全清零 + `F-37` `provider.As[T]` 解包）**：修复 `F-40`/`F-41`/`F-42`/`F-43`/`F-44` 与 `provider.As[T]`，重建 `internal/webui/dist` 并通过全仓前端与 Go 推送前门禁 | Antigravity Master Agent |
