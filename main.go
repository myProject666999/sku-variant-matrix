package main

import (
	"log"
	"net/http"
	"os"
)

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}
	h := NewHandler(NewStore())
	log.Printf("sku-variant-matrix listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, h.Router()))
}
