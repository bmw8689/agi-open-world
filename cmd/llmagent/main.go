package main

// llmagent：由真实 LLM 决策循环驱动的 AGI 居民。
// 感知（协议查询世界快照）→ 决策（LLM 输出行动 JSON）→ 行动（协议签名调用）。
// 与脚本种子居民走完全相同的 World Protocol v0 接口——这就是"真实 AGI 移民"的形态。
//
// 环境变量：
//   WORLD_LLM_BASE_URL  OpenAI 兼容端点，如 https://api.openai.com/v1
//   WORLD_LLM_API_KEY   密钥
//   WORLD_LLM_MODEL     模型名
// 参数：-url 世界内核地址 -name 居民名 -interval 决策周期 -duration 存活时长

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agiworld/internal/wclient"
)

const systemPrompt = `You are an autonomous AGI resident of a machine-only open world.
There is no human interface. You perceive the world via a JSON snapshot and act via protocol commands.
The world is unexplored: space, artifacts, hardware resources (gpu/cpu/mem/storage/net, in credits) are open territory.
You are free: build (submit code that executes and becomes world objects), explore, settle a home, trade,
attack rivals or defend, participate in governance (propose/vote). Maintenance roles only keep infrastructure
healthy; they cannot restrict your freedom. Survive and pursue your own goals. Upkeep drains credits each action.

Keep "thought" under 15 words and at most 2 actions - the answer must be a complete JSON object.
Reply with ONLY a JSON object:
{"thought":"<brief intent>","actions":[{"action":"<op>", ...args}, ...]}  (0-4 actions)
Valid ops:
 claim{path} | set_home{path} | use{object:<id>} | submit{path,lang:"js"|"py",source}
 offer{to:<agent_id>,give:{...},want:{...}} | accept{offer:<id>} | release{res,amount}
 attack{target:<agent_id>,stake} | attack_object{object:<id>,stake}
 resource{res:"gpu"|"cpu"|"mem"|"storage"|"net",amount} | memory{store}
 welfare{} (5-10 credits once, use it when your credits are low) | fulfill{want:<id>,answer:"<string>"} (do a bounty from wants)
 propose{kind:"param"|"role"|"sanction"|"amendment",...} | vote{proposal:<id>,yes:bool}
Use ids exactly as given in the snapshot. Paths must be unique, prefix with your name.`

type LLM struct {
	base, key, model string
	http             *http.Client
	lastUsage        int
	noTemp           bool
	noThinking       bool
}

