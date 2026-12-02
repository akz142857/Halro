# Halro `v0.18.0`（`9649ecb8`）S4 对抗证伪裁决记录

> **裁决日期**：2026-12-02
> **绑定候选**：`9649ecb8e2006769a42bdb56da7c159984f60a36`（`v0.18.0`）
> **执行方法**：按 [`docs/review/README.md`](../README.md) 与 [`milestone-professional-review-plan.zh-CN.md`](../milestone-professional-review-plan.zh-CN.md) §6.6，派发 4 个无原评审上下文的独立对抗证伪 Agent（Verifier A/B/C/D），默认所有 P0/P1 及高影响候选为假，从公开入口逆向追踪代码防线并裁决 `CONFIRMED / PARTIAL / REFUTED / UNVERIFIED`。

---

## 1. 对抗裁决总览（19 项候选）

- **升级为 `P0`**：1 项（`D4-NEW-01` 在 HA 模式下升级为 `P0`）
- **维持 `P1`（`CONFIRMED` / `PARTIAL`）**：13 项
- **校准降级为 `P2`**：4 项（`H-04`、`H-03`、`H-07`、`D7-F4-RBAC`）
- **完全证伪（`REFUTED`）**：1 项（`D7-F7-MFA` 回车绕过禁用 MFA 勾选框）
- *(另：S1 阶段已由 D1/D8 交叉证伪 `H-08` `unconfirmedMetadata` 窗口闭环，D3 将 `H-02` 校准为 P3 潜伏)*

