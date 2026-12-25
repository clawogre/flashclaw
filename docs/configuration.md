# 配置与启动

## 工作区

默认将进程当前目录作为工作区；可用 `--workspace DIR` 指定其他目录，如 `flashclaw --workspace /path/to/workspace`。使用 `login` 时，参数必须放在子命令前。旧 `--config` 已移除，没有别名。

从[示例工作区](../examples/workspace/)复制模板。把正式 `flashclaw.yaml` 放在数据目录（默认 `/root/flashclaw/data/`，可用 `--data-dir` 覆盖）。服务和 `login` 只从有效数据目录读取配置，不回退到工作区；帮助和版本命令不读取配置。未知字段、重复字段、多文档或解析失败会阻止启动。不读取 `FLASHCLAW_*` 环境变量，也不对 YAML 做环境变量插值。

Bot 启动时读取一次 `prompts/DEFAULT.md` 作为系统提示。文件须为非空白的 UTF-8 文本，大小上限为 64 KiB。Bot 原样保留用户提示，在其后依次追加内置的共用说明模板 `FLASHCLAW.md.tmpl`（有私有数据目录或匹配版本的安装源码时在其中补充路径说明）和对应渠道的补充说明（`FLASHCLAW_TELEGRAM.md` 或 `FLASHCLAW_FEISHU.md`）。现有工作区可直接使用。Bot 会追加记忆使用说明。`login` 只读取 YAML。[技能工具](tools.md)只从工作区的 `skills/` 发现和读取技能，不会自动执行脚本；`data/skills/<技能名>/` 用于技能运行数据。`memory/MEMORY.md` 用于长期保存[工作区记忆](workspace-memory.md)。

