# FlashClaw

一个用 Go 编写的轻量个人助理项目。

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现，包含对话逻辑、Telegram、模型和 SQLite 存储；测试放在被测包旁。

没有供外部模块复用的包时不建 `pkg/`，也不提前建立空目录。

## 第一版：Telegram 对话

需要 Go 1.27 或更新版本。用独立测试 bot 和测试群，不复用已有 OpenClaw bot。要接收群内未提及 bot 的普通文本，需要在 BotFather 关闭该测试 bot 的 Group Privacy，并按要求重新加入测试群。FlashClaw 只接受下面配置的一个 chat 和一个用户的普通文本消息。

| 环境变量 | 用途 |
| --- | --- |
| `FLASHCLAW_TELEGRAM_TOKEN` | 独立测试 bot 的 token |
| `FLASHCLAW_CHAT_ID` | 测试群的数字 chat ID（超级群通常以 `-100` 开头） |
| `FLASHCLAW_USER_ID` | 允许发起对话的 Telegram 用户数字 ID |
| `FLASHCLAW_MODEL_BASE_URL` | OpenAI-compatible HTTPS API 根路径，例如 `https://api.openai.com/v1`；FlashClaw 会追加 `/chat/completions` |
| `FLASHCLAW_MODEL_BACKEND` | 可选，默认 `openai-compatible`；显式设为 `codex-oauth` 则使用 ChatGPT 账号授权 |
| `FLASHCLAW_MODEL` | 供应商的模型或推理接入点 ID |
| `FLASHCLAW_MODEL_API_KEY` | OpenAI-compatible 后端的 API key，Codex OAuth 后端不读取 |
| `FLASHCLAW_CODEX_STATE_DIR` | 可选，Codex 私有凭据目录的绝对路径，默认用户配置目录下的 `flashclaw/codex` |
| `FLASHCLAW_DB_PATH` | 可选，SQLite 文件路径；默认 `$XDG_STATE_HOME/flashclaw/history.sqlite3`（仅当 `XDG_STATE_HOME` 为绝对路径），否则为 `~/.local/state/flashclaw/history.sqlite3` |

通过部署环境注入 token 和 API key，不要把真实值写进仓库。配置后运行：

~~~sh
go run ./cmd/flashclaw
~~~

无凭据验证：`go test -race ./...`。集成测试在本机模拟 Telegram API 和模型，使用临时 SQLite 数据库。修改 SQL 后，用 sqlc v1.31.1 运行 `sqlc generate` 并一并提交生成代码。

## Codex OAuth（实验性）

以运行 FlashClaw 的同一系统账号执行 `flashclaw login`，按终端提示打开 OpenAI 官方设备授权页并输入一次性验证码。如果页面提示设备授权未启用，先在 ChatGPT 的安全设置中检查设备授权。不要把验证码、令牌或真实对话写进日志、Git 或备份；凭据目录应保持 `0700`，令牌文件为 `0600`。不要复制 OpenClaw、官方 Codex 或其他实例的令牌；刷新中断且旧令牌失效时须重新登录。

不需要 Telegram Bot 即可测试多轮（两次命令使用同一个独立测试数据库）：

~~~sh
export FLASHCLAW_MODEL_BACKEND=codex-oauth
export FLASHCLAW_MODEL=gpt-6.2-sol  # 换成当前账号可用的模型
export FLASHCLAW_DB_PATH=/absolute/private/test/history.sqlite3
flashclaw login
printf '%s\n' '记住这个词：雪山。只回复收到。' | flashclaw ask
printf '%s\n' '刚才那个词是什么？只回复那个词。' | flashclaw ask
~~~

Codex 模式不使用 `FLASHCLAW_MODEL_BASE_URL` 或 API key，不自动切换后端，不发送工具。FlashClaw 自己向 ChatGPT Codex 后端发送请求，不运行 OpenClaw 或 Codex 子进程。这里使用的是 Codex OAuth 路线，不是 FlashClaw 获得独立注册资格的 Sign in with ChatGPT；后端兼容性和可用模型不保证。账号实际额度或积分以 ChatGPT 用量页面为准。

## 对话历史

- SQLite 按 chat 和 Topic 持久化成功的问答；General 使用独立的会话键。重启后使用同一数据库可以续聊。每次只向模型发送该会话最近 10 轮（20 条消息）和当前输入；这个限制不删除历史，当前没有自动清理。
- 让数据库放在服务账号的私有目录（`0700`）；主库和 WAL 辅助文件不得向组或其他用户开放（常规文件以 `0600` 创建）。不要提交到 Git 或纳入常规导出；如需备份，用 SQLite 在线备份 API 或 `sqlite3 .backup`，不要在运行时只复制主库文件。不同实例、Bot 或白名单配置必须使用不同数据库；会话键不含 Bot 和用户 ID。
- 模型报错或返回空内容不写历史。问答先写 SQLite，再向 Telegram 发送；发送失败可能留下未送达的回复。当前不保证持久投递、重启后去重或 exactly-once。
- 每个进程最多接受 32 个 Topic，每个 Topic 最多排队 8 条；满了会记日志并跳过新消息。当前不支持技能、文件操作或命令执行。
