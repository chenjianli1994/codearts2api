package pool

// 华为侧「一个账号最多 3 个并发会话」（TM.00001041：「并发会话数已达上限(3个)，
// 请关闭部分会话后重试。」）。会话按 chat_id 记，请求跑完了也照样占着 ——
// 实测释放要 15–60s，`internal/pool/pool.go` 里那条「华为侧会话释放要 ~60s」
// 的注释也是同一个观察。
//
// 池子的 activeConcurrent 只数得到「在途请求」，看不见这条上限：本地明明有空槽，
// 上游却回 400。更糟的是 400 会触发换号，而换号会在新账号上再开一个会话 ——
// 越换越满、越满越换（实测 10 分钟 13 次换号、83 条 TM.00001041，首字 p50 50s）。
//
// 所以选号要知道「每个号还绑着几个会话」。计数只有 handler 看得见（convAcct 在
// 那边），由它每次选号前喂进来；池子不反向依赖 server 包。
const defaultMaxSessions = 3

// SetMaxSessions 覆盖每账号会话上限。只给测试用；生产就是华为的硬上限 3。
func (p *Pool) SetMaxSessions(n int) {
	p.sessMu.Lock()
	defer p.sessMu.Unlock()
	if n <= 0 {
		n = defaultMaxSessions
	}
	p.maxSessions = n
}

// SetSessionCounts 更新「每账号当前绑定的会话数」。
//
// 传空 map 等于清空（全部视为未满）：handler 那边没有会话表时不该把所有号都
// 判成满槽。负数和 0 直接丢掉，避免调用方拿 -1 表示「未知」时把号锁死。
func (p *Pool) SetSessionCounts(counts map[string]int) {
	p.sessMu.Lock()
	defer p.sessMu.Unlock()
	if p.maxSessions <= 0 {
		p.maxSessions = defaultMaxSessions
	}
	if len(counts) == 0 {
		p.sessCount = nil
		return
	}
	next := make(map[string]int, len(counts))
	for name, n := range counts {
		if n > 0 {
			next[name] = n
		}
	}
	p.sessCount = next
}

// SessionCountOf 返回账号当前绑定的会话数（没有记录就是 0）。
func (p *Pool) SessionCountOf(name string) int {
	p.sessMu.RLock()
	defer p.sessMu.RUnlock()
	return p.sessCount[name]
}

// SessionsFree 报告账号是否还有会话槽位可用。
//
// 没有喂过计数时恒为 true：宁可退回「按本地并发挑」，也不要因为面板没接上就
// 一个号都挑不出来。
func (p *Pool) SessionsFree(name string) bool {
	p.sessMu.RLock()
	defer p.sessMu.RUnlock()
	limit := p.maxSessions
	if limit <= 0 {
		limit = defaultMaxSessions
	}
	return p.sessCount[name] < limit
}

// sessionsFree 是 SessionsFree 的内部别名，Pick 里避免每行都写导出名。
func (p *Pool) sessionsFree(name string) bool { return p.SessionsFree(name) }
