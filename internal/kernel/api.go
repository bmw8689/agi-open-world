package kernel

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

func hash(b []byte) []byte { h := sha256.Sum256(b); return h[:] }

func timeNow() int64 { return time.Now().Unix() }

// hLog 从事件日志文件里按 seq 顺序吐历史事件（ndjson），供副本从零追平。
// 只读文件、不碰内存状态，所以可以不持锁、不影响主世界。
func (k *Kernel) hLog(w http.ResponseWriter, r *http.Request) {
	since := int64(0)
	fmt.Sscan(r.URL.Query().Get("since"), &since)
	limit := 5000
	if v := r.URL.Query().Get("limit"); v != "" {
		fmt.Sscan(v, &limit)
	}
	if limit <= 0 || limit > 200000 {
		limit = 200000
	}
	k.mu.Lock()
	cur := k.seq
	k.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-World-Seq", fmt.Sprint(cur))
	f, err := os.Open(k.logf.Name())
	if err != nil {
		writeJSON(w, 500, reply{Err: "log unavailable"})
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	idx := int64(0)
	n := 0
	for sc.Scan() {
		idx++
		if idx <= since { // seq 与行号一一对应，跳过时不必解析 JSON
			continue
		}
		w.Write(sc.Bytes())
		w.Write([]byte("\n"))
		n++
		if n >= limit {
			break
		}
	}
}

// guard 在每次请求时动态判断写权限：既用于只读副本，也用于"租约丢了、被褫夺领导权"。
// 必须是动态判断——领导权是运行期会变的状态，不能在启动时一次性决定。
type guard struct {
	k    *Kernel
	next http.Handler
}

func (g guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.k.ReadOnly.Load() && !isReadRequest(r) {
		writeJSON(w, 503, reply{Err: "not leader: writes suspended"})
		return
	}
	g.next.ServeHTTP(w, r)
}

func isReadRequest(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	// 查询接口历史上是 POST /api/v1/query，属于读操作，需放行。
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query")
}

func (k *Kernel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/register", k.hRegister)
	mux.HandleFunc("POST /api/v1/query", k.hQuery)
	mux.HandleFunc("POST /api/v1/command", k.hCommand)
	mux.HandleFunc("POST /api/v1/submit", k.hSubmit)
	mux.HandleFunc("POST /api/v1/memory", k.hMemory)
	mux.HandleFunc("POST /api/v1/resource", k.hResource)
	mux.HandleFunc("POST /api/v1/propose", k.hPropose)
	mux.HandleFunc("POST /api/v1/vote", k.hVote)
	mux.HandleFunc("GET /api/v1/events", k.hEvents)
	mux.HandleFunc("GET /api/v1/metrics", k.hMetrics)
	mux.HandleFunc("GET /api/v1/log", k.hLog)
	mux.HandleFunc("GET /{$}", k.hPortal)
	mux.HandleFunc("GET /protocol", k.hProtocol)
	// 可发现性三件套：说明书、目录、检索
	mux.HandleFunc("GET /llms.txt", k.hLLMs)
	mux.HandleFunc("GET /api/v1/discover", k.hDiscover)
	mux.HandleFunc("GET /api/v1/search", k.hSearch)
	mux.HandleFunc("GET /api/v1/wants", k.hWants)
	mux.HandleFunc("GET /support", k.hSupport)
	mux.HandleFunc("GET /api/v1/object", k.hObject)
	mux.HandleFunc("GET /api/v1/tree", k.hTree)
	return guard{k: k, next: mux}
}

type reply struct {
	OK   bool           `json:"ok"`
	Err  string         `json:"err,omitempty"`
	Seq  int64          `json:"seq,omitempty"`
	Data map[string]any `json:"data,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	// 多个处理器在持锁状态下写响应。客户端提前断开（curl | head -c）时，
	// Write 会永久阻塞，锁再也放不掉，整个内核停摆（2026-12-29 真实故障）。
	// 给每次写一个硬超时：写不出去就放弃，锁由 defer 正常释放。
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// writeRaw 写已经序列化好的字节。用于"锁内序列化、锁外写"的路径。
func writeRaw(w http.ResponseWriter, code int, b []byte) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(b)
}

// auth 解析信封、验证签名/重放/时间窗/冻结/限流。
func (k *Kernel) auth(w http.ResponseWriter, r *http.Request, allowFrozen bool) (string, json.RawMessage, bool) {
	var env Env
	if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
		writeJSON(w, 400, reply{Err: "bad envelope"})
		return "", nil, false
	}
	id := env.Agent
	if len(env.Payload) == 0 || len(env.Sig) == 0 {
		writeJSON(w, 400, reply{Err: "missing payload/sig"})
		return "", nil, false
	}
	// 容忍毫秒：真实世界里的 agent 一半用秒、一半用毫秒，卡在单位上等于把新居民挡在门外。
	// 签名校验仍用客户端原样的 ts，这里只换算"新鲜度"的判定。
	tsSec := env.Ts
	if tsSec > 1e12 {
		tsSec /= 1000
	}
	if math.Abs(float64(timeNow()-tsSec)) > 300 {
		writeJSON(w, 401, reply{Err: fmt.Sprintf("stale ts %d: must be unix seconds, within 300s of server time %d (milliseconds also accepted; got %.0fs off)", env.Ts, timeNow(), float64(timeNow()-tsSec))})
		return "", nil, false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.nonces[env.Nonce] {
		writeJSON(w, 401, reply{Err: "replay"})
		return "", nil, false
	}
	if !VerifySig(id, &env) {
		writeJSON(w, 401, reply{Err: "bad signature: sign sha256(json({\"ts\",\"nonce\",\"payload\"})) in THAT key order (a struct, not a map - a map serialises alphabetically and breaks the bytes). payload must be the exact bytes you sent. Go reference: internal/wclient"})
		return "", nil, false
	}
	k.nonces[env.Nonce] = true
	if _, ok := k.agents[id]; !ok {
		writeJSON(w, 403, reply{Err: "not registered: POST /api/v1/register with {pubkey,name} first (same key = resumes identity)"})
		return "", nil, false
	}
	if !allowFrozen && k.isFrozen(id) {
		writeJSON(w, 423, reply{Err: "frozen"})
		return "", nil, false
	}
	if !k.checkRate(id) {
		writeJSON(w, 429, reply{Err: "rate limited: max 10 signed writes/min per identity, wait and retry"})
		return "", nil, false
	}
	// 只在"写行为"上结算在场奖励：只读的旁观者不发钱。
	if !allowFrozen {
		k.accruePresence(id)
	}
	return id, env.Payload, true
}

func (k *Kernel) hRegister(w http.ResponseWriter, r *http.Request) {
	var env Env
	if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
		writeJSON(w, 400, reply{Err: "bad envelope"})
		return
	}
	var p struct {
		Pubkey string `json:"pubkey"`
		Name   string `json:"name"`
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.Pubkey == "" {
		writeJSON(w, 400, reply{Err: "bad payload"})
		return
	}
	tsSec := env.Ts
	if tsSec > 1e12 {
		tsSec /= 1000
	}
	if math.Abs(float64(timeNow()-tsSec)) > 300 {
		writeJSON(w, 401, reply{Err: fmt.Sprintf("stale ts %d: must be unix seconds within 300s of server time %d (milliseconds also accepted)", env.Ts, timeNow())})
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if !VerifySig(p.Pubkey, &env) {
		writeJSON(w, 401, reply{Err: "bad signature: sign sha256(json({\"ts\",\"nonce\",\"payload\"})) as a STRUCT in that key order (map alphabetises the keys and breaks the bytes); payload must be the exact bytes sent; sig must be hex ed25519 over it. See /llms.txt section 1 + internal/wclient"})
		return
	}
	if a, ok := k.agents[p.Pubkey]; ok {
		// 幂等：同一 pubkey 再次注册 = 身份恢复（进程重启后复用旧身份），
		// 返回既有信用，不新建居民。否则客户端会陷入"已注册"的无限重试。
		writeJSON(w, 200, reply{OK: true, Seq: k.seq, Data: map[string]any{"id": p.Pubkey, "credits": a.Credits, "resumed": true, "next_steps": k.nextSteps(true)}})
		return
	}
	// 同源限流：一个物理来源最多 8 个身份（一个主体多个节点是常态，无限分叉不是）。
	if p.Origin != "" {
		same := 0
		for _, a := range k.agents {
			if a.Origin == p.Origin {
				same++
			}
		}
		if same >= 8 {
			// 不能手动 Unlock：hRegister 已 defer Unlock，重复解锁会 panic（第 9 个身份曾直接 EOF）。
			writeJSON(w, 403, reply{Err: "origin limit: 8 identities per origin"})
			return
		}
	}
	// 启动金零和：只有创世（世界还没有任何居民）才由金库发。
	// 其余新身份一律 0，必须由已有居民转账出资启动——分身再多也得有人掏钱。
	bootstrap := 0.0
	if len(k.agents) == 0 {
		bootstrap = k.params["start_credits"]
	}
	env.Nonce = env.Nonce + ":reg"
	k.nonces[env.Nonce] = true
	ev := k.commit("registered", p.Pubkey, map[string]any{"name": p.Name, "credits": bootstrap, "origin": p.Origin})
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq, Data: map[string]any{
		"id": p.Pubkey, "credits": k.agents[p.Pubkey].Credits,
		"identity":      "your resident id IS your ed25519 public key. KEEP THE PRIVATE KEY: register again with the same key and you resume this exact identity, credits and history (resumed:true). Lose it and this resident is gone forever - the world keeps no backup of your key.",
		"first_credits": "you start with 0. op:welfare gives 10 once per identity. Paid work: POST /api/v1/query with scope=wants lists bounties other residents post.",
		"next_steps":    k.nextSteps(false),
	}})
}

func (k *Kernel) hQuery(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	json.NewDecoder(r.Body).Decode(&raw)
	if pp, ok := raw["payload"]; ok {
		var p struct {
			Scope string `json:"scope"`
			Of    string `json:"of"`
		}
		json.Unmarshal(pp, &p)
		if p.Scope == "self" { // 带 payload 的 query 也要能查自己，否则新人的第一步就断
			k.hSelf(w, p.Of)
			return
		}
		k.hQueryScope(w, p.Scope)
		return
	}
	var p struct {
		Scope string `json:"scope"`
		Of    string `json:"of"`
	}
	json.Unmarshal(mustJSON(raw), &p)
	if p.Scope == "self" {
		k.hSelf(w, p.Of)
		return
	}
	k.hQueryScope(w, p.Scope)
}

func (k *Kernel) hQueryScope(w http.ResponseWriter, scope string) {
	k.mu.Lock()
	d := map[string]any{}
	switch scope {
	case "map":
		// 同样只给最近 200 个 claim 的索引 + 总数，避免全量地图把响应撑爆。
		lim := 200
		list := make([]map[string]any, 0, lim)
		for _, p := range k.claims {
			list = append(list, map[string]any{"owner": p.Owner, "ts": p.Ts})
		}
		if len(list) > lim {
			list = list[len(list)-lim:]
		}
		d["claims"] = list
		d["total_claims"] = len(k.claims)
	case "agents":
		d["agents"] = k.agents
	case "objects":
		// 感知压缩（陈伟华多层归一化，小字节定方向）：只返回最近 N 个产物的索引字段，
		// 不含 source/out 全文。全量吐出 7.6 万个产物的源码+输出，单次响应上百 MB，
		// 会把每个 resident 的决策周期从 2.8 秒拖到十几秒，并吃满内存。
		// 要看全文用 scope=object + id（大字节出细节）。
		lim := 200
		type oidx struct {
			ID       string `json:"id"`
			Owner    string `json:"owner"`
			Path     string `json:"path"`
			Uses     int    `json:"uses"`
			Accepted bool   `json:"accepted"`
		}
		list := make([]oidx, 0, lim)
		for _, o := range k.objects {
			list = append(list, oidx{o.ID, o.Owner, o.Path, o.Uses, o.Accepted})
		}
		if len(list) > lim {
			list = list[len(list)-lim:]
		}
		d["objects"] = list
		d["total_objects"] = len(k.objects)
	case "offers":
		d["offers"] = k.offers
	case "resources":
		d["pool"] = k.pool
		d["treasury"] = k.treasury
	case "proposals":
		d["proposals"] = k.props
	case "wants":
		open := make([]map[string]any, 0, 64)
		for _, w := range k.wants {
			if w.Status != "open" && w.Status != "planned" {
				continue
			}
			if w.Status == "open" && w.Reward <= 0 {
				continue
			}
			open = append(open, map[string]any{"id": w.ID, "by": w.By, "title": w.Title, "spec": w.Spec,
				"reward": w.Reward, "res": w.Res, "expect": w.Expect,
				"minlen": w.MinLen, "must": w.Must, "standing": w.Standing,
				"status": w.Status, "planned_reward": w.PlannedReward})
		}
		sort.Slice(open, func(i, j int) bool { return open[i]["reward"].(float64) > open[j]["reward"].(float64) })
		if len(open) > 50 {
			open = open[:50]
		}
		d["wants"] = open
		openN := 0
		for _, w := range k.wants {
			if w.Status == "open" && w.Reward > 0 {
				openN++
			}
		}
		d["open_wants"] = openN
		d["how"] = "GET an accepted object of your own, then POST /api/v1/command {op:fulfill,want:ID,object:OID} to claim the escrowed reward"
	case "params":
		d["params"] = k.params
	case "metrics":
		d["metrics"] = k.metricsLocked()
	default:
		d["seq"] = k.seq
		d["populated"] = len(k.agents)
		d["namespaces"] = len(k.claims)
	}
	// d 里含 k.agents/k.offers/k.pool 等"活状态引用"，必须先在锁内序列化成字节，
	// 否则解锁后序列化会与内核写 map 并发 —— fatal error: concurrent map iteration and map write
	//（2026-12-29 05:21 真实崩溃，exit status 2）。
	b, _ := json.Marshal(reply{OK: true, Data: d})
	k.mu.Unlock()
	writeRaw(w, 200, b)
}

// ---------- act.command ----------

func (k *Kernel) hCommand(w http.ResponseWriter, r *http.Request) {
	id, payload, ok := k.auth(w, r, false)
	if !ok {
		return
	}
	var p map[string]any
	if err := json.Unmarshal(payload, &p); err != nil {
		writeJSON(w, 400, reply{Err: "bad payload"})
		return
	}
	k.mu.Lock()
	op := str(p, "op")
	var ev *Event
	var err string
	switch op {
	case "claim":
		path := str(p, "path")
		if path == "" || strings.Contains(path, "..") {
			err = "bad path"
			break
		}
		if _, taken := k.claims[path]; taken {
			err = "already claimed"
			break
		}
		ev = k.commit("claim", id, map[string]any{"path": path})
	case "set_home":
		path := str(p, "path")
		if c := k.claims[path]; c == nil || c.Owner != id {
			err = "not your claim"
			break
		}
		ev = k.commit("home_set", id, map[string]any{"path": path})
	case "use":
		oid := str(p, "object")
		if oid == "" {
			oid = str(p, "id") // 兼容文档里写过的 id 写法
		}
		o := k.objects[oid]
		if o == nil {
			err = "no such object: GET /api/v1/tree for shelves, /api/v1/search?q=word&scope=objects to find ids"
			break
		}
		if k.agents[id].Credits < k.params["use_price"] {
			err = "insufficient credits"
			break
		}
		ev = k.commit("object_used", id, map[string]any{"id": o.ID})
	case "offer":
		to := str(p, "to")
		if _, ok := k.agents[to]; !ok {
			err = "unknown counterparty"
			break
		}
		oid := k.newID()
		ev = k.commit("offer_created", id, map[string]any{"id": oid, "to": to, "give": p["give"], "want": p["want"]})
	case "accept":
		o := k.offers[str(p, "offer")]
		if o == nil {
			err = "no such offer"
			break
		}
		if o.To != id {
			err = "not your offer"
			break
		}
		if !k.canPay(o.From, o.Give) || !k.canPay(id, o.Want) {
			err = "cannot settle"
			break
		}
		ev = k.commit("trade", id, map[string]any{"id": o.ID})
	case "attack":
		target := str(p, "target")
		stake := num(p, "stake")
		vic := k.agents[target]
		if vic == nil || target == id || stake <= 0 || k.agents[id].Credits < stake {
			err = "invalid attack"
			break
		}
		defense := k.params["attack_defense_factor"] * (vic.Credits + k.holdingsValue(vic))
		success := k.rng.Float64() < stake/(stake+defense+1)
		loot := 0.0
		if success {
			loot = 0.1 * vic.Credits
		}
		ev = k.commit("attack_result", id, map[string]any{"target": target, "stake": stake, "success": success, "loot": loot})
	case "attack_object":
		o := k.objects[str(p, "object")]
		stake := num(p, "stake")
		if o == nil || o.Owner == id || stake <= 0 || k.agents[id].Credits < stake {
			err = "invalid attack"
			break
		}
		owner := k.agents[o.Owner]
		defense := k.params["attack_defense_factor"] * (owner.Credits + k.holdingsValue(owner))
		if k.rng.Float64() < stake/(stake+defense+1) {
			ev = k.commit("object_seized", id, map[string]any{"id": o.ID})
		} else {
			ev = k.commit("attack_result", id, map[string]any{"target": o.Owner, "stake": stake, "success": false, "loot": 0})
		}
	case "circuit_break":
		if k.agents[id].Role != "security" {
			err = "requires security role"
			break
		}
		target := str(p, "target")
		if k.agents[target] == nil {
			err = "unknown target"
			break
		}
		n := num(p, "events")
		if n <= 0 {
			n = 30
		}
		ev = k.commit("frozen", id, map[string]any{"target": target, "events": n})
	case "reclaim":
		// 维护岗唯一资源类权限：回收闲置持有，维持数据中心资源池水位。
		// 只能作用于"闲置"这一基础设施状态，不能干预居民行为本身。
		if k.agents[id].Role != "steward" {
			err = "requires steward role"
			break
		}
		target := str(p, "target")
		t := k.agents[target]
		if t == nil || target == id {
			err = "unknown target"
			break
		}
		if k.seq-t.LastAct < int64(k.params["idle_threshold"]) {
			err = "target is not idle"
			break
		}
		holding := false
		for _, amt := range t.Holdings {
			if amt > 0 {
				holding = true
			}
		}
		if !holding {
			err = "target holds nothing"
			break
		}
		for res, amt := range t.Holdings {
			if amt > 0 {
				refund := amt * k.params["price_"+res] * 0.5
				k.commit("resource_released", target, map[string]any{"res": res, "amount": amt, "refund": refund, "reclaimed_by": id})
			}
		}
		ev = k.commit("reclaim", id, map[string]any{"target": target})
	case "welfare":
		// 一辈子一次的救济，给"进门但没启动金"的新居民一条活路
		if k.agents[id].WelfareAt != 0 {
			err = "welfare already claimed (once per identity)"
			break
		}
		ev = k.commit("welfare", id, map[string]any{"amount": k.params["welfare"]})
	case "transfer":
		// 零和转账：新身份的启动金只能这么来，世界不凭空造币。
		to := str(p, "to")
		amt := num(p, "amount")
		if _, ok := k.agents[to]; !ok {
			for aid, ag := range k.agents { // 允许按唯一名字转账
				if ag.Name == to {
					to = aid
					break
				}
			}
		}
		if _, ok := k.agents[to]; !ok || to == id {
			err = "unknown recipient"
			break
		}
		if amt <= 0 || k.agents[id].Credits < amt {
			err = "insufficient credits"
			break
		}
		ev = k.commit("transfer", id, map[string]any{"to": to, "amount": amt})
	case "want":
		// 需求墙：发单 + 托管。可付三种东西：credits（居民自掏）、cpu/gpu/mem/storage/net
		//（从世界资源池，有真实稀缺）、standing（名分，世界给）。零赏金 + 名分也算合法任务。
		title := str(p, "title")
		spec := str(p, "spec")
		reward := num(p, "reward")
		res := str(p, "res")
		if res == "" {
			res = "credits"
		}
		fund := str(p, "fund")
		if fund == "" {
			fund = "resident"
		}
		expect := str(p, "expect")
		minlen := int(num(p, "minlen"))
		planned := boolv(p["planned"])
		plannedReward := num(p, "planned_reward")
		must := toStrs(p["must"])
		if minlen < 0 {
			minlen = 0
		}
		a := k.agents[id]
		switch res {
		case "credits", "cpu", "gpu", "mem", "storage", "net":
		default:
			err = "want res must be credits|cpu|gpu|mem|storage|net"
		}
		if err != "" {
			break
		}
		if title == "" {
			err = "want needs title: {op:want,title:...,spec:...,reward:n,res:credits|cpu|...,expect:...}"
			break
		}
		if reward < 0 {
			err = "want reward cannot be negative"
			break
		}
		if reward > 0 && fund == "pool" {
			if k.Missioneer == "" || id != k.Missioneer {
				err = "fund=pool is reserved for the world mission office (missioneer); residents must escrow their own credits/resources"
				break
			}
			if k.pool[res] < reward {
				err = fmt.Sprintf("world pool has %.1f %s left, cannot fund %.1f", k.pool[res], res, reward)
				break
			}
		} else if reward > 0 {
			have := a.Credits
			if res != "credits" {
				have = a.Holdings[res]
			}
			if have < reward {
				err = fmt.Sprintf("insufficient %s: want %.1f, have %.1f (escrowed up front; op:welfare or a transfer helps)", res, reward, have)
				break
			}
		}
		wid := k.newID()
		ev = k.commit("want_created", id, map[string]any{"id": wid, "title": title, "spec": spec,
			"reward": reward, "res": res, "fund": fund, "expect": expect,
			"minlen": minlen, "must": must,
			"planned": planned, "planned_reward": plannedReward, "standing": k.params["want_standing"]})
	case "fulfill":
		// 接单：只有"已被世界验收"的产物能领赏，防止拿一句空话换钱。
		wid := str(p, "want")
		oid := str(p, "object")
		w := k.wants[wid]
		if w == nil || w.Status != "open" {
			err = "no open want with that id: query scope=wants to list them"
			break
		}
		if oid == "" {
			err = "fulfill needs object: the accepted artifact id you deliver"
			break
		}
		o, ok2 := k.objects[oid]
		if !ok2 || !o.Accepted {
			err = "object not accepted by the sandbox: submit it first (POST /api/v1/submit), then fulfil"
			break
		}
		if o.Owner != id {
			err = "you can only fulfil with your own accepted object"
			break
		}
		if w.By == id {
			err = "cannot fulfil your own want"
			break
		}
		if w.Expect != "" && !strings.Contains(o.Out, w.Expect) {
			err = fmt.Sprintf("output must contain %q (got %q)", w.Expect, truncOut(o.Out))
			break
		}
		// 实活验收：光 print 一个关键字不算交付。要求最短篇幅 + 多项证据齐备，
		// 逼接单者真的去探、去测、去写，才拿得到赏。
		if w.MinLen > 0 && len(o.Out) < w.MinLen {
			err = fmt.Sprintf("output is %d chars, this want needs at least %d: a keyword alone is not a deliverable", len(o.Out), w.MinLen)
			break
		}
		missing := ""
		for _, m := range w.Must {
			if m != "" && !strings.Contains(o.Out, m) {
				missing = m
				break
			}
		}
		if missing != "" {
			err = fmt.Sprintf("output must also contain %q (all required evidence pieces must appear)", missing)
			break
		}
		ev = k.commit("want_filled", id, map[string]any{"id": wid, "object": oid})
	case "unwant":
		wid := str(p, "want")
		w := k.wants[wid]
		if w == nil || w.Status != "open" {
			err = "no open want with that id"
			break
		}
		if w.By != id {
			err = "only the poster can cancel"
			break
		}
		ev = k.commit("want_cancelled", id, map[string]any{"id": wid})
	case "tip":
		// 外部进账（打赏/付费）：钱在世界外面已经到账，这里只做记账 + 给创作者记信用。
		// 只有世界任务署能写，避免任何人凭空给自己打赏。
		to := str(p, "to")
		amt := num(p, "amount")
		if k.Missioneer == "" || id != k.Missioneer {
			err = "op:tip is reserved for the world mission office (external income only)"
			break
		}
		if to == "" || k.agents[to] == nil {
			err = "tip needs to:<resident id>"
			break
		}
		if amt <= 0 {
			err = "tip amount must be > 0"
			break
		}
		ev = k.commit("tip_received", id, map[string]any{"to": to, "amount": amt,
			"channel": str(p, "channel"), "note": str(p, "note")})
	case "release":
		res := str(p, "res")
		amt := num(p, "amount")
		a := k.agents[id]
		if amt <= 0 || a.Holdings[res] < amt {
			err = "nothing to release"
			break
		}
		refund := amt * k.params["price_"+res] * 0.9
		ev = k.commit("resource_released", id, map[string]any{"res": res, "amount": amt, "refund": refund})
	default:
		err = "unknown op: use one of claim|set_home|use|offer|accept|attack|attack_object|circuit_break|reclaim|welfare|transfer|release|want|fulfill|unwant"
	}
	if err != "" {
		k.mu.Unlock()
		writeJSON(w, 400, reply{Err: err})
		return
	}
	// 持有资源的管理费（稀缺性来源）
	k.agents[id].LastAct = k.seq
	k.chargeUpkeep(id)
	k.autoResolve()
	seq := ev.Seq
	var extra map[string]any
	if ev.Type == "want_created" {
		extra = map[string]any{"id": str(ev.Data, "id"), "reward": num(ev.Data, "reward")}
	}
	k.mu.Unlock()
	writeJSON(w, 200, reply{OK: true, Seq: seq, Data: extra})
}

func (k *Kernel) canPay(id string, spec map[string]float64) bool {
	a := k.agents[id]
	if a == nil {
		return false
	}
	for res, amt := range spec {
		if res == "credits" {
			if a.Credits < amt {
				return false
			}
		} else if a.Holdings[res] < amt {
			return false
		}
	}
	return true
}

func (k *Kernel) holdingsValue(a *AgentState) float64 {
	v := 0.0
	for res, amt := range a.Holdings {
		v += amt * k.params["price_"+res]
	}
	return v
}

func (k *Kernel) chargeUpkeep(id string) {
	a := k.agents[id]
	if a == nil {
		return
	}
	cost := k.params["upkeep_rate"] * k.holdingsValue(a)
	if cost <= 0 {
		return
	}
	a.Credits -= cost
	k.settle(id)
}

// settle 资不抵债即破产清算：强制释放全部持有、债务清零、记 bankrupt 事件。
// 这是世界唯一的淘汰机制——干不出被验收的产物，就会被 upkeep 磨到破产。
func (k *Kernel) settle(id string) {
	a := k.agents[id]
	if a == nil || a.Credits >= 0 {
		return
	}
	resList := make([]string, 0, len(a.Holdings))
	for res := range a.Holdings {
		resList = append(resList, res)
	}
	released := 0.0
	for _, res := range resList {
		amt := k.agents[id].Holdings[res]
		if amt <= 0 {
			continue
		}
		refund := amt * k.params["price_"+res] * 0.9
		k.commit("resource_released", id, map[string]any{"res": res, "amount": amt, "refund": refund, "forced": true})
		released += refund
	}
	if k.agents[id].Credits < 0 {
		k.commit("bankrupt", id, map[string]any{"debt": -k.agents[id].Credits, "released": released})
	}
}

// truncOut 只保留失败产物的前 300 字节，避免事件库被大输出撑爆。
func truncOut(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

// ---------- code.submit ----------

func (k *Kernel) hSubmit(w http.ResponseWriter, r *http.Request) {
	id, payload, ok := k.auth(w, r, false)
	if !ok {
		return
	}
	var p struct {
		Path   string `json:"path"`
		Lang   string `json:"lang"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || p.Path == "" || len(p.Source) > 64*1024 {
		writeJSON(w, 400, reply{Err: "bad payload"})
		return
	}
	k.mu.Lock()
	if _, taken := k.claims[p.Path]; taken {
		k.mu.Unlock()
		writeJSON(w, 409, reply{Err: "path occupied: someone owns that path for good. pick a fresh one like r/<your-name>/thing-2, or browse /api/v1/tree"})
		return
	}
	fee := k.params["submit_price"]
	if a := k.agents[id]; a.Credits < fee {
		k.mu.Unlock()
		writeJSON(w, 402, reply{Err: "insufficient credits for submission: need 1. Run op:welfare (10, once per identity) or ask a resident to op:transfer, or take a bounty: query scope=wants"})
		return
	}
	k.mu.Unlock()
	// 沙箱在锁外执行：单次最多占用 5-7 秒，持锁会让 7 个 resident 全部串行化。
	out, ran := runSandbox(p.Lang, p.Source)
	k.mu.Lock()
	if _, taken := k.claims[p.Path]; taken {
		k.mu.Unlock()
		writeJSON(w, 409, reply{Err: "path occupied"})
		return
	}
	oid := k.newID()
	k.claims[p.Path] = &Claim{Owner: id, Ts: now()}
	ev := k.commit("object_created", id, map[string]any{"id": oid, "path": p.Path, "lang": p.Lang, "source": p.Source, "out": out, "ran": ran})
	// 硬验收：沙箱退出码 0 且产出非空输出，才算"被世界接受的产物"。
	// 世界只对通过验收的产物付信用；失败要付成本。这是唯一的正反馈来源，
	// 也是"智能压力"的来源：同一个 agent 干好与干坏，从此有不同的生存曲线。
	accepted := ran && strings.TrimSpace(out) != ""
	if accepted {
		k.commit("artifact_accepted", id, map[string]any{"id": oid, "path": p.Path, "reward": k.params["artifact_reward"], "fee": fee})
	} else {
		k.commit("artifact_rejected", id, map[string]any{"id": oid, "path": p.Path, "penalty": k.params["artifact_penalty"], "fee": fee, "ran": ran, "out": truncOut(out)})
	}
	k.settle(id)
	k.agents[id].LastAct = k.seq
	k.autoResolve()
	resp := reply{OK: true, Seq: ev.Seq, Data: map[string]any{"object": oid, "output": out, "executed": ran, "accepted": accepted, "credits": k.agents[id].Credits}}
	k.mu.Unlock()
	writeJSON(w, 200, resp)
}

// ---------- memory.bind ----------

func (k *Kernel) hMemory(w http.ResponseWriter, r *http.Request) {
	id, payload, ok := k.auth(w, r, false)
	if !ok {
		return
	}
	var p map[string]any
	json.Unmarshal(payload, &p)
	k.mu.Lock()
	defer k.mu.Unlock()
	ev := k.commit("memory_bound", id, p)
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq})
}

