# Codex OAuth（实验性）

按 [配置与启动](configuration.md) 准备 YAML。以运行 FlashClaw 的同一系统账号执行 `flashclaw login`，按终端提示打开 OpenAI 官方设备授权页并输入一次性验证码。如果页面提示设备授权未启用，先在 ChatGPT 的安全设置中检查设备授权。不要把验证码、令牌或真实对话写进日志、Git 或备份；凭据目录应保持 `0700`，令牌文件为 `0600`。不要复制 OpenClaw、官方 Codex 或其他实例的令牌；刷新中断且旧令牌失效时须重新登录。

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
