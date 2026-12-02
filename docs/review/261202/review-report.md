# Halro `v0.18.0` 全仓专业评审综合报告

> **评审日期**：2026-12-02
> **冻结候选**：`v0.18.0` · `9649ecb8e2006769a42bdb56da7c159984f60a36`
> **综合裁决**：**`NO-GO`**（命中 6 项硬门禁；确认 **1 项 `P0`** + **13 项 `P1`**；三个关键域均低于 4.0 分准入门槛）
> **加权总分**：**58.84 / 100**（有效覆盖率 **100%**；8 大专业域独立完成 S1 桌面评审 + S2/S3 实证 + S4 独立对抗证伪）
> **配套文档**：[评审方案与活跟踪表](review-plan.md) · [S4 对抗证伪裁决](adversarial-verdicts.md) · [S0/S2/S3 运行证据日志](runtime-evidence.md)

---

## 1. 执行摘要与最终裁决

Halro `v0.18.0` 在底层架构纪律、密码学与出网原语、单机账务/内存有界重构及前端零存储安全边界上展现出极高工程水准（15 个核心 Go 包 `-race` 全通零竞态、296 项定向前端单测全通、初始包体 259.6 KiB / 35 制品零泄露、离线加密备份与隔离恢复实机通过、SSE 5s Fuzz 154 万次零崩溃）。

然而，自 `v0.9.0` 至 `v0.18.0` 连续 9 个次版本叠加 HA 复制、Deferred Responses、Files/Batches、RouteGate、Run Governance 与控制台重构后，**跨模块接缝处积累了高危缺陷**。经 8 个独立专业域评审 + 4 个无先验上下文的 S4 对抗证伪 Agent 严苛筛查，净化后的最终结论为 **`NO-GO`**，核心阻断项集中于：

1. **1 项 `P0`（HA 模式致命）**：`Store.TrimMetadataJournal`（`261202-F-01`）每小时在 `metadata.journal >= 16 MiB` 时无锁执行 `Close → nil → Trim → Open`，不仅与并发写入竞态、失败永久砖化存储，更会因重开后未重装 `afterDurable`/`waitConfirmed` 钩子导致 **HA 元数据复制与密钥/会话撤销确认静默彻底失效**。
2. **4 项 `P1` 安全漏洞**：只写凭据/代理密码省略密文时可静默重绑至攻击者 `base_url`/`endpoint` 外带明文（`F-02`）；OpenAI Batch 文件下载 `GET /v1/files/{id}/content` 完全绕过出站脱敏（`F-03`）；`PUT /projects/{id}` 与 `PUT /projects/{id}/keys/{keyID}` 缺 Step-Up 认证（`F-04`）；Failure Capture 落盘未脱敏 `GatewayRequest` 原始 PII 并向 `read_only` 暴露（`F-05`）。
3. **4 项 `P1` 流控缺陷**：`GuardOpenAI` 复用 `anthropicGatewayKey` 致冲突双头绕过全部 OpenAI `/v1/*` Pre-Body Auth 与唯一 `Project.MaxRequestBytes`（`F-06`）；流式出站脱敏/慢客户端写超时/项目 `MaxStreamDuration` 投毒 `RouteGate` 跨租户挂起共享 Deployment 乃至整个 Provider（`F-07`，D2+D3 交叉证实）；Deferred 提交缺 Token/TPM 校验触发 24h 无限重排风暴（`F-08`）；`generateStream`/`Embeddings` 四重分叉致干净 429 烧毁 24h 幂等键（`F-09`）。
4. **4 项 `P1` 并发/账务/停机缺陷**：`RouteGate` 8 个入口无条件 `defer g.flush()` 争抢 `persist.mu` 致全网关队头阻塞（`F-10`）；HA `reserveAttemptDetailed` 本地 Apply 后 `WaitConfirmed` 失败永久泄漏 Project/Run 预算预留（`F-11`）；停机期 `alert.Endpoint.secret` 原地清零与 worker 读并发构成真实数据竞态（`F-12`）；`alert.Dispatcher.Close()` 忽略 `shutdown` 排空队列致黑洞 Webhook 卡死停机最高 42 分钟并跳过 HA 停机确认（`F-13`）。
5. **1 项 `P1` 前端数据完整性缺陷**：`ProjectForm` 非受控 RHF `<select>` + 冷缓存/禁用策略过滤导致 DOM 失步，编辑安全控制时 Tab/blur 掠过下拉框即由 RHF `onBlur` 静默置空 `_formValues`（且不刷新 `isDirty`/`watch()`），保存即 HTTP 200 摘除线上 Token Guard/Redaction DLP 策略（`F-14`）。

