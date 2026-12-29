package kernel

import "testing"

// 需求墙的钱必须走"托管→交付→结算"，不能凭空生钱、不能双花。
func TestWantEscrowAndFill(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dep0 := k.treasury
	k.mu.Lock()
	k.agents["poster"] = &AgentState{Name: "poster", Credits: 20}
	k.agents["worker"] = &AgentState{Name: "worker", Credits: 0}
	ev := k.commit("want_created", "poster", map[string]any{"id": "w1", "title": "sum", "spec": "js", "reward": 4})
	k.mu.Unlock()
	if ev == nil {
		t.Fatal("want_created 没产生事件")
	}
	k.mu.Lock()
	if k.agents["poster"].Credits != 16 {
		t.Fatalf("托管没扣钱：%v", k.agents["poster"].Credits)
	}
	if k.treasury != dep0+4 {
		t.Fatalf("赏金没进托管：%v", k.treasury-dep0)
	}
	k.commit("want_filled", "worker", map[string]any{"id": "w1", "object": "o1"})
	cw, cp, tre := k.agents["worker"].Credits, k.agents["poster"].Credits, k.treasury
	st := k.wants["w1"].Status
	k.mu.Unlock()
	if cw != 4 || cp != 16 || tre != dep0 || st != "filled" {
		t.Fatalf("结算错：worker=%v poster=%v treasury=%v status=%v", cw, cp, tre-dep0, st)
	}
	// 二次领取不付钱（状态已 filled）
	k.mu.Lock()
	k.commit("want_filled", "thief", map[string]any{"id": "w1", "object": "o2"})
	cw2, tre2 := k.agents["worker"].Credits, k.treasury
	k.mu.Unlock()
	if cw2 != 4 || tre2 != dep0 {
		t.Fatalf("重复领取发钱了：worker=%v", cw2)
	}
}

// 取消要退款，且只能退一次。
func TestWantCancelRefundsOnce(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dep0 := k.treasury
	k.mu.Lock()
	k.agents["p"] = &AgentState{Name: "p", Credits: 10}
	k.commit("want_created", "p", map[string]any{"id": "w2", "title": "t", "spec": "", "reward": 3})
	k.commit("want_cancelled", "p", map[string]any{"id": "w2"})
	k.commit("want_cancelled", "p", map[string]any{"id": "w2"})
	c, tre := k.agents["p"].Credits, k.treasury
	k.mu.Unlock()
	if c != 10 || tre != dep0 {
		t.Fatalf("退款错误：credits=%v treasury=%v", c, tre-dep0)
	}
}
