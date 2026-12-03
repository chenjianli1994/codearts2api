package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codearts2api/internal/auth"
)

// 这些测试只碰选号的排序规则与快照加载，不涉及网络。

func newWeightTestPool(t *testing.T) *Pool {
	t.Helper()
	p, err := New(nil, Config{MaxConcurrent: 2}, filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.accounts = nil
	return p
}

func addAccount(p *Pool, name, uid string, manual float64, active int) *Account {
	a := &Account{
		Name:             name,
		UID:              uid,
		Auth:             &auth.Auth{UserID: uid, CloudDragonTok: "tok", Weight: manual},
		maxConcurrent:    2,
		activeConcurrent: active,
	}
	p.accounts = append(p.accounts, a)
	return a
}

func writeWeightsFile(t *testing.T, path string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestWeightOfMultipliesManualAndTier(t *testing.T) {
	p := newWeightTestPool(t)
	a := addAccount(p, "a", "01a2083b1111", 2, 0)
	p.SetCreditWeights(map[string]float64{"01a2083b": TierPlusMultiplier}, 1)
	if got, want := p.weightOf(a), 2*TierPlusMultiplier; got != want {
		t.Fatalf("weightOf=%v want %v", got, want)
	}
}

func TestCreditMultiplierDefaultsToOne(t *testing.T) {
	p := newWeightTestPool(t)
	if got := p.creditMultiplier("ffffffff"); got != 1 {
		t.Fatalf("没有快照时倍率应为 1，得到 %v", got)
	}
	p.SetCreditWeights(map[string]float64{"bad": 0}, 1)
	if got := p.creditMultiplier("bad"); got != 1 {
		t.Fatalf("倍率 0 应回落 1，得到 %v", got)
	}
}

func TestCreditKeyNormalises(t *testing.T) {
	if got := creditKey("01A2083B-1111"); got != "01a2083b" {
		t.Fatalf("creditKey=%q", got)
	}
	if got := creditKey("abc"); got != "abc" {
		t.Fatalf("短 uid 应原样返回，得到 %q", got)
	}
	if got := creditKey("   "); got != "" {
		t.Fatalf("空白应返回空串，得到 %q", got)
	}
}

// 同为 0 占用时，今日在赚（plus）的号应该先被选中，即使它在文件里排在后面。
func TestPickExcludingPrefersPlusTierAtSameLoad(t *testing.T) {
	p := newWeightTestPool(t)
	minus := addAccount(p, "minus", "01a2000a1111", 1, 0)
	plus := addAccount(p, "plus", "01a2000b1111", 1, 0)
	p.SetCreditWeights(map[string]float64{
		"01a2000a": TierMinusMultiplier,
		"01a2000b": TierPlusMultiplier,
	}, 1)
	if got := p.PickExcluding(nil); got != plus {
		t.Fatalf("应选 plus 档账号，得到 %v（minus=%v）", got, minus)
	}
}

// 权重能把「还有一个空槽的高权重号」排在「完全空闲的低权重号」前面 ——
// 这正是「今日在赚的号多给它活」的意思（全为 1 时两者负载相同，退回文件顺序）。
func TestPickExcludingWeightBeatsOneIdleSlot(t *testing.T) {
	p := newWeightTestPool(t)
	minusIdle := addAccount(p, "minus", "01a2000a1111", 1, 0)
	plusBusy := addAccount(p, "plus", "01a2000b1111", 1, 1)
	p.SetCreditWeights(map[string]float64{
		"01a2000a": TierMinusMultiplier,
		"01a2000b": TierPlusMultiplier,
	}, 1)
	if got := p.PickExcluding(nil); got != plusBusy {
		t.Fatalf("plus 档应压过一次空闲差，得到 %v（minus=%v）", got, minusIdle)
	}
}

// 但占用满了就是没空槽：权重再高也不能选（否则会撞华为每号 3 个并发会话的上限）。
func TestPickExcludingSkipsFullAccountEvenIfWeighted(t *testing.T) {
	p := newWeightTestPool(t)
	addAccount(p, "plus", "01a2000b1111", 10, 2)
	minusIdle := addAccount(p, "minus", "01a2000a1111", 1, 0)
	p.SetCreditWeights(map[string]float64{"01a2000b": TierPlusMultiplier}, 1)
	if got := p.PickExcluding(nil); got != minusIdle {
		t.Fatalf("占满的号不该被选中，得到 %v", got)
	}
}

// 冷却/禁用的号即便权重很高也不参与候选。
func TestPickExcludingSkipsCoolingRegardlessOfWeight(t *testing.T) {
	p := newWeightTestPool(t)
	hot := addAccount(p, "hot", "01a2000b1111", 10, 0)
	hot.coolUntil = time.Now().Add(10 * time.Minute)
	cold := addAccount(p, "cold", "01a2000a1111", 0.2, 0)
	p.SetCreditWeights(map[string]float64{"01a2000b": TierPlusMultiplier}, 1)
	if got := p.PickExcluding(nil); got != cold {
		t.Fatalf("冷却中的号不该被选中，得到 %v", got)
	}
}

// 没有快照时行为必须和加权重之前一致：同占用取文件顺序靠前的。
func TestPickExcludingWithoutSnapshotKeepsFileOrder(t *testing.T) {
	p := newWeightTestPool(t)
	first := addAccount(p, "first", "01a2000a1111", 0, 0)
	addAccount(p, "second", "01a2000b1111", 0, 0)
	if got := p.PickExcluding(nil); got != first {
		t.Fatalf("无快照时应取文件顺序靠前的，得到 %v", got)
	}
}

func TestPickExcludingHonoursTried(t *testing.T) {
	p := newWeightTestPool(t)
	addAccount(p, "a", "01a2000a1111", 1, 0)
	b := addAccount(p, "b", "01a2000b1111", 1, 0)
	if got := p.PickExcluding(map[string]bool{"a": true}); got != b {
		t.Fatalf("tried 里的号应被跳过，得到 %v", got)
	}
}

// 限流换号（PickOtherIdle）也按「占用 / 权重」挑。
func TestPickOtherIdleUsesWeight(t *testing.T) {
	p := newWeightTestPool(t)
	addAccount(p, "origin", "01a2000c1111", 1, 0)
	minus := addAccount(p, "minus", "01a2000a1111", 1, 0)
	plus := addAccount(p, "plus", "01a2000b1111", 1, 0)
	p.SetCreditWeights(map[string]float64{
		"01a2000a": TierMinusMultiplier,
		"01a2000b": TierPlusMultiplier,
	}, 1)
	if got := p.PickOtherIdle("origin"); got != plus {
		t.Fatalf("换号应挑 plus 档，得到 %v（minus=%v）", got, minus)
	}
}

func TestLoadCreditWeightsParsesAndClamps(t *testing.T) {
	p := newWeightTestPool(t)
	path := filepath.Join(t.TempDir(), "credit_weights.json")
	writeWeightsFile(t, path, map[string]any{
		"updated_at": 1764000000,
		"accounts": map[string]any{
			"01A2000A": map[string]any{"net": 13.4, "tier": "plus", "mult": 2.0},
			"01a2000b": map[string]any{"net": -3.0, "tier": "minus", "mult": 0.5},
			"01a2000c": map[string]any{"mult": 0.02}, // 低于下限 → 0.1
			"01a2000d": map[string]any{"mult": 50.0}, // 高于上限 → 10
			"01a2000e": 1.5,                          // 简写形态
			"01a2000f": map[string]any{"mult": 0},    // 非法 → 跳过（按 1）
		},
	})
	n, err := p.LoadCreditWeights(path)
	if err != nil {
		t.Fatalf("LoadCreditWeights: %v", err)
	}
	if n != 5 {
		t.Fatalf("应装入 5 条，得到 %d", n)
	}
	if got := p.CreditUpdatedAt(); got != 1764000000 {
		t.Fatalf("updated_at=%d", got)
	}
	cases := map[string]float64{
		"01a2000a": 2.0,
		"01a2000b": 0.5,
		"01a2000c": minCreditMultiplier,
		"01a2000d": maxCreditMultiplier,
		"01a2000e": 1.5,
		"01a2000f": 1.0,
	}
	for uid, want := range cases {
		if got := p.creditMultiplier(uid); got != want {
			t.Fatalf("%s 倍率=%v want %v", uid, got, want)
		}
	}
}

func TestLoadCreditWeightsMissingFileIsNotAnError(t *testing.T) {
	p := newWeightTestPool(t)
	n, err := p.LoadCreditWeights(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil || n != 0 {
		t.Fatalf("缺文件应 (0,nil)，得到 (%d,%v)", n, err)
	}
}

func TestLoadCreditWeightsBrokenFileReportsError(t *testing.T) {
	p := newWeightTestPool(t)
	path := filepath.Join(t.TempDir(), "credit_weights.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := p.LoadCreditWeights(path); err == nil {
		t.Fatalf("坏文件应报错，而不是静默清空")
	}
	// 坏文件不该把已有倍率清掉
	p.SetCreditWeights(map[string]float64{"01a2000a": 2}, 1)
	_, _ = p.LoadCreditWeights(path)
	if got := p.creditMultiplier("01a2000a"); got != 2 {
		t.Fatalf("坏文件不应影响已有倍率，得到 %v", got)
	}
}

// 监听器按 mtime+size 变化重载，文件没变不会重复解析。
func TestWatchCreditWeightsReloads(t *testing.T) {
	p := newWeightTestPool(t)
	path := filepath.Join(t.TempDir(), "credit_weights.json")
	writeWeightsFile(t, path, map[string]any{
		"updated_at": 1,
		"accounts":   map[string]any{"01a2000a": map[string]any{"mult": 2.0}},
	})
	stop := make(chan struct{})
	defer close(stop)
	p.WatchCreditWeights(path, 10*time.Millisecond, stop)

	deadline := time.Now().Add(2 * time.Second)
	for p.CreditUpdatedAt() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := p.CreditUpdatedAt(); got != 1 {
		t.Fatalf("首轮没加载，updated_at=%d", got)
	}

	writeWeightsFile(t, path, map[string]any{
		"updated_at": 2,
		"accounts":   map[string]any{"01a2000a": map[string]any{"mult": 0.5}},
	})
	deadline = time.Now().Add(2 * time.Second)
	for p.CreditUpdatedAt() != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := p.CreditUpdatedAt(); got != 2 {
		t.Fatalf("文件变化后没重载，updated_at=%d", got)
	}
	if got := p.creditMultiplier("01a2000a"); got != 0.5 {
		t.Fatalf("重载后倍率=%v want 0.5", got)
	}
}

func TestIsCreditPlusAndMinus(t *testing.T) {
	p := newWeightTestPool(t)
	p.SetCreditWeights(map[string]float64{
		"01a2000a": TierPlusMultiplier,
		"01a2000b": TierMinusMultiplier,
	}, 1)

	if !p.IsCreditPlus("01a2000a-full") || p.IsCreditMinus("01a2000a-full") {
		t.Fatalf("plus 档账号应仅判定为 IsCreditPlus=true")
	}
	if !p.IsCreditMinus("01a2000b-full") || p.IsCreditPlus("01a2000b-full") {
		t.Fatalf("minus 档账号应仅判定为 IsCreditMinus=true")
	}
	if p.IsCreditPlus("01a2000c-missing") || p.IsCreditMinus("01a2000c-missing") {
		t.Fatalf("无快照的中性账号不应判为 plus 或 minus")
	}
}
