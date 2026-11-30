# 工作区工具

Bot 和 `ask` 向支持函数调用的后端提供五个通用工具。Telegram 对话还提供 [send_telegram_media](telegram-media.md)，显式启动后台任务的回合还可用 [start_background_task](background-tasks.md)。工具在 FlashClaw 本机执行，结果发给当前模型，用于完成本轮回复。普通工具的参数和结果不单独写入 SQLite。Bot 和 `ask` 均不设整轮超时、工具批次或次数上限；单次模型请求仍受网络超时及大小限制，单次工具的输入输出限制不变。

| 工具 | 用法 |
| --- | --- |
| `read_file` | 读取 UTF-8 普通文本，内容交给当前模型。 |
| `write_file` | 按位置插入文本，或用 `create: true` 创建文件、用 `overwrite: true` 全文替换。三种操作选其一。 |
| `run_shell` | 在工作区启动 `/bin/bash -lc` 执行命令，返回退出码及 stdout/stderr。需要 `/bin/bash`；Bash 按普通登录 shell 的规则读取系统及用户配置，FlashClaw 不覆盖 `HOME`、不指定额外 rc 文件。必填 `description`，用一行不超过 80 个字符说明要做什么；Telegram 只展示这句，不展示命令或输出。使用 FlashClaw 运行账号和现有系统权限，不额外加沙箱、命令过滤或网络隔离。 |
| `list_skills` | 列出 `skills/<name>/SKILL.md` 的 YAML 头部中声明的名称和描述；单条描述最多 100 个字符。 |
| `load_skill` | 按名称读取对应的 `SKILL.md`；不运行脚本。 |

## 文件读写

读写支持绝对路径和以工作区为基准的相对路径，也可访问工作区外的文件。操作系统按 FlashClaw 运行账号的权限检查访问。账号有权限时也可编辑 `flashclaw.yaml`、提示词和技能文件。创建和替换要求能打开目标目录并在其中写入，编辑已有文件还要求能读写目标。经符号链接编辑时更新目标普通文件，保留链接。创建要求父目录已存在、最后一级路径尚未存在，已有文件或链接会返回冲突。

文本文件最多 1 MiB。`read_file` 默认返回 5000 个字符，可用 `max_chars` 设置为 1–20000。分页时 `truncated` 为真，`next_char` 可作为下一次的 `start_char`。`start_line`、`start_char`、`start_text` 最多选一个，省略时从文件开头读。行号和 Unicode 字符位置从 1 开始，原文定位只接受恰好出现一次的文字。

`read_file` 返回整个文件原始字节的 SHA-256 前 8 位小写十六进制字符，字段名为 `version`。插入或覆盖时将它作为 `expected_version`。工具在目标目录准备临时文件，复核路径、父目录和原内容后提交。创建使用 `0600` 并避免覆盖同名文件，更新使用同目录原子替换和原文件的普通权限位。替换产生新文件，其他元数据遵循新文件规则。进程内串行处理工具写入，外部程序仍可能在复核与替换之间修改文件。

- 写入工作区外的文件。假设工作区为 `/home/flashclaw/workspace`，读取 `../notes.txt` 后，以同一路径或 `/home/flashclaw/notes.txt` 写入，并传入刚读取的版本。
- 经符号链接编辑。若 `today.md` 指向 `../notes.txt`，用 `today.md` 读写即可更新 `notes.txt`，链接继续可用。
- 处理版本冲突。例如读取内容为 `abc` 时得到 `ba7816bf`。若写入前文件已变化，用这个版本写入会被拒绝。重新读取内容和版本，再确定替换内容或插入位置。

## 技能与 Shell

`load_skill` 同样受文本读取上限约束；若被截断，可以用 `read_file` 从对应文件的位置继续读。

Shell 继承进程环境，stdout 和 stderr 分别保留前 16 KiB，输出不全时会标记 `truncated`。回合被取消时（例如进程收到退出信号）终止命令的进程组。主动脱离进程组的进程可继续运行。只向信任的用户开放 Bot，并让工具处理可信内容。读取文件时避开凭据，因为工具结果会交给模型。
