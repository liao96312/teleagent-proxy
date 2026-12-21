package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func topKeys(t *testing.T, body []byte) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("body 不是合法 JSON: %v (%s)", err, body)
	}
	return keyOrder(body)
}

// keyOrder 取 body 顶层的键出现顺序（用于断言「键序 == 字母序」，即内核 json.Marshal(map) 的形态）。
func keyOrder(body []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return keys
		}
		keys = append(keys, k.(string))
		// 跳过该键的值
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return keys
		}
	}
	return keys
}

// TestNormalizeChatBodyKeyOrderAndAliases 归一化后：键序字母序（对齐内核）、
// max_completion_tokens→max_tokens、developer→system、image_url 字符串→对象、数字精度不变。
func TestNormalizeChatBodyKeyOrderAndAliases(t *testing.T) {
	t.Setenv("TA_NORMALIZE_BODY", "")
	t.Setenv("TA_MODEL_POLICY", "")
	src := []byte(`{"temperature":0.1234567890123,"stream":true,"messages":[
		{"role":"developer","content":"sys"},
		{"role":"user","content":[{"type":"image_url","image_url":"data:image/png;base64,AAA"}]}],
		"model":"chat-pro","max_completion_tokens":65536,"tools":[]}`)
	out := normalizeChatBody(src)
	keys := topKeys(t, out)
	// 内核真实字段集（2026-10-06 实测）＋ 客户端自带的 temperature；字母序即 Go map 序列化顺序。
	want := []string{"max_tokens", "messages", "model", "stream", "stream_options", "temperature", "tool_stream", "tools"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("键序应为字母序:\n got=%v\nwant=%v", keys, want)
	}
	s := string(out)
	if strings.Contains(s, "max_completion_tokens") {
		t.Fatal("别名 max_completion_tokens 应被翻译")
	}
	if !strings.Contains(s, `"role":"system"`) || strings.Contains(s, `"role":"developer"`) {
		t.Fatal("developer 角色应归一为 system")
	}
	if !strings.Contains(s, `"image_url":{"url":"data:image/png;base64,AAA"}`) {
		t.Fatalf("image_url 字符串形态应归一为对象形态: %s", s)
	}
	// 数字精度：0.1234567890123 必须逐字保留（UseNumber 的意义）
	if !strings.Contains(s, "0.1234567890123") {
		t.Fatalf("浮点字面量被改写: %s", s)
	}
	if !strings.Contains(s, `"max_tokens":65536`) {
		t.Fatalf("max_tokens 值应保留: %s", s)
	}
}

// TestNormalizeChatBodyModelPolicy 模型名策略：内核别名空间透传，外来模型名默认改写；
// TA_MODEL_POLICY=passthrough 时保留原值。
func TestNormalizeChatBodyModelPolicy(t *testing.T) {
	t.Setenv("TA_MODEL_POLICY", "")
	for _, m := range []string{"chat-pro", "chat-lite", "vision-standard", "image-generation-pro"} {
		out := normalizeChatBody([]byte(`{"model":"` + m + `","messages":[]}`))
		if !strings.Contains(string(out), `"model":"`+m+`"`) {
			t.Fatalf("内核别名空间模型应透传: %s", out)
		}
	}
	out := normalizeChatBody([]byte(`{"model":"gpt-4o","messages":[]}`))
	if !strings.Contains(string(out), `"model":"chat-pro"`) {
		t.Fatalf("外来模型名应改写为默认模型: %s", out)
	}
	t.Setenv("TA_MODEL_POLICY", "passthrough")
	out = normalizeChatBody([]byte(`{"model":"gpt-4o","messages":[]}`))
	if !strings.Contains(string(out), `"model":"gpt-4o"`) {
		t.Fatalf("passthrough 策略应保留原模型名: %s", out)
	}
}

// TestNormalizeChatBodyDisabledAndBadInput 关闭开关与坏 JSON 都必须原样返回（不二次错误化）。
func TestNormalizeChatBodyDisabledAndBadInput(t *testing.T) {
	t.Setenv("TA_NORMALIZE_BODY", "0")
	src := []byte(`{"model":"gpt-4o","zzz":1}`)
	if got := string(normalizeChatBody(src)); got != string(src) {
		t.Fatalf("关闭时不应改动 body: %s", got)
	}
	t.Setenv("TA_NORMALIZE_BODY", "")
	bad := []byte(`not json`)
	if got := string(normalizeChatBody(bad)); got != string(bad) {
		t.Fatalf("坏 JSON 应原样返回: %s", got)
	}
}

