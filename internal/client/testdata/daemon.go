// A short-lived Unix HTTP server for the client startup test.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"time"
)

func main() {
	path := flag.String("socket", "", "socket path")
	flag.Parse()
	l, err := net.Listen("unix", *path)
	if err != nil {
		panic(err)
	}
	defer l.Close()
	fmt.Println("started")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "{}")
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"provider":"mock"}`)
		cancel()
	})
	srv := http.Server{Handler: mux}
	go srv.Serve(l)
	<-ctx.Done()
	srv.Shutdown(context.Background())
}
