package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// 出站 body 里必须真的带着 image_url（序列化 + 脱敏环节都不能把它吃掉）。
func TestChatBodyV2KeepsImageParts(t *testing.T) {
	messages := []ChatMessage{{
		Role: "user",
		Content: []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url",
				"image_url": map[string]any{"url": "data:image/png;base64,AAAB"}},
		},
	}}
	body := chatBodyV2("c0ffee", messages, "deepseek-v4.1-flash-1017", ChatOptions{})
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := string(encoded)
	if !strings.Contains(text, `"type":"image_url"`) {
		t.Fatalf("序列化后丢了 image_url 分片：%s", text)
	}
	if !strings.Contains(text, "data:image/png;base64,AAAB") {
		t.Fatalf("序列化后丢了图片数据：%s", text)
	}
	var wire struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 2 {
		t.Fatalf("分片结构不对：%s", text)
	}
}

// 多模态数组里的 text 分片仍要被脱敏，图片分片必须原样保留。
func TestSanitizeOutboundMessagesKeepsImageAndScrubsText(t *testing.T) {
	messages := []map[string]any{{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text",
				"text": "hi x-anthropic-billing-hdr: abc; look"},
			map[string]any{"type": "image_url",
				"image_url": map[string]any{"url": "data:image/png;base64,AAAB"}},
		},
	}}
	SanitizeOutboundMessages(messages)
	content, ok := messages[0]["content"].([]any)
	if !ok {
		t.Fatalf("content 类型被改掉了：%T", messages[0]["content"])
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	if strings.Contains(text, "x-anthropic-billing-hdr: abc") {
		t.Fatalf("text 分片没被脱敏：%q", text)
	}
	second, _ := content[1].(map[string]any)
	if second["type"] != "image_url" {
		t.Fatalf("图片分片被改掉：%#v", second)
	}
}
