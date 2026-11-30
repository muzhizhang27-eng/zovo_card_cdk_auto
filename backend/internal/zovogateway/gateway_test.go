package zovogateway_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuzi/cdk-recharge-system/internal/cardplatform"
	"github.com/tuzi/cdk-recharge-system/internal/zovogateway"
)

const (
	secret     = "sk_test_DO_NOT_LOG"
	serverName = "zovo-gateway.lanting.internal"
	clientSAN  = "hz.zovo-gateway.lanting.internal"
)

type hit struct {
	method      string
	path        string
	query       string
	zovoHost    string
	idem        string
	device      string
	accept      string
	contentType string
	body        string
	proto       int
	peerSAN     string
	headers     http.Header
}

func TestDisabledLeavesProxyPathUnchanged(t *testing.T) {
	gw := newGateway(t, http.StatusOK, `{"ok":true}`)
	proxy := newCountingProxy(t)
	t.Setenv("ZOVO_GATEWAY_ENABLED", "false")
	t.Setenv("ZOVO_GATEWAY_ORIGIN", "https://user:"+secret+"@127.0.0.1:9")
	t.Setenv("ZOVO_GATEWAY_CA_FILE", filepath.Join(t.TempDir(), "missing.crt"))
	t.Setenv("CARD_API_PROXY_URL", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	if err := zovogateway.Validate(); err != nil {
		t.Fatal(err)
	}
	client := cardplatform.NewHTTPClient(time.Second)
	if _, err := client.Get("https://zovocard.com/health"); err == nil {
		t.Fatal("refused proxy unexpectedly succeeded")
	}
	if proxy.hits.Load() != 1 || len(gw.snapshot()) != 0 || len(gw.sni()) != 0 {
		t.Fatalf("disabled gateway changed path: proxy=%d http=%d sni=%d", proxy.hits.Load(), len(gw.snapshot()), len(gw.sni()))
	}
	t.Setenv("ZOVO_GATEWAY_ENABLED", "")
	t.Setenv("CARD_API_PROXY_URL", "")
	t.Setenv("HTTPS_PROXY", "")
	if cardplatform.NewHTTPClient(time.Second).Transport != nil {
		t.Fatal("unset gateway changed the default transport")
	}
}

func TestEnabledRejectsIncompleteAndInvalidConfig(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	proxy := newCountingProxy(t)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("CARD_API_PROXY_URL", proxy.URL)

	t.Setenv("ZOVO_GATEWAY_ENABLED", secret)
	if err := zovogateway.Validate(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("invalid switch: %v", err)
	}
	client := cardplatform.NewHTTPClient(time.Second)
	if _, err := client.Get("https://zovocard.com/openapi/v1/balance"); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("invalid switch leaked or fell open: %v", err)
	}
	if proxy.hits.Load() != 0 {
		t.Fatalf("invalid switch used the proxy: %d", proxy.hits.Load())
	}

	dir := mint(t)
	os.WriteFile(filepath.Join(dir, "client.key"), []byte("-----BEGIN PRIVATE KEY-----\n"+secret+"\n"), 0o644)
	useGatewayEnv(t, "https://127.0.0.1:9", dir)
	if err := zovogateway.Validate(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("loose key: %v", err)
	}
	if _, err := cardplatform.NewHTTPClient(time.Second).Get("https://zovocard.com/openapi/v1/balance"); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("loose key leaked or fell open: %v", err)
	}

	link := filepath.Join(dir, "linked.key")
	if err := os.Symlink(filepath.Join(dir, "client.key"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZOVO_GATEWAY_KEY_FILE", link)
	if err := zovogateway.Validate(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("symlink key: %v", err)
	}

	t.Setenv("ZOVO_GATEWAY_ENABLED", "true")
	t.Setenv("ZOVO_GATEWAY_ORIGIN", "https://user:"+secret+"@127.0.0.1:18443")
	t.Setenv("ZOVO_GATEWAY_SERVER_NAME", serverName)
	t.Setenv("ZOVO_GATEWAY_CA_FILE", filepath.Join(dir, "ca.crt"))
	t.Setenv("ZOVO_GATEWAY_CERT_FILE", filepath.Join(dir, "client.crt"))
	t.Setenv("ZOVO_GATEWAY_KEY_FILE", filepath.Join(dir, "client.key"))
	if err := os.Chmod(filepath.Join(dir, "client.key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := zovogateway.Validate(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("origin with userinfo: %v", err)
	}
	for _, enabled := range []string{"", "0", "false", "no", "off"} {
		t.Setenv("ZOVO_GATEWAY_ENABLED", enabled)
		if err := zovogateway.Validate(); err != nil {
			t.Fatalf("enabled %q: %v", enabled, err)
		}
	}
	t.Setenv("ZOVO_GATEWAY_ENABLED", "yes")
	t.Setenv("ZOVO_GATEWAY_ORIGIN", "")
	if err := zovogateway.Validate(); err == nil || !strings.Contains(err.Error(), "ZOVO_GATEWAY_ORIGIN") || strings.Contains(err.Error(), secret) {
		t.Fatalf("missing origin: %v", err)
	}
	if proxy.hits.Load() != 0 || strings.Contains(logs.String(), secret) {
		t.Fatalf("config failure used proxy=%d or logged a secret", proxy.hits.Load())
	}
}

func TestGatewayRoutesPreservesRequestAndOmitsAPIKey(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	gw := newGateway(t, http.StatusOK, `{"code":0,"data":{"requested":1,"issued":[]}}`)
	proxy := newCountingProxy(t)
	useGatewayEnv(t, gw.srv.URL, gw.dir)
	t.Setenv("CARD_API_PROXY_URL", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)

	client := cardplatform.NewHTTPClient(2 * time.Second)
	other := cardplatform.NewHTTPClient(9 * time.Second)
	if client.Transport == nil || client.Transport != other.Transport {
		t.Fatal("gateway clients do not share one pool")
	}
	if client.Timeout != 2*time.Second || other.Timeout != 9*time.Second {
		t.Fatal("per-call timeout changed")
	}
	if client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirect refusal changed")
	}

	api := cardplatform.New(cardplatform.Config{SiteBase: "https://zovocard.com", APIKey: secret})
	issued, err := api.IssueCDKs(context.Background(), "plus", 1, "idem-0123456789")
	if err != nil || issued == nil || issued.Requested != 1 {
		t.Fatalf("issue: result=%v err=%v", issued, err)
	}
	status, raw, err := api.Preview(context.Background(), "synthetic-code", "device-1")
	if err != nil || status != http.StatusOK || !bytes.Contains(raw, []byte(`"ok":true`)) {
		// Preview expects the raw gateway body. The handler below switches on path.
		t.Fatalf("preview status=%d body=%s err=%v", status, raw, err)
	}
	balance, err := cardplatform.New(cardplatform.Config{SiteBase: "https://sandbox.zovocard.com", APIKey: secret}).GetBalance(context.Background())
	if err != nil || balance == nil {
		t.Fatalf("sandbox balance: %v %v", balance, err)
	}

	hits := gw.snapshot()
	if len(hits) != 3 || proxy.hits.Load() != 0 {
		t.Fatalf("hits=%d proxy=%d", len(hits), proxy.hits.Load())
	}
	post := hits[0]
	if post.method != http.MethodPost || post.path != "/v1/zovo/openapi/v1/gpt-direct/cdks" || post.query != "" {
		t.Fatalf("post route: %+v", post)
	}
	if post.body != `{"plan":"plus","count":1,"funding_confirmed":true}` || post.idem != "idem-0123456789" {
		t.Fatalf("post body/idem: %s %s", post.body, post.idem)
	}
	if post.accept != "application/json" || post.contentType != "application/json" || post.zovoHost != "zovocard.com" {
		t.Fatalf("post headers: %+v", post)
	}
	assertNoSecrets(t, post)
	if post.proto != 2 || post.peerSAN != clientSAN {
		t.Fatalf("post tls: proto=%d san=%s", post.proto, post.peerSAN)
	}
	preview := hits[1]
	if preview.method != http.MethodPost || preview.path != "/v1/zovo/api/v1/cdk/preview" || preview.device != "device-1" {
		t.Fatalf("preview: %+v", preview)
	}
	if !strings.Contains(preview.body, `"code":"synthetic-code"`) {
		t.Fatalf("preview body %s", preview.body)
	}
	assertNoSecrets(t, preview)
	got := hits[2]
	if got.method != http.MethodGet || got.path != "/v1/zovo/openapi/v1/balance" || got.zovoHost != "sandbox.zovocard.com" || got.body != "" {
		t.Fatalf("sandbox get: %+v", got)
	}
	assertNoSecrets(t, got)
	snis := gw.sni()
	if len(snis) == 0 {
		t.Fatal("no TLS client hello")
	}
	for _, name := range snis {
		if name != serverName {
			t.Fatalf("SNI %q", name)
		}
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), "PRIVATE") {
		t.Fatalf("logs contained secret material: %s", logs.String())
	}
}

