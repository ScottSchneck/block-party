// Package signalfront serves HTTPS in front of Bedrock servers' NetherNet
// signaling (GET/POST /v1/join).
//
// Since Minecraft 26.70, a console that a server list hands over to a server
// only asks that server how to join over HTTPS, with a certificate it
// trusts, and doesn't fall back to plain HTTP. Bedrock Dedicated Server only
// speaks plain HTTP and has no setting for a certificate. So the panel
// listens with the certificate for a domain name (for example from
// Let's Encrypt) and passes each request on to the server's own port. The
// game itself (WebRTC over UDP) still goes straight to the server; only the
// short signaling requests go through here.
package signalfront

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"
)

// Front runs one HTTPS listener per server.
type Front struct {
	cert *certFile

	mu     sync.Mutex
	fronts map[int]*listener // by listen port
}

type listener struct {
	backend int
	srv     *http.Server
	ready   bool
}

// New returns a Front using the certificate and key in these PEM files.
// The files are read again when they change, so a renewed certificate is
// picked up without a restart. They may not exist yet: nothing listens
// until they do.
func New(certPath, keyPath string) *Front {
	return &Front{cert: &certFile{certPath: certPath, keyPath: keyPath}, fronts: map[int]*listener{}}
}

// HasCert reports whether the certificate can be read.
func (f *Front) HasCert() bool {
	_, err := f.cert.get()
	return err == nil
}

// Names returns the names the certificate covers.
func (f *Front) Names() []string {
	c, err := f.cert.get()
	if err != nil || c.Leaf == nil {
		return nil
	}
	return c.Leaf.DNSNames
}

// Sync makes the listeners match targets: listen port to the server's own
// signaling port on this machine. Listeners not in targets are closed.
func (f *Front) Sync(targets map[int]int) {
	if len(targets) > 0 && !f.HasCert() {
		targets = nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for port, l := range f.fronts {
		if b, ok := targets[port]; !ok || b != l.backend {
			_ = l.srv.Close()
			delete(f.fronts, port)
			slog.Info("HTTPS signaling front stopped", "port", port)
		}
	}
	for port, backend := range targets {
		if _, ok := f.fronts[port]; ok {
			continue
		}
		l, err := f.start(port, backend)
		if err != nil {
			slog.Warn("could not start the HTTPS signaling front; consoles on 26.70+ can't join this server", "port", port, "server port", backend, "error", err)
			// Remember the failure so it isn't retried (and logged) every
			// few seconds; it's retried when the targets change.
			f.fronts[port] = &listener{backend: backend, srv: &http.Server{}}
			continue
		}
		f.fronts[port] = l
		slog.Info("HTTPS signaling front started", "port", port, "server port", backend)
	}
}

// Ready reports whether the front on port is listening.
func (f *Front) Ready(port int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.fronts[port]
	return ok && l.ready
}

// Close stops every listener.
func (f *Front) Close() {
	f.Sync(nil)
}

func (f *Front) start(port, backend int) (*listener, error) {
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(backend))}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorLog = nil
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		slog.Warn("HTTPS signaling front: the server didn't answer", "port", port, "server port", backend, "path", r.URL.Path, "error", err)
		w.WriteHeader(http.StatusBadGateway)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		proxy.ServeHTTP(rw, r)
		slog.Info("HTTPS signaling request", "port", port, "from", r.RemoteAddr, "method", r.Method, "path", r.URL.Path,
			"host", r.Host, "status", rw.status, "took", time.Since(start).Round(time.Millisecond))
	})
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"http/1.1"},
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return f.cert.get() },
		},
		ErrorLog: newTLSErrorLog(port),
	}
	l := &listener{backend: backend, srv: srv, ready: true}
	go func() {
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("HTTPS signaling front stopped", "port", port, "error", err)
			f.mu.Lock()
			l.ready = false
			f.mu.Unlock()
		}
	}()
	return l, nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// certFile is a certificate and key on disk, read again when either changes.
type certFile struct {
	certPath, keyPath string

	mu      sync.Mutex
	cert    *tls.Certificate
	modCert time.Time
	modKey  time.Time
}

func (c *certFile) get() (*tls.Certificate, error) {
	ci, err := os.Stat(c.certPath)
	if err != nil {
		return nil, fmt.Errorf("certificate: %w", err)
	}
	ki, err := os.Stat(c.keyPath)
	if err != nil {
		return nil, fmt.Errorf("certificate key: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && ci.ModTime().Equal(c.modCert) && ki.ModTime().Equal(c.modKey) {
		return c.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(c.certPath, c.keyPath)
	if err != nil {
		if c.cert != nil {
			// Half-written during a renewal: keep the old one for now.
			return c.cert, nil
		}
		return nil, err
	}
	c.cert, c.modCert, c.modKey = &cert, ci.ModTime(), ki.ModTime()
	if cert.Leaf != nil {
		slog.Info("HTTPS signaling certificate loaded", "names", cert.Leaf.DNSNames, "expires", cert.Leaf.NotAfter.Format("2006-01-02"))
	}
	return c.cert, nil
}
