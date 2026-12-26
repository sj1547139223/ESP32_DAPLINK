# pc-dap-usb：无自建中继的 Tailcat + 网络虚拟 USB 桥接器

`dap-usb` 将远程或局域网内的 ESP32-S3 DAPLink 直接映射为操作系统中的**标准本地 USB CMSIS-DAP 调试器**（可选附带虚拟 CDC 串口），彻底抛弃 `elaphureLink` 与自建中继服务器，使有线与无线在 **Keil µVision、OpenOCD、pyOCD、probe-rs、IAR、VS Code Cortex-Debug** 中以完全一致的方式接入。

## 架构

```text
Keil / OpenOCD / pyOCD / IAR / 串口助手
  └─ OS 原生 USB 驱动 (WinUSB / HID / usbser)
       └─ 虚拟 USB 主机控制器 (Windows: usbip-win2 / Linux: vhci-hcd)
            └─ 本机 127.0.0.1:3240 (USB/IP, <0.1ms)
                 └─ dap-usb (Go, 内嵌官方 github.com/tailscale/tailcat)
                      ├─ 跨网: Tailcat (WireGuard E2E，优先 P2P UDP 打洞，可显式允许 DERP 承载调试数据)
                      └─ 局域网: LAN TCP 直连 + UDP 3249 自动发现
                           └─ ESP32-S3 (tailcat_esp + dap_mux_server) -> SWD / UART -> 目标 MCU
```

## 前置依赖（Windows 自动安装与更新）

