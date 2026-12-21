package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// gwTestRig 一个「假网关 + 假 token 源」的最小装置，用来锁住重发纪律。
type gwTestRig struct {
	srv      *httptest.Server
	requests []captured
	tokens   []string // 依次返回的 token（用完后返回最后一个）
	calls    int
}

func newGwTestRig(t *testing.T, statuses []int, bodies []string) *gwTestRig {
	t.Helper()
	rig := &gwTestRig{}
	rig.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readAllString(r.Body)
		rig.requests = append(rig.requests, captured{path: r.URL.Path, header: r.Header.Clone(), body: []byte(body)})
		i := len(rig.requests) - 1
		st := 200
		if i < len(statuses) {
			st = statuses[i]
		}
		msg := `{"ok":true}`
		if i < len(bodies) {
			msg = bodies[i]
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = w.Write([]byte(msg))
	}))
	t.Cleanup(rig.srv.Close)
	oldURL := gatewayURL
	gatewayURL = rig.srv.URL + signPath
	t.Cleanup(func() { gatewayURL = oldURL })

	oldStop := accountStop
	accountStop = &stopState{}
	t.Cleanup(func() { accountStop = oldStop })

	oldRead := readToken
	rig.tokens = []string{"Em9xR4.a.b", "Em9xR4.a.c"}
	readToken = func(bool) (string, error) {
		i := rig.calls
		if i >= len(rig.tokens) {
			i = len(rig.tokens) - 1
		}
		rig.calls++
		return rig.tokens[i], nil
	}
	t.Cleanup(func() { readToken = oldRead })
	return rig
}

func readAllString(r interface{ Read([]byte) (int, error) }) string {
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 512)
	for {
		n, err := r.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return string(buf)
		}
	}
}

// TestGwSendRetriesOnlyWithChangedToken 401（签名类）+ token 真的变了 → 重发一次；
// 且重发复用同一 X-Message-Id、新建 X-Request-Id。
func TestGwSendRetriesOnlyWithChangedToken(t *testing.T) {
	rig := newGwTestRig(t, []int{401, 200}, []string{`{"code":40104}`, `{"ok":true}`})
	sc := gwScope{sessionID: "ses_x", messageID: "msg_x"}
	resp, err := gwSend(gwOpts{url: gatewayURL, signPath: signPath, chat: true}, sc, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(rig.requests) != 2 {
		t.Fatalf("token 变了应重发一次，实际请求数 %d", len(rig.requests))
	}
	if rig.requests[0].header.Get("X-Message-Id") != rig.requests[1].header.Get("X-Message-Id") {
		t.Fatal("重发必须复用同一 X-Message-Id（同一轮 agent loop）")
	}
	if rig.requests[0].header.Get("X-Request-Id") != rig.requests[1].header.Get("X-Request-Id") {
		t.Fatal("重发必须复用同一 X-Request-Id（实测该头也是轮次作用域）")
	}
	if rig.requests[0].header.Get("X-Teleai-Upstream-Request-Id") == rig.requests[1].header.Get("X-Teleai-Upstream-Request-Id") {
		t.Fatal("每次 HTTP 发送的 X-Teleai-Upstream-Request-Id 必须新")
	}
}

// TestGwSendNoRetryWhenTokenUnchanged 401 + token 没变 → 只有一次请求（不许拿同一 token 再打一遍）。
func TestGwSendNoRetryWhenTokenUnchanged(t *testing.T) {
	rig := newGwTestRig(t, []int{401}, []string{`{"code":40104}`})
	readToken = func(bool) (string, error) { return "Em9xR4.a.same", nil }
	sc := gwScope{sessionID: "ses_x", messageID: "msg_x"}
	resp, err := gwSend(gwOpts{url: gatewayURL, signPath: signPath, chat: true}, sc, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if len(rig.requests) != 1 {
		t.Fatalf("token 未变不应重发，实际请求数 %d", len(rig.requests))
	}
	// 原始错误体必须原样可读（预读分类不得吞掉内容）
	body := readAllString(resp.Body)
	if !strings.Contains(body, "40104") {
		t.Fatalf("错误体应原样返回，得到 %q", body)
	}
}

// TestGwSendStopsOnRiskCode 40105 → 只发一次、进入停止状态、错误体原样返回。
func TestGwSendStopsOnRiskCode(t *testing.T) {
	rig := newGwTestRig(t, []int{403}, []string{`{"code":40109,"message":"banned"}`})
	sc := gwScope{sessionID: "ses_x", messageID: "msg_x"}
	resp, err := gwSend(gwOpts{url: gatewayURL, signPath: signPath, chat: true}, sc, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if len(rig.requests) != 1 {
		t.Fatalf("停止类错误不应重发，实际请求数 %d", len(rig.requests))
	}
	if stopped, reason := accountStop.tripped(); !stopped || !strings.Contains(reason, "封禁") {
		t.Fatalf("应进入停止状态: stopped=%v reason=%q", stopped, reason)
	}
	if body := readAllString(resp.Body); !strings.Contains(body, "banned") {
		t.Fatalf("错误体应原样返回，得到 %q", body)
	}
	// 后续调用直接被拦，不再打上游
	_, err = gwSend(gwOpts{url: gatewayURL, signPath: signPath, chat: true}, sc, []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "停止状态") {
		t.Fatalf("停止后应直接拒绝: %v", err)
	}
	if len(rig.requests) != 1 {
		t.Fatalf("停止后不应再有上游请求，实际 %d", len(rig.requests))
	}
}

// TestGwSendNoRetryOn429 429 → 保留 Retry-After，shim 不自动重试。
func TestGwSendNoRetryOn429(t *testing.T) {
	rig := newGwTestRig(t, []int{429}, []string{`{"message":"slow down"}`})
	resp, err := gwSend(gwOpts{url: gatewayURL, signPath: signPath, chat: true}, gwScope{}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if len(rig.requests) != 1 {
		t.Fatalf("429 不应自动重试，实际请求数 %d", len(rig.requests))
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("状态码应原样透传: %d", resp.StatusCode)
	}
}
