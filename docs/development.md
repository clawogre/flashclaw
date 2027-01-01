# 开发指南

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现，包含对话逻辑、Telegram、模型和 SQLite 存储；测试放在被测包旁。
- `examples/workspace/`：可复制的工作区模板，只放占位配置、默认提示和预留目录，不放实际实例的数据或凭据。

没有供外部模块复用的包时不建 `pkg/`。

## 验证与生成代码

面向 `main` 的非草稿 PR 在创建、重新打开、更新提交或标记为可供审查时，由 GitHub 托管的临时运行器并行执行一个质量检查 Job 和四个 Go 竞态测试 Job。

- Go 源码与质量检查运行 `go mod tidy`、`go fmt ./...`、`go generate ./...`、`go fix -diff ./...`、`go vet -v ./...`、golangci-lint v2.15.0 和 `go build -v ./...`。`go fix -diff` 只打印建议补丁，不改文件，有建议时检查失败。
- Shell 与 RPM 检查对已跟踪的 Shell 脚本和 DEB 安装脚本运行语法检查与 ShellCheck，并执行 RPM 初始化测试。安装、升级和卸载不在常规 PR CI 中执行；需要时在全新、未启动 systemd 的一次性容器内手动运行 `scripts/test-packages.sh rpm` 或 `scripts/test-packages.sh deb`。
- Go 竞态测试将 `internal/feishu`、`internal/telegram` 和 `internal/model/codex` 各放在一个 Job，其余包由 `go list -race ./...` 枚举后精确排除这三个包（不排除子包）。枚举失败或分组不完整时检查失败。各组运行 `go test -race -count=1 -json`，不复用上次测试结果，保留失败输出，并在 Job 摘要列出最慢的包和测试。集成测试使用本地模拟服务和临时 SQLite 数据库，无需模型、Telegram 或软件包仓库凭据。

竞态测试各组共用独立于 Quality 的 Go 构建缓存。PR 缓存未命中时仅由 `Race (remaining)` 写入；主分支在 Go 依赖或缓存配置变更时预编译竞态测试以供后续 PR 恢复，缓存不可用时正常重新编译。预编译不替代任何 PR 检查。

每个 Job 使用独立的 checkout，组内检查按顺序执行。命令非零退出，或执行后发现已跟踪文件发生变化（包括暂存、修改和删除）或留下未被忽略的新文件，都会使当前检查失败；工作树检查失败时会列出变化路径。只新增被忽略的文件不算失败。不恢复 checkout，也不执行本组后续检查；其他 Job 可以继续。

同一个 PR 的新运行会取消旧运行，转回草稿也会触发取消。草稿不运行检查，各 Job 都标记为跳过，且汇总不使用 `CI checks` 名称，避免同一提交转为非草稿时沿用旧的跳过状态。非草稿的汇总 Job `CI checks` 只在五个 Job 全部成功时通过；任一项失败、取消或跳过都不能通过。`./scripts/check.sh` 仍可用于本地离线检查。

工作流本身不会为 `main` 配置分支保护。合并前，仓库维护者必须在 GitHub 上确认 `CI checks` 已针对 PR 当前的最新提交通过。

Telegram 和飞书共用 SQLite 单库。`internal/storage/sqlite/migrations/00001_workspace.sql` 是 13 张业务表的基线，`goose_db_version` 是 Goose 的版本记录，不是业务表。Goose 执行 `migrations/` 中的 SQL；sqlc 从同一目录的 Up 段生成 `internal/storage/sqlite/db/`，不再维护另一份 schema。业务读取、写入、条件更新和清理都在 `internal/storage/sqlite/queries/` 中定义为命名查询，运行时必须调用相应的生成方法。需要判断受影响行数时使用 `:execrows`，事务内使用 `WithTx` 绑定生成查询。数据库初始化、PRAGMA、schema 自省、授权、类型转换和事务编排保留在 Go 中。业务 SQL 如需例外，须记录具体的 sqlc 错误或生成限制、尝试过的等价改写以及保留手写 SQL 的理由。

`00002_session_id.sql` 将会话表的旧路由字段重命名为 `session_id`。已启用的单库在服务启动时由 Goose 按顺序迁移。迁移保留历史及其他记录，运行时在首次需要 ID 时替换旧格式值。

