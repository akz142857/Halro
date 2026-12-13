# 请求结算、用量证据与崩溃恢复

本次核对的对象是本机独立账本。下列金额均为测试费率下的微美元，没有调用付费模型。历史账本缺失的原始用量不能通过重新计价恢复。

## 反例及验收标准

| 原始反例 | 修复后要求 | 测试 |
| --- | --- | --- |
| 同一预留被重复开始或结算，第二条已落盘，重放失败 | 非法操作在追加前被拒绝。32 个竞争结算中只有一个成功，完整重放有 5 帧、费用 20 | [账本边界与并发](../../../internal/budget/transition_test.go) |
| 结算时更换 RequestID、KeyID 或价格快照 | 请求归属、路由和冻结价格必须与原始预留相符。未开始的尝试只能按未服务路径零额释放 | [状态转换](../../../internal/ledger/request.go) |
| 带 Run 的上游调用异常中断，先关闭请求导致后续恢复丢失归属 | 进程内异常先保守结算再关闭。旧日志提前关闭时，保留归属至最后一笔预留释放 | [异常和重放](../../../internal/gateway/accounting_recovery_test.go) |
| 接受后、开始后或扣费后崩溃，预留清零但请求一直进行中 | 普通请求均可结束。重复恢复不能多扣。仍需轮询的资源保留原预留 | [快照与重启](../../../internal/app/ledger_state_test.go) |
| 批处理 4 输入、2 输出、总数 6，额外的 input_tokens 为 null | 采用完整的 Chat 计数，费用为 4 + 2 × 2 + 200 = 208。二次轮询不再收费 | [批处理](../../../internal/gateway/resource_billing_test.go) |
| 仅输出 2，估算输入 3，普通输入单价 1，缓存写入单价 3，输出单价 2 | 只对估算的输入使用保守费率，同步和批处理均按 3 × 3 + 2 × 2 = 13 估价 | [混合计价](../../../internal/gateway/usage_evidence_test.go) |
| 每候选 20，候选数 3，输入 3 | 预留 60 个输出，输入只计一次，金额 123。若实际用量返回则按实结算 | [候选预留](../../../internal/gateway/usage_evidence_test.go) |
| Gemini 和 Bedrock 只给出总数 15 | 保留总数并估算分配。若另报输入 10，则恢复输出 5。显式全零与缺失分别处理 | [Gemini](../../../internal/provider/gemini/usage_evidence_test.go)、[Bedrock](../../../internal/provider/bedrock/usage_evidence_test.go) |
| Anthropic 返回输入 50、缓存读取 100，缺少输出 | 保留 150 个输入和其中 100 个缓存读取，仅估算输出 | [原生消息](../../../internal/gateway/accounting_recovery_test.go) |
| Gemini 嵌入数组的第二次调用返回 429 | 三项输入只调用两次，只对成功的第一项标记本地估算，不重试整批 | [网关与模拟传输](../../../internal/gateway/accepted_response_test.go) |

## 证明范围与复验

[结算模型](settlement.smt2)假设单写者、有效的账本前缀、唯一的新尝试 ID，且同一请求从校验到本地应用持有排他锁。每个尝试最多贡献一个待结算项。合法结算消耗该项，因而第二次结算不再满足前置条件。单独关闭要求待结算数为零，合批关闭要求结算前恰有一项。持久化在两帧之间中断时，恢复只需补写关闭事件。不同请求并发时，溢出保护把已提交量和本地应用前的在途增量合并检查。

[用量模型](usage-estimates.smt2)覆盖总数拆分、差额和上界。Go 测试独立构造 2 种协议 × 17 种输入 × 17 种输出 × 8 种字段组合 × 2 种输入估算 × 2 种输出上限，共 18,496 个用例，对比分项和金额。下列两条命令应分别返回四个和三个 unsat。

```sh
z3 docs/review/261213/settlement.smt2
z3 docs/review/261213/usage-estimates.smt2
go test -count=1 ./internal/budget ./internal/ledger ./internal/gateway ./internal/provider/gemini ./internal/provider/bedrock
go test -count=1 ./internal/app -run 'Test(RuntimeShutdownWritesTheStateTheNextStartResumesFrom|RecoveredLeaseAttributionSurvivesUsageHistoryAndParquet|SIGKILLLeavesEveryReportedRequestRecoverable)$'
```

以上模型只证明列出的算术和状态规则。它们不验证 Go 编译结果、真实存储设备断电行为或供应商账单。快照版本升级与历史数据边界见[存储契约](../../contracts/usage-storage.md)。
