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
// right token and the account's names.
type fakeDuck struct {
	mu    sync.Mutex
	token string
	ip    map[string]string // by DuckDNS domain
	txt   map[string]string
}

var duckDomains = map[string]bool{"myblockparty": true, "myblockparty-friends": true}

func (f *fakeDuck) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	d := q.Get("domains")
	if q.Get("token") != f.token || !duckDomains[d] {
		io.WriteString(w, "KO")
		return
	}
	if f.ip == nil {
		f.ip, f.txt = map[string]string{}, map[string]string{}
	}
	if q.Has("ip") {
		f.ip[d] = q.Get("ip")
		if f.ip[d] == "" {
			f.ip[d] = "(caller)" // DuckDNS uses the request's address
		}
	}
	if q.Get("clear") == "true" {
		delete(f.txt, d)
	} else if v := q.Get("txt"); v != "" {
		f.txt[d] = v
	}
	io.WriteString(w, "OK")
}

// TXT is the record DuckDNS answers for a full name (and _acme-challenge.name).
func (f *fakeDuck) TXT(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = strings.TrimPrefix(name, "_acme-challenge.")
	return f.txt[strings.TrimSuffix(name, ".duckdns.org")]
}

func (f *fakeDuck) IP(sub string) string { f.mu.Lock(); defer f.mu.Unlock(); return f.ip[sub] }

// fakeCA is a tiny ACME (RFC 8555) server: enough of Let's Encrypt for one
// dns-01 order for one or more names. It doesn't check signatures; it
// checks the flow.
type fakeCA struct {
	srv      *httptest.Server
	caKey    *ecdsa.PrivateKey
	caCert   *x509.Certificate
	caDER    []byte
	duck     *fakeDuck
	mu       sync.Mutex
	names    []string
	accepted map[int]bool
	sawTXT   map[string]string
	issued   bool
	nonce    int
	leafDER  []byte
}

func newFakeCA(t *testing.T, duck *fakeDuck) *fakeCA {
	f := &fakeCA{duck: duck, accepted: map[int]bool{}, sawTXT: map[string]string{}}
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

// reset forgets the last order (to see whether another is made).
func (f *fakeCA) reset() {
	f.mu.Lock()
	f.issued, f.accepted, f.sawTXT = false, map[int]bool{}, map[string]string{}
	f.mu.Unlock()
}

func (f *fakeCA) wasIssued() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.issued }

func (f *fakeCA) saw(name string) string { f.mu.Lock(); defer f.mu.Unlock(); return f.sawTXT[name] }

func (f *fakeCA) payload(r *http.Request) []byte {
	var jws struct{ Payload string }
	_ = json.NewDecoder(r.Body).Decode(&jws)
	b, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	return b
}

func (f *fakeCA) allAccepted() bool {
	for i := range f.names {
		if !f.accepted[i] {
			return false
		}
	}
	return len(f.names) > 0
}

