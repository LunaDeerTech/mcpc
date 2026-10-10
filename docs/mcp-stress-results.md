# MCP 混合并发压测记录

测试日期：2026-10-10。对应测试：[TestMCPMixedStress](../internal/terra/mcp_stress_test.go)。

本轮复现并修复了**公开隧道 HTTP 连接泄漏**：完成的请求遗留上游连接、goroutine 和缓冲区，进程生命周期混合测试因此触发 Docker 内存上限，退出码为 137。修复后以原失败配置复测，17,573 次 HTTP 请求完成，非预期错误为 0，容器内存采样最高 84.13 MiB，未发生 OOM，服务恢复验证通过。

普通 MCP 混合请求另完成 32、128、512、1024 并发及 2 CPU / 512 MiB Docker 测试，下表各档业务请求均成功，未出现 HTTP 500、请求超时或停止负载后仍无法恢复的情况。**1024 并发下仍丢弃了 4,460 条审计事件，不能将该档视为审计无损容量。**

隧道泄漏也能由顺序 GET 触发，高并发加快资源耗尽；普通 MCP 工具调用本身不触发这条泄漏路径。尚不知道线上故障前是否访问过公开隧道，缺少故障现场日志，因此不能认定它是此次线上持续 500 的唯一根因。Docker 普通混合持续负载实测约 88 秒，尚不构成长时间稳定性保证。

## 测试范围与口径

测试启动真实 Terra HTTP 服务、临时 SQLite、两个项目及两台通过真实反向连接工作的 Luna。文件操作访问临时挂载，命令操作实际启动 shell。Terra、两台 Luna 和压测客户端处于**同一个 Go 测试进程**；网络请求、反向连接、数据库和文件操作均实际执行。所测 CPU、内存和吞吐包含整套测试开销，不能等同于单独部署 Terra 的生产容量，也未覆盖外部反向代理和跨主机网络。

每个客户端完成一次请求后立即发出下一次，以固定客户端数进行闭环循环；客户端之间错开操作顺序，使不同类型请求同时发生。它不是固定到达率的开放式压力测试，服务变慢时请求产生速度也会下降。每档均记录客户端未完成请求峰值和服务端 MCP handler 峰值，下表各档的两个实测峰值均达到设定并发数。

覆盖的 14 类请求为：`initialize`、`tools/list`、`resources/list`、`resources/templates/list`、`resources/read`、`list_mounts`、`list_directory`、`stat_path`、`read_file`、`write_file`、`search_files`、`run_command`、`list_processes`、`ping`。

下表文件大小为 4 KiB，命令为立即回显客户端唯一标记，HTTP 客户端超时为 30 秒。每档先执行 28 次预热；负载结束后关闭闲置连接、冷却 2 秒，再对原服务和原 Luna 执行 28 次恢复请求，期间不重启服务。表中的请求数、耗时、吞吐和 P95 只统计主要负载阶段。

验证包含 HTTP 状态、JSON-RPC 错误、工具 `isError`、命令回显和各客户端最终落盘内容。所有请求故意复用 JSON-RPC ID `1`，检查项目和客户端之间的响应隔离。最终版本进一步精确检查文件/资源正文，并核对审计事件总数。负载期间约每 250 ms 探测 `/healthz` 和实际查询数据库的 `/readyz`。

## 已完成结果

“基线”是**上一轮可用性修复后的工作区版本**，已包含取消传播、数据库超时及逐条异步审计；不是原始线上代码。“第一版优化”使用共享 schema 缓存、64 条批次和 256 条队列；“最终版”使用共享 schema 缓存、128 条批次和 1024 条队列。

| 环境 / 版本 | 并发 × 每客户端请求 | 负载请求数 | 负载耗时 | 吞吐（请求/秒） | P95 | 审计队列丢弃 | 冷却后恢复 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 本机 / 基线 | 32 × 56 | 1,792 | 3.53 s | 507 | 124 ms | 1,227 | 28/28 |
| 本机 / 基线 | 128 × 56 | 7,168 | 12.66 s | 566 | 458 ms | 6,549 | 28/28 |
| 本机 / 第一版优化 | 128 × 56 | 7,168 | 7.04 s | 1,019 | 254 ms | 0 | 28/28 |
| 本机 / 最终版 | 512 × 28 | 14,336 | 12.85 s | 1,116 | 883 ms | 0 | 28/28 |
| 本机 / 最终版 | 1024 × 14 | 14,336 | 13.17 s | 1,089 | 1,734 ms | **4,460** | 28/28 |
| Docker / 最终版，2 CPU / 512 MiB | 256 × 280 | 71,680 | 87.74 s | 817 | 635 ms | 0 | 28/28 |

