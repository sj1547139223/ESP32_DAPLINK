# µVision FLM 回调验证

更新时间：2026-07-29
环境：Keil MDK 5.43 / 32 位 AGDI Driver

## 目标

验证 µVision 实际加载自定义 Driver、选择当前工程 FLM，并完成算法缓存与 `FLASH_BEGIN / DATA / END` 事务。

## 本机链路

```text
µVision
  → EspDapAgdi.dll
  → 127.0.0.1:3244 Mock Debug Service
  → 127.0.0.1:3245 Mock Flash Service
```

该验证不依赖 ESP32 和真实目标板，用于隔离 AGDI、工程解析及协议问题。

## 执行

```powershell
cd keil-agdi
.\validate-uvision-flm.bat "PATH\PROJECT.uvprojx"
```

工具会：

1. 构建并检查 x86 DLL 导出与 ABI。
2. 复制工程到临时 fixture，避免改动原工程。
3. 启动 Mock Debug/Flash Service。
4. 运行 µVision 命令行 Flash Load。
5. 分析 AGDI trace 和 µVision 输出。
6. 校验 FLM 名称、长度、哈希、缓存命中及 Flash 事务顺序。

## 期望顺序

```text
AG_INITFEATURES
AG_INITFLASHLOAD
AG_STARTFLASHLOAD
解析当前 uvprojx/uvoptx 与 Pack FLM
ALGO_DECLARE
ALGO_DATA（仅首次）
ALGO_END
FLASH_BEGIN
FLASH_DATA × N
FLASH_END
Erase → Program → Verify
AG_ENDFLASHLOAD
```

## 判定标准

- µVision 确实加载 `EspDapAgdi.dll`。
- FLM 来自当前工程对应 Device Pack，而不是历史缓存配置。
- 首次算法上传为 MISS→CACHED，第二次为 HIT。
- Flash 数据起始地址、长度、CRC 和 SHA-256 一致。
- Erase、Program、Verify 均返回成功。
- µVision 输出包含 `Flash Load finished`。

`AG_MemAcc(AG_F_ERASE/WRITE/VERIFY)` 是否出现由具体 AGDI 流程决定；本项目的主要下载链以 Driver 接管的 Flash 回调和事务协议为准。
