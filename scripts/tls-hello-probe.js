#!/usr/bin/env node
/**
 * tls-hello-probe.js — 裸 TCP 监听，解析并打印进来的 TLS ClientHello（不完成握手，读完即关）。
 *
 * 用途：对比「App 的云端路径」与「方案 A 直连」的 TLS 指纹。做法：
 *   1) 起本探针：      node tls-hello-probe.js 9997 node
 *   2) 拿一个临时中继副本（复制 review-sink.js，**保留 /security/ 本地拦截**），
 *      sink-config.json 里把 upstreamHost 指到 127.0.0.1:9997，另起一个端口跑它；
 *   3) 让内核（或任意客户端）向该副本发一次 chat → 本探针打印 Node 的 ClientHello；
 *   4) 再起一个探针给方案 A：TA_GATEWAY_URL=https://127.0.0.1:<port>/superCowork/sapi/api/v1/chat/completions
 *      启动 shim 并发一次请求 → 打印 Go 的 ClientHello。
 *
 * 用法: node tls-hello-probe.js <port> [label]
 */
"use strict";
const net = require("net");

const PORT = Number(process.argv[2] || 9997);
const LABEL = process.argv[3] || "port" + PORT;
const u16 = (b, o) => b.readUInt16BE(o);

function parseExtensions(buf, off, end) {
	const out = { types: [], alpn: [], groups: [], sigalgs: [], supportedVersions: [], sni: "" };
	while (off + 4 <= end) {
		const type = u16(buf, off);
		const len = u16(buf, off + 2);
		const body = buf.slice(off + 4, off + 4 + len);
		out.types.push(type);
		if (type === 0 && body.length > 5) {
			out.sni = body.slice(5, 5 + u16(body, 3)).toString("utf8");
		} else if (type === 10) {
			for (let i = 0; i < u16(body, 0) / 2; i++) out.groups.push(u16(body, 2 + i * 2));
		} else if (type === 13) {
			for (let i = 0; i < u16(body, 0) / 2; i++) out.sigalgs.push(u16(body, 2 + i * 2));
		} else if (type === 16 && body.length > 2) {
			let p = 2;
			while (p + 1 <= body.length) {
				const l = body[p];
				out.alpn.push(body.slice(p + 1, p + 1 + l).toString("utf8"));
				p += 1 + l;
			}
		} else if (type === 43) {
			const l = body[0];
			for (let i = 1; i + 1 <= l; i += 2) out.supportedVersions.push(u16(body, i));
		}
		off += 4 + len;
	}
	return out;
}

function parseHello(hs) {
	if (hs[0] !== 1) return { error: "not a ClientHello: type " + hs[0] };
	let p = 6 + 32; // handshake header + random
	p += 1 + hs[p]; // legacy session id
	const csLen = u16(hs, p);
	p += 2;
	const ciphers = [];
	for (let i = 0; i < csLen / 2; i++) ciphers.push(u16(hs, p + i * 2));
	p += csLen;
	p += 1 + hs[p]; // compression methods
	let ext = { types: [], alpn: [], groups: [], sigalgs: [], supportedVersions: [], sni: "" };
	if (p + 2 <= hs.length) {
		const extLen = u16(hs, p);
		ext = parseExtensions(hs, p + 2, Math.min(hs.length, p + 2 + extLen));
	}
	return {
		legacyVersion: "0x" + u16(hs, 4).toString(16),
		sni: ext.sni,
		alpn: ext.alpn,
		cipherSuites: ciphers.map((c) => "0x" + c.toString(16).padStart(4, "0")),
		cipherCount: ciphers.length,
		groups: ext.groups.map((g) => "0x" + g.toString(16)),
		signatureAlgorithmCount: ext.sigalgs.length,
		supportedVersions: ext.supportedVersions.map((v) => "0x" + v.toString(16)),
		extensionTypes: ext.types,
	};
}

net.createServer((sock) => {
	let buf = Buffer.alloc(0);
	let done = false;
	sock.on("data", (d) => {
		if (done) return;
		buf = Buffer.concat([buf, d]);
		if (buf.length < 5) return;
		const recLen = u16(buf, 3);
		if (buf.length < 5 + recLen) return;
		done = true;
		const rec = buf.slice(5, 5 + recLen);
		console.log(JSON.stringify({ label: LABEL, recordVersion: "0x" + u16(buf, 1).toString(16), helloLen: recLen, ...parseHello(rec) }));
		sock.destroy(); // 不完成握手：只要 ClientHello
	});
	sock.on("error", () => {});
}).listen(PORT, "127.0.0.1", () => console.error("[tls-hello-probe] listening 127.0.0.1:" + PORT + " label=" + LABEL));
