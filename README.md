# ESP32-S3 Keil Remote Debug Probe

面向 Keil µVision 的低成本远程调试方案。用户继续使用 µVision 完成 Build、Download、Debug、单步、断点和变量查看，调试探针可通过 USB、局域网直连或公网中继连接目标板。

## 架构

```text
Keil µVision
  └─ keil-agdi / EspDapAgdi.dll
       ├─ USB
       ├─ LAN TCP
       └─ Public Relay（DLL 内置本地转发）
            └─ relay-server
                 └─ ESP32-S3 Remote Debug Node
                      └─ SWD/JTAG → Target MCU
```

DLL 负责 µVision AGDI 对接、工程 FLM 解析、算法上传和调试事务；ESP32-S3 负责目标访问、FLM 执行、复位以及真实 Flash 进度上报。公网模式的转发客户端已集成到 DLL，不依赖旧版 DAPLinkTool、pc-bridge 或 elaphureLink。

## 目录

| 目录 | 内容 |
|---|---|
| `esp32s3-idf` | ESP32-S3 Remote Debug Node 固件 |
| `keil-agdi` | 32 位 µVision AGDI Driver、设置界面和验证工具 |
| `relay-server` | 公网 WebSocket/TCP 配对与中继服务 |
| `docs` | 架构、协议和验证记录 |

本机测试样本、日志、私钥及临时脚本统一保存在被 Git 忽略的 `.local/`，不进入仓库。

## 构建

### AGDI DLL

```powershell
cd keil-agdi
.\build-x86.bat
```

输出：`keil-agdi/dist/EspDapAgdi.dll`

### ESP32-S3 固件

```powershell
cd esp32s3-idf
pio run
```

输出：`esp32s3-idf/.pio/build/esp32s3-idf/firmware.bin`

### Relay Server

```bash
cd relay-server
npm install
npm start
```

也可使用 Docker：

```bash
docker compose up -d --build
```

## 文档

- [文档索引](docs/README.md)
- [高层调试协议](docs/architecture/high-level-debug-protocol.md)
- [FLM 算法缓存协议](docs/protocol/flm-algorithm-cache-protocol.md)
- [本机 AGDI 验证](docs/validation/pc-only-agdi-validation.md)
