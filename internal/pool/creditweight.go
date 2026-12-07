package pool

// 权重选号：上游自己不算积分，只消费面板算好的「今日积分档」快照。
//
// 为什么权重由面板算：判断「今天这个号在赚还是在亏」需要华为账单
// （statistics/plugin 的累计已用积分）与签到流水，这两样只有面板在采。
// 上游只看结果，不碰华为的账单接口 —— 否则同一条账单会被两个进程各查一次，
// 而且上游不该知道积分这套业务。
//
// 两档，不连续：面板那边净增的采样有噪声（消耗按账单差分、收入取
// max(观测上涨, 签到所得)），连续值会把噪声放大成流量抖动；两档足够表达
// 「今天能用 / 今天在亏」，也便于在日志里解释一次选号。

import (
	"encoding/json"
	"log"
	"os"
	"strings"
	"time"
)

const (
	// TierPlusMultiplier 今日净增 > 0：这个号今天赚到了积分，多给它活。
	TierPlusMultiplier = 2.0
	// TierMinusMultiplier 今日净增 <= 0：今天只出不进，少给它活。
	TierMinusMultiplier = 0.5

	// 倍率上下限：文件是外部写入的，脏值不许把权重压到 0（等于永久雪藏）
	// 或抬到无穷（等于独占全池）。
	minCreditMultiplier = 0.1
	maxCreditMultiplier = 10.0
	creditWeightDefault = 1.0
)

// creditWeightsFile 是面板写、上游只读的快照格式：
//
//	{"updated_at": 1764..., "tier": {"plus": 2, "minus": 0.5},
//	 "accounts": {"01a2083b": {"net": 13.48, "tier": "plus", "mult": 2}}}
//
// accounts 的键是 **uid 前 8 位小写** —— 与面板账号列表用的是同一个键。
type creditWeightsFile struct {
	UpdatedAt int64                      `json:"updated_at"`
	Accounts  map[string]json.RawMessage `json:"accounts"`
}

// creditTierValue 单个账号的档位明细（面板也写 net/tier，便于事后对账；
// 上游只用 mult）。
type creditTierValue struct {
	Net  float64 `json:"net"`
	Tier string  `json:"tier"`
	Mult float64 `json:"mult"`
}

// SetCreditWeights 用面板算好的倍率整张替换（uid8 → 倍率）。
func (p *Pool) SetCreditWeights(byUID map[string]float64, at int64) {
	p.creditMu.Lock()
	p.creditByUID = byUID
	p.creditUpdatedAt = at
	p.creditMu.Unlock()
}

// CreditUpdatedAt 返回最后一次装进去的快照时间（面板写文件时的时间戳）。
func (p *Pool) CreditUpdatedAt() int64 {
	p.creditMu.RLock()
	defer p.creditMu.RUnlock()
	return p.creditUpdatedAt
}

// creditMultiplier 返回该账号的今日积分倍率；没有记录（面板还没算过、
// 或这个号不在快照里）按 1 处理 —— 与「没有这个功能」时的行为一致。
func (p *Pool) creditMultiplier(uid string) float64 {
	key := creditKey(uid)
	if key == "" {
		return creditWeightDefault
	}
	p.creditMu.RLock()
	v, ok := p.creditByUID[key]
	p.creditMu.RUnlock()
	if !ok || v <= 0 {
		return creditWeightDefault
	}
	if v < minCreditMultiplier {
		return minCreditMultiplier
	}
	if v > maxCreditMultiplier {
		return maxCreditMultiplier
	}
	return v
}

// weightOf 选号权重 = 手写权重 × 今日积分倍率。
func (p *Pool) weightOf(a *Account) float64 {
	if a == nil {
		return creditWeightDefault
	}
	w := creditWeightDefault
	if a.Auth != nil {
		w = a.Auth.PickWeight()
	}
	return w * p.creditMultiplier(a.UID)
}

// IsCreditMinus 报告该账号今日积分是否为负档（倍率 < 1.0）。
//
// 分界线由**面板**定义（`server/services/weightfeed.py` 的 TIER_THRESHOLD = 5 分，
// 一起写进快照的 `plus_from` 字段）：今日净增不足 5 分即写 `mult: 0.5`，
// 于是这里按倍率判就等价于「净增 < 5」。上游不重复算那条线，避免两处阈值漂移。
// 没有快照时按中性（1.0）处理，返回 false。
func (p *Pool) IsCreditMinus(uid string) bool {
	return p.creditMultiplier(uid) < creditWeightDefault
}

// IsCreditPlus 报告该账号今日积分是否为正档（倍率 > 1.0，即今日净增 >= 5 分）。
//
// 与 IsCreditMinus 同一条分界线（面板侧 TIER_THRESHOLD），用于挑「粘性会话
// 可以迁过去」的替代号：只有正档号才值得把会话从负档号上搬过去。
// 没有快照时按中性（1.0）处理，返回 false。
func (p *Pool) IsCreditPlus(uid string) bool {
	return p.creditMultiplier(uid) > creditWeightDefault
}

// creditKey 账号 uid → 快照键（前 8 位小写）。与面板 `uid[:8]` 同一口径；
// 少了这次归一化，大小写或长度不同的 uid 会永远取不到倍率。
func creditKey(uid string) string {
	uid = strings.ToLower(strings.TrimSpace(uid))
	if len(uid) < 8 {
		return uid
	}
	return uid[:8]
}

// LoadCreditWeights 读一次快照文件并把倍率装进池里；返回装进去的条数。
// 文件不存在不算错（返回 0、nil）：面板没跑或还没算过就是「没有倍率」。
func (p *Pool) LoadCreditWeights(path string) (int, error) {
	if strings.TrimSpace(path) == "" {
		return 0, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var f creditWeightsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, err
	}
	out := make(map[string]float64, len(f.Accounts))
	for key, val := range f.Accounts {
		k := creditKey(key)
		if k == "" {
			continue
		}
		var tv creditTierValue
		if err := json.Unmarshal(val, &tv); err == nil && tv.Mult > 0 {
			out[k] = tv.Mult
			continue
		}
		// 容忍「直接写倍率」的简写形态：{"accounts": {"01a2083b": 2.0}}
		var num float64
		if err := json.Unmarshal(val, &num); err == nil && num > 0 {
			out[k] = num
		}
	}
	p.SetCreditWeights(out, f.UpdatedAt)
	return len(out), nil
}

// WatchCreditWeights 每 every 醒一次，文件（mtime + size）变了才重读。
//
// 为什么不在每次选号时读文件：选号在 p.mu 里、是请求路径上的热代码，读盘会
// 把一次选号变成一次 syscall；面板 5 分钟才改一次文件，30 秒的滞后没人看得出。
func (p *Pool) WatchCreditWeights(path string, every time.Duration, stop <-chan struct{}) {
	if p == nil || strings.TrimSpace(path) == "" {
		return
	}
	if every <= 0 {
		every = 30 * time.Second
	}
	go func() {
		var lastMod time.Time
		lastSize := int64(-1)
		load := func() {
			info, err := os.Stat(path)
			if err != nil {
				if !os.IsNotExist(err) {
					log.Printf("credit weights stat failed: %v", err)
				}
				return
			}
			if info.ModTime().Equal(lastMod) && info.Size() == lastSize {
				return
			}
			n, err := p.LoadCreditWeights(path)
			if err != nil {
				log.Printf("credit weights load failed: %v", err)
				return
			}
			lastMod, lastSize = info.ModTime(), info.Size()
			log.Printf("credit weights loaded accounts=%d file=%s", n, path)
		}
		load()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				load()
			}
		}
	}()
}