---

## 2. 官方评分卡与硬门禁核对

### 2.1 八大专业域加权评分卡（S4 校准后）

| 域 ID | 专业评审域 | 权重 | 关键域 | S4 校准得分 (0–5) | 加权得分 | 结论 | P0 / P1 / P2 / P3 |
| --- | --- | ---: | :---: | ---: | ---: | :---: | :---: |
| **D1** | 安全与隐私（Security） | 16% | **是** | **3.0** | 9.60 | `FAIL` | 0 / 4 / 7 / 1 |
| **D2** | 流控与准入治理（Flow Control） | 14% | 否 | **2.8** | 7.84 | `FAIL` | 0 / 4 / 4 / 1 |
| **D3** | 并发、状态机与生命周期（Concurrency） | 14% | **是** | **2.5** | 7.00 | `FAIL` | 1* / 3 / 3 / 1 |
| **D4** | 性能与容量（Performance & Capacity） | 12% | 否 | **3.0** | 7.20 | `FAIL` | 1* / 0 / 4 / 1 |
| **D5** | 架构与演化治理（Architecture） | 12% | 否 | **3.5** | 8.40 | `PASS WITH COND.` | 0 / 0 / 2 / 1 |
| **D6** | 合理性与一致性（Rationality & Coherence） | 10% | 否 | **2.8** | 5.60 | `PASS WITH COND.` | 0 / 0 / 2 / 0 |
| **D7** | 前端控制台与交互（UX & Interaction） | 12% | 否 | **3.0** | 7.20 | `FAIL` | 0 / 1 / 4 / 1 |
| **D8** | 账务、持久化、恢复与运维（Durability & SRE） | 10% | **是** | **3.0** | 6.00 | `FAIL` | 1* / 1 / 3 / 0 |
| **合计** | **全仓去重汇总** | **100%** | 3 关键域 | 覆盖率 **100%** | **58.84 / 100** | **`NO-GO`** | **1 / 13 / 25 / 5** |

> *注：`261202-F-01`（P0）跨 D3/D4/D8 三域，合计行按全仓去重统计为 1 项 P0（总计 **44 项** 去重正式 Finding：`261202-F-01` ~ `261202-F-44`）。*

### 2.2 准出硬门禁裁决

| 门禁 | 要求 | 状态 | 阻断依据 |
| --- | --- | :---: | --- |
| **GATE-01** | 零未关闭 P0/P1 | **FAIL** | 1 项 P0 + 13 项 P1 经 S4 对抗证实 |
| **GATE-02** | 账务权威零破坏 | **FAIL** | `F-11`（HA 预算预留永久泄漏） |
| **GATE-03** | 安全零越界 | **FAIL** | `F-01`（HA 撤销确认静默失效）、`F-02`（凭据外带）、`F-03`（Batch 脱敏绕过）、`F-04`（Step-Up 绕过）、`F-05`（未脱敏 PII 落盘）、`F-06`（`Project.MaxRequestBytes` 绕过） |
| **GATE-04** | 资源增长有界 | **FAIL** | `F-08`（24h 无限重排）、`F-19`（流式红线无界缓冲）、`F-20`（`/v1/files` 无配额）、`F-30`（`bucketDeploymentPricePins` 永不回收）、`F-32`（长跑无界 map） |
| **GATE-05** | 数据可恢复且版本防误读 | **FAIL** | `F-01`（裁剪砖化与 HA 复制断裂）、`F-35`（Epoch 6 未升 Migration 44 门禁） |
| **GATE-06** | 单一精确 SHA + bundle 零漂移 | **PASS** | 全部证据绑定 `9649ecb8`，bundle 零修改且扫描通过 |
| **GATE-07** | 文档/成熟度/契约与代码一致 | **FAIL** | `F-38`（`endpoint-manifests.json` 广告 Withheld Profile、契约自相矛盾、`default.yaml` 失实） |

---

## 3. 跨角色交叉证实亮点（最高置信度发现）

以下问题被 2–4 个互不知情的独立评审域分别命中：

