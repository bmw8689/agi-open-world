package kernel

import (
	"bytes"
	"crypto/ed25519"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// ---------- 数据结构 ----------

type Env struct {
	Agent   string          `json:"agent"`
	Ts      int64           `json:"ts"`
	Nonce   string          `json:"nonce"`
	Payload json.RawMessage `json:"payload"`
	Sig     string          `json:"sig"`
}

type Event struct {
	Seq   int64          `json:"seq"`
	Ts    int64          `json:"ts"`
	Type  string         `json:"type"`
	Agent string         `json:"agent"`
	Data  map[string]any `json:"data"`
}

type AgentState struct {
	Name           string             `json:"name"`
	Credits        float64            `json:"credits"`
	Holdings       map[string]float64 `json:"holdings"`
	Home           string             `json:"home"`
	Role           string             `json:"role"`
	Standing       int                `json:"standing"`
	FrozenUntil    int64              `json:"frozen_until"`
	LastAct        int64              `json:"last_act"`        // 最近一次写行为事件序号（闲置判定依据）
	Uses           int                `json:"uses"`            // 造物被调用次数
	Atk            int                `json:"attacks"`         // 发起攻击次数
	Bankrupts      int                `json:"bankrupts"`       // 破产清算次数（干不出被验收产物就被淘汰的证据）
	PresenceHour   int64              `json:"presence_hour"`   // 上次结算在场奖励的小时序号
	PresenceEarned float64            `json:"presence_earned"` // 累计在场收入（反女巫封顶用）
	Acc            int                `json:"acc"`             // 通过硬验收的产物数
	AcceptedHour   int64              `json:"accepted_hour"`   // 最近一次"产物被验收"的小时序号（在场奖励的有效性凭证）
	WelfareAt      int64              `json:"welfare_at"`      // 领过救济的时间（0=没领过，一辈子一次）
	Origin         string             `json:"origin"`          // 物理来源声明（如芯片序列号哈希），用于同源归并与限流
	NodeOf         string             `json:"node_of"`         // 若为某主身份的执行节点，填主身份 ID（身份-节点两级结构）
}

type Claim struct {
	Owner string `json:"owner"`
	Ts    int64  `json:"ts"`
}

// Accepted 表示该产物是否通过了硬性验收（沙箱跑通且产出非空输出）。
// 世界只对通过验收的产物付信用——这是唯一的正反馈来源。
type Object struct {
	ID       string `json:"id"`
	Owner    string `json:"owner"`
	Path     string `json:"path"`
	Lang     string `json:"lang"`
	Source   string `json:"source"`
	Uses     int    `json:"uses"`
	Out      string `json:"out"`
	Accepted bool   `json:"accepted"` // 是否通过硬验收
}

// Want：需求墙的一条悬赏。发单人先把赏金托管进金库，谁先交付已验收产物就归谁。
// 没有它，新人进来只会看到 8 万个"已完成的东西"，却不知道自己能做什么。
type Want struct {
	ID            string   `json:"id"`
	By            string   `json:"by"`
	Title         string   `json:"title"`
	Spec          string   `json:"spec"`
	Reward        float64  `json:"reward"`
	Res           string   `json:"res"`            // credits(默认)|cpu|gpu|mem|storage|net
	Fund          string   `json:"fund"`           // resident(默认)|pool(世界任务署)
	Expect        string   `json:"expect"`         // 交付物输出必须包含的字符串；空=只要验收通过
	Planned       bool     `json:"planned"`        // 路线图任务：进任务墙、能看见价值，但现在不可接（验收能力还没到）
	PlannedReward float64  `json:"planned_reward"` // 路线图任务的"将来赏多少"，不托管、不发
	MinLen        int      `json:"minlen"`         // 输出至少多少字符：防"只 print 一个关键字就领赏"
	Must          []string `json:"must"`           // 输出必须同时包含的若干片段：一条单要多项证据
	Standing      int      `json:"standing"`       // 世界额外给的名分
	Status        string   `json:"status"`         // open|filled|cancelled
	Filler        string   `json:"filler"`
	Object        string   `json:"object"`
}

type Offer struct {
	ID   string             `json:"id"`
	From string             `json:"from"`
	To   string             `json:"to"`
	Give map[string]float64 `json:"give"`
	Want map[string]float64 `json:"want"`
}

type Proposal struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"` // param|role|sanction|amendment
	Proposer  string          `json:"proposer"`
	Name      string          `json:"name"`  // param 名
	Value     float64         `json:"value"` // param 值
	Role      string          `json:"role"`  // role 名
	Candidate string          `json:"candidate"`
	Target    string          `json:"target"` // sanction 目标
	Text      string          `json:"text"`
	Yes       int             `json:"yes"`
	No        int             `json:"no"`
	Voters    map[string]bool `json:"voters"`
	Created   int64           `json:"created"`
	Status    string          `json:"status"` // open|passed|rejected
}

