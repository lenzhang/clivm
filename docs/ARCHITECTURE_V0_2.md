# CLIVM v0.2 正式架构设计规范

> 本文说明 CLIVM 的核心接口、运行环境与分阶段实施计划。各平台当前支持的能力以 `clivm doctor` 和会话中的 `clivm capabilities` 输出为准。

---

## 1. 产品愿景、核心场景与北极星指标

### 1.1 核心产品场景（Local-First + Instant Share）
**CLIVM** 是面向研发团队的 **Agent-First、个人电脑本地优先（Local-First）的跨端应用验证与即时体验分享工具**：
1. **每个开发同学在自己电脑上直接拉起五端环境**：无论开发者使用的是 **macOS、Linux 还是 Windows 电脑**，本地安装 `clivm` 后，AI Coding Agent 即可在本机极速拉起预制好最新编译 App 的 **手机 + PC 五端环境（iOS、Android、鸿蒙 NEXT、macOS、Windows）**，自动完成 UI 交互与底层白盒状态验证。
2. **后台静默运行，绝不抢占开发者本机键鼠焦点**：无论 Agent 正在高频点击验证，还是同事正在远程试玩，所有画面采集与键鼠/触控注入全部直接作用于虚拟机的**虚拟帧缓冲与虚拟输入设备（Virtual Display / Virtual HID）**，开发者本机可同时正常写代码，互不干扰。
3. **一行命令把自己电脑上的环境变成可分享体验链接（`clivm share`）**：Agent 验证通过后，开发者执行 `clivm share <sid>` 即可生成一个带临时鉴权与有效期的浏览器链接（支持局域网直连或经由极简无状态穿透网关转发）。产品、设计、测试或同事点开浏览器即可在 1–2 人小并发下直接点按体验该开发机上刚跑起来的 App，无需下载安装包、无需配任何环境。

### 1.2 北极星指标
> **从 Agent 提交一个验证意图，到获得证据充分、无假阳性/假阴性、可复验的业务结论，所需的端到端时间与模型交互回合数。**

### 1.3 明确的工程边界
1. **架构跨全宿主机，落地分阶段推进**：
   - **架构层（Day 1）**：核心控制面、存储克隆抽象（`StorageDriver`）、统一协议与分享网关完全跨平台（支持 `macOS` / `Linux` / `Windows` 宿主机）。
   - **实施层（Phase 1 先行）**：第一阶段先在 **macOS 宿主机** 上把手机 + PC 五端闭环全部打通；第二阶段平滑点亮 **Linux 与 Windows 宿主机** 上的各端 Provider，让用非 Mac 电脑的同学也能本机跑齐。
2. **面向自有源码应用（含少量无源码三方库）**：默认具备 Debug/Test 构建、本地符号（`.dSYM` / `.pdb` / `mapping.txt`）与编译期按需注入 `#if DEBUG` 轻量测试桥（`CLIVM App Bridge`）的条件。
3. **轻量分享规模**：面向百人级研发团队，**单台开发机分享出去的实例同时仅 1–2 人观看/操作**，无需重型 WebRTC SFU 媒体集群或复杂公有云多租户计费系统。

---

## 2. 顶层正交架构（Host-Agnostic Core + 三层分离适配器 + 极简分享通道）

```text
┌───────────────────────────────────────────────────────────────────────────────┐
│                      Developer Laptop (macOS / Linux / Windows)               │
│                                                                               │
│  ┌─────────────────────────┐   ┌───────────────────────────────────────────┐  │
│  │ AI Agent (`clivm` CLI / │   │ Local Preview & Share Server              │  │
│  │ JSON / SKILL / 薄 MCP)  │   │ • 浏览器画面与接管 (`clivm share`)         │  │
│  └────────────┬────────────┘   │ • 后台 Web 交互画布 (0 观众 = 0 编码开销)   │  │
│               │                │ • 一键分享链接 (`clivm share` -> LAN/Relay)│  │
│               ▼                └─────────────────────┬─────────────────────┘  │
│  ┌───────────────────────────────────────────────────▼─────────────────────┐  │
│  │                  CLIVM Local Daemon (`clivmd` in Go)                    │  │
│  │  • Session / Lease / Epoch Manager & Single-Writer Lock (Agent ↔ 试玩者) │  │
│  │  • Capability Resolver & Restore Barrier (校时/网络重置/图形健康帧自检)   │  │
│  │  • Action & Assertion Engine (ack / 有界 settle / until + action_id去重)│  │
│  │  • StorageDriver (APFS clonefile / Btrfs-XFS reflink / qcow2 overlay)   │  │
│  │  • Event Attribution Recorder & Local Evidence Store (异步崩溃符号化)     │  │
│  └──────┬──────────────────────────────┬──────────────────────────────┬────┘  │
│         │                              │                              │       │
│  1. Runtime Provider            2. Device Adapter              3. App Adapter │
│  (跨宿主机可插拔运行底座)        (后台帧采集+虚拟输入+OS探针)    (L0符号+L1测试桥)│
└─────────┼──────────────────────────────┼──────────────────────────────┼───────┘
          │                              │                              │
          ▼                              ▼                              ▼
   [macOS / Linux / Win 宿主引擎]  [无焦点抢占的后台控制通道]     [自研待测 App 进程]
                                                                        ▲
          ┌─────────────────────────────────────────────────────────────┘
          │ 外部同事浏览器点开分享链接 (1–2 人)
   [局域网直连 HTTP/WS] 或 [团队极简无状态穿透网关 `clivm-relay` (突破跨网段/居家办公 NAT)]
```