- **4 域交叉证实（D1 + D5 + D6 + D8）**：`F-24`（`H-10`）— `data/failures/` 或 `data/provider-objects/` 存在任意文件即锁死 Master Key 应急轮换长达 30 天，且手工删文件会破坏 `backup create`。
- **3 域交叉证实（D1 + D3 + D8）**：`F-34` — HA `metadataOpRequiresConfirmation` 遗漏 Provider/Deployment/Route 禁用删除与价格隔离，且 11 处需确认 store 写方法误用 `s.update(context.Background())`。
- **2 域交叉证实（D2 + D3，且 S4 扩面）**：`F-07`（P1）— 流式客户端写超时/`EPIPE`、出站脱敏拒绝与 `Project.MaxStreamDuration` 污染 `RouteGate` 跨租户熔断共享上游。
- **2 域交叉证实（D4 + D8）**：`F-30`（`H-16`）`bucketDeploymentPricePins` 永不回收；`F-36`（`H-28`）24h 基线缺失与 `flushAdminAuditBatches` 领航/停机竞态。
- **2 域交叉证实（D3 + D4）**：`F-31`（`H-13`）`budget.Manager.appendApplyRecord` `O(N²)` `Broadcast()` 惊群与每事件 `slices.Clone(m.observers)`。
- **2 域交叉证实（D1 + D8）**：`H-08`（`unconfirmedMetadata`）**已安全闭环**（`noteUnconfirmedMetadataCommit` 立即标 stale 返回 503）。
- **2 域交叉证实（D2 + D6 / D1 + D4 / D1 + D6 / D5 + D6）**：`F-26`（`H-11`）、`F-27`（`H-12`）、`F-25`（`H-19`）、`F-23`（`H-09`）、`F-43`（`vite.config.ts:18`）。

---

## 4. 净化后正式 Finding 目录（`261202-F-01` ~ `261202-F-44`）

### 4.1 致命缺陷（P0 — 1 项，立即阻断）

| ID | 域 | 裁决 | 锚点 | 核心缺陷与最小修复 |
| --- | :---: | :---: | --- | --- |
| **`261202-F-01`** | D3/D4/D8 | **`CONFIRMED`** | `internal/store/bolt/journal_attach.go:534-565`<br>`internal/app/metadata_journal_trim.go:29-59`<br>`internal/app/runtime.go:450,1411` | **在线 `Store.TrimMetadataJournal` 无锁竞态 + 失败砖化 + HA 复制钩子静默永久丢失**。`runUsageMaintenance` 每小时在 `>=16 MiB` 时无锁执行 `Close→nil→Trim→Open`，既与并发写入竞态/失败置 `nil` 砖化，又使重开的 `*metadatajournal.Log` 丢失 `afterDurable`/`waitConfirmed`，HA 撤销确认静默返回 `nil` 且复制彻底停止。**修复**：加 `journalMu` 同步（或停写锁），失败保留旧句柄，在 `Store` 内持久保存并在重开后重装复制钩子，且 HA 下按最慢 Replica 进度限幅裁剪。 |

### 4.2 高危缺陷（P1 — 13 项，阻断发布）