`sqlc.yaml` 只有一个 SQLite 生成配置，使用上述 schema 和命名查询。数据库约束用于保证行和引用有效，例如唯一键、外键、状态与字段的一致性。创建间隔、图片处理尺寸和命令输出截断等可调整的产品策略由 Go 层校验；不要把这些数值再写一份到表约束里。部署和回滚时保留旧文件，步骤见 [SQLite 切换指南](sqlite-cutover.md)。发布后不要改写已发布的迁移。表结构变更追加更高编号的事务性迁移，默认保留已有数据；CI 同时验证空库初始化及上一版带代表性数据的库升级，并核对迁移后数据和约束。修改迁移或查询 SQL 后，用 sqlc v1.31.1 运行 `sqlc generate` 并一并提交对应的生成代码。

普通集成测试用 `storetest.Open`（需要自定义媒体根或关闭时机时用 `storetest.OpenDatabase`）。每个测试进程从本次源码迁移一份空库，各用例复制成独立的 SQLite 文件；重启用例仍重开原文件。专门验证新建库、升级或迁移回滚的用例直接调用实际初始化入口。

可用 `go test ./internal/telegram -run '^TestPollingWithSQLite$'` 单独运行 Telegram 与共用 SQLite 的集成测试。

## 避免反复触发 go fix

`gofmt` 解决排版问题；代码即使已格式化、能编译，仍可能被 `go fix` 建议改写。写新代码和自审 diff 时，先对照下面这些在本仓库实际触发过的写法，**测试夹具和生产代码同样检查**。

| 写代码时遇到的场景 | 优先写法 | 何时不这样改 |
| --- | --- | --- |
| 遍历切片，只想知道某个值是否存在 | 相等比较用 `slices.Contains(keys, k)`；按条件匹配用 `slices.ContainsFunc(items, match)`。不用维护 `found` 再 `break`。 | 需要下标、命中元素或遍历中的其他操作时，不替换为布尔判断。 |
| 切分字符串后只遍历一次 | `for line := range strings.SplitSeq(text, "\n")`，不必先用 `strings.Split` 构造整个切片。 | 还要按下标读取、取长度或复用结果时用 `strings.Split`。 |
| 从零开始，按固定上界步进 1 | 用 `for i := range n`；不需要序号时用 `for range n`。 | 若循环期间上界会变化，不能机械替换；整数 `range` 的上界只求值一次。 |
| 创建结构体后立刻给字段赋值 | 测试配置也直接写成 `cfg := config.Config{OpenViking: fixtureViking}`。 | 字段值依赖先前操作、分支或初始化顺序时，保留分步赋值。 |
| SDK 的可选字段需要指向常量的指针 | 例如 `Limit: new(10)`，不写 `ov.Int(10)`；前者仍发送显式的 10，而不是交由服务端取默认值。 | 注意指针的具体类型；需要 `*int64` 时写 `new(int64(10))`。字段未指定时仍用 `nil`。 |
| 只为提取某种错误声明目标变量 | 用 `if e, ok := errors.AsType[*MyError](err); ok { … }`，不需要错误值时用 `_`。 | 仅比较某个哨兵错误时仍用 `errors.Is`；二者判断的不是同一件事。 |

这些例子来自 PR #410 的缓存、配置夹具和 SDK 调用，以及历史提交 `e8c2fd5`、`fc6f71e`、`dfcfa8e`，不是要求全面改写旧代码。CI 若仍在 `go fix -diff ./...` 失败，先读**该提交**日志里的完整补丁，再检查本次改动有无同类写法，一次修齐。按 `go.mod` 声明的 Go 版本判断；默认仍由 GitHub Actions 做全仓检查，不新增本地全仓门槛。

## 接入工具与模型

- 新增通用工具时，在 `internal/tools/` 配套修改模型可见的描述、JSON schema 和 `Registry.Execute` 派发。Telegram 专用工具由 Bot 在回合内绑定。验证正常调用、参数错误和输出形状。需要展示进度时，使用简短的操作说明并核对 Telegram 进度消息。[工具说明](tools.md)
- 新增模型时，实现 `conversation.Model` 并在 `cmd/flashclaw/` 装配。用本地协议夹具验证补充消息使旧计划失效、已完成的工具结果仍可用、重复调用被拒绝，以及取消后停止。修改共享回合行为时，对两种既有后端运行同一组场景。

