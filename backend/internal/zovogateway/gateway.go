// Package zovogateway sends card-platform calls to the overseas Zovo
// gateway over HTTP/2 with mutual TLS. It is inert unless
// ZOVO_GATEWAY_ENABLED is set, and a configured gateway never falls
// back to a proxy or a direct dial.
package zovogateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	envEnabled    = "ZOVO_GATEWAY_ENABLED"
	envOrigin     = "ZOVO_GATEWAY_ORIGIN"
	envServerName = "ZOVO_GATEWAY_SERVER_NAME"
	envCAFile     = "ZOVO_GATEWAY_CA_FILE"
	envCertFile   = "ZOVO_GATEWAY_CERT_FILE"
	envKeyFile    = "ZOVO_GATEWAY_KEY_FILE"
)

// IdleConnTimeout matches the gateway's HTTP/2 idle timeout.
const idleTimeout = 120 * time.Second

var allowedHosts = map[string]struct{}{
	"zovocard.com":         {},
	"sandbox.zovocard.com": {},
}

var strippedHeaders = []string{
	"X-Api-Key",
	"X-App-Id",
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Real-Ip",
	"Host",
}

type gatewayTransport struct {
	origin *url.URL
	base   http.RoundTripper
}

var (
	poolMu  sync.Mutex
	poolKey string
	pool    *gatewayTransport
)

func init() {
	if testingBinary() {
		return
	}
	rt, err := RoundTripper()
	if err != nil {
		log.Fatalf("zovo gateway: %v", err)
	}
	if rt != nil {
		log.Printf("zovo gateway: enabled")
	}
}

func testingBinary() bool {
	if strings.HasSuffix(os.Args[0], ".test") {
		return true
	}
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "-test.") {
			return true
		}
	}
	return false
}

// Validate loads the gateway configuration. A disabled gateway is valid.
// An enabled gateway with a missing or unusable certificate refuses startup.
func Validate() error {
	_, err := RoundTripper()
	return err
}

// RoundTripper returns the shared HTTP/2 gateway pool when the gateway is
// enabled. It returns (nil, nil) when the gateway is off, leaving the caller
// on its existing transport. An enabled but invalid configuration returns
// an error and no transport, so the caller cannot fall back.
func RoundTripper() (http.RoundTripper, error) {
	on, err := enabled()
	if err != nil || !on {
		return nil, err
	}
	origin := strings.TrimSpace(os.Getenv(envOrigin))
	name := strings.TrimSpace(os.Getenv(envServerName))
	caFile := strings.TrimSpace(os.Getenv(envCAFile))
	certFile := strings.TrimSpace(os.Getenv(envCertFile))
	keyFile := strings.TrimSpace(os.Getenv(envKeyFile))
	if origin == "" || name == "" || caFile == "" || certFile == "" || keyFile == "" {
		return nil, errors.New("zovo gateway: missing " + missing(origin, name, caFile, certFile, keyFile))
	}
	key := origin + "\n" + name + "\n" + caFile + "\n" + certFile + "\n" + keyFile
	poolMu.Lock()
	defer poolMu.Unlock()
	if pool != nil && poolKey == key {
		return pool, nil
	}
	rt, err := build(origin, name, caFile, certFile, keyFile)
	if err != nil {
		return nil, err
	}
	pool = rt
	poolKey = key
	return rt, nil
}

func missing(origin, name, caFile, certFile, keyFile string) string {
	var parts []string
	if origin == "" {
		parts = append(parts, envOrigin)
	}
	if name == "" {
		parts = append(parts, envServerName)
	}
	if caFile == "" {
		parts = append(parts, envCAFile)
	}
	if certFile == "" {
		parts = append(parts, envCertFile)
	}
	if keyFile == "" {
		parts = append(parts, envKeyFile)
	}
	return strings.Join(parts, ", ")
}

func enabled() (bool, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envEnabled))) {
	case "", "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, errors.New("zovo gateway: ZOVO_GATEWAY_ENABLED is invalid")
	}
}

