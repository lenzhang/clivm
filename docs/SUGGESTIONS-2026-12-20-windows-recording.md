# CLIVM 使用建议：用 Windows 11 ARM64 虚拟机录制产品演示视频

- 日期：2026-12-20
- 场景：在 macOS 宿主（Apple Silicon，QEMU 11.1.4，clivm v0.4.0）上起一台 Win11 ARM64 虚拟机，用 Edge 打开一个 Web 产品，录制 1920×1080 的操作演示视频（带旁白，后期合成）。
- 结论先行：`clivm up --target windows` 在这次场景里没能走通，最终改为“按 CLIVM 的 QEMU 参数手工启动 + CLIVM 的 Windows 辅助程序 + 自己写录制循环”。下面按“卡住的地方 → 实际现象 → 建议”逐条记录。每条都在本机实测过，不是推测。

## 处理状态（2026-12-21）

下表各项都已在 v0.4.0 之后的提交中处理，随 v0.5.0 发布。原文保留在下方，供对照。

| 条目 | 处理方式 |
| --- | --- |
| 1. 模板里没有辅助程序和准备流程 | `clivm template prepare --target windows --source TEMPLATE --name NAME` 通过种子盘无人值守运行 `prepare.ps1` 和 `setup.ps1`：安装辅助程序服务，添加端口规则和程序规则两条防火墙规则，写入启动项，安装驱动。`PROTOCOL.md` 说明可以在 macOS 上交叉编译，项目已设置 `EnableWindowsTargeting`。 |
| 2. 磁盘总线固定为 virtio-blk | `CLIVM_QEMU_DISK_BUS=nvme` 可在不装 viostor 的情况下启动。`clivm doctor` 说明总线对驱动的要求。`setup.ps1` 安装 viostor、NetKVM 和 viogpudo。 |
| 3. NVRAM 中没有启动项 | 启动体检会指出缺少 “Windows Boot Manager” 启动项，`setup.ps1` 负责写入。 |
| 4. 显示设备固定为 ramfb | 新增 `CLIVM_QEMU_DISPLAY=virtio-gpu-pci`、`CLIVM_QEMU_RESOLUTION` 和 `CLIVM_QEMU_EXTRA_ARGS`。 |
| 5. 图形自检误判 | 辅助程序注册自己的窗口类，用品红和青色两种确定的颜色绘制小窗，采样时每个通道允许 ±8 的误差。 |
| 6. 磁盘只有 20 GiB | prepare 把磁盘扩到 64 GiB，并扩展 C 盘（`setup.ps1 -ExtendSystemDrive`）。启动体检会提示磁盘过小。 |
| 7. swtpm 报错难以定位 | 启动错误附带 QEMU 和 swtpm 的输出，并提示可以用 `CLIVM_QEMU_DISABLE_TPM=1` 排除 TPM 的影响。 |
| 8. 超时只说 `context deadline exceeded` | 恢复屏障失败时报告 QEMU 状态、辅助程序的探测次数和最后一次错误，并把最后一帧截图存入诊断目录。 |
| 9. 辅助程序的 RPC 小问题 | 新增 `version` 方法。没有前台窗口时返回 `Blocked("No foreground window for <app_id>")`。 |
| 10. 没有执行准备脚本的通道 | 同第 1 条：准备阶段从种子盘运行 `prepare.ps1` 和 `setup.ps1`。 |
| 录制帧率偏低 | `clivm record start --fps N`，N 的范围是 1 到 120。 |
| 逐帧落盘 | 装有 FFmpeg 时，录制过程中边采集边把帧送入 FFmpeg 编码。 |
| QMP 单客户端 | clivmd 对每个实例的 QMP 访问串行执行。QMP 被其他客户端占用时，在问候超时后给出明确的错误。 |
| 定时器被合并 | 录制器按真实时间生成恒定帧率的视频：定时器迟到时重复上一帧，视频时长不会因此变短。 |

## 一、阻断项（不解决就起不来或录不了）

### 1. Windows 模板里没有辅助程序，也没有自动准备流程

- 现象：`clivm up --target windows` 一直等辅助程序探测（ProbeGuest），最后只报 `context deadline exceeded`。进虚拟机看，没有 `ClivmWinHelper` 服务，7733 端口无人监听。
- 处理：在宿主机下载 .NET 8 SDK（`dotnet-install.sh --channel 8.0`，不需要装到系统），用 `dotnet publish ... -r win-arm64 --self-contained -p:PublishSingleFile=true -p:EnableWindowsTargeting=true` 在 macOS 上交叉编译成功（约 175 MB 单文件）。再通过本地 HTTP 服务下发进虚拟机，按 `PROTOCOL.md` 用 `sc.exe` 注册为服务。
- 建议：
  - 提供 `clivm template prepare --target windows`（或在 `template build` 里覆盖 Windows）：自动交叉编译或下载预编译的辅助程序，写入 `C:\Clivm`、`guest.json`，注册服务，添加防火墙规则。
  - `PROTOCOL.md` 里注明可以在 macOS 上交叉编译（需要 `-p:EnableWindowsTargeting=true`），否则读者会以为必须找一台 Windows 机器装 SDK。
  - 辅助程序首次启动时，Windows 会额外弹出“是否允许公共网络和专用网络访问此应用”的程序级防火墙提示。端口规则不能替代程序规则，准备流程里应一并添加 `New-NetFirewallRule -Program C:\Clivm\ClivmWinHelper.exe`，否则无人值守时会卡在这个弹窗上。

