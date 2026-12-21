package main

import (
	"io"
	"strings"
	"testing"
	"time"
)

// TestClassifyGateway 拒绝分类：只有风控/封禁/版本过低是「停止」，429 是「稍后」，401/403 是「签名类」。
func TestClassifyGateway(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   errClass
		code   string
	}{
		{200, `{"ok":true}`, classNone, ""},
		{401, `{"code":40105,"message":"suspected attack"}`, classStopped, codeRiskControl},
		{403, `{"code":40109}`, classStopped, codeBanned},
		{403, `{"code":"40301"}`, classStopped, codeClientTooOld},
		{401, `{"code":40104}`, classSignature, codeBadSignature},
		{401, `{"code":40103}`, classSignature, codeTimeSkew},
		{401, `{"message":"unauthorized"}`, classSignature, ""},
		{429, `{"message":"too many requests"}`, classRetryLater, ""},
		{500, `{"message":"boom"}`, classOther, ""},
	}
	for _, c := range cases {
		got, code := classifyGateway(c.status, []byte(c.body))
		if got != c.want || code != c.code {
			t.Fatalf("classify(%d,%s)=(%v,%q) want (%v,%q)", c.status, c.body, got, code, c.want, c.code)
		}
	}
}

// TestPeekBodyKeepsFullContent 预读分类后，错误体必须一字不丢地交给调用方。
func TestPeekBodyKeepsFullContent(t *testing.T) {
	orig := strings.Repeat("A", 100) + "TAIL"
	prefix, rest := peekBody(strings.NewReader(orig), 16)
	if string(prefix) != strings.Repeat("A", 16) {
		t.Fatalf("前缀=%q", prefix)
	}
	all, err := io.ReadAll(rest)
	if err != nil {
		t.Fatal(err)
	}
	if string(all) != orig {
		t.Fatalf("拼接后内容不相同: %q", all)
	}
	// 空 body
	p2, r2 := peekBody(strings.NewReader(""), 16)
	if len(p2) != 0 {
		t.Fatalf("空 body 前缀应为空: %q", p2)
	}
	if b, _ := io.ReadAll(r2); len(b) != 0 {
		t.Fatalf("空 body 剩余应为空: %q", b)
	}
}

// TestStopStateTripAndExpire 停止状态：命中后 tripped，冷却到期自动解除，clear 立即解除。
func TestStopStateTripAndExpire(t *testing.T) {
	t.Setenv("TA_RISK_COOLDOWN_MIN", "30")
	s := &stopState{}
	if stopped, _ := s.tripped(); stopped {
		t.Fatal("初始不应处于停止状态")
	}
	s.trip("风控")
	stopped, reason := s.tripped()
	if !stopped || reason != "风控" {
		t.Fatalf("应处于停止状态: stopped=%v reason=%q", stopped, reason)
	}
	t.Setenv("TA_RISK_COOLDOWN_MIN", "0")
	s.trip("风控")
	time.Sleep(5 * time.Millisecond)
	if stopped, _ := s.tripped(); stopped {
		t.Fatal("冷却为 0 时应立即解除")
	}
	s.trip("风控")
	s.clear()
	if stopped, _ := s.tripped(); stopped {
		t.Fatal("clear 后应解除")
	}
}

// TestStopOnRiskDefaultOn 保护开关默认开（TA_STOP_ON_RISK=0 才关）。
func TestStopOnRiskDefaultOn(t *testing.T) {
	t.Setenv("TA_STOP_ON_RISK", "")
	if !stopOnRiskEnabled() {
		t.Fatal("默认应开启风险停止保护")
	}
	t.Setenv("TA_STOP_ON_RISK", "0")
	if stopOnRiskEnabled() {
		t.Fatal("TA_STOP_ON_RISK=0 应关闭")
	}
}

// TestGwSendBlockedByStopState 处于停止状态时 gwSend 不得发起任何网络请求，直接报原始原因。
func TestGwSendBlockedByStopState(t *testing.T) {
	t.Setenv("TA_STOP_ON_RISK", "")
	old := accountStop
	defer func() { accountStop = old }()
	accountStop = &stopState{}
	accountStop.trip("账号被上游封禁")
	_, err := gwSend(gwOpts{url: "http://127.0.0.1:1/never", signPath: "/never"}, gwScope{}, []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "停止状态") {
		t.Fatalf("应被停止状态拦截，得到 err=%v", err)
	}
}
