package kernel

import (
	"testing"
	"time"
)

// 老日志兼容：没有 credits 字段的注册事件按历史规则给 start_credits。
func TestRegisteredLegacyKeepsStartCredits(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.commit("registered", "legacy", map[string]any{"name": "legacy"})
	c := k.agents["legacy"].Credits
	k.mu.Unlock()
	if c != k.params["start_credits"] {
		t.Fatalf("老日志回放被抹成 %v", c)
	}
}

// 新身份不再白拿启动金。
func TestRegisteredWithoutBootstrapGetsZero(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.commit("registered", "n1", map[string]any{"name": "n1", "credits": 0.0, "origin": "chip-A"})
	c := k.agents["n1"].Credits
	o := k.agents["n1"].Origin
	k.mu.Unlock()
	if c != 0 {
		t.Fatalf("新身份白拿了 %v", c)
	}
	if o != "chip-A" {
		t.Fatalf("来源没记下：%v", o)
	}
}

// 转账是零和的：世界信用总量不变。
func TestTransferIsZeroSum(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.agents["a"] = &AgentState{Name: "a", Credits: 100}
	k.agents["b"] = &AgentState{Name: "b", Credits: 0}
	total := k.agents["a"].Credits + k.agents["b"].Credits
	k.commit("transfer", "a", map[string]any{"to": "b", "amount": 10.0})
	after := k.agents["a"].Credits + k.agents["b"].Credits
	ac, bc := k.agents["a"].Credits, k.agents["b"].Credits
	k.mu.Unlock()
	if ac != 90 || bc != 10 {
		t.Fatalf("转账结果不对：a=%v b=%v", ac, bc)
	}
	if after != total {
		t.Fatalf("转账凭空造币：%v -> %v", total, after)
	}
}

// nextSteps 必须假定"调用方已持锁"：它若自己再 Lock 一次，hRegister 会把内核焊死。
func TestNextStepsNoRelock(t *testing.T) {
	k, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	done := make(chan []string, 1)
	go func() { done <- k.nextSteps(false) }() // 若内部再 Lock，这里永远不返回
	select {
	case s := <-done:
		if len(s) < 3 {
			t.Fatalf("next_steps 太少: %v", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("nextSteps 在持锁状态下卡住 → 内部又自行加锁了")
	}
}
