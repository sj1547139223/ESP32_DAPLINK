# Windows 无线 CMSIS-DAP 调试器

本包用于在 Keil、OpenOCD、pyOCD 等调试工具中无线连接 ESP32-S3 DAPLink。电脑通过 `usbip-win2` 挂载原生虚拟 USB 探针（设备管理器显示 **`CMSIS-DAP v2 (NET)`**，序列号 **`ESP32S3-NET-0001`**，与有线直插的 `CMSIS-DAP v2 (USB)` / `ESP32S3-0001` 自动区分），默认提供 CMSIS-DAP v2 WinUSB（512 字节 × 8 异步流水线，OpenOCD 可调至 1088 字节 × 16）和一个虚拟 CDC 串口。

## 方式一：图形化上位机（推荐）

双击运行同目录下的 **`dap-usb-gui.exe`**，会自动以独立桌面窗口打开（基于系统自带 Edge App 模式，无额外运行库依赖；无 Edge 时回退默认浏览器），后台托管同目录的 `dap-usb.exe`（复用同一条 Windows 防火墙 UDP 规则）：

- **异地免插 U 盘短配对口令 (`pair_key=`)**：探针在异地/客户现场、无法插在本机 USB 时，只需在上位机点 **「随机生成口令」→「复制远端 `wifi.txt` 模板」** 发给现场人员拷入探针 U 盘按一次 `RESET`，本机输入同一短口令（6–127 个 UTF-8 字节）即可直接跨网连接，无需回传长串 `TAILCAT.TXT` 邀请码；同时完全兼容传统 `TAILCAT.TXT` 邀请码模式。
- **全部参数可视化配置** + 等效 CLI 预览 + 5 套场景一键预设（Keil 跨网稳定高速 `512B×8`、OpenOCD 极限高速 `1088B×16`、直连路径监测、局域网自动发现、HID v1 兼容）。
- **常驻虚拟 USB 与自动重连**：默认允许先枚举虚拟 USB，再由后台连接探针。跨网模式优先 P2P UDP 直连，允许回退到 DERP。离线期间已挂载的设备仍可见，调试命令可能失败。看到 `probe connected` 后再启动调试。
- **多配置方案管理**：保存在 `%APPDATA%\DAPLink-USB\profiles.json`，短配对口令与邀请码均使用 **Windows DPAPI** 加密存储，启动时通过 `stdin` 传给 `dap-usb.exe`，日志区自动脱敏。
- **实时状态看板**：链路路径（P2P UDP 直连 / DERP 中继 / 后台重连中 / 局域网）、RTT 实时折线图、协商包长/流水线深度、SSE 实时日志过滤与复制。
- **HEX / BIN 烧录、芯片选型、读回预览与读/写保护**：内置「HEX 烧录与保护」标签页，无缝兼容**有线物理 USB**、**无线虚拟 USB**与**免虚拟 USB 驱动的远程直连 (Tailcat / 局域网)**：
  - 支持常见 ARM Cortex-M 芯片下拉/搜索选型，按 **本地缓存 `.FLM` → 内置寄存器直驱 → 自动联网 HTTPS 拉取官方 CMSIS-Pack `.FLM` 到本地**（缓存在 `%LOCALAPPDATA%\DAPLink-USB\algorithms`，GUI 与 CLI 共享）三阶自动匹配烧录算法，也支持扫描本机 Keil/Arm Packs 或导入本地 `.FLM`/`.pack`（最高 256 MB）。
  - 支持读取目标芯片 Flash 并与本地加载的 `.hex`/`.bin` 在分页 **HEX 视图**（Memory Dump + ASCII / Intel HEX 原文）中实时预览、地址跳转、字节查找、差异高亮与 `.hex`/`.bin` 导出，支持修改 `.bin` 烧录基址（含 `0x00000000`）与拦截误拖入的 `.elf`/`.axf`。
  - 支持可视化读取与配置目标芯片 **读保护（RDP Level 0 / Level 1，严格禁止 Level 2 `0xCC` 防永久锁死）** 与 **写保护（WRP 全片 / 扇区区间 / 掩码及 `*_OPT.FLM`）**，支持烧录前自动解锁与烧录后自动加锁。
  - nRF52 开启 APPROTECT 后可解锁（经 CTRL-AP 擦除整片 Flash、UICR 与 RAM）。较新硬件版本（如 nRF52832 G 版、nRF52840 F 版及以后）还需要固件本身关闭 APPROTECT（nRF MDK 8.45.0 及以上），否则复位或重新上电后会重新锁定。
