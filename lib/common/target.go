package common

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"time"
)

// ParseTargetAddress parses an upstream target entry. In addition to the
// legacy "host:port" form it accepts an explicit "http://" or "https://"
// scheme, so a host can point at HTTP and HTTPS backends with the same
// configuration format. The returned useTLS flag tells the dialer to wrap
// the connection with TLS before speaking HTTP to the backend.
func ParseTargetAddress(raw string) (addr string, useTLS bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, errors.New("empty target address")
	}

	lower := strings.ToLower(s)
	hasScheme := false
	switch {
	case strings.HasPrefix(lower, "https://"):
		useTLS = true
		hasScheme = true
		s = s[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		hasScheme = true
		s = s[len("http://"):]
	}

	if !hasScheme {
		// A trailing "/" enables nginx-like Location prefix stripping for the
		// forwarded path, but it is not part of the dial address.
		s = strings.TrimRight(s, "/")
		if s == "" {
			return "", false, errors.New("empty target address")
		}
		// Keep the legacy behaviour: a bare port means 127.0.0.1:port.
		return FormatAddress(s), false, nil
	}

	// Strip any path/query part; nps targets only carry scheme and authority.
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "", useTLS, errors.New("empty target host")
	}

	if _, _, splitErr := net.SplitHostPort(s); splitErr != nil {
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			// Bracketed IPv6 literal without a port.
			if useTLS {
				s += ":443"
			} else {
				s += ":80"
			}
		} else if !strings.Contains(s, ":") {
			if useTLS {
				s += ":443"
			} else {
				s += ":80"
			}
		} else {
			// Malformed authority (or a bare IPv6 address without brackets).
			return "", useTLS, splitErr
		}
	}
	return s, useTLS, nil
}

// TargetStripsLocationPrefix reports whether a target entry ends with "/".
// Similar to nginx proxy_pass with a URI ending in "/", the matched Location
// prefix is then removed from the path forwarded to the backend.
func TargetStripsLocationPrefix(raw string) bool {
	return strings.HasSuffix(strings.TrimSpace(raw), "/")
}

// StripLocationPrefix applies nginx proxy_pass trailing-slash semantics:
// the matched location prefix is removed from path and the remainder is
// returned with a leading "/". Query parameters are not part of path and
// are preserved by the caller.
func StripLocationPrefix(path, location string) (string, bool) {
	if path == "" {
		path = "/"
	}
	if location == "" {
		location = "/"
	}
	if !strings.HasPrefix(path, location) {
		return path, false
	}
	rest := strings.TrimPrefix(path, location)
	if rest == "" {
		return "/", true
	}
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return rest, true
}

// HostWithoutPort returns the host part of "host:port" or the trimmed value
// when no port is present. IPv6 literals keep their brackets removed.
func HostWithoutPort(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return strings.Trim(addr, "[]")
}

// TargetServerName picks the TLS SNI server name for a backend TLS
// connection. When the target itself is an IP address (common for an
// internal HTTPS backend), the frontend host is used so virtual-hosted
// HTTPS services still receive the expected SNI.
func TargetServerName(addr, fallback string) string {
	host := HostWithoutPort(addr)
	if host == "" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		return HostWithoutPort(fallback)
	}
	return host
}

// DialTarget dials a target address, optionally upgrading the connection to
// TLS when the target uses the https:// scheme and the caller enabled backend
// TLS. Backend certificate verification is intentionally skipped so
// self-signed or expired certificates do not break forwarding.
func DialTarget(connType, rawTarget string, timeout time.Duration, enableTLS bool, serverNameFallback string) (net.Conn, error) {
	addr, useTLS, err := ParseTargetAddress(rawTarget)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout(connType, addr, timeout)
	if err != nil {
		return nil, err
	}
	if !enableTLS || !useTLS || !strings.HasPrefix(connType, "tcp") {
		return conn, nil
	}

	cfg := &tls.Config{
		// Backend services are often reachable only through self-signed or
		// expired certificates; mirror a browser's "ignore certificate
		// errors" behaviour instead of failing the forwarded request.
		InsecureSkipVerify: true, //nolint:gosec
		ServerName:         TargetServerName(addr, serverNameFallback),
		NextProtos:         []string{"http/1.1"},
		// Legacy BMC/HTTPS management interfaces may still only offer
		// TLS 1.0/1.1, so keep the client side permissive.
		MinVersion: tls.VersionTLS10,
	}
	tlsConn := tls.Client(conn, cfg)
	if timeout > 0 {
		_ = tlsConn.SetDeadline(time.Now().Add(timeout))
	}
	if err := tlsConn.Handshake(); err != nil {
		_ = tlsConn.Close()
		return nil, err
	}
	if timeout > 0 {
		_ = tlsConn.SetDeadline(time.Time{})
	}
	return tlsConn, nil
}