| ID | 域 | 裁决 | 锚点 | 核心缺陷与最小修复 |
| --- | :---: | :---: | --- | --- |
| **`261202-F-02`** | D1 | **`CONFIRMED`** | `internal/app/admin_providers.go:159-247,1350-1366`<br>`internal/app/admin_provider_egress.go:169-188,246-302` | **只写凭据/代理密码省略密文时静默重绑新 `base_url`/`endpoint` AAD 致明文外带**（违背 `admin_alerts.go:287-294` 同源不变量）。**修复**：`audience`/`endpoint` 变更且未重输密文时直接 400 拒绝。 |
| **`261202-F-03`** | D1 | **`CONFIRMED`** | `internal/gateway/inference_resources_store.go:601-653`<br>`internal/gatewayapi/inference_resources.go:396-403` | **`GET /v1/files/{id}/content` (`downloadUpstreamFile`) 绕过全部出站脱敏**，OpenAI Batch `output_file_id`/`error_file_id` 原样吐给调用方。**修复**：在返回前对 JSONL/文本调用 `redactBatchResults`/`s.redactor.ProcessText` 并设置 `X-Content-Type-Options: nosniff`。 |
| **`261202-F-04`** | D1 | **`CONFIRMED`** | `internal/app/admin_projects.go:106-176,346-399` | **`PUT /projects/{id}` 与 `PUT /projects/{id}/keys/{keyID}` 缺 Step-Up 认证**，被盗 Session 可免密码/TOTP 摘除 Redaction/TokenGuard/CIDR/预算并重新启用/提权 Gateway Key。**修复**：为两接口接入 `requireStepUpMaterial`。 |
| **`261202-F-05`** | D1 | **`CONFIRMED`** | `internal/gateway/capture.go:200-205,313`<br>`internal/app/failure_capture.go:89-151` | **Failure Capture 落盘未脱敏 `GatewayRequest` 原始 PII 并向 `read_only` 暴露**。**修复**：`writeCapture` 写入前对 `GatewayRequest` 执行入站 `ProcessJSON` 脱敏，失败则置 `nil` fail-closed。 |
| **`261202-F-06`** | D2 | **`CONFIRMED`** | `internal/gatewayapi/handler.go:692-702,1031-1036,1059-1088` | **`GuardOpenAI` 复用 `anthropicGatewayKey`，冲突 `Authorization: Bearer` + `x-api-key` 绕过全部 OpenAI `/v1/*` Pre-Body Auth 与唯一 `Project.MaxRequestBytes`**。**修复**：为 `guardKey` 注入按协议分离的密钥提取器，`GuardOpenAI` 仅读 `Bearer`，`GuardAnthropic` 冲突双头直接 401。 |
| **`261202-F-07`** | D2/D3 | **`CONFIRMED`** | `internal/gateway/service.go:1003-1014,2075-2106,2659-2711`<br>`internal/provider/openai/responses_stream.go:64-66` | **流式出站脱敏拒绝、慢客户端写超时/`EPIPE` 及项目 `MaxStreamDuration` 投毒 `RouteGate`**，5 次挂起 `ScopeDeployment`，预响应头及 Responses 流中途更挂起整个 `ScopeProvider`。**修复**：显式标记三类非上游错误，脱敏拒绝报上游成功、客户端写错与项目超时走 `gate.Abandon()`。 |
| **`261202-F-08`** | D2 | **`CONFIRMED`** | `internal/gateway/deferred_response.go:348-483,575-606,684-695` | **`SubmitDeferredResponse` 缺 Token/TPM 校验，`totalTokens > project.TPM` 触发 24h 无限重排风暴**并锁死全局 `blocked`。**修复**：`limiter` 区分不可满足的 `ErrTPMRequestTooLarge`（非重试），并在提交期补全 Token/TPM 校验。 |
| **`261202-F-09`** | D2 | **`CONFIRMED`** | `internal/gateway/service.go:2533-2757,2759-2893` | **`generateStream`/`Embeddings` 四重分叉**：干净 429 烧毁 24h 幂等键为 `creationUnknown`、全 429 降 503、校验前双写 bbolt、健康备选切换多睡 2s。**修复**：抽取统一调度骨架对齐 `executeGenerate`。 |
| **`261202-F-10`** | D3 | **`CONFIRMED`** | `internal/routegate/gate.go:196,295,383,415`<br>`internal/routegate/persistence.go:173-210` | **`RouteGate` 8 入口无条件 `defer g.flush()` 争抢全局 `persist.mu` + 二次 `g.mu`**，落盘/清除期全网关队头阻塞。**修复**：在 `g.mu` 内判断 `len(g.pending) > before`，零变更路径完全跳过 `flush()`。 |
| **`261202-F-11`** | D8 | **`CONFIRMED`** | `internal/budget/manager.go:1075-1080,1474-1530`<br>`internal/gateway/service.go:745-783` | **HA `reserveAttemptDetailed` 本地 `state.Apply` 后 `WaitConfirmed` 失败丢弃 `Attempt` 永不结算**，永久泄漏 Project/Run 预算预留与 pending lease 直至重启。**修复**：确认失败时用 `context.WithoutCancel` 立即本地 `Settle` 0 成本释放未启动租约。 |
| **`261202-F-12`** | D3 | **`CONFIRMED`** | `internal/app/runtime.go:1908-1918`<br>`internal/app/admin_alerts.go:371-389`<br>`internal/alert/dispatcher.go:51-58,361,408` | **停机与热替换期 `alert.Endpoint.secret` 真实数据竞态**（`stopBackgroundWork` 先取消 `backgroundCtx` 触发 `clear(e.secret)`，后调 `r.alerts.Close()`）。**修复**：端点由 `Dispatcher` 引用计数管理或拷贝 `bytes.Clone(e.secret)`，且先 `r.alerts.Close()` 后清理退役端点。 |
| **`261202-F-13`** | D3 | **`CONFIRMED`** | `internal/alert/dispatcher.go:261-277,357-387,401-450`<br>`internal/app/runtime.go:1789-1918` | **`alert.Dispatcher.Close()` 不检 `shutdown` 且首跳无取消**，满队列黑洞 Webhook 阻塞停机最高 42 分钟，跳过 HA `system.shutdown` 确认并触发强杀。**修复**：`Dispatcher` 持有 `shutdownCtx`，`Close()` 立即 cancel 并终止队列消费与在途 HTTP 请求。 |
| **`261202-F-14`** | D7 | **`PARTIAL` (P1)** | `web/src/pages/ProjectsPage.tsx:518-525,773-779`<br>`web/src/components.tsx:95-103` | **`ProjectForm` 非受控 RHF `<select>` + 冷缓存/禁用策略过滤导致 DOM 失步**；禁用策略引发 409 锁死，且 Tab/blur 掠过 `<select>`（如改 Allowed CIDRs）由 RHF `onBlur` 静默置空 `_formValues` 而不触发 `isDirty`/`watch()`，保存即 HTTP 200 摘除线上 DLP/TokenGuard。**修复**：改为受控 `Controller`，保留当前绑定项（标记 disabled/loading）并等待策略查询就绪。 |

