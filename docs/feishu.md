# 飞书机器人

FlashClaw 支持飞书中国版自建应用机器人。机器人通过官方 Go SDK 建立出站长连接，接收 `im.message.receive_v1`。部署环境无需提供公网回调地址。飞书可以单独运行，也可以与 Telegram 同时运行。两端共用工作区记忆，原始会话历史按聊天分别保存。

## 从假配置开始

在独立测试工作区准备非空的 `prompts/DEFAULT.md`，并保存以下假配置为 `flashclaw.yaml`，权限设为 `0600`。使用 `--data-dir` 时，把配置放进该目录，提示词仍放在工作区。示例只用于理解配置和准备离线测试，所有 ID、地址和占位符都是虚构的。仅使用飞书时省略 `telegram` 段。

```yaml
feishu:
  app_id: cli_fixture
  app_secret: REPLACE_FOR_TEST_APP
  user_open_id: ou_fixtureuser
  bot_open_id: ou_fixturebot
  group_chat_ids: [oc_fixturegroup]

providers:
  fixture:
    backend: openai-compatible
    base_url: https://model.example.invalid/v1
    api_key: REPLACE_FOR_TEST_PROVIDER
model:
  ref: fixture/fixture-model
```

`user_open_id` 只接受一个由该应用取得的用户 `open_id`。同一个人在其他应用的 `open_id`、`user_id` 和 `union_id` 无法替代它。应用的可用范围也应限制为测试用户。`bot_open_id` 填同一应用机器人在该租户中的 `bot.open_id`。测试管理员可用该应用的租户访问凭证查看飞书「获取机器人信息」接口 `GET /open-apis/bot/v3/info` 的这一字段。FlashClaw 校验配置格式并使用此值与事件中的结构化提及匹配。

`group_chat_ids` 为空或省略时只处理单聊。群聊需要同时满足用户匹配、群 ID 在允许列表中、文本显式提及该机器人这三个条件。群 ID 使用 `oc_`，最多配置 32 个。显示名或 `@所有人` 无法通过提及检查。只接收文本和普通聊天，忽略话题消息、附件、其他用户以及格式无效的事件。

## 测试应用权限

在独立的飞书测试租户内使用企业自建测试应用和该应用的测试凭据，并启用机器人能力。首次保存事件订阅前，先让经授权的独立飞书客户端用该测试应用的凭据建立长连接，并保持在线。然后在开发者后台选择「使用长连接接收事件」并保存。首次保存时若没有在线连接，飞书会拒绝保存。

同一测试应用同时只连接一个客户端。若用独立客户端完成首次配置，先将它断开，再启动 FlashClaw。飞书可能只把事件分发给其中一个连接，多开会干扰验收。

保存接收方式后，订阅 `im.message.receive_v1`，并按试用范围给应用身份申请下列权限。测试版和正式版使用各自的凭据，权限是否生效需在对应测试租户中验收。

| 用途 | 权限 |
| --- | --- |
| 接收机器人单聊消息 | `im:message.p2p_msg:readonly` |
| 接收群聊中提及机器人的消息，仅群聊试用需要 | `im:message.group_at_msg:readonly` |
| 以应用机器人身份回复和更新卡片 | `im:message:send_as_bot` |
| 在触发消息上添加原生灯泡表情（可选） | `im:message.reactions:write_only` |

试用群需要添加机器人并允许它发言。避免申请群聊全量消息权限，例如 `im:message.group_msg`。如需使用提问卡，在测试应用的回调订阅中选择长连接，并添加新版 `card.action.trigger`。 [长连接接收回调](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/event-subscription-guide/callback-subscription/configure-callback-request-address)

## 行为与限制

