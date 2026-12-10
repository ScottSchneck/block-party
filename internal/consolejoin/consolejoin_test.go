package consolejoin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNormalizeName(t *testing.T) {
	for in, want := range map[string]string{
		"myblockparty":                      "myblockparty.duckdns.org",
		" MyBlockParty.duckdns.org. ":       "myblockparty.duckdns.org",
		"https://myblockparty.duckdns.org/": "myblockparty.duckdns.org",
		"myblockparty.duckdns.org:19145":    "myblockparty.duckdns.org",
		"my-block-party":                    "my-block-party.duckdns.org",
	} {
		got, _, err := normalizeName(in)
		if err != nil || got != want {
			t.Errorf("normalizeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "a.b.duckdns.org", "-x", "my name", "example.com"} {
		if _, _, err := normalizeName(bad); err == nil {
			t.Errorf("normalizeName(%q) accepted", bad)
		}
	}
}

// fakeDuck is DuckDNS: it records what it was asked and answers OK for the
// right token.
type fakeDuck struct {
	mu    sync.Mutex
	token string
	ip    string
	txt   string
	calls []string
}

func (f *fakeDuck) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.URL.RawQuery)
	if q.Get("token") != f.token || q.Get("domains") != "myblockparty" {
		io.WriteString(w, "KO")
		return
	}
	if v := q.Get("ip"); v != "" {
		f.ip = v
	}
	if q.Get("clear") == "true" {
		f.txt = ""
	} else if v := q.Get("txt"); v != "" {
		f.txt = v
	}
	io.WriteString(w, "OK")
}

func (f *fakeDuck) TXT() string { f.mu.Lock(); defer f.mu.Unlock(); return f.txt }

// fakeCA is a tiny ACME (RFC 8555) server: enough of Let's Encrypt for one
// dns-01 order. It doesn't check signatures; it checks the flow.
type fakeCA struct {
	t        *testing.T
	srv      *httptest.Server
	caKey    *ecdsa.PrivateKey
	caCert   *x509.Certificate
	caDER    []byte
	duck     *fakeDuck
	mu       sync.Mutex
	name     string
	accepted bool
	sawTXT   string
	issued   bool
	nonce    int
	leafDER  []byte
}

func newFakeCA(t *testing.T, duck *fakeDuck) *fakeCA {
	f := &fakeCA{t: t, duck: duck}
	f.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Fake CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	f.caDER, _ = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &f.caKey.PublicKey, f.caKey)
	f.caCert, _ = x509.ParseCertificate(f.caDER)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCA) url(p string) string { return f.srv.URL + p }

func (f *fakeCA) payload(r *http.Request) []byte {
	var jws struct{ Payload string }
	_ = json.NewDecoder(r.Body).Decode(&jws)
	b, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	return b
}

func (f *fakeCA) order() map[string]any {
	st := "pending"
	if f.accepted {
		st = "ready"
	}
	o := map[string]any{"status": st, "identifiers": []map[string]string{{"type": "dns", "value": f.name}},
		"authorizations": []string{f.url("/authz/1")}, "finalize": f.url("/finalize/1"), "expires": time.Now().Add(time.Hour)}
	if f.issued {
		o["status"], o["certificate"] = "valid", f.url("/cert/1")
	}
	return o
}