### 4.3 中危缺陷（P2 — 25 项，须排期整改或显式风险接受）

| ID | 域 | 来源 | 锚点 | 摘要 |
| --- | :---: | :---: | --- | --- |
| `261202-F-15` | D1 | `H-04` (S4) | `internal/adminauth/password.go:27-45` | Admin 登录 Argon2id 2 槽无 `ctx` 取消/超时且共享于 step-up；非默认直连多 IP 暴露时易排队耗尽 |
| `261202-F-16` | D7 | `H-03` (S4) | `web/src/pages/ProvidersPage.tsx:719-738`<br>`internal/app/admin_providers.go:52,1887` | Provider 启停 `PUT` 静默清空 `allowed_anthropic_betas`（`egress_proxy_id` 受 `optionalJSONString` 保护无恙） |
| `261202-F-17` | D7 | `H-07` (S4) | `web/src/pages/ProjectsPage.tsx:847-890` | 一次性 Gateway Key 弹窗缺 `setNavigationBlocked` 与 `beforeunload`，误点返回/刷新丢失唯一明文 |
| `261202-F-18` | D7 | `H-23`+`D7-F4` (S4) | `PoliciesPage.tsx:150`, `RedactionPoliciesSection.tsx:189`<br>`OutcomeWorkspace.tsx:137`, `OperationsPage.tsx:263,277`, `RuntimeSettingsForm.tsx:23,36` | `read_only` 角色残留可点击写/测试按钮并返回 403（含 `Policies`/`Redaction` 模拟测试跨栈不匹配及 `RuntimeSettingsForm` Enter 绕过） |
| `261202-F-19` | D1 | `D1-NEW-05` | `internal/gateway/service.go:2319-2443`<br>`internal/redaction/{inspect,stream}.go` | `nativeStreamGate.queue` 与 `StreamInspector`/`redaction.Stream` 索引 map 无内存/条目上限，恶意上游可致 OOM |
| `261202-F-20` | D1 | `D1-NEW-06` | `internal/gateway/inference_resources_store.go:331-470` | `POST /v1/files` 无项目/全局数量或字节配额（30 天 TTL、本地 `$0`、HA 2× 放大），单租户可打满磁盘 |
| `261202-F-21` | D1 | `D1-NEW-07` | `internal/app/admin_session.go:143-286`<br>`internal/app/admin_mfa.go:369-382` | Primary `verifyAnyTOTP` 不读 `cluster/totp-watermark`（跨节点/升主 90s 内可重放 TOTP）；Replica 登录缺按账号 MFA 限流 |
| `261202-F-22` | D1 | `D1-NEW-08` | `internal/contentscan/scanner.go:29-53`<br>`internal/gateway/inference_resources_store.go:342-355` | `\x01` 前缀 + `application/octet-stream` 绕过 `contentscan.Textual` 与入站文件秘钥脱敏 |
| `261202-F-23` | D1/D6 | `H-09` | `internal/config/default.go:50`, `runtime.go:1571-1585` | `admin.developer_workbench` 在非回环 Admin 监听上默认 `"enabled"` 代理数据面推理 |
| `261202-F-24` | D1/D5/D6/D8 | `H-10` | `internal/app/retained_ciphertext_rotation.go:19-54` | 存在任意 `failures/` 或 `provider-objects/` 文件即锁死 Master Key 应急轮换最长 30 天且无一致清理 CLI |
| `261202-F-25` | D1/D4 | `H-19` | `internal/safetransport/{transport,http_connect}.go` | 校验全部解析 IP 后仅拨号 `addresses[0]` 无回退，双栈/多 A 单点故障即全败 |
| `261202-F-26` | D2/D6 | `H-11` | `internal/gatewayapi/handler.go:64-122,398-503` | 同步 `POST /v1/responses` 与 `POST /v1/messages` 静默忽略 `Idempotency-Key`（且 deferred 未 trim、manifest 错标无状态端点） |
| `261202-F-27` | D2/D6 | `H-12` | `internal/gateway/deferred_response.go:164-173,588-774`<br>`internal/store/bolt/store_providers.go:586-654` | Deferred 单项目饱和置位全局 `blocked` 连坐退避 5s、`deferredRetryableFailure` 死代码、全桶 JSON 扫描 |
| `261202-F-28` | D2 | `H-18`+`D2-NEW-05` | `internal/limiter/manager.go:195-200`<br>`internal/gateway/service.go:3580,3652-3696` | Limiter 1 分钟满桶突发 + 改限清零负 TPM 债；省略 `max_tokens` 按 1024 预留易超支；`cappedOutputEstimate` 流断连反截断少计费 |
| `261202-F-29` | D2 | `D2-NEW-04/06` | `inference_resources_store.go:415-459,618-625`<br>`internal/tokenguard/manager.go:319-354` | `CreateFile` 本地拒单永久烧毁 30 天幂等键 + `DownloadFile` 吞 429/403；`tokenguard.RecheckCost` 无视 `observe/alert` 与 EWMA 预热硬拒 403 |
| `261202-F-30` | D4/D8 | `H-16` | `internal/store/bolt/store_pricing.go:802-1050,1139-1281` | `bucketDeploymentPricePins` 永不回收（`halro.db` 无限膨胀、无 `boltreopen`、启动与取消价格 O(N) 退化）+ 每尝试 2× 权威写 |
| `261202-F-31` | D3/D4 | `H-13` | `internal/budget/manager.go:1493-1520` | `appendApplyRecord` `O(N²)` `applyCond.Broadcast()` 惊群 + 每事件 `slices.Clone(m.observers)`；`CloseRun` 跨网络等待 |
| `261202-F-32` | D4 | `H-17`+`D4-NEW-02/03` | `ledger/event.go:675,887`, `tokenguard/manager.go:822`<br>`app/provider_resources.go:150`, `app/ledger_seal.go:113` | 长跑无界集合（`State.balances`、`OutcomePinCommitFailed`、EWMA `subjects`、删项目 `sync.Map`）；`reapProviderResources` 逐条 fsync；WAL 压缩限 1 段/小时（>24 req/s 永久积压） |
| `261202-F-33` | D3 | `H-14`+`H-15`+`D3-NEW-05` | `app/health.go:46-92`, `app/runtime.go:1413,1854`<br>`gatewayapi/handler.go:631,685` | 主动探活单协程串行 + 停机取消误标失败；HTTP Server 串行排空 + 停机同步 `exportUsageParquet` 无超时；Anthropic 流停顿 >15s 后静默丢终态 `error` 事件 |
| `261202-F-34` | D1/D3/D8 | `D3-NEW-03`/`D8-F-03` | `store/bolt/journal_tx.go:251-330`<br>`store_providers.go:415`, `store_admin.go:410..765` | HA `metadataOpRequiresConfirmation` 遗漏 Provider/Deployment/Route 禁用删除与价格隔离；11 处需确认写方法误用 `s.update(context.Background())` 不可取消 |
| `261202-F-35` | D8 | `D8-F-02` | `internal/store/bolt/store.go:20,1044-1161` | `v0.18.0` 写 Epoch 6 / Usage Schema 11 却未新增 Migration 44 升 `keyLedgerFeatureEpoch` (`5→6`) 与 `"v6"` 门禁（S3 实机备份输出已印证） |
| `261202-F-36` | D4/D8 | `D8-F-04/05`+`H-28` | `app/metrics.go:493,589,626`, `replication_runtime.go:1195`<br>`alert-rules.yml`, `admin_session.go:670-700` | `/metrics` 4 处交错输出违反 Prometheus 文本规范；5 项关键损坏/隔离/丢弃指标零告警；`flushAdminAuditBatches` 领航阻塞/强制停机竞态；24h `release_24h` 基线未归档 |
| `261202-F-37` | D5 | `H-20`+`D5-02/03/05/06` | `internal/app/`, `cmd/halro-ha-health/`<br>`provider/profile.go:146-380`, `gateway/service.go:1877,2071,2221` | `internal/app` 上帝包致 `halro-ha-health` 膨胀至 468 依赖/17.1 MiB；`LegacyAdapterBridge` 11 接口静态欺骗；`masterkey`/`kms` 控制面分裂与全局 `processKMSMetrics`；每次原生 Anthropic 请求重建 `NativeSchemaRegistry` |
| `261202-F-38` | D6 | `H-21`+`D6-NEW-01..07,09` | `gatewayapi/{handler,inference_resources}.go`<br>`config/{config,default}.*`, `endpoint-manifests.json`, `docs/` | 超体 400 vs 413；15 资源端点缺 `X-Request-ID`；`ledger.seal.enabled` 精简配置静默 `false`；`console_window_days > 3650` 过 `config check` 却启动崩溃；`endpoint-manifests.json` 广告 8 个 Withheld Profile；多处文档/模板/契约漂移与 Pre-1.0.0 遗留 shim |
| `261202-F-39` | D7 | `H-22`+`H-24`+`H-25`+`H-27` | `DeploymentsPage.tsx:408,2549`, `ProvidersPage.tsx:552`<br>`AppearanceForm.tsx`, `LanguageSettingsForm.tsx`, `Layout.tsx:101`, `SettingsPage.tsx:114` | Step-Up 401 误弹常驻红错 Toast；Settings → General 并发偏好竞争与不回滚；6 处 Cancel 绕过 `dirty` + 定价/MFA 弹窗缺 `closeDisabled`/`<ReauthFields>`；SPA 导航绕过/深链接/`PoliciesPage` 局部页过滤 |

