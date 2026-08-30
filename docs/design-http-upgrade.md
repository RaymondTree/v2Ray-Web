# 设计文档：百度搜索页提速与资源完整性修复

- 日期：2026-08-29
- 范围：`v2Ray-on-Browser-SW`（main.go / sw.js / app.js / 构建与验证流程）
- 状态：设计完成，待评审后实现

---

## 1. 目标与验收标准

用户验收标准（来自 2026-08-29 需求）：

1. 打开 `https://www.baidu.com` 主页：**10 秒内**加载出来；
2. 在主页点击"百度一下"搜索：**10 秒内**搜索结果页完全加载，**包括图片和所有资源**；
3. 无格式错乱（CSS 全部到位）；
4. 无 panic、无 502、无假空闲连接导致的 conn broken 刷屏。

验证方式：Playwright（headless chromium）自动化脚本 `baidu-test-fixed.mjs` 循环执行，
读 `baidu.log` / `v2ray-log.json` 判定是否达标；不达标则回到第 3 节继续修，直到通过。

---

## 2. 问题与证据（来自 2026-08-29 22:16 用户日志）

### 2.1 现象

- 搜索页很慢：73 个 200 响应，median 9.2s，p90 23s；
- 部分图片/CSS/JS 加载不出来（502）；
- 部分格式错乱。

### 2.2 关键数据（v2ray-log.json / baidu.log）

| 指标 | 数值 | 说明 |
|---|---|---|
| 新建隧道 | 84 条 | 撤销复用后的"每请求一隧道"模式 |
| 握手失败 | 11 次 `remote error: tls: handshake failure` | 全部是 `pss.bdstatic.com`（图片/CSS/JS），**无一重试**，直接 502 → 页面缺图缺样式 |
| 延迟按协议 | **https** 中位 2.8s；**http**（80 端口）中位 **44.4s** | 同域 `pss.bdstatic.com` 的 https/http 差 15 倍 |
| 最慢资源 | `hectorstatic.baidu.com` http 41~61s；`pss.bdstatic.com` http 44s | 全是 http:// 链接的图片/静态资源 |
| 有效带宽（https 大文件） | 570~720 KB/s | 节点带宽不是瓶颈 |
| 状态码 | 72×200，1×400（isphijack，正常） | 无 502（该日志），但前一轮 11 个 502 |

### 2.3 根因（两个，独立）

**根因 A：http://（80 端口）隧道极端缓慢。**
百度搜索结果页是 SSR 混合内容页面，大量图片/JS 引用 `http://` 地址。
走 80 端口的隧道（SNI 443 通道内发 `:80` 的 VLESS 头）实测中位 44~61s，
而 https 隧道 2.8s。机制推测：节点侧对 80 端口出站的转发路径与 443 不同
（CF Worker 隧道对明文 TCP 的处理、百度对 80 端口的策略），
且每个 http 资源单独占一条慢隧道。**一条 http 图片即可把"页面完全加载"拖到 30s+。**
这是"图片加载不出来 + 慢"的直接原因。

**根因 B：突发并发打满节点 → TLS 握手被拒 → 不重试直接 502。**
84 个资源几乎同时发起、各自开新隧道，节点瞬时过载，
`pss.bdstatic.com` 的 11 次新隧道 TLS 握手被拒（`tls: handshake failure`）。
旧版 `isTransientFetchErr` 名单不含此类错误 → 不重试 → 资源 502 → 缺图/格式错乱。
（本轮已把该类错误加入重试名单——见 §6.1，但 A 不解决则握手压力依旧。）

**已排除的因素：**
- 节点带宽：https 大文件 720KB/s，足够；
- 遥测噪音：sw.js TELE 黑名单已生效（上一轮 81% 噪音已消除）；
- 实体编码 400：`&amp;` 解码已修复；
- main port 竞态：等待握手 + 换代重握手已修复；
- 连接复用本身：本轮已重新引入且槽位归还正确（§6.1），
  writeSeq 实测最高 14，512KB 主页文档 0.7s 走复用连接——**复用在生效**，
  剩余瓶颈是 A（http 隧道）+ B（过载握手失败）。

---

## 3. 方案选型

| 方案 | 内容 | 优点 | 缺点 | 结论 |
|---|---|---|---|---|
| A | **Go 侧 `xrayFetch` 统一把 http:// 升级为 https://** | 单点覆盖所有流量入口（SW 代理、页面 fetch/XHR hook、img.src 重写全部汇入 xrayFetch）；对主线程/SW 零改动；失败可自动回退原 http | 对"只有 http 的站"需要回退逻辑（§5.4 已设计） | **采用** |
| B | 主线程 `processHtml` + SW 重写时升级 URL | 离浏览器近 | 要改 3 处（processHtml、sw.js、app.js hook），漏改任一处即失效；http 的 `isphijack` 等 JS 动态请求绕过 processHtml | 放弃 |
| C | 只提高并发数（6→16） | 简单 | 上一轮实测 77 并发→大批 EOF，盲目提并发会回到故障态；且不能消除 44s 长尾 | 放弃（8 并发保留，见 §6） |
| D | 支持 HTTP/2 多路复用 | 彻底 | 需要 x25519 客户端握手 + 大量新代码，风险大，超出本轮目标 | 留作后续 |

