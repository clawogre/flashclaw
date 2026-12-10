# FlashClaw

<img src="docs/assets/flashclaw-logo.png" alt="FlashClaw logo" width="160">

FlashClaw 是一个用 Go 编写的轻量个人助理。它通过 Telegram 接收消息，使用 Codex OAuth 或 OpenAI-compatible 后端生成回复，并用 SQLite 保存对话。

## 快速开始

系统包安装、初始化和升级见 [Fedora RPM 指南](docs/rpm.md) 或 [Debian／Ubuntu DEB 指南](docs/deb.md)。两种包均附带运行版本的源码。下方是从源码运行的方式。

需要 Go 1.27 或更新版本，以及一个独立 Telegram Bot。

1. 在仓库根目录执行以下命令，将[示例工作区](examples/workspace/)复制到仓库外的新目录：

   ~~~sh
   workspace="$HOME/flashclaw-workspace"
   data="$HOME/flashclaw-data"
   (umask 077; mkdir "$workspace" "$data" && cp -R examples/workspace/. "$workspace/" &&
     mv "$workspace/flashclaw.yaml" "$data/flashclaw.yaml" && chmod 600 "$data/flashclaw.yaml")
   ~~~

2. 按[配置指南](docs/configuration.md)填写数据目录的 `flashclaw.yaml`。Bot 启动需要非空的 UTF-8 系统提示 `prompts/DEFAULT.md`，可直接用示例。
3. 如果选择 `codex-oauth`，先运行 `go run ./cmd/flashclaw --workspace "$HOME/flashclaw-workspace" --data-dir "$HOME/flashclaw-data" login`，完成[设备授权](docs/codex-oauth.md)。
4. 启动 Bot。全新工作区会自动创建数据库；已有双库实例先按[空库切换说明](docs/sqlite-cutover.md)备份，不导入旧数据库。

   ~~~sh
   go run ./cmd/flashclaw --workspace "$HOME/flashclaw-workspace" --data-dir "$HOME/flashclaw-data"
   ~~~

不传 `--workspace` 时使用进程当前目录；不传 `--data-dir` 时使用 `/root/flashclaw/data/`，不从工作区读取配置。旧 `--config` 参数已移除。

## 文档

- [配置与 systemd 升级](docs/configuration.md)
- [Codex OAuth 登录](docs/codex-oauth.md)
- [对话历史、备份与限制](docs/history.md)
- [开发、测试与代码生成](docs/development.md)
- [旧 Beta 交接与故障排查](docs/maintenance.md)
- [文件与技能工具](docs/tools.md)
- [Telegram 照片、文档与语音](docs/telegram-media.md)
- [飞书机器人](docs/feishu.md)
- [Telegram 会话定时器](docs/tickers.md)
- [Fedora RPM 安装](docs/rpm.md) · [Debian／Ubuntu DEB 安装](docs/deb.md)
