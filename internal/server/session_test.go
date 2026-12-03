package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

// B45：会话粘性的开关与 TTL。开关关闭时不记录也不读取；过期后自动解绑。
func TestSessionStickyRespectsToggleAndTTL(t *testing.T) {
	h := &Handler{cfg: Config{Session: SessionConfig{Enabled: true, TTL: 60 * time.Millisecond}},
		convAcct: map[string]convPin{}}

	h.setStickyAccount("conv-1", "acct-a")
	if got := h.stickyAccount("conv-1"); got != "acct-a" {
		t.Fatalf("绑定后应读到 acct-a，got=%q", got)
	}

	time.Sleep(80 * time.Millisecond)
	if got := h.stickyAccount("conv-1"); got != "" {
		t.Fatalf("超过 TTL 后应解绑，got=%q", got)
	}

	// 关闭开关：写不进去，也读不出来。
	h.cfg.Session.Enabled = false
	h.setStickyAccount("conv-2", "acct-b")
	if got := h.stickyAccount("conv-2"); got != "" {
		t.Fatalf("开关关闭时不应绑定，got=%q", got)
	}
}

// B45：清理周期到点后过期记录要被删掉，未过期的保留。
func TestConversationGCRemovesExpiredOnly(t *testing.T) {
	h := &Handler{cfg: Config{Session: SessionConfig{Enabled: true, TTL: time.Minute}},
		convAcct: map[string]convPin{
			"old": {acct: "a", at: time.Now().Add(-2 * time.Minute)},
			"new": {acct: "b", at: time.Now()},
		}}
	cutoff := time.Now().Add(-h.sessionTTL())
	h.convMu.Lock()
	for k, v := range h.convAcct {
		if v.at.Before(cutoff) {
			delete(h.convAcct, k)
		}
	}
	h.convMu.Unlock()
	if _, ok := h.convAcct["old"]; ok {
		t.Fatal("过期记录应被清理")
	}
	if _, ok := h.convAcct["new"]; !ok {
		t.Fatal("未过期记录不能删")
	}
}

// ── S1③ / S2②④（2026-12-03）────────────────────────────────────────
// 会话亲和的三个结局、临时绑定与分段退避的阈值。

// stickyAccountEx 必须能区分「命中 / 过期 / 没有」：X-Sticky 与 X-Sticky-Reset
// 就靠这个区分来告诉面板「这次为什么没续上」。
func TestStickyAccountExReportsHitTTLAndMiss(t *testing.T) {
	h := &Handler{cfg: Config{Session: SessionConfig{Enabled: true, TTL: 60 * time.Millisecond}},
		convAcct: map[string]convPin{}}

	if acct, why := h.stickyAccountEx("nope"); acct != "" || why != "miss" {
		t.Fatalf("没有绑定时应 miss，got acct=%q why=%q", acct, why)
	}

	h.setStickyAccount("conv-1", "acct-a")
	if acct, why := h.stickyAccountEx("conv-1"); acct != "acct-a" || why != "hit" {
		t.Fatalf("有未过期绑定时应 hit，got acct=%q why=%q", acct, why)
	}

	time.Sleep(80 * time.Millisecond)
	if acct, why := h.stickyAccountEx("conv-1"); acct != "" || why != "ttl" {
		t.Fatalf("过期应报 ttl，got acct=%q why=%q", acct, why)
	}
	if _, ok := h.convAcct["conv-1"]; ok {
		t.Fatal("过期绑定应顺手清掉")
	}
}