---

## 4. 详细设计

### 4.1 升级位置：`xrayFetch`（main.go:668）

`xrayFetch` 是所有代理流量的唯一汇聚点（SW→worker.js→xrayFetch）。
在 `rawURL`（main.go:674）取到之后、重试循环（main.go:732）之前做协议升级：

```go
// ─── 协议升级：http:// → https:// ─────────────────────────────────
// 百度系结果页大量引用 http:// 静态资源，80 端口隧道实测中位 44~61s，
// 而 https 隧道 2.8s。所有目标站（CDN/静态资源）几乎都支持 https。
// 策略：默认先试 https；仅当 https 在传输层失败（证书/握手/连接错误，
// 非 4xx/5xx 业务响应）时，回退一次原始 http URL。
func upgradeToHTTPS(rawURL string) (httpsURL string, ok bool) {
    u, err := url.Parse(rawURL)
    if err != nil || u.Scheme != "http" {
        return rawURL, false
    }
    u.Scheme = "https"
    // 显式端口 80 必须去掉，否则变成 https 的 80 端口
    if u.Port() == "80" {
        u.Host = u.Hostname()
    }
    return u.String(), true
}
```

### 4.2 与重试循环的交互（main.go:732 `for attempt := 1; attempt <= 3`）

当前每次 attempt 都用同一个 `rawURL` 构造请求。改为：

```
attempt 序列（原 URL 是 http 时）:  https → http → http   （粘滞回退）
attempt 序列（原 URL 是 https 时）: https → https → https
```

> 说明：实现采用**粘滞回退**——一旦 https 传输层失败，`fallbackToHTTP` 把
> `curURL` 切回原始 http 后**不再切回**（后续 attempt 继续走 http）。
> 相比最初设想的"切回 https 重试"，粘滞回退更合理：https 握手失败通常意味着
> 该站没有可用的 TLS，第三次再试 https 只会重蹈覆辙，不如把 budget 花在 http。

具体实现：

```go
httpsURL, upgraded := upgradeToHTTPS(rawURL)
curURL := rawURL
if upgraded {
    curURL = httpsURL          // 第一轮先试 https
}
for attempt := 1; attempt <= 3; attempt++ {
    ...
    req, err := http.NewRequestWithContext(reqCtx, method, curURL, bodyReader)
    ...
    resp, err := client.Do(req)
    if err != nil {
        if isTransientFetchErr(err) && attempt < 3 {
            // 回退：https 传输层失败（站点可能没有 TLS）→ 换回原始 http 重试
            if upgraded && curURL == httpsURL {
                curURL = rawURL
                jsLog("https failed (%v), fallback to http", err)
            }
            cancel(); time.Sleep(300ms*attempt); continue
        }
        cancel(); reject(...); return
    }
    // 读 body 同理：传输层读失败且 upgraded 且还在 https → 回退 http
    // 注意：4xx/5xx 业务响应【不】触发回退（https 上 404 就代表没有，无需再试 http）
}
```

### 4.3 与连接复用的交互

- 共享 Transport 的 persistConn 池按 host 归键（host 相同、协议由 TLS 与否区分，
  Go 内部 `idleConnCache` 是 per-(host+scheme)），https 升级后 https/http 连接池互不干扰；
- 同一个 host 的 https 资源共享 ≤4 条 keep-alive 隧道（`MaxIdleConnsPerHost: 4`）；
- SNI 由 Go 自动按请求 host 推导（`TLSClientConfig.ServerName` 留空），无需额外处理；
- 证书验证走内嵌 Mozilla CA 包（`rootCAs()`），百度系 CDN 证书全部可验证。

### 4.4 回退安全边界

| 场景 | 行为 |
|---|---|
| https 传输失败（TLS 证书错、握手失败、EOF、节点过载） | 回退一次原 http，最多再重试 1 次，合计 3 attempt |
| https 上返回 4xx/5xx | 不回退（业务响应，http 上不会有不同结果，避免双发副作用；POST 尤其不能重放） |
| 原 URL 已是 https | 不做任何升级 |
| 显式 `http://host:80/` | 去端口升 https；显式 `:443` 原样保留 |
| 非 http(s) scheme（data:/blob:） | 不会到达 xrayFetch（上层已过滤），url.Parse 后 scheme 非 http → 原样 |

POST 回退注意：回退重放的是**同一次**请求体（`bytes.NewReader` 每 attempt 重新构造，
main.go:734 已有该逻辑），语义与原重试一致。

---

## 5. 保留/已完成的配套改动（本轮已落地，代码已就位）