### 三层正交适配器职责
1. **`Runtime Provider`**：只负责虚拟机/模拟器的创建、磁盘 CoW 克隆、Warm Pool 预热、本地检查点恢复与销毁（按当前开发机是 Mac、Linux 还是 Windows 自动匹配最优本地引擎）。
2. **`Device Adapter`**：只负责**不抢占宿主机物理键鼠**的后台画面捕获、虚拟输入注入、UI 语义树提取、系统弹窗识别与 OS 级灰盒探针（跨宿主机高度复用）。
3. **`App Adapter`**：利用自研应用优势提供 L0（Debug 沙盒 + 本地符号崩溃还原）与 L1（`#if DEBUG` 进程内网络 Trace、一致性 SQL/KV、业务 Fixture、应用虚拟时钟），**与宿主机完全无关，写一次五端通用**。

---

## 3. 跨宿主机 × 五端运行引擎全景与分阶段路线

### 3.1 Phase 1 首发宿主机：macOS (Apple Silicon) 本地五端矩阵
在 Mac 开发机上，五端全部具备原生 `VZ`/`HVF` 硬件加速与 `APFS clonefile` 秒级克隆：

| 目标端 | Mac 本地 Runtime Provider | 后台无干扰画面 & 输入通道（支持分享链接） | Device Adapter & App Adapter |
| :--- | :--- | :--- | :--- |
| **Android** | `android-avd` (`arm64-v8a`, HVF + Quick Boot 快照) | `-no-window` 后台运行；通过 Emulator gRPC Controller / `scrcpy` 通道抓帧与注入触控 | `adb` 常驻端侧测试服务 + L0(`run-as`/符号) + L1 测试桥 |
| **iPhone** | `apple-simctl` (`CoreSimulator` 无界面 `boot` + `simctl clone`)；真机包用可选的 `vphone`（实验功能） | 无需打开前台 `Simulator.app`；通过 `baguette` 读界面树、取画面、后台触控（也可用 WebDriverAgent） | `baguette` / `simctl` 桥接 + L0(容器直读/`.dSYM`) + L1 测试桥 |
| **macOS** | **双引擎互补**：<br>1. `apple-vz` (`Virtualization.framework`，官方零门槛，受内核 `hv_apple_isa_vm_quota` 限制单机 ≤2 台)<br>2. **`unixnu-virt`** (`UniXNU / macOS-DroidVM` 标准 ARMv8-A `kc-k27` Virtio 镜像 + `QEMU -M virt -accel hvf`，**不申请 Apple 私有 ISA，无需关 SIP 即可彻底突破 2 台并发限制**；共享只读 `systemos.img` + 按实例 APFS 克隆 `data-store.img`) | Guest 内虚拟显示器保持活跃 `WindowServer`，由 `macos-helper` 调 `ScreenCaptureKit` 抓帧 + Guest 内 `CGEvent` 注入（绝不碰宿主机鼠标） | 登录态 Swift Helper over `vsock`/loopback `hostfwd` + L0(`.dSYM`/预授权) + L1 测试桥 |
| **Windows** | `qemu-hvf-win` (`qemu-system-aarch64 -accel hvf` + `swtpm`，Win11 ARM64 + Prism 跑 x64/x86 包) | QEMU `-display none` 后台运行；内置 VNC / `DXGI` 抓帧 + `virtio-input` 键鼠注入 | `System Service` + 登录桌面 `Interactive User Helper` (UIA) + `.pdb` 符号化 |
| **HarmonyOS / OpenHarmony** | 默认使用 `openharmony-qemu`（QEMU-HVF + OpenHarmony 镜像），通过 `clivm setup --target harmonyos` 配置，无需 DevEco Studio 或华为账号。商业版 HMS Kits 可选 `deveco-emu`（DevEco Emulator） | 仅连接本机回环地址，通过 `hdc` 抓帧、`uitest` 注入触控与按键 | `hdc` + `uitest` 读取控件树，查询应用沙盒内的 RDB（SQLite）数据 |

