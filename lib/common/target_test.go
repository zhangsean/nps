package common

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseTargetAddress(t *testing.T) {
	tests := []struct {
		raw     string
		addr    string
		useTLS  bool
		wantErr bool
	}{
		{raw: "127.0.0.1:8080", addr: "127.0.0.1:8080"},
		{raw: "127.0.0.1:8080/", addr: "127.0.0.1:8080"},
		{raw: "8080", addr: "127.0.0.1:8080"},
		{raw: "8080/", addr: "127.0.0.1:8080"},
		{raw: "http://example.com", addr: "example.com:80"},
		{raw: "http://example.com:8080/", addr: "example.com:8080"},
		{raw: "https://172.16.68.13:9443/", addr: "172.16.68.13:9443", useTLS: true},
		{raw: "HTTPS://Example.com", addr: "Example.com:443", useTLS: true},
		{raw: "https://[::1]", addr: "[::1]:443", useTLS: true},
		{raw: "https://[::1]:9443", addr: "[::1]:9443", useTLS: true},
		{raw: "  https://172.16.68.13:9443  ", addr: "172.16.68.13:9443", useTLS: true},
		{raw: "https://", wantErr: true},
		{raw: "", wantErr: true},
	}
	for _, tt := range tests {
		addr, useTLS, err := ParseTargetAddress(tt.raw)
		if tt.wantErr {
			if err == nil {
				t.Fatalf("ParseTargetAddress(%q) expected error, got %q tls=%v", tt.raw, addr, useTLS)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseTargetAddress(%q) unexpected error: %v", tt.raw, err)
		}
		if addr != tt.addr || useTLS != tt.useTLS {
			t.Fatalf("ParseTargetAddress(%q) = (%q, %v), want (%q, %v)", tt.raw, addr, useTLS, tt.addr, tt.useTLS)
		}
	}
}

func TestTargetStripsLocationPrefix(t *testing.T) {
	if !TargetStripsLocationPrefix("https://172.16.68.13:9443/") {
		t.Fatal("expected https:// target ending with / to enable location stripping")
	}
	if !TargetStripsLocationPrefix("127.0.0.1:8080/") {
		t.Fatal("expected bare target ending with / to enable location stripping")
	}
	if TargetStripsLocationPrefix("https://172.16.68.13:9443") {
		t.Fatal("target without trailing slash must not enable location stripping")
	}
}

func TestStripLocationPrefix(t *testing.T) {
	tests := []struct {
		path     string
		location string
		want     string
		rewrite  bool
	}{
		{path: "/app/foo/bar", location: "/app/", want: "/foo/bar", rewrite: true},
		{path: "/app/", location: "/app/", want: "/", rewrite: true},
		{path: "/app", location: "/app", want: "/", rewrite: true},
		{path: "/app/foo", location: "/app", want: "/foo", rewrite: true},
		{path: "/foo", location: "/", want: "/foo", rewrite: true},
		{path: "/foo/bar", location: "/app/", want: "/foo/bar", rewrite: false},
		{path: "", location: "/", want: "/", rewrite: true},
	}
	for _, tt := range tests {
		got, ok := StripLocationPrefix(tt.path, tt.location)
		if got != tt.want || ok != tt.rewrite {
			t.Fatalf("StripLocationPrefix(%q, %q) = (%q, %v), want (%q, %v)", tt.path, tt.location, got, ok, tt.want, tt.rewrite)
		}
	}
}

func TestTargetServerName(t *testing.T) {
	if got := TargetServerName("172.16.68.13:9443", "waf.zjwm.cc"); got != "waf.zjwm.cc" {
		t.Fatalf("TargetServerName for IP target = %q, want waf.zjwm.cc", got)
	}
	if got := TargetServerName("backend.internal:9443", "waf.zjwm.cc"); got != "backend.internal" {
		t.Fatalf("TargetServerName for DNS target = %q, want backend.internal", got)
	}
}

func TestDialTargetHTTPSIgnoresSelfSignedCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	conn, err := DialTarget("tcp", server.URL, 3*time.Second, true, "")
	if err != nil {
		t.Fatalf("DialTarget(https) failed: %v", err)
	}
	defer conn.Close()

	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestDialTargetHTTPDoesNotUseTLS(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	conn, err := DialTarget("tcp", server.URL, 3*time.Second, true, "")
	if err != nil {
		t.Fatalf("DialTarget(http) failed: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestDialTargetHTTPSIgnoresExpiredCertificate(t *testing.T) {
	cert, err := generateTestCertificate(time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 1024)
				_, _ = conn.Read(buf)
				_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
			}(c)
		}
	}()

	target := "https://" + listener.Addr().String()
	conn, err := DialTarget("tcp", target, 3*time.Second, true, "")
	if err != nil {
		t.Fatalf("DialTarget(expired cert) failed: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func generateTestCertificate(notBefore, notAfter time.Time) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "expired.test"},
		DNSNames:     []string{"expired.test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return tls.X509KeyPair(certPEM, keyPEM)
}
