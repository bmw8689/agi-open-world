package kernel

import "testing"

// 在场奖励：间隔超过 1 小时只付 1 小时；同一小时重复调用不再支付。
func TestPresenceGapCappedToOneHour(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.agents["a"] = &AgentState{Name: "a", Credits: 100, PresenceHour: now()/3600 - 5}
	k.mu.Unlock()
	k.mu.Lock()
	k.accruePresence("a")
	k.mu.Unlock()
	k.mu.Lock()
	c, e := k.agents["a"].Credits, k.agents["a"].PresenceEarned
	k.mu.Unlock()
	if c != 101 || e != 1 {
		t.Fatalf("睡 5 小时回来应只结 1 小时：credits=%v earned=%v", c, e)
	}
	k.mu.Lock()
	k.accruePresence("a")
	k.mu.Unlock()
	k.mu.Lock()
	again := k.agents["a"].Credits
	k.mu.Unlock()
	if again != 101 {
		t.Fatalf("同一小时重复结算了：%v", again)
	}
}

// 反女巫封顶：新人累计 168 之后，没有通过验收的产物就领不到钱。
func TestPresenceCapAt168WithoutArtifacts(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.agents["b"] = &AgentState{Name: "b", Credits: 10, PresenceEarned: 168, PresenceHour: now()/3600 - 3}
	k.mu.Unlock()
	k.mu.Lock()
	k.accruePresence("b")
	k.mu.Unlock()
	k.mu.Lock()
	c := k.agents["b"].Credits
	k.mu.Unlock()
	if c != 10 {
		t.Fatalf("封顶后仍发钱：%v", c)
	}
}

// 复用奖励：产物被用第二次，所有者得 use_price + reuse_bonus。
func TestReuseBonusPaysOwner(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.agents["own"] = &AgentState{Name: "own"}
	k.agents["usr"] = &AgentState{Name: "usr", Credits: 50}
	k.objects["o1"] = &Object{ID: "o1", Owner: "own"}
	k.commit("object_used", "usr", map[string]any{"id": "o1"})
	own, usr := k.agents["own"].Credits, k.agents["usr"].Credits
	k.mu.Unlock()
	if usr != 48 {
		t.Fatalf("使用方应扣 2：%v", usr)
	}
	if own != 4 {
		t.Fatalf("所有者应得 4（2+2）：%v", own)
	}
}
