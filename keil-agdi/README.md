# Keil µVision AGDI Driver

`EspDapAgdi.dll` 是 32 位 µVision Debug Driver，负责把 Keil 的下载与调试操作转换为 Remote Debug RPC。

## 功能

- USB、局域网直连和公网中继三种连接模式
- 设置 IP、端口、配对码及连接状态测试
- Reset、Halt、Run、Step、寄存器、内存和硬件断点
- 从当前 µVision 工程自动选择 Pack FLM
- 上传 FLM 元数据和算法缓存，执行 `FLASH_BEGIN / DATA / END`
- Erase、Programming、Verify 真实进度与取消联动
- 公网转发客户端内置于 DLL

## 构建

需要 Visual Studio/LLVM 的 x86 MSVC 工具链：

```powershell
.\build-x86.bat
```

输出文件：`dist/EspDapAgdi.dll`

## 验证

```powershell
.\validate-local.bat
.\validate-uvision-flm.bat "PATH\PROJECT.uvprojx"
```

验证脚本和 Mock 服务位于 `tools/`，构建产生的 `build/` 与 `dist/` 不提交 Git。

## 安装

将 DLL 复制到 Keil 驱动目录，例如：

```text
F:\Keil_v5\ARM\ESP-DAP\EspDapAgdi.dll
```

覆盖 DLL 后完整退出并重新启动 µVision。
