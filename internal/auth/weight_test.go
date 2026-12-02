package auth

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// 权重是面板写的、上游只读的字段：非法值一律按 1（未设置）处理，
// 上限 100。测试盯的是「脏值不会把流量压到 0 或独占」。
func TestPickWeightSanitizes(t *testing.T) {
	cases := []struct {
		name string
		in   float64
		want float64
	}{
		{"unset", 0, 1},
		{"negative", -3, 1},
		{"normal", 2.5, 2.5},
		{"half", 0.5, 0.5},
		{"nan", math.NaN(), 1},
		{"inf", math.Inf(1), 1},
		{"over-max", 500, 100},
	}
	for _, c := range cases {
		a := &Auth{Weight: c.in}
		if got := a.PickWeight(); got != c.want {
			t.Fatalf("%s: PickWeight()=%v want %v", c.name, got, c.want)
		}
	}
}

func TestPickWeightNilAuth(t *testing.T) {
	var a *Auth
	if got := a.PickWeight(); got != 1 {
		t.Fatalf("nil auth PickWeight()=%v want 1", got)
	}
}

// 关键回归：Save 是整结构体 Marshal，结构体里没有 weight 字段时，上游刷新
// token 会把面板设的权重丢掉（这就是之前权重「设了没用」的一半原因）。
func TestSaveRoundTripsWeight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codearts-01a2083b1111.json")
	a := &Auth{UserID: "01a2083b1111", CloudDragonTok: "tok", Weight: 2.5, path: path}
	if err := a.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if v, ok := m["weight"]; !ok || v != 2.5 {
		t.Fatalf("weight 没有被写回：%v", m["weight"])
	}
	var back Auth
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("Unmarshal back: %v", err)
	}
	if got := back.PickWeight(); got != 2.5 {
		t.Fatalf("读回后 PickWeight()=%v want 2.5", got)
	}
}

// 没设过权重的号（面板里 weight=0 = 清除）不写这个键，保持文件干净。
func TestSaveOmitsUnsetWeight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codearts-01a2083b2222.json")
	a := &Auth{UserID: "01a2083b2222", CloudDragonTok: "tok", path: path}
	if err := a.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, _ := os.ReadFile(path)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := m["weight"]; ok {
		t.Fatalf("未设置权重时不该写 weight 键：%v", m["weight"])
	}
}