**按场景选择 Android 环境**。默认的 `android-avd` 提供完整系统。实验性的 `apksim` provider 在宿主机的 JVM 中用 Android 17 框架代码直接运行单个 APK，不启动客户机，约 3 秒就绪，适合界面开发和批量界面测试。它没有 WebView 内容、Google 服务、独立进程和系统权限，`clivm capabilities` 逐项列出这些缺口。这类 provider 实现 `OptIn`，只有请求用 `--provider` 指名时才会使用，不会代替缺失的模拟器；内置的测试用 provider `torture` 同样如此。应用代码以当前用户身份运行，没有虚拟机隔离，只适合可信的构建。

**真机包环境 `vphone`**。可选的 `vphone` provider 用 [vphone-cli](https://github.com/Lakr233/vphone-cli) 在 Hypervisor.framework 上运行真正的 iOS，直接安装 `.ipa` 或为 `iphoneos` 构建的 `.app`，同样只在请求指名时使用：
- **底板与会话**：`clivm setup --target ios --vphone` 安装一次系统，开机安顿好后关机，留作底板。每个会话是底板的一份 APFS 克隆，首次启动时生成自己的 ECID、UDID 和 MAC，虚拟网络在各自的进程里，所以多台相同配置的手机可以同时运行，互不冲突。
- **并发上限**：手机最多占用一半内存（每台按 6 GB 计），虚拟核总数不超过宿主机核数，18 核 64 GB 的 Mac 上是 4 台，超出时返回 `host_busy`。开机时 4 个虚拟核全部占满，所以同时开机的手机最多用一半核心，其余排队。实测 8 台能同时运行，但期间这台 Mac 做不了别的事，所以默认不放到这么多，专用测试机可以用 `CLIVM_VPHONE_MAX` 放开。
- **归属与清理**：虚拟机以守护进程的进程号命名。守护进程意外退出后，下一个守护进程第一次启动手机时会清除它留下的虚拟机。
- **接口**：全部通过虚拟机目录中的 Unix socket，每个请求一条连接，互不等待。触控使用 0–1 的归一化坐标，一步不到 1 ms；使用点坐标时客户机每次都要查询屏幕，一步要 57 ms。
- **快照**：用 vphone-cli 的 `snapshot.save` 保存运行中的手机：内存、磁盘、安全隔区和 NVRAM 停在同一时刻，手机停顿约 13 秒后继续运行。这些文件放在快照的 `memory/` 目录，磁盘与原机共享未修改的块。恢复时先克隆底板，再以 `boot --snapshot-load` 载入，约 2 秒后可以操作；守护进程等客户机校准时钟后才交付会话。状态只适用于相同的 macOS 版本、处理器、vphone-cli、虚拟核数和内存，`vphone_snapshot.json` 记录这些条件；不匹配或无法载入时，手机改用快照里的磁盘开机。`--disk-only`、快照目录与虚拟机库不在同一个卷、或空间不足时，沿用旧方式：关机后克隆，快照对应的虚拟机留在库里，最后一个引用它的快照删除时一并删除。
- **同一状态的多台手机**：每台有自己的磁盘和网络。实测恢复后启动的应用得到的 UUID、随机数和 `identifierForVendor` 各不相同，但安全隔区的随机数状态也随快照保存，这些手机会依次生成相同的安全隔区密钥，UDID 也相同；vphone-cli 目前没有提供更换它们的接口。两台同时运行时 `start_note` 会提示，`--cold` 可以避免。载入会占满 6 GB 内存，完整开机约 3.4 GB。
- **局限**：安装时会重新签名，签名、描述文件和权限有误也能装上；没有 App Store、Apple 推送、相机和 Face ID。`clivm capabilities` 会列出这些缺口。

### 3.2 Phase 2 扩展宿主机：Linux 与 Windows 开发机本地五端矩阵
当开发同学使用 **Linux PC** 或 **Windows PC** 时，上层 CLI、分享服务、`Device Adapter` 与 `App Bridge` 完全不变，仅切换本地 `Runtime Provider` 与 `StorageDriver`（`Btrfs/XFS reflink` / `qcow2 overlay`）：
- **在 Linux 开发机上**：
  - **Android**：`Redroid` 容器 / `Cuttlefish` / `AVD-KVM`；
  - **Windows**：`qemu-kvm-win` + `swtpm`；
  - **鸿蒙**：华为官方 Linux 版 `Emulator CLI` / `ohos-qemu`；
  - **iPhone**：轻量走 Linux 零 VM 模拟器运行时（`x86sim` 路线）或真机固件 `vphone-linux` (`qemu-vphone` + `reims-vgpu`)；
  - **macOS**：
    - **ARM64 Linux KVM / 高通骁龙 Gunyah 宿主**：直接复用 **`unixnu-virt`**（`QEMU -M virt -accel kvm` + Linux KSM `memfd` 内存页合并，或 `crosvm` over `/dev/gunyah` `--protected-vm-without-firmware --hugepages --prepare-lend-mthp-mode chunked` + `DroidVMGpu/metal2vulkan`），**一套镜像通吃 Mac / 通用 ARM64 Linux 服务器 / 高通平台，原生满速跑最新 macOS 27+ 且无任何台数上限**；
    - **x86_64 Linux KVM 宿主**：`qemu-kvm-macos` + `reims-vgpu` / `venera`（Metal→Vulkan 硬件加速，≤macOS 26，无 2 台实例限制）。
- **在 Windows 开发机上**：
  - **Windows**：`Windows Sandbox` / `Hyper-V` / `QEMU-WHPX`；
  - **Android & 鸿蒙**：官方 `AVD (WHPX)` & `DevEco Emulator (Hyper-V)`；
  - **iPhone & macOS**：`vphone-windows`（原生 Vulkan 加速）与 WSL2-KVM `macos` Provider。

---

## 4. 一键分享个人电脑上的体验环境（`clivm share` 设计）

为了实现“开发同学在自己电脑拉起环境后，随时发个链接给产品/设计/测试点一点”：

### 4.1 极简分享链路（局域网直连 + 轻量无状态穿透 Relay）
```bash
# 生成可交互分享链接（默认有效期 2 小时，最多允许 2 人同时在线）
$ clivm share s1 --mode interactive --ttl 2h --lan --relay https://share.example.org
LAN URL:    http://192.0.2.42:7332/s/k9x2m?t=eyJ...
Share URL:  https://share.example.org/s/k9x2m?t=eyJ...  (via clivm-relay)
```
1. **办公网/VPN 同网段**：直接走开发机 `clivmd` 内置 HTTP/WebSocket 端口，点开即连，零中转延迟。默认链接只在本机可用；`--lan` 让 `share.Manager` 在分享期间监听本机的一个局域网 IPv4 地址（不监听 `0.0.0.0`），该端口只提供以 `--lan` 开放的 `/s/*`，最后一个这样的分享结束即关闭，因此无需重启 `clivmd` 或重建会话。地址优先取默认路由所在网卡，跳过 VPN 隧道和虚拟机网桥。
2. **跨网段 / 居家办公 / NAT 穿透**：团队只需在任意一台内网或云端小机器部署一个 **200 行 Go 代码的无状态反向隧道 `clivm-relay`**（也可直接复用 `Tailscale` / `Cloudflare Tunnel`）。开发机执行 `clivm share` 时主动向 `clivm-relay` 建一条加密 WebSocket/YAMUX 反向多路复用连接，不落盘任何业务数据，关闭分享连接即断。
3. **按需推流（0 观众 = 0 开销）**：只有当外部浏览器真正打开分享链接时，开发机才启动针对该虚拟机后台帧缓冲的自适应编码（见 4.3）；所有人关掉网页后立刻停流。

### 4.2 安全与人机单写者锁（不乱环境、不撞操作）
- **最小暴露面**：分享链接仅暴露该单一虚拟机的**画面流 + 虚拟键鼠/触控事件 + 可选操作步骤说明**，外部试玩者**完全无法访问开发机宿主机文件系统、Shell 或 `clivmd` 控制接口**。
- **单写者控制权切换**：
  - 默认可设为 `view-only`（旁观 Agent 跑自动化）或 `interactive`（允许试玩）。
  - 一旦试玩者在网页上点击“开始操作”，会话进入 `HUMAN_CONTROL`，本机正在操作的 Agent 自动挂起等待；试玩结束释放（或超时无操作）后自动执行 `RESYNC_UI` 刷新窗口焦点与子树版本，再把干净状态交回给 Agent 或开发者。

### 4.3 实时画面与输入通道（人看、人点的专用通路）
Agent 偶尔截一张图、点一下，可以每次起一个进程；人看着屏幕点则不行。两条路径因此分开：

| | Agent 路径 | 实时路径（分享） |
|---|---|---|
| 接口 | `CaptureFrame` / `InjectRemoteInput` | `adapters.LiveScreen` → `LiveSession` |
| 画面 | 每张一次命令，无损 PNG | 常驻连接，画面变化才推送，只保留最新一张 |
| 输入 | 每次一条命令 | 写入常驻连接，不等画面，不等上一次输入的回复 |
| 会话锁 | 持有 | **不持有**。只有自己的输入锁，收回控制权时先抬起按下的指针 |

1. **数据来源**

| 目标 | 画面 | 指针 | 文字与按键 |
|---|---|---|---|
| Android | 模拟器 gRPC `streamScreenshot` | gRPC `sendTouch` | gRPC `sendKey`，非 ASCII 走 adb |
| OpenHarmony (QEMU) | QEMU D-Bus 显示接口 | 同左 | `uitest` |
| Windows (QEMU) | QEMU D-Bus 显示接口 | 同左 | 客户机助手 |
| HarmonyOS (DevEco) | 模拟器用 `-streamOutput` 共享的内存（26.0.1 起），只取变化的部分；旧版模拟器用 5 个常驻 `hdc shell` 循环轮流截图。屏幕没变都不发 | `uitest` 加载 `native/harmony-touch`，按下、移动、抬起各一条，经 `hdc` 转发的端口送达；加载失败时用 `uitest`，每个手势一条 | `uitest` |
| iOS 模拟器 | `baguette stream` 的 MJPEG，长宽各减半（604×1312），全尺寸解码一张要 21 ms，赶不上 60 帧 | 常驻的 `baguette input`，按下、移动、抬起各一条 | 文字走客户机剪贴板粘贴，不受中文键盘影响；连续输入合并成一次粘贴 |
| iOS 虚拟机 (`vphone`) | `screen.screenshot` 的 JPEG，4 个请求轮流取，每秒约 36 张，长宽各减半（588×1278，H.264 要求偶数）。屏幕 1.5 秒没变后每 200 毫秒看一次，有输入立即恢复 | `input.touch`，归一化坐标，一步不到 1 ms | 文字走粘贴，按键走 `input.key` |
| macOS，以及用 WebDriverAgent 的 iOS | 轮询 `CaptureFrame` | 原有方式 | 原有方式 |

   baguette 启动时会顺带列出 Android 设备和实体 iPhone（`adb devices`、`emulator -list-avds`、`devicectl list`）。CLIVM 用 `sandbox-exec` 禁止它启动这些程序，所以它只接触 `--udid` 指定的模拟器。它的 `scroll` 指令会让 iOS 27.2 的 `backboardd` 崩溃、所有应用退出，CLIVM 不使用，滚动一律用拖动。

   没有实时通道，或通道打不开时，自动退回轮询；`/stats` 的 `source` 会显示 `live` 或 `polling`。

   QEMU 的画面走 D-Bus 显示接口（`internal/qemudisplay`，socket 经 QMP 交给 QEMU，不需要总线）：客户机每次更新都立即推送。QEMU 编译时没带 D-Bus 则退回 VNC，它最快每 30 ms 看一次屏幕，只有 10 到 20 帧。
2. **帧率**：目标每秒 60 张，只受客户机绘制速度、链路和观看端限制。Windows 要达到 60 帧，模板需由 `clivm template prepare` 生成：显示设备用 virtio-gpu，`setup.ps1` 和客户机助手让系统时钟保持 1 ms。宿主机上，被 launchd 限制优先级的终端会拖慢客户机（宿主机繁忙时实测 Windows 从 57 帧降到 10 至 15 帧，OpenHarmony 从 57 帧降到 30 至 40 帧），`clivm doctor` 会提示，`clivm setup --interactive-daemon` 可改由 launchd 启动 clivmd。
3. **压缩**：不传原图。小改动只发变化区域的 JPEG。变化超过屏幕 1/8，或小改动接连不断、JPEG 总量超过 H.264 码率时，用宿主机的媒体引擎编码 H.264（`native/macos-encoder`，VideoToolbox），浏览器用 WebCodecs 解码。WebCodecs 只在 HTTPS 和 `localhost` 页面可用；其他页面改用硬件 JPEG。没有编码程序的宿主机（Linux、Windows）用 CPU 编码 JPEG。运动中每像素每秒 3 bit（1280x800 约 3 Mbit/s），静止后用全码率补清晰。
4. **不变不发**：画面不变时只有心跳。页面切到后台时停发，切回来后第一张图包含期间的全部变化。
5. **拥塞控制**：浏览器每画完一张就确认一次。未确认的图达到上限就不再发送，之后直接发最新一张，不排队。往返时间变长时降低画质和码率，画面静止后补清晰图。
6. **传输**：一条 WebSocket 承载画面（二进制）和输入、控制、确认（JSON）。Relay 把它接到开发机的一条双向 HTTP/2 流。浏览器或代理不支持 WebSocket 时退回 SSE + POST。
7. **度量**：`GET /s/<id>/stats?t=<token>` 返回排队、注入、采集、编码、往返、点击到可见的 P50/P95，以及字节数和硬件编码张数。只有时长和计数，不含输入内容和画面。

---

## 5. 系统镜像、应用快照与恢复屏障

### 5.1 存储边界

| 对象 | 用途 | 共享方式 |
| --- | --- | --- |
| 项目配置 `clivm.yaml` | 声明目标平台、应用 ID、构建产物路径或快照名称 | 随项目提交，`snapshot` 字段只引用快照名称 |
| 系统镜像模板（`DiskTemplate`） | 提供只读系统盘和端侧辅助程序。日常回归可用 `preauthorized`，首次授权测试用 `first_run` | 按版本分发或从 NAS 只读挂载 |
| 预装应用快照（v0.4.0） | 保存指定平台上已安装的应用及其本地数据，作为多个会话共同的初始状态 | 本地零拷贝克隆，跨目录或主机用归档复制 |
| 运行时检查点（`RuntimeCheckpoint`） | 缓存内存、设备、NVRAM 或 `swtpm` 状态，加快本机启动。Windows 和 OpenHarmony 存放在快照的 `memory` 目录 | 仅限原主机使用，不进入清单和归档，运行环境不兼容时从磁盘启动 |

### 5.2 五端预装应用快照与零拷贝克隆（v0.4.0）

macOS、Windows、Android、iOS 和 HarmonyOS / OpenHarmony 共用 `clivm snapshot` 接口。以 HarmonyOS 为例，先运行 `clivm up` 安装应用。完成首次引导、登录测试账号或导入测试数据后，保存当前会话的快照。

```sh
clivm snapshot save app-v1.2 --description "Pre-installed v1.2 with onboarding completed"
clivm snapshot list
clivm snapshot list --target harmonyos
clivm snapshot inspect app-v1.2
```

- **恢复与隔离**。运行 `clivm up --snapshot app-v1.2`，或在项目配置 `clivm.yaml` 中设置 `snapshot: app-v1.2` 后运行 `clivm up`。存储层为每个会话创建独立的写时复制（CoW）克隆或 `qcow2` 增量盘。并行会话共享只读快照，写入仅对当前会话可见。macOS 例外：macOS 快照保存的是运行中的虚拟机，恢复时会带回它的机器标识，同一时间只能运行一份。因此同一快照（包括它的克隆）已在运行时，再次 `clivm up --snapshot` 会立即返回 `host_busy`。
- **内存快照**。Windows（`qemu-hvf-win`）、OpenHarmony（`openharmony-qemu`）和虚拟 iPhone（`vphone`，见 3.1 节）的快照同时保存客户机的内存和设备状态，恢复时客户机接着运行，不再开机，恢复屏障随后校正时钟、重置网络，并重新启动应用。状态只适用于相同的 QEMU 版本、启动参数、固件和宿主机系统；不匹配、无法载入或未通过恢复屏障时，客户机改从快照的磁盘开机。`clivm snapshot save --disk-only` 只保存磁盘。
- **快速启动**。`clivm setup --target windows|harmonyos|android|ios --fast-start` 把模板启动一次并存成快照，之后不指定快照的 `clivm up` 都从它开始。守护进程核对模板文件的大小和修改时间，模板变化后照常开机。Android 没有模板目录，由 provider 的 `SnapshotFits` 核对 AVD 设置和系统镜像；恢复时沿用保存时的显卡模式（见快照的 `hardware.ini`），并用客户机内核的 `boot_id` 确认确实接着运行。iOS 的快速启动只用于 `vphone`，同样由 `SnapshotFits` 核对。从快速启动开始的 Android 会话以 `-read-only` 运行，不写入 AVD，可以并行。`clivm up --cold` 跳过该快照。
- **启动方式**。`SessionInfo.start` 为 `continued`（从保存的内存接着运行）或 `booted`（真正开机），由恢复屏障的 `BarrierReport.Continued` 得出，只有 `reset device` 会改变它。本应接着运行却开了机时，`start_note` 说明原因；接着运行的客户机有需要注意的地方时也写在这里。`UpRequest.cold` 经 `InstanceSpec.Cold` 传给 provider：QEMU 和 DevEco 忽略保存的内存，从磁盘开机；macOS 和 Android 的快照只能接着运行，因此拒绝该选项。
- **应用版本**。省略 `--artifact` 时直接启动预装应用。执行 `clivm up --snapshot app-v1.2 --artifact build/new.hap` 时，先恢复快照，再在该会话中升级应用。两种启动方式都要经过恢复屏障。
- **本地克隆**。`clivm snapshot clone app-v1.2 app-v1.2-experiment` 创建独立命名的快照副本。CoW 共享未修改的磁盘块，实现零拷贝克隆。
- **归档迁移**。用 `clivm snapshot export app-v1.2 ./app-v1.2.tar.gz` 导出可迁移的归档。复制到其他目录、NAS 或同事的电脑后，在目标端执行 `clivm snapshot import ./app-v1.2.tar.gz --name app-v1.2`，导入时校验 SHA-256。Android 快照例外：模拟器把磁盘状态存在 AVD 的 qcow2 里，CLIVM 的目录只有内存，因此拒绝导出；以 `-read-only` 运行的会话（从快照或快速启动开始）也不能再存快照，需用 `clivm up --cold` 开始。
- **删除**。只有当所有依赖实验快照的会话都已结束，才能执行 `clivm snapshot delete app-v1.2-experiment`。

### 5.3 恢复屏障（Restore Barrier）与会话身份

从应用快照、运行时检查点或热池恢复的实例，交付前都要完成以下步骤。

```text
递增 epoch → 控制重连 → 校验时钟偏差 → 重置网络和失效连接 → 检查图形测试帧 → 记录应用启动检查结果 → LEASED
```

`SessionInfo.phase` 为 `LEASED` 表示设备租约有效。`app_status` 单独记录最近一次启动检查的进程状态，包括 `none`（空设备）、`running`、`crashed_on_launch`、`exited` 和 `unknown`。即使主进程仍在运行，前台窗口或可见文本检查也可能失败。

租约到期后销毁客户机，默认 2 小时。`clivm extend` 只会延后到期时间，它不占用会话锁，长时间的部署或批处理期间也能续期。租约最后 15 分钟（短租约为最后四分之一）内，每个响应都带 `Clivm-Session-Ends` 头，CLI 据此在 stderr 提醒。会话结束或重置时，未停止的录屏保存到 `~/.clivm/recordings`（`CLIVM_RECORDINGS_DIR`）。一个会话可以有名字（`clivm up --as`），名字在启动它的目录内唯一，CLI 用 `Clivm-Workspace` 头说明自己所在的目录，守护进程据此把名字对应到会话。多台设备由 CLI 展开：`a,b` 和 `all` 对每个会话各发一次请求，`clivm do` 把带 `on` 的步骤按会话切成连续的几段依次发送。`clivm up --as a,b` 要么全部启动，要么全部收回。守护进程记住最近 64 个结束的会话，之后的请求会得知结束原因和录屏路径。

部署时，守护进程记录 `artifact_sha256` 和 `artifact_source`，用于区分应用 ID 相同的不同构建。启动检查失败时，`clivm up` 或 `clivm deploy` 返回退出码 2，保留会话。`app_check` 记录失败阶段和原因，以及可用的脱敏崩溃摘要和诊断截图路径。

请求、事件与证据均携带 `(environment_id, instance_id, session_id, epoch, action_id)`，避免恢复前发出的异步回调影响当前会话。

---

## 6. Agent 闭环交互与自研 App 双层白盒协议

### 6.1 高效防误判的 Agent 操作协议
- **一等 `Capability` 协商**：动态汇报 `available | partial | conditional | unsupported | denied`，禁止盲猜能力。
- **三级显式等待**：`--wait ack`（≤50ms 输入确认） / `--wait settle --budget 300ms`（有界观察焦点子树，不被轮询、WebSocket、无限动画卡死） / `--until '<断言>'`（确定性验收）。
- **两级 UI 定位器与系统弹窗置顶**：交互期短句柄 `@e12` 绑定 `(epoch, window_id, subtree_rev, 业务指纹)` 防列表复用误点；导出回归脚本统一落为结构化语义选择器；系统权限框/防火墙抢焦点时首行置顶 `BLOCKING_INTERACTABLE / BLOCKING_INACCESSIBLE`。
- **四维动作返回与非幂等保护**：每次动作独立返回 `execution`（凭 `action_id` 防超时自动重试重复下单）、`settle`、`assertion`（支持 `passed | failed | inconclusive`）、`observation`（含覆盖率 `coverage`、游标 `cursor` 及区分 `direct / correlated / temporal / background` 的增量事件）。

### 6.2 面向自研源码 App 的双层白盒探针
- **L0 零代码改动层（Debug 构建 + 本地符号 + OS 灰盒）**：开放应用沙盒目录直读（SQLite Online Backup 安全读库）；监控完整进程组（主进程 + Renderer/GPU/Service 子进程），闪退后异步采集五端崩溃日志并**自动结合开发机本地 `.dSYM` / `.pdb` / `mapping.txt` 还原精确堆栈**（包括崩在无源码三方库里的调用链）；OS 级断网/弱网、连接流向、权限开关、媒体/深链注入；`deploy` 强校验运行 PID 与 Build ID。
- **L1 编译期轻量测试桥（`#if DEBUG` 注入几十行 `CLIVM App Bridge`）**：端内 HTTP/RPC 拦截器直出 **100% 精准归因的网络 Trace 与 Mock**（无视 QUIC/HTTP3 与证书固定）；进程内一致性只读 SQL 与运行态内存 KV 读取（无缓存覆盖与 WAL 漏读）；一键触发业务 `Fixture`；应用层虚拟时钟 `clivm clock`（测过期/跨日不破坏系统 TLS）。

---

## 7. 仓库目录结构与演进里程碑

### 7.1 仓库结构 (`clivm/`)
```text
clivm/
├── cmd/
│   ├── clivm/                   # 跨平台开发者 & Agent CLI (Go)
│   ├── clivmd/                  # 跨平台本地守护进程 (Go)
│   └── clivm-relay/             # 极简无状态团队分享穿透网关 (~200行 Go，可选部署)
├── internal/
│   ├── protocol/                # Session / Epoch / Capability / ActionResult / Event 模型
│   ├── bootstrap/               # 宿主机诊断、环境配置与依赖安装
│   ├── storage/                 # StorageDriver 抽象 (apfs / reflink / qcow2)
│   ├── daemon/                  # 租约 TTL、Warm Pool、Restore Barrier、单写者接管锁
│   ├── engine/                  # Action 执行器、ack/settle/until 等待与断言引擎
│   ├── evidence/                # 会话制品库、脱敏、配额与本地符号崩溃还原管线
│   ├── share/                   # 后台无焦点帧流服务、虚拟输入转发、LAN & Relay 隧道客户端
│   ├── providers/               # 按宿主机解耦的 Runtime Providers (darwin/*, linux/*, windows/*)
│   └── adapters/                # 跨宿主机复用的五端 Device Adapters & App Bridge 宿主端
├── native/                      # macos-vz-runner(Swift), macos-helper(Swift), win-helper, android-agent
├── sdk/app-bridge/              # L1 编译期测试桥协议与各端轻量接入模板 + Agent 自动接入 Skill
├── torture-apps/                # 真值验收“酷刑测试应用”（覆盖动画/WS/WAL/列表复用/崩溃）
└── docs/
    └── ARCHITECTURE_V0_2.md
```

### 7.2 分阶段实施路线
- **M0（核心骨架 + 本机后台体验分享 + Mac 上「1 手机 + 1 PC」打穿，约 2–3 周）**
  - 完成跨平台 Go 控制面（`clivmd` + `clivm` + `StorageDriver` + 核心闭环协议 + `Torture App`）。
  - 打通**不抢本机键鼠焦点**的后台帧采集与 `clivm share`（局域网直连 + 极简 `clivm-relay` 穿透链接 + 单写者锁）。
  - 在 macOS 开发机上首批点亮 **`Android AVD`** 与 **`macOS VZ`**。
- **M1（Mac 开发机补齐 `iOS Simulator` + L1 `App Bridge` 标准规范，约 2 周）**
  - 点亮无前台窗口干扰的 `apple-simctl` 后台流与控制；定稿五端通用 L1 `App Bridge` 及自动接入 Skill。
- **M2（Mac 开发机补齐 `Windows 11` + `鸿蒙 NEXT`，实现 Mac 个人电脑五端大满贯，约 3–4 周）**
  - 点亮 `qemu-hvf-win`（双进程 UIA + Prism 兼容 x64 应用 + `.pdb` 符号化）与 `deveco-emu`（`hdc` + `uitest` + `FaultLog`）。
- **M3（点亮 Linux 与 Windows 开发机本地 Providers，实现全员任意电脑本地拉起 + 分享）**
  - 在完全复用上层协议、白盒探针和 `clivm share` 的前提下，补齐 `providers/linux/*` 与 `providers/windows/*`（包括 Linux KVM 下的 Windows/Android/鸿蒙 CLI/`reims-vgpu` macOS/`x86sim` & `vphone` 等），让使用 Linux 或 Windows 电脑的开发同学也能在自己本机获得一致的五端拉起与分享体验。