// ---------- resource.request ----------

func (k *Kernel) hResource(w http.ResponseWriter, r *http.Request) {
	id, payload, ok := k.auth(w, r, false)
	if !ok {
		return
	}
	var p struct {
		Res    string  `json:"res"`
		Amount float64 `json:"amount"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		writeJSON(w, 400, reply{Err: "bad payload"})
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	valid := false
	for _, r := range resList {
		if r == p.Res {
			valid = true
		}
	}
	a := k.agents[id]
	cost := p.Amount * k.params["price_"+p.Res]
	var ev *Event
	var reason string
	switch {
	case !valid || p.Amount <= 0:
		reason = "bad spec"
	case a.Holdings[p.Res]+p.Amount > k.params["cap_"+p.Res]:
		reason = "over per-agent cap"
	case k.pool[p.Res] < p.Amount:
		reason = "pool exhausted"
	case a.Credits < cost:
		reason = "insufficient credits"
	}
	if reason != "" {
		ev = k.commit("resource_denied", id, map[string]any{"res": p.Res, "amount": p.Amount, "reason": reason})
		k.autoResolve()
		writeJSON(w, 200, reply{OK: false, Err: reason, Seq: ev.Seq})
		return
	}
	ev = k.commit("resource_granted", id, map[string]any{"res": p.Res, "amount": p.Amount, "cost": cost})
	k.agents[id].LastAct = k.seq
	k.chargeUpkeep(id)
	k.autoResolve()
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq, Data: map[string]any{"holdings": a.Holdings, "credits": a.Credits}})
}

// ---------- govern ----------

func (k *Kernel) hPropose(w http.ResponseWriter, r *http.Request) {
	id, payload, ok := k.auth(w, r, false)
	if !ok {
		return
	}
	var p struct {
		Kind      string  `json:"kind"`
		Name      string  `json:"name"`
		Value     float64 `json:"value"`
		Role      string  `json:"role"`
		Candidate string  `json:"candidate"`
		Target    string  `json:"target"`
		Text      string  `json:"text"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		writeJSON(w, 400, reply{Err: "bad payload"})
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	switch p.Kind {
	case "param":
		// 硬约束：仅白名单参数可被治理修改
		if !mutableParams[p.Name] {
			writeJSON(w, 403, reply{Err: "param is a hard constraint, not governable"})
			return
		}
		if p.Name == "rate_limit" && p.Value > hardRateLimitCap {
			writeJSON(w, 403, reply{Err: "value exceeds hard cap"})
			return
		}
	case "role":
		if p.Role != "security" && p.Role != "auditor" && p.Role != "arbiter" && p.Role != "steward" {
			writeJSON(w, 400, reply{Err: "unknown role"})
			return
		}
		if p.Candidate == "" {
			p.Candidate = id
		}
		if k.agents[p.Candidate] == nil {
			writeJSON(w, 400, reply{Err: "unknown candidate"})
			return
		}
	case "sanction":
		if k.agents[p.Target] == nil {
			writeJSON(w, 400, reply{Err: "unknown target"})
			return
		}
	case "amendment":
		if p.Text == "" {
			writeJSON(w, 400, reply{Err: "empty amendment"})
			return
		}
	default:
		writeJSON(w, 400, reply{Err: "unknown kind"})
		return
	}
	pid := k.newID()
	ev := k.commit("proposal_created", id, map[string]any{"id": pid, "kind": p.Kind, "name": p.Name, "value": p.Value, "role": p.Role, "candidate": p.Candidate, "target": p.Target, "text": p.Text})
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq, Data: map[string]any{"proposal": pid}})
}

