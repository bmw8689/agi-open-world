package main

import (
	"flag"
	"log"
	"net/http"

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
	log.Fatal(http.ListenAndServe(*addr, k.Handler()))
}
