package proxy

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ehang.io/nps/lib/common"
	"github.com/astaxie/beego"
	"github.com/astaxie/beego/logs"
)

// defaultCertificateStore loads the global wildcard certificate configured by
// https_default_cert_file / https_default_key_file. The files are checked by
// modification time and size, so a renewed certificate is picked up without
// restarting nps.
type defaultCertificateStore struct {
	mu       sync.Mutex
	certPath string
	keyPath  string
	certMod  time.Time
	keyMod   time.Time
	certSize int64
	keySize  int64
	cert     *tls.Certificate
	lastLog  string
}

var defaultCertificates = &defaultCertificateStore{}

func resolveRuntimeFilePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(common.GetRunPath(), path)
}

func (s *defaultCertificateStore) logOnce(msg string) {
	if s.lastLog == msg {
		return
	}
	s.lastLog = msg
	logs.Notice("%s", msg)
}

// certificate returns the currently configured default certificate. A
// previously loaded certificate is kept when a reload fails (for example
// while certbot is partway through replacing the files).
func (s *defaultCertificateStore) certificate() (*tls.Certificate, bool) {
	certPath := resolveRuntimeFilePath(beego.AppConfig.String("https_default_cert_file"))
	keyPath := resolveRuntimeFilePath(beego.AppConfig.String("https_default_key_file"))
	if certPath == "" || keyPath == "" {
		return nil, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	certInfo, certErr := os.Stat(certPath)
	keyInfo, keyErr := os.Stat(keyPath)
	if certErr != nil || keyErr != nil {
		msg := "https default certificate is not readable, keep TLS passthrough"
		if certErr != nil {
			msg += ": " + certErr.Error()
		} else {
			msg += ": " + keyErr.Error()
		}
		s.logOnce(msg)
		if s.cert != nil {
			return s.cert, true
		}
		return nil, false
	}

	if s.cert != nil && s.certPath == certPath && s.keyPath == keyPath &&
		s.certMod.Equal(certInfo.ModTime()) && s.keyMod.Equal(keyInfo.ModTime()) &&
		s.certSize == certInfo.Size() && s.keySize == keyInfo.Size() {
		return s.cert, true
	}

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		s.logOnce("https default certificate read failed: " + err.Error())
		if s.cert != nil {
			return s.cert, true
		}
		return nil, false
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		s.logOnce("https default certificate key read failed: " + err.Error())
		if s.cert != nil {
			return s.cert, true
		}
		return nil, false
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		s.logOnce("https default certificate is invalid: " + err.Error())
		if s.cert != nil {
			return s.cert, true
		}
		return nil, false
	}

	s.certPath = certPath
	s.keyPath = keyPath
	s.certMod = certInfo.ModTime()
	s.keyMod = keyInfo.ModTime()
	s.certSize = certInfo.Size()
	s.keySize = keyInfo.Size()
	s.cert = &cert
	s.lastLog = ""
	return s.cert, true
}

// shouldTerminateDefaultHTTPS reports whether hosts without their own
// certificate should be terminated locally with the default certificate.
// https_just_proxy defaults to true (TLS passthrough); setting it to false
// enables certificate termination.
func shouldTerminateDefaultHTTPS() bool {
	justProxy, err := beego.AppConfig.Bool("https_just_proxy")
	if err != nil {
		return false
	}
	return !justProxy
}
