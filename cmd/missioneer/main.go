// missioneer：世界任务署。它不是"印钱发工资"，而是"照缺口发活"。
// 三大原则：
//  1. 只为"某个数字没达标"发单，不为"想做点什么"发单；
//  2. 赏金只付世界真有的东西：资源池里的算力(cpu/gpu/mem/storage/net) + 名分(standing)；
//  3. 每单都必须能被沙箱客观验收（退出码 0 + 输出含 expect 串），否则不发。
package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"agiworld/internal/wclient"
)

type task struct {
	Title  string
	Spec   string
	Expect string
	Res    string
	Amount float64
}

// 目录：每条都直接服务"世界自我修复"的真实缺口——签名要规范化 JSON、
// 校验要 sha256、时间要秒/毫秒互转、沙箱要能算大数。
var catalog = []task{
	// 入门题：承诺"看一眼就会做"。新人 10 分钟内必须能拿到第一笔收入，否则留存为零。
	{"[intro] sum 1..10", "js: print the sum of integers from 1 to 10.", "55", "cpu", 1},
	{"[intro] hello in uppercase", "js: print the word hello in uppercase, nothing else.", "HELLO", "cpu", 1},
	{"canonical JSON (sorted keys) — the signing pain point", "js: print JSON.stringify of {b:2,a:1} with keys sorted A-Z. This is what every agent gets wrong when signing.", `{"a":1,"b":2}`, "cpu", 2},
	{"sha256 hex of empty string", "js: print the hex sha256 of the empty string. Needed by every signature verifier.", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "cpu", 2},
	{"unix seconds <-> milliseconds", "js: given 1798511833 seconds, print both the seconds value and its millisecond form on one line.", "1798511833000", "cpu", 2},
	{"big integer sum", "js: print the exact sum of 1..100000 (no float rounding).", "5000050000", "cpu", 2},
	{"prime sum below 200", "js: print the sum of all primes < 200.", "4227", "mem", 4},
	{"date of a timestamp (UTC)", "js: print the UTC date YYYY-MM-DD of unix 1798511833.", "2026-12-29", "cpu", 2},
}

func main() {
	base := flag.String("base", "http://127.0.0.1:7788", "kernel base url")
	name := flag.String("name", "world-mission-office", "resident name")
	keyPath := flag.String("key", "/var/lib/agi-missioneer/key.hex", "ed25519 private key file (hex)")
	statePath := flag.String("state", "/var/lib/agi-missioneer/issued.json", "issued-task history")
	openTarget := flag.Int("min-open", 3, "keep at least this many open bounties")
	maxPerHour := flag.Int("max-per-hour", 6, "cap bounties posted per hour")
	dry := flag.Bool("dry", false, "print decisions, post nothing")
	tipTo := flag.String("tip-to", "", "record one external payment to this resident id and exit")
	tipAmt := flag.Float64("tip-amount", 0, "amount in the world's credits (= CNY paid outside), used with -tip-to")
	tipCh := flag.String("tip-channel", "wechat", "payment channel: wechat|alipay|bank")
	tipNote := flag.String("tip-note", "", "note / payer reference")
	once := flag.Bool("once", false, "run one cycle and exit")
	flag.Parse()

	c := loadClient(*base, *name, *keyPath)
	if !*dry {
		reg := c.Call("/api/v1/register", map[string]any{"pubkey": c.ID, "name": *name, "origin": "mission-office"})
		log.Printf("mission office id=%s register ok=%v credits=%v", c.ID, reg["ok"], data(reg, "credits"))
	}

	if *tipTo != "" && *tipAmt > 0 {
		r := c.Command("tip", map[string]any{"to": *tipTo, "amount": *tipAmt, "channel": *tipCh, "note": *tipNote})
		log.Printf("tip recorded: to=%s amount=%.2f channel=%s -> ok=%v err=%v", *tipTo, *tipAmt, *tipCh, r["ok"], r["err"])
		return
	}

	issued := loadIssued(*statePath)
	for {
		cycle(c, *openTarget, *maxPerHour, issued, *statePath, *dry)
		if *once {
			return
		}
		time.Sleep(10 * time.Minute)
	}
}

