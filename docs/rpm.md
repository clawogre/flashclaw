# Fedora RPM 安装和升级

## 下载 RPM

GitHub Release 提供 Fedora x86_64 的 RPM；Debian／Ubuntu 请使用 [DEB](deb.md)。私有仓库需要有仓库访问权限的 GitHub 账号。使用 GitHub CLI 登录，指定要安装的发布 tag，在下载目录执行：

~~~bash
gh auth login --hostname github.com
tag='vYY.M.N' # 替换成 Releases 中的实际 tag
file="flashclaw-${tag#v}-1.x86_64.rpm"
download_dir=$(mktemp -d) && cd "$download_dir" &&
  gh release download "$tag" --repo clawogre/flashclaw --pattern "$file" &&
  gh release download "$tag" --repo clawogre/flashclaw --pattern SHA256SUMS &&
  checksum=$(awk -v file="$file" '
    NF == 2 && $2 == file { line = $0; ++n }
    END { if (n != 1) exit 1; print line }
  ' SHA256SUMS) &&
  printf '%s\n' "$checksum" | sha256sum --check --strict
~~~

每次下载都使用新目录，只校验本次要安装的 `$file`。命令成功并显示该文件 `OK` 后，留在这个目录继续安装；下载失败、缺少该文件的校验记录或校验失败时，不要安装。

只有在确认目标是**未提供 `SHA256SUMS` 的旧 Release** 时，才用下面的命令仅下载安装包（沿用上面设置的 `tag` 和 `file`）：

~~~bash
download_dir=$(mktemp -d) && cd "$download_dir" &&
  gh release download "$tag" --repo clawogre/flashclaw --pattern "$file"
~~~

## 首次安装

在 amd64 Fedora 上安装下载好的 RPM：

~~~bash
sudo dnf install "./$file"
~~~

RPM 安装 `/usr/bin/flashclaw` 和系统服务 `flashclaw.service`，一次性初始化 `/root/flashclaw/`。`$HOME` 在这里固定指 root 的家目录，不按 sudo 调用者推断。安装只放配置模板 `workspace/flashclaw.yaml.example` 和默认提示词，不创建正式配置，不启动服务，也不设置开机自启。

~~~bash
sudo install -m 0600 /root/flashclaw/workspace/flashclaw.yaml.example /root/flashclaw/data/flashclaw.yaml
sudoedit /root/flashclaw/data/flashclaw.yaml
# 仅在选择 Codex OAuth 时需要登录：
sudo /usr/bin/flashclaw --workspace /root/flashclaw/workspace --data-dir /root/flashclaw/data login
sudo systemctl start flashclaw.service
# 确认可用后，按需设置开机自启：
sudo systemctl enable flashclaw.service
~~~

首次启动会自动创建数据库。配置和凭据留在 `data/`，不要提交到 Git。详见[数据目录布局](configuration.md#独立运行数据目录)。服务以 root 运行，其文件和 Shell 工具也以 root 权限执行；只应开放给信任的 Telegram 用户。已有手工部署不会被 RPM 接管或迁移。不要让两个实例用同一生产 Bot token 同时轮询。

## Codex 重新登录

Telegram 提示 `codex_login_required` 时，请在服务所在的主机上重新登录。默认 RPM 服务以 root 运行，使用以下命令：

~~~bash
sudo /usr/bin/flashclaw --workspace /root/flashclaw/workspace --data-dir /root/flashclaw/data login
~~~

如果覆盖过服务的启动配置，以当前实例的系统用户、工作目录和 `ExecStart` 为准：保留原有的 `--workspace`、`--data-dir` 参数，把 `login` 加在末尾。不要为了重新登录把正式配置复制回工作区，也不要分享一次性登录码。早期未设置 `--data-dir` 的实例先参照[配置与启动](configuration.md)核对升级后的数据目录。

## 查看版本变更

GitHub 发布的 RPM 和 DEB 一样，安装后可离线查看 [`/usr/share/flashclaw/changelog/`](deb.md#查看版本变更)。

## 升级及验收

**从旧双库升级到单库的这一次，不要在服务运行中直接安装。** 先停服并[按空库切换说明备份](sqlite-cutover.md)，安装新版后再启动，新版会建空库，不导入旧数据。后续同一布局下，若目标版本有表结构迁移，先停服备份，再按[单库升级步骤](sqlite-cutover.md#以后升级已启用的单库)安装并启动新版。没有表结构迁移的常规升级按下文操作。

按[下载步骤](#下载-rpm)选择并下载目标版本，然后安装：

~~~bash
sudo dnf install "./$file"
~~~

包升级替换 RPM 自带的程序、服务单元、模板源和[源码快照](deb.md#查看运行版本的源码)，不覆盖 `/root/flashclaw/` 中的内容。升级事务重载 systemd 后只重启**正在运行**的服务；停着的不启动，两种情况下都不改自启。删除 RPM 时停止并移除服务，保留 `/root/flashclaw/`。如果升级重启失败，DNF 不会自动回滚程序或 SQLite；检查 `systemctl status flashclaw.service` 与 `journalctl -u flashclaw.service`。

用两版 RPM 和一个独立的测试 Bot 在干净的 amd64 Fedora 验收：

1. 首装后 `systemctl is-active flashclaw.service` 为 `inactive`、`systemctl is-enabled flashclaw.service` 为 `disabled`；模板和目录已创建，正式 YAML 不存在。
2. 填配置后直接启动，确认 Telegram 能收发，并且 `data/database/` 自动出现 `flashclaw.sqlite3`。记录 `flashclaw --version`、配置的 SHA-256、自启状态和 `systemctl show flashclaw.service -p InvocationID`。
3. 在两版都使用同一存储布局的前提下，运行中安装第二版。核实版本与 invocation 更新，有新的轮询启动日志，配置 SHA-256、自启状态和已有历史不变。
4. 用快照或另一台测试主机重复升级，先停止服务。确认它升级后仍停着；卸载后核实配置、工作区和数据仍在。

## 发布

按[开发指南](development.md#创建发布-tag)推送一个新版本 tag 后，GitHub Actions 在 Fedora 45 容器中验证该 tag 对应的提交可从 `origin/main` 到达，运行 `scripts/test-rpm-init.sh`，并构建和验证同一提交的 RPM 和 DEB。同一作业在两种安装包都验证通过后创建同名 GitHub Release，并附上 `flashclaw-<版本>-1.x86_64.rpm`、`flashclaw_<版本>-1_amd64.deb` 和 `SHA256SUMS`。已有同名 Release 不会被覆盖。发布流程不部署服务。

RPM 版本去掉发布 tag 的 `v` 前缀。二进制的 `flashclaw --version` 仍显示带 `v` 的版本及提交。

## 本地构建与诊断

在 Linux x86_64 或 aarch64 打包机上准备 Go、Git、Bash、`rpm-build` 和 `systemd-rpm-macros`，使用机器原生架构。仅 amd64 Fedora 是当前安装验收目标。以下命令从干净的发布 tag 运行，输出放在工作树外：

~~~bash
./scripts/test-rpm-init.sh
./scripts/build-rpm.sh /path/to/existing/output
rpm -qpl /path/to/existing/output/flashclaw-26.12.7-1.x86_64.rpm
rpm -qp --scripts /path/to/existing/output/flashclaw-26.12.7-1.x86_64.rpm
~~~

分发前确认软件分发许可、签名与可见范围。