// TestTranslateMaxCompletionTokens 别名翻译的边界：显式 max_tokens 优先、非正数不翻译。
func TestTranslateMaxCompletionTokens(t *testing.T) {
	obj := map[string]any{"max_completion_tokens": json.Number("100")}
	translateMaxCompletionTokens(obj)
	if _, ok := obj["max_tokens"]; !ok {
		t.Fatal("应翻译为正数别名")
	}
	if _, ok := obj["max_completion_tokens"]; ok {
		t.Fatal("别名应被删除")
	}
	obj = map[string]any{"max_tokens": json.Number("9"), "max_completion_tokens": json.Number("100")}
	translateMaxCompletionTokens(obj)
	if n, _ := obj["max_tokens"].(json.Number).Int64(); n != 9 {
		t.Fatalf("显式 max_tokens 应优先: %v", obj["max_tokens"])
	}
	obj = map[string]any{"max_completion_tokens": json.Number("0")}
	translateMaxCompletionTokens(obj)
	if _, ok := obj["max_tokens"]; ok {
		t.Fatal("0 语义是未设置，不应翻译")
	}
}

// TestKernelBodyProfile 内核真实字段集对齐：
// 实测（2026-10-06，同一会话两轮 × 每轮 2 次模型调用）内核固定发
// {max_tokens, messages, model, stream, stream_options, tool_choice, tool_stream, tools}，
// 且从不发 store / prompt_cache_key / prompt_cache_retention。
func TestKernelBodyProfile(t *testing.T) {
	t.Setenv("TA_MODEL_POLICY", "")
	// TA_BODY_DROP_KEYS 未设 = 用默认删除清单；测试里要真的“未设”，故临时 unset。
	if old, had := os.LookupEnv("TA_BODY_DROP_KEYS"); had {
		os.Unsetenv("TA_BODY_DROP_KEYS")
		t.Cleanup(func() { os.Setenv("TA_BODY_DROP_KEYS", old) })
	}
	// 客户端发来的形态：store=false、prompt_cache_key、stream 缺失、无 tool_stream
	src := []byte(`{"model":"chat-pro","messages":[{"role":"user","content":"hi"}],"store":false,"prompt_cache_key":"k1","tools":[{"type":"function","function":{"name":"read"}}]}`)
	out := normalizeChatBody(src)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	if v, _ := obj["stream"].(bool); !v {
		t.Fatalf("内核总是发 stream:true，得到 %v", obj["stream"])
	}
	if so, ok := obj["stream_options"].(map[string]any); !ok || so["include_usage"] != true {
		t.Fatalf("应补 stream_options.include_usage=true，得到 %v", obj["stream_options"])
	}
	if v, _ := obj["tool_stream"].(bool); !v {
		t.Fatalf("内核总是发 tool_stream:true，得到 %v", obj["tool_stream"])
	}
	if obj["tool_choice"] != "auto" {
		t.Fatalf("有 tools 时应补 tool_choice=auto，得到 %v", obj["tool_choice"])
	}
	for _, k := range []string{"store", "prompt_cache_key", "prompt_cache_retention"} {
		if _, ok := obj[k]; ok {
			t.Fatalf("内核从不发 %s，应被删掉", k)
		}
	}
	// 无 tools 时不补 tool_choice
	out2 := normalizeChatBody([]byte(`{"model":"chat-pro","messages":[]}`))
	var obj2 map[string]any
	if err := json.Unmarshal(out2, &obj2); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj2["tool_choice"]; ok {
		t.Fatal("无 tools 时不应补 tool_choice")
	}
	// 显式 tool_choice 不被覆盖
	out3 := normalizeChatBody([]byte(`{"model":"chat-pro","messages":[],"tools":[{"type":"function"}],"tool_choice":"none"}`))
	if !strings.Contains(string(out3), `"tool_choice":"none"`) {
		t.Fatalf("显式 tool_choice 应保留: %s", out3)
	}
}

// TestEncodeBodyObjectKeepsMarshalOrder 直接用 encoding/json 断言键序：Go map 序列化即字母序。
func TestEncodeBodyObjectKeepsMarshalOrder(t *testing.T) {
	body := normalizeChatBody([]byte(`{"z":1,"a":2,"m":{"y":1,"b":2}}`))
	keys := keyOrder(body)
	if strings.Join(keys, ",") != "a,m,stream,stream_options,tool_stream,z" {
		t.Fatalf("顶层键序=%v", keys)
	}
	// 嵌套消息对象的键序也应字母序（内核同样是 map 序列化）
	inner := normalizeChatBody([]byte(`{"messages":[{"content":"x","role":"user"}]}`))
	if !strings.Contains(string(inner), `{"content":"x","role":"user"}`) {
		t.Fatalf("嵌套键序应为字母序: %s", inner)
	}
}
