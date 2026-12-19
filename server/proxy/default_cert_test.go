package proxy

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/astaxie/beego"
)

func setProxyTestConfig(t *testing.T, key, value string) {
	t.Helper()
	old := beego.AppConfig.String(key)
	if err := beego.AppConfig.Set(key, value); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
	t.Cleanup(func() {
		_ = beego.AppConfig.Set(key, old)
	})
}

func writeProxyTestCert(t *testing.T, dir string, serial int64) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "*.zjwm.cc"},
		DNSNames:     []string{"*.zjwm.cc", "zjwm.cc"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestDefaultCertificateStoreLoadsAndReloads(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeProxyTestCert(t, dir, 1)
	setProxyTestConfig(t, "https_default_cert_file", certPath)
	setProxyTestConfig(t, "https_default_key_file", keyPath)

	oldStore := defaultCertificates
	defaultCertificates = &defaultCertificateStore{}
	t.Cleanup(func() { defaultCertificates = oldStore })

	cert, ok := defaultCertificates.certificate()
	if !ok || cert == nil {
		t.Fatal("expected default certificate to load")
	}
	firstDER := append([]byte(nil), cert.Certificate[0]...)

	// Replace the certificate files and bump mtime so the reload is detected.
	certPath2, keyPath2 := writeProxyTestCert(t, dir, 2)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath2, future, future)
	_ = os.Chtimes(keyPath2, future, future)

	reloaded, ok := defaultCertificates.certificate()
	if !ok || reloaded == nil {
		t.Fatal("expected reloaded default certificate")
	}
	if bytes.Equal(firstDER, reloaded.Certificate[0]) {
		t.Fatal("expected default certificate to reload after file change")
	}
}

func TestDefaultCertificateStoreMissingFiles(t *testing.T) {
	setProxyTestConfig(t, "https_default_cert_file", filepath.Join(t.TempDir(), "missing.crt"))
	setProxyTestConfig(t, "https_default_key_file", filepath.Join(t.TempDir(), "missing.key"))

	oldStore := defaultCertificates
	defaultCertificates = &defaultCertificateStore{}
	t.Cleanup(func() { defaultCertificates = oldStore })

	if cert, ok := defaultCertificates.certificate(); ok || cert != nil {
		t.Fatalf("expected missing certificate to return false, got ok=%v cert=%v", ok, cert)
	}
}

func TestShouldTerminateDefaultHTTPS(t *testing.T) {
	setProxyTestConfig(t, "https_just_proxy", "true")
	if shouldTerminateDefaultHTTPS() {
		t.Fatal("https_just_proxy=true must keep passthrough")
	}
	setProxyTestConfig(t, "https_just_proxy", "false")
	if !shouldTerminateDefaultHTTPS() {
		t.Fatal("https_just_proxy=false must enable termination")
	}
}