- 各聊天按 SDK 回调成功进入队列的顺序串行执行。SDK 并发分发回调，无法保证网络帧顺序、消息时间戳顺序或重投后的顺序。不同聊天可以并行。入队后即可确认事件，模型执行和富文本回复在独立的聊天工作协程中完成。
- 队列最多容纳 128 条待处理或执行中的消息，单聊天最多 32 条，同时最多 32 个活跃聊天。每轮最长 10 分钟。队列满时 SDK 发送失败确认，后续重投由飞书控制。
- 以应用、授权用户、聊天和 `message_id` 去重。内存中最多保留 4096 个聊天与消息 ID 对，排队和执行中始终保留，结束后再保留一小时。内存过期或进程重启后，聊天工作协程仍会检查磁盘凭据。它在打开会话库与调用模型之前独占创建并同步一个私有空文件，文件名由聊天和消息 ID 的哈希生成。凭据没有自动过期或清理策略，每条认领的消息消耗一个文件。保留整个状态目录，使用支持独占创建和目录同步的本地文件系统。磁盘不可用时跳过本轮，记录无消息内容的告警。
- 入队确认只代表进程接收了事件。进程退出会丢弃内存队列。若事件在已确认但尚未认领时丢失，只有飞书重新投递才有机会处理。认领后若应用退出、写入会话失败或回复发送失败，原事件不会重跑，用户可发一条新消息继续。没有自动回复重放或恰好一次送达保证。进度卡、每道提问卡和最终富文本分别使用独立的稳定 UUID。提问卡的键由原消息 ID 和题序决定。
- 已保存的对话在重启后可继续。每个应用、授权用户、聊天组合有自己的 SQLite 历史；历史和凭据存放在 `--data-dir` 下的 `feishu/`，或工作区的 `.flashclaw-feishu/`，目录必须私有。同一测试应用和状态目录只运行一个实例。Telegram 的 `storage.db_path` 继续只控制 Telegram，应使用独立位置。
- 飞书直接回合的提示词、历史和回复不会通过 FlashClaw 的 Langfuse 追踪记录或导出。启用内容追踪时，后台记忆任务（包括仅飞书运行时的任务）和 Telegram 回合沿用现有配置，记录模型收到的输入和输出，其中可能包含飞书来源的内容。原始 HTTP 正文由独立的追踪开关控制。模型推理仍使用配置的模型服务。
- 早期开发版本的历史没有飞书原消息 ID，无法补建凭据。该版本已经处理过的消息若被重投，可能再执行一次。
- 飞书沿用默认工作区提示词和模型配置，最终答复按接收事件的原 `chat_id` 作为独立消息发到原聊天主流，不引用原消息，也不开启话题，使用 `post` 富文本消息。飞书模型只获得本轮的 `ask_question`。工作区工具和 Telegram 工具继续只在原有 Telegram 路径使用。启用工作区记忆后，飞书按相同规则载入长期、当日、当周和当月记忆，已准入的回合也参与自动提取。长期记忆文件仍通过现有授权编辑路径维护。记忆处理暂不可用时，已验证来源的聊天仍可回复并保存本聊天历史，该回合会从后续自动提取中排除。来源身份或聊天类别冲突时停止处理本回合。 [工作区记忆设计](workspace-memory.md)

