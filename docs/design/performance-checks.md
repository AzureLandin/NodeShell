# 性能与资源生命周期检查

本文说明可重复执行的资源生命周期测试、终端/SFTP 基准和原生桌面端人工验收方法。本文只给方法；实际结果应附环境、命令、原始输出和提交版本，写入 `docs/reports/<domain>/`。

## 1. 自动化资源生命周期压力测试

`internal/sessions/lifecycle_stress_test.go` 使用进程内 `sshtest` SSH 服务器、真实 `sshclient` 连接和真实 manager 事件，不依赖 mock 或外部网络：

- `TestManagerLifecycleStressConnectCloseRounds`：同一 manager 多轮顺序连接多个交互会话，写入并等待真实回显，再并发断开；每轮检查会话与 in-flight 表清空、每个会话恰好一次 `session:closed`、无 `session:error`、数据事件不晚于关闭、batcher 已关闭且接收字节全部发出、服务器端活动 session 归零。
- `TestManagerLifecycleStressDisposeRounds`：多轮真实连接后调用 `DisposeAll`；检查安静关闭不发送 `closed/error` 事件、batcher `closed && discarded`、manager 状态与服务器 session 均释放。
- `TestManagerLifecycleStressMixedOutputStreams`：多会话同时触发 48KiB stdout + 48KiB stderr 交错输出；检查每个会话只收到自己的完整字节（每块恰好一次）、所有数据在关闭前送达、会话管理表和服务器端 session 归零，以及生产 batcher 的收发计数与 `Close` 完成。

所有等待都有显式有界超时；断言只检查状态、事件顺序、字节完整性和有界释放，不设全局 goroutine、堆大小或墙钟耗时阈值，避免 CI 波动造成脆弱失败。

默认 2 轮 × 每轮 3 个会话；可通过环境变量在本地扩大：

```sh
# 默认规模，常规与竞态检查
go test -count=1 -timeout 90s -run TestManagerLifecycleStress ./internal/sessions
go test -race -count=1 -timeout 90s -run TestManagerLifecycleStress ./internal/sessions

# 本地较大规模浸泡（自行选择有限轮数/会话数，并保留有限超时）
NODESHELL_SOAK_ROUNDS=50 NODESHELL_SOAK_SESSIONS=8 \
  go test -race -count=1 -timeout 5m -run TestManagerLifecycleStress ./internal/sessions
```

`NODESHELL_SOAK_ROUNDS`、`NODESHELL_SOAK_SESSIONS` 必须为正整数。压力测试用于发现资源释放、竞态和输出丢失，不替代基准测试或提供吞吐数字。

## 2. 已有终端与传输基准

### 2.1 终端输出批处理基准

位于 `internal/sessions/batcher_bench_test.go`，覆盖固定策略与生产自适应策略：

| Benchmark | 场景 |
| --- | --- |
| `BenchmarkBatcherSmallSlow` | 64 × 1B 低速小块 |
| `BenchmarkBatcherThresholdBurst` | 单次 48KiB 阈值突发 |
| `BenchmarkBatcherSustainedHighRate` | 64 × 32KiB 持续高速（固定） |
| `BenchmarkBatcherSlowSinkBackpressure` | 16 × 48KiB、1ms sink 背压（固定） |
| `BenchmarkBatcherMixedCorpus` | ASCII、中文、emoji、ANSI、跨读取 UTF-8 分片 |
| `BenchmarkBatcherAdaptiveSustainedHighRate` | 同上持续高速，生产自适应队列 |
| `BenchmarkBatcherAdaptiveSlowSinkBackpressure` | 同上慢 sink 背压，生产自适应队列 |

命令：

```sh
go test -run '^$' -bench '^BenchmarkBatcher' -benchmem -count=3 -timeout 180s ./internal/sessions
```

需要长时间高速输出观察时可单独限定基准并显式指定有限时长：

```sh
go test -run '^$' -bench '^BenchmarkBatcherAdaptiveSustainedHighRate$' -benchtime=5m ./internal/sessions
```

生产路径在队列未积压时仍为 12ms / 48KiB 触发；自适应只在队列积压时提高单次合并阈值，每批仍受 96KiB 硬上限约束。快 sink 微基准与真实 Wails IPC 的慢 sink 模型结论可能不同，记录结果时应说明所跑 benchmark 名称和策略。

### 2.2 SFTP 上传/下载基准

位于 `internal/sftpservice/tree_test.go` 的 `BenchmarkUploadDownloadLargeFile`：在进程内真实 SSH + SFTP 服务器上每次迭代上传并下载 4MiB 文件，开启分配统计并设置 `SetBytes(len(payload) * 2)`。

```sh
go test -run '^$' -bench '^BenchmarkUploadDownloadLargeFile$' -benchmem -count=3 -timeout 180s ./internal/sftpservice
```

