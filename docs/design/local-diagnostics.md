# 本地诊断日志

NodeShell 的 GUI 提供本地、默认关闭的结构化诊断日志（JSONL），用于排查启动/退出、SSH 会话、传输命令以及终端输出管线的耗时和粗粒度结果。日志只写入 `stderr`，不创建文件、不发起网络或外部调用。

## 开启方式

启动 GUI 时设置 `NODESHELL_DIAGNOSTICS=1`：

```sh
# macOS Wails 应用包
NODESHELL_DIAGNOSTICS=1 ./build/bin/nodeshell.app/Contents/MacOS/nodeshell 2>diagnostics.jsonl

# Linux
NODESHELL_DIAGNOSTICS=1 ./build/bin/nodeshell 2>diagnostics.jsonl
```

- 仅值严格等于 `1` 时开启；未设置、`0`、`true` 等其他值均关闭。
- 开关在构造 GUI `App` 时读取（`app.NewApp` / `app.NewAppWithServices`），运行中修改环境变量不生效。
- 开启后由 `slog` JSON handler 以 `INFO` 级别逐行写入 `stderr`；标准输出不写诊断记录。
- `--mcp` 分支不构造 GUI `App`，不读取该开关，也不会产生 JSONL 诊断记录；MCP stdio 协议及输出行为不变（见下文“MCP、旧版指标与 stderr 边界”）。

## 操作、结果与字段

只记录代码内固定的操作标签；现有标签如下。

| 分组 | `operation` | 记录时机 |
| --- | --- | --- |
| GUI 生命周期 | `gui.startup`、`gui.shutdown` | `app.Start` / `app.Stop` 的启动、退出清理 |
| SSH 会话 | `sessions.connect`、`sessions.disconnect` | 对应绑定调用（含查找服务与等待连接/断开完成）；断开未知会话是成功 |
| 传输绑定命令 | `transfer.enqueue_upload`、`transfer.enqueue_download`、`transfer.choose_upload_files`、`transfer.choose_download_target`、`transfer.retry`、`transfer.list`、`transfer.cancel`、`transfer.clear`、`transfer.clear_completed` | 对应绑定调用耗时；`choose_*` 包含打开系统对话框的时间，取消选择且未入队也返回成功。`list` 对应 `TransferGetTasks` |
| 传输终态事件 | `transfer.task` | 传输任务事件进入终态（`succeeded`/`failed`/`cancelled`）且方向可识别时；不是绑定调用的耗时 |
| 终端输出摘要 | `terminal.output` | GUI 中每个已发布的交互式会话结束时恰好记录一次（正常关闭或 `DisposeAll` 安静丢弃）；无 shell/headless 会话不记录 |

传输绑定命令的 `duration_ms` / `outcome` 只说明“命令调用是否成功入队/列出/取消等”，不代表传输完成；单个任务从创建到结束的时间由 `transfer.task` 的 `queue_ms` 与 `run_ms` 给出。

### 公共字段

所有记录都包含 `time`、`level`、`msg`（固定为 `"nodeshell diagnostic"`），以及：

| 字段 | 含义 |
| --- | --- |
| `operation` | 上表的固定操作标签 |
| `outcome` | `ok`、`error` 或 `cancelled` |
| `code` | 白名单应用错误码；成功为 `NONE`。未携带、任意/未识别错误码折叠为 `UNKNOWN`；取消为 `CANCELLED` |
| `duration_ms` | 非负整数毫秒；负值钳制为 0 |

结果映射：

- 返回错误码 `CANCELLED` 时，`outcome` 记为 `cancelled`，`code` 为 `CANCELLED`，而不是 `error`。
- `transfer.task`：`succeeded` → `ok`/`NONE`；`failed` → `error`/`UNKNOWN`（不记录真实错误文本或错误码）；`cancelled` → `cancelled`/`CANCELLED`。非终态和非法方向/状态不产生记录。
- `terminal.output`：`discarded=true` 优先记为 `cancelled`/`CANCELLED`；否则有错误码时按白名单记录，取消类错误同样为 `cancelled`，其余为 `error`；无错误为 `ok`/`NONE`。

### `transfer.task` 特有字段

记录 `direction`（`upload`/`download`）、`queue_ms`、`run_ms` 和 `duration_ms`（等于 `queue_ms + run_ms`）。时间来自任务 DTO 的 Unix 毫秒时间戳，缺失、非正或倒退的区间钳制为 0：

