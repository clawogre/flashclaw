# RPM 分发

在 Linux x86_64 或 aarch64 打包机上准备 Go、Git、Bash 和 `rpm-build`（包含 `rpmbuild`）。从干净的发布 tag 构建，使用该机器的原生架构，不交叉打包。以下命令需从仓库根目录执行，输出目录应位于工作树之外：

~~~bash
./scripts/build-rpm.sh /path/to/existing/output
rpm -qpl /path/to/existing/output/flashclaw-26.11.2-1.x86_64.rpm
~~~

RPM 版本去掉发布 tag 的 `v` 前缀；例如 tag `v26.11.2` 对应 RPM `26.11.2-1`，二进制的 `flashclaw --version` 仍显示带 `v` 的版本和提交。RPM 只安装 `/usr/bin/flashclaw` 并声明 Bash 依赖，不写配置、工作区或数据库，也不安装或重启 systemd 服务。

先在隔离的目标发行版机器验证包内容、依赖、安装、升级、卸载和 `flashclaw --version`。项目尚未声明许可证；发布前确认项目及依赖的分发许可、签名要求，以及 Gitea 软件包的可见范围（不要假定它会继承私有源码仓库的权限）。

## 上传到 Gitea 软件包

将已验证的 RPM 用 [Gitea RPM Registry](https://docs.gitea.com/usage/packages/rpm) 的上传端点发布。下面的命令会提示输入密码或具备软件包写权限的 token；不要把 token 放进命令、日志或仓库。

~~~bash
curl --fail-with-body --user "$GITEA_USER" \
  --upload-file /path/to/existing/output/flashclaw-26.11.2-1.x86_64.rpm \
  https://git.wolfogre.com/api/packages/clawogre/rpm/upload
~~~

Gitea 返回 201 表示写入成功。409 表示已有相同包；先核对，不覆盖或删除旧包。仓库地址为 `https://git.wolfogre.com/api/packages/clawogre/rpm.repo`；私有包须按 Gitea 说明为 DNF 客户端配置认证。配置后 `dnf install flashclaw` 安装最新版本。