这是本机回环协议与传输管线基准，不包含公网网络、真实磁盘性能或 UI 渲染；不要把单次结果当作跨机器绝对指标。

## 3. 性能基线方法

同组前后对比须满足：

1. **固定环境**：同机、电源模式、系统、Go、Node/npm、Wails 版本和构建参数；记录提交 hash、日期、`go version`、平台/CPU 和关键构建选项。
2. **固定负载**：相同数据、文件大小、会话数、sink 延迟和环境变量，不同时运行重负载，不使用外部网络。
3. **重复取中位数**：至少 `-count=3`（噪声大时 `-count=5`），保存原始输出并比较 `ns/op`、`MB/s`、`B/op`、`allocs/op` 的中位数。
4. **同口径比较**：不同机器、工具链、构建类型和前端体积不能当作运行性能结论；构建体积不替代启动、交互或内存测量。
5. **如实记录**：前后使用相同命令与场景；回归超出预期时保留原始结果并定位原因，不在 CI 加入脆弱的绝对耗时或内存阈值。

## 4. 原生桌面端人工验收

人工验收必须在真实 Wails 桌面窗口中完成，不能用 jsdom/Vitest 或浏览器页面替代。记录平台、构建方式、主机/网络环境和观察工具。检查不访问公网；SSH/SFTP 使用本机或受控内网测试服务。

### 4.1 冷启动

- 完全退出应用后启动，重复至少 5 次，记录从启动到主窗口可交互/主机列表可见的时间；需要时另记首次 SSH 连接或首个终端提示符时间，两者不要混淆。
- 说明系统文件缓存状态（重启后首次启动、普通冷启动或热启动），不要混合统计。
- 记录中位数和范围，与同一机器、同一构建类型基线对比。开发模式、debug 或首次索引通常更慢，需注明。

### 4.2 标签切换与窗口缩放

- 同时打开多个真实会话（例如 6—8 个），让后台会话持续输出普通文本和混合 UTF-8/ANSI 内容；快速轮换活动标签、拖动窗口边缘连续缩放并恢复。
- 检查：切换后原会话内容保留且不串流，窗口缩放后终端尺寸正确、无重复重建或明显闪烁，后台输出继续并可切换回来查看，输入延迟和滚动仍正常。
- 如设置 `NODESHELL_TERMINAL_METRICS=1`，只用于本地诊断：Go batcher 在 Close/Discard 时向 stderr 打一行计数/耗时（不含终端正文），不是稳定公共接口，也不应作为常规发布配置。可人工观察活动监视器/任务管理器中的 CPU 与响应情况，并记录现象和数值。

### 4.3 文件编辑器懒加载

- SFTP 文本编辑器通过动态 `import()` 从 SFTP 面板拆出（`SftpPanel.tsx`），首次打开文件前不应初始化 CodeMirror；在可观察资源/分块加载的构建中确认编辑器分块只在首次打开编辑时加载。
- 验证：仅浏览目录不触发编辑器加载；第一次打开文本文件后编辑器正常显示与编辑，后续打开复用已加载模块；关闭弹窗后重新打开无重复视图或残留监听，大文件/长行打开不冻结主界面。若无法在原生 WebView 中观察分块请求，应明确记录这一限制，不要仅凭 jsdom 测试标记原生懒加载通过。

### 4.4 后台空闲与内存回落

- 连接多个会话并产生一段混合输出，记录进程 RSS；将应用切到后台/最小化并保持空闲一段时间（例如 5—10 分钟），再记录 CPU 与 RSS。
- 检查后台空闲时 CPU 应接近静止，后台标签输出按设计继续处理而不应无限增长队列。注意：为保留终端状态，隐藏终端不会自动卸载，其 scrollback 仍受产品上限约束。
- 逐个或批量关闭会话后记录 RSS 回落趋势，可重复 3—5 轮连接/输出/关闭。Go 运行时向操作系统归还内存并非即时且平台策略不同，因此比较趋势和是否随循环持续累积，不设固定 MB 阈值；若多次循环后仍持续单调增长，应结合 `TestManagerLifecycleStress*` 与堆/运行时诊断定位。

### 4.5 长时间传输

- 使用受控本机/内网 SFTP 服务传输大文件（例如数百 MB 至 1GB）及多文件队列，覆盖跨会话队列、同一会话串行上限、全局并发上限、取消与重试；传输期间切换标签、打开/关闭 SFTP 面板和弹窗。
- 记录文件大小、总耗时、平均吞吐、峰值 RSS、失败/取消行为和最终校验（大小及可用时的哈希一致）；检查进度不倒退、取消后任务停在合理终态、重试生成新任务且旧任务不复活、UI 无长时间冻结、内存不随分块无限增长。不要通过公网服务执行该验收。