### 2. 磁盘总线固定为 virtio-blk，模板里却没有 viostor 驱动

- 现象：用 CLIVM 的参数（`-device virtio-blk-pci`）启动，蓝屏 `INACCESSIBLE_BOOT_DEVICE`。
- 处理：先改用 `-device nvme,drive=os` 启动；挂载 virtio-win ISO（注意要先加 `-device qemu-xhci`，再加 `usb-storage`，否则报 `No 'usb-bus' bus found`），用 `pnputil /add-driver ... /install` 装好 viostor 和 NetKVM 后，virtio-blk 才能引导。
- 建议：
  - `up` 之前做一次模板体检：检查 NVRAM 中有没有启动项、镜像里有没有 viostor、NetKVM、viogpudo 驱动，缺什么直接给出可执行的修复提示，而不是等到超时。
  - 或者允许用环境变量选择磁盘总线（例如 `CLIVM_QEMU_DISK_BUS=nvme`），作为兼容老模板的退路。

### 3. NVRAM 中没有启动项，首次启动落入 UEFI Shell

- 现象：随模板提供的 `uefi_nvram.fd` 里没有 Windows Boot Manager 启动项，开机停在 UEFI Shell。
- 处理：手工执行 `fs0:\EFI\Microsoft\Boot\bootmgfw.efi` 启动，再用 `bcfg boot add 0 fs0:\EFI\Microsoft\Boot\bootmgfw.efi "Windows Boot Manager"` 写入启动项。
- 建议：模板体检时检测这一点，并自动写入启动项。

### 4. 显示设备固定为 ramfb：只有 1024×768，DXGI 截图是空图

- 现象：`internal/providers/qemu/provider.go` 中 `DisplayDevice` 默认 `ramfb`，只有设置了 `CLIVM_QEMU_KERNEL`（Linux 直启）才改为 `virtio-gpu-pci`，没有任何环境变量可以覆盖，`ExtraArgs` 也没有对外暴露。在 ramfb 下 Windows 只能用基本显示适配器，分辨率固定 1024×768；辅助程序的 `dxgi` 返回的 1024×768 PNG 只有 2417 字节（基本是纯色），图形自检随之失败。
- 处理：装上 virtio-win 中的 `viogpudo`（ARM64 版本），改用 `-device virtio-gpu-pci,xres=1920,yres=1080` 后，Windows 直接以 1920×1080 启动，`dxgi` 能截到完整桌面（约 1.2 MB）。
- 建议：
  - 增加 `CLIVM_QEMU_DISPLAY`（或 `clivm up --display virtio-gpu --resolution 1920x1080`），并在模板准备流程中安装 viogpudo。
  - 提供对外的 `CLIVM_QEMU_EXTRA_ARGS`，方便临时挂 ISO、调试设备，不必改代码。

### 5. 图形自检在这个 Windows 版本上必然误判

- 现象：显示链路正常后，`probe` 仍然稳定返回 `graphics_ok:false`（连续 5 次都是）。我编译了一个加了 `probe_debug` 的诊断版，实测结果：
  - 白色小窗（`SS_WHITERECT`）：期望 `COLOR_WINDOW` = (255,255,255)，实际采样 (255,255,255)，一致。
  - 黑色小窗（`SS_BLACKRECT`）：期望 `GetSysColor(COLOR_WINDOWFRAME)` = (100,100,100)，实际采样 **(105,105,105)**（即 0x696969，Win11 中 `COLOR_3DDKSHADOW` 的值）。即使先等 300 ms 再取一帧，结果也不变。
  - 也就是说，这个系统上 `SS_BLACKRECT` 实际不是用 `COLOR_WINDOWFRAME` 填充的，“像素严格等于系统色”的假设不成立。
- 建议：小窗不要依赖系统色。可以自己注册一个窗口类，在 `WM_PAINT` 里用确定的 RGB（例如纯品红、纯青）填充，采样时允许每个通道 ±8 的误差；或者只判断“两次采样的颜色不同，且分别接近两个已知颜色”。

## 二、体验问题（能绕过，但很费时间）

### 6. 模板磁盘只有 20 GiB，装完驱动就满了

