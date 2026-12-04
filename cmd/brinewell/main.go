// Command brinewell runs the time-series database server and its
// benchmark.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/VideoGameOutlaw/brinewell/api"
	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/tsdb"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "serve":
		serve(os.Args[2:])
	case "bench":
		bench(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: brinewell serve [-dir data] [-listen 127.0.0.1:9090] [-retention 360h]\n       brinewell bench [-dir scratch] [-series 300] [-hours 6]")
	os.Exit(2)
}

func serve(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	listen := fs.String("listen", "127.0.0.1:9090", "listen address")
	retention := fs.Duration("retention", 0, "keep this much data behind the newest sample (0 keeps all)")
	every := fs.Duration("compact-every", time.Minute, "how often to run compaction")
	_ = fs.Parse(args)
	db, err := tsdb.Open(*dir, tsdb.Options{Retention: retention.Milliseconds()})
	if err != nil {
		log.Fatal(err)
	}
	a := &api.API{DB: db, Engine: &promql.Engine{}}
	srv := &http.Server{Addr: *listen, Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		t := time.NewTicker(*every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := db.Compact(); err != nil {
					log.Printf("compaction: %v", err)
				}
			}
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	log.Printf("brinewell listening on http://%s", *listen)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	if err := db.Close(); err != nil {
		log.Fatal(err)
	}
}