### 4.4 低危与优化建议（P3 — 5 项，不阻断）

| ID | 域 | 锚点 | 摘要 |
| --- | :---: | --- | --- |
| `261202-F-40` | D3 | `store/bolt/journal_entry.go:245-248`, `routegate/gate.go:462-472` | `commitBatch` 持锁调 `WaitConfirmed`（当前不可达潜伏陷阱）；`routegate.Lease.Done` 半开探活 4 锁 TOCTOU |
| `261202-F-41` | D4 | `provider.go:1006`, `service.go:3250`, `limiter/manager.go:97`, `sse.go:76`, `ledger/log.go:538,1166`, `DeploymentsPage.tsx:266` | 热路径微优化（`cloneTargets`/5× `slices.Clone`/`LoadOrStore`/空 `sources` map/SSE 逐字节/WAL 双读与 3 syscall/`lockProject` 6× 时钟）+ 前端 N+1 价格请求与后台 `setInterval` |
| `261202-F-42` | D1/D7 | `safetransport/transport.go:298`, `PasswordChangeForm.tsx:56`, `MFASettings.tsx:120` | 纵深加固：`AllowPrivate: true` 下补封 AWS IPv6 IMDS `fd00:ec2::254`；`PasswordChangeForm` Cancel 清空密码 state；`MFASettings` Disable `onSubmit` 补防御性 `confirmed` 校验 |
| `261202-F-43` | D2/D5/D6 | `web/vite.config.ts:18`, `Makefile:50`, `provider/anthropic/adapter.go:17`, `gateway/{resource_billing,service}.go` | 清理 `vite.config.ts` 过期 `@tanstack/react-table`、`provider/anthropic` 去 `compatibility/openai` 依赖、次级流控细节（`sourcelimit` `Retry-After>=1s`、备选切换去 sleep 等） |
| `261202-F-44` | D7 | `Layout.tsx:145`, `OperationsPage.tsx:128`, `DeveloperPage.tsx:729`, `DeploymentsPage.tsx:2466` | 前端抛光：`Gateway Online` 接入真实 `system-status`、审计链加载中性态、去除英文界面硬编码中文顿号 `、` |