相对路径以工作区为基准，工作区内外的文件访问均由服务账号的系统权限决定。账号有权限时也可编辑配置、提示和技能文件。配置和提示的改动在下次启动时加载。[文件读写示例](tools.md#文件读写)

配置 YAML 无效时，服务启动和 RPM／DEB 升级预检会报告实际读取的文件、错误类别及可确定的位置。语法错误给出解析器报告的附近行号；未知字段会提示所在配置段；如果在顶层，先核对拼写和当前版本是否支持该字段。诊断不回显未知键名、配置值或原始解析错误。

## 供应商与模型

`providers` 以稳定 ID 定义连接和目录。每个供应商填写 `backend`。OpenAI-compatible 供应商还需填写 HTTPS `base_url` 和 `api_key`，程序在根路径下追加 `/chat/completions`。同一个后端类型可以使用不同供应商 ID 指向不同服务。Codex OAuth 供应商使用内置端点和现有 `codex.state_dir` 登录状态。

`model.ref` 以及可选的 `summary_model.ref`、`memory_model.ref` 填写 `供应商ID/模型ID`。模型 ID 中的斜线属于原模型 ID。引用和话题固定选择都依赖供应商 ID，请在升级和换端点时有意保留或改名。旧内嵌格式须在升级前[手动迁移](model-provider-migration.md)。

```yaml
providers:
  chatgpt:
    backend: codex-oauth
    models: [gpt-6.2-sol]
  compatible:
    backend: openai-compatible
    base_url: https://models.example.invalid/v1
    api_key: 'YOUR_MODEL_API_KEY'
    models: [example-chat]
  ark:
    backend: ark-agent-plan
    api_key: 'YOUR_AGENT_PLAN_API_KEY'
    models: [your-plan-model-id]  # 替换为套餐可用的模型 ID
    # 以下两项成对选填，用于自动发现模型和查询用量
    # access_key_id: 'YOUR_IAM_ACCESS_KEY_ID'
    # secret_access_key: 'YOUR_IAM_SECRET_ACCESS_KEY'

  studio:
    backend: google-gemini
    api_key: 'YOUR_GEMINI_API_KEY'
    # models 可选，例如 [gemini-3-flash-preview]

model:
  ref: chatgpt/gpt-6.2-sol
  reasoning_effort: high
summary_model:
  ref: chatgpt/gpt-6.2-sol
  reasoning_effort: low
```

OpenAI-compatible 的目录使用手填 `models`。Codex OAuth 可以省略 `models`，或用手填项补充自动发现结果。两者按模型 ID 取并集。目录读取只请求模型目录，不按模型名称、用途或对话能力过滤或标注条目。发现失败时会显示手填项，并补充同一进程内上次成功发现的条目，沿用上次发现结果的条目标为「非最新」。

Ark Agent Plan 个人版只需套餐 `api_key` 即可推理。端点固定为 `https://ark.cn-beijing.volces.com/api/plan/v3`，不能配置 `base_url`；配置文件权限仍须为 `0600`。不填 IAM AK/SK 时，`/models` 只列出手填的 `models`，`/providers` 不查询订阅和用量。需要管理功能时，同时填写 `access_key_id` 和 `secret_access_key`；只填一项会报配置错误。IAM AK/SK 仅用于北京管理端点，自动发现的模型与手填项按 ID 去重，管理接口暂时失败不影响已配置的推理连接。

GitHub Copilot 供应商填写 `backend: github-copilot`，通过 CLI 对该供应商完成设备码登录。模型目录与配额来自当前登录账号。见 [GitHub Copilot 配置与登录](github-copilot.md)。

Google Gemini 供应商填写 `backend: google-gemini` 和 AI Studio 签发的 `api_key`，配置文件权限须为 `0600`。后端固定使用 Gemini Developer API，密钥随 `x-goog-api-key` 请求头发送，无需 Vertex AI、ADC、项目或区域配置。

Gemini 目录分页列出模型 ID，包括图像生成、音频、嵌入等专用模型。可选的手填 `models` 与发现结果合并去重，`models/` 前缀会去除。若发现失败，菜单仍显示可用的手填项和上次成功发现的条目，并提示发现失败。使用 `studio/模型ID` 可显式配置全局对话或摘要模型。

Gemini 使用流式推理、原生图片和现有工具权限。同一轮工具续接按原顺序重放服务返回的签名部件。新轮次沿用可见对话与工具结果记录，已保存的工具轮以历史文本提供给 Gemini。签名仅在当前轮的 Gemini 推理过程中保留。Gemini 原生图片请求同时受配置的字节限制与后端 20,000,000 字节上限约束。

### X Proxy

`x-proxy` 通过本机 HTTP API 提供流式对话、函数工具、图片输入和摘要。省略 `base_url` 时使用 `http://127.0.0.1:8321/v1`。自定义地址必须使用数字环回 IP（例如 `127.0.0.1` 或 `[::1]`），可指定端口，路径须为 `/v1` 或 `/v1/`。连接无需凭据，不使用环境代理或跟随重定向。

```yaml
providers:
  local:
    backend: x-proxy
    models: ["Example-Model[Chat]"]
model:
  ref: "local/Example-Model[Chat]"
```

将示例模型 ID 换成服务提供的原始 ID，保留其大小写和括号。启动时不访问服务。Telegram 与飞书的 `/models` 菜单按需读取 `GET /v1/models`，并沿用手填目录和上次成功发现结果的回退规则。推理使用 `POST /v1/responses` 并要求流以 `response.completed` 确认完成。也可用同一供应商配置独立的 `summary_model`。

在 Telegram 或飞书的 `/providers` 中点选该供应商，会按需读取 `GET /v1/usage`。账号额度按额度池显示，共享池只列一次；代理已观测到的模型额度拒绝会另行提示，即使缓存仍显示有剩余。本次代理进程的请求数、错误数和 Token 与账号额度分开显示，代理重启后重新统计。FlashClaw 不轮询或保存用量。

### A-Proxy

`a-proxy` 使用同机的 Responses API。必须设置数字环回地址的 `base_url`（HTTP，路径 `/v1` 或 `/v1/`）。如果设置 `api_key`，目录和推理请求会发送 Bearer 凭据。连接不走环境代理，也不跟随重定向。下面是合成示例：

```yaml
providers:
  local-responses:
    backend: a-proxy
    base_url: http://127.0.0.1:19000/v1
    api_key: "example-only"
model:
  ref: local-responses/example-model
```

`/models` 按需发现模型，模型 ID 保留原样；发现失败可使用手填目录或上次成功结果。`/providers` 从当天的本机快照分别显示模型负载和当月用量。文件互不依赖，时间为各自文件的修改时间；末行不可用时，只在文件尾部 512 KiB 内找上一条有效记录；找不到就显示不可用，不读取前一天的文件。FlashClaw 不负责采集或写入这些文件。每个实例使用一套快照。

## 模型思考等级

`model`、`summary_model`、`memory_model` 的 `reasoning_effort` 不填或写 `default` 都不发送档位字段，其余手填值按原样使用，不访问目录校验，也不会因档位未知而退出或降级。Codex OAuth、X-Proxy、A-Proxy 和方舟套餐发送 `reasoning.effort`；OpenAI-compatible 仍发送 `reasoning_effort`。Gemini 发送 `generationConfig.thinkingConfig.thinkingLevel`；Copilot 的 Responses 和 Messages 请求分别发送 `reasoning.effort` 和 `output_config.effort`。

```yaml
model:
  ref: team-ark-plan/deepseek-v4.1-flash-1214
  reasoning_effort: high
reasoning_efforts:
  deepseek-v4.1-flash-1214: [low, high, max]
```

`reasoning_efforts` 只提供菜单候选，不是手填参数白名单。键用小写模型名，去掉末尾的 `[上下文规格]`；实际请求仍用供应商原始 ID。接口返回的列表优先（空列表也算明确答复）；缺字段才查共享映射，目录请求失败则只提供 `default`，保留手填和缓存的模型列表，不改已保存的选择。目录只决定菜单候选。会话保存的档位即使不再列出，也照常发送，由上游决定是否接受。档位列表的 ✓ 只标记当前会话手动固定的模型和档位；跟随全局时不打勾。菜单始终提供 `default`，不提供 `none`、`minimal`、`persistent`；`ark-code-latest` 只提供 `default`。

## 摘要模型与工作区记忆

三个配置块使用相同的字段。每项任务使用第一个已配置的模型，整份采用其模型 ID、思考档位及图像参数，不逐字段继承：

| 用途 | 选择顺序 |
|---|---|
| 对话 | 当前会话固定选择，否则 `model` |
| 手动 `/compact`、自动上下文压缩 | `summary_model` → `model` |
| 后台记忆提取（含图片） | `memory_model` → `summary_model` → `model` |

省略 `memory_model` 的旧配置无需改动。话题内 `/models` 只改变对话。上面的顺序仅用于配置缺省；模型调用失败不会改向另一个端点。为压缩或记忆单独选择端点时，相应的对话历史或记忆输入会发到该端点。

原生图像聊天请求使用 `model.image_request_max_bytes` 限制完整 JSON 请求体（包括 Base64、文本、工具及其他字段）。字段值为字节数，省略或设为 `0` 时使用 64 MiB（67,108,864 字节），负数无效。每个实际发送且超过 16 MiB 的图像请求（包括工具续发请求）记录一次警告，仅包含操作、序列化字节数和图片数量。

可在 YAML 顶层以正整数设置 `chat_token_budget`，单位为估算 token，省略时为 200,000。当前活动历史严格超过此值时尝试自动压缩，最老的完整回合累计首次超过此值的一半时停止选取。含原生图像的普通聊天请求默认也使用此值检查估算输入。需要单独调整图文请求上限时，显式设置 `model.image_request_token_budget`（估算 token，正整数；省略或 `0` 沿用 `chat_token_budget`）。此项不改变历史自动压缩阈值，不按模型目录窗口自动提高，也不改变图像字节上限。切换对话模型时沿用 `model` 段的图文预算设置。

图文请求的 token 估算包含请求文本和结构，并根据实际发送的图像尺寸按 `auto` 规则逐次计费，同一张图出现两次就计两次。原生图像的 Base64 和 Codex 的不透明加密推理状态只计入字节上限。GPT‑6.2 Astra 和 Sol 暂用已发布的相近模型规则。没有本地图像估算规则时，可以设置 `model.image_tokens_per_image`，以正整数指定每个原生图像部分的固定估算值。省略或填 `0` 时，未知模型按实际发送的图像尺寸估算：每张图计 `max(256, ceil(1.2 × ceil(宽度 / 32) × ceil(高度 / 32)))` 个 token。该估算公式没有额外上限，聊天请求仍受上述本地预算约束。

原生 Gemini 的图像摘要请求仍适用图像字节上限。原生 Gemini 的图像压缩保留原有 200,000 token 检查及未知模型图片估算设置。

自动压缩阈值、估算所用的分词模型及压缩请求规则见[活动上下文](history.md#活动上下文)。日记提取的输入规则见[每小时提取日记](workspace-memory.md#每小时提取日记)。

Telegram 普通文档沿用暂存流程。本地图片与已暂存的图片文档可按服务账号权限导入和查看，见[查看图片文件](telegram-media.md#查看图片文件)。

`openviking.base_url`、`openviking.api_key` 必填，不读取 `ov` 配置。升级前在活动配置中填写这两项并移除 `memory:` 段。私聊与获准群聊共用记忆，但不合并原始历史。旧自动记忆文件不迁移、不读取。见[工作区记忆](workspace-memory.md)。

## 模型内容追踪

`tracing.capture_content` 默认关闭。启用后可用 `tracing.outputs: [local]` 在本机临时目录记录模型回合，用 `[langfuse]` 或 `[otlp]` 选择一个远端，也可同时启用 `local`。`otlp` 使用完整的 HTTPS `endpoint` 和可选的 `headers`。省略 `outputs` 时沿用 Langfuse 输出和启动校验。仅本地输出不需要 Langfuse 密钥或端点，也不初始化上传队列。原始正文默认省略，需保留适用后端的原始字节时显式设置 `tracing.capture_raw_bodies: true`。内容追踪也覆盖后台记忆请求。路径、可见数据、权限、保留与故障行为见[模型内容追踪](model-tracing.md)。

## Telegram Bot

使用独立测试 Bot，不复用已有 OpenClaw Bot。`telegram.chat_id` 指定主要聊天（通常是私聊），`telegram.group_chat_ids` 可附加多个群，`telegram.user_id` 是所有聊天唯一获准使用 Bot 的 Telegram 用户。保留旧配置时无需修改；主要聊天也仍可填原有的群 ID。附加群 ID 必须是负整数，不得重复或与主要聊天相同。

```yaml
telegram:
  token: 'YOUR_TELEGRAM_BOT_TOKEN'
  chat_id: 123456789
  user_id: 123456789
  group_chat_ids:
    - -1001234567890
    - -234567890
```

要启用群聊，将 Bot 加入群，把该群的数字 ID 写入 `group_chat_ids`，再重启 FlashClaw。入群、管理员身份和 `@` 都不构成授权；运行中不热加载配置，也不提供群内授权命令。超级群 ID 通常以 `-100` 开头。要让 Telegram 投递未提及 Bot 的普通消息，通常需要在 BotFather 关闭 Group Privacy，并将 Bot 移出群后重新加入。

获准用户在这些聊天发的普通文本、[照片和文档](telegram-media.md)无需 `@` 或回复 Bot。也支持[问答按钮](tools.md#telegram-问答)、[`/compact`、`/new`](history.md)、[`/tickers`](tickers.md)、`/models` 和 `/providers`；命令匹配前先处理发给本机器人的 @，命令名之后须是空白或消息结束。只有 [`/new 无痕`](history.md#无痕会话) 会读取尾随参数；未知命令和由 `/` 开头的路径按普通文本处理，发给其他机器人的已知命令不执行。授权覆盖该群的所有话题，历史按聊天及话题分别保存。群里有其他成员时仍会响应获准用户；其他成员不能触发模型或执行命令，但可以看到群内的回复和附件。以群身份发送的消息（例如匿名管理员发言）不放行。

单独发送 `/tickers` 可只读查询当前话题的定时器。创建、替换或移除定时器时，在同一话题用普通消息向 Bot 提出请求。

使用 `/models`（旧命令 `/model` 仍可使用）查看当前话题的生效模型和选择模式。第一屏列出所有已配置的供应商，包括只作摘要用途的供应商。依次点供应商、模型、档位；只有最后一步才一起保存模型和档位。点「跟随全局默认」清除固定选择并重新使用全局模型和全局档位。固定同一模型并选 `default` 则不发送档位，和跟随全局不同。升级后旧固定模型按 `default`，未固定的会话继续跟随全局。也可固定为与全局默认相同的引用。固定选择保留在 SQLite 中，重启与 `/new` 后仍生效。确认选择后，下一轮对话会向所选供应商发送现有上下文与图片。点按钮本身只处理目录或选择，不触发推理或压缩。固定选择失效时，请用 `/models` 重选。

使用 `/providers` 查看供应商套餐和用量。打开菜单仅列出配置项。点击 Gemini 时会在原话题发送 [查看 AI Studio 用量和月度支出上限](https://aistudio.google.com/spend) 链接，关闭预览，Bot 无需查询 Google。点击其他支持用量查询的供应商时才发起查询。ChatGPT 使用现有 Codex OAuth 登录，展示 Codex 订阅额度的实际窗口、已用和剩余百分比及重置时间。配置 IAM AK/SK 的 Ark Agent Plan 个人版展示订阅状态和到期时间，以及实际返回的 AFP 窗口、配额、用量、余额及重置时间。查询可展示部分结果，普通 OpenAI-compatible 暂不支持。查询不会调用模型或修改话题选择。群内仅授权用户能发起和点击，查询结果留在同一话题并对群成员可见。

未授权的用户或聊天发来普通消息时，Bot 只在原聊天和话题发送固定提示，列出发件人自己的用户 ID 和当前聊天 ID，便于配置，不调用模型、不下载文件、不写对话历史。系统事件和 Bot 消息不回复；固定提示经独立的入口队列提交到原聊天的发送队列。

从列表移除群并成功重启后，该群不再接收模型回复，所有话题的旧定时器和未领取的触发会被清除；重新加入列表不会恢复旧定时器。对话归档不会被删除。把实际工作区放在仓库外，含 Bot token 或 API key 的 YAML 权限设为 `0600`，不要提交。

Bot 开始处理消息时会在原消息上加 ⚡，处理期间显示「正在输入」。如果聊天不允许反应或状态提示，Bot 仍会照常回复。

## 回合与回复

同一页进度通常编辑原消息；超过 Telegram 文本长度上限时移除最旧的普通条目。如果会挤掉已接收的思考摘要，则保留旧页，后续进度另开消息。每段进度用 Telegram 富消息的 Markdown 显示为一个原生引用块。条目首行以行内代码显示北京时间 `HH:mm:ss`，随后是条目的图标。进度依次展示已接收的思考条目、助手在工具调用轮次里的进展文字（💬）和实际调用的工具。工具显示文件短路径、技能名或 Shell 简短描述。没有可展示事件时不发占位。正式回复另发，停服续跑只保存渲染前的进度快照。

Telegram 和飞书都以 💭 标记思考摘要。记忆工具进度显示为「🧠 搜索记忆：查询词」或「🧠 查看记忆：文件名,目录/」。公开摘要只预览首个非空行。该行不超过 100 个 Unicode 码点时原样显示，即使有后文也不加省略号；超出时显示前 99 个码点加 `…`。全空白不新增条目。只缩短聊天预览，不改变供应商摘要的接收、去重或追踪。摘要缺失或全白时，取上游 API 返回的思考文本的首个非空行，最多 100 个 Unicode 码点；两者都为空时不显示 💭。Responses 的回退等本次调用完成后才发布，因此晚到的摘要优先，工具续轮分别计算。带图请求和取图后的续接适用同样规则。

一次推理请求不等于一条摘要：Codex OAuth 和 X-Proxy 可以随流发布多个已完成的公开 part，每次请求最多接收 32 个 part、合计 16 KiB 的摘要文本；超过剩余字节预算的 part 整段跳过。Gemini 和 Copilot Responses 会先汇合符合规则的摘要，再上报。每段回合进度最多接受 24 条逻辑摘要，每条预览占一个进度条目，多个条目仍可按渠道预算换页；每页原始正文最多 4096 个 UTF-16 单元，时间戳和飞书补充标题占用这份额度。进度是尽力投递：Telegram 队列满时可能跳过整条摘要，发送失败或收尾超时也可能留下未投递的续页；飞书收尾超时可能跳过尚未发出的摘要续页。

| 后端 | 思考条目来源 |
| --- | --- |
| `codex-oauth` | 可在模型请求结束前发布已完成的 `summary_text` part，并对重复事件去重。本仓库的 OAuth 协议夹具覆盖摘要事件和完成响应，OpenAI 公开契约定义 `reasoning.summary`。 [OpenAI 推理摘要](https://developers.openai.com/api/docs/guides/reasoning#reasoning-summaries) |
| `google-gemini` | 对已知思考模型请求 `includeThoughts`；无论是否主动请求，均拼接返回流中标记 `thought: true` 的文本。模型按可用性返回。 [Gemini 思考摘要](https://ai.google.dev/gemini-api/docs/generate-content/thinking#summaries) |
| `ark-agent-plan` | 套餐推理固定使用 `/api/plan/v3/responses`，不回退到 Chat Completions；目录和用量继续使用 IAM。需要展示时请求公开摘要，优先显示 `summary_text`；只有 `reasoning_text` 时使用上述首行回退。 [方舟 Agent Plan Responses 接入](https://docs.volcengine.com/docs/82379/2556054) |
| `x-proxy` | 被动读取标准 Responses 已完成的摘要事件与完成响应的 `reasoning.summary` 中的 `summary_text`，不改变请求参数。同一请求按条目和 part 索引去重。无摘要时从 Responses 的 `reasoning_text` 分片或完成项取首行；A-Proxy 相同。已用合成流验证，未验证生产代理版本是否返回这些事件。 |
| `openai-compatible` | 优先使用 `reasoning_summary` 或 `reasoning_details` 中的摘要；没有摘要时，兼容 `reasoning_content`、`reasoning` 和 `reasoning.text`。 |
| `github-copilot` | Responses 同样按摘要优先、无摘要取首行处理；Messages 读取 `thinking` 块和 `thinking_delta`，不展示 `redacted_thinking`、签名或密文。 [Anthropic Messages 思考字段](https://platform.claude.com/docs/en/build-with-claude/extended-thinking) |

同一私聊或 Topic 在处理期间收到的新文本，无需点「回复」，可按顺序补充到当前回合。附件、上下文命令、问答按钮操作和直接回复问题的文本按队列顺序独立处理，从它们开始的后续消息留在队列。正在生成的模型请求、正在执行的工具正常结束。到下一步之前，FlashClaw 先将取到的补充写入当前回合，保存后才使用补充、丢弃过时的答案和未开始的工具计划，并保留本轮已经完成的工具结果。每批保存后，保留上一条进度，并另开引用块从「↪️ 已接入补充」继续。保存失败会结束本轮。详见[回合保存](history.md#回合保存)。

每轮最多接入 8 条补充，超过上限或已进入正式回复阶段的消息由后续回合处理。整轮处理不设超时。所有模型供应商的单次推理请求总时限统一为 5 分钟，包含等待与读取流式响应；Codex OAuth 认证/刷新请求仍为 75 秒，GitHub Copilot 账号与模型目录请求仍为 90 秒。长期运行会占用该 Topic 的当前回合，其他 Topic 可继续处理。停止服务后立即停止接收新消息并取消正在执行的工具；已发出的模型请求可以在所有 Topic 共享的一分钟退出期限内完成并发送完整的最终回复，受影响的 Topic 会在服务重启后尝试继续。

普通正式回复使用 Telegram 富消息渲染 Markdown（包含表格），留在原 Topic 内但不引用用户消息；Telegram 拒绝富消息时不降级重发正文。问答的正式回复是一条附有内联按钮的纯文本问题。系统错误用普通消息单独展示，第一行显示加粗的「⚠️ FlashClaw 未完成本轮」，不渲染为模型回答。正式回复发送失败时在原聊天或话题发送错误通知，保留平台错误原文（过长时以 `.txt` 文件提供）。结果不明时明确提示未确认送达，不重发正文；日志分别记录正文和通知的结果。

飞书和 Telegram 已接收的用户正文（含补充及附件配文）不会因长度截断或丢弃。符合现有接入条件的补充全文进入当前回合，不因长度另开回合；模型请求仍受实际容量限制，沿用既有自动压缩与错误报告流程。最终回复完整保存并直接交给渠道发送，不做长度检查、截断或分段。

同一聊天的所有 Topic 共用一个内存发送队列。每个聊天可等待 640 项，另有一个串行执行的操作。消息发送和编辑按入队顺序处理，保留原聊天、话题和消息目标。不同聊天独立处理。队列满时立即拒绝新增项，保留已排队的操作，日志仅记录操作类型和队列容量。只有同一消息的待发进度编辑可在原位置更新为最新完整快照，队列已满时也可合并。正在发送的编辑成功后，较新的待发快照仍会发送。反应、输入状态和轮询在发送队列之外。

每次 HTTP 请求单独计时，排队时间不计入请求时限。只有 Telegram 明确返回 429 才自动重试，等待至少 `retry_after`，缺失或非正值时等待 500 毫秒。从首次 429 起，每项操作最多重试 60 秒。每次明确的 429 记录操作类型、请求次数和等待时长；重试窗口耗尽会返回单独的错误并记录诊断。若被限流的是进度编辑，同一消息的最新待发快照沿用原重试位置和时限；即使操作已结束，剩余冷却时间仍适用于该聊天。发送超时、响应不明或缺少有效消息 ID 的结果不视为交付。服务退出时仍使用现有的一分钟宽限期，进程退出后发送队列不会重放。

## 服务日志

Bot 启动时输出一条 `Starting FlashClaw` 事件，包含 `version` 和 `commit`。也可用 `flashclaw --version` 查询二进制。

诊断日志以 JSON 写到 stderr，systemd 部署可用 `journalctl -u <服务名> -o cat` 查看。每轮 Telegram 处理记录一条 `Telegram reasoning summary` 事件，使用临时的 `turn_id` 关联模型、历史或正式回复错误。查看 `segments_received`、`operations_received`、`send_outcome`、`edit_outcome` 和 `finish_outcome`，可区分没收到可展示摘要、Telegram 请求超时或被拒绝、以及等待摘要刷新超时。诊断事件不含消息正文、摘要内容、聊天 ID 或凭据。

## 数据与凭据路径

工作区与运行数据目录始终分离。不传 `--data-dir` 等同显式传 `/root/flashclaw/data/`；其他路径用 `--data-dir DIR` 指定。先建好两个目录，数据目录权限设为 `0700`，路径末级不能是软链接。启动时将 `--workspace` 和 `--data-dir` 转为绝对路径，但保留配置中的软链接写法；两者是否相同或嵌套仍按软链接解析后的实际目录检查。服务和 `login` 使用同一目录规则。布局如下：

| 路径 | 内容 |
| --- | --- |
| `workspace/` | `prompts/`、`skills/`、文档、配置模板，以及人工维护且经检查可跟踪的 `memory/MEMORY.md` |
| `data/flashclaw.yaml` | 实际配置与 Telegram、模型、追踪等密钥；权限 `0600`，不进 Git |
| `data/database/` | `flashclaw.sqlite3`、SQLite 边车、同级媒体和 Telegram 重启标记目录 |
| `data/credentials/codex/` | 默认的 Codex OAuth 状态 |
| `data/queue/trace-export/` | 远端追踪 主队列和重试队列 |
| `viking://user/default/resources/fc/` | OpenViking 中的自动记忆条目（非本地目录） |
| `data/log/` | [本机服务日志](service-logs.md) |
| `data/media/` | Telegram 既有工作区媒体路径 |
| `data/skills/<技能名>/` | 该技能运行时使用的状态、缓存和临时文件；不作为技能代码来源 |

显式的 `storage.db_path` 和 `codex.state_dir` 仍有效。启用内容追踪时，OTLP 队列保存在 `--data-dir` 下的私有目录。

正常启动会在新库及其配套文件均不存在时自动创建 `flashclaw.sqlite3` 和所需目录。旧双库部署先按[空库切换说明](sqlite-cutover.md)停服并备份；新版不读取或导入旧数据库。已启用的单库会在服务启动时自动迁移并保留数据，见[单库升级步骤](sqlite-cutover.md#以后升级已启用的单库)。显式 `storage.db_path` 的文件名也必须是 `flashclaw.sqlite3`。图片文件保存到 `<data-dir>/image/<前两位>/<图片ID>`。SQLite 按会话检查图片访问权限。Telegram 和飞书的新普通附件写入数据目录的 `media/inbound/YYMMDD_hhmmss/<文件名>`。SQLite 按会话核验已登记的附件引用。数据库同级已有的 `flashclaw.sqlite3.media/` 继续供旧附件和旧图片回读。Telegram 和飞书的正常停服续跑标记保存在同一 SQLite 库中。旧 Telegram 重启标记目录可人工清理，服务会保留目录原样。

新附件、图片和自动生成的记忆在写入时按需创建所需的子目录。对有效数据目录，`write_file` 的 `create=true` 也会逐级创建缺失的真实父目录；数据目录本身须预先存在。覆盖和插入仍要求目标文件存在并通过版本检查。运行中的 SQLite 数据库和追踪队列依赖已打开的文件及其配套状态，删除后需按各自的恢复流程处理。已删除的 OAuth 凭据需要重新登录。

## 从旧的不带 `--data-dir` 启动方式升级

已经显式传 `--data-dir` 的实例无需改变目录。旧版未传该参数的实例，升级前应先停服并备份配置、已有 SQLite 数据库及其配套状态、凭据和运行数据。新版本不自动迁移路径：将正式配置放到选定的数据目录，并确认 `storage.db_path` 仍指向原有单库（可使用绝对路径；旧布局的默认位置是 `$XDG_STATE_HOME/flashclaw/flashclaw.sqlite3` 或 `~/.local/state/flashclaw/flashclaw.sqlite3`），否则可能启动一个空库。按需保留原有 `codex.state_dir`，并核对 Copilot 凭据、媒体及记忆等运行数据的位置后再启动。不支持沿用旧双库；见[空库切换说明](sqlite-cutover.md)。

## 从 `--config` 升级（systemd）

将原 YAML 配置放入有效数据目录并命名为 `flashclaw.yaml`，准备非空 UTF-8 的 `prompts/DEFAULT.md`。将服务单元的 `--config` 替换为 `--workspace`，再按[单库切换说明](sqlite-cutover.md)准备数据库。显式设置 `storage.db_path` 时建议使用新库的绝对路径，不沿用指向旧库的路径。沿用现有 OAuth 状态目录。

## 旧环境变量对照

| 旧环境变量 | YAML 字段 |
| --- | --- |
| `FLASHCLAW_TELEGRAM_TOKEN` | `telegram.token` |
| `FLASHCLAW_CHAT_ID` | `telegram.chat_id` |
| `FLASHCLAW_USER_ID` | `telegram.user_id` |
| `FLASHCLAW_MODEL_BACKEND` | `providers.<ID>.backend` |
| `FLASHCLAW_MODEL` | `model.ref`：`供应商ID/模型ID` |
| `FLASHCLAW_MODEL_BASE_URL` | `providers.<ID>.base_url` |
| `FLASHCLAW_MODEL_API_KEY` | `providers.<ID>.api_key` |
| `FLASHCLAW_DB_PATH` | `storage.db_path` |
| `FLASHCLAW_CODEX_STATE_DIR` | `codex.state_dir` |


### Telegram 系统错误

本轮处理失败时，FlashClaw 会在原私聊或已授权群组的原话题发送一条 Telegram 原生纯文本代码块，包含面向用户的说明、发生时间、排障编号和当前构建版本。完整可用的上游或平台错误原文短时随通知发送；超过单条消息限制时尝试以 TXT 附件发送，并在通知里说明附件是否已确认送达。普通和定时模型回合不按分类替换错误文字：没有完整上游错误原文时，飞书和 Telegram 都显示实际的「本地错误」；本地错误过长也发送完整 TXT。通知本身被拒绝或未获确认时，只记录结果，不重发或递归通知。

服务日志按 `turn_id` 关联本地诊断、错误分类和送达结果，独立于 Langfuse 的内容追踪开关。正式回复失败时，用于通知的原始发送回执不会作为日志正文重复记录。诊断可能含上游回显的凭据、聊天内容或工作区数据；限制日志访问，分享诊断前先检查并移除敏感内容。

模型推理 HTTP 错误会保留完整读取且符合大小限制的响应正文，包括纯文本和 JSON 未知字段。OpenAI 兼容接口保留最多 1 MiB，Codex 接口保留最多 256 KiB。Responses 流式错误（包括非 200 的事件流）在聊天中只展示从完整失败事件中提取的错误消息，不展示整帧；单事件上限为 512 KiB。有效 UTF-8 的流式错误消息含控制字符时，以 TXT 保留原样，不内联。诊断可能包含供应商回显的聊天内容和工作区记忆，这些文字在失败对话和本地日志中可见。

正文读取超时或中断、超过大小限制、包含无效 UTF-8 或二进制数据时，错误会保留 HTTP 状态或已识别的分类，并附上省略原因。分类需要完整且符合原有解析规则的正文时，正文缺失只保留 HTTP 状态及由状态判断的分类。正文符合诊断条件时，其中直接出现的 Base64 图像 data URL 会替换为 `[inline image omitted]`，周围文字与 JSON 布局照常保留。此规则只处理错误文本，模型内容追踪沿用其正文采集规则。无法安全解析的流式事件不会附带原文。这些是读取和诊断阶段的省略；已经完整取得但不适合内联的原文，按上述 TXT 附件路径处理。
