# 开发指南

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现，包含对话逻辑、Telegram、模型和 SQLite 存储；测试放在被测包旁。
- `examples/workspace/`：可复制的工作区模板，只放占位配置、默认提示和预留目录，不放实际实例的数据或凭据。

没有供外部模块复用的包时不建 `pkg/`。

## 验证与生成代码

无凭据验证：`go test -race ./...`。集成测试在本机模拟 Telegram API 和模型，使用临时 SQLite 数据库。修改 SQL 后，用 sqlc v1.31.1 运行 `sqlc generate` 并一并提交生成代码。
