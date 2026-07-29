# ESP32-S3 Remote Debug Node

ESP32-S3 固件实现远端 SWD/JTAG 节点，与 `EspDapAgdi.dll` 的 Debug RPC 和 Flash RPC 配合工作。

## 职责

- USB CMSIS-DAP 兼容通道
- 局域网原生 Debug/Flash RPC
- 公网 WebSocket/TCP Relay 通道
- 目标 Reset、Halt、Run、Step、寄存器和内存访问
- 硬件断点管理
- 接收 Keil Pack FLM 元数据与算法镜像并按哈希缓存
- 在目标 RAM 中执行 FLM
- 按扇区/页统计 Erase、Program、Verify 真实进度
- UART、GPIO 和复位控制扩展基础

固件不内置具体芯片下载算法；算法由 PC 端根据当前 µVision 工程选择并上传。

## 构建

```powershell
pio run
```

## 烧录

```powershell
pio run -t upload
```

PlatformIO 构建目录 `.pio/`、ESP-IDF 生成目录和本地 `sdkconfig.*` 已从 Git 排除。
