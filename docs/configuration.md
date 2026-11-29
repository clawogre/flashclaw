# 配置与启动

需要 Go 1.27 或更新版本。运行时只读取一个 YAML：默认是当前目录下的 `flashclaw.yaml`，也可用 `--config /path/to/file.yaml` 指定（放在子命令前）。不再读取 `FLASHCLAW_*` 环境变量，也不对 YAML 做环境变量插值。未知字段、重复字段、多文档或解析失败会阻止启动。

~~~sh
(umask 077; cp -n flashclaw.example.yaml flashclaw.yaml)
chmod 600 flashclaw.yaml
# 编辑 flashclaw.yaml 后启动
go run ./cmd/flashclaw --config flashclaw.yaml
~~~

用独立测试 Bot，不复用已有 OpenClaw Bot。程序只接受 YAML 中指定的一个 chat 和一个用户的普通文本，不回复 `/start` 等命令；单聊时两项通常填写同一个用户 ID。要接收群内未提及 Bot 的文本，在 BotFather 关闭测试 Bot 的 Group Privacy，再按要求重新加群。把含 `telegram.token` 或 `model.api_key` 的本地文件权限设为 `0600`，不要提交。仓库忽略根目录的 `flashclaw.yaml` 和 `flashclaw.*.yaml`（示例除外）；其他命名的配置建议放在仓库外。

## 从环境变量迁移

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


使用 ChatGPT 账号授权时，见 [Codex OAuth](codex-oauth.md)。
