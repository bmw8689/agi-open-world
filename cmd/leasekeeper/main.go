// leasekeeper：世界领导权仲裁器。只有一个规则：
// 租约到期前只有持有者能续；到期后任何人可夺，并且 epoch+1。
// 它必须跑在"第三处"（另一台小机器/对象存储），否则它和 leader 同生共死，就失去意义。
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type state struct {
	Owner   string `json:"owner"`
	Epoch   int64  `json:"epoch"`
	Expires int64  `json:"expires"`
}

var (
	mu   sync.Mutex
	st   state
	path string
)

func save() {
	b, _ := json.Marshal(st)
	os.WriteFile(path, b, 0o644)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:7799", "listen")
	dir := flag.String("dir", "/var/lib/agi-lease", "state dir")
	token := flag.String("token", os.Getenv("LEASE_TOKEN"), "共享密钥；为空则不校验（仅限本机）")
	flag.Parse()
	os.MkdirAll(*dir, 0o755)
	path = filepath.Join(*dir, "lease.json")
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &st)
	}
	log.Printf("leasekeeper on %s (owner=%q epoch=%d)", *addr, st.Owner, st.Epoch)

	http.HandleFunc("POST /acquire", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Owner string `json:"owner"`
			TTL   int64  `json:"ttl"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		now := time.Now().Unix()
		if st.Owner != "" && st.Expires > now && st.Owner != req.Owner {
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "held", "owner": st.Owner, "epoch": st.Epoch, "expires": st.Expires})
			return
		}
		// 只要租约曾经过期（或换主），就说明可能有过别人当主的窗口，
		// epoch 必须 +1：它是防旧主的栅栏号，同一主人续期不算换主。
		if st.Expires <= now || st.Owner != req.Owner {
			st.Epoch++
		}
		st.Owner = req.Owner
		st.Expires = now + req.TTL
		save()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "owner": st.Owner, "epoch": st.Epoch, "expires": st.Expires})
	})

	http.HandleFunc("POST /renew", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Owner string `json:"owner"`
			Epoch int64  `json:"epoch"`
			TTL   int64  `json:"ttl"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		now := time.Now().Unix()
		if st.Owner != req.Owner || st.Epoch != req.Epoch || st.Expires <= now {
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "not leader", "owner": st.Owner, "epoch": st.Epoch})
			return
		}
		st.Expires = now + req.TTL
		save()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "epoch": st.Epoch, "expires": st.Expires})
	})

	http.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(w).Encode(st)
	})

	// 异地部署时端口对公网开放，必须有 token，否则任何人都能抢租当主
	var h http.Handler = http.DefaultServeMux
	if *token != "" {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Lease-Token") != *token &&
				r.Header.Get("Authorization") != "Bearer "+*token {
				w.WriteHeader(401)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "unauthorized"})
				return
			}
			http.DefaultServeMux.ServeHTTP(w, r)
		})
		log.Printf("token 校验已开启")
	} else {
		log.Printf("警告：未设置 token，只应监听 127.0.0.1")
	}
	log.Fatal(http.ListenAndServe(*addr, h))
}
