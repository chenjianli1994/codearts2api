package server

import "testing"

// 图片分片必须原样上送：曾经这里只传 m.Text，模型收到的是「纯文本」，
// 于是带图请求永远回一句「没有附图像」（2026-12-11 实测）。
func TestBuildUpstreamMessagesKeepsImageParts(t *testing.T) {
	raw := []byte(`{
		"model": "deepseek-v4.1-flash-1017",
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "这张图片是什么颜色？"},
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAB"}}
			]}
		]
	}`)
	req, err := parseChatRequest(raw)
	if err != nil {
		t.Fatalf("parseChatRequest: %v", err)
	}
	out := buildUpstreamMessages(req, false)
	if len(out) != 1 {
		t.Fatalf("消息条数 %d，期望 1", len(out))
	}
	parts, ok := out[0].Content.([]any)
	if !ok {
		t.Fatalf("content 类型 %T，期望 []any（分片数组）", out[0].Content)
	}
	if len(parts) != 2 {
		t.Fatalf("分片数 %d，期望 2", len(parts))
	}
	image, ok := parts[1].(map[string]any)
	if !ok {
		t.Fatalf("第二个分片类型 %T", parts[1])
	}
	if image["type"] != "image_url" {
		t.Fatalf("第二个分片 type=%v，期望 image_url", image["type"])
	}
	url, _ := image["image_url"].(map[string]any)["url"].(string)
	if url != "data:image/png;base64,AAAB" {
		t.Fatalf("图片 url 丢失：%q", url)
	}
}

// 纯文本消息仍然按字符串上送，避免把所有请求都变成单分片数组。
func TestBuildUpstreamMessagesKeepsPlainTextAsString(t *testing.T) {
	raw := []byte(`{"model":"deepseek-v4.1-flash-1017","messages":[{"role":"user","content":"你好"}]}`)
	req, err := parseChatRequest(raw)
	if err != nil {
		t.Fatalf("parseChatRequest: %v", err)
	}
	out := buildUpstreamMessages(req, false)
	if s, ok := out[0].Content.(string); !ok || s != "你好" {
		t.Fatalf("content = %#v，期望字符串 \"你好\"", out[0].Content)
	}
}

// assistant 的历史不带分片时不应被改成数组（多轮工具历史保持原样）。
func TestBuildUpstreamMessagesAssistantStaysText(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"hello"}]}`)
	req, err := parseChatRequest(raw)
	if err != nil {
		t.Fatalf("parseChatRequest: %v", err)
	}
	out := buildUpstreamMessages(req, false)
	if len(out) != 2 {
		t.Fatalf("消息条数 %d，期望 2", len(out))
	}
	if s, ok := out[1].Content.(string); !ok || s != "hello" {
		t.Fatalf("assistant content = %#v", out[1].Content)
	}
}