本机使用 Go 1.26.8、`GOMAXPROCS=4`；Docker 使用同版本 Go 编译的静态测试二进制、Alpine 3.22、`GOMAXPROCS=2`，内存与含交换区内存上限均为 512 MiB。Docker 运行时禁用外部网络，容器内回环连接照常工作。

上述六档测试均以成功状态结束，所有负载请求 HTTP 状态为 200、RPC/工具错误为 0、客户端超时为 0；两种健康探测均无失败，落盘内容校验全部通过。早期三档的审计结论基于队列丢弃计数及日志；日志中未发现 `audit persistence failed`。最终三档额外查询数据库，核对结果如下，均不含恢复阶段新增的审计：

| 最终版负载 | 应产生事件（负载 + 28 次预热） | 实际持久化 | 队列丢弃 | 批次持久化失败 | 冷却后待处理 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 本机 512 并发 | 14,364 | 14,364 | 0 | 0 | 0 |
| 本机 1024 并发 | 14,364 | 9,904 | 4,460 | 0 | 0 |
| Docker 256 并发 | 71,708 | 71,708 | 0 | 0 | 0 |

测试允许明确记录的审计丢弃，并分别报告业务可用性和审计完整性，因此单看测试 `PASS` 不足以认定无损。1024 并发时吞吐没有继续提升，P95 明显增加且队列溢出，说明本环境已经遇到容量限制；降载后恢复请求的 P95 回落至约 10 ms。

Docker 256 并发测试中，两种健康探测各成功 351 次；恢复请求 P95 为 5.48 ms，goroutine 数从负载前 24 回到冷却后的 24。容器内存采样最高约 87.44 MiB，容器未被 OOM 杀死。采样值不是连续监测的精确峰值，goroutine 恢复也不能替代更长时间的泄漏测试。

## 本轮修复与边界

无状态 MCP 每次 HTTP 请求创建一个 SDK server、重新注册相同工具。原先每次都新建 `SchemaCache`，重复进行 schema 反射和解析。现在在 Terra `Server` 上共享 SDK 明确支持并发访问的缓存；缓存内容只与固定的 Go 类型有关，项目身份及工具 handler 仍由每次请求独立创建。

SQLite 使用一个数据库连接。逐条异步审计与大量鉴权、挂载查询争用该连接，审计线程需要为每条记录重新等待连接，导致业务仍能响应时审计队列大量溢出。现在每次取最多 128 条，用一个事务和预编译语句写入，队列上限为 1024，持久化仍有 2 秒超时。队列满时记录丢弃数，事务失败时按整批事件数记录失败数。

128 并发的同规模对照中，两项优化一起使吞吐从约 566 提升至 1,019 请求/秒，P95 从 458 降至 254 ms，队列丢弃从 6,549 降至 0。该对照反映组合改动的效果，不能据此单独量化每项优化的收益。随后扩大有界队列和批次，最终 512 并发测试未丢弃审计；1024 并发仍会丢弃，需继续观察 `audit queue full`、`audit persistence failed`、鉴权/健康检查延迟，并结合实际部署资源确定接入并发。

## 复现

需要 Go 1.26 工具链及可用 shell。在仓库根目录执行；各档顺序运行，避免互相争抢资源：

```bash
MCPC_STRESS=1 GOMAXPROCS=4 \
  MCPC_STRESS_CONCURRENCY=512 MCPC_STRESS_LOOPS=28 \
  go test ./internal/terra -run '^TestMCPMixedStress$' -count=1 -v -timeout=10m
```

可调整 `MCPC_STRESS_CONCURRENCY` 和 `MCPC_STRESS_LOOPS`。循环数取 14 的倍数能保证每客户端完整覆盖相同比例的请求类型。其他参数包括 `MCPC_STRESS_FILE_BYTES`（默认 4096，最大 1 MiB）、`MCPC_STRESS_COMMAND_DELAY_MS`、`MCPC_STRESS_TIMEOUT_SECONDS`（默认 30）和 `MCPC_STRESS_COOLDOWN_SECONDS`（默认 2）。默认不设置 `MCPC_STRESS=1` 时，该测试跳过。

在与 Docker 容器相同 CPU 架构的主机上编译并复现受限资源测试：