func (f *fakeCA) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonce++
	w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", f.nonce))
	js := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.URL.Path {
	case "/dir":
		js(200, map[string]any{"newNonce": f.url("/nonce"), "newAccount": f.url("/acct"), "newOrder": f.url("/order"),
			"revokeCert": f.url("/revoke"), "keyChange": f.url("/key"), "meta": map[string]any{"termsOfService": "https://example.org/tos"}})
	case "/nonce":
		w.WriteHeader(200)
	case "/acct":
		w.Header().Set("Location", f.url("/acct/1"))
		js(201, map[string]any{"status": "valid"})
	case "/order":
		var req struct {
			Identifiers []struct{ Type, Value string }
		}
		_ = json.Unmarshal(f.payload(r), &req)
		if len(req.Identifiers) == 1 {
			f.name = req.Identifiers[0].Value
		}
		w.Header().Set("Location", f.url("/order/1"))
		js(201, f.order())
	case "/order/1":
		js(200, f.order())
	case "/authz/1":
		st := "pending"
		if f.accepted {
			st = "valid"
		}
		js(200, map[string]any{"status": st, "identifier": map[string]string{"type": "dns", "value": f.name},
			"challenges": []map[string]string{
				{"type": "http-01", "url": f.url("/chal/0"), "token": "tok-http", "status": "pending"},
				{"type": "dns-01", "url": f.url("/chal/1"), "token": "tok-dns", "status": st},
			}})
	case "/chal/1":
		// The record must be published before the CA is asked to check.
		f.sawTXT = f.duck.TXT()
		if f.sawTXT == "" {
			js(400, map[string]string{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "no TXT record"})
			return
		}
		f.accepted = true
		js(200, map[string]string{"type": "dns-01", "url": f.url("/chal/1"), "token": "tok-dns", "status": "processing"})
	case "/finalize/1":
		var req struct{ CSR string }
		_ = json.Unmarshal(f.payload(r), &req)
		der, _ := base64.RawURLEncoding.DecodeString(req.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil || len(csr.DNSNames) != 1 || csr.DNSNames[0] != f.name {
			js(400, map[string]string{"type": "urn:ietf:params:acme:error:badCSR", "detail": "bad csr"})
			return
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: f.name}, DNSNames: csr.DNSNames,
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(90 * 24 * time.Hour)}
		ld, _ := x509.CreateCertificate(rand.Reader, leaf, f.caCert, csr.PublicKey, f.caKey)
		f.leafDER = ld
		f.issued = true
		js(200, f.order())
	case "/cert/1":
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: f.leafDER})
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: f.caDER})
	default:
		http.NotFound(w, r)
	}
}

func newTestManager(t *testing.T) (*Manager, *fakeDuck, *fakeCA) {
	duck := &fakeDuck{token: "0123abcd-4567-89ef-0123-456789abcdef"}
	ds := httptest.NewServer(duck)
	t.Cleanup(ds.Close)
	ca := newFakeCA(t, duck)
	dir := t.TempDir()
	m := New(Options{
		DataDir: dir, CertPath: filepath.Join(dir, "tls", "fullchain.pem"), KeyPath: filepath.Join(dir, "tls", "privkey.pem"),
		HomeIP: func() string { return "192.0.2.10" }, Directory: ca.url("/dir"), DuckDNSURL: ds.URL,
		LookupTXT: func(ctx context.Context, name string) ([]string, error) { return []string{duck.TXT()}, nil },
	})
	return m, duck, ca
}