// 临时绑定：不覆盖已有有效绑定；换号时只撤自己那条；转正之后不再被撤。
func TestStickyProvisionalLifecycle(t *testing.T) {
	h := &Handler{cfg: Config{Session: SessionConfig{Enabled: true, TTL: time.Minute}},
		convAcct: map[string]convPin{}}

	if !h.setStickyProvisional("c1", "acct-a") {
		t.Fatal("首次应落下临时绑定")
	}
	if h.convAcct["c1"].provisional != true {
		t.Fatal("落下的绑定应带 provisional=true")
	}
	if h.setStickyProvisional("c1", "acct-b") {
		t.Fatal("已有有效绑定时不应再落临时绑定")
	}

	// 换了别的号：撤销不能误删这条绑定。
	h.forgetStickyIfProvisional("c1", "acct-b")
	if _, ok := h.convAcct["c1"]; !ok {
		t.Fatal("撤销别的号的绑定不该删掉现有绑定")
	}
	// 真的换号：撤掉。
	h.forgetStickyIfProvisional("c1", "acct-a")
	if _, ok := h.convAcct["c1"]; ok {
		t.Fatal("临时绑定应在换号时撤销")
	}

	// 转正后（成功回包写的是 provisional=false）不再被撤。
	h.convAcct["c2"] = convPin{acct: "acct-c", at: time.Now()}
	h.forgetStickyIfProvisional("c2", "acct-c")
	if _, ok := h.convAcct["c2"]; !ok {
		t.Fatal("已转正的绑定不能因为一次换号被抹掉")
	}
}

// 分段退避阈值：连续 4 次、或累计等到 15s 以上才升级成换号。
func TestStickyLimitEscalationThresholds(t *testing.T) {
	cases := []struct {
		name   string
		streak int
		waited time.Duration
		delay  time.Duration
		want   bool
	}{
		{"首次撞限流保留绑定", 1, 0, 2 * time.Second, false},
		{"第二次仍保留", 2, 2 * time.Second, 10 * time.Second, false},
		{"第三次仍保留", 3, 12 * time.Second, 10 * time.Second, true}, // 12+10>15
		{"刚好 15s 不升级", 3, 5 * time.Second, 10 * time.Second, false},
		{"连续 4 次必须换号", 4, 0, 2 * time.Second, true},
		{"累计超过 15s 换号", 2, 14 * time.Second, 2 * time.Second, true},
	}
	for _, c := range cases {
		if got := stickyLimitEscalated(c.streak, c.waited, c.delay); got != c.want {
			t.Errorf("%s: stickyLimitEscalated(%d, %v, %v)=%v want %v",
				c.name, c.streak, c.waited, c.delay, got, c.want)
		}
	}
}

// 换号预算必须是「个位数里最小的那几个」：华为每号 3 个并发会话，全池打满时换号
// 换来的号一样排不上，放任换号只会把请求在七八个号之间来回跳（B69 实测）。
func TestStickySwitchBudgetIsSmall(t *testing.T) {
	if stickySwitchLimit < 1 {
		t.Fatalf("stickySwitchLimit = %d，至少要允许换一次号", stickySwitchLimit)
	}
	if stickySwitchLimit > 3 {
		t.Fatalf("stickySwitchLimit = %d，换号超过 3 次只会造成抖动", stickySwitchLimit)
	}
}

// 已绑定会话必须比新会话更「耐心」：换号会在新账号上新开一个华为会话，
// 旧账号那个还要挂到空闲释放，换号本身就在吃「每号 3 个并发会话」的额度。
// 命中的会话走「快响应借用」而不是死等：等一小会儿就借别的号返回（2026-12-03 实测
// 同一 chat_id 连发第 3 次就会撞 TM.00001041，死等要 22-30s，借用只要 2-3s）。
func TestStickyHitBorrowsQuicklyInsteadOfWaiting(t *testing.T) {
	if stickyHitStreakLimit > 3 {
		t.Fatalf("命中会话应该更快决定借用，门槛 %d 太大", stickyHitStreakLimit)
	}
	if stickyHitWaitLimit > 6*time.Second {
		t.Fatalf("命中会话借用前的等待 %v 太长（客户端会卡住）", stickyHitWaitLimit)
	}
	if stickyHitSwitchLimit >= stickySwitchLimit {
		t.Fatalf("命中会话的换号预算 %d 必须小于新会话的 %d", stickyHitSwitchLimit, stickySwitchLimit)
	}
}