func build(origin, serverName, caFile, certFile, keyFile string) (*gatewayTransport, error) {
	parsed, err := parseOrigin(origin)
	if err != nil {
		return nil, err
	}
	if !validServerName(serverName) {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_SERVER_NAME rejected")
	}
	caPEM, err := readRegular(caFile, envCAFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_CA_FILE is not a certificate bundle")
	}
	certPEM, err := readRegular(certFile, envCertFile)
	if err != nil {
		return nil, err
	}
	keyPEM, err := readKey(keyFile)
	if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || len(cert.Certificate) == 0 {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_CERT_FILE is not a valid client certificate")
	}
	if _, err := x509.ParseCertificate(cert.Certificate[0]); err != nil {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_CERT_FILE is not a valid client certificate")
	}
	base := &http.Transport{
		// Never honor HTTP_PROXY / HTTPS_PROXY. Gateway mode dials the origin directly.
		Proxy: func(*http.Request) (*url.URL, error) { return nil, nil },
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			ServerName:   serverName,
			RootCAs:      roots,
			Certificates: []tls.Certificate{cert},
		},
	}
	return &gatewayTransport{origin: parsed, base: base}, nil
}

func parseOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_ORIGIN rejected")
	}
	return &url.URL{Scheme: "https", Host: u.Host}, nil
}

func validServerName(name string) bool {
	if name == "" || len(name) > 253 || strings.ContainsAny(name, " \t\r\n/\\:@") ||
		strings.Contains(name, "..") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") ||
		!strings.Contains(name, ".") || net.ParseIP(name) != nil {
		return false
	}
	return true
}

func readRegular(path, envName string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("zovo gateway: %s is missing or not a regular file", envName)
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("zovo gateway: %s is missing or not a regular file", envName)
	}
	return buf, nil
}

func readKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_KEY_FILE must be a regular file readable only by its owner")
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("zovo gateway: ZOVO_GATEWAY_KEY_FILE must be a regular file readable only by its owner")
	}
	return buf, nil
}

func (t *gatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("zovo gateway: target rejected")
	}
	next, host, err := rewrite(t.origin, req.URL)
	if err != nil {
		return nil, err
	}
	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	out := req.Clone(ctx)
	out.URL = next
	out.Host = next.Host
	out.RequestURI = ""
	strip(out.Header)
	if out.Trailer != nil {
		strip(out.Trailer)
	}
	out.Header.Set("X-Zovo-Host", host)
	// A non-GET with GetBody set is replayable. Drop it so a lost response
	// cannot be written twice. GET keeps the caller's existing replay rules.
	if out.Method != http.MethodGet && out.Method != http.MethodHead {
		out.GetBody = nil
	}
	return t.base.RoundTrip(out)
}

func (t *gatewayTransport) CloseIdleConnections() {
	type idle interface{ CloseIdleConnections() }
	if c, ok := t.base.(idle); ok {
		c.CloseIdleConnections()
	}
}

func strip(h http.Header) {
	for _, name := range strippedHeaders {
		h.Del(name)
	}
}

func rewrite(origin *url.URL, src *url.URL) (*url.URL, string, error) {
	if src.Scheme != "https" || src.User != nil || src.Fragment != "" || src.Opaque != "" {
		return nil, "", errors.New("zovo gateway: target rejected")
	}
	host := strings.ToLower(src.Hostname())
	if _, ok := allowedHosts[host]; !ok {
		return nil, "", errors.New("zovo gateway: target rejected")
	}
	if port := src.Port(); port != "" && port != "443" {
		return nil, "", errors.New("zovo gateway: target rejected")
	}
	if src.Path == "" || !strings.HasPrefix(src.Path, "/") || strings.Contains(src.Path, `\`) ||
		strings.Contains(src.RawPath, `\`) || strings.Contains(src.Path, "//") || strings.Contains(src.RawPath, "//") {
		return nil, "", errors.New("zovo gateway: target rejected")
	}
	for _, seg := range strings.Split(src.Path, "/") {
		if seg == ".." || seg == "." {
			return nil, "", errors.New("zovo gateway: target rejected")
		}
	}
	out := &url.URL{
		Scheme:   origin.Scheme,
		Host:     origin.Host,
		Path:     "/v1/zovo" + src.Path,
		RawQuery: src.RawQuery,
	}
	if src.RawPath != "" {
		out.RawPath = "/v1/zovo" + src.RawPath
	}
	return out, host, nil
}
