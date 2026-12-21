// fingerprint.go — 方案 A 的出站指纹层（对齐 workbuddy2api-panel 的「指纹分层」工程）。
//
// 参照项目（linguo2625469/workbuddy2api-panel）把客户端指纹拆成三件事：
//  1. **分层**：设备层 / 账号层 / 会话层 / 轮次层 / 请求层，各层各有一个稳定的作用域，
//     绝不串层（internal/upstream/headers.go injectConversationHeaders、internal/session/ids.go）；
//  2. **确定性派生**：该稳定的字段用 sha256(固定盐 + 业务键) 派生，跨重启恒定、账号/会话间互异，
//     而不是每次随机（deriveAccountStableID / RequestIDForKey）；
//  3. **有界内存**：所有映射都有上限与惰性过期，不许随会话数无界增长（RequestIDForKey 的纯派生设计）。
//
// 本文件把这套纪律落到 TeleAgent 内核真实发出的那 25 个头（见 docs/wire-fidelity.md）上。
// **只改取值与作用域，不增删任何上行头**（头集合与顺序必须与内核逐字一致）。
//
// 作用域阶梯（左 = 生命周期最长）：
//
//	L0 设备层  X-Superagent-Device-Id / Install-Id
//	            → app-auth/device-meta.json 的真值，进程内只读一次，绝不在请求时随机化
//	L1 版本层  X-App-Version
//	            → 从 App 日志文件名探测安装版本（旧代码写死 2.5.0，装机 2.5.2 时是硬指纹差异）
//	L2 会话层  X-Session-Id / X-Teleai-Root-Session-Id
//	            → 一个对话一个值：客户端声明 > body 的 conversation_id > 进程盐派生粘性键
//	L3 轮次层  X-Message-Id 与 X-Request-Id
//	            → 一次用户发送（含工具循环、重试、换 token 重发）一对值不变；换轮两个都换。
//	              2026-10-06 真机实测：X-Message-Id = 本轮 user 消息 id；X-Request-Id = 本轮建一次的 UUIDv7；
//	              二者在同一用户发送的多次模型调用里完全相同（之前依据静态分析以为 X-Request-Id 每请求新，实测否）。
//	L4 请求层  X-Superagent-Nonce / -Timestamp / -Signature / X-Teleai-Upstream-Request-Id
//	            → 每次 HTTP 发送都新
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 客户端（pi 扩展 scripts/pi/teleagent-fingerprint.ts）注入的本地头。
// 只用于本机 shim 内部的作用域判定，**绝不转发到云网关**（上行头集合与内核保持一致）。
const (
	hdrTASession = "X-Ta-Session-Id"
	hdrTATurn    = "X-Ta-Turn-Id"
)

// 映射表上限与惰性过期：多轮长跑时内存不随对话数无界增长。
const (
	maxSessionEntries = 1024
	maxTurnEntries    = 4096
	sessionIdleTTL    = 12 * time.Hour
	turnIdleTTL       = 6 * time.Hour
)

// fpSalt 进程级派生盐：会话/轮次键都掺盐，派生值无法被外部按可观测内容预计算。
// 重启换新（内核的本地会话本来也不跨重启复用）。需要复现同一批 ID 时可用 TA_FP_SALT 固定。
var fpSalt = newFingerprintSalt()

func newFingerprintSalt() []byte {
	if v := strings.TrimSpace(os.Getenv("TA_FP_SALT")); v != "" {
		return []byte(v)
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return []byte(fmt.Sprintf("ta-shim-fallback-%d", time.Now().UnixNano()))
	}
	return b
}

