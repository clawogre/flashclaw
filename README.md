# FlashClaw

一个用 Go 编写的轻量个人助理项目。

## 目录结构

参考 [golang-standards/project-layout](https://github.com/golang-standards/project-layout) 和 Go 官方的 [Organizing a Go module](https://go.dev/doc/modules/layout)。只使用当前需要的目录，不照搬完整模板。

- `cmd/flashclaw/`：程序入口，负责配置加载和组件装配。
- `internal/`：仅供本模块使用的实现。首版按需区分对话逻辑、Telegram 接入和模型接入；测试放在被测包旁。

等实际功能需要时再新增持久化、脚本和部署目录。没有供外部模块复用的包时不建 `pkg/`，也不提前建立空目录。
