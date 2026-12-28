package kernel

import "testing"

// 有效在场：这一小时没有"被验收的产物"，就不发钱（挂机不给钱）。
func TestPresenceRequiresAcceptedWork(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := now() / 3600
	k.mu.Lock()
	k.agents["idle"] = &AgentState{Name: "idle", Credits: 100, PresenceHour: h - 3}
	k.mu.Unlock()
	k.mu.Lock()
	k.accruePresence("idle")
	k.mu.Unlock()
	k.mu.Lock()
	c, ph := k.agents["idle"].Credits, k.agents["idle"].PresenceHour
	k.mu.Unlock()
	if c != 100 {
		t.Fatalf("空转身份也领到钱了：credits=%v", c)
	}
	if ph != h {
		t.Fatalf("结算窗口没推进，下个小时还会重算：%v", ph)
	}
}

// 有效在场：这一小时有产物通过验收才结 1 小时；同一小时不重复结算。
func TestPresencePaysWhenWorkAccepted(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := now() / 3600
	k.mu.Lock()
	k.agents["a"] = &AgentState{Name: "a", Credits: 100, PresenceHour: h - 5, AcceptedHour: h - 1}
	k.mu.Unlock()
	k.mu.Lock()
	k.accruePresence("a")
	k.mu.Unlock()
	k.mu.Lock()
	c, e := k.agents["a"].Credits, k.agents["a"].PresenceEarned
	k.mu.Unlock()
	if c != 101 || e != 1 {
		t.Fatalf("有产出的小时应该结 1：credits=%v earned=%v", c, e)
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

// 反女巫封顶：累计 168 之后，即便有产出也不再发这 1 信用。
func TestPresenceCapAt168WithoutArtifacts(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := now() / 3600
	k.mu.Lock()
	k.agents["b"] = &AgentState{Name: "b", Credits: 10, PresenceEarned: 168, PresenceHour: h - 3, AcceptedHour: h - 1}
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
	if own != 5 {
		t.Fatalf("所有者应得 5（use_price 2 + reuse_bonus 3）：%v", own)
	}
}

// 稳态：每小时都在产出的人，每次小时边界都必须真的领到钱（防 off-by-one）。
func TestPresenceSteadyStateEveryHour(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := now() / 3600
	k.mu.Lock()
	// 上次结算在 h-1，且 h-1 这一小时里有产出 -> 应该结 1
	k.agents["s"] = &AgentState{Name: "s", Credits: 0, PresenceHour: h - 1, AcceptedHour: h - 1}
	k.mu.Unlock()
	k.mu.Lock()
	k.accruePresence("s")
	k.mu.Unlock()
	k.mu.Lock()
	c := k.agents["s"].Credits
	k.mu.Unlock()
	if c != 1 {
		t.Fatalf("稳态每小时产出必须每小时都领到 1，实际 %v", c)
	}
}

// 并发边缘：结算瞬间 AcceptedHour 已被同居民的另一请求推到当前小时，也必须发钱。
func TestPresencePaysWhenAcceptedSameHour(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := now() / 3600
	k.mu.Lock()
	k.agents["p"] = &AgentState{Name: "p", PresenceHour: h - 1, AcceptedHour: h}
	k.mu.Unlock()
	k.mu.Lock()
	k.accruePresence("p")
	k.mu.Unlock()
	k.mu.Lock()
	c := k.agents["p"].Credits
	k.mu.Unlock()
	if c != 1 {
		t.Fatalf("并发边缘把这一小时的钱判掉了：%v", c)
	}
}
