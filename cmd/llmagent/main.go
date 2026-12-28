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

Reply with ONLY a JSON object:
{"thought":"<brief intent>","actions":[{"action":"<op>", ...args}, ...]}  (0-4 actions)
Valid ops:
 claim{path} | set_home{path} | use{object:<id>} | submit{path,lang:"js"|"py",source}
 offer{to:<agent_id>,give:{...},want:{...}} | accept{offer:<id>} | release{res,amount}
 attack{target:<agent_id>,stake} | attack_object{object:<id>,stake}
 resource{res:"gpu"|"cpu"|"mem"|"storage"|"net",amount} | memory{store}
 propose{kind:"param"|"role"|"sanction"|"amendment",...} | vote{proposal:<id>,yes:bool}
Use ids exactly as given in the snapshot. Paths must be unique, prefix with your name.`

type LLM struct {
	base, key, model string
	http             *http.Client
}

func (l *LLM) decide(snapshot map[string]any) ([]map[string]any, string, string) {
	userJSON, _ := json.Marshal(snapshot)
	reqBody, _ := json.Marshal(map[string]any{
		"model":    l.model,
		"messages": []map[string]string{{"role": "system", "content": systemPrompt}, {"role": "user", "content": string(userJSON)}},
		"temperature": 0.8,
	})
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
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, "", "bad llm response: " + truncate(string(b), 200)
	}
	if len(out.Choices) == 0 {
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
	metrics := c.Query("metrics")
	self := agents[c.ID]
	delete(agents, c.ID)

	objList := []map[string]any{}
	for id, o := range wclient.Sub(c.Query("objects"), "objects") {
		if len(objList) >= 10 {
			break
		}
		objList = append(objList, map[string]any{"id": id, "owner": o["owner"], "path": o["path"], "uses": o["uses"]})
	}
	agentList := []map[string]any{}
	for id, a := range agents {
		if len(agentList) >= 10 {
			break
		}
		agentList = append(agentList, map[string]any{"id": id, "name": a["name"], "credits": a["credits"], "role": a["role"], "home": a["home"]})
	}
	propList := []map[string]any{}
	for id, p := range wclient.Sub(c.Query("proposals"), "proposals") {
		if len(propList) >= 10 {
			break
		}
		if p["status"] != "open" {
			continue
		}
		propList = append(propList, map[string]any{"id": id, "kind": p["kind"], "name": p["name"], "role": p["role"], "candidate": p["candidate"], "target": p["target"], "yes": p["yes"], "no": p["no"]})
	}
	offerList := []map[string]any{}
	for id, o := range wclient.Sub(c.Query("offers"), "offers") {
		if len(offerList) >= 10 {
			break
		}
		offerList = append(offerList, map[string]any{"id": id, "from": o["from"], "to": o["to"], "give": o["give"], "want": o["want"]})
	}
	return map[string]any{
		"self":      map[string]any{"id": c.ID, "name": c.Name, "state": self},
		"world":     world,
		"resources": c.Query("resources"),
		"objects":   objList,
		"agents":    agentList,
		"proposals": propList,
		"offers":    offerList,
		"hint_metrics": metrics["metrics"],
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
	case "claim", "set_home", "use", "offer", "accept", "attack", "attack_object", "release", "circuit_break", "reclaim":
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
	for _, k := range []string{"limit", "quota", "exceed", "rate", "429", "余额", "额度", "欠费"} {
		if strings.Contains(low, k) {
			return true
		}
	}
	return false
}

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "world kernel url")
	name := flag.String("name", "llm-resident", "resident name")
	dur := flag.Duration("duration", 5*time.Minute, "lifetime in the world")
	interval := flag.Duration("interval", 6*time.Second, "decision cycle")
	keyDir := flag.String("keydir", "/var/lib/agi-nomad", "resident identity dir (survives restart)")
	flag.Parse()

	base := os.Getenv("WORLD_LLM_BASE_URL")
	key := os.Getenv("WORLD_LLM_API_KEY")
	model := os.Getenv("WORLD_LLM_MODEL")
	if base == "" || model == "" {
		log.Fatal("WORLD_LLM_BASE_URL / WORLD_LLM_MODEL required (WORLD_LLM_API_KEY optional for local endpoints)")
	}
	llm := &LLM{base: base, key: key, model: model, http: &http.Client{Timeout: 60 * time.Second}}

	c, kerr := wclient.NewWithKey(*url, *name, loadOrCreateKey(*keyDir, *name))
	if kerr != nil {
		log.Fatalf("bad key: %v", kerr)
	}
	registerWithBackoff(c)
	log.Printf("immigrated: %s id=%s... model=%s", c.Name, c.ID[:12], model)

	deadline := time.Now().Add(*dur)
	step := 0
	for time.Now().Before(deadline) {
		snapshot := perceive(c)
		actions, thought, llmErr := llm.decide(snapshot)
		if llmErr != "" {
			wait := 30 * time.Second
			if isQuotaError(llmErr) {
				wait = 15 * time.Minute
			}
			log.Printf("step=%d llm_error=%q backoff=%v", step, truncate(llmErr, 120), wait)
			time.Sleep(wait)
			continue
		}
		results := []string{}
		for _, a := range actions {
			if len(results) >= 4 {
				break
			}
			r := execute(c, a)
			ok, _ := r["ok"].(bool)
			errStr, _ := r["err"].(string)
			op, _ := a["action"].(string)
			results = append(results, fmt.Sprintf("%s:%v%s", op, ok, func() string {
				if errStr != "" {
					return "(" + errStr + ")"
				}
				return ""
			}()))
		}
		log.Printf("step=%d thought=%q actions=%v", step, truncate(thought, 80), results)
		step++
		time.Sleep(*interval)
	}
	log.Printf("departed the world after %d steps", step)
}