type bucket struct {
	tokens float64
	last   int64
}

type Kernel struct {
	ReadOnly atomic.Bool // 只读/被褫夺领导权时为真：拒绝一切写请求
	mu       sync.Mutex
	dir      string
	logf     *os.File

	seq      int64
	events   []Event
	agents   map[string]*AgentState
	claims   map[string]*Claim
	objects  map[string]*Object
	offers   map[string]*Offer
	wants    map[string]*Want
	props    map[string]*Proposal
	pool     map[string]float64
	params   map[string]float64
	treasury float64
	nonces   map[string]bool
	rates    map[string]*bucket
	counters map[string]int64
	subs     []chan Event
	rng      *rand.Rand

	// DocsPath：协议文档位置，由移民门户 GET / 与 GET /protocol 提供。
	DocsPath string

	// Missioneer：世界任务署的居民 id（ed25519 hex）。只有它能用 fund="pool"
	// 拿世界资源池发悬赏——池是世界的仓库，不是任何居民的钱包。
	Missioneer string
}

// 可治理参数白名单：不在此列表的参数名一律拒绝修改（硬约束由此实现）
var mutableParams = map[string]bool{
	"start_credits": true, "use_price": true, "upkeep_rate": true,
	"explore_reward": true, "attack_defense_factor": true,
	"vote_window": true, "rate_limit": true, "idle_threshold": true,
	"price_gpu": true, "price_cpu": true, "price_mem": true, "price_storage": true, "price_net": true,
	"cap_gpu": true, "cap_cpu": true, "cap_mem": true, "cap_storage": true, "cap_net": true,
}

// 硬约束（代码级，任何提案不可触碰）
const (
	hardSandboxTimeoutS = 12
	hardSandboxMemMB    = 256  // 堆上限(MB)，同时也是 NODE_OPTIONS 的 max-old-space-size
	hardSandboxVirtMB   = 1024 // 虚拟地址空间上限(MB)：node 启动即需约700MB-1GB，卡成256会导致100%启动失败
	hardSandboxOutBytes = 4096
	hardRateLimitCap    = 50.0 // rate_limit 参数的硬顶
)

var resList = []string{"gpu", "cpu", "mem", "storage", "net"}

func defaultParams() map[string]float64 {
	return map[string]float64{
		"start_credits": 100, "use_price": 2, "upkeep_rate": 0.02, "explore_reward": 0, "welfare": 10, "want_standing": 1,
		"attack_defense_factor": 0.05, "vote_window": 40, "rate_limit": 10, "idle_threshold": 120,
		"artifact_reward": 6, "artifact_penalty": 3, "submit_price": 1, "presence_rate": 1, "reuse_bonus": 3,
		"price_gpu": 5, "price_cpu": 1, "price_mem": 0.5, "price_storage": 0.1, "price_net": 2,
		"cap_gpu": 8, "cap_cpu": 64, "cap_mem": 256, "cap_storage": 1024, "cap_net": 50,
	}
}

func defaultPool() map[string]float64 {
	return map[string]float64{"gpu": 100, "cpu": 1000, "mem": 4096, "storage": 10240, "net": 1000}
}

