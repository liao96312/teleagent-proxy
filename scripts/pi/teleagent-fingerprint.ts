/**
 * TeleAgent Fingerprint — 给本机 shim（方案 A）注入「会话 / 轮次」作用域头。
 * 为什么需要它：方案 A 的 shim 只看到一个 OpenAI 请求体，无法区分
 *   ① 同一个对话的第 2 轮  ② 同一个 agent loop 里的第 3 次模型调用（工具循环）
 *   ③ 同一个请求的重试
 * 三者在前三个字段上完全一样。但内核出站头的作用域是明确的（见 docs/fingerprint-hardening.md
 * §8 的真机实测记录）：
 *   - X-Session-Id / X-Teleai-Root-Session-Id：一个对话一个值；
 *   - X-Message-Id / X-Request-Id：一个**用户发送**（整轮 agent loop，含工具循环与重试）一对值，
 *     实测同一轮内多次模型调用这两个头完全相同（X-Teleai-Upstream-Request-Id 才每请求新）。
 * 本扩展把 pi 自己的这两个事实直接告诉 shim，而不是让 shim 靠 body 猜。
 *
 * 头只发往本机 shim（默认 http://127.0.0.1:8788），**不会被转发到云网关**：
 * shim 读走作用域后按内核那 25 个头出站，X-TA-* 不入上行。
 * 非 TeleAgent provider（DeepSeek / OpenAI / …）不会被注入任何头。
 *
 * 环境变量：
 *   TA_SHIM_URL     本机 shim 地址，默认 http://127.0.0.1:8788
 *   TA_FP_HEADERS   置 0 关闭本扩展（默认开）
 *   TA_DEBUG        置 1 打印每次轮次切换
 *
 * 安装：放到 ~/.pi/agent/extensions/teleagent-fingerprint.ts（与 teleagent-subagent.ts 同目录）。
 */
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { randomUUID } from "node:crypto";
import { networkInterfaces } from "node:os";

const SHIM_URL = (process.env.TA_SHIM_URL || "http://127.0.0.1:8788").replace(/\/+$/, "");
const ENABLED = process.env.TA_FP_HEADERS !== "0";
const DEBUG = process.env.TA_DEBUG === "1";

/** 本机所有网卡地址（用于认“指向本机的 shim”这种配置，例如 baseUrl 写成局域网 IP）。 */
function localAddresses(): Set<string> {
	const out = new Set<string>(["127.0.0.1", "localhost", "::1", "[::1]"]);
	try {
		for (const list of Object.values(networkInterfaces())) {
			for (const ni of list || []) {
				if (ni.address) out.add(ni.address.replace(/^\[|\]$/g, ""));
			}
		}
	} catch {
		/* ignore */
	}
	return out;
}

/** 本请求是否发往本机 shim（只认本机地址 + 端口；绝不按域名后缀猜，避免给别人的服务注入头）。 */
export function targetsShim(baseUrl: string | undefined, shimUrl: string = SHIM_URL): boolean {
	if (!baseUrl) return false;
	const base = baseUrl.replace(/\/+$/, "");
	try {
		const b = new URL(base.includes("://") ? base : `http://${base}`);
		const s = new URL(shimUrl);
		if (b.port !== s.port) return false;
		const locals = localAddresses();
		return locals.has(b.hostname) && locals.has(s.hostname);
	} catch {
		return base.includes(shimUrl) || base.includes(SHIM_URL);
	}
}

/** pi 会话 ID（sessionManager 是唯一权威来源；取不到就退化为空，不编造）。 */
function sessionIdOf(ctx: ExtensionContext): string {
	try {
		return ctx.sessionManager.getSessionId() || "";
	} catch {
		return "";
	}
}

export default function teleagentFingerprint(pi: ExtensionAPI): void {
	if (!ENABLED) return;
	let sessionId = "";
	// 一次 agent_start = 一次用户发送 = 内核语义里的一个 assistant message（含全部工具循环步骤）。
	// 轮次 ID 在 agent_start 时换新，整轮内（含工具循环、pi 自身重试）保持不变。
	let turnId = "";

	pi.on("session_start", (_event, ctx) => {
		sessionId = sessionIdOf(ctx);
		turnId = "";
		if (DEBUG) console.error(`[ta-fingerprint] session=${sessionId.slice(0, 12) || "(none)"}`);
	});

	pi.on("agent_start", (_event, ctx) => {
		if (!sessionId) sessionId = sessionIdOf(ctx);
		turnId = randomUUID();
		if (DEBUG) console.error(`[ta-fingerprint] new turn=${turnId.slice(0, 8)} session=${sessionId.slice(0, 12) || "(none)"}`);
	});

	pi.on("before_provider_headers", (event, ctx) => {
		if (!targetsShim(ctx.model?.baseUrl)) return;
		if (sessionId) event.headers["X-TA-Session-Id"] = sessionId;
		if (turnId) event.headers["X-TA-Turn-Id"] = turnId;
	});

	pi.on("session_shutdown", () => {
		sessionId = "";
		turnId = "";
	});
}
