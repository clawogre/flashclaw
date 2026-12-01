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

直接下载链接由 [Gitea Generic Package Registry](https://docs.gitea.com/usage/packages/generic/) 提供，不需要注册 RPM 软件源。以 `clawogre/flashclaw` 的一个版本为例：

~~~bash
version=26.12.7
file="flashclaw-$version-1.x86_64.rpm"
url="https://git.wolfogre.com/api/packages/clawogre/generic/flashclaw/$version/$file"
curl --fail-with-body --user "$GITEA_USER" --upload-file "$file" "$url"
~~~

`curl` 交互式提示输入密码或有写包权限的 token；不要把 token 放进命令行、下载链接、日志或仓库。HTTP 201 表示上传成功；遇到 409 先比对现有文件，不覆盖或删除已有版本。发布时重新下载校验 SHA-256，并从验收主机确认链接不需要额外认证，才能直接 `dnf install "$url"`。如果包必须保持私有且 DNF 无法直接认证，先用 `curl --user "$GITEA_USER" --output "$file" "$url"` 下载再 `sudo dnf install "./$file"`；这时不能声称已达到「只用直链即可安装」的验收条件。
