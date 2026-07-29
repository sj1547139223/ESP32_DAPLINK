# Remote Debug Relay Server

为 ESP32-S3 Remote Debug Node 与 Keil AGDI DLL 提供公网配对和双向中继。Relay 只转发分频道二进制帧，Debug RPC、Flash RPC 与进度 ACK 的语义由两端处理。

## 直接运行

```bash
npm install
npm start
```

默认服务端口由 `index.js`/环境变量配置。

## Docker

```bash
docker compose up -d --build
docker compose logs -f
```

## 部署脚本

```bash
bash install.sh
```

生产部署应通过环境变量配置端口、超时和访问控制，并在反向代理或安全组中仅开放实际使用的端口。
