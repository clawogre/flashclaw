# FlashClaw

FlashClaw 是一个用 Go 编写的轻量个人助理。它通过 Telegram 接收消息，使用 Codex OAuth 或 OpenAI-compatible 后端生成回复，并用 SQLite 保存对话。

## 快速开始

需要 Go 1.27 或更新版本，以及一个独立 Telegram Bot。

1. 首次使用时，将 `flashclaw.example.yaml` 复制为 `flashclaw.yaml`，权限设为 `0600`。按 [配置指南](docs/configuration.md) 填写 Bot、会话和模型设置。
2. 如果选择 `codex-oauth`，先执行 `go run ./cmd/flashclaw login`，完成 [设备授权](docs/codex-oauth.md)。
3. 启动 Bot，然后给它发普通文本：

~~~sh
go run ./cmd/flashclaw
~~~

## 文档

- [配置与旧环境变量迁移](docs/configuration.md)
- [Codex OAuth 与命令行多轮测试](docs/codex-oauth.md)
- [对话历史、备份与限制](docs/history.md)
- [开发、测试与代码生成](docs/development.md)
