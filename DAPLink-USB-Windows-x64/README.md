# Windows 无线 CMSIS-DAP 调试器

本包用于在 Keil、OpenOCD、pyOCD 等调试工具中无线连接 ESP32-S3 DAPLink。电脑通过 `usbip-win2` 挂载原生虚拟 USB 探针（设备管理器显示 **`CMSIS-DAP v2 (NET)`**，序列号 **`ESP32S3-NET-0001`**，与有线直插的 `CMSIS-DAP v2 (USB)` / `ESP32S3-0001` 自动区分），默认提供 CMSIS-DAP v2 WinUSB（512 字节 × 8 异步流水线，OpenOCD 可调至 1088 字节 × 16）和一个虚拟 CDC 串口。

## 方式一：图形化上位机（推荐）

双击运行同目录下的 **`dap-usb-gui.exe`**，会自动以独立桌面窗口打开（基于系统自带 Edge App 模式，无额外运行库依赖；无 Edge 时回退默认浏览器），后台托管同目录的 `dap-usb.exe`（复用同一条 Windows 防火墙 UDP 规则）：

- **异地免插 U 盘短配对口令 (`pair_key=`)**：探针在异地/客户现场、无法插在本机 USB 时，只需在上位机点 **「随机生成口令」→「复制远端 `wifi.txt` 模板」** 发给现场人员拷入探针 U 盘按一次 `RESET`，本机输入同一短口令（6–127 个 UTF-8 字节）即可直接跨网连接，无需回传长串 `TAILCAT.TXT` 邀请码；同时完全兼容传统 `TAILCAT.TXT` 邀请码模式。
- **全部参数可视化配置** + 等效 CLI 预览 + 5 套场景一键预设（Keil 跨网稳定高速 `512B×8`、OpenOCD 极限高速 `1088B×16`、直连路径监测、局域网自动发现、HID v1 兼容）。
- **常驻虚拟 USB 与自动重连**：默认允许先枚举虚拟 USB，再由后台连接探针。跨网模式优先 P2P UDP 直连，允许回退到 DERP。离线期间已挂载的设备仍可见，调试命令可能失败。看到 `probe connected` 后再启动调试。
- **多配置方案管理**：保存在 `%APPDATA%\DAPLink-USB\profiles.json`，短配对口令与邀请码均使用 **Windows DPAPI** 加密存储，启动时通过 `stdin` 传给 `dap-usb.exe`，日志区自动脱敏。
- **实时状态看板**：链路路径（P2P UDP 直连 / DERP 中继 / 后台重连中 / 局域网）、RTT 实时折线图、协商包长/流水线深度、SSE 实时日志过滤与复制。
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
4. 确认本机已挂载并看到 `probe connected` 后，在 Keil µVision 的 **Options for Target → Debug** 中选 **CMSIS-DAP Debugger**，在 **Settings** 中选择 **`CMSIS-DAP v2 (NET)`**（序列号 `ESP32S3-NET-0001`）和 **SW**。退出调试后回到桥接窗口按 Ctrl+C 卸载。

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
