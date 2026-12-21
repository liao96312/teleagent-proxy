// normalize.go — 出站 body 的协议归一化（参照项目 internal/upstream/payload.go 的做法）。
//
// 目的不是「改内容」，而是让 body 的**形状**回到内核会发出的那一种：
//
//  1. 键序：内核用 Go 的 json.Marshal(map) 序列化，键按字母序（实测：
//     chat={"max_tokens":…,"messages":…}；images={"model":…,"prompt":…,"response_format":…,"seed":…,
//     "sequential_image_generation":…,"size":…,"stream":…,"watermark":…}）。调用方（pi 等）
//     发来的键序是它自己的插入序，这是一个稳定的「非内核客户端」特征。
//     → 统一走 map + json.Marshal（UseNumber 保精度），键序天然对齐内核。
//  2. 角色白名单：developer 是 OpenAI 新规范里 system 的别名，内核只发 system。
//  3. 字段别名：max_completion_tokens → max_tokens（内核发的名字）。
//  4. image_url 形状：字符串形态归一为 OpenAI 对象形态（内核发对象形态）。
//  5. 模型名：内核只会发 chat-* / vision-* / image-* 这几个前缀的模型。
//     调用方误配 OpenAI 模型名（gpt-4o / claude-… / qwen-…）时按策略改写或原样放行。
//
// 这里**不做**内容脱敏（不删消息、不改正文）——方案 A 的调用方本来就要发自己的 system/tools，
// 强行替换只会改变真实执行语义（见 docs/scheme-a-alignment-plan-2026-09-17.md §7）。
package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
)

// 允许原样透传的模型名前缀（与内核 provider 的别名空间一致，含未来新模型）。
var allowedModelPrefixes = []string{"chat-", "vision-", "image-", "embedding-", "rerank-"}

// normalizePolicy 模型改写策略：
//
//	"map"（默认）  非上述前缀 → 改写为 defaultModel（消除「内核从不发这个模型」的硬差异）
//	"passthrough"  原样透传（TA_MODEL_POLICY=passthrough，只记日志）
func normalizePolicy() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("TA_MODEL_POLICY"))); v != "" {
		return v
	}
	return "map"
}

func defaultModelName() string {
	if v := strings.TrimSpace(os.Getenv("TA_DEFAULT_MODEL")); v != "" {
		return v
	}
	return "chat-pro"
}

func bodyNormalizeEnabled() bool {
	v := strings.TrimSpace(os.Getenv("TA_NORMALIZE_BODY"))
	return !(v == "0" || v == "false")
}

