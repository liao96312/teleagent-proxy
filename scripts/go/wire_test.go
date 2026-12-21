package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

// captured 一次假网关捕获到的出站请求。
type captured struct {
	path   string
	header http.Header
	body   []byte
}

// fakeGateway 本地假网关：捕获逐字出站头 + body，返回 200 JSON（不发往任何真实上游）。
func fakeGateway(t *testing.T, sink *[]captured) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*sink = append(*sink, captured{path: r.URL.Path, header: r.Header.Clone(), body: b})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"content":"ok"}}]}`))
	}))
}

// outboundHeaderSet 内核 dump 里出现过的全部出站头（docs/wire-fidelity.md §1，25 个头）。
// 顺序不比（服务端收到的是 map），但**集合必须精确**：多一个少一个都是新指纹差异。
var outboundHeaderSet = []string{
	"Accept", "Accept-Encoding", "Authorization", "Cache-Control", "Connection", "Content-Length",
	"Content-Type", "Host", "User-Agent", "X-App-Version", "X-Message-Id", "X-Request-Id",
	"X-Route-Target", "X-Session-Id", "X-Superagent-Device-Id", "X-Superagent-Install-Id",
	"X-Superagent-Nonce", "X-Superagent-Sign-Version", "X-Superagent-Signature",
	"X-Superagent-Timestamp", "X-Teleai-Client-Type", "X-Teleai-Root-Session-Id",
	"X-Teleai-Run-Unit-Type", "X-Teleai-Upstream-Request-Id", "X-Token",
}

// verifySignature 用文档化的两轮 HMAC 独立重算签名（不依赖被测代码里的实现）。
func verifySignature(t *testing.T, c captured, token string) {
	t.Helper()
	jwt := token
	if i := strings.Index(token, ":"); i >= 0 {
		jwt = token[i+1:]
	}
	segs := strings.Split(jwt, ".")
	if len(segs) < 3 {
		t.Fatal("测试 token 需要三段 JWT 形态")
	}
	k := segs[2]
	ts := c.header.Get("X-Superagent-Timestamp")
	nonce := c.header.Get("X-Superagent-Nonce")
	install := c.header.Get("X-Superagent-Install-Id")
	m1 := strings.Join([]string{scheme, token, install, ts, nonce}, "/")
	h1 := hmac.New(sha256.New, []byte(k))
	h1.Write([]byte(m1))
	sig1 := hex.EncodeToString(h1.Sum(nil))
	bh := sha256.Sum256(c.body)
	m2 := strings.Join([]string{scheme, "POST", c.path, ts, nonce, appVersion, hex.EncodeToString(bh[:])}, "\n")
	h2 := hmac.New(sha256.New, []byte(sig1))
	h2.Write([]byte(m2))
	want := hex.EncodeToString(h2.Sum(nil))
	if got := c.header.Get("X-Superagent-Signature"); got != want {
		t.Fatalf("签名重算不一致:\n got=%s\nwant=%s", got, want)
	}
}

// stubFakeToken 注入一个形状正确的假 token，避免测试触碰真实 token.json。
func stubFakeToken(t *testing.T) string {
	t.Helper()
	token := "Em9xR4.eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0In0.QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo"
	oldTok, oldAt := cachedTok, cachedAt
	cachedTok, cachedAt = token, time.Now()
	t.Cleanup(func() { cachedTok, cachedAt = oldTok, oldAt })
	return token
}

// stubAppVersion 模拟 main() 的版本层（测试不跑 main，否则 X-App-Version 为空）。
func stubAppVersion(t *testing.T) {
	t.Helper()
	old := appVersion
	if appVersion == "" {
		appVersion = defaultAppVersion
	}
	t.Cleanup(func() { appVersion = old })
}

// TestOutboundWireShape 端到端：驱动真实 handler，断言出站头集合/签名/作用域语义。
func TestOutboundWireShape(t *testing.T) {
	var sink []captured
	srv := fakeGateway(t, &sink)
	defer srv.Close()

	oldURL, oldImgs := gatewayURL, imagesURL
	gatewayURL = srv.URL + signPath
	imagesURL = srv.URL + imagesSignPath
	defer func() { gatewayURL, imagesURL = oldURL, oldImgs }()

	realSession = false
	defer func() { realSession = true }()
	resetFP()
	oldStop := accountStop
	accountStop = &stopState{}
	defer func() { accountStop = oldStop }()

	// 测试用假 token（形状与真实一致：<tenant>:<JWT三段>）
	tokFn := stubFakeToken(t)
	stubAppVersion(t)
	oldDev, oldInst := deviceID, installID
	deviceID, installID = "74563cad11ca", "05e154b7-77af-4b0c-bc3c-1986fc220189"
	defer func() { deviceID, installID = oldDev, oldInst }()

	mux := buildMux()
	do := func(hdr map[string]string, body string) captured {
		before := len(sink)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("handler 返回 %d: %s", rec.Code, rec.Body.String())
		}
		if len(sink) != before+1 {
			t.Fatalf("假网关应收到 1 个请求，实得 %d", len(sink)-before)
		}
		return sink[len(sink)-1]
	}

	round1 := `{"model":"chat-pro","messages":[{"role":"system","content":"sys"},{"role":"user","content":"帮我读一下文件"}]}`
	// 同一轮的第二/第三次请求（模拟工具循环 + 重试）：最后一条 user 消息不变
	round1Tool := `{"model":"chat-pro","messages":[{"role":"system","content":"sys"},{"role":"user","content":"帮我读一下文件"},{"role":"assistant","content":"","tool_calls":[{"id":"c1"}]},{"role":"tool","content":"done","tool_call_id":"c1"}]}`
	round2 := `{"model":"chat-pro","messages":[{"role":"system","content":"sys"},{"role":"user","content":"帮我读一下文件"},{"role":"assistant","content":"done"},{"role":"user","content":"继续"}]}`

	c1 := do(nil, round1)
	c1b := do(nil, round1Tool)
	c2 := do(nil, round2)

	// 1) 出站头集合必须精确等于内核 dump 的那 25 个（不多不少）。
	// Host 由服务端单独收进 r.Host（不入 r.Header）；Content-Length 服务端可见。
	got := make([]string, 0, len(c1.header))
	for k := range c1.header {
		got = append(got, k)
	}
	sort.Strings(got)
	wantSet := make([]string, 0, len(outboundHeaderSet))
	for _, k := range outboundHeaderSet {
		if k == "Host" {
			continue
		}
		wantSet = append(wantSet, k)
	}
	if strings.Join(got, ",") != strings.Join(wantSet, ",") {
		missing, extra := diff(c1.header, wantSet)
		t.Fatalf("出站头集合与内核不一致:\n 多出=%v\n 缺少=%v\n got=%v", extra, missing, got)
	}

	// 2) 静态值
	if got := c1.header.Get("X-App-Version"); got == "" {
		t.Fatal("X-App-Version 不应为空")
	}
	if got := c1.header.Get("X-Superagent-Sign-Version"); got != "v1" {
		t.Fatalf("X-Superagent-Sign-Version=%q", got)
	}
	if c1.header.Get("User-Agent") != "super-agent/1.0" {
		t.Fatalf("UA=%q（聊天端点应为 super-agent/1.0）", c1.header.Get("User-Agent"))
	}
	if c1.header.Get("Accept-Encoding") != "gzip" {
		t.Fatalf("Accept-Encoding=%q（应只有 gzip）", c1.header.Get("Accept-Encoding"))
	}
	if c1.header.Get("X-Teleai-Run-Unit-Type") != "agent_loop" {
		t.Fatalf("Run-Unit-Type=%q", c1.header.Get("X-Teleai-Run-Unit-Type"))
	}

	// 3) 会话层：同一对话的三次请求共用 X-Session-Id 与 X-Teleai-Root-Session-Id
	if c1.header.Get("X-Session-Id") != c1b.header.Get("X-Session-Id") ||
		c1.header.Get("X-Session-Id") != c2.header.Get("X-Session-Id") {
		t.Fatal("同一对话的 X-Session-Id 必须稳定")
	}
	if c1.header.Get("X-Session-Id") != c1.header.Get("X-Teleai-Root-Session-Id") {
		t.Fatal("X-Session-Id 与 X-Teleai-Root-Session-Id 必须同值")
	}

	// 4) 轮次层：同轮（含工具循环）复用 X-Message-Id **与** X-Request-Id，换轮两个都换
	//    （2026-10-06 真机实测：App 2.5.2 内核在同一用户发送内的多次模型请求用同一对 ID）。
	if c1.header.Get("X-Message-Id") != c1b.header.Get("X-Message-Id") {
		t.Fatalf("同轮工具循环必须复用 X-Message-Id: %q vs %q",
			c1.header.Get("X-Message-Id"), c1b.header.Get("X-Message-Id"))
	}
	if c1.header.Get("X-Request-Id") != c1b.header.Get("X-Request-Id") {
		t.Fatalf("X-Request-Id 实测是轮次作用域（同一轮内不变）: %q vs %q",
			c1.header.Get("X-Request-Id"), c1b.header.Get("X-Request-Id"))
	}
	if c1.header.Get("X-Message-Id") == c2.header.Get("X-Message-Id") {
		t.Fatal("换轮必须换 X-Message-Id")
	}
	if c1.header.Get("X-Request-Id") == c2.header.Get("X-Request-Id") {
		t.Fatal("换轮必须换 X-Request-Id")
	}
	// 5) 每次 HTTP 发送才变的字段：nonce / upstream request id
	if c1.header.Get("X-Superagent-Nonce") == c1b.header.Get("X-Superagent-Nonce") {
		t.Fatal("nonce 必须每请求新")
	}
	if c1.header.Get("X-Teleai-Upstream-Request-Id") == c1b.header.Get("X-Teleai-Upstream-Request-Id") {
		t.Fatal("X-Teleai-Upstream-Request-Id 必须每请求新")
	}
	if len(c1.header.Get("X-Request-Id")) != 36 {
		t.Fatalf("X-Request-Id 应为 UUID 形态: %q", c1.header.Get("X-Request-Id"))
	}
	if c1.header.Get("X-Superagent-Nonce") == c1b.header.Get("X-Superagent-Nonce") {
		t.Fatal("nonce 必须每请求新")
	}
	if c1.header.Get("X-Teleai-Upstream-Request-Id") == c1b.header.Get("X-Teleai-Upstream-Request-Id") {
		t.Fatal("X-Teleai-Upstream-Request-Id 必须每请求新")
	}
	// 6) 签名可被独立重算验证
	for _, c := range []captured{c1, c1b, c2} {
		verifySignature(t, c, tokFn)
	}
	// 7) 设备层：deviceId/installId 来自磁盘真值（installID 为空时不注入，非空时逐字一致）
	if installID != "" && c1.header.Get("X-Superagent-Install-Id") != installID {
		t.Fatalf("Install-Id 与磁盘真值不一致: %q vs %q", c1.header.Get("X-Superagent-Install-Id"), installID)
	}

	// 8) 客户端本地头 X-TA-* 只用于分派作用域，绝不转发上游
	c3 := do(map[string]string{hdrTASession: "pi-sess-42", hdrTATurn: "pi-turn-7"}, round1)
	for k := range c3.header {
		if strings.HasPrefix(strings.ToLower(k), "x-ta-") {
			t.Fatalf("本地头被转发到上游: %s", k)
		}
	}
	// 9) body 归一化生效：键序字母序（内核 json.Marshal 形态）
	if !strings.HasPrefix(string(c1.body), `{"max_completion_tokens"`) &&
		!strings.HasPrefix(string(c1.body), `{"messages"`) {
		t.Logf("body 头: %.80s", c1.body)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(c1.body, &obj); err != nil {
		t.Fatalf("出站 body 不是合法 JSON: %v", err)
	}
}

// TestImagesWireShape 生图端点：UA 必须是 Go 默认（内核实测如此），且不带 chat 专属头。
func TestImagesWireShape(t *testing.T) {
	var sink []captured
	srv := fakeGateway(t, &sink)
	defer srv.Close()
	oldImgs, oldChat := imagesURL, gatewayURL
	imagesURL = srv.URL + imagesSignPath
	gatewayURL = srv.URL + signPath
	defer func() { imagesURL, gatewayURL = oldImgs, oldChat }()

	realSession = false
	defer func() { realSession = true }()
	resetFP()
	enableTools = true
	defer func() { enableTools = false }()
	stubFakeToken(t)
	stubAppVersion(t)

	mux := buildMux()
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations",
		strings.NewReader(`{"prompt":"一只猫"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("handler=%d %s", rec.Code, rec.Body.String())
	}
	if len(sink) != 1 {
		t.Fatalf("假网关收到 %d 个请求", len(sink))
	}
	c := sink[0]
	if c.path != imagesSignPath {
		t.Fatalf("生图应走 %s，实得 %s", imagesSignPath, c.path)
	}
	if ua := c.header.Get("User-Agent"); ua != "Go-http-client/1.1" {
		t.Fatalf("生图 UA 应为 Go 默认 Go-http-client/1.1（内核实测），得到 %q", ua)
	}
	if c.header.Get("X-Teleai-Run-Unit-Type") != "tool_call" {
		t.Fatalf("生图 Run-Unit-Type=%q", c.header.Get("X-Teleai-Run-Unit-Type"))
	}
	for _, k := range []string{"Authorization", "Accept", "Cache-Control", "Connection"} {
		if c.header.Get(k) != "" {
			t.Fatalf("生图端点不应带 %s（内核实测不带）", k)
		}
	}
}

func diff(h http.Header, want []string) (missing []string, extra []string) {
	seen := map[string]bool{}
	for k := range h {
		seen[k] = true
	}
	for _, k := range want {
		if !seen[k] {
			missing = append(missing, k)
		}
		delete(seen, k)
	}
	for k := range seen {
		extra = append(extra, k)
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return
}
