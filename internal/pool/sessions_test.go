package pool

import "testing"

func TestSetSessionCountsIgnoresNonPositive(t *testing.T) {
	p := newWeightTestPool(t)
	p.SetSessionCounts(map[string]int{"a": 2, "b": 0, "c": -1})
	if got := p.SessionCountOf("a"); got != 2 {
		t.Fatalf("a=%d，期望 2", got)
	}
	if got := p.SessionCountOf("b"); got != 0 {
		t.Fatalf("0 应被丢掉，得到 %d", got)
	}
	if got := p.SessionCountOf("c"); got != 0 {
		t.Fatalf("-1 应被丢掉，得到 %d", got)
	}
	if got := p.SessionCountOf("missing"); got != 0 {
		t.Fatalf("没记录的号应为 0，得到 %d", got)
	}
}

// 没有喂过计数时必须一律视为「未满」：面板没接上（或 handler 还没绑过会话）时，
// 不能把整个池子判成满槽导致一个号都挑不出来。
func TestSessionsFreeDefaultsToTrueWithoutCounts(t *testing.T) {
	p := newWeightTestPool(t)
	if !p.SessionsFree("a") {
		t.Fatal("没有计数时应视为未满")
	}
	p.SetSessionCounts(map[string]int{"a": defaultMaxSessions - 1})
	if !p.SessionsFree("a") {
		t.Fatalf("%d 个会话还没到上限", defaultMaxSessions-1)
	}
	p.SetSessionCounts(map[string]int{"a": defaultMaxSessions})
	if p.SessionsFree("a") {
		t.Fatalf("%d 个会话就是华为的硬上限，应算满", defaultMaxSessions)
	}
	p.SetSessionCounts(nil)
	if !p.SessionsFree("a") {
		t.Fatal("清空计数后应恢复可选中")
	}
}

func TestSetMaxSessionsIgnoresNonPositive(t *testing.T) {
	p := newWeightTestPool(t)
	p.SetSessionCounts(map[string]int{"a": defaultMaxSessions})
	p.SetMaxSessions(0)
	if p.SessionsFree("a") {
		t.Fatal("上限回落成 3，3 个会话应算满")
	}
	p.SetMaxSessions(defaultMaxSessions + 1)
	if !p.SessionsFree("a") {
		t.Fatal("上限放到 4 后应算未满")
	}
}

// 会话槽没满的号要压过「本地更闲但会话槽已满」的号 —— 后者选中的代价是
// 上游 400 加一次换号（实测首字 p50 从 2.2s 涨到 50s）。
func TestPickExcludingPrefersFreeSessionSlot(t *testing.T) {
	p := newWeightTestPool(t)
	full := addAccount(p, "full", "01a2000a1111", 1, 0)
	free := addAccount(p, "free", "01a2000b1111", 1, 1)
	p.SetSessionCounts(map[string]int{"full": defaultMaxSessions})
	if got := p.PickExcluding(nil); got != free {
		t.Fatalf("应选会话槽没满的号，得到 %v（full=%v）", got, full)
	}
}

// 全都满槽时退回原来的比较口径（负载小、释放早），仍然要有号可用。
func TestPickExcludingFallsBackWhenEverySlotIsFull(t *testing.T) {
	p := newWeightTestPool(t)
	first := addAccount(p, "a", "01a2000a1111", 1, 0)
	addAccount(p, "b", "01a2000b1111", 1, 1)
	p.SetSessionCounts(map[string]int{"a": defaultMaxSessions, "b": defaultMaxSessions})
	if got := p.PickExcluding(nil); got != first {
		t.Fatalf("全满时应按负载回落，得到 %v（期望 %v）", got, first)
	}
}

// 换号同理：别换到一个同样满槽的号上，那只是换个地方排队。
func TestPickOtherIdlePrefersFreeSessionSlot(t *testing.T) {
	p := newWeightTestPool(t)
	addAccount(p, "cur", "01a2000a1111", 1, 0)
	busy := addAccount(p, "busy", "01a2000b1111", 1, 0)
	spare := addAccount(p, "spare", "01a2000c1111", 1, 1)
	p.SetSessionCounts(map[string]int{"busy": defaultMaxSessions})
	if got := p.PickOtherIdle("cur"); got != spare {
		t.Fatalf("换号应优先会话槽没满的号，得到 %v（busy=%v）", got, busy)
	}
}

// 会话占用表本身不能盖过「排除列表」：试过的号再闲也不能再选。
func TestPickExcludingStillHonoursTried(t *testing.T) {
	p := newWeightTestPool(t)
	triedAcct := addAccount(p, "tried", "01a2000a1111", 1, 0)
	other := addAccount(p, "other", "01a2000b1111", 1, 1)
	p.SetSessionCounts(map[string]int{"other": defaultMaxSessions})
	if got := p.PickExcluding(map[string]bool{"tried": true}); got != other {
		t.Fatalf("tried 应被排除，得到 %v（tried=%v）", got, triedAcct)
	}
}