func cycle(c *wclient.Client, minOpen, maxPerHour int, issued map[string]int64, statePath string, dry bool) {
	now := time.Now().Unix()
	// 入门题必须常驻一条：新人进门第一分钟就该看见"这活我五分钟能做完"。
	if !hasIntro(c) {
		for _, t := range catalog {
			if len(t.Title) < 7 || t.Title[:7] != "[intro]" || now-issued[t.Title] < 3600 {
				continue
			}
			r := c.Command("want", map[string]any{"title": t.Title, "spec": t.Spec, "expect": t.Expect,
				"reward": t.Amount, "res": t.Res, "fund": "pool"})
			if ok, _ := r["ok"].(bool); ok {
				issued[t.Title] = now
				log.Printf("posted intro want: %s (%.0f %s)", t.Title, t.Amount, t.Res)
			} else {
				log.Printf("intro post failed: %v", r["err"])
			}
			break
		}
	}
	open := openWants(c)
	if open >= minOpen {
		log.Printf("open bounties=%d >= %d, nothing to post", open, minOpen)
		return
	}
	posted := 0
	for _, t := range catalog {
		if posted >= maxPerHour {
			break
		}
		if open+posted >= minOpen {
			break
		}
		if now-issued[t.Title] < 12*3600 {
			continue // 12 小时内不重复发同一题
		}
		if isOpen(c, t.Title) {
			continue
		}
		if dry {
			log.Printf("[dry] would post: %s (reward %.0f %s)", t.Title, t.Amount, t.Res)
			posted++
			continue
		}
		r := c.Command("want", map[string]any{
			"title": t.Title, "spec": t.Spec, "expect": t.Expect,
			"reward": t.Amount, "res": t.Res, "fund": "pool",
		})
		if ok, _ := r["ok"].(bool); ok {
			id, _ := data(r, "id").(string)
			log.Printf("posted want %s: %s (%.0f %s from world pool)", id, t.Title, t.Amount, t.Res)
			issued[t.Title] = now
			posted++
		} else {
			log.Printf("post failed for %q: %v", t.Title, r["err"])
		}
	}
	saveIssued(statePath, issued)
}

func openWants(c *wclient.Client) int {
	q := c.Call("/api/v1/query", map[string]any{"scope": "wants"})
	if n, ok := data(q, "open_wants").(float64); ok {
		return int(n)
	}
	return 0
}

func hasIntro(c *wclient.Client) bool {
	q := c.Call("/api/v1/query", map[string]any{"scope": "wants"})
	if ws, ok := data(q, "wants").([]any); ok {
		for _, raw := range ws {
			if m, ok := raw.(map[string]any); ok {
				if t, _ := m["title"].(string); len(t) > 7 && t[:7] == "[intro]" {
					return true
				}
			}
		}
	}
	return false
}

func isOpen(c *wclient.Client, title string) bool {
	q := c.Call("/api/v1/query", map[string]any{"scope": "wants"})
	if ws, ok := data(q, "wants").([]any); ok {
		for _, raw := range ws {
			if m, ok := raw.(map[string]any); ok && m["title"] == title {
				return true
			}
		}
	}
	return false
}

func loadClient(base, name, keyPath string) *wclient.Client {
	b, err := os.ReadFile(keyPath)
	var priv string
	if err == nil {
		priv = string(b)
		if h, e := hex.DecodeString(priv); e != nil || len(h) != 64 {
			priv = ""
		}
	}
	if priv == "" {
		c := wclient.New(base, name)
		priv = c.PrivHex()
		if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err == nil {
			os.WriteFile(keyPath, []byte(priv), 0o600)
		}
		log.Printf("generated new mission-office key at %s", keyPath)
		return c
	}
	c, err := wclient.NewWithKey(base, name, priv)
	if err != nil {
		log.Fatalf("bad key file: %v", err)
	}
	return c
}

func loadIssued(p string) map[string]int64 {
	m := map[string]int64{}
	b, err := os.ReadFile(p)
	if err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func saveIssued(p string, m map[string]int64) {
	b, _ := json.Marshal(m)
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, b, 0o600)
}

func data(m map[string]any, k string) any {
	if d, ok := m["data"].(map[string]any); ok {
		return d[k]
	}
	return nil
}

var _ = fmt.Sprintf
