# 模型内容追踪

FlashClaw 默认关闭内容追踪。在私有工作区的 `flashclaw.yaml` 中配置输出位置。以下示例只写本机临时目录，可用服务日志中的 `turn_id` 找到对应文件。

```yaml
tracing:
  capture_content: true
  outputs: [local]
  capture_raw_bodies: false
```

| 配置 | 输出 |
| --- | --- |
| `capture_content: false`（默认） | 关闭内容采集。 |
| `capture_content: true`，省略 `outputs` | 沿用 Langfuse 输出及启动校验。 |
| `outputs: [local]` | 仅写本地文件。跳过 Langfuse 端点和密钥校验，也不创建上传队列。 |
| `outputs: [langfuse]` | 仅发往 Langfuse。 |
| `outputs: [otlp]` | 用自定义 HTTPS 地址和请求头发送 OTLP/HTTP（gzip protobuf）。 |
| `outputs: [local, otlp]` 或 `[local, langfuse]` | 两处共用回合和请求采集，使用相同的 trace ID、span ID、父 span ID 和尝试序号。 |

开启内容追踪时，空列表或未知的输出名会导致配置错误。获准将对话内容发送到 Langfuse 项目时，可显式配置该输出。含密钥的配置文件应为 `0600`，密钥应只用于该项目。

```yaml
tracing:
  capture_content: true
  outputs: [langfuse]
  capture_raw_bodies: false
  public_key: 'YOUR_LANGFUSE_PUBLIC_KEY'
  secret_key: 'YOUR_LANGFUSE_SECRET_KEY'
  # endpoint: https://traces.example.invalid/api/public/otel/v1/traces
```