// The whole setup: a wrong token is turned down; the right one points the
// name at home, and a certificate for it is fetched, written and used.
func TestSetUpGetsCertificate(t *testing.T) {
	m, duck, ca := newTestManager(t)
	ctx := context.Background()

	if m.Host() != "" || m.Status().Mode != "off" {
		t.Fatal("set up before saving")
	}
	if _, err := m.Save(ctx, "myblockparty", "ffffffff-0000-0000-0000-000000000000", ""); err == nil {
		t.Fatal("wrong token accepted")
	}
	if _, err := m.Save(ctx, "myblockparty", "not a token", ""); err == nil {
		t.Fatal("malformed token accepted")
	}
	st, err := m.Save(ctx, "MyBlockParty.duckdns.org", duck.token, "owner@example.org")
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != "duckdns" || st.Name != "myblockparty.duckdns.org" || !st.TokenSet || duck.ip != "192.0.2.10" {
		t.Fatalf("after save: %+v, duck ip %q", st, duck.ip)
	}

	m.check(ctx)
	if st := m.Status(); st.Error != "" {
		t.Fatalf("check failed: %s", st.Error)
	}
	if ca.sawTXT == "" {
		t.Fatal("the CA was asked before the record was published")
	}
	if duck.TXT() != "" {
		t.Fatal("the check record was left on DuckDNS")
	}
	if got := m.Host(); got != "myblockparty.duckdns.org" {
		t.Fatalf("Host() = %q", got)
	}
	ci, err := readCertInfo(m.o.CertPath)
	if err != nil || !ci.covers("myblockparty.duckdns.org") {
		t.Fatalf("certificate: %+v, %v", ci, err)
	}
	if fi, err := os.Stat(m.o.KeyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	b, _ := os.ReadFile(m.settingsPath())
	if !strings.Contains(string(b), duck.token) {
		t.Fatal("token not saved")
	}
	if st := m.Status(); !st.Ready || st.Expires.IsZero() {
		t.Fatalf("status after: %+v", st)
	}

	// A certificate with months left isn't fetched again.
	ca.mu.Lock()
	ca.issued, ca.accepted = false, false
	ca.mu.Unlock()
	m.check(ctx)
	if ca.issued {
		t.Fatal("renewed a fresh certificate")
	}

	// Saved settings come back after a restart; turning off forgets the
	// token and stops sending consoles by name.
	m2 := New(m.o)
	if m2.Host() != "myblockparty.duckdns.org" {
		t.Fatal("not set up after restart")
	}
	if _, err := m2.TurnOff(); err != nil {
		t.Fatal(err)
	}
	if m2.Host() != "" || m2.Status().TokenSet {
		t.Fatal("still on after TurnOff")
	}
	// Turning back on without a token asks for it.
	if _, err := m2.Save(ctx, "myblockparty", "", ""); err == nil {
		t.Fatal("saved without a token")
	}
}

// A certificate close to running out is renewed.
func TestRenewsWhenRunningOut(t *testing.T) {
	m, duck, ca := newTestManager(t)
	ctx := context.Background()
	if _, err := m.Save(ctx, "myblockparty", duck.token, ""); err != nil {
		t.Fatal(err)
	}
	m.check(ctx)
	if !ca.issued {
		t.Fatal("no certificate")
	}
	ca.mu.Lock()
	ca.issued, ca.accepted = false, false
	ca.mu.Unlock()
	m.o.Now = func() time.Time { return time.Now().Add(70 * 24 * time.Hour) } // 20 days left
	m.check(ctx)
	if !ca.issued {
		t.Fatal("not renewed with 20 days left")
	}
}

// With CONSOLE_HOSTNAME the panel leaves things alone.
func TestManualHost(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{DataDir: dir, CertPath: filepath.Join(dir, "c.pem"), KeyPath: filepath.Join(dir, "k.pem"), ManualHost: "mc.example.org"})
	if m.Host() != "mc.example.org" || m.Status().Mode != "manual" {
		t.Fatalf("manual: %q %+v", m.Host(), m.Status())
	}
	if _, err := m.Save(context.Background(), "x", "0123abcd-4567-89ef-0123-456789abcdef", ""); err == nil {
		t.Fatal("Save allowed with CONSOLE_HOSTNAME")
	}
}

// A failure is shown, and not retried on its own for a while.
func TestFailureIsShownAndBacksOff(t *testing.T) {
	m, duck, _ := newTestManager(t)
	ctx := context.Background()
	if _, err := m.Save(ctx, "myblockparty", duck.token, ""); err != nil {
		t.Fatal(err)
	}
	m.o.Directory = "http://127.0.0.1:1/dir" // nothing there
	m.check(ctx)
	st := m.Status()
	if st.Error == "" || st.Ready {
		t.Fatalf("no error shown: %+v", st)
	}
	m.mu.Lock()
	waiting := m.o.Now().Before(m.nextTry)
	m.mu.Unlock()
	if !waiting {
		t.Fatal("no back-off after a failure")
	}
}
