# Halro 评审修复与回归验证 · F01–F04

2026-12-29 · `dev` · 基线 `fb436ca8b2f06ca933c4b3b2358dd7123b4513cc`（v0.21.2）

**[原评审](deep-code-review.zh-CN.md)的 4 项 P1 均已修复并通过本地验证。** 主审和三个 Agent 分别负责用量归档、请求限额、流式结算、管理台，并交叉复核关键路径。本报告记录第一轮修复的验证结果。F05–F12 及合并后的验证结果见[第二轮修复报告](p2-p3-remediation.zh-CN.md)。

| 项目 | 修复前 | 修复后的实测结果 |
| --- | --- | --- |
| [F01](deep-code-review.zh-CN.md#f01) 输出上限 | 省略参数时，项目上限 512 被拒绝，1,024 未发往上游 | 两种上限都进入最终请求体，预留分别为 1,027 和 2,051 微美元 |
| [F02](deep-code-review.zh-CN.md#f02) 流式重试 | HTTP 200 后首帧前断流，主备各执行一次，主路记零 | 主路一次、备路零次。无用量时估算 43 微美元，有可信终帧时按实记 28 微美元 |
| [F03](deep-code-review.zh-CN.md#f03) 编辑冲突 | 旧表单借用新版本，可把 2 美元预算写回 50 美元 | 已知冲突禁止提交，过期请求返回 412。重新加载并改名后，数据库里的日预算仍为 2 美元 |
| [F04](deep-code-review.zh-CN.md#f04) 跨日裁剪 | 删除中间补结事件，导致对账和新备份失败 | 两种清理入口均保留 3 笔结算。重启、对账、创建并验证加密备份均成功 |

金额来自固定价格和模拟上游。测试没有访问真实计费服务，也没有操作生产数据。

## F01 · 按每个候选的有效上限派发

[网关](../../../internal/gateway/service.go#L4035)保留原请求用于幂等判断。调用方省略两个上限字段时，网关在筛选路由前将项目正数上限写入派发副本。模型能力按单个候选判断，输出预留和 TPM 按候选数合计，输入只算一次。[延迟任务](../../../internal/gateway/deferred_response.go#L455)入队时校验并固定目标，实际执行时再读取项目上限。

[请求体与账本回归](../../../internal/gateway/output_limit_test.go#L101)覆盖 512、1,023、1,024、2,048，显式上限、超限拒绝、流式、多候选、延迟执行、版本化价格及幂等重试。

- 上限 512、`n=3` 时，上游收到 512，账本预留 1,536 个输出 token。延迟任务入队后上限从 512 降至 256，实际发送 256。
- 项目与调用方都未指定上限时，1,024 只参与本地估算。显式参数保留原协议语义。以 DeepSeek 为例，开启思考时显式 `max_tokens` 只约束可见答案。若调用方省略上限且该模式无法表达项目要求的完整输出上限，网关会排除该路由。
- 上游仍可能忽略参数。模拟上游在 1,024 上限下报告 4,096 个输出 token，账本按实际用量记 8,202 微美元。修改项目限额后重用原幂等键，调用次数仍为一次。

## F02 · 区分上游已接受、协议已开始和下游已收到内容

[Mantle Responses](../../../internal/provider/bedrockmantle/adapter.go#L268) 和 [Anthropic](../../../internal/provider/anthropic/adapter.go#L614) 收到 2xx 后，遇到空流、坏帧、异常顺序或截断会标记执行结果不确定。[网关](../../../internal/gateway/service.go#L2885)对只有 `[DONE]` 等语义不完整的流采用同样处理。原生 Anthropic 的 [首帧校验](../../../internal/anthropicapi/stream.go#L48)和[模型名改写](../../../internal/gateway/service.go#L2267)会拒绝缺失、为 `null` 或类型不是对象的 `message` 字段，避免异常退出及错误零结算。

[23 个网关场景](../../../internal/gateway/accepted_stream_test.go#L67)使用实际适配器和模拟 HTTP 传输，覆盖 Mantle、Anthropic 转换路径和 OpenAI Chat。另有[原生 Messages 首帧回归](../../../internal/gateway/native_messages_test.go#L306)。

| 输入或故障 | 断言 |
| --- | --- |
| 已接受后首帧前 EOF，无可用计数 | 估算 3 输入、20 输出，停止重试和回退。相同幂等键重放返回 409 |
| Mantle 直接返回终帧，含 12 输入、8 输出 | 报协议错误，不下发异常内容。保留可信用量，负计数或已知身份不匹配的用量不采信 |
| Anthropic 只收到开始帧 | 保留 12 个已报告输入 token，缺失的输出按 20 估算 |
| 明确返回 HTTP 429 | 主路记零并进入冷却，备路执行一次，记 20 微美元 |

场景同时检查未结预留和账本重放后的活动请求归零。Gemini、Bedrock Converse 与 OpenAI Responses 另有适配器级对照测试，未逐项重复上述网关矩阵。

## F03 · 草稿和版本号一起保存

[编辑入口](../../../web/src/pages/ProjectsPage.tsx#L143)在打开时保留项目快照及修订号。列表刷新、筛选变化和二次认证不会替换草稿的版本。[冲突处理](../../../web/src/pages/ProjectsPage.tsx#L840)拦截保存按钮和回车提交。用户确认重新加载后，表单读取同一项目的新版本，清空旧认证信息。重载失败时草稿仍在，成功后需要重新应用想保留的改动。

[三个前端回归用例](../../../web/src/pages/ProjectsPage.test.tsx#L1096)覆盖重连、二次认证、筛选移出、412、取消和重载重试，同时核对预算、可用模型、CIDR、输入上限及策略绑定。中英文提示和嵌入资源已同步。

另用临时 Go 测试通过两个独立会话访问[真实 Admin 路由](../../../internal/app/admin_projects.go#L106)，直接回读临时 bbolt。甲首次改名收到 401，乙用 v1 将预算降到 2 美元，甲完成认证后用 v1 提交收到 412，存储仍为 v2。按 v2 重新提交新名称后返回 200，存储为 v3、2 美元。此联验通过 Go overlay 执行，仓库保留前端回归用例。

## F04 · 保持归档与账本可对账

[裁剪逻辑](../../../internal/usage/parquet.go#L413)按账本序号排序，只移除开头连续过期且与后续序号范围不交叠的分区。遇到仍须保留的分区即停止。即使全部分区过期，导出进度也不回退。跨日补结可能让少数旧分区多保留一段时间，符合最短保留期约定。

- [归档测试](../../../internal/usage/retention_contract_test.go#L132)覆盖 Parquet、NDJSON，按时间顺序、末尾补结、中间补结、前面另有过期分区四种排列，以及旧版序号范围交叠、重复裁剪、全量过期和再次导出。
- [运行时测试](../../../internal/app/usage_retention_contract_test.go#L116)真实创建未结租约，经关闭和重开恢复，执行在线维护与离线清理。人为移除中间记录后，对账和备份仍会拒绝该归档。用停服副本重建、验证并切换后，原目录再次通过对账和备份校验。

**已有缺口需要单独处理。** 升级不会自动回填。对于账本完整的单机实例，请按[离线恢复步骤](../../contracts/usage-storage.md#recover-an-archive-with-a-gap-after-pruning)停服并保留原目录。在独立副本上移开 `usage/`，重放完整账本，按有效截止日裁剪，完成对账和备份校验后仅替换归档，再复验。集群环境未验证该切换流程。

## 验证记录

本地环境为 macOS arm64、Go 1.27.3、Node.js 22.22.2、npm 10.9.7。每项问题在修复前都有失败用例或复现实验，修复后执行了定向验证及下列检查。

| 检查 | 结果 |
| --- | --- |
| `go test -count=1 ./...` | 70 个包通过，11 个包无测试文件，0 个失败。关闭真实服务商付费测试 |
| `go test -race -count=1 ./internal/app -run '^TestRecoveredUsageSurvivesPruningAndBackup$'` | 通过，覆盖重启、恢复、清理和备份生命周期 |
| `go vet` | 6 个改动包通过，含 anthropicapi、app、gateway、provider/anthropic、provider/bedrockmantle、usage |
| `web/` 下的 `npm run typecheck`、`npm test`、`npm run build` | 全部通过。56 个测试文件、925 项测试通过。初始资源 gzip 263,243 字节，35 个构建文件通过扫描 |
| 嵌入资源一致性 | 在独立临时目录使用同一份前端源码重新运行 Vite 构建，用 `git diff --no-index --exit-code` 对比 `internal/webui/dist`，零差异 |
| 格式与差异 | 修改和新增的 Go 文件经 `gofmt -l` 检查无输出，`git diff --check` 通过 |