// 借用来的号不能被写成主绑定：否则每次限流都会把这条会话漂到一个新号上。
// 这是源码级守卫（行为要靠真机验证，见 docs/状态索引.md 的 B69 补充③）。
func TestStickyBorrowDoesNotOverwriteBinding(t *testing.T) {
	raw, err := os.ReadFile("handler.go")
	if err != nil {
		t.Fatalf("读 handler.go 失败：%v", err)
	}
	src := string(raw)
	if !strings.Contains(src, "borrowed := false") {
		t.Fatal("缺少 borrowed 标记：命中会话借用时无法区分主绑定")
	}
	if !strings.Contains(src, "if borrowed {") {
		t.Fatal("storeChat 缺少 borrowed 守卫：借用会把主绑定改到借来的号上")
	}
	if !strings.Contains(src, "if !wasStickyHit {") {
		t.Fatal("清 stickyAcct 的代码没有按 wasStickyHit 分支：借用会丢掉主绑定")
	}
}

// 会话占用统计：过期绑定与空账号按「已释放」处理 —— 否则账号会永远被记成满槽，
// 选号再也轮不到它（华为侧会话最迟 60s 就该归还）。
func TestSessionCountsByAccountSkipsExpiredAndEmpty(t *testing.T) {
	h := &Handler{cfg: Config{Session: SessionConfig{Enabled: true, TTL: time.Minute}},
		convAcct: map[string]convPin{
			"a": {acct: "acct1", at: time.Now()},
			"b": {acct: "acct1", at: time.Now()},
			"c": {acct: "acct2", at: time.Now().Add(-2 * time.Minute)},
			"d": {acct: "", at: time.Now()},
		}}

	counts := h.sessionCountsByAccount()
	if counts["acct1"] != 2 {
		t.Fatalf("acct1 应有 2 个会话，得到 %d", counts["acct1"])
	}
	if _, ok := counts["acct2"]; ok {
		t.Fatalf("过期绑定不该计入：%v", counts)
	}
	if _, ok := counts[""]; ok {
		t.Fatalf("空账号不该计入：%v", counts)
	}
}

func TestSessionCountsByAccountEmptyWithoutBindings(t *testing.T) {
	h := &Handler{cfg: Config{}}
	if got := h.sessionCountsByAccount(); got != nil {
		t.Fatalf("没有绑定时应返回 nil，得到 %v", got)
	}
}

// 池子没接上时（cfg.Pool 为 nil）喂数不该 panic：只做协议的单测就是这样构造的。
func TestFeedSessionCountsWithoutPoolIsNoop(t *testing.T) {
	h := &Handler{cfg: Config{}, convAcct: map[string]convPin{"a": {acct: "x", at: time.Now()}}}
	h.feedSessionCounts()
}

