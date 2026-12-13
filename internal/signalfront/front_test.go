package signalfront

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func writeCert(t *testing.T, dir, name string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	cp, kp := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	_ = os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return cp, kp
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// A console's HTTPS request reaches the server's plain-HTTP signaling, and
// the answer comes back; the certificate is the one in the files.
func TestFrontPassesSignalingThrough(t *testing.T) {
	dir := t.TempDir()
	cp, kp := writeCert(t, dir, "mc.example.org")

	got := make(chan string, 2)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Geyser behind the front reads the console's address from
		// X-Forwarded-For (it's told to trust the panel).
		got <- r.Method + " " + r.URL.RequestURI() + " from " + r.Header.Get("X-Forwarded-For")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer backend.Close()
	backendPort, _ := strconv.Atoi(backend.URL[len("http://127.0.0.1:"):])

	f := New(cp, kp)
	defer f.Close()
	if names := f.Names(); len(names) != 1 || names[0] != "mc.example.org" {
		t.Fatalf("Names() = %v", names)
	}
	port := freePort(t)
	f.Sync(map[int]int{port: backendPort})
	if !f.Ready(port) {
		t.Fatal("front not ready")
	}

	var seen *x509.Certificate
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			seen = cs.PeerCertificates[0]
			return nil
		},
	}}}
	resp, err := client.Get("https://127.0.0.1:" + strconv.Itoa(port) + "/v1/join?version=1.26.70&protocol=2259&id=1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `{"ok":true}` {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if g := <-got; g != "GET /v1/join?version=1.26.70&protocol=2259&id=1 from 127.0.0.1" {
		t.Fatalf("server saw %q", g)
	}
	if seen == nil || seen.Subject.CommonName != "mc.example.org" {
		t.Fatalf("certificate = %v", seen)
	}

	// Plain HTTP isn't served on the front: it's for HTTPS only.
	if r, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:" + strconv.Itoa(port) + "/v1/join"); err == nil && r.StatusCode == 200 {
		t.Fatal("plain HTTP got through")
	}

	// A server that stops is dropped.
	f.Sync(nil)
	if f.Ready(port) {
		t.Fatal("front still ready after Sync(nil)")
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second); err == nil {
		c.Close()
		t.Fatal("still listening")
	}
}

// A renewed certificate is used without a restart.
func TestFrontReloadsCertificate(t *testing.T) {
	dir := t.TempDir()
	cp, kp := writeCert(t, dir, "old.example.org")
	f := New(cp, kp)
	if len(f.Names()) == 0 {
		t.Fatal("no names")
	}
	time.Sleep(20 * time.Millisecond) // a later modification time
	writeCert(t, dir, "new.example.org")
	future := time.Now().Add(time.Minute)
	_ = os.Chtimes(cp, future, future)
	_ = os.Chtimes(kp, future, future)
	if names := f.Names(); len(names) != 1 || names[0] != "new.example.org" {
		t.Fatalf("after renewal Names() = %v", names)
	}
}

// A port that's taken is reported as not ready, so consoles keep the old way.
func TestFrontPortTaken(t *testing.T) {
	dir := t.TempDir()
	cp, kp := writeCert(t, dir, "mc.example.org")
	f := New(cp, kp)
	defer f.Close()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	f.Sync(map[int]int{port: 1})
	if f.Ready(port) {
		t.Fatal("ready on a taken port")
	}
}

// Without a certificate yet, nothing listens; once it's there, it does.
func TestFrontWaitsForCertificate(t *testing.T) {
	dir := t.TempDir()
	cp, kp := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	f := New(cp, kp)
	defer f.Close()
	port := freePort(t)
	f.Sync(map[int]int{port: 1})
	if f.HasCert() || f.Ready(port) {
		t.Fatal("listening without a certificate")
	}
	writeCert(t, dir, "mc.example.org")
	f.Sync(map[int]int{port: 1})
	if !f.Ready(port) {
		t.Fatal("not listening once the certificate is there")
	}
}
