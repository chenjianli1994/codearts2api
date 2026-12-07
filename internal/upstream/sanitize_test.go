package upstream

import (
	"strings"
	"testing"
)

const hdrSample = "hello\nx-anthropic-billing-hdr: abc123; keep"

func TestSanitizeTextStripsHeaderSegment(t *testing.T) {
	got := SanitizeText(hdrSample)
	if strings.Contains(got, "abc123") {
		t.Fatalf("header segment kept: %q", got)
	}
	if !strings.Contains(got, "keep") {
		t.Fatalf("unrelated text lost: %q", got)
	}
}

func TestSanitizeTextStripsBareKeyName(t *testing.T) {
	got := SanitizeText("echo x-anthropic-billing-hdr done")
	if strings.Contains(strings.ToLower(got), "x-anthropic-billing-hdr") {
		t.Fatalf("bare key name kept: %q", got)
	}
	if !strings.Contains(got, "done") {
		t.Fatalf("unrelated text lost: %q", got)
	}
}

func TestSanitizeTextKeepsCleanText(t *testing.T) {
	in := "just a normal user message"
	if got := SanitizeText(in); got != in {
		t.Fatalf("clean text changed: %q", got)
	}
}

func TestSanitizeOutboundMessagesCoversAllFields(t *testing.T) {
	args := "{\"note\":\"x-anthropic-billing-hdr: zz\"}"
	msgs := []map[string]any{
		{"role": "system", "content": "x-anthropic-billing-hdr: zzz; hi"},
		{"role": "assistant", "content": nil, "reasoning_content": "x-anthropic-billing-hdr: r"},
		{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"function": map[string]any{"arguments": args}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-hdr: v"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:x"}},
		}},
	}
	if !SanitizeOutboundMessages(msgs) {
		t.Fatal("expected changes")
	}
	if s, _ := msgs[0]["content"].(string); strings.Contains(s, "zzz") {
		t.Fatalf("system content not sanitized: %q", s)
	}
	if s, _ := msgs[1]["reasoning_content"].(string); strings.Contains(s, ": r") {
		t.Fatalf("reasoning not sanitized: %q", s)
	}
	calls := msgs[2]["tool_calls"].([]any)
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if s, _ := fn["arguments"].(string); strings.Contains(s, "zz") {
		t.Fatalf("tool arguments not sanitized: %q", s)
	}
	parts := msgs[3]["content"].([]any)
	text := parts[0].(map[string]any)["text"].(string)
	if strings.Contains(text, ": v") {
		t.Fatalf("multimodal text part not sanitized: %q", text)
	}
	if _, ok := parts[1].(map[string]any)["image_url"]; !ok {
		t.Fatal("image part must stay untouched")
	}
}

func TestSanitizeOutboundMessagesNoopOnClean(t *testing.T) {
	msgs := []map[string]any{{"role": "user", "content": "plain"}}
	if SanitizeOutboundMessages(msgs) {
		t.Fatal("clean messages reported as changed")
	}
}

func TestSwitchesDefaultOnAndTogglable(t *testing.T) {
	if !SanitizeOutboundEnabled() {
		t.Fatal("sanitize should default to on")
	}
	SetSanitizeOutbound(false)
	if SanitizeOutboundEnabled() {
		t.Fatal("setter not applied")
	}
	SetSanitizeOutbound(true)

	if !ReasoningAsContentEnabled() {
		t.Fatal("reasoning backfill should default to on")
	}
	SetReasoningAsContent(false)
	if ReasoningAsContentEnabled() {
		t.Fatal("setter not applied")
	}
	SetReasoningAsContent(true)
}

func TestSanitizeSystemPromptStripsIdentity(t *testing.T) {
	cases := []string{
		"You are an AI agent powered by DeepSeek Harness.",
		"You are a coding agent powered by the deepseek-v4.1-flash model.",
		"You are an AI assistant built on DeepSeek Harness.",
		"You are an assistant built on the deepseek-v4.1-flash model.",
	}
	for _, in := range cases {
		if out := SanitizeSystemPrompt(in); out != "" {
			t.Errorf("身份句应整句删除: %q -> %q", in, out)
		}
	}
}

