package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func resetFP() {
	fp = &fpState{sessions: map[string]*fpSession{}, turns: map[string]*fpTurn{}}
}

func chatBody(system, first, last string) []byte {
	msgs := []string{}
	if system != "" {
		msgs = append(msgs, `{"role":"system","content":`+jsonString(system)+`}`)
	}
	msgs = append(msgs, `{"role":"user","content":`+jsonString(first)+`}`)
	if last != "" && last != first {
		msgs = append(msgs, `{"role":"user","content":`+jsonString(last)+`}`)
	}
	return []byte(`{"model":"chat-pro","messages":[` + strings.Join(msgs, ",") + `]}`)
}

func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// TestDetectAppVersion 从日志文件名探测安装版本；备份日志（*.old.log）与旧版本不干扰。
func TestDetectAppVersion(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(logs, "main-2.5.0.log")
	cur := filepath.Join(logs, "main-2.5.2.log")
	backup := filepath.Join(logs, "main-2.5.2.old.log")
	for _, p := range []string{old, cur, backup} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if got := detectAppVersion(dir); got != "2.5.2" {
		t.Fatalf("detectAppVersion=%q want 2.5.2", got)
	}
	if got := detectAppVersion(t.TempDir()); got != "" {
		t.Fatalf("无 logs 目录应返回空串，得到 %q", got)
	}
}

func TestContentSignature(t *testing.T) {
	// 字符串形态：签名 == 原文（存量粘性键零漂移的契约）。
	if got := contentSignature([]byte(`"你好"`)); got != "你好" {
		t.Fatalf("字符串签名=%q", got)
	}
	if got := contentSignature([]byte(`""`)); got != "" {
		t.Fatalf("空串签名应空，得到 %q", got)
	}
	if got := contentSignature([]byte(`null`)); got != "" {
		t.Fatalf("null 签名应空，得到 %q", got)
	}
	// 纯文本 parts：无缝拼接，与字符串形态同口径。
	if got := contentSignature([]byte(`[{"type":"text","text":"a"},{"text":"b"}]`)); got != "ab" {
		t.Fatalf("纯文本 parts 签名=%q want ab", got)
	}
	// 非文本 part：记 [type:sha8]（base64 内联图不进签名材料），且同输入稳定。
	mixed := `[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`
	got := contentSignature([]byte(mixed))
	if !strings.HasPrefix(got, "看图[image_url:") {
		t.Fatalf("混合 parts 签名=%q，应以 看图[image_url: 开头", got)
	}
	if again := contentSignature([]byte(mixed)); again != got {
		t.Fatalf("同输入签名应稳定: %q vs %q", got, again)
	}
	// 图片内容不同 → 摘要不同。
	other := `[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,BBBB"}}]`
	if contentSignature([]byte(other)) == got {
		t.Fatal("不同图片内容应产生不同签名")
	}
}

// TestTurnKeyScopedToUserTurn 轮次键：同一轮内的工具循环（追加 assistant/tool 消息）键不变，
// 用户发新消息换键；两轮里内容相同的「继续」因序号不同也不相等。
func TestTurnKeyScopedToUserTurn(t *testing.T) {
	round1 := messagesOf([]byte(`{"messages":[
		{"role":"system","content":"sys"},
		{"role":"user","content":"读一下 D:\\a.txt"}]}`))
	round1Tool := messagesOf([]byte(`{"messages":[
		{"role":"system","content":"sys"},
		{"role":"user","content":"读一下 D:\\a.txt"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1"}]},
		{"role":"tool","content":"file body","tool_call_id":"c1"}]}`))
	if turnKeyOf(round1) != turnKeyOf(round1Tool) {
		t.Fatalf("同一轮工具循环的轮次键必须相同: %q vs %q", turnKeyOf(round1), turnKeyOf(round1Tool))
	}
	if turnKeyOf(round1) == "" {
		t.Fatal("轮次键不应为空")
	}
	round2 := messagesOf([]byte(`{"messages":[
		{"role":"system","content":"sys"},
		{"role":"user","content":"读一下 D:\\a.txt"},
		{"role":"assistant","content":"done"},
		{"role":"user","content":"继续"}]}`))
	if turnKeyOf(round1) == turnKeyOf(round2) {
		t.Fatal("用户发新消息后轮次键必须变化")
	}
	// 同文本不同序号
	a := messagesOf([]byte(`{"messages":[{"role":"user","content":"继续"}]}`))
	b := messagesOf([]byte(`{"messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"user","content":"继续"}]}`))
	if turnKeyOf(a) == turnKeyOf(b) {
		t.Fatal("不同序号的同文本轮次键必须不同")
	}
	if !strings.HasPrefix(turnKeyOf(b), "u2:") {
		t.Fatalf("轮次键应带序号，得到 %q", turnKeyOf(b))
	}
}

