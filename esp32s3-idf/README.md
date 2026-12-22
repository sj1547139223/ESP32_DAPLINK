# ESP32-S3 DAPLink v2.0.0 固件说明

基于 ESP32-S3（ESP-IDF 5.5 / PlatformIO）的有线 + 无线 CMSIS-DAP v2 探针固件：

- **有线 USB 复合设备**：TinyUSB 原生提供 `CMSIS-DAP v2 (USB)`（WinUSB Bulk）、`CDC-ACM` 虚拟串口（支持 `1200 bps` DTR 自动进入 ROM 下载模式）与 `DAP_MSC` 可移动 U 盘（配网与 `.hex` / `.flm` 拖拽离线烧录）。
- **无线虚拟 USB 后端 (`dap_mux_server` + `tailcat_esp`)**：内置轻量级 Tailcat 引擎（WireGuard IPv6 + DERP TLS + STUN/DISCO P2P 打洞 + PCP/NAT-PMP/UPnP 网关端口映射 + `pair_key=` PBKDF2 短口令确定性密钥派生）以及局域网 TCP `3240` / UDP `3249` 自动发现。
- **V2 硬件适配**：支持 `SN74LVC1T45` 双向电平转换器 `SWD_DIR (GPIO9)` 零冲突方向切换、`DIO 40MHz` 外置 Flash 稳健取指时序、`32 KB` 指令缓存，以及 `WS2812B-2020 (GPIO10)` 硬件 RMT 状态灯驱动。

## 1. 引脚映射

| 信号 | GPIO | 说明 |
|---|---|---|
| `SWCLK` | `GPIO7` | SWD 时钟输出 |
| `SWDIO_IN` | `GPIO5` | SWD 数据输入 |
| `SWDIO_OUT` | `GPIO6` | SWD 数据输出 |
| `SWD_DIR` | `GPIO9` | `U5 (SN74LVC1T45)` 方向控制：`1 = A→B`（主机输出），`0 = B→A`（目标输入） |
| `nRST` | `GPIO3` | 目标复位（开漏输出） |
| `UART1_TX / RX` | `GPIO17 / GPIO18` | 目标串口桥接 |
| `WS2812B` | `GPIO10` | 状态 RGB 灯（RMT 10MHz 硬件驱动，独立 `/usb/led.txt` 配置文件） |
| `LED_R / LED_G` | `GPIO38 / GPIO21` | 板载红/绿指示灯（低电平点亮） |

## 2. U 盘配置文件（`wifi.txt` 与独立 `led.txt`）

### 2.1 `/usb/wifi.txt`（无线配网，按需创建）

```ini
ssid=你的2.4G_WiFi名称
pass=你的WiFi密码
tailcat=1
portmap=lease
pair_key=dap-8f3k-9m2p

# 可选：自定义 DERP / SNTP
# derp_host=tc304a.ipn.dev
# derp_port=443
# stun_port=3478
# verify_cert=1
# sntp=ntp.aliyun.com
```

### 2.2 `/usb/led.txt`（WS2812B 状态灯独立配置，首次启动自动生成）

```ini
# 全局亮度: 0~100 (0 = 关闭状态灯，默认 25)
brightness=25

# 各运行状态 RGB 颜色 (#RRGGBB)
usb=#2266FF
wifi=#FFB800
ready=#00CC44
linked=#00E5FF
debug=#AA00FF
prog=#FF5500
error=#FF1122
```

## 3. 编译与烧录

```powershell
pio run
# 首次刷写（或更新 Bootloader 时）一并写入 0x0 与 0x10000：
esptool --chip esp32s3 write-flash --flash-mode dio --flash-freq 40m `
  0x0 .pio/build/esp32s3-idf/bootloader.bin `
  0x8000 .pio/build/esp32s3-idf/partitions.bin `
  0x10000 .pio/build/esp32s3-idf/firmware.bin
```
