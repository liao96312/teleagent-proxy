package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestDetectAppRelay 读 internal-debug.yaml 的 llmBaseUrl，且只接受「本机 + 正在监听」的地址。
func TestDetectAppRelay(t *testing.T) {
	dir := t.TempDir()
	// 起一个真实的本地监听当作中继
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, "internal-debug.yaml"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1) 指向本机在听的中继 → 采用
	write("apiBaseUrl: http://127.0.0.1:1\nllmBaseUrl: http://" + addr + "/superCowork/sapi\n")
	base, ok := detectAppRelay(dir)
	if !ok || base != "http://"+addr+"/superCowork/sapi" {
		t.Fatalf("应识别本机中继，得到 %q ok=%v", base, ok)
	}

	// 2) 端口没人听 → 不接受（否则 shim 会把请求打到空气里）
	dead := addr
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	write("llmBaseUrl: http://" + dead + "/superCowork/sapi\n")
	if base, ok := detectAppRelay(dir); ok {
		t.Fatalf("端口已关闭不应采用，得到 %q", base)
	}

	// 3) 远端地址不采用（只跟随本机中继）
	write("llmBaseUrl: https://agent.teleai.com.cn/superCowork/sapi\n")
	if base, ok := detectAppRelay(dir); ok {
		t.Fatalf("非回环地址不应采用，得到 %q", base)
	}

	// 4) 没有该文件 / 没有该字段 → 不采用
	write("apiBaseUrl: http://127.0.0.1:1\n")
	if base, ok := detectAppRelay(dir); ok {
		t.Fatalf("无 llmBaseUrl 不应采用，得到 %q", base)
	}
	if base, ok := detectAppRelay(t.TempDir()); ok {
		t.Fatalf("无文件不应采用，得到 %q", base)
	}
}

// TestRelayEnabledDefault TA_RELAY 默认开，置 0 关闭。
func TestRelayEnabledDefault(t *testing.T) {
	t.Setenv("TA_RELAY", "")
	if !relayEnabled() {
		t.Fatal("默认应开启中继跟随")
	}
	t.Setenv("TA_RELAY", "0")
	if relayEnabled() {
		t.Fatal("TA_RELAY=0 应关闭")
	}
}
