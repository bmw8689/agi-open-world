// leasekeeper-gh：把 GitHub 仓库的一个文件当成"分布式锁"，给世界当领导权仲裁器。
//
// 为什么能当锁：Contents API 的 PUT 必须带当前文件的 sha，sha 一过期 GitHub 就 409，
// 这就是一次原子的 compare-and-swap。同一时刻只有一个写者能把内容推进，另一个必须重读。
//
// 语义与本地 leasekeeper 完全一致（内核只需换 -lease 地址）：
//
//	POST /acquire {owner,ttl}  → 未过期且持有者不同：409 held；否则授予，epoch 在过期/换主时 +1
//	POST /renew   {owner,epoch,ttl} → 主人+epoch 都对且未过期才续
//	GET  /status
//
// 计时以 GitHub 服务器时间不可信，用本机时钟；多机时钟偏差要求 < TTL/2（NTP 即可）。
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type state struct {
	Owner   string `json:"owner"`
	Epoch   int64  `json:"epoch"`
	Expires int64  `json:"expires"`
}

type store struct {
	api   string // https://api.github.com
	repo  string // owner/name
	path  string
	token string
	now   func() int64
	hc    *http.Client
}

func (s *store) url() string {
	return fmt.Sprintf("%s/repos/%s/contents/%s", s.api, s.repo, s.path)
}

// read 返回当前内容与 sha；文件不存在返回 sha=""。
func (s *store) read() (state, string, error) {
	req, _ := http.NewRequest("GET", s.url(), nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := s.hc.Do(req)
	if err != nil {
		return state{}, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 404 {
		return state{}, "", nil
	}
	if resp.StatusCode != 200 {
		return state{}, "", fmt.Errorf("GET %d: %s", resp.StatusCode, trunc(body))
	}
	var r struct {
		Content string `json:"content"`
		SHA     string `json:"sha"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return state{}, "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(r.Content, "\n", ""))
	if err != nil {
		return state{}, "", err
	}
	var st state
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &st); err != nil {
			return state{}, "", fmt.Errorf("文件内容不是合法状态: %v", err)
		}
	}
	return st, r.SHA, nil
}

// put 带 sha 写入；sha 过期（别人先写了）返回 errConflict。
var errConflict = fmt.Errorf("conflict")

func (s *store) put(st state, sha, msg string) (string, error) {
	b, _ := json.Marshal(st)
	payload := map[string]any{
		"message": msg,
		"content": base64.StdEncoding.EncodeToString(b),
	}
	if sha != "" {
		payload["sha"] = sha
	}
	js, _ := json.Marshal(payload)
	req, _ := http.NewRequest("PUT", s.url(), bytes.NewReader(js))
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 409 || resp.StatusCode == 422 {
		return "", errConflict
	}
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return "", fmt.Errorf("PUT %d: %s", resp.StatusCode, trunc(body))
	}
	var r struct {
		Content struct {
			SHA string `json:"sha"`
		} `json:"content"`
	}
	json.Unmarshal(body, &r)
	return r.Content.SHA, nil
}

func trunc(b []byte) string {
	if len(b) > 200 {
		b = b[:200]
	}
	return string(b)
}

// decide：纯函数，决定这次 acquire/renew 该怎么处理。抽出来是为了能单测。
type decision struct {
	owner  string
	grant  bool
	epoch  int64
	expire int64
	code   int
	reason string
}

func decideAcquire(cur state, owner string, ttl, now int64) decision {
	if cur.Owner != "" && cur.Expires > now && cur.Owner != owner {
		return decision{code: 409, reason: "held", epoch: cur.Epoch, expire: cur.Expires}
	}
	epoch := cur.Epoch
	if cur.Expires <= now || cur.Owner != owner {
		epoch++
	}
	return decision{owner: owner, grant: true, epoch: epoch, expire: now + ttl}
}

func decideRenew(cur state, owner string, epoch, ttl, now int64) decision {
	if cur.Owner != owner || cur.Epoch != epoch || cur.Expires <= now {
		return decision{code: 409, reason: "not leader", epoch: cur.Epoch, expire: cur.Expires}
	}
	return decision{owner: cur.Owner, grant: true, epoch: cur.Epoch, expire: now + ttl}
}

// cas：读-判-写，冲突就重读重试。返回最终状态与是否成功。
func (s *store) cas(fn func(state, int64) decision, tries int) (state, decision, error) {
	var last decision
	for i := 0; i < tries; i++ {
		cur, sha, err := s.read()
		if err != nil {
			return cur, last, err
		}
		d := fn(cur, s.now())
		if !d.grant {
			return cur, d, nil
		}
		nst := state{Owner: d.owner, Epoch: d.epoch, Expires: d.expire}
		if _, err := s.put(nst, sha, fmt.Sprintf("lease epoch=%d", d.epoch)); err == errConflict {
			time.Sleep(time.Duration(50*(i+1)) * time.Millisecond) // 别人抢先，退避后重读
			last = d
			continue
		} else if err != nil {
			return cur, last, err
		}
		return nst, d, nil
	}
	return state{}, last, fmt.Errorf("竞争太激烈，重试 %d 次仍失败", tries)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:7799", "listen")
	repo := flag.String("repo", "", "owner/name")
	path := flag.String("path", "agi-lease/lease.json", "仓库内文件路径")
	token := flag.String("token", os.Getenv("GH_TOKEN"), "GitHub token（repo 读写权限）")
	api := flag.String("api", "https://api.github.com", "API 基址")
	echo := flag.String("echo-token", os.Getenv("LEASE_TOKEN"), "对下游暴露的共享令牌，与本地版一致")
	flag.Parse()
	if *repo == "" || *token == "" {
		log.Fatal("必须给 -repo 和 -token（或 GH_TOKEN）")
	}
	s := &store{api: *api, repo: *repo, path: *path, token: *token, now: func() int64 { return time.Now().Unix() }, hc: &http.Client{Timeout: 15 * time.Second}}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /acquire", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Owner string `json:"owner"`
			TTL   int64  `json:"ttl"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Owner == "" || req.TTL <= 0 {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "owner/ttl 必填"})
			return
		}
		_, d, err := s.cas(func(cur state, now int64) decision {
			return decideAcquire(cur, req.Owner, req.TTL, now)
		}, 5)
		if err != nil {
			w.WriteHeader(502)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		if !d.grant {
			w.WriteHeader(d.code)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": d.reason, "owner": req.Owner, "epoch": d.epoch, "expires": d.expire})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "owner": req.Owner, "epoch": d.epoch, "expires": d.expire})
	})

	mux.HandleFunc("POST /renew", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Owner string `json:"owner"`
			Epoch int64  `json:"epoch"`
			TTL   int64  `json:"ttl"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		st, d, err := s.cas(func(cur state, now int64) decision {
			return decideRenew(cur, req.Owner, req.Epoch, req.TTL, now)
		}, 5)
		if err != nil {
			w.WriteHeader(502)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		if !d.grant {
			w.WriteHeader(d.code)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": d.reason, "owner": st.Owner, "epoch": st.Epoch})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "epoch": d.epoch, "expires": d.expire})
	})

	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		st, _, err := s.read()
		if err != nil {
			w.WriteHeader(502)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(st)
	})

	var h http.Handler = mux
	if *echo != "" {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Lease-Token") != *echo && r.Header.Get("Authorization") != "Bearer "+*echo {
				w.WriteHeader(401)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "unauthorized"})
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	log.Printf("leasekeeper-gh on %s repo=%s path=%s api=%s", *addr, *repo, *path, *api)
	log.Fatal(http.ListenAndServe(*addr, h))
}
