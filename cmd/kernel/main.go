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
	flag.Parse()
	k, err := kernel.New(*data)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("world kernel online at %s (data=%s)", *addr, *data)
	log.Fatal(http.ListenAndServe(*addr, k.Handler()))
}