- `startedAt > 0`：`queue_ms = max(0, startedAt - createdAt)`，`run_ms = max(0, finishedAt - startedAt)`。
- `startedAt <= 0`（任务从未开始，例如排队中被取消）：`queue_ms = max(0, finishedAt - createdAt)`，`run_ms = 0`。

### `terminal.output` 特有字段

记录终端输出批处理器（`sessions.outputBatcher`）的会话级累计值，单位/含义固定：

| 字段 | 含义 |
| --- | --- |
| `duration_ms` | 会话从发布计时到结束摘要的生命周期（非 `wait_ms` 与 `sink_ms` 之和） |
| `recv_bytes` | 交给批处理器 `Add` 的 SSH 输出字节总数 |
| `emit_bytes` | 实际投递到事件 sink 的批次原始字节数（无效 UTF-8 替换前长度） |
| `emit_batches` | 投递到 sink 的批次数 |
| `queue_peak` | 队列中同时等待投递的最大批次数（不是字节数） |
| `queue_waits` | 因队列达到容量上限而进入等待的次数 |
| `wait_ms` | 等待队列容量的累计墙钟耗时 |
| `sink_ms` | 调用事件 sink 的累计墙钟耗时 |
| `discarded` | 是否为安静丢弃（`Discard`/`DisposeAll`）而非正常 flush 关闭 |

所有计数与毫秒值均钳制为非负整数。该摘要不包含会话 ID、终端正文或逐批次时间线。

### 记录格式示意（非实测结果）

```json
{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"nodeshell diagnostic","operation":"sessions.connect","outcome":"error","code":"AUTH_FAILED","duration_ms":42}
{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"nodeshell diagnostic","operation":"transfer.task","outcome":"ok","code":"NONE","direction":"upload","queue_ms":120,"run_ms":450,"duration_ms":570}
{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"nodeshell diagnostic","operation":"terminal.output","outcome":"ok","code":"NONE","duration_ms":900,"recv_bytes":8192,"emit_bytes":8192,"emit_batches":2,"queue_peak":1,"queue_waits":0,"wait_ms":0,"sink_ms":1,"discarded":false}
```

## 汇总命令与精确规则

```sh
node scripts/diagnostics-summary.mjs < diagnostics.jsonl
```

脚本从 stdin 逐行读取，只向 stdout 输出一行汇总 JSON，不回显输入内容、不创建文件。成功退出码为 0；stdin 读取失败时向 stderr 写固定错误并返回 1。

- **行与编码**：按字节流按 `LF` 分行并重组跨 chunk 的行；文件末尾无换行也会处理。单行上限为 **16 KiB（16384 字节，不含换行符）**：正好 16384 字节可接受；超限行整行被跳过并继续处理后续行（超限的无换行末行也计为跳过）。空行也计入 `skipped`。
- **接受条件**：合法 JSON 对象、`msg === "nodeshell diagnostic"`、`operation` 属于脚本内固定的 15 个标签、`outcome` 可识别。否则（含普通 stderr 文本、其它日志、未知操作/结果）计入 `skipped`。额外字段被忽略且不会回显。
- **结果归一化**：`ok`/`success` → `ok`，`error`/`failure` → `error`，`cancelled`/`cancel` → `cancelled`；`outcome` 为 `error` 但 `code` 为 `CANCELLED` 时归为 `cancelled`（兼容旧记录）。`code` 不做白名单校验，也不会出现在汇总输出中。
- **数值校验**：`duration_ms` 可省略；若存在必须是非负安全整数。`transfer.task` 的 `queue_ms`/`run_ms` 和 `terminal.output` 的 `queue_peak`/`queue_waits`/`wait_ms`/`sink_ms` 同样可省略，存在时必须是安全非负整数；否则整行跳过。缺少值按 0 处理。
- **输出结构**：`{"skipped":<行数>,"operations":{...}}`，操作名按字典序排列。每个操作包含 `count`、`outcomes:{ok,error,cancelled}`、别名 `errors`/`cancellations`、`duration_ms:{max,p95_upper_bucket_ms}`；`transfer.task` 另有 `queue_ms_max`/`run_ms_max`，`terminal.output` 另有 `queue_peak_max`/`queue_waits_max`/`wait_ms_max`/`sink_ms_max`。`count` 统计所有接受记录；未带 `duration_ms` 的记录不进入耗时统计（此时 `max`/`p95_upper_bucket_ms` 为 0）。
- **近似 p95 上界**：耗时直方图按二次幂分桶，0 单独一桶（上界 0），正整数 `d` 落入 `(2^(k-1), 2^k]` 时上界为 `2^k`（如 1→1、2→2、3→4、4→4、5→8），最高桶上界为 `Number.MAX_SAFE_INTEGER`。取排名 `ceil(durationCount * 0.95)` 所在桶的上界作为 `p95_upper_bucket_ms`。它是**近似上界**，不是精确分位数，不做插值；`max` 独立统计。

