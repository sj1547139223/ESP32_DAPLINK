# PC-only AGDI 验证

本阶段不依赖 ESP32、CMSIS-DAP 或真实 MCU。目标是先验证下面这条本机调用链：

```text
AGDI 调用测试程序
    -> EspDapAgdi.dll (x86)
    -> 127.0.0.1:3244 高层调试 RPC
    -> Python Mock Remote Probe
    -> 模拟 Cortex-M 内存 / 寄存器 / 运行状态 / FPB 断点
```

## 一键运行

在仓库根目录执行：

```bat
keil-agdi\validate-local.bat
```

脚本会依次完成：

1. 编译 32 位 `EspDapAgdi.dll`。
2. 检查 15 个 Cortex AGDI 导出项。
3. 检查 `DllUv3Cap` 和 `EnumUvARM7` 的 Cortex 家族握手。
4. 启动临时 Python Mock Probe。
5. 通过 DLL 执行连接、内存读写、寄存器整组读写、复位、单步和断点运行。
6. 检查 1500 字节内存操作被拆成两个最大 1024 字节的 RPC。
7. 检查 17 个核心寄存器的写入只产生一次 RPC，而不是 17 次网络往返。

成功输出：

```text
PASS: x86 AGDI DLL exports and Cortex handshake
PASS: mock probe download/debug/step/register/memory/breakpoint workflow
PASS: AGDI DLL -> TCP -> mock probe workflow
PASS: C++ FLM upload/cache + FLASH_BEGIN/DATA/END -> mock flash service
PASS: local AGDI validation complete
```

## 单独运行 Mock Probe

终端 1：

```bat
python keil-agdi\tools\mock_remote_probe.py
```

终端 2：

```bat
python keil-agdi\tools\debug_rpc_client.py info
python keil-agdi\tools\debug_rpc_client.py attach
python keil-agdi\tools\debug_rpc_client.py regs
```

协议自测可独立运行：

```bat
python keil-agdi\tools\mock_remote_probe.py --self-test
```

## 当前验证矩阵

| 项目 | PC 脚本结果 | 含义 |
|---|---:|---|
| x86 DLL 可加载 | 通过 | 满足 32 位 µVision 进程要求 |
| Cortex 家族握手 | 通过 | Driver 枚举入口返回 Cortex family `7` |
| 现代 Cortex AGDI 导出集合 | 通过 | 经典入口及 `AG_MemAccX`、`AG_DapAcc`、`AG_BreakResAlloc` 均存在 |
| Attach / DPIDR | 通过 | DLL 可建立 RPC 会话 |
| 块内存读写 | 通过 | 覆盖 1024 字节分块边界 |
| 查看变量所需内存读取 | 通过 | 模拟 SRAM 变量读回 |
| 整组核心寄存器 | 通过 | 一次高层 RPC 完成整组读写 |
| Halt / Reset / Step | 通过 | 基本运行控制链路成立 |
| 硬件断点 / Run | 通过 | 设置、命中和清除链路成立 |
| µVision 实际加载 DLL | 待下一阶段 | 需要在 Keil 中登记 TDRV 并记录调用日志 |
| Keil Download / FLM | 待下一阶段 | 当前脚本验证的是镜像块传输，不代表真实 Flash Algorithm 已接通 |
| 真实 MCU | 后续 | PC 调用链稳定后再接 USB CMSIS-DAP，最后替换成 ESP32 Node |

## 下一道门槛

下一阶段仍可保持 ESP32 不参与：

```text
Keil µVision
  -> EspDapAgdi.dll
  -> Python Mock Remote Probe
```

在 µVision 中依次验证：进入 Debug、Memory 窗口、Registers、单步和断点。此阶段应给 DLL 增加滚动调用日志，以便逐项确认 µVision 5.43 实际使用的 `AG_Init` 子命令和 Flash 下载回调顺序，再确定 FLM 接入实现。