func (f *fakeCA) order() map[string]any {
	st := "pending"
	if f.allAccepted() {
		st = "ready"
	}
	var ids []map[string]string
	var authz []string
	for i, n := range f.names {
		ids = append(ids, map[string]string{"type": "dns", "value": n})
		authz = append(authz, f.url(fmt.Sprintf("/authz/%d", i)))
	}
	o := map[string]any{"status": st, "identifiers": ids, "authorizations": authz,
		"finalize": f.url("/finalize"), "expires": time.Now().Add(time.Hour)}
	if f.issued {
		o["status"], o["certificate"] = "valid", f.url("/cert")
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
	var i int
	switch p := r.URL.Path; {
	case p == "/dir":
		js(200, map[string]any{"newNonce": f.url("/nonce"), "newAccount": f.url("/acct"), "newOrder": f.url("/order"),
			"revokeCert": f.url("/revoke"), "keyChange": f.url("/key"), "meta": map[string]any{"termsOfService": "https://example.org/tos"}})
	case p == "/nonce":
		w.WriteHeader(200)
	case p == "/acct":
		w.Header().Set("Location", f.url("/acct/1"))
		js(201, map[string]any{"status": "valid"})
	case p == "/order":
		var req struct {
			Identifiers []struct{ Type, Value string }
		}
		_ = json.Unmarshal(f.payload(r), &req)
		f.names = nil
		for _, id := range req.Identifiers {
			f.names = append(f.names, id.Value)
		}
		w.Header().Set("Location", f.url("/order/1"))
		js(201, f.order())
	case p == "/order/1":
		js(200, f.order())
	case scan(p, "/authz/%d", &i) && i < len(f.names):
		st := "pending"
		if f.accepted[i] {
			st = "valid"
		}
		js(200, map[string]any{"status": st, "identifier": map[string]string{"type": "dns", "value": f.names[i]},
			"challenges": []map[string]string{
				{"type": "http-01", "url": f.url(fmt.Sprintf("/hchal/%d", i)), "token": "tok-http", "status": "pending"},
				{"type": "dns-01", "url": f.url(fmt.Sprintf("/chal/%d", i)), "token": fmt.Sprintf("tok-dns-%d", i), "status": st},
			}})
	case scan(p, "/chal/%d", &i) && i < len(f.names):
		// The record must be published before the CA is asked to check.
		v := f.duck.TXT(f.names[i])
		if v == "" {
			js(400, map[string]string{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "no TXT record for " + f.names[i]})
			return
		}
		f.sawTXT[f.names[i]] = v
		f.accepted[i] = true
		js(200, map[string]string{"type": "dns-01", "url": f.url(fmt.Sprintf("/chal/%d", i)), "token": fmt.Sprintf("tok-dns-%d", i), "status": "processing"})
	case p == "/finalize":
		var req struct{ CSR string }
		_ = json.Unmarshal(f.payload(r), &req)
		der, _ := base64.RawURLEncoding.DecodeString(req.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil || strings.Join(csr.DNSNames, ",") != strings.Join(f.names, ",") || !f.allAccepted() {
			js(400, map[string]string{"type": "urn:ietf:params:acme:error:badCSR", "detail": "bad csr"})
			return
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: f.names[0]}, DNSNames: csr.DNSNames,
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(90 * 24 * time.Hour)}
		f.leafDER, _ = x509.CreateCertificate(rand.Reader, leaf, f.caCert, csr.PublicKey, f.caKey)
		f.issued = true
		js(200, f.order())
	case p == "/cert":
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: f.leafDER})
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: f.caDER})
	default:
		http.NotFound(w, r)
	}
}

func scan(p, format string, i *int) bool {
	_, err := fmt.Sscanf(p, format, i)
	return err == nil
}

