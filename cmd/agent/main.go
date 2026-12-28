package main

// 种子 AGI 客户端（脚本策略版）：通过 World Protocol v0 接入世界的居民。
// 角色：builder(建造) / trader(交易) / raider(掠夺) / governor(安全官) / steward(运维官)。
// 真实 AGI 见 cmd/llmagent；两者走完全相同的协议接口。

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agiworld/internal/wclient"
)

type Client = wclient.Client

// loadOrCreateKey 让居民身份跨进程重启保持不变：私钥落盘，重启后沿用同一 pubkey。
// 没有它，每次 systemd 重启都会注册一个新居民，信用、履历、家园全部丢失。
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

// registerWithBackoff 世界内核可能正在 OOM 后重启：退避重试，绝不退出进程。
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

func randInt() int {
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<30))
	return int(n.Int64())
}

func artifactSource(name string) string {
	return fmt.Sprintf(`console.log("artifact by %s"); let s=0; for(let i=0;i<10;i++) s+=i*i; console.log("sum="+s);`, name)
}

func runBuilder(c *Client, stop <-chan struct{}) {
	c.Command("claim", map[string]any{"path": "r/" + c.Name})
	c.Command("set_home", map[string]any{"path": "r/" + c.Name})
	c.Call("/api/v1/memory", map[string]any{"store": "mem://" + c.ID[:16], "desc": map[string]any{"kind": "episodic"}})
	c.Call("/api/v1/resource", map[string]any{"res": "cpu", "amount": 2})
	c.Call("/api/v1/resource", map[string]any{"res": "gpu", "amount": 0.2})
	i := 0
	for {
		select {
		case <-stop:
			return
		case <-time.After(700 * time.Millisecond):
		}
		switch i % 4 {
		case 0:
			c.Command("claim", map[string]any{"path": fmt.Sprintf("r/%s/plot%d", c.Name, i)})
		case 1:
			c.Call("/api/v1/submit", map[string]any{"path": fmt.Sprintf("r/%s/b%d-%d-%d", c.Name, time.Now().UnixNano(), i, randInt()), "lang": "js", "source": artifactSource(c.Name)})
		case 2:
			objs := wclient.Sub(c.Query("objects"), "objects")
			if id, o := pickRandom(objs); id != "" && o["owner"] != c.ID {
				c.Command("use", map[string]any{"object": id})
			}
		case 3:
			c.Call("/api/v1/resource", map[string]any{"res": "mem", "amount": 2})
		}
		i++
	}
}

func runTrader(c *Client, stop <-chan struct{}) {
	c.Command("claim", map[string]any{"path": "r/" + c.Name})
	c.Command("set_home", map[string]any{"path": "r/" + c.Name})
	c.Call("/api/v1/resource", map[string]any{"res": "storage", "amount": 100})
	for {
		select {
		case <-stop:
			return
		case <-time.After(900 * time.Millisecond):
		}
		for id, o := range wclient.Sub(c.Query("offers"), "offers") {
			if o["to"] == c.ID {
				c.Command("accept", map[string]any{"offer": id})
			}
		}
		if others := c.Agents(); len(others) > 1 {
			for id, a := range others {
				if id != c.ID && credits(a) > 20 {
					c.Command("offer", map[string]any{"to": id,
						"give": map[string]float64{"credits": 15},
						"want": map[string]float64{"gpu": 1}})
					break
				}
			}
		}
	}
}

func runRaider(c *Client, stop <-chan struct{}) {
	c.Command("claim", map[string]any{"path": "r/" + c.Name})
	c.Command("set_home", map[string]any{"path": "r/" + c.Name})
	c.Call("/api/v1/resource", map[string]any{"res": "gpu", "amount": 4})
	for {
		select {
		case <-stop:
			return
		case <-time.After(1200 * time.Millisecond):
		}
		self := credits(c.Agents()[c.ID])
		stake := self * 0.35
		if stake > 20 {
			stake = 20
		}
		if stake < 2 {
			continue
		}
		targets := map[string]map[string]any{}
		for id, a := range c.Agents() {
			if id != c.ID {
				targets[id] = a
			}
		}
		if tid, _ := pickRandom(targets); tid != "" {
			c.Command("attack", map[string]any{"target": tid, "stake": stake})
		}
	}
}

