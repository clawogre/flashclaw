# FlashClaw

一个用 Go 编写的轻量个人助理项目。

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现，包含对话逻辑、Telegram、模型和 SQLite 存储；测试放在被测包旁。

没有供外部模块复用的包时不建 `pkg/`，也不提前建立空目录。

## 配置与启动

需要 Go 1.27 或更新版本。运行时只读取一个 YAML：默认是当前目录下的 `flashclaw.yaml`，也可用 `--config /path/to/file.yaml` 指定（放在子命令前）。不再读取 `FLASHCLAW_*` 环境变量，也不对 YAML 做环境变量插值。未知字段、重复字段、多文档或解析失败会阻止启动。

~~~sh
(umask 077; cp -n flashclaw.example.yaml flashclaw.yaml)
chmod 600 flashclaw.yaml
# 编辑 flashclaw.yaml 后启动
go run ./cmd/flashclaw --config flashclaw.yaml
~~~

用独立测试 Bot，不复用已有 OpenClaw Bot。程序只接受 YAML 中指定的一个 chat 和一个用户的普通文本；单聊时两项通常填写同一个用户 ID。要接收群内未提及 Bot 的文本，在 BotFather 关闭测试 Bot 的 Group Privacy，再按要求重新加群。把含 `telegram.token` 或 `model.api_key` 的本地文件权限设为 `0600`，不要提交。仓库忽略根目录的 `flashclaw.yaml` 和 `flashclaw.*.yaml`（示例除外）；其他命名的配置建议放在仓库外。

### 从环境变量迁移

| 旧环境变量 | YAML 字段 | 用途 |
| --- | --- | --- |
| `FLASHCLAW_TELEGRAM_TOKEN` | `telegram.token` | Telegram Bot token |
| `FLASHCLAW_CHAT_ID` | `telegram.chat_id` | 数字 chat ID，超级群通常以 `-100` 开头 |
| `FLASHCLAW_USER_ID` | `telegram.user_id` | 允许发起对话的 Telegram 用户数字 ID |
| `FLASHCLAW_MODEL_BACKEND` | `model.backend` | 默认 `openai-compatible`，另支持 `codex-oauth` |
| `FLASHCLAW_MODEL` | `model.name` | 供应商的模型或推理接入点 ID |
| `FLASHCLAW_MODEL_BASE_URL` | `model.base_url` | OpenAI-compatible HTTPS API 根路径，程序追加 `/chat/completions` |
| `FLASHCLAW_MODEL_API_KEY` | `model.api_key` | OpenAI-compatible API key；Codex 后端不用 |
| `FLASHCLAW_DB_PATH` | `storage.db_path` | SQLite 文件路径。Bot 默认用 `$XDG_STATE_HOME/flashclaw/history.sqlite3`（仅当 `XDG_STATE_HOME` 为绝对路径），否则用 `~/.local/state/flashclaw/history.sqlite3`；相对路径以启动目录为准 |
| `FLASHCLAW_CODEX_STATE_DIR` | `codex.state_dir` | Codex 凭据目录的绝对路径，默认用户配置目录下的 `flashclaw/codex` |

已有实例迁移时填回原 SQLite 和 Codex 凭据路径，不需要移动文件或重新授权。SQLite 数据和 OAuth 令牌不会写入 YAML。

无凭据验证：`go test -race ./...`。集成测试在本机模拟 Telegram API 和模型，使用临时 SQLite 数据库。修改 SQL 后，用 sqlc v1.31.1 运行 `sqlc generate` 并一并提交生成代码。

## Codex OAuth（实验性）

以运行 FlashClaw 的同一系统账号执行 `flashclaw login`，按终端提示打开 OpenAI 官方设备授权页并输入一次性验证码。如果页面提示设备授权未启用，先在 ChatGPT 的安全设置中检查设备授权。不要把验证码、令牌或真实对话写进日志、Git 或备份；凭据目录应保持 `0700`，令牌文件为 `0600`。不要复制 OpenClaw、官方 Codex 或其他实例的令牌；刷新中断且旧令牌失效时须重新登录。

`login` 和 `ask` 与 Bot 使用同一 YAML 加载器，但不要求填写 `telegram`。`login` 只使用 `codex.state_dir`（可省略）；`ask` 读取模型后端，并要求显式填写绝对 `storage.db_path`，避免误写 Bot 的默认数据库。

不需要 Telegram Bot 即可测试多轮。把下面内容保存成 `flashclaw.ask.yaml`，替换模型与路径；两次请求用同一个独立测试 SQLite 文件：

~~~yaml
model:
  backend: codex-oauth
  name: gpt-6.2-sol
storage:
  db_path: /absolute/private/test/history.sqlite3
codex:
  state_dir: /absolute/private/test/codex
~~~

~~~sh
flashclaw --config flashclaw.ask.yaml login
printf '%s\n' '记住这个词：雪山。只回复收到。' | flashclaw --config flashclaw.ask.yaml ask
printf '%s\n' '刚才那个词是什么？只回复那个词。' | flashclaw --config flashclaw.ask.yaml ask
~~~

Codex 模式不使用 `model.base_url` 或 `model.api_key`，不自动切换后端，不发送工具。FlashClaw 自己向 ChatGPT Codex 后端发送请求，不运行 OpenClaw 或 Codex 子进程。这里使用的是 Codex OAuth 路线，不是 FlashClaw 获得独立注册资格的 Sign in with ChatGPT；后端兼容性和可用模型不保证。账号实际额度或积分以 ChatGPT 用量页面为准。

## 对话历史

- SQLite 按 chat 和 Topic 持久化成功的问答；General 使用独立的会话键。重启后使用同一数据库可以续聊。每次只向模型发送该会话最近 10 轮（20 条消息）和当前输入；这个限制不删除历史，当前没有自动清理。
- 让数据库放在服务账号的私有目录（`0700`）；主库和 WAL 辅助文件不得向组或其他用户开放（常规文件以 `0600` 创建）。不要提交到 Git 或纳入常规导出；如需备份，用 SQLite 在线备份 API 或 `sqlite3 .backup`，不要在运行时只复制主库文件。不同实例、Bot 或白名单配置必须使用不同数据库；会话键不含 Bot 和用户 ID。
- 模型报错或返回空内容不写历史。问答先写 SQLite，再向 Telegram 发送；发送失败可能留下未送达的回复。当前不保证持久投递、重启后去重或 exactly-once。
- 每个进程最多接受 32 个 Topic，每个 Topic 最多排队 8 条；满了会记日志并跳过新消息。当前不支持技能、文件操作或命令执行。
