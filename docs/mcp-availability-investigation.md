# MCP 500 与请求阻塞排查

本次排查针对「Docker 部署、MCP 持续返回 500、重启 Terra 后恢复」。最初没有故障现场日志，以下记录了第一轮源码分析和故障注入结果。

**2026-10-11 补充：用户提供旧线上版本每分钟出现 `audit retention cleanup failed error=interrupted (9)` 的日志后，已进一步复现 SQLite 驱动在查询取消后使连接持续失效：审计清理反复报同一错误、MCP 连续 500、重启后恢复。** 这比公开隧道泄漏更直接吻合本次新增证据。前一批提交 `825f8a1` 仍使用有缺陷的驱动，需追加升级；机制、旧版复现和验证见 [SQLite interrupted 排查](sqlite-interrupt-investigation.md)。尚不能确定线上首次触发取消的具体请求。

最初的并发回归覆盖 16 个客户端、两个项目、共 128 次 MCP 请求，包括重复的 JSON-RPC request ID，均正确隔离。服务使用 stateless MCP，并非所有客户端共用一个 MCP Session。随后已补充最高 1,024 并发、14 类请求混合，以及限制 CPU/内存的 Docker 压测；详细数据、异常注入和复现命令见 [混合并发压测结果](mcp-stress-results.md)。普通文件/MCP 混合请求场景没有复现持续卡死，但发现并修复了 schema 重复计算和逐条审计写入的瓶颈。**进一步加入进程生命周期和公开隧道访问后，已在 Docker 中复现内存持续增长并被 OOM 杀死，确认并修复了公开隧道连接泄漏。** 这是服务进程被杀死，不是已经证明的死锁；也仍需线上日志确认是否与本次事故相同。

## 已复现并修复

| 触发条件 | 旧实现的表现 | 本次修复 |
| --- | --- | --- |
| SQLite 查询在返回结果与取消之间发生竞争 | `modernc.org/sqlite v1.29.10` 可能遗留活动语句，使唯一连接持续返回 `interrupted (9)`；MCP 鉴权及每分钟清理一起失效 | 追加升级到 `v1.43.0`，使用上游的结果集释放、取消同步与失效连接检查修复，并加入取消后持续可用的回归测试 |
| MCP 请求已发往 Luna，客户端超时或主动断开 | SDK 丢弃 HTTP context 的取消和 deadline；后台调用可继续等待默认 15 分钟，重试会增加未完成请求 | 将 HTTP 请求生命周期接回 SDK method context，保留 SDK 自身取消和元数据；工具查询及 Broker 派发前的数据库查询传递 context |
| 数据库事务的 context 被取消，连接池重建连接 | `foreign_keys` 从 1 变为 0，`busy_timeout` 从 2000ms 变为 0，`synchronous` 从 NORMAL 变为 FULL；遇到短时写锁立即 `SQLITE_BUSY`，外键级联也失效 | 通过 SQLite DSN 在每一次建立连接时设置 PRAGMA，保留单连接模式 |
| Luna 重连时，旧客户端不读取 WebSocket 关闭帧 | 在 Broker 全局锁内等待关闭握手；其他设备状态查询、派发与重连被一起拖住 | 在锁内发布新连接，解锁并启动新连接后再关闭旧连接 |
| 工具已执行完成，但唯一数据库连接仍被其他操作占用 | 同步写 MCP 审计会阻止响应返回；客户端取消时审计错误还会被忽略 | MCP/OAuth 共用有界异步审计队列，单次持久化限时 2 秒，队列满或写入失败输出日志 |
| MCP 鉴权等待数据库连接，或令牌查询发生数据库错误 | 入口可能一直等待，项目查询错误直接 500 且无日志，令牌存储错误被误报为 invalid token | 鉴权数据库等待限时 3 秒；暂时不可用返回 `503`、`Retry-After: 1`，真实无效令牌仍返回 `401` |
| 持续访问公开隧道 URL，上游 HTTP 服务允许 keepalive | 每次请求创建独立 `http.Transport`，既不关闭闲置连接也不设置闲置超时；HTTP 200 返回后仍遗留 WebSocket 隧道、goroutine、socket 和缓冲区，最终可耗尽容器内存 | 为每次请求专属的 transport 设置 `DisableKeepAlives: true`，响应完成后释放对应上游隧道 |

查询取消、HTTP 取消传播、连接参数和重连锁竞争均先验证了旧实现失败，再使用相同回归用例验证修复。具体证据：

