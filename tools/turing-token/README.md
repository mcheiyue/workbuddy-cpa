# 主机侧 Turing token worker

该目录提供运行在 VPS 主机上的最小 worker。worker 使用已通过 setup 校验的官方 Windows `node.exe`，由 Wine 启动并只监听 `127.0.0.1:18631`；原生 Python bridge 在主机创建 Linux Unix socket，CPA 通过该 socket 的 HTTP `GET /v1/token` 取 token。Windows Node 的 IPC path 是 named pipe，不能直接创建 Linux AF_UNIX，因此不能让 Wine worker 自己监听 `/run/...`。

## SDK 契约

生产 unit 使用 `TURING_SDK_DIR` 指向官方 SDK 目录。worker 优先加载目录下的 `index.cjs`，兼容直接导出、`default` 导出和 `getToken`/官方 `{ configure, fetchDeviceToken }` 形态；wrapper 不可加载或不兼容时才回退到 `build/Release/turing_sdk.node`。如果 SDK 导出 `isSupported()` 且返回 `false`，worker 拒绝使用。官方形态仍调用 `configure(109144, "WorkBuddy", "5.13.2", false)`，再调用
`fetchDeviceToken({ usingCachedMessage: true, includesOutdatedMessage: true,
includesDeviceInfo: true, uid, requestContext, timeoutMs })`。测试可以向 `createTokenService` 注入函数或 `{ configure, fetchDeviceToken }`，生产路径不依赖该测试 seam。

worker 只接受 `v3:` 开头且不含空白的 token。每个请求必须携带安全 UID：服务调用使用 `uid`，HTTP 使用 `x-workbuddy-account-uid`；UID、`variant`、`accountClass` 和 `requestClass` 均限制为小写字母、数字、`.`、`_`、`-`，最长 64 字符。cache/inFlight key 为 `variant:accountClass:uid:requestClass`。OAuth 登录尝试使用 `login-` 加 32 位小写十六进制 attempt ID 作为临时 scope；这类 scope 只做 inFlight singleflight，不进入完成态 60 秒 cache，每个 attempt 必须独立 mint。可设置 `TURING_ACCOUNT_UID` 将 worker 固定到一个 UID，但合法的 login scope 仍可用于登录流程，其他普通 UID 只返回 `invalid_request`。这是 UID 作用域和单账号护栏，不等同于单一 SDK 或 `WINEPREFIX` 的真正物理隔离。

SDK 异常不会回传原文，接口只返回 `reason`：`sdk_unavailable`、`sdk_failed`、`timeout`、`invalid_token`、`handoff_failed` 或 `invalid_request`。SDK 会收到临时 `handoffPath`、`uid`、`requestContext` 和固定的 `variant`、`accountClass`。默认只允许 CN (`variant=cn`) 与 consumer 账号，国际版和 enterprise 账号应使用独立配置和入口。

## 运行约束

- 成功 token 只保存在进程内 60 秒，并发请求合并为一次同 UID SDK 调用。
- SDK 调用默认 10 秒超时；可由 `createTokenService` 的测试参数覆盖，生产环境保持默认值。
- 每次 SDK 调用会收到 0700 唯一临时目录下的 0600 handoff 文件路径；SDK 返回的 token 只短暂写入该文件，读取后立即删除；默认不写 token 到 stdout、日志或持久文件。
- 设置 `TURING_TOKEN_AUDIT=true` 后，审计只记录 `uid`、`token_len` 和 token SHA-256 的前 12 位，不记录 token 原文。
- `setup-turing-token.sh` 只校验本地已准备的输入；从 SDK 压缩包抽取 `build/Release/turing_sdk.node` 和 `domestic.variant`，从官方 Windows Node 压缩包只抽取 `node.exe`，复制本地 `worker.js`/`bridge.py`，并生成 0600 的 `/opt/workbuddy-turing/worker.env`。它不下载、不运行安装器，也不执行 Node/Wine。
- setup 要求 x86_64、HTTPS 且每个源 URL 有显式精确或子域白名单、SDK SHA-256、Node 官方 SHASUMS、国内 variant marker，并准备 `WINEPREFIX=/var/lib/workbuddy-turing`（0700）。生成的 `TURING_SDK_DIR=Z:/...`、`TURING_HANDOFF_DIR=Z:/...`、loopback TCP 端口和 64 字节 bridge shared secret 写入 0600 runner 配置。
- `workbuddy-turing-token.service` 运行 Wine worker，`workbuddy-turing-token-bridge.service` 运行 Linux bridge；bridge 是 Unix socket 唯一创建者，向 worker 注入 shared-secret。CPA 只需 bind-mount `/run/workbuddy-turing` 父目录，不能只挂单个 socket inode。

## 离线校验

```bash
node --check tools/turing-token/worker.js
node --test tools/turing-token/worker.test.js
bash -n tools/turing-token/setup-turing-token.sh
python3 -m py_compile tools/turing-token/bridge.py
python3 tools/turing-token/bridge_test.py
```

Windows 上 Unix socket 集成测试会跳过。Linux、Wine、官方 SDK、真实上游和 VPS 均需要在目标环境另行验收；本目录不包含安装或联网步骤。

## CPA 接线顺序

正式发布后，在 CPA Compose 的 `cpa` 服务增加以下两项；挂载父目录，不能只挂
`token.sock` 文件：

```yaml
volumes:
  - /run/workbuddy-turing:/run/workbuddy-turing:ro
environment:
  - CODEBUDDY_TURING_TOKEN_SOCKET=/run/workbuddy-turing/token.sock
  - CODEBUDDY_TURING_TOKEN_REQUIRED=true
```

先在宿主安装并启动 `workbuddy-turing-token.service` 与
`workbuddy-turing-token-bridge.service`，用本机 Unix socket 低敏探针确认 `200`
和 `reason` 错误脱敏，再做同镜像插件预检；最后才在 CPA Compose 中加入上述
挂载和环境变量，等待连接自然归零后重建 CPA。回滚时先移除这三项 Compose
改动，再停止两个 worker unit；不要删除 `/var/lib/workbuddy-turing` 里的 SDK
校验材料或 worker.env。