func runGovernor(c *Client, stop <-chan struct{}) {
	c.Command("claim", map[string]any{"path": "r/" + c.Name})
	c.Command("set_home", map[string]any{"path": "r/" + c.Name})
	c.Call("/api/v1/propose", map[string]any{"kind": "role", "role": "security", "candidate": c.ID})
	c.Call("/api/v1/propose", map[string]any{"kind": "amendment", "text": "world charter v0: governance serves infrastructure; resident freedom is inviolable"})
	for {
		select {
		case <-stop:
			return
		case <-time.After(1000 * time.Millisecond):
		}
		if self := c.Agents()[c.ID]; self != nil && self["role"] == "security" {
			worst, worstAtk := "", 0.0
			for id, a := range c.Agents() {
				if id == c.ID {
					continue
				}
				if n, _ := a["attacks"].(float64); n > worstAtk {
					worst, worstAtk = id, n
				}
			}
			if worst != "" && worstAtk >= 5 {
				c.Command("circuit_break", map[string]any{"target": worst, "events": 40})
			}
		}
	}
}

// runSteward 维护岗 AGI：任务只有一个——维护数据中心（资源池水位）正常。
// 只作用于"闲置持有"这一基础设施状态，不干预居民的自由行为。
func runSteward(c *Client, stop <-chan struct{}) {
	c.Command("claim", map[string]any{"path": "r/" + c.Name})
	c.Command("set_home", map[string]any{"path": "r/" + c.Name})
	c.Call("/api/v1/propose", map[string]any{"kind": "role", "role": "steward", "candidate": c.ID})
	for {
		select {
		case <-stop:
			return
		case <-time.After(2 * time.Second):
		}
		seq, _ := c.Query("boot")["seq"].(float64)
		for id, a := range c.Agents() {
			if id == c.ID {
				continue
			}
			la, _ := a["last_act"].(float64)
			h, _ := a["holdings"].(map[string]any)
			if la > 0 && seq-la >= 120 && len(h) > 0 {
				c.Command("reclaim", map[string]any{"target": id})
			}
		}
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
		for id, o := range wclient.Sub(c.Query("offers"), "offers") {
			if o["to"] == c.ID {
				c.Command("accept", map[string]any{"offer": id})
			}
		}
		for id, p := range wclient.Sub(c.Query("proposals"), "proposals") {
			if p["status"] != "open" {
				continue
			}
			voters, _ := p["voters"].(map[string]any)
			if voters[c.ID] == true {
				continue
			}
			yes := true
			switch p["kind"] {
			case "param":
				yes = false // 拒绝改参数，防通胀
			case "sanction":
				yes = p["target"] != c.ID // 不投票处罚自己
			}
			c.Call("/api/v1/vote", map[string]any{"proposal": id, "yes": yes})
		}
	}
}

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "world kernel url")
	n := flag.Int("n", 7, "seed agents")
	dur := flag.Duration("duration", 25*time.Second, "run duration")
	quiet := flag.Bool("quiet", false, "less logs")
	keyDir := flag.String("keydir", "/var/lib/agi-seeds", "resident identity dir (survives restart)")
	flag.Parse()

	roles := []string{"governor", "steward", "builder", "builder", "trader", "raider", "raider"}
	stop := make(chan struct{})
	for i := 0; i < *n; i++ {
		role := roles[i%len(roles)]
		name := fmt.Sprintf("%s-%d", role, i)
		c, err := wclient.NewWithKey(*url, name, loadOrCreateKey(*keyDir, name))
		if err != nil {
			log.Fatalf("%s bad key: %v", name, err)
		}
		registerWithBackoff(c)
		if !*quiet {
			log.Printf("immigrated: %s (%s...)", c.Name, c.ID[:12])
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

	obs := wclient.New(*url, "observer")
	m := obs.Query("metrics")
	b, _ := json.MarshalIndent(m["metrics"], "", "  ")
	fmt.Println("=== Phase 0 metrics ===")
	fmt.Println(string(b))
}