// deriveID 稳定派生 64 hex：同 purpose + 同参 → 同值；参数不同 → 不同值；跨进程有盐 → 不可预计算。
func deriveID(purpose string, parts ...string) string {
	h := sha256.New()
	h.Write(fpSalt)
	h.Write([]byte{0})
	h.Write([]byte(purpose))
	for _, p := range parts {
		h.Write([]byte{0})
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---------- L1 版本层：探测 App 安装版本 ----------

var appVersionLogRe = regexp.MustCompile(`^main-(\d+\.\d+\.\d+(?:\.\d+)?)\.log$`)

// detectAppVersion 从 <dataDir>/logs/main-<ver>.log 的文件名探测 App 安装版本。
// 旧代码把 X-App-Version 写死 2.5.0，装机 2.5.2 时每次请求都带一个「只属于旧版本」的版本号；
// 这里以最新 mtime 的日志文件名为准（导出/备份日志 *.old.log 不匹配）。
// 失败返回 ""（调用方回落内置默认值并告警）。
func detectAppVersion(dir string) string {
	ents, err := os.ReadDir(filepath.Join(dir, "logs"))
	if err != nil {
		return ""
	}
	best, bestMod := "", time.Time{}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		m := appVersionLogRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		if st.ModTime().After(bestMod) {
			bestMod, best = st.ModTime(), m[1]
		}
	}
	return best
}

// ---------- L2/L3：作用域解析 ----------

// scopeInput 一次请求的作用域输入（会话键 + 轮次键），出处只进日志。
type scopeInput struct {
	sessionKey    string // 会话作用域（决定 X-Session-Id）
	turnKey       string // 轮次作用域（决定 X-Message-Id）；空 = 本请求独立
	firstUserText string // 仅用于建内核会话时生成标题，不参与签名
	sessionSource string // client | body | derived
	turnSource    string // client | derived | request
}

func (s scopeInput) logLine() string {
	return fmt.Sprintf("session=%s(%s) turn=%s(%s)", maskID(s.sessionKey), s.sessionSource,
		maskID(s.turnKey), s.turnSource)
}

// gwScope 一次出站发送的最终标识。
//
// **2026-10-06 真机实测修正**（local sink 抓到同一会话两个对话轮、每轮 2 次模型请求）：
//   - L3 轮次层：`X-Message-Id`（= 本轮的 user 消息 id）与 `X-Request-Id`（本轮创建一次的 UUIDv7）
//     在整个用户发送内**都不变**（含工具循环与重试）；
//   - L4 每次发送变的只有：`X-Superagent-Nonce` / `-Timestamp` / `-Signature` / `X-Teleai-Upstream-Request-Id` / Content-Length。
//
// 所以 requestID 属于轮次作用域，不能每次发送新建（旧实现这么做过，是错的）。
type gwScope struct {
	sessionID string
	messageID string // X-Message-Id：轮次作用域
	requestID string // X-Request-Id：轮次作用域（实测与 messageID 同生命周期）
	input     scopeInput
}

// buildScopeInput 按「客户端声明 > body 自带 > 派生」的优先级定会话键与轮次键。
// stickyMaterial 是派生会话键的素材（system 签名 + 首条 user 消息签名），
// bodyTurnKey 是 body 派生轮次键的素材（最后一条 user 消息的「序号:签名」）。
func buildScopeInput(r http.Header, body []byte, stickyMaterial, bodyTurnKey, firstText string) scopeInput {
	in := scopeInput{firstUserText: firstText}
	if v := strings.TrimSpace(r.Get(hdrTASession)); v != "" {
		in.sessionKey, in.sessionSource = "cli:"+v, "client"
	} else if v := bodyConversationID(body); v != "" {
		in.sessionKey, in.sessionSource = "conv:"+v, "body"
	} else {
		in.sessionKey, in.sessionSource = "der:"+deriveID("session", stickyMaterial), "derived"
	}
	if v := strings.TrimSpace(r.Get(hdrTATurn)); v != "" {
		in.turnKey, in.turnSource = "cli:"+v, "client"
	} else if bodyTurnKey != "" {
		in.turnKey, in.turnSource = "der:"+deriveID("turn", in.sessionKey+"|"+bodyTurnKey), "derived"
	} else {
		in.turnSource = "request"
	}
	return in
}

// bodyConversationID 从 body 提取客户端自带的对话 ID（snake/camel，metadata 优先）。
// 透传优先、不伪造：客户端没给就返回空，由调用方走派生键。
func bodyConversationID(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var obj struct {
		ConversationID   string `json:"conversation_id"`
		ConversationIDCC string `json:"conversationId"`
		Metadata         struct {
			ConversationID   string `json:"conversation_id"`
			ConversationIDCC string `json:"conversationId"`
		} `json:"metadata"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	for _, v := range []string{
		obj.Metadata.ConversationID, obj.Metadata.ConversationIDCC,
		obj.ConversationID, obj.ConversationIDCC,
	} {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---------- 消息文本签名（参照项目 ids.go 的 contentSignature / TurnKey） ----------

type msgHead struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func msgHeadOf(raw json.RawMessage) (msgHead, bool) {
	var h msgHead
	if json.Unmarshal(raw, &h) != nil {
		return h, false
	}
	return h, true
}

// contentSignature 消息 content 的确定性签名：
//   - 字符串形态 → 原文（与旧版纯文本会话键完全一致，键值零漂移）；
//   - 数组形态（多模态 parts）→ 文本 part 无缝拼接，非文本 part 记 "[type:sha8]"，
//     避免 data: base64 内联图把签名材料撑爆（参照项目 G1 修复）。
//   - 空/null/无可签名内容 → ""（不伪造）。
func contentSignature(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	switch s[0] {
	case '"':
		var str string
		if json.Unmarshal(raw, &str) != nil {
			return ""
		}
		return str
	case '[':
		var parts []json.RawMessage
		if json.Unmarshal(raw, &parts) != nil {
			return ""
		}
		var b strings.Builder
		for _, pr := range parts {
			var p struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(pr, &p) != nil {
				return ""
			}
			if p.Type == "" || p.Type == "text" {
				b.WriteString(p.Text)
				continue
			}
			sum := sha256.Sum256(pr)
			b.WriteString("[" + p.Type + ":" + hex.EncodeToString(sum[:4]) + "]")
		}
		return b.String()
	}
	return ""
}

// systemSignature 所有 system/developer 消息的内容签名串（通常就是那条大 system prompt）。
func systemSignature(msgs []json.RawMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		h, ok := msgHeadOf(m)
		if !ok || (h.Role != "system" && h.Role != "developer") {
			continue
		}
		b.WriteString(contentSignature(h.Content))
		b.WriteByte('\n')
	}
	return b.String()
}

// firstUserSignature 第一条 user 消息的内容签名（粘性会话键素材）。
func firstUserSignature(msgs []json.RawMessage) string {
	for _, m := range msgs {
		h, ok := msgHeadOf(m)
		if !ok || h.Role != "user" {
			continue
		}
		if sig := contentSignature(h.Content); sig != "" {
			return sig
		}
		return ""
	}
	return ""
}

// turnKeyOf 轮次键 = 最后一条 user 消息的「序号:签名」。
// 取最后一条而不是第一条：一次用户发送内的所有上游调用（工具循环多轮、重试、换 token 重发）
// body 里最后一条 user 消息恒定 → 同键；用户发下一条消息 → 换键。
// 序号入键：两轮里内容相同的「继续」不会被并成一轮。
func turnKeyOf(msgs []json.RawMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		h, ok := msgHeadOf(msgs[i])
		if !ok || h.Role != "user" {
			continue
		}
		sig := contentSignature(h.Content)
		if sig == "" {
			return "" // 该轮无可签名内容：不建立聚合键，不许往前找（会让键随 step 漂移）
		}
		return fmt.Sprintf("u%d:%s", i, sig)
	}
	return ""
}

// ---------- 有界映射表 ----------

type fpSession struct {
	id      string
	lastUse time.Time
}

type fpTurn struct {
	msgID   string
	reqID   string
	lastUse time.Time
}

type fpState struct {
	mu       sync.Mutex
	sessions map[string]*fpSession
	turns    map[string]*fpTurn
}

var fp = &fpState{sessions: map[string]*fpSession{}, turns: map[string]*fpTurn{}}

// sessionFor 取（或建立）会话作用域的 X-Session-Id。
func (f *fpState) sessionFor(key, firstUserText string, create func(string) string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if e, ok := f.sessions[key]; ok && now.Sub(e.lastUse) < sessionIdleTTL {
		e.lastUse = now
		return e.id
	}
	id := create(firstUserText)
	f.sessions[key] = &fpSession{id: id, lastUse: now}
	f.evictSessionsLocked(now)
	return id
}

// turnFor 取（或建立）轮次作用域的两个 ID：
// X-Message-Id（本轮 user 消息 id）与 X-Request-Id（本轮创建一次的 UUIDv7）。
// 同一轮内所有模型请求（含工具循环、重试、换 token 重发）复用同值；换轮换新。
func (f *fpState) turnFor(turnKey string) (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if e, ok := f.turns[turnKey]; ok && now.Sub(e.lastUse) < turnIdleTTL {
		e.lastUse = now
		return e.msgID, e.reqID
	}
	msg, req := kernID("msg"), uuidv7()
	f.turns[turnKey] = &fpTurn{msgID: msg, reqID: req, lastUse: now}
	f.evictTurnsLocked(now)
	return msg, req
}

func (f *fpState) evictSessionsLocked(now time.Time) {
	for k, e := range f.sessions {
		if now.Sub(e.lastUse) > sessionIdleTTL {
			delete(f.sessions, k)
		}
	}
	for len(f.sessions) > maxSessionEntries {
		oldestK, oldest := "", now
		for k, e := range f.sessions {
			if oldestK == "" || e.lastUse.Before(oldest) {
				oldestK, oldest = k, e.lastUse
			}
		}
		delete(f.sessions, oldestK)
	}
}

func (f *fpState) evictTurnsLocked(now time.Time) {
	for k, e := range f.turns {
		if now.Sub(e.lastUse) > turnIdleTTL {
			delete(f.turns, k)
		}
	}
	for len(f.turns) > maxTurnEntries {
		oldestK, oldest := "", now
		for k, e := range f.turns {
			if oldestK == "" || e.lastUse.Before(oldest) {
				oldestK, oldest = k, e.lastUse
			}
		}
		delete(f.turns, oldestK)
	}
}

// ---------- 组装 ----------

// scopeForChat 普通聊天 / 视觉（带图）请求的作用域。
func scopeForChat(r http.Header, body []byte) gwScope {
	msgs := messagesOf(body)
	sysSig := systemSignature(msgs)
	firstSig := firstUserSignature(msgs)
	in := buildScopeInput(r, body, sysSig+"|"+firstSig, turnKeyOf(msgs), firstUserText(msgs))
	return fpScope(in)
}

// scopeForImages 生图 / 图生图请求的作用域（以 prompt 作会话与轮次素材）。
func scopeForImages(r http.Header, body []byte) gwScope {
	var in struct {
		Prompt string `json:"prompt"`
	}
	_ = json.Unmarshal(body, &in)
	material := "images|" + in.Prompt
	turnMaterial := ""
	if in.Prompt != "" {
		turnMaterial = "prompt:" + in.Prompt
	}
	si := buildScopeInput(r, body, material, turnMaterial, in.Prompt)
	return fpScope(si)
}

func fpScope(in scopeInput) gwScope {
	sess := fp.sessionFor(in.sessionKey, in.firstUserText, func(text string) string {
		return newKernelSession(text, in.sessionKey)
	})
	msg, req := "", ""
	if in.turnKey != "" {
		msg, req = fp.turnFor(in.turnKey)
	} else {
		msg, req = kernID("msg"), uuidv7() // 无轮次键（无 user 消息）：本请求独立，不复用
	}
	sc := gwScope{sessionID: sess, messageID: msg, requestID: req, input: in}
	if debugEnabled() {
		log.Printf("[go-shim] scope %s msg=%s req=%s", in.logLine(), maskID(msg), maskID(req))
	}
	return sc
}

// maskID 日志脱敏：只留前缀，避免把完整标识长期落盘（参照项目面板日志口径）。
func maskID(id string) string {
	if id == "" {
		return "-"
	}
	if len(id) <= 12 {
		return id
	}
	return id[:12] + "~"
}

func debugEnabled() bool {
	v := os.Getenv("TA_DEBUG")
	return v == "1" || v == "true"
}
