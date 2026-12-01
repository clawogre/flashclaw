# Fedora RPM 安装和升级

## 首次安装

在 amd64 Fedora 上使用版本固定的 RPM 下载链接：

~~~bash
sudo dnf install '<第一个版本的 RPM 下载链接>'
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

配置和凭据留在 `data/`，不要提交到 Git。详见[数据目录布局](configuration.md#独立运行数据目录)。服务以 root 运行，其文件和 Shell 工具也以 root 权限执行；只应开放给信任的 Telegram 用户。已有手工部署不会被 RPM 接管或迁移。不要让两个实例用同一生产 Bot token 同时轮询。

## Codex 重新登录

Telegram 提示 `codex_login_required` 时，请在服务所在的主机上重新登录。默认 RPM 服务以 root 运行，使用以下命令：

~~~bash
sudo /usr/bin/flashclaw --workspace /root/flashclaw/workspace --data-dir /root/flashclaw/data login
~~~

如果覆盖过服务的启动配置，以当前实例的系统用户、工作目录和 `ExecStart` 为准：保留原有的 `--workspace`、`--data-dir` 参数，把 `login` 加在末尾。不要为了重新登录把正式配置复制回工作区，也不要分享一次性登录码。未设置这两个参数的旧布局可用相同的系统用户，从服务工作目录运行 `flashclaw login`。

## 升级及验收

~~~bash
sudo dnf install '<第二个版本的 RPM 下载链接>'
~~~

包升级只替换 RPM 自带的程序、服务单元和模板源，不覆盖 `/root/flashclaw/` 中的内容。升级事务重载 systemd 后只重启**正在运行**的服务；停着的不启动，两种情况下都不改自启。删除 RPM 时停止并移除服务，保留 `/root/flashclaw/`。如果升级重启失败，DNF 不会自动回滚程序或 SQLite；检查 `systemctl status flashclaw.service` 与 `journalctl -u flashclaw.service`，有数据库迁移时先做一致备份。

用两版 RPM 和一个独立的测试 Bot 在干净的 amd64 Fedora 验收：

1. 首装后 `systemctl is-active flashclaw.service` 为 `inactive`、`systemctl is-enabled flashclaw.service` 为 `disabled`；模板和目录已创建，正式 YAML 不存在。
2. 填配置并启动，确认轮询和 Telegram 来回，在 `data/database/` 看到数据库。记录 `flashclaw --version`、配置的 SHA-256、自启状态和 `systemctl show flashclaw.service -p InvocationID`。
3. 运行中安装第二版。核实版本与 invocation 更新，有新的轮询启动日志，配置 SHA-256、自启状态和已有历史不变。
4. 用快照或另一台测试主机重复升级，先停止服务。确认它升级后仍停着；卸载后核实配置、工作区和数据仍在。

## 构建

在 Linux x86_64 或 aarch64 打包机上准备 Go、Git、Bash、`rpm-build` 和 `systemd-rpm-macros`，使用机器原生架构。仅 amd64 Fedora 是当前安装验收目标。以下命令从干净的发布 tag 运行，输出放在工作树外：

~~~bash
./scripts/test-rpm-init.sh
./scripts/build-rpm.sh /path/to/existing/output
rpm -qpl /path/to/existing/output/flashclaw-26.12.7-1.x86_64.rpm
rpm -qp --scripts /path/to/existing/output/flashclaw-26.12.7-1.x86_64.rpm
~~~

RPM 版本去掉发布 tag 的 `v` 前缀；二进制 `flashclaw --version` 仍显示带 `v` 的版本及提交。分发前确认软件分发许可、签名与可见范围；不能假定软件包继承源码仓库的可见性。

## 上传到 Gitea Generic Packages

FlashClaw 发布到 `clawogre/flashclaw` 的 [Gitea Generic Package Registry](https://docs.gitea.com/usage/packages/generic/)，不需要注册 RPM 软件源。先按[开发指南](development.md#创建发布-tag)发布 tag。用包含 `publish-rpm.sh` 的源码检出运行下面的命令，将干净的 tag 检出和已有的输出目录作为参数（输出目录应在 tag 检出之外）：

~~~bash
./scripts/publish-rpm.sh v26.12.8 /path/to/tag-checkout /path/to/rpm-output
./scripts/publish-rpm.sh --publish v26.12.8 /path/to/tag-checkout /path/to/rpm-output
~~~

两种模式都会确认本地附注标签和 `origin` 的标签一致、检出的提交正是该标签指向的提交。默认只构建或检查已有 RPM，不访问 Package Registry；`--publish` 才会上传。发布前通过环境配置有 `write:package` 权限的 `GITEA_PACKAGE_TOKEN`，不要把令牌放进命令行、下载链接、日志或仓库。重复执行时保留已校验的本地 RPM（重建的 RPM 不保证字节相同）。远端同名文件 SHA-256 一致时不再上传；不一致时停止，不覆盖、不删除。上传后会重新下载并校验 SHA-256。脚本不会打 tag、安装构建依赖、部署或重启服务。

下载 URL 的格式为 `https://git.wolfogre.com/api/packages/clawogre/generic/flashclaw/<版本>/<RPM 文件名>`（URL 中的版本不带 `v`）。是否可用 `dnf install "$url"` 取决于能否匿名下载；发布脚本的认证回下载不代表该链接对匿名用户开放。私有包先用 `curl --fail --user "$GITEA_USER" --output "$file" "$url"` 下载，在提示时输入有读包权限的令牌，再用 `sudo dnf install "./$file"` 安装。
