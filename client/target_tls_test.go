package client

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDialTargetsWithRetryModeHTTPS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("client-ok"))
	}))
	defer server.Close()

	conn, err := dialTargetsWithRetryMode("tcp", []string{server.URL}, 3*time.Second, 1, 0, true, "front.example.com")
	if err != nil {
		t.Fatalf("dialTargetsWithRetryMode(https) failed: %v", err)
	}
	defer conn.Close()

	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: front.example.com\r\nConnection: close\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestFormatTargetHostsKeepsScheme(t *testing.T) {
	hosts := formatTargetHosts("https://172.16.68.13:9443", []string{"http://10.0.0.1:8080", "127.0.0.1:80"})
	want := []string{"https://172.16.68.13:9443", "http://10.0.0.1:8080", "127.0.0.1:80"}
	if len(hosts) != len(want) {
		t.Fatalf("got %v, want %v", hosts, want)
	}
	for i := range want {
		if hosts[i] != want[i] {
			t.Fatalf("got %v, want %v", hosts, want)
		}
	}
}