func TestGatewayFailClosedDoesNotRetryWrites(t *testing.T) {
	gw := newGateway(t, http.StatusInternalServerError, `{"code":1,"msg":"no"}`)
	proxy := newCountingProxy(t)
	useGatewayEnv(t, gw.srv.URL, gw.dir)
	t.Setenv("CARD_API_PROXY_URL", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)

	api := cardplatform.New(cardplatform.Config{SiteBase: "https://zovocard.com", APIKey: secret})
	if _, err := api.IssueCDKs(context.Background(), "plus", 1, "idem-0123456789"); err == nil {
		t.Fatal("write succeeded on gateway 500")
	}
	if len(gw.snapshot()) != 1 || proxy.hits.Load() != 0 {
		t.Fatalf("500 was retried or fell back: hits=%d proxy=%d", len(gw.snapshot()), proxy.hits.Load())
	}

	gw.hold.Store(true)
	before := len(gw.snapshot())
	var rewinds atomic.Int32
	payload := []byte(`{"plan":"plus","count":1,"funding_confirmed":true}`)
	req, err := http.NewRequest(http.MethodPost, "https://zovocard.com/openapi/v1/gpt-direct/cdks", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) {
		rewinds.Add(1)
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	req.Header.Set("X-API-Key", secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-0123456789")
	rt, err := zovogateway.RoundTripper()
	if err != nil {
		t.Fatal(err)
	}
	short := &http.Client{Transport: rt, Timeout: 200 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	_, err = short.Do(req)
	if err == nil || !timeoutErr(err) {
		t.Fatalf("expected one timed-out attempt, got %v", err)
	}
	if rewinds.Load() != 0 || len(gw.snapshot()) != before+1 || proxy.hits.Load() != 0 {
		t.Fatalf("write retried or fell back: rewinds=%d hits=%d proxy=%d", rewinds.Load(), len(gw.snapshot())-before, proxy.hits.Load())
	}
}

func TestGatewayRejectsWrongNameAndOtherTargets(t *testing.T) {
	gw := newGateway(t, http.StatusOK, `{"code":0,"data":{}}`)
	proxy := newCountingProxy(t)
	useGatewayEnv(t, gw.srv.URL, gw.dir)
	t.Setenv("ZOVO_GATEWAY_SERVER_NAME", "other.lanting.internal")
	t.Setenv("CARD_API_PROXY_URL", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	client := cardplatform.NewHTTPClient(time.Second)
	if _, err := client.Get("https://zovocard.com/openapi/v1/balance"); err == nil {
		t.Fatal("wrong server name succeeded")
	}
	if len(gw.snapshot()) != 0 || proxy.hits.Load() != 0 {
		t.Fatalf("wrong name fell open: http=%d proxy=%d", len(gw.snapshot()), proxy.hits.Load())
	}
	snis := gw.sni()
	if len(snis) == 0 || snis[0] != "other.lanting.internal" {
		t.Fatalf("SNI=%v", snis)
	}

	useGatewayEnv(t, gw.srv.URL, gw.dir)
	client = cardplatform.NewHTTPClient(time.Second)
	for _, target := range []string{
		"https://chatgpt.com/openapi/v1/balance",
		"http://zovocard.com/openapi/v1/balance",
		"https://zovocard.com:8443/openapi/v1/balance",
		"https://zovocard.com.attacker.invalid/openapi/v1/balance",
		"https://user:" + secret + "@zovocard.com/openapi/v1/balance",
		"https://zovocard.com/openapi/v1/../balance",
	} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("target %s: %v", target, err)
		}
	}
	if len(gw.snapshot()) != 0 || proxy.hits.Load() != 0 {
		t.Fatalf("rejected target was sent: http=%d proxy=%d", len(gw.snapshot()), proxy.hits.Load())
	}

	foreign := filepath.Join(t.TempDir(), "foreign.crt")
	if err := os.WriteFile(foreign, mintCA(t), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZOVO_GATEWAY_CA_FILE", foreign)
	client = cardplatform.NewHTTPClient(time.Second)
	if _, err := client.Get("https://zovocard.com/openapi/v1/balance"); err == nil {
		t.Fatal("foreign CA succeeded")
	}
	if len(gw.snapshot()) != 0 || proxy.hits.Load() != 0 {
		t.Fatalf("foreign CA fell open: http=%d proxy=%d", len(gw.snapshot()), proxy.hits.Load())
	}
}

func TestGatewayForwardsMethodOnce(t *testing.T) {
	gw := newGateway(t, http.StatusOK, `{"code":0,"data":{}}`)
	proxy := newCountingProxy(t)
	useGatewayEnv(t, gw.srv.URL, gw.dir)
	t.Setenv("CARD_API_PROXY_URL", proxy.URL)
	rt, err := zovogateway.RoundTripper()
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: rt, Timeout: time.Second}
	req, err := http.NewRequest(http.MethodDelete, "https://zovocard.com/openapi/v1/cards/15?sync=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", secret)
	req.Header.Set("X-App-Id", "app-should-not-pass")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("status=%d proto=%d", resp.StatusCode, resp.ProtoMajor)
	}
	hits := gw.snapshot()
	if len(hits) != 1 || hits[0].method != http.MethodDelete || hits[0].path != "/v1/zovo/openapi/v1/cards/15" || hits[0].query != "sync=0" {
		t.Fatalf("delete route: %+v", hits)
	}
	assertNoSecrets(t, hits[0])
	if proxy.hits.Load() != 0 {
		t.Fatalf("delete used proxy %d", proxy.hits.Load())
	}
}

func timeoutErr(err error) bool {
	var ue interface{ Timeout() bool }
	return errors.As(err, &ue) && ue.Timeout()
}

func assertNoSecrets(t *testing.T, got hit) {
	t.Helper()
	for _, name := range []string{"X-Api-Key", "X-App-Id", "Authorization", "Proxy-Authorization", "Cookie", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip"} {
		if values := got.headers.Values(name); len(values) != 0 {
			t.Errorf("header %s present: %v", name, values)
		}
	}
	for key, values := range got.headers {
		for _, value := range values {
			if strings.Contains(value, secret) {
				t.Errorf("secret in %s", key)
			}
		}
	}
	if strings.Contains(got.body, secret) {
		t.Error("secret in body")
	}
}

type countingProxy struct {
	*httptest.Server
	hits atomic.Int32
}

func newCountingProxy(t *testing.T) *countingProxy {
	t.Helper()
	p := &countingProxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		if r.Method != http.MethodConnect || r.Host != "zovocard.com:443" || r.Header.Get("X-API-Key") != "" {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(p.Close)
	return p
}

func newGateway(t *testing.T, status int, okBody string) *gatewayFixture {
	t.Helper()
	dir := mint(t)
	g := &gatewayFixture{dir: dir}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		peer := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && len(r.TLS.PeerCertificates[0].DNSNames) > 0 {
			peer = r.TLS.PeerCertificates[0].DNSNames[0]
		}
		g.mu.Lock()
		g.hits = append(g.hits, hit{
			method:      r.Method,
			path:        r.URL.Path,
			query:       r.URL.RawQuery,
			zovoHost:    r.Header.Get("X-Zovo-Host"),
			idem:        r.Header.Get("Idempotency-Key"),
			device:      r.Header.Get("X-Redemption-Device"),
			accept:      r.Header.Get("Accept"),
			contentType: r.Header.Get("Content-Type"),
			body:        string(body),
			proto:       r.ProtoMajor,
			peerSAN:     peer,
			headers:     r.Header.Clone(),
		})
		g.mu.Unlock()
		if g.hold.Load() {
			<-r.Context().Done()
			return
		}
		code := status
		payload := okBody
		if r.URL.Path == "/v1/zovo/api/v1/cdk/preview" {
			code = http.StatusOK
			payload = `{"ok":true}`
		}
		if r.URL.Path == "/v1/zovo/openapi/v1/balance" {
			code = http.StatusOK
			payload = `{"code":0,"data":{"balance":0,"spendable_balance":0,"account_reserve_amount":0}}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, payload)
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(mustRead(t, filepath.Join(dir, "ca.crt"))) {
		t.Fatal("test ca")
	}
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			g.mu.Lock()
			g.snis = append(g.snis, hello.ServerName)
			g.mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	g.srv = srv
	return g
}

type gatewayFixture struct {
	srv  *httptest.Server
	dir  string
	hits []hit
	snis []string
	mu   sync.Mutex
	hold atomic.Bool
}

func (g *gatewayFixture) snapshot() []hit {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]hit, len(g.hits))
	copy(out, g.hits)
	return out
}

func (g *gatewayFixture) sni() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, len(g.snis))
	copy(out, g.snis)
	return out
}

func useGatewayEnv(t *testing.T, origin, dir string) {
	t.Helper()
	t.Setenv("ZOVO_GATEWAY_ENABLED", "true")
	t.Setenv("ZOVO_GATEWAY_ORIGIN", origin)
	t.Setenv("ZOVO_GATEWAY_SERVER_NAME", serverName)
	t.Setenv("ZOVO_GATEWAY_CA_FILE", filepath.Join(dir, "ca.crt"))
	t.Setenv("ZOVO_GATEWAY_CERT_FILE", filepath.Join(dir, "client.crt"))
	t.Setenv("ZOVO_GATEWAY_KEY_FILE", filepath.Join(dir, "client.key"))
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return buf
}

func mint(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	caKey, caCert := newCA(t)
	writeCert(t, filepath.Join(dir, "ca.crt"), caCert, 0o644)
	writeLeaf(t, dir, "server", caCert, caKey, serverName, x509.ExtKeyUsageServerAuth)
	writeLeaf(t, dir, "client", caCert, caKey, clientSAN, x509.ExtKeyUsageClientAuth)
	return dir
}

func mintCA(t *testing.T) []byte {
	t.Helper()
	_, cert := newCA(t)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

func newCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial(t),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

func writeLeaf(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, san string, usage x509.ExtKeyUsage) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(t),
		Subject:      pkix.Name{CommonName: san},
		DNSNames:     []string{san},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	writeCert(t, filepath.Join(dir, name+".crt"), &x509.Certificate{Raw: der}, 0o644)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeCert(t *testing.T, path string, cert *x509.Certificate, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), mode); err != nil {
		t.Fatal(err)
	}
}

func serial(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	return n
}
