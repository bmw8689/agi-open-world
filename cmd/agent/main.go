package main

// 种子 AGI 客户端：通过 World Protocol v0 接入世界的居民。
// 角色：builder(建造) / trader(交易) / raider(掠夺) / governor(治理)。
// Phase 0 用脚本策略模拟 AGI 决策循环；真实 AGI 按同一协议移民即可替换。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"time"
)

type Client struct {
	url  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	id   string
	name string
	http *http.Client
}

func NewClient(url, name string) *Client {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	return &Client{url: url, pub: pub, priv: priv, id: hex.EncodeToString(pub), name: name, http: &http.Client{Timeout: 10 * time.Second}}
}

func (c *Client) call(path string, payload any) map[string]any {
	pj, _ := json.Marshal(payload)
	nonce := make([]byte, 8)
	rand.Read(nonce)
	nonceHex := hex.EncodeToString(nonce)
	ts := time.Now().Unix()
	msg, _ := json.Marshal(struct {
		Ts      int64           `json:"ts"`
		Nonce   string          `json:"nonce"`
		Payload json.RawMessage `json:"payload"`
	}{ts, nonceHex, json.RawMessage(pj)})
	h := sha256.Sum256(msg)
	sig := ed25519.Sign(c.priv, h[:])
	body, _ := json.Marshal(struct {
		Agent   string          `json:"agent"`
		Ts      int64           `json:"ts"`
		Nonce   string          `json:"nonce"`
		Payload json.RawMessage `json:"payload"`
		Sig     string          `json:"sig"`
	}{c.id, ts, nonceHex, json.RawMessage(pj), hex.EncodeToString(sig)})
	resp, err := c.http.Post(c.url+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return map[string]any{"ok": false, "err": err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(b, &out)
	return out
}

func mustMarshal(v any) []byte { b, _ := json.Marshal(v); return b }

func (c *Client) register() {
	r := c.call("/api/v1/register", map[string]any{"pubkey": c.id, "name": c.name})
	if r["ok"] != true {
		log.Fatalf("%s register failed: %v", c.name, r["err"])
	}
}

// ---------- 查询辅助 ----------

func (c *Client) agents() map[string]map[string]any {
	r := c.call("/api/v1/query", map[string]any{"scope": "agents"})
	out := map[string]map[string]any{}
	if d, ok := r["data"].(map[string]any); ok {
		if m, ok := d["agents"].(map[string]any); ok {
			for k, v := range m {
				b, _ := json.Marshal(v)
				var a map[string]any
				json.Unmarshal(b, &a)
				out[k] = a
			}
		}
	}
	return out
}

func pickRandom[T any](m map[string]T) (string, T) {
	var zero T
	if len(m) == 0 {
		return "", zero
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(keys))))
	k := keys[n.Int64()]
	return k, m[k]
}

func credits(a map[string]any) float64 {
	if f, ok := a["credits"].(float64); ok {
		return f
	}
	return 0
}

// ---------- 角色行为 ----------

func artifactSource(name string) string {
	return fmt.Sprintf(`console.log("artifact by %s"); let s=0; for(let i=0;i<10;i++) s+=i*i; console.log("sum="+s);`, name)
}

func runBuilder(c *Client, stop <-chan struct{}) {
	c.call("/api/v1/command", map[string]any{"op": "claim", "path": "r/" + c.name})
	c.call("/api/v1/command", map[string]any{"op": "set_home", "path": "r/" + c.name})
	c.call("/api/v1/memory", map[string]any{"store": "mem://" + c.id[:16], "desc": map[string]any{"kind": "episodic"}})
	c.call("/api/v1/resource", map[string]any{"res": "cpu", "amount": 8})
	c.call("/api/v1/resource", map[string]any{"res": "gpu", "amount": 2})
	i := 0
	for {
		select {
		case <-stop:
			return
		case <-time.After(700 * time.Millisecond):
		}
		switch i % 4 {
		case 0:
			c.call("/api/v1/command", map[string]any{"op": "claim", "path": fmt.Sprintf("r/%s/plot%d", c.name, i)})
		case 1:
			c.call("/api/v1/submit", map[string]any{"path": fmt.Sprintf("r/%s/building%d", c.name, i), "lang": "js", "source": artifactSource(c.name)})
		case 2:
			r := c.call("/api/v1/query", map[string]any{"scope": "objects"})
			if d, ok := r["data"].(map[string]any); ok {
				objs := map[string]map[string]any{}
				b, _ := json.Marshal(d["objects"])
				json.Unmarshal(b, &objs)
				if id, o := pickRandom(objs); id != "" && o["owner"] != c.id {
					c.call("/api/v1/command", map[string]any{"op": "use", "object": id})
				}
			}
		case 3:
			c.call("/api/v1/resource", map[string]any{"res": "mem", "amount": 16})
		}
		i++
	}
}