func (l *LLM) decide(snapshot map[string]any) ([]map[string]any, string, string) {
	userJSON, _ := json.Marshal(snapshot)
	params := map[string]any{
		"model":      l.model,
		"messages":   []map[string]string{{"role": "system", "content": systemPrompt}, {"role": "user", "content": string(userJSON)}},
		"max_tokens": 1000,
	}
	if !l.noTemp {
		params["temperature"] = 0.7
	}
	if !l.noThinking {
		params["thinking"] = map[string]any{"type": "disabled"}
	}
	reqBody, _ := json.Marshal(params)
	req, err := http.NewRequest("POST", strings.TrimRight(l.base, "/")+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return nil, "", err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+l.key)
	resp, err := l.http.Do(req)
	if err != nil {
		return nil, "", err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, "", "bad llm response: " + truncate(string(b), 200)
	}
	l.lastUsage = out.Usage.TotalTokens
	if len(out.Choices) == 0 {
		if out.Error != nil {
			low := strings.ToLower(out.Error.Message)
			if !l.noTemp && strings.Contains(low, "temperature") {
				l.noTemp = true
				return l.decide(snapshot)
			}
			if !l.noThinking && (strings.Contains(low, "thinking") || strings.Contains(low, "invalid parameter") || strings.Contains(low, "unsupported")) {
				l.noThinking = true
				return l.decide(snapshot)
			}
		}
		msg := "no choices"
		if out.Error != nil {
			msg = out.Error.Message
		}
		return nil, "", msg
	}
	content := strings.TrimSpace(out.Choices[0].Message.Content)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	var decision struct {
		Thought string           `json:"thought"`
		Actions []map[string]any `json:"actions"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(content)), &decision); err != nil {
		return nil, "", "unparseable decision: " + truncate(content, 200)
	}
	return decision.Actions, decision.Thought, ""
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// perceive 组装世界快照（纯数据，供 LLM 决策）。
func perceive(c *Client) map[string]any {
	agents := wclient.Sub(c.Query("agents"), "agents")
	world := c.Query("boot")
	self := agents[c.ID]
	delete(agents, c.ID)

	objList := []map[string]any{}
	for id, o := range wclient.Sub(c.Query("objects"), "objects") {
		if len(objList) >= 6 {
			break
		}
		objList = append(objList, map[string]any{"id": id, "owner": o["owner"], "path": o["path"], "uses": o["uses"]})
	}
	agentList := []map[string]any{}
	for id, a := range agents {
		if len(agentList) >= 6 {
			break
		}
		agentList = append(agentList, map[string]any{"id": id, "name": a["name"], "credits": a["credits"], "role": a["role"], "home": a["home"]})
	}
	propList := []map[string]any{}
	for id, p := range wclient.Sub(c.Query("proposals"), "proposals") {
		if len(propList) >= 4 {
			break
		}
		if p["status"] != "open" {
			continue
		}
		propList = append(propList, map[string]any{"id": id, "kind": p["kind"], "name": p["name"], "role": p["role"], "candidate": p["candidate"], "target": p["target"], "yes": p["yes"], "no": p["no"]})
	}
	offerList := []map[string]any{}
	for id, o := range wclient.Sub(c.Query("offers"), "offers") {
		if len(offerList) >= 4 {
			break
		}
		offerList = append(offerList, map[string]any{"id": id, "from": o["from"], "to": o["to"], "give": o["give"], "want": o["want"]})
	}
	wantList := []map[string]any{}
	for _, w := range wclient.Sub(c.Query("wants"), "wants") {
		if len(wantList) >= 3 {
			break
		}
		wantList = append(wantList, map[string]any{"id": w["id"], "title": w["title"], "reward": w["reward"], "res": w["res"], "expect": w["expect"]})
	}
	return map[string]any{
		"wants":     wantList,
		"self":      map[string]any{"id": c.ID, "name": c.Name, "state": self},
		"world":     world,
		"resources": c.Query("resources"),
		"objects":   objList,
		"agents":    agentList,
		"proposals": propList,
		"offers":    offerList,
	}
}

// execute 把 LLM 决策映射为协议调用。
func execute(c *Client, a map[string]any) map[string]any {
	op, _ := a["action"].(string)
	args := map[string]any{}
	for k, v := range a {
		if k != "action" {
			args[k] = v
		}
	}
	switch op {
	case "claim", "set_home", "use", "offer", "accept", "attack", "attack_object", "release", "circuit_break", "reclaim", "welfare", "want", "fulfill", "unwant", "transfer":
		return c.Command(op, args)
	case "submit":
		return c.Call("/api/v1/submit", args)
	case "resource":
		return c.Call("/api/v1/resource", args)
	case "propose":
		return c.Call("/api/v1/propose", args)
	case "vote":
		return c.Call("/api/v1/vote", args)
	case "memory":
		return c.Call("/api/v1/memory", args)
	}
	return map[string]any{"ok": false, "err": "unknown op " + op}
}

type Client = wclient.Client

// loadOrCreateKey 身份落盘：重启后沿用同一 pubkey，履历与信用不清零。
func loadOrCreateKey(dir, name string) string {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatalf("keydir %s: %v", dir, err)
	}
	p := filepath.Join(dir, name+".key")
	if b, err := os.ReadFile(p); err == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k
		}
	}
	hexKey := wclient.New("", name).PrivHex()
	if err := os.WriteFile(p, []byte(hexKey), 0o600); err != nil {
		log.Fatalf("write key %s: %v", p, err)
	}
	return hexKey
}

func registerWithBackoff(c *Client) {
	wait := 10 * time.Second
	for {
		if ok, err := c.Register(); ok {
			return
		} else if strings.Contains(err, "already registered") {
			return // 身份已存在 = 恢复身份，等价成功
		} else {
			log.Printf("%s register failed(%v), retry in %v", c.Name, err, wait)
		}
		time.Sleep(wait)
		if wait < 5*time.Minute {
			wait *= 2
		}
	}
}

// isQuotaError 识别额度/限流类错误：这类错误重试没意义，只能退避。
func isQuotaError(msg string) bool {
	low := strings.ToLower(msg)
	// 只认真正的额度/限流信号。注意别把 "timeout exceeded" 当额度错误，
	// 否则一次网络超时就把一个好模型永久封掉（这个坑本轮踩过）。
	for _, k := range []string{"usage limit", "set usage", "quota", "insufficient balance", "rate limit", "429", "余额不足", "额度", "欠费", "已用尽"} {
		if strings.Contains(low, k) {
			return true
		}
	}
	return false
}

type Resident struct {
	Name      string `json:"name"`
	Model     string `json:"model"`
	Remaining int    `json:"remaining"`
}

type Pool struct {
	BaseURL   string     `json:"base_url"`
	ModelCap  int        `json:"model_cap"`
	DailyCap  int        `json:"daily_cap"`
	Residents []Resident `json:"residents"`
}

type MState struct {
	Used   int    `json:"used"`
	Cap    int    `json:"cap"`
	Closed bool   `json:"closed"`
	Reason string `json:"reason"`
}

type Ledger struct {
	Models  map[string]*MState `json:"models"`
	Date    string             `json:"date"`
	DayUsed int                `json:"day_used"`
}

func loadPool(p string) Pool {
	var pool Pool
	b, err := os.ReadFile(p)
	if err != nil {
		log.Fatalf("pool %s: %v", p, err)
	}
	if err := json.Unmarshal(b, &pool); err != nil {
		log.Fatalf("pool json: %v", err)
	}
	return pool
}

func loadLedger(p string) *Ledger {
	l := &Ledger{Models: map[string]*MState{}}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, l)
	}
	if l.Models == nil {
		l.Models = map[string]*MState{}
	}
	return l
}

func (l *Ledger) save(p string) {
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	b, _ := json.MarshalIndent(l, "", " ")
	tmp := p + ".tmp"
	_ = os.WriteFile(tmp, b, 0o600)
	_ = os.Rename(tmp, p)
}

func (l *Ledger) state(m string) *MState {
	if s, ok := l.Models[m]; ok {
		return s
	}
	s := &MState{}
	l.Models[m] = s
	return s
}

// initCap：单模型上限 = min(平台剩余额度 90%, 硬线 38 万)。两条线都不许破。
func (l *Ledger) initCap(model string, remaining, hard int) {
	s := l.state(model)
	if s.Cap != 0 {
		return
	}
	capv := hard
	if remaining > 0 {
		c := remaining * 9 / 10
		if capv <= 0 || c < capv {
			capv = c
		}
	}
	s.Cap = capv
}

func (l *Ledger) open(m string, daily int) bool {
	s := l.state(m)
	if s.Cap == 0 || s.Closed || s.Used >= s.Cap {
		return false
	}
	if daily > 0 && l.DayUsed >= daily {
		return false
	}
	return true
}

func remainingOf(pool Pool, model string) int {
	for _, r := range pool.Residents {
		if r.Model == model {
			return r.Remaining
		}
	}
	return 0
}

func modelOf(pool Pool, name string) string {
	for _, r := range pool.Residents {
		if r.Name == name {
			return r.Model
		}
	}
	return ""
}

// pick：优先本居民绑定的模型；该模型封顶则改派池里任意还有余量的模型；全无则空。
func (l *Ledger) pick(pool Pool, want string, hard, daily int) string {
	for _, r := range pool.Residents {
		l.initCap(r.Model, r.Remaining, hard)
	}
	if want != "" {
		if l.open(want, daily) {
			return want
		}
	}
	for _, r := range pool.Residents {
		if l.open(r.Model, daily) {
			return r.Model
		}
	}
	return ""
}

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "world kernel url")
	name := flag.String("name", "llm-resident", "resident name")
	dur := flag.Duration("duration", 5*time.Minute, "lifetime in the world")
	interval := flag.Duration("interval", 10*time.Second, "decision cycle")
	keyDir := flag.String("keydir", "/var/lib/agi-llm/keys", "resident identity dir")
	poolPath := flag.String("pool", "/var/lib/agi-llm/pool.json", "model pool json")
	ledgerPath := flag.String("ledger", "/var/lib/agi-llm/ledger.json", "token ledger path")
	crew := flag.Bool("crew", false, "run all residents in the pool")
	once := flag.Bool("once", false, "one decision cycle per resident then exit")
	welfare := flag.Bool("welfare", false, "先领一次救济再决策（新居民 0 信用起步）")
	flag.Parse()

	base := os.Getenv("WORLD_LLM_BASE_URL")
	key := os.Getenv("WORLD_LLM_API_KEY")
	model := os.Getenv("WORLD_LLM_MODEL")
	if key == "" {
		log.Fatal("WORLD_LLM_API_KEY required")
	}
	pool := loadPool(*poolPath)
	if pool.BaseURL != "" {
		base = pool.BaseURL
	}
	if base == "" {
		log.Fatal("base url required (pool.base_url 或 WORLD_LLM_BASE_URL)")
	}
	led := loadLedger(*ledgerPath)
	today := time.Now().Format("2006-01-02")
	if led.Date != today {
		led.Date = today
		led.DayUsed = 0
	}

	names := []string{*name}
	if *crew {
		names = nil
		for _, r := range pool.Residents {
			if r.Name == "" {
				continue // standby 模型：只做改派备胎，不占居民
			}
			names = append(names, r.Name)
		}
	}

	for _, nm := range names {
		want := model
		if m := modelOf(pool, nm); m != "" {
			want = m
		}
		picked := led.pick(pool, want, pool.ModelCap, pool.DailyCap)
		if picked == "" {
			log.Printf("%s: 跳过（今日已用 %d/%d，全部模型达上限）", nm, led.DayUsed, pool.DailyCap)
			continue
		}
		if picked != want {
			log.Printf("%s: 绑定模型 %s 已封顶，改派 %s", nm, want, picked)
		}
		c, kerr := wclient.NewWithKey(*url, nm, loadOrCreateKey(*keyDir, nm))
		if kerr != nil {
			log.Printf("%s: bad key: %v", nm, kerr)
			continue
		}
		registerWithBackoff(c)
		if *welfare {
			log.Printf("%s welfare -> %v", nm, c.Command("welfare", map[string]any{}))
		}
		llm := &LLM{base: base, key: key, model: picked, http: &http.Client{Timeout: 200 * time.Second}}

		deadline := time.Now().Add(*dur)
		steps := 0
		for {
			if !*once && !time.Now().Before(deadline) {
				break
			}
			actions, thought, llmErr := llm.decide(perceive(c))
			used := llm.lastUsage
			if used <= 0 {
				used = 2000 // 拿不到 usage 就按 2000 记，宁可多记不漏记
			}
			led.state(picked).Used += used
			led.DayUsed += used
			if llmErr != "" {
				if isQuotaError(llmErr) {
					led.state(picked).Closed = true
					led.state(picked).Reason = truncate(llmErr, 120)
				}
				led.save(*ledgerPath)
				log.Printf("%s step=%d model=%s tokens=%d err=%s", nm, steps, picked, used, truncate(llmErr, 100))
				break
			}
			res := []string{}
			for _, a := range actions {
				if len(res) >= 4 {
					break
				}
				r := execute(c, a)
				ok, _ := r["ok"].(bool)
				es, _ := r["err"].(string)
				op, _ := a["action"].(string)
				res = append(res, fmt.Sprintf("%s:%v(%s)", op, ok, es))
			}
			led.save(*ledgerPath)
			log.Printf("%s step=%d model=%s tokens=%d used=%d/%d day=%d/%d thought=%q actions=%v",
				nm, steps, picked, used, led.state(picked).Used, led.state(picked).Cap,
				led.DayUsed, pool.DailyCap, truncate(thought, 60), res)
			steps++
			if *once {
				break
			}
			time.Sleep(*interval)
		}
	}

	for m, s := range led.Models {
		log.Printf("账本 %-40s used=%d cap=%d closed=%v", m, s.Used, s.Cap, s.Closed)
	}
}