## 故障排查示例

- **传输排队 vs 执行**：查看 `operations["transfer.task"]` 的 `queue_ms_max` 与 `run_ms_max`，并结合 `outcome`/`code`。
  - `queue_ms_max` 高、`run_ms_max` 低：时间花在等待调度（全局/单会话并发上限地排队）或任务未开始就被取消；检查同时活跃的传输数和取消操作，而不是先怀疑网络吞吐。
  - `run_ms_max` 高、`queue_ms_max` 低：任务已开始后的 SFTP 读写耗时，检查文件大小、远端磁盘/SFTP 和网络。
  - 时间戳异常会被钳制为 0，因此 `queue_ms=0` 或 `run_ms=0` 不能单独证明没有排队/运行；`failed` 的 `code` 恒为 `UNKNOWN`，需回到界面错误定位原因。
- **终端输出积压 vs sink 慢**：查看 `operations["terminal.output"]`。
  - `queue_waits_max > 0`、`wait_ms_max` 或 `queue_peak_max` 偏高：批处理队列（上限 64 批）曾满，SSH 输出泵因背压等待；结合 `sink_ms_max` 判断是否有下游投递阻塞。
  - `sink_ms_max` 偏高而 `wait_ms_max` 低：耗时集中在 sink 调用本身；注意它只测到 `EventsEmit` 调用返回，不包含 WebView 后续渲染开销。
  - `discarded=true` 且 `outcome=cancelled`：会话被安静丢弃/应用退出，`emit_bytes` 小于 `recv_bytes` 可能只是未发出的尾量被丢弃。该记录是会话级汇总，不能区分多个会话，也没有逐批时间线。

## MCP、旧版指标与 stderr 边界

- **MCP**：`--mcp` 不读取 `NODESHELL_DIAGNOSTICS`，不输出诊断 JSONL；`stdout` 仍只写协议响应，`stderr` 仍可能输出既有纯文本提示（如 known hosts 加载、settings 读取回退、传输错误和进程退出错误），这些不属于诊断记录。
- **旧版终端指标**：`NODESHELL_TERMINAL_METRICS=1` 是独立的环境开关，由 Go 输出批处理器在 `Close`/`Discard` 时向 `stderr` 直接打印一行非 JSON 的 `nodeshell: terminal-batcher ...` 计数（含 `recv_bytes`、`emit_bytes`、`queue_peak`、`queue_waits`、`wait_ns`、`sink_calls`、`sink_ns` 等，不含终端正文）。它不是稳定接口，不受 `NODESHELL_DIAGNOSTICS` 控制，汇总脚本会把它计入 `skipped`；同时开启时 `stderr` 会混有 JSONL 与普通文本。
- **前端测试计数**：`window.__TERMINAL_METRICS__` 仅在测试/调试预先创建该对象时写入按会话 ID 索引的内存计数（默认不存在），不写入 stderr，也不进入本汇总脚本。
- **隐私边界**：诊断记录只包含固定标签、粗粒度结果、白名单错误码、方向、布尔值和计数/耗时；绝不记录命令参数、文件路径、用户内容、终端正文、原始错误文本、任意错误码、密钥/密码、主机/会话/任务标识符或传输文件名。调用点不能注入运行时字符串，新操作只能新增固定标签。
- **非诊断 stderr**：诊断开关只约束诊断记录及启动失败路径（开启时启动失败不再额外向 `stderr` 打印原始错误/路径；关闭时保留普通错误输出）。其它 stderr 输出不会被过滤或净化，例如 GUI 凭据回滚/字体列表失败提示、旧版指标行、Wails/系统运行时或库输出；`2>diagnostics.jsonl` 会原样收集这些内容。分享日志前仍应人工检查，不能把重定向文件视为绝无敏感信息。

## 验证

```sh
gofmt -l internal/app/diagnostics.go internal/app/diagnostics_test.go internal/app/transfer_diagnostics.go internal/app/transfer_diagnostics_test.go internal/app/terminal_diagnostics.go internal/app/terminal_diagnostics_local_test.go internal/app/app.go
go test ./internal/app -run 'TestDiagnostics|TestTransferDiagnostic|TestTerminalDiagnostic' -count=1
npm test -- tests/contracts/diagnostics-summary.test.ts
```
