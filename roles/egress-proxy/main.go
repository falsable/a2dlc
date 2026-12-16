// Command egress-proxy is the allowlist proxy of a2dlc's provider network. It reads A2DLC_EGRESS_ALLOW (comma-separated
// hostnames) and serves HTTP CONNECT on :3128. With -healthcheck it dials its own port and exits 0 when it answers;
// the launcher uses that to wait until the proxy is up before it starts the role. With -usage it prints the running proxy's
// usage totals as JSON; the launcher reads them around each role.
package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

const listenAddr = ":3128"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "-healthcheck" {
		c, err := net.DialTimeout("tcp", "127.0.0.1"+listenAddr, 2*time.Second)
		if err != nil {
			log.Print(err)
			os.Exit(1)
		}
		c.Close()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "-usage" {
		if err := printUsage(os.Stdout, "http://127.0.0.1"+listenAddr); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	allow, err := ParseAllow(os.Getenv("A2DLC_EGRESS_ALLOW"))
	if err != nil {
		log.Print(err)
		os.Exit(2)
	}
	routes, err := ParseRoutes(os.Getenv("A2DLC_EGRESS_ROUTES"), allow)
	if err != nil {
		log.Print(err)
		os.Exit(2)
	}
	log.Printf("egress-proxy listening on %s with %d allowed hosts and %d routes", listenAddr, len(allow), len(routes))
	srv := &http.Server{Addr: listenAddr, Handler: NewProxy(allow, routes), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func printUsage(w io.Writer, proxy string) error {
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(proxy + usagePath)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}
