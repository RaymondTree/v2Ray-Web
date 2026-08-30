# v2Ray-on-Browser (Service Worker 版)

纯浏览器端 VLESS 代理。**本版本升级为 Service Worker 拦截（方案 B）**：
iframe 内页面的全部资源请求（图片/CSS/JS/fetch/XHR）都经 SW 转发到 VLESS 隧道，
不再出现"页面内 JS 直连暴露真实 IP"的问题。

## 架构

```
主线程 app.js
 ├─ 注册 sw.js（scope=/），建立 MessageChannel 双向通道
 ├─ Worker worker.js：加载 xray.wasm，xrayStart 建立隧道
 └─ iframe src = /__sw-proxy?u=<目标URL>

sw.js fetch 拦截
 └─ /__sw-proxy* → 经 MessageChannel 请求主线程
     └─ 主线程转发给 worker.js 的 xrayFetch（真隧道）
         └─ HTML 由主线程 processHtml 重写资源 URL + 注入 hook 脚本后回传

iframe 内页面
 ├─ <img src="/__sw-proxy?u=..."> 等重写后的资源 → SW 拦截 → 隧道 ✓
 ├─ JS fetch/XHR 被 hook 重写为代理路径 → SW 拦截 → 隧道 ✓
 └─ 点击链接 → postMessage 给主线程换页 ✓
```

## 本地运行

```bash
node scripts/serve-https.mjs   # http://127.0.0.1:12346（127.0.0.1 是安全上下文，SW 可注册）
```

> Service Worker 要求安全上下文：`https://` 或 `http://127.0.0.1/localhost`。
> 部署到 Cloudflare Pages（https）天然满足。

## 编译 wasm

```bash
./scripts/build-wasm.sh        # 产物 xray.wasm (~9.5MiB，内嵌 Mozilla CA)
node scripts/test-wasm-node.mjs  # Node 冒烟测试
```
