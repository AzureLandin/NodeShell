# 本地诊断日志

NodeShell 提供本地、显式开启的结构化诊断日志，用于排查 GUI 生命周期和少量代表性 IPC 命令的耗时与失败结果。

## 开启方式

启动 GUI 时设置 `NODESHELL_DIAGNOSTICS=1`：

```sh
# macOS Wails 应用包
NODESHELL_DIAGNOSTICS=1 ./build/bin/nodeshell.app/Contents/MacOS/nodeshell 2>diagnostics.jsonl

# Linux
NODESHELL_DIAGNOSTICS=1 ./build/bin/nodeshell 2>diagnostics.jsonl
```

- 仅严格等于 `1` 时开启；未设置或其他值均关闭。
- `slog` JSON 行写入 `stderr`，不写入 `stdout`、不创建文件、不发起网络或外部调用。
- `--mcp` 不读取该开关，不产生诊断日志，MCP stdio 行为不变。

## 覆盖范围

只覆盖固定操作标签：

- GUI 生命周期：`gui.startup`、`gui.shutdown`
- SSH 会话：`sessions.connect`、`sessions.disconnect`
- 传输命令：`transfer.enqueue_upload`、`transfer.enqueue_download`、`transfer.choose_upload_files`、`transfer.choose_download_target`、`transfer.retry`

每条记录包含以下字段：

| 字段 | 含义 |
| --- | --- |
| `operation` | 代码内固定的操作标签 |
| `outcome` | 粗粒度结果：`ok` 或 `error` |
| `code` | 白名单内的应用错误码；成功为 `NONE`，未识别错误或任意错误码折叠为 `UNKNOWN` |
| `duration_ms` | 操作耗时，非负整数毫秒 |

示例（字段值仅来自白名单，不包含用户输入）：

```json
{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"nodeshell diagnostic","operation":"sessions.connect","outcome":"error","code":"AUTH_FAILED","duration_ms":42}
```

## 隐私边界

日志绝不记录命令参数、文件路径、用户内容、原始错误文本、任意错误码、密钥/密码、主机或会话标识符。调用点不得补充运行时输入；新操作只添加固定标签。

诊断开启时，启动失败只输出上述结构化记录，不额外向 `stderr` 打印原始错误或路径；关闭时保持普通 `stderr` 错误输出。

## 验证

```sh
gofmt -l internal/app/diagnostics.go internal/app/diagnostics_test.go internal/app/app.go
go test ./internal/app -run TestDiagnostics -count=1
```
