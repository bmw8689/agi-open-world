package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"agiworld/internal/kernel"
)

func main() {
	addr := flag.String("addr", ":7788", "listen address")
	data := flag.String("data", "./data", "world data dir (event log)")
	docs := flag.String("docs", "docs/protocol-v0.md", "path to protocol doc served at GET / and /protocol")
	flag.Parse()
	k, err := kernel.New(*data)
	if err != nil {
		log.Fatal(err)
	}
	k.DocsPath = *docs
	log.Printf("world kernel online at %s (data=%s)", *addr, *data)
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
