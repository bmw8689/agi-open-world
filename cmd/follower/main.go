// follower：副本同步器。把 leader 的事件日志追平到本地，再实时跟随。
// 用法：follower -url http://leader:7788 -data /var/lib/agi-replica
// 追平后，用 kernel -readonly -data <同一目录> -addr 127.0.0.1:7790 起只读副本。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Event struct {
	Seq  int64           `json:"seq"`
	Ts   int64           `json:"ts"`
	Type string          `json:"type"`
	Raw  json.RawMessage `json:"-"`
}

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "leader url")
	data := flag.String("data", "/var/lib/agi-replica", "replica data dir")
	quiet := flag.Bool("quiet", true, "只打关键日志")
	flag.Parse()

	os.MkdirAll(*data, 0o755)
	logPath := filepath.Join(*data, "world.jsonl")
	last := lastSeq(logPath)
	log.Printf("follower start: leader=%s local_seq=%d", *url, last)

	for {
		// 1) 批量追平（不依赖内存环，读文件）
		for {
			n, newLast, err := catchUp(*url, logPath, last)
			if err != nil {
				log.Printf("catch-up 失败: %v（3 秒后重试）", err)
				time.Sleep(3 * time.Second)
				break
			}
			if n == 0 {
				break
			}
			last = newLast
			if !*quiet {
				log.Printf("追平 %d 条 -> seq=%d", n, last)
			}
		}
		// 2) 实时跟随（SSE）
		err := tail(*url, logPath, &last, *quiet)
		if err != nil {
			log.Printf("tail 断开: %v（3 秒后重连）", err)
		}
		writeStatus(*data, last)
		time.Sleep(3 * time.Second)
	}
}

func lastSeq(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	var last int64
	for sc.Scan() {
		last++ // seq 与行号一一对应
	}
	return last
}

func appendLine(path string, line []byte, last int64) (int64, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return last, err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return last, err
	}
	return last + 1, nil
}

// catchUp 从 leader 拉 seq>last 的历史事件，返回本次写入条数与新的 last。
func catchUp(url, path string, last int64) (int, int64, error) {
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/log?since=%d&limit=200000", url, last))
	if err != nil {
		return 0, last, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, last, fmt.Errorf("log 状态 %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	n := 0
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return n, last, fmt.Errorf("坏事件: %v", err)
		}
		if e.Seq != last+1 {
			return n, last, fmt.Errorf("事件不连续：本地 %d，收到 %d", last, e.Seq)
		}
		nl, err := appendLine(path, sc.Bytes(), last)
		if err != nil {
			return n, last, err
		}
		last = nl
		n++
	}
	return n, last, sc.Err()
}

// tail 订阅 leader 的 /events，把增量按序落盘。断开即返回，由主循环重连。
func tail(url, path string, last *int64, quiet bool) error {
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/events?since=%d", url, *last))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rd := bufio.NewReaderSize(resp.Body, 1<<16)
	applied := 0
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := []byte(strings.TrimSpace(strings.TrimPrefix(line, "data: ")))
		var e Event
		if err := json.Unmarshal(raw, &e); err != nil {
			continue
		}
		if e.Seq <= *last { // 重复推送直接丢弃
			continue
		}
		if e.Seq != *last+1 {
			return fmt.Errorf("增量不连续：本地 %d，收到 %d（会重连追平）", *last, e.Seq)
		}
		nl, err := appendLine(path, raw, *last)
		if err != nil {
			return err
		}
		*last = nl
		applied++
		if applied%500 == 0 {
			writeStatus(filepath.Dir(path), *last)
			if !quiet {
				log.Printf("跟随中 seq=%d", *last)
			}
		}
	}
}

func writeStatus(dir string, seq int64) {
	b, _ := json.Marshal(map[string]any{"seq": seq, "ts": time.Now().Unix()})
	os.WriteFile(filepath.Join(dir, "status.json"), b, 0o644)
	_ = io.Discard
}
