# ![Hysteria 2](logo.svg)

[![License][1]][2] [![Release][3]][4] [![Telegram][5]][6] [![Discussions][7]][8]

[1]: https://img.shields.io/badge/license-MIT-blue
[2]: LICENSE.md
[3]: https://img.shields.io/github/v/release/apernet/hysteria?style=flat-square
[4]: https://github.com/apernet/hysteria/releases
[5]: https://img.shields.io/badge/chat-Telegram-blue?style=flat-square
[6]: https://t.me/hysteria_github
[7]: https://img.shields.io/github/discussions/apernet/hysteria?style=flat-square
[8]: https://github.com/apernet/hysteria/discussions

<h2 style="text-align: center;">Hysteria is a powerful, lightning-fast, and censorship-resistant proxy.</h2>

### [Get Started](https://v2.hysteria.network/)

### [中文文档](https://v2.hysteria.network/zh/)

### [Hysteria 1.x (legacy)](https://v1.hysteria.network/)

---

<div class="feature-grid">
  <div>
    <h3>🛠️ Jack of all trades</h3>
    <p>Wide range of modes including SOCKS5, HTTP Proxy, TCP/UDP Forwarding, Linux TProxy, TUN - with more features being added constantly.</p>
  </div>

  <div>
    <h3>⚡ Blazing fast</h3>
    <p>Powered by a customized QUIC protocol, Hysteria is designed to deliver unparalleled performance over unreliable and lossy networks.</p>
  </div>

  <div>
    <h3>✊ Censorship resistant</h3>
    <p>The protocol masquerades as standard HTTP/3 traffic, making it very difficult for censors to detect and block without widespread collateral damage.</p>
  </div>
  
  <div>
    <h3>💻 Cross-platform</h3>
    <p>We have builds for every major platform and architecture. Deploy anywhere & use everywhere. Not to mention the long list of 3rd party apps.</p>
  </div>

  <div>
    <h3>🔗 Easy integration</h3>
    <p>With built-in support for custom authentication, traffic statistics & access control, Hysteria is easy to integrate into your infrastructure.</p>
  </div>
  
  <div>
    <h3>🤗 Chill and supportive</h3>
    <p>We have well-documented specifications and code for developers to contribute and/or build their own apps. And a helpful community, too.</p>
  </div>
</div>

---

## Braid-QUIC Encrypted 1-RTT Adaptive FEC & BBRv3（本分支新增特性）

