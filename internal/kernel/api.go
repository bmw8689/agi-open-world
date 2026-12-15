package kernel

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

func hash(b []byte) []byte { h := sha256.Sum256(b); return h[:] }

func timeNow() int64 { return time.Now().Unix() }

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
	mux.HandleFunc("GET /{$}", k.hPortal)
	mux.HandleFunc("GET /protocol", k.hProtocol)
	return mux
}

type reply struct {
	OK    bool           `json:"ok"`
	Err   string         `json:"err,omitempty"`
	Seq   int64          `json:"seq,omitempty"`
	Data  map[string]any `json:"data,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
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
	if math.Abs(float64(timeNow()-env.Ts)) > 300 {
		writeJSON(w, 401, reply{Err: "stale ts"})
		return "", nil, false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.nonces[env.Nonce] {
		writeJSON(w, 401, reply{Err: "replay"})
		return "", nil, false
	}
	if !VerifySig(id, &env) {
		writeJSON(w, 401, reply{Err: "bad signature"})
		return "", nil, false
	}
	k.nonces[env.Nonce] = true
	if _, ok := k.agents[id]; !ok {
		writeJSON(w, 403, reply{Err: "not registered"})
		return "", nil, false
	}
	if !allowFrozen && k.isFrozen(id) {
		writeJSON(w, 423, reply{Err: "frozen"})
		return "", nil, false
	}
	if !k.checkRate(id) {
		writeJSON(w, 429, reply{Err: "rate limited"})
		return "", nil, false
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
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.Pubkey == "" {
		writeJSON(w, 400, reply{Err: "bad payload"})
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if !VerifySig(p.Pubkey, &env) {
		writeJSON(w, 401, reply{Err: "bad signature"})
		return
	}
	if _, ok := k.agents[p.Pubkey]; ok {
		writeJSON(w, 409, reply{Err: "already registered"})
		return
	}
	env.Nonce = env.Nonce + ":reg"
	k.nonces[env.Nonce] = true
	ev := k.commit("registered", p.Pubkey, map[string]any{"name": p.Name})
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq, Data: map[string]any{"id": p.Pubkey, "credits": k.agents[p.Pubkey].Credits}})
}

func (k *Kernel) hQuery(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	json.NewDecoder(r.Body).Decode(&raw)
	if pp, ok := raw["payload"]; ok {
		var p struct {
			Scope string `json:"scope"`
		}
		json.Unmarshal(pp, &p)
		k.hQueryScope(w, p.Scope)
		return
	}
	var p struct {
		Scope string `json:"scope"`
	}
	json.Unmarshal(mustJSON(raw), &p)
	k.hQueryScope(w, p.Scope)
}

func (k *Kernel) hQueryScope(w http.ResponseWriter, scope string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	d := map[string]any{}
	switch scope {
	case "map":
		d["claims"] = k.claims
	case "agents":
		d["agents"] = k.agents
	case "objects":
		d["objects"] = k.objects
	case "offers":
		d["offers"] = k.offers
	case "resources":
		d["pool"] = k.pool
		d["treasury"] = k.treasury
	case "proposals":
		d["proposals"] = k.props
	case "params":
		d["params"] = k.params
	case "metrics":
		d["metrics"] = k.metricsLocked()
	default:
		d["seq"] = k.seq
		d["populated"] = len(k.agents)
		d["namespaces"] = len(k.claims)
	}
	writeJSON(w, 200, reply{OK: true, Data: d})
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
	defer k.mu.Unlock()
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
		o := k.objects[str(p, "object")]
		if o == nil {
			err = "no such object"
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
		err = "unknown op"
	}
	if err != "" {
		writeJSON(w, 400, reply{Err: err})
		return
	}
	// 持有资源的管理费（稀缺性来源）
	k.agents[id].LastAct = k.seq
	k.chargeUpkeep(id)
	k.autoResolve()
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq})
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
	cost := k.params["upkeep_rate"] * k.holdingsValue(a)
	if cost <= 0 {
		return
	}
	a.Credits -= cost
	if a.Credits < 0 {
		for res, amt := range a.Holdings {
			refund := amt * k.params["price_"+res] * 0.9
			k.commit("resource_released", id, map[string]any{"res": res, "amount": amt, "refund": refund, "forced": true})
		}
		if a.Credits < 0 {
			a.Credits = 0
		}
	}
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
	defer k.mu.Unlock()
	if _, taken := k.claims[p.Path]; taken {
		writeJSON(w, 409, reply{Err: "path occupied"})
		return
	}
	out, ran := runSandbox(p.Lang, p.Source)
	oid := k.newID()
	k.claims[p.Path] = &Claim{Owner: id, Ts: now()}
	ev := k.commit("object_created", id, map[string]any{"id": oid, "path": p.Path, "lang": p.Lang, "source": p.Source, "out": out, "ran": ran})
	k.agents[id].LastAct = k.seq
	k.autoResolve()
	writeJSON(w, 200, reply{OK: true, Seq: ev.Seq, Data: map[string]any{"object": oid, "output": out, "executed": ran}})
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
		"seq": k.seq,
		"pool_usage": usage,
		"reclaims": k.counters["reclaim"],
		"events_total": k.seq,
		"agents": len(k.agents),
		"homes": homes,
		"namespaces_claimed": len(k.claims),
		"objects": len(k.objects),
		"object_uses": k.counters["object_used"],
		"trades": k.counters["trade"],
		"attacks": k.counters["attack_result"] + k.counters["object_seized"],
		"proposals": k.counters["proposal_created"],
		"proposals_resolved": k.counters["proposal_resolved"],
		"proposals_passed": k.counters["proposal_passed"],
		"votes": k.counters["vote_cast"],
		"circuit_breaks": k.counters["frozen"],
		"resource_turnover_events": granted,
		"treasury": k.treasury,
		"governance_roles_filled": roles,
	}
}

func (k *Kernel) hMetrics(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	writeJSON(w, 200, reply{OK: true, Data: k.metricsLocked()})
}
