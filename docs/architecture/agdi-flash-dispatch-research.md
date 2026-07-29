# AGDI Flash 调用与 FLM 分发

更新时间：2026-07-29

## 结论

在 Cortex-M 的常规 µVision 下载流程中，`AG_MemAcc(AG_F_ERASE/WRITE/VERIFY)` 并不是所有 Debug Driver 都必然收到的统一入口。实际调用取决于驱动能力声明、µVision 版本、目标配置以及驱动是否自行接管 Flash 下载。

本项目采用 Driver 接管方式：

```text
µVision Flash Load
  → AGDI Flash 回调
  → 解析当前工程与 Pack FLM
  → 上传 FLM 元数据/算法
  → FLASH_BEGIN / FLASH_DATA / FLASH_END
  → ESP32 在目标 RAM 中执行 FLM
```

## 远端是否需要内置芯片算法

远端节点不需要预置每种 MCU 的下载算法。PC Driver 从当前工程和 Device Pack 获取 `.FLM`，计算 SHA-256，并通过算法缓存协议上传。ESP32 收到算法后完成解析、装载和执行。

远端需要提供的是通用执行环境：

- SWD/JTAG 内存和寄存器访问
- Cortex-M 运行控制
- 目标 RAM 装载
- FLM `Init / UnInit / EraseChip / EraseSector / ProgramPage / Verify` 调用
- 超时、取消、错误码与进度上报

## 模式选择

| 模式 | Flash 路径 |
|---|---|
| USB CMSIS-DAP | 由 Keil 原生 CMSIS-DAP Driver 处理 |
| 局域网 | AGDI DLL 直连 ESP32 Debug/Flash RPC |
| 公网 | AGDI DLL 内置 Relay Client，经 relay-server 连接 ESP32 |

## 验证重点

1. 当前工程的 Device、Pack 和 FLM 选择正确。
2. 算法元数据中的 Flash/RAM 范围与目标一致。
3. 首次上传为缓存 MISS，后续相同哈希为 HIT。
4. Erase、Program、Verify 分阶段执行并返回真实进度。
5. FLASH_END 返回最终 CRC、SHA-256 和 Verify 状态。

相关协议见：[FLM 算法缓存协议](../protocol/flm-algorithm-cache-protocol.md)。