// allowedModel 判断模型名是否落在内核别名空间内。
func allowedModel(name string) bool {
	for _, p := range allowedModelPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// hasTools 判断 body 里是否带了非空 tools 列表。
func hasTools(obj map[string]any) bool {
	t, ok := obj["tools"].([]any)
	return ok && len(t) > 0
}

// applyKernelBodyProfile 把 body 补齐成**内核真实发的那一组字段**。
//
// 2026-10-06 用一个本地 sink 拦截内核出站请求实测（同一会话两个对话轮、每轮 2 次模型调用），
// 字段集完全一致：
//
//	{max_tokens, messages, model, stream, stream_options, tool_choice, tool_stream, tools}
//
// 其中需要补的 always-on 项：stream=true / stream_options={include_usage:true} /
// tool_stream=true（有 tools 时另补 tool_choice="auto"）；而内核**从不发**的字段
// （store / prompt_cache_key / prompt_cache_retention）默认删掉。
// 其余字段（temperature / top_p / stop……）内核同样可能发，一律保留不动。
func applyKernelBodyProfile(obj map[string]any) {
	if v, ok := obj["stream"].(bool); !ok || !v {
		obj["stream"] = true
	}
	if so, ok := obj["stream_options"].(map[string]any); !ok {
		obj["stream_options"] = map[string]any{"include_usage": true}
	} else if _, has := so["include_usage"]; !has {
		so["include_usage"] = true
	}
	if _, ok := obj["tool_stream"]; !ok {
		obj["tool_stream"] = true
	}
	if _, ok := obj["tool_choice"]; !ok && hasTools(obj) {
		obj["tool_choice"] = "auto"
	}
	for _, k := range kernelDroppedBodyKeys() {
		delete(obj, k)
	}
}

// kernelDroppedBodyKeys 内核从不发的字段（默认删除；TA_BODY_DROP_KEYS 可改，逗号分隔，空串=不删）。
func kernelDroppedBodyKeys() []string {
	v, ok := os.LookupEnv("TA_BODY_DROP_KEYS")
	if !ok {
		return []string{"store", "prompt_cache_key", "prompt_cache_retention"}
	}
	var out []string
	for _, k := range strings.Split(v, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// normalizeChatBody 归一化 chat/completions 出站 body；不可解析/被关闭时原样返回（坏 body 不二次错误化）。
func normalizeChatBody(src []byte) []byte {
	if !bodyNormalizeEnabled() || len(src) == 0 {
		return src
	}
	obj, ok := decodeBodyObject(src)
	if !ok {
		return src
	}
	applyKernelBodyProfile(obj)
	if m, _ := obj["model"].(string); m != "" && !allowedModel(m) {
		if normalizePolicy() == "passthrough" {
			log.Printf("[go-shim] model 非内核别名空间（原样透传）: %s", m)
		} else {
			log.Printf("[go-shim] model 非内核别名空间 -> %s（TA_MODEL_POLICY=passthrough 可保留原值）", defaultModelName())
			obj["model"] = defaultModelName()
		}
	}
	translateMaxCompletionTokens(obj)
	normalizeRoles(obj)
	normalizeImageURLs(obj)
	return encodeBodyObject(obj, src)
}

// decodeBodyObject 用 UseNumber 解成 map（保数字字面量，不引入 float 精度漂移）。
func decodeBodyObject(src []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(src))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func encodeBodyObject(obj map[string]any, fallback []byte) []byte {
	out, err := json.Marshal(obj)
	if err != nil {
		return fallback
	}
	logBodyKeysOnce(obj)
	return out
}

// translateMaxCompletionTokens 字段别名：内核发 max_tokens，部分客户端发 max_completion_tokens。
// 显式 max_tokens 优先（只删别名）；非正数/非数值别名不翻译（0/null 语义是「未设置」）。
func translateMaxCompletionTokens(obj map[string]any) {
	alias, ok := obj["max_completion_tokens"]
	if !ok {
		return
	}
	if _, exists := obj["max_tokens"]; !exists {
		if n, ok := alias.(json.Number); ok {
			if i, err := n.Int64(); err == nil && i > 0 {
				obj["max_tokens"] = alias
			}
		}
	}
	delete(obj, "max_completion_tokens")
}

// normalizeRoles developer → system（内核只发 system；其余 role 一律不动）。
func normalizeRoles(obj map[string]any) {
	msgs, _ := obj["messages"].([]any)
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if r, _ := mm["role"].(string); r == "developer" {
			mm["role"] = "system"
		}
	}
}

// normalizeImageURLs 把 image_url 的字符串形态归一为对象形态（内核发对象形态）。
func normalizeImageURLs(obj map[string]any) {
	msgs, _ := obj["messages"].([]any)
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := mm["content"].([]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := pm["type"].(string); t != "image_url" {
				continue
			}
			if s, ok := pm["image_url"].(string); ok {
				pm["image_url"] = map[string]any{"url": s}
			}
		}
	}
}

// ---------- body 形状审计（只记字段名，不记内容） ----------

var (
	bodyKeyMu  sync.Mutex
	bodyKeySig string
)

// logBodyKeysOnce 在 body 顶层字段集合发生变化时记一行（便于与内核真实 body 做字段级比对：
// 用 scripts/scan-gateway-req.py dump 一条内核请求，对照这里打印的字段集合）。
func logBodyKeysOnce(obj map[string]any) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sig := strings.Join(keys, ",")
	bodyKeyMu.Lock()
	defer bodyKeyMu.Unlock()
	if sig == bodyKeySig {
		return
	}
	bodyKeySig = sig
	log.Printf("[go-shim] 出站 body 顶层字段: %s", sig)
}
