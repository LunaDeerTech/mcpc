# SQLite 查询取消导致持续 500 的调查

用户提供的旧线上日志在 2026-10-10 14:37～14:48 每分钟出现：

```text
audit retention cleanup failed error=interrupted (9)
```

这条新证据与已复现的 SQLite 驱动缺陷高度吻合：`modernc.org/sqlite v1.29.10` 在查询取消的竞争窗口中可能留下未释放的 SQL statement，使连接持续失效。项目只保留一个数据库连接，因此之后的 MCP 鉴权、普通查询和审计清理会一起失败；重启创建新连接后恢复。

我们已用旧 Terra 代码复现“正常返回 200 → 查询被取消 → MCP 持续 500、每次清理都报 interrupted → 重启恢复 200”的完整过程。这证明了机制与线上现象相符，但现有线上日志仍不能确定最初触发故障的是哪一次请求。

## 日志含义与故障机制

SQLite 错误码 `9` 是 `SQLITE_INTERRUPT`。日志每分钟出现一次，来自 `AuditPruneInterval = time.Minute` 的后台清理 ticker。每次清理虽有 2 秒超时，但错误文本本身不能证明清理执行超过了 2 秒。

旧驱动的 `stmt.query` 可能先把已启动的 SQLite statement 交给 `Rows`，再在退出时发现 context 已取消。这个分支直接把返回值设为 `r = nil`，没有调用 `r.Close()`；statement 的本地指针已经清零，另一条清理路径也无法再释放它。

SQLite 的 interrupt 状态需要等当前运行中的 statement 全部结束才能解除。泄漏的 statement 使运行计数不能归零，后续查询也会返回 `SQLITE_INTERRUPT`。旧驱动没有把这种失效连接从连接池中剔除，因而会反复复用它。

复现时连接池状态是：

```text
MaxOpenConnections=1 OpenConnections=1 InUse=0 Idle=1
```

连接已经归还连接池，但其 SQLite 状态仍然失效。因此，此时持续失败的审计清理是同一个故障的受影响操作，不能据此断定它是最初的触发源。复现使用空审计表；新的清理 context 尚未取消，`pruneCtx.Err() == nil`，清理仍立即返回 `interrupted (9)`。

查询超时、客户端取消或断连，只要发生在这个竞争窗口，都可能触发问题。同一时间有很多客户端、大量审计数据或长时间执行的 SQL 都不是必要条件。测试使用微秒级 deadline，只是为了更容易撞中窗口，不代表线上存在相同的必要超时阈值。

## 旧版本复现证据

使用旧 Terra 提交 `60f07c3`、真实 SQLite 驱动和 HTTP MCP 入口，获得以下结果：

| 阶段 | 结果 |
| --- | --- |
| 预热请求 | MCP HTTP 200 |
| 触发取消竞争 | 第 834 次查询后连接失效，整轮约 15 ms；取消查询返回 `context deadline exceeded` |
| 后续审计清理 | 没有过期记录，连续 3 次清理仍返回 `interrupted (9)`，各自的 context error 都是 `nil` |
| 后续 MCP 请求 | 连续 3 次 HTTP 500，正文 `{"error":"server_error"}` |
| 健康检查 | 旧 `/healthz` 返回 200，`/readyz` 返回 503 |
| 关闭并重新打开服务 | MCP HTTP 200 |

这里的约 15 ms 是复现整轮耗时，不是线上请求的超时设置。旧 `/healthz` 只证明进程还在响应，不能证明数据库或 MCP 可用。

独立驱动复现还确认：失效后连续 5 轮无取消 context 的 `SELECT 1` 和空表 `DELETE` 均返回错误 9，强制更换数据库连接后立即恢复。

原始材料保存在本次工作环境的 `/workspace/scratch/mcp-interrupt-20261011/`：

- `terra-original-incident.log`：旧 Terra 的完整 HTTP 复现输出。
- `baseline/`：旧 Terra 复现代码副本。
- `repro.go`、`v1.29.10-output.txt`：独立驱动复现及连续失败、换连接恢复的输出。
- `v1.29.10-store-regression.txt`：旧驱动的 10 轮 Store 回归结果。
- `v1.43.0-store-regression.txt`、`v1.43.0-store-full.txt`：升级后的 Store 验证结果。

