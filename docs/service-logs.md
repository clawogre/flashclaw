# 本机服务日志

服务向 `stderr` 输出 Info 及以上级别，向 `data/log/YYMMDD.log` 输出全部级别（包括 Debug）。指定 `--data-dir` 时，使用该数据目录下的 `log/`；未指定时使用 `/root/flashclaw/data/log/`。`--version`、帮助和 `login` 子命令不会启动日常服务日志。

日志按服务器本地日期切换，同一天重启继续追加。日志满 7 个自然日后压缩为 `YYMMDD.log.gz`，满 30 个自然日后删除。启动和运行中都会处理历史日志；压缩失败不删除原件，压缩或删除失败会记录具体错误并在后续维护时重试。

当前日志无法创建、打开、写入或同步时，服务向 `stderr` 报告路径和原因并停止。随包安装的 systemd unit 不会对这种失败自动重启；修复日志目录、权限或磁盘空间后再启动。日志目录和文件仅限服务用户访问。日志可能含有消息原文和认证材料；不要公开或转发生产日志。

`request_id`（`req_`）是 FlashClaw 为一次逻辑模型请求生成的本地 ID，不是上游返回的请求号。重试沿用原 ID，`attempt` 递增；工具续轮发起新请求时使用新 ID。`summary_id`（`sum_`）标识一段公开思考摘要，`import_batch_id`（`imp_`）标识一次记忆导入批次。旧日志中的 ID 保持原样。

## 对话请求的 Token 用量

每个成功的对话模型请求写一条 `model token usage`，包括工具调用后续接的每一轮。不计上下文压缩、记忆提取和失败请求。用量直接来自已接入供应商的响应，不依赖追踪服务。可按 `backend`、`model`、`turn_id`、`request_id` 查询。

- 有值才记录 `input_tokens`、`output_tokens`、`total_tokens`、`cache_hit_tokens`、`cache_miss_tokens` 等。供应商提供的已知明细计数保留在 `provider_token_counts`，不含请求或响应正文。
- `cache_hit_rate_pct` = 缓存命中的输入 Token ÷ 总输入 Token × 100。总输入包含命中和未命中，不以输入加输出作分母。计数缺失、相互矛盾或输入为零时不填写百分比，不当作 0%；查看 `cache_usage` 区分可计算、未知或不一致。 若协议规定总量等于输入加输出，而显式总量与完整分项不符，保留供应商原值，标记 `total_tokens_status: inconsistent`，不使用该总量告警。
- 只有请求的总 Token 数 **大于 20,000** 且已知命中率 **低于 50%** 时为 Warn，其余成功请求为 Info。没有用量的成功请求仍输出一条 Info。

```bash
journalctl -u flashclaw.service -o cat | jq -R 'fromjson? | select(.msg == "model token usage")'
```
