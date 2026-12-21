# 方案 A 指纹精进：把「客户端指纹」当成工程来做

日期：2026-10-06。范围：`scripts/go/*`（Go 版方案 A）、`scripts/pi/teleagent-fingerprint.ts`（本机作用域注入）。
参照对象：[`linguo2625469/workbuddy2api-panel`](https://github.com/linguo2625469/workbuddy2api-panel)（下称「参照项目」，
本地只读副本在 `D:\tele proxy\ref\workbuddy2api-panel`）。本文不复制其代码，只吸收其**纪律**并落到内核真实 wire 上。

---

## 0. 一句话结论

参照项目真正的功夫不在「多编几个头」，而在**把每个标识的生命周期写死成一张表**：
该稳定的（设备 / 账号 / 会话 / 轮次）用确定性派生做到跨重启恒定、跨实体互异；
该新鲜的（每次 HTTP 发送）一律新建；该缺失的显式声明缺省；不许拿随机数糊掉稳定字段，
也不许把稳定字段拖成整会话永久复用。

本仓库旧代码在协议层（头集合/顺序/TLS/签名）已经与内核逐字一致，但**作用域**是错的：
`X-Message-Id` 每次模型请求都新生成（内核是整轮 agent loop 复用），
会话键是「第一条 user 消息的 SHA1」（两个「你好」开场的不同对话会共用同一 `X-Session-Id`），
`X-App-Version` 写死 2.5.0（装机 2.5.2）。本轮把这些修掉，并把纪律写进测试。

---

## 1. 参照项目做了什么（它有、我们缺的）

证据来自其仓库源码（只读副本同名路径可直接核对）：

| # | 做法 | 参照项目位置 | 要点 |
|---|---|---|---|
| 1 | **头族分层 + 作用域** | `internal/upstream/headers.go` `injectConversationHeaders` | `X-Conversation-ID`（会话级）/ `X-Conversation-Request-ID`（**对话轮级聚合主键**，整轮内所有 tool call、重试、换号复用）/ `X-Conversation-Message-ID`=`X-Request-ID`（消息级，每条新）/ `X-Root-Request-ID` / `X-Trace-ID` / `X-B3-*`（含 B3 合法性回退） |
| 2 | **确定性派生** | `internal/upstream/headers.go` `deriveAccountStableID`、`internal/session/ids.go` `RequestIDForKey` | `sha256(固定盐 + uid + 用途)` → 跨重启恒定、账号间互异、幂等；进程随机盐只用于防止外部按可观测键预计算 |
| 3 | **轮次兜底键** | `internal/session/ids.go` `TurnKey` / `contentSignature` | 客户端不给会话 ID 时，用**最后一条** user 消息的「序号 + 内容签名」当轮级键：工具循环多轮恒定、用户发下一条即换键；图片 part 只入 `[type:sha8]` 摘要，防止 base64 撑爆签名材料 |
| 4 | **显式声明缺省** | `internal/upstream/headers.go` `ChatHeaders` | 缺什么就发 `X-No-Authorization` / `X-No-User-Id` / `X-No-Enterprise-Id`，而不是静默省略 |
| 5 | **body 形状归一化** | `internal/upstream/payload.go` | 强制 `stream:true`、`developer→system`、`max_completion_tokens→max_tokens`、`image_url` 字符串→对象、`tool_choice` 归一、`reasoning_effort` 降级 |
| 6 | **指纹脱敏** | `internal/upstream/sanitize.go` | 清掉消息里的**别家客户端指纹串**（`x-anthropic-billing-header`、`cc_*`），并修了 `tool_calls.arguments`、`content=null` 两个盲区 |
| 7 | **设备令牌三源 + 缓存** | `internal/upstream/device_token.go` | 每号 / 全局 / 文件兜底，文件读取 5 分钟 TTL 缓存、>1KB 视为异常丢弃、读失败不回注旧值 |
| 8 | **传输层加固** | `internal/upstream/transport.go` | 建连 10s / keepalive 15s / TLS 握手 10s / 空闲连接 30s / 响应头 60s；失败后 `CloseIdleConnections`；**置空 `TLSNextProto` 禁 h2**（见 §5 取舍） |
| 9 | **错误分类 + 重试纪律** | `internal/upstream/client.go`（`ErrKind`）、`internal/pool` | 429 code=6004 模型级限流、11101 参数错不罚号、12153 连续计数才禁用等；不同错误不同处置，不做一刀切重发 |
| 10 | **有界内存** | `internal/session/ids.go` `RequestIDForKey` 注释 | 明确把「纯派生」当作 `sync.Map` 无界增长的反面教材：映射表必须有界 |
| 11 | **测试即契约** | 全仓库 `*_test.go`（含 `useragent_test.go`、`cache_key_test.go`、`sanitize_test.go`） | 每条纪律都有断言：UA 形态、ID 作用域、内存有界、形状归一 |

---

## 2. 方案 A 旧代码的指纹差异盘点

| 字段 | 内核真实行为（证据） | 旧 shim 行为 | 后果 |
|---|---|---|---|
| `X-App-Version` | 安装版本（本机 2.5.2） | 写死 `2.5.0`（`TA_APP_VERSION` 默认值） | 每次请求自带「旧版本客户端」标记；App 升级后差异持续存在 |
| `X-Session-Id` / `X-Teleai-Root-Session-Id` | 一个对话一个内核会话 ID | 会话键 = **第一条 user 消息的 SHA1** | 两个「你好」开场的独立对话共用同一 `ses_`；历史被压缩/开场白变化时同一对话又换 ID |
| `X-Message-Id` | 整轮 agent loop 复用（B-MSG-01） | `kernID("msg")` **每次请求新建**（401 重发也换） | 同一轮工具循环在服务端看是几十个「不同 assistant message」 |
| 会话/轮次映射 | 内核有明确作用域 | `sessByConv` + 无上限 map；无轮次概念 | 长跑内存随对话数无界增长；轮次信息完全缺失 |
| body 形状 | Go `json.Marshal(map)` → **字母序**（实测 body 前缀 `{"max_tokens":…,"messages":…`；images 全字段字母序） | 原样转发调用方字节（pi 的插入序） | body 键序是一个稳定的「非内核客户端」特征 |
| `developer` / `max_completion_tokens` / `image_url` 字符串形态 | 内核只发 `system` / `max_tokens` / 对象形态 | 原样透传（pi 默认发 `max_completion_tokens`、`stream_options`、`store:false`） | 字段名与内核不同；部分会被上游按非法参数拒 |
| 模型名 | 只会是 `chat-*` / `vision-*` / `image-*` | 原样转发（可能带 `gpt-4o` 之类） | 上游看到内核从不使用的模型名 |
| 401/403 处置 | — | **任何** 401/403 都重读 token 再发一次 | 把风控(40105)/封禁(40109)/版本过低(40301)/签名错(40104)也当成 token 过期，多打一次上游，且丢掉原始错误体 |
| 传输层超时 | 内核默认 Transport | `&http.Client{}`（无响应头超时、无 keepalive 探测） | 半死连接可能卡到系统重传窗口 |

同时**已经对齐、本轮不许碰**的部分（`docs/wire-fidelity.md` §1.1 实测）：出站头集合与顺序 25/25、
`Accept-Encoding: gzip`、UUIDv7 的 `X-Request-Id`、两轮 HMAC 签名、`ses_`/`msg_` 形状、
生图端点用 Go 默认 UA 且不带 chat 专属头。

---

## 3. 本轮落地

### 3.1 作用域阶梯（`scripts/go/fingerprint.go`）

| 层 | 字段 | 生命周期 | 取值来源（优先级从左到右） |
|---|---|---|---|
| L0 设备 | `X-Superagent-Device-Id` / `-Install-Id` | 安装级，永不随机 | `app-auth/device-meta.json` 真值（`TA_DEVICE_ID` / `TA_INSTALL_ID` 可覆盖） |
| L1 版本 | `X-App-Version` | 安装级 | `TA_APP_VERSION` > `<dataDir>/logs/main-<ver>.log` 文件名探测 > 内置回落 `2.5.2` |
| L2 会话 | `X-Session-Id` = `X-Teleai-Root-Session-Id` | 一个对话 | 客户端 `X-TA-Session-Id` > body `conversation_id`/`conversationId`（含 `metadata.*`）> `sha256(进程盐 + system 签名 + 首条 user 签名)` |
| L3 轮次 | `X-Message-Id` **与 `X-Request-Id`** | 一次用户发送（整轮 agent loop） | 客户端 `X-TA-Turn-Id` > `sha256(进程盐 + 会话键 + body 轮次键)`，轮次键 = **最后一条** user 消息的「序号:内容签名」 |
| L4 每次发送 | `X-Superagent-Nonce` / `-Timestamp` / `-Signature` / `X-Teleai-Upstream-Request-Id` | 每次 HTTP 发送 | 每次新建 |

> L3/L4 的边界是 **2026-10-06 真机拦截实测**出来的（一个本地 sink 拦下内核出站请求，同一会话两个对话轮、每轮 2 次模型调用）：
> 同一轮内 4 次请求的 `X-Message-Id` 与 `X-Request-Id` **逐字相同**，只有 nonce/时间戳/签名/Upstream-Request-Id 在变。
> 完整记录见 §8。此前的静态分析认为 `X-Request-Id` 每请求新建，已被实测否定。

会话 ID 仍是「真实内核会话 > 形状对齐的合成 `ses_`」；合成路径的编码算法不变（已逆向验证）。
映射表改为**有界 + 惰性过期**（会话 1024 条 / 12h，轮次 4096 条 / 6h），并在超限时淘汰最旧项。

### 3.2 轮次键为什么要取「最后一条 user 消息」

一次用户发送内的所有上游调用（工具循环多轮、pi 重试、换 token 重发）body 里
**最后一条 user 消息恒定** → 同键；用户发下一条消息 → 换键；序号入键 → 两轮里内容相同的「继续」不会被并成一轮。
这与参照项目 `TurnKey` 的语义与理由完全一致（`internal/session/ids.go` 注释）。

### 3.3 body 形状归一化（`scripts/go/normalize.go`）

- 键序：`UseNumber` 解码 → `json.Marshal` 重新编码，顶层与嵌套**全部字母序**，与内核的 `json.Marshal(map)` 同形；数字字面量逐字保留。
- `max_completion_tokens → max_tokens`（显式 `max_tokens` 优先；0/null/非数值不翻译）。
- `developer → system`（只认这一个值，其余 role 一律不动）。
- `image_url` 字符串形态 → `{"url": …}` 对象形态。
- 模型名：`chat-*` / `vision-*` / `image-*` / `embedding-*` / `rerank-*` 前缀透传，其余按 `TA_MODEL_POLICY` 改写为 `TA_DEFAULT_MODEL`（默认 `chat-pro`）或 `passthrough` 保留。
- 首次见到新的字段集合打印一行**字段名**（不打印内容），便于与内核真实 body 做字段级比对。
- 关掉总开关 `TA_NORMALIZE_BODY=0` 即完全还原旧行为；坏 JSON 原样返回（不二次错误化）。

不做的事（有意）：不删消息、不改正文、不伪造 system prompt / tools —— 那会改变真实执行语义，
见 `docs/scheme-a-alignment-plan-2026-09-17.md` §7。

### 3.4 传输层加固（`scripts/go/transport.go`）

在 `http.DefaultTransport` 的 **Clone** 上只覆写超时与池容量（建连 10s、keepalive 15s、TLS 握手 10s、
空闲 30s、响应头 60s、空闲连接 100/20），传输失败后清空闲池。
**不关闭 HTTP/2**：置空 `TLSNextProto` 会把 ClientHello 的 ALPN 从 `["h2","http/1.1"]` 变成 `["http/1.1"]`，
那是主动制造一个 TLS 层新差异，与「与内核同源」的目标相反（参照项目禁 h2 是为了治半死 h2 连接，取舍条件不同）。

### 3.5 拒绝分类与停止规则（`scripts/go/upstream_errors.go`）

- 非 2xx 时**预读 4KiB** 用于分类，随后把「前缀 + 剩余」原样回给调用方（错误体一字不丢）。
- `40105`（风控）/ `40109`（封禁）/ `40301`（版本过低）→ 本账号进入**本地停止状态**（默认 30 分钟，`TA_RISK_COOLDOWN_MIN`），
  期间 `gwSend` 直接返回原因，**不发任何上游请求**；`TA_STOP_ON_RISK=0` 可关。
- `429` → 保留 `Retry-After`，shim 自己**不**自动重试（避免与调用方重试叠加）。
- `401/403` → 只有「token 文件真的读出了**不同**的 token」才重发一次，且重发复用同一 `X-Message-Id`（同一轮）。

### 3.6 pi 侧作用域注入（`scripts/pi/teleagent-fingerprint.ts`）

shim 从 body 猜轮次是兜底；pi 自己知道得更准，所以加一个**只对本机 shim 生效**的扩展：

| 头 | 来自 pi 的什么 | 语义 |
|---|---|---|
| `X-TA-Session-Id` | `ctx.sessionManager.getSessionId()` | 一个 pi 会话一个值（fork/resume 后跟着变） |
| `X-TA-Turn-Id` | `agent_start` 事件时新建 UUID | 一次用户发送一个值（整轮内工具循环与重试不变） |

两个头**只到本机 shim**，shim 读走作用域后按内核那 25 个头出站，`X-TA-*` 不入上行（有测试断言）。
非 TeleAgent provider（DeepSeek/OpenAI/…）一个头都不加。安装：

```bash
cp scripts/pi/teleagent-fingerprint.ts ~/.pi/agent/extensions/
# 之后在 pi 里 /reload
```

---

## 4. 验证（全部本地，不发真实上游探测请求）

```bash
# 1) 单元 + 集成测试（含「出站头集合 == 内核 25 个头」「签名可被独立重算」）
cd scripts/go && go test ./...

# 2) pi 扩展行为自测（假的 pi API，不需要 pi 运行）
node --experimental-strip-types scripts/pi/test-teleagent-fingerprint.mjs
```

`scripts/go/wire_test.go` 起一个**假网关**（httptest），驱动真实 handler，断言：
1. 出站头**集合**精确等于内核 dump 的 25 个（多一个少一个都失败）；
2. `X-Superagent-Signature` 用文档化的两轮 HMAC **独立重算**一致；
3. 同一对话三次请求（含一次工具循环形态）`X-Session-Id` 稳定、同轮 `X-Message-Id` 复用、换轮换新；
4. 每次发送 `X-Request-Id`/`Nonce`/`Upstream-Request-Id` 都新；
5. 生图端点：UA 为 `Go-http-client/1.1`、`Run-Unit-Type: tool_call`、不带 chat 专属头；
6. `X-TA-*` 不被转发上游。

`scripts/go/gwsend_test.go` 继续锁住重发纪律：401 + token 真变了 → 重发一次且**复用同一 `X-Message-Id`**、
新建 `X-Request-Id`；401 + token 未变 → 只有一次请求；`40109` → 只发一次并进入停止状态；`429` → 不重试且状态码原样透传。

真机端到端（编译后的 `teleagent-shim.exe` + 本地假网关，`TA_GATEWAY_URL` 指向假网关）：
已实测三次请求的签名被 Python 独立重算校验为 OK、L2 会话 ID 三次同值、L1/L3/L4 作用域符合预期；
该命令与假网关脚本属一次性验证，不入库（避免把真实 token 落盘）。

与**真内核**对照（需要 App 在运行、且要有一条真实内核流量）：

```bash
# 从内核进程内存 dump 一条真实请求（头 + body）
<TeleAgent自带python> scripts/scan-gateway-req.py
# 逐字段对比内核 vs shim
<TeleAgent自带python> scripts/compare-wire.py <内核pid> <shim pid>
```

对照时看两件事：① 头集合/顺序是否仍 25/25；② shim 启动日志里那行
`出站 body 顶层字段: …` 与内核 body 的字段集合差在哪（这是本轮新增的审计入口）。

---

## 5. 有意**不**照搬的项

| 参照项目做法 | 为什么不搬 |
|---|---|
| 禁 h2（置空 `TLSNextProto`） | 改 ALPN = 改 TLS ClientHello；方案 A 的根基就是与内核同源。它的收益是治半死 h2，代价在它那边可接受，在我们这边是自伤 |
| 伪造官方 system prompt / tools 全集 | 会改变真实执行语义与能力（`scheme-a-alignment-plan` §7 已列为不优先方向）；工具声明必须对应实际可执行集合 |
| `X-No-*` 缺省声明头 | 参照项目是 against CodeBuddy 上游、有真机证据；TeleAgent 网关**没有**任何 `X-No-*` 证据，凭空新增头就是新指纹 |
| UA 随机化 | 参照项目明确「官方无任何 UA 随机化，故默认确定性」；随机化反而是更显眼的特征 |
| 多账号池 / 换号轮转 | 参照项目的账号池是为了绕限流，同时自带「同 IP 多号 = 风控」风险（它自己把 global 域在途上限压到 2）。本仓库单账号，不引入 |
| `prompt_cache_key` 注入 | 上游支持是它在 CodeBuddy 侧实测出来的（费用降 ~17×）；TeleAgent 网关是否认这个字段我们**没有证据**，不凭空注入 |
| 显式 `Retry-After` 后自动重试 | 参照项目有账号池可换号，重试收益大；这里单账号，重试只有重复打上游的风险 |

---

## 6. 证据边界与残余差异

能证明：本轮改动修掉了上表列出的**确定性差异**，且出站头集合/签名在测试里被锁死，回归会被测出来。
不能证明：这些差异与任何一次封禁存在因果关系（`docs/scheme-a-alignment-plan-2026-09-17.md` §1 的边界仍然成立）。

仍然无法伪装（与 `wire-fidelity.md` §5 一致，此处不重复）：

1. **行为层**：内核还会打 `/app`、`/global/session/status`、心跳、其他 sapi 接口；一个账号「只发 chat/completions」本身是异常信号。缓解：TeleAgent 常开，让真实流量打底。
2. **body 内容层**：内核发的是它自己的 agent 会话（巨型 system prompt + 全套内核工具）；方案 A 发的是调用方的消息与工具集。**本轮只归一形状，不伪造内容。**
3. **审核链**：内核对每个工具调用有 input/output review，方案 A 没有（见 `scheme-a-alignment-plan` C 包）。
4. **出口 IP / 设备**：同机同 IP 天然一致；`deviceId`/`installId` 从磁盘真值读，改指纹见 `scripts/randomize-fingerprint.py`。

---

## 7. 环境变量速查（本轮新增）

| 变量 | 默认 | 作用 |
|---|---|---|
| `TA_APP_VERSION` | 探测（回落 2.5.2） | 覆盖 `X-App-Version` |
| `TA_GATEWAY_URL` / `TA_IMAGES_URL` | 官方地址 | 显式指定出站地址（覆盖中继自动跟随） |
| `TA_RELAY` | 开 | `0` = 不跟随 App 的本地中继（见 §8.4） |
| `TA_FP_SALT` | 进程随机 | 固定派生盐（复现同一批 ID 时用） |
| `TA_DEBUG` | 关 | 打印每请求作用域（ID 已脱敏） |
| `TA_NORMALIZE_BODY` | 开 | `0` 关闭 body 归一化 |
| `TA_BODY_DROP_KEYS` | `store,prompt_cache_key,prompt_cache_retention` | 内核从不发的 body 字段（空串 = 不删） |
| `TA_MODEL_POLICY` / `TA_DEFAULT_MODEL` | `map` / `chat-pro` | 非内核别名空间的模型名处置 |
| `TA_STOP_ON_RISK` / `TA_RISK_COOLDOWN_MIN` | 开 / 30 | 风控·封禁·版本过低后的本地停止 |
| `TA_SHIM_URL` / `TA_FP_HEADERS` | `http://127.0.0.1:8788` / 开 | pi 扩展的作用域注入目标与开关 |

---

---

## 8. 真机对齐实测（2026-10-06，App 2.5.2）

本节是**实测**，不是推理。方法：内核与云之间本来就存在一个本地中继，把它临时换成一份**行为完全相同、只多记请求头**的副本（仍然在本地拦掉 `/security/*`，不向云发审查数据），就能拿到内核每一次出站请求的逐字头与 body 字段。采完立即恢复原服务。

### 8.1 先发现的事：本机 App 的模型流量并不直连云

```
<dataDir>/internal-debug.yaml          # teleagent-review-sink 安装时写的设备级调试覆盖
  apiBaseUrl: http://127.0.0.1:9923
  llmBaseUrl: http://127.0.0.1:9923/superCowork/sapi
```

于是这台机器上 App 的真实链路是：

```
内核(Go) --明文HTTP(Host: 127.0.0.1:9923)--> sink(Node) --HTTPS--> agent.teleai.com.cn
                                              ├─ /security/* 本地直接回「放行」，绝不外发
                                              └─ 其余路径（chat/completions）原样透传（Host 改写为真域名）
```

**推论**：云端看到的 TLS 指纹是 **Node/OpenSSL**，不是 Go；而且这台机器上 App **根本不发**
`security/instruction/review`（被本地拦下了）。

### 8.2 头的真实作用域（同一会话两个对话轮 × 每轮 2 次模型调用）

| 字段 | 轮 1（请求 #1 #2） | 轮 2（请求 #3 #4） | 结论 |
|---|---|---|---|
| `X-Message-Id` | `msg_10f51c461001…`（两次相同） | `msg_10f51d718001…`（两次相同） | **轮次作用域**，值 = 本轮 user 消息 id |
| `X-Request-Id` | `01a10f51-c45f-…`（两次相同） | `01a10f51-d716-…`（两次相同） | **轮次作用域**（轮内建一次的 UUIDv7） |
| `X-Teleai-Upstream-Request-Id` | 两次不同 | 两次不同 | 每次 HTTP 发送 |
| `X-Superagent-Nonce` / `-Timestamp` / `-Signature` | 每次不同 | 每次不同 | 每次 HTTP 发送 |
| `X-Session-Id` / `X-Teleai-Root-Session-Id` | 同值 | 同值（会话未变） | 会话作用域 |

> **对旧结论的修正**：`docs/scheme-a-alignment-plan-2026-09-17.md` 的 B-MSG-01（据静态分析）“每次模型 HTTP 请求生成新的 `X-Request-Id`”
> **与实测不符**——实测同一轮内多次请求该头逐字相同。shim 已按实测实现（轮次作用域）。

### 8.3 body 字段集（每轮 2 次请求完全一致）

字段集：`{max_tokens, messages, model, stream, stream_options, tool_choice, tool_stream, tools}`（字母序 = Go map 序列化）。标量值：

| 字段 | 值 | 说明 |
|---|---|---|
| `model` | `"chat-pro"` | 发别名，不是真实模型名 |
| `stream` | `true` | |
| `stream_options` | `{"include_usage":true}` | |
| `tool_choice` | `"auto"` | 有 tools 时总发 |
| `tool_stream` | `true` | **非 OpenAI 标准字段**，内核总是发 |
| `max_tokens` | `131072` | 已改过上限（见 asar-integrity 文档 65536→131072） |
| `temperature` / `store` / `prompt_cache_key` | 不存在 | 内核从不发 |

`scripts/go/normalize.go` 已按此对齐：补 `stream/stream_options/tool_stream`（有 tools 再补 `tool_choice=auto`），
默认删 `store/prompt_cache_key/prompt_cache_retention`。

### 8.4 两个 hop 的 TLS 指纹对比（为什么 shim 默认跟随中继）

同一个 TLS 探测端点各抓一次 ClientHello：

| | App 当前云端路径（sink → 云，Node） | 方案 A 直连（shim → 云，Go） |
|---|---|---|
| cipher suites | **52 个**（`0x1302,0x1303,0x1301,0xc02f,…`） | **13 个**（`0xc02b,0xc02f,0xc02c,0xc030,0xcca9,0xcca8,0xc009,0xc013,…`） |
| ALPN | **无 ALPN 扩展** | `h2,http/1.1` |
| 扩展序列 | `65281,11,10,35,22,23,13,43,45,51` | `11,65281,23,18,5,10,13,50,16,43,51` |
| groups | `0x11ec,0x1d,0x17,0x1e,0x18,0x19,0x100,0x101` | `0x11ec,0x11eb,0x11ed,0x1d,0x17,0x18,0x19` |
| ClientHello 长度 | 1559 | 1492 |

→ 两者**完全不同源**。因为本机装了 sink，App 到云的 TLS 是 Node 的；只改头不改 TLS 无法对齐。
所以 shim 默认**跟随 App 走同一个中继**（`scripts/go/relay.go`：读 `internal-debug.yaml` 的 `llmBaseUrl`，
且只在「本机回环 + 端口在听」时才采用），此时：

- 云端看到的 TLS、头（含大小写与顺序）、Host、连接池与 App 的模型请求**完全一致**（同一份 Node 代码）；
- shim 到中继这一段也是明文 HTTP、`Host: 127.0.0.1:<port>`，与内核到中继那一段同形；
- 中继服务不在听 / 未装 → 自动回落直连（不会把请求打到空气里）；
- 想强制直连：`TA_RELAY=0` 或显式 `TA_GATEWAY_URL`。

### 8.5 实测后改了什么

| 改动 | 依据 |
|---|---|
| `X-Request-Id` 改为**轮次作用域**（同一轮内复用，含重试） | §8.2 |
| body 补 `stream` / `stream_options` / `tool_stream` / `tool_choice`，删 `store` 等 | §8.3 |
| 新增 `relay.go`：默认跟随 App 的本地中继 | §8.4 |
| `X-App-Version` 自动探测（旧代码写死 2.5.0） | 实测 `2.5.2` |
| 测试新增/改写：轮次作用域（两个头）、内核 body 字段集、中继探测 | `scripts/go/*_test.go` |

### 8.6 怎么复现这套实测（下次 App 升级后重跑）

```bash
# 1) 内核出站请求（从进程内存 dump）
<TeleAgent自带python> scripts/kernel-wire-dump.py <内核pid>

# 2) TLS 指纹：拿一个临时中继副本，上游指向本地 TLS 探针，各抓一次 ClientHello
node scripts/tls-hello-probe.js 9997 node

# 3) shim 自己的出站请求：假网关逐头断言
cd scripts/go && go test -run Wire -v ./...
```

> 提醒：切换到临时中继副本时，务必确保它**仍然在本地拦掉 `/security/*`**（否则本机命令/文件内容会发到云）；
> 采完立即恢复原服务并确认 `/health`。

---

## 附录：本机证据定位

- 参照项目只读副本：`D:\tele proxy\ref\workbuddy2api-panel`（`git clone --depth 1`，经 `127.0.0.1:7897` 代理）。
- 内核真实 wire：`docs/wire-fidelity.md` §1（25 个头，逐字）。
- 生图端点 wire（UA = `Go-http-client/1.1`）：`docs/image-and-vision.md` §1.1。
- 错误码表：`docs/signature-algorithms.md` §1.5。
- App 版本证据（`logs/main-2.5.2.log`、`main-2.5.2.old.log`）：`docs/local-monitoring.md`、本轮 `detectAppVersion()` 的实现依据。
- 内核工具清单（用于说明「工具集差异」不可伪造）：`docs/kernel-internals.md` §6。