### Windows 10/11（x64 / ARM64）
`dap-usb.exe` 默认开启 `-auto-install-driver=true`：首次运行时如果未检测到 [vadimgrn/usbip-win2](https://github.com/vadimgrn/usbip-win2)，软件会自动优先通过 `winget` 安装（失败时自动回退下载 GitHub Releases 最新官方签名版 Inno 安装包并拉起标准 UAC 安装）。

也可随时手动一键安装或更新驱动到最新版本：

```powershell
.\dap-usb.exe -update-driver
```

> 说明：
> - 使用官方 WHLK / Attestation 签名版 `usbip-win2` 无需开启 Windows 测试签名模式；
> - `dap-usb` 内部的 Tailcat 运行在**纯用户态网络栈（`netstack`，no-op TUN/Router/DNS）**，**不会**创建虚拟网卡、不会修改系统路由表、DNS 或切换你的 DPN/VPN 代理。

### Linux
加载内核 `vhci-hcd` 模块并安装 `usbip` 工具：

```bash
sudo modprobe vhci-hcd
```

## ESP32-S3 Wi-Fi 与 Tailcat 配置

将 ESP32-S3 插入电脑，在出现的 `DAP_MSC` U 盘根目录创建 `wifi.txt`：

```ini
ssid=你的WiFi名称
pass=你的WiFi密码
# 推荐（异地免插 U 盘）：设置 6–127 个 UTF-8 字节短配对口令后，任意电脑输入同口令即可直连，无需回读 TAILCAT.TXT
pair_key=dap-8f3k-9m2p
# 以下均为可选，默认已开启 Tailcat（使用公共 DERP tc304a.ipn.dev:443）
tailcat=1
# 如需自定义 DERP 或国内 SNTP：
# derp_host=tc304a.ipn.dev
# derp_port=443
# stun_port=3478
# portmap=lease
# sntp=ntp.aliyun.com
```

WS2812B 状态灯（`GPIO10`）使用独立的 **`/led.txt`** 配置文件（探针首次启动会自动生成默认模板，也可在 `dap-usb-gui.exe` 中可视化编辑）：

```ini
brightness=25
usb=#2266FF
wifi=#FFB800
ready=#00CC44
linked=#00E5FF
debug=#AA00FF
prog=#FF5500
error=#FF1122
```

当配置了 `pair_key=`（去掉首尾 ASCII 空白后为 6–127 个 UTF-8 字节）时，ESP32-S3 与上位机均通过 `PBKDF2-HMAC-SHA256`（16,384 轮）确定性派生相同的 WireGuard 节点密钥与 256-bit 预共享密钥（PSK），且不会覆盖探针 NVS 中的随机密钥（删去 `pair_key=` 后即自动恢复原 NVS 身份）。

`portmap=discover` 是默认值，只查询探针所连 Wi-Fi 网关的 PCP、NAT-PMP 与 UPnP IGD 能力。选择 `portmap=lease` 时，探针向该网关请求加密 UDP 端口的临时租约，并向对端通告网关返回的公网地址。`portmap=off` 关闭该功能。设置在探针重启后生效。

若 DERP 有固定 IPv4，可在 `wifi.txt` 中添加 `derp_ip=` 并填写该地址。ESP32-S3 使用它连接 DERP，TLS 证书校验和邀请码仍使用 `derp_host`。

重启后，ESP32-S3 会在 **USB CDC 串口** 打印并在 **U 盘 `/TAILCAT.TXT`** 写入自包含的 `tc...` 邀请码（密钥持久化在 NVS，重启不变）。

## 使用方式

### 1. 跨公网（Tailcat，支持短口令免插 U 盘或完整邀请码）
```powershell
# 方式 A（推荐）：异地短配对口令模式（与探针 wifi.txt 中的 pair_key= 一致，由 stdin 安全读入）
.\dap-usb.exe -pair-key

# 方式 B：传统完整邀请码模式（按提示粘贴 TAILCAT.TXT 中的 tc... 邀请码）
.\dap-usb.exe -tailcat
```

### 2. 同局域网自动发现或直连
```powershell
.\dap-usb.exe -discover
# 或指定 IP：
.\dap-usb.exe -lan 192.168.1.50
```

### 3. 可选参数
- `-allow-relay`（默认 `true`）：优先 P2P UDP 打洞直连，无线抖动或 NAT 切换时允许由 DERP 承载调试流量。连接中断后会自动重连，执行中的调试命令可能失败。
- `-direct-only`（或 `-allow-relay=false`）：连续两次探测直连后开放连接，随后周期性探测。检测到中继时立即断开；单次探测超时（例如无线丢包）不断开，自最后一次直连应答起 15 秒内没有新的直连应答才断开。检测间隔内仍可能经中继传输。
- `-gateway-portmap`（默认 `true`）：向当前系统默认网关请求 PCP / NAT-PMP 临时 UDP 端口映射租约。
- `-usb-mode winusb`（默认）：虚拟 **CMSIS-DAP v2（WinUSB Bulk 512B–1088B + MS OS 2.0，设备名 `CMSIS-DAP v2 (NET)`）**，跨网吞吐高。
- `-usb-mode hid`：虚拟 **CMSIS-DAP v1（HID 64B）** 兼容兜底模式。
- `-with-cdc`（默认 `true`）：在同一虚拟 USB 设备中附加 **虚拟 CDC 串口（COM 口）**。
- `-attach=false`：仅启动本机 `127.0.0.1:3240` USB/IP 服务，手动执行 `usbip attach -r 127.0.0.1 -b 1-1`。

在 Keil µVision 的 **Options for Target → Debug** 选择 **CMSIS-DAP Debugger**。打开 **Settings**，在 **SW** 模式选择 `ESP32S3 CMSIS-DAP (NET)`，以序列号 `ESP32S3-NET-0001` 为准。在 **Utilities** 选 **Use Debug Driver**，让下载和仿真使用同一个探针。

### 4. HEX 烧录、读保护 / 写保护设置与芯片算法拉取（远程与有线 USB 均兼容）

`dap-usb-gui.exe` 内置 **「HEX 烧录与保护」** 标签页，`dap-usb.exe` 同时提供完整的命令行参数，无缝兼容 **有线物理 USB**、**无线虚拟 USB** 与 **免虚拟 USB 驱动的 Tailcat / 局域网远程直连**：

nRF52 开启 APPROTECT 后可解锁（经 CTRL-AP 擦除整片 Flash、UICR 与 RAM）。较新硬件版本（如 nRF52832 G 版、nRF52840 F 版及以后）还需要固件本身关闭 APPROTECT（nRF MDK 8.45.0 及以上），否则复位或重新上电后会重新锁定。

```powershell
# 1. 选择目标芯片自动匹配算法（优先级：本地缓存 .FLM → 免算法内置直驱 → 自动联网拉取到本地）
.\dap-usb.exe -list-chips
.\dap-usb.exe -chip STM32F407VG
.\dap-usb.exe -pull-algo STM32F1
.\dap-usb.exe -list-algos

# 2. 通过本地 USB（物理有线或已挂载的无线虚拟 USB）识别芯片、读取芯片 Flash 为 HEX 并烧录 HEX
.\dap-usb.exe -usb auto -probe-target
.\dap-usb.exe -usb auto -chip STM32F103C8 -read-hex dump.hex -read-addr 0x08000000 -read-size 65536
.\dap-usb.exe -usb auto -chip STM32F103C8 -flash-hex firmware.hex -verify -reset

# 3. 免驱动远程直连烧录 HEX，并在烧录校验完成后自动开启读保护 (Level 1) 与前 4 个扇区写保护
#    若芯片已开启读保护，-auto-unlock 会先要求确认（将整片擦除），脚本中附加 -yes 跳过
.\dap-usb.exe -pair-key -flash-hex firmware.hex -auto-unlock -rdp level1 -wrp range:0-3

# 4. 单独解除芯片读保护（回退 Level 0，自动触发全片擦除）与全部写保护（脚本中可附加 -yes 跳过交互确认）
.\dap-usb.exe -usb auto -rdp off -wrp off -yes
```

### 会话与版本兼容性

- `-discover` 在本次桥接进程内绑定首次选择的探针 ID，重新发现及 HELLO 均核对该 ID。旧固件未提供 ID 时可指定 `-lan`，多块探针在线时建议先指定目标地址。
- 进程在 HELLO 的 6 字节能力参数后追加 16 字节随机客户端 ID。同一客户端断线后可恢复会话。不同客户端不能直接替换仍在响应的会话。ID 用于区分会话，不提供身份认证。
- 自动挂载使用 USB/IP 默认端口 3240。自定义监听端口需同时使用 `-attach=false` 并自行配置支持该端口的客户端。
- `virtual winusb device attached` 仅表示本机已挂载。看到 `probe connected` 后再开始调试。虚拟串口在断线重连时恢复本次 USB 会话内设置的线路参数。
- 网络卡顿时调试器可能放弃等待某条回应（Keil 约 1 秒）。若它随后发送下一条命令，桥接程序丢弃那条迟到的回应，避免之后的回应全部错位。
- 虚拟串口发出的数据先缓存在探针（最多 1 MB），再按波特率发给目标，超出部分让发送端等待。此时修改波特率，会等之前的数据发完才生效。断线时未发出的数据会丢弃。需要配套的探针固件，旧固件在大批量发送时会断开连接。
- `-direct-only` 每隔约 2 秒检查一次路径，单次探测超时为 3 秒。超时不代表已走中继，连续约 3 次收不到直连应答才断开。两次检查之间底层仍可能经 DERP 转发，无法保证每个数据包均走直连。

## 从源码构建

```powershell
cd pc-dap-usb
$tags = (Get-Content ./build-tags.txt -Raw).Trim()
go test -tags $tags ./...
go build -tags $tags -trimpath -o dap-usb.exe ./cmd/dap-usb
```
