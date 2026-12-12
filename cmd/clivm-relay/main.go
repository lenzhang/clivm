// Command clivm-relay serves ephemeral CLIVM share tunnels. Use TLS or a
// trusted HTTP/1.1 reverse proxy that preserves upgrades and streams SSE.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"clivm/internal/share"
)

func main() {
	addr := flag.String("listen", ":7332", "HTTP listen address")
	cert := flag.String("cert", "", "TLS certificate chain")
	key := flag.String("key", "", "TLS private key")
	flag.Parse()
	srv := &http.Server{Addr: *addr, Handler: share.NewRelayServer(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	if *cert != "" || *key != "" {
		log.Fatal(srv.ListenAndServeTLS(*cert, *key))
	}
	log.Fatal(srv.ListenAndServe())
}
