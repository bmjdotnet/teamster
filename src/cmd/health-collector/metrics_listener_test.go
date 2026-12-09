package main

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// A port clash is reported once, synchronously, as an error the caller logs at
// WARN; it never panics and the process is free to carry on.
func TestServeMetrics_PortClashReturnsError(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := serveMetrics(held.Addr().String(), http.NewServeMux()); err == nil {
		t.Fatal("bind of a held port must return an error")
	}
}

func TestServeMetrics_ServesWhenFree(t *testing.T) {
	probe, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := probe.Addr().String()
	probe.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	if err := serveMetrics(addr, mux); err != nil {
		t.Fatalf("serveMetrics: %v", err)
	}
	var body string
	for i := 0; i < 20; i++ {
		if resp, err := http.Get("http://" + addr + "/metrics"); err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body = string(b)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if body != "ok" {
		t.Errorf("/metrics body = %q", body)
	}
}
