# ESP32-S3 DAPLink（无线虚拟 USB + Tailcat 直连 + WS2812B 状态灯）

面向 ARM Cortex-M 的有线 / 无线统一 CMSIS-DAP v2 调试与串口桥接方案：

- **原生虚拟 USB 接入（无需 IDE 插件）**：PC 端通过 `pc-dap-usb` 配合系统虚拟 USB 主机驱动（Windows：`usbip-win2`；Linux：`vhci-hcd`），将无线探针映射为操作系统原生的 **`CMSIS-DAP v2 (NET)`**（WinUSB Bulk `512B–1088B` 异步流水线 + 虚拟 CDC 串口，序列号 `ESP32S3-NET-0001`），在 Keil µVision、OpenOCD、pyOCD、IAR、VS Code Cortex-Debug 中与物理 USB 直插（`CMSIS-DAP v2 (USB)`）体验完全一致。
- **异地免插 U 盘短配对口令 (`pair_key=`)**：在 `wifi.txt` 与上位机填入同一短口令（6–127 个 UTF-8 字节），无需回读 `TAILCAT.TXT`、自建中继服务器或注册 Tailscale 账号。WireGuard 隧道优先使用 P2P UDP 直连，默认允许经 DERP 中继。链路中断时上位机会在后台重连。
- **独立图形化桌面客户端 (`dap-usb-gui.exe`)**：可视化配置全部桥接参数、多方案 DPAPI 加密存储、实时链路路径与 RTT 监控、U 盘 `wifi.txt` 与 WS2812B 状态灯色可视化配置、驱动与防火墙一键自检。
- **内置 HEX 固件烧录、读/写保护与 CMSIS-Pack 算法拉取（远程 / 有线 USB 统一兼容）**：无需安装 Keil / OpenOCD，在 `dap-usb-gui.exe`「HEX 烧录与保护」页或 `dap-usb.exe` 命令行即可通过 **物理有线 USB (`ESP32S3-0001`)**、**无线虚拟 USB (`ESP32S3-NET-0001`)** 或 **免驱动远程直连 (Tailcat / 局域网)** 一键烧录 `.hex`（兼容 `.bin`）并回读校验；支持设置 **读保护 (RDP Level 0 / Level 1)** 与 **写保护 (WRP 全片 / 按扇区区间或掩码 / 解除保护)**，并支持按芯片型号在线秒级拉取官方 CMSIS-Pack (`.pack`) 中的 `.FLM` 烧录算法到本地缓存（或一键扫描本机 Keil 算法库）。
- **WS2812B 状态灯色自定义 (`GPIO10` · 独立 `led.txt`)**：基于 ESP32-S3 硬件 RMT 外设零抖动驱动 `WS2812B-2020`，探针首次启动自动在 U 盘生成独立的 `led.txt` 配置文件（不配置 Wi-Fi 也可单独修改灯色），支持记事本或上位机拾色器自定义 7 种运行状态 `#RRGGBB` 颜色与全局亮度（`0–100%`）。

## 目录结构

| 目录 / 文件 | 说明 |
|---|---|
| `esp32s3-idf/` | ESP32-S3 固件工程（ESP-IDF 5.5 / PlatformIO）：TinyUSB（CMSIS-DAP v2 + CDC + MSC）、`dap_mux_server`、`tailcat_esp`、`GPIO9` 电平转换方向控制、`WS2812B` 状态灯驱动 |
| `pc-dap-usb/` | PC 端 Go 源码：`cmd/dap-usb`（命令行桥接器）与 `cmd/dap-usb-gui`（Windows 桌面图形化上位机） |
| `DAPLink-USB-Windows-x64/` | Windows x64 开箱即用发布目录（含 `dap-usb-gui.exe`、`dap-usb.exe`、`esp32s3-dap-bootloader.bin`、`esp32s3-dap-tailcat-app.bin` 及 `SHA256SUMS.txt`） |
| `DAPLink-USB-Windows-x64.zip` | Windows x64 完整打包压缩包 |

