# GitHub Copilot

FlashClaw 可以使用 GitHub.com 账号已有的 Copilot 模型权限。FlashClaw 保留 Telegram 话题历史，并继续执行和授权工具。模型推理和相关用量计入登录账号。

## 配置和登录

在 `flashclaw.yaml` 中增加供应商。示例使用 `copilot` 作为稳定的供应商 ID。

```yaml
providers:
  copilot:
    backend: github-copilot
```

保留现有的全局模型即可先体验话题切换。需要将 Copilot 用作全局聊天模型时，将 `model.ref` 改成 `copilot/<账号目录中的模型ID>`，并移除该模型的 `reasoning_effort`。未配置 `summary_model` 时，压缩和后台日记提取也使用这个全局模型。已有的 `summary_model.ref` 继续生效。

用运行服务的系统用户登录。下面假设服务用户是 `flashclaw`，工作区为 `/var/lib/flashclaw/workspace`，独立数据目录为 `/var/lib/flashclaw/data`。数据目录需已存在、权限为 `0700`，其中的 `flashclaw.yaml` 是服务实际读取的配置。

```bash
sudo -u flashclaw -H -- /usr/bin/flashclaw \
  --workspace /var/lib/flashclaw/workspace \
  --data-dir /var/lib/flashclaw/data login copilot
```

服务使用默认数据目录时，登录命令也可省略 `--data-dir`。在 GitHub 的授权页面输入终端显示的一次性码，确认使用有 Copilot 权限的账号。登录会读取该账号的状态和模型目录，验证成功才替换原来的本地凭据。取消或过期后可以重新运行同一命令。

凭据文件权限为 `0600`，目录权限为 `0700`。凭据保存在 `<data-dir>/credentials/github-copilot/` 下，按供应商 ID 存放。原先省略 `--data-dir` 的旧版实例请参照[数据目录升级说明](configuration.md#从旧的不带---data-dir-启动方式升级)核对凭据位置。重启后继续使用已保存的登录。每个供应商都通过上述命令登录，配置中只填写后端类型。

## 模型与用量

- `/models` 按当前账号实时列出模型。尊重目录中显式关闭的 `model_picker_enabled`；未提供此字段的模型照常列出。不按对话或工具能力筛选。点选只保存，不重新查询目录或试聊。实际推理仍要求账号授权及已实现的协议（GPT Responses `/responses`、Claude Messages `/v1/messages`），不适用时报告错误，不换模型。目录加载失败时没有可选的缓存条目。
- 话题切换只更新当前话题。下一轮使用新模型继续处理原有话题的文字历史和工具记录。全局默认与摘要设置沿用原有配置。
- `/providers` 显示该登录账号返回的套餐和 Premium／Chat 剩余百分比。有明确时区的有效重置时间才显示。缺少比例会显示「无数据」，真实的零额度显示「剩余 0%」。这些指标只反映上游返回的配额快照。GitHub 的账单页面提供 AI Credits 与费用信息。

## 上游接口

账号状态、目录和推理使用 GitHub Copilot 的内部接口。FlashClaw 要求账号状态返回受支持的 HTTPS API 地址，遇到缺失或陌生地址会报错。上游可能更改字段、鉴权要求和可用模型。设备码流程参考 [GitHub OAuth 文档](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/authorizing-oauth-apps#device-flow)，连接方式参考 [OpenClaw Copilot 实现](https://github.com/openclaw/openclaw/tree/main/extensions/github-copilot)，重置时间字段参考 [VS Code 配额解析](https://github.com/microsoft/vscode/blob/main/src/vs/workbench/services/chat/common/chatEntitlementService.ts)。

真实账号验收需由管理员另行安排，至少验证设备码授权、账号目录、两种协议的多轮回复与工具续发，以及账号实际返回的配额字段。模拟响应只覆盖本地协议处理。
