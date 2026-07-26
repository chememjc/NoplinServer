// Command noplin-healthcheck probes the local Noplin server's /api/ping
// endpoint and exits 0 on HTTP 200, 1 otherwise. It exists because the
// distroless container image has no shell or curl for a Docker HEALTHCHECK.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	url := os.Getenv("NOPLIN_HEALTHCHECK_URL")
	if url == "" {
		url = "http://127.0.0.1:22300/api/ping"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: unexpected status %s\n", resp.Status)
		os.Exit(1)
	}
}
