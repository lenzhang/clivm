# CLIVM

[English](README.md) · [简体中文](README.zh-CN.md)

[![许可证 MPL-2.0](https://img.shields.io/badge/license-MPL--2.0-blue.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg)](go.mod)
[使用文档](https://lenzhang.github.io/clivm/docs.html) · [在线演示](https://lenzhang.github.io/clivm/)

CLIVM 让编程 Agent 在本机验证刚构建的 **macOS、Windows、iOS、Android 和 HarmonyOS / OpenHarmony** 应用。Agent 在后台启动目标系统、安装应用、操作界面，全程不占用你的鼠标、键盘和屏幕。运行 `clivm share` 即可生成浏览器预览链接，接管同一会话并将问题复现步骤导出为 YAML。

![macOS 桌面和 Android 手机上并排运行的 Verify Lab](./site/assets/demos/hero-dual-poster.png)

- **按语义定位控件。** Agent 读取控件树，用简短的控件编号执行操作。在 Android 15 ARM64 模拟器上，FastUI 单次读取耗时 **2.66 ms**，同一环境下 `uiautomator dump` 耗时 1,904 ms，速度相差约 **715 倍**。
- **核对实际写入的数据。** 模拟弱网或单次 HTTP 请求失败，再查询应用沙盒内的 SQLite 数据库，确认应用保存了什么。
- **把现场交给同事。** 测试人员在浏览器中接管操作时，Agent 暂停输入。交还控制权后，Agent 可以重新读取界面，回放导出的复现步骤。

## 快速安装

在 macOS 或 Linux 上，进入 CLIVM 源码目录以外的任意目录执行以下命令。

```sh
curl -fsSL https://raw.githubusercontent.com/lenzhang/clivm/main/site/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
clivm doctor
```

脚本下载最新发布包，使用 `checksums.txt` 校验 SHA-256。安装预编译版本无需 Go。若无可用发布包，脚本会用 Git 克隆仓库并用 Go 1.25+ 编译。Windows 用户可从 [GitHub Releases](https://github.com/lenzhang/clivm/releases) 下载并解压对应的 ARM64 或 AMD64 ZIP 文件。

通过 `CLIVM_BIN_DIR` 指定安装目录。若目录中已有名为 `clivm` 的脚本，安装程序会停止。仅在确认需要覆盖时传入 `--force` 或设置 `CLIVM_FORCE=1`。

在 CLIVM 仓库根目录执行 `sh ./site/install.sh` 会直接编译本地源码。添加 `--release` 可优先下载发布包。也可以用 Go 1.25+ 将三个命令编译到仓库的 `bin/` 目录。

```sh
mkdir -p bin
go build -trimpath -o ./bin/ ./cmd/clivm ./cmd/clivmd ./cmd/clivm-relay
export PATH="$PWD/bin:$PATH"
```

## 配置宿主机

先运行 `clivm doctor` 检查依赖，再选择目标平台执行对应的配置命令。下表以搭载 Apple 芯片的 Mac 为例。可运行的目标系统取决于宿主机、开发工具和可用镜像。

| 目标平台 | 配置命令 | 准备工作 |
| --- | --- | --- |
| Android | `clivm setup --target android` | 安装 Android SDK，创建测试用 AVD（`CLIVM_ANDROID_AVD`），可选配 [FastUI](native/android-fastui/) |
| iOS | `clivm setup --target ios` | 在 Xcode 中安装模拟器运行时，设置 `CLIVM_IOS_TEMPLATE_UDID`，用 WebDriverAgent 操作界面 |
| macOS | `clivm setup --target macos --dir ./templates/macos` | 为 `unixnu-virt` 准备 UniXNU 模板。默认的 `apple-vz` 使用 [VZ 运行器](native/macos-vz-runner/)和[虚拟机内的辅助程序](native/macos-helper/)，两者均随 Apple 芯片版发布包提供 |
| Windows | `clivm setup --target windows --dir ./templates/windows` | 安装 QEMU 和 swtpm，设置 `CLIVM_WIN_FIRMWARE`，准备装有辅助程序的 Windows ARM64 镜像 |
| HarmonyOS / OpenHarmony | `clivm setup --target harmonyos` | 准备 QEMU 和 `qemu-img`，配置命令会下载 OpenHarmony 镜像和 `hdc` 工具 |

测试标准 `.hap` 应用时，默认的 **`openharmony-qemu` 无需安装 DevEco Studio，也无需登录华为账号**。如需验证商业版 HMS Kits，请配置 DevEco 模拟器，运行 `clivm up --provider deveco-emu`。详见[平台配置指南](https://lenzhang.github.io/clivm/docs.html#install)。

## 60 秒走完一次验证流程

先构建调试包，在应用仓库根目录执行 `clivm init` 生成 `clivm.yaml`。启动前核对 `target`、`app_id` 和 `artifact_path`。下方的 Skill 安装命令会为当前用户的 Claude Code、Codex、Antigravity、Cursor 和 ZCode 配置 CLIVM。

```sh
clivm init
clivm skill install --all
clivm up
clivm capabilities
clivm ui --interactive
```

**核验数据写入。** 以 [Android 版 Verify Lab](apps/verify-lab/android/) 为例，输入任务名并点击 **Add Task**。每次读取控件树后，用当前的输入框和按钮编号分别替换 `@e1` 和 `@e3`。最后一条查询应返回 `Demo`。示例要求 APK 可调试，宿主机和模拟器均有 `sqlite3`。导出 MP4 还需要带 libx264 的 FFmpeg。

```sh
clivm record start --fps 15
clivm act type @e1 "Demo" --wait ack
clivm ui --interactive
clivm act tap @e3 --action-id add-1 --until "visible:Last: Added Demo" --timeout 3s
clivm state roots
clivm state sql --source sandbox --root @sandbox --db verifylab.db \
  'SELECT title FROM tasks ORDER BY id DESC LIMIT 1'
clivm record stop run.mp4 --strip frames.png
```

**验证失败重试。** 如果应用会请求 `/orders`，先将测试客户端指向 `clivm net status` 返回的代理或网关。设置弱网并让第一次请求返回 500，在应用中重试后再清除规则。

```sh
clivm net status
clivm net throttle weak
clivm net mock --path /orders --method GET --status 500 --body '{}' --hits 1
# 打开订单页，等请求失败后点击重试。
clivm net traces --since 0
clivm net clear
clivm net throttle normal
```

**记录问题现场。** 执行 `clivm share --mode interactive --ttl 15m`，在浏览器中打开链接。服务默认仅监听本机回环地址，跨设备访问需[配置局域网监听或中继](https://lenzhang.github.io/clivm/docs.html#publish)。导出文件可能包含输入的文本，请使用测试数据。等同事接管、复现问题并交还控制权后，先导出操作步骤，再结束分享。

```sh
clivm share --export-repro repro.yaml
clivm share --stop
clivm down
```

检查 YAML 内容，在新会话中恢复初始数据后，运行 `clivm do repro.yaml` 回放操作。

## 架构与仓库目录

使用默认本地套接字时，CLI 首次连接会自动启动 `clivmd`。守护进程维护会话状态，确保同一时间只有一方能向虚拟设备发送输入。运行环境提供程序（Provider）从写时复制模板启动系统，适配器负责读取控件、发送输入和查询应用状态。

| 路径 | 职责 |
| --- | --- |
| [cmd/](cmd/) | 命令行工具、本地守护进程和可选的远程预览中继 `clivm-relay` |
| [internal/](internal/) | 核心协议、宿主机配置、存储、运行环境、适配器和验证引擎 |
| [native/](native/) · [sdk/app-bridge/](sdk/app-bridge/) | 平台辅助程序和可选的应用内调试探针 |
| [apps/verify-lab/](apps/verify-lab/) · [site/](site/) | 示例应用、演示录屏、文档和安装脚本 |

延伸阅读包括[架构规范](docs/ARCHITECTURE_V0_2.md)、[Agent 操作指南](skills/clivm/SKILL.md)和[贡献指南](AGENTS.md)。

## 许可证

CLIVM 采用 [Mozilla Public License 2.0](LICENSE)。对外分发 CLIVM 时，须按 MPL-2.0 向接收者提供受许可文件的源代码，包括你对这些文件的修改。许可证还包含贡献者专利授权和专利诉讼反制条款。

用 CLIVM 测试商业应用，或在 `#if DEBUG` 下链接 [sdk/app-bridge](sdk/app-bridge/)，**无需公开你独立编写的应用源文件**。MPL 的义务以文件为界，适用于包含 MPL 代码的文件。详见 [Mozilla 常见问题](https://www.mozilla.org/en-US/MPL/2.0/FAQ/)。
