# SQLite 空库切换

Telegram 单独运行、飞书单独运行及双渠道模式共用一个 `flashclaw.sqlite3`（基线为 13 张业务表，另有 `goose_db_version` 记录迁移版本）。旧版的 `history.sqlite3` 和 `memory-state/rollups.sqlite3` 不导入、不转换；新服务不会打开、覆盖或删除它们。新库及其配套文件均不存在时，启动会自动建库。已有新库只打开，不重建或自动迁移；路径或 schema 不兼容时会停止。

## 会保留什么

- 保留配置、凭据、现有日记、周记、月记和长期记忆 Markdown，文件位置与内容不因初始化而改变。
- 旧聊天、上下文、图片和媒体组索引、旧任务号、定时计划、话题模型覆盖、旧记忆提取待办及汇总完成记录都只留在归档中，不重放。若还需要定时器或话题模型，切换后在原会话重新设置。
- 新库首次启用记忆时记录新的汇总起始日期；更早的周期不补算。依然符合处理边界的来源走正常的文件标记核对，不重复追加有完整标记的内容。旧对话不再补提取为日记。

## 切换步骤

1. **停旧服务和后台写入。** 核对是否有正在执行或待交付的工作，先处理需要保留的事项。对两个旧库取可独立打开的一致备份，并备份同一检查点的 Markdown、旧媒体、重启标记和配置。不要只复制运行中 WAL 数据库的主文件。校验备份后将它封存，不复用旧库路径作为新库目标。
2. **确认新库路径。** 默认是 `<data-dir>/database/flashclaw.sqlite3`；不使用 `--data-dir` 时为 `$XDG_STATE_HOME/flashclaw/flashclaw.sqlite3` 或 `~/.local/state/flashclaw/flashclaw.sqlite3`。若配置了 `storage.db_path`，让它指向新的 `flashclaw.sqlite3`。新版可以在启动时自动建库。如需在停服期间先建库并离线核对，可用与服务相同的账号和布局参数显式执行，例如 Fedora RPM 的默认布局：

   ```sh
   sudo /usr/bin/flashclaw --workspace /root/flashclaw/workspace --data-dir /root/flashclaw/data init-storage
   ```

   这只创建新库，不需要先删除旧文件，也不启动服务。若同名新库、其 SQLite 边车或新媒体／重启标记目录已经存在，命令拒绝覆盖。先核对冲突来源，不要删文件来强行重试。
3. **启动并核对。** 检查新库的完整性、外键与 13 张业务表，确认没有导入旧行，并核对 Telegram 与飞书在各自会话保存新消息、记忆 Markdown 正常加载。新媒体根目录 `flashclaw.sqlite3.media/` 及 Telegram 重启标记目录 `flashclaw.sqlite3.telegram-recovery.<bot-id>/` 都在新库同级，不复用旧目录。离线演练应使用私有临时路径与合成配置，不连接生产 Bot。

## 回退与后续备份

新服务开始写入前，可切回旧版本、旧配置和完整旧检查点。新服务开始接收新消息或写入 Markdown 后，先备份新库及新生成的媒体、Markdown 和重启标记，再决定回退；不要用旧快照直接覆盖，也不要让两个版本同时操作同一个工作区。新版后续常规备份仍应取一致的新库及配套文件，不需要历史库参与。

## 以后升级已启用的单库

这次空库切换不适用于后续改表。后续改表默认保留 `flashclaw.sqlite3` 及其配套数据；**不要再次执行 `init-storage`**。没有待执行迁移时，`migrate-storage` 不改 schema。

以 Fedora RPM 默认布局为例：

1. 先停止所有使用该库的服务和写入者，并验证单库及配套文件的一致备份。安装新版 RPM，保持服务停止。
2. 用同一服务账号、同一配置和路径参数执行：

   ```sh
   sudo /usr/bin/flashclaw --workspace /root/flashclaw/workspace --data-dir /root/flashclaw/data migrate-storage
   ```

   命令只升级已初始化的新单库，不新建数据库、不导入旧库、不启动服务。Goose 按版本顺序执行，每条迁移在事务内提交。某条失败时该条回滚，之前已完成的版本保持；不要启动服务，先检查错误和迁移进度。
3. 升级成功后，启动前检查 SQLite 完整性、外键和代表性旧数据；启动后核对原聊天历史和必要的运行状态。若需回退，先保全升级后新增的数据，再按一致备份恢复程序和数据库，不直接用旧程序打开已升级的库。
