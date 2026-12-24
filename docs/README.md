# 文档索引

本目录保存 NodeShell 的设计文档与历史实施报告。当前行为以根目录 `README.md`、代码和 `.github/workflows/ci.yml` 为准。

## 设计文档

- [Wails 重构设计](design/wails-rebuild.md)
- [前端工程改造计划](design/frontend-engineering-plan.md)：五项问题的方案与 P0—P8 实施记录；P8 代码门禁及三平台 CI 已通过，原生交互、真实性能与正式签名/公证仍待验收。
- [前端结构与维护约定](design/frontend-structure.md)：P7 后的功能入口、状态所有权、依赖方向和样式边界。
- [本地诊断日志](design/local-diagnostics.md)：显式开启的 stderr 结构化诊断日志及隐私边界。
- [性能与资源生命周期检查](design/performance-checks.md)：压力测试、既有基准与原生桌面端验收方法。
- [P8 验收记录](reports/ui/frontend-p8-acceptance.md)：竞态修复、420 项测试、三平台 CI、本机打包、同工具链体积对比及待完成门禁。

## 历史报告

报告按功能域归档，文件名保持不变；报告之间的相互链接已改为相对路径。

| 目录 | 内容 |
| --- | --- |
| [reports/agent](reports/agent/) | Agent 供应商、模型与工具调用 |
| [reports/backend](reports/backend/) | 后端 P0 修复、复杂度重构与长期门禁（M1–M6） |
| [reports/mcp](reports/mcp/) | MCP 权限与外部客户端集成 |
| [reports/terminal](reports/terminal/) | 多会话终端与 xterm.js 优化 |
| [reports/transfer](reports/transfer/) | SFTP、文件传输任务中心与拖放上传 |
| [reports/ui](reports/ui/) | 侧栏、端口映射、设置与主机管理界面 |

这些报告记录当时的方案、实施过程和验收结果，不代表当前实现；引用前请核对代码。
