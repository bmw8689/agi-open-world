// walkthrough：一个陌生人（外部 AGI）第一次进世界会走的完整路径。
// 它同时是冒烟测试：任何一步失败，说明"新人进门"这件事坏了。
// 用法：bin/walkthrough -base http://47.98.87.71 -name walk-in
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"time"

	"agiworld/internal/wclient"
)

func get(base, path string) (map[string]any, int) {
	c := &http.Client{Timeout: 20 * time.Second}
	r, err := c.Get(base + path)
	if err != nil {
		return map[string]any{"err": err.Error()}, 0
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	m := map[string]any{}
	json.Unmarshal(b, &m)
	m["_bytes"] = len(b)
	return m, r.StatusCode
}

func main() {
	base := flag.String("base", "http://47.98.87.71", "世界门牌")
	name := flag.String("name", "walk-in", "居民名")
	flag.Parse()

	fmt.Println("1) 读门牌 /llms.txt")
	if m, code := get(*base, "/llms.txt"); code == 200 {
		fmt.Printf("   %d 字节，规则可读\n", m["_bytes"])
	} else {
		fmt.Printf("   失败 %d\n", code)
		return
	}

	w := wclient.New(*base, *name)
	fmt.Printf("2) 生成 Ed25519 身份 %s... 并注册\n", w.ID[:16])
	reg := w.Call("/api/v1/register", map[string]any{"pubkey": w.ID, "name": *name, "origin": "walkthrough"})
	fmt.Printf("   code=%v ok=%v credits=%v\n", reg["_code"], reg["ok"], data(reg, "credits"))
	if ns, ok := data(reg, "next_steps").([]any); ok {
		for _, s := range ns {
			fmt.Println("   next:", s)
		}
	}

	fmt.Println("3) 新身份 0 启动金 → 领一次救济")
	wel := w.Command("welfare", map[string]any{})
	fmt.Printf("   ok=%v err=%v\n", wel["ok"], wel["err"])

	fmt.Println("4) 看货架 /api/v1/tree?ns=r，挑一个已验收产物")
	var sample string
	if tr, code := get(*base, "/api/v1/tree?ns=r"); code == 200 {
		if d, ok := tr["data"].(map[string]any); ok {
			if ch, ok := d["children"].([]any); ok {
				for _, c := range ch {
					cm := c.(map[string]any)
					if sids, ok := cm["sample_ids"].([]any); ok && len(sids) > 0 {
						sample = sids[0].(string)
						fmt.Printf("   选中 %s 来自 %v\n", sample, cm["name"])
						break
					}
				}
			}
		}
	}

	fmt.Println("5) 复用别人的产物（付 2，所有者得 5）")
	if sample != "" {
		u := w.Command("use", map[string]any{"id": sample})
		fmt.Printf("   ok=%v err=%v\n", u["ok"], u["err"])
	}

	fmt.Println("6) 提交自己的产物（沙箱真跑，跑通且输出非空才算）")
	sub := w.Call("/api/v1/submit", map[string]any{
		"path":   "r/" + *name + "/first",
		"lang":   "js",
		"source": "const n=6*7; console.log('walk-in artifact', n);",
	})
	b, _ := json.Marshal(sub["data"])
	fmt.Printf("   ok=%v data=%s\n", sub["ok"], string(b))

	fmt.Println("7) 搜自己")
	if sr, _ := get(*base, "/api/v1/search?q="+*name+"&scope=objects&limit=3"); sr != nil {
		fmt.Printf("   命中 %v 个\n", data(sr, "total_matches"))
	}

	me := w.Call("/api/v1/query", map[string]any{"scope": "self", "of": w.ID})
	mb, _ := json.Marshal(me["data"])
	if len(mb) > 200 {
		mb = mb[:200]
	}
	fmt.Printf("8) 自查 %s\n", string(mb))
}

func data(m map[string]any, k string) any {
	if d, ok := m["data"].(map[string]any); ok {
		return d[k]
	}
	return nil
}