## 构建与版本

版本格式为 `v年.月.发布序号`（年份取后两位）。编号规则见[创建发布 tag](#创建发布-tag)。发布时在干净的发布 tag 上，从仓库根目录执行 `./scripts/build.sh`（可传入输出路径）。脚本将该 tag 注入二进制，并保留 Go 的 Git 提交元数据；未打发布 tag 或工作树有改动时显示 `dev`。直接用 `go build` 不会注入发布版本。

本机查询用 `./flashclaw --version`，无需配置文件。如果要核对 systemd **正在运行**的二进制，而不是磁盘上待切换的文件：

~~~sh
pid=$(systemctl show --value -p MainPID flashclaw-beta.service)
"/proc/$pid/exe" --version
~~~

### 测试部署验收

确认 GitHub 上的 `CI checks` 已通过。按 [README 快速开始](../README.md#快速开始) 准备独立测试 Bot 和独立私有数据目录，再用待验收二进制启动，确认 `--version` 返回预期版本与提交。请求 Bot 写入工作区外的临时文件，检查磁盘内容和正式回复，并在日志中核对 `Telegram reply acknowledged` 事件的 `kind` 为 `answer`。

### 创建发布 tag

Gitea 已发布到 `v26.12.12`。编号脚本只读取 `origin` 上的 tags。如果 GitHub 缺少历史 tags，脚本可能重用 Gitea 已发布的版本号。首次发布前，请核对预览的 tag 与历史发布记录，确保版本号顺延。本次 PR 无需推送历史 tags。发布工作流启用前已存在的 tags 不会自动补发 GitHub Release。启用后批量推送旧 tags 可能触发旧版本发布，且 GitHub 在一次推送超过三个 tags 时不会创建 tag push 事件。

确认 `origin` 指向 GitHub 仓库。在通过检查的最新 `origin/main` 提交上（允许 detached HEAD）从仓库根目录执行：

~~~sh
./scripts/tag-release.sh        # 只预览下一个 tag 和它指向的提交
./scripts/tag-release.sh --push # 创建 annotated tag，仅推送这个 tag
~~~

脚本按北京时间取年月（月份不补零）。在 `origin` 上把发布 tag 的年、月和序号依次按数字排序，取最后一个 tag 的序号加一；跨月、跨年不归零。只有远端没有任何发布 tag 时，序号才从 `1` 开始。例如 `v26.11.90` 和 `v26.12.47` 中最新的是 `v26.12.47`，次年 1 月发版时下一个 tag 是 `v27.1.48`。工作树必须干净，且 HEAD 等于远端 `main`。同一提交已打过发布 tag 时拒绝重复发布；不覆盖 tag、不推分支。推送后回读标签和提交；如果推送没有确认，保留本地 tag，先核对远端再处理，不要重跑或强推。

推送后，在 GitHub Actions 查看 `Release`，成功后在对应 tag 的 GitHub Release 下载 [Fedora x86_64 RPM](rpm.md#下载-rpm) 和 [Debian／Ubuntu amd64 DEB](deb.md#下载-deb)。构建、校验和发布在同一个 Job 内执行，不再上传和下载中间产物。两个包都构建并校验成功后，生成按安装包原文件名记录的 `SHA256SUMS`，再将三份文件一同上传到 GitHub Release。两个包从相同的发布提交构建，并安装该提交的源码快照。打包前调用 GitHub 生成本版 Release 说明，并从 GitHub 收集有正文的历史正式 Release，每个版本保存一个 `vX.Y.Z.md`。不查 Gitea，也不根据提交补写；缺正文的历史版本跳过。两个包都安装同一份 `/usr/share/flashclaw/changelog/`，与源码快照分开。最终发布直接使用打包前取到的本版说明，不重新生成。GitHub 请求失败时终止发布，不发布不完整的历史。发布 Job 具备 `contents: write`；只在收集说明、创建 Release 两步显式传入 `GH_TOKEN`，不把凭据传给构建脚本。

本地直接运行打包脚本不请求 GitHub；如需随包带上已有 Changelog，给两个脚本设置 `RELEASE_CHANGELOG`，值为存放这些版本文件的目录绝对路径。
