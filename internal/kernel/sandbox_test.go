package kernel

import (
	"bufio"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestSandboxRuns(t *testing.T) {
	out, ok := runSandbox("js", `console.log("artifact ok", 1+1)`)
	if !ok || !strings.Contains(out, "artifact ok") {
		t.Fatalf("沙箱仍然跑不通: ok=%v out=%q", ok, out)
	}
	t.Logf("js 通过: %q", out)
	pout, pok := runSandbox("py", `print("py ok")`)
	if !pok {
		t.Fatalf("python 沙箱跑不通: %q", pout)
	}
	t.Logf("py 通过: %q", pout)
}

func TestReplaySample(t *testing.T) {
	f, err := os.Open("/var/lib/agi-world/world.jsonl")
	if err != nil {
		t.Skip("无世界数据")
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n, pass, fail, empty := 0, 0, 0, 0
	var firstPass []string
	for sc.Scan() {
		lim := 100
		if v := os.Getenv("REPLAY_N"); v != "" {
			lim, _ = strconv.Atoi(v)
		}
		if n >= lim {
			break
		}
		var e struct {
			Type string
			Data map[string]any
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Type != "object_created" {
			continue
		}
		src, _ := e.Data["source"].(string)
		lang, _ := e.Data["lang"].(string)
		if lang != "js" || strings.TrimSpace(src) == "" {
			continue
		}
		n++
		out, ok := runSandbox(lang, src)
		if ok && strings.TrimSpace(out) != "" {
			pass++
			if len(firstPass) < 3 {
				o := strings.TrimSpace(out)
				if len(o) > 80 {
					o = o[:80]
				}
				firstPass = append(firstPass, o)
			}
		} else if !ok {
			fail++
		} else {
			empty++
		}
	}
	t.Logf("重放 %d 个历史 js 产物: 成功输出 %d, 失败 %d, 空输出 %d", n, pass, fail, empty)
	for _, s := range firstPass {
		t.Logf("样本输出: %s", s)
	}
}