---

## 5. S5 整改优先级路线图（按“严重度 × 杠杆 × 修复成本”）

### Wave 0 — 紧急止血（P0 + 零争议高危 P1，建议首个 PR 集合）
1. **`F-01`（P0）**：锁定 `Store.TrimMetadataJournal`，保留失败句柄，重装 HA `afterDurable`/`waitConfirmed` 钩子并按 Replica 进度限幅。
2. **`F-06`（P1，极低成本）**：拆分 `GuardOpenAI` 与 `GuardAnthropic` 密钥提取器，彻底封堵 OpenAI `/v1/*` 冲突双头绕过 Pre-Body Auth 与 `Project.MaxRequestBytes`。
3. **`F-02`（P1，低成本）**：`credentialFromInput` & `providerEgressAuthCredential` 禁止变更 `audience`/`endpoint` 时省略密文（对齐 `admin_alerts.go:287-294`）。
4. **`F-03` & `F-05`（P1，低成本）**：`downloadUpstreamFile` 接入出站脱敏；`failurecapture` `writeCapture` 写入前对 `GatewayRequest` 执行入站脱敏。
5. **`F-10`（P1，极低成本）**：`routegate` 仅在 `len(g.pending) > before` 时调用 `g.flush()`，立刻消除全网关路由热路径队头阻塞。
6. **`F-12` & `F-13`（P1，低成本）**：调整 `stopBackgroundWork` 顺序 + `alert.Dispatcher` `shutdownCtx` 取消与 `secret` 所有权隔离。

