# 模型内容追踪

FlashClaw 默认关闭内容追踪。获准将对话内容发送到指定 Langfuse 项目的测试环境，可以在私有工作区的 `flashclaw.yaml` 加入下列设置。配置文件应为 `0600`，密钥应只用于该项目。生产启用须另行审批。

```yaml
tracing:
  capture_content: true
  public_key: 'YOUR_LANGFUSE_PUBLIC_KEY'
  secret_key: 'YOUR_LANGFUSE_SECRET_KEY'
  # endpoint: https://traces.example.invalid/api/public/otel/v1/traces
  # archive_dir: /absolute/private/trace-archive
```

省略 `endpoint` 时使用 Langfuse Cloud 日本区域的 `https://jp.cloud.langfuse.com/api/public/otel/v1/traces`。指定自托管地址时填写完整的 HTTPS traces URL。FlashClaw 用 OpenTelemetry Go SDK 经 OTLP/HTTP 发送 gzip 压缩的 Protobuf，以项目密钥做 Basic Auth，并指定 Langfuse v4 摄取头。启用时缺少密钥或端点格式有误会在启动阶段返回配置错误。修改 YAML 后重启 Bot，或重新运行 `flashclaw ask`。 [OpenTelemetry 集成](https://langfuse.com/integrations/native/opentelemetry) · [OTLP API 定义](https://github.com/langfuse/langfuse/blob/main/fern/apis/server/definition/opentelemetry.yml)

## 可见内容和关联

- 每个实际模型请求生成一条 Generation。工具续轮、新消息补充、上下文压缩和 Codex 思考摘要参数回退都有各自的尝试序号。手动或自动压缩只请求一次；自动压缩后的正常答复另记一条 Generation。OAuth 登录和刷新交易、Telegram API 传输以及 FlashClaw 进程外运行的 `codex exec`（包括离线调用）均在采集范围之外。
- Generation 输入来自实际发送的 JSON，包括系统提示、原始与压缩后历史、模型选项、实际工具定义、调用参数和结果。输出保留可解析的回复、工具调用、上游返回的思考摘要及其他可见 JSON 字段。记录请求或上游返回的模型名、实际发送的选项和上游报告的用量。缓存和推理 token 采用互斥的用量计数。 [字段映射](https://langfuse.com/integrations/native/opentelemetry#attribute-mapping) · [用量规则](https://langfuse.com/docs/observability/features/token-and-cost-tracking)
- 每次尝试记录 HTTP 状态、失败阶段和从发出请求到完成解析的耗时。超时和取消使用固定的 `timeout` 和 `canceled` 标记。Codex SSE 还记录首个数据事件的延迟及首个生成内容的时间。即使 HTTP 为 200，流截断、流内报错或响应未完成也会标记为失败，保留已解析的部分输出。SSE 输出以终止响应为主，缺失的文字、工具参数或摘要使用已拼接的片段补充。OpenAI-compatible 的非 200 响应最多额外读取 250 毫秒，保留通过校验和脱敏的 JSON。
- 同一轮的 Generation 共享父 span 和 `turn_id`。回合上的 `history.begin`、`history.add_inputs` 和 `history.finish` 分别记录首条输入、每批补充和正式答案的写入结果。`history.tool_round` 和 `history.tool_result` 记录工具批次和单个结果的写入状态。`history.compaction` 和 `history.reset` 记录上下文操作结果。这些事件的属性只含固定的结果值。使用同一个 `turn_id` 可以在 Telegram 日志中查找进度和最终消息的送达结果。

- Langfuse 的 Trace Name 在 Telegram 群里显示群名，在私聊显示个人显示名，不加操作名；Span、Generation 的名称和 `turn_id` 不变。群名按聊天保存在本地 SQLite，各个话题共用；重启后定时器等自动回合沿用上次记录的名字。收到新群名只影响后续 trace。没有已知群名时，首次需要才调用一次 `getChat`；查不到就沿用该操作的固定名称，等后续消息提供群名。私聊没有可用的显示名时也沿用固定名称。关闭追踪时不采集这些名字，也不会为命名调用 Telegram。

- 后台工作区记忆请求使用 `model.memory.day`、`model.memory.week` 和 `model.memory.month` Generation，分别对应每日提取、每日笔记汇总至周记和每周笔记汇总至月记。它们使用模型后端现有的 `openai.summarize` 或 `codex.summarize` trace 名称。普通聊天注入工作区记忆时，仍省略该请求的追踪输入。含图像的模型请求只记录 Generation 元数据，输入和输出（含错误响应）均不采集或归档。

## 访问与保留

启用追踪后，对话原文以及每日、每周和每月记忆内容可能随追踪数据传出本机。已启用追踪的部署在升级后也会自动采集后台记忆请求；升级前须确认获准传输这些内容。后台记忆沿用相同的脱敏、限额和本地归档规则。脱敏不等于匿名化。

追踪内容可能包含对话、文件内容、命令结果、群名和个人显示名等受限数据。仅对获准采集的数据启用，并用访问受限的项目与最小必要权限。为项目设置实际删除数据的保留期，确认当前方案支持相应设置，避免复制到保留策略不同的数据集或导出位置。关闭采集只影响后续请求。 [项目权限](https://langfuse.com/docs/administration/rbac) · [数据保留](https://langfuse.com/docs/administration/data-retention)

传输头部和账户标识不会从 HTTP 传输复制到 span。记录前会移除凭据字段和 Codex 的加密推理内容，并遮蔽正文里的已知凭据和常见凭据格式，包括工具参数里的序列化 JSON 和拼接后的 SSE 片段。任意格式的未知凭据和其他受限信息仍可能出现在内容中。请先确认允许传输的内容范围。

## 限额和故障

启用后全量记录，无采样。导出在独立队列中进行，队列最多容纳 32 条已完成的 span，每批最多 8 条，压缩前上限 3 MiB。每批最多等待 2 秒，结束进程时最多等 4 秒排空队列。队列满时丢弃新 span，导出失败时继续处理 Bot 和 CLI 请求。

每个输入、输出内联到 Langfuse 的上限为 1 MiB。要保留超大载荷，须预先创建一个归服务账号所有的独立 `0700` 本地目录，并将其绝对路径填入 `tracing.archive_dir`。该目录须与服务工作区分离，路径不能经过符号链接。启用本地归档时，单侧载荷原始及脱敏后的上限均为 4 MiB。归档最多占用 64 MiB 或 128 个文件，待归档数据额外占用的队列内存最多为 32 MiB。启动、归档和运行中的定期清理会删除超过 7 天的文件。目录容量用完时保留尚未过期的文件。

后台写入脱敏 JSON，文件权限为 `0600`，关闭后原子重命名。Generation 的 `input_archive_ref` 或 `output_archive_ref` 记录 trace ID、span ID 和方向组成的相对文件名，对应的 `_archive_sha256` 可校验内容。只有有权访问归档目录的操作者才能读取文件。文件仍可能包含受限内容，服务账号及以其权限运行的工具也须受同样的访问约束。导出失败时，已写入的文件继续遵守本地保留期。

目录未配置或无效、超出限额、数据无法安全解析以及部分流内容丢失时，span 会带有 `input_loss` 或 `output_loss`。上游模型解析的大小限制仍然适用。stderr 的 `Model trace data loss` 日志记录丢弃的 span、失败批次所含 span 和不完整载荷的累计计数。远端部分拒收时，失败计数涵盖整个批次，不等于远端实际丢失数量。该限频告警在发生过导出失败后，还包含最近一个失败批次的 `last_export_failure`（`timeout`、`canceled`、`network_error`、`http_error` 或 `unknown`）；对于 `http_error`，另有 `last_export_http_status`。最近一次失败原因不代表全部累计批次；不记录请求 URL、认证头、响应正文或原始异常。