## 硬件引脚定义（V2 板卡）

| 功能 | ESP32-S3 引脚 | 说明 |
|---|---|---|
| `SWCLK` | `GPIO7` | 经电平转换器驱动目标板 SWCLK |
| `SWD_OUT` / `SWD_IN` | `GPIO6` / `GPIO5` | SWDIO 双向数据输出 / 输入 |
| `SWD_DIR` | `GPIO9` | `SN74LVC1T45` 方向控制（`1` = 主机输出，`0` = 目标输入） |
| `nRST` | `GPIO3` | 目标板复位控制 |
| `UART1 TX / RX` | `GPIO17` / `GPIO18` | 目标板串口透传（有线 CDC / 无线虚拟 CDC） |
| `WS2812B-2020` | `GPIO10` | 状态 RGB 灯（硬件 RMT 驱动，支持按状态自定义颜色与亮度） |
| `LED_R` / `LED_G` | `GPIO38` / `GPIO21` | 板载双色状态指示灯（低电平点亮） |

## WS2812B 状态灯默认配色与独立 `led.txt` 自定义

探针首次启动会自动在 U 盘根目录生成独立的 **`led.txt`**（与 `wifi.txt` 分离，纯有线模式无需创建 `wifi.txt` 也可单独配灯色），也可在上位机 **「探针 U 盘配网 → `led.txt` 状态灯独立配置」** 卡片中可视化拾色并一键写入：

| 状态 | `led.txt` 配置键 | 默认颜色 | 灯效 | 触发条件 |
|---|---|---|---|---|
| 有线 USB 待机 | `usb=` | `#2266FF`（深海蓝） | 柔和常亮 | 未配置 Wi-Fi，纯有线 USB 模式 |
| 配网 / 握手连接中 | `wifi=` | `#FFB800`（琥珀黄） | 快呼吸 | 正在连接 2.4G Wi-Fi 或等待 DERP 隧道就绪 |
| 无线就绪待机 | `ready=` | `#00CC44`（翡翠绿） | 慢呼吸 | 无线链路已就绪，等待电脑连接 |
| 上位机已连接 | `linked=` | `#00E5FF`（冰晶青） | 常亮 | 电脑 `dap-usb` 已建立无线会话 |
| SWD 调试通信中 | `debug=` | `#AA00FF`（极客紫） | 高频闪烁 / 常亮 | IDE 已建立 SWD 调试会话或正在读写寄存器/内存 |
| 拖拽烧录固件中 | `prog=` | `#FF5500`（烈焰橙） | 快脉冲 | U 盘拖拽 `.hex` 离线烧录（CW32 等需在 `algo/` 放 `.flm`）进行中 |
| 烧录 / 目标异常 | `error=` | `#FF1122`（告警红） | 双闪告警 | 拖拽烧录解析或目标板连接失败告警 |
| 全局亮度 (`0–100`) | `brightness=` | `25`（25%） | 设为 `0` 可关闭灯效 | 全局缩放所有状态 RGB 亮度 |

## 快速开始

1. **Windows 直接使用**：解压 `DAPLink-USB-Windows-x64.zip`（或直接进入 [DAPLink-USB-Windows-x64](DAPLink-USB-Windows-x64/README.md)），双击运行 **`dap-usb-gui.exe`**。
2. **异地远程连接**：在上位机首页选 **「短配对口令（免插 U 盘 · 推荐）」** → 点 **「随机生成口令」** → **「复制远端 `wifi.txt` 模板」** 发给现场人员拷入探针 U 盘按一次 `RESET`，本机点 **「启动虚拟 USB」**。看到 `probe connected` 后，在 Keil 或 OpenOCD 选择序列号 `ESP32S3-NET-0001` 的无线探针。Keil 可能显示 `ESP32S3 CMSIS-DAP (NET)`。
3. **从源码构建**：
   - 探针固件：`cd esp32s3-idf && pio run`
   - 上位机与桥接器：详见 [pc-dap-usb/README.md](pc-dap-usb/README.md)