省略 `endpoint` 时使用 Langfuse Cloud 日本区域的 `https://jp.cloud.langfuse.com/api/public/otel/v1/traces`。指定自托管地址时填写完整的 HTTPS traces URL。FlashClaw 用 OpenTelemetry Go SDK 经 OTLP/HTTP 发送 gzip 压缩的 Protobuf，以项目密钥做 Basic Auth，并指定 Langfuse v4 摄取头。选用 Langfuse 时，缺少密钥、端点格式有误或无法打开上传队列会在启动阶段返回错误。修改 YAML 后重启 Bot。 [OpenTelemetry 集成](https://langfuse.com/integrations/native/opentelemetry) · [OTLP API 定义](https://github.com/langfuse/langfuse/blob/main/fern/apis/server/definition/opentelemetry.yml)

### 自定义 OTLP/HTTP

```yaml
tracing:
  capture_content: true
  outputs: [otlp]
  endpoint: https://collector.example.invalid/v1/traces
  headers:
    Authorization: 'Bearer EXAMPLE_ONLY'
```

`endpoint` 是完整请求地址，不自动追加路径。`headers` 可省略；配置了任意请求头时，配置文件权限必须是 `0600`。请求头的值按配置发送，不添加认证前缀，不继承 Langfuse 认证或摄取头，也不跟随重定向。传输层设置 Content-Type、Content-Encoding 等协议头。`otlp` 与 `langfuse` 不能同时启用；任一远端都可以和本地输出配合。

通用远端使用 OpenTelemetry GenAI 属性：`gen_ai.operation.name=chat`、提供方、请求模型、已知响应模型，以及供应商报告的输入和输出 Token 数。可识别的模型输入按实际顺序写入 `gen_ai.input.messages`，其中工具调用与结果用相同调用 ID 关联。独立系统指令另记 `gen_ai.system_instructions`，并作为首条系统消息供只展示消息列表的面板使用。工具定义独立写入 `gen_ai.tool.definitions`，不会导致整段历史回退。Responses 输出在同一条助手消息中按顺序保留公开摘要、`tool_call`（调用 ID、名称和参数）、正文和未知项的结构化字段。存在推理项但没有公开摘要时用 `summary_status=not_returned` 标明，不补写内容。中断时保留已收到的部分，结束原因不会标成正常停止。每次实际执行的工具在同一 trace 下有单独的 `execute_tool` span，携带调用 ID、返回结果或失败状态；未执行的请求不会伪造执行 span。出于供应商内容保护而限制采集的后端只记录工具执行元数据。请求已省略的内容不会为了导出而重新采集。每个聊天回合仍是一条独立 trace，根 span 的 `input.value` 和 `output.value` 是本轮消息和最终答复，不含工具过程。根、模型及工具 span 通过原有 trace ID 关联，并用 `session.id` 对同一会话分组；`/new` 后换组。没有后端专用 SDK 或自定义字段映射配置。

`tracing.capture_raw_bodies` 默认关闭，包括升级前已开启内容追踪的部署。常规 Input、Output 和模型用量继续记录。需要保留适用请求和响应的原始正文字节时，将该选项设为 `true`。关闭 `capture_content` 时不会启用追踪。

## 可见内容和关联

- 根回合 span 和每条 Generation 都使用 `langfuse.release` 记录运行中的 FlashClaw 版本（例如 `v26.12.15`，开发构建为 `dev`），并使用 `langfuse.environment` 记录主机名。合法主机名原样保留。大写 ASCII 字母转为小写，其他不允许的字符替换为连字符（例如 `flashclaw.example.com` 变为 `flashclaw-example-com`）。规范化后以 `langfuse` 开头的名称加上 `host-`，最终最多保留 40 个字符。无法获取主机名时使用 `unknown`，不同主机可以共享同一 Environment。 [Langfuse 环境命名规则](https://langfuse.com/docs/observability/features/environments)

- 每个实际模型请求生成一条 Generation。工具续轮、新消息补充、上下文压缩和 Codex 思考摘要参数回退都有各自的尝试序号。手动或自动压缩只请求一次；自动压缩后的正常答复另记一条 Generation。OAuth 登录和刷新交易、Telegram 和飞书 API 传输以及 FlashClaw 进程外运行的 `codex exec`（包括离线调用）均在采集范围之外。
- Langfuse Input 使用实际发出的 JSON，包含系统提示、工作区记忆、历史、图像 data URL、模型设置、工具定义、参数及结果。Langfuse 在接收时将 Input 内嵌的图像转换为媒体引用。开启原始正文采集时，同一条 Generation 的 `raw_request_gzip_base64` 元数据保存完整 POST 正文，先用 gzip 压缩，再用标准 Base64 编码。
- Codex SSE 的 Output 是结构化 Responses JSON。助手文本和函数调用保留在 `output` 中，未包含在完整条目中的已解析增量可出现在 `streamed_parts` 中。其他响应的 Output 保留模型解析器读取的文本，包括 JSON 的原始空白和非 200 正文。其他路径的空响应记录为空字符串。未取得 HTTP 响应时缺少 Output。
- 开启原始正文采集时，同一条 Generation 的 `raw_response_gzip_base64` 以 gzip 和标准 Base64 逐字节保存实际读取的 Codex SSE、无法按 UTF-8 表示的响应以及可能被改写为媒体引用的图像响应。非 UTF-8 响应的 Output 会说明原因，并在原始字段可用时指向该字段。读取失败或解析器在确认读完正文之前返回时，Generation 附带 `output_loss`（`read_error` 或 `body_not_fully_read`）。SSE 在终止事件后仍可能有未读取的字节，追踪沿用模型解析器的退出时机。
- GitHub Copilot 推理沿用追踪的启用设置。请求正文超过采集大小上限时省略 Input 和原始请求正文，并标记 `input_loss=size_limit`。无法确认正文可安全采集时标记 `input_loss=credential_safety`。Output 仅在能安全采集时保存经过验证且有大小上限的回复文本预览。原始 SSE 始终省略并标记 `output_loss=untrusted_sse_wire`，上游 HTTP 错误正文也会省略。
- 每次尝试记录模型、实际发送的设置、上游 token 用量、HTTP 状态、失败阶段和耗时。缓存和推理 token 采用互斥的用量计数。超时和取消使用固定的 `timeout` 和 `canceled` 标记。Codex SSE 还记录首个数据事件的延迟及生成内容开始的时间。
- 启用追踪时，每次创建回合根 span，服务日志立即写一条 INFO `Turn trace started`。按 `turn_id` 查这条日志，即可复制同一行的 `trace_id` 到追踪面板查询。它表示 ID 已分配，不表示远端已收到；同一回合的模型请求和工具执行不重复记录。
- 同一轮的 Generation 共享父 span 和 `turn_id`。回合上的 `history.begin`、`history.add_inputs` 和 `history.finish` 分别记录首条输入、每批补充和正式答案的写入结果。`history.tool_round` 和 `history.tool_result` 记录工具批次和单个结果的写入状态。`history.compaction` 和 `history.reset` 记录上下文操作结果。这些事件的属性只含固定的结果值。使用同一个 `turn_id` 可以在 Telegram 日志中查找进度和最终消息的送达结果。

- 飞书私聊和授权群聊各自开启独立的 `feishu.turn` 根 span，使用固定 Trace Name 和随机 `turn_id`。飞书沿用现有后端的 Input、Output 和原始正文采集规则。飞书事件及消息投递本身不属于模型采集范围。失败时可用编号关联飞书日志、可送达的提示及启用时的追踪。 [飞书回合追踪与故障提示](feishu.md#回合追踪与故障提示153)

- Langfuse 的 Trace Name 在 Telegram 群里显示群名，在私聊显示个人显示名，不加操作名；Span、Generation 的名称和 `turn_id` 不变。群名按聊天保存在本地 SQLite，各个话题共用；重启后定时器等自动回合沿用上次记录的名字。收到新群名只影响后续 trace。没有已知群名时，首次需要才调用一次 `getChat`；查不到就沿用该操作的固定名称，等后续消息提供群名。私聊没有可用的显示名时也沿用固定名称。仅本地输出或关闭追踪时，不采集这些名字，也不会为命名调用 Telegram。

- 后台工作区记忆请求使用 `model.memory.day`、`model.memory.week` 和 `model.memory.month` Generation，分别对应每日提取、每日笔记汇总至周记和每周笔记汇总至月记。它们使用模型后端现有的 `openai.summarize` 或 `codex.summarize` trace 名称。普通聊天注入的工作区记忆也随实际 POST 正文采集。

将元数据字段值保存为纯文本后，先解码 Base64，再解压 gzip，可逐字节还原正文。

```sh
base64 -d < raw_request_gzip_base64.txt | gzip -dc > request.json
base64 -d < raw_response_gzip_base64.txt | gzip -dc > response.bin
```

## 本地文件

服务就绪后，日志中的 `Local model trace directory` 给出实际实例目录。路径为 `<os.TempDir()>/flashclaw-traces/<实例标识>/<YYYY-MM-DD>/<turn_id>.<trace_id>.jsonl`。实例标识取进程启动时的主机本地时间，格式为 `YYMMDD_HHMMSS_ffffff`（末尾固定六位微秒）。运行中的进程跨日继续使用同一个实例目录；重启后使用新的启动时间。旧文件和旧的哈希目录保留原位，不迁移、不清理。查找日志中 `turn_id=trn_example` 的文件时，可将示例中的目录替换成启动日志记录的实际路径。

```sh
find '/tmp/flashclaw-traces/<实例标识>' -type f -name 'trn_example.*.jsonl'
```

日期取回合开始时的主机本地日期，跨午夜继续追加到原文件。每行的 `at` 使用带时区偏移的 RFC 3339 时间。每条记录包含版本 `v`、`turn_id`、`trace_id` 和 `span_id`。本地文件有三种记录。

| 记录 | 内容 |
| --- | --- |
| `turn.start` | 开始时写入根 span 和固定回合类型。 |
| `generation.end` | 发起的每一次推理完成后写入，包括 HTTP 失败、网络失败、重试和工具续轮。有数据时记录父 span、尝试序号、后端、模型、耗时、HTTP 状态、用量、输入输出和固定错误标记。请求前被拒绝的尝试仍可出现在 Langfuse，因此本地尝试序号可能有间隔。 |
| `turn.end` | 记录根 span、总耗时、最终状态及可用的历史写入状态。每个历史操作保留最近一次状态，例如 `history.tool_result` 中的 `saved` 或 `failed`。 |

模型采集允许的 JSON 对象和数组直接写入本地 JSONL，其余 UTF-8 正文写为字符串。未取得响应时省略 `output`。`input_loss` 和 `output_loss` 说明内容为何缺失或不完整。采集字段超限时仍可保留该次请求的诊断行，正文按采集限制省略。开启 `capture_raw_bodies` 后，本地原始字段使用与 Langfuse 相同的编码、字段限额及后端限制。Gemini 仍省略带不透明状态的请求和响应正文。GitHub Copilot 仍仅保留通过安全检查的请求和允许的响应预览。

工具调用从对应请求的 `output` 查看。工具结果只有在发送给模型时才会出现在后续请求的 `input`。终止回合的工具结果不会额外写入文件，`history.tool_result` 仅表示历史写入状态。

后台写入器在回合开始时创建文件，随后按事件追加。进程异常退出后，已写完的行可逐行读取。最后一行可能不完整，缺少 `turn.end` 表示没有记录到结束。正常退出时在追踪关闭期限内尝试排空队列。

## 访问与保留

启用内容追踪后，常规 Input 和 Output 仍可能包含完整的请求或响应文本。正文可能包含用户上传的图片、工作区记忆、工具读取的文件或出现在正文中的凭据。HTTP 头、认证选项、账户配置和 OAuth 交易均在采集范围之外。Telegram 与本地运行的最终错误也可能包含正文中的凭据，且独立于内容追踪开关。 [Telegram 系统错误](configuration.md#telegram-系统错误)

本地目录权限为 `0700`，文件权限为 `0600`，由运行服务的账号拥有。临时路径拒绝符号链接和不受信任的目录。若系统默认临时路径包含符号链接，可将 `TMPDIR` 设为可信目录的实际路径。多个服务账号应各自使用可信的 `TMPDIR`，避免争用同一个私有 `flashclaw-traces` 目录。本地文件可能含对话、记忆、工具结果和正文中的凭据，应按敏感数据处理。

本地输出没有自动清理或磁盘总量上限。临时目录可能由宿主机定期清理。需自行清理时，应先停用写入同一实例目录的所有进程。异常退出留下的文件与仍在写入的文件都可能缺少 `turn.end`。没有跨进程的写入协调和容量核算，仅依靠文件时间或结束行无法安全保证总容量上限。

拥有 Langfuse 项目访问权限的人员可按其权限查看追踪。追踪包含的对话、文件内容、命令结果、群名和个人显示名可能含有真实凭据。仅对获准采集的数据启用，并用访问受限的项目与最小必要权限。为项目设置实际删除数据的保留期，确认当前方案支持相应设置，避免复制到保留策略不同的数据集或导出位置。关闭采集只影响后续请求。 [项目权限](https://langfuse.com/docs/administration/rbac) · [数据保留](https://langfuse.com/docs/administration/data-retention)

## 限额和故障

本地输出使用独立的 32 条事件内存队列。启动时目录初始化失败会告警并停用本次进程的本地写入。初始化成功后，如果宿主机删除了实例目录或其私有父目录，后台写入器会在新回合开始时重新验证临时路径，并在启动日志记录的原位置补建缺失的私有目录。回合开始后只向现有文件追加。删除造成的记录丢失不会补写。运行期间打开目录失败时，当次回合停止写入，后续回合仍可尝试。队列满或写文件失败时，受影响回合停止接收或写入后续事件，仍在磁盘上的已写入行可继续读取。告警包含目录、文件路径或 trace ID 以便定位，不记录正文。正常聊天和 Langfuse 仍可继续，Langfuse 上传失败也不影响本地写入。已写完的行交给操作系统缓存，每行不单独同步到磁盘。

远端追踪先进入容量为 32 的内存队列，再由后台写入容量为 128 条的磁盘 FIFO。每条记录是一个已经编码的 OTLP envelope。所有远端共用 `<data-dir>/queue/trace-export/`，主队列基名 `trace-export`，重试队列基名 `trace-export-retry`，数据段分别为 1 GiB、16 MiB，优先读重试队列。切换远端后，积压按原编码发往当前配置的远端，不转码，不要求排空。新版不读取、迁移或删除旧的 `langfuse-observations` 队列。目录权限 `0700`，文件权限 `0600`，同一数据目录只交给一个服务进程。

每个内容字段分别限制为 1 MiB，按实际送出的 Input JSON、结构化 Output、Output JSON 字符串包装的大小计算。启用原始正文采集时，原始 SSE 正文和 gzip 后的 Base64 字段也适用各自的 1 MiB 限制。单条未压缩 OTLP envelope 最多 3 MiB。字段超限或服务端拒绝过大的请求时，整条 observation 会丢弃并记录 Error。上传端检查标准 OTLP 回执，也能解开外层 JSON 字符串包装的 protobuf 回执。HTTP 2xx 本身不代表明确拒收的数据已被接受。遇到其他传输故障（包括 OTLP 部分成功但拒收 span），后台按优先队列重试同一条记录，每条最多重试五分钟。重启后，磁盘上的重试记录获得新的重试窗口。队列满、无法写入或重试耗尽会记录 Error。追踪导出日志只包含固定诊断或状态，不记录导出的 HTTP 正文或认证数据。
