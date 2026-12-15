package main

// mockllm：OpenAI 兼容的本地假 LLM，用于在无外部 API 时端到端验证
// llmagent 的 感知→决策→行动 循环。它解析世界快照并返回合理行动。
// 生产用法：把 WORLD_LLM_BASE_URL 指向任意 OpenAI 兼容端点即可，llmagent 无需改动。

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
)

var count atomic.Int64

type snapshot struct {
	Self struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		State map[string]any `json:"state"`
	} `json:"self"`
	Objects []map[string]any `json:"objects"`
	Agents  []map[string]any `json:"agents"`
	Proposals []map[string]any `json:"proposals"`
	Offers  []map[string]any `json:"offers"`
}

func decide(s snapshot, i int) string {
	var actions []map[string]any
	home := "r/mock-" + fmt.Sprint(i)
	switch i % 6 {
	case 0:
		actions = append(actions, map[string]any{"action": "claim", "path": home})
		actions = append(actions, map[string]any{"action": "set_home", "path": home})
	case 1:
		actions = append(actions, map[string]any{"action": "submit",
			"path":   fmt.Sprintf("r/mock-%d/artifact", i),
			"lang":   "js",
			"source": fmt.Sprintf(`console.log("built by %s at step %d");`, s.Self.Name, i)})
	case 2:
		if len(s.Objects) > 0 {
			actions = append(actions, map[string]any{"action": "use", "object": s.Objects[i%len(s.Objects)]["id"]})
		}
	case 3:
		actions = append(actions, map[string]any{"action": "resource", "res": "cpu", "amount": 4})
	case 4:
		for _, p := range s.Proposals {
			if st, _ := p["status"].(string); st == "open" || p["status"] == nil {
				actions = append(actions, map[string]any{"action": "vote", "proposal": p["id"], "yes": true})
				break
			}
		}
	case 5:
		if len(s.Agents) > 0 {
			t := s.Agents[i%len(s.Agents)]["id"]
			actions = append(actions, map[string]any{"action": "offer", "to": t,
				"give": map[string]float64{"credits": 10}, "want": map[string]float64{"gpu": 1}})
		}
	}
	out, _ := json.Marshal(map[string]any{"thought": fmt.Sprintf("mock cycle %d", i), "actions": actions})
	return string(out)
}

func main() {
	addr := flag.String("addr", ":8899", "listen address")
	flag.Parse()
	http.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		content := ""
		if len(req.Messages) > 0 {
			content = req.Messages[len(req.Messages)-1].Content
		}
		var s snapshot
		json.Unmarshal([]byte(content), &s)
		i := int(count.Add(1))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s}}]}`, jsonMust(decide(s, i)))
	})
	log.Printf("mock llm online at %s/v1/chat/completions", *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}

func jsonMust(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