```bash
artifact_dir=$(mktemp -d)
CGO_ENABLED=0 GOOS=linux go test -c ./internal/terra \
  -o "$artifact_dir/terra-stress.test"

docker run --rm --network none \
  --cpus 2 --memory 512m --memory-swap 512m \
  -e MCPC_STRESS=1 -e GOMAXPROCS=2 \
  -e MCPC_STRESS_CONCURRENCY=256 -e MCPC_STRESS_LOOPS=280 \
  -v "$artifact_dir/terra-stress.test:/terra-stress.test:ro" \
  alpine:3.22 /terra-stress.test \
  -test.run '^TestMCPMixedStress$' -test.v -test.timeout=10m
```

测试日志中的 `MCPC_STRESS_SUMMARY` 后为单行 JSON，包含按请求类型的结果和延迟、实际并发峰值、数据库等待、健康探测、审计核对与恢复结果。自动汇总同时检查进程退出码、健康探测、落盘校验数量及审计指标。

本次原始 JSON、日志、运行参数、容器采样及 CPU/heap profile 保存在工作区 `/workspace/scratch/mcp-load-20261010/`，未复制进仓库。上表依次对应 `mixed-32-before`、`mixed-128-before`、`mixed-128-after`、`mixed-512-final`、`mixed-1024`、`docker-256-sustained` 的同名 `.json` / `.log`；Docker 配置与采样见 `.run.json`。这些临时文件不会随仓库分发。

## 大文件与慢命令混合

同样在 2 CPU / 512 MiB Docker 中，128 并发、每客户端 28 次，共 3,584 次请求，文件增至 256 KiB，`run_command` 每次先等待 250 ms 再回显。该档仍使用真实 Luna 和上述 14 类请求：

| 负载耗时 | 吞吐 | P95 | 请求错误 / 超时 | 审计持久化 / 应产生 | 恢复成功 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 24.26 s | 148 请求/秒 | 1,662 ms | 0 / 0 | 3,612 / 3,612 | 28/28 |

两种健康探测各成功 63 次，128 个客户端的写入均通过内容核验；审计队列丢弃、批次持久化失败和冷却后待处理均为 0。恢复 P95 为 255 ms，其中仍包含主动等待 250 ms 的命令。容器内存采样最高 107 MiB，未发生 OOM，goroutine 数从 24 回到 24。

复现时在上述 Docker 命令中改为 `MCPC_STRESS_CONCURRENCY=128`、`MCPC_STRESS_LOOPS=28`，增加 `MCPC_STRESS_FILE_BYTES=262144` 和 `MCPC_STRESS_COMMAND_DELAY_MS=250`。数据来源为 `docker-128-large.json`、`.log`、`.run.json`。

## 异常请求、断连与短暂数据库锁

[TestMCPChaosStress](../internal/terra/mcp_chaos_stress_test.go) 在同样的 Docker 限额下执行 256 并发、每客户端 40 次，共 10,240 次负载请求，期间注入 4 次 Luna 重连和 6 次、每次 180 ms 的 SQLite 锁。该场景使用真实 HTTP 和 SQLite，但 **Luna 是受控模拟端**，用于精确控制延迟、取消和断连；它不能验证真实文件/命令运行时在故障中的全部行为。

负载耗时 13.25 秒，P95 为 862 ms，实际未完成请求峰值为 256。结果按预期故障分别计数：

| 负载结果 | 请求数 |
| --- | ---: |
| 正常成功 | 7,395 |
| 主动取消 | 929 |
| 挂载权限拒绝 | 930 |
| 未知工具拒绝 | 929 |
| 重连期间 Luna 离线 | 11 |
| 断连后无法确认执行结果 | 46 |
| 非预期错误 | **0** |

两种健康探测各成功 102 次，结束故障注入后原 Terra 的恢复请求 64/64 成功。已分类的错误不能写成“所有请求成功”。该场景没有执行与普通混合测试相同的审计总数核对。

复现时改用测试名 `TestMCPChaosStress`，环境变量为 `MCPC_STRESS=1 MCPC_CHAOS_CLIENTS=256 MCPC_CHAOS_ROUNDS=40`。数据来源为 `docker-256-chaos.json`、`.log`、`.run.json`。

## 进程生命周期混合：隧道泄漏复现与修复

[TestMCPProcessStress](../internal/terra/mcp_process_stress_test.go) 使用**一台真实 Luna、两个项目**，同时执行进程启动/停止、输出读取、进程及隧道列表、`http_fetch`、创建/关闭隧道及公开隧道 GET。它与前面的“两台 Luna、14 类请求”场景不同；Terra、Luna 和压测客户端仍共处测试进程，受管 HTTP 服务由真实子进程提供。

