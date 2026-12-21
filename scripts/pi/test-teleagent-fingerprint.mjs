/**
 * test-teleagent-fingerprint.mjs — teleagent-fingerprint.ts 的行为自测（无需 pi 运行）。
 *
 * 做法：把扩展当成普通 ESM 模块 import（Node 的类型剥离会擦掉 type-only 的 pi import），
 * 再传一个假的 pi API 对象收集 handler，然后模拟生命周期事件，断言注入的头。
 *
 * 运行：node --experimental-strip-types scripts/pi/test-teleagent-fingerprint.mjs
 */
import assert from "node:assert/strict";

const mod = await import("./teleagent-fingerprint.ts");
const install = mod.default;
const { targetsShim } = mod;

const handlers = new Map();
const pi = {
	on(event, handler) {
		handlers.set(event, handler);
		return () => {};
	},
};
install(pi);

const ctxFor = (baseUrl, sessionId = "sess-0123456789abcdef") => ({
	model: baseUrl === undefined ? undefined : { baseUrl },
	sessionManager: { getSessionId: () => sessionId },
});

const fire = async (event, payload, ctx) => handlers.get(event)(payload, ctx);

// 1) 只对本机 shim 生效：非 shim provider 一个头都不加；shim 上会话未开始前也不编造
for (const base of ["https://api.deepseek.com", "https://api.openai.com/v1", "http://127.0.0.1:8799/v1", "http://220.110.39.1:8788/v1"]) {
	const headers = {};
	await fire("before_provider_headers", { headers }, ctxFor(base));
	assert.deepEqual(headers, {}, `不应给 ${base} 注入头`);
}
for (const base of ["http://127.0.0.1:8788/v1", "http://localhost:8788/v1", "127.0.0.1:8788/v1"]) {
	const headers = {};
	await fire("before_provider_headers", { headers }, ctxFor(base));
	assert.deepEqual(headers, {}, `会话未开始时不应给 ${base} 编造头`);
}
// 无 model 时（例如未选区）也不注入
{
	const headers = {};
	await fire("before_provider_headers", { headers }, ctxFor(undefined));
	assert.deepEqual(headers, {});
}
assert.equal(targetsShim(undefined), false);
assert.equal(targetsShim("http://127.0.0.1:8788/v1"), true);
assert.equal(targetsShim("http://127.0.0.1:9999/v1"), false);

// 2) 会话启动 → 轮次开始 → 同一轮内多次模型请求（工具循环）复用同一 turn id
await fire("session_start", { type: "session_start", reason: "startup" }, ctxFor("http://127.0.0.1:8788/v1"));
for (const base of ["http://127.0.0.1:8788/v1", "http://localhost:8788/v1", "127.0.0.1:8788/v1"]) {
	const headers = {};
	await fire("before_provider_headers", { headers }, ctxFor(base));
	assert.equal(headers["X-TA-Session-Id"], "sess-0123456789abcdef", `应给 ${base} 注入会话头`);
}
{
	const h1 = {};
	await fire("before_provider_headers", { headers: h1 }, ctxFor("http://127.0.0.1:8788/v1"));
	// 没有 agent_start 时只有会话头，不编造轮次
	assert.equal(h1["X-TA-Turn-Id"], undefined, "未开始轮次时不应有 turn 头");
}
await fire("agent_start", { type: "agent_start" }, ctxFor("http://127.0.0.1:8788/v1"));
const t1a = {};
await fire("before_provider_headers", { headers: t1a }, ctxFor("http://127.0.0.1:8788/v1"));
const t1b = {};
await fire("before_provider_headers", { headers: t1b }, ctxFor("http://127.0.0.1:8788/v1"));
assert.ok(t1a["X-TA-Turn-Id"], "第一轮应有 turn id");
assert.equal(t1a["X-TA-Turn-Id"], t1b["X-TA-Turn-Id"], "同一 agent loop 内 turn id 必须稳定（含工具循环与重试）");
assert.equal(t1a["X-TA-Session-Id"], t1b["X-TA-Session-Id"], "会话 id 必须稳定");

// 3) 新的一次用户发送 → 新 turn id，会话 id 不变
await fire("agent_start", { type: "agent_start" }, ctxFor("http://127.0.0.1:8788/v1"));
const t2 = {};
await fire("before_provider_headers", { headers: t2 }, ctxFor("http://127.0.0.1:8788/v1"));
assert.notEqual(t2["X-TA-Turn-Id"], t1a["X-TA-Turn-Id"], "新的用户发送必须换 turn id");
assert.equal(t2["X-TA-Session-Id"], t1a["X-TA-Session-Id"], "同一会话的 session id 不变");

// 4) 换会话（fork/resume）→ 会话 id 跟着 ctx 走
await fire("session_start", { type: "session_start", reason: "resume" }, ctxFor("http://127.0.0.1:8788/v1", "other-session"));
const t3 = {};
await fire("before_provider_headers", { headers: t3 }, ctxFor("http://127.0.0.1:8788/v1"));
assert.equal(t3["X-TA-Session-Id"], "other-session");
assert.equal(t3["X-TA-Turn-Id"], undefined, "换会话后不应残留上一会话的 turn id");

// 5) 关闭后完全不注册 handler
{
	const off = new Map();
	process.env.TA_FP_HEADERS = "0";
	const mod2 = await import(`./teleagent-fingerprint.ts?off=${Date.now()}`);
	mod2.default({ on: (e, h) => off.set(e, h) });
	assert.equal(off.size, 0, "TA_FP_HEADERS=0 时不应注册任何 handler");
	delete process.env.TA_FP_HEADERS;
}

console.log("teleagent-fingerprint: all assertions passed");
