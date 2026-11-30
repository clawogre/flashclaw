# 开发指南

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现，包含对话逻辑、Telegram、模型和 SQLite 存储；测试放在被测包旁。
- `examples/workspace/`：可复制的工作区模板，只放占位配置、默认提示和预留目录，不放实际实例的数据或凭据。

没有供外部模块复用的包时不建 `pkg/`。

## 验证与生成代码

提交前运行 `./scripts/check.sh`（依赖 Bash、Go、Git 和 ShellCheck）。它依次检查 Go 格式、`go vet`、仓库中所有已跟踪的 Shell 脚本语法与 ShellCheck，以及全量竞态测试；不需要配置模型或 Telegram 凭据。新建脚本先用 `git add` 加入索引才会纳入检查。

只运行测试：`go test -race ./...`。集成测试在本机模拟 Telegram API 和模型，使用临时 SQLite 数据库。修改 SQL 后，用 sqlc v1.31.1 运行 `sqlc generate` 并一并提交生成代码。

## 构建与版本

版本格式为 `v年.月.当月序号`，年份取后两位，序号每月从 `1` 起。发布时在干净的发布 tag 上，从仓库根目录执行 `./scripts/build.sh`（可传入输出路径）。脚本将该 tag 注入二进制，并保留 Go 的 Git 提交元数据；未打发布 tag 或工作树有改动时显示 `dev`。直接用 `go build` 不会注入发布版本。

本机查询用 `./flashclaw --version`，无需配置文件。如果要核对 systemd **正在运行**的二进制，而不是磁盘上待切换的文件：

~~~sh
pid=$(systemctl show --value -p MainPID flashclaw-beta.service)
"/proc/$pid/exe" --version
~~~

### 创建发布 tag

在测试通过的 `origin/main` 提交上（允许 detached HEAD）从仓库根目录执行：

~~~sh
./scripts/tag-release.sh        # 只预览下一个 tag 和它指向的提交
./scripts/tag-release.sh --push # 创建 annotated tag，仅推送这个 tag
~~~

脚本按北京时间取年月，从远端该月最大序号加一（没有则从 `1` 开始），要求工作树干净且 HEAD 等于远端 `main`。同一提交已打过发布 tag 时拒绝重复发布；不覆盖 tag、不推分支。推送后回读标签和提交；如果推送没有确认，保留本地 tag，先核对远端再处理，不要重跑或强推。