这些 scratch 材料是调查附件，不属于生产运行所需文件。

## 上游依据与修复

- [上游 #178：leaking unfinalized statements](https://gitlab.com/cznic/sqlite/-/issues/178) 记录了 v1.29.x 中 statement 未释放导致连接持续 `interrupted` 的问题。当前旧版本已包含其中的一部分清理修复，但仍存在上述 `Rows` 交接后的取消窗口。
- [上游 #198：Broken Connection after context cancellation](https://gitlab.com/cznic/sqlite/-/issues/198) 记录了查询取消后，池中连接无法再处理任何查询的相同现象。v1.34.2 增加了对 interrupted 状态的连接有效性检查；独立复现使用该版本执行 200000 次查询，未出现持续失效。
- [上游 #241：stray query cancellation](https://gitlab.com/cznic/sqlite/-/issues/241) 记录了迟到的 interrupt 误伤后续无取消 context 查询的问题。

本次将驱动升级至 `v1.43.0`。该版本在取消返回前释放已经创建的 `Rows`，通过互斥同步防止迟到的 interrupt 串扰下一次操作，并通过 `ResetSession` / `IsValid` 检查阻止失效连接继续被复用。项目使用 Go 1.26，满足该依赖的 Go 1.24 要求；上游支持项目使用的 Linux、macOS、Windows 平台。

前一轮可用性修复提交 `825f8a1` 没有升级 SQLite 驱动，仍会受到这个缺陷影响。超时传播、诊断日志和审计批量写入等改进不能代替此次驱动修复，需要跟进部署包含本次升级的新版本。

## 回归验证与运维判断

Store 回归使用真实数据库查询和真实 context 取消，不替换驱动、不注入伪造的 SQLite 错误。每次查询后执行新的 `SELECT 1` 和空表清理：

- v1.29.10：10 轮全部失败，触发位置为第 0～2250 次查询。
- v1.43.0：3 轮各 10000 次查询全部通过；分别经历 716、614、627 次取消，后续查询和清理均恢复正常。
- v1.43.0：完整 Store 测试通过。

Terra HTTP 回归也已通过 3 轮，每轮 2000 次真实项目查询，分别产生 52、32、40 次取消。全程使用同一个服务实例和令牌，每 100 次查询核验审计清理、真实 MCP `tools/list` HTTP 响应及 readiness，全部正常，无需重启。完整日志为 `fixed-regressions.log`。

最终检查全部通过：`go test ./...`、`go vet ./...`、`go mod verify`，以及显式开启三组混合压测的 `go test -race ./...`。竞态检查同时覆盖普通混合 64 并发 × 28 次、异常注入 64 客户端 × 20 次，以及 16 个观察客户端、4 轮、2 个生命周期 worker 的真实进程/隧道负载。日志分别为 `all-tests.log`、`vet.log`、`module-verify.log`、`all-race-with-stress.log`。Linux ARM64 Terra 无 CGO 交叉编译也通过；这属于构建验证，未发布镜像或更新线上容器。

在仓库根目录可分别执行：

```sh
go test ./internal/store -run '^TestCanceledQueriesDoNotPoisonSQLiteConnection$' -count=3 -v -timeout=45s
go test ./internal/terra -run '^TestMCPRemainsAvailableAfterDatabaseQueryCancellations$' -count=3 -v -timeout=45s
```

清理失败日志现在同时记录 `duration_ms`、`context_error`，以及 `db_open`、`db_in_use`、`db_idle`、`db_wait_count`、`db_wait_ms`。这些字段可以帮助区分“清理自己的 deadline 到期”“等待数据库连接”和“使用新 context 仍立即遇到失效连接”。

大量历史数据的单次清理仍可能超过既有的 2 秒限制，这是另一种需要结合耗时和 context 状态判断的情况。本次空表、有效 context 的复现已经表明，持续错误 9 不能简单归因于数据量大或清理太慢。

部署时需构建并拉取包含新驱动的镜像，进行一次正常服务重启，以替换运行中的旧驱动和旧连接。本次没有新增数据库 schema 迁移或数据库格式转换步骤，现有数据库继续使用。