- 现象：装完驱动之后 C 盘剩余空间为 0，`winget` 安装 .NET SDK 报 1603，`pnputil` 报“磁盘空间不足”。
- 处理：关机后执行 `qemu-img resize disk.qcow2 40G`，进系统用 `Resize-Partition -DriveLetter C -Size (Get-PartitionSupportedSize -DriveLetter C).SizeMax` 扩展分区。
- 建议：`clivm up --disk-size 40G`：覆盖层创建时扩容，再通过辅助程序在首次启动时自动扩展分区。模板体检时如果可用空间不足 5 GiB 就给出警告。

### 7. swtpm 启动失败时，报错信息无法定位问题

- 现象：第一次 `up` 报 `qemu-system-aarch64 exited during startup: signal: abort trap`，看不出和 swtpm 有关；设置 `CLIVM_QEMU_DISABLE_TPM=1` 后才继续往下走。
- 建议：启动 QEMU 之前先单独拉起 swtpm 并检查其 socket；失败时把 swtpm 和 QEMU 的标准错误输出附在报错里，并提示可以用 `CLIVM_QEMU_DISABLE_TPM=1` 绕过。

### 8. `up` 超时只说 `context deadline exceeded`

- 建议：超时的时候区分并报告卡在哪一步：QEMU 是否在运行、hostfwd 端口能否连通、是否收到辅助程序的应答、`graphics_ok` 的值，以及最后一张 `screendump` 的保存路径。这次是看了 VNC 截图才发现卡在 UEFI Shell 和蓝屏上。

### 9. 辅助程序的 RPC 小问题

- 没有 `ping`/`version` 方法，宿主无法确认对端的辅助程序版本。建议加一个返回版本号和 `guest.json` 摘要的方法。
- 前台没有可用窗口时，`uia` 报 `Operation is not valid due to the current state of the object.`（.NET 内部异常原文），建议改成明确的 `Blocked("No foreground window for app_id")`。

### 10. 没有“在访客系统里执行一段准备脚本”的通道

- 现象：装驱动、扩分区、注册服务、配置 Edge，全靠 QMP 逐个键地敲进管理员终端。每条长命令要敲几十秒，还得截图确认 UAC 按钮位置（1024×768 和 1920×1080 下位置不同）。
- 建议：给模板准备阶段提供一个特权执行通道，例如首次启动时从附带的 FAT/ISO 种子盘执行 `setup.ps1`（类似 cloud-init），或由辅助程序服务提供一个只在准备阶段开放的 `exec`。

## 三、录制相关的实测数据（供设计参考）

- 1920×1080 下 QMP `screendump`（PPM，6.2 MB）每帧耗时中位数 6.7 ms，P90 12.8 ms，做 30 fps 录制绰绰有余。目前录制器默认 12 fps，对“鼠标移动、页面滚动”类的演示视频偏低，建议提供 30 fps 预设。
- 在 virtio-gpu 加 viogpudo 的组合下，Windows 使用软件光标，`screendump` 截出的画面中能看到鼠标指针，演示视频可以直接使用，不需要后期补画指针。
- 录制器把每帧落盘再统一合成，按 1080p 30 fps 估算约 186 MB/s 的写入量。建议支持“边采集边送 ffmpeg 编码”的流式模式，或者把临时帧放在内存盘上。

- **QMP 单客户端**：QEMU 的一个 `-qmp unix:...` 套接字同一时间只服务一个客户端。第二个客户端能连上，但收不到问候消息，会一直静默排队。我的录制器先占用了 QMP，驱动的鼠标、键盘命令就整整排队了 60 秒，录出来的视频里什么操作都没有。最终的解法是给 QEMU 开两个 `-qmp`，录制和输入各用一个。建议 CLIVM 在 provider 内部统一复用一条 QMP 连接，并为各个调用方加锁；对外暴露 QMP 时，连接也要设置问候超时。
- **macOS 后台进程定时器被合并**：从非交互进程中调用 `time.sleep(20ms)`，实测多睡的时间中位数为 30 ms，P90 为 73 ms；用 `taskpolicy -l 0 -t 0` 提升等级后反而更差（中位数约 60 ms）。按 sleep 节拍取帧时，30 fps 实际只能达到约 20 fps。改为在帧时刻前忙等之后，341 帧全部是真实截帧，没有一帧重复。CLIVM 录制器使用 Go 的 `time.NewTicker`；clivmd 作为后台守护进程是否也受影响，我**没有实测**，建议测一下实际帧间隔：如果同样被合并，可以在录制期间用 `beginActivity`（`NSActivityLatencyCritical`）或忙等收尾。
- 驱动方式供参考：元素定位、导航、文本输入、接口监听走 CDP（Edge 以 `--remote-debugging-port` 启动，访客系统内用 `netsh portproxy` 转发，宿主侧用 hostfwd）；鼠标移动和点击走 QMP 的 usb-tablet，这样录下来的是真实的系统光标轨迹。视口到屏幕的坐标换算，靠在页面里监听一次真实的 `mousemove`，用 `screenX - clientX` 计算偏移完成校准。

（本文档随录制进展继续补充。）