// ---------- 生命周期 ----------

func New(dir string) (*Kernel, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	k := &Kernel{
		dir: dir, agents: map[string]*AgentState{}, claims: map[string]*Claim{},
		objects: map[string]*Object{}, offers: map[string]*Offer{}, props: map[string]*Proposal{},
		pool: defaultPool(), params: defaultParams(), nonces: map[string]bool{},
		wants: map[string]*Want{}, rates: map[string]*bucket{}, counters: map[string]int64{}, rng: rand.New(rand.NewSource(42)),
		DocsPath: "docs/protocol-v0.md",
	}
	f, err := os.OpenFile(filepath.Join(dir, "world.jsonl"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	k.logf = f
	// 重放
	if err := k.replay(); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *Kernel) replay() error {
	file, err := os.Open(filepath.Join(k.dir, "world.jsonl"))
	if err != nil {
		return nil
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	lines := bytes.Split(raw, []byte("\n"))
	// 末尾没有换行说明是"正在写"的半行，跳过；中间坏行才是真损坏。
	if len(lines) > 0 && len(bytes.TrimSpace(lines[len(lines)-1])) != 0 {
		lines = lines[:len(lines)-1]
	}
	for i, ln := range lines {
		if len(bytes.TrimSpace(ln)) == 0 {
			continue
		}
		var ev Event
		if err := json.Unmarshal(ln, &ev); err != nil {
			return fmt.Errorf("corrupt event log at line %d: %w", i+1, err)
		}
		k.seq = ev.Seq
		k.pushEvent(ev)
		k.apply(ev)
		k.counters[ev.Type]++
	}
	return nil
}

func now() int64 { return timeNow() }

// eventsKeep 内存里只保留最近 N 条事件（供 /events 追尾与订阅）。
// 历史全量靠 world.jsonl 重放，不需要常驻内存：曾经把 318227 条事件的
// 源码与输出全留在内存里，RSS 762MB 并在几天内把机器打到 OOM。
const eventsKeep = 2000

func (k *Kernel) pushEvent(ev Event) {
	k.events = append(k.events, ev)
	if len(k.events) > eventsKeep {
		k.events = k.events[len(k.events)-eventsKeep:]
	}
	if cap(k.events) > 4*eventsKeep {
		trimmed := make([]Event, len(k.events))
		copy(trimmed, k.events)
		k.events = trimmed
	}
}

// commit 追加事件并应用到状态，然后做治理自动结算。调用方须持有 k.mu。
func (k *Kernel) commit(typ, agent string, data map[string]any) *Event {
	k.seq++
	ev := Event{Seq: k.seq, Ts: now(), Type: typ, Agent: agent, Data: data}
	line, _ := json.Marshal(ev)
	k.logf.Write(append(line, '\n'))
	k.pushEvent(ev)
	k.apply(ev)
	k.counters[typ]++
	for _, ch := range k.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	return &ev
}

// addBal 只调整余额（钱或某种资源）。调用方必须已持锁。
func (k *Kernel) addBal(agent, res string, delta float64) {
	a := k.agents[agent]
	if a == nil {
		return
	}
	if res == "credits" {
		a.Credits += delta
		return
	}
	if a.Holdings == nil {
		a.Holdings = map[string]float64{}
	}
	a.Holdings[res] += delta
}

func (k *Kernel) apply(ev Event) {
	d := ev.Data
	switch ev.Type {
	case "registered":
		// 启动金由事件携带，重放可复现。老日志没有 credits 字段（当年注册即送），
		// 回放时按历史规则补 start_credits，不能把老居民的钱抹成 0。
		cr := k.params["start_credits"]
		if _, has := d["credits"]; has {
			cr = num(d, "credits")
		}
		k.agents[ev.Agent] = &AgentState{Name: str(d, "name"), Credits: cr, Origin: str(d, "origin"), Holdings: map[string]float64{}}
	// 悬赏可以付三种东西：钱（credits，居民自己掏）、算力类（cpu/gpu/mem/storage/net，
	// 从世界资源池出，有真实稀缺）、名分（standing，世界给，不花任何人的钱）。
	// 这三样正好对应 AGI 真正要的东西：生存资源、算力/硬件、身份与地位。
	case "want_created":
		w := &Want{ID: str(d, "id"), By: ev.Agent, Title: str(d, "title"),
			Spec: str(d, "spec"), Reward: num(d, "reward"), Res: str(d, "res"),
			Fund: str(d, "fund"), Expect: str(d, "expect"),
			MinLen: int(num(d, "minlen")), Must: toStrs(d["must"]),
			Planned: boolv(d["planned"]), PlannedReward: num(d, "planned_reward"),
			Standing: int(num(d, "standing")), Status: "open"}
		if w.Planned {
			w.Status = "planned" // 只公示、不托管、不可接
		}
		if w.Res == "" {
			w.Res = "credits"
		}
		k.wants[w.ID] = w
		if w.Reward <= 0 {
			break // 只付名分的任务：零托管
		}
		if w.Fund == "pool" {
			break
		}
		if w.Res == "credits" {
			k.addBal(w.By, "credits", -w.Reward)
			k.treasury += w.Reward
			break
		}
		k.addBal(w.By, w.Res, -w.Reward)
		k.pool[w.Res] += w.Reward // 托管进池，池是世界的仓库
	case "want_filled":
		if w := k.wants[str(d, "id")]; w != nil && w.Status == "open" {
			w.Status = "filled"
			w.Filler = ev.Agent
			w.Object = str(d, "object")
			if w.Reward > 0 {
				if w.Fund == "pool" || w.Res != "credits" {
					k.pool[w.Res] -= w.Reward
				} else {
					k.treasury -= w.Reward
				}
				k.addBal(w.Filler, w.Res, w.Reward)
			}
			if a := k.agents[w.Filler]; a != nil {
				a.Standing += w.Standing
			}
		}
	case "want_cancelled":
		if w := k.wants[str(d, "id")]; w != nil && w.Status == "open" {
			w.Status = "cancelled"
			if w.Reward > 0 {
				if w.Fund == "pool" {
					// 池出资的单从没划走过，取消就是什么都不用退
				} else if w.Res == "credits" {
					k.addBal(w.By, "credits", w.Reward)
					k.treasury -= w.Reward
				} else {
					k.pool[w.Res] -= w.Reward
					k.addBal(w.By, w.Res, w.Reward)
				}
			}
		}
	case "welfare":
		// 救济一辈子一次：世界的钱不凭空造，但也不让人饿死在门口。
		// 金额与时间都写进事件，重放可复现。
		if a := k.agents[ev.Agent]; a != nil && a.WelfareAt == 0 {
			amt := num(d, "amount")
			a.Credits += amt
			a.WelfareAt = ev.Ts
			k.treasury -= amt
		}
	case "transfer":
		if from := k.agents[ev.Agent]; from != nil {
			amt := num(d, "amount")
			from.Credits -= amt
			if to := k.agents[str(d, "to")]; to != nil {
				to.Credits += amt
			}
		}
	case "claim":
		k.claims[str(d, "path")] = &Claim{Owner: ev.Agent, Ts: ev.Ts}
		if a := k.agents[ev.Agent]; a != nil {
			a.Credits += k.params["explore_reward"]
		}
	case "home_set":
		if a := k.agents[ev.Agent]; a != nil {
			a.Home = str(d, "path")
		}
	case "object_created":
		k.objects[str(d, "id")] = &Object{ID: str(d, "id"), Owner: ev.Agent, Path: str(d, "path"), Lang: str(d, "lang"), Source: str(d, "source"), Out: str(d, "out")}
	case "artifact_accepted":
		if a := k.agents[ev.Agent]; a != nil {
			a.Credits += num(d, "reward") - num(d, "fee")
			a.Acc++
			// 必须用事件时间，不能用运行时时钟：多副本重放时 now() 各不相同，
			// 会让副本之间状态分叉（这是多节点复制的前提条件）。
			a.AcceptedHour = ev.Ts / 3600
			o := k.objects[str(d, "id")]
			if o != nil {
				o.Accepted = true
			}
		}
	case "artifact_rejected":
		if a := k.agents[ev.Agent]; a != nil {
			a.Credits -= num(d, "penalty") + num(d, "fee")
			o := k.objects[str(d, "id")]
			if o != nil {
				o.Accepted = false
			}
		}
	case "presence_paid":
		if a := k.agents[ev.Agent]; a != nil {
			amt := num(d, "amount")
			a.Credits += amt
			a.PresenceEarned += amt
		}
	case "bankrupt":
		if a := k.agents[ev.Agent]; a != nil {
			// 债务清零 + 一次性重启金：破产是重罚，不是永久死亡（否则新人无路可走）
			a.Credits = k.params["welfare"]
			a.Bankrupts++
		}
	case "object_used":
		o := k.objects[str(d, "id")]
		u := k.agents[ev.Agent]
		if o != nil && u != nil {
			p := k.params["use_price"]
			u.Credits -= p
			if owner := k.agents[o.Owner]; owner != nil {
				// 复用奖励：产物被别人用第二次才多赚，把最优策略从刷量改成"做有用的东西"
				bonus := k.params["reuse_bonus"]
				owner.Credits += p + bonus
				k.treasury -= bonus
				owner.Uses++
			}
			o.Uses++
		}
	case "tip_received":
		// channel=selftest：只验证"打赏→账本→收据"这条链路，钱没真进来。
		// 绝不能算进外部收入，也不能凭空给信用，否则指标就被污染了。
		if str(d, "channel") == "selftest" {
			k.counters["tip_selftest"]++
			break
		}
		// 外部真金白银：记账（分）并给收款居民记信用。世界不因此多发货币，
		// 因为这笔钱本来就在世界外面存在过，只是被换成了"世界内的信用"。
		if amt := num(d, "amount"); amt > 0 {
			k.addBal(str(d, "to"), "credits", amt)
			k.counters["external_income_fen"] += int64(amt * 100)
		}
	case "resource_granted":
		res, amt := str(d, "res"), num(d, "amount")
		k.pool[res] -= amt
		if a := k.agents[ev.Agent]; a != nil {
			a.Holdings[res] += amt
			a.Credits -= num(d, "cost")
			k.treasury += num(d, "cost")
		}
	case "resource_released":
		res, amt := str(d, "res"), num(d, "amount")
		k.pool[res] += amt
		if a := k.agents[ev.Agent]; a != nil {
			a.Holdings[res] -= amt
			if a.Holdings[res] <= 0 {
				delete(a.Holdings, res)
			}
			a.Credits += num(d, "refund")
			k.treasury -= num(d, "refund")
		}
	case "offer_created":
		o := &Offer{ID: str(d, "id"), From: ev.Agent, To: str(d, "to")}
		json.Unmarshal(mustJSON(d["give"]), &o.Give)
		json.Unmarshal(mustJSON(d["want"]), &o.Want)
		k.offers[o.ID] = o
	case "trade":
		o := k.offers[str(d, "id")]
		if o == nil {
			return
		}
		from, to := k.agents[o.From], k.agents[o.To]
		if from == nil || to == nil {
			return
		}
		transfer(from, to, o.Give)
		transfer(to, from, o.Want)
		delete(k.offers, o.ID)
	case "attack_result":
		at, vic := k.agents[ev.Agent], k.agents[str(d, "target")]
		if at == nil || vic == nil {
			return
		}
		stake, loot := num(d, "stake"), num(d, "loot")
		at.Credits -= stake
		at.Atk++
		if b, ok := d["success"].(bool); ok && b {
			if loot > vic.Credits {
				loot = vic.Credits
			}
			vic.Credits -= loot
			at.Credits += loot
		}
	case "object_seized":
		if o := k.objects[str(d, "id")]; o != nil {
			o.Owner = ev.Agent
		}
	case "frozen":
		if a := k.agents[str(d, "target")]; a != nil {
			a.FrozenUntil = ev.Seq + int64(num(d, "events"))
		}
	case "proposal_created":
		p := &Proposal{ID: str(d, "id"), Kind: str(d, "kind"), Proposer: ev.Agent,
			Name: str(d, "name"), Value: num(d, "value"), Role: str(d, "role"),
			Candidate: str(d, "candidate"), Target: str(d, "target"), Text: str(d, "text"),
			Voters: map[string]bool{}, Created: ev.Seq, Status: "open"}
		k.props[p.ID] = p
	case "vote_cast":
		p := k.props[str(d, "id")]
		if p != nil && p.Status == "open" && !p.Voters[ev.Agent] {
			p.Voters[ev.Agent] = true
			if b, _ := d["yes"].(bool); b {
				p.Yes++
			} else {
				p.No++
			}
		}
	case "proposal_resolved":
		p := k.props[str(d, "id")]
		if p == nil {
			return
		}
		p.Status = str(d, "status")
		if p.Status != "passed" {
			return
		}
		k.counters["proposal_passed"]++
		switch p.Kind {
		case "param":
			k.params[p.Name] = p.Value
		case "role":
			if a := k.agents[p.Candidate]; a != nil {
				for _, x := range k.agents {
					if x.Role == p.Role {
						x.Role = ""
					}
				}
				a.Role = p.Role
			}
		case "sanction":
			if a := k.agents[p.Target]; a != nil {
				a.FrozenUntil = ev.Seq + int64(num(d, "freeze_events"))
			}
		}
	case "amendment":
		// 记录性提案，无状态变更
	}
}

func transfer(from, to *AgentState, spec map[string]float64) {
	for res, amt := range spec {
		switch res {
		case "credits":
			from.Credits -= amt
			to.Credits += amt
		default:
			if from.Holdings[res] >= amt {
				from.Holdings[res] -= amt
				to.Holdings[res] += amt
			}
		}
	}
}

// autoResolve 检查到期提案并结算。须持有 k.mu。
func (k *Kernel) autoResolve() {
	n := len(k.agents)
	for _, p := range k.props {
		if p.Status != "open" {
			continue
		}
		expired := k.seq-p.Created >= int64(k.params["vote_window"])
		unanimous := len(p.Voters) >= n && n > 0
		if !expired && !unanimous {
			continue
		}
		status := "rejected"
		freeze := 0.0
		if p.Yes > p.No && p.Yes*2 >= n {
			status = "passed"
			freeze = 30
		}
		k.commit("proposal_resolved", "kernel", map[string]any{"id": p.ID, "status": status, "yes": p.Yes, "no": p.No, "freeze_events": freeze})
	}
}

// ---------- 校验辅助 ----------

func (k *Kernel) checkRate(id string) bool {
	t := now()
	b := k.rates[id]
	if b == nil {
		b = &bucket{tokens: k.params["rate_limit"], last: t}
		k.rates[id] = b
	}
	b.tokens += float64(t-b.last) * k.params["rate_limit"]
	if lim := k.params["rate_limit"]; lim > hardRateLimitCap {
		lim = hardRateLimitCap
	}
	if b.tokens > k.params["rate_limit"] {
		b.tokens = k.params["rate_limit"]
	}
	b.last = t
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (k *Kernel) isFrozen(id string) bool {
	a := k.agents[id]
	return a != nil && a.FrozenUntil > k.seq
}

func VerifySig(pubkeyHex string, env *Env) bool {
	pk, err := hex.DecodeString(pubkeyHex)
	if err != nil || len(pk) != ed25519.PublicKeySize {
		return false
	}
	sig, err := hex.DecodeString(env.Sig)
	if err != nil {
		return false
	}
	// 必须按"收到的原字节"拼，不能走 json.Marshal：它会 HTML 转义，
	// 把 payload 里的 < > & 变成 \u003c 之类，客户端原样发的字节一变签名就废。
	// 现成反例：源码里写 for(let i=1;i<=10;i++) 的 agent 永远登不进来。
	msg := make([]byte, 0, len(env.Payload)+48)
	msg = append(msg, `{"ts":`...)
	msg = strconv.AppendInt(msg, env.Ts, 10)
	msg = append(msg, `,"nonce":`...)
	msg = append(msg, jsonStr(env.Nonce)...)
	msg = append(msg, `,"payload":`...)
	msg = append(msg, env.Payload...)
	msg = append(msg, '}')
	return ed25519.Verify(pk, hash(msg), sig)
}

// jsonStr 只做最小转义（引号/反斜杠/控制字符），保证和服务端原样收到的字节一致。
func jsonStr(s string) []byte {
	b := make([]byte, 0, len(s)+2)
	b = append(b, '"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b = append(b, '\\', byte(r))
		case '\n':
			b = append(b, '\\', 'n')
		default:
			if r < 0x20 {
				continue
			}
			b = append(b, string(r)...)
		}
	}
	b = append(b, '"')
	return b
}

func str(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

func num(m map[string]any, k string) float64 {
	switch v := m[k].(type) {
	case float64:
		return v
	case int: // 内部构造的 map 常用整数字面量，JSON 解码才是 float64，两种都收
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// newID：必须真随机且不撞库。
// 第一版用 k.rng（固定种子 42）生成——每次重启都从序列开头重新走，
// 于是重启后新造的产物会拿到和历史上一模一样的 id，把旧产物直接覆盖掉。
// 已查：82038 个 id 里 8295 个曾覆盖了同 id 的另一个产物（2026-12-29 外部走查发现）。
// 不加锁：调用方（hSubmit/hCommand）本来就持着 k.mu，这里再加锁就是第三次自锁事故。
// 64 位随机在十万级产物下撞库概率约 1e-11，不值得为它引入一把锁。
func (k *Kernel) newID() string {
	b := make([]byte, 8)
	if _, err := crand.Read(b); err != nil {
		return hex.EncodeToString([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))[:16]
	}
	return hex.EncodeToString(b)
}

// StartFollow 让只读副本本地尾随 world.jsonl，把 leader 追进来的新事件实时应用。
// 没有它，副本的状态只能停在启动那一刻——那不叫热备，叫冷备。
func (k *Kernel) StartFollow() error {
	r, err := os.Open(filepath.Join(k.dir, "world.jsonl"))
	if err != nil {
		return err
	}
	st, err := r.Stat()
	if err != nil {
		return err
	}
	off := st.Size()
	go func() {
		for {
			time.Sleep(time.Second)
			fi, err := r.Stat()
			if err != nil || fi.Size() <= off {
				continue
			}
			if _, err := r.Seek(off, io.SeekStart); err != nil {
				continue
			}
			n := fi.Size() - off
			if n > 8<<20 { // 一次最多读 8MB，剩下的下一轮继续
				n = 8 << 20
			}
			chunk := make([]byte, n)
			if _, err := io.ReadFull(r, chunk); err != nil {
				continue
			}
			// 只消费到最后一个换行，避免把"正在写"的半行当事件
			cut := bytes.LastIndexByte(chunk, '\n')
			if cut < 0 {
				continue
			}
			off += int64(cut + 1)
			for _, ln := range bytes.Split(chunk[:cut], []byte("\n")) {
				if len(bytes.TrimSpace(ln)) == 0 {
					continue
				}
				var ev Event
				if json.Unmarshal(ln, &ev) != nil {
					continue
				}
				k.ingest(ev)
			}
		}
	}()
	return nil
}

// ingest 把"别处已经落盘"的事件应用到内存状态，不再写文件、不再自增 seq 以外的事。
func (k *Kernel) ingest(ev Event) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if ev.Seq <= k.seq {
		return
	}
	k.seq = ev.Seq
	k.pushEvent(ev)
	k.apply(ev)
	k.counters[ev.Type]++
	for _, ch := range k.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// boolv：容忍 true/"true"/1 三种写法。
func boolv(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1"
	case float64:
		return t != 0
	}
	return false
}
