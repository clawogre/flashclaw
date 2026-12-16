# Repository Guidelines

## 项目结构

FlashClaw 是用 Go 编写的 Telegram 和飞书个人助理。`cmd/flashclaw/` 装配服务，`internal/telegram/` 和 `internal/feishu/` 处理消息，`internal/conversation/` 管理对话，`internal/model/` 接入 OpenAI 兼容与 Codex OAuth 后端。工作区工具和运行时共用的 SQLite 存储分别位于 `internal/tools/` 和 `internal/storage/sqlite/`。`docs/` 存放文档，`examples/workspace/` 提供配置和提示词模板。

## 构建与本地运行

- 使用 Go 1.27 或更高版本。`go build ./cmd/flashclaw` 构建开发版。在干净的发布标签上用 `./scripts/build.sh` 构建发布版，运行 `./flashclaw --version` 查看版本和提交。[开发指南](docs/development.md)
- 将 `examples/workspace/` 复制到 `~/flashclaw-workspace`，填写 `flashclaw.yaml`，保留非空的 `prompts/DEFAULT.md`。含凭据的 YAML 权限设为 `0600`，真实配置和数据放在仓库外。[配置指南](docs/configuration.md)
- 运行 `go run ./cmd/flashclaw --workspace ~/flashclaw-workspace` 启动测试 Bot。使用 Codex OAuth 时，先在同一命令末尾加 `login` 完成授权。
- 共用 SQLite 存储的业务读写必须定义在 `internal/storage/sqlite/queries/` 的 sqlc 查询中，并由运行时代码实际调用生成的方法。Goose 和 sqlc 共用 `internal/storage/sqlite/migrations/` 的迁移 SQL。数据库初始化、PRAGMA、schema 自省、授权和事务编排可保留在 Go 中。业务 SQL 如需例外，须说明具体的生成限制和尝试过的等价改写。
- `00001_workspace.sql` 是新单库基线；发布后的迁移不得改写。表结构变更追加事务性 Goose 迁移，默认保留新单库数据，CI 覆盖从上一版升级和新建空库。不接回旧双库迁移链。修改 SQLite 的迁移或查询后，用 sqlc v1.31.1 执行 `sqlc generate`，将对应生成代码一并纳入变更。`sqlc.yaml` 只配置共用存储，生成包位于 `internal/storage/sqlite/db/`。

## 编码风格

Go 代码用制表符缩进，包名沿用简短小写风格。用 `goimportsreviser` 格式化改动的 Go 文件。注释使用英文，返回错误时用 `fmt.Errorf` 补充操作上下文，服务日志沿用 Zap。

提交前按[避免反复触发 go fix](docs/development.md#避免反复触发-go-fix)复查本次修改的 Go 实现和测试；格式化不能代替这项自审。

## 测试

使用标准库 `testing`，测试与实现同目录，文件名为 `*_test.go`，函数名以 `Test` 开头。同一函数的多个场景用 `t.Run` 组织。集成测试使用本地模拟服务和临时 SQLite 数据库。

- 常见断言优先使用 Testify：失败后不能继续（例如依赖错误、空值或长度检查）的用 `require`，可独立检查的用 `assert`。`require` 只在运行该测试的 goroutine 中调用；HTTP 模拟处理器等异步回调使用 `assert`，需要提前终止回调时显式 `return`。
- 使用具体断言（如 `Equal`、`Len`、`Contains`、`ErrorIs`）；需要区分 nil 和空值、保持短路或比较指针身份时，不用会改变语义的断言替代。

- `go test -race ./...` 运行全量测试并检测竞态。
- `go test ./internal/telegram -run '^TestPollingWithSQLite$'` 单独运行 Telegram 与 SQLite 集成测试。

## 提交与 Pull Request

提交标题用简短英文祈使句，例如 `Run shell commands through login Bash`。PR 通常合入 `main`，说明行为变化和验证结果，按需关联 issue。涉及 Telegram 展示的变更可附脱敏截图。用户要求修复并提 PR 时，提交和推送本次改动是完成该任务的步骤，无须分别请示。只要求本地改动时不推送；不将提 PR 的授权扩大为改写历史、合并、发版或部署。
