#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""
get-session-key.py — 从 TeleAgent 进程内存中取出 App 本地会话密钥 (SUPER_AGENT_LOCAL_SESSION_KEY)

输出：写同目录 session.key，并同步 ~/.pi/agent/teleagent-session.key（后者在
qoder-ta.mjs 的读取顺序里更靠前，只写前者会导致刷新后仍用旧 key）。

两种取法（按 v3.2.0 起的内核实现）：
  1) 旧版：key 作为环境变量 SUPER_AGENT_LOCAL_SESSION_KEY=<key> 留在进程环境块里。
  2) v3.2.0+：key 经 stdin 的 4 字节长度头 + JSON payload 交给 Go 内核，OS 环境块里
     没有 "KEY=" 形态，但 Go 内核的 map[string]string 里仍有：
       key string header:  [ptr -> "SUPER_AGENT_LOCAL_SESSION_KEY"][len = 29]
       bucket 后续 16 字节: [ptr -> 43 字符 key][len = 43]
     所以扫「指向键字符串的指针 + 长度 29」，再读 value string header 即可。

每个候选 key 会用本地签名 GET /session 做真实验证（4397~4400）；内核没起时无法
验证，则退回第一个形态合法的候选。
"""
import base64, ctypes, hashlib, hmac, os, re, secrets, socket, struct, sys, time, urllib.request
from ctypes import wintypes

k32 = ctypes.windll.kernel32
HERE = os.path.dirname(os.path.abspath(__file__))
USER_KEY = os.path.join(os.path.expanduser('~'), '.pi', 'agent', 'teleagent-session.key')
PORTS = (4397, 4398, 4399, 4400)

PROCESS_QUERY_INFORMATION = 0x0400
PROCESS_VM_READ = 0x0010
MEM_COMMIT = 0x1000
READABLE = {0x02, 0x04, 0x20, 0x40, 0x80}
TH32CS_SNAPPROCESS = 0x00000002
CHUNK = 1 << 20
OVERLAP = 64  # 跨 chunk 边界的指针/字符串需要重叠窗口

KEY_NAME = b'SUPER_AGENT_LOCAL_SESSION_KEY'
KEY_LEN = len(KEY_NAME)
ENV_PAT = re.compile(rb'SUPER_AGENT_LOCAL_SESSION_KEY=([A-Za-z0-9_\-]{20,120})')
VALUE_PAT = re.compile(rb'^[A-Za-z0-9_\-]{20,120}$')


class MBI(ctypes.Structure):
    _fields_ = [("BaseAddress", ctypes.c_ulonglong), ("AllocationBase", ctypes.c_ulonglong),
                ("AllocationProtect", ctypes.c_ulong), ("RegionSize", ctypes.c_ulonglong),
                ("State", ctypes.c_ulong), ("Protect", ctypes.c_ulong), ("Type", ctypes.c_ulong)]


class PROCESSENTRY32(ctypes.Structure):
    _fields_ = [("dwSize", wintypes.DWORD), ("cntUsage", wintypes.DWORD),
                ("th32ProcessID", wintypes.DWORD),
                ("th32DefaultHeapID", ctypes.POINTER(ctypes.c_ulong)),
                ("th32ModuleID", wintypes.DWORD), ("cntThreads", wintypes.DWORD),
                ("th32ParentProcessID", ctypes.c_long),
                ("pcPriClassBase", ctypes.c_long), ("dwFlags", wintypes.DWORD),
                ("szExeFile", ctypes.c_char * 260)]


def list_pids():
    snap = k32.CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0)
    if snap == -1:
        return []
    pe = PROCESSENTRY32()
    pe.dwSize = ctypes.sizeof(pe)
    out = []
    ok = k32.Process32First(snap, ctypes.byref(pe))
    while ok:
        name = pe.szExeFile.decode('ascii', 'ignore').lower()
        if name in ('node.exe', 'teleagent.exe', 'electron.exe', 'ais.exe'):
            out.append((pe.th32ProcessID, name))
        ok = k32.Process32Next(snap, ctypes.byref(pe))
    k32.CloseHandle(snap)
    return out


def listen_pids():
    """4397~4400 上 LISTENING 的 pid（内核进程优先，Go map 就在它里面）。"""
    out = []
    try:
        import subprocess
        txt = subprocess.run(['netstat', '-ano'], capture_output=True, text=True, timeout=10).stdout
        for line in txt.splitlines():
            m = re.search(r'127\.0\.0\.1:(439[7-9]|4400)\s+\S+\s+LISTENING\s+(\d+)', line)
            if m:
                out.append(int(m.group(2)))
    except Exception:
        pass
    return list(dict.fromkeys(out))


def iter_regions(h, budget_bytes):
    """产生 (绝对地址, 字节块)。块之间带 OVERLAP 重叠，避免边界漏匹配。"""
    addr = 0
    mbi = MBI()
    total = 0
    while addr < 0x7FFFFFFFFFFF and total < budget_bytes:
        if not k32.VirtualQueryEx(h, ctypes.c_void_p(addr), ctypes.byref(mbi), ctypes.sizeof(mbi)):
            break
        size = mbi.RegionSize
        if mbi.State == MEM_COMMIT and (mbi.Protect & 0xFF) in READABLE and 0 < size < (1 << 30):
            off = 0
            buf = ctypes.create_string_buffer(CHUNK + OVERLAP)
            nread = ctypes.c_size_t(0)
            while off < size and total < budget_bytes:
                want = min(CHUNK, size - off)
                n = want + min(OVERLAP, size - off - want)
                if k32.ReadProcessMemory(h, ctypes.c_void_p(mbi.BaseAddress + off), buf, n, ctypes.byref(nread)):
                    data = buf.raw[:nread.value]
                    if data:
                        yield mbi.BaseAddress + off, data
                        total += len(data)
                off += want
        addr = mbi.BaseAddress + size


def read_mem(h, addr, size):
    buf = ctypes.create_string_buffer(size)
    nread = ctypes.c_size_t(0)
    if k32.ReadProcessMemory(h, ctypes.c_void_p(addr), buf, size, ctypes.byref(nread)):
        return buf.raw[:nread.value]
    return b''


def scan_env(h, budget):
    for _base, data in iter_regions(h, budget):
        m = ENV_PAT.search(data)
        if m:
            return m.group(1).decode('ascii', 'ignore')
    return None


def scan_go_map(h, budget):
    """两遍扫描：先找键字符串地址，再找指向它的 string header，读 value。"""
    key_addrs = set()
    for base, data in iter_regions(h, budget):
        start = 0
        while True:
            idx = data.find(KEY_NAME, start)
            if idx < 0:
                break
            key_addrs.add(base + idx)
            start = idx + 1
    if not key_addrs:
        return []

    candidates = []
    for _base, data in iter_regions(h, budget):
        for key_addr in key_addrs:
            pat = struct.pack('<QQ', key_addr, KEY_LEN)
            start = 0
            while True:
                idx = data.find(pat, start)
                if idx < 0:
                    break
                start = idx + 1
                if idx + 32 > len(data):
                    continue
                vptr, vlen = struct.unpack_from('<QQ', data, idx + 16)
                if not (20 <= vlen <= 120) or not vptr:
                    continue
                value = read_mem(h, vptr, vlen)
                if VALUE_PAT.match(value):
                    s = value.decode('ascii', 'ignore')
                    if s not in candidates:
                        candidates.append(s)
        if candidates:
            break
    return candidates


def verify_key(key):
    """True=验证通过；False=内核在但密钥错；None=内核不可达，无法验证。"""
    server_seen = False
    for port in PORTS:
        try:
            with socket.create_connection(('127.0.0.1', port), timeout=1):
                pass
        except OSError:
            continue
        server_seen = True
        ts = str(int(time.time() * 1000))
        nonce = secrets.token_hex(12)
        msg = '\n'.join(['local-v1', 'GET', '/session', ts, nonce])
        sig = base64.urlsafe_b64encode(
            hmac.new(key.encode('ascii'), msg.encode('utf8'), hashlib.sha256).digest()
        ).rstrip(b'=').decode('ascii')
        try:
            req = urllib.request.Request('http://127.0.0.1:%d/session' % port, headers={
                'X-SA-Sign-Version': 'local-v1',
                'X-SA-Timestamp': ts,
                'X-SA-Nonce': nonce,
                'X-SA-Signature': sig,
            })
            with urllib.request.urlopen(req, timeout=3) as r:
                if r.status == 200 and r.read(64).lstrip().startswith(b'['):
                    return True
        except Exception:
            pass
    return False if server_seen else None


def save_key(key):
    out = os.path.join(HERE, 'session.key')
    with open(out, 'w') as f:
        f.write(key)
    try:
        d = os.path.dirname(USER_KEY)
        if os.path.isdir(d):
            with open(USER_KEY, 'w') as f:
                f.write(key)
    except OSError:
        pass
    return out


def main():
    t0 = time.time()
    procs = list_pids()
    listening = set(listen_pids())
    ordered = [(pid, 'kernel') for pid in listening if pid not in {p for p, _ in procs}]
    ordered += [(pid, name) for pid, name in procs if pid in listening]
    ordered += [(pid, name) for pid, name in procs if pid not in listening]
    sys.stderr.write('[*] candidate pids: %s\n' % (', '.join('%s(%d)%s' % (n, p, '*' if p in listening else '')
                                                   for p, n in ordered) or 'none'))

    unverified = []
    for pid, name in ordered:
        if time.time() - t0 > 240:
            sys.stderr.write('[!] timeout\n')
            break
        h = k32.OpenProcess(PROCESS_QUERY_INFORMATION | PROCESS_VM_READ, False, pid)
        if not h:
            continue
        try:
            key = scan_env(h, 400 << 20)
        finally:
            k32.CloseHandle(h)
        if key:
            verdict = verify_key(key)
            sys.stderr.write('[+] env-block hit %s(%d) verify=%s\n' % (name, pid, verdict))
            if verdict is not False:
                save_key(key)
                print(key)
                return 0
            unverified.append(key)

    for pid, name in ordered:
        if time.time() - t0 > 240:
            sys.stderr.write('[!] timeout\n')
            break
        h = k32.OpenProcess(PROCESS_QUERY_INFORMATION | PROCESS_VM_READ, False, pid)
        if not h:
            continue
        try:
            keys = scan_go_map(h, 800 << 20)
        finally:
            k32.CloseHandle(h)
        for key in keys:
            verdict = verify_key(key)
            sys.stderr.write('[+] Go-map hit %s(%d) verify=%s\n' % (name, pid, verdict))
            if verdict is not False:
                save_key(key)
                print(key)
                return 0
            unverified.append(key)

    if unverified:
        sys.stderr.write('[!] kernel unreachable; using first well-formed candidate (unverified)\n')
        save_key(unverified[0])
        print(unverified[0])
        return 0

    sys.stderr.write('[!] key not found; make sure TeleAgent is running and logged in\n')
    return 1


if __name__ == '__main__':
    sys.exit(main())