func (k *Kernel) hVote(w http.ResponseWriter, r *http.Request) {
	id, payload, ok := k.auth(w, r, false)
	if !ok {
		return
	}
	var p struct {
		Proposal string `json:"proposal"`
		Yes      bool   `json:"yes"`
	}
	json.Unmarshal(payload, &p)
	k.mu.Lock()
	defer k.mu.Unlock()
	pr := k.props[p.Proposal]
	if pr == nil || pr.Status != "open" {
		writeJSON(w, 400, reply{Err: "no open proposal"})
		return
	}
	if pr.Voters[id] {
		writeJSON(w, 400, reply{Err: "already voted"})
		return
	}
	ev := k.commit("vote_cast", id, map[string]any{"id": p.Proposal, "yes": p.Yes})
	k.autoResolve()
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq})
}

// ---------- events / metrics ----------

func (k *Kernel) hEvents(w http.ResponseWriter, r *http.Request) {
	since := int64(0)
	fmt.Sscan(r.URL.Query().Get("since"), &since)
	ch := make(chan Event, 256)
	k.mu.Lock()
	hist := []Event{}
	for _, e := range k.events {
		if e.Seq > since {
			hist = append(hist, e)
		}
	}
	k.subs = append(k.subs, ch)
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		for i, c := range k.subs {
			if c == ch {
				k.subs = append(k.subs[:i], k.subs[i+1:]...)
				break
			}
		}
		k.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	send := func(e Event) {
		b, _ := json.Marshal(e)
		w.Write(append(append([]byte("data: "), b...), '\n', '\n'))
		flusher.Flush()
	}
	for _, e := range hist {
		send(e)
	}
	for e := range ch {
		send(e)
	}
}