- **探针 U 盘配网与独立 `led.txt` 灯色配置**：物理 USB 插入 ESP32-S3 时，可分别独立读写 `wifi.txt`（支持直接设置 `pair_key=` 并自动同步到远程连接页，默认留空保留原密码/原口令）与 **`led.txt`**（探针首次启动自动生成，可通过调色盘、预设主题与亮度滑块独立自定义 **WS2812B 7 种运行状态的 RGB 颜色与全局亮度**，无需配置 Wi-Fi 也可单独使用）。
- **环境自检与工具**：检测驱动 / 防火墙 / 默认路由与 VPN TUN 提醒，提供管理员一键添加防火墙 UDP 规则、更新 `usbip-win2` 驱动与清理残留虚拟 USB 端口。
- 关闭独立窗口或点击左下角「退出并卸载」时，会停止当前桥接。仅在确认其他本机设备可以断开时使用手动批量清理。

## 方式二：命令行（跨网连接）

1. **短配对口令模式（推荐，异地免插 U 盘）**：在远端探针 U 盘 `wifi.txt` 中添加一行 `pair_key=你的口令`（6–127 个 UTF-8 字节，如 `pair_key=*************`）并按 `RESET`；在本机打开 PowerShell 运行下方命令并按提示输入同一口令（口令仅经 `stdin` 读取，不出现在进程参数中）：

```powershell
.\dap-usb.exe -pair-key
# 若远端 wifi.txt 配置了自建 DERP，本机附加相同 DERP 参数即可：
# .\dap-usb.exe -pair-key -derp-host 你的云服务器IP -derp-port 14443 -stun-port 13478 -verify-cert=false
```

2. **传统完整邀请码模式**：若未设置 `pair_key=`，可通过物理 USB 读取探针 U 盘 `TAILCAT.TXT` 中的 `invite` 值，运行 `.\dap-usb.exe -tailcat` 后按提示粘贴 `tc...` 邀请码。

3. 客户端默认请求网关端口映射（`-gateway-portmap=true`），允许 DERP 中继（`-allow-relay=true`）。通过 DERP 交换端点并尝试 UDP 打洞，连接中断后会自动重连。
4. 看到 `probe connected` 后，在 Keil µVision 的 **Options for Target → Debug** 中选 **CMSIS-DAP Debugger**。打开 **Settings**，选择 **SW** 和序列号 `ESP32S3-NET-0001`。不同版本可能显示 `ESP32S3 CMSIS-DAP (NET)` 或 `CMSIS-DAP v2 (NET)`。有线探针的序列号是 `ESP32S3-0001`。在 **Utilities** 中勾选 **Use Debug Driver**，让下载和仿真使用同一个探针。退出调试后回到桥接窗口按 Ctrl+C 卸载。

### 无线烧录和调试注意事项

- 建议同时更新本包的探针应用和两个 Windows 程序。固件增加了 SWD 读回校验，有线大块传输也会变慢。Wi-Fi 最大发射功率设为 8.5 dBm，远距离或隔墙时可用范围可能缩小。
- 保持 SWCLK、SWDIO 和地线短且远离天线。Keil 调试、上位机烧录和 U 盘拖拽请分开操作。使用命令行时，可用 `-usb ESP32S3-NET-0001` 明确指定无线探针。
- 若提示无法确认算法是否已启动，请先停止调试，检查连接并读回目标 Flash，再决定是否重新烧录。此时上位机会停止自动重试，避免重复擦写。
- 关闭最后一个桌面窗口后，程序通常约 3 秒退出。正在执行的烧录任务会先完成。刷新页面或仍有其他窗口打开时，后台保持运行。

