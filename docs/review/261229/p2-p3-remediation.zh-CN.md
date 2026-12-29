# Halro 评审修复与回归验证 · F05–F12

2026-12-29 · `dev` · 基线 `fb436ca8b2f06ca933c4b3b2358dd7123b4513cc`（v0.21.2）

**[原评审](deep-code-review.zh-CN.md)剩余 7 项 P2 和 1 项 P3 均已修复并通过本地验证。** 四个 Agent 分工处理配置迁移、用量存储、管理台和发布工具，并交叉复核。本轮验证覆盖包括[前一轮 P1 修复](p1-remediation.zh-CN.md)在内的全部 12 项改动。

## 逐项复测

| 编号 | 修复 | 回归结果 |
| --- | --- | --- |
| [F05](deep-code-review.zh-CN.md#f05) · P2 | [配置迁移](../../../internal/config/retirement.go#L232)按 YAML 键值对编辑。写入前重新解析、比较值和类型，再走配置加载校验 | [CLI 回归](../../../cmd/halro/config_migrate_test.go#L53)验证行内、跨行花括号、分行三种写法。删除旧键后 `max_total_attempts` 都保持 1，备份与原文逐字节一致 |
| [F06](deep-code-review.zh-CN.md#f06) · P2 | [部署预检](../../../web/src/pages/DeploymentsPage.tsx#L1827)绑定部署、修订号、连接信息和完整草稿。确认时提交已检查的快照 | [在途修改测试](../../../web/src/pages/DeploymentsPage.test.tsx#L270)先取消工具、再取消流式，必须重新检查路由。旧结果即使为空也不能自动保存。关闭、重叠请求和修订变化均有覆盖 |
| [F07](deep-code-review.zh-CN.md#f07) · P2 | [归档裁剪](../../../internal/usage/parquet.go#L413)将待删除项与保留集合一同写入清单。删除和目录同步完成后才清除记录并统计整批结果 | [两种格式、两个故障位置](../../../internal/usage/prune_retry_test.go#L11)均可在重开、追加导出后完成重试。再次执行计数为零，待复用的清单外文件保留并可被后续导出接管 |
| [F08](deep-code-review.zh-CN.md#f08) · P2 | [请求详情](../../../internal/usage/query.go#L193)和[仪表盘](../../../internal/usage/query.go#L251)各在一次 bbolt 读事务中取得所需数据 | [并发时序测试](../../../internal/usage/query_snapshot_test.go#L16)中，内存已到序号 3、数据库只提交到 2 时仍能查到请求。仪表盘水位、活跃、完成、尝试依次为 2、1、0、1，下一次读取为 3、0、1、1 |
| [F09](deep-code-review.zh-CN.md#f09) · P2 | [模型刷新](../../../web/src/pages/DeploymentsPage.tsx#L1515)按发起时的服务商、连接和已知凭据版本写缓存，同一服务商只接受最新一次刷新 | [乱序测试](../../../web/src/pages/DeploymentsPage.test.tsx#L1143)中，A 的迟到响应不改变 B 的选项。切回 A、连续刷新倒序返回、连接或凭据升级都能得到各自正确的列表 |
| [F10](deep-code-review.zh-CN.md#f10) · P2 | [项目页](../../../web/src/pages/ProjectsPage.tsx#L137)按 URL 选择项目。首屏找不到指定 ID 时读取单项目接口，仅在没有 ID 时默认选首项 | [跨页回归](../../../web/src/pages/ProjectsPage.test.tsx#L912)中，首屏 50 条，目标第 51 个，只请求目标的密钥。等待、403 和 404 期间不读其他项目密钥。前进后退、迟到响应、筛选和草稿离开确认均通过 |
| [F11](deep-code-review.zh-CN.md#f11) · P2 | [候选检查](../../../tools/release/verify_website_docs.py#L79)与[公开页检查](../../../tools/release/verify_website_docs.py#L238)共用完整版本比对。每种语言都要求安装代码中至少有一个固定 `VERSION`，并核对其他赋值和镜像标签 | [双语回归](../../../tools/release/test_verify_website_docs.py#L126)覆盖合法引号、预发布版本、同页新旧混用、非固定值、版本前缀、列表缩进、注释、展示文本和分段高亮 |
| [F12](deep-code-review.zh-CN.md#f12) · P3 | [探测轮询](../../../web/src/pages/DeploymentsPage.tsx#L1625)仅在 `queued`、`running` 启用。复用任务时保留当前选择的修订号 | [定时器测试](../../../web/src/pages/DeploymentsPage.test.tsx#L755)覆盖完成、失败、取消、中断和 `ambiguous`。进入终态后再过 2.25 秒，三个轮询周期内新增 GET 为零，仍可选择接口 |

## 关键验证与边界

- **配置迁移**　[结构测试](../../../internal/config/retirement_test.go#L159)覆盖整份行内映射、已有目标字段、重复迁移、注释和 CRLF。受影响段落可能重新排版。遇到可能改变别名指向的锚点、歧义键或多文档输入时拒绝写入。详见[升级说明](../../guides/operator-guide.md#L1525)。
- **归档与查询**　除仓库中的故障注入测试外，另用临时 Go overlay 将旧分区目录权限改为 `0500`。首次裁剪因权限不足失败，恢复权限并重开后用相同截止日重试。Parquet 和 NDJSON 都删除了 1 个文件、1 行并通过对账。新清单只重试已记录的 `pending_deletes`，无法自动辨认旧版已漏记的文件，见[存储约定](../../contracts/usage-storage.md#operations)。F08 在实际 bbolt 事务边界控制并发，未通过 HTTP 注入该时序。
- **管理台**　组件测试通过模拟 API 核对请求目标、次数和提交内容。预检与保存仍是两次服务端调用，其间其他操作者可能改变路由。凭据隔离使用管理台已知的修订号。未发起真实服务商付费探测。
- **网站验收**　对照 [Halro 发布约定](../../verification/website-docs-release.md)，只读使用网站提交 `a5030e1c5df55360367e21efd41650f8a1101186`。原始候选通过。两种语言共 4 个合法引号变体通过，14 个错误候选被拒绝。独立副本构建 99 页，6 个验收路径的本地 HTML 全部通过。分别把两种语言的首条命令改为带引号的旧版、`v0.21.20` 和 `latest`，其余命令保留正确版本，6 次均被拒绝。验证范围限于 Halro 的验收脚本，未访问线上页面或修改网站仓库。网站仓库独立的 `check-docs-release.mjs` 仍需另行核对预发布版本兼容性。

## 合并前补充验证

合入 #579–#585 的候选改动后，在 #586 的复核中补测了 F03 和 F10 的交互。保存请求发出后，如果用户确认离开并打开新草稿，旧请求成功返回时会关闭新表单。现在每次编辑都使用独立快照，保存和重载的回调只更新对应的草稿。[两项新增回归](../../../web/src/pages/ProjectsPage.test.tsx#L995)在修复前均失败，修复后均通过。重新打开同一项目时保留草稿并提示版本冲突，打开其他项目时保留草稿且仍可保存。

远端 CI 还发现配置导入后一次性密钥已显示，离开保护却可能尚未注册。[回归测试](../../../web/src/pages/ConfigurationTransferPanel.test.tsx#L82)在下载按钮首次出现时立即派发离开事件，旧实现可稳定复现漏拦截。[修复](../../../web/src/pages/ConfigurationTransferPanel.tsx#L52)使保护在浏览器绘制前生效。密钥未保存时事件被拦截，确认已保存后解除。

更新依赖后，Node 22 下的类型检查、依赖审计和生产构建通过。前端共 56 个文件、950 项测试通过，其中项目页 70 项。初始资源 gzip 263,278 字节，独立构建与嵌入资源逐文件一致。

组合验证还复现了 [#487](https://github.com/akz142857/Halro/issues/487) 记录的计时问题。随机种子 `1798545618195639000` 下，探测耗时 317.98 毫秒，超过原断言的 250 毫秒。[修订后的测试](../../../internal/deadman/deadman_test.go#L482)要求接收端尚未放行时探测已经完成，放行后还要确认通知交付成功。该用例、整包及定向竞态检测通过。临时 Go overlay 让发送操作持有引擎锁时，用例按预期失败。生产代码未引入这项故障注入。

## 初次修复的验证记录

| 检查 | 结果 |
| --- | --- |
| `go test -count=1 ./...` | 70 个包通过，11 个包无测试文件，0 个失败 |
| `go test -race -count=1 ./internal/usage` | 全包通过，含并发读取、重开恢复和裁剪重试 |
| `go vet ./internal/usage ./internal/config ./cmd/halro` | 通过 |
| 在 `web/` 执行 `npm run typecheck`、`npm test`、`npm run build` | 全部通过。56 个文件共 948 项，比 P1 验证多 23 项。部署页 109 项，项目页 68 项 |
| 嵌入资源 | 初始资源 gzip 263,281 字节，35 个构建文件通过扫描。将独立重建结果与 `internal/webui/dist` 用 `git diff --no-index --exit-code` 逐文件比较，零差异 |
| `python3 -B -m unittest discover -v -s tools/release -p 'test_*.py'` | macOS 通过 49 项，含网站验收 17 项。系统 Bash 3.2 跳过的 1 项 APT 矩阵测试在本机断网容器 `python:3.13-slim`、Bash 5.2.37 中单独通过，合计 50 项通过 |
| 格式与差异 | 改动的 Go 文件经 `gofmt -l` 检查无输出，`git diff --check` 通过 |
