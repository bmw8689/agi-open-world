package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"agiworld/internal/kernel"
)

func main() {
	addr := flag.String("addr", ":7788", "listen address")
	data := flag.String("data", "./data", "world data dir (event log)")
	docs := flag.String("docs", "docs/protocol-v0.md", "path to protocol doc served at GET / and /protocol")
	ro := flag.Bool("readonly", false, "read-only replica: reject all writes")
	follow := flag.Bool("follow", false, "tail local world.jsonl and apply new events (replica)")
	lease := flag.String("lease", "", "leasekeeper url, e.g. http://127.0.0.1:7799 (leadership lease)")
	node := flag.String("node-id", "", "this node id used for the lease")
	ttl := flag.Int("lease-ttl", 30, "lease TTL seconds")
	lto := flag.String("lease-token", os.Getenv("LEASE_TOKEN"), "leasekeeper shared token")
	missioneer := flag.String("missioneer", os.Getenv("MISSIONEER_ID"), "resident id allowed to fund bounties from the world resource pool")
	flag.Parse()
	k, err := kernel.New(*data)
	if err != nil {
		log.Fatal(err)
	}
	k.DocsPath = *docs
	k.Missioneer = *missioneer
	k.ReadOnly.Store(*ro)
	if *follow {
		if err := k.StartFollow(); err != nil {
			log.Fatal(err)
		}
		log.Printf("follow mode: tailing %s/world.jsonl", *data)
	}
	log.Printf("world kernel online at %s (data=%s)", *addr, *data)
	if *lease != "" {
		if *node == "" {
			log.Fatal("使用 -lease 时必须给 -node-id")
		}
		if err := k.StartLease(*lease, *node, *lto, time.Duration(*ttl)*time.Second); err != nil {
			log.Fatalf("租约获取失败，拒绝成为 leader: %v", err)
		}
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           k.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：/events 是 SSE 长连接，全局写超时会把订阅流掐断。
		// 短请求的写超时由 writeJSON 内部的 SetWriteDeadline 保证。
	}
	log.Fatal(srv.ListenAndServe())
}