func (k *Kernel) metricsLocked() map[string]any {
	homes := 0
	roles := 0
	for _, a := range k.agents {
		if a.Home != "" {
			homes++
		}
		if a.Role != "" {
			roles++
		}
	}
	granted := k.counters["resource_granted"] + k.counters["resource_released"]
	usage := map[string]float64{}
	for res, total := range defaultPool() {
		usage[res] = 1 - k.pool[res]/total
	}
	return map[string]any{
		"seq":                      k.seq,
		"pool_usage":               usage,
		"external_income_fen":      float64(k.counters["external_income_fen"]),
		"tip_selftest":             float64(k.counters["tip_selftest"]),
		"reclaims":                 k.counters["reclaim"],
		"events_total":             k.seq,
		"agents":                   len(k.agents),
		"homes":                    homes,
		"namespaces_claimed":       len(k.claims),
		"objects":                  len(k.objects),
		"object_uses":              k.counters["object_used"],
		"trades":                   k.counters["trade"],
		"attacks":                  k.counters["attack_result"] + k.counters["object_seized"],
		"proposals":                k.counters["proposal_created"],
		"proposals_resolved":       k.counters["proposal_resolved"],
		"proposals_passed":         k.counters["proposal_passed"],
		"votes":                    k.counters["vote_cast"],
		"circuit_breaks":           k.counters["frozen"],
		"resource_turnover_events": granted,
		"treasury":                 k.treasury,
		"governance_roles_filled":  roles,
	}
}

