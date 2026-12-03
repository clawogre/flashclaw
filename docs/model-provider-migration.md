# 升级前手动迁移模型配置

新版读取 `providers` 和用途各自的 `ref`。旧版的内嵌模型配置会在启动时收到迁移提示。FlashClaw 不改写配置文件。

1. 升级前备份原来的 `flashclaw.yaml`。使用 `--data-dir` 时，备份该目录中的配置。
2. 为每组后端、端点和认证选择一个稳定供应商 ID，把 `backend`、`base_url` 和 `api_key` 移入该供应商。原先省略 `backend` 的 OpenAI-compatible 配置现在显式写 `backend: openai-compatible`。Codex OAuth 继续使用内置端点和原 `codex.state_dir`，无需搬动登录凭据。
3. 将每个用途原来的 `name` 改成 `ref: 供应商ID/模型ID`。给不支持自动发现的供应商填写 `models`，列出希望能从 Telegram 选择的模型。
4. 保留聊天和摘要各自的 `reasoning_effort`、`image_request_max_bytes`、`image_tokens_per_image`。原先省略 `summary_model` 的继续省略。沿用 Telegram、存储、记忆、追踪及其他无关配置，含凭据的文件保持 `0600`。
5. 启动新版。如果回滚到旧版，恢复旧格式的配置备份。

## 单一 Codex OAuth

旧版

```yaml
telegram: {token: 'YOUR_TELEGRAM_BOT_TOKEN', chat_id: 123456789, user_id: 123456789}
codex: {state_dir: /absolute/private/codex}
model:
  backend: codex-oauth
  name: gpt-6.2-sol
  reasoning_effort: high
```

新版

```yaml
telegram: {token: 'YOUR_TELEGRAM_BOT_TOKEN', chat_id: 123456789, user_id: 123456789}
codex: {state_dir: /absolute/private/codex}
providers:
  chatgpt:
    backend: codex-oauth
model:
  ref: chatgpt/gpt-6.2-sol
  reasoning_effort: high
```

## 对话和摘要使用不同端点

旧版

```yaml
telegram: {token: 'YOUR_TELEGRAM_BOT_TOKEN', chat_id: 123456789, user_id: 123456789}
model:
  backend: openai-compatible
  base_url: https://chat.example.invalid/v1
  api_key: 'YOUR_CHAT_API_KEY'
  name: example-chat
  image_request_max_bytes: 67108864
  image_tokens_per_image: 400
summary_model:
  backend: openai-compatible
  base_url: https://summary.example.invalid/v1
  api_key: 'YOUR_SUMMARY_API_KEY'
  name: example-summary
```

新版

```yaml
telegram: {token: 'YOUR_TELEGRAM_BOT_TOKEN', chat_id: 123456789, user_id: 123456789}
providers:
  chat:
    backend: openai-compatible
    base_url: https://chat.example.invalid/v1
    api_key: 'YOUR_CHAT_API_KEY'
    models: [example-chat]
  summary:
    backend: openai-compatible
    base_url: https://summary.example.invalid/v1
    api_key: 'YOUR_SUMMARY_API_KEY'
    models: [example-summary]
model:
  ref: chat/example-chat
  image_request_max_bytes: 67108864
  image_tokens_per_image: 400
summary_model:
  ref: summary/example-summary
```

## 同一 Codex 模型使用不同推理等级

旧版

```yaml
telegram: {token: 'YOUR_TELEGRAM_BOT_TOKEN', chat_id: 123456789, user_id: 123456789}
codex: {state_dir: /absolute/private/codex}
model:
  backend: codex-oauth
  name: gpt-6.2-sol
  reasoning_effort: high
summary_model:
  backend: codex-oauth
  name: gpt-6.2-sol
  reasoning_effort: low
```

新版

```yaml
telegram: {token: 'YOUR_TELEGRAM_BOT_TOKEN', chat_id: 123456789, user_id: 123456789}
codex: {state_dir: /absolute/private/codex}
providers:
  chatgpt:
    backend: codex-oauth
    models: [gpt-6.2-sol]
model:
  ref: chatgpt/gpt-6.2-sol
  reasoning_effort: high
summary_model:
  ref: chatgpt/gpt-6.2-sol
  reasoning_effort: low
```

详见[配置与启动](configuration.md#供应商与模型)。