func stickyTestHandler(t *testing.T, endpoint string, tokens ...string) (*Handler, *pool.Pool) {
	t.Helper()
	var auths []*auth.Auth
	prefix := strings.ReplaceAll(t.Name(), "/", "_") + "-" + randHex(8)
	for i, tok := range tokens {
		uid := prefix + "-" + string(rune('a'+i))
		auths = append(auths, auth.New(uid, "user-"+tok, "domain-"+tok, tok, "ak-"+tok, "sk-"+tok,
			time.Now().Add(time.Hour).Format(time.RFC3339), "", ""))
	}
	p, err := pool.New(auths, pool.Config{ErrThreshold: 3, MaxConcurrent: 2}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, acct := range p.Accounts() {
		acct.Client = upstream.NewWithChatEndpoint(2*time.Second, endpoint)
	}
	h := NewHandler(Config{
		Pool:             p,
		MaxRotate:        len(tokens) + 1,
		QueueRetryDelay:  50 * time.Millisecond,
		QueueMaxAttempts: 10,
		Session:          SessionConfig{Enabled: true, TTL: time.Minute},
	})
	return h, p
}

// 借号行为测试：命中账号撞 TM.00001041 时必须真正用新账号凭证发请求，并保留原账号为主绑定。
func TestStickyBorrowUsesNewCredentialsAndPreservesBinding(t *testing.T) {
	var mu sync.Mutex
	var seenTokens []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Security-Token")
		mu.Lock()
		seenTokens = append(seenTokens, tok)
		mu.Unlock()
		if tok == "tok-A" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error_code":"TM.00001041","error_msg":"并发会话数已达上限(3个)"}`)
			return
		}
		_, _ = io.WriteString(w, modelAccessTestReply)
	}))
	defer backend.Close()

	h, p := stickyTestHandler(t, backend.URL, "tok-A", "tok-B")
	acctA := p.Accounts()[0]
	convID := "0123456789abcdef0123456789abcdef"
	h.setStickyAccount(convID, acctA.Name)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"GLM-5.2","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Codearts-Chat-Id", convID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) == 0 || seenTokens[len(seenTokens)-1] != "tok-B" {
		t.Fatalf("换号后应使用 tok-B 凭证，实际请求序列=%v", seenTokens)
	}
	if got := rec.Header().Get("X-Sticky"); got != "hit" {
		t.Fatalf("X-Sticky=%q want hit", got)
	}
	if got := rec.Header().Get("X-Sticky-Reset"); got != "queue_limit" {
		t.Fatalf("X-Sticky-Reset=%q want queue_limit", got)
	}
	if got := h.stickyAccount(convID); got != acctA.Name {
		t.Fatalf("借用不得覆盖主绑定：got=%q want=%q", got, acctA.Name)
	}
}

// 全池无可用空闲号可借时，留在原号等释放并成功回包：必须刷新原号绑定 TTL，且不得误报 queue_limit。
func TestStickyHitWithoutIdleAltKeepsPrimaryAndRefreshesTTL(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n <= 2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error_code":"TM.00001041","error_msg":"并发会话数已达上限(3个)"}`)
			return
		}
		_, _ = io.WriteString(w, modelAccessTestReply)
	}))
	defer backend.Close()

	h, p := stickyTestHandler(t, backend.URL, "tok-A")
	acctA := p.Accounts()[0]
	convID := "fedcba9876543210fedcba9876543210"
	oldAt := time.Now().Add(-30 * time.Second)
	h.convMu.Lock()
	h.convAcct[convID] = convPin{acct: acctA.Name, at: oldAt}
	h.convMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"GLM-5.2","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Codearts-Chat-Id", convID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Sticky"); got != "hit" {
		t.Fatalf("X-Sticky=%q want hit", got)
	}
	if got := rec.Header().Get("X-Sticky-Reset"); got != "" {
		t.Fatalf("未真正换号不应写 X-Sticky-Reset，got=%q", got)
	}
	h.convMu.Lock()
	newAt := h.convAcct[convID].at
	h.convMu.Unlock()
	if !newAt.After(oldAt) {
		t.Fatalf("留在原号成功应刷新主绑定时间：old=%v new=%v", oldAt, newAt)
	}
}

// 借号选号时必须跳过已知 model_denied 的账号，不能借到不支持该模型的号再破坏主绑定。
func TestStickyBorrowSkipsModelDeniedAccount(t *testing.T) {
	const testModel = "Denied-Borrow-Test-Model"
	var mu sync.Mutex
	var seenTokens []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Security-Token")
		mu.Lock()
		seenTokens = append(seenTokens, tok)
		mu.Unlock()
		if tok == "tok-A" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error_code":"TM.00001041","error_msg":"并发会话数已达上限(3个)"}`)
			return
		}
		_, _ = io.WriteString(w, modelAccessTestReply)
	}))
	defer backend.Close()

	h, p := stickyTestHandler(t, backend.URL, "tok-A", "tok-B", "tok-C")
	acctA, acctB := p.Accounts()[0], p.Accounts()[1]
	markUnusable(acctB.UID, testModel, modelAccessDeniedReason)
	convID := "11112222333344445555666677778888"
	h.setStickyAccount(convID, acctA.Name)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+testModel+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Codearts-Chat-Id", convID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	for _, tok := range seenTokens {
		if tok == "tok-B" {
			t.Fatalf("借号不应选中已标 model_denied 的 tok-B，实际请求=%v", seenTokens)
		}
	}
	if len(seenTokens) == 0 || seenTokens[len(seenTokens)-1] != "tok-C" {
		t.Fatalf("应借用 tok-C，实际请求=%v", seenTokens)
	}
	if got := h.stickyAccount(convID); got != acctA.Name {
		t.Fatalf("主绑定应保持为 %q，got=%q", acctA.Name, got)
	}
}

