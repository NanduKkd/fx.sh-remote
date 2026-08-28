package main

import (
	"embed"
	"flag"
	"log"
	"net/http"

	"fxcaller/internal/api"
	"fxcaller/internal/config"
)

//go:embed all:web/dist
var webFS embed.FS

func main() {
	addr := flag.String("addr", "127.0.0.1:8877", "listen address")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	srv, err := api.New(cfg, webFS)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("fx-caller listening on http://%s (model=%s workspace=%s)", *addr, cfg.Model, cfg.Workspace)
	log.Fatal(http.ListenAndServe(*addr, srv.Handler()))
}