- 真实 HTTP 请求断开后，旧实现 1 秒内没有向 Luna 发送取消；修复后收到 `TypeCancel`，Luna 仍在线，后续请求继续成功。
- 真实 `BeginTx(ctx)` 自动取消回滚后，旧实现新连接参数丢失；持有短暂外部写锁时约 0.6ms 即报错。修复后等待该锁释放并成功写入，同时验证项目删除仍级联删除对应 bearer token。
- 旧连接停止读取时，旧实现的无关 Broker 查询超过 500ms 仍未返回；修复后其他查询及新连接完整请求/应答均可在旧握手完成之前处理。
- 持有唯一数据库连接时，3 个并发 MCP 请求均在鉴权限时后返回 503；释放连接后重新 initialize 成功，不需要重启。工具使用的 8 类数据库操作也能在等待连接时响应取消。
- 公开隧道定向回归使用真实 Broker 和保持连接的模拟上游：旧实现连续完成并读完 6 个 HTTP 200 响应后，等待 2 秒仍有 6 条上游隧道未关闭；同一用例在修复后确认 6 条全部释放，并与既有隧道 API 测试一起通过 `-race`。

这些问题会放大并发、客户端重试、断线重连和数据库锁竞争的影响，但不能据此声称已复现「普通多客户端请求必然造成全服务永久 500」。例如 WAL 模式下的普通写锁不必然阻塞项目读取；旧 WebSocket 关闭握手本身也有超时。此次未发现 Store/Auth 常规路径中的事务或 Rows 泄漏、自嵌套获取唯一连接的死锁。

### 公开隧道泄漏的资源证据

在限制为 2 CPU、512 MiB 内存的 Docker 中，128 个观测 worker 与 6 个进程生命周期 worker 混合执行 32 轮。请求包括启动/停止进程、进程列表和日志、`http_fetch` GET/HEAD、创建/列出/关闭隧道，以及访问公开隧道 URL。旧实现约 18 秒后退出，容器检查结果为 `OOMKilled=true`、`ExitCode=137`；采样内存从约 83 MiB 持续增长到 476 MiB。该场景使用本地临时项目、真实 Terra/Luna 和受管 HTTP 子进程，容器内也包含压测客户端，因此容器内存是整个测试环境的占用。

另用 64 个观测 worker、4 个生命周期 worker、16 轮进行旧实现资源分析：4,517 次 HTTP 请求中含 682 次公开隧道 GET，业务断言通过（包括进程上限及项目隔离的预期拒绝），但负载结束后的 goroutine 数由 70 增至 4,804，文件描述符由 53 增至 2,071，堆内存约 75.8 MB。heap profile 的主要保留来源是 `io.Copy` 缓冲区及 socket/WebSocket 相关对象，其中 `io.copyBuffer` 约占 38.68 MB。这与每个已完成公开 GET 留下独立连接的定向回归一致，不能仅以 HTTP 200 或业务断言通过判断资源健康。

生产修复位于 `internal/terra/tunnel.go` 的 `tunnelProxy`；回归用例为 `internal/terra/tunnel_resource_test.go` 的 `TestTunnelProxyReleasesCompletedUpstreamStreams`。修复后使用相同的 128 个观测 worker、6 个生命周期 worker、32 轮及 2 CPU/512 MiB 限制重跑，29.23 秒完成 17,573 次 HTTP 请求（14,843 次 MCP、2,730 次公开隧道 GET）。预期工具错误共 14 次：10 次进程数超限，4 次跨项目访问拒绝；非预期错误为 0，停止负载后新进程和请求正常恢复。容器采样峰值为 84.13 MiB，`OOMKilled=false`、退出码 0；负载结束后为 30 个 goroutine、26 个文件描述符、约 4.22 MB 堆内存。

**如果线上曾持续访问公开隧道，这是已有明确触发机制和复现证据的事故候选原因。** 目前没有线上容器 OOM 状态、退出记录或代理日志，尚不能确认线上发生过同样的 OOM，也不能断言客户端 HTTP 500 由哪个组件产生；该缺陷不是已经确认的唯一事故原因。

## 日志与健康检查

MCP HTTP 入口现在返回 `X-Request-ID`，标准错误输出记录同一个 ID，以及 HTTP method/status、耗时、取消状态和数据库连接池状态。记录范围包括进入 SDK 之前的鉴权失败及 recover 后的 500。数据库失败另外记录失败阶段和底层错误；MCP 方法报错或执行超过 5 秒也记录方法名、结果码和耗时。