- 已授权的文本消息从队列取出、成功认领并打开会话后，机器人在原消息上尝试添加一次原生灯泡表情 `StatusFlashOfInspiration`。表情请求有一秒截止时间。缺权限、接口错误、限流或超时均不触发应用重试，模型、进度卡和回复照常执行。
- 每个已授权并开始处理的回合最多创建一张进度卡。应用机器人以 `interactive` 回复原消息，再用返回的卡片消息 `message_id` 调用 `PATCH /open-apis/im/v1/messages/{message_id}`。创建与更新均使用 JSON 1.0 和 `config.update_multi: true`，沿用现有 `im:message:send_as_bot` 权限。[回复消息](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/reply) · [更新已发送的消息卡片](https://open.feishu.cn/document/server-docs/im-v1/message-card/patch)
- 进度卡只显示固定阶段文案，中间变更以一秒为间隔合并。卡片更新遇到限流时最多等待一秒后重试一次，服务端要求更长等待时结束本轮卡片更新。卡片请求失败或仍在执行时，最终答复也可按原 `chat_id` 作为独立 `post` 发送。已创建的卡片在回合正常结束、失败或取消时尽力收尾。

- 模型可在一轮内连续调用 `ask_question`。单选点击即提交，多选先切换选项再提交至少一项。提交后在原卡显示选中项并移除按钮，选择序号作为工具结果交回同一次模型调用。同聊天的新文本按队列等待，其他聊天可独立推进。
- 回调校验应用、配置用户、原聊天、原卡消息和当前题目版本。回调只做内存校验和动作交接，卡片通过原消息 ID 异步更新。旧卡、过期版本和重复提交均被拒绝。等待包含在原轮的十分钟期限内。取消或更新选项失败会立即使提问失效并尽力清理原卡。发送失败结束本轮。提交后的回显请求失败时，已接受的答案仍可继续本轮，旧按钮点击会被拒绝。

最终答复通常将原文放入独占一行的 `md` 节点，由飞书渲染段落、列表、粗斜体、链接及代码。带有疑似提及、图片、HTML、可解码实体、参考式链接或其他无法确认的方括号及尖括号语法时，整条答复以普通 `post` 的 `text` 节点原样显示。防护也检查转义后看似安全的写法及代码样例。链接只放行可识别的绝对 HTTP/HTTPS 地址及常见 `www.` 自动链接。带标题或括号的内联链接等复杂写法也可能整条降级。 [飞书发送消息内容结构](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/im-v1/message/create_json)

## 离线验证与试用验收

PR #150 的维护者审阅回复记录了对飞书官方 `create_json` 页面缓存的核对，确认 `post` 支持 `{"tag":"emotion","emoji_type":"SMILE"}`。#148 的预览仅限显式调用的离线 Go 测试 `TestOfflineFeishuSmilePost`，由测试直接构造以下 `content`，交给进程内 SDK 假传输。运行时没有预览开关，普通回复中的标记保留为字面文本。 [维护者审阅回复](https://github.com/clawogre/flashclaw/pull/150#issuecomment-7419451364) · [飞书发送消息内容结构](https://open.feishu.cn/document/server-docs/im-v1/message/create_json)

```json
{"zh_cn":{"content":[[{"tag":"text","text":"你好  "},{"tag":"emotion","emoji_type":"SMILE"},{"tag":"text","text":"  👋"}]]}}
```

```json
{"zh_cn":{"content":[[{"tag":"emotion","emoji_type":"SMILE"}]]}}
```

实际验收需另行授权，使用独立租户的专用测试应用、测试用户和获准的发送权限。获授权后，由独立测试工具以 `msg_type: "post"` 发送上述原样 `content`，核对接口回执、独立表情及混排顺序和空格，并以普通 Markdown 和 Unicode 回复为对照。实际接口接收、客户端渲染和入站结构化表情仍待验证。现有资料未确认任何 Create Message 状态及业务码组合可保证在投递前拒绝，缺失回执时不降级重发。#148 仍开放。

离线测试使用合成 SDK 事件、临时 SQLite 和假模型及回复传输，覆盖鉴权、结构化提及键冲突、进程重启后的重复投递和历史续接、认领失败、按聊天并行、回复来源和追踪隔离。GitHub CI 负责运行 Go 测试；这些测试不会登录真实账号。

经授权的独立试用可使用新建的测试应用和测试用户，把上面的占位值替换为测试值，然后在部署环境按常规方式运行 FlashClaw，例如 `flashclaw --workspace /path/to/test-workspace --data-dir /path/to/private-test-data`。验证私聊和允许的群聊收到 `post`，无提及、仅提及所有人、其他用户或未允许的群聊没有回复，长连接重连后可继续使用，重启后原聊天能读到自己的历史。长连接订阅、权限生效和飞书客户端渲染需要真实试用确认。

最终答复的合成用例检查发送负载、原文保留和本地降级条件。真实验收仍需在私聊和已授权群验证客户端的软换行与段落、两类列表、粗斜体、Web 链接、转义字符和两类代码的显示，并确认降级样例仍可读且未触发提及、图片或非 Web 跳转。

原生灯泡表情的真实飞书验收尚待进行。需在独立测试应用中确认私聊和已授权且提及机器人的群聊在原消息上显示灯泡，并核对重复投递及未授权消息的表现。还需验证未授予表情权限时照常收到回复。

进度卡试用需确认私聊与普通群中的卡片原地更新，两个群并行时各自更新原卡，最终富文本单独送达。

第三阶段新增合成覆盖使用 SDK 回调分发器、临时历史和假传输，检查单选、多选、重复及跨聊天或跨题拒绝、同卡回显、双群隔离、连续两道提问，以及进度卡、提问卡和最终富文本的回复去重键。

独立真实飞书验收尚待进行。需确认 JSON 1.0 按钮在单聊与普通群中经长连接收到新版回调，并核实回调的操作人、聊天和消息字段及截止时限。随后验证多选切换、原卡回显、重复提交、双群并行隔离，以及同轮两道提问与最终富文本都能送达。 [JSON 1.0 按钮](https://open.feishu.cn/document/uAjLw4CM/ukzMukzMukzM/feishu-cards/card-components/interactive-components/button) · [卡片回传交互](https://open.feishu.cn/document/feishu-cards/card-callback-communication)
