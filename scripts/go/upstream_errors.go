// upstream_errors.go — 上游错误分类、重发纪律与账号级停止状态
// （对应 docs/scheme-a-alignment-plan-2026-09-17.md 改造包 A2，参照项目 internal/upstream/client.go 的 ErrKind）。
//
// 旧行为：任何 401/403 都当成「token 过期」，重读一次 token 再发一遍。这会把
// 风控（40105）、封禁（40109）、客户端版本过低（40301）、签名不匹配（40104）
// 统统变成一次多余的请求 —— 而且把上游的原始错误体丢掉了。
//
// 新纪律：
//   - 只有「签名/令牌类 401」才允许重发一次，且必须是 token 文件真的读出了**不同的** token；
//   - 40105/40109/40301 判定为停止类错误：本账号进入本地停止状态，不再轰上游；
//   - 429 保留 Retry-After，shim 自己**不**自动重试（避免与调用方重试叠加）。
package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 网关业务错误码（docs/signature-algorithms.md §1.5）。
const (
	codeMissingSecurityHeader = "40101" // 缺安全头/签名头
	codeTimeSkew              = "40103" // 时间不同步
	codeBadSignature          = "40104" // 签名无效/签名版本不支持
	codeRiskControl           = "40105" // 疑似攻击（风控）—— 立即停止
	codeBanned                = "40109" // 账号被封
	codeClientTooOld          = "40301" // 客户端版本过低
)

// errClass 上游拒绝的分类（决定「重发 / 停止 / 原样上报」）。
type errClass int

const (
	classNone       errClass = iota // 2xx
	classSignature                  // 签名/令牌类：允许一次重发（且必须换到新 token）
	classStopped                    // 风控/封禁/版本：立即停止，不再请求
	classRetryLater                 // 429：保留 Retry-After，交给调用方决定
	classOther                      // 其余业务错误：原样上报
)

// peekLimit 非 2xx 响应最多预读多少字节用于分类（之后连同剩余 body 原样回给客户端）。
const peekLimit = 4096

// classifyGateway 只看 HTTP 状态 + 有界 body 前缀，返回分类与命中的业务码。
func classifyGateway(status int, body []byte) (errClass, string) {
	code := findBusinessCode(body)
	switch code {
	case codeRiskControl, codeBanned, codeClientTooOld:
		return classStopped, code
	}
	switch {
	case status == http.StatusTooManyRequests:
		return classRetryLater, code
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return classSignature, code
	case status >= 400:
		return classOther, code
	}
	return classNone, code
}

// findBusinessCode 在响应体前缀里找 "code":40105 这类业务码（容错空格与引号形态）。
func findBusinessCode(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	s := string(body)
	for _, c := range []string{codeRiskControl, codeBanned, codeClientTooOld, codeBadSignature, codeTimeSkew, codeMissingSecurityHeader} {
		if strings.Contains(s, `"code"`) && strings.Contains(s, c) {
			return c
		}
	}
	return ""
}

// peekBody 预读至多 n 字节用于分类，并返回「前缀 + 剩余」的完整 reader。
func peekBody(r io.Reader, n int) ([]byte, io.Reader) {
	prefix, _ := io.ReadAll(io.LimitReader(r, int64(n)))
	if len(prefix) == 0 {
		return nil, r
	}
	return prefix, io.MultiReader(bytes.NewReader(prefix), r)
}

// codeReason 人类可读的处置说明（只进本地日志与错误体，不含凭据）。
func codeReason(code string) string {
	switch code {
	case codeRiskControl:
		return "上游判定疑似攻击（风控），已停止自动请求"
	case codeBanned:
		return "账号被上游封禁，已停止自动请求"
	case codeClientTooOld:
		return "客户端版本过低（X-App-Version），停止重试"
	case codeBadSignature:
		return "签名无效或签名版本不支持，停止重试"
	case codeTimeSkew:
		return "时间不同步（签名时间戳需为秒），停止重试"
	case codeMissingSecurityHeader:
		return "缺少安全头/签名头，停止重试"
	}
	return ""
}

// ---------- 账号级停止状态 ----------

type stopState struct {
	mu     sync.Mutex
	until  time.Time
	reason string
}

var accountStop = &stopState{}

// stopCooldown 停止状态持续时间（默认 30 分钟；TA_RISK_COOLDOWN_MIN 可调）。
func stopCooldown() time.Duration {
	if v := strings.TrimSpace(os.Getenv("TA_RISK_COOLDOWN_MIN")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Minute
		}
	}
	return 30 * time.Minute
}

func stopOnRiskEnabled() bool {
	v := strings.TrimSpace(os.Getenv("TA_STOP_ON_RISK"))
	return !(v == "0" || v == "false")
}

// tripped 返回当前是否处于停止状态及原因。
func (s *stopState) tripped() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.until.IsZero() || time.Now().After(s.until) {
		return false, ""
	}
	return true, s.reason
}

func (s *stopState) trip(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.until = time.Now().Add(stopCooldown())
	s.reason = reason
}

func (s *stopState) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.until, s.reason = time.Time{}, ""
}

// noteStop 记录并打印一次停止事件（同一原因只打一行）。
func noteStop(code string) {
	reason := codeReason(code)
	if reason == "" {
		reason = "上游拒绝（code=" + code + "）"
	}
	accountStop.trip(reason)
	log.Printf("[go-shim] 停止自动请求：%s（%s 内不再发往上游；TA_STOP_ON_RISK=0 可关闭该保护）",
		reason, stopCooldown())
}