日志不记录 Authorization、URL query、请求正文、工具参数、工具结果。`db_wait_count` 和 `db_wait_ms` 是进程启动以来的累计值，不是单个请求的等待时间。审计队列是尽力写入：最多排队 1,024 条，每批最多 128 条共用一个事务，持久化限时 2 秒。满队列或数据库长期不可用时可能丢失审计事件，但会分别累计并记录丢弃/写入失败日志，避免审计拖住业务响应。压测中 512 并发及 Docker 256 并发持续请求未丢记录，1,024 并发下仍出现审计丢弃；不能承诺任何负载下审计均完整。

- `/healthz` 仍只表示进程能处理 HTTP。
- `/readyz` 改为执行实际数据库表查询，等待上限 2 秒；失败返回 503。
- 两份 Compose 的 healthcheck 改为请求 `/readyz`。它检测连接池/数据库读取可用性，不是 Luna 在线或数据库写入可用性的全面检测。
- Docker 的 `restart: unless-stopped` **不会仅因 unhealthy 自动重启**；healthcheck 用于暴露故障状态，不能替代本次修复。

再次发生时，在重启前尽可能保存以下信息。命令中的 Compose 文件应替换为实际使用的文件：

```sh
docker compose -f deploy/docker-compose.ghcr.yml logs --since 30m --timestamps mcpc-terra
docker compose -f deploy/docker-compose.ghcr.yml ps
docker compose -f deploy/docker-compose.ghcr.yml exec mcpc-terra wget -S -O- http://127.0.0.1:8080/readyz
```

同时保存客户端收到的 HTTP 状态、响应正文和 `X-Request-ID`，并对照反向代理日志。若请求没有到达 Terra，或代理没有保留响应头，就需要结合代理侧时间和 upstream 错误定位。不要导出实际 bearer token。

## 独立的 Luna 文件操作缺陷

另在隔离的临时目录实测确认：对命名管道（FIFO）执行带 `expected_sha256` 的 `write_file`，会在读取旧内容时持有 `Runtime.writeMu` 阻塞；同一 Luna 上后续文件写入也会等待，而且请求 deadline 过期后仍可能继续执行。

复现条件是：Linux/macOS 临时挂载下执行 `mkfifo stuck.pipe`，随后对该路径发起 `write_file`，提供 `content` 和非空 `expected_sha256`，再对普通文件发起另一次 `write_file`。第一条请求读取 FIFO 等待数据/EOF，第二条请求等待全局写锁。临时测试释放 FIFO 后，两条请求才继续执行。

这会卡住该 Luna 的写文件操作；Terra initialize、其他设备及部分其他工具仍正常。Luna Runtime 跨 Terra 重连保留，**只重启 Terra 通常不能恢复**，因此它不吻合本次事故的完整症状。该问题未包含在此次 Terra 可用性修复中：完整修复需要文件读取拒绝非普通文件、避免检查到打开之间的竞态，并让写锁与文件操作响应 context；单纯在读取前加一次 Stat 不能保证消除所有阻塞。应独立处理 Luna 文件 I/O，不能用本次取消传播修复承诺任意本地文件系统操作都可被中断。

## 验证与上线

先生成未跟踪的前端嵌入资源，再执行 Go 检查：

```sh
cd web
npm run build
cd ..
go test ./... -count=1 -timeout=120s
go test -race ./... -count=1 -timeout=180s
go vet ./...
```

新增回归用例位于 `internal/terra/mcp_concurrency_test.go`、`mcp_diagnostics_test.go`、`resilience_test.go`、`tunnel_resource_test.go`、`internal/store/connection_test.go`、`internal/agent/reconnect_test.go` 和 `internal/auth/bearer_database_test.go`。覆盖多客户端、断开取消、重连、数据库故障及恢复、审计与关闭生命周期、隧道连接释放、日志保密。`internal/terra/mcp_process_stress_test.go` 另提供需设置 `MCPC_STRESS=1` 才会运行的进程/隧道混合压测。

本次修改只在代码工作区完成，**没有发布镜像或修改线上容器**。`deploy/docker-compose.ghcr.yml` 的镜像 tag 仍为原版本；仅拉取或重启旧镜像不会获得代码修复。需按现有发布流程构建包含这些变更的新镜像，更新实际部署的 tag，再创建新容器。