### Wave 1 — 剩余阻断 P1 清零
7. **`F-04`（P1）**：`updateAdminProject` & `updateAdminProjectKey` 补齐 Step-Up 二次认证（同步更新前端 `ProjectsPage` Step-Up 交互）。
8. **`F-07`（P1）**：流式出站脱敏、客户端写超时/`EPIPE` 及项目 `MaxStreamDuration` 与 `RouteGate` 故障隔离。
9. **`F-08` & `F-09`（P1）**：`SubmitDeferredResponse` 补 Token/TPM 校验 + `ErrTPMRequestTooLarge`；抽取 `executeGenerate`/`generateStream`/`Embeddings` 共享调度骨架修复 429 烧毁 24h 幂等键等 4 项分叉。
10. **`F-11`（P1）**：HA `reserveAttemptDetailed` 确认失败时用 `context.WithoutCancel` 立即本地 `Settle` 释放预留。
11. **`F-14`（P1）**：`ProjectsPage.tsx` 策略下拉改受控 `Controller`，保留禁用/加载项，彻底消除冷缓存/blur 静默解绑线上 DLP。

### Wave 2 — 高杠杆 P2 治理（稳定性、长跑与可观测性）
- **存储/升级/长跑**：`F-35`（Migration 44 补齐 Epoch 6 门禁）、`F-30`（`bucketDeploymentPricePins` 裁剪 + 价格版本引用集）、`F-32`（批量 reap 幂等键 + WAL 压缩提速 + 无界 map 回收）、`F-24`（Master Key 轮换支持留存密文重加密/显式清理）、`F-34`（补齐 HA 确认类与 11 处 `s.updateContext`）。
- **可观测/性能/流控/安全**：`F-36`（修 `/metrics` 4 处交错 + 补 5 条告警 + `flushAdminAuditBatches` + 24h soak）、`F-31`（消除 `applyCond.Broadcast()` 惊群）、`F-19` & `F-20` & `F-21` & `F-22`（流式红线限界、`/v1/files` 配额、Replica TOTP 同步与限流、二进制前缀脱敏）、`F-33`（并发探活 + 并行 HTTP 排空 + Anthropic `SetWriteDeadline`）。
- **前端与产品一致性**：`F-16`（Provider 启停保留 `allowed_anthropic_betas`）、`F-17`（Gateway Key 离开拦截）、`F-18`（`read_only` 权限一致）、`F-39`（Step-Up Toast/并发偏好/`dirty` 拦截）、`F-26` & `F-27` & `F-28` & `F-29` & `F-38`（幂等/413/`ledger.seal` 默认值/manifest 与文档对齐）。

### Wave 3 — 架构演化与 P3 抛光
- `F-37`（`LegacyAdapterBridge` 换 `provider.As[T]`、切断 `cmd/halro-ha-health -> internal/app`、`NativeSchemaRegistry` 单例化、渐进拆分 `internal/app`）、`F-40` ~ `F-44`。

---

## 6. 证据缺口与 S6 签字前提

1. **非沙箱宿主补跑项**：本轮标准沙箱限制回环 TCP 连接，故 `HALRO_STRESS=1` 千并发 SSE 压测、`internal/replication` 2 个 loopback TCP 用例、`tests/compatibility/{go,node,python}` 及真实浏览器旅程（Light/Dark/320–1440px/200% 缩放）须在 Wave 0–1 修复后的候选上于非沙箱宿主或 CI 补齐。
2. **24h 长稳与最终门禁**：Wave 0–1 全部 14 项 P0/P1 清零并完成反向验证回归测试后，在最终冻结 SHA 上执行一次 `make full-check`（含 Node 22 重建 `internal/webui/dist` 零漂移校验）与 S6 复评签字。