func newTestManager(t *testing.T) (*Manager, *fakeDuck, *fakeCA) {
	duck := &fakeDuck{token: "0123abcd-4567-89ef-0123-456789abcdef"}
	ds := httptest.NewServer(duck)
	t.Cleanup(ds.Close)
	ca := newFakeCA(t, duck)
	dir := t.TempDir()
	m := New(Options{
		DataDir: dir, CertPath: filepath.Join(dir, "tls", "fullchain.pem"), KeyPath: filepath.Join(dir, "tls", "privkey.pem"),
		HomeIP: func() string { return "192.0.2.10" }, PublicIP: func() string { return "203.0.113.7" },
		Directory: ca.url("/dir"), DuckDNSURL: ds.URL,
		LookupTXT: func(ctx context.Context, name string) ([]string, error) { return []string{duck.TXT(name)}, nil },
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
	if _, err := m.Save(ctx, "myblockparty", "", "ffffffff-0000-0000-0000-000000000000", ""); err == nil {
		t.Fatal("wrong token accepted")
	}
	if _, err := m.Save(ctx, "myblockparty", "", "not a token", ""); err == nil {
		t.Fatal("malformed token accepted")
	}
	st, err := m.Save(ctx, "MyBlockParty.duckdns.org", "", duck.token, "owner@example.org")
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != "duckdns" || st.Name != "myblockparty.duckdns.org" || !st.TokenSet || duck.IP("myblockparty") != "192.0.2.10" {
		t.Fatalf("after save: %+v, duck ip %q", st, duck.IP("myblockparty"))
	}

	m.check(ctx)
	if st := m.Status(); st.Error != "" {
		t.Fatalf("check failed: %s", st.Error)
	}
	if ca.saw("myblockparty.duckdns.org") == "" {
		t.Fatal("the CA was asked before the record was published")
	}
	if duck.TXT("myblockparty.duckdns.org") != "" {
		t.Fatal("the check record was left on DuckDNS")
	}
	if got := m.Host(); got != "myblockparty.duckdns.org" {
		t.Fatalf("Host() = %q", got)
	}
	if m.OutsideHost() != "" || m.OutsideName() != "" {
		t.Fatal("an outside name without one set up")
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
	ca.reset()
	m.check(ctx)
	if ca.wasIssued() {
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
	if _, err := m2.Save(ctx, "myblockparty", "", "", ""); err == nil {
		t.Fatal("saved without a token")
	}
}

// A certificate close to running out is renewed.
func TestRenewsWhenRunningOut(t *testing.T) {
	m, duck, ca := newTestManager(t)
	ctx := context.Background()
	if _, err := m.Save(ctx, "myblockparty", "", duck.token, ""); err != nil {
		t.Fatal(err)
	}
	m.check(ctx)
	if !ca.wasIssued() {
		t.Fatal("no certificate")
	}
	ca.reset()
	m.o.Now = func() time.Time { return time.Now().Add(70 * 24 * time.Hour) } // 20 days left
	m.check(ctx)
	if !ca.wasIssued() {
		t.Fatal("not renewed with 20 days left")
	}
}

// With CONSOLE_HOSTNAME the panel leaves things alone.
func TestManualHost(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{DataDir: dir, CertPath: filepath.Join(dir, "c.pem"), KeyPath: filepath.Join(dir, "k.pem"), ManualHost: "mc.example.org"})
	if m.Host() != "mc.example.org" || m.Status().Mode != "manual" || m.OutsideName() != "" {
		t.Fatalf("manual: %q %+v", m.Host(), m.Status())
	}
	if _, err := m.Save(context.Background(), "x", "", "0123abcd-4567-89ef-0123-456789abcdef", ""); err == nil {
		t.Fatal("Save allowed with CONSOLE_HOSTNAME")
	}
}

// A failure is shown, and not retried on its own for a while.
func TestFailureIsShownAndBacksOff(t *testing.T) {
	m, duck, _ := newTestManager(t)
	ctx := context.Background()
	if _, err := m.Save(ctx, "myblockparty", "", duck.token, ""); err != nil {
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

// A name for friends outside: pointed at the internet address, and covered
// by the same certificate. Adding it later gets a new certificate.
func TestOutsideName(t *testing.T) {
	m, duck, ca := newTestManager(t)
	ctx := context.Background()
	if _, err := m.Save(ctx, "myblockparty", "myblockparty", duck.token, ""); err == nil {
		t.Fatal("the same name for both accepted")
	}
	if _, err := m.Save(ctx, "myblockparty", "not-on-this-account", duck.token, ""); err == nil {
		t.Fatal("a name DuckDNS turns down accepted")
	}
	if _, err := m.Save(ctx, "myblockparty", "", duck.token, ""); err != nil {
		t.Fatal(err)
	}
	m.check(ctx)
	if m.Host() == "" {
		t.Fatal("no home name")
	}

	// Now add the name for friends outside (keeping the saved token): the
	// certificate no longer covers everything, so one for both is fetched.
	ca.reset()
	st, err := m.Save(ctx, "myblockparty", "myblockparty-friends.duckdns.org", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if st.OutsideName != "myblockparty-friends.duckdns.org" || duck.IP("myblockparty-friends") != "203.0.113.7" {
		t.Fatalf("after save: %+v, outside ip %q", st, duck.IP("myblockparty-friends"))
	}
	if m.OutsideName() == "" || m.OutsideHost() != "" {
		t.Fatal("outside name should be set up but not ready before its certificate")
	}
	m.check(ctx)
	if !ca.wasIssued() || ca.saw("myblockparty-friends.duckdns.org") == "" || ca.saw("myblockparty.duckdns.org") == "" {
		t.Fatalf("certificate for both names not fetched: issued=%v", ca.wasIssued())
	}
	if m.OutsideHost() != "myblockparty-friends.duckdns.org" || m.Host() != "myblockparty.duckdns.org" {
		t.Fatalf("hosts: %q %q", m.Host(), m.OutsideHost())
	}
	if st := m.Status(); !st.OutsideReady || !st.Ready {
		t.Fatalf("status: %+v", st)
	}

	// The internet address changes: the outside name follows it.
	m.SetPublicIP(func() string { return "203.0.113.99" })
	m.check(ctx)
	if duck.IP("myblockparty-friends") != "203.0.113.99" {
		t.Fatalf("outside name not moved: %q", duck.IP("myblockparty-friends"))
	}
}
