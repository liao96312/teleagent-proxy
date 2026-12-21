// transport.go — 出站 Transport 的单一事实来源（参照项目 internal/upstream/transport.go）。
//
// **有意与参照项目不同的一点**：不关闭 HTTP/2。
// 参照项目置空 TLSNextProto 来禁 h2（那是为了治半死 h2 连接，代价是 ClientHello 的 ALPN
// 列表从 ["h2","http/1.1"] 变成 ["http/1.1"]）。方案 A 的立身之本就是 TLS 指纹与内核同源
// （docs/wire-fidelity.md §3.2），改 ALPN 等于主动制造一个新的 TLS 层差异 —— 收益（健壮性）
// 与代价（指纹）在这里不划算。实测内核那条请求是 HTTP/1.1 明文 wire，说明当前上游 ALPN
// 协商结果本来就是 h1.1；保持默认 Transport 就是与内核一致的做法。
//
// 因此这里只加**不影响 wire 字节**的健壮性参数：建连/keepalive 探测、TLS 握手超时、
// 响应头超时、空闲连接上限与失败后清池。
package main

import (
	"net"
	"net/http"
	"time"
)

const (
	// dialTimeout TCP 建连上限。半死连接的第一道闸：连不上就快速失败，不再干等系统重传窗口。
	dialTimeout = 10 * time.Second
	// dialKeepAlive TCP keepalive 探测周期（默认 Dialer 2h 才发首个探测，NAT 黑洞里够连接烂透）。
	dialKeepAlive = 15 * time.Second
	// tlsHandshakeTimeout TLS 握手上限。
	tlsHandshakeTimeout = 10 * time.Second
	// idleConnTimeout 空闲连接池保留时长。
	idleConnTimeout = 30 * time.Second
	// responseHeaderTimeout 响应头硬上限（只计响应头到达前；SSE 头到达后的长流不受影响）。
	responseHeaderTimeout = 60 * time.Second

	maxIdleConns        = 100
	maxIdleConnsPerHost = 20
)

// newTransport 在 http.DefaultTransport 的克隆上只覆写超时与池容量。
// 克隆保留 Proxy/ForceAttemptHTTP2/TLS 默认值 —— 与内核同源的那部分一个字节都不动。
func newTransport() *http.Transport {
	base, _ := http.DefaultTransport.(*http.Transport)
	var t *http.Transport
	if base != nil {
		t = base.Clone()
	} else {
		t = &http.Transport{}
	}
	t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: dialKeepAlive}).DialContext
	t.TLSHandshakeTimeout = tlsHandshakeTimeout
	t.IdleConnTimeout = idleConnTimeout
	t.ResponseHeaderTimeout = responseHeaderTimeout
	t.MaxIdleConns = maxIdleConns
	t.MaxIdleConnsPerHost = maxIdleConnsPerHost
	return t
}

// closeIdleConnections 传输层失败后清掉空闲池：半死连接可能还躺在池里，下一个请求会继续捡到它。
func closeIdleConnections(rt http.RoundTripper) {
	if ci, ok := rt.(interface{ CloseIdleConnections() }); ok {
		ci.CloseIdleConnections()
	}
}