// TestScopePrecedence 作用域优先级：客户端头 > body conversation_id > 盐派生。
func TestScopePrecedence(t *testing.T) {
	body := chatBody("sys", "你好", "")
	// 1) 客户端头优先
	h := http.Header{}
	h.Set(hdrTASession, "cli-sess-1")
	h.Set(hdrTATurn, "cli-turn-1")
	in := buildScopeInput(h, body, "sys|你好", "u1:你好", "你好")
	if in.sessionSource != "client" || !strings.HasPrefix(in.sessionKey, "cli:cli-sess-1") {
		t.Fatalf("客户端会话头未生效: %+v", in)
	}
	if in.turnSource != "client" || !strings.HasPrefix(in.turnKey, "cli:cli-turn-1") {
		t.Fatalf("客户端轮次头未生效: %+v", in)
	}
	// 2) body conversation_id
	withConv := []byte(`{"model":"chat-pro","conversation_id":"conv-9","messages":[{"role":"user","content":"你好"}]}`)
	in = buildScopeInput(http.Header{}, withConv, "sys|你好", "u1:你好", "你好")
	if in.sessionSource != "body" || !strings.HasPrefix(in.sessionKey, "conv:conv-9") {
		t.Fatalf("body conversation_id 未生效: %+v", in)
	}
	// metadata 形态
	withMeta := []byte(`{"model":"chat-pro","metadata":{"conversationId":"meta-7"},"messages":[{"role":"user","content":"你好"}]}`)
	if got := bodyConversationID(withMeta); got != "meta-7" {
		t.Fatalf("metadata.conversationId 未识别: %q", got)
	}
	// 3) 派生
	in = buildScopeInput(http.Header{}, body, "sys|你好", "u1:你好", "你好")
	if in.sessionSource != "derived" || in.turnSource != "derived" {
		t.Fatalf("应走派生路径: %+v", in)
	}
}

// TestDerivedScopeStability 派生键：同会话同轮 → 同值；不同 system / 不同首条 user / 不同轮 → 不同值。
func TestDerivedScopeStability(t *testing.T) {
	resetFP()
	b1 := chatBody("sys", "你好", "")
	b2 := chatBody("sys", "你好", "")
	b3 := chatBody("other system", "你好", "")
	b4 := chatBody("sys", "在吗", "")
	s := func(b []byte) scopeInput {
		msgs := messagesOf(b)
		return buildScopeInput(http.Header{}, b, systemSignature(msgs)+"|"+firstUserSignature(msgs), turnKeyOf(msgs), firstUserText(msgs))
	}
	if s(b1).sessionKey != s(b2).sessionKey {
		t.Fatal("同会话派生键必须相同")
	}
	if s(b1).sessionKey == s(b3).sessionKey {
		t.Fatal("不同 system 派生键必须不同")
	}
	if s(b1).sessionKey == s(b4).sessionKey {
		t.Fatal("不同首条 user 派生键必须不同")
	}
	if s(b1).turnKey != s(b2).turnKey {
		t.Fatal("同轮派生轮次键必须相同")
	}
	// 两段不同会话里相同的开场白，轮次键必须带会话键前缀 → 不相等
	in2 := buildScopeInput(http.Header{}, b4, "sys|在吗", "u1:你好", "在吗")
	if s(b1).turnKey == in2.turnKey {
		t.Fatal("跨会话同文本轮次键必须不同（轮次键派生含会话键）")
	}
}

// TestTurnScopeIDs L3：同一轮内（含重试/工具循环）复用同一 X-Message-Id 与 X-Request-Id，
// 换轮两个都换；形状与内核一致。
// 依据：2026-10-06 真机实测（App 2.5.2 内核出站请求，同会话两轮 × 每轮 2 次模型调用）。
func TestTurnScopeIDs(t *testing.T) {
	resetFP()
	m1, r1 := fp.turnFor("der:turn-1")
	if !strings.HasPrefix(m1, "msg_") || len(m1) != 4+12+14 {
		t.Fatalf("X-Message-Id 形状应为 msg_+12hex+14base62，得到 %q", m1)
	}
	if len(r1) != 36 {
		t.Fatalf("X-Request-Id 应为 UUIDv7 形态，得到 %q", r1)
	}
	m1b, r1b := fp.turnFor("der:turn-1")
	if m1b != m1 || r1b != r1 {
		t.Fatalf("同一轮必须复用同一对 ID: (%q,%q) vs (%q,%q)", m1, r1, m1b, r1b)
	}
	m2, r2 := fp.turnFor("der:turn-2")
	if m2 == m1 {
		t.Fatal("换轮必须换 X-Message-Id")
	}
	if r2 == r1 {
		t.Fatal("换轮必须换 X-Request-Id（实测两轮取值不同）")
	}
}

// TestSessionMapBounded 映射表有界（长期运行内存不随对话数无界增长）。
func TestSessionMapBounded(t *testing.T) {
	resetFP()
	for i := 0; i < maxSessionEntries+50; i++ {
		fp.sessionFor(deriveID("session", string(rune(i))), "", func(string) string { return "ses_x" })
	}
	fp.mu.Lock()
	n := len(fp.sessions)
	fp.mu.Unlock()
	if n > maxSessionEntries {
		t.Fatalf("会话表超出上限: %d > %d", n, maxSessionEntries)
	}
}

// TestScopeForChatEndToEnd 端到端：scopeForChat 产出内核形状的会话/消息 ID，且不依赖网络。
func TestScopeForChatEndToEnd(t *testing.T) {
	resetFP()
	realSession = false
	defer func() { realSession = true }()
	body := chatBody("sys", "你好", "")
	sc := scopeForChat(http.Header{}, body)
	if !strings.HasPrefix(sc.sessionID, "ses_") || len(sc.sessionID) != 4+12+14 {
		t.Fatalf("会话 ID 形状错误: %q", sc.sessionID)
	}
	if !strings.HasPrefix(sc.messageID, "msg_") {
		t.Fatalf("消息 ID 形状错误: %q", sc.messageID)
	}
	// 同请求再来一次：会话与消息都复用（同一轮）
	sc2 := scopeForChat(http.Header{}, body)
	if sc2.sessionID != sc.sessionID || sc2.messageID != sc.messageID {
		t.Fatalf("同一对话重复请求应复用 ID: %+v vs %+v", sc, sc2)
	}
}
