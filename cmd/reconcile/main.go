// reconcile：把"回到现场的旧节点"补齐到 leader 的最新状态。
// 场景：leader 崩溃前最后几秒的事件没同步过去，切换后旧机比新机少一段。
// 用法：
//   bin/reconcile -from http://127.0.0.1:7788 -to-data /var/lib/agi-replica        # 只报告缺口
//   bin/reconcile -from http://127.0.0.1:7788 -to-data /var/lib/agi-replica -apply # 真补
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type Event struct {
	Seq  int64  `json:"seq"`
	Ts   int64  `json:"ts"`
	Type string `json:"type"`
}

// scan：返回最后一个完整行的字节偏移、行数（即最后一条 seq）
func scan(path string) (lastOff int64, lastSeq int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	off := int64(0)
	for sc.Scan() {
		line := sc.Bytes()
		l := int64(len(line)) + 1
		if len(line) == 0 {
			off += l
			continue
		}
		var ev Event
		if json.Unmarshal(line, &ev) != nil {
			// 坏行不推进 lastOff，留给人工
			off += l
			continue
		}
		lastSeq = ev.Seq
		off += l
		lastOff = off
	}
	// 文件末尾若有半行（没有换行），Scanner 已吃掉它，但 lastOff 停在最后一个完整行
	return lastOff, lastSeq, sc.Err()
}

func fetch(base string, since int64, limit int) ([]byte, int64, error) {
	url := fmt.Sprintf("%s/api/v1/log?since=%d&limit=%d", base, since, limit)
	c := &http.Client{Timeout: 30 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, 0, fmt.Errorf("源返回 %d", resp.StatusCode)
	}
	var srcSeq int64
	fmt.Sscan(resp.Header.Get("X-World-Seq"), &srcSeq)
	b, err := io.ReadAll(resp.Body)
	return b, srcSeq, err
}

func main() {
	from := flag.String("from", "http://127.0.0.1:7788", "源内核地址（只绑 127.0.0.1，跨机请用 ssh -L 隧道）")
	toData := flag.String("to-data", "", "要补齐的数据目录（world.jsonl 所在）")
	apply := flag.Bool("apply", false, "真正写入；不加则只报告")
	max := flag.Int("max", 200000, "单次最多补多少条")
	flag.Parse()
	if *toData == "" {
		fmt.Fprintln(os.Stderr, "必须给 -to-data")
		os.Exit(2)
	}
	path := filepath.Join(*toData, "world.jsonl")
	lastOff, lastSeq, err := scan(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读目标失败:", err)
		os.Exit(1)
	}

	// 源：从 lastSeq 之后开始分页拉
	var missing []byte
	n := 0
	cur := lastSeq
	var srcSeq int64
	for n < *max {
		b, sq, err := fetch(*from, cur, 5000)
		if err != nil {
			fmt.Fprintln(os.Stderr, "拉源失败:", err)
			os.Exit(1)
		}
		srcSeq = sq
		if len(b) == 0 {
			break
		}
		lines := 0
		for _, ln := range splitLines(b) {
			var ev Event
			if json.Unmarshal(ln, &ev) != nil {
				continue
			}
			if ev.Seq != cur+1 {
				fmt.Printf("缺口不连续：期望 seq=%d，源给 %d（源端历史可能已丢，需全量重同步）\n", cur+1, ev.Seq)
				os.Exit(3)
			}
			cur = ev.Seq
			missing = append(missing, ln...)
			missing = append(missing, '\n')
			n++
			lines++
		}
		if lines == 0 {
			break
		}
	}

	fmt.Printf("目标 %s：最后 seq=%d（%d 字节点）\n", path, lastSeq, lastOff)
	fmt.Printf("源当前 seq=%d\n", srcSeq)
	fmt.Printf("缺口：%d 条\n", n)
	if n == 0 {
		fmt.Println("结论：已对齐，无需补。")
		return
	}
	if lastSeq > srcSeq {
		fmt.Println("结论：目标反而超前源 —— 可能是双主残留，必须人工比对，拒绝自动处理。")
		os.Exit(4)
	}
	if !*apply {
		fmt.Println("结论：仅报告模式，未写入。加 -apply 执行补齐。")
		return
	}
	// 先截掉末尾半行（副本边写边被杀时会有）
	if fi, err := os.Stat(path); err == nil && fi.Size() > lastOff {
		if err := os.Truncate(path, lastOff); err != nil {
			fmt.Fprintln(os.Stderr, "截断半行失败:", err)
			os.Exit(1)
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开目标失败:", err)
		os.Exit(1)
	}
	if _, err := f.Write(missing); err != nil {
		fmt.Fprintln(os.Stderr, "写入失败:", err)
		os.Exit(1)
	}
	f.Sync()
	f.Close()
	_, newSeq, _ := scan(path)
	fmt.Printf("已补齐 %d 条，目标现在 seq=%d（源=%d）\n", n, newSeq, srcSeq)
	if newSeq != srcSeq {
		fmt.Println("注意：仍有差额，再跑一次把剩下的补完。")
	}
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			if i > start {
				out = append(out, b[start:i])
			}
			start = i + 1
		}
	}
	return out
}