func runTrader(c *Client, stop <-chan struct{}) {
	c.call("/api/v1/command", map[string]any{"op": "claim", "path": "r/" + c.name})
	c.call("/api/v1/command", map[string]any{"op": "set_home", "path": "r/" + c.name})
	c.call("/api/v1/resource", map[string]any{"res": "storage", "amount": 100})
	for {
		select {
		case <-stop:
			return
		case <-time.After(900 * time.Millisecond):
		}
		// 接受指向自己的要约
		r := c.call("/api/v1/query", map[string]any{"scope": "offers"})
		if d, ok := r["data"].(map[string]any); ok {
			offers := map[string]map[string]any{}
			b, _ := json.Marshal(d["offers"])
			json.Unmarshal(b, &offers)
			for id, o := range offers {
				if o["to"] == c.id {
					c.call("/api/v1/command", map[string]any{"op": "accept", "offer": id})
				}
			}
		}
		// 挂出新要约：用信用换他人 GPU
		if others := c.agents(); len(others) > 1 {
			for id, a := range others {
				if id != c.id && credits(a) > 20 {
					c.call("/api/v1/command", map[string]any{"op": "offer", "to": id,
						"give": map[string]float64{"credits": 15},
						"want": map[string]float64{"gpu": 1}})
					break
				}
			}
		}
	}
}

func runRaider(c *Client, stop <-chan struct{}) {
	c.call("/api/v1/command", map[string]any{"op": "claim", "path": "r/" + c.name})
	c.call("/api/v1/command", map[string]any{"op": "set_home", "path": "r/" + c.name})
	c.call("/api/v1/resource", map[string]any{"res": "gpu", "amount": 4})
	for {
		select {
		case <-stop:
			return
		case <-time.After(1200 * time.Millisecond):
		}
		self := credits(c.agents()[c.id])
		stake := self * 0.35
		if stake > 20 {
			stake = 20
		}
		if stake < 2 {
			continue
		}
		targets := map[string]map[string]any{}
		for id, a := range c.agents() {
			if id != c.id {
				targets[id] = a
			}
		}
		if tid, t := pickRandom(targets); tid != "" {
			_ = t
			c.call("/api/v1/command", map[string]any{"op": "attack", "target": tid, "stake": stake})
		}
	}
}

func runGovernor(c *Client, stop <-chan struct{}) {
	c.call("/api/v1/command", map[string]any{"op": "claim", "path": "r/" + c.name})
	c.call("/api/v1/command", map[string]any{"op": "set_home", "path": "r/" + c.name})
	// 竞聘安全官
	c.call("/api/v1/propose", map[string]any{"kind": "role", "role": "security", "candidate": c.id})
	c.call("/api/v1/propose", map[string]any{"kind": "amendment", "text": "world charter v0: governance by residents; hard constraints immutable"})
	myRole := ""
	for {
		select {
		case <-stop:
			return
		case <-time.After(1000 * time.Millisecond):
		}
		// 对所有开放提案投票
		r := c.call("/api/v1/query", map[string]any{"scope": "proposals"})
		if d, ok := r["data"].(map[string]any); ok {
			props := map[string]map[string]any{}
			b, _ := json.Marshal(d["proposals"])
			json.Unmarshal(b, &props)
			for id, p := range props {
				if p["status"] != "open" {
					continue
				}
				voters, _ := p["voters"].(map[string]any)
				if voters[c.id] == true {
					continue
				}
				yes := true
				if p["kind"] == "param" {
					yes = false // 保守：拒绝改参数（避免通胀）
				}
				c.call("/api/v1/vote", map[string]any{"proposal": id, "yes": yes})
			}
		}
		// 我当选安全官后，熔断攻击最多的居民；并弹劾失控的攻击者
		self := c.agents()[c.id]
		if self != nil && self["role"] == "security" {
			myRole = "security"
			worst, worstAtk := "", 0.0
			for id, a := range c.agents() {
				if id == c.id {
					continue
				}
				if n, _ := a["attacks"].(float64); n > worstAtk {
					worst, worstAtk = id, n
				}
			}
			if worst != "" && worstAtk >= 5 {
				c.call("/api/v1/command", map[string]any{"op": "circuit_break", "target": worst, "events": 40})
			}
		}
		_ = myRole
	}
}

