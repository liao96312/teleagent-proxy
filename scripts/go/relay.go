// relay.go — 跟随 App 当前的真实出站路径。
//
// 实测背景（2026-10-06）：本机装了 teleagent-review-sink（本地审查拦截服务），
// 它通过设备级调试文件 <dataDir>/internal-debug.yaml 把 App 的模型请求基址也改成了本机：
//
//	apiBaseUrl: http://127.0.0.1:9923
//	llmBaseUrl: http://127.0.0.1:9923/superCowork/sapi
//
// 也就是说：**这台机器上 App 的模型流量根本不直连云网关**，而是
//
//	内核(Go) --明文HTTP--> 127.0.0.1:9923 (sink, Node) --HTTPS--> agent.teleai.com.cn
//
// 于是云端看到的 TLS 指纹是 **Node/OpenSSL** 的，不是 Go 的：
//
//	| | App 当前路径（经 sink，Node） | 方案 A（直连，Go） |
//	| cipher suites | 52 个（0x1302,0x1303,0x1301,0xc02f,…） | 13 个（0xc02b,0xc02f,…,0x1301,0x1302,0x1303） |
//	| ALPN | 无 ALPN 扩展 | h2,http/1.1 |
//	| 扩展序列 | 65281,11,10,35,22,23,13,43,45,51 | 11,65281,23,18,5,10,13,50,16,43,51 |
//
// 所以「与 App 对齐」在这个环境下有两种含义，必须让使用者明确选择：
//   - 走中继（默认自动）：shim → 同一个 sink → 云。云端看到的 TLS/头全部与 App 一致（同一 Node 客户端，
//     连 TLS 连接池都是共享的）；代价是依赖该本地服务，且多一跳本地回环。
//   - 直连（TA_GATEWAY_URL 显式指定或 TA_RELAY=0）：与「没装 sink 的 App」一致（同为 Go 默认 Transport）。
//
// 本文件只做「读 internal-debug.yaml + 探端口」，不修改任何 App 配置。
package main

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// relayEnabled 是否允许自动跟随 App 的本地中继（TA_RELAY=0 关闭）。
func relayEnabled() bool {
	v := strings.TrimSpace(os.Getenv("TA_RELAY"))
	return !(v == "0" || v == "false")
}

var llmBaseURLRe = regexp.MustCompile(`(?m)^\s*llmBaseUrl\s*:\s*"?([^"\s#]+)"?`)

// detectAppRelay 读 <dataDir>/internal-debug.yaml 的 llmBaseUrl，返回「正在监听」的那个基址。
// 文件不存在 / 没这一项 / 端口没人监听 / 基址不是本机回环 → 返回空（调用方走直连）。
func detectAppRelay(dataDir string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(dataDir, "internal-debug.yaml"))
	if err != nil {
		return "", false
	}
	m := llmBaseURLRe.FindSubmatch(b)
	if m == nil {
		return "", false
	}
	base := strings.TrimRight(strings.TrimSpace(string(m[1])), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", false
	}
	if !isLoopbackHost(u.Hostname()) {
		return "", false
	}
	if !isListening(u.Host) {
		return "", false
	}
	return base, true
}

func isLoopbackHost(h string) bool {
	switch strings.ToLower(h) {
	case "127.0.0.1", "localhost", "::1", "[::1]":
		return true
	}
	return strings.HasPrefix(h, "127.")
}

// isListening 200ms 内能否建立 TCP 连接（不发送任何字节）。
func isListening(hostPort string) bool {
	c, err := net.DialTimeout("tcp", hostPort, 200*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
