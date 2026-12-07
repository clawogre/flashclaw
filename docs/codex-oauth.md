# Codex OAuth（实验性）

按[配置与启动](configuration.md)准备工作区。以运行 FlashClaw 的同一系统账号执行 `flashclaw --workspace /path/to/workspace login`，按终端提示打开 OpenAI 官方设备授权页并输入一次性验证码。如果页面提示设备授权未启用，先在 ChatGPT 的安全设置中检查设备授权。不要把验证码、令牌或真实对话写进日志、Git 或备份；凭据目录应保持 `0700`，令牌文件为 `0600`。不要复制 OpenClaw、官方 Codex 或其他实例的令牌；刷新中断且旧令牌失效时须重新登录。

`login` 读取 `flashclaw.yaml` 中的可选设置 `codex.state_dir`。登录无需 Telegram 配置或提示文件。

Codex OAuth 供应商使用内置端点及 `codex.state_dir` 的登录状态；支持 [本地文件和技能的函数调用](tools.md)。FlashClaw 自己向 ChatGPT Codex 后端发送请求，不运行 OpenClaw 或 Codex 子进程。这里使用的是 Codex OAuth 路线，不是 FlashClaw 获得独立注册资格的 Sign in with ChatGPT；后端兼容性和可用模型不保证。账号实际额度或积分以 ChatGPT 用量页面为准。

## 聊天请求路由

普通 Codex 推理请求在 HTTP 头 `session-id` 和 JSON 字段 `prompt_cache_key` 中使用同一个 FlashClaw 会话 ID。ID 由 `ses_` 和 16 个无填充的 Base64URL 字符组成。Codex 与 Telegram、飞书的 Shell 在首次需要时从同一个 SQLite 会话记录读取或分配 ID。上下文压缩和服务重启后继续使用该 ID，`/new` 清除它并在下次使用时分配新的 ID。旧路由 ID 在首次读取时会被替换，聊天历史保留。没有会话范围或无法解析持久 ID 时，本次推理及其续轮共用一个临时 `ses_` ID。

如果回合已绑定持久会话，但首次解析失败或返回无效 ID，Codex OAuth 仍使用临时 ID 继续回复。该回合不提供 `exec_shell`，即使模型返回了该工具调用或存储随后恢复，命令也不会执行。其他工具照常按权限使用。临时 ID 仅用于 Codex 请求路由。

每个逻辑回合的首个请求省略 `x-codex-turn-state`。收到 HTTP 200 响应并确认其为 SSE 流时，若响应头首次提供非空值，本回合的工具续轮、追加输入和现有重试原样回传该值。检测到外部替换 OAuth 凭据时，即使工作区相同，也会丢弃旧值。当前进程从已知凭据执行刷新时保留该值。压缩和后台摘要独立运行。会话 ID 请求头不进入日志或追踪元数据，开启内容采集时可在原始请求 JSON 中看到 `prompt_cache_key`。

## 原生图像的本地预算估算

Codex OAuth 的聊天请求临时借用以下模型的图像 token 公式。映射精确匹配模型 ID，仅用于本地预算估算。发送给后端的模型 ID 保持原样，OpenAI 兼容端点沿用原有估算规则。

| Codex 请求模型 | 本地估算使用的公式 |
| --- | --- |
| `gpt-6.1-terra` | `gpt-5.6-terra` |
| `gpt-6.1-sol`、`gpt-6-sol` | `gpt-5.6-sol` |
| `gpt-6-luna` | `gpt-5.6-luna` |

2026-12-03，在基于当时 main 的 `17ccb93` 的隔离环境中，对合成样本使用临时固定估算值，经授权的真实 Codex OAuth 请求均返回 HTTP 200 并完成。使用 `gpt-6-luna` 的图像压缩和每日记忆各完成一次，使用 `gpt-6.1-terra`、`gpt-6.1-sol` 和 `gpt-6-sol` 的原生图像聊天均识别出测试颜色。这些结果只确认对应请求接受了图像输入。上表公式仍为临时估算，实际 token 用量和计费未经此验证。
