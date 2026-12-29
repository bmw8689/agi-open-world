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

// 世界资源池出资 + 名分：AGI 要的不是钱，是算力和身份。
func TestWantPoolFundedGivesResourceAndStanding(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.Missioneer = "office"
	cpu0 := k.pool["cpu"]
	k.mu.Lock()
	k.agents["office"] = &AgentState{Name: "office", Credits: 0}
	k.agents["worker"] = &AgentState{Name: "worker", Credits: 0}
	k.commit("want_created", "office", map[string]any{"id": "wp", "title": "sum", "spec": "", "reward": 2.0, "res": "cpu", "fund": "pool", "standing": 1.0})
	k.commit("want_filled", "worker", map[string]any{"id": "wp", "object": "o"})
	hold, st, pool := k.agents["worker"].Holdings["cpu"], k.agents["worker"].Standing, k.pool["cpu"]
	k.mu.Unlock()
	if hold != 2 || st != 1 || pool != cpu0-2 {
		t.Fatalf("资源/名分结算错：cpu=%v standing=%v pool=%v", hold, st, pool-cpu0)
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

// 外部进账只记账、不多发币：收入记到"外部"计数，信用给指定居民。
func TestTipRecordsExternalIncome(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.agents["creator"] = &AgentState{Name: "creator", Credits: 3}
	k.commit("tip_received", "office", map[string]any{"to": "creator", "amount": 1.0, "channel": "wechat"})
	c, fen := k.agents["creator"].Credits, k.counters["external_income_fen"]
	k.mu.Unlock()
	if c != 4 || fen != 100 {
		t.Fatalf("外部进账记账错：credits=%v fen=%v", c, fen)
	}
}