首次挂载时客户端可以自动安装 `usbip-win2` 驱动。需要单独安装或更新时运行 `.\dap-usb.exe -update-driver`。驱动来自 [usbip-win2](https://github.com/vadimgrn/usbip-win2)。

### 网关支持的临时端口映射

探针默认通过 PCP、NAT-PMP 与网关 UPnP IGD 查询自己所连 Wi-Fi 网关的能力。要在允许端口映射的网络申请临时 UDP 端口，可在探针现有 `wifi.txt` 中加入 `portmap=lease` 后重启。网关批准并返回公网地址后，探针会把端点发给对端。`portmap=discover` 只查询，`portmap=off` 关闭查询与租约。Windows 侧默认启用 `-gateway-portmap`（可用 `-gateway-portmap=false` 关闭）。

### 其他连接方式与参数

- `-tailcat -direct-only`（或 `-allow-relay=false`）：连续两次检测到 UDP 直连后开放连接，随后周期性检测。检测到中继时立即断开；单次探测超时（例如无线丢包）不断开，15 秒内没有新的直连应答才断开。检测间隔内仍可能经中继传输。
- 虚拟串口发出的数据先缓存在探针（最多 1 MB），再按波特率发给目标，超出部分让发送端等待。此时修改波特率，会等之前的数据发完才生效。断线时未发出的数据会丢弃。需使用本包内的应用固件，旧固件在大批量发送时会断开连接。
- `-discover`：局域网多轮 UDP 广播自动发现探针（本进程按探针 ID 重新发现并核对握手。旧固件缺少 ID 时请指定 `-lan`）。
- `-lan 192.168.1.50`：通过已知的探针局域网 IP 直连（将示例地址换为实际地址）。
- `-packet-count 8`：设置 CMSIS-DAP v2 异步流水线深度（1–16，默认 8；HID 固定 1）。
- `-packet-size 1088`：可选增大 WinUSB 逻辑包长（64–1088，默认 512 以严格匹配 USB 2.0 HS Bulk 端点与 Keil 兼容；OpenOCD / pyOCD 等工具可设为 1024 或 1088，单包承载完整 1 KiB STM32 AP 页与批头且仍不超 WireGuard 1280 B MTU）。
- `-usb-mode hid`：选用 64 字节 CMSIS-DAP v1。`-with-cdc=false` 关闭虚拟串口。
- `-attach=false`：仅提供本机 USB/IP 服务供手动挂载。自动挂载只支持默认端口 3240。使用 `usbip.exe port` 可查看当前导入端口。

### 命令行 HEX 烧录、读回与读/写保护（兼容 USB 与远程直连）

```powershell
# 列出内置芯片预设 / 按芯片三阶自动准备 .FLM 算法到本地
.\dap-usb.exe -list-chips
.\dap-usb.exe -chip STM32F407VG

# 探测连接芯片与当前保护状态、读取芯片 Flash 为 HEX、烧录 HEX 并校验复位
.\dap-usb.exe -usb auto -probe-target
.\dap-usb.exe -usb auto -chip STM32F103C8 -read-hex dump.hex
.\dap-usb.exe -usb auto -chip STM32F103C8 -flash-hex firmware.hex -verify -reset

# 免驱动远程直连烧录并开启读保护 (Level 1) + 扇区写保护
# 若芯片已开启读保护，-auto-unlock 会先要求确认（将整片擦除），脚本中附加 -yes 跳过
.\dap-usb.exe -pair-key -flash-hex firmware.hex -auto-unlock -rdp level1 -wrp range:0-3

# 解除读/写保护（破坏性操作会交互确认，脚本中可附加 -yes）
.\dap-usb.exe -usb auto -rdp off -wrp off -yes
```

### 探针 U 盘拖拽烧录

把 `.hex` 拖进探针 U 盘即可离线烧录，结果写在盘里的 `DETAILS.TXT` 或 `FAIL.TXT`。CW32 系列（以及其他没有 STM32 DBGMCU 的 M0/M0+ 芯片）没有内置算法，需要先在 U 盘根目录建 `algo` 文件夹，放入目标芯片的 `.FLM`。文件夹里只放一个 `.FLM`，探针会用找到的第一个。

## 探针固件与 STM32 测试程序

这套镜像采用 ESP32-S3 的 16 MB Flash 布局（DIO 40 MHz）。实际 Flash 容量可以更大，升级前应核对分区表。在发布包目录执行命令，指定实际 ROM 下载口。首次烧录或整片擦除后须同时写入引导程序、分区表和应用。

```powershell
esptool --chip esp32s3 --port COMx write-flash --flash-mode dio --flash-freq 40m 0x0 esp32s3-dap-bootloader.bin 0x8000 partitions.bin 0x10000 esp32s3-dap-tailcat-app.bin
```

已确认引导程序和分区表兼容的设备可只升级应用，保留 NVS 和 U 盘分区。切换分区布局前请先备份数据。

```powershell
esptool --chip esp32s3 --port COMx write-flash 0x10000 esp32s3-dap-tailcat-app.bin
```

`examples/stm32f030/benchmark.bin` 是 8192 字节的 STM32F030 测试程序，目标地址为 `0x08000000`。写入会覆盖目标 Flash 的前 8 KiB。同目录中的源码和链接脚本可用 `python build.py` 配合 `arm-none-eabi-gcc` 重建。`SHA256SUMS.txt` 列出可执行文件与固件镜像的 SHA-256。
