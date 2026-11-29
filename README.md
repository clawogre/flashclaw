# FlashClaw

一个用 Go 编写的轻量个人助理项目。

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现。首版按需区分对话逻辑、Telegram 接入和模型接入；测试放在被测包旁。

等实际功能需要时再新增持久化、脚本和部署目录。没有供外部模块复用的包时不建 `pkg/`，也不提前建立空目录。

## 第一版：Telegram 对话

需要 Go 1.27 或更新版本。用独立测试 bot 和测试群，不复用已有 OpenClaw bot。要接收群内未提及 bot 的普通文本，需要在 BotFather 关闭该测试 bot 的 Group Privacy，并按要求重新加入测试群。FlashClaw 只接受下面配置的一个 chat 和一个用户的普通文本消息。

| 环境变量 | 用途 |
| --- | --- |
| `FLASHCLAW_TELEGRAM_TOKEN` | 独立测试 bot 的 token |
| `FLASHCLAW_CHAT_ID` | 测试群的数字 chat ID（超级群通常以 `-100` 开头） |
| `FLASHCLAW_USER_ID` | 允许发起对话的 Telegram 用户数字 ID |
| `FLASHCLAW_MODEL_BASE_URL` | OpenAI-compatible HTTPS API 根路径，例如 `https://api.openai.com/v1`；FlashClaw 会追加 `/chat/completions` |
| `FLASHCLAW_MODEL` | 供应商的模型或推理接入点 ID |
| `FLASHCLAW_MODEL_API_KEY` | 模型供应商 API key |

通过部署环境注入 token 和 API key，不要把真实值写进仓库。配置后运行：

~~~sh
go run ./cmd/flashclaw
~~~

无凭据验证：`go test -race ./...`。集成测试在本机模拟 Telegram API，并使用 fake model。

当前上下文只存在内存：一个 Topic 保留最近 10 轮成功的模型往返，进程重启即丢失。每个进程最多接受 32 个 Topic；每个 Topic 最多排队 8 条，满了会记日志并跳过新消息。当前没有持久消息投递保证，不支持技能、文件操作或命令执行。