本分支（`braid-fec`）集成了 **[Braid-QUIC](https://newfec.github.io/quic-go/)**（[English Whitepaper](https://newfec.github.io/quic-go/en.html)）的 QUIC 1-RTT 加密全自适应滑动窗口前向纠错（GF(2⁸) NEON/AVX2 SIMD + 稀疏 XOR）与对齐 **IETF BBRv3** 的零 Magic Number 第一性原理 FEC 感知拥塞控制，专门面向高丢包、Wi-Fi 高抖动、阵发突发与高延迟链路提升 TCP/UDP 转发吞吐并压低 P99 尾延迟。核心自适应机制会自动区分四类丢包：**线路随机丢包**（全额补偿）、**路由器有限队列与浅缓存拥塞**（通过 `ProbeBW_CRUISE` 隔离的轮次级 `pathJitter` 与 1-RTT 可排空排队阈值 `max((1-0.90)·minRTT, 3·pathJitter + 2G)` 兼顾抗 Wi-Fi 抖动与低排队，并辅以 `w_rand²`、`downLossCap` 与 $3\sigma$ 过量丢包守卫）、**运营商 0 ms 队列令牌桶限速器**（按令牌桶分段守恒律与 $3\sigma$ 跳变检测自动识别、锚定整轮字节守恒上限并切换对称 `1/0.90 ≈ 1.11×` 温和试探），以及**阵发突发丢包**（零分配 `burstExcess` 与单侧 `0.5σ` UCB 置信上界）。

### 设计要点
- **零握手指纹变化（兼容 `ChromeParrot` 与主动探测防御）**：客户端与服务端均省略 `0xff0f` 传输参数，不在 Initial ClientHello 或 Server EncryptedExtensions 留下额外指纹；通过 1-RTT 加密 HTTP/3 `/auth` 的可选头 `Hysteria-FEC: 1` 协商并在握手完成后调用 `Conn.ActivateFEC()` 激活，同时兼容 uTLS（`ChromeParrot`）与标准库 `crypto/tls` 的 RFC 8446 密钥导出。
- **完全向后兼容原版 Hysteria 2**：仅当客户端与服务端同时开启 `quic.fec: true` 时激活；与原版节点互通时自动回退为标准 Hysteria 2 行为，不发送任何 FEC 帧或额外认证头。
- **不与 Brutal 叠加**：当 Braid FEC 协商生效后，双方自动使用 Braid 内置的 BBRv3（`fecMode=true`），跳过 Brutal 的丢包倍增速率补偿；未启用 FEC 时仍按原有 `bandwidth` / `congestion` 配置工作。
- **UDP 分片自动适配**：Hysteria 2 原有 UDP 分片逻辑自动遵循 FEC 预留的 `24 B` 载荷余量，大 UDP 包在高丢包下同样享有 FEC 恢复。

### 配置示例

**服务端（`server.yaml`）：**
```yaml
quic:
  fec: true  # 启用 1-RTT 加密全自适应 FEC（冗余率始终根据物理丢包率与排队延迟自动调节）
```

**客户端（`client.yaml`）：**
```yaml
quic:
  fec: true  # 与默认开启的 ChromeParrot 完全兼容
```

若仅想使用内置 BBRv3 而不开启 FEC，可在服务端或客户端配置：
```yaml
congestion:
  type: braid
```

客户端连接成功日志中会输出 `fec: true/false` 以确认是否成功协商启用；服务端在连接活跃期间每 3 秒输出一次 `INFO client stats` 实时遥测（`fec`, `rtt`, `minRTT`, `cwndKB`, `txMbps`, `rxMbps`, `sent`, `lost`, `loss`, `fecTx`, `fecRx`, `fecRec`, `retxSaved`）。

### 核心压测与实测指标摘要（`Braid-QUIC` + `BBRv3`）

| 压测场景 | 无 FEC 对照（仅 BBRv3） | **Hysteria 2 + Braid-FEC（全自适应）** |
| :--- | :---: | :---: |
| **真实端到端 7 场景（`hysteria` 服务端 + `sing-box` 客户端）** | - | WiFi 6ms+抖动 **`149.2M (p95=56ms)`** · 10ms/300M **`259.7M (0.0% 丢包)`** · J2 100ms+25ms 抖动 **`156.2M (p95=162ms)`** · H1 200ms/50ms FIFO **`136.9M`** · H2 20% 双向丢包 **`128.3M`** · J3 150ms+抖动+15% 丢包 **`140.1M`** · P1 2ms 零队列限速器 **`85.5M (稳态 99.8M)`** |
| **`250 Mbps / 200 ms` 6s 持续大流（0% / 1% / 10% / 20% / 40% / 60% 丢包）** | 20% 丢包仅 `1.0–2.1M`；60% 断流 | **`78.3% / 81.3% / 77.6% / 69.9% / 75.5% / 69.0%` 香农极限**（`LFN-3` 24MB 稳态达 `87.6% / 83.5% / 84.5% / 84.8% / 79.6%`） |
| **60fps 实时流、满载共存 & HTTP/3 AI SSE P99** | 60fps `863 / 1,987 / 780 ms`；0%+50ms 满载共存 P95 `365.4ms` | **60fps `334.2 / 383.6 / 200.2 ms`（GE4 免重传 `99.7%`）；0%+50ms 满载共存 P95 `150.1ms` / P99 `359.8ms`；SSE P99 `325.3ms`（P50 `100ms`）** |
| **CoDel AQM + `ECN-CE` + 15% 无线丢包 & 浅缓冲跨域泛化（`S3` / `S3b`）** | CoDel 无 FEC `1.5 Mbps` | **CoDel `90.9 Mbps`（`60.6×` 提速，`sRTT=100ms`）；`5–18ms × 60–300ms` 浅缓冲 `90.4%–96.4%` 香农** |
| **16 流共享瓶颈、`S2` 后入流 & `20ms vs 160ms` 8:1 跨 RTT 竞争** | 浅/深缓冲长延迟流饥饿 | **`S2` 后入流 `Jain = 0.997`；16 流深缓冲 `Jain = 0.947`；8:1 跨 RTT `Jain = 0.983`** |
| **500 多租户连接风暴 & 对抗安全审计（`S9` / `S11`）** | - | **关闭后 `GoroutineDelta = +0`；乐观伪造 `FEC_RECOVERED` 与 11 类内层违规帧 100% `PROTOCOL_VIOLATION` 拦截** |

### 编译与测试

```bash
# 运行核心集成与并发乱序丢包压测（含 ChromeParrot + FastOpen + 24 并发 TCP/分片 UDP FEC 恢复与向后兼容测试）
cd core && go test -v -race ./internal/integration_tests -run "TestClientServerBraidFEC|TestClientServerCongestionBraid"

# 使用 hyperbole.py 交叉编译 release 二进制（产物位于 build/）
HY_APP_VERSION="v2.14.0-braid" \
HY_APP_PLATFORMS="linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64" \
python3 hyperbole.py build -r
```

---

**If you find Hysteria useful, consider giving it a ⭐️!**

<a href="https://www.star-history.com/?repos=apernet%2Fhysteria&type=date&legend=top-left">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/chart?repos=apernet/hysteria&type=date&theme=dark&legend=top-left&sealed_token=K7X7A4ntaPiRwqCXrW5ZLxZa8rNoQzDOr49Gv4mvXHJDHSerFPUWDcmyyBK_qe3bkV7UAoR_QSn-tFuLB48e3Bvb-eZrUFNk7M8uanHqCOXK2sR0WyHVkw" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/chart?repos=apernet/hysteria&type=date&legend=top-left&sealed_token=K7X7A4ntaPiRwqCXrW5ZLxZa8rNoQzDOr49Gv4mvXHJDHSerFPUWDcmyyBK_qe3bkV7UAoR_QSn-tFuLB48e3Bvb-eZrUFNk7M8uanHqCOXK2sR0WyHVkw" />
   <img alt="Star History Chart" src="https://api.star-history.com/chart?repos=apernet/hysteria&type=date&legend=top-left&sealed_token=K7X7A4ntaPiRwqCXrW5ZLxZa8rNoQzDOr49Gv4mvXHJDHSerFPUWDcmyyBK_qe3bkV7UAoR_QSn-tFuLB48e3Bvb-eZrUFNk7M8uanHqCOXK2sR0WyHVkw" />
 </picture>
</a>