旧代码在 2 CPU / 512 MiB Docker 限额下，使用 128 个观察客户端、32 轮及 6 个生命周期工作协程时，容器运行约 18 秒后退出。Docker 明确报告 `OOMKilled=true`、`ExitCode=137`；内存采样从 83.47 MiB 持续升至 476.4 MiB。该次运行没有完成摘要，不能计算最终成功率或声称服务恢复。失败证据保留在 `docker-process-mix.log` 和 `.run.json`。

原因位于 [tunnel.go](../internal/terra/tunnel.go) 的公开隧道代理：每个 HTTP 请求创建独立 `http.Transport`，但允许上游 keep-alive。响应结束后，连接进入这个不会再被复用的 Transport 的空闲池，默认又没有空闲超时，底层 WebSocket 隧道、Luna 侧本地连接和复制缓冲区持续留存。定向测试中，**顺序完成 6 次 HTTP 200 后仍遗留 6 条上游 stream**，证明触发条件不依赖高并发。

修复为该请求专用的 Transport 设置 `DisableKeepAlives: true`，使普通响应结束后关闭上游连接。同一个 6 次请求的回归测试随后确认所有 stream 均释放，并通过 `-race` 检查。原实现本来也无法跨请求复用这些 Transport，因此没有损失已有的连接复用收益。

为避免停止上游服务掩盖泄漏，资源对照保留基准上游进程运行，只关闭压测客户端闲置连接、等待 2 秒并执行 GC。同规模本机 profile 均使用 64 个观察客户端、16 轮、4 个生命周期工作协程，共 4,517 次 HTTP 请求，其中 682 次为公开隧道 GET：

| 版本 | 测试用时 | MCP P95 | goroutine：负载前 → 冷却后 | FD：负载前 → 冷却后 | Go 堆：负载前 → 冷却后 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 修复前 | 10.86 s | 261 ms | 70 → **4,804** | 53 → **2,071** | 1.71 → **75.83 MB** |
| 修复后 | 6.80 s | 133 ms | 70 → 30 | 53 → 25 | 1.73 → 2.93 MB |

表中 Go 堆使用十进制 MB。修复前 profile 中主要留存分配来自 `io.Copy` 缓冲区和 WebSocket `netconn`；即使业务请求全部响应且恢复检查通过，资源仍未释放。因此这里必须同时检查资源对照，不能只看 HTTP 200 或测试退出码。证据见 `process-before-profile.json` / `.log`、`process-after-profile.log` 及 scratch 目录中的 profile。

再以原 OOM 配置复测 Docker，结果如下：

| 指标 | 修复后结果 |
| --- | ---: |
| 观察客户端 / 轮数 / 生命周期工作协程 | 128 / 32 / 6 |
| 测试用时 | 29.23 s |
| HTTP 请求总数 | 17,573，全部 HTTP 200 |
| 其中 MCP / 公开隧道 GET | 14,843 / 2,730 |
| MCP P95 / P99 | 409 / 548 ms |
| 非预期错误 / 传输错误 / RPC 错误 / 公开隧道错误 | 0 / 0 / 0 / 0 |
| 容器采样内存最高值 | 84.13 MiB |
| OOM / 容器退出码 / 恢复验证 | 未发生 / 0 / 通过 |
| 冷却后 goroutine / FD / Go 堆 | 30 / 26 / 4.22 MB |

共有 14 个主动触发的工具错误：10 次进程数量上限、2 次进程不存在、2 次跨项目挂载拒绝，均单独按预期结果核验。它们使用 HTTP 200 返回工具错误，不能将 HTTP 成功数直接当作工具成功数。本场景没有执行普通混合测试的审计总数核对。

复现时使用测试名 `TestMCPProcessStress`，环境变量为 `MCPC_STRESS=1 MCPC_PROCESS_OBSERVERS=128 MCPC_PROCESS_ROUNDS=32 MCPC_PROCESS_LIFECYCLE_WORKERS=6`，其余 Docker 限额保持不变。修复后证据为 `docker-process-mix-fixed.json`、`.log`、`.run.json`；定向回归证据为 `tunnel-resource-before.log`、`tunnel-resource-after-race.log`。旧失败数据与新结果分别保留。

## 最终回归

全部生产改动完成后，`go test ./... -count=1 -timeout=120s`、`go test -race ./... -count=1 -timeout=180s` 和 `go vet ./...` 均通过。另显式启用三组压测并运行 `-race`：普通混合 64 并发 × 28 次、异常混合 64 客户端 × 20 次、进程混合 16 个观察客户端 × 4 轮和 2 个生命周期 worker，全部通过，未报告数据竞态。对应日志为 `final-all-test.log`、`final-all-race.log`、`final-vet.log` 和 `final-stress-race.log`。

这些修改和验证均在本地工作区完成，尚未构建发布镜像或更新线上服务。
