package kernel

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// 回归测试：查询响应里的活状态引用不能在解锁后被序列化。
// 修复前会触发 "fatal error: concurrent map iteration and map write"（进程直接崩）。
func TestQueryScopeNoMapRace(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.agents["seed"] = &AgentState{Name: "seed", Credits: 10}
	k.offers["o"] = &Offer{}
	k.mu.Unlock()

	stop := make(chan struct{})
	go func() {
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			k.mu.Lock()
			k.agents[fmt.Sprintf("a%d", i)] = &AgentState{Name: "x"}
			delete(k.agents, fmt.Sprintf("a%d", i-3))
			k.mu.Unlock()
			i++
			time.Sleep(200 * time.Microsecond)
		}
	}()

	for i := 0; i < 60; i++ {
		for _, sc := range []string{"agents", "offers", "resources", "objects", "map"} {
			w := httptest.NewRecorder()
			k.hQueryScope(w, sc)
			if w.Code != 200 {
				t.Fatalf("%s 返回 %d", sc, w.Code)
			}
		}
	}
	close(stop)
	time.Sleep(10 * time.Millisecond)
}