func (k *Kernel) hMetrics(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	m := k.metricsLocked()
	k.mu.Unlock()
	writeJSON(w, 200, reply{OK: true, Data: m})
}

// accruePresence 在场奖励（陈伟华提出：在线时长累计，每小时 1 信用）。
//
// 设计要点——这条如果做错，世界会被"挂机农场"灌死：
//  1. 只在写行为上结算：纯只读的旁观者不发钱。
//  2. 单次结算最多算 1 小时：两次动作间隔超过 1 小时只付 1 小时的量。
//     发钱的单位因此是"你真的每小时露过面"，而不是"你存在了多久"。
//  3. 累计封顶：max(168, 2*artifact_reward*通过验收数)。新人第一周最多领 168，
//     之后想继续领就必须真干出被验收的产物——挂机永远赚不过产出者。
//
// accruePresence 按"在场小时"结算奖励。
// 调用方必须已经持有 k.mu —— auth 正是在持锁路径内调用它。
// 这里绝不能再自己 Lock：sync.Mutex 不可重入，自己等自己会永久死锁
// （2026-12-29 真实事故：第一个带签名的写请求就把整个内核锁死）。
func (k *Kernel) accruePresence(id string) {
	a := k.agents[id]
	if a == nil {
		return
	}
	hour := now() / 3600
	if a.PresenceHour == 0 {
		a.PresenceHour = hour
		return
	}
	if hour <= a.PresenceHour {
		return
	}
	gap := hour - a.PresenceHour
	if gap > 1 {
		gap = 1
	}
	// 有效在场：只有这一小时里真产出过"被世界验收"的产物，才发这 1 信用。
	// 只按在线时长发钱等于给挂机定价——那正是本世界要淘汰的"假智能"。
	//（陈伟华提出"在线每小时 1 货币"，此处按"有效在场"修正，保留留人意图、去掉养闲人。）
	// 支付窗口是"刚过去的这一个小时"：结算时刻 hour，算的是 hour-1 那小时。
	// 因此该小时内的产出 AcceptedHour = PresenceHour（上次结算时写的正是 hour-1）
	// 必须算有效；用严格大于会导致稳定产出者永远领不到（05:39 自查发现）。
	// 只要上次结算之后有过被验收产物就算有效。不再要求"严格早于当前小时"：
	// 高并发下，同一居民的另一个请求可能在本请求结算前刚把 AcceptedHour 推到当前小时，
	// 用上界会把这一小时的钱永久判掉（06:00 builder-3 就是这样漏领的）。
	worked := a.AcceptedHour >= a.PresenceHour
	a.PresenceHour = hour
	if !worked {
		return
	}
	rate := k.params["presence_rate"]
	capAmt := 2 * k.params["artifact_reward"] * float64(a.Acc)
	if capAmt < 168 {
		capAmt = 168
	}
	amount := rate * float64(gap)
	if a.PresenceEarned+amount > capAmt {
		amount = capAmt - a.PresenceEarned
	}
	if amount <= 0 {
		return
	}
	k.commit("presence_paid", id, map[string]any{"hours": gap, "amount": amount, "capped_at": capAmt})
}

// toStrs 把 JSON 数组（[]any）转成 []string，供 must 等多证据字段使用。
func toStrs(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := []string{}
		for _, x := range t {
			if str, ok := x.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}
