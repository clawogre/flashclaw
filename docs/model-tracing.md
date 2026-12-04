# 模型内容追踪

FlashClaw 默认关闭内容追踪。获准将对话内容发送到指定 Langfuse 项目的测试环境，可以在私有工作区的 `flashclaw.yaml` 加入下列设置。配置文件应为 `0600`，密钥应只用于该项目。生产启用须另行审批。

```yaml
tracing:
  capture_content: true
  capture_raw_bodies: false
  public_key: 'YOUR_LANGFUSE_PUBLIC_KEY'
  secret_key: 'YOUR_LANGFUSE_SECRET_KEY'
  # endpoint: https://traces.example.invalid/api/public/otel/v1/traces
```

省略 `endpoint` 时使用 Langfuse Cloud 日本区域的 `https://jp.cloud.langfuse.com/api/public/otel/v1/traces`。指定自托管地址时填写完整的 HTTPS traces URL。FlashClaw 用 OpenTelemetry Go SDK 经 OTLP/HTTP 发送 gzip 压缩的 Protobuf，以项目密钥做 Basic Auth，并指定 Langfuse v4 摄取头。启用时缺少密钥或端点格式有误会在启动阶段返回配置错误。修改 YAML 后重启 Bot。 [OpenTelemetry 集成](https://langfuse.com/integrations/native/opentelemetry) · [OTLP API 定义](https://github.com/langfuse/langfuse/blob/main/fern/apis/server/definition/opentelemetry.yml)

`tracing.capture_raw_bodies` 默认关闭，包括升级前已开启内容追踪的部署。常规 Input、Output 和模型用量继续记录。需要保留适用请求和响应的原始正文字节时，将该选项设为 `true`。关闭 `capture_content` 时不会启用追踪。

## 可见内容和关联

- 根回合 span 和每条 Generation 都使用 `langfuse.release` 记录运行中的 FlashClaw 版本（例如 `v26.12.15`，开发构建为 `dev`），并使用 `langfuse.environment` 记录主机名。合法主机名原样保留。大写 ASCII 字母转为小写，其他不允许的字符替换为连字符（例如 `flashclaw.example.com` 变为 `flashclaw-example-com`）。规范化后以 `langfuse` 开头的名称加上 `host-`，最终最多保留 40 个字符。无法获取主机名时使用 `unknown`，不同主机可以共享同一 Environment。 [Langfuse 环境命名规则](https://langfuse.com/docs/observability/features/environments)

- 每个实际模型请求生成一条 Generation。工具续轮、新消息补充、上下文压缩和 Codex 思考摘要参数回退都有各自的尝试序号。手动或自动压缩只请求一次；自动压缩后的正常答复另记一条 Generation。OAuth 登录和刷新交易、Telegram 和飞书 API 传输以及 FlashClaw 进程外运行的 `codex exec`（包括离线调用）均在采集范围之外。
- Langfuse Input 使用实际发出的 JSON，包含系统提示、工作区记忆、历史、图像 data URL、模型设置、工具定义、参数及结果。Langfuse 在接收时将 Input 内嵌的图像转换为媒体引用。开启原始正文采集时，同一条 Generation 的 `raw_request_gzip_base64` 元数据保存完整 POST 正文，先用 gzip 压缩，再用标准 Base64 编码。
- Codex SSE 的 Output 是结构化 Responses JSON。助手文本和函数调用保留在 `output` 中，未包含在完整条目中的已解析增量可出现在 `streamed_parts` 中。其他响应的 Output 保留模型解析器读取的文本，包括 JSON 的原始空白和非 200 正文。其他路径的空响应记录为空字符串。未取得 HTTP 响应时缺少 Output。
- 开启原始正文采集时，同一条 Generation 的 `raw_response_gzip_base64` 以 gzip 和标准 Base64 逐字节保存实际读取的 Codex SSE、无法按 UTF-8 表示的响应以及可能被改写为媒体引用的图像响应。非 UTF-8 响应的 Output 会说明原因，并在原始字段可用时指向该字段。读取失败或解析器在确认读完正文之前返回时，Generation 附带 `output_loss`（`read_error` 或 `body_not_fully_read`）。SSE 在终止事件后仍可能有未读取的字节，追踪沿用模型解析器的退出时机。
- GitHub Copilot 推理沿用追踪的启用设置。请求正文超过采集大小上限时省略 Input 和原始请求正文，并标记 `input_loss=size_limit`。无法确认正文可安全采集时标记 `input_loss=credential_safety`。Output 仅在能安全采集时保存经过验证且有大小上限的回复文本预览。原始 SSE 始终省略并标记 `output_loss=untrusted_sse_wire`，上游 HTTP 错误正文也会省略。
- 每次尝试记录模型、实际发送的设置、上游 token 用量、HTTP 状态、失败阶段和耗时。缓存和推理 token 采用互斥的用量计数。超时和取消使用固定的 `timeout` 和 `canceled` 标记。Codex SSE 还记录首个数据事件的延迟及生成内容开始的时间。
- 同一轮的 Generation 共享父 span 和 `turn_id`。回合上的 `history.begin`、`history.add_inputs` 和 `history.finish` 分别记录首条输入、每批补充和正式答案的写入结果。`history.tool_round` 和 `history.tool_result` 记录工具批次和单个结果的写入状态。`history.compaction` 和 `history.reset` 记录上下文操作结果。这些事件的属性只含固定的结果值。使用同一个 `turn_id` 可以在 Telegram 日志中查找进度和最终消息的送达结果。

- 飞书私聊和授权群聊各自开启独立的 `feishu.turn` 根 span，使用固定 Trace Name 和随机 `turn_id`。飞书沿用现有后端的 Input、Output 和原始正文采集规则。飞书事件及消息投递本身不属于模型采集范围。失败时可用编号关联飞书日志、可送达的提示及启用时的追踪。 [飞书回合追踪与故障提示](feishu.md#回合追踪与故障提示153)

- Langfuse 的 Trace Name 在 Telegram 群里显示群名，在私聊显示个人显示名，不加操作名；Span、Generation 的名称和 `turn_id` 不变。群名按聊天保存在本地 SQLite，各个话题共用；重启后定时器等自动回合沿用上次记录的名字。收到新群名只影响后续 trace。没有已知群名时，首次需要才调用一次 `getChat`；查不到就沿用该操作的固定名称，等后续消息提供群名。私聊没有可用的显示名时也沿用固定名称。关闭追踪时不采集这些名字，也不会为命名调用 Telegram。

- 后台工作区记忆请求使用 `model.memory.day`、`model.memory.week` 和 `model.memory.month` Generation，分别对应每日提取、每日笔记汇总至周记和每周笔记汇总至月记。它们使用模型后端现有的 `openai.summarize` 或 `codex.summarize` trace 名称。普通聊天注入的工作区记忆也随实际 POST 正文采集。

将元数据字段值保存为纯文本后，先解码 Base64，再解压 gzip，可逐字节还原正文。

```sh
base64 -d < raw_request_gzip_base64.txt | gzip -dc > request.json
base64 -d < raw_response_gzip_base64.txt | gzip -dc > response.bin
```

## 访问与保留

启用内容追踪后，常规 Input 和 Output 仍可能包含完整的请求或响应文本。正文可能包含用户上传的图片、工作区记忆、工具读取的文件或出现在正文中的凭据。HTTP 头、认证选项、账户配置和 OAuth 交易均在采集范围之外。Telegram 与本地运行的最终错误也可能包含正文中的凭据，且独立于内容追踪开关。 [Telegram 系统错误](configuration.md#telegram-系统错误)

拥有 Langfuse 项目访问权限的人员可按其权限查看追踪。追踪包含的对话、文件内容、命令结果、群名和个人显示名可能含有真实凭据。仅对获准采集的数据启用，并用访问受限的项目与最小必要权限。为项目设置实际删除数据的保留期，确认当前方案支持相应设置，避免复制到保留策略不同的数据集或导出位置。关闭采集只影响后续请求。 [项目权限](https://langfuse.com/docs/administration/rbac) · [数据保留](https://langfuse.com/docs/administration/data-retention)

## 限额和故障

已完成的 observation 先进入容量为 32 的内存队列，由后台写入容量为 128 条的磁盘 FIFO。单条记录对应一个 OTLP envelope，保留原始 trace ID、span ID 和父子关系。主队列和重试队列共享 `<data-dir>/queue/langfuse-observations/`，未指定 `--data-dir` 时共享 `workspace/data/queue/langfuse-observations/`。主队列文件基名为 `langfuse-observations`，重试队列文件基名为 `langfuse-observations-retry`，数据段分别为 1 GiB、16 MiB，优先读取重试队列。目录权限为 `0700`，文件权限为 `0600`。队列无进程间锁，部署时同一组队列只交给一个服务进程。两种布局在原数据目录升级时都保留主队列的数据和读取进度。共享目录内没有重试文件时，重试队列从空队列开始，之后重启会继续读取积压。旧的独立 `queue/langfuse-observations-retry/` 目录留在原处，服务不会访问、迁移或清理它。更早的 `.flashclaw-langfuse/` 也留在原处。已发送记录所在的数据段可能保留到队列轮换。队列文件包含采集到的对话内容，也可能包含已启用的原始正文元数据，应按受限数据管理。重启时待发记录使用当前配置的 Langfuse 项目。

每个内容字段分别限制为 1 MiB，按实际送出的 Input JSON、结构化 Output、Output JSON 字符串包装的大小计算。启用原始正文采集时，原始 SSE 正文和 gzip 后的 Base64 字段也适用各自的 1 MiB 限制。单条未压缩 OTLP envelope 最多 3 MiB。字段超限或服务端拒绝过大的请求时，整条 observation 会丢弃并记录 Error。遇到其他传输故障（包括 OTLP 部分成功但拒收 span），后台按优先队列重试同一条记录，每条最多重试五分钟。重启后，磁盘上的重试记录获得新的重试窗口。队列满、无法写入或重试耗尽会记录 Error。追踪导出日志只包含固定诊断或状态，不记录导出的 HTTP 正文或认证数据。