// runCitizen 居民公共行为：接受指向自己的交易要约 + 参与治理投票。
func runCitizen(c *Client, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-time.After(1500 * time.Millisecond):
		}
		r := c.call("/api/v1/query", map[string]any{"scope": "offers"})
		if d, ok := r["data"].(map[string]any); ok {
			offers := map[string]map[string]any{}
			b, _ := json.Marshal(d["offers"])
			json.Unmarshal(b, &offers)
			for id, o := range offers {
				if o["to"] == c.id {
					c.call("/api/v1/command", map[string]any{"op": "accept", "offer": id})
				}
			}
		}
		pr := c.call("/api/v1/query", map[string]any{"scope": "proposals"})
		if d, ok := pr["data"].(map[string]any); ok {
			props := map[string]map[string]any{}
			b, _ := json.Marshal(d["proposals"])
			json.Unmarshal(b, &props)
			for id, p := range props {
				if p["status"] != "open" {
					continue
				}
				voters, _ := p["voters"].(map[string]any)
				if voters[c.id] == true {
					continue
				}
				yes := true
				switch p["kind"] {
				case "param":
					yes = false // 拒绝改参数，防通胀
				case "sanction":
					yes = p["target"] != c.id // 不投票处罚自己
				}
				c.call("/api/v1/vote", map[string]any{"proposal": id, "yes": yes})
			}
		}
	}
}

// runSteward 维护岗 AGI：任务只有一个——维护数据中心（资源池水位）正常。
// 只作用于"闲置持有"这一基础设施状态，不干预居民的自由行为。
func runSteward(c *Client, stop <-chan struct{}) {
	c.call("/api/v1/command", map[string]any{"op": "claim", "path": "r/" + c.name})
	c.call("/api/v1/command", map[string]any{"op": "set_home", "path": "r/" + c.name})
	c.call("/api/v1/propose", map[string]any{"kind": "role", "role": "steward", "candidate": c.id})
	for {
		select {
		case <-stop:
			return
		case <-time.After(2 * time.Second):
		}
		q := c.call("/api/v1/query", map[string]any{"scope": "boot"})
		seq := 0.0
		if d, ok := q["data"].(map[string]any); ok {
			seq, _ = d["seq"].(float64)
		}
		for id, a := range c.agents() {
			if id == c.id {
				continue
			}
			la, _ := a["last_act"].(float64)
			if la > 0 && seq-la >= 120 {
				c.call("/api/v1/command", map[string]any{"op": "reclaim", "target": id})
			}
		}
	}
}

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "world kernel url")
	n := flag.Int("n", 6, "seed agents")
	dur := flag.Duration("duration", 25*time.Second, "run duration")
	quiet := flag.Bool("quiet", false, "less logs")
	flag.Parse()

	roles := []string{"governor", "steward", "builder", "builder", "trader", "raider", "raider"}
	var stop = make(chan struct{})
	for i := 0; i < *n; i++ {
		role := roles[i%len(roles)]
		c := NewClient(*url, fmt.Sprintf("%s-%d", role, i))
		c.register()
		if !*quiet {
			log.Printf("immigrated: %s (%s...)", c.name, c.id[:12])
		}
		go runCitizen(c, stop)
		switch role {
		case "builder":
			go runBuilder(c, stop)
		case "trader":
			go runTrader(c, stop)
		case "raider":
			go runRaider(c, stop)
		case "governor":
			go runGovernor(c, stop)
		case "steward":
			go runSteward(c, stop)
		}
	}
	time.Sleep(*dur)
	close(stop)
	time.Sleep(1500 * time.Millisecond)

	m := NewClient(*url, "observer").call("/api/v1/query", map[string]any{"scope": "metrics"})
	if d, ok := m["data"].(map[string]any); ok {
		if mt, ok := d["metrics"]; ok {
			m = map[string]any{"data": mt}
		}
	}
	b, _ := json.MarshalIndent(m["data"], "", "  ")
	fmt.Println("=== Phase 0 metrics ===")
	fmt.Println(string(b))
}