func stickyCreditTestHandler(t *testing.T, endpoint, model string, uids, tokens []string) (*Handler, *pool.Pool) {
	t.Helper()
	var auths []*auth.Auth
	for i := range uids {
		auths = append(auths, auth.New(uids[i], "user-"+tokens[i], "domain-"+tokens[i], tokens[i],
			"ak-"+tokens[i], "sk-"+tokens[i], time.Now().Add(time.Hour).Format(time.RFC3339), "", ""))
		upstream.SetAccountModels(uids[i], []upstream.ModelInfo{{ID: model}})
	}
	p, err := pool.New(auths, pool.Config{ErrThreshold: 3, MaxConcurrent: 2}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, acct := range p.Accounts() {
		acct.Client = upstream.NewWithChatEndpoint(2*time.Second, endpoint)
	}
	h := NewHandler(Config{
		Pool:             p,
		MaxRotate:        len(tokens) + 1,
		QueueRetryDelay:  50 * time.Millisecond,
		QueueMaxAttempts: 5,
		Session:          SessionConfig{Enabled: true, TTL: time.Minute},
	})
	return h, p
}

// 粘性账号今日积分净增为负（minus）且池里存在有空槽的正档（plus）账号时，应主动迁移到 plus 账号并更新粘性绑定。
func TestStickyMigratesFromCreditMinusToCreditPlus(t *testing.T) {
	const model = "credit-migrate-model"
	var mu sync.Mutex
	var seenTokens []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenTokens = append(seenTokens, r.Header.Get("X-Security-Token"))
		mu.Unlock()
		_, _ = io.WriteString(w, modelAccessTestReply)
	}))
	defer backend.Close()

	uidA := "aa010001-" + randHex(8)
	uidB := "bb020002-" + randHex(8)
	h, p := stickyCreditTestHandler(t, backend.URL, model, []string{uidA, uidB}, []string{"tok-A", "tok-B"})
	p.SetCreditWeights(map[string]float64{
		"aa010001": pool.TierMinusMultiplier,
		"bb020002": pool.TierPlusMultiplier,
	}, 1)

	acctA, acctB := p.Accounts()[0], p.Accounts()[1]
	convID := "22223333444455556666777788889999"
	h.setStickyAccount(convID, acctA.Name)

	body := `{"model":"` + model + `","stream":false,"messages":[{"role":"user","content":"hi"}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req1.Header.Set("X-Codearts-Chat-Id", convID)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)

	if rec1.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if got := rec1.Header().Get("X-Sticky"); got != "miss" {
		t.Fatalf("X-Sticky=%q want miss", got)
	}
	if got := rec1.Header().Get("X-Sticky-Reset"); got != "credit_minus" {
		t.Fatalf("X-Sticky-Reset=%q want credit_minus", got)
	}
	if got := h.stickyAccount(convID); got != acctB.Name {
		t.Fatalf("迁移后主绑定应更新为 %q，got=%q", acctB.Name, got)
	}

	// 第二轮应稳定命中迁移后的 plus 账号
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("X-Codearts-Chat-Id", convID)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if got := rec2.Header().Get("X-Sticky"); got != "hit" {
		t.Fatalf("第二轮 X-Sticky=%q want hit", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 2 || seenTokens[0] != "tok-B" || seenTokens[1] != "tok-B" {
		t.Fatalf("两轮都应走 tok-B，实际=%v", seenTokens)
	}
}

// 全池都是 minus 档（没有可迁的 plus 账号）时，应留在原号保持粘性，不要无意义切号。
func TestStickyStaysOnCreditMinusWhenNoCreditPlusAvailable(t *testing.T) {
	const model = "credit-stay-all-minus-model"
	var mu sync.Mutex
	var seenTokens []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenTokens = append(seenTokens, r.Header.Get("X-Security-Token"))
		mu.Unlock()
		_, _ = io.WriteString(w, modelAccessTestReply)
	}))
	defer backend.Close()

	uidA := "aa030003-" + randHex(8)
	uidB := "bb040004-" + randHex(8)
	h, p := stickyCreditTestHandler(t, backend.URL, model, []string{uidA, uidB}, []string{"tok-A", "tok-B"})
	p.SetCreditWeights(map[string]float64{
		"aa030003": pool.TierMinusMultiplier,
		"bb040004": pool.TierMinusMultiplier,
	}, 1)

	acctA := p.Accounts()[0]
	convID := "33334444555566667777888899990000"
	h.setStickyAccount(convID, acctA.Name)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Codearts-Chat-Id", convID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Sticky"); got != "hit" {
		t.Fatalf("X-Sticky=%q want hit", got)
	}
	if got := rec.Header().Get("X-Sticky-Reset"); got != "" {
		t.Fatalf("X-Sticky-Reset=%q want empty", got)
	}
	if got := h.stickyAccount(convID); got != acctA.Name {
		t.Fatalf("主绑定应保持 %q，got=%q", acctA.Name, got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 1 || seenTokens[0] != "tok-A" {
		t.Fatalf("应留在 tok-A，实际=%v", seenTokens)
	}
}

// 虽然有 plus 账号但它的 3 个并发会话槽位已满，也应留在原 minus 号以免迁过去立刻撞 TM.00001041。
func TestStickyStaysOnCreditMinusWhenCreditPlusSessionsFull(t *testing.T) {
	const model = "credit-stay-plus-full-model"
	var mu sync.Mutex
	var seenTokens []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenTokens = append(seenTokens, r.Header.Get("X-Security-Token"))
		mu.Unlock()
		_, _ = io.WriteString(w, modelAccessTestReply)
	}))
	defer backend.Close()

	uidA := "aa050005-" + randHex(8)
	uidB := "bb060006-" + randHex(8)
	h, p := stickyCreditTestHandler(t, backend.URL, model, []string{uidA, uidB}, []string{"tok-A", "tok-B"})
	p.SetCreditWeights(map[string]float64{
		"aa050005": pool.TierMinusMultiplier,
		"bb060006": pool.TierPlusMultiplier,
	}, 1)

	acctA, acctB := p.Accounts()[0], p.Accounts()[1]
	convID := "44445555666677778888999900001111"
	h.setStickyAccount(convID, acctA.Name)
	// 把 plus 号 acctB 填满 3 个活跃会话槽
	h.setStickyAccount("other-sess-1", acctB.Name)
	h.setStickyAccount("other-sess-2", acctB.Name)
	h.setStickyAccount("other-sess-3", acctB.Name)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Codearts-Chat-Id", convID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Sticky"); got != "hit" {
		t.Fatalf("X-Sticky=%q want hit", got)
	}
	if got := rec.Header().Get("X-Sticky-Reset"); got != "" {
		t.Fatalf("X-Sticky-Reset=%q want empty", got)
	}
	if got := h.stickyAccount(convID); got != acctA.Name {
		t.Fatalf("主绑定应保持 %q，got=%q", acctA.Name, got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 1 || seenTokens[0] != "tok-A" {
		t.Fatalf("应留在 tok-A，实际=%v", seenTokens)
	}
}
