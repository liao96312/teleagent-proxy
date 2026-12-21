#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""kernel-wire-dump.py — 从 TeleAgent 内核进程内存里 dump「发往网关的原始请求」并结构化输出。

与 scan-gateway-req.py 的区别：这个是**逐请求结构化**的，用来和方案 A shim 的出站 wire 做字段级对齐，
输出头顺序、关键字段取值（token/签名自动打码）与 body 顶层字段名。

用法:
  <TeleAgent自带python> kernel-wire-dump.py [pid]     # 不给 pid 则自动找监听 4397 的内核

注意:
  - 只读进程内存，不发送任何网络请求；
  - 内核内存里通常只留最近一两条请求；要抓同一轮 agent loop 的多条，请用
    docs/fingerprint-hardening.md §8 里的「临时中继副本」做法（能抓到全部）。
"""
import collections
import ctypes
import json
import re
import subprocess
import sys

k32 = ctypes.windll.kernel32
PROCESS_QUERY_INFORMATION = 0x0400
PROCESS_VM_READ = 0x0010
MEM_COMMIT = 0x1000
READABLE = {0x02, 0x04, 0x20, 0x40, 0x80}


class MBI(ctypes.Structure):
    _fields_ = [("BaseAddress", ctypes.c_ulonglong), ("AllocationBase", ctypes.c_ulonglong),
                ("AllocationProtect", ctypes.c_ulong), ("RegionSize", ctypes.c_ulonglong),
                ("State", ctypes.c_ulong), ("Protect", ctypes.c_ulong), ("Type", ctypes.c_ulong)]


SIG = re.compile(rb'\r\nX-Superagent-Signature: ([0-9a-f]{64})\r\n')
REQ = re.compile(rb'(POST|GET|PATCH|PUT) (/\S*) HTTP/1\.1\r\n')
SENSITIVE = ("x-token", "x-superagent-signature", "authorization")
SHOW = ["Host", "User-Agent", "Content-Length", "Accept", "Accept-Encoding", "Connection",
        "Content-Type", "X-App-Version", "X-Message-Id", "X-Request-Id", "X-Route-Target",
        "X-Session-Id", "X-Superagent-Device-Id", "X-Superagent-Install-Id", "X-Superagent-Nonce",
        "X-Superagent-Sign-Version", "X-Superagent-Timestamp", "X-Teleai-Client-Type",
        "X-Teleai-Root-Session-Id", "X-Teleai-Run-Unit-Type", "X-Teleai-Upstream-Request-Id"]


def find_kernel_pid():
    try:
        out = subprocess.check_output(["netstat", "-ano"], stderr=subprocess.DEVNULL).decode("utf-8", "ignore")
    except Exception:
        return None
    for line in out.splitlines():
        if ":4397 " in line and "LISTENING" in line:
            return int(line.split()[-1])
    return None


def scan(pid):
    h = k32.OpenProcess(PROCESS_QUERY_INFORMATION | PROCESS_VM_READ, False, pid)
    if not h:
        print("[!] OpenProcess 失败（试试以管理员运行）")
        return []
    addr, mbi = 0, MBI()
    buf = ctypes.create_string_buffer(1 << 21)
    nread = ctypes.c_size_t(0)
    blobs = []
    while addr < 0x7FFFFFFFFFFF:
        if not k32.VirtualQueryEx(h, ctypes.c_void_p(addr), ctypes.byref(mbi), ctypes.sizeof(mbi)):
            break
        size = mbi.RegionSize
        if mbi.State == MEM_COMMIT and (mbi.Protect & 0xFF) in READABLE and 0 < size < (1 << 30):
            off = 0
            while off < size:
                chunk = min(len(buf), size - off)
                if k32.ReadProcessMemory(h, ctypes.c_void_p(mbi.BaseAddress + off), buf, chunk, ctypes.byref(nread)):
                    data = buf.raw[:nread.value]
                    if b"X-Superagent-Signature" in data:
                        for m in SIG.finditer(data):
                            a = max(0, m.start() - 6000)
                            b = min(len(data), m.end() + 400)
                            blobs.append(data[a:b])
                off += chunk
        addr = mbi.BaseAddress + size
    k32.CloseHandle(h)
    return blobs


def top_keys(s):
    """取 JSON 顶层字段名（按出现顺序）。"""
    keys, depth, in_str, esc = [], 0, False, False
    i = 0
    while i < len(s):
        c = s[i]
        if in_str:
            if esc:
                esc = False
            elif c == "\\":
                esc = True
            elif c == '"':
                in_str = False
            i += 1
            continue
        if c == '"':
            j, buf = i + 1, []
            while j < len(s):
                if s[j] == "\\":
                    buf.append(s[j:j + 2])
                    j += 2
                    continue
                if s[j] == '"':
                    break
                buf.append(s[j])
                j += 1
            k = j + 1
            while k < len(s) and s[k] in " \t\r\n":
                k += 1
            if depth == 1 and k < len(s) and s[k] == ":":
                keys.append("".join(buf))
            i = j + 1
            continue
        if c in "{[":
            depth += 1
        elif c in "}]":
            depth -= 1
        i += 1
    return keys


def parse(blob):
    last = None
    for m in REQ.finditer(blob):
        last = m
    if not last:
        return None
    end = blob.find(b"\r\n\r\n", last.start())
    if end < 0:
        return None
    lines = blob[last.start():end].decode("utf-8", "replace").split("\r\n")
    headers = collections.OrderedDict()
    for ln in lines[1:]:
        if ":" in ln:
            k, v = ln.split(":", 1)
            headers[k.strip()] = v.strip()
    out = {"request_line": lines[0], "header_count": len(headers), "header_order": list(headers.keys())}
    for k in SHOW:
        if k in headers:
            v = headers[k]
            if k.lower() in SENSITIVE:
                v = "<masked len=%d>" % len(headers[k])
            out[k] = v
    out["body_keys"] = top_keys(blob[end + 4:end + 4 + 400000].decode("utf-8", "replace"))
    return out


def main():
    pid = int(sys.argv[1]) if len(sys.argv) > 1 else find_kernel_pid()
    if not pid:
        print("[!] 找不到内核进程（监听 4397 的那个），请手动传 pid")
        return 1
    print("[*] 内核 pid = %d" % pid)
    seen, picked = set(), []
    for blob in scan(pid):
        p = parse(blob)
        if not p:
            continue
        key = (p["request_line"], p.get("X-Request-Id", ""), p.get("X-Message-Id", ""), p["header_count"])
        if key in seen:
            continue
        seen.add(key)
        picked.append(p)
    picked.sort(key=lambda x: x.get("X-Superagent-Timestamp", ""))
    print("[*] 内存里解析到 %d 条完整请求" % len(picked))
    for i, p in enumerate(picked, 1):
        print("\n### [%d] %s" % (i, p["request_line"]))
        print(json.dumps(p, ensure_ascii=False, indent=1))
    if not picked:
        print("[!] 没有命中：内核可能没有新流量，或内存已被回收（改用临时中继副本抓全部请求）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
