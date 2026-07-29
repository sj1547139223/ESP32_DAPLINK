# FLM 元数据、算法缓存与上传协议

更新时间：2026-07-29

## 目标

ESP32 固件不内置具体 MCU 下载算法。AGDI DLL 根据当前 µVision 工程选择 Keil Pack 中的 FLM，并按 SHA-256 向远端节点声明和上传。

## 事务

```text
PC AGDI Driver                         ESP32 Flash Service
     |-- ALGO_DECLARE(hash, metadata) ------>|
     |<----------- ALGO_HAVE / ALGO_NEED ----|
     |-- ALGO_DATA(hash, offset, bytes) ---->|  仅缓存未命中
     |-- ALGO_END(hash, size, crc) ---------->|
     |<---------------- ALGO_CACHED ----------|
     |-- FLASH_BEGIN(session, range, flags) ->|
     |-- FLASH_DATA(session, offset, bytes) ->|
     |-- FLASH_END(session, crc, sha256) ---->|
     |<------ result + erase/program/verify --|
```

## FLM 元数据

元数据至少包含：

- 算法 SHA-256、名称和镜像长度
- Flash 起始地址与容量
- RAM 起始地址、容量和工作区基址
- 目标内核类型和 ABI 标志
- 时钟频率
- `Init / UnInit / EraseChip / EraseSector / ProgramPage / Verify` 入口
- 页大小、扇区布局和超时参数

## 缓存规则

- 缓存键为算法镜像 SHA-256。
- `ALGO_DECLARE` 命中后不重复上传镜像。
- `ALGO_END` 必须校验总长度、CRC 和 SHA-256。
- 校验失败的临时镜像不进入有效缓存。
- 固件升级或缓存格式变化时可整体失效。

## 固件镜像缓存

`FLASH_BEGIN` 在算法哈希列表后携带本次可加载镜像的 SHA-256。远端同时比较 Flash 起始地址、镜像长度、CRC32 和 SHA-256：

- `MISS`：响应接收偏移 0，PC 正常发送 `FLASH_DATA`。
- `HIT`：响应接收偏移等于镜像总长度，PC 跳过全部 `FLASH_DATA`，远端复用上一份完整镜像执行后续 FLM 阶段。

镜像缓存在 ESP32 RAM 中，在设备本次运行期间跨局域网/公网 TCP 重连保留；ESP32 重启、镜像元数据变化或新镜像上传时失效。命中时 µVision 显示 `Image unchanged - cached`，日志记录 `FLASH_IMAGE_CACHE result=HIT`。
## Flash 事务

`FLASH_BEGIN` 建立会话并声明目标范围、总长度、阶段标志、时钟及算法哈希。`FLASH_DATA` 按偏移传输镜像数据。`FLASH_END` 校验完整性后执行 FLM。

阶段标志：

- bit 0：Erase
- bit 1：Program
- bit 2：Verify

真实进度由 ESP32 内部按扇区和页统计；公网进度可限频，但阶段开始、阶段结束和 100% 必须发送。进度 ACK 异步处理，不阻塞 FLM。

## 错误处理

响应应区分协议错误、算法错误、目标访问错误、FLM 返回值、超时和用户取消。失败响应保留阶段、地址和底层错误信息，便于 DLL 映射到 µVision 日志。
