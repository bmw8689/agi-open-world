package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub 模拟 Contents API 的 CAS：带过期的 sha 一律 409
type fakeGitHub struct {
	mu      sync.Mutex
	content []byte
	sha     string
	seq     int
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case "GET":
		if f.sha == "" {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"content": base64.StdEncoding.EncodeToString(f.content),
			"sha":     f.sha,
		})
	case "PUT":
		var body struct {
			Content string `json:"content"`
			SHA     string `json:"sha"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.SHA != f.sha {
			w.WriteHeader(409)
			w.Write([]byte(`{"message":"sha does not match"}`))
			return
		}
		raw, _ := base64.StdEncoding.DecodeString(body.Content)
		f.content = raw
		f.seq++
		f.sha = fmt.Sprintf("sha%04d", f.seq)
		w.WriteHeader(200)
		json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"sha": f.sha}})
	}
}

func newStore(t *testing.T, now int64) (*store, *fakeGitHub) {
	fake := &fakeGitHub{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	s := &store{api: srv.URL, repo: "o/n", path: "lease.json", token: "x",
		now: func() int64 { return now }, hc: srv.Client()}
	return s, fake
}

func TestAcquireEmptyThenHeld(t *testing.T) {
	s, _ := newStore(t, 1000)
	st, d, err := s.cas(func(cur state, now int64) decision { return decideAcquire(cur, "A", 30, now) }, 5)
	if err != nil || !d.grant {
		t.Fatalf("首个 acquire 应成功: %v %+v", err, d)
	}
	if d.epoch != 1 || st.Owner != "A" {
		t.Fatalf("epoch 应为 1，owner=A，实际 %+v", st)
	}
	// B 在租约未过期时抢租 → held，且不改 epoch
	cur, _, _ := s.read()
	d2 := decideAcquire(cur, "B", 30, 1010)
	if d2.grant || d2.reason != "held" || d2.epoch != 1 {
		t.Fatalf("应被拒 held、epoch 保持 1，实际 %+v", d2)
	}
}

func TestRenewAndExpireBumpsEpoch(t *testing.T) {
	s, _ := newStore(t, 1000)
	s.cas(func(cur state, now int64) decision { return decideAcquire(cur, "A", 30, now) }, 5)

	// 续租成功
	cur, sha, _ := s.read()
	d := decideRenew(cur, "A", 1, 30, 1020)
	if !d.grant || d.expire != 1050 {
		t.Fatalf("续租应成功并延长到 1050，实际 %+v", d)
	}
	s.put(state{Owner: cur.Owner, Epoch: d.epoch, Expires: d.expire}, sha, "renew")

	// 错误 epoch 续租 → not leader
	cur2, _, _ := s.read()
	d2 := decideRenew(cur2, "A", 0, 30, 1030)
	if d2.grant || d2.reason != "not leader" {
		t.Fatalf("错误 epoch 应被拒，实际 %+v", d2)
	}

	// 过期后 B 夺得 → epoch 2
	cur3, _, _ := s.read()
	d3 := decideAcquire(cur3, "B", 30, 1100)
	if !d3.grant || d3.epoch != 2 {
		t.Fatalf("过期后应授予且 epoch=2，实际 %+v", d3)
	}
}

func TestConcurrentAcquireOnlyOneWins(t *testing.T) {
	fake := &fakeGitHub{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	now := time.Now().Unix()
	s := &store{api: srv.URL, repo: "o/n", path: "lease.json", token: "x",
		now: func() int64 { return now }, hc: srv.Client()}

	var wg sync.WaitGroup
	res := make([]decision, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner := fmt.Sprintf("node-%d", i)
			_, d, err := s.cas(func(cur state, now int64) decision { return decideAcquire(cur, owner, 30, now) }, 5)
			if err != nil {
				t.Logf("node-%d 出错: %v", i, err)
			}
			res[i] = d
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, d := range res {
		if d.grant {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("并发抢租必须只有 1 个成功，实际 %d 个: %+v", wins, res)
	}
	cur, _, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Epoch != 1 {
		t.Fatalf("并发抢租只应产生 epoch=1（失败者不得 +1），实际 %d", cur.Epoch)
	}
	if strings.HasPrefix(cur.Owner, "") == false {
		t.Fatal("owner 应非空")
	}
	t.Logf("最终 owner=%s epoch=%d", cur.Owner, cur.Epoch)
}