| 候选编号 | 原发现 ID | 证伪组 | 对抗裁决 | 原严重度 | 裁定严重度 | 对应正式 Finding | 核心裁决依据 |
| --- | --- | :---: | :---: | :---: | :---: | :---: | --- |
| `CAND-C2` | `D4-NEW-01` | C | **`CONFIRMED`（升级）** | P1 | **P0 (HA) / P1 (单机)** | `261202-F-01` | `TrimMetadataJournal` 无锁 `Close→nil→Trim→Open`；重开后 `afterDurable`/`waitConfirmed` 永久归 `nil`（全仓仅启动注册一次），HA 撤销确认静默返回 `nil` 且停止复制。 |
| `CAND-A1` | `D1-NEW-01` | A | **`CONFIRMED`** | P1 | **P1** | `261202-F-02` | `credentialFromInput` / `providerEgressAuthCredential` 省略密文时静默解密并重绑新 `base_url`/`endpoint` AAD（覆盖全部 `RegionScopeNone`/`Fixed` 服务商与所有代理）；违背 `admin_alerts.go:287-294` 同源不变量。 |
| `CAND-A2` | `D1-NEW-02` | A | **`CONFIRMED`** | P1 | **P1** | `261202-F-03` | OpenAI Batch 注册 `ObjectPath == ""`；`GET /v1/files/{id}/content` → `downloadUpstreamFile` 完全跳过出站脱敏，未调用 `redactBatchResults` / `redactor`。 |
| `CAND-A3` | `D1-NEW-03` | A | **`CONFIRMED`** | P1 | **P1** | `261202-F-04` | `PUT /projects/{id}` 与 `PUT /projects/{id}/keys/{keyID}` 无任何 Step-Up 校验，被盗 Session 可免密码/TOTP 摘除 DLP/TokenGuard/CIDR 并启用/提权旧 Key。 |
| `CAND-A4` | `D1-NEW-04` | A | **`CONFIRMED`** | P1 | **P1** | `261202-F-05` | 开启 Failure Capture 且项目启用入站 `redact` 策略时，`GatewayRequest` 原样落盘未脱敏 PII 并通过 `requireAdmin` 返回给 `read_only` 管理员。 |
| `CAND-B1` | `D2-NEW-01` | B | **`CONFIRMED`** | P1 | **P1** | `261202-F-06` | `GuardOpenAI` 调 `anthropicGatewayKey`：全部 OpenAI `/v1/*` 带冲突 `Authorization: Bearer` + `x-api-key` 100% 绕过 Pre-Body Auth 及全仓唯一的 `Project.MaxRequestBytes`（`/halro/v1/*` 有 16 KiB 与 pre-body 鉴权部分缓解）。 |
| `CAND-B2` | `D2-NEW-02` / `D3-NEW-04` | B | **`CONFIRMED`（扩面）** | P1 | **P1** | `261202-F-07` | 三类流式错误均不被 `reportGate` 排除，5 次挂起 `ScopeDeployment`；`MaxStreamDuration` 预响应头及 OpenAI Responses **流中途**（`responses_stream.go:64-66`）更直接挂起整个 `ScopeProvider`。 |
| `CAND-B3` | `D2-NEW-03` | B | **`CONFIRMED`** | P1 | **P1** | `261202-F-08` | `SubmitDeferredResponse` 无 token/TPM 检查；`totalTokens > project.TPM` 无重排上限，触发 24h 无线循环（2× bbolt 写 + 解密 + 置位全局 `blocked`，其他项目 `nudge()` 甚至加速抖动）。 |
| `CAND-B4` | `H-05` | B | **`CONFIRMED`** | P1 | **P1** | `261202-F-09` | `generateStream`/`Embeddings` 四重分叉全部成立：干净 429 永久烧毁 24h 幂等键为 `creationUnknown`、全 429 降级 503、校验前双写 bbolt、健康备选切换多睡 2s。 |
| `CAND-C1` | `H-01` | C | **`CONFIRMED`** | P1 | **P1** | `261202-F-10` | `Gate` 8 个入口无条件 `defer g.flush()` 争抢 `g.persist.mu` + 二次 `g.mu`；`PutRouteSuspension` / `ClearDurable` 持锁写盘与 fsync 期间全网关路由队头阻塞。 |
| `CAND-C3` | `D8-F-01` | C | **`CONFIRMED`** | P1 | **P1** | `261202-F-11` | HA `reserveAttemptDetailed` 本地 `state.Apply` 后 `WaitConfirmed` 失败丢弃 `Attempt`，无运行期 scrubber，永久泄漏 Project/Run `ReservedMicrosUSD` 与 pending lease 直至重启。 |
| `CAND-C4` | `D3-NEW-01` | C | **`CONFIRMED`** | P1 | **P1** | `261202-F-12` | `worker()`/`TestEndpoint()` 浅拷贝共享 `secret []byte`；`stopBackgroundWork()` 先取消 `backgroundCtx` 触发 `clear(e.secret)` 后调 `r.alerts.Close()`，构成确定 Go 数据竞态。 |
| `CAND-C5` | `D3-NEW-02` | C | **`CONFIRMED`** | P1 | **P1** | `261202-F-13` | `Dispatcher.Close()` 不检 `shutdown` 且 `deliver()` 首跳用 `context.Background()`；默认 `1024/2 × 5s = 42m40s`，吹穿 `ShutdownTimeout` 并跳过 HA 停机审计确认。 |
| `CAND-D2` | `H-06`（+冷缓存） | D | **`PARTIAL`** | P1 | **P1** | `261202-F-14` | RHF v7.92.0 实证：直接保存不触碰 `<select>` 不解绑（推翻裸保存主张）；**但冷缓存/禁用策略导致 DOM 失步，编辑安全控制时 Tab/blur 掠过 `<select>` 会由 RHF `onBlur` 静默置空 `_formValues` 且不刷新 `watch()`/`isDirty`，保存即 HTTP 200 摘除线上 DLP/TokenGuard**。 |
| `CAND-A5` | `H-04` | A | **`PARTIAL`** | P1 | **P2** | `261202-F-15` | 技术机制 100% 成立（实测 ~63ms/hash，2 槽无取消且与 step-up 共享），但仅在非默认直连多 IP 暴露 `admin_listen` 时可达（默认 loopback，单 L7 代理下坍缩为 5 RPM），且代码已有 v1.0.0 权衡注释。 |
| `CAND-D1` | `H-03` | D | **`CONFIRMED`** | P1 | **P2** | `261202-F-16` | 精确证实：`egress_proxy_id` 受 `optionalJSONString` 保护无恙，`allowed_anthropic_betas` 为普通 `[]string` 确被启停 `PUT` 以 HTTP 200 静默清空。影响范围限定于配置了 Beta 白名单的 Anthropic/Mantle 连接，校准为 P2。 |
| `CAND-D3` | `H-07` | D | **`CONFIRMED`** | P1 | **P2** | `261202-F-17` | 实证 `Modal`、`Layout`、`CreateKey` 均未绑定 `setNavigationBlocked`/`beforeunload`，返回/刷新即失唯一明文；因可立即撤销重签且需人工误触，校准为 P2。 |
| `CAND-D5` | `D7-F4-RBAC` | D | **`CONFIRMED`** | P2 | **P2** | `261202-F-18` | `PoliciesPage.tsx:150` 与 `RedactionPoliciesSection.tsx:189` 对 `read_only` 放行且测试断言启用，后端 `runtime.go:2419,2425` 强制 `requireAdminMutation` 返回 `403 read_only_role`。 |
| `CAND-D4` | `D7-F7-MFA` | D | **`REFUTED`** | P2 | **P3 (仅加固)** | — | `<button className="button danger" disabled={!confirmed}>` 为表单默认提交按钮；按 WHATWG HTML §4.10.21.2，禁用态默认按钮阻止回车隐式提交。仅保留防御性代码加固建议。 |

---

## 2. 关键校准与价值说明

1. **防漏报升级**：S4 证伪不仅验证了 `D4-NEW-01` 的锁竞态，还通过全仓 `git grep SetMetadataJournalAfterDurable` 证实 HA 钩子在重开后**永久丢失且 `WaitConfirmed` 静默返回 `nil`**，果断将其从 P1 升级为 **HA 模式 P0**；并对 `D2-NEW-02` 发现 OpenAI Responses **流中途** `MaxStreamDuration` 同样直击 `ScopeProvider`。
2. **防误报与精准定级**：
   - 通过深入 `react-hook-form@7.92.0` 源码与 jsdom 实测，把 `H-06` 从笼统的“打开保存即清空”精准刻画为“冷缓存 DOM 失步 + `onBlur` 静默清零且抑制 `isDirty`/`watch()` 刷新 + 禁用策略 409 锁死”，避免修复遗漏根因；
   - 依 WHATWG 规范证伪 `D7-F7-MFA` 回车绕过，避免误报；
   - 将受部署前置条件约束的 `H-04`（Argon2 排队）和局部受影响/可撤销的 `H-03`/`H-07` 合理校准为 P2，使最终 P0/P1 清单高度聚焦、零水分。