1. **连接复用**（main.go:491-615）：
   - 全局共享 `*http.Transport`（`getSharedTransport`，`sync.Once` 初始化）；
   - `MaxIdleConnsPerHost: 4`、`IdleConnTimeout: 20s`、`MaxIdleConns: 16`；
   - 成功路径**不 cancel** reqCtx（cancel 会经 reqCancel 关掉刚读完的可复用连接——
     上一轮"复用率归零"的根因）；
   - `pooledConn` 带 `sync.Once` 归还并发槽位（防双归还/泄漏）；
   - `xrayStart`/`xrayStop` 调用 `closeAllIdleTunnels()`（切节点/断开时清理，
     绝不碰 `transportOnce`——历史 panic 根因）。
2. **并发上限 8**（`maxConcurrentTunnels`）：防节点过载握手失败；
   复用生效后稳态并发远低于请求数。
3. **瞬时错误重试名单扩充**（main.go:831 `isTransientFetchErr`）：
   加入 `tls: handshake failure` / `remote error: tls` / `ws timeout` / `ws failed` /
   `context deadline exceeded`。
4. **HTML 实体解码**（app.js `processHtml` `decodeEntities`）：修 `&amp;` 图片 400。
5. **遥测黑名单**（sw.js `TELE_HOSTS`）：`mbd/sp1/sp2/gips/fclick/t8/t9`、
   GitHub `collector.github.com` 等直接 204，不进隧道。
6. **main port 握手竞态**：sw.js `waitForPort(15s)` + app.js `controllerchange` 重握手。

---

## 6. 验证计划（Playwright 循环）

脚本：`/tmp/baidu-test-fixed.mjs`（已存在），流程：
填节点 → 连接 → 等 SW 就绪 → 导航 `www.baidu.com` → 等主文档 →
直接注入 iframe.src 到 `www.baidu.com/s?wd=github` → 轮询 title 含 "github"。

每轮采集（从 baidu.log / v2ray-log.json）：

| 指标 | 通过阈值 | 说明 |
|---|---|---|
| 主文档 200 且延迟 | ≤ 3s | `www.baidu.com/` 首请求 |
| 主页完全渲染（iframe body > 100KB） | 从导航起 ≤ 10s | 验收标准 1 |
| 搜索页完全渲染（body > 200KB + title 命中） | 从点击起 ≤ 10s | 验收标准 2 |
| 图片资源 200 率 | ≥ 95% | 验收标准 2 |
| 502/传输失败 | 0（允许个别 4xx 业务码） | 验收标准 4 |
| conn broken 刷屏 | 0 | 无假空闲连接 |
| http 端口隧道数量 | 0（除回退） | 升级生效证据 |

循环策略：不达标 → 读日志定位 → 改代码 → 重编 wasm → 再跑，最多 5 轮；
每轮之间强刷 Playwright 上下文（每次 `browser.newContext()` 天然无缓存、新 SW）。

**服务器前置**：确认 `serve-https.mjs` 存活、`xray.wasm` md5 与磁盘一致
（服务器每次读盘 + `no-store`，无需重启；浏览器侧每次新 context 重新注册 SW）。

---

## 7. 风险与回退

| 风险 | 缓解 |
|---|---|
| 某些站点只有 http（无 TLS） | §4.4 回退逻辑，最多浪费 1 次 attempt |
| https 证书验证失败（中间人/自签目标） | 同上，回退 http；日志可见 `x509` 错误 |
| 升级后同 host 并发翻倍（https 池 + http 池并存） | 8 槽位硬上限不变；idle 20s 回收 |
| 节点对 https 出站限流更严 | 实测 https 带宽 720KB/s 正常；出问题降 `MaxIdleConnsPerHost` 4→2 |
| 回退重放 POST 副作用 | 仅传输层失败才回退；业务响应（4xx/5xx）绝不回退 |

回滚方式：`upgradeToHTTPS` 是唯一新增入口，把 `curURL = httpsURL` 一行注释即完全回滚，
其余改动（复用/重试）独立且已验证，无需回滚。

---

## 8. 实施步骤（评审通过后执行）

1. main.go 加 `upgradeToHTTPS()` + 改造重试循环（§4.1/4.2）；
2. `cd wasm-src && GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o ../xray.wasm .`；
3. 校验 md5（磁盘 = 服务器 serve）；
4. 跑 Playwright 测试（§6），循环至达标；
5. `git add` 本轮全部改动（main.go / app.js / sw.js / xray.wasm / 本设计文档），
   提交信息建议：
   `perf: 恢复连接复用 + http→https 协议升级 + TLS 握手失败重试（百度搜索页 10s 内完全加载）`；
6. 输出总结：前后延迟对比表 + 验收指标逐条核对。

---

## 9. 后续可选优化（不在本轮范围）

- HTTP/2 隧道（x25519 客户端），一条隧道多路复用全部资源（方案 D）；
- 页面级预连接：processHtml 发现 `<link rel=preconnect>` / 资源域时预热隧道；
- 静态资源内容指纹缓存（同 hash 的 CSS/JS 跨页面命中），进一步降载。
