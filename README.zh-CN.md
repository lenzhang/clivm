# CLIVM

[English](README.md) · [简体中文](README.zh-CN.md)

[![许可证 MPL-2.0](https://img.shields.io/badge/license-MPL--2.0-blue.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg)](go.mod)
[使用文档](https://lenzhang.github.io/clivm/docs.html) · [在线演示](https://lenzhang.github.io/clivm/)

CLIVM 让编程 Agent 在本机验证刚构建的 **macOS、Windows、iOS、Android 和 HarmonyOS / OpenHarmony** 应用。Agent 在后台启动目标系统、安装应用、操作界面，全程不占用你的鼠标、键盘和屏幕。运行 `clivm share` 即可生成浏览器预览链接，接管同一会话并将问题复现步骤导出为 YAML。

![macOS 桌面和 Android 手机上并排运行的 Verify Lab](./site/assets/demos/hero-dual-poster.png)

- **几秒就绪。** `clivm up` 从保存的内存接着运行已开机的系统。Windows 和 OpenHarmony 约 2.4 秒就能用上你的应用，完整开机则要 15 秒和 12 秒。
- **接近 60 帧的远程画面。** 在分享页面拖动窗口、滚动列表依然流畅。画面由 Apple 媒体引擎硬件压缩，静止时不传输数据。
- **不接 iPhone 也能测真机包（实验功能）。** 在虚拟机里的 iOS 上直接安装 `.ipa`，临时签名（ad hoc）的包即可。每台手机都有自己的网络和数据，可以同时运行多台相同配置的手机。详见[测试 iOS 真机包](#不接-iphone-测试-ios-真机包实验功能)。
- **五端直接读取原生语义控件树。** Agent 用 `clivm ui` 获取控件引用，按引用执行操作，无需每一步都截图交给视觉模型识别。
- **复用预装应用。** 登录后保存快照，后续可从同一份快照并行启动独立会话，也可通过写时复制在本地克隆快照。
- **核对实际写入的数据。** 模拟弱网或单次 HTTP 请求失败，再查询应用沙盒内的 SQLite 数据库，确认应用保存了什么。
- **把现场交给同事。** 测试人员在浏览器中接管操作时，Agent 暂停输入。交还控制权后，Agent 可以重新读取界面，回放导出的复现步骤。

## 性能

| 目标系统 | 快速启动的 `clivm up` | 完整开机 | 分享页面拖动 |
| --- | --- | --- | --- |
| Windows 11 | **2.4 秒** | 15 秒 | 58–59 帧/秒，3.2 Mbit/s |
| OpenHarmony | **2.4 秒** | 12 秒 | 57–58 帧/秒，0.9 Mbit/s |
| HarmonyOS（DevEco 模拟器） | **6 秒** | 26 秒 | 58–59 帧/秒，5.9 Mbit/s |
| Android（模拟器） | **5 秒** | 20 秒 | 45–59 帧/秒，1.5–2.7 Mbit/s |
| Android（[apksim](skills/clivm/references/onboarding-and-templates.md#apksim)，实验功能） | **2.5 秒**，无需开机 | – | – |
| iOS 模拟器（配合 [baguette](https://github.com/tddworks/baguette)） | – | 15 秒 | 57–59 帧/秒，2.4–2.8 Mbit/s |
| 虚拟机里的 iOS，用于真机包（[vphone](skills/clivm/references/onboarding-and-templates.md#vphone)，实验功能） | **5–7 秒** | 25 秒 | 42 帧/秒，2.4 Mbit/s |
| macOS（未装应用） | 从快照恢复 **8 秒** | 18 秒 | – |

2026-12-23 至 24 日实测于 M5 Pro、64 GB 内存的 Mac（macOS 27.2），测试时机器上还有其他任务。时间为多次运行的典型值，从执行 `clivm up` 算起，到应用稳定运行 1 秒为止；主机繁忙时会更久。快速启动需为每个目标系统设置一次，见[快照与快速启动](#预装应用快照与零拷贝克隆)。读取一次 Android 控件树，FastUI 需 2.66 毫秒，`uiautomator dump` 需 1,904 毫秒。

## 快速安装

在 macOS 或 Linux 上，进入 CLIVM 源码目录以外的任意目录执行以下命令。

```sh
curl -fsSL https://raw.githubusercontent.com/lenzhang/clivm/main/site/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
clivm doctor
```

脚本下载最新发布包，使用 `checksums.txt` 校验 SHA-256。安装预编译版本无需 Go。若无可用发布包，脚本会用 Git 克隆仓库并用 Go 1.25+ 编译。Windows 用户可从 [GitHub Releases](https://github.com/lenzhang/clivm/releases) 下载并解压对应的 ARM64 或 AMD64 ZIP 文件。

**iOS 功能需要 v0.8.0 或更高版本**，包括通过 baguette 操作界面，以及在虚拟 iPhone 上运行真机包。用 `clivm version` 查看当前版本，用 `clivm upgrade` 安装最新版本。

通过 `CLIVM_BIN_DIR` 指定安装目录。若目录中已有名为 `clivm` 的脚本，安装程序会停止。仅在确认需要覆盖时传入 `--force` 或设置 `CLIVM_FORCE=1`。

在 CLIVM 仓库根目录执行 `sh ./site/install.sh` 会直接编译本地源码。添加 `--release` 可优先下载发布包。也可以用 Go 1.25+ 将三个命令编译到仓库的 `bin/` 目录。

```sh
mkdir -p bin
go build -trimpath -o ./bin/ ./cmd/clivm ./cmd/clivmd ./cmd/clivm-relay
export PATH="$PWD/bin:$PATH"
```

### 版本与升级

**v0.4.0 及以上版本** — 运行 `clivm version`，检查 CLI 与本机正在运行的 `clivmd` 版本是否一致。运行 `clivm upgrade` 下载、校验并安装最新版，同时更新已安装的 Agent Skill。升级不会中断现有会话。

**v0.3.0** — 重新执行上面的 `curl` 安装命令，等所有会话结束后重启仍在运行的 `clivmd`。如果使用了 Agent Skill，请运行 `clivm skill install --all`。安装脚本会保留原有的 `~/.clivm/host.json`、镜像和模板。

## 配置宿主机

`clivm doctor` 按平台分别列出 `boot`、`deploy`、`screenshot`、`interact` 和 `sqlite` 五项任务的就绪状态及缺失的依赖。根据所需任务选择配置命令。下表以搭载 Apple 芯片的 Mac 为例。

| 目标平台 | 配置命令 | 准备工作 |
| --- | --- | --- |
| Android | `clivm setup --target android` | 安装 Android SDK，创建测试用 AVD（`CLIVM_ANDROID_AVD`）。[`clivm-fastui.jar`](native/android-fastui/) 为可选组件，未安装时用 UI Automator 读取控件树。 |
| iOS | `clivm setup --target ios` | 在 Xcode 中安装模拟器运行时，设置 `CLIVM_IOS_TEMPLATE_UDID`。操作界面和流畅的画面分享需要安装 [baguette](https://github.com/tddworks/baguette)：`brew install baguette`。也可以用 `CLIVM_IOS_WDA_URL` 指向 WebDriverAgent，但同一时间只能操作一个会话。`deploy`、`screenshot`、`state sql` 和 `act launch` 只需 `simctl`。 |
| iOS 真机包（实验功能） | `clivm setup --target ios --vphone VPhone.bundle` | 需要 [vphone-cli](https://github.com/Lakr233/vphone-cli)、M2 或更新的 Mac，以及 20 GB 磁盘空间（安装期间 40 GB）。详见[下文](#不接-iphone-测试-ios-真机包实验功能)。 |
| macOS | `clivm setup --target macos --dir ~/.clivm/templates/macos` | 在 macOS 27 或更高版本上运行 `clivm template prepare --target macos --name macos --download` 生成模板。该命令安装本机支持的最新 macOS，跳过设置助理创建用户，并安装和授权[虚拟机内的辅助程序](native/macos-helper/)。默认的 `apple-vz` 通过 [VZ 运行器](native/macos-vz-runner/)在后台运行模板。使用 `unixnu-virt` 时，请将 setup 指向 UniXNU 模板 |
| Windows | `clivm setup --target windows --dir ./templates/windows` | 安装 QEMU 和 swtpm，设置 `CLIVM_WIN_FIRMWARE`，准备装有辅助程序的 Windows ARM64 镜像。已装好的镜像可用 `clivm template prepare --target windows` [完成准备](internal/providers/qemu/README.md#prepare-a-windows-template) |
| HarmonyOS / OpenHarmony | `clivm setup --target harmonyos` | 准备 QEMU 和 `qemu-img`。配置时会复用经验证可用的 `hdc`，可来自 DevEco Studio 或由 `CLIVM_HDC_PATH` 指定。若 SDK 下载失败，下次运行时会复用已下载的 QEMU 镜像。 |

**不启动模拟器运行 Android 应用（实验功能）。** 安装 [apksim](https://github.com/aglose/apksim) 后，`clivm up --target android --provider apksim` 可在 Apple 芯片的 Mac 上直接运行单个 APK，约 3 秒就绪，适合改界面和批量运行简短的界面测试。它不显示 WebView 内容，也没有 Google 服务；应用代码以当前用户身份运行，不在虚拟机里，因此请只用于自己构建的应用，最终结果仍以模拟器为准。详见 [apksim 说明](skills/clivm/references/onboarding-and-templates.md#apksim)。

测试标准 `.hap` 应用时，默认的 **`openharmony-qemu` 无需安装 DevEco Studio，也无需登录华为账号**。如需验证商业版 HMS Kits，请先在 DevEco Studio 中创建模拟器，运行 `clivm setup --target harmonyos --deveco 模拟器名称`，再用 `clivm up --target harmonyos --provider deveco-emu` 启动。详见[平台配置指南](https://lenzhang.github.io/clivm/docs.html#install)。

### 不接 iPhone 测试 iOS 真机包（实验功能）

模拟器只能运行为模拟器构建的包。`--provider vphone` 在虚拟机里运行 iOS 本身，可以安装 `.ipa` 或为 `iphoneos` 构建的 `.app`，不需要改动 Mac 的安全设置。

下载 [vphone-cli](https://github.com/Lakr233/vphone-cli) 的发布包，解压到 `~/.clivm/vphone`，然后运行一次配置命令。整个过程约 20 分钟，会从 Apple 下载 13 GB。

```sh
clivm setup --target ios --vphone ~/.clivm/vphone/VPhone.bundle
clivm up --target ios --provider vphone --artifact Demo.ipa
```

**同时运行多台相同配置的手机。** 测试需要几台就起几个名字，这些手机会同时启动，还可以[用一份脚本操作所有手机](#多设备测试)。

```sh
clivm up --target ios --provider vphone --artifact Demo.ipa --as sender,receiver
```

**快速启动。** 执行 `clivm up` 后 20 到 28 秒应用就绪；运行一次下面的命令后，只要 5 到 7 秒。设置约需 2 分钟和 7 GB 磁盘空间。

```sh
clivm setup --target ios --fast-start
```

每台约占 3.4 GB 内存，快速启动的约占 6 GB。默认上限会给 Mac 留出余量，18 核、64 GB 内存的机器上是 4 台。`clivm doctor --target ios` 会显示本机的上限，专用测试机可以用 `CLIVM_VPHONE_MAX` 调高。从同一份快照启动的手机会保留登录状态，但 `identifierForVendor` 也相同。快速启动的手机各有自己的数据、网络和随机数，但 UDID 相同，安全隔区（Secure Enclave）生成的密钥也相同；需要这些也各不相同时，请用 `clivm up --cold`。

**以下项目仍需用真实 iPhone 检查。** 应用安装时会重新签名，签名、描述文件或权限配置有误也不会报错。没有 App Store、Apple 推送、相机和 Face ID，运行速度也不代表真机。vphone-cli 会修改 Apple 固件，使其能在虚拟机里运行，是否允许这样使用请自行判断。详见 [vphone 说明](skills/clivm/references/onboarding-and-templates.md#vphone)。

## 60 秒走完一次验证流程

先构建调试包，在应用仓库根目录执行 `clivm init` 生成 `clivm.yaml`。启动前核对 `target`、`app_id` 和 `artifact_path`。下方的 Skill 安装命令会为当前用户的 Claude Code、Codex、Antigravity、Cursor 和 ZCode 配置 CLIVM。

```sh
clivm init
clivm skill install --all
clivm up
clivm capabilities
clivm ui --interactive
```

**验证应用启动。** `clivm up` 和 `clivm deploy` 都可以标记构建来源、观察主进程（默认 `1s`，设为 `0` 时只检查一次），并等待指定应用进入前台、界面出现指定文本。例如，重新构建 Android 版 Verify Lab 后，在原会话中执行以下命令。

```sh
clivm deploy build/verify-lab.apk --artifact-source local-debug --wait-stable 2s \
  --wait-foreground com.clivm.verifylab --wait-visible "Add Task" --json
```

`SessionInfo` 中的 `LEASED` 仅表示设备已分配。最近一次启动检查的结果见 `app_status`，取值为 `none`（空设备）、`running`（运行中）、`crashed_on_launch`（启动时崩溃）、`exited`（正常退出）或 `unknown`（无法确认）。应用 ID 相同时，可通过安装包的 SHA-256 摘要（`artifact_sha256`）和来源标签或路径（`artifact_source`）区分构建版本。

若应用启动时崩溃或启动检查失败，**命令以退出码 2 结束，原会话仍可用**。查看 JSON 输出中的 `app_check`，核对失败阶段和原因。若采集成功，还能看到脱敏后的崩溃摘要和诊断截图路径。用 `clivm proc` 和 `clivm screenshot launch.png` 检查现场，再用 `clivm deploy` 部署修复版本。

**查找会话。** `clivm ps --all` 汇总不同工作目录和本机各个 `clivmd` 套接字上的活跃会话，列出目标平台、工作目录、应用状态、SHA-256 摘要前缀、构建来源和租约到期时间。添加 `--json` 可查看完整字段和套接字路径。

**延长会话。** 会话在 `clivm up` 后 2 小时结束。`clivm extend` 可再续同样长的时间，`clivm extend --ttl 6h` 保证至少还有 6 小时。最后 15 分钟内执行命令时会有提醒。会话结束或重置时，仍在进行的录屏会自动保存到 `~/.clivm/recordings`。

**核验数据写入。** 部署后先用 `clivm ui --interactive` 刷新控件引用。以 [Android 版 Verify Lab](apps/verify-lab/android/) 为例，输入任务名并点击 **Add Task**。每次读取控件树后，用当前的输入框和按钮编号分别替换 `@e1` 和 `@e3`。最后一条查询应返回 `Demo`。示例要求 APK 可调试，宿主机和模拟器均有 `sqlite3`。导出 MP4 还需要带 libx264 的 FFmpeg。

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

**记录问题现场。** 执行 `clivm share --mode interactive --ttl 15m`，在浏览器中打开链接。链接默认只能在本机打开。同一局域网内的手机或同事要访问，加上 `--lan` 即可，已在运行的会话也能用，停止分享后端口随即关闭。跨网络访问请使用[中继](https://lenzhang.github.io/clivm/docs.html#publish)。导出文件可能包含输入的文本，请使用测试数据。等同事接管、复现问题并交还控制权后，先导出操作步骤，再结束分享。

```sh
clivm share --export-repro repro.yaml
clivm share --stop
clivm down
```

检查 YAML 内容，在新会话中恢复初始数据后，运行 `clivm do repro.yaml` 回放操作。

### 多设备测试

`clivm up --as` 按名字各启动一台配置相同的设备，所有平台都支持。只要有一台启动失败，其余的也会结束，测试不会在设备不全的情况下运行。

```sh
clivm up --as sender,receiver
clivm ui sender --interactive
clivm deploy all build/app.apk
clivm screenshot sender,receiver shot.png   # 生成 shot-sender.png 和 shot-receiver.png
clivm down all
```

命令中需要会话 ID 的地方都可以写名字。写 `sender,receiver` 会对每台同时执行，`all` 表示在当前目录启动的全部会话。名字可以用中文。`clivm do` 的步骤用 `on` 指定在哪台设备上执行，可以在一台上操作、在另一台上检查：

```yaml
steps:
  - on: sender
    action: {kind: tap, target: {name: 发送}}
  - on: receiver
    expect: {kind: visible, expr: 你好, timeout_ms: 10000}
```

## 何时需要截图补充控件树

`clivm ui` 在 macOS 上使用 AXUIElement，在 Windows 上使用 UI Automation，在 Android 上使用常驻 FastUI 服务，在 iOS 模拟器上使用 baguette（客户机内无需测试程序），在虚拟 iPhone 上使用 iOS 无障碍接口，在 HarmonyOS / OpenHarmony 上使用 ArkUI uitest。以 Android 15 ARM64 模拟器为例，FastUI 省去了每次启动进程和导出 XML 的开销，单次读取耗时从 `uiautomator dump` 的 **1,904 ms** 降至 **2.66 ms**，速度提升约 **715 倍**。

以下四种情况可用 `clivm screenshot screen.png` 核对实际画面。

- **自绘界面。** Canvas、WebGL、2D/3D 游戏引擎和 Skia 自绘图表可能没有为画面中的元素提供无障碍节点。
- **布局与样式异常。** 即使节点显示 `visible=true`，文字也可能被截断或溢出，控件可能被上层元素遮挡，图片可能加载失败，深色模式下也可能出现颜色错误或对比度不足。
- **控件树受限。** 部分自定义安全键盘和旧版 DirectUI 控件会主动屏蔽无障碍树。
- **纯图标按钮。** 节点缺少 `accessibilityLabel`、`contentDescription` 或 `testID` 时，运行 `clivm screenshot screen.png --som`，按输出中的映射将编号框与当前控件引用对应起来，例如 `[1] → @e1`、`[2] → @e2`。

## 预装应用快照与零拷贝克隆

从 v0.4.0 起，五个平台都支持用 `clivm snapshot` 保存预装应用及其本地数据。以下以 HarmonyOS 上的 Verify Lab v1.2 为例。

```sh
clivm up
# 完成首次引导，按需登录测试账号或导入测试数据。
clivm snapshot save app-v1.2 --description "Pre-installed v1.2 with onboarding completed"
clivm snapshot list
clivm snapshot list --target harmonyos
clivm snapshot inspect app-v1.2
```

每次恢复都会创建独立的写时复制（CoW）克隆或 qcow2 增量盘，并通过恢复屏障（Restore Barrier）检查系统和应用是否就绪。第一条命令直接运行预装应用，第二条命令在另一个会话中恢复快照并升级应用。两个会话可并行运行，原快照保持不变。

```sh
clivm up --snapshot app-v1.2
clivm up --snapshot app-v1.2 --artifact build/new.hap
```

Windows（`qemu-hvf-win`）、OpenHarmony（`openharmony-qemu`）和虚拟 iPhone（`vphone`）的快照还会保存客户机的内存。在保存快照的这台 Mac 上恢复时，客户机直接接着运行，不再重新开机，约 3 秒后应用即可使用，虚拟 iPhone 为 6 到 8 秒；应用本身会重新启动。内存最多让快照多占几 GB，iPhone 为 6.5 GB，`clivm snapshot list` 用 `memory=` 标出。`clivm snapshot save --disk-only` 不保存内存，导出的归档也不含内存。

不指定快照的 `clivm up` 也能这么快。下面的命令把模板启动一次，将运行中的客户机存成快照，以后的会话都从它开始：

```sh
clivm setup --target windows --fast-start
clivm setup --target harmonyos --fast-start
clivm setup --target android --fast-start
clivm setup --target ios --fast-start      # 用于 clivm up --provider vphone
clivm up --target windows --cold      # 这一次从模板重新开机
```

`clivm up` 和 `clivm ps --json` 会报告 `start=continued`（接着运行）或 `start=booted`（真正开机）；已设置更快的启动方式却仍然开机时，`start_note` 说明原因。测试与开机过程有关时（例如自启动）请用 `--cold`。它也能让快照从磁盘开机（`--cold --snapshot NAME`），对 DevEco 模拟器同样有效。[agent 技能](skills/clivm/SKILL.md)说明了何时用哪种启动方式。

Android 上启动时间从 13 到 35 秒缩短到 4 到 8 秒。这些会话使用 AVD 的独立副本，`clivm down` 后安装的内容不保留，多个会话可以同时运行。

升级 QEMU、Android 模拟器、vphone-cli 或 macOS 后请重新运行一次。更换模板后，`clivm up` 会照常开机，直到再次运行该命令。`--fast-start=false` 可关闭。

在项目配置 `clivm.yaml` 中指定 `snapshot`，以后运行 `clivm up` 即可默认从该快照启动。

```yaml
name: verify-lab
target: harmonyos
app_id: com.clivm.verifylab
snapshot: app-v1.2
```

本地执行 `clone` 时，副本与原快照共享未修改的磁盘块，实现零拷贝克隆。如需复制到其他目录、NAS 或同事的电脑，先用 `export` 导出可迁移的归档文件。Android 快照不支持导出，因为模拟器把其中一部分存放在 AVD 里。虚拟 iPhone 的快照包含整台手机和 Apple 的软件，同样不能导出。

```sh
clivm snapshot clone app-v1.2 app-v1.2-experiment
clivm snapshot export app-v1.2 ./app-v1.2.tar.gz
```

将归档文件复制到目标位置后，在目标端运行导入命令。CLIVM 会在导入时校验 SHA-256。

```sh
clivm snapshot import ./app-v1.2.tar.gz --name app-v1.2
```

回到原主机，确认没有活跃会话依赖实验快照后，即可删除该副本。

```sh
clivm snapshot delete app-v1.2-experiment
```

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
