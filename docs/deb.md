# Debian／Ubuntu DEB 安装和升级

## 下载 DEB

GitHub Release 提供 amd64 DEB。不需要添加 APT 源。私有仓库需要先用有仓库访问权限的账号登录 GitHub CLI。

```bash
tag='vYY.M.N' # 替换成 Releases 中的实际 tag
file="flashclaw_${tag#v}-1_amd64.deb"
download_dir=$(mktemp -d) && cd "$download_dir" &&
  gh release download "$tag" --repo clawogre/flashclaw --pattern "$file" &&
  gh release download "$tag" --repo clawogre/flashclaw --pattern SHA256SUMS &&
  checksum=$(awk -v file="$file" '
    NF == 2 && $2 == file { line = $0; ++n }
    END { if (n != 1) exit 1; print line }
  ' SHA256SUMS) &&
  printf '%s\n' "$checksum" | sha256sum --check --strict
```

每次下载都使用新目录，只校验本次要安装的 `$file`。命令成功并显示该文件 `OK` 后，留在这个目录继续安装；下载失败、缺少该文件的校验记录或校验失败时，不要安装。

只有在确认目标是**未提供 `SHA256SUMS` 的旧 Release** 时，才用下面的命令仅下载安装包（沿用上面设置的 `tag` 和 `file`）：

```bash
download_dir=$(mktemp -d) && cd "$download_dir" &&
  gh release download "$tag" --repo clawogre/flashclaw --pattern "$file"
```

## 安装与初始化

在使用 systemd 的 amd64 Debian／Ubuntu 上，在下载目录执行：

```bash
sudo apt install "./$file"
flashclaw --version
```

DEB 安装 `/usr/bin/flashclaw` 和系统服务 `flashclaw.service`。和 [RPM](rpm.md) 一样，首次安装只初始化 `/root/flashclaw/` 和示例文件，不创建正式配置，不启动服务，也不设置开机自启。服务默认以 root 运行；只应授权信任的用户访问助手。配置、模型登录和手动启动步骤见 [RPM 指南的首次安装](rpm.md#首次安装)；其中系统路径和服务命令也适用于 DEB。首次启动会自动创建数据库。不要让两个实例使用同一个生产 Bot token 同时轮询。

## 升级与卸载

**从旧双库升级到单库的这一次，**先停服并按[空库切换说明](sqlite-cutover.md)备份，再安装并启动新版。

下载新版 DEB 后，再次执行 `sudo apt install "./$file"`（`file` 换成新版文件名）。升级替换包内文件，只重启升级前正在运行的 FlashClaw 服务，不改变开机自启状态。`sudo apt remove flashclaw` 移除程序、服务和随包源码。两种操作都保留 `/root/flashclaw/` 内的工作区、配置、记忆、凭据和数据库；若新版有数据库迁移，升级前仍应做一致备份。

## 查看版本变更

通过 GitHub 发布工作流构建的 RPM 和 DEB 都把发布说明安装在 `/usr/share/flashclaw/changelog/vX.Y.Z.md`，每个版本一个文件。只收录本版和 GitHub 上有正文的历史正式版本；没有正文的版本不补写。升级时随包更新，卸载时随包删除。

## 查看运行版本的源码

RPM 和 DEB 都将发布提交的全部 Git 跟踪文件安装到 `/usr/share/flashclaw/source/`，包括隐藏文件、文档、测试和符号链接。不含 `.git`、历史或本地未提交内容。`/usr/share/flashclaw/source.commit` 标明提交；可与 `flashclaw --version` 核对。这个目录由包管理，不要在其中存放或修改自己的文件。升级会替换包内的源码，移除新版不再包含的旧文件；卸载也会移除包内源码。

当提交与当前进程一致时，FlashClaw 的提示会告知这个路径。它可以按需用 `read_file` 读取绝对路径，例如 `/usr/share/flashclaw/source/cmd/flashclaw/main.go`。源码不会自动加载进模型上下文，也不是 FlashClaw 的工作区。