func TestSanitizeSystemPromptCaseInsensitive(t *testing.T) {
	in := "YOU ARE AN AI AGENT POWERED BY DEEPSEEK HARNESS."
	if out := SanitizeSystemPrompt(in); out != "" {
		t.Errorf("大写变体未命中: %q -> %q", in, out)
	}
}

func TestSanitizeSystemPromptKeepsFollowingText(t *testing.T) {
	in := "You are an AI agent powered by DeepSeek Harness.\nUse the read tool to inspect files.\nDo not guess."
	out := SanitizeSystemPrompt(in)
	if !strings.Contains(out, "Use the read tool to inspect files.\nDo not guess.") {
		t.Errorf("后文被改动: %q", out)
	}
	if strings.Contains(out, "DeepSeek Harness") {
		t.Errorf("指纹残留: %q", out)
	}
	if out2 := SanitizeSystemPrompt("You are an AI agent powered by DeepSeek Harness. Then answer briefly."); out2 != "Then answer briefly." {
		t.Errorf("同句后文应原样保留且不粘句: %q", out2)
	}
}

func TestSanitizeSystemPromptIdempotent(t *testing.T) {
	once := SanitizeSystemPrompt("You are an AI agent powered by DeepSeek Harness.")
	if twice := SanitizeSystemPrompt(once); twice != once {
		t.Errorf("非幂等: %q -> %q", once, twice)
	}
}

func TestSanitizeSystemPromptPlainTextNotTouched(t *testing.T) {
	for _, in := range []string{
		"You are a helpful assistant.",
		"You are a helpful AI assistant built for coding tasks",
		"The agent powered by the harness failed.",
	} {
		if out := SanitizeSystemPrompt(in); out != in {
			t.Errorf("不应改写: %q -> %q", in, out)
		}
	}
}

func TestSanitizeOutboundMessagesStripsIdentityOnlyInSystem(t *testing.T) {
	msgs := []map[string]any{
		{"role": "system", "content": "You are an AI agent powered by DeepSeek Harness. Follow the user."},
		{"role": "user", "content": "You are an AI agent powered by DeepSeek Harness."},
	}
	if !SanitizeOutboundMessages(msgs) {
		t.Fatal("system 里的身份句应被清洗")
	}
	if got := msgs[0]["content"].(string); strings.Contains(got, "DeepSeek Harness") {
		t.Errorf("system 残留: %q", got)
	}
	if got := msgs[1]["content"].(string); !strings.Contains(got, "DeepSeek Harness") {
		t.Errorf("用户消息不该被改: %q", got)
	}
}

// 线上路径级：请求体组装（chatBodyV2）之后 wire messages 里不得残留 dsh 身份句，
// 而用户消息、后文指令必须原样（这是面板/上游真实出站的那一份 body）。
func TestChatBodyV2StripsDshIdentity(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "system", Content: "You are an AI agent powered by DeepSeek Harness.\nUse the read tool first."},
		{Role: "user", Content: "你好"},
	}
	body := chatBodyV2("c0ffee", msgs, "deepseek-v4.1-flash-1017", ChatOptions{})
	wire, ok := body["messages"].([]map[string]any)
	if !ok || len(wire) != 2 {
		t.Fatalf("messages 形状异常: %#v", body["messages"])
	}
	sys, _ := wire[0]["content"].(string)
	if strings.Contains(sys, "DeepSeek Harness") || strings.Contains(sys, "You are an AI agent") {
		t.Errorf("system 身份句未清: %q", sys)
	}
	if !strings.Contains(sys, "Use the read tool first.") {
		t.Errorf("后文指令被改动: %q", sys)
	}
	if user, _ := wire[1]["content"].(string); user != "你好" {
		t.Errorf("用户消息被改动: %q", user)
	}
}
